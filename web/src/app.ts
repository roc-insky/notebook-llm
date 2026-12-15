// 列表页和回收站页的交互。页面是服务端渲染的，这里只补新建、删除、恢复和分享面板。
// 失败一律写在一行提示里：发生了什么，下一步做什么。

const loginHref = () => "/login?next=" + encodeURIComponent(location.pathname + location.search);

const errorBox = document.getElementById("list-error");

const showError = (message: string) => {
  if (!errorBox) return;
  errorBox.textContent = message;
  errorBox.hidden = false;
};

const hideError = () => {
  if (!errorBox) return;
  errorBox.hidden = true;
  errorBox.textContent = "";
};

const send = (method: string, url: string, body?: unknown): Promise<Response> =>
  fetch(url, {
    method,
    credentials: "same-origin",
    headers: {
      "X-Requested-With": "fetch",
      ...(body === undefined ? {} : { "Content-Type": "application/json" }),
    },
    body: body === undefined ? undefined : JSON.stringify(body),
  });

// 新建笔记直接落到编辑器，标题在那边改：一个按钮就该一步完成新建，
// 不是把焦点扔到页面底部的另一个输入框。
const newNoteButton = document.getElementById("new-note-jump") as HTMLButtonElement | null;

if (newNoteButton) {
  newNoteButton.addEventListener("click", async () => {
    newNoteButton.disabled = true;
    hideError();
    try {
      const res = await send("POST", "/api/notes", {});
      if (res.status === 401) {
        location.href = loginHref();
        return;
      }
      if (!res.ok) {
        showError(`新建失败：服务返回 ${res.status}。检查服务是否在运行，然后重试。`);
        return;
      }
      const note = (await res.json().catch(() => null)) as { id?: unknown } | null;
      if (!note || typeof note.id !== "string" || note.id === "") {
        showError("新建失败：服务没有返回笔记 id。刷新页面后重试。");
        return;
      }
      location.href = "/edit/" + encodeURIComponent(note.id);
    } catch {
      showError("新建失败：连不上服务。检查服务是否在运行，然后重试。");
    } finally {
      newNoteButton.disabled = false;
    }
  });
}

for (const button of Array.from(document.querySelectorAll<HTMLButtonElement>("[data-delete-note]"))) {
  button.addEventListener("click", async () => {
    const id = button.dataset.deleteNote ?? "";
    if (id === "") return;
    if (!window.confirm("移到回收站？可以随时恢复。")) return;
    button.disabled = true;
    hideError();
    try {
      const res = await send("DELETE", `/api/notes/${encodeURIComponent(id)}`);
      if (res.status === 401) {
        location.href = loginHref();
        return;
      }
      if (!res.ok && res.status !== 404) {
        showError(`移到回收站失败：服务返回 ${res.status}。刷新页面看笔记是否还在，然后重试。`);
        return;
      }
      location.reload();
    } catch {
      showError("移到回收站失败：连不上服务。检查服务是否在运行，然后重试。");
    } finally {
      button.disabled = false;
    }
  });
}

for (const button of Array.from(document.querySelectorAll<HTMLButtonElement>("[data-restore-note]"))) {
  button.addEventListener("click", async () => {
    const id = button.dataset.restoreNote ?? "";
    if (id === "") return;
    button.disabled = true;
    hideError();
    try {
      const res = await send("POST", `/api/notes/${encodeURIComponent(id)}/restore`);
      if (res.status === 401) {
        location.href = loginHref();
        return;
      }
      if (!res.ok && res.status !== 404) {
        showError(`恢复失败：服务返回 ${res.status}。刷新页面后重试。`);
        return;
      }
      location.reload();
    } catch {
      showError("恢复失败：连不上服务。检查服务是否在运行，然后重试。");
    } finally {
      button.disabled = false;
    }
  });
}

// 分享面板：每行的「分享」按钮打开一个小面板，里面是单篇笔记的 30 分钟只读
// 链接。链接缓存在面板元素上，关掉再开还是同一条，直到快过期才重铸。
const SHARE_MIN_REMAINING_MS = 5000; // 距到期不足 5 秒就重铸
const SHARE_FEEDBACK_MS = 1600; // 「已复制」显示时长

type ShareLink = { url: string; expiresAt: number }; // expiresAt 是毫秒时间戳

// 同一时刻只开一个面板：再点别的行时，先前那个先关掉。
let openShare: { pop: HTMLElement; toggle: HTMLButtonElement } | null = null;

async function mintShareLink(id: string): Promise<ShareLink> {
  let res: Response;
  try {
    res = await send("POST", `/api/notes/${encodeURIComponent(id)}/share`);
  } catch {
    throw { status: 0 };
  }
  if (res.status === 401) {
    location.href = loginHref();
    throw { status: 401 };
  }
  if (res.status === 404) throw { status: 404 };
  if (!res.ok) throw { status: res.status };
  const body = (await res.json().catch(() => null)) as { url?: unknown; expiresAt?: unknown } | null;
  const url = body && typeof body.url === "string" ? body.url : "";
  const expiresAt = body && typeof body.expiresAt === "string" ? Date.parse(body.expiresAt) : NaN;
  if (url === "" || Number.isNaN(expiresAt)) throw { status: -1 };
  return { url, expiresAt };
}

function cachedShareLink(pop: HTMLElement): ShareLink | null {
  const url = pop.dataset.shareUrl ?? "";
  const expiresAt = Number(pop.dataset.shareExpires ?? "");
  if (url === "" || !Number.isFinite(expiresAt)) return null;
  if (expiresAt - Date.now() <= SHARE_MIN_REMAINING_MS) return null;
  return { url, expiresAt };
}

function sharePopFor(li: HTMLElement, id: string): HTMLElement {
  const existing = li.querySelector<HTMLElement>(`#share-pop-${id}`);
  if (existing) return existing;

  const pop = document.createElement("div");
  pop.className = "share-pop";
  pop.id = "share-pop-" + id;
  pop.setAttribute("role", "group");
  pop.setAttribute("aria-label", "分享链接");
  pop.innerHTML =
    '<a class="share-url" target="_blank" rel="noopener"><span class="share-url-text"></span></a>' +
    '<div class="share-foot"><span class="share-exp"></span>' +
    '<button class="btn share-copy" type="button">复制</button></div>' +
    '<p class="share-note" role="status" aria-live="polite"></p>';
  pop.hidden = true;
  li.append(pop);

  const copy = pop.querySelector<HTMLButtonElement>(".share-copy");
  const note = pop.querySelector<HTMLElement>(".share-note");
  if (!copy || !note) return pop;

  copy.addEventListener("click", async () => {
    const fresh = cachedShareLink(pop);
    if (!fresh) {
      delete pop.dataset.shareUrl;
      delete pop.dataset.shareExpires;
      // 死链别留在 DOM 里：文本和可点的 href 都要撤掉。
      pop.querySelector(".share-url")?.removeAttribute("href");
      const text = pop.querySelector<HTMLElement>(".share-url-text");
      if (text) text.textContent = "";
      const exp = pop.querySelector<HTMLElement>(".share-exp");
      if (exp) exp.textContent = "";
      note.textContent = "链接已过期，重新打开这条分享可生成新链接。";
      copy.disabled = true;
      placeSharePop(pop);
      return;
    }
    const how = await copyShareUrl(pop, fresh.url);
    if (how === "manual") {
      note.textContent = "已选中，按 Ctrl/Cmd+C 复制";
      placeSharePop(pop);
      return;
    }
    note.textContent = "链接已复制";
    copy.textContent = "已复制";
    placeSharePop(pop);
    window.setTimeout(() => {
      copy.textContent = "复制";
    }, SHARE_FEEDBACK_MS);
  });

  return pop;
}

async function ensureShareLink(pop: HTMLElement, id: string): Promise<ShareLink> {
  const cached = cachedShareLink(pop);
  if (cached) return cached;
  const link = await mintShareLink(id);
  pop.dataset.shareUrl = link.url;
  pop.dataset.shareExpires = String(link.expiresAt);
  return link;
}

function formatShareUntil(ms: number): string {
  const time = new Date(ms).toLocaleTimeString("zh-CN", {
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
  });
  return "有效至 " + time;
}

// 面板宽度固定，高度随链接换行而变：先摆回默认的向下位置再量，
// 否则量到的是上一次的翻转状态。
function placeSharePop(pop: HTMLElement): void {
  delete pop.dataset.flip;
  const rect = pop.getBoundingClientRect();
  if (rect.bottom > window.innerHeight - 8) pop.dataset.flip = "up";
}

async function copyShareUrl(pop: HTMLElement, url: string): Promise<"clipboard" | "exec" | "manual"> {
  try {
    if (navigator.clipboard) {
      await navigator.clipboard.writeText(url);
      return "clipboard";
    }
  } catch {
    // 非安全上下文或权限被拒：落到下面的 execCommand。
  }

  // 临时 textarea 会抢走焦点，复制成功后要还回去，否则键盘用户丢了位置。
  const previous = document.activeElement as HTMLElement | null;
  const area = document.createElement("textarea");
  area.value = url;
  area.setAttribute("readonly", "");
  area.style.position = "fixed";
  area.style.top = "0";
  area.style.left = "0";
  area.style.opacity = "0";
  document.body.append(area);
  area.select();
  let copied = false;
  try {
    copied = document.execCommand("copy");
  } catch {
    copied = false;
  }
  area.remove();
  if (copied) {
    if (previous && previous.isConnected) previous.focus({ preventScroll: true });
    return "exec";
  }

  // 两条自动路径都不行时，把链接本身选中，让用户自己按快捷键。
  const text = pop.querySelector<HTMLElement>(".share-url-text");
  if (text) {
    const range = document.createRange();
    range.selectNodeContents(text);
    const selection = window.getSelection();
    selection?.removeAllRanges();
    selection?.addRange(range);
  }
  return "manual";
}

function closeSharePop(restoreFocus = true): void {
  if (!openShare) return;
  const { pop, toggle } = openShare;
  openShare = null;
  pop.hidden = true;
  toggle.setAttribute("aria-expanded", "false");
  // 别让「还焦点」把已经滚走的列表拽回去：关面板常常发生在别处点击时。
  // 换到另一行时也不还：焦点马上要进新面板，还回旧行等于把用户拽回去。
  if (restoreFocus) toggle.focus({ preventScroll: true });
}

async function toggleSharePop(toggle: HTMLButtonElement, id: string): Promise<void> {
  const li = toggle.closest<HTMLElement>(".note-row");
  if (!li || id === "") return;

  const pop = sharePopFor(li, id);

  // 已经开着的面板先能关：缺节点时也不能把它卡在打开状态。
  if (openShare?.pop === pop) {
    closeSharePop();
    return;
  }

  // 再确认面板里的节点都在，才动可见状态：缺节点时不能留下一个开着却没法用的面板。
  const anchor = pop.querySelector<HTMLAnchorElement>(".share-url");
  const urlText = pop.querySelector<HTMLElement>(".share-url-text");
  const exp = pop.querySelector<HTMLElement>(".share-exp");
  const note = pop.querySelector<HTMLElement>(".share-note");
  const copy = pop.querySelector<HTMLButtonElement>(".share-copy");
  if (!anchor || !urlText || !exp || !note || !copy) return;

  closeSharePop(false);
  pop.hidden = false;
  toggle.setAttribute("aria-expanded", "true");
  openShare = { pop, toggle };
  placeSharePop(pop);

  if (!cachedShareLink(pop)) {
    // 过期缓存先丢掉：「生成中…」期间点「复制」不能把旧链接发出去。
    delete pop.dataset.shareUrl;
    delete pop.dataset.shareExpires;
    anchor.removeAttribute("href");
    exp.textContent = "生成中…";
    urlText.textContent = "";
    note.textContent = "";
    copy.disabled = true;
    toggle.disabled = true;
  }

  try {
    const link = await ensureShareLink(pop, id);
    anchor.href = link.url;
    urlText.textContent = link.url;
    exp.textContent = formatShareUntil(link.expiresAt);
    note.textContent = "";
    copy.disabled = false;
    // 链接可能换行把面板撑高，填完再量一次高度。
    placeSharePop(pop);
    copy.focus();
  } catch (err) {
    exp.textContent = "";
    const status = (err as { status?: number } | null)?.status ?? -1;
    if (status === 404) {
      note.textContent = "这篇笔记不在了（可能已被删除）。刷新列表。";
    } else if (status === 0) {
      note.textContent = "生成链接失败：连不上服务。检查网络后重试。";
    } else if (status === -1) {
      note.textContent = "生成链接失败：服务返回的内容无法识别。刷新页面后重试。";
    } else if (status !== 401) {
      note.textContent = `生成链接失败：服务返回 ${status}。稍后重试。`;
    }
    // 提示语可能让面板变高，重新量一次，别让它被视口裁掉。
    placeSharePop(pop);
    // 刚禁用过的按钮失焦后会掉到 body 上：先恢复可用，再把焦点还回去。
    toggle.disabled = false;
    toggle.focus({ preventScroll: true });
  } finally {
    toggle.disabled = false;
  }
}

document.addEventListener("click", async (ev) => {
  const toggle = (ev.target as Element | null)?.closest<HTMLButtonElement>("[data-share-note]");
  if (!toggle) return;
  await toggleSharePop(toggle, toggle.dataset.shareNote ?? "");
});
document.addEventListener("keydown", (ev) => {
  if (ev.key === "Escape") closeSharePop();
});
document.addEventListener("pointerdown", (ev) => {
  if (!openShare) return;
  const t = ev.target as Node | null;
  if (t && (openShare.pop.contains(t) || openShare.toggle.contains(t))) return;
  closeSharePop();
});
