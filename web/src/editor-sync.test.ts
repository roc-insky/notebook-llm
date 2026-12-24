import test from "node:test";
import assert from "node:assert/strict";
import {
	createSaveController,
	mergeTagIntent,
	readStoredDraft,
	resolveEditorStartup,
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
	baseTagIds?: string[];
	bodyDirty?: boolean;
	conflict?: boolean;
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
		baseTagIds: options.baseTagIds ?? options.savedTagIds ?? ["a"],
		bodyDirty: options.bodyDirty ?? false,
		conflict: options.conflict ?? false,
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


test("startup restores tag-only intent, ignores its stale title/body snapshot, and preserves the stale base revision", () => {
	const draft = {
		title: "旧标题",
		body: "旧正文",
		baseRevision: 1,
		savedAt: 10,
		bodyIntent: false,
		tagIds: ["a", "b"],
		baseTagIds: ["a"],
	};
	const startup = resolveEditorStartup({
		draft,
		serverRevision: 3,
		serverTitle: "新标题",
		serverBody: "另一台改的正文",
		serverSavedTagIds: ["a"],
		serverSharedTagIds: ["a"],
	});
	assert.equal(startup.bodyDirty, false);
	assert.equal(startup.tagDirty, true);
	assert.equal(startup.conflict, true);
	assert.equal(startup.revision, 1);
	assert.equal(startup.serverRevision, 3);
	assert.equal(startup.title, "新标题");
	assert.equal(startup.body, "另一台改的正文");
	assert.deepEqual(startup.pendingTagIds, ["a", "b"]);
	assert.deepEqual(startup.baseTagIds, ["a"]);
	assert.deepEqual(startup.savedTagIds, ["a"]);
	assert.equal(startup.discardDraft, false);
});

test("startup keeps legacy body-only drafts compatible and detects a stale body draft", () => {
	const fresh = resolveEditorStartup({
		draft: { title: "我的标题", body: "我的正文", baseRevision: 2, savedAt: 1 },
		serverRevision: 2,
		serverTitle: "服务器标题",
		serverBody: "服务器正文",
		serverSavedTagIds: ["a"],
		serverSharedTagIds: [],
	});
	assert.equal(fresh.bodyDirty, true);
	assert.equal(fresh.tagDirty, false);
	assert.equal(fresh.conflict, false);
	assert.equal(fresh.revision, 2);
	assert.equal(fresh.title, "我的标题");
	assert.equal(fresh.body, "我的正文");
	assert.deepEqual(fresh.pendingTagIds, ["a"]);

	const stale = resolveEditorStartup({
		draft: { title: "我的标题", body: "我的正文", baseRevision: 1, savedAt: 1 },
		serverRevision: 2,
		serverTitle: "服务器标题",
		serverBody: "服务器正文",
		serverSavedTagIds: ["a"],
		serverSharedTagIds: [],
	});
	assert.equal(stale.bodyDirty, true);
	assert.equal(stale.conflict, true);
	assert.equal(stale.revision, 1);
	assert.equal(stale.title, "我的标题");
	assert.equal(stale.body, "我的正文");
	assert.equal(stale.discardDraft, false);
});

test("startup does nothing with a clean draft", () => {
	const startup = resolveEditorStartup({
		draft: { title: "标题", body: "正文", baseRevision: 2, savedAt: 1, bodyIntent: true },
		serverRevision: 2,
		serverTitle: "标题",
		serverBody: "正文",
		serverSavedTagIds: ["a"],
		serverSharedTagIds: [],
	});
	assert.equal(startup.bodyDirty, false);
	assert.equal(startup.tagDirty, false);
	assert.equal(startup.conflict, false);
	assert.equal(startup.revision, 2);
	assert.equal(startup.title, "标题");
	assert.equal(startup.body, "正文");
	assert.deepEqual(startup.pendingTagIds, ["a"]);
	assert.equal(startup.discardDraft, true);
});

test("mergeTagIntent applies a local delta without dropping tags added by another tab", () => {
	assert.deepEqual(mergeTagIntent(["a"], ["a", "c"], ["a", "b"]), ["a", "b", "c"]);
	assert.deepEqual(mergeTagIntent(["a", "b"], ["a", "b", "c"], ["b"]), ["b", "c"]);
	assert.deepEqual(mergeTagIntent(["a"], ["a", "b"], ["a"]), ["a", "b"]);
});

test("tag-only drafts write an explicit body intent without a body snapshot", () => {
	const h = harness({
		savedTagIds: ["a"],
		pendingTagIds: ["a"],
		bodyDirty: false,
		title: "服务器标题",
		body: "服务器正文",
		handler: () => {
			throw new Error("no requests expected");
		},
	});
	h.controller.setPendingTagIds(["a", "b"]);
	h.controller.writeDraft();
	const raw = JSON.parse(h.storage.getItem("note-draft-n1") ?? "{}");
	assert.equal(raw.bodyIntent, false);
	assert.equal("title" in raw, false);
	assert.equal("body" in raw, false);
	assert.deepEqual(raw.tagIds, ["a", "b"]);
	assert.deepEqual(raw.baseTagIds, ["a"]);
	const reread = readStoredDraft(h.storage, "note-draft-n1");
	assert.ok(reread);
	assert.equal(reread.bodyIntent, false);
	assert.equal(reread.body, undefined);
	assert.deepEqual(reread.tagIds, ["a", "b"]);

	h.controller.markBodyEdited();
	h.controller.writeDraft();
	const withBody = JSON.parse(h.storage.getItem("note-draft-n1") ?? "{}");
	assert.equal(withBody.bodyIntent, true);
	assert.equal(withBody.title, "服务器标题");
	assert.equal(withBody.body, "服务器正文");
	assert.deepEqual(withBody.tagIds, ["a", "b"]);
});

test("a stale conflict writes the draft but blocks the unload keepalive until explicit resolution", async () => {
	const h = harness({
		bodyDirty: true,
		savedTagIds: ["a"],
		pendingTagIds: ["a", "b"],
		title: "本地标题",
		body: "本地正文",
		handler: (call) => {
			if (call.init?.method === "PUT") return json(412, { currentRevision: 5, title: "服务器标题" });
			if (call.url === "/api/notes/n1") return json(200, { tagIds: ["a"], sharedTagIds: [] });
			throw new Error(`unexpected request ${call.url}`);
		},
	});
	await h.controller.runSave(false);
	await settle();
	assert.equal(h.controller.isConflict(), true);
	const putsBefore = h.calls.filter((call) => call.init?.method === "PUT").length;
	await h.controller.flushOnHide();
	const putsAfter = h.calls.filter((call) => call.init?.method === "PUT").length;
	assert.equal(putsAfter, putsBefore);
	assert.equal(h.controller.isConflict(), true);
	const draft = readStoredDraft(h.storage, "note-draft-n1");
	assert.ok(draft);
	assert.equal(draft.body, "本地正文");
	assert.deepEqual(draft.tagIds, ["a", "b"]);
});

test("resolving a tag-only conflict merges the local delta into latest tags with CAS and keeps the exposure challenge", async () => {
	let puts = 0;
	let confirmCalls = 0;
	const h = harness({
		savedTagIds: ["a"],
		pendingTagIds: ["a", "b"],
		bodyDirty: false,
		title: "服务器标题",
		body: "服务器正文",
		confirm: async () => {
			confirmCalls += 1;
			return true;
		},
		handler: (call) => {
			if (call.init?.method === "PUT") {
				puts += 1;
				if (puts === 1) return json(412, { currentRevision: 2, title: "服务器标题" });
				if (call.headers["X-Tag-Exposure-Confirmation"] === "c1") {
					return json(200, { revision: 3, tagIds: ["a", "b", "c"], sharedTagIds: ["c"] });
				}
				return json(409, {
					error: { code: "tag_exposure_confirmation_required", message: "confirm" },
					confirmation: "c1",
					tags: [{ id: "c", name: "合集", lifetimes: ["30m", "long"] }],
				});
			}
			if (call.url === "/api/notes/n1") return json(200, { revision: 2, tagIds: ["a", "c"], sharedTagIds: ["c"] });
			throw new Error(`unexpected request ${call.url}`);
		},
	});
	await h.controller.runSave(false);
	await settle();
	assert.equal(h.controller.isConflict(), true);

	await h.controller.runSave(true, true);
	await settle();

	const putCalls = h.calls.filter((call) => call.init?.method === "PUT");
	assert.deepEqual(putCalls[0].body, { revision: 1, tagIds: ["a", "b"] });
	assert.deepEqual(putCalls[1].body, { revision: 2, tagIds: ["a", "b", "c"] });
	assert.deepEqual(Object.keys(putCalls[1].body).sort(), ["revision", "tagIds"]);
	assert.deepEqual(putCalls[2].body, { revision: 2, tagIds: ["a", "b", "c"] });
	assert.equal(putCalls[2].headers["X-Tag-Exposure-Confirmation"], "c1");
	assert.equal(confirmCalls, 1);
	assert.equal(h.calls.some((call) => call.init?.method === "PUT" && call.body?.tagIds === undefined), false);
	assert.deepEqual(h.controller.savedTagIds, ["a", "b", "c"]);
	assert.deepEqual(h.controller.pendingTagIds, ["a", "b", "c"]);
	assert.equal(h.controller.isConflict(), false);
	assert.equal(h.controller.revision, 3);
});

test("overwriting a body conflict applies the local tag delta on top of tags another tab added", async () => {
	const h = harness({
		bodyDirty: true,
		savedTagIds: ["a"],
		pendingTagIds: ["a", "b"],
		title: "本地标题",
		body: "本地正文",
		handler: (call) => {
			if (call.init?.method === "PUT") {
				if (call.url.includes("force=1")) {
					return json(200, { revision: 3, tagIds: ["a", "c"], sharedTagIds: [] });
				}
				if (call.body?.tagIds !== undefined) {
					return json(200, { revision: 4, tagIds: ["a", "b", "c"], sharedTagIds: [] });
				}
				return json(412, { currentRevision: 2, title: "服务器标题" });
			}
			if (call.url === "/api/notes/n1") return json(200, { tagIds: ["a", "c"], sharedTagIds: [] });
			throw new Error(`unexpected request ${call.url}`);
		},
	});
	await h.controller.runSave(false);
	await settle();
	assert.equal(h.controller.isConflict(), true);

	await h.controller.runSave(true, true);
	await settle();

	const force = h.calls.find((call) => call.url.includes("force=1"));
	assert.ok(force);
	assert.deepEqual(force.body, { title: "本地标题", body: "本地正文" });
	const tagPut = h.calls.find((call) => call.init?.method === "PUT" && call.body?.tagIds !== undefined);
	assert.ok(tagPut);
	assert.deepEqual(tagPut.body, { revision: 3, tagIds: ["a", "b", "c"] });
	assert.deepEqual(h.controller.savedTagIds, ["a", "b", "c"]);
	assert.equal(h.controller.isConflict(), false);
});

test("a reloaded stale tag draft blocks normal saves and unload until an explicit merge with latest tags", async () => {
	const storage = memoryStorage();
	const draft = {
		baseRevision: 1,
		savedAt: 1,
		bodyIntent: false,
		tagIds: ["a", "b"],
		baseTagIds: ["a"],
	};
	storage.setItem("note-draft-n1", JSON.stringify(draft));
	const startup = resolveEditorStartup({
		draft,
		serverRevision: 2,
		serverTitle: "服务器标题",
		serverBody: "服务器正文",
		serverSavedTagIds: ["a", "c"],
		serverSharedTagIds: ["c"],
	});
	assert.equal(startup.conflict, true);
	assert.equal(startup.bodyDirty, false);
	const calls: Call[] = [];
	const controller = createSaveController({
		noteId: "n1",
		revision: startup.revision,
		savedTagIds: startup.savedTagIds,
		sharedTagIds: startup.sharedTagIds,
		pendingTagIds: startup.pendingTagIds,
		baseTagIds: startup.baseTagIds,
		bodyDirty: startup.bodyDirty,
		conflict: startup.conflict,
		draftKey: "note-draft-n1",
		storage,
		fetch: async (url: string, init?: RequestInit) => {
			const body = typeof init?.body === "string" ? JSON.parse(init.body) : undefined;
			const headers = (init?.headers ?? {}) as Record<string, string>;
			const call = { url, init, body, headers };
			calls.push(call);
			if (init?.method === "PUT") return json(200, { revision: 3, tagIds: ["a", "b", "c"], sharedTagIds: [] });
			if (url === "/api/notes/n1") return json(200, { revision: 2, tagIds: ["a", "c"], sharedTagIds: ["c"] });
			throw new Error(`unexpected request ${url}`);
		},
		confirm: async () => true,
		getTitle: () => "服务器标题",
		getBody: () => "服务器正文",
	});
	await controller.runSave(false);
	await controller.flushOnHide();
	assert.equal(calls.length, 0);

	await controller.runSave(true, true);
	await settle();
	const puts = calls.filter((call) => call.init?.method === "PUT");
	assert.equal(puts.length, 1);
	assert.deepEqual(puts[0].body, { revision: 2, tagIds: ["a", "b", "c"] });
	assert.deepEqual(controller.savedTagIds, ["a", "b", "c"]);
	assert.deepEqual(controller.pendingTagIds, ["a", "b", "c"]);
	assert.equal(controller.isConflict(), false);
	assert.deepEqual(controller.sharedTagIds, []);
});


test("a live tag-only conflict resolution keeps a stale body baseline so a later body edit conflicts and unload cannot overwrite", async () => {
	let tagPuts = 0;
	const h = harness({
		savedTagIds: ["a"],
		pendingTagIds: ["a"],
		bodyDirty: false,
		title: "旧标题",
		body: "旧正文",
		handler: (call) => {
			if (call.init?.method === "PUT") {
				if (call.body?.tagIds !== undefined) {
					tagPuts += 1;
					if (tagPuts === 1) return json(412, { currentRevision: 2, title: "新标题" });
					return json(200, { revision: 3, tagIds: ["a", "b", "c"], sharedTagIds: [] });
				}
				// Only the stale body baseline conflicts; a newer revision would
				// let the stale DOM text overwrite the newer server body.
				if (call.body?.revision === 1) return json(412, { currentRevision: 3, title: "新标题" });
				return json(200, { revision: 4, tagIds: ["a", "b", "c"], sharedTagIds: [] });
			}
			if (call.url === "/api/notes/n1") {
				return json(200, { revision: 2, title: "新标题", body: "新正文", tagIds: ["a", "c"], sharedTagIds: [] });
			}
			throw new Error(`unexpected request ${call.url}`);
		},
	});
	h.controller.setPendingTagIds(["a", "b"]);
	await h.controller.runSave(false);
	await settle();
	assert.equal(h.controller.isConflict(), true);

	await h.controller.runSave(true, true);
	await settle();
	assert.equal(h.controller.isConflict(), false);
	assert.equal(h.controller.revision, 3);
	assert.deepEqual(h.controller.pendingTagIds, ["a", "b", "c"]);
	const bodyPuts = () => h.calls.filter((call) => call.init?.method === "PUT" && call.body?.tagIds === undefined);
	assert.equal(bodyPuts().length, 0);

	h.doc.title = "本地标题";
	h.doc.body = "本地正文";
	h.controller.markBodyEdited();
	await h.controller.flushOnHide();
	assert.equal(bodyPuts().length, 0);
	const draft = readStoredDraft(h.storage, "note-draft-n1");
	assert.ok(draft);
	assert.equal(draft.body, "本地正文");
	assert.equal(draft.baseRevision, 1);

	await h.controller.runSave(false);
	await settle();
	assert.equal(bodyPuts().length, 1);
	assert.deepEqual(bodyPuts()[0].body, { revision: 1, title: "本地标题", body: "本地正文" });
	assert.equal(h.controller.isConflict(), true);
	const stored = readStoredDraft(h.storage, "note-draft-n1");
	assert.equal(stored?.body, "本地正文");

	// The stale body baseline must survive a reload: the draft's base revision
	// stays old, so the reloaded editor shows a conflict and blocks writes.
	const startup = resolveEditorStartup({
		draft: stored,
		serverRevision: 3,
		serverTitle: "新标题",
		serverBody: "新正文",
		serverSavedTagIds: ["a", "b", "c"],
		serverSharedTagIds: [],
	});
	assert.equal(startup.conflict, true);
	assert.equal(startup.revision, 1);
	assert.equal(startup.bodyDirty, true);
	assert.equal(startup.title, "本地标题");
	assert.equal(startup.body, "本地正文");
	const reloadCalls: Call[] = [];
	const reloaded = createSaveController({
		noteId: "n1",
		revision: startup.revision,
		savedTagIds: startup.savedTagIds,
		sharedTagIds: startup.sharedTagIds,
		pendingTagIds: startup.pendingTagIds,
		baseTagIds: startup.baseTagIds,
		bodyDirty: startup.bodyDirty,
		conflict: startup.conflict,
		draftKey: "note-draft-n1",
		storage: h.storage,
		fetch: async (url: string, init?: RequestInit) => {
			reloadCalls.push({ url, init, body: undefined, headers: {} });
			return json(200, { revision: 4, tagIds: ["a", "b", "c"], sharedTagIds: [] });
		},
		confirm: async () => true,
		getTitle: () => startup.title,
		getBody: () => startup.body,
	});
	await reloaded.runSave(false);
	await reloaded.flushOnHide();
	assert.equal(reloadCalls.length, 0);
	assert.equal(reloaded.isConflict(), true);
	assert.equal(reloaded.revision, 1);
});

test("legacy tag drafts without baseTagIds suppress ambiguous tag intent instead of inferring removals", () => {
	// A draft written before baseTagIds existed stores a pending snapshot, not
	// a trusted delta. Treating the current saved set as its baseline would make
	// a remote addition look like an intentional removal; treating it as
	// additions could republish old tags. Suppress the ambiguous tag part.
	const legacyTagOnly = {
		baseRevision: 1,
		savedAt: 1,
		title: "旧标题",
		body: "旧正文",
		tagIds: ["a", "b"],
	};
	const tagOnly = resolveEditorStartup({
		draft: legacyTagOnly,
		serverRevision: 2,
		serverTitle: "旧标题",
		serverBody: "旧正文",
		serverSavedTagIds: ["a", "c"],
		serverSharedTagIds: ["c"],
	});
	assert.equal(tagOnly.conflict, false);
	assert.equal(tagOnly.bodyDirty, false);
	assert.equal(tagOnly.tagDirty, false);
	assert.deepEqual(tagOnly.pendingTagIds, ["a", "c"]);
	assert.deepEqual(tagOnly.baseTagIds, ["a", "c"]);
	assert.equal(tagOnly.revision, 2);
	assert.equal(tagOnly.discardDraft, true);

	const ambiguousEmpty = resolveEditorStartup({
		draft: { ...legacyTagOnly, tagIds: [] },
		serverRevision: 2,
		serverTitle: "旧标题",
		serverBody: "旧正文",
		serverSavedTagIds: ["a", "c"],
		serverSharedTagIds: ["c"],
	});
	assert.deepEqual(ambiguousEmpty.pendingTagIds, ["a", "c"]);
	assert.equal(ambiguousEmpty.tagDirty, false);
	assert.equal(ambiguousEmpty.discardDraft, true);

	const legacyBodyAndTags = resolveEditorStartup({
		draft: { ...legacyTagOnly, title: "本地标题", body: "本地正文" },
		serverRevision: 3,
		serverTitle: "服务器标题",
		serverBody: "服务器正文",
		serverSavedTagIds: ["a", "c"],
		serverSharedTagIds: ["c"],
	});
	assert.equal(legacyBodyAndTags.conflict, true);
	assert.equal(legacyBodyAndTags.bodyDirty, true);
	assert.equal(legacyBodyAndTags.tagDirty, false);
	assert.equal(legacyBodyAndTags.revision, 1);
	assert.deepEqual(legacyBodyAndTags.pendingTagIds, ["a", "c"]);
	assert.deepEqual(legacyBodyAndTags.baseTagIds, ["a", "c"]);
	assert.equal(legacyBodyAndTags.title, "本地标题");
	assert.equal(legacyBodyAndTags.body, "本地正文");
	assert.equal(legacyBodyAndTags.discardDraft, false);

	// A trusted baseline still applies intentional removals/additions normally.
	const trusted = resolveEditorStartup({
		draft: { baseRevision: 2, savedAt: 1, bodyIntent: false, tagIds: ["a", "b"], baseTagIds: ["a", "c"] },
		serverRevision: 2,
		serverTitle: "旧标题",
		serverBody: "旧正文",
		serverSavedTagIds: ["a", "c"],
		serverSharedTagIds: [],
	});
	assert.equal(trusted.tagDirty, true);
	assert.deepEqual(trusted.pendingTagIds, ["a", "b"]);
	assert.deepEqual(trusted.baseTagIds, ["a", "c"]);
	assert.equal(trusted.conflict, false);
});

test("a body edit made while the latest-note read for tag conflict resolution is pending does not adopt the new body revision", async () => {
	const gate = deferred<JsonResponse>();
	const h = harness({
		revision: 1,
		savedTagIds: ["a"],
		pendingTagIds: ["a", "b"],
		baseTagIds: ["a"],
		bodyDirty: false,
		conflict: true,
		title: "旧标题",
		body: "旧正文",
		handler: (call) => {
			if (call.init?.method === "PUT") {
				if (call.body?.tagIds !== undefined) {
					return json(200, { revision: 3, tagIds: ["a", "b", "c"], sharedTagIds: [] });
				}
				if (call.body?.revision === 1) return json(412, { currentRevision: 3, title: "服务器标题" });
				return json(200, { revision: 4, tagIds: ["a", "b", "c"], sharedTagIds: [] });
			}
			if (call.url === "/api/notes/n1") return gate.promise;
			throw new Error(`unexpected request ${call.url}`);
		},
	});
	const saving = h.controller.runSave(true, true);
	await settle();
	assert.equal(h.calls.some((call) => call.url === "/api/notes/n1"), true);

	h.doc.title = "本地标题";
	h.doc.body = "本地正文";
	h.controller.markBodyEdited();
	gate.resolve(json(200, { revision: 2, title: "服务器标题", body: "服务器正文", tagIds: ["a", "c"], sharedTagIds: [] }));
	await saving;
	await settle();

	const putCalls = h.calls.filter((call) => call.init?.method === "PUT");
	assert.deepEqual(putCalls[0].body, { revision: 2, tagIds: ["a", "b", "c"] });
	assert.equal(h.controller.isConflict(), false);
	assert.equal(h.controller.isBodyDirty(), true);
	assert.equal(h.controller.revision, 3);
	const draft = readStoredDraft(h.storage, "note-draft-n1");
	assert.ok(draft);
	assert.equal(draft.body, "本地正文");
	assert.equal(draft.baseRevision, 1);

	const bodyPuts = () => h.calls.filter((call) => call.init?.method === "PUT" && call.body?.tagIds === undefined);
	await h.controller.flushOnHide();
	assert.equal(bodyPuts().length, 0);
	await h.controller.runSave(false);
	await settle();
	assert.equal(bodyPuts().length, 1);
	assert.deepEqual(bodyPuts()[0].body, { revision: 1, title: "本地标题", body: "本地正文" });
	assert.equal(h.controller.isConflict(), true);
});

test("tag-only conflict resolution advances the body baseline when the editor text already matches latest", async () => {
	const h = harness({
		revision: 1,
		savedTagIds: ["a"],
		pendingTagIds: ["a", "b"],
		baseTagIds: ["a"],
		bodyDirty: false,
		conflict: true,
		title: "标题",
		body: "正文",
		handler: (call) => {
			if (call.init?.method === "PUT") {
				if (call.body?.tagIds !== undefined) {
					return json(200, { revision: 3, tagIds: ["a", "b", "c"], sharedTagIds: [] });
				}
				return json(200, { revision: 4, tagIds: ["a", "b", "c"], sharedTagIds: [] });
			}
			if (call.url === "/api/notes/n1") {
				return json(200, { revision: 2, title: "标题", body: "正文", tagIds: ["a", "c"], sharedTagIds: [] });
			}
			throw new Error(`unexpected request ${call.url}`);
		},
	});
	await h.controller.runSave(true, true);
	await settle();
	assert.equal(h.controller.isConflict(), false);
	assert.equal(h.controller.revision, 3);

	h.doc.body = "本地正文";
	h.controller.markBodyEdited();
	await h.controller.runSave(false);
	await settle();
	const bodyPut = h.calls.find((call) => call.init?.method === "PUT" && call.body?.tagIds === undefined);
	assert.ok(bodyPut);
	assert.deepEqual(bodyPut.body, { revision: 3, title: "标题", body: "本地正文" });
	assert.equal(h.controller.isConflict(), false);
	assert.equal(h.controller.revision, 4);
});

test("waitForIdle waits for a queued save that starts after the active save", async () => {
	const firstGate = deferred<JsonResponse>();
	const secondGate = deferred<JsonResponse>();
	let puts = 0;
	const h = harness({
		bodyDirty: true,
		title: "标题",
		body: "第一版",
		handler: (call) => {
			if (call.init?.method === "PUT") {
				puts += 1;
				if (puts === 1) return firstGate.promise;
				if (puts === 2) return secondGate.promise;
			}
			if (call.url === "/api/notes/n1") {
				return json(200, { tagIds: ["a"], sharedTagIds: [] });
			}
			throw new Error(`unexpected request ${call.url}`);
		},
	});

	const firstSave = h.controller.runSave(false);
	await settle();
	assert.equal(puts, 1);

	h.doc.body = "第二版";
	h.controller.markBodyEdited();
	let queuedReturned = false;
	const queuedSave = h.controller.runSave(false).then(() => {
		queuedReturned = true;
	});
	await settle();
	assert.equal(queuedReturned, true, "a queued runSave still returns immediately");
	assert.equal(puts, 1);

	let idle = false;
	const idlePromise = h.controller.waitForIdle().then(() => {
		idle = true;
	});
	firstGate.resolve(json(200, { revision: 2, tagIds: ["a"], sharedTagIds: [] }));
	await settle();
	await settle();

	assert.equal(puts, 2);
	assert.equal(idle, false, "waitForIdle must not resolve while the queued save is running");

	secondGate.resolve(json(200, { revision: 3, tagIds: ["a"], sharedTagIds: [] }));
	await Promise.all([firstSave, queuedSave, idlePromise]);
	assert.equal(idle, true);
	assert.equal(puts, 2);
	assert.equal(h.controller.isBodyDirty(), false);
});
