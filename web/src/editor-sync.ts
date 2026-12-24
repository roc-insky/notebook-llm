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
  title?: string;
  body?: string;
  baseRevision: number;
  savedAt: number;
  // New drafts always say whether the body (title/body) is part of the local
  // intent. Tag-only drafts carry no title/body snapshot at all. Legacy drafts
  // written before this flag existed are inferred from the snapshot.
  bodyIntent?: boolean;
  tagIds?: string[];
  baseTagIds?: string[];
};

export type SaveState = "dirty" | "saving" | "saved" | "error";

export type SaveControllerOptions = {
  noteId: string;
  revision: number;
  savedTagIds: string[];
  sharedTagIds: string[];
  pendingTagIds: string[];
  baseTagIds?: string[];
  bodyDirty: boolean;
  conflict?: boolean;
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
  /** Resolves once no save is running and no queued save is waiting to start. */
  waitForIdle(): Promise<void>;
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
    const bodyIntent = typeof parsed.bodyIntent === "boolean" ? parsed.bodyIntent : undefined;
    const hasBody = typeof parsed.body === "string";
    // A new tag-only draft has bodyIntent=false and no body snapshot. Legacy
    // drafts always stored the snapshot and have no bodyIntent flag.
    if (bodyIntent === undefined && !hasBody) return null;
    if (bodyIntent !== false && !hasBody) return null;
    const tagIds = Array.isArray(parsed.tagIds) ? stringArray(parsed.tagIds) : undefined;
    const baseTagIds = Array.isArray(parsed.baseTagIds) ? stringArray(parsed.baseTagIds) : undefined;
    return {
      ...(typeof parsed.title === "string" ? { title: parsed.title } : {}),
      ...(hasBody ? { body: parsed.body as string } : {}),
      baseRevision: typeof parsed.baseRevision === "number" ? parsed.baseRevision : 0,
      savedAt: typeof parsed.savedAt === "number" ? parsed.savedAt : 0,
      ...(bodyIntent !== undefined ? { bodyIntent } : {}),
      ...(tagIds !== undefined ? { tagIds } : {}),
      ...(baseTagIds !== undefined ? { baseTagIds } : {}),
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
    bodyDirty: boolean;
    savedTagIds: readonly string[];
    baseTagIds: readonly string[];
    pendingTagIds: readonly string[];
  },
): void {
  const draft: Draft = {
    baseRevision: value.baseRevision,
    savedAt: value.savedAt,
    bodyIntent: value.bodyDirty,
  };
  // Only a body edit owns title/body. A tag-only draft keeps no snapshot, so
  // reloading it can never replay stale text over a newer server revision.
  if (value.bodyDirty) {
    draft.title = value.title;
    draft.body = value.body;
  }
  if (!sameTagSet(value.pendingTagIds, value.savedTagIds)) {
    draft.tagIds = [...value.pendingTagIds];
    draft.baseTagIds = [...value.baseTagIds];
  }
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

// mergeTagIntent applies the user's intentional tag delta (pending relative
// to base) on top of the latest server tag set. Tags the user never touched
// stay as the server has them, so resolving a conflict cannot silently drop a
// tag another tab added. The result is sorted to match the server's tag order.
export function mergeTagIntent(
  base: readonly string[],
  latest: readonly string[],
  pending: readonly string[],
): string[] {
  const baseSet = new Set(base);
  const pendingSet = new Set(pending);
  const out: string[] = [];
  for (const id of latest) {
    if (baseSet.has(id) && !pendingSet.has(id)) continue;
    if (!out.includes(id)) out.push(id);
  }
  for (const id of pending) {
    if (!baseSet.has(id) && !out.includes(id)) out.push(id);
  }
  return out.sort();
}

export type EditorStartupInput = {
  draft: Draft | null;
  serverRevision: number;
  serverTitle: string;
  serverBody: string;
  serverSavedTagIds: readonly string[];
  serverSharedTagIds: readonly string[];
};

export type EditorStartup = {
  revision: number;
  serverRevision: number;
  savedTagIds: string[];
  sharedTagIds: string[];
  pendingTagIds: string[];
  baseTagIds: string[];
  bodyDirty: boolean;
  tagDirty: boolean;
  conflict: boolean;
  title: string;
  body: string;
  discardDraft: boolean;
};

// resolveEditorStartup merges a stored draft with the server-rendered note.
// It is kept free of DOM access so node:test can drive the real reload logic.
export function resolveEditorStartup(input: EditorStartupInput): EditorStartup {
  const saved = stringArray(input.serverSavedTagIds);
  const shared = stringArray(input.serverSharedTagIds);
  const clean = (discardDraft: boolean): EditorStartup => ({
    revision: input.serverRevision,
    serverRevision: input.serverRevision,
    savedTagIds: saved,
    sharedTagIds: shared,
    pendingTagIds: [...saved],
    baseTagIds: [...saved],
    bodyDirty: false,
    tagDirty: false,
    conflict: false,
    title: input.serverTitle,
    body: input.serverBody,
    discardDraft,
  });
  const draft = input.draft;
  if (!draft) return clean(false);

  // Drafts written before baseTagIds existed stored only a pending tag
  // snapshot. That snapshot may simply have mirrored the saved set at the time,
  // so it cannot tell us which tags were deliberate local changes. Treating it
  // as a delta against today's saved set would remove tags added remotely;
  // treating every entry as an addition could republish tags that were removed.
  // Suppress ambiguous legacy tag intent entirely and restore only body intent.
  const hasLegacyTagIntent = draft.tagIds !== undefined && draft.baseTagIds === undefined;
  const pending =
    !hasLegacyTagIntent && draft.tagIds !== undefined ? stringArray(draft.tagIds) : [...saved];
  const base = draft.baseTagIds !== undefined ? stringArray(draft.baseTagIds) : [...saved];
  const tagDirty =
    !hasLegacyTagIntent && draft.tagIds !== undefined && !sameTagSet(pending, saved);

  // An explicit bodyIntent=false means tag-only: never compare or replay its
  // title/body snapshot. Body drafts (explicit true or legacy without a flag)
  // are dirty only while their snapshot actually differs from the server.
  const bodyDirty =
    draft.bodyIntent === false
      ? false
      : (draft.body ?? "") !== input.serverBody || (draft.title ?? "") !== input.serverTitle;

  const hasIntent = bodyDirty || tagDirty;
  if (!hasIntent) return clean(true);

  // Keep the revision the local draft was based on. If the server moved on,
  // normal save and pagehide must not silently rebase onto the newer revision;
  // the user resolves the conflict explicitly first.
  const baseRevision = draft.baseRevision;
  const conflict = baseRevision !== input.serverRevision;
  return {
    revision: baseRevision,
    serverRevision: input.serverRevision,
    savedTagIds: saved,
    sharedTagIds: shared,
    pendingTagIds: pending,
    baseTagIds: base,
    bodyDirty,
    tagDirty,
    conflict,
    title: bodyDirty ? (draft.title ?? input.serverTitle) : input.serverTitle,
    body: bodyDirty ? (draft.body ?? input.serverBody) : input.serverBody,
    discardDraft: false,
  };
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
  let baseTags = stringArray(options.baseTagIds ?? options.savedTagIds);
  let bodyDirty = options.bodyDirty;
  let conflict = options.conflict ?? false;
  // Revision the editor title/body are based on. It can lag `revision` after a
  // tag-only conflict resolution advances the server revision without syncing
  // the (possibly stale) DOM text; body writes must use this baseline so the
  // server rejects them with 412 instead of letting stale text win.
  let bodyBaseRevision = options.revision;
  let bodyStale = false;
  let saving = false;
  let queued = false;
  let queuedForce = false;
  let queuedRetryTags = false;
  // Counts every in-progress save call, including the outer save while it is
  // refreshing or recursively running the queued save. Unlike `saving`, this
  // stays above zero across the gaps where a queued save has not started yet.
  let saveRuns = 0;
  let idleWaiters: Array<() => void> = [];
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
      baseRevision: bodyBaseRevision,
      savedAt: now(),
      bodyDirty,
      savedTagIds: saved,
      baseTagIds: baseTags,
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
      if (!hadLocalIntent) {
        pending = [...saved];
        baseTags = [...saved];
      }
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
      const sentRevision = revision;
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
            body: JSON.stringify(tagSavePayload(sentRevision, sentTagIds)),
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
        const nextRevision = (data as { revision?: unknown } | null)?.revision;
        // A successful tag write moves the server revision without changing
        // the body. Advance the body baseline only when the editor text is
        // known to be based on the revision we just wrote from; otherwise keep
        // the old baseline so a later body edit/pagehide still conflicts.
        const advanceBodyBase = !bodyStale && bodyBaseRevision === sentRevision;
        setRevision(nextRevision);
        if (advanceBodyBase && typeof nextRevision === "number") bodyBaseRevision = nextRevision;
        adoptResponseTags(data);
        // If the user edited tags while this request was in flight, keep the
        // newer pending set and loop to send it with the new revision. The
        // baseline becomes the set the server just confirmed.
        if (sameTagSet(pending, sentTagIds)) pending = [...saved];
        baseTags = [...saved];
        tagVersion += 1;
        options.onTagsChanged?.();
        if (tagsDiffer()) break;
        options.onHint?.(hintDefault);
        return "ok";
      }
    }
  };

  type LatestNote = {
    revision: number;
    title: string | null;
    body: string | null;
    tagIds: string[];
    sharedTagIds: string[];
  };

  // fetchLatestNote is used only for explicit conflict resolution: it reads
  // the newest revision and tag set so the local tag delta can be applied to
  // it with a fresh compare-and-swap instead of blindly replacing the set.
  const fetchLatestNote = async (): Promise<LatestNote | "stop" | "error"> => {
    let res: FetchResponse;
    try {
      res = await fetchImpl(`/api/notes/${encodeURIComponent(noteId)}`, {
        method: "GET",
        credentials: "same-origin",
        headers: { "X-Requested-With": "fetch" },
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
    if (!res.ok) {
      state("error", "保存失败", `服务返回 ${res.status}`);
      writeDraft();
      return "error";
    }
    const data = await readJSON(res);
    const found = typeof data === "object" && data !== null ? (data as Record<string, unknown>) : {};
    return {
      revision: typeof found.revision === "number" ? found.revision : revision,
      title: typeof found.title === "string" ? found.title : null,
      body: typeof found.body === "string" ? found.body : null,
      tagIds: Array.isArray(found.tagIds) ? stringArray(found.tagIds) : [...saved],
      sharedTagIds: Array.isArray(found.sharedTagIds) ? stringArray(found.sharedTagIds) : [...shared],
    };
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
    saveRuns += 1;
    tagVersion += 1;
    let didSave = false;
    let stopped = false;

    try {
      // A forced save only means "overwrite the body" when there is body
      // intent. A tag-only conflict must never PUT the old/snapshot title or
      // body, even when the overwrite button was pressed to resolve it.
      const resolvingTagConflict = force && !bodyDirtyAtStart && conflict;
      if (resolvingTagConflict) {
        state("saving", "保存中");
        const latest = await fetchLatestNote();
        if (latest === "stop" || latest === "error") {
          stopped = true;
          return;
        }
        // Re-apply only the tags the user intentionally added/removed on top
        // of the newest saved set; remote additions are preserved. The write
        // below uses this newest revision as its CAS precondition.
        saved = latest.tagIds;
        shared = latest.sharedTagIds;
        pending = mergeTagIntent(baseTags, latest.tagIds, pending);
        baseTags = [...saved];
        // The newer revision may include a remote body change. Adopt it as the
        // body baseline only when the editor text is known to match the latest
        // body (or was already based on that revision); otherwise keep the old
        // baseline so a later body edit/pagehide still conflicts instead of
        // overwriting remote text with the stale DOM.
        if (bodyBaseRevision === latest.revision) {
          bodyStale = false;
        } else if (
          latest.title !== null &&
          latest.body !== null &&
          latest.title === getTitle() &&
          latest.body === getBody()
        ) {
          bodyBaseRevision = latest.revision;
          bodyStale = false;
        } else {
          bodyStale = true;
        }
        if (latest.revision !== revision) setRevision(latest.revision);
        conflict = false;
        options.onHideConflict?.();
        tagVersion += 1;
        options.onTagsChanged?.();
        didSave = true;
      }

      if (bodyDirtyAtStart) {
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
            // Ordinary, force and unload body writes never carry tagIds. Use
            // the body baseline, which can lag the latest server revision after
            // a tag-only resolution so stale DOM text conflicts instead of
            // overwriting a remote body change.
            body: JSON.stringify(bodySavePayload(force, bodyBaseRevision, title, body)),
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
        if (hadLocalIntent) {
          // Keep the user's intentional delta (whatever changed while the body
          // PUT was in flight) on top of the newest saved tags; a remote tag
          // change must not be lost when resolving a body conflict with force.
          pending = mergeTagIntent(baseTags, saved, pending);
          baseTags = [...saved];
        } else {
          pending = [...saved];
          baseTags = [...saved];
        }
        const nextRevision = (data as { revision?: unknown } | null)?.revision;
        setRevision(nextRevision);
        if (typeof nextRevision === "number") {
          bodyBaseRevision = nextRevision;
          bodyStale = false;
        }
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
      // An explicit conflict resolution already fetched the newest note and
      // wrote the merged tag set; re-reading a possibly stale list right away
      // would undo it. Ordinary saves and unresolved conflicts still refresh.
      try {
        if (conflict || (didSave && !force)) await refreshFromServer();
        if (didSave) options.onAfterSave?.();
        if (nextQueued) await runSave(nextForce, nextRetryTags);
      } finally {
        saveRuns -= 1;
        if (saveRuns === 0) {
          const waiters = idleWaiters;
          idleWaiters = [];
          for (const wake of waiters) wake();
        }
      }
    }
  };

  const waitForIdle = (): Promise<void> => {
    if (saveRuns === 0 && !queued) return Promise.resolve();
    return new Promise((resolve) => {
      idleWaiters.push(resolve);
    });
  };

  const flushOnHide = async (): Promise<void> => {
    if (!bodyDirty && !tagsDiffer()) return;
    writeDraft();
    // A pending conflict must be resolved explicitly. The keepalive write
    // would bypass the conflict check and overwrite a newer server revision.
    // A stale body baseline after tag-only conflict resolution is equally
    // unsafe: only the draft is written until the user resolves it.
    if (conflict || !bodyDirty || bodyStale) return;
    const body = getBody();
    if (body.length > UNLOAD_LIMIT) return;
    try {
      await fetchImpl(`/api/notes/${encodeURIComponent(noteId)}`, {
        method: "PUT",
        credentials: "same-origin",
        keepalive: true,
        headers: jsonHeaders(),
        body: JSON.stringify(unloadSavePayload(bodyBaseRevision, getTitle(), body)),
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
    waitForIdle,
    isTagSaveDeferred: () => tagSaveDeferred,
    markBodyEdited() {
      bodyDirty = true;
    },
    setPendingTagIds(ids: readonly string[]) {
      const hadIntent = !sameTagSet(pending, saved);
      const next = stringArray(ids);
      // The delta is always measured from the saved set the user started
      // editing, so remote additions survive a later merge.
      if (!hadIntent) baseTags = [...saved];
      pending = next;
      if (sameTagSet(pending, saved)) baseTags = [...saved];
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
