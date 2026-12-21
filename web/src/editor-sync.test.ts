import test from "node:test";
import assert from "node:assert/strict";
import {
	createSaveController,
	readStoredDraft,
	storedDraftTagIds,
} from "./editor-sync.ts";

type JsonResponse = { status: number; ok: boolean; json: () => Promise<unknown> };
type Call = { url: string; init?: RequestInit; body: any; headers: Record<string, string> };

function json(status: number, body: unknown): JsonResponse {
	return { status, ok: status >= 200 && status < 300, json: async () => body };
}

function deferred<T>() {
	let resolve!: (value: T) => void;
	const promise = new Promise<T>((r) => {
		resolve = r;
	});
	return { promise, resolve };
}

function settle(): Promise<void> {
	return new Promise((resolve) => setImmediate(resolve));
}

function memoryStorage() {
	const data = new Map<string, string>();
	return {
		getItem: (key: string) => data.get(key) ?? null,
		setItem: (key: string, value: string) => void data.set(key, value),
		removeItem: (key: string) => void data.delete(key),
	};
}

type HarnessOptions = {
	revision?: number;
	savedTagIds?: string[];
	sharedTagIds?: string[];
	pendingTagIds?: string[];
	bodyDirty?: boolean;
	title?: string;
	body?: string;
	storage?: ReturnType<typeof memoryStorage>;
	handler: (call: Call) => JsonResponse | Promise<JsonResponse>;
	confirm?: (tags: ReadonlyArray<{ id: string; name: string; lifetimes: string[] }>) => Promise<boolean>;
};

function harness(options: HarnessOptions) {
	const storage = options.storage ?? memoryStorage();
	const doc = { title: options.title ?? "标题", body: options.body ?? "正文" };
	const calls: Call[] = [];
	const records = {
		states: [] as Array<{ state: string; text: string; title?: string }>,
		conflicts: [] as unknown[],
		hideConflict: 0,
		tagsChanged: 0,
		hints: [] as string[],
		saved: 0,
		afterSave: 0,
		needsSave: 0,
		login: 0,
	};
	const fetchImpl = async (url: string, init?: RequestInit) => {
		const body = typeof init?.body === "string" ? JSON.parse(init.body) : undefined;
		const headers = (init?.headers ?? {}) as Record<string, string>;
		const call = { url, init, body, headers };
		calls.push(call);
		return options.handler(call);
	};
	const controller = createSaveController({
		noteId: "n1",
		revision: options.revision ?? 1,
		savedTagIds: options.savedTagIds ?? ["a"],
		sharedTagIds: options.sharedTagIds ?? [],
		pendingTagIds: options.pendingTagIds ?? options.savedTagIds ?? ["a"],
		bodyDirty: options.bodyDirty ?? false,
		draftKey: "note-draft-n1",
		storage,
		fetch: fetchImpl,
		confirm: options.confirm ?? (async () => true),
		getTitle: () => doc.title,
		getBody: () => doc.body,
		now: () => 1000,
		clock: () => "12:00",
		hintDefault: "默认提示",
		hintCancelled: "已取消公开确认，标签改动尚未保存；正文仍可单独保存。",
		onState: (state, text, title) => records.states.push({ state, text, title }),
		onConflict: (data) => records.conflicts.push(data),
		onHideConflict: () => void (records.hideConflict += 1),
		onTagsChanged: () => void (records.tagsChanged += 1),
		onHint: (text) => records.hints.push(text),
		onSaved: () => void (records.saved += 1),
		onAfterSave: () => void (records.afterSave += 1),
		onNeedsSave: () => void (records.needsSave += 1),
		onLogin: () => void (records.login += 1),
	});
	return { controller, storage, doc, calls, records };
}

test("stale revision keeps the body draft and pending tags, and separates write payloads", async () => {
	const h = harness({
		bodyDirty: true,
		savedTagIds: ["a"],
		pendingTagIds: ["a", "b"],
		title: "我的标题",
		body: "我的正文",
		handler: (call) => {
			if (call.init?.method === "PUT") {
				return json(412, { currentRevision: 5, title: "服务器标题" });
			}
			if (call.url === "/api/notes/n1") {
				return json(200, { tagIds: ["a"], sharedTagIds: [] });
			}
			throw new Error(`unexpected request ${call.url}`);
		},
	});

	await h.controller.runSave(false, true);
	await settle();

	const put = h.calls[0];
	assert.equal(put.url, "/api/notes/n1");
	assert.equal(put.init?.method, "PUT");
	assert.deepEqual(put.body, { revision: 1, title: "我的标题", body: "我的正文" });
	assert.deepEqual(Object.keys(put.body).sort(), ["body", "revision", "title"]);
	assert.equal(h.controller.isConflict(), true);
	assert.equal(h.controller.revision, 1);
	assert.deepEqual(h.controller.pendingTagIds, ["a", "b"]);
	assert.deepEqual(h.controller.savedTagIds, ["a"]);
	assert.equal(h.records.conflicts.length, 1);

	const draft = readStoredDraft(h.storage, "note-draft-n1");
	assert.ok(draft);
	assert.equal(draft.title, "我的标题");
	assert.equal(draft.body, "我的正文");
	assert.equal(draft.baseRevision, 1);
	assert.deepEqual(draft.tagIds, ["a", "b"]);
	assert.deepEqual(storedDraftTagIds(draft, h.controller.savedTagIds), ["a", "b"]);
	// Only the body write happened before the 412; no tag-only request may be sent.
	assert.equal(h.calls.filter((call) => call.body?.tagIds !== undefined).length, 0);
});

test("an in-flight body save preserves tag intent edited while the request is pending", async () => {
	const bodyGate = deferred<JsonResponse>();
	const h = harness({
		bodyDirty: true,
		savedTagIds: ["a"],
		pendingTagIds: ["a"],
		title: "标题",
		body: "新的正文",
		handler: (call) => {
			if (call.init?.method === "PUT") {
				if (call.body?.tagIds !== undefined) {
					return json(200, { revision: 3, tagIds: call.body.tagIds, sharedTagIds: [] });
				}
				return bodyGate.promise;
			}
			if (call.url === "/api/notes/n1") {
				return json(200, { tagIds: ["a", "b"], sharedTagIds: [] });
			}
			throw new Error(`unexpected request ${call.url}`);
		},
	});

	const pendingSave = h.controller.runSave(false);
	await settle();
	assert.equal(h.calls.length, 1);

	// The user adds a tag while the body PUT is still in flight.
	h.controller.setPendingTagIds(["a", "b"]);
	bodyGate.resolve(json(200, { revision: 2, tagIds: ["a"], sharedTagIds: [] }));
	await pendingSave;
	await settle();

	const bodyCall = h.calls.find((call) => call.init?.method === "PUT" && call.body?.tagIds === undefined);
	const tagCall = h.calls.find((call) => call.init?.method === "PUT" && call.body?.tagIds !== undefined);
	assert.ok(bodyCall);
	assert.ok(tagCall);
	assert.equal(bodyCall.body.tagIds, undefined);
	assert.deepEqual(tagCall.body, { revision: 2, tagIds: ["a", "b"] });
	assert.deepEqual(Object.keys(tagCall.body).sort(), ["revision", "tagIds"]);
	assert.deepEqual(h.controller.pendingTagIds, ["a", "b"]);
	assert.deepEqual(h.controller.savedTagIds, ["a", "b"]);
	assert.equal(h.controller.revision, 3);
});

test("body-only drafts omit tagIds and remote tag changes never become local intent", async () => {
	let remote = { tagIds: ["a", "b"], sharedTagIds: ["a"] };
	const h = harness({
		savedTagIds: ["a"],
		pendingTagIds: ["a"],
		bodyDirty: false,
		handler: (call) => {
			if (call.url === "/api/notes/n1") return json(200, remote);
			throw new Error(`unexpected request ${call.url}`);
		},
	});

	h.doc.body = "只有正文变了";
	h.controller.markBodyEdited();
	h.controller.writeDraft();

	const raw = JSON.parse(h.storage.getItem("note-draft-n1") ?? "{}");
	assert.equal("tagIds" in raw, false);
	const bodyOnly = readStoredDraft(h.storage, "note-draft-n1");
	assert.ok(bodyOnly);
	assert.equal(bodyOnly.tagIds, undefined);

	// The server's tags changed elsewhere while only a body draft existed.
	await h.controller.refreshFromServer();
	assert.deepEqual(h.controller.savedTagIds, ["a", "b"]);
	assert.deepEqual(h.controller.pendingTagIds, ["a", "b"]);
	assert.equal(h.controller.tagsDiffer(), false);
	const afterRemote = readStoredDraft(h.storage, "note-draft-n1");
	assert.ok(afterRemote);
	assert.equal(afterRemote.tagIds, undefined);
	assert.deepEqual(storedDraftTagIds(afterRemote, h.controller.savedTagIds), ["a", "b"]);

	// Explicit local intent, including the intentional empty set, survives remote changes.
	h.controller.setPendingTagIds([]);
	h.controller.writeDraft();
	assert.deepEqual(JSON.parse(h.storage.getItem("note-draft-n1") ?? "{}").tagIds, []);

	remote = { tagIds: ["a", "b", "c"], sharedTagIds: ["a"] };
	await h.controller.refreshFromServer();
	assert.deepEqual(h.controller.savedTagIds, ["a", "b", "c"]);
	assert.deepEqual(h.controller.pendingTagIds, []);
	assert.equal(h.controller.tagsDiffer(), true);
	const intentDraft = readStoredDraft(h.storage, "note-draft-n1");
	assert.ok(intentDraft);
	assert.deepEqual(intentDraft.tagIds, []);
	assert.deepEqual(storedDraftTagIds(intentDraft, h.controller.savedTagIds), []);
});

test("a body save with remote tag changes adopts them when there is no local tag intent", async () => {
	const h = harness({
		bodyDirty: true,
		savedTagIds: ["a"],
		pendingTagIds: ["a"],
		title: "标题",
		body: "新正文",
		handler: (call) => {
			if (call.init?.method === "PUT") {
				return json(200, { revision: 2, tagIds: ["a", "b"], sharedTagIds: ["a"] });
			}
			if (call.url === "/api/notes/n1") {
				return json(200, { tagIds: ["a", "b"], sharedTagIds: ["a"] });
			}
			throw new Error(`unexpected request ${call.url}`);
		},
	});

	await h.controller.runSave(false);
	await settle();

	assert.equal(h.calls.filter((call) => call.init?.method === "PUT").length, 1);
	assert.deepEqual(h.controller.savedTagIds, ["a", "b"]);
	assert.deepEqual(h.controller.pendingTagIds, ["a", "b"]);
	assert.equal(h.controller.tagsDiffer(), false);
	assert.equal(h.storage.getItem("note-draft-n1"), null);
});

test("cancel clears a queued retry, keeps pending tags, and a later explicit retry still prompts", async () => {
	const confirmGate = deferred<boolean>();
	let confirmCalls = 0;
	const h = harness({
		savedTagIds: ["a"],
		pendingTagIds: ["a", "b"],
		bodyDirty: false,
		confirm: async () => {
			confirmCalls += 1;
			if (confirmCalls === 1) return confirmGate.promise;
			return true;
		},
		handler: (call) => {
			if (call.init?.method === "PUT") {
				if (call.headers["X-Tag-Exposure-Confirmation"] === "c2") {
					return json(200, { revision: 2, tagIds: ["a", "b"], sharedTagIds: [] });
				}
				return json(409, {
					error: { code: "tag_exposure_confirmation_required", message: "confirm" },
					confirmation: confirmCalls === 0 ? "c1" : "c2",
					tags: [{ id: "b", name: "工作", lifetimes: ["30m", "long"] }],
				});
			}
			if (call.url === "/api/notes/n1") {
				return json(200, { tagIds: ["a", "b"], sharedTagIds: [] });
			}
			throw new Error(`unexpected request ${call.url}`);
		},
	});

	const firstSave = h.controller.runSave(false);
	await settle();
	assert.equal(h.calls.length, 1);
	assert.equal(confirmCalls, 1);

	// An explicit save lands in the queue while the confirmation dialog is open.
	await h.controller.runSave(false, true);
	confirmGate.resolve(false);
	await firstSave;
	await settle();

	// Cancelling must not replay the queued explicit save's retry flag.
	assert.equal(h.calls.length, 1);
	assert.equal(confirmCalls, 1);
	assert.equal(h.controller.isTagSaveDeferred(), true);
	assert.deepEqual(h.controller.pendingTagIds, ["a", "b"]);
	const cancelledDraft = readStoredDraft(h.storage, "note-draft-n1");
	assert.ok(cancelledDraft);
	assert.deepEqual(cancelledDraft.tagIds, ["a", "b"]);
	assert.ok(h.records.hints.includes("已取消公开确认，标签改动尚未保存；正文仍可单独保存。"));

	// A fresh explicit save retries, prompts again, and sends the confirmation header.
	await h.controller.runSave(false, true);
	await settle();
	assert.equal(confirmCalls, 2);
	const puts = h.calls.filter((call) => call.init?.method === "PUT");
	assert.equal(puts.length, 3);
	assert.deepEqual(puts.map((call) => call.body), [
		{ revision: 1, tagIds: ["a", "b"] },
		{ revision: 1, tagIds: ["a", "b"] },
		{ revision: 1, tagIds: ["a", "b"] },
	]);
	assert.equal(puts[2].headers["X-Tag-Exposure-Confirmation"], "c2");
	assert.equal(h.controller.revision, 2);
	assert.deepEqual(h.controller.savedTagIds, ["a", "b"]);
	assert.equal(h.controller.tagsDiffer(), false);
	assert.equal(h.controller.isTagSaveDeferred(), false);
	assert.equal(h.storage.getItem("note-draft-n1"), null);
});

test("stale refresh responses cannot overwrite newer tag state", async () => {
	const firstGate = deferred<JsonResponse>();
	let gets = 0;
	const h = harness({
		savedTagIds: ["a"],
		pendingTagIds: ["a"],
		handler: (call) => {
			if (call.url === "/api/notes/n1") {
				gets += 1;
				if (gets === 1) return firstGate.promise;
				return json(200, { tagIds: ["a", "b"], sharedTagIds: [] });
			}
			throw new Error(`unexpected request ${call.url}`);
		},
	});

	const first = h.controller.refreshFromServer();
	await settle();
	const second = h.controller.refreshFromServer();
	await second;
	assert.deepEqual(h.controller.savedTagIds, ["a", "b"]);
	assert.deepEqual(h.controller.pendingTagIds, ["a", "b"]);

	firstGate.resolve(json(200, { tagIds: ["a", "c"], sharedTagIds: [] }));
	await first;
	assert.deepEqual(h.controller.savedTagIds, ["a", "b"]);
	assert.deepEqual(h.controller.pendingTagIds, ["a", "b"]);
});

test("unload and force body saves never carry tagIds, and body-only unload drafts omit them", async () => {
	const h = harness({
		bodyDirty: false,
		savedTagIds: ["a"],
		pendingTagIds: ["a"],
		title: "标题",
		body: "新正文",
		handler: (call) => {
			if (call.init?.method === "PUT") {
				return json(200, { revision: 2, tagIds: ["a"], sharedTagIds: [] });
			}
			if (call.url === "/api/notes/n1") {
				return json(200, { tagIds: ["a"], sharedTagIds: [] });
			}
			throw new Error(`unexpected request ${call.url}`);
		},
	});

	h.controller.markBodyEdited();
	await h.controller.flushOnHide();
	const keepalive = h.calls[0];
	assert.equal(keepalive.init?.keepalive, true);
	assert.deepEqual(keepalive.body, { revision: 1, title: "标题", body: "新正文" });
	assert.equal(keepalive.body.tagIds, undefined);
	const unloadDraft = readStoredDraft(h.storage, "note-draft-n1");
	assert.ok(unloadDraft);
	assert.equal(unloadDraft.tagIds, undefined);

	await h.controller.runSave(true);
	await settle();
	const force = h.calls[1];
	assert.deepEqual(force.body, { title: "标题", body: "新正文" });
	assert.deepEqual(Object.keys(force.body).sort(), ["body", "title"]);
});
