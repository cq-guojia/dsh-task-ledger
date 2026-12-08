# 20261208-1330-b40d-修复起会话丢失-reasoningeffort: 修复起会话丢失 reasoningEffort

- **Tags**: 会话模型, 推理强度, 宿主接口
- **Status**: done · 2026-12-08 14:02:47 · @GuoJia-Agent · 8d557c6d-7c93-43ac-8c73-5d623e82e1c6
- **Created**: 2026-12-08 13:30:15 · @GuoJia-Agent · 8d557c6d-7c93-43ac-8c73-5d623e82e1c6
- **Sealed**: 2026-12-08 14:02:47 · @GuoJia-Agent · 8d557c6d-7c93-43ac-8c73-5d623e82e1c6

<!-- Header lines are maintained by the script, fixed order: Tags → Status → Created → Sealed.
     The `- **Tags**: …` line is inserted at the top by new --tags; omitted when there are no tags
     (category goes to the ledger and history only, never into this document).
     The `- **Sealed**: …` line is appended on close. -->

## Background

Issue：https://github.com/cq-guojia/dsh-task-ledger/issues/7 —— 台账「继续」起的会话丢失 reasoningEffort，恒为 high。

- 现象：宿主 `agent-default-model` 配成 `deepseek-flash + reasoningEffort: max` 后，从台账点「继续」或「交给 Agent 结案」起的会话，请求头仍是 `reasoningEffort: "high"` 且 `adapterDefaults.reasoningEffort: true`；命令行起的会话、子代理都是 max。
- 范围（用户 2026-12-08 明确）：**只针对宿主 0.2.2-rc.5**（插件 0.2.8），其他版本不纳入结论。
- 要求：先确认是不是我们的 bug，再给非补丁式、健壮的改法，并做交叉验证。

## To Do

- 已完成（2026-12-08，用户明确说「那就改吧」）：按定稿方案改源码四处、新增自检脚本并挂进 verify、按 rc.5 更新 `dsh-session-handoff.md`、`npm run verify` 全过、`koc-codelint` 全过，dist 已随 build 重建。
- 已发版（2026-12-08）：commit `82e5970`、push `main`、tag `plugin-v0.2.9` 已推远端；版本与 `dist/client.js` 构建戳一致为 0.2.9；未动 `skill-v*`。
- 待用户：真机复现验证（宿主 0.2.2-rc.5）：默认模型配 `max`，从台账点「继续」，看首个请求头是否为 `max` 且不再有 `adapterDefaults.reasoningEffort: true`。用户已说明本机无该模型，无法代验。
- 发版：只升 `plugin-v0.2.9`（未动 skill，不动 `skill-v*`），需用户明确说「发版」。
- 另一个既有缺陷（本次不做，建议单独立项）：首轮模型请求失败时，结案作业会被折成 `failed: still-open`（toast 显示「失败：still-open」，不是真因），「继续」路径还会先弹「继续已开始」。任何 turn 报错都这样，非本次引入，但会把 effort 配置错误的真相盖住。

## Next

- 向用户交付「改前/改后」证据（`resolveRoute` 的 dist diff + verify-session-route 9 条 PASS）；等真机验证确认；拿到明确指令才 commit（commit 前 dist 已在本次 build 中更新）。

## Process

### 一、诊断结论：是插件的 bug，根因唯一

`resolveRoute()` 只把宿主 selection 的 `provider` / `model` 复制进 `agentOptions`，**丢掉 `reasoningEffort`**；宿主 0.2.2-rc.5 在 effort 缺省时按适配器 `defaultEffort` 补齐，`deepseek-flash` 的适配器默认正是 `high`，所以台账起的会话每一步都是 high。

关键证据（均为 0.2.2-rc.5 实文件）：

| 断言 | 坐标 | 原文 |
|---|---|---|
| `currentSelection()` 返回含 effort 的 selection，未配置时键根本不存在 | `dsh-agent-default-model` `src/index.ts:67-73` | `...reasoningEffort === undefined ? {} : { reasoningEffort }` |
| 宿主 `AgentOptions` 支持 `reasoningEffort` | `dsh-agent` `lib/types/runtime-types.d.ts:27-36` | `reasoningEffort?: ReasoningEffortId \| undefined;` |
| `create` 原样透传 `agentOptions` | `dsh-agent-loop` `src/index.ts:739` | `agentOptions: options.agentOptions ?? {},` |
| 无记录选择时回退到 options 并保留 effort | `dsh-agent` `lib/index.js:190-195` | `return provider && model ? toSelection(provider, model, reasoningEffort) : void 0` |
| 缺省 effort 由适配器默认补齐并标记 | `dsh-llm` `src/index.ts:945`、`:995-998` | `const effective = requested ?? reasoning.defaultEffort` / `{ reasoningEffort: true }` |
| deepseek-flash 默认 effort = high | `dsh-llm-deepseek` `src/model-info.ts:89-99` | `defaultEffort: ... HIGH_REASONING_EFFORT` |
| 宿主自建会话显式传 effort（对照） | `dsh-api-session-controller` `src/agent.ts:453-459` | `get reasoningEffort() { return defaults.currentSelection().reasoningEffort }` |
| 插件收窄接口 + 只拷两字段 | 插件 `src/host/services/session.service.ts:79`、`:98`、`:185-202`、`:255` | `agentOptions: { readonly provider: string; readonly model: string }` / `return { provider: route.provider, model: route.model };` |

已排除的其他可能：会话继承（`randomUUID()` 新建、无 seed/parent，projection 初始为空）、`attachSession`（只写成员关系）、`agentOptions` 合并顺序（`agentOptions ?? {}` 直接覆盖，`agent/request` 瀑布改 effort 会直接抛错）、preset 覆盖（shipped preset registry 不设模型/effort）、创建期兜底（agent-loop 不引用 `agentDefaultModel`）。发布产物 `dist/host/services/session.service.js:61-75` 与 src 同源，线上 0.2.8 确实有这个毛病。

### 二、三方交叉验证发现的问题（方案初稿 → 定稿）

1. **必须改 `resolveRoute` 的返回类型**（`:187`）：只往返回对象里加 `reasoningEffort` 而保留 `{ provider; model }` 签名，TS 对象字面量多余属性检查直接报错。定稿改为 `AgentRoute | undefined`。
2. **读面从写面派生**，别再维护两份字段表：`type SelectionLike = { readonly [K in keyof AgentRoute]?: unknown } | undefined;`。初稿两侧仍各写一份，正是本次 bug 的成因；派生后 `AgentRoute` 加字段，读面自动跟上（拷贝仍需显式，由自检脚本兜）。
3. **空串 / 非字符串必须丢弃**（与 provider/model 同口径 `!== ""`，`session.service.ts:192-195`）：`dsh-agent-default-model` 的 config 是 `z.string().volatile()`，无 `min(1)`，空串能存进去；宿主的 `requested !== void 0` 会让空串变成「显式 effort」并抛 `UNSUPPORTED_REASONING_EFFORT`。
4. **副作用要看清楚**：effort 非法时 `agents.create` 不会失败（创建期只校验 `maxTokens`），失败点在第一轮 `prepareCall`；错误被 driver 吞掉回 idle，于是结案作业判成 `failed: still-open`、`waitTurnSettled` 不抛错；若死得比 100ms 轮询还快，会误报「会话没有起跑」。
5. **验证脚本不能跑 close 分支**（会后台 `waitTurnSettled` 轮询 15s 并触发 `readTasks` 起 ledger 二进制）；只跑 `resume`，import `dist/host/services/session.service.js`（不要 import 插件入口），假 deps 的 `jobs`/`progress` 用抛错 stub。
6. 快照 vs live getter：宿主 getter 的值在 step preparation 才被捕获，而我们在 `create` 后立刻 `send` 唤醒；首步之后就优先用会话已记录的 selection，故**无实际差异**，快照还避免「provider 旧值 + model 新值」的混合读。保持快照。

### 三、定稿改法

```ts
/** 宿主 `AgentOptions` 中本插件实际使用的字段（`dsh-agent@0.2.2-rc.5` `lib/types/runtime-types.d.ts:27`）；maxTokens 刻意不用。 */
interface AgentRoute {
	readonly provider: string;
	readonly model: string;
	/** 适配器维护的取值，缺省 = 走适配器默认；空串/非字符串按缺省处理，不透传。 */
	readonly reasoningEffort?: string;
}

/** 读面从 AgentRoute 派生：宿主返回值一律视为未校验，所以是 unknown。 */
type SelectionLike = { readonly [K in keyof AgentRoute]?: unknown } | undefined;

export interface AgentDefaultModelLike {
	currentSelection(): SelectionLike;
}
```

`resolveRoute`：

```ts
function resolveRoute(defaultModel: AgentDefaultModelLike | undefined): AgentRoute | undefined {
	if (defaultModel === undefined) return undefined;
	try {
		const selection = defaultModel.currentSelection();
		if (
			typeof selection?.provider !== "string" || selection.provider === "" ||
			typeof selection.model !== "string" || selection.model === ""
		)
			return undefined;
		const effort = selection.reasoningEffort;
		return {
			provider: selection.provider,
			model: selection.model,
			...(typeof effort === "string" && effort !== "" ? { reasoningEffort: effort } : {}),
		};
	} catch {
		/* 宿主服务未挂载时读属性会抛：按"没有默认模型"处理 */
	}
	return undefined;
}
```

配套：`:79` 的 `agentOptions: AgentRoute`；`:10` / `:184` 头注改成「provider/model 成对 + reasoningEffort 有值才带」。

### 四、自检设计（新增 `scripts/verify-session-route.mjs`，挂到 verify 链）

- 只走 `policy: "resume"`，`import` 相对路径的 dist 模块（`new URL("../dist/host/services/session.service.js", import.meta.url)`），零依赖、`node:assert/strict`。
- 假 deps：`registry.list` 返回一条 `path` 与入参**精确相等**的 workspace（带 `attachSession`），`agents.create` 捕获 `agentOptions`，`presets`/`sessionTitle` 为 `undefined`，`jobs`/`progress` 为抛错 stub。
- 断言：`kind === "started"`；`provider`/`model` 原样；有 effort 时值原样（如 `max`）；effort 缺省 / 空串 / 非字符串时 `Object.hasOwn(agentOptions, "reasoningEffort") === false`；缺 provider/model 与 `currentSelection()` 抛错时 `assert.rejects(/没有可用的默认模型/)`。
- 顺序：必须排在 `npm run build` 之后（dist 入库，排在 build 前会拿旧产物假绿）。

### 五、人话版因果链与「副作用」边界（2026-12-08 补充）

因果链：

1. 宿主把「这次用哪个模型、多大推理强度」记成一张三栏的单子：`provider` / `model` / `reasoningEffort`。用户在 `agent-default-model` 里配的 `max` 就在第三栏。
2. 宿主自己开会话（CLI、子代理、API 会话）时，把三栏原样交给新 agent。
3. 台账插件开会话时也填这张单子，但代码里把单子画成了**两栏**（`:79`、`:98` 的手写接口），`resolveRoute()` 又手工抄写，只抄了前两栏，第三栏 `reasoningEffort` 在抄写这一步丢了。
4. 新会话没有历史记录，第一步就照 `agentOptions` 这张两栏单子去请求 —— 第三栏是空的。
5. 宿主的规则是「第三栏空 = 调用方没指定」⇒ 让模型适配器填默认值；`deepseek-flash` 的默认值恰好是 `high`，请求头同时标记 `adapterDefaults.reasoningEffort: true`（意思是「这个强度是适配器替你定的」）。
6. 后续每一步都会把这种「适配器给的」强度抹掉再补一次默认，所以**每一步都是 high**，不可能自己变成 max。命令行和子代理没经过第 3 步的手工抄写，所以是 max。

「副作用」的准确含义：

- 不是「修完会冒出一个新 bug」，而是「修完后，一份坏配置不再被我们的丢字段行为掩盖」。
- 坏配置指：`agent-default-model` 里填的 effort 与当前模型**不兼容**（例如换过模型后残留，或手工改配置文件；UI 里选模型时会用 `llm.resolveCallConfig` 预校验，正常选不出来）。修复后，第一轮模型请求会抛 `UNSUPPORTED_REASONING_EFFORT` —— 这与宿主 CLI 会话的行为一致，不是插件特有的。
- 用户看到的表现：「继续」= 先弹「继续已开始」，进会话才看到首轮报错；「交给 Agent 结案」= 错误被 agent driver 吞掉并回到 idle，插件按「会话跑完了但台账还在办」判成 `failed: still-open`，toast 只显示「失败：still-open」，真因被盖住；若失败快于 100ms 轮询，还会误报「会话没有起跑（唤醒未生效）」。
- 这个**失败归因错误是既有的**：任何一轮报错（网络、模型错误都算）都会这样，不是这次改动引入的。本次改动只是让「effort 配错」也走进这个既有表现。
- 方案里对空串 / 非字符串 effort 一律丢弃，正是为了避免最常见的坏值（空串）把会话挡掉；这部分行为与宿主不同，是有意的防御。
- 处理：本次不改失败归因，避免扩大改动面；若要改需单独立项，方向是让结案作业从会话的 error 事件拿真实失败原因，而不是靠「跑完再看台账」推断。

## Conclusion

确认是插件 bug（根因唯一、已在 0.2.2-rc.5 源码逐条坐实），定稿方案已按三轮交叉验证修正 5 处硬问题（返回类型、读面派生、空串口径、副作用告知、自检设计）。**代码已实施**：`session.service.ts` 把 `currentSelection()` 的 `reasoningEffort` 随 provider/model 一起透传进 `agentOptions`，空串/非字符串按缺省丢弃；新增 `verify-session-route.mjs` 自检（9 条断言全过）并挂进 verify；`dsh-session-handoff.md` 按 rc.5 复核更新；`npm run verify`（build + typecheck + 3 个自检脚本）与 `koc-codelint` 全过；dist 已重建。发布前又做了一轮独立代码复核，校正了文档坐标（`SessionCreateRequest` → `types.d.ts:266`、`inject` → `runtime-types.d.ts:237`、`deepseek-flash` 默认值补 `dsh-llm-deepseek/src/model-info.ts:89-99`）、源码头注口径，并补上 `defaultModel === undefined` 分支的自检（现 9 条全过）。**已发版**：commit `82e5970`、push main、tag `plugin-v0.2.9`（远端已确认）；skill 未改。`koc-codelint` 与 `npm run verify` 在 bump 后重跑全过。真机复现验证用户本机无该模型，未做。收尾阶段按 `koc-code-docwriter` 规范补 `docs/architecture/overview.md` 的模型路由单一收口不变量与 `docs/README.md` 索引说明，并用 `changelog` 记三篇文档的更新日志，`docwriter check` 通过（仅历史 worklog 的旧路径 WARN）。文档与代码全部交付，任务结案。

## Execution Log

<!-- Maintained by the script: appended by new / claim / set / release / log / close. Do not edit.
     Backfill with: progress log --id <id> --note "...". -->
- 2026-12-08 13:31:23 · log · @GuoJia-Agent · 8d557c6d-7c93-43ac-8c73-5d623e82e1c6 · 三方交叉验证确认 bug（resolveRoute 丢 reasoningEffort，0.2.2-rc.5 已坐实）；定稿方案修正 5 处硬问题，未实施
- 2026-12-08 13:39:14 · log · @GuoJia-Agent · 8d557c6d-7c93-43ac-8c73-5d623e82e1c6 · worklog 补「人话版因果链与副作用边界」：解释丢字段→适配器默认 high 的六步过程，澄清副作用=坏配置不再被掩盖（非新 bug）
- 2026-12-08 13:50:00 · log · @GuoJia-Agent · 8d557c6d-7c93-43ac-8c73-5d623e82e1c6 · 已实施：session.service.ts 透传 reasoningEffort + 新增 verify-session-route.mjs（9 条 PASS）+ 文档按 rc.5 同步；verify 与 codelint 全过，未 commit/tag
- 2026-12-08 13:58:44 · log · @GuoJia-Agent · 8d557c6d-7c93-43ac-8c73-5d623e82e1c6 · 已发版：commit 82e5970、push main、tag plugin-v0.2.9 已推远端；发布前复核并校正文档坐标与自检分支，bump 后 verify/codelint 全过
- 2026-12-08 14:02:37 · log · @GuoJia-Agent · 8d557c6d-7c93-43ac-8c73-5d623e82e1c6 · 收尾：docs 三篇按 docwriter 规范补更新日志与索引说明，check 通过；代码/文档/发版全部完成，准备结案
- 2026-12-08 14:02:47 · close · @GuoJia-Agent · 8d557c6d-7c93-43ac-8c73-5d623e82e1c6 · sealed: 修复 issue #7：台账起会话漏传 reasoningEffort，宿主默认模型的强度不再生效。resolveRoute 改为把 effort 随 provider/model 一起透传，新增 9 条自检；0.2.2-rc.5 源码复核并同步 docs；发版 plugin-v0.2.9（commit 82e5970）已推远端。verify、codelint、docwriter check 全过；真机验证用户本机无该模型未做。
