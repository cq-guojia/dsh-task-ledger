package actions

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cq-guojia/dsh-task-ledger/skill/src/internal/core"
	"github.com/cq-guojia/dsh-task-ledger/skill/src/internal/store"
)

// new 的幂等重跑：只有显式 --id + 字段全等才收敛；任何不一致都不许静默吞并。

const (
	newTid     = "20261220-1233-幂等任务-aaaa"
	newCreated = "2026-12-20 12:33:38"
)

func newParams(tid string, explicit bool, tags []string, mine bool) NewTaskParams {
	category := "缺陷排查"
	return NewTaskParams{
		Title: "幂等任务", Tid: tid, ExplicitID: explicit, Created: newCreated,
		Category: &category, Tags: tags, Mine: mine,
	}
}

func newTestTask(tid string, mine bool) map[string]any {
	task := map[string]any{
		"tid": tid, "title": "幂等任务", "created": newCreated,
		"status": "open", "owner": nil, "owner_name": nil,
		"creator": testUUID, "creator_name": "GuoJia-Agent",
		"category": "缺陷排查", "tags": []string{"台账", "校验"},
		"worklog": core.WorklogRel(tid, newCreated),
		"started": nil, "updated": newCreated, "finished": nil,
	}
	if mine {
		task["status"] = "doing"
		task["owner"] = testUUID
		task["owner_name"] = "GuoJia-Agent"
		task["started"] = newCreated
	}
	return task
}

func newTestDoc(t *testing.T, repo string, me core.Identity, tid string, mine bool) string {
	t.Helper()
	rel := core.WorklogRel(tid, newCreated)
	path := filepath.Join(repo, core.ToRepoRel(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		t.Fatal(err)
	}
	status := "open"
	if mine {
		status = "doing"
	}
	line := core.StatusLine{Status: status, When: newCreated}
	if mine {
		line.Name = me.Name
		line.UUID = me.UUID
	}
	if _, err := store.NewWorklogStore(repo).Create(tid, "幂等任务", newCreated, me.Stamp(),
		[]string{"台账", "校验"}, &line, core.ExecLine(newCreated, me.Stamp(), "new", "created")); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestNewTaskExplicitIDConvergesWithZeroWrites(t *testing.T) {
	repo, me := tempLedger(t, newTestTask(newTid, true))
	doc := newTestDoc(t, repo, me, newTid, true)
	before, err := os.ReadFile(doc)
	if err != nil {
		t.Fatal(err)
	}
	shard := filepath.Join(repo, core.ToRepoRel(ShardRelOf(repo, me.UUID)))
	beforeShard, err := os.ReadFile(shard)
	if err != nil {
		t.Fatal(err)
	}

	res, err := NewTask(repo, me, newParams(newTid, true, []string{"台账", "校验"}, true))
	if err != nil {
		t.Fatalf("显式 --id 且字段全等应收敛：%v", err)
	}
	if !res.AlreadyDone {
		t.Fatal("幂等重跑应返回 AlreadyDone")
	}
	after, err := os.ReadFile(doc)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Error("幂等重跑不得改写过程文档与执行记录")
	}
	afterShard, err := os.ReadFile(shard)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterShard) != string(beforeShard) {
		t.Error("幂等重跑不得改写任务行")
	}
}

func TestNewTaskRejectsMismatchAndImplicitID(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params NewTaskParams
	}{
		{"字段不一致", newParams(newTid, true, []string{"别的标签"}, true)},
		{"非显式 id", newParams(newTid, false, []string{"台账", "校验"}, true)},
		{"跨分区", newParams(newTid, true, []string{"台账", "校验"}, false)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, me := tempLedger(t, newTestTask(newTid, true))
			newTestDoc(t, repo, me, newTid, true)
			if _, err := NewTask(repo, me, tc.params); err == nil {
				t.Fatal("不一致 / 非显式 / 跨分区都应拒绝，不得收敛")
			}
		})
	}
}

func TestNewTaskRejectsOtherShardAndOrphanDoc(t *testing.T) {
	const other = "22222222-3333-4444-5555-666666666666"
	t.Run("别人的分片", func(t *testing.T) {
		repo, me := tempLedger(t)
		index := store.NewOwnersIndex(repo)
		if _, _, err := index.Ensure(core.Identity{UUID: other, Name: "别人"}); err != nil {
			t.Fatal(err)
		}
		otherRel := core.ShardRel(core.Normalize(other))
		shard := filepath.Join(repo, core.ToRepoRel(otherRel))
		if err := os.MkdirAll(filepath.Dir(shard), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := store.NewTaskStore(repo, otherRel, nil).Put(newTid, newTestTask(newTid, true)); err != nil {
			t.Fatal(err)
		}
		if _, err := NewTask(repo, me, newParams(newTid, true, []string{"台账", "校验"}, true)); err == nil {
			t.Fatal("同号在别人的分片里必须拒绝")
		}
	})
	t.Run("孤儿文档", func(t *testing.T) {
		repo, me := tempLedger(t)
		newTestDoc(t, repo, me, newTid, true)
		_, err := NewTask(repo, me, newParams(newTid, true, []string{"台账", "校验"}, true))
		if err == nil || !strings.Contains(err.Error(), "孤儿文档") {
			t.Fatalf("只有文档没任务行应拒绝并指明白是孤儿文档：%v", err)
		}
	})
}

func TestNewTaskStrictEquality(t *testing.T) {
	t.Run("额外字段", func(t *testing.T) {
		task := newTestTask(newTid, true)
		task["未知字段"] = "额外内容"
		repo, me := tempLedger(t, task)
		newTestDoc(t, repo, me, newTid, true)
		if _, err := NewTask(repo, me, newParams(newTid, true, []string{"台账", "校验"}, true)); err == nil {
			t.Fatal("存盘行有额外字段时不能判为同内容")
		}
	})
	t.Run("非字符串标量", func(t *testing.T) {
		task := newTestTask(newTid, true)
		task["owner"] = 0
		repo, me := tempLedger(t, task)
		newTestDoc(t, repo, me, newTid, true)
		if _, err := NewTask(repo, me, newParams(newTid, true, []string{"台账", "校验"}, true)); err == nil {
			t.Fatal("非字符串标量不能被折叠成空值后误收敛")
		}
	})
	t.Run("多处重复", func(t *testing.T) {
		repo, me := tempLedger(t, newTestTask(newTid, true), newTestTask(newTid, false))
		newTestDoc(t, repo, me, newTid, true)
		_, err := NewTask(repo, me, newParams(newTid, true, []string{"台账", "校验"}, true))
		if err == nil || !strings.Contains(err.Error(), "多处") {
			t.Fatalf("同号同时出现在池和分片必须拒绝：%v", err)
		}
	})
	t.Run("历史已结案同号", func(t *testing.T) {
		repo, me := tempLedger(t)
		dir := filepath.Join(repo, core.LedgerDir, "history")
		if err := os.MkdirAll(dir, 0o777); err != nil {
			t.Fatal(err)
		}
		row := "| 2026-12-20 13:00:00 | 2026-12-20 12:33:38 | 幂等任务 | 缺陷排查 | 台账,校验 | " +
			testUUID + " | @GuoJia-Agent | " + testUUID + " | @GuoJia-Agent | 完成 | done | " +
			core.WorklogRel(newTid, newCreated) + " |  |  |  |  |\n"
		if err := os.WriteFile(filepath.Join(dir, "202612.md"), []byte(row), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := NewTask(repo, me, newParams(newTid, true, []string{"台账", "校验"}, true))
		if err == nil || !strings.Contains(err.Error(), "已结案") {
			t.Fatalf("历史里已结案的同号不许复活：%v", err)
		}
	})
}

// name 是展示快照、不是身份判据：改昵称后按回执幂等重跑必须仍收敛，
// 但换人（uuid 不同）即使同名也不许收敛。
func TestNewTaskDisplayNameNotIdentity(t *testing.T) {
	t.Run("改名后同 uuid 仍收敛", func(t *testing.T) {
		task := newTestTask(newTid, true)
		task["creator_name"] = "旧昵称"
		task["owner_name"] = "旧昵称"
		repo, me := tempLedger(t, task)
		newTestDoc(t, repo, me, newTid, true)
		res, err := NewTask(repo, me, newParams(newTid, true, []string{"台账", "校验"}, true))
		if err != nil || res == nil || !res.AlreadyDone {
			t.Fatalf("仅昵称变化应仍判同内容并幂等收敛：err=%v res=%v", err, res)
		}
	})
	t.Run("少 name 多字段不能蒙混", func(t *testing.T) {
		task := newTestTask(newTid, true)
		delete(task, "owner_name")
		task["意外字段"] = "混进来"
		repo, me := tempLedger(t, task)
		newTestDoc(t, repo, me, newTid, true)
		if _, err := NewTask(repo, me, newParams(newTid, true, []string{"台账", "校验"}, true)); err == nil {
			t.Fatal("少一个 name、多一个字段后键数仍相等，但绝不能被当成同内容")
		}
	})
	t.Run("换人 uuid 不同即便同名也拒绝", func(t *testing.T) {
		const otherUUID = "99999999-8888-7777-6666-555555555555"
		task := newTestTask(newTid, true)
		task["creator"] = otherUUID
		task["owner"] = otherUUID
		task["creator_name"] = "同名"
		task["owner_name"] = "同名"
		repo, me := tempLedger(t, task)
		newTestDoc(t, repo, me, newTid, true)
		if _, err := NewTask(repo, me, newParams(newTid, true, []string{"台账", "校验"}, true)); err == nil {
			t.Fatal("uuid 不同就是别人，哪怕展示名相同也必须拒绝")
		}
	})
}
