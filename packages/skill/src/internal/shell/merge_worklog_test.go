package shell

import (
	"strings"
	"testing"
)

const worklogBase = "# 20261201-0000-测试-1234: 测试标题\n\n" +
	"- **Status**: doing · 2026-12-01 00:00:00 · @a · uuid\n" +
	"- **Created**: 2026-12-01 00:00:00 · @a · uuid\n\n" +
	"## Execution Log\n\n" +
	"- 共有行\n"

// 表头按 key 在固定位置合，不能被当作正文追加到 EOF。
func TestMergeWorklogHeaderMergedInPlace(t *testing.T) {
	ours := strings.Replace(worklogBase, "- **Status**: doing", "- **Status**: done", 1) +
		"- 远端新增\n"
	theirs := worklogBase + "- 本地新增\n"

	text, hard := MergeWorklog(worklogBase, ours, theirs)
	if hard {
		t.Fatalf("两边改的表头 key 不同，不该报硬冲突：\n%s", text)
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if len(lines) < 4 || lines[2] != "- **Status**: done · 2026-12-01 00:00:00 · @a · uuid" ||
		lines[3] != "- **Created**: 2026-12-01 00:00:00 · @a · uuid" {
		t.Fatalf("表头没有在原位置按 key 合并：\n%s", text)
	}
	if strings.Count(text, "- **Status**:") != 1 || strings.Count(text, "- **Created**:") != 1 {
		t.Errorf("表头 key 重复了：\n%s", text)
	}
	for _, want := range []string{"- 共有行", "- 远端新增", "- 本地新增"} {
		if !strings.Contains(text, want) {
			t.Errorf("正文丢了 %q：\n%s", want, text)
		}
	}
	if !strings.HasSuffix(text, "\n") {
		t.Errorf("末尾换行丢了：\n%q", text)
	}
}

// 两边把同一个表头 key 改成不同值 ⇒ 标准冲突标记 + hard=true。
func TestMergeWorklogHeaderConflict(t *testing.T) {
	ours := strings.Replace(worklogBase, "- **Status**: doing", "- **Status**: done", 1)
	theirs := strings.Replace(worklogBase, "- **Status**: doing", "- **Status**: canceled", 1)

	text, hard := MergeWorklog(worklogBase, ours, theirs)
	if !hard {
		t.Fatalf("同一个表头 key 被两边改过，必须 hard=true：\n%s", text)
	}
	for _, mark := range []string{"<<<<<<< 远端", "- **Status**: done", "=======", "- **Status**: canceled", ">>>>>>> 本地"} {
		if !strings.Contains(text, mark) {
			t.Errorf("缺冲突标记/内容 %q：\n%s", mark, text)
		}
	}
	// 没冲突的 key 仍按原位保留，没被拖去文件末尾。
	if !strings.Contains(text, "- **Created**: 2026-12-01 00:00:00 · @a · uuid") {
		t.Errorf("未冲突的 Created 行丢了：\n%s", text)
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "<<<<<<<") && i > 5 {
			t.Errorf("表头冲突标记应留在表头块里，实际在第 %d 行：\n%s", i, text)
			break
		}
	}
}

// 三边完全相同的重复表头块必须逐字节保留，不能只留每个 key 的第一行。
func TestMergeWorklogIdenticalDuplicateHeadersPreserved(t *testing.T) {
	base := "# T\n\n- **Tags**: one\n- **Tags**: two\n\n## Execution Log\n\n- common\n"

	text, hard := MergeWorklog(base, base, base)
	if hard {
		t.Fatalf("三边完全相同的重复表头不该硬冲突：\n%s", text)
	}
	if text != base {
		t.Fatalf("重复表头没有逐字节保留：\n got %q\nwant %q", text, base)
	}
}

// 重复表头各边不一致 ⇒ 标准冲突标记，双方每一行都在，且 hard=true。
func TestMergeWorklogDivergentDuplicateHeadersConflict(t *testing.T) {
	base := "# T\n\n- **Tags**: one\n- **Tags**: two\n\n## Execution Log\n\n- common\n"
	ours := "# T\n\n- **Tags**: one\n- **Tags**: remote\n- **Tags**: remote-extra\n\n## Execution Log\n\n- common\n"
	theirs := "# T\n\n- **Tags**: one\n- **Tags**: local\n\n## Execution Log\n\n- common\n"
	want := "# T\n\n<<<<<<< 远端\n- **Tags**: one\n- **Tags**: remote\n- **Tags**: remote-extra\n=======\n- **Tags**: one\n- **Tags**: local\n>>>>>>> 本地\n\n## Execution Log\n\n- common\n"

	text, hard := MergeWorklog(base, ours, theirs)
	if !hard {
		t.Fatalf("重复表头各边不一致，必须 hard=true：\n%s", text)
	}
	if text != want {
		t.Fatalf("重复表头冲突没有保留双方全部行：\n got %q\nwant %q", text, want)
	}
}

// 两边改了同一条正文行 ⇒ 标记 + hard=true。
func TestMergeWorklogSameBodyLineConflict(t *testing.T) {
	ours := strings.Replace(worklogBase, "- 共有行", "- 远端版本", 1)
	theirs := strings.Replace(worklogBase, "- 共有行", "- 本地版本", 1)

	text, hard := MergeWorklog(worklogBase, ours, theirs)
	if !hard {
		t.Fatalf("同一行被两边改过，必须 hard=true：\n%s", text)
	}
	for _, want := range []string{"<<<<<<< 远端", "- 远端版本", "=======", "- 本地版本", ">>>>>>> 本地"} {
		if !strings.Contains(text, want) {
			t.Errorf("缺冲突标记/内容 %q：\n%s", want, text)
		}
	}
}

// 执行日志两边各自追加 ⇒ 两边都保留，不误报冲突。
func TestMergeWorklogExecutionLogUnion(t *testing.T) {
	ours := worklogBase + "- 远端执行\n- 两边都写的\n"
	theirs := worklogBase + "- 本地执行\n- 两边都写的\n"

	text, hard := MergeWorklog(worklogBase, ours, theirs)
	if hard {
		t.Fatalf("两边各自追加，不该 hard=true：\n%s", text)
	}
	for _, want := range []string{"- 共有行", "- 远端执行", "- 本地执行"} {
		if !strings.Contains(text, want) {
			t.Errorf("追加行丢了 %q：\n%s", want, text)
		}
	}
	if strings.Count(text, "- 两边都写的") != 1 {
		t.Errorf("两边一样的追加行不该重复：\n%s", text)
	}
}

// 只有一边改了正文行 ⇒ 就地采纳那一边的版本。
func TestMergeWorklogOneSideBodyChange(t *testing.T) {
	ours := strings.Replace(worklogBase, "- 共有行", "- 远端改的", 1)

	text, hard := MergeWorklog(worklogBase, ours, worklogBase)
	if hard {
		t.Fatalf("单边改动不该 hard=true：\n%s", text)
	}
	if !strings.Contains(text, "- 远端改的") || strings.Contains(text, "- 共有行") {
		t.Errorf("单边改动没有就地采纳：\n%s", text)
	}
}

// 两边改的是不同正文行 ⇒ 各自就地采纳，不误报冲突。
func TestMergeWorklogDifferentBodyLines(t *testing.T) {
	base := worklogBase + "- A\n- B\n"
	ours := strings.Replace(base, "- A", "- 远端A", 1)
	theirs := strings.Replace(base, "- B", "- 本地B", 1)

	text, hard := MergeWorklog(base, ours, theirs)
	if hard {
		t.Fatalf("不同行被改不该冲突：\n%s", text)
	}
	if !strings.Contains(text, "- 远端A") || !strings.Contains(text, "- 本地B") {
		t.Errorf("两边各自的改动没都留下：\n%s", text)
	}
	if strings.Contains(text, "<<<<<<<") {
		t.Errorf("不该留冲突标记：\n%s", text)
	}
}

// 表头按固定顺序输出，不跟输入里的先后走。
func TestMergeWorklogHeaderFixedOrder(t *testing.T) {
	base := worklogBase
	ours := "# 20261201-0000-测试-1234: 测试标题\n\n" +
		"- **Tags**: 甲, 乙\n" +
		"- **Status**: doing · 2026-12-01 00:00:00 · @a · uuid\n" +
		"- **Created**: 2026-12-01 00:00:00 · @a · uuid\n" +
		"- **Sealed**: 2026-12-02 00:00:00 · @a · uuid\n\n" +
		"## Execution Log\n\n- 共有行\n"

	text, hard := MergeWorklog(base, ours, base)
	if hard {
		t.Fatalf("单边新增表头不该冲突：\n%s", text)
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	want := []string{
		"- **Tags**: 甲, 乙",
		"- **Status**: doing · 2026-12-01 00:00:00 · @a · uuid",
		"- **Created**: 2026-12-01 00:00:00 · @a · uuid",
		"- **Sealed**: 2026-12-02 00:00:00 · @a · uuid",
	}
	if len(lines) < 2+len(want) {
		t.Fatalf("表头行数不对：\n%s", text)
	}
	for k, key := range want {
		if lines[2+k] != key {
			t.Errorf("表头第 %d 行是 %q，期望 %q：\n%s", k, lines[2+k], key, text)
		}
	}
}

// 末尾有无换行按正文来源原样保留。
func TestMergeWorklogTrailingNewline(t *testing.T) {
	base := strings.TrimSuffix(worklogBase, "\n")
	ours := base + "\n- 远端执行"
	theirs := base + "\n- 本地执行"
	text, hard := MergeWorklog(base, ours, theirs)
	if hard {
		t.Fatalf("不该冲突：\n%s", text)
	}
	if strings.HasSuffix(text, "\n") {
		t.Errorf("三边都没末尾换行时不能凭空加一个：%q", text)
	}
	withNL, _ := MergeWorklog(worklogBase, worklogBase+"- x\n", worklogBase+"- y\n")
	if !strings.HasSuffix(withNL, "\n") {
		t.Errorf("末尾换行丢了：%q", withNL)
	}
}
