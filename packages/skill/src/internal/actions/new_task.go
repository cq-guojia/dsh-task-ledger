package actions

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/cq-guojia/dsh-task-ledger/skill/src/internal/core"
	"github.com/cq-guojia/dsh-task-ledger/skill/src/internal/store"
)

// 建任务：拿外壳算好的任务号写过程文档、写进池（或直接写进自己的分片）。
// tid / created 由外壳算好传进来（锁层要靠它们算出那篇文档的路径），业务层不许现算现用。

// NewFields 建任务会写的字段名。
var NewFields = []string{"created", "title", "status", "owner", "creator", "worklog"}

// NewTaskParams 建任务的入参。
type NewTaskParams struct {
	Title      string
	Tid        string
	ExplicitID bool // 只有调用方显式给 --id 才允许幂等重跑；自动生成的号撞号仍按重号拒绝
	Created    string
	Category   *string
	Tags       []string
	Mine       bool
}

// NewTask 写序：ensure_dir(当月文档目录) → 过程文档（含首条记录）→ 台账。
func NewTask(repo string, me core.Identity, p NewTaskParams) (*Result, error) {
	if strings.TrimSpace(p.Title) == "" {
		return nil, core.Failf("标题不能为空。")
	}
	if p.Tid == "" {
		return nil, core.Failf("建任务必须由外壳先算好任务号（内部错误：tid 为空）。")
	}
	if p.Created == "" {
		return nil, core.Failf("建任务必须由外壳先算好创建时间（内部错误：created 为空）。")
	}
	tid, err := core.RequireTaskID(p.Tid)
	if err != nil {
		return nil, err
	}
	cleanTitle := strings.Join(strings.Fields(p.Title), " ")
	category := ""
	if p.Category != nil {
		if category, err = core.NormalizeLabel(*p.Category, "分类"); err != nil {
			return nil, err
		}
	}
	tagList, err := core.ParseTags(p.Tags)
	if err != nil {
		return nil, err
	}
	// 标签建任务时必填：事后没人补，结案又常被自动结案跳过，缺了就永远缺。
	if len(tagList) == 0 {
		return nil, core.Failf("建任务必须给标签：--tags 至少 1 个（顿号 / 逗号分隔，最多 5 个），想清这活涉及什么再建。")
	}

	mineStore := store.NewTaskStore(repo, ShardRelOf(repo, me.UUID), &me)
	pool := store.NewTaskStore(repo, core.PoolRel, nil)
	target := pool
	if p.Mine {
		target = mineStore
	}
	// other 必须是「另一侧」：--self 写我的分片、另一侧就是池；不写池、另一侧就是我的分片。
	// 若和 target 指向同一文件，查重会把同一条算成两处，或漏掉跨分区的同号残留。
	other := mineStore
	if p.Mine {
		other = pool
	}

	status := "open"
	var owner, ownerName any
	if p.Mine {
		status = "doing"
		owner = me.UUID
		ownerName = nilIfEmpty(me.Name)
	}
	docRel := core.WorklogRel(tid, p.Created)
	path := filepath.Join(repo, core.ToRepoRel(docRel))
	want := map[string]any{
		"title":        cleanTitle,
		"created":      p.Created,
		"status":       status,
		"owner":        owner,
		"owner_name":   ownerName,
		"creator":      me.UUID,
		"creator_name": nilIfEmpty(me.Name),
		"category":     nilIfEmpty(category),
		"tags":         tagList,
		"worklog":      docRel,
		"started":      nil,
		"updated":      p.Created,
		"finished":     nil,
	}
	if p.Mine {
		want["started"] = p.Created
	}

	// 先把所有可能出现的同号位置查全，再决定是否收敛：早退会漏掉另一侧 / 别人的分片
	// 的重复残留，把本该拒绝的脏状态静默放过。
	var targetTask map[string]any
	places := []string{}
	if task, ok, err := target.Get(tid); err != nil {
		return nil, err
	} else if ok && task != nil {
		targetTask = task
		places = append(places, Rel(repo, target.Path))
	}
	if task, ok, err := other.Get(tid); err != nil {
		return nil, err
	} else if ok && task != nil {
		places = append(places, Rel(repo, other.Path))
	}
	if shards, err := store.NewOwnersIndex(repo).Shards(); err == nil {
		ledgerRoot := filepath.Join(repo, core.LedgerDir)
		for key, abs := range shards {
			if key == core.Normalize(me.UUID) {
				continue
			}
			// Shards() 给绝对路径，TaskStore 要相对 ledger/ 的路径。
			rel, err := filepath.Rel(ledgerRoot, abs)
			if err != nil || strings.HasPrefix(rel, "..") {
				continue
			}
			rel = filepath.ToSlash(rel)
			if task, ok, err := store.NewTaskStore(repo, rel, nil).Get(tid); err == nil && ok && task != nil {
				places = append(places, rel)
			}
		}
	}
	if len(places) > 1 {
		return nil, core.Failf("任务号 %s 同时出现在多处（%s）：这是搬移 / 并发留下的重复残留，先人工确认保留哪条。", tid, strings.Join(places, "、"))
	}
	if len(places) > 0 && targetTask == nil {
		return nil, core.Failf("任务号 %s 已在另一侧或别人的分片存在（%s），不能跨分区接管。", tid, strings.Join(places, "、"))
	}
	// 已结案同号不许复活：历史层按过程文档链接反查，命中即拒绝。
	history := store.NewHistoryStore(repo)
	for _, hpath := range history.Sources() {
		text, err := history.Read(hpath)
		if err != nil {
			continue
		}
		rows, _ := core.ParseHistory(text)
		for _, row := range rows {
			if core.WorklogMatchesTask(row.Worklog, tid) {
				return nil, core.Failf("任务号 %s 已结案（见 %s），不能重新建一条。", tid, Rel(repo, hpath))
			}
		}
	}
	if targetTask != nil {
		if !p.ExplicitID || !sameNewTask(targetTask, want) {
			return nil, core.Failf("任务号 %s 已经存在，且内容与本次不一致（这不是重跑，是重号）。\n  处理：先确认已落盘的那条是不是同一件事；是就别换号新建，让用户提交它。", tid)
		}
		return alreadyResult(repo, path, target.Path, tid), nil
	}

	if _, statErr := os.Stat(path); statErr == nil {
		return nil, core.Failf("任务号 %s 的过程文档已经存在（同名号的在办 / 已结案任务占着同一篇文档）。\n  处理：这是上次崩在「文档已写、台账没落」留下的孤儿文档，当前不做自愈；确认内容要保留就换号重建，确认不要才手工移走它。", tid)
	}

	logs := store.NewWorklogStore(repo)
	beforeDoc, hadDoc, err := store.Snapshot(path)
	if err != nil {
		return nil, err
	}

	kind := "created"
	if p.Mine {
		kind = "created and claimed"
	}
	line := core.StatusLine{Status: status, When: p.Created}
	if p.Mine {
		line.Name = me.Name
		line.UUID = me.UUID
	}

	if err = store.EnsureDir(filepath.Dir(path)); err == nil {
		_, err = logs.Create(tid, cleanTitle, p.Created, me.Stamp(), tagList, &line,
			core.ExecLine(p.Created, me.Stamp(), "new", kind))
	}
	if err == nil {
		err = target.Put(tid, want)
	}
	if err != nil {
		_ = target.Drop(tid)
		_ = store.Restore(path, beforeDoc, hadDoc)
		return nil, err
	}

	text, readErr := logs.Read(path)
	var view WorklogView
	viewPath := Rel(repo, path)
	view.Path = &viewPath
	if readErr == nil {
		view.Text = &text
	} else {
		msg := readErr.Error()
		view.Error = &msg
	}
	message := "新建任务 " + tid + "：" + cleanTitle
	return &Result{
		Changed: NewFields,
		Where:   StrOrNil(Rel(repo, target.Path)),
		Message: &message,
		Worklog: &view,
		Payload: map[string]any{"tid": tid},
		Notices: []string{"新建过程文档：" + Rel(repo, path)},
	}, nil
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// stringListOf 兼容内存里的 []string 与读盘后的 []any。
func stringListOf(v any) ([]string, bool) {
	switch x := v.(type) {
	case []string:
		return x, true
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	}
	return nil, false
}

// sameNewTask 严格全等：键集合、每个字段的类型与值都要一致。
// 用 strOf 折叠标量会把非字符串垃圾值当成空值，从而误收敛别人的任务。
//
// 两个例外是 creator_name / owner_name：它们只是身份的展示快照（改名即变），
// 项目惯例里身份唯一键是 uuid、name 不参与任何逻辑判定。拿它们当判据会让
// 用户改昵称后按回执带 --id 重跑误判成「重号」、残留无法收敛；换人重跑仍由
// creator / owner 的 uuid 差异拦住，所以跳过 name 不削弱防误收敛。
func sameNewTask(got, want map[string]any) bool {
	// 键集合按「排除 name 后」严格相等：既不能多字段，也不能少字段。
	// 否则「少一个 name、多一个任意字段」会让 len 相等而蒙混过关。
	count := func(m map[string]any) int {
		n := 0
		for k := range m {
			if k != "creator_name" && k != "owner_name" {
				n++
			}
		}
		return n
	}
	if count(got) != count(want) {
		return false
	}
	for key, wantValue := range want {
		if key == "creator_name" || key == "owner_name" {
			continue
		}
		gotValue, ok := got[key]
		if !ok {
			return false
		}
		if key == "tags" {
			gotTags, ok1 := stringListOf(gotValue)
			wantTags, ok2 := stringListOf(wantValue)
			if !ok1 || !ok2 || len(gotTags) != len(wantTags) {
				return false
			}
			for i := range gotTags {
				if gotTags[i] != wantTags[i] {
					return false
				}
			}
			continue
		}
		if !reflect.DeepEqual(gotValue, wantValue) {
			return false
		}
	}
	return true
}

// alreadyResult 幂等空转：零写、不改执行记录；由外壳按记账本补提交残留。
func alreadyResult(repo, path, storePath, tid string) *Result {
	viewPath := Rel(repo, path)
	var view WorklogView
	view.Path = &viewPath
	if text, err := store.NewWorklogStore(repo).Read(path); err == nil {
		view.Text = &text
	}
	where := Rel(repo, storePath)
	return &Result{
		AlreadyDone: true,
		Where:       &where,
		Worklog:     &view,
		Payload:     map[string]any{"tid": tid},
	}
}
