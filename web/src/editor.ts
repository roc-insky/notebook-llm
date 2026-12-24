// 编辑器：CodeMirror 6 的 markdown 编辑面，800ms 防抖自动保存，
// 冲突时给两条明确的出路（覆盖 / 另存副本），预览走同源 iframe。

import { EditorState } from "@codemirror/state";
import { EditorView, keymap, placeholder } from "@codemirror/view";
import { defaultKeymap, history, historyKeymap, indentWithTab } from "@codemirror/commands";
import { markdown } from "@codemirror/lang-markdown";
import { HighlightStyle, syntaxHighlighting } from "@codemirror/language";
import { tags } from "@lezer/highlight";
import {
  IMAGE_TYPES,
  classifyImages,
  hasImageCandidate,
  imageBatchRejectedText,
  mapAnchor,
  uploadAsset,
  type Anchor,
  type UploadResult,
} from "./image-paste.ts";
import {
  attachmentFailureText,
  attachmentRejectionText,
  classifyAttachments,
  parseUploadPolicy,
} from "./attachment-upload.ts";
import { ACTIONS, applyAction, type ActionId } from "./markdown-toolbar.ts";
import { confirmExposure, sharedLabels } from "./tag-state.ts";
import {
  createSaveController,
  readStoredDraft,
  resolveEditorStartup,
  type SaveController,
} from "./editor-sync.ts";

const SAVE_DELAY = 800;
const PREVIEW_DELAY = 350;
// A stuck save must not pin the global upload lock forever.
const SAVE_WAIT_LIMIT_MS = 10_000;

const highlightStyle = HighlightStyle.define([
  { tag: tags.heading1, fontSize: "1.32em", fontWeight: "600", color: "var(--ink)" },
  { tag: tags.heading2, fontSize: "1.18em", fontWeight: "600", color: "var(--ink)" },
  { tag: tags.heading3, fontSize: "1.06em", fontWeight: "600", color: "var(--ink)" },
  { tag: [tags.heading4, tags.heading5, tags.heading6], fontWeight: "600", color: "var(--ink)" },
  { tag: tags.emphasis, fontStyle: "italic" },
  { tag: tags.strong, fontWeight: "700" },
  { tag: [tags.link, tags.url], color: "var(--accent)" },
  { tag: tags.monospace, color: "var(--ink-2)" },
  { tag: tags.quote, color: "var(--ink-2)" },
  { tag: tags.strikethrough, textDecoration: "line-through" },
  { tag: tags.processingInstruction, color: "var(--ink-2)" },
  { tag: tags.contentSeparator, color: "var(--rule)" },
]);

const root = document.getElementById("editor-root");
if (root) start(root);

function start(root: HTMLElement) {
  const noteId = root.dataset.noteId ?? "";
  const nonce = root.dataset.nonce ?? "";
  const serverRevision = Number(root.dataset.revision ?? "0") || 0;

  const titleInput = document.getElementById("note-title") as HTMLInputElement;
  const stateEl = document.getElementById("save-state") as HTMLElement;
  const saveButton = document.getElementById("save-now") as HTMLButtonElement | null;
  const badge = document.getElementById("render-badge") as HTMLElement | null;
  const retryButton = document.getElementById("render-retry") as HTMLButtonElement | null;
  const wordCount = document.getElementById("word-count") as HTMLElement | null;
  const panes = document.getElementById("panes") as HTMLElement;
  const banner = document.getElementById("conflict-banner") as HTMLElement;
  const bannerDetail = document.getElementById("conflict-detail") as HTMLElement;
  const overwriteButton = document.getElementById("conflict-overwrite") as HTMLButtonElement;
  const forkButton = document.getElementById("conflict-fork") as HTMLButtonElement;
  const preview = document.getElementById("preview") as HTMLIFrameElement;
  const cmHost = document.getElementById("cm") as HTMLElement;
  const bodyField = document.getElementById("note-body") as HTMLTextAreaElement | null;
  const serverBody = bodyField ? bodyField.value : "";
  const tagStateField = document.getElementById("tag-state") as HTMLTextAreaElement | null;
  const tagChipsEl = document.getElementById("tag-chips") as HTMLElement | null;
  const tagBanner = document.getElementById("tag-banner") as HTMLElement | null;
  const tagBannerDetail = document.getElementById("tag-banner-detail") as HTMLElement | null;
  const tagSearch = document.getElementById("tag-search") as HTMLInputElement | null;
  const tagAddForm = document.getElementById("tag-add-form") as HTMLFormElement | null;
  const tagAddSubmit = document.getElementById("tag-add-submit") as HTMLButtonElement | null;
  const tagSuggestions = document.getElementById("tag-suggestions") as HTMLUListElement | null;
  const tagEditorHint = document.getElementById("tag-editor-hint") as HTMLElement | null;
  const DEFAULT_TAG_HINT =
    "标签修改会单独保存，不触碰正文；若加入的标签正在分享，会先确认公开范围。";

  const stringArray = (value: unknown): string[] => {
    if (!Array.isArray(value)) return [];
    const out: string[] = [];
    for (const item of value) {
      if (typeof item === "string" && item !== "" && !out.includes(item)) out.push(item);
    }
    return out;
  };

  // 已保存的标签关联和公开状态来自服务端（隐藏的 tag-state JSON）。
  // 待保存的标签单独放在 pendingTagIds 里；只有正文保存之外的标签写请求
  // 才会发送它，普通/强制/卸载正文保存一律不带 tagIds。
  let initialSavedTagIds: string[] = [];
  let initialSharedTagIds: string[] = [];
  if (tagStateField) {
    try {
      const parsed = JSON.parse(tagStateField.value) as { tagIds?: unknown; sharedTagIds?: unknown };
      initialSavedTagIds = stringArray(parsed.tagIds);
      initialSharedTagIds = stringArray(parsed.sharedTagIds);
    } catch {
      // 服务端渲染的 JSON 异常时退回空状态，不阻断正文编辑。
    }
  }
  const tagNames = new Map<string, string>();
  for (const chip of Array.from(document.querySelectorAll<HTMLElement>("#tag-chips [data-tag-chip]"))) {
    const id = chip.dataset.tagChip ?? "";
    const name = chip.querySelector<HTMLElement>(".tag-chip-name")?.textContent ?? "";
    if (id !== "") tagNames.set(id, name);
  }

  const draftKey = `note-draft-${noteId}`;
  const serverTitle = titleInput.value;
  const draft = readStoredDraft(localStorage, draftKey);
  const startup = resolveEditorStartup({
    draft,
    serverRevision,
    serverTitle,
    serverBody,
    serverSavedTagIds: initialSavedTagIds,
    serverSharedTagIds: initialSharedTagIds,
  });
  titleInput.value = startup.title;
  const initialPendingTagIds = startup.pendingTagIds;
  const initialBaseTagIds = startup.baseTagIds;
  const bodyDraftDiffers = startup.bodyDirty;
  const initialBody = startup.body;
  if (startup.discardDraft) {
    try {
      localStorage.removeItem(draftKey);
    } catch {
      // Storage may be unavailable; the clean server state is already applied.
    }
  }

  const view = new EditorView({
    state: EditorState.create({
      doc: initialBody,
      extensions: [
        history(),
        markdown(),
        EditorView.lineWrapping,
        EditorView.domEventHandlers({
          paste: (event) => handlePaste(event),
          dragover: (event) => handleDragOver(event),
          drop: (event) => handleDrop(event),
        }),
        EditorView.cspNonce.of(nonce),
        syntaxHighlighting(highlightStyle),
        placeholder("开始写。"),
        keymap.of([
          // defaultKeymap 把 Mod-i 绑成了 selectParentSyntax（选父级语法节点）。
          // 同一个 keymap 里先列出的绑定先试，所以这三条排在它前面，⌘I 才是斜体。
          { key: "Mod-b", run: () => (runAction("bold"), true) },
          { key: "Mod-i", run: () => (runAction("italic"), true) },
          { key: "Mod-k", run: () => (runAction("link"), true) },
          ...defaultKeymap,
          ...historyKeymap,
          indentWithTab,
          { key: "Mod-s", run: saveNow },
          { key: "Mod-Enter", run: saveNow },
        ]),
        EditorView.updateListener.of((update) => {
          if (!update.docChanged) return;
          for (const anchor of pendingAnchors) {
            Object.assign(anchor, mapAnchor(anchor, update.changes));
          }
          onEdit();
        }),
      ],
    }),
    parent: cmHost,
  });

  const runAction = (id: ActionId) => {
    if (view.composing) return; // 输入法组字中途不动文档
    const sel = view.state.selection.main;
    const edit = applyAction(view.state.doc.toString(), sel.from, sel.to, id);
    view.dispatch({
      changes: { from: edit.from, to: edit.to, insert: edit.insert },
      selection: { anchor: edit.selFrom, head: edit.selTo },
      scrollIntoView: true,
      // 带非 input.type/delete 的 userEvent，history 就不会把这次改动并进上一次
      // （包装后 500ms 内点拆包，重叠区间会被合并）；一次点击 = 一步撤销。
      userEvent: "input.toolbar",
    });
    // 焦点可能在别处（例如标题输入框）：这次点击把焦点交给编辑器并滚到插入点。
    // 工具栏按钮的 mousedown 已 preventDefault，编辑器本来有焦点时这里是无害的。
    view.focus();
  };

  const policy = parseUploadPolicy(root.dataset.uploadExts, root.dataset.uploadMaxMb);
  const uploadButton = document.getElementById("upload-file") as HTMLButtonElement | null;
  const uploadInput = document.getElementById("upload-input") as HTMLInputElement | null;
  if (uploadInput) uploadInput.accept = policy.extensions.map((extension) => `.${extension}`).join(",");

  const toolbar = document.getElementById("md-toolbar");
  if (toolbar) {
    // 服务端先渲染了上传按钮和文件输入框；这里只往后追加 markdown 按钮，不能整个重写 innerHTML。
    for (const action of ACTIONS) {
      const button = document.createElement("button");
      button.type = "button";
      button.className = "md-btn";
      button.dataset.md = action.id;
      button.title = action.title;
      button.setAttribute("aria-label", action.label);
      const icon = document.createElement("span");
      icon.setAttribute("aria-hidden", "true");
      icon.innerHTML = action.icon;
      button.append(icon);
      toolbar.append(button);
    }
    // 点按钮不能让编辑器失焦：sel 和光标都要留着。
    toolbar.addEventListener("mousedown", (event) => event.preventDefault());
    toolbar.addEventListener("click", (event) => {
      const target = event.target;
      if (!(target instanceof Element)) return;
      const button = target.closest<HTMLButtonElement>("button[data-md]");
      const id = button?.dataset.md as ActionId | undefined;
      if (id) runAction(id);
    });
  }

  const pendingAnchors: Anchor[] = [];
  let uploading = false;
  // After an upload error is shown, ignore save state changes until the user
  // edits or starts another upload so a late save cannot replace the reason.
  let holdUploadError = false;

  let saveTimer: number | undefined;
  let previewTimer: number | undefined;
  let idleTimer: number | undefined;
  let catalogSeq = 0;
  let suggestionSeq = 0;
  let tagBusy = false;
  // 另存为副本之后，本地这段文字已经写进副本；离开页面时不要再把它存回原笔记的草稿。
  let forkedAway = false;
  // 保存/草稿队列由 editor-sync 拥有；这里只负责 DOM、目录和预览的接线。
  let sync!: SaveController;

  const writeDraft = () => sync.writeDraft();
  const clearDraft = () => sync.clearDraft();
  const runSave = (force: boolean, retryTags = false): Promise<void> => sync.runSave(force, retryTags);

  const clock = () => {
    const now = new Date();
    return `${String(now.getHours()).padStart(2, "0")}:${String(now.getMinutes()).padStart(2, "0")}`;
  };

  const setState = (state: "dirty" | "saving" | "saved" | "error", text: string, title = "") => {
    if (idleTimer !== undefined) {
      clearTimeout(idleTimer);
      idleTimer = undefined;
    }
    stateEl.dataset.state = state;
    stateEl.textContent = text;
    stateEl.title = title;
    stateEl.classList.remove("idle");
    if (state === "saved") {
      idleTimer = window.setTimeout(() => stateEl.classList.add("idle"), 3000);
    }
  };

  const redirectToLogin = () => {
    writeDraft();
    location.href = "/login?next=" + encodeURIComponent(location.pathname + location.search);
  };

  const uploadFailureText = (result: Extract<UploadResult, { ok: false }>, maxBytes: number): string => {
    switch (result.reason) {
      case "too_large":
        return `图片太大，上限 ${maxBytes >> 20} MB`;
      case "unsupported":
        return "这种图片传不了";
      case "conflict":
        return "同名文件已存在且内容不同";
      case "network":
        return "图片上传失败，检查连接后重试";
      default:
        return result.status ? `图片上传失败（HTTP ${result.status}）` : "图片上传失败";
    }
  };

  type UploadKind = "image" | "attachment";
  type AcceptedUpload = { file: File; kind: UploadKind };

  const imagePrecheckReason = (file: File, maxBytes: number): string => {
    if (file.size === 0) return "空文件";
    if (file.size > maxBytes) return `图片太大，上限 ${maxBytes >> 20} MB`;
    return "这种图片传不了";
  };

  // Wait for any save (including a queued one that starts after the active one
  // finishes) but never longer than SAVE_WAIT_LIMIT_MS.
  const waitForSaveBeforeError = async (): Promise<void> => {
    let timer: number | undefined;
    try {
      const timeout = new Promise<void>((resolve) => {
        timer = window.setTimeout(resolve, SAVE_WAIT_LIMIT_MS);
      });
      await Promise.race([
        Promise.all([runSave(false).catch(() => undefined), sync.waitForIdle()]),
        timeout,
      ]);
    } finally {
      if (timer !== undefined) window.clearTimeout(timer);
    }
  };

  const insertFiles = async (files: File[], pos: number): Promise<void> => {
    if (files.length === 0) return;
    if (uploading) {
      setState("saving", "正在上传，请稍候");
      return;
    }
    uploading = true;
    holdUploadError = false;
    try {
      const messages: string[] = [];
      const imageFiles = files.filter((file) => IMAGE_TYPES.has(file.type));
      const otherFiles = files.filter((file) => !IMAGE_TYPES.has(file.type));

      // Only the four content-sniffed image types are always allowed. Other
      // image/* files (svg, bmp, heic, ...) follow the attachment allowlist.
      const imageBatch = classifyImages(imageFiles, policy.maxBytes);
      const imageBatchRejected = imageBatch.rejected > 0;
      // A rejected image means the whole image batch is skipped, as before.
      const acceptedImages = new Set<File>(imageBatchRejected ? [] : imageBatch.images);
      if (imageBatchRejected) {
        messages.push(imageBatchRejectedText(policy.maxBytes));
        for (const file of imageFiles) {
          if (!acceptedImages.has(file)) {
            messages.push(`${file.name}：${imagePrecheckReason(file, policy.maxBytes)}`);
          }
        }
      }

      const attachmentBatch = classifyAttachments(otherFiles, policy);
      const rejectedText = attachmentRejectionText(attachmentBatch, policy);
      if (rejectedText) messages.push(rejectedText);
      const acceptedAttachments = new Set(attachmentBatch.accepted);

      // Keep the user's selection/paste order across image and attachment files.
      const accepted: AcceptedUpload[] = [];
      for (const file of files) {
        if (IMAGE_TYPES.has(file.type)) {
          if (acceptedImages.has(file)) accepted.push({ file, kind: "image" });
        } else if (acceptedAttachments.has(file)) {
          accepted.push({ file, kind: "attachment" });
        }
      }

      if (accepted.length > 0) {
        const anchor: Anchor = { pos };
        pendingAnchors.push(anchor);
        const allImages = accepted.every((item) => item.kind === "image");
        if (allImages) {
          setState("saving", accepted.length > 1 ? `图片上传中（${accepted.length} 张）` : "图片上传中…");
        } else {
          setState("saving", `上传中 ${accepted.length} 个文件…`);
        }
        try {
          const results = await Promise.all(accepted.map((item) => uploadAsset(fetch, noteId, item.file)));
          if (results.some((result) => !result.ok && result.reason === "auth")) {
            redirectToLogin();
            return;
          }
          const inserted: string[] = [];
          for (let i = 0; i < accepted.length; i += 1) {
            const item = accepted[i];
            const result = results[i];
            if (!result.ok) {
              const reason =
                item.kind === "image"
                  ? uploadFailureText(result, policy.maxBytes)
                  : attachmentFailureText(result, policy);
              messages.push(`${item.file.name}：${reason}`);
              continue;
            }
            inserted.push(item.kind === "image" ? result.markdown : result.linkMarkdown);
          }
          if (inserted.length > 0) {
            // 每批只按原选择顺序用换行拼接，批次前后不加空行。
            const text = inserted.join("\n");
            // 用户已经把光标挪走时只插入、不抢光标；还停在锚点才跟到内容末尾。
            const sel = view.state.selection.main;
            const keepCaret = sel.empty && sel.head === anchor.pos;
            const hadFocus = view.hasFocus;
            view.dispatch({
              changes: { from: anchor.pos, insert: text },
              ...(keepCaret ? { selection: { anchor: anchor.pos + text.length, scrollIntoView: true } } : {}),
            });
            if (hadFocus) view.focus();
          }
        } finally {
          const index = pendingAnchors.indexOf(anchor);
          if (index >= 0) pendingAnchors.splice(index, 1);
        }
      }

      if (messages.length === 0) return;
      const text = messages.join("；");
      // Wait for the successful insertions to autosave before surfacing failures.
      await waitForSaveBeforeError();
      holdUploadError = true;
      setState("error", text);
    } finally {
      uploading = false;
    }
  };

  if (uploadButton) {
    uploadButton.addEventListener("click", () => {
      if (uploadButton.disabled) return;
      if (uploading) {
        setState("saving", "正在上传，请稍候");
        return;
      }
      uploadInput?.click();
    });
  }
  if (uploadInput) {
    uploadInput.addEventListener("change", () => {
      const files = Array.from(uploadInput.files ?? []);
      uploadInput.value = "";
      if (files.length > 0) void insertFiles(files, view.state.selection.main.from);
    });
  }

  // 剪贴板里只要还有可粘的文字，就按文字走（网页里复制的图文段落）。
  const handlePaste = (event: ClipboardEvent): boolean => {
    const data = event.clipboardData;
    if (!data) return false;
    if ((data.getData("text/plain") ?? "").length > 0) return false;
    const files = Array.from(data.files ?? []);
    if (files.length === 0) return false;
    event.preventDefault();
    void insertFiles(files, view.state.selection.main.from);
    return true;
  };

  const handleDragOver = (event: DragEvent): boolean => {
    // 拖进来的是文件就拦下默认行为（否则浏览器会导航打开）；文字照旧。
    const files = Array.from(event.dataTransfer?.files ?? []);
    const types = event.dataTransfer ? Array.from(event.dataTransfer.types) : [];
    if (!types.includes("Files") && !hasImageCandidate(files)) return false;
    event.preventDefault();
    if (event.dataTransfer) event.dataTransfer.dropEffect = "copy";
    return true;
  };

  const handleDrop = (event: DragEvent): boolean => {
    const files = Array.from(event.dataTransfer?.files ?? []);
    if (files.length === 0) return false;
    event.preventDefault();
    const pos = view.posAtCoords({ x: event.clientX, y: event.clientY }) ?? view.state.selection.main.head;
    void insertFiles(files, pos);
    return true;
  };

  const setBadge = (status: string) => {
    if (!badge) return;
    const labels: Record<string, string> = {
      queued: "待更新",
      rendering: "待更新",
      ready: "已更新",
      failed: "图表失败",
    };
    badge.dataset.status = status;
    badge.textContent = labels[status] ?? "待更新";
    // 失败之后唯一能做的事是重来一次，入口就放在徽标旁边，而不是让人去找文档。
    if (retryButton) retryButton.hidden = status !== "failed";
  };

  // 页面是服务端渲染的：徽标和重试入口的初始状态得按 data-status 摆一次，
  // 否则一条早已失败的笔记要等到下一次保存或轮询才会出现「重试生成」。
  if (badge?.dataset.status) setBadge(badge.dataset.status);

  // 重试走和自动保存相同的队列：POST 只是把这一版重新排上，工人在后台渲染。
  retryButton?.addEventListener("click", async () => {
    retryButton.disabled = true;
    try {
      const res = await fetch(`/api/notes/${encodeURIComponent(noteId)}/render`, {
        method: "POST",
        credentials: "same-origin",
        headers: { "X-Requested-With": "fetch" },
      });
      if (res.status === 401) {
        // The session expired while the tab sat open; the click is a write, so
        // send the user through login rather than leaving the button dead.
        location.href = "/login?next=" + encodeURIComponent(location.pathname + location.search);
        return;
      }
      if (res.ok) {
        if (badge) badge.title = "";
        setBadge("queued");
        pollRenderStatus();
      }
    } catch {
      // 网络失败就保持原状，用户可以再点一次。
    } finally {
      retryButton.disabled = false;
    }
  });

  // 保存之后成品还在队列里，徽标不能一直停在「待更新」：轮询渲染状态，
  // 直到就绪、失败，或者用户又改了（新的一次保存会重新开始）。
  let statusPoll: number | undefined;
  let statusAttempts = 0;

  const stopRenderPoll = () => {
    if (statusPoll !== undefined) {
      clearTimeout(statusPoll);
      statusPoll = undefined;
    }
  };

  const pollRenderStatus = () => {
    stopRenderPoll();
    statusAttempts = 0;
    const tick = async () => {
      if (sync.isBodyDirty() || sync.isConflict()) return;
      statusAttempts += 1;
      try {
        const res = await fetch(`/api/notes/${encodeURIComponent(noteId)}/render`, {
          credentials: "same-origin",
        });
        if (res.ok) {
          const data = (await res.json()) as {
            status?: unknown;
            revision?: unknown;
            error?: unknown;
          };
          const status = typeof data.status === "string" ? data.status : "queued";
          const sameRevision = typeof data.revision === "number" ? data.revision === sync.revision : true;
          if (status === "ready" && sameRevision) {
            setBadge("ready");
            stopRenderPoll();
            return;
          }
          if (status === "failed") {
            setBadge("failed");
            if (badge) badge.title = typeof data.error === "string" ? data.error : "";
            stopRenderPoll();
            return;
          }
        }
      } catch {
        // 网络抖一下就再试一次，不打断保存流程。
      }
      if (statusAttempts >= 30) {
        stopRenderPoll();
        return;
      }
      statusPoll = window.setTimeout(() => {
        void tick();
      }, 2000);
    };
    void tick();
  };

  const syncTitle = () => {
    document.title = `${titleInput.value.trim() || "未命名"} · 笔记`;
  };

  const updateWordCount = () => {
    if (!wordCount) return;
    const text = view.state.doc.toString();
    const cjk = text.match(/[\u3400-\u9fff]/g)?.length ?? 0;
    const words = text.replace(/[\u3400-\u9fff]/g, " ").match(/[A-Za-z0-9_'-]+/g)?.length ?? 0;
    const count = cjk + words;
    wordCount.textContent = count > 0 ? `${count.toLocaleString("zh-CN")} 字` : "";
  };

  const showConflict = (data: unknown) => {
    const current =
      data && typeof data === "object" && typeof (data as { currentRevision?: unknown }).currentRevision === "number"
        ? (data as { currentRevision: number }).currentRevision
        : 0;
    const serverTitle =
      data && typeof data === "object" && typeof (data as { title?: unknown }).title === "string"
        ? (data as { title: string }).title
        : "";
    bannerDetail.textContent =
      current > 0
        ? `服务器上是第 ${current} 版${serverTitle !== "" ? `「${serverTitle}」` : ""}。你的未保存内容还在；在明确覆盖前不会自动保存，标签改动会合并服务器上新增的标签。`
        : "服务器上的版本更新了。你的未保存内容还在；在明确覆盖前不会自动保存，标签改动会合并服务器上新增的标签。";
    banner.hidden = false;
  };

  const hideConflict = () => {
    banner.hidden = true;
    bannerDetail.textContent = "";
  };

  // ---------- 标签 ----------

  const tagsDiffer = () => sync.tagsDiffer();

  const renderTagChips = () => {
    if (!tagChipsEl) return;
    const pendingTagIds = sync.pendingTagIds;
    tagChipsEl.textContent = "";
    if (pendingTagIds.length === 0) {
      const empty = document.createElement("span");
      empty.className = "tag-empty";
      empty.id = "tag-empty";
      empty.textContent = "还没有标签";
      tagChipsEl.append(empty);
      return;
    }
    for (const id of pendingTagIds) {
      const name = tagNames.get(id) ?? "未知标签";
      const chip = document.createElement("span");
      chip.className = "tag-chip";
      chip.dataset.tagChip = id;
      const label = document.createElement("span");
      label.className = "tag-chip-name";
      label.textContent = name;
      const remove = document.createElement("button");
      remove.type = "button";
      remove.className = "tag-chip-remove";
      remove.dataset.removeTag = id;
      remove.setAttribute("aria-label", `从这篇笔记移除标签：${name}`);
      remove.textContent = "×";
      chip.append(label, remove);
      tagChipsEl.append(chip);
    }
  };

  // 公开横幅只认服务端已保存的关联和公开状态；待保存的标签不改变横幅。
  const renderTagBanner = () => {
    if (!tagBanner || !tagBannerDetail) return;
    const tags = Array.from(tagNames, ([id, name]) => ({ id, name }));
    const labels = sharedLabels(tags, sync.savedTagIds, sync.sharedTagIds);
    tagBannerDetail.textContent = labels.join("、");
    tagBanner.hidden = labels.length === 0;
  };

  type TagItem = { id: string; name: string };

  const parseTagItems = (data: unknown): TagItem[] => {
    if (typeof data !== "object" || data === null) return [];
    const items = (data as { items?: unknown }).items;
    if (!Array.isArray(items)) return [];
    const out: TagItem[] = [];
    for (const item of items) {
      if (typeof item !== "object" || item === null) continue;
      const t = item as { id?: unknown; name?: unknown };
      if (typeof t.id === "string" && typeof t.name === "string") out.push({ id: t.id, name: t.name });
    }
    return out;
  };

  const hideTagSuggestions = () => {
    suggestionSeq += 1;
    if (!tagSuggestions) return;
    tagSuggestions.hidden = true;
    tagSuggestions.textContent = "";
    tagSearch?.setAttribute("aria-expanded", "false");
  };

  const refreshCatalog = async (): Promise<void> => {
    const seq = ++catalogSeq;
    try {
      const res = await fetch("/api/tags", {
        credentials: "same-origin",
        headers: { "X-Requested-With": "fetch" },
      });
      if (!res.ok) return;
      const items = parseTagItems(await res.json().catch(() => null));
      if (seq !== catalogSeq) return;
      for (const item of items) tagNames.set(item.id, item.name);
      renderTagChips();
      renderTagBanner();
    } catch {
      // 目录刷新是后台辅助，失败不影响编辑和保存。
    }
  };

  // 保存后或窗口重新聚焦时重读服务端的已保存关联/公开状态。这里的丢弃规则、
  // 冲突检测和待保存标签保护由 editor-sync 统一维护。
  const refreshFromServer = (): Promise<void> => sync.refreshFromServer();

  const loadTagSuggestions = async (value: string): Promise<void> => {
    const query = value.trim();
    const seq = ++suggestionSeq;
    if (!tagSuggestions) return;
    if (query === "") {
      hideTagSuggestions();
      return;
    }
    try {
      const res = await fetch(`/api/tags?q=${encodeURIComponent(query)}`, {
        credentials: "same-origin",
        headers: { "X-Requested-With": "fetch" },
      });
      if (seq !== suggestionSeq) return;
      if (!res.ok) {
        hideTagSuggestions();
        return;
      }
      const items = parseTagItems(await res.json().catch(() => null));
      if (seq !== suggestionSeq) return;
      for (const item of items) tagNames.set(item.id, item.name);
      const lower = query.toLowerCase();
      const exact = items.some((item) => item.name.trim().toLowerCase() === lower);
      const available = items.filter((item) => !sync.pendingTagIds.includes(item.id));
      tagSuggestions.textContent = "";
      for (const item of available) {
        const li = document.createElement("li");
        const button = document.createElement("button");
        button.type = "button";
        button.className = "tag-suggestion";
        button.dataset.tagSuggest = item.id;
        button.textContent = item.name;
        li.append(button);
        tagSuggestions.append(li);
      }
      if (!exact) {
        const li = document.createElement("li");
        const button = document.createElement("button");
        button.type = "button";
        button.className = "tag-suggestion tag-suggestion-create";
        button.dataset.tagCreate = query;
        button.textContent = `新建标签「${query}」并添加`;
        li.append(button);
        tagSuggestions.append(li);
      }
      if (tagSuggestions.childElementCount === 0) {
        const li = document.createElement("li");
        li.className = "tag-suggestion-empty";
        li.textContent = "已经在标签里了";
        tagSuggestions.append(li);
      }
      tagSuggestions.hidden = false;
      tagSearch?.setAttribute("aria-expanded", "true");
      renderTagChips();
      renderTagBanner();
    } catch {
      if (seq === suggestionSeq) hideTagSuggestions();
    }
  };

  const scheduleSave = () => {
    if (saveTimer !== undefined) clearTimeout(saveTimer);
    saveTimer = window.setTimeout(() => {
      saveTimer = undefined;
      void runSave(false);
    }, SAVE_DELAY);
  };

  function saveNow(): boolean {
    void runSave(false, true);
    return true;
  }

  const onEdit = () => {
    holdUploadError = false;
    updateWordCount();
    sync.markBodyEdited();
    if (sync.isConflict()) {
      setState("dirty", "未保存", "这一版在别处改过");
      sync.writeDraft();
      return;
    }
    setState("dirty", "未保存");
    scheduleSave();
    schedulePreview();
  };

  const onTagEdit = () => {
    holdUploadError = false;
    if (tagEditorHint) tagEditorHint.textContent = DEFAULT_TAG_HINT;
    if (sync.isConflict()) {
      setState("dirty", "未保存", "这一版在别处改过");
      sync.writeDraft();
      return;
    }
    setState("dirty", "未保存", "标签未保存");
    sync.writeDraft();
    scheduleSave();
  };

  const addPendingTag = (id: string, name: string) => {
    if (name !== "") tagNames.set(id, name);
    if (tagSearch) tagSearch.value = "";
    hideTagSuggestions();
    if (sync.pendingTagIds.includes(id)) {
      if (tagEditorHint) tagEditorHint.textContent = "这个标签已经在笔记里了。";
      return;
    }
    sync.setPendingTagIds([...sync.pendingTagIds, id]);
    renderTagChips();
    onTagEdit();
  };

  const createTagRequest = async (
    name: string,
  ): Promise<{ item?: TagItem; error?: string; conflict?: boolean }> => {
    try {
      const res = await fetch("/api/tags", {
        method: "POST",
        credentials: "same-origin",
        headers: { "Content-Type": "application/json", "X-Requested-With": "fetch" },
        body: JSON.stringify({ name }),
      });
      if (res.status === 401) {
        writeDraft();
        location.href = "/login?next=" + encodeURIComponent(location.pathname + location.search);
        return {};
      }
      if (res.status === 409) return { conflict: true, error: "同名标签已存在，请从建议里选择它。" };
      if (!res.ok) {
        return {
          error:
            res.status === 400
              ? "标签名需要 1–80 个字符（去掉首尾空格）。"
              : `创建标签失败：服务返回 ${res.status}。`,
        };
      }
      const data = (await res.json().catch(() => null)) as { id?: unknown; name?: unknown } | null;
      if (!data || typeof data.id !== "string") return { error: "创建标签失败：服务没有返回标签。" };
      return {
        item: { id: data.id, name: typeof data.name === "string" && data.name !== "" ? data.name : name },
      };
    } catch {
      return { error: "创建标签失败：连不上服务。检查连接后重试。" };
    }
  };

  const submitTagQuery = async (value: string): Promise<void> => {
    const query = value.trim();
    if (query === "" || tagBusy) return;
    tagBusy = true;
    if (tagAddSubmit) tagAddSubmit.disabled = true;
    try {
      const res = await fetch(`/api/tags?q=${encodeURIComponent(query)}`, {
        credentials: "same-origin",
        headers: { "X-Requested-With": "fetch" },
      });
      if (res.status === 401) {
        writeDraft();
        location.href = "/login?next=" + encodeURIComponent(location.pathname + location.search);
        return;
      }
      if (!res.ok) {
        if (tagEditorHint) tagEditorHint.textContent = `查找标签失败：服务返回 ${res.status}。`;
        return;
      }
      const items = parseTagItems(await res.json().catch(() => null));
      const lower = query.toLowerCase();
      const exact = items.find((item) => item.name.trim().toLowerCase() === lower);
      for (const item of items) tagNames.set(item.id, item.name);
      if (exact) {
        if (sync.pendingTagIds.includes(exact.id)) {
          if (tagEditorHint) tagEditorHint.textContent = "这个标签已经在笔记里了。";
          if (tagSearch) tagSearch.value = "";
          hideTagSuggestions();
          return;
        }
        addPendingTag(exact.id, exact.name);
        return;
      }
      const created = await createTagRequest(query);
      if (created.item) {
        addPendingTag(created.item.id, created.item.name);
        return;
      }
      if (created.error && tagEditorHint) tagEditorHint.textContent = created.error;
      if (created.conflict) void loadTagSuggestions(query);
    } catch {
      if (tagEditorHint) tagEditorHint.textContent = "查找标签失败：连不上服务。检查连接后重试。";
    } finally {
      tagBusy = false;
      if (tagAddSubmit) tagAddSubmit.disabled = false;
    }
  };

  const handleSuggestionCreate = async (name: string): Promise<void> => {
    if (name === "" || tagBusy) return;
    tagBusy = true;
    if (tagAddSubmit) tagAddSubmit.disabled = true;
    try {
      const created = await createTagRequest(name);
      if (created.item) {
        addPendingTag(created.item.id, created.item.name);
        return;
      }
      if (created.error && tagEditorHint) tagEditorHint.textContent = created.error;
      if (created.conflict) void loadTagSuggestions(name);
    } finally {
      tagBusy = false;
      if (tagAddSubmit) tagAddSubmit.disabled = false;
    }
  };

  // ---------- 预览 ----------

  let previewBroken = false;
  let previewBody: string | null = null;
  let previewHtml: string | null = null;
  let previewMermaid: string[] = [];

  const markPreviewUnavailable = (reason?: string) => {
    previewBroken = true;
    preview.contentWindow?.postMessage({ type: "unavailable", reason }, location.origin);
  };

  const sendPreview = () => {
    if (previewHtml === null) return;
    const target = preview.contentWindow;
    if (!target) return;
    target.postMessage({ type: "render", html: previewHtml, mermaid: previewMermaid, noteId }, location.origin);
  };

  const refreshPreview = async (force: boolean): Promise<void> => {
    if (previewBroken) return;
    const body = view.state.doc.toString();
    if (!force && body === previewBody) return;
    previewBody = body;
    try {
      const res = await fetch("/api/preview", {
        method: "POST",
        credentials: "same-origin",
        headers: { "Content-Type": "application/json", "X-Requested-With": "fetch" },
        body: JSON.stringify({ body }),
      });
      if (res.status === 404 || res.status === 405 || res.status === 501) {
        markPreviewUnavailable();
        return;
      }
      if (res.status === 413) {
        // 服务端对预览有 256 KiB 上限。静默冻结预览会让人以为编辑器坏了，
        // 所以把原因写进预览框。previewBroken 保持 false，正文缩小后下一次
        // 输入会重新请求并恢复预览。
        previewBody = null;
        preview.contentWindow?.postMessage(
          { type: "unavailable", reason: "正文超过 256 KB，预览已暂停。缩短后会自动恢复。" },
          location.origin,
        );
        return;
      }
      if (!res.ok) return;
      const data = (await res.json().catch(() => null)) as { html?: unknown; mermaid?: unknown } | null;
      if (!data || typeof data.html !== "string") {
        markPreviewUnavailable();
        return;
      }
      previewHtml = data.html;
      previewMermaid = Array.isArray(data.mermaid) ? data.mermaid.map((item) => String(item)) : [];
      sendPreview();
    } catch {
      // 预览是辅助，失败不打断写作；下一次保存后再试。
    }
  };

  const schedulePreview = () => {
    if (previewTimer !== undefined) clearTimeout(previewTimer);
    previewTimer = window.setTimeout(() => {
      previewTimer = undefined;
      void refreshPreview(false);
    }, PREVIEW_DELAY);
  };

  preview.addEventListener("load", () => {
    if (previewHtml !== null) sendPreview();
    else void refreshPreview(true);
  });

  // ---------- 保存队列 ----------

  sync = createSaveController({
    noteId,
    revision: startup.revision,
    savedTagIds: startup.savedTagIds,
    sharedTagIds: startup.sharedTagIds,
    pendingTagIds: initialPendingTagIds,
    baseTagIds: initialBaseTagIds,
    bodyDirty: bodyDraftDiffers,
    conflict: startup.conflict,
    draftKey,
    storage: localStorage,
    fetch: (url, init) => fetch(url, init),
    confirm: confirmExposure,
    getTitle: () => titleInput.value,
    getBody: () => view.state.doc.toString(),
    now: () => Date.now(),
    clock,
    hintDefault: DEFAULT_TAG_HINT,
    onRevision: (value) => {
      root.dataset.revision = String(value);
    },
    onState: (state, text, title) => {
      // After an upload failure is shown, let that reason stay visible until the
      // next user edit or upload instead of letting a late save overwrite it.
      if (holdUploadError) return;
      setState(state, text, title);
    },
    onConflict: (data) => showConflict(data),
    onHideConflict: () => hideConflict(),
    onTagsChanged: () => {
      renderTagChips();
      renderTagBanner();
    },
    onHint: (text) => {
      if (tagEditorHint) tagEditorHint.textContent = text;
    },
    onSaved: () => {
      setBadge("queued");
      pollRenderStatus();
      void refreshPreview(true);
    },
    onAfterSave: () => {
      void refreshCatalog();
    },
    onNeedsSave: () => {
      scheduleSave();
    },
    onLogin: () => {
      location.href = "/login?next=" + encodeURIComponent(location.pathname + location.search);
    },
  });

  // ---------- 事件 ----------

  titleInput.addEventListener("input", () => {
    syncTitle();
    onEdit();
  });

  saveButton?.addEventListener("click", () => {
    void runSave(false, true);
  });

  overwriteButton.addEventListener("click", async () => {
    overwriteButton.disabled = true;
    try {
      await runSave(true, true);
    } finally {
      overwriteButton.disabled = false;
    }
  });

  forkButton.addEventListener("click", async () => {
    forkButton.disabled = true;
    try {
      const res = await fetch(`/api/notes/${encodeURIComponent(noteId)}/fork`, {
        method: "POST",
        credentials: "same-origin",
        headers: { "X-Requested-With": "fetch" },
      });
      if (res.status === 401) {
        writeDraft();
        location.href = "/login?next=" + encodeURIComponent(location.pathname + location.search);
        return;
      }
      if (!res.ok) {
        setState("error", "另存失败", `服务返回 ${res.status}`);
        return;
      }
      const data = (await res.json().catch(() => null)) as
        | { id?: unknown; revision?: unknown; title?: unknown }
        | null;
      if (!data || typeof data.id !== "string") {
        setState("error", "另存失败", "服务没有返回新 id");
        return;
      }
      const newId = data.id;
      const copyTitle =
        typeof data.title === "string" && data.title !== "" ? data.title : titleInput.value + " (副本)";
      const copyBody = view.state.doc.toString();
      try {
        // fork 复制的是服务器上的版本；把本地这段文字写进副本，别让它只留在草稿里。
        const put = await fetch("/api/notes/" + encodeURIComponent(newId), {
          method: "PUT",
          credentials: "same-origin",
          headers: { "Content-Type": "application/json", "X-Requested-With": "fetch" },
          body: JSON.stringify({
            revision: typeof data.revision === "number" ? data.revision : undefined,
            title: copyTitle,
            body: copyBody,
          }),
        });
        if (!put.ok) throw new Error(String(put.status));
      } catch {
        // 副本已建好但正文没写上：把本地文字挂到新笔记的草稿键上，打开后仍是未保存状态。
        try {
          localStorage.setItem(
            `note-draft-${newId}`,
            JSON.stringify({ title: copyTitle, body: copyBody, baseRevision: 1, savedAt: Date.now() }),
          );
        } catch {
          // 写不进草稿也不阻断跳转。
        }
      }
      clearDraft();
      forkedAway = true;
      location.href = "/edit/" + encodeURIComponent(newId);
    } catch {
      setState("error", "另存失败", "连不上服务");
    } finally {
      forkButton.disabled = false;
    }
  });

  for (const button of Array.from(document.querySelectorAll<HTMLButtonElement>(".viewtoggle button"))) {
    button.addEventListener("click", () => {
      const mode = button.dataset.view === "read" ? "read" : "write";
      panes.dataset.view = mode;
      for (const other of Array.from(document.querySelectorAll<HTMLButtonElement>(".viewtoggle button"))) {
        other.setAttribute("aria-pressed", String(other === button));
      }
      if (mode === "read") void refreshPreview(true);
      else view.focus();
    });
  }

  document.addEventListener("keydown", (event) => {
    if (event.defaultPrevented) return;
    if (!(event.metaKey || event.ctrlKey)) return;
    if (event.key === "s" || event.key === "S" || event.key === "Enter") {
      event.preventDefault();
      void runSave(false, true);
    }
  });

  // ---------- 标签事件 ----------

  tagChipsEl?.addEventListener("click", (event) => {
    const button = (event.target as HTMLElement | null)?.closest<HTMLElement>("[data-remove-tag]");
    if (!button) return;
    const id = button.dataset.removeTag ?? "";
    if (id === "" || !sync.pendingTagIds.includes(id)) return;
    // 单个 × 只解除这篇笔记与这个标签的关联，不删除标签，也不影响其他笔记。
    sync.setPendingTagIds(sync.pendingTagIds.filter((item) => item !== id));
    renderTagChips();
    onTagEdit();
  });

  tagAddForm?.addEventListener("submit", (event) => {
    event.preventDefault();
    void submitTagQuery(tagSearch?.value ?? "");
  });

  tagSearch?.addEventListener("input", () => {
    void loadTagSuggestions(tagSearch.value);
  });

  tagSearch?.addEventListener("focus", () => {
    if (tagSearch.value.trim() !== "") void loadTagSuggestions(tagSearch.value);
  });

  tagSearch?.addEventListener("keydown", (event) => {
    if (event.key === "Escape") {
      hideTagSuggestions();
    }
  });

  tagSuggestions?.addEventListener("mousedown", (event) => {
    event.preventDefault();
  });

  tagSuggestions?.addEventListener("click", (event) => {
    const button = (event.target as HTMLElement | null)?.closest<HTMLElement>("button");
    if (!button) return;
    const suggestId = button.dataset.tagSuggest;
    if (suggestId) {
      addPendingTag(suggestId, tagNames.get(suggestId) ?? "");
      return;
    }
    const createName = button.dataset.tagCreate;
    if (createName) void handleSuggestionCreate(createName);
  });

  document.addEventListener("pointerdown", (event) => {
    const target = event.target as Node | null;
    if (!target) return;
    if (tagSearch?.contains(target) || tagSuggestions?.contains(target)) return;
    hideTagSuggestions();
  });

  const refreshOnReturn = () => {
    if (forkedAway) return;
    void refreshFromServer();
    void refreshCatalog();
  };

  window.addEventListener("focus", refreshOnReturn);
  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState === "visible") refreshOnReturn();
  });

  window.addEventListener("pagehide", () => {
    if (forkedAway) return;
    void sync.flushOnHide();
  });

  // ---------- 初始状态 ----------

  syncTitle();
  updateWordCount();
  renderTagChips();
  renderTagBanner();
  if (startup.conflict) {
    showConflict({ currentRevision: startup.serverRevision, title: serverTitle });
    setState("dirty", "未保存", "这一版在别处改过");
  } else if (sync.isBodyDirty()) {
    setState("dirty", "未保存");
  } else if (sync.tagsDiffer()) {
    setState("dirty", "标签未保存");
  } else {
    stateEl.dataset.state = "saved";
    stateEl.textContent = "";
    stateEl.classList.add("idle");
  }
  void refreshCatalog();
  void refreshFromServer();
  // 新建的笔记标题是服务端给的「未命名」：把焦点放进标题并全选，
  // 直接打字就是给它起名，不用先删掉占位文字。
  if (titleInput.value === "未命名" && view.state.doc.length === 0) {
    titleInput.focus();
    titleInput.select();
  } else if (window.matchMedia("(min-width: 768px)").matches) {
    view.focus();
  }
}
