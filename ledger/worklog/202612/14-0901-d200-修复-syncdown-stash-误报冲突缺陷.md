# 20261214-0901-d200-修复-syncdown-stash-误报冲突缺陷: 修复 SyncDown stash 误报冲突缺陷

- **Tags**: 同步, 暂存, 写命令
- **Status**: done · 2026-12-14 13:08:07 · @GuoJia-Agent · 8d557c6d-7c93-43ac-8c73-5d623e82e1c6
- **Created**: 2026-12-14 09:01:54 · @GuoJia-Agent · 8d557c6d-7c93-43ac-8c73-5d623e82e1c6
- **Sealed**: 2026-12-14 13:08:07 · @GuoJia-Agent · 8d557c6d-7c93-43ac-8c73-5d623e82e1c6

<!-- Header lines are maintained by the script, fixed order: Tags → Status → Created → Sealed.
     The `- **Tags**: …` line is inserted at the top by new --tags; omitted when there are no tags
     (category goes to the ledger and history only, never into this document).
     The `- **Sealed**: …` line is appended on close. -->

## Background

用户报删除任务后报「同步槽位：启动准备（失败：删除失败：gitadd失败：fatal: Unable to create '…/.git/index.lock': File exists）」。核实后分两件事：一是 SyncDown 旧实现用 `git stash push -- <rel>` + 裸 `git stash pop` 且把非零一律当冲突，是误报真凶（非真版本冲突）；二是失败 toast 把 git 英文原文抽路径截 24 字，显示成「gitadd失败：fatal:Unabletoc…」莫名串。

## To Do

无。两件事都已处理并发版；mp-taro-kit 那两条删除记录经核实无内容冲突（worklog 均 `Status: deleted`、owners 已摘除、无冲突标记），仅余 `.git/index.lock` 残留锁待人工删除。

## Next

无待办，本任务结案。后续若再遇 index.lock：确认无其它 git / 编辑器在动该仓库后，删掉仓库内 `.git/index.lock` 再重跑——脚本不自动删锁（无法排除别的机器经共享目录持有活锁，误删损坏索引）。

## Process

- 根因（gitops.go 旧 SyncDown）：stash push 返回码被忽略 + 裸 `git stash pop`（`stash@{0}`）+ 非零硬编码成冲突；证据当时 `HEAD == origin/main`、两侧 blob 相同、无 `<<<<<<<` 标记、残留 stash 里是 dade 的工作日志。改为架构 D：SyncDown 去掉 stash，脏 / 领先 / 未跟踪路径全跳过，远端差异挪到推送阶段用 `MergeWorklog` 三路合并。
- toast 换行核实：核心 `dsh-plugin-core@0.48.0` 任务 toast 走 `coordinator.ts:175 deliverToast({title: formatDisplayTitle(...)})` → `api.ts:327 notifyCard` → `notify(message)`，`message` 由 `MarqueeText`（`ui/display/MarqueeText.ts`）单行跑马灯渲染；`whiteSpace:'pre-line'` 只在核心自带 `Toast` 组件的 `description` 字段，任务 toast 不传 ⇒ 插件侧做不到多行，按用户「不支持就算了」放弃。
- 自动清锁评估：`.git/index.lock` 可能是活锁也可能是残留；本机 `pgrep` 查不到不能证明无占用（别的机器经共享目录 / 编辑器 libgit2 调用 / exec 间隙均可能持有）；误删活锁损坏索引，比提交失败严重 ⇒ 不做自动删锁，只把手动步骤写清楚。
- 错误提示修复（`gitops.go:318` `stageFail`）：失败消息第一行中文人话结论、git 原话降第二行、处理指引第三行；index.lock 单独点名给手动步骤。核心只取 reason 第一行抽路径截 24 字，实测新首行「Git 索引被锁，改动没丢、提交未完成」24 字内完整保留、无省略号。
- 验证：`npm test`（go vet + go test 全包）、gofmt、`git diff --check`、plugin `verify`（build + typecheck + skill/UI/路由）全过；4 平台二进制重编，源与 plugin 副本 checksum 全 MATCH；codelint 7 条经核实均非本次引入（6 条为项目约定入库的二进制产物、1 条 golangci-lint 读到空配置的环境问题，`go vet` 已过）。

## Conclusion

SyncDown stash 误报冲突已修并发版 `skill-v1.3.63 / plugin-v0.2.12`（commit b24fbc5d）；失败 toast 莫名串已修（错误提示首行中文化 + index.lock 明确手动步骤），本轮再次发版 `skill-v1.3.64 / plugin-v0.2.13`。toast 多行核心不支持、自动删锁不安全，两项明确不做并已在提示/文档说明。mp-taro-kit 两条删除记录数据正确、无冲突。

## Execution Log

<!-- Maintained by the script: appended by new / claim / set / release / log / close. Do not edit.
     Backfill with: progress log --id 20261214-0901-d200-修复-syncdown-stash-误报冲突缺陷 --note "...". -->
- 2026-12-14 09:01:54 · new · @GuoJia-Agent · 8d557c6d-7c93-43ac-8c73-5d623e82e1c6 · created
- 2026-12-14 09:13:49 · claim · @GuoJia-Agent · 8d557c6d-7c93-43ac-8c73-5d623e82e1c6 · claimed → doing
- 2026-12-14 09:35:14 · log · @GuoJia-Agent · 8d557c6d-7c93-43ac-8c73-5d623e82e1c6 · 删除 SyncDown 的 stash/pop（gitops.go:281），脏 worklog 改为推送阶段由 MergeWorklog 三路合并；npm test 与 plugin verify 全过，四平台二进制已重建同步
- 2026-12-14 09:40:06 · log · @GuoJia-Agent · 8d557c6d-7c93-43ac-8c73-5d623e82e1c6 · 已发版 skill-v1.3.63 / plugin-v0.2.12：commit b24fbc5d，main 与双 tag 均已推送
- 2026-12-14 13:06:48 · log · @GuoJia-Agent · 8d557c6d-7c93-43ac-8c73-5d623e82e1c6 · 错误提示首行改为中文人话（gitops.go:318 stageFail）、index.lock 给手动解锁步骤；toast 多行核心不支持、自动删锁不安全两项明确不做；填完前五节准备结案发版
- 2026-12-14 13:08:07 · close · @GuoJia-Agent · 8d557c6d-7c93-43ac-8c73-5d623e82e1c6 · sealed: SyncDown stash 误报冲突已修（架构 D：去 stash + 推送阶段 MergeWorklog 三路合并），失败 toast 首行改中文人话 + index.lock 手动解锁步骤；toast 多行核心不支持、自动删锁不安全两项明确不做。npm test / plugin verify 全过，双版本已 bump 待发版。
