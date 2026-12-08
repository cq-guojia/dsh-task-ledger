# 宿主会话交接 API：把任务交给大模型的可行链路

| 项 | 值 |
|---|---|
| 用途 | 看板「继续 / 结束」起会话并发预置提示词 |
| 适用版本 | host 侧 `ctx.agents.create` / `agentDefaultModel` / `AgentOptions` 已按 `@deepseek-ai/dsh-agent` / `dsh-agent-default-model` / `dsh-api-session-controller` / `dsh-llm` / `dsh-llm-deepseek` @**0.2.2-rc.5** 复核；client 侧坐标仍为 0.2.0-rc.2 线（个别 0.1.7-rc.2） |
| 版本真源 | 上述 rc.5 包的解包产物 `src/**`、`lib/types/**`、`lib/index.js`（含 `dsh-llm-deepseek` `src/model-info.ts` 的 `defaultEffort`）；client 侧仍引 `lib/client.js` 与同栈仓 `dsh-task-dispatch-table` 的 `src/dispatch.ts` / `src/client/session-view.ts` |
| 复核日期 | 2026-12-08（host 侧 rc.5 复核；client 侧 2026-10-16） |

## 一、结论

**浏览器半（client）没有「往任意会话发自由文本」的官方 API。** 本插件只在自己刚创建的会话上发首条 user message。

2026-11-17 收敛：**两个动作合成一条链路**，差别只有 `policy` 一个字段 ——

| 动作 | 半侧 | 起会话 → 发消息 | 真源 |
|---|---|---|---|
| 「继续」`policy: "resume"` | host | `ctx.agents.create()` → `agent.send()` | `packages/plugin/src/host/services/session.service.ts` |
| 「完成（由 Agent 结案）」`policy: "close"` | host | 同上 + 服务端作业记录 + `agent.whenIdle()` 结算 | 同上 + `session-job.store.ts` |

页面不再自己建会话；作业状态走核心任务中心（见 [overview.md §2.3](../architecture/overview.md)）。
「跑完了」的宿主官方信号是 `agent.whenIdle()`（`@deepseek-ai/dsh-agent@0.2.2-rc.5` `lib/types/runtime-types.d.ts:192`），
另有 `agent/status` 事件（同文件 `:280`）可用来观察 `idle ⇄ running`。

宿主没有 system prompt 参数（见 §二），所以注入的提示词只能是首条 user message，**是软约束，不是系统级硬规则**。

## 二、逐条事实与出处

| API | 半侧 | 事实 | 出处 |
|---|---|---|---|
| `sessions.binding(id)` | client | 只查已物化 scope，**从不创建** | `dsh-api-session-controller` `lib/client.js:3406`（0.1.7-rc.2） |
| `sessions.retain(target, {source, signal?})` | client | 物化 scope 的正解（内部触发 `manager.get(id).open()`） | 同上 `:3409` → `:3472` |
| `sessions.fork({sessionId, atSeq?, increaseTitle?})` | client | 开分支；省略 `atSeq` = 最新已完成 turn 前缀；失败抛 `SessionForkError` | `contract/sessions.d.ts:124`；`lib/client.js:3343` |
| `uiWorkspace.openSession(id)` | client | 官方导航：自己 `retain('mainView')` + `selection.set` + `selectPanel(null)`；插件**不得**自己 retain `mainView` | `dsh-client-ui-workspace` `lib/client.js:819` → `:968-991` |
| `layout.selectPanel(id \| null)` | client | 切主面板 / 回会话；未注册 id 抛错且保持当前选择 | `dsh-client-ui-layout` `lib/types/client/service.d.ts:17-32` |
| `sessions.create({cwd}\|{workspaceId})` | client | 建会话；`cwd` / `workspaceId` 二选一，同给即 bad-request | `contract/sessions.d.ts:88-93`；二选一规则见本插件 `close-session.ts` 头注（**UNVERIFIED** 精确行号） |
| `face.prompt(content, mode)` | client | 会话句柄上发 user message，`mode` 取 `queue` / `steer`；返回 `{ok:false}` 要按失败处理 | `contract/session.d.ts:82-117`（同上，**UNVERIFIED**） |
| `remote.commands.execute(sessionId, line, args)` | client | **只能发斜杠命令**：host 侧 `parseCommand()` 正则 `^\/[a-z][a-z0-9_-]*`，不带斜杠静默无反应 | 调用例 `dsh-session-title-pattern/lib/client.js:1105`；装配 `dsh-api-remotes/lib/client.js`（**UNVERIFIED** 精确行号） |
| `ctx.agents.create(...)` | host | 自建会话并驱动模型（自带 `sessions.prepare + enter + announce`）；**禁止**预建会话再驱动（撞 `already exists`）。`agentOptions` 接受 `provider/model/reasoningEffort/maxTokens`，effort 缺省 = 适配器默认 | 同栈仓 `dispatch.ts:519-548`；签名 `host.ts:105-120`；`dsh-agent@0.2.2-rc.5` `lib/types/runtime-types.d.ts:27-36`、`lib/types/index.d.ts:81` |
| `agent.send(message, target: 'next-turn'\|'next-step', wakeup)` | host | 往会话发 user message | `dispatch.ts:627-634`；类型 `@deepseek-ai/dsh-agent` `runtime-types.d.ts`（**UNVERIFIED** 行号） |
| `agent.inject(message)` | host | 排进最近 pre-step，**不唤醒 driver** | `@deepseek-ai/dsh-agent` `lib/types/runtime-types.d.ts:237` |
| `goals.create(agent, {objective, maxGoalRounds?})` | host | 持久目标 + 自动续跑轮 | `@deepseek-ai/dsh-goal` `lib/types/index.d.ts:54`（**UNVERIFIED**） |
| `ctx.attachments.saveFile({data, name?})` | host | 存附件，`FileAttachmentRef = {attachmentId, name, bytes}`（**无路径**）；发模型前被 `projectFilesToText` 换成一行文字 | `dsh-attachment` `lib/types/types.d.ts:34-41`；`dsh-llm` `lib/types/content.js:107-135`（**UNVERIFIED**） |
| 会话启动注入口 | — | **无 system prompt 参数**：`SessionCreateRequest = {workspaceId?, cwd?, sessionId?, agentPreset?}`；`AgentOptions` 仅 `provider/model/reasoningEffort/maxTokens`（rc.5 已核实）。预置指令的可行位 = 首条 user message / agent preset 的 prompt sections / `AGENTS.md` 发现链（root→cwd） | `dsh-api-session-controller@0.2.2-rc.5` `lib/types/types.d.ts:266`；`dsh-agent@0.2.2-rc.5` `lib/types/runtime-types.d.ts:27-36` |
| `agentDefaultModel.currentSelection()` | host | 返回 `ModelSelection = {provider, model, reasoningEffort?}`；effort 未配置时**键不存在**，不等于「用默认值填好」。调用方必须原样透传，否则适配器补自己的默认（未另配时 `deepseek-flash` = `high`） | `dsh-agent-default-model@0.2.2-rc.5` `src/index.ts:34-42,67-73`；`dsh-agent@0.2.2-rc.5` `lib/types/types.d.ts:69-76`；宿主自己的用法 `dsh-api-session-controller` `src/agent.ts:453-459`；适配器默认 `dsh-llm-deepseek@0.2.2-rc.5` `src/model-info.ts:89-99` |
| 会话内改模型/强度 | host | `selectModel()` 先 `llm.resolveCallConfig` 校验，再 `agent.model.select()`，并把选择回写成默认模型设置；无效 effort 在请求期抛 `UNSUPPORTED_REASONING_EFFORT`，不 clamp、不重试 | `dsh-api-session-controller@0.2.2-rc.5` `src/commands.ts:162-183`；`dsh-llm@0.2.2-rc.5` `src/index.ts:937-952` |

社区插件实现过「浏览器半直发自由文本」，但其依赖的宿主 API 本地未验证，本插件不押注其上。

## 三、预置提示词的真源

认领 / 释放 / 移交由 host 代跑 `progress`（不开会话）；只有「继续」和「结束」起会话，见 [overview.md](../architecture/overview.md) 的不变量。

提示词正文的唯一真源是 `packages/plugin/src/client/prompts.ts`。本文只记宿主链路事实，**不复刻正文、不在此维护文案**；改提示词改源码，不改本文。

| 导出 | 用途 | 形态 |
|---|---|---|
| `continuePrompt()` | 「继续」 | 只读汇报：读任务与过程文档 → 输出三块 → 停下 |
| `closePrompt()` | 「完成（由 Agent 结案）」 | 读 → 总结 → 用 skill 正常结案；用户留言插在正文与硬约束之间，空留言删掉整节 |

两条铁律见源码头注：只依赖「任务号」与「task-ledger skill 存在」，不写命令、脚本路径、过程文档章节名，也不复述环境 —— skill 或过程文档模板改了，提示词不用跟着改；中英各一份，由 `isEnglish()` 比对自家字典决定（界面语言只有浏览器半知道，所以放在 client）。

### 会话创建的四条硬事实（仅 host 半链路）

以下四条约束 `agents.create()`（现在是**唯一**的起会话方式，两个动作共用）。

| 事实 | 后果 |
|---|---|
| `agents.create` 不 mount preset ⇒ agent 落到「空的全局层」，只有根作用域的东西，**fs / bash 全无** | 必须在 `setup(agentCtx)` 里 `agentPresets.mount(agentCtx, presetId)`，并把 `presetId` 写进 `meta.agentPreset` |
| `agentOptions.provider/model` 缺省 **≠** 走宿主默认 | 用户不选模型时由插件读 `ctx.get('agentDefaultModel').currentSelection()` 补；补不到就报错，不建会话 |
| `currentSelection().reasoningEffort` 必须与 provider/model **一起透传**（rc.5 已核实） | 漏传 ≠「用宿主默认」：宿主视作调用方没指定，适配器补自己的默认（未另配时 `deepseek-flash` = `high`，`dsh-llm-deepseek@0.2.2-rc.5` `src/model-info.ts:89-99`），用户配的 `max` 永远不生效。`resolveRoute()` 是唯一收口，两条链路共用 |
| `meta.cwd` 只决定会话 cwd，**不会**自动归进工作区 | 建完要调该工作区实体的 `attachSession(sessionId)`，否则侧栏找不到这个会话 |

## 四、复核方式（宿主升级后）

```bash
npm view @deepseek-ai/dsh-api-session-controller dist-tags --json   # 取与宿主一致版本
cd /tmp && npm pack @deepseek-ai/dsh-api-session-controller@<版本> @deepseek-ai/dsh-client-ui-workspace@<版本> @deepseek-ai/dsh-agent@<版本> @deepseek-ai/dsh-agent-default-model@<版本> && tar xzf *.tgz
# 看五处：ISessions 是否新增 send/submit 类方法（contract/sessions.d.ts）
#         agents.create 签名是否变（若解包可得）
#         uiWorkspace.openSession 是否仍在（lib/client.js）
#         currentSelection() 是否仍返回 reasoningEffort（dsh-agent-default-model lib/index.js）
#         宿主自己建会话的 agentOptions() 是否仍带 effort（dsh-api-session-controller lib/index.js）
```

## 更新日志

- 2026-11-07 23:03:03：按 koc-code-docwriter 槽位迁移，剔除过程稿并统一标题头
- 2026-11-12 08:54:50：结论改为两条起会话链路；删过时模板正文，改为 prompts.ts 唯一真源指针
- 2026-12-08：host 侧按 0.2.2-rc.5 源码复核；补 `currentSelection()` 的 `reasoningEffort` 透传契约与会话内改强度的校验链路；「三条硬事实」扩为四条；修正 issue #7（`resolveRoute` 漏传导致会话恒为 high）
