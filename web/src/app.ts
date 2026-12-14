// 列表页和回收站页的交互。页面是服务端渲染的，这里只补新建、删除、恢复。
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
