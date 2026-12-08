// 会话路由自检（构建后跑）：宿主 default-model 的 reasoningEffort 必须随 provider/model 一起进 agentOptions。
// 这个 bug 本身就是「字段静默丢失」，只查产物字符串拦不住，所以直接走 startSession + 假 agents 捕获实际入参。
// 只测 resume：close 会起后台 waitTurnSettled 轮询，还会读台账，和路由无关。
import assert from "node:assert/strict";
import { startSession } from "../dist/host/services/session.service.js";

const stub = (name) =>
	new Proxy({}, { get: () => { throw new Error(`${name} 在 resume 分支不应被触碰`); } });

async function run(currentSelection, omitDefaultModel = false) {
	let captured;
	let sent = 0;
	const workspace = {
		id: "/dsh-ledger-verify",
		title: "verify",
		path: "/dsh-ledger-verify",
		attachSession: async () => {},
	};
	const agent = {
		status: "idle",
		whenIdle: async () => {},
		session: {},
		send: () => { sent++; },
	};
	const deps = {
		registry: { list: () => [workspace] },
		agents: {
			create: async (options) => {
				captured = { ...options, agentOptions: { ...options.agentOptions } };
				return { agent, dispose: async () => {} };
			},
		},
		presets: undefined,
		defaultModel: omitDefaultModel ? undefined : { currentSelection },
		sessionTitle: undefined,
		jobs: stub("jobs"),
		progress: stub("progress"),
	};
	const reply = await startSession(deps, {
		workspace: workspace.path,
		taskId: "verify-1",
		policy: "resume",
		title: "verify",
		prompt: "verify",
	});
	return { reply, captured, sent, workspace };
}

const checks = [];
async function check(label, fn) {
	try {
		await fn();
		checks.push([label, true]);
	} catch (error) {
		checks.push([label, false]);
		console.error(`[verify-session-route] ${label}: ${String(error)}`);
	}
}

await check("显式 effort 原样透传", async () => {
	const { reply, captured, sent, workspace } = await run(() => ({
		provider: "provider-x",
		model: "model-y",
		reasoningEffort: "max",
	}));
	assert.equal(reply.kind, "started");
	assert.equal(sent, 1);
	assert.equal(captured.meta.cwd, workspace.path);
	assert.deepEqual(captured.agentOptions, {
		provider: "provider-x",
		model: "model-y",
		reasoningEffort: "max",
	});
});

for (const [label, effort] of [
	["无 effort 时不带键", undefined],
	["空串 effort 不带键", ""],
	["非字符串 effort 不带键", 42],
]) {
	await check(label, async () => {
		const { captured } = await run(() => ({
			provider: "provider-x",
			model: "model-y",
			...(effort === undefined ? {} : { reasoningEffort: effort }),
		}));
		assert.deepEqual(captured.agentOptions, { provider: "provider-x", model: "model-y" });
		assert.equal(Object.hasOwn(captured.agentOptions, "reasoningEffort"), false);
	});
}

for (const [label, selection, omitDefaultModel] of [
	["defaultModel 缺席时报错", undefined, true],
	["currentSelection 缺席时报错", undefined, false],
	["读取抛错时报错", () => { throw new Error("host not ready"); }, false],
	["缺 provider 时报错", () => ({ model: "model-y" }), false],
	["缺 model 时报错", () => ({ provider: "provider-x" }), false],
]) {
	await check(label, async () => {
		await assert.rejects(() => run(selection, omitDefaultModel), /没有可用的默认模型/);
	});
}

for (const [label, ok] of checks) {
	console.log(`[verify-session-route] ${ok ? "PASS" : "FAIL"} ${label}`);
}
const failed = checks.filter(([, ok]) => !ok).map(([label]) => label);
if (failed.length > 0) {
	console.error(`[verify-session-route] 会话路由不符合宿主契约：${failed.join("、")}`);
	process.exit(1);
}
console.log("[verify-session-route] 会话路由把宿主默认设置完整带进 agentOptions");
