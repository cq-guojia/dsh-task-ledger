/**
 * **唯一执行体**：起一个 agent 会话，并在需要时把结果变成一条服务端作业记录。
 *
 * 「继续」与「完成（交给 Agent 结案）」不是两条链路 —— 差别只有一个 `policy`：
 *  · `resume`：起会话，把只读汇报提示词注入，立刻返回（用户被带到会话里干活）。
 *  · `close` ：起会话 + 向任务中心登记一条作业 + 等它跑完 + **以台账为准**结算。
 *
 * 起会话的硬约束只写在这里（2026-11-03 核实三条，2026-12-08 补第四条；缺一条就会出问题）：
 *  1. `setup` 里必须 `agentPresets.mount()` —— 不挂 preset 的 agent 落到空的全局层，fs / bash 全无；
 *  2. `agentOptions.provider/model` 必须成对显式给 —— 缺省**不等于**走宿主默认；
 *  3. 建完必须 `attachSession(sessionId)` —— 只设 `meta.cwd` 不会把会话归进工作区；
 *  4. `reasoningEffort` 有值才带（宿主 0.2.2-rc.5 核实）—— 漏传 ≠ 走宿主默认，适配器会补自己的默认。
 *
 * 「跑完了」用宿主官方信号：`agent.whenIdle()`（`@deepseek-ai/dsh-agent@0.2.2-rc.5`
 * `lib/types/runtime-types.d.ts:192`「当前整段活动到达静止后兑现」）。**不订阅、不轮询、不设兜底定时器**。
 *
 * 判据的分工必须分清：
 *  · 本文件只回答「这一轮跑完没」；
 *  · 结没结成**以台账为准**（跑完再看一眼在办列表），不解析模型自述 —— 2026-11-03 定下的口径。
 */
import { randomUUID } from "node:crypto";
import { realpathSync } from "node:fs";
import { invalidate } from "../repositories/cache.js";
import { readTasks } from "../repositories/ledger.repository.js";
import type { DisplayTitle, TaskRecord } from "dsh-plugin-core/adv/tasks";
import type { RegistryWorkspace } from "../types.js";
import { closeJobKey, type SessionJobStore } from "./session-job.store.js";
import {
	isCloseProgressTexts,
	type CloseProgressTexts,
	type SessionProgressTracker,
} from "./session-progress.service.js";

/**
 * 比较用的规范化路径：registry 里存的是建工作区时的 `fs.realpath`，
 * 而台账目录可能是手工添加进来的（符号链接 / 相对写法）⇒ 直接用字符串比会误判成「非 DSH 工作区」。
 * realpath 失败（目录不在了）就退回原串，交给后续步骤按真实情况报错。
 */
function canonical(path: string): string {
	try {
		return realpathSync(path);
	} catch {
		return path;
	}
}

/** 宿主 `agent.send` 收的消息（`dsh-llm` 的 UserMessage 结构面，只声明实际用到的字段）。 */
interface UserMessageLike {
	readonly id: string;
	readonly role: "user";
	readonly content: readonly { readonly type: "text"; readonly text: string }[];
	readonly source: {
		readonly kind: string;
		readonly form: string;
		readonly summary: string;
	};
}

/** 宿主 agent 的结构面（只声明本文件用到的部分）。 */
interface AgentLike {
	/** 生命周期状态：`running` = 有 driver 在跑（`runtime-types.d.ts:114`）。 */
	readonly status: "idle" | "running";
	/** 当前整段活动到达静止后兑现（`runtime-types.d.ts:192`）。 */
	whenIdle(): Promise<void>;
	/** 宿主 `Session`：命名的入参（`sessionTitle.rename(agent.session, …)`）。 */
	readonly session: unknown;
	send(message: UserMessageLike, target: "next-turn" | "next-step", wakeup: boolean): void;
}

interface AgentHandleLike {
	readonly agent: AgentLike;
	dispose(): Promise<void>;
}

/**
 * 宿主 `AgentOptions` 中本插件实际使用的字段（`dsh-agent@0.2.2-rc.5`
 * `lib/types/runtime-types.d.ts:27-36`）：本插件要求 provider/model 成对给出；effort 缺省 = 走适配器默认。
 * `maxTokens` 刻意不用（宿主默认模型服务也不暴露）。
 */
interface AgentRoute {
	readonly provider: string;
	readonly model: string;
	/** 空串 / 非字符串按缺省处理，不透传（详见 `resolveRoute`）。 */
	readonly reasoningEffort?: string;
}

/** 读面从写面派生：宿主返回值一律视为未校验，所以字段类型是 `unknown`。 */
type SelectionLike = { readonly [K in keyof AgentRoute]?: unknown } | undefined;

/** 宿主 `ctx.get('agents')` 的最小面。 */
export interface AgentsLike {
	create(options: {
		readonly sessionId: string;
		readonly meta: { readonly cwd: string; readonly agentPreset?: string };
		readonly agentOptions: AgentRoute;
		readonly setup?: (agentCtx: unknown) => Promise<void>;
	}): Promise<AgentHandleLike>;
}

/** 宿主 `sessionTitle` 服务的最小面（给会话起名；缺席就保持「未命名」，不影响继续）。 */
export interface SessionTitleLike {
	rename(session: unknown, title: string): unknown;
}

/** 宿主 `ctx.get('agentPresets')` 的最小面。 */
export interface AgentPresetsLike {
	/** 省略参数 = 部署默认 preset（settings 的 selectionPolicy().defaultId，热读）。 */
	resolve(): Promise<{ readonly id: string }>;
	mount(agentCtx: unknown, presetId: string): Promise<void> | void;
}

/** 宿主 `ctx.get('agentDefaultModel')` 的最小面。 */
export interface AgentDefaultModelLike {
	currentSelection(): SelectionLike;
}

export interface SessionDeps {
	readonly registry: { list(): readonly RegistryWorkspace[] };
	/** 以下四项**按需现取**：服务可能晚于路由就位，取不到由本文件报人话，不让路由整块失效。 */
	readonly agents: AgentsLike | undefined;
	readonly presets: AgentPresetsLike | undefined;
	readonly defaultModel: AgentDefaultModelLike | undefined;
	/** 命名服务；缺席会话就叫「未命名」，照跑。 */
	readonly sessionTitle: SessionTitleLike | undefined;
	/** 服务端作业记录（状态唯一真源）。 */
	readonly jobs: SessionJobStore;
	/** 会话事件 → 阶段披露的订阅（无会话作业的「继续」路径可不绑定，但入口同一份实例）。 */
	readonly progress: SessionProgressTracker;
}

/** 宿主工作区解析结果：`dsh` 带上 registry 实体（建会话要靠它归组、取名）。 */
export type WorkspaceResolution =
	| { readonly kind: "dsh"; readonly workspace: RegistryWorkspace }
	| { readonly kind: "not-dsh" };

/**
 * 判据：台账目录的 path 能不能在宿主工作区里找到实体。「继续」与「完成」共用这一条。
 *
 * 非 DSH 工作区**起不了会话**，只能退化成「把提示词复制给用户，让他去对应的 Agent 粘」。
 */
export function resolveWorkspace(
	registry: { list(): readonly RegistryWorkspace[] },
	path: string,
): WorkspaceResolution {
	const list = registry.list();
	const wanted = canonical(path);
	const workspace =
		list.find((item) => item.path === path) ??
		list.find((item) => canonical(item.path) === wanted);
	return workspace === undefined ? { kind: "not-dsh" } : { kind: "dsh", workspace };
}

/** 「继续」与「完成」的差别只有这一个字段 —— 不是两条链路。 */
export type StartPolicy = "resume" | "close";

export interface StartSessionInput {
	/** 台账工作区 id（= 台账目录绝对路径）。 */
	readonly workspace: string;
	/** 任务号（含任务名的那一串，skill 精确匹配用）。 */
	readonly taskId: string;
	readonly policy: StartPolicy;
	/** 会话标题（客户端按界面语言拼好，会话列表里显示的名字）。 */
	readonly title: string;
	/** 后台作业的结构化标题（核心 TaskBar 显示「分类丨说明」）；close 必填，resume 不产生作业。 */
	readonly displayTitle?: DisplayTitle;
	/**
	 * 注入的首条消息正文。**由客户端拼好传进来** —— 提示词要跟界面语言（中/英）走，
	 * 而语言只有浏览器半知道；host 不自带中文模板（否则英文环境收到的仍是中文）。
	 */
	readonly prompt: string;
	/** 终态 toast「查看会话」按钮的文案；客户端按界面语言拼好，同 title / prompt 口径。 */
	readonly buttonText?: string;
	/** 核心随提交体带来的页面级归属，登记作业时回显到 SSE 记录（缺省则核心本地兜底）。 */
	readonly origin?: string;
	/** 核心随提交体带来的面板级归属，回显供「查看会话」跳回发起面板。 */
	readonly panelId?: string;
	/** 五段披露文案；由客户端按界面语言拼好，close 必填、resume 不用。 */
	readonly progressTexts?: CloseProgressTexts;
}

/**
 * `started` = 本次新建；`duplicate` = 同一条任务已有结案作业在跑（不重复起会话）；
 * `not-dsh` = 该台账目录不是宿主登记过的工作区（**预期分支，不是错误**）。
 */
export type StartSessionReply =
	| { readonly kind: "started"; readonly sessionId: string }
	| { readonly kind: "duplicate"; readonly sessionId: string }
	| { readonly kind: "not-dsh" };

function messageOf(prompt: string, source: string): UserMessageLike {
	return {
		id: randomUUID(),
		role: "user",
		content: [{ type: "text", text: prompt }],
		// source 的 kind 与别的插件不冲突（合并扩展的判别字段），form/summary 只影响气泡上那行小字。
		source: { kind: "task-ledger", form: "notice", summary: source },
	};
}

/** 模型必须成对给（宿主缺省不填 `{{model}}` 会让 deployment persona 报错）；effort 有值才带，缺省 = 适配器默认。 */
function resolveRoute(defaultModel: AgentDefaultModelLike | undefined): AgentRoute | undefined {
	if (defaultModel === undefined) return undefined;
	try {
		const selection = defaultModel.currentSelection();
		if (
			typeof selection?.provider !== "string" ||
			selection.provider === "" ||
			typeof selection.model !== "string" ||
			selection.model === ""
		)
			return undefined;
		const effort = selection.reasoningEffort;
		return {
			provider: selection.provider,
			model: selection.model,
			// 宿主约定：不带 effort = 适配器默认；空串 / 非字符串按缺省处理，不编造取值
			...(typeof effort === "string" && effort !== "" ? { reasoningEffort: effort } : {}),
		};
	} catch {
		/* 宿主服务未挂载时读属性会抛：按"没有默认模型"处理，由调用方报人话 */
	}
	return undefined;
}

/** 部署默认 preset；解析不出按 rosterless 处理（那种部署的东西在全局层，不挂也看得见）。 */
async function resolvePresetId(
	presets: AgentPresetsLike | undefined,
): Promise<string | undefined> {
	if (presets === undefined) return undefined;
	try {
		const { id } = await presets.resolve();
		return id === "" ? undefined : id;
	} catch {
		return undefined;
	}
}

interface CreateSessionInput {
	readonly workspace: RegistryWorkspace;
	readonly title: string;
	readonly prompt: string;
	/** 消息气泡上那行小字（`继续任务 xxx` / `结案任务 xxx`）。 */
	readonly source: string;
	/** close 路径在注入首条消息前绑定会话事件 → 作业，避免抢跑丢第一步。 */
	readonly progress?: { readonly key: string; readonly texts: CloseProgressTexts };
}

/**
 * 起会话并注入首条消息 —— **全仓唯一的起会话实现**。
 *
 * @throws Error（人话直上界面）：宿主缺 agents 服务 / 没有可用默认模型 / 会话建不起来 /
 *   建好了但归不进工作区（此时会话会被 dispose 掉，不留孤儿）。
 */
async function createSession(
	deps: SessionDeps,
	input: CreateSessionInput,
): Promise<{ sessionId: string; agent: AgentLike }> {
	const agents = deps.agents;
	if (agents === undefined)
		throw new Error("宿主没有提供 agents 服务，起不了会话（本环境无法继续任务）。");
	const route = resolveRoute(deps.defaultModel);
	if (route === undefined)
		throw new Error(
			"宿主没有可用的默认模型（provider + model 需成对），请先在宿主里选一个模型再继续。",
		);
	const presetId = await resolvePresetId(deps.presets);

	// ① 建会话（禁止预建再驱动：撞 already exists）
	const sessionId = randomUUID();
	const handle = await agents.create({
		sessionId,
		meta: {
			cwd: input.workspace.path,
			...(presetId === undefined ? {} : { agentPreset: presetId }),
		},
		agentOptions: route,
		setup: async (agentCtx: unknown): Promise<void> => {
			if (presetId === undefined || deps.presets === undefined) return;
			await deps.presets.mount(agentCtx, presetId);
		},
	});

	// ② 归组：不 attach 就只有 cwd，侧栏里找不到这个会话 ⇒ 宁可回滚也不留孤儿
	try {
		if (input.workspace.attachSession === undefined)
			throw new Error(
				`宿主没有提供 attachSession，会话 ${sessionId} 无法归入工作区「${input.workspace.title}」，已放弃。`,
			);
		await input.workspace.attachSession(sessionId);
	} catch (error) {
		await handle.dispose().catch(() => {});
		throw error;
	}

	// ③ 命名：`sessionTitle.rename` 写的是「用户来源」标题（会锁定自动命名，正是我们要的稳定名字）。
	//    服务缺席 / 写失败都只丢标题，不能连累已经建好并归组的会话。
	if (deps.sessionTitle !== undefined) {
		try {
			deps.sessionTitle.rename(handle.agent.session, input.title);
		} catch {
			/* 命名失败不阻断 */
		}
	}

	// ④ 先绑定阶段披露订阅，再注入首条消息：抢跑的 step/start 也不能丢
	if (input.progress !== undefined)
		deps.progress.bind(sessionId, input.progress.key, input.progress.texts);

	// ⑤ 注入首条消息并唤醒 driver
	handle.agent.send(messageOf(input.prompt, input.source), "next-turn", true);
	return { sessionId, agent: handle.agent };
}

/** 会话起跑最多等这么久；超时说明唤醒没生效，按失败结算而不是无限挂着。 */
const TURN_START_TIMEOUT_MS = 15_000;
const TURN_START_POLL_MS = 100;

/**
 * 等这一轮跑完。
 *
 * 必须先见到 `running` 再等 `whenIdle()`：agent 刚建出来可能是 `idle`，
 * 直接等 idle 会立刻兑现（同旧实现「先见到 true 再变 false」的判据，理由不变）。
 */
async function waitTurnSettled(agent: AgentLike): Promise<void> {
	const deadline = Date.now() + TURN_START_TIMEOUT_MS;
	while (agent.status !== "running") {
		if (Date.now() > deadline) throw new Error("会话没有起跑（唤醒未生效）");
		await new Promise((resolve) => setTimeout(resolve, TURN_START_POLL_MS));
	}
	await agent.whenIdle();
}

/** 台账结算结论（交给客户端翻文案，host 不产出中文）。 */
export type CloseOutcomeReason =
	| "still-open"
	| "timeout"
	| "ledger-unreadable"
	| "session-error";

/**
 * 看护一条结案作业直到终态。**故意不 await**：路由要在几秒内返回，作业自己跑它的。
 *
 * 结算判据（顺序固定）：
 *  1. 会话跑完（`whenIdle`）；
 *  2. 清读缓存后重读该台账的在办列表；
 *  3. 还在办 ⇒ `failed: still-open`；不在了 ⇒ `done`。
 *
 * 这一段是旧实现里「刷新即断」的根源 —— 现在它跑在宿主进程里，页面关掉也照跑。
 */
function watchCloseJob(
	deps: SessionDeps,
	job: {
		readonly key: string;
		readonly sessionId: string;
		readonly taskId: string;
		readonly workspace: RegistryWorkspace;
		readonly agent: AgentLike;
		readonly texts: CloseProgressTexts;
	},
): void {
	void (async (): Promise<void> => {
		try {
			try {
				await waitTurnSettled(job.agent);
			} catch (error) {
				deps.jobs.settle(job.key, "failed", {
					reason: error instanceof Error ? error.message : "session-error",
					progressMessage: job.texts.failed,
				});
				return;
			}
			// 会话已静止、台账结论还没核 ⇒ 第四个真实节点（前三个是建立 / 模型步 / 会话静止）
			deps.jobs.reportProgress(job.key, job.texts.checking);
			// 会话刚写完台账，读缓存必须清掉，否则拿的是跑之前那份
			invalidate();
			try {
				const rows = await readTasks({
					id: job.workspace.id,
					title: job.workspace.title,
					path: job.workspace.path,
				});
				const stillOpen = rows.some((row) => row.id === job.taskId);
				deps.jobs.settle(job.key, stillOpen ? "failed" : "done", {
					...(stillOpen ? { reason: "still-open" } : {}),
					result: { sessionId: job.sessionId },
					progressMessage: stillOpen ? job.texts.failed : job.texts.done,
				});
			} catch {
				/* 台账读不到 ⇒ 不谎报成功，按失败结算 */
				deps.jobs.settle(job.key, "failed", {
					reason: "ledger-unreadable",
					progressMessage: job.texts.failed,
				});
			}
		} finally {
			// 终态一到就不再收该会话的事件；晚到的 step/start 也不会改终态留存文案。
			deps.progress.unbind(job.sessionId);
		}
	})();
}

function sessionIdOf(record: TaskRecord): string | null {
	const detail = record.detail;
	if (detail === null || typeof detail !== "object") return null;
	const value = (detail as { sessionId?: unknown }).sessionId;
	return typeof value === "string" ? value : null;
}

/**
 * 唯一入口：起会话（+ 需要时登记并看护作业）。
 *
 * @throws Error（人话直上界面）：见 `createSession` 的三条。
 */
export async function startSession(
	deps: SessionDeps,
	input: StartSessionInput,
): Promise<StartSessionReply> {
	// ① 判据：台账目录的 path 能不能在宿主工作区里找到实体
	const resolved = resolveWorkspace(deps.registry, input.workspace);
	if (resolved.kind === "not-dsh") return { kind: "not-dsh" };
	const workspace = resolved.workspace;

	// ② 判重：原子占位先于 await createSession —— 两个标签页并发点同一任务的「交给 Agent」，
	//    只有一个能拿到 key，杜绝「都判无作业 → 各起一个会 race 覆盖」的 TOCTOU。
	const key = closeJobKey(input.taskId);
	// 结构化标题必须在占位前校验：核心 isTaskRecord 拒收 string 标题，
	// 缺了就在 SSE 上变成幽灵作业（占位成功却永远不显示、也结不了案）。
	const displayTitle = input.displayTitle;
	const progressTexts = input.progressTexts;
	if (input.policy === "close") {
		if (displayTitle === undefined) throw new Error("结案作业缺结构化标题");
		if (!isCloseProgressTexts(progressTexts)) throw new Error("结案作业缺阶段披露文案");
		const existing = deps.jobs.find(key);
		if (existing !== undefined && existing.state === "running") {
			const sessionId = sessionIdOf(existing);
			if (sessionId !== null) return { kind: "duplicate", sessionId };
		}
		if (!deps.jobs.claim(key, displayTitle, "close-agent", input.buttonText)) {
			const held = deps.jobs.find(key);
			const sessionId = held === undefined ? null : sessionIdOf(held);
			return { kind: "duplicate", sessionId: sessionId ?? "" };
		}
	}

	// ③ 起会话（可能耗时数秒；close 分支的 key 已在上面占住，并发进不来）
	let created: Awaited<ReturnType<typeof createSession>>;
	try {
		created = await createSession(deps, {
			workspace,
			title: input.title,
			prompt: input.prompt,
			source: input.policy === "close" ? `结案任务 ${input.taskId}` : `继续任务 ${input.taskId}`,
			...(input.policy === "close" && isCloseProgressTexts(progressTexts)
				? { progress: { key, texts: progressTexts } }
				: {}),
		});
	} catch (error) {
		if (input.policy === "close") deps.jobs.release(key);
		throw error;
	}

	// ④ 只有「完成」产生后台作业；「继续」是用户自己进去干，不登记
	if (input.policy === "close") {
		if (displayTitle === undefined) throw new Error("结案作业缺结构化标题");
		deps.jobs.register({
			key,
			title: displayTitle,
			kind: "close-agent",
			...(input.buttonText === undefined ? {} : { buttonText: input.buttonText }),
			sessionId: created.sessionId,
			taskId: input.taskId,
			workspace: workspace.path,
			...(input.origin === undefined ? {} : { origin: input.origin }),
			...(input.panelId === undefined ? {} : { panelId: input.panelId }),
			progressMessage: isCloseProgressTexts(progressTexts) ? progressTexts.starting : undefined,
		});
		if (!isCloseProgressTexts(progressTexts)) throw new Error("结案作业缺阶段披露文案");
		// register 已落起始文案：补报会话创建期抢跑的 step/start，仍走同一个 reportProgress。
		deps.progress.flush(created.sessionId);
		watchCloseJob(deps, {
			key,
			sessionId: created.sessionId,
			taskId: input.taskId,
			workspace,
			agent: created.agent,
			texts: progressTexts,
		});
	}

	return { kind: "started", sessionId: created.sessionId };
}
