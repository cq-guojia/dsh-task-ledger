package shell

import (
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
