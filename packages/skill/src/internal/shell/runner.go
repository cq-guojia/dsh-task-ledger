package shell

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"github.com/cq-guojia/dsh-task-ledger/skill/src/internal/actions"
	"github.com/cq-guojia/dsh-task-ledger/skill/src/internal/core"
	"github.com/cq-guojia/dsh-task-ledger/skill/src/internal/notices"
	"github.com/cq-guojia/dsh-task-ledger/skill/src/internal/store"
)

// 七步的执行顺序：唯一创建记账本、唯一决定退出码、唯一统一回滚的地方。
//
// 七步：绑记账本 → 取最新 → 自举 → 调动作 → 提交 → 推送 → 打印。
// （仓库定位在更前面，见 Main。）
//
// - already_done **不**跳过提交与推送（写没写只看记账本）。
// - 记账本为空 ⇒ 提交与推送都跳过（没脏文件就没得提交）。

// 退出码：与 SKILL.md 的约定一致。
const (
	ExitOK              = 0
	ExitBusiness        = 1   // 业务错：任务不存在、不是你的、参数不合法
	ExitUsage           = 2   // 用法错
	ExitUnexpected      = 3   // 未预期异常
	ExitIdentityMissing = 100 // 这台机器还没有身份（文案不变，仅多一个机器可读的退出码；刻意远离 1/2/3）
	ExitInterrupted     = 130
)

// Run 跑一条命令，返回退出码。
func Run(command string, args *Args) int {
	log := &store.WriteLog{}
	unbind := store.Bound(log)
	defer unbind()

	stop := watchInterrupt(log)
	defer stop()

	code, err := runCommand(command, args, log)
	if err == nil {
		return code
	}
	title, status := "错误", ExitBusiness
	var fail *core.Fail
	if !errors.As(err, &fail) {
		title, status = "未预期错误", ExitUnexpected
	}
	// 没身份单独一档退出码：文案与提示照旧，只是让调用方（插件 host）不用去匹配中文
	if fail != nil && fail.Code == core.FailIdentityMissing {
		status = ExitIdentityMissing
	}
	if !log.CommitStarted {
		// 提交阶段才失败时数据已落盘，回滚 = 吃掉刚写的台账（2026-10-24 修）
		log.RollbackPresync()
		log.DiscardCreated()
	}
	FailMessage(title, err.Error())
	return status
}

// watchInterrupt Ctrl-C：提交开始前回滚，开始后原样退出（数据已落盘）。
func watchInterrupt(log *store.WriteLog) func() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt)
	done := make(chan struct{})
	go func() {
		select {
		case <-ch:
			if !log.CommitStarted {
				log.RollbackPresync()
				log.DiscardCreated()
			}
			FlushNotices()
			os.Exit(ExitInterrupted)
		case <-done:
		}
	}()
	return func() {
		signal.Stop(ch)
		close(done)
	}
}

func runCommand(command string, args *Args, log *store.WriteLog) (int, error) {
	spec, err := actions.SpecOf(command)
	if err != nil {
		return 0, err
	}
	repo := args.Repo
	me, err := actions.CurrentIdentity(repo)
	if err != nil {
		// owners 例外：登录前要先能列出名册，没身份也得跑（mine 全 false）
		if !spec.OptionalIdentity {
			return 0, err
		}
		me = core.Identity{}
	}
	syncing := !args.NoSync

	g := &GitRepo{Repo: repo}
	if syncing {
		// 中间态是**全局前提**，必须早于下面任何读台账的动作（paramsOf 的 new 快照、
		// PresyncScope 的锁集都要读台账）：冲突标记下的台账不是合法 JSON，读它就抛
		// 「未预期错误」（退出码 3），而文档要的是「仓库处于中间态」这句人话。
		if err := g.CheckRepoState(); err != nil {
			return 0, err
		}
		// 写前提交能力预检：受限沙箱 / 只读环境里 .git 不可写时，必须在任何台账文件落盘前
		// 退出（零残留），而不是先把 worklog 写出来再在 commit 阶段失败、让平台重试裸跑 new。
		if !spec.ReadOnly {
			if err := g.ProbeWritable(); err != nil {
				return 0, err
			}
		}
	}

	params, err := paramsOf(command, args, repo, me)
	if err != nil {
		return 0, err
	}

	// 只读：不建 GitRepo、不进事务、不提交
	if spec.ReadOnly {
		value, err := spec.Run(repo, me, params)
		if err != nil {
			return 0, err
		}
		// 先自报读的是哪个台账：--repo 指错目录时输出会变成一片「没有任务」，不带这一行
		RepoBanner(repo, args.JSON || args.Trend != "")
		if err := renderOf(spec, value, args, args.JSON); err != nil {
			return 0, err
		}
		if problemsOf(value) {
			return ExitBusiness, nil // validate 有 problems ⇒ 退出码 1
		}
		return ExitOK, nil
	}

	lockAction := spec.LockAction
	if lockAction == "" {
		lockAction = command
	}
	bootScope, actScope, err := PresyncScope(repo, me, lockAction, lockParams(params))
	if err != nil {
		return 0, err
	}
	scope := bootScope.Or(actScope)

	if syncing {
		stepf("check")
		if err := g.GuardBeforeWrite(scope); err != nil {
			return 0, err
		}
		stepf("sync")
		entries, err := g.SyncDown(scope)
		if err != nil {
			return 0, err
		}
		for _, entry := range entries {
			log.RecordPresync(entry.Path, entry.Before, entry.Had)
		}
	}

	// 显式 --id 的 created 必须在取最新之后才回填：取最新前本地可能还没有那条任务，
	// 那时按 Now() 算出的锁/提交范围会指错月份，取最新后业务层又因 created 不等而拒绝。
	if command == "new" && args.ExplicitID && params.Tid != "" {
		if task, ok := existingTask(repo, me, params.Tid); ok {
			if stored, ok := task["created"].(string); ok && stored != "" && stored != params.Created {
				params.Created = stored
				_, actScope, err = PresyncScope(repo, me, lockAction, lockParams(params))
				if err != nil {
					return 0, err
				}
				scope = bootScope.Or(actScope)
			}
		}
	}

	// 本次写入前的 HEAD（取最新完成之后）：new 提交失败要确认 HEAD 没前进才敢回滚。
	baseHead := ""
	if syncing {
		baseHead = g.Head()
	}

	// 自举会登记自己（改 owners.json、缺文件时建池与分片）。它碰过的文件按「命令前的字节」
	// 记进记账本：成功时照常提交（登记必须进仓），失败时由 RollbackPresync 一起还回去 ——
	// 否则一条失败的命令会把台账留在「已写未提交」，下一条写命令被写前 guard 拦死。
	// 登记是幂等的，还回去下次再登记，没有损失。
	// 快照范围取 scope（boot ∪ act）：过程文档被 SyncDown 跳过时不会产出 SyncEntry，
	// 只能在这里补字节，否则命令失败时 RollbackPresync 无内容可还。
	for _, rel := range scope.Files {
		path := filepath.Join(repo, core.ToRepoRel(rel))
		before, had, err := store.Snapshot(path)
		if err != nil {
			return 0, err
		}
		log.RecordPresync(path, before, had)
	}

	var value any
	if err := withAtom(repo, bootScope.Files, func() error {
		var bootErr error
		me, bootErr = actions.Bootstrap(repo, me)
		return bootErr
	}); err != nil {
		return 0, err
	}

	stepf("write")
	if err := withAtom(repo, actScope.Files, func() error {
		var runErr error
		value, runErr = spec.Run(repo, me, params)
		return runErr
	}); err != nil {
		return 0, err
	}

	if err := finalize(command, args, log, messageOf(value)); err != nil {
		if command == "new" {
			return 0, newCommitFailure(g, log, value, syncing, baseHead, err)
		}
		return 0, err
	}
	if err := renderOf(spec, value, args, args.JSON); err != nil {
		return 0, err
	}
	return ExitOK, nil
}

// newCommitFailure 处理 new 提交失败：
//   - 确属本轮新建（非 AlreadyDone）、同步已开启、且 HEAD 未前进 ⇒ 把已落盘的文件按字节还原、
//     删掉本轮新建的文件、清掉暂存区，再告诉调用方「已回滚、未生效、可原样重跑 new」；
//   - AlreadyDone / --no-sync / HEAD 已变化 / 回滚本身失败 ⇒ 不谎报已回滚，退回旧语义
//     （文件保留，回执带 --id 与原参数重跑，绝不裸跑 new）。
func newCommitFailure(g *GitRepo, log *store.WriteLog, value any, syncing bool, baseHead string, cause error) error {
	res, _ := value.(*actions.Result)
	tid := ""
	if res != nil {
		tid, _ = res.Payload["tid"].(string)
	}
	old := core.Failf("新建任务 %s 提交失败：重跑请带 --id %s 与原参数（含 --created），不要裸跑 new。\n%v", tid, tid, cause)
	if !syncing || res == nil || res.AlreadyDone {
		return old
	}
	if g.Head() != baseHead {
		return core.Failf("新建任务 %s 提交失败，且 HEAD 在提交期间已变化（可能是别的提交落地），不自动回滚：重跑请带 --id %s 与原参数（含 --created），不要裸跑 new。\n%v",
			tid, tid, cause)
	}
	// 先取提交集合再回滚（RollbackPresync 会清空 Presync，晚取会漏掉取最新刷过的文件）。
	commitSet := log.CommitSet()
	var problems []string
	if err := log.RollbackPresync(); err != nil {
		problems = append(problems, "还原台账文件失败："+err.Error())
	}
	if err := log.DiscardCreated(); err != nil {
		problems = append(problems, "删除新建文件失败："+err.Error())
	}
	rels := make([]string, 0, len(commitSet))
	for _, path := range commitSet {
		rel := filepath.ToSlash(relTo(g.Repo, path))
		if rel == "" || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") || rel == ".." {
			continue
		}
		rels = append(rels, rel)
	}
	if err := g.unstage(rels); err != nil {
		problems = append(problems, err.Error())
	}
	if len(problems) > 0 {
		return core.Failf("新建任务 %s 提交失败，回滚也没做干净（%s）：重跑请带 --id %s 与原参数（含 --created），不要裸跑 new。\n%v",
			tid, strings.Join(problems, "；"), tid, cause)
	}
	return core.Failf("新建任务 %s 提交失败，已回滚、本次未生效：可原样重跑 new（无需 --id）。\n%v", tid, cause)
}

// withAtom 拿锁 → 干活 → 放锁。失败也要放锁。
func withAtom(repo string, rels []string, fn func() error) error {
	unlock, err := actions.Atom(repo, rels...)
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
}

// finalize 提交 + 推送：要不要做只看记账本（与 already_done 无关，只有 --no-sync 才整段跳过）。
func finalize(command string, args *Args, log *store.WriteLog, message *string) error {
	if args.NoSync {
		if log.HasWrites() {
			// 以前这条路径一个字都不打，「已写未提交」就此静默腐烂
			notices.Note("提示：--no-sync 本次只写了本地文件、未签入 git（也未推送）。\n" +
				"  处理：确认后自行 git add ledger && git commit && git push；" +
				"留着不提交的话，下一条写命令会把这些本地改动按整个台账文件一起提交，留意别混入不想提交的内容。")
		}
		log.Clear()
		return nil
	}
	if !log.HasWrites() {
		log.Clear()
		return nil
	}
	g := &GitRepo{Repo: args.Repo}
	if !g.IsGitRepo() {
		// 没有 git 也能用：台账照写，只不做同步（2026-10-24 用户拍板）。
		notices.Note("提示：当前目录不是 git 仓库，台账只写了本地文件（未提交、未推送）。\n" +
			"  处理：想纳入版本管理就 git init；否则继续本地写也行 —— " +
			"多人各写各的，后写覆盖先写。")
		log.Clear()
		return nil
	}
	log.CommitStarted = true
	msg := fmt.Sprintf("chore(ledger): %s", command)
	if message != nil && *message != "" {
		msg = *message
	}
	stepf("commit")
	if err := g.Commit(log.CommitSet(), msg); err != nil {
		return err
	}
	stepf("push")
	g.Push(8, pushDeadline())
	log.Clear()
	return nil
}

func renderOf(spec actions.ActionSpec, value any, args *Args, asJSON bool) error {
	switch spec.Render {
	case "result":
		res, ok := value.(*actions.Result)
		if !ok {
			return core.Failf("内部错误：%s 的返回类型不是 Result", spec.Render)
		}
		RenderResult(res)
	case "result_json":
		res, ok := value.(*actions.Result)
		if !ok {
			return core.Failf("内部错误：%s 的返回类型不是 Result", spec.Render)
		}
		if asJSON {
			jsonOut(res.Payload)
		} else {
			RenderResult(res)
		}
	case "list_view":
		res, ok := value.(*actions.ListResult)
		if !ok {
			return core.Failf("内部错误：%s 的返回类型不是 ListResult", spec.Render)
		}
		RenderList(res, asJSON)
	case "stats_view":
		// stats 两条路（在办计数 / --trend 趋势）共用一个渲染名，按返回类型分
		switch res := value.(type) {
		case *actions.StatsResult:
			RenderStats(res, asJSON)
		case *actions.TrendResult:
			RenderTrend(res)
		default:
			return core.Failf("内部错误：%s 的返回类型不是 StatsResult / TrendResult", spec.Render)
		}
	case "owners_view":
		res, ok := value.(*actions.OwnersResult)
		if !ok {
			return core.Failf("内部错误：%s 的返回类型不是 OwnersResult", spec.Render)
		}
		RenderOwners(res, asJSON)
	case "show_view":
		res, ok := value.(*actions.ShowResult)
		if !ok {
			return core.Failf("内部错误：%s 的返回类型不是 ShowResult", spec.Render)
		}
		RenderShow(res, asJSON)
	case "history_view":
		res, ok := value.(*actions.HistoryResult)
		if !ok {
			return core.Failf("内部错误：%s 的返回类型不是 HistoryResult", spec.Render)
		}
		RenderHistory(res, args.HistoryQuery, asJSON)
	case "validate_view":
		res, ok := value.(*actions.ValidationReport)
		if !ok {
			return core.Failf("内部错误：%s 的返回类型不是 ValidationReport", spec.Render)
		}
		RenderValidate(res, asJSON)
	default:
		return core.Failf("内部错误：名册里的渲染函数 %q 没有实现", spec.Render)
	}
	return nil
}

func problemsOf(value any) bool {
	res, ok := value.(*actions.ValidationReport)
	return ok && len(res.Problems) > 0
}

func messageOf(value any) *string {
	if res, ok := value.(*actions.Result); ok {
		return res.Message
	}
	return nil
}

// paramsOf 按名册挑参数；**不许把整个 Args 透传进业务层**。
func paramsOf(command string, a *Args, repo string, me core.Identity) (actions.Params, error) {
	p := actions.Params{
		Title:      a.Title,
		Tid:        a.TID,
		ExplicitID: a.ExplicitID,
		Created:    a.Created,
		Category:   nonEmptyPtr(a.Category),
		Tags:       a.Tags,
		Mine:       a.Mine,
		Owner:      a.Owner,
		Release:    a.Release,
		Note:       a.Note,
		Summary:    a.Summary,
		Finished:   a.Finished,
		Cancel:     a.Cancel,
		Deep:       a.Deep,
		// forget 专用：界面逐本台账删自己时不清身份，留到最后 logout
		KeepIdentity: a.KeepIdentity,
		List:         a.Query,
		History:      a.HistoryQuery,
		Trend:        a.TrendQuery,
	}
	switch command {
	case "new":
		created := core.Now()
		if a.Created != "" {
			value, err := core.ToUTC(a.Created, "--created", "", "")
			if err != nil {
				return p, err
			}
			created = value
		}
		p.Created = created
		if p.Tid == "" {
			tasks, err := taskSnapshot(repo, me)
			if err != nil {
				return p, err
			}
			tid, err := core.MakeID(p.Title, tasks, created)
			if err != nil {
				return p, err
			}
			p.Tid = tid
		}
		p.Tags = nonNil(p.Tags)
	case "close":
		finished := core.Now()
		if a.Finished != "" {
			value, err := core.ToUTC(a.Finished, "--finished", "", "")
			if err != nil {
				return p, err
			}
			finished = value
		}
		p.Finished = finished
		p.Tags = nonNil(p.Tags)
	case "delete":
		// 删除时刻 = 执行时刻，不提供补录：删了就删了，不做历史时间伪造
		p.Finished = core.Now()
	}
	return p, nil
}

// taskSnapshot 建任务查重要用的在办任务快照（**锁外**只读，只用于生成不撞的号）。
func taskSnapshot(repo string, me core.Identity) (map[string]struct{}, error) {
	tasks := map[string]struct{}{}
	// 我的分片按名册登记的 file 找（可能不叫 sha256(uuid) 那个名字）
	for _, rel := range []string{core.PoolRel, actions.ShardRelOf(repo, me.UUID)} {
		all, err := store.NewTaskStore(repo, rel, nil).All()
		if err != nil {
			return nil, err
		}
		for tid := range all {
			tasks[tid] = struct{}{}
		}
	}
	return tasks, nil
}

// existingTask 显式 --id 指向的已落盘任务（公共池或我的分片）。只读，不写、不建文件。
func existingTask(repo string, me core.Identity, tid string) (map[string]any, bool) {
	for _, rel := range []string{core.PoolRel, actions.ShardRelOf(repo, me.UUID)} {
		task, ok, err := store.NewTaskStore(repo, rel, nil).Get(tid)
		if err != nil || !ok || task == nil {
			continue
		}
		return task, true
	}
	return nil, false
}

// lockParams 交给 LockScope 的参数（只给算锁集用得上的那几个键）。
func lockParams(p actions.Params) map[string]any {
	return map[string]any{
		"tid":      p.Tid,
		"created":  p.Created,
		"mine":     p.Mine,
		"finished": p.Finished,
	}
}

func nonNil(tags []string) []string {
	if tags == nil {
		return []string{}
	}
	return tags
}
