package shell

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cq-guojia/dsh-task-ledger/skill/src/internal/actions"
	"github.com/cq-guojia/dsh-task-ledger/skill/src/internal/core"
	"github.com/cq-guojia/dsh-task-ledger/skill/src/internal/notices"
)

// 全仓唯一跑 git 的地方。业务层、数据层、core 都不许碰 git（读身份归 env）。
//
// 四个动作之外没有别的入口：写前硬拦、取最新、提交、推送（被拒时 rebase 重试）。

const gitTimeout = 60 * time.Second

// SyncEntry 取最新刷过的文件 + 刷之前的字节（had=false 表示刷之前不存在）。
type SyncEntry struct {
	Path   string
	Before []byte
	Had    bool
}

// gitResult 一条 git 的返回码与输出。
type gitResult struct {
	Code   int
	Stdout string
	Stderr string
}

func (r gitResult) detail() string {
	if strings.TrimSpace(r.Stderr) != "" {
		return strings.TrimSpace(r.Stderr)
	}
	return strings.TrimSpace(r.Stdout)
}

// gitRun 跑一条 git。没装 git 不当崩溃：返回 127，由调用方按返回码处理。
//
// **超时也折成返回码 124**，不许抛出去：SyncDown 的 fetch 分支、Push 的重试、
// rebaseRetry 全按返回码判「远端不通」，抛异常会被 runner 兜底成「未预期错误」
// （退出码 3），把「拉取失败、按本地最新写」这条既定降级路径整条跳过。触发场景是
// 弱网 / 网络黑洞 / 代理挂住 —— 远端不立刻拒绝，fetch 一直挂到超时（2026-10-25 修）。
func gitRun(args ...string) gitResult {
	return gitRunEnv(os.Environ(), args...)
}

func gitRunEnv(env []string, args ...string) gitResult {
	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = env
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err == nil {
		return gitResult{Code: 0, Stdout: outBuf.String(), Stderr: errBuf.String()}
	}
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return gitResult{Code: 127, Stderr: "git: command not found"}
	}
	if ctx.Err() == context.DeadlineExceeded {
		return gitResult{Code: 124, Stderr: fmt.Sprintf("git: timed out after %ds", int(gitTimeout.Seconds()))}
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return gitResult{Code: exitErr.ExitCode(), Stdout: outBuf.String(), Stderr: errBuf.String()}
	}
	return gitResult{Code: 127, Stderr: err.Error()}
}

// GitRepo 一个仓库的 git 操作面。构造不跑 git，也不收 no-sync（调不调由 runner 定）。
type GitRepo struct {
	Repo          string
	upstream      string
	upstreamDone  bool
	isRepo        bool
	isRepoDone    bool
	reachable     bool
	reachableDone bool
	reachableRes  gitResult
}

// probeReachable 远端连不连得上：只读 ls-remote 探测，不写 FETCH_HEAD、不碰对象库。
// 结果按命令缓存 —— 守卫先跑过一次，SyncDown 再读缓存，既少一次判断，也保证两者依据一致；
// 真正的 fetch 交给写阶段的 SyncDown。
func (g *GitRepo) probeReachable() (bool, gitResult) {
	if !g.reachableDone {
		res := g.read("ls-remote", "--quiet")
		g.reachable = res.Code == 0
		g.reachableRes = res
		g.reachableDone = true
	}
	return g.reachable, g.reachableRes
}

// Reachable 远端连不连得上（只读探测，不产生 git 写入）。
func (g *GitRepo) Reachable() bool {
	ok, _ := g.probeReachable()
	return ok
}

func (g *GitRepo) run(args ...string) gitResult {
	return gitRun(append([]string{"-C", g.Repo}, args...)...)
}

// read 只读 git 调用：GIT_OPTIONAL_LOCKS=0 不让 status/diff 刷索引，-c gc.auto=0 不触发自动 gc 写对象库。
// 读阶段（写前 guard / 探测）一律走它，受限沙箱里不会因为无关写锁被拦住。
func (g *GitRepo) read(args ...string) gitResult {
	env := append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	return gitRunEnv(env, append([]string{"-C", g.Repo, "-c", "gc.auto=0"}, args...)...)
}

// fetchQuiet 写阶段同步用的 fetch（更新远端跟踪分支，供 merge --ff-only / rebase 用）。
func (g *GitRepo) fetchQuiet() gitResult {
	return g.run("fetch", "--quiet")
}

// IsGitRepo 所在目录是不是一个 git 仓库（工作树内）。
// 不是 ⇒ 同步整体跳过、台账照写（2026-10-24 用户拍板：没有 git 也必须能用）。
func (g *GitRepo) IsGitRepo() bool {
	if !g.isRepoDone {
		res := g.read("rev-parse", "--is-inside-work-tree")
		g.isRepo = res.Code == 0 && strings.TrimSpace(res.Stdout) == "true"
		g.isRepoDone = true
	}
	return g.isRepo
}

// ProbeWritable 写前提交能力预检：在整命令锁下试建再删自己的 <gitdir>/index.lock。
//
// 调用点在 runner 进入任何台账写入之前。受限沙箱 / 只读挂载 / 权限不足时这里直接失败，
// 零文件写入、零残留 —— 不会先落一篇孤儿过程文档，再把「提交失败」丢给平台重试。
// 已存在 index.lock（EEXIST）不是自己建的，绝不删，直接报索引被锁交人工。
func (g *GitRepo) ProbeWritable() error {
	if !g.IsGitRepo() {
		return nil
	}
	res := g.read("rev-parse", "--git-path", "index.lock")
	if res.Code != 0 || strings.TrimSpace(res.Stdout) == "" {
		return nil
	}
	lockPath := strings.TrimSpace(res.Stdout)
	if !filepath.IsAbs(lockPath) {
		lockPath = filepath.Join(g.Repo, lockPath)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return core.Failf("Git 索引被锁（%s 已存在），本次未写任何台账文件、未建任务。\n"+
				"  处理：多半是上次 git 异常退出残留的锁（不是本次改动出错）。确认没有别的 git / 编辑器在操作这个仓库后，"+
				"删掉这个文件再重跑；脚本不会替你删锁。", lockPath)
		}
		return core.Failf("本地 git 目录不可写，本次未写任何台账文件、未建任务：\n"+
			"  试建 %s 失败：%v\n"+
			"  处理：这通常是受限沙箱 / 只读挂载 / 权限问题（不是网络也不是台账冲突）；"+
			"换到可写环境，或先解决 .git 目录写权限再重跑。", lockPath, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(lockPath)
		return core.Failf("写前预检清理 %s 失败：%v\n  处理：先手动删掉这个残留的 index.lock 再重跑。", lockPath, err)
	}
	if err := os.Remove(lockPath); err != nil && !os.IsNotExist(err) {
		return core.Failf("写前预检清理 %s 失败：%v\n  处理：先手动删掉这个残留的 index.lock 再重跑。", lockPath, err)
	}
	return nil
}

// Head 当前 HEAD 提交号；还没有提交（unborn HEAD）或不是仓库返回空串。
func (g *GitRepo) Head() string {
	res := g.read("rev-parse", "--verify", "HEAD")
	if res.Code != 0 {
		return ""
	}
	return strings.TrimSpace(res.Stdout)
}

// Upstream 上游分支（@{u}）；没有就空串（此时同步整体静默跳过）。
func (g *GitRepo) Upstream() string {
	if !g.upstreamDone {
		res := g.read("rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}")
		if res.Code == 0 {
			g.upstream = strings.TrimSpace(res.Stdout)
		}
		g.upstreamDone = true
	}
	return g.upstream
}

// state rebase / merge 中间态（返回说明文字），正常返回空串。
func (g *GitRepo) state() string {
	root := g.read("rev-parse", "--show-toplevel")
	if root.Code != 0 {
		return ""
	}
	gitDir := filepath.Join(strings.TrimSpace(root.Stdout), ".git")
	for _, item := range []struct{ name, hint string }{
		{"rebase-merge", "rebase 交互待办"},
		{"rebase-apply", "rebase 正在应用"},
		{"MERGE_HEAD", "merge 未结束"},
	} {
		if _, err := os.Stat(filepath.Join(gitDir, item.name)); err == nil {
			return item.hint
		}
	}
	return ""
}

func (g *GitRepo) dirty(rels []string) []string {
	return g.lines(append([]string{"status", "--porcelain", "--"}, rels...)...)
}

func (g *GitRepo) unpushed(rels []string) []string {
	upstream := g.Upstream()
	if upstream == "" {
		return nil
	}
	return g.lines(append([]string{"log", upstream + "..HEAD", "--oneline", "--"}, rels...)...)
}

// lines 跑一条只读 git，按行取非空输出；失败当没有。
func (g *GitRepo) lines(args ...string) []string {
	res := g.read(args...)
	if res.Code != 0 {
		return nil
	}
	var out []string
	for _, line := range strings.Split(res.Stdout, "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

// CheckRepoState 中间态 ⇒ 业务错误。这是**全局前提**，必须早于任何读台账的动作。
//
// 冲突标记下的台账不是合法 JSON，PresyncScope / paramsOf 一读就炸，
// 命令会以「未预期错误」（退出码 3）崩掉，而不是给人话。
func (g *GitRepo) CheckRepoState() error {
	if state := g.state(); state != "" {
		return core.Failf("仓库处于中间态（%s）：先跑 git status 看提示，"+
			"完成或中止它（git rebase --abort / git merge --abort）再跑本命令。", state)
	}
	return nil
}

// GuardBeforeWrite 写前两查：仓库处于 rebase / merge 中间态 ⇒ 业务错误；
// 本地有未推送的台账提交 ⇒ 先自动推一次，推不干净才报错。
// 未提交改动与未入库同名文件不再硬拦，留给 SyncDown 跳过取最新、推送阶段按任务号合并。
// 在 SyncDown 之前调。
func (g *GitRepo) GuardBeforeWrite(scope actions.Scope) error {
	rels := g.rels(scope)
	if len(rels) == 0 {
		return nil
	}
	if g.Upstream() == "" {
		// 没有上游：不存在"远端内容会盖掉本地"这回事，未提交 / 未入库都不拦
		return nil
	}
	if err := g.CheckRepoState(); err != nil {
		return err
	}
	// 远端连不上（离线）⇒ 本次不会 checkout 远端版本，也就不存在「远端盖掉本地」；
	// 这时再拦住并要求 git push，只会让人在恢复联网前一条都写不了。
	// 但本地 .git 不可写（受限沙箱 / 只读挂载）绝不能当离线放行：那是写不进去，不是连不上。
	if ok, res := g.probeReachable(); !ok {
		if localGitBlocked(res.detail()) {
			return localGitBlockedFail(res.detail())
		}
		notices.Note("提示：远端连不上（离线），本次只写本地台账，未推送的提交会在联网后按冲突合并处理。")
		return nil
	}
	// 在线 + 本地有未推送的台账提交 ⇒ 不拦人，先自动推一次（走 Push 的 rebase
	// + 按任务号语义合并，见 merge.go）。只有真同任务冲突时才报错交人工 ——
	// 手工 git push 会绕开脚本的语义合并（gitops.go:393-395 自己写明只在自动重试时发生）。
	if unpushed := g.unpushed(rels); len(unpushed) > 0 {
		g.Push(3, time.Now().Add(20*time.Second))
		if still := g.unpushed(rels); len(still) > 0 {
			return core.Failf("本地有未推送的台账提交，自动推送没推干净：\n  %s\n"+
				"  处理：手动跑 git pull --rebase && git push（冲突自己解）；或者加 --no-sync 只写本地。",
				strings.Join(head(still, 10), "\n  "))
		}
	}
	// 「本地有未提交改动 / 有未入库的新文件」不再硬拦：
	// 交给 SyncDown 逐文件跳过取最新 —— 签出的东西不覆盖，冲突留到推送阶段按任务号合并。
	return nil
}

// SyncDown 取最新：先整体快进，再按这个动作要碰的文件逐个刷（连"刷之前"的字节一起返回）。
//
// 快进是必须的：只刷工作树的话，「远端新增的内容」会被本次提交原样重放一遍，
// 推送必被拒、rebase 必冲突（2026-10-21 实测）。快进不了（工作树有未提交改动）
// 才退回逐个刷。
//
// 任何本地脏文件（含 worklog）都跳过，不 stash、不覆盖：本地改动留在原地，
// 远端差异留到推送阶段由 rebase 的 worklog 感知合并处理（见 MergeWorklog）。
// 这里绝不动 stash —— 曾经用 `stash push -- <rel>` / 裸 `stash pop` 叠回，
// stash 返回码被忽略、陈旧 stash 会被误弹，把「没冲突」报成冲突。
func (g *GitRepo) SyncDown(scope actions.Scope) ([]SyncEntry, error) {
	upstream := g.Upstream()
	if upstream == "" {
		return nil, nil
	}
	rels := g.rels(scope)
	if ok, res := g.probeReachable(); !ok {
		// 远端连不上（离线 / 没网）：不中止 —— 台账照样写，只是这次拿不到远端最新。
		// 但本地 .git 不可写不是离线，必须在写任何台账文件前中止。
		if localGitBlocked(res.detail()) {
			return nil, localGitBlockedFail(res.detail())
		}
		// 提示必须给，否则用户以为同步过了（2026-10-21 红队结论）。
		notices.Note("提示：写前拉取失败（远端连不上），本次按本地最新内容写；" +
			"推送也可能失败，留意稍后的提示。")
		return nil, nil
	}
	if fetch := g.fetchQuiet(); fetch.Code != 0 {
		if localGitBlocked(fetch.detail()) {
			return nil, localGitBlockedFail(fetch.detail())
		}
		notices.Note("提示：写前拉取失败（远端连不上），本次按本地最新内容写；" +
			"推送也可能失败，留意稍后的提示。")
		return nil, nil
	}
	ahead, behind := g.revCount(upstream+"..HEAD"), g.revCount("HEAD.."+upstream)
	if ahead == 0 && behind > 0 {
		// 写前 guard 已经保证本地没有未推送的台账提交 ⇒ 落后就只是"慢了一步"，快进安全
		ff := g.run("merge", "--ff-only", "-q", upstream)
		if ff.Code == 0 {
			notices.Note(fmt.Sprintf("提示：写前把本地快进到 %s（%d 个提交，仅 fast-forward）。", upstream, behind))
		} else {
			// 工作树有未提交改动（手写的 worklog / 用户自己的代码）：ff 必然失败
			notices.Note(fmt.Sprintf("提示：写前快进到 %s 没成功（工作树有未提交改动），"+
				"改为只刷新本次要写的台账文件。", upstream))
		}
	}
	var out []SyncEntry
	// 本地状态一次 git 调用摸清，别在循环里逐文件起子进程
	// （每个文件一次 status + 一次 log 会把台账操作拖成几十次 git，明显卡顿）。
	dirtySet := map[string]bool{}
	for _, line := range g.dirty(rels) {
		dirtySet[porcelainPath(line)] = true
	}
	aheadSet := map[string]bool{}
	for _, line := range g.lines(append([]string{"diff", "--name-only", upstream + "...HEAD", "--"}, rels...)...) {
		aheadSet[unquoteGitPath(line)] = true
	}
	trackedSet := map[string]bool{}
	for _, line := range g.lines(append([]string{"ls-files", "--"}, rels...)...) {
		trackedSet[unquoteGitPath(line)] = true
	}
	for _, path := range g.paths(scope) {
		rel := relTo(g.Repo, path)
		if exists := g.read("cat-file", "-e", upstream+":"+rel); exists.Code != 0 {
			continue // 上游还没有这个文件：本地留着，不覆盖也不报错
		}
		// 本地在这一条路径上有「我的东西」⇒ 本次不取最新，保住本地内容：
		//   - 已提交未推送：checkout 会把已提交的内容回退；
		//   - 还没入库的新文件：覆盖后没有副本；
		//   - 有未提交改动（含手写 worklog）：保留本地版本，冲突留到 push 时按语义合。
		// 这里不再 stash：用户自己的 stash 栈必须原封不动，脏文件也不能被静默覆盖。
		if aheadSet[rel] || !trackedSet[rel] || dirtySet[rel] {
			notices.Note("提示：" + rel + " 本地有改动（或本地领先上游），本次跳过取最新，按本地内容改；" +
				"远端差异会在推送时按文件内容合并（worklog 表头/正文逐行合，不 stash）。")
			continue
		}
		// 「刷之前」的字节先记：命令失败时要能原样放回
		before := readMaybe(path)
		entry := SyncEntry{Path: path, Before: before, Had: before != nil}
		if proc := g.run("checkout", upstream, "--", rel); proc.Code != 0 {
			continue
		}
		// checkout 会把上游版本一并写进索引；失败回滚只按字节还原工作树，
		// 索引里那份脏会让下一条写命令被写前 guard 拦死 ⇒ 取完立刻把索引还原到 HEAD
		// （只动这一个路径，用户自己暂存的别的东西不受影响）。
		g.run("reset", "--quiet", "--", rel)
		if changedBytes(path, before) {
			out = append(out, entry)
		}
	}
	return out, nil
}

// revCount 数提交个数；数不出来返回 -1（按"可能有"处理，宁可不动）。
func (g *GitRepo) revCount(spec string) int {
	res := g.read("rev-list", "--count", spec)
	n, err := strconv.Atoi(strings.TrimSpace(res.Stdout))
	if err != nil {
		return -1
	}
	return n
}

func (g *GitRepo) isDirty(rel string) bool {
	res := g.read("status", "--porcelain", "--", rel)
	return strings.TrimSpace(res.Stdout) != ""
}

// localGitBlocked 判断 git 失败是不是「本地 .git 写不进去」（受限沙箱 / 只读挂载 / 权限），
// 与「远端连不上」严格区分：前者绝不能降级离线继续写台账，必须在写任何台账文件前中止。
func localGitBlocked(detail string) bool {
	return strings.Contains(detail, "Permission denied") ||
		strings.Contains(detail, "Read-only file system") ||
		strings.Contains(detail, "Operation not permitted") ||
		strings.Contains(detail, "Unable to create")
}

func localGitBlockedFail(detail string) error {
	hint := "先确认 .git 目录可写（或换到可写环境）再重跑"
	if strings.Contains(detail, "index.lock") && strings.Contains(detail, "File exists") {
		hint = "确认没有别的 git / 编辑器在操作这个仓库后，删掉仓库里的 .git/index.lock 再重跑"
	}
	return core.Failf("本地 git 目录不可写，本次未写任何台账文件、未建任务：\n"+
		"  git 报错：%s\n"+
		"  处理：%s；这是本地权限 / 受限环境问题，不是远端离线，也没有留在「已写未提交」。", detail, hint)
}

// stageFail 把写索引阶段（add / rm --cached / commit）的失败翻成两句：
//   - 第一行是给 toast 看的人话结论。核心只取 reason 第一行、抽掉路径再截 24 字（见
//     session-job.store.ts 的 shortenReason），所以第一行必须自解释、不露 git 英文原文，
//     否则就成了「gitadd失败：fatal:Unabletoc…」这种莫名其妙的串。
//   - 第二行起才是 git 原话 + 处理指引，全文保留在 TaskRecord.reason 里供排查。
//
// index.lock 是最常见且能给出确定指引的一种，单独点名：它多半是上次 git 异常退出留下的
// 残留锁，不是本次改动出错。这里只写清楚的手动处理步骤，绝不自动删锁——无法在删之前
// 确认没有别的进程（含其它机器经共享目录）正持有活锁，误删会损坏索引。
func stageFail(op string, r gitResult) string {
	detail := r.detail()
	if strings.Contains(detail, "index.lock") && strings.Contains(detail, "File exists") {
		return fmt.Sprintf("Git 索引被锁，改动没丢、提交未完成\n"+
			"  git 报错：%s\n"+
			"  处理：多半是上次 git 异常退出残留的 .git/index.lock（不是本次改动出错）。"+
			"确认没有别的 git / 编辑器在操作这个仓库后，删掉仓库里的 .git/index.lock，再重跑本任务即可；"+
			"文件都在磁盘上，没有丢。", detail)
	}
	if localGitBlocked(detail) {
		return fmt.Sprintf("本地 git 目录不可写，改动没丢、提交未完成\n"+
			"  git 报错：%s\n"+
			"  处理：这是权限 / 只读挂载 / 受限环境限制，不是钩子或冲突（如受限沙箱里 .git 不可写）。"+
			"换到可写 .git 的环境，或先解决目录写权限再重跑；文件都在磁盘上，没有丢。", detail)
	}
	return fmt.Sprintf("git %s 失败，改动没丢、提交未完成\n"+
		"  git 报错：%s\n"+
		"  处理：按 git 报错处理（常见：钩子 / 权限 / 磁盘空间）后重跑；文件都在磁盘上，没有丢。", op, detail)
}

// isTaskStoreRel 是不是任务表文件（公共池或某人的分片），相对 repo 的路径。
func isTaskStoreRel(rel string) bool {
	rel = filepath.ToSlash(rel)
	return rel == core.LedgerDir+"/"+core.PoolRel ||
		strings.HasPrefix(rel, core.LedgerDir+"/"+core.OwnersDir+"/")
}

// taskWorklogs 从任务表 JSON 里抽出「任务号 → worklog（相对 ledger/）」。
// 不是任务表形状（没有 tasks 对象）或 JSON 读不了 ⇒ 返回空表，不替业务判坏数据。
func taskWorklogs(data []byte) map[string]string {
	trimmed := bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	var doc map[string]any
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return nil
	}
	rows, ok := doc["tasks"].(map[string]any)
	if !ok {
		return nil
	}
	out := map[string]string{}
	for tid, row := range rows {
		obj, ok := row.(map[string]any)
		if !ok {
			continue
		}
		if wl, ok := obj["worklog"].(string); ok && wl != "" {
			out[tid] = wl
		}
	}
	return out
}

// worklogRepoRel 把任务行里的 worklog（相对 ledger/）转成安全的相对 repo 路径。
// 只接受落在 worklog/ 下的相对路径，拒绝绝对路径与 .. 穿越（脏数据不许借护栏碰仓库外文件）。
func worklogRepoRel(worklog string) (string, bool) {
	cleaned := filepath.ToSlash(filepath.Clean(filepath.FromSlash(worklog)))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", false
	}
	if !strings.HasPrefix(cleaned, core.WorklogDir+"/") {
		return "", false
	}
	return filepath.ToSlash(core.ToRepoRel(cleaned)), true
}

// ensureWorklogRefs 提交前引用一致性护栏：本次相对 HEAD 新增 / 改了 worklog 指向的任务行，
// 其过程文档必须已在 HEAD 跟踪或随本次一起提交，绝不提交「有任务行、没文档」的悬空引用。
// 文档在磁盘上、漏在提交集合外 ⇒ 补进本次提交；连磁盘上都没有 ⇒ 拒绝提交交人工确认。
func (g *GitRepo) ensureWorklogRefs(rels []string) ([]string, error) {
	inSet := map[string]bool{}
	for _, rel := range rels {
		inSet[filepath.ToSlash(rel)] = true
	}
	var extra []string
	for _, rel := range rels {
		rel = filepath.ToSlash(rel)
		if !isTaskStoreRel(rel) {
			continue
		}
		diskPath := filepath.Join(g.Repo, filepath.FromSlash(rel))
		raw, err := os.ReadFile(diskPath)
		if err != nil {
			continue // 没落盘（删除了该表）：没有新增引用可查
		}
		want := taskWorklogs(raw)
		if len(want) == 0 {
			continue
		}
		headLogs := map[string]string{}
		if res := g.read("show", "HEAD:"+rel); res.Code == 0 {
			headLogs = taskWorklogs([]byte(res.Stdout))
		}
		for tid, worklog := range want {
			if prev, existed := headLogs[tid]; existed && prev == worklog {
				continue // 这条引用在 HEAD 里已经存在，不是本次新增 / 改指向
			}
			wlRel, ok := worklogRepoRel(worklog)
			if !ok {
				return nil, core.Failf("提交被拦：任务 %s 的 worklog 指向不合法（%q），拒绝提交。\n"+
					"  处理：先跑 validate 看台账是不是坏了，按提示用 git 恢复或人工修正后再重试。", tid, worklog)
			}
			if res := g.read("cat-file", "-e", "HEAD:"+wlRel); res.Code == 0 {
				continue // 文档已在 HEAD 跟踪
			}
			if inSet[wlRel] {
				if _, statErr := os.Stat(filepath.Join(g.Repo, filepath.FromSlash(wlRel))); statErr != nil {
					return nil, core.Failf("提交被拦：任务 %s 引用了过程文档 %s，该文件在提交集合里却不存在磁盘上。\n"+
						"  处理：先确认 / 恢复这篇过程文档再重跑；不要提交指向空链接的任务行。", tid, worklog)
				}
				continue
			}
			wlPath := filepath.Join(g.Repo, filepath.FromSlash(wlRel))
			if _, statErr := os.Stat(wlPath); statErr != nil {
				return nil, core.Failf("提交被拦：任务 %s 引用了过程文档 %s，但该文件既不在 HEAD 跟踪、也不在磁盘上。\n"+
					"  处理：先确认 / 恢复这篇过程文档再重跑（别手工改台账 JSON）；确认不要才走 delete。", tid, worklog)
			}
			// 文档已落盘（上次残留的孤儿 / 没进提交集合）：补进本次提交，引用与文档同提交。
			inSet[wlRel] = true
			extra = append(extra, wlRel)
		}
	}
	return append(append([]string{}, rels...), extra...), nil
}

// unstage 把本次可能暂存过的路径还原到 HEAD（新文件即移出索引）。
// git reset 本身失败（如 .git 不可写）时回读 diff --cached：确认确实没有暂存残留才算成功。
func (g *GitRepo) unstage(rels []string) error {
	if len(rels) == 0 {
		return nil
	}
	res := g.run(append([]string{"reset", "--quiet", "--"}, rels...)...)
	if res.Code == 0 {
		return nil
	}
	diff := g.read(append([]string{"diff", "--cached", "--name-only", "--"}, rels...)...)
	if diff.Code == 0 && strings.TrimSpace(diff.Stdout) == "" {
		return nil
	}
	return core.Failf("清理暂存区失败：%s", res.detail())
}

// Commit 只提交台账那几个文件（不带 pathspec 会把用户自己暂存的别的东西一起卷进来）。
func (g *GitRepo) Commit(files []string, message string) error {
	rels := make([]string, 0, len(files))
	for _, file := range files {
		rels = append(rels, relTo(g.Repo, file))
	}
	if len(rels) == 0 {
		return nil
	}
	var err error
	rels, err = g.ensureWorklogRefs(rels)
	if err != nil {
		return err
	}
	// 被删掉的文件不能进 add 的 pathspec（git 会报 "did not match any files"）；
	// 从未被跟踪又已经不在磁盘上的，更是无事可做。按「索引里有没有」分成三拨：
	//   stage   = 还在磁盘上（新文件或改动）→ git add
	//   removed = 索引里有、磁盘上没了 → git rm --cached 记下删除
	//   skip    = 索引里没有、磁盘上也没有 → 跳过（无改动可提交）
	indexed := map[string]bool{}
	for _, line := range g.lines(append([]string{"ls-files", "--"}, rels...)...) {
		indexed[unquoteGitPath(line)] = true
	}
	stage := make([]string, 0, len(rels))
	removed := make([]string, 0, len(rels))
	for _, rel := range rels {
		_, statErr := os.Stat(filepath.Join(g.Repo, rel))
		switch {
		case statErr == nil:
			stage = append(stage, rel)
		case indexed[rel]:
			removed = append(removed, rel)
		}
	}
	if len(stage) > 0 {
		if add := g.run(append([]string{"add", "--"}, stage...)...); add.Code != 0 {
			return core.Failf("%s", stageFail("add", add))
		}
	}
	if len(removed) > 0 {
		if rm := g.run(append([]string{"rm", "--cached", "--quiet", "--ignore-unmatch", "--"}, removed...)...); rm.Code != 0 {
			return core.Failf("%s", stageFail("rm", rm))
		}
	}
	touched := append(append([]string{}, stage...), removed...)
	if len(touched) == 0 {
		return nil
	}
	// 改哪个提交哪个：取最新会刷一整片文件，内容没变的不能跟着进本次提交。
	// **--relative 不能少**：diff 默认按「相对仓库根」输出，而这里的 git 都在工作区目录里跑
	// （pathspec 相对当前目录）。台账放在别人仓库的子目录下时（如 /workspace/Explore），
	// 输出会是 Explore/ledger/owners.json，拿它当 pathspec 就变成 Explore/Explore/… ⇒
	// commit 报 "did not match any file(s) known to git"。--relative 把它拉回当前目录口径。
	changed := make([]string, 0, len(touched))
	for _, line := range g.lines(append([]string{"diff", "--cached", "--relative", "--name-only", "--"}, touched...)...) {
		changed = append(changed, unquoteGitPath(line))
	}
	if len(changed) == 0 {
		return nil
	}
	commit := g.run(append([]string{"commit", "--no-verify", "-m", message, "--"}, changed...)...)
	if commit.Code != 0 {
		return core.Failf("%s", stageFail("commit", commit))
	}
	return nil
}

// Push 推送；被拒（远端有新提交）就 rebase 后重试，循环到成功或遇到真冲突。
//
// 跨 clone 并发推同一 origin 时，单次「rebase + 再 push」会被别的 clone 在空档里
// 又推一次击穿——留下未推送提交、后续写命令被 guard 拦掉、雪崩式拖垮同 clone 写入。
// 所以改成有上限的 rebase+push 循环：每轮都 fetch 最新 origin 再 rebase，把别人的新
// 推送吸收掉，直到真正推上去；只有遇到「无上游 / 本地混了非台账提交 / 真冲突（已留标记）
// / 次数耗尽或超时」才停，绝不静默丢数据。
//
// **任何失败都只提示、不抛**：提交已经落下去了，抛业务错误会让 runner 走失败收尾，
// 把已提交的内容从工作树里抹掉，那才是真丢数据。git 的原话必须带出去。
func (g *GitRepo) Push(maxAttempts int, deadline time.Time) {
	lastReason := ""
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if !time.Now().Before(deadline) {
			break
		}
		push := g.run("push")
		lastReason = push.detail()
		if push.Code == 0 {
			return
		}
		if g.Upstream() == "" {
			notices.Note(fmt.Sprintf("提示：没有上游分支，本地提交已保留、未推送：%s\n"+
				"  处理：给分支设上游（git push -u origin <分支>）后重跑即可推走。", lastReason))
			return
		}
		if g.hasForeignCommits() {
			titles := g.foreignTitles()
			detail := ""
			if len(titles) > 0 {
				detail = "：" + strings.Join(head(titles, 5), "；")
			}
			notices.Note(fmt.Sprintf("提示：推送被拒（远端有新提交）：%s\n"+
				"且本地还有你自己的提交%s ⇒ 不自动 rebase（那会改写提交号）。"+
				"手动跑 git pull --rebase && git push 即可；重推时它们会被一并推上去，请自行确认。\n"+
				"  本次台账改动已提交在本地，不会丢。", lastReason, detail))
			return
		}
		if !g.rebaseRetry() {
			// 真冲突已留标记（或 fetch 失败）：交给人工，不再重试
			return
		}
		// rebase 成功 ⇒ 循环再 push（已基于最新 origin）
	}
	notices.Note(fmt.Sprintf("提示：推送多次被拒，本次台账改动已提交在本地、未推送：%s\n"+
		"  处理：手动 git pull --rebase && git push（冲突自己解；"+
		"脚本的「按任务号合并」只在它自动重试时发生）。", lastReason))
}

// rebaseRetry 重放本机的台账提交；撞冲突时按语义接管（不同任务自动合、同任务留标记）。
//
// --autostash：把工作树里用户未提交的改动临时收走，rebase 完自动放回 ——
// 不这样做，只要仓库里有一处未提交改动，自动合并就永久失效。
func (g *GitRepo) rebaseRetry() bool {
	if fetch := g.fetchQuiet(); fetch.Code != 0 {
		return false // 离线 / 凭据过期：不自动合并，由 Push 的提示说明
	}
	rebase := g.run("rebase", "--autostash", "@{upstream}")
	if rebase.Code == 0 {
		// rebase 本身成功，冲突只可能来自 autostash 放回：文件带着 <<<<<<< 标记，
		// 不点名就会有人把冲突标记当成品提交上去。
		if conflicted := g.conflicts(); len(conflicted) > 0 {
			notices.Note("提示：rebase 成功，但把你的未提交改动放回工作树时冲突了 —— " +
				"这些文件现在带着 `<<<<<<<` 标记，别当成品提交：\n  " +
				strings.Join(conflicted, "\n  ") +
				"\n  改动同时还在 stash 里（git stash list）；解完冲突、" +
				"确认内容没错再 git stash drop。")
		}
		return true
	}
	return g.ResolveConflicts()
}

// ResolveConflicts 接管 rebase 冲突。返回 false 时要么已 abort（干净失败），要么留着标记等人。
func (g *GitRepo) ResolveConflicts() bool {
	conflicts := g.conflicts()
	if len(conflicts) == 0 {
		g.abortRebase()
		return false
	}
	type triple struct{ Base, Ours, Theirs string }
	stages := map[string]triple{}
	for _, rel := range conflicts {
		base, _ := g.stage(rel, 1)
		ours, oursOK := g.stage(rel, 2)
		theirs, theirsOK := g.stage(rel, 3)
		if !oursOK || !theirsOK {
			g.abortRebase() // 拿不到三路内容：交给人工
			return false
		}
		stages[rel] = triple{Base: base, Ours: ours, Theirs: theirs}
	}
	for rel := range stages {
		if !Owns(rel) {
			// 混进业务文件：整体退回原路径，不由脚本代劳
			g.abortRebase()
			return false
		}
	}

	var notes, hard []string
	for rel, stage := range stages {
		if IsAppendOnly(rel) {
			var text string
			var hardMerge bool
			if isWorklogPath(rel) {
				// 过程文档的表头按 key 在固定位置合、正文按行合：不能像 history
				// 那样只把两边新增的行追加到 EOF，那会把 Status / Sealed 重复堆在末尾。
				text, hardMerge = MergeWorklog(stage.Base, stage.Ours, stage.Theirs)
			} else {
				text = UnionMerge(stage.Base, stage.Ours, stage.Theirs)
			}
			if !ResolveLedgerConflict(filepath.Join(g.Repo, rel), text) {
				g.abortRebase()
				return false
			}
			note := RenderConflictText(rel, stage.Base, stage.Ours, stage.Theirs)
			if hardMerge {
				note = rel + "：两边都改过同一处（表头或正文），已标出冲突（左侧远端、右侧本地），需要人工定稿。"
				hard = append(hard, rel)
			}
			notes = append(notes, note)
			continue
		}
		text, marked, ok := ConflictMarked(rel, stage.Base, stage.Ours, stage.Theirs)
		if !ok {
			g.abortRebase()
			return false
		}
		if !ResolveLedgerConflict(filepath.Join(g.Repo, rel), text) {
			g.abortRebase()
			return false
		}
		notes = append(notes, RenderConflictText(rel, stage.Base, stage.Ours, stage.Theirs))
		hard = append(hard, marked...)
	}

	if len(hard) > 0 {
		// 同一处被两边改：不替用户选，标记留着让人定，rebase 留在原地好继续
		notices.Note("提示：推送被拒后 rebase 撞上冲突，台账里有文件被两边同时改过，" +
			"已逐处标出冲突（标记里左边是远端、右边是本机），没有替你选任何一个。\n  " +
			strings.Join(hard, "\n  ") +
			"\n  处理：编辑该文件保留你要的版本 → git add → git rebase --continue；" +
			"不想合就 git rebase --abort 回到写之前。\n" +
			"  你的台账改动已提交在本地，不会丢。\n  " + strings.Join(notes, "\n  "))
		return false
	}

	add := g.run(append([]string{"add", "--"}, conflicts...)...)
	cont := g.run("-c", "core.editor=true", "rebase", "--continue")
	if add.Code != 0 || cont.Code != 0 {
		g.abortRebase()
		return false
	}
	notices.Note("提示：推送被拒后 rebase 撞上冲突，已按任务号对账合并" +
		"（不同任务互不影响，追加式正文一行没丢）：\n  " + strings.Join(notes, "\n  "))
	return true
}

// abortRebase 干净失败：退回 rebase 之前，绝不把仓库留在中间态。
func (g *GitRepo) abortRebase() {
	abort := g.run("rebase", "--abort")
	if abort.Code != 0 {
		// abort 也失败：仓库真的停在中间态，必须把真实状态原样交出去。
		// 谎称「已回滚」最坏 —— 那时台账文件可能带着冲突标记，继续写会全盘读坏。
		status := g.read("status", "--short", "--branch")
		notices.Note("错误：自动 rebase 后回滚也失败了，仓库可能停在 rebase 中间态。" +
			"在收拾干净之前不要再跑台账命令。\n" +
			"  当前状态：" + strings.TrimSpace(status.Stdout) + "\n" +
			"  处理：在仓库根执行 git rebase --abort；仍失败就先 git status " +
			"看清残留文件（必要时删掉 .git/rebase-merge 或 .git/rebase-apply）再重试。")
	}
}

// hasForeignCommits 上游之上是否还有**非台账**的本地提交（有就不自动 rebase）。
func (g *GitRepo) hasForeignCommits() bool {
	upstream := g.Upstream()
	if upstream == "" {
		return true
	}
	total := len(g.lines("log", upstream+"..HEAD", "--oneline"))
	ours := len(g.lines("log", upstream+"..HEAD", "--oneline", "--", "ledger"))
	return total > ours
}

// foreignTitles 上游之上、且不碰 ledger/ 的本地提交标题（提示里点名用）。
func (g *GitRepo) foreignTitles() []string {
	upstream := g.Upstream()
	if upstream == "" {
		return nil
	}
	return g.lines("log", upstream+"..HEAD", "--format=%s", "--", ".", ":!ledger")
}

// stage 取 rebase 冲突的三路内容（:1 base / :2 ours / :3 theirs）。
func (g *GitRepo) stage(rel string, stage int) (string, bool) {
	res := g.read("show", fmt.Sprintf(":%d:%s", stage, rel))
	if res.Code != 0 {
		return "", false
	}
	return res.Stdout, true
}

// conflicts 冲突文件列表。
// `-z`：非 ASCII 路径不做引号 / 八进制转义。中文任务名的过程文档一抓一个准，
// 不加 -z 时拿到的路径带引号，git show :1:<path> 取不到内容、owns() 也判否，
// 冲突接管会整个放弃（2026-10-23 场景测试抓到的真 bug）。
func (g *GitRepo) conflicts() []string {
	res := g.read("diff", "--name-only", "--diff-filter=U", "-z")
	if res.Code != 0 {
		return nil
	}
	var out []string
	for _, rel := range strings.Split(res.Stdout, "\x00") {
		if rel != "" {
			out = append(out, rel)
		}
	}
	return out
}

// porcelainPath `git status --porcelain` 的一行 → 路径（去掉状态位、剥引号、还原非 ASCII 转义）。
func porcelainPath(line string) string {
	if len(line) < 3 {
		return strings.TrimSpace(line)
	}
	raw := strings.TrimSpace(line[3:])
	return unquoteGitPath(raw)
}

// unquoteGitPath 还原 git 的 C 风格路径转义（core.quotePath 打开时的八进制字节）。
func unquoteGitPath(raw string) string {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return raw
	}
	body := raw[1 : len(raw)-1]
	var buf []byte
	for i := 0; i < len(body); i++ {
		c := body[i]
		if c != '\\' || i+1 >= len(body) {
			buf = append(buf, c)
			continue
		}
		i++
		switch body[i] {
		case 'n':
			buf = append(buf, '\n')
		case 't':
			buf = append(buf, '\t')
		case 'r':
			buf = append(buf, '\r')
		case 'a':
			buf = append(buf, 7)
		case 'b':
			buf = append(buf, 8)
		case 'f':
			buf = append(buf, 12)
		case 'v':
			buf = append(buf, 11)
		case '"', '\\':
			buf = append(buf, body[i])
		default:
			if body[i] >= '0' && body[i] <= '7' && i+2 < len(body) {
				if v, err := strconv.ParseUint(body[i:i+3], 8, 8); err == nil {
					buf = append(buf, byte(v))
					i += 2
					continue
				}
			}
			buf = append(buf, body[i])
		}
	}
	return string(buf)
}

// isWorklogPath 是不是手写的过程文档（与台账文件区分：台账硬拦、过程文档放行叠回）。
// 入参是相对 repo 的路径（ledger/worklog/…），先归一回 ledger/ 再判 —— 与 merge.go 的
// IsAppendOnly 同一口径；不归一的话恒为 false，手写文档会被当成台账硬拦。
func isWorklogPath(rel string) bool {
	return strings.HasPrefix(core.ToLedgerRel(rel), core.WorklogDir+"/")
}

// changedBytes 取最新之后这个文件的内容是否真变了（没变就不该进记账本：重跑幂等时提交空改动必失败）。
func changedBytes(path string, before []byte) bool {
	after := readMaybe(path)
	if before == nil || after == nil {
		return before != nil || after != nil // 恰好一个拿到了内容：算「变了」
	}
	return !bytes.Equal(before, after)
}

func readMaybe(path string) []byte {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return data
}

// relTo 绝对路径 → 相对 repo 的斜杠路径（出不了 repo 就原样返回）。
func relTo(repo, path string) string {
	absRepo, err := filepath.Abs(repo)
	if err != nil {
		return path
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	if real, err := filepath.EvalSymlinks(absRepo); err == nil {
		absRepo = real
	}
	if real, err := filepath.EvalSymlinks(absPath); err == nil {
		absPath = real
	}
	rel, err := filepath.Rel(absRepo, absPath)
	if err != nil {
		return path
	}
	return filepath.ToSlash(rel)
}

// paths Scope.Files + Scope.Dirs 展开后的已存在文件（目录只刷、不加锁）。
// Scope 里的路径相对 ledger/，换算只在 core.ToRepoRel 一处做。
func (g *GitRepo) paths(scope actions.Scope) []string {
	var out []string
	for _, rel := range scope.Files {
		out = append(out, filepath.Join(g.Repo, core.ToRepoRel(rel)))
	}
	for _, dir := range scope.Dirs {
		base := filepath.Join(g.Repo, core.ToRepoRel(dir))
		info, err := os.Stat(base)
		if err != nil || !info.IsDir() {
			continue
		}
		var found []string
		_ = filepath.WalkDir(base, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil || entry.IsDir() {
				return nil
			}
			found = append(found, path)
			return nil
		})
		sort.Strings(found)
		out = append(out, found...)
	}
	seen := map[string]bool{}
	uniq := make([]string, 0, len(out))
	for _, path := range out {
		if !seen[path] {
			seen[path] = true
			uniq = append(uniq, path)
		}
	}
	return uniq
}

func (g *GitRepo) rels(scope actions.Scope) []string {
	paths := g.paths(scope)
	rels := make([]string, 0, len(paths))
	for _, path := range paths {
		rels = append(rels, relTo(g.Repo, path))
	}
	return rels
}

// pushDeadline 推送的整体时限：超时后不再 rebase 重试，把选择权交回用户。
func pushDeadline() time.Time { return time.Now().Add(45 * time.Second) }

func head(list []string, n int) []string {
	if len(list) <= n {
		return list
	}
	return list[:n]
}
