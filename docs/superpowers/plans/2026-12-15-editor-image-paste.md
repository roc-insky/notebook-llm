# 编辑器粘贴/拖入图片 实施计划

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 在编辑器里 ⌘V 粘截图、或把图片文件拖进编辑器，就在光标/落点处插入一行 `![](assets/<name>)`；右侧预览随即出图，正文永远只出现最终结果。

**Architecture:** 可测的纯逻辑（文件筛选、锚点映射、上传、拼接）放进新文件 `web/src/image-paste.ts`，用 Node 内置测试跑；`web/src/editor.ts` 只负责事件拦截、状态行文案和一次事务插入；`web/dist` 重建后随二进制嵌入，Go 代码一行不动。

**Tech Stack:** CodeMirror 6、TypeScript（esbuild 打包，仓库不做类型检查）、Node v24 `node --test`（原生执行 `.ts`，零依赖）、Go 1.22 服务端（不改）。

**Spec:** `docs/superpowers/specs/2026-12-15-editor-image-paste-design.md`

**与设计的差异：** 设计写「只改 `web/src/editor.ts`」。本计划把纯逻辑抽到 `web/src/image-paste.ts` 并配单元测试——行为、文案、拦截规则与设计完全一致，只是让这个没有前端测试框架的仓库第一次有能跑的测试，且不引入任何依赖。执行 Task 1 时把设计文档里「只改 `web/src/editor.ts`，重建 `web/dist`。」改成「改 `web/src/editor.ts`、新增 `web/src/image-paste.ts`（纯逻辑）与其测试，重建 `web/dist`。」

## Global Constraints

- 零新依赖：测试只用 Node 自带的 `node --test`；不装 vitest/jsdom/测试库。测试与模块里的相对 import 必须写扩展名（`"./image-paste.ts"`），且只用可擦除语法（不用 enum / namespace / 参数属性）。
- 只动前端：`web/src/image-paste.ts`（新增）、`web/src/image-paste.test.ts`（新增）、`web/src/editor.ts`、`web/package.json`；不动 Go、模板、CSS、预览帧。
- 上限 `10 * 1024 * 1024` 字节；MIME 白名单恰好四类：`image/png`、`image/jpeg`、`image/webp`、`image/gif`。
- 插入文本与接口返回的 `markdown` 逐字一致（`![](assets/<name>)`，不加 alt）；多张按原顺序、`\n` 连接、一次事务。插入一律是单点 `{from: pos, insert}`，不替换选区。
- 所有上传请求：`method: "POST"`、`credentials: "same-origin"`、头 `X-Requested-With: fetch`、不手动设 `Content-Type`。
- 状态行复用 `#save-state`（`role="status"`）；文案与全站语气一致，中文。
- `web/dist` 是提交产物：改 `web/src` 后必须 `cd web && node build.mjs` 重建，并把产物一起提交。
- 每个任务结束提交一次；提交信息沿用仓库风格（`feat: ...`）。

## Review Focus

1. **剪贴板同时有文字和图片**（从网页复制带图段落）→ 必须按文字粘，一张图都不上传。测试：Task 3 的「文字+图」用例。
2. **上传还没回来时用户继续打字、移动光标、选中别处** → 图落在原锚点，光标不被抢。测试：Task 1 的 `mapAnchor` 边界用例 + Task 3 的「边传边打字」用例。
3. **拖入非图片文件**（PDF、文件夹）→ 我们的处理器按「不是图片」交回，CodeMirror 自己接管（它自己 `preventDefault`，把文件当文本读入；真实 PDF 的控制字节通常会被它的过滤器丢掉，页面不会导航去打开那个文件）。这是既有行为，允许。测试：Task 3 的 PDF 拖入用例。
4. **一批多张里有一张超 10 MiB 或格式不支持** → 整批不插、正文无半截、状态行说明。测试：Task 1 的 `pickImages` 用例 + Task 3 的「多张含超大」用例。
5. **会话过期时粘贴（401）** → 跳登录，正文不留半截、草稿不丢。测试：Task 1 的 `uploadImage` 401 用例；跳转分支由 Task 3 之后的一次代码复看确认（本地实例的会话不会中途过期，不做端到端造这个状态）。

---

### Task 1: 纯逻辑模块 `image-paste.ts` 与单元测试

**Files:**
- Create: `web/src/image-paste.ts`
- Create: `web/src/image-paste.test.ts`
- Modify: `web/package.json:5-7`（`scripts` 里加一行 `test`）

**Interfaces:**
- Consumes: 无（模块不 import 任何东西，`mapAnchor` 的参数是结构化类型，编辑器传真的 `ChangeSet` 进来）。
- Produces:
  - `export const MAX_IMAGE_BYTES: number` = `10 * 1024 * 1024`
  - `export const IMAGE_TYPES: ReadonlySet<string>`
  - `export type Anchor = { pos: number }`（只有一个插入点；有选区时插在选区起点，不做范围替换）
  - `export type UploadResult = { ok: true; markdown: string } | { ok: false; reason: "auth" | "too_large" | "unsupported" | "conflict" | "server" | "network"; status?: number }`
  - `export type FetchLike = (url: string, init: RequestInit) => Promise<{ status: number; ok: boolean; json(): Promise<unknown> }>`
  - `export function pickImages<T extends { type: string; size: number }>(files: Iterable<T>): T[]`
  - `export function imageInsertText(markdowns: readonly string[]): string`
  - `export function mapAnchor(anchor: Anchor, changes: { mapPos(pos: number, assoc?: number): number }): Anchor`
  - `export async function uploadImage(fetchImpl: FetchLike, noteId: string, file: File): Promise<UploadResult>`

- [ ] **Step 1: 写失败的测试**

`web/src/image-paste.test.ts`：

```ts
import { test } from "node:test";
import assert from "node:assert/strict";
import { ChangeSet } from "@codemirror/state";
import {
  MAX_IMAGE_BYTES,
  imageInsertText,
  mapAnchor,
  pickImages,
  uploadImage,
  type FetchLike,
} from "./image-paste.ts";

test("pickImages 只留四类图片且不超过 10 MiB，顺序不变", () => {
  const files = [
    { type: "image/png", size: 10 },
    { type: "application/pdf", size: 10 },
    { type: "image/png", size: MAX_IMAGE_BYTES + 1 },
    { type: "image/jpeg", size: MAX_IMAGE_BYTES },
  ];
  assert.deepEqual(pickImages(files), [files[0], files[3]]);
  assert.equal(MAX_IMAGE_BYTES, 10485760);
});

test("imageInsertText 一行一张、按顺序、空列表给空串", () => {
  assert.equal(
    imageInsertText(["![](assets/a.png)", "![](assets/b.png)"]),
    "![](assets/a.png)\n![](assets/b.png)",
  );
  assert.equal(imageInsertText([]), "");
});

test("mapAnchor：前面的插入整体右移，插入点处的字不吃进来", () => {
  const len = "hello world".length;
  assert.deepEqual(mapAnchor({ pos: 5 }, ChangeSet.of({ from: 0, insert: "XY" }, len)), { pos: 7 });
  // 用户正好在插入点处继续打字：插入点停在打进去的文字之前（assoc -1），不会把字吃掉。
  assert.deepEqual(mapAnchor({ pos: 5 }, ChangeSet.of({ from: 5, insert: "abc" }, len)), { pos: 5 });
  assert.deepEqual(mapAnchor({ pos: 5 }, ChangeSet.of({ from: 0, to: 3 }, len)), { pos: 2 });
});

test("uploadImage：成功时返回接口的 markdown，请求形状与设计一致", async () => {
  const file = new File([new Uint8Array([137, 80, 78, 71])], "shot.png", { type: "image/png" });
  const calls: { url: string; init: RequestInit }[] = [];
  const fetchOk: FetchLike = async (url, init) => {
    calls.push({ url, init });
    return { status: 200, ok: true, json: async () => ({ markdown: "![](assets/x-shot.png)" }) };
  };
  assert.deepEqual(await uploadImage(fetchOk, "note-1", file), {
    ok: true,
    markdown: "![](assets/x-shot.png)",
  });
  assert.equal(calls.length, 1);
  assert.equal(calls[0].url, "/api/notes/note-1/assets");
  assert.equal(calls[0].init.method, "POST");
  assert.equal(calls[0].init.credentials, "same-origin");
  assert.equal((calls[0].init.headers as Record<string, string>)["X-Requested-With"], "fetch");
  const form = calls[0].init.body as FormData;
  assert.equal((form.get("file") as File).name, "shot.png");
});

test("uploadImage：状态码映射到失败原因，网络异常不抛出", async () => {
  const file = new File([new Uint8Array([1])], "a.png", { type: "image/png" });
  const statusFetch = (status: number): FetchLike => async () => ({
    status,
    ok: status >= 200 && status < 300,
    json: async () => ({}),
  });
  assert.deepEqual(await uploadImage(statusFetch(401), "n", file), { ok: false, reason: "auth", status: 401 });
  assert.deepEqual(await uploadImage(statusFetch(413), "n", file), { ok: false, reason: "too_large", status: 413 });
  assert.deepEqual(await uploadImage(statusFetch(415), "n", file), { ok: false, reason: "unsupported", status: 415 });
  assert.deepEqual(await uploadImage(statusFetch(409), "n", file), { ok: false, reason: "conflict", status: 409 });
  assert.deepEqual(await uploadImage(statusFetch(500), "n", file), { ok: false, reason: "server", status: 500 });
  assert.deepEqual(await uploadImage(statusFetch(200), "n", file), { ok: false, reason: "server", status: 200 });
  const boom: FetchLike = async () => {
    throw new TypeError("failed to fetch");
  };
  assert.deepEqual(await uploadImage(boom, "n", file), { ok: false, reason: "network" });
});
```

- [ ] **Step 2: 跑一遍，确认失败**

Run: `cd web && node --test src/image-paste.test.ts`
Expected: FAIL，`ERR_MODULE_NOT_FOUND`（找不到 `./image-paste.ts`）。

- [ ] **Step 3: 实现 `web/src/image-paste.ts`**

实现要点（签名与常量见上面的 Interfaces，测试已钉死行为）：
- `IMAGE_TYPES` 为 `new Set(["image/png", "image/jpeg", "image/webp", "image/gif"])`。
- `pickImages` 用 `Array.from(files).filter(...)`：`IMAGE_TYPES.has(f.type) && f.size <= MAX_IMAGE_BYTES && f.size > 0`。
- `imageInsertText`：`markdowns.join("\n")`。
- `mapAnchor`：`pos: changes.mapPos(anchor.pos, -1)`，返回新对象（不要原地改，调用方自己写回）。assoc 必须是 -1：用户在插入点处继续打字时，图要落在新字之前，不能把新字覆盖掉。
- `uploadImage`：
  - `const form = new FormData(); form.append("file", file);`
  - `fetchImpl(\`/api/notes/${encodeURIComponent(noteId)}/assets\`, { method: "POST", credentials: "same-origin", headers: { "X-Requested-With": "fetch" }, body: form })`
  - 先看状态码：`401 → auth`、`413 → too_large`、`415 → unsupported`、`409 → conflict`；其余 `!res.ok → server`（带 `status`）。
  - 成功时 `await res.json()`，`markdown` 是字符串就用，否则 `{ ok: false, reason: "server", status: res.status }`。
  - 整个 fetch + json 包在 `try/catch`，抛错一律 `{ ok: false, reason: "network" }`。

- [ ] **Step 4: 跑测试，确认通过**

Run: `cd web && node --test src/image-paste.test.ts`
Expected: `pass 5`、`fail 0`。

- [ ] **Step 5: 加 `test` 脚本**

`web/package.json` 的 `scripts` 变成：

```json
  "scripts": {
    "build": "node build.mjs",
    "test": "node --test src/image-paste.test.ts"
  },
```

- [ ] **Step 6: 提交**

```bash
git add web/src/image-paste.ts web/src/image-paste.test.ts web/package.json
git commit -m "feat: add image paste helpers"
```

### Task 2: 接进 `editor.ts` 并重建 `web/dist`

**Files:**
- Modify: `web/src/editor.ts:1-9`（import）、`:82-105`（扩展与 updateListener）、`:147-160` 之后（新增函数）
- Modify: `web/dist/editor.js`（`cd web && node build.mjs` 生成，不手改）

**Interfaces:**
- Consumes: Task 1 的 `pickImages`、`imageInsertText`、`mapAnchor`、`uploadImage`、`Anchor`、`UploadResult`。
- Produces: 无导出；运行时行为 = 设计文档「拦截」「插入位置」「上传与反馈」三节。

- [ ] **Step 1: 顶部 import**

在第 9 行 `import { tags } from "@lezer/highlight";` 之后加：

```ts
import {
  imageInsertText,
  mapAnchor,
  pickImages,
  uploadImage,
  type Anchor,
  type UploadResult,
} from "./image-paste.ts";
```

- [ ] **Step 2: 待插入锚点表 + 在 updateListener 里映射**

在 `let saving = false;`（约 107 行）之前加：

```ts
const pendingAnchors: Anchor[] = [];
```

把 updateListener（99-101 行）改成：

```ts
        EditorView.updateListener.of((update) => {
          if (!update.docChanged) return;
          for (const anchor of pendingAnchors) {
            Object.assign(anchor, mapAnchor(anchor, update.changes));
          }
          onEdit();
        }),
```

- [ ] **Step 3: 插入函数与三个事件处理（放在 `setState` 定义之后，约 160 行）**

```ts
  const uploadFailureText = (result: Extract<UploadResult, { ok: false }>): string => {
    switch (result.reason) {
      case "too_large":
        return "图片太大，上限 10 MB";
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

  const insertImages = async (files: File[], pos: number) => {
    const anchor: Anchor = { pos };
    pendingAnchors.push(anchor);
    setState("saving", files.length > 1 ? `图片上传中（${files.length} 张）` : "图片上传中…");
    const results = await Promise.all(files.map((file) => uploadImage(fetch, noteId, file)));
    const index = pendingAnchors.indexOf(anchor);
    if (index >= 0) pendingAnchors.splice(index, 1);
    const failure = results.find((result): result is Extract<UploadResult, { ok: false }> => !result.ok);
    if (failure) {
      if (failure.reason === "auth") {
        writeDraft();
        location.href = "/login?next=" + encodeURIComponent(location.pathname + location.search);
        return;
      }
      setState("error", uploadFailureText(failure));
      return;
    }
    const text = imageInsertText(
      results.filter((result): result is Extract<UploadResult, { ok: true }> => result.ok).map((result) => result.markdown),
    );
    // 用户已经把光标挪走时只放图、不抢光标；还停在锚点才跟到插入内容末尾。
    const keepCaret = view.state.selection.main.head === anchor.pos;
    const hadFocus = view.hasFocus;
    view.dispatch({
      changes: { from: anchor.pos, insert: text },
      ...(keepCaret ? { selection: { anchor: anchor.pos + text.length }, scrollIntoView: true } : {}),
    });
    if (hadFocus) view.focus();
  };

  // 剪贴板里只要还有可粘的文字，就按文字走（网页里复制的图文段落）。
  const handlePaste = (event: ClipboardEvent): boolean => {
    const data = event.clipboardData;
    if (!data) return false;
    if ((data.getData("text/plain") ?? "").length > 0) return false;
    const all = Array.from(data.files ?? []);
    const files = pickImages(all);
    // 一张允许的图都没有就交回编辑器：粘 PDF、粘普通文件不该被我们吞掉。
    if (files.length === 0) return false;
    event.preventDefault();
    if (files.length !== all.length) {
      setState("error", "有图片超过 10 MB 或格式不支持，整批没有插入");
      return true;
    }
    void insertImages(files, view.state.selection.main.from);
    return true;
  };

  const handleDragOver = (event: DragEvent): boolean => {
    // 只有允许的图片才拦下默认行为：否则浏览器会把它当导航打开；别的文件/文字照旧。
    const all = Array.from(event.dataTransfer?.files ?? []);
    if (pickImages(all).length === 0) return false;
    event.preventDefault();
    if (event.dataTransfer) event.dataTransfer.dropEffect = "copy";
    return true;
  };

  const handleDrop = (event: DragEvent): boolean => {
    const all = Array.from(event.dataTransfer?.files ?? []);
    const files = pickImages(all);
    if (files.length === 0) return false;
    event.preventDefault();
    if (files.length !== all.length) {
      setState("error", "有图片超过 10 MB 或格式不支持，整批没有插入");
      return true;
    }
    const pos = view.posAtCoords({ x: event.clientX, y: event.clientY }) ?? view.state.selection.main.head;
    void insertImages(files, pos);
    return true;
  };
```

- [ ] **Step 4: 注册事件**

在扩展列表里 `EditorView.lineWrapping,` 之后加一行：

```ts
        EditorView.domEventHandlers({
          paste: (event) => handlePaste(event),
          dragover: (event) => handleDragOver(event),
          drop: (event) => handleDrop(event),
        }),
```

必须用这层箭头函数：三个 handler 是 Step 3 里定义在 `setState` 之后的 `const`，而扩展数组在 82 行 `new EditorView` 时就要求值了，直接把 `handlePaste` 写进对象会命中暂时性死区（`ReferenceError`）。箭头函数把取值推迟到事件发生时。

- [ ] **Step 5: 重建产物并跑全部回归**

Run:
```bash
cd web && node build.mjs
node --test src/image-paste.test.ts
cd .. && go build ./... && go test ./...
```
Expected: 构建无输出即成功；`pass 5, fail 0`；Go 全绿（本任务没动 Go，跑的是回归）。

- [ ] **Step 6: 检查产物与改动面**

Run: `git status --short` 与 `git diff --stat`
Expected: 只有 `web/src/editor.ts`、`web/dist/editor.js` 变；`web/dist` 之外没有别的产物被动过。

- [ ] **Step 7: 提交**

```bash
git add web/src/editor.ts web/dist/editor.js
git commit -m "feat: paste and drop images into the editor at the cursor"
```

### Task 3: 本地真浏览器端到端验证

**Files:** 无新增；出问题改 `web/src/editor.ts` / `web/src/image-paste.ts`，重建 `web/dist`，再跑本任务。

**Interfaces:**
- Consumes: Task 2 的构建产物（`web/dist` 已嵌进二进制）；本地服务 `127.0.0.1:8099`。
- Produces: 一份「哪些用例真跑过、结果如何」的记录（写进最终回复），以及必要时的小修复提交。

- [ ] **Step 1: 起一个临时实例**

```bash
go build -o /tmp/nb ./cmd/notebook
rm -rf /tmp/nbdata
/tmp/nb user add -username demo -admin -password demo-pass-123 -data /tmp/nbdata
```
Expected: 第一行编译通过；`user add` 打印建号成功（它会自己打印一个初始密码，这里用 `-password` 指定）。

- [ ] **Step 2: 后台起服务**

Run（后台）: `/tmp/nb serve -data /tmp/nbdata -addr 127.0.0.1:8099`
Expected: 日志出现监听 8099；`curl -fsS http://127.0.0.1:8099/healthz` 返回 ok。

- [ ] **Step 3: 用 bsk 登录并新建一条笔记**

- `bsk_session start` → 打开 `http://127.0.0.1:8099/login`。
- 填 `#username` = `demo`、`#password` = `demo-pass-123`，提交表单；等到列表页。
- 在页面里 `evaluate`：

```js
const res = await fetch("/api/notes", {
  method: "POST",
  credentials: "same-origin",
  headers: { "X-Requested-With": "fetch", "Content-Type": "application/json" },
  body: "{}",
});
const note = await res.json();
location.href = "/edit/" + note.id;
note.id;
```

Expected: 跳到 `/edit/<id>`，编辑器出现（`.cm-content` 存在）。把这个 id 记下来。

- [ ] **Step 4: 合成粘贴一张 PNG（Review Focus 2 的前置）**

先打一行字并把光标停在行尾，再 `evaluate`：

```js
const base64 =
  "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==";
const bytes = Uint8Array.from(atob(base64), (c) => c.charCodeAt(0));
const dt = new DataTransfer();
dt.items.add(new File([bytes], "shot.png", { type: "image/png" }));
const ev = new ClipboardEvent("paste", { clipboardData: dt, bubbles: true, cancelable: true });
document.querySelector(".cm-content").dispatchEvent(ev);
```

Expected（等 2 秒后）：
- `.cm-content` 文本里出现 `![](assets/`，且只有一行新标签。
- `#save-state` 先短暂显示「图片上传中…」，随后被 `onEdit` 切回「未保存」，再自动变「已保存」。
- 预览 iframe 里出现 `img`，`src` 形如 `/n/<id>/assets/<hash>-shot.png`。`naturalWidth` 只对足够大的图有意义：预览是 `<img loading="lazy">`，1×1 的图在 iframe 里不会触发加载（实测 `naturalWidth` 恒为 0），要看图请把夹具换成 200×150：

```js
const frame = document.getElementById("preview").contentDocument;
Array.from(frame.querySelectorAll("img")).map((img) => [img.getAttribute("src"), img.naturalWidth]);
```

- 服务端落盘一致（在页面里查）：

```js
const id = location.pathname.split("/").pop();
(await (await fetch("/api/notes/" + id)).json()).body;
```

Expected: 返回值里含同一行 `![](assets/<hash>-shot.png)`。

- [ ] **Step 5: 合成拖入一张 PNG（落点决定位置）**

清空正文到只有一行，把光标放到行首，然后 `evaluate`：

```js
const base64 =
  "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==";
const bytes = Uint8Array.from(atob(base64), (c) => c.charCodeAt(0));
const dt = new DataTransfer();
dt.items.add(new File([bytes], "drop.png", { type: "image/png" }));
const rect = document.querySelector(".cm-content").getBoundingClientRect();
const ev = new DragEvent("drop", {
  dataTransfer: dt,
  clientX: rect.left + 8,
  clientY: rect.top + 8,
  bubbles: true,
  cancelable: true,
});
document.querySelector(".cm-content").dispatchEvent(ev);
```

Expected: 图片标签插在落点（第一行第一个字符之前），预览里出现第二张图；页面 URL 没变。

- [ ] **Step 6: 负例（Review Focus 1、3、4）**

1. **文字+图**：同一 `DataTransfer` 里既 `setData("text/plain", "hello")` 又塞一张 PNG，派发 `paste`。Expected：正文只多出 `hello`，没有新图标签、没有上传请求（`.cm-content` 里 `![](assets/` 的数量不变）。
2. **拖 PDF**：`dt.items.add(new File([new Uint8Array([1])], "a.pdf", { type: "application/pdf" }))` 派发 `drop`。我们的处理器不接管（没有提示文案），事件落到 CodeMirror 自带的 drop：它把文件当文本读入，`U+0001` 这类单个控制字符会漏过它的两连控制字符过滤，因而插进正文；真实 PDF 含连续控制字节，通常会被它丢弃、正文不变。两种情况它都自己 `preventDefault`，所以页面 URL 不变（不会被导航走）。这属于既有行为，允许。
3. **多张含超大**：一个 `DataTransfer` 里塞一张正常 PNG + 一个 `new File([new Uint8Array(10485761)], "big.png", { type: "image/png" })`，派发 `paste`。Expected：整批不插，状态行同上，正文不变——不能出现「插了一张、另一张没插」的半截。

- [ ] **Step 7: 边传边打字（Review Focus 2）**

在最上面的图标签之前打三个字，**立刻**（不等上传完成）在末尾另起一行打 `tail`，再等 2 秒。Expected：图标签仍留在原来那行；`tail` 在最后；光标停在你打字的位置，没被拽到图片后面。

- [ ] **Step 8: 收尾与修复提交**

```bash
# 停掉后台服务，删掉临时数据目录
# 如果 Step 4-7 暴露了问题：改 web/src/*，cd web && node build.mjs，重跑本任务
git status --short
```
Expected: 除了有意的小修复，没有多余改动。若有修复：`git add web/src/editor.ts web/dist/editor.js && git commit -m "fix: <一句话>"`。

### Task 4: 部署并在生产复验

**Files:** 无代码改动；`scripts/deploy.sh --skip-chrome` 交叉编译并重启服务。

**Interfaces:**
- Consumes: Task 3 验证过的 `web/dist`（嵌进二进制）。
- Produces: 生产实例上同一套用例的复验记录。

- [ ] **Step 1: 部署**

Run: `scripts/deploy.sh --skip-chrome`
Expected: 脚本打印 `deployed: service=active ... healthz=ok`，退出码 0（Chrome 没变，跳过 262 MB 的拷贝）。

- [ ] **Step 2: 公网站点复验一遍 Task 3 的 Step 4 与 Step 6**

- bsk 打开 `https://notebook.rocinsky.top`（已登录的会话），新建笔记，按 Step 4 合成粘贴一张 PNG。
- 确认 `.cm-content` 出现 `![](assets/…)`；预览 `img.naturalWidth > 0`；成品页 `/n/<id>` 刷新后图也在。
- 按 Step 6 复验「文字+图」与「拖 PDF」两条负例。

Expected: 与本地一致；无 JS 报错（`bsk_inspect console` 里没有新增 error）。

- [ ] **Step 3: 记录**

在最终回复里写清：本地与生产各跑了哪些用例、失败过一次的话是什么原因、有没有遗留（例如移动端窄屏下拖入未专门测）。

## Self-Review

- **Spec 覆盖**：拦截（Task 2 Step 3-4）、位置映射（Task 1 `mapAnchor` + Task 2 Step 2 + Task 3 Step 7）、多张一次事务（Task 2 Step 3）、反馈文案与失败面（Task 1 `uploadImage` 映射 + Task 2 `uploadFailureText`）、401 跳转（Task 2 + Task 1 用例）、验证（Task 3、Task 4）。设计里的非目标（无按钮、无缩略图、不压缩、无 data URI）在计划里没有任何一条任务会碰到。
- **Review Focus 的测试归属**：1→Task 3 Step 6.1；2→Task 1 `mapAnchor` + Task 3 Step 7；3→Task 3 Step 6.2；4→Task 1 `pickImages` + Task 3 Step 6.3；5→Task 1 401 用例 + Task 3 Step 7 之后的代码复看。
- **类型一致性**：`Anchor`、`UploadResult`、`FetchLike` 在 Task 1 定义、Task 2 引用；`uploadImage(fetch, noteId, file)` 三参数两处一致；`setState` 的四个状态值沿用现有联合类型。
- **比例**：计划里的代码块只有测试、插入/拦截函数体和两条事件注册，其余是签名与断言；没有把 `editor.ts` 整体抄进来。
