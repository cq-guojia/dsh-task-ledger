package shell

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/cq-guojia/dsh-task-ledger/skill/src/internal/actions"
	"github.com/cq-guojia/dsh-task-ledger/skill/src/internal/core"
	"github.com/cq-guojia/dsh-task-ledger/skill/src/internal/store"
)

// 这些用例跑真 git：SyncDown 曾经靠 stash push/pop 叠回手写 worklog，
// 返回码被吞、陈旧 stash 被误弹。这里用一层 git 包装器把每条命令记下来，
// 直接钉住「写前不再碰 stash」。

func realGitPath(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("git")
	if err != nil {
		t.Skip("本机没有 git，跳过")
	}
	return path
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(realGitPath(t), append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v 失败：%v\n%s", args, err, out)
	}
	return string(out)
}

// installGitWrapper 把 PATH 里的 git 换成记录调用再 exec 真 git 的脚本。
func installGitWrapper(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("git 包装脚本用 /bin/sh，Windows 跳过")
	}
	real := realGitPath(t)
	dir := t.TempDir()
	logFile := filepath.Join(dir, "calls.log")
	script := "#!/bin/sh\n" +
		"printf '%s ' \"$@\" >> \"$GIT_CALL_LOG\"\n" +
		"printf '\\n' >> \"$GIT_CALL_LOG\"\n" +
		"exec \"$REAL_GIT\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GIT", real)
	t.Setenv("GIT_CALL_LOG", logFile)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return logFile
}

func resetGitLog(t *testing.T, logFile string) {
	t.Helper()
	if err := os.WriteFile(logFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func gitCalls(t *testing.T, logFile string) string {
	t.Helper()
	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func assertNoStashCall(t *testing.T, logFile string) {
	t.Helper()
	for _, line := range strings.Split(gitCalls(t, logFile), "\n") {
		for _, field := range strings.Fields(line) {
			if field == "stash" {
				t.Fatalf("写前取最新不该碰 git stash，实际调用：\n%s", gitCalls(t, logFile))
			}
		}
	}
}

// setupSyncRepo 造一个「本地落后上游、worklog 可按需弄脏」的仓库。
func setupSyncRepo(t *testing.T) (local, remote string, g *GitRepo) {
	t.Helper()
	root := t.TempDir()
	local = filepath.Join(root, "local")
	remote = filepath.Join(root, "remote.git")
	seed := filepath.Join(root, "seed")
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, local, "init", "-q")
	gitIn(t, local, "config", "user.email", "test@example.com")
	gitIn(t, local, "config", "user.name", "test")
	base := "# 测试: 同步\n\n- **Status**: doing · t · @a · uuid\n- **Created**: t · @a · uuid\n\n## Execution Log\n\n- 共有行\n"
	for _, rel := range []string{"ledger/worklog/202612/a.md", "ledger/worklog/202612/b.md"} {
		path := filepath.Join(local, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(base), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(local, "README.md"), []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, local, "add", "--", "ledger", "README.md")
	gitIn(t, local, "commit", "-q", "-m", "init")
	gitIn(t, root, "init", "-q", "--bare", remote)
	gitIn(t, local, "remote", "add", "origin", remote)
	gitIn(t, local, "push", "-q", "-u", "origin", "HEAD:refs/heads/main")
	gitIn(t, remote, "symbolic-ref", "HEAD", "refs/heads/main")

	// 另一台机器推两个 worklog 的新版本，本地落后一步。
	gitIn(t, root, "clone", "-q", remote, seed)
	gitIn(t, seed, "config", "user.email", "other@example.com")
	gitIn(t, seed, "config", "user.name", "other")
	for _, rel := range []string{"ledger/worklog/202612/a.md", "ledger/worklog/202612/b.md"} {
		path := filepath.Join(seed, filepath.FromSlash(rel))
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(data, []byte("- REMOTE-"+filepath.Base(rel)+"\n")...), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, seed, "add", "--", "ledger")
	gitIn(t, seed, "commit", "-q", "-m", "remote update")
	gitIn(t, seed, "push", "-q")
	return local, remote, &GitRepo{Repo: local}
}

func worklogScope() actions.Scope {
	return actions.Scope{Files: []string{"worklog/202612/a.md", "worklog/202612/b.md"}}
}

// 两个脏 worklog 都跳过；用户自己的 stash 一条都不动，Git 调用里没有 stash。
func TestSyncDownSkipsDirtyWorklogsWithoutStash(t *testing.T) {
	local, _, g := setupSyncRepo(t)

	if err := os.WriteFile(filepath.Join(local, "README.md"), []byte("user stash\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, local, "stash", "push", "--quiet", "--", "README.md")
	stashBefore := gitIn(t, local, "stash", "list")

	for _, name := range []string{"a.md", "b.md"} {
		path := filepath.Join(local, "ledger", "worklog", "202612", name)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(data, []byte("- LOCAL-"+name+"\n")...), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	logFile := installGitWrapper(t)
	resetGitLog(t, logFile)
	entries, err := g.SyncDown(worklogScope())
	assertNoStashCall(t, logFile)
	if err != nil {
		t.Fatalf("脏 worklog 应跳过而不是报冲突：%v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("跳过的脏文件不该产出 SyncEntry：%v", entries)
	}
	for _, name := range []string{"a.md", "b.md"} {
		data, err := os.ReadFile(filepath.Join(local, "ledger", "worklog", "202612", name))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), "- LOCAL-"+name) || strings.Contains(string(data), "REMOTE-") {
			t.Errorf("%s 应保留本地版本、不刷远端：\n%s", name, data)
		}
	}
	if after := gitIn(t, local, "stash", "list"); after != stashBefore {
		t.Errorf("用户原有的 stash 被动了：\n之前：%s\n之后：%s", stashBefore, after)
	}
}

// forget（名册+分片）、switch --rename（名册）、history 这些 scope 也绝不 stash。
func TestSyncDownNoStashForOtherScopes(t *testing.T) {
	local, _, g := setupSyncRepo(t)
	logFile := installGitWrapper(t)
	for _, scope := range []actions.Scope{
		{Files: []string{core.OwnersRel, "owners/abcdef123456.json"}}, // forget
		{Files: []string{core.OwnersRel}},                             // switch --rename
		{Files: []string{"history/202612.md"}},                        // 追加式正文
		worklogScope(),
	} {
		resetGitLog(t, logFile)
		if _, err := g.SyncDown(scope); err != nil {
			t.Fatalf("scope %v 取最新失败：%v", scope, err)
		}
		assertNoStashCall(t, logFile)
	}
	// 只读命令走 runner 的短路分支，连 GitRepo 都不构造，更不会 stash。
	if !actions.IsReadOnly("owners") {
		t.Fatal("owners 应该是只读命令")
	}
	resetGitLog(t, logFile)
	if code, err := runCommand("owners", &Args{Repo: local, JSON: true}, &store.WriteLog{}); err != nil || code != ExitOK {
		t.Fatalf("只读 owners 失败：code=%d err=%v", code, err)
	}
	assertNoStashCall(t, logFile)
}

// 没有上游：和以前一样什么都不刷、不报错、不碰 stash。
func TestSyncDownNoUpstreamUnchanged(t *testing.T) {
	root := t.TempDir()
	g := &GitRepo{Repo: root}
	gitIn(t, root, "init", "-q")
	path := filepath.Join(root, "ledger", "worklog", "202612", "a.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("local only\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	logFile := installGitWrapper(t)
	resetGitLog(t, logFile)
	entries, err := g.SyncDown(worklogScope())
	assertNoStashCall(t, logFile)
	if err != nil || len(entries) != 0 {
		t.Fatalf("无上游应静默跳过：entries=%v err=%v", entries, err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "local only\n" {
		t.Fatalf("无上游时内容被改了：%q err=%v", data, err)
	}
}

// 离线：远端连不上时照旧只写本地、不覆盖、不碰 stash。
func TestSyncDownOfflineUnchanged(t *testing.T) {
	local, remote, g := setupSyncRepo(t)
	if err := os.RemoveAll(remote); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(local, "ledger", "worklog", "202612", "a.md")
	logFile := installGitWrapper(t)
	resetGitLog(t, logFile)
	entries, err := g.SyncDown(worklogScope())
	assertNoStashCall(t, logFile)
	if err != nil || len(entries) != 0 {
		t.Fatalf("离线应降级为本地最新：entries=%v err=%v", entries, err)
	}
	data, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(data), "REMOTE-") {
		t.Fatalf("离线时内容被远端覆盖：%q err=%v", data, err)
	}
}

// 只读探测必须不写 .git：走 ls-remote，不 fetch，FETCH_HEAD 不能被创建。
func TestReachableProbeUsesReadOnlyLsRemote(t *testing.T) {
	local, _, g := setupSyncRepo(t)
	logFile := installGitWrapper(t)
	resetGitLog(t, logFile)
	if !g.Reachable() {
		t.Fatal("有上游的仓库应判为可达")
	}
	calls := gitCalls(t, logFile)
	if !strings.Contains(calls, "ls-remote") {
		t.Fatalf("探测应走只读 ls-remote：\n%s", calls)
	}
	if !strings.Contains(calls, "gc.auto=0") {
		t.Fatalf("只读 git 调用应带 -c gc.auto=0：\n%s", calls)
	}
	for _, line := range strings.Split(calls, "\n") {
		for _, field := range strings.Fields(line) {
			if field == "fetch" {
				t.Fatalf("只读探测期间不该调用 fetch：\n%s", calls)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(local, ".git", "FETCH_HEAD")); !os.IsNotExist(err) {
		t.Fatalf("只读探测不该写 FETCH_HEAD：%v", err)
	}
}

// 本地 .git 不可写（Permission denied）绝不能降级成离线继续写台账：必须在写任何台账文件前报错。
func TestSyncDownLocalGitBlockedIsFatal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("git 包装脚本用 /bin/sh，Windows 跳过")
	}
	local, _, g := setupSyncRepo(t)
	real := realGitPath(t)
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"  *\" fetch \"*|*\" fetch\") printf '%s\\n' \"fatal: cannot open '.git/FETCH_HEAD': Permission denied\" >&2; exit 128;;\n" +
		"esac\n" +
		"exec \"$REAL_GIT\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GIT", real)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	entries, err := g.SyncDown(worklogScope())
	if err == nil {
		t.Fatal("本地 .git 不可写必须报错，不能降级离线")
	}
	if !strings.Contains(err.Error(), "本地 git 目录不可写") {
		t.Fatalf("报错应指明本地 git 目录不可写：%v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("未写任何台账文件前就应中止，不该产出 SyncEntry：%v", entries)
	}
	path := filepath.Join(local, "ledger", "worklog", "202612", "a.md")
	data, readErr := os.ReadFile(path)
	if readErr != nil || strings.Contains(string(data), "REMOTE-") {
		t.Fatalf("中止前不该刷新工作树文件：%q err=%v", data, readErr)
	}
}

// 造一个带本机身份与初始提交的仓库，供写命令集成测试用。
func setupWriteRepo(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("TASK_LEDGER_HOME", home)
	idDir := filepath.Join(home, ".taskledger")
	if err := os.MkdirAll(idDir, 0o777); err != nil {
		t.Fatal(err)
	}
	identity := "{\n  \"uuid\": \"11111111-2222-4333-8444-555555555555\",\n  \"name\": \"Tester\"\n}\n"
	if err := os.WriteFile(filepath.Join(idDir, "identity.json"), []byte(identity), 0o644); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	gitIn(t, repo, "init", "-q")
	gitIn(t, repo, "config", "user.email", "test@example.com")
	gitIn(t, repo, "config", "user.name", "test")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", "--", "README.md")
	gitIn(t, repo, "commit", "-q", "-m", "init")
	return repo
}

// installFailingCommitWrapper 只让 git commit 失败（add 正常），模拟提交阶段出错但索引可写。
func installFailingCommitWrapper(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("git 包装脚本用 /bin/sh，Windows 跳过")
	}
	real := realGitPath(t)
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		"for a in \"$@\"; do\n" +
		"  if [ \"$a\" = commit ]; then printf '%s\\n' 'fatal: simulated commit failure' >&2; exit 1; fi\n" +
		"done\n" +
		"exec \"$REAL_GIT\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GIT", real)
	return dir
}

func runBoundNew(t *testing.T, args *Args, log *store.WriteLog) (int, error) {
	t.Helper()
	unbind := store.Bound(log)
	defer unbind()
	return runCommand("new", args, log)
}

func countFilesUnder(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	_ = filepath.WalkDir(dir, func(_ string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			n++
		}
		return nil
	})
	return n
}

// new 提交失败：落盘文件按字节回滚 + 清暂存区；之后裸重跑同一需求只建一条。
func TestNewCommitFailureRollsBackAndBareRetryCreatesOne(t *testing.T) {
	repo := setupWriteRepo(t)
	oldPath := os.Getenv("PATH")
	t.Setenv("PATH", installFailingCommitWrapper(t)+string(os.PathListSeparator)+oldPath)

	args := &Args{Repo: repo, Title: "重试幂等加固", Tags: []string{"测试"}, Created: "2026-12-20 12:00:00"}
	_, err := runBoundNew(t, args, &store.WriteLog{})
	if err == nil {
		t.Fatal("commit 失败应返回错误")
	}
	if !strings.Contains(err.Error(), "已回滚") || !strings.Contains(err.Error(), "可原样重跑") {
		t.Fatalf("回滚成功时应明确说已回滚、可原样重跑：%v", err)
	}
	if status := gitIn(t, repo, "status", "--porcelain"); strings.TrimSpace(status) != "" {
		t.Fatalf("回滚后工作树应干净（无残留、无已暂存内容）：\n%s", status)
	}
	if n := countFilesUnder(t, filepath.Join(repo, "ledger")); n != 0 {
		t.Fatalf("回滚后 ledger 下不应留下任何文件，实际 %d 个", n)
	}
	if got := len(strings.Split(strings.TrimSpace(gitIn(t, repo, "log", "--oneline")), "\n")); got != 1 {
		t.Fatalf("失败的提交不应产生新提交，提交数 %d", got)
	}

	// 去掉失败包装器，模拟平台改到正常环境后原样重跑同一裸命令。
	if err := os.Setenv("PATH", oldPath); err != nil {
		t.Fatal(err)
	}
	args2 := &Args{Repo: repo, Title: "重试幂等加固", Tags: []string{"测试"}, Created: "2026-12-20 12:00:00"}
	code, err := runBoundNew(t, args2, &store.WriteLog{})
	if err != nil || code != ExitOK {
		t.Fatalf("回滚后重跑应成功：code=%d err=%v", code, err)
	}
	tasks, err := store.NewTaskStore(repo, core.PoolRel, nil).All()
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 {
		t.Fatalf("回滚后重跑同一需求应只建一条，实际 %d 条", len(tasks))
	}
	if n := countFilesUnder(t, filepath.Join(repo, "ledger", "worklog")); n != 1 {
		t.Fatalf("应只留一篇过程文档，实际 %d 篇", n)
	}
	if status := gitIn(t, repo, "status", "--porcelain"); strings.TrimSpace(status) != "" {
		t.Fatalf("成功提交后工作树应干净：\n%s", status)
	}
}

// 已有残留 index.lock 时，写前预检必须在写任何台账文件之前退出（零残留、不动别人的锁）。
func TestNewPreflightFailsBeforeWritesWhenIndexLocked(t *testing.T) {
	repo := setupWriteRepo(t)
	lock := filepath.Join(repo, ".git", "index.lock")
	if err := os.WriteFile(lock, []byte("residual\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	args := &Args{Repo: repo, Title: "预检拦截", Tags: []string{"测试"}, Created: "2026-12-20 12:00:00"}
	_, err := runBoundNew(t, args, &store.WriteLog{})
	if err == nil || !strings.Contains(err.Error(), "Git 索引被锁") {
		t.Fatalf("残留 index.lock 应让预检直接拦住：%v", err)
	}
	if _, statErr := os.Stat(filepath.Join(repo, "ledger")); !os.IsNotExist(statErr) {
		t.Fatalf("预检失败时 ledger 目录都不该建出来：%v", statErr)
	}
	if data, readErr := os.ReadFile(lock); readErr != nil || string(data) != "residual\n" {
		t.Fatalf("预检不能删别人的锁：%q err=%v", data, readErr)
	}
	// 只读命令不进写前预检，索引被锁时也照常能查。
	if code, err := runCommand("owners", &Args{Repo: repo, JSON: true}, &store.WriteLog{}); err != nil || code != ExitOK {
		t.Fatalf("只读命令不该被写前预检拦住：code=%d err=%v", code, err)
	}
}

// 防误收敛：两条成功的同标题 new 仍是两条任务（回滚修复不能把裸跑收敛成同一条）。
func TestNewBareRerunAfterSuccessStillCreatesTwo(t *testing.T) {
	repo := setupWriteRepo(t)
	for i := 0; i < 2; i++ {
		args := &Args{Repo: repo, Title: "同标题两次", Tags: []string{"测试"}, Created: "2026-12-20 12:00:00"}
		code, err := runBoundNew(t, args, &store.WriteLog{})
		if err != nil || code != ExitOK {
			t.Fatalf("第 %d 次 new 应成功：code=%d err=%v", i+1, code, err)
		}
	}
	tasks, err := store.NewTaskStore(repo, core.PoolRel, nil).All()
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 2 {
		t.Fatalf("连续两次成功 new 应建两条（不按标题误收敛），实际 %d 条", len(tasks))
	}
	if n := countFilesUnder(t, filepath.Join(repo, "ledger", "worklog")); n != 2 {
		t.Fatalf("应有两篇过程文档，实际 %d 篇", n)
	}
}

// 非 git 仓库 / --no-sync 不回滚：台账文件照写留在原地。
func TestNewNonGitAndNoSyncKeepFiles(t *testing.T) {
	t.Run("非 git 仓库", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("TASK_LEDGER_HOME", home)
		idDir := filepath.Join(home, ".taskledger")
		if err := os.MkdirAll(idDir, 0o777); err != nil {
			t.Fatal(err)
		}
		identity := "{\n  \"uuid\": \"11111111-2222-4333-8444-555555555555\",\n  \"name\": \"Tester\"\n}\n"
		if err := os.WriteFile(filepath.Join(idDir, "identity.json"), []byte(identity), 0o644); err != nil {
			t.Fatal(err)
		}
		repo := t.TempDir()
		args := &Args{Repo: repo, Title: "无 git 也能建", Tags: []string{"测试"}, Created: "2026-12-20 12:00:00"}
		code, err := runBoundNew(t, args, &store.WriteLog{})
		if err != nil || code != ExitOK {
			t.Fatalf("非 git 仓库应照写本地：code=%d err=%v", code, err)
		}
		if _, err := os.Stat(filepath.Join(repo, "ledger", "pool.json")); err != nil {
			t.Fatalf("非 git 仓库的台账文件不该被回滚删掉：%v", err)
		}
	})
	t.Run("no-sync", func(t *testing.T) {
		repo := setupWriteRepo(t)
		args := &Args{Repo: repo, Title: "no-sync 照写", Tags: []string{"测试"}, Created: "2026-12-20 12:00:00", NoSync: true}
		code, err := runBoundNew(t, args, &store.WriteLog{})
		if err != nil || code != ExitOK {
			t.Fatalf("--no-sync 应照写本地：code=%d err=%v", code, err)
		}
		if _, err := os.Stat(filepath.Join(repo, "ledger", "pool.json")); err != nil {
			t.Fatalf("--no-sync 写入的文件不该被回滚删掉：%v", err)
		}
		if got := len(strings.Split(strings.TrimSpace(gitIn(t, repo, "log", "--oneline")), "\n")); got != 1 {
			t.Fatalf("--no-sync 不该产生提交，提交数 %d", got)
		}
	})
}

// AlreadyDone / HEAD 已变化 / 回滚本身失败：都不能谎报「已回滚」，退回带 --id 的旧语义。
func TestNewCommitFailureFallbacks(t *testing.T) {
	repo := setupWriteRepo(t)
	g := &GitRepo{Repo: repo}
	cause := errors.New("boom")
	keep := filepath.Join(repo, "ledger", "worklog", "202612", "doc.md")
	if err := os.MkdirAll(filepath.Dir(keep), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keep, []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	makeLog := func() *store.WriteLog {
		log := &store.WriteLog{}
		before, had, err := store.Snapshot(keep)
		if err != nil {
			t.Fatal(err)
		}
		log.RecordPresync(keep, before, had)
		log.Record(keep, true, false)
		return log
	}

	t.Run("AlreadyDone 不删残留", func(t *testing.T) {
		res := &actions.Result{AlreadyDone: true, Payload: map[string]any{"tid": "tid-1"}}
		err := newCommitFailure(g, makeLog(), res, true, g.Head(), cause)
		if err == nil || !strings.Contains(err.Error(), "--id tid-1") || strings.Contains(err.Error(), "已回滚") {
			t.Fatalf("AlreadyDone 应退回带 --id 的旧语义：%v", err)
		}
		if _, statErr := os.Stat(keep); statErr != nil {
			t.Fatalf("AlreadyDone 不该删除已有文件：%v", statErr)
		}
	})
	t.Run("HEAD 已变不回滚", func(t *testing.T) {
		res := &actions.Result{Payload: map[string]any{"tid": "tid-2"}}
		err := newCommitFailure(g, makeLog(), res, true, "0000000000000000000000000000000000000000", cause)
		if err == nil || !strings.Contains(err.Error(), "HEAD") || !strings.Contains(err.Error(), "--id tid-2") {
			t.Fatalf("HEAD 变化应不自动回滚并带 --id：%v", err)
		}
		if _, statErr := os.Stat(keep); statErr != nil {
			t.Fatalf("HEAD 变化时不该回滚文件：%v", statErr)
		}
	})
	t.Run("回滚失败不谎报", func(t *testing.T) {
		log := &store.WriteLog{}
		bad := filepath.Join(repo, "no-such-parent", "file.md")
		log.RecordPresync(bad, []byte("x\n"), true)
		res := &actions.Result{Payload: map[string]any{"tid": "tid-3"}}
		err := newCommitFailure(g, log, res, true, g.Head(), cause)
		if err == nil || !strings.Contains(err.Error(), "回滚也没做干净") || !strings.Contains(err.Error(), "--id tid-3") {
			t.Fatalf("回滚失败应如实说明并带 --id：%v", err)
		}
	})
}
