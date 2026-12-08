# 20261208-1330-b40d-修复起会话丢失-reasoningeffort: 修复起会话丢失 reasoningEffort

- **Tags**: 会话模型, 推理强度, 宿主接口
- **Status**: doing · 2026-12-08 13:31:23 · @GuoJia-Agent · 8d557c6d-7c93-43ac-8c73-5d623e82e1c6
- **Created**: 2026-12-08 13:30:15 · @GuoJia-Agent · 8d557c6d-7c93-43ac-8c73-5d623e82e1c6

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

- 等用户拍板定稿方案（未获授权前不动代码）。
- 实施：`packages/plugin/src/host/services/session.service.ts` 四处（`:79`、`:98`、`:185-202`、`:10`/`:184` 注释）→ `npm run build` 出 dist → 新增 `scripts/verify-session-route.mjs` 并挂进 `package.json` 的 verify 链 → 跑 `npm run verify` + `koc-codelint`。
- 同步 `docs/dependencies/dsh-session-handoff.md`：`:6` 适用版本、`:8` 复核日期、`:39`、`:44`（去掉 UNVERIFIED）、`:63-69`（三条硬事实 → 四条）、`:71-79`（复核命令）、更新日志。
- 真机复现验证（宿主 0.2.2-rc.5）：默认模型配 `max`，从台账点「继续」，看首个请求头。
- 发版：只升 `plugin-v0.2.9`（未动 skill，不动 `skill-v*`），需用户明确说「发版」。
- 另一个既有缺陷（本次不做，建议单独立项）：首轮模型请求失败时，结案作业会被折成 `failed: still-open`（toast 显示「失败：still-open」，不是真因），「继续」路径还会先弹「继续已开始」。任何 turn 报错都这样，非本次引入，但会把 effort 配置错误的真相盖住。

## Next

- 把定稿方案交用户确认；确认后从 `packages/plugin/src/host/services/session.service.ts:185`（`resolveRoute` 返回类型与字段收口）落笔，再改 `:79`、`:98` 两处接口声明。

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

## Conclusion

确认是插件 bug（根因唯一、已在 0.2.2-rc.5 源码逐条坐实），定稿方案已按三轮交叉验证修正 5 处硬问题（返回类型、读面派生、空串口径、副作用告知、自检设计）。**代码尚未实施**，等用户确认；实施后需 build 并提交 dist、同步 `dsh-session-handoff.md`，并按 issue 复现在真机验证请求头。

## Execution Log

<!-- Maintained by the script: appended by new / claim / set / release / log / close. Do not edit.
     Backfill with: progress log --id <id> --note "...". -->
- 2026-12-08 13:31:23 · log · @GuoJia-Agent · 8d557c6d-7c93-43ac-8c73-5d623e82e1c6 · 三方交叉验证确认 bug（resolveRoute 丢 reasoningEffort，0.2.2-rc.5 已坐实）；定稿方案修正 5 处硬问题，未实施
