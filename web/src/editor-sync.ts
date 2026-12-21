// Save/draft queue for the editor, kept free of DOM access so node:test can
// drive the exact code the browser runs. The editor wires DOM state, the tag
// catalog and the preview to the callbacks below.
//
// The invariants this module owns:
// - body writes (ordinary, force, unload) never carry tagIds;
// - tag writes carry only { revision, tagIds };
// - drafts only carry tagIds when the user has explicit pending tag intent,
//   including an intentional empty set;
// - a response never overwrites tag intent the user edited while it was in
//   flight, and a remote tag change is adopted when there was no local intent;
// - cancelling an exposure prompt is not a save and clears queued retries.

import {
  parseExposureChallenge,
  sameTagSet,
  type ExposureChallenge,
  type ExposureTag,
} from "./tag-state.ts";

export type StorageLike = {
  getItem(key: string): string | null;
  setItem(key: string, value: string): void;
  removeItem(key: string): void;
};

export type FetchResponse = {
  status: number;
  ok: boolean;
  json(): Promise<unknown>;
};

export type FetchInit = {
  method?: string;
  headers?: Record<string, string>;
  body?: string;
  credentials?: string;
  keepalive?: boolean;
};

export type FetchLike = (url: string, init?: FetchInit) => Promise<FetchResponse>;

export type Draft = {
  title: string;
  body: string;
  baseRevision: number;
  savedAt: number;
  tagIds?: string[];
};

export type SaveState = "dirty" | "saving" | "saved" | "error";

export type SaveControllerOptions = {
  noteId: string;
  revision: number;
  savedTagIds: string[];
  sharedTagIds: string[];
  pendingTagIds: string[];
  bodyDirty: boolean;
  draftKey: string;
  storage: StorageLike;
  fetch: FetchLike;
  confirm: (tags: ReadonlyArray<ExposureTag>) => Promise<boolean>;
  getTitle: () => string;
  getBody: () => string;
  now?: () => number;
  clock?: () => string;
  hintDefault?: string;
  hintCancelled?: string;
  onState?: (state: SaveState, text: string, title?: string) => void;
  onConflict?: (data: unknown) => void;
  onHideConflict?: () => void;
  onTagsChanged?: () => void;
  onHint?: (text: string) => void;
  onSaved?: () => void;
  onAfterSave?: () => void;
  onNeedsSave?: () => void;
  onLogin?: () => void;
  onRevision?: (revision: number) => void;
};

export type SaveController = {
  readonly revision: number;
  readonly savedTagIds: string[];
  readonly sharedTagIds: string[];
  readonly pendingTagIds: string[];
  tagsDiffer(): boolean;
  isConflict(): boolean;
  isBodyDirty(): boolean;
  isSaving(): boolean;
  isTagSaveDeferred(): boolean;
  markBodyEdited(): void;
  setPendingTagIds(ids: readonly string[]): void;
  writeDraft(): void;
  clearDraft(): void;
  runSave(force?: boolean, retryTags?: boolean): Promise<void>;
  refreshFromServer(): Promise<void>;
  flushOnHide(): Promise<void>;
};

const DEFAULT_HINT = "标签修改会单独保存，不触碰正文；若加入的标签正在分享，会先确认公开范围。";
const CANCELLED_HINT = "已取消公开确认，标签改动尚未保存；正文仍可单独保存。";
const UNLOAD_LIMIT = 48000;

function stringArray(value: unknown): string[] {
  if (!Array.isArray(value)) return [];
  const out: string[] = [];
  for (const item of value) {
    if (typeof item === "string" && item !== "" && !out.includes(item)) out.push(item);
  }
  return out;
}

export function bodySavePayload(
  force: boolean,
  revision: number,
  title: string,
  body: string,
): { revision?: number; title: string; body: string } {
  return force ? { title, body } : { revision, title, body };
}

export function tagSavePayload(revision: number, tagIds: readonly string[]): { revision: number; tagIds: string[] } {
  return { revision, tagIds: [...tagIds] };
}

export function unloadSavePayload(
  revision: number,
  title: string,
  body: string,
): { revision: number; title: string; body: string } {
  return { revision, title, body };
}

export function readStoredDraft(storage: StorageLike, key: string): Draft | null {
  try {
    const raw = storage.getItem(key);
    if (!raw) return null;
    const parsed = JSON.parse(raw) as Partial<Draft> | null;
    if (typeof parsed !== "object" || parsed === null) return null;
    if (typeof parsed.body !== "string") return null;
    const tagIds = Array.isArray(parsed.tagIds) ? stringArray(parsed.tagIds) : undefined;
    return {
      title: typeof parsed.title === "string" ? parsed.title : "",
      body: parsed.body,
      baseRevision: typeof parsed.baseRevision === "number" ? parsed.baseRevision : 0,
      savedAt: typeof parsed.savedAt === "number" ? parsed.savedAt : 0,
      ...(tagIds !== undefined ? { tagIds } : {}),
    };
  } catch {
    return null;
  }
}

// storedDraftTagIds restores only an explicit pending intent. A body-only draft
// has no tagIds field, so the saved server set stays authoritative.
export function storedDraftTagIds(draft: Draft | null, savedTagIds: readonly string[]): string[] {
  if (draft && draft.tagIds !== undefined) return [...draft.tagIds];
  return [...savedTagIds];
}

export function writeStoredDraft(
  storage: StorageLike,
  key: string,
  value: {
    title: string;
    body: string;
    baseRevision: number;
    savedAt: number;
    savedTagIds: readonly string[];
    pendingTagIds: readonly string[];
  },
): void {
  const draft: Draft = {
    title: value.title,
    body: value.body,
    baseRevision: value.baseRevision,
    savedAt: value.savedAt,
  };
  if (!sameTagSet(value.pendingTagIds, value.savedTagIds)) draft.tagIds = [...value.pendingTagIds];
  try {
    storage.setItem(key, JSON.stringify(draft));
  } catch {
    // Quota or private mode: the editor text is still in memory and saving is unaffected.
  }
}

export function clearStoredDraft(storage: StorageLike, key: string): void {
  try {
    storage.removeItem(key);
  } catch {
    // Nothing useful to do when storage is unavailable.
  }
}

function jsonHeaders(extra?: Record<string, string>): Record<string, string> {
  return { "Content-Type": "application/json", "X-Requested-With": "fetch", ...(extra ?? {}) };
}

async function readJSON(res: FetchResponse): Promise<unknown> {
  try {
    return await res.json();
  } catch {
    return null;
  }
}

export function createSaveController(options: SaveControllerOptions): SaveController {
  const {
    noteId,
    draftKey,
    storage,
    fetch: fetchImpl,
    confirm,
    getTitle,
    getBody,
    now = () => Date.now(),
    clock = () => "",
    hintDefault = DEFAULT_HINT,
    hintCancelled = CANCELLED_HINT,
  } = options;

  let revision = options.revision;
  let saved = stringArray(options.savedTagIds);
  let shared = stringArray(options.sharedTagIds);
  let pending = stringArray(options.pendingTagIds);
  let bodyDirty = options.bodyDirty;
  let conflict = false;
  let saving = false;
  let queued = false;
  let queuedForce = false;
  let queuedRetryTags = false;
  let tagSaveDeferred = false;
  let tagVersion = 0;
  let refreshSeq = 0;

  const state = (next: SaveState, text: string, title?: string) => options.onState?.(next, text, title);

  const setRevision = (value: unknown) => {
    if (typeof value !== "number") return;
    revision = value;
    options.onRevision?.(revision);
  };

  const writeDraft = () => {
    writeStoredDraft(storage, draftKey, {
      title: getTitle(),
      body: getBody(),
      baseRevision: revision,
      savedAt: now(),
      savedTagIds: saved,
      pendingTagIds: pending,
    });
  };

  const clearDraft = () => clearStoredDraft(storage, draftKey);

  const tagsDiffer = () => !sameTagSet(pending, saved);

  // Adopt the tag fields of a server response. The caller decides whether a
  // local intent exists; this only parses and stores the response.
  const adoptResponseTags = (data: unknown): void => {
    if (typeof data !== "object" || data === null) return;
    const body = data as { tagIds?: unknown; sharedTagIds?: unknown };
    if (Array.isArray(body.tagIds)) saved = stringArray(body.tagIds);
    if (Array.isArray(body.sharedTagIds)) shared = stringArray(body.sharedTagIds);
  };

  const refreshFromServer = async (): Promise<void> => {
    const seq = ++refreshSeq;
    const version = tagVersion;
    try {
      const res = await fetchImpl(`/api/notes/${encodeURIComponent(noteId)}`, {
        method: "GET",
        credentials: "same-origin",
        headers: { "X-Requested-With": "fetch" },
      });
      if (!res.ok) return;
      const data = await readJSON(res);
      if (seq !== refreshSeq || version !== tagVersion || saving) return;
      if (typeof data !== "object" || data === null) return;
      const body = data as { tagIds?: unknown; sharedTagIds?: unknown };
      const nextSaved = Array.isArray(body.tagIds) ? stringArray(body.tagIds) : saved;
      const nextShared = Array.isArray(body.sharedTagIds) ? stringArray(body.sharedTagIds) : shared;
      // Compare against the OLD saved set: only explicit local intent survives.
      const hadLocalIntent = !sameTagSet(pending, saved);
      saved = nextSaved;
      shared = nextShared;
      if (!hadLocalIntent) pending = [...saved];
      tagVersion += 1;
      options.onTagsChanged?.();
      if (bodyDirty || tagsDiffer() || conflict) writeDraft();
      else clearDraft();
    } catch {
      // Background refresh is auxiliary; keep the current display for the next try.
    }
  };

  const saveTags = async (): Promise<"ok" | "stop" | "conflict" | "error"> => {
    for (;;) {
      if (conflict || tagSaveDeferred || !tagsDiffer()) return "ok";
      const sentTagIds = [...pending];
      let confirmation = "";
      for (;;) {
        let res: FetchResponse;
        try {
          res = await fetchImpl(`/api/notes/${encodeURIComponent(noteId)}`, {
            method: "PUT",
            credentials: "same-origin",
            headers: jsonHeaders(
              confirmation === "" ? undefined : { "X-Tag-Exposure-Confirmation": confirmation },
            ),
            body: JSON.stringify(tagSavePayload(revision, sentTagIds)),
          });
        } catch {
          state("error", "保存失败", "连不上服务");
          writeDraft();
          return "error";
        }
        if (res.status === 401) {
          writeDraft();
          options.onLogin?.();
          return "stop";
        }
        if (res.status === 412) {
          const data = await readJSON(res);
          conflict = true;
          options.onConflict?.(data);
          state("error", "保存失败", "这一版在别处改过");
          writeDraft();
          return "conflict";
        }
        if (res.status === 409) {
          const challenge = parseExposureChallenge(await readJSON(res));
          if (!challenge) {
            state("error", "保存失败", `服务返回 ${res.status}`);
            writeDraft();
            return "error";
          }
          if (!(await confirm(challenge.tags))) {
            // Cancel is not a save. Keep pending intent and the draft, stop
            // automatic retries, and drop any queued retry flag from before.
            tagSaveDeferred = true;
            queuedRetryTags = false;
            options.onHint?.(hintCancelled);
            state("dirty", "标签未保存", "已取消公开确认");
            writeDraft();
            return "stop";
          }
          confirmation = challenge.confirmation;
          continue;
        }
        if (!res.ok) {
          state("error", "保存失败", `服务返回 ${res.status}`);
          writeDraft();
          return "error";
        }
        const data = await readJSON(res);
        setRevision((data as { revision?: unknown } | null)?.revision);
        adoptResponseTags(data);
        // If the user edited tags while this request was in flight, keep the
        // newer pending set and loop to send it with the new revision.
        if (sameTagSet(pending, sentTagIds)) pending = [...saved];
        tagVersion += 1;
        options.onTagsChanged?.();
        if (tagsDiffer()) break;
        options.onHint?.(hintDefault);
        return "ok";
      }
    }
  };

  const runSave = async (force = false, retryTags = false): Promise<void> => {
    if (saving) {
      queued = true;
      queuedForce = queuedForce || force;
      queuedRetryTags = queuedRetryTags || retryTags;
      return;
    }
    if (retryTags) tagSaveDeferred = false;
    const bodyDirtyAtStart = bodyDirty;
    const tagDirtyAtStart = tagsDiffer() && !tagSaveDeferred;
    if (!bodyDirtyAtStart && !tagDirtyAtStart && !force) return;
    if (conflict && !force) {
      writeDraft();
      return;
    }

    saving = true;
    tagVersion += 1;
    let didSave = false;
    let stopped = false;

    try {
      if (bodyDirtyAtStart || force) {
        state("saving", "保存中");
        const title = getTitle();
        const body = getBody();
        const url = `/api/notes/${encodeURIComponent(noteId)}${force ? "?force=1" : ""}`;
        let res: FetchResponse;
        try {
          res = await fetchImpl(url, {
            method: "PUT",
            credentials: "same-origin",
            headers: jsonHeaders(),
            // Ordinary, force and unload body writes never carry tagIds.
            body: JSON.stringify(bodySavePayload(force, revision, title, body)),
          });
        } catch {
          state("error", "保存失败", "连不上服务");
          writeDraft();
          stopped = true;
          return;
        }
        if (res.status === 401) {
          writeDraft();
          options.onLogin?.();
          return;
        }
        if (res.status === 412) {
          const data = await readJSON(res);
          conflict = true;
          options.onConflict?.(data);
          state("error", "保存失败", "这一版在别处改过");
          writeDraft();
          stopped = true;
          return;
        }
        if (!res.ok) {
          state("error", "保存失败", `服务返回 ${res.status}`);
          writeDraft();
          stopped = true;
          return;
        }
        const data = await readJSON(res);
        // Decide whether the user had local tag intent BEFORE adopting the
        // response. Using the old saved set is what preserves edits made while
        // the body PUT was in flight; comparing with the new saved set would
        // mistake a remote tag change for local intent (or vice versa).
        const hadLocalIntent = !sameTagSet(pending, saved);
        adoptResponseTags(data);
        if (!hadLocalIntent) pending = [...saved];
        setRevision((data as { revision?: unknown } | null)?.revision);
        bodyDirty = getTitle() !== title || getBody() !== body;
        conflict = false;
        options.onHideConflict?.();
        tagVersion += 1;
        options.onTagsChanged?.();
        options.onSaved?.();
        didSave = true;
      }

      // Body first, then the tag-only write, both in the same queue and with
      // the latest revision. A deferred/cancelled tag confirmation stops here.
      if (!stopped && !conflict && !tagSaveDeferred && tagsDiffer()) {
        state("saving", "保存中");
        const outcome = await saveTags();
        if (outcome === "ok") didSave = true;
        else stopped = true;
      }

      if (!stopped && !conflict) {
        if (!bodyDirty && !tagsDiffer()) {
          clearDraft();
          state("saved", `已保存 ${clock()}`);
        } else {
          writeDraft();
          if (bodyDirty) {
            state("dirty", "未保存");
            options.onNeedsSave?.();
          } else if (tagsDiffer()) {
            state("dirty", "标签未保存", tagSaveDeferred ? "已取消公开确认" : "标签改动尚未保存");
            if (!tagSaveDeferred) options.onNeedsSave?.();
          }
        }
      } else if (conflict || !didSave) {
        writeDraft();
      }
    } catch {
      state("error", "保存失败", "连不上服务");
      writeDraft();
    } finally {
      saving = false;
      const nextQueued = queued;
      const nextForce = queuedForce;
      const nextRetryTags = queuedRetryTags;
      queued = false;
      queuedForce = false;
      queuedRetryTags = false;
      if (didSave || conflict) await refreshFromServer();
      if (didSave) options.onAfterSave?.();
      if (nextQueued) await runSave(nextForce, nextRetryTags);
    }
  };

  const flushOnHide = async (): Promise<void> => {
    if (!bodyDirty && !tagsDiffer()) return;
    writeDraft();
    if (!bodyDirty) return;
    const body = getBody();
    if (body.length > UNLOAD_LIMIT) return;
    try {
      await fetchImpl(`/api/notes/${encodeURIComponent(noteId)}`, {
        method: "PUT",
        credentials: "same-origin",
        keepalive: true,
        headers: jsonHeaders(),
        body: JSON.stringify(unloadSavePayload(revision, getTitle(), body)),
      });
    } catch {
      // The draft above is the fallback when the unload write cannot finish.
    }
  };

  return {
    get revision() {
      return revision;
    },
    get savedTagIds() {
      return [...saved];
    },
    get sharedTagIds() {
      return [...shared];
    },
    get pendingTagIds() {
      return [...pending];
    },
    tagsDiffer,
    isConflict: () => conflict,
    isBodyDirty: () => bodyDirty,
    isSaving: () => saving,
    isTagSaveDeferred: () => tagSaveDeferred,
    markBodyEdited() {
      bodyDirty = true;
    },
    setPendingTagIds(ids: readonly string[]) {
      pending = stringArray(ids);
      tagVersion += 1;
      tagSaveDeferred = false;
    },
    writeDraft,
    clearDraft,
    runSave,
    refreshFromServer,
    flushOnHide,
  };
}
