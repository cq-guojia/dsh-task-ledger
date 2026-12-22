package shell

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// isWorklogPath 的入参是相对 repo 的路径（ledger/worklog/…）。它曾直接拿这个路径
// 去比 "worklog/" 前缀，恒为 false ⇒ 「手写过程文档放行」的豁免成了死代码 ⇒
// 只要本月有一篇手写的过程文档，所有写命令都被写前 guard 硬拦。钉住两种口径。
func TestIsWorklogPath(t *testing.T) {
	cases := []struct {
		rel  string
		want bool
	}{
		{"ledger/worklog/202610/27-1330-x-8cd1.md", true}, // repo 相对：实际走这条
		{"worklog/202610/27-1330-x-8cd1.md", true},        // ledger 相对
		{"ledger/pool.json", false},
		{"ledger/owners.json", false},
		{"ledger/owners/abcdef123456.json", false},
		{"ledger/history/202610.md", false},
		{"ledger/worklog", false}, // 目录本身不算
	}
	for _, c := range cases {
		if got := isWorklogPath(c.rel); got != c.want {
			t.Errorf("isWorklogPath(%q) = %v，期望 %v", c.rel, got, c.want)
		}
	}
}

// 台账放在别人仓库的子目录里（/workspace/Explore 这种）：git 在子目录里跑，
// `git diff --cached --name-only` 的输出却带子目录前缀（Explore/ledger/…），
// 拿它当 commit 的 pathspec 会变成 Explore/Explore/… ⇒ "did not match any file(s) known to git"。
func TestCommitInsideSubdirOfWorktree(t *testing.T) {
	outer := t.TempDir()
	sub := filepath.Join(outer, "Explore")
	g := &GitRepo{Repo: outer}
	if init := g.run("init", "-q"); init.Code != 0 {
		t.Skip("本机没有 git，跳过")
	}
	g.run("config", "user.email", "test@example.com")
	g.run("config", "user.name", "test")

	keep := filepath.Join(sub, "ledger", "owners.json")
	drop := filepath.Join(sub, "ledger", "owners", "abc123456789.json")
	if err := os.MkdirAll(filepath.Dir(drop), 0o777); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{keep, drop} {
		if err := os.WriteFile(path, []byte("{}\n"), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.Commit([]string{keep, drop}, "chore: 初始"); err != nil {
		t.Fatalf("首次提交失败：%v", err)
	}
	if err := os.Remove(drop); err != nil {
		t.Fatal(err)
	}

	subRepo := &GitRepo{Repo: sub}
	if err := subRepo.Commit([]string{keep, drop}, "chore: 删人"); err != nil {
		t.Fatalf("子目录台账删文件应当提交成功：%v", err)
	}
	out := g.run("show", "--name-status", "--format=", "HEAD").Stdout
	if !strings.Contains(out, "D\tExplore/ledger/owners/abc123456789.json") {
		t.Errorf("提交里应记录删除：\n%s", out)
	}
}

// 删人时那本分片是被删掉的文件：git add 对不存在的路径会报 pathspec 不匹配，
// 而「从未跟踪 + 已不在磁盘上」的路径更是无事可做。两种都得能提交过去。
func TestCommitRecordsDeletionAndSkipsUntrackedGone(t *testing.T) {
	dir := t.TempDir()
	g := &GitRepo{Repo: dir}
	if init := g.run("init", "-q"); init.Code != 0 {
		t.Skip("本机没有 git，跳过")
	}
	g.run("config", "user.email", "test@example.com")
	g.run("config", "user.name", "test")
	keep := filepath.Join(dir, "ledger", "owners.json")
	drop := filepath.Join(dir, "ledger", "owners", "abc123456789.json")
	if err := os.MkdirAll(filepath.Dir(drop), 0o777); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{keep, drop} {
		if err := os.WriteFile(path, []byte("{}\n"), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.Commit([]string{keep, drop}, "chore: 初始"); err != nil {
		t.Fatalf("首次提交失败：%v", err)
	}
	if err := os.Remove(drop); err != nil {
		t.Fatal(err)
	}
	ghost := filepath.Join(dir, "ledger", "owners", "deadbeef00ff.json")
	if err := g.Commit([]string{keep, drop, ghost}, "chore: 删人"); err != nil {
		t.Fatalf("删掉已跟踪的文件应当提交成功：%v", err)
	}
	out := g.run("show", "--name-status", "--format=", "HEAD").Stdout
	if !strings.Contains(out, "D\tledger/owners/abc123456789.json") {
		t.Errorf("提交里应记录删除：\n%s", out)
	}
	// 改哪个提交哪个：没变的文件不该跟着进提交
	if strings.Contains(out, "owners.json") {
		t.Errorf("内容没变的文件不该进本次提交：\n%s", out)
	}
}

// 失败文案第一行是给 toast 看的（核心只取第一行、抽路径、截 24 字）。
// 它必须是自解释的人话、不露 git 英文原文，否则用户看到「gitadd失败：fatal:Unabletoc…」
// 这种莫名其妙的串。原话与处理指引放后续行，全文仍留在 TaskRecord.reason 里。
func TestStageFailFirstLineIsHumanReadable(t *testing.T) {
	cases := []struct {
		name    string
		op      string
		detail  string
		wantIn  string // 第一行必须含
		wantOut string // 第一行不得含
	}{
		{
			name:    "索引被锁",
			op:      "add",
			detail:  "fatal: Unable to create '/code/open-lab/x/.git/index.lock': File exists.",
			wantIn:  "Git 索引被锁",
			wantOut: "fatal",
		},
		{
			name:    "普通失败",
			op:      "commit",
			detail:  "error: failed to push some refs to 'origin'",
			wantIn:  "改动没丢",
			wantOut: "error:",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			msg := stageFail(c.op, gitResult{Code: 1, Stderr: c.detail})
			lines := strings.SplitN(msg, "\n", 2)
			if len(lines) != 2 {
				t.Fatalf("失败文案需要「首行人话 + 后续原话」两段，得到：\n%s", msg)
			}
			first := lines[0]
			if !strings.Contains(first, c.wantIn) {
				t.Errorf("第一行 %q 应含 %q", first, c.wantIn)
			}
			if strings.Contains(first, c.wantOut) {
				t.Errorf("第一行 %q 不应出现 git 原文片段 %q", first, c.wantOut)
			}
			// git 原话必须保留在后续行，供排查。
			if !strings.Contains(lines[1], c.detail) {
				t.Errorf("后续行应保留 git 原话 %q，得到：\n%s", c.detail, lines[1])
			}
		})
	}
}

// 索引被锁的处理指引必须给出「删 .git/index.lock」这个确定动作，否则用户不知道怎么解锁。
func TestStageFailLockGivesManualStep(t *testing.T) {
	msg := stageFail("add", gitResult{Code: 1, Stderr: "fatal: Unable to create 'x/.git/index.lock': File exists."})
	for _, frag := range []string{"index.lock", "删掉", "确认没有别的 git"} {
		if !strings.Contains(msg, frag) {
			t.Errorf("索引被锁指引应含 %q，得到：\n%s", frag, msg)
		}
	}
}

// 权限拒绝 / 只读挂载是「本地 .git 不可写」，不能误报成残留锁，也不能退化成通用英文报错。
func TestStageFailPermissionGivesHumanFirstLine(t *testing.T) {
	cases := []struct {
		name   string
		detail string
	}{
		{"权限拒绝", "fatal: Unable to create '/x/.git/index.lock': Permission denied"},
		{"UnableToCreate非FileExists", "fatal: Unable to create '/x/.git/objects/maintenance.lock': Invalid argument"},
		{"只读挂载", "fatal: cannot open '.git/FETCH_HEAD': Read-only file system"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			msg := stageFail("commit", gitResult{Code: 1, Stderr: c.detail})
			lines := strings.SplitN(msg, "\n", 2)
			if len(lines) != 2 {
				t.Fatalf("失败文案需要「首行人话 + 后续原话」两段，得到：\n%s", msg)
			}
			first := lines[0]
			if !strings.Contains(first, "不可写") {
				t.Errorf("第一行 %q 应说清是本地目录不可写", first)
			}
			if strings.Contains(first, "fatal") || strings.Contains(first, "Git 索引被锁") {
				t.Errorf("第一行 %q 不该出现 git 原文或被误报成残留锁", first)
			}
			if !strings.Contains(lines[1], c.detail) {
				t.Errorf("后续行应保留 git 原话 %q，得到：\n%s", c.detail, lines[1])
			}
		})
	}
}

func TestLocalGitBlocked(t *testing.T) {
	cases := []struct {
		detail string
		want   bool
	}{
		{"fatal: cannot open '.git/FETCH_HEAD': Permission denied", true},
		{"fatal: Unable to create '/x/.git/objects/maintenance.lock': Read-only file system", true},
		{"fatal: Unable to create '/x/.git/index.lock': File exists.", true},
		{"fatal: unable to access 'https://x': Could not resolve host", false},
		{"fatal: '/tmp/remote.git' does not appear to be a git repository", false},
	}
	for _, c := range cases {
		if got := localGitBlocked(c.detail); got != c.want {
			t.Errorf("localGitBlocked(%q) = %v，期望 %v", c.detail, got, c.want)
		}
	}
}

// 写前预检：已有 index.lock 不删、报索引被锁；成功路径试建的锁必须删掉。
func TestProbeWritableRejectsResidualLockAndCleansItsOwn(t *testing.T) {
	dir := t.TempDir()
	g := &GitRepo{Repo: dir}
	if init := g.run("init", "-q"); init.Code != 0 {
		t.Skip("本机没有 git，跳过")
	}
	lock := filepath.Join(dir, ".git", "index.lock")
	if err := os.WriteFile(lock, []byte("someone else\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := g.ProbeWritable()
	if err == nil || !strings.Contains(err.Error(), "Git 索引被锁") {
		t.Fatalf("已有 index.lock 应报索引被锁：%v", err)
	}
	if data, readErr := os.ReadFile(lock); readErr != nil || string(data) != "someone else\n" {
		t.Fatalf("预检不能删别人留下的锁：%q err=%v", data, readErr)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if err := g.ProbeWritable(); err != nil {
		t.Fatalf("可写仓预检应通过：%v", err)
	}
	if _, err := os.Stat(lock); !os.IsNotExist(err) {
		t.Fatalf("预检应删掉自己试建的 index.lock：%v", err)
	}
}

func commitTestRepo(t *testing.T) (string, *GitRepo) {
	t.Helper()
	dir := t.TempDir()
	g := &GitRepo{Repo: dir}
	if init := g.run("init", "-q"); init.Code != 0 {
		t.Skip("本机没有 git，跳过")
	}
	g.run("config", "user.email", "test@example.com")
	g.run("config", "user.name", "test")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit([]string{filepath.Join(dir, "README.md")}, "chore: init"); err != nil {
		t.Fatalf("初始提交失败：%v", err)
	}
	return dir, g
}

// 提交前引用一致性护栏：任务行新增引用但过程文档漏在提交集合外 ⇒ 自动补进同一次提交。
func TestCommitAddsMissingWorklogForNewTaskRow(t *testing.T) {
	dir, g := commitTestRepo(t)
	worklogRel := "worklog/202612/22-0626-f5fb-任务.md"
	worklogPath := filepath.Join(dir, "ledger", filepath.FromSlash(worklogRel))
	if err := os.MkdirAll(filepath.Dir(worklogPath), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(worklogPath, []byte("# doc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	poolPath := filepath.Join(dir, "ledger", "pool.json")
	pool := `{"version":"1","tasks":{"20261222-0626-f5fb-任务":{"worklog":"` + worklogRel + `"}}}`
	if err := os.WriteFile(poolPath, []byte(pool), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit([]string{poolPath}, "chore: new"); err != nil {
		t.Fatalf("提交应自动补上任务行引用的过程文档：%v", err)
	}
	out := g.run("show", "--name-status", "--format=", "HEAD").Stdout
	if !strings.Contains(out, "A\tledger/pool.json") || !strings.Contains(out, "ledger/worklog/202612/22-0626-f5fb-") {
		t.Errorf("任务行与它引用的过程文档应在同一次提交里：\n%s", out)
	}
}

// 引用的过程文档既不在 HEAD 也不在磁盘 ⇒ 拒绝提交，绝不留下悬空引用。
func TestCommitRejectsDanglingWorklogRef(t *testing.T) {
	dir, g := commitTestRepo(t)
	before := g.run("rev-parse", "HEAD").Stdout
	poolPath := filepath.Join(dir, "ledger", "pool.json")
	pool := `{"version":"1","tasks":{"20261222-0626-f5fb-任务":{"worklog":"worklog/202612/22-0626-f5fb-任务.md"}}}`
	if err := os.MkdirAll(filepath.Dir(poolPath), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(poolPath, []byte(pool), 0o644); err != nil {
		t.Fatal(err)
	}
	err := g.Commit([]string{poolPath}, "chore: new")
	if err == nil || !strings.Contains(err.Error(), "提交被拦") {
		t.Fatalf("悬空引用应拒绝提交：%v", err)
	}
	if after := g.run("rev-parse", "HEAD").Stdout; after != before {
		t.Fatalf("被拦下后 HEAD 不该前进：before=%q after=%q", before, after)
	}
}

// worklog 指向越界路径（脏数据）必须拒绝，不能借护栏把仓库外文件卷进提交。
func TestCommitRejectsWorklogPathEscape(t *testing.T) {
	dir, g := commitTestRepo(t)
	poolPath := filepath.Join(dir, "ledger", "pool.json")
	pool := `{"version":"1","tasks":{"20261222-0626-f5fb-任务":{"worklog":"../../outside.md"}}}`
	if err := os.MkdirAll(filepath.Dir(poolPath), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(poolPath, []byte(pool), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit([]string{poolPath}, "chore: new"); err == nil || !strings.Contains(err.Error(), "指向不合法") {
		t.Fatalf("越界 worklog 路径应拒绝提交：%v", err)
	}
}
