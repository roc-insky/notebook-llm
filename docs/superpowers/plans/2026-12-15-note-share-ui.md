# 列表页「分享」入口 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 在「全部笔记」每行末尾加一个「分享」按钮，点开在行下方弹出一块小面板，显示 `/s/sh_…/` 链接与到期时间，一键复制。

**Architecture:** 纯前端改动。`list.html` 出行内按钮，`app.ts` 负责铸链接、开合面板与复制，`app.css` 负责外观。链接仍由既有的 `POST /api/notes/{id}/share` 现铸，Go 处理逻辑不变；`web/dist` 是提交进仓库的构建产物，必须重建。

**Tech Stack:** Go `html/template`、TypeScript + esbuild（无框架、无运行时依赖）、浏览器 Clipboard API。

**Spec:** `docs/superpowers/specs/2026-12-15-note-share-ui-design.md`

## Global Constraints

- 链接 30 分钟有效、只读、匿名可看；前端不缓存超过其有效期（`SHARE_MIN_REMAINING_MS = 5000` 为界）。
- 不引入任何前端依赖，不改 `package.json`。
- 页面 CSP 是 `script-src 'self'`：不得写内联 `<script>`、不得 `eval`；样式只走 `web/src/app.css` 的类。
- 全站视觉是"安静、细线分隔、无卡片无阴影"：面板只用 1px `var(--rule)` 描边 + `var(--paper)` 底，不加 `box-shadow`。
- 中文文案遵循现有风格：说清发生了什么、下一步做什么。
- `web/dist` 是已提交的构建产物；改了 `web/src/*.ts` 或 `web/src/app.css` 就必须 `cd web && node build.mjs` 并一并提交。

## Review Focus

- **非安全上下文**：用 `http://<IP>:8087` 打开时 `navigator.clipboard` 不存在，复制必须回退到 `execCommand`，再不行就选中文本。期望：三种环境下点「复制」都有用。
- **贴底的行**：列表最后一两行的面板向下展开会超出视口。期望：自动翻到行上方。
- **连点/快速切换**：铸造期间再点同一个按钮或在两行之间快速点击。期望：只有一个面板、一次请求，不出现两个链接的笑话。
- **会话过期**：页面开着但 sid 已失效时点「分享」。期望：跳 `/login?next=…`，而不是显示"服务返回 401"。
- **缓存一致性**：复制后关掉再打开同一行。期望：还是刚复制出去的那条链接，不是新铸的另一条。

---

### Task 1: 行内「分享」按钮与面板样式

**Files:**
- Modify: `web/templates/list.html:23`（行内动作组）
- Modify: `web/src/app.css:215-262`（`.note-row`、`.row-action` 一带）
- Test: `internal/httpapi/ui_test.go:204`（`TestListAndEditorPages`）、`:399`（`TestTrashPageListsDeletedNotes`）
- Rebuild: `web/dist/app.css`

**Interfaces:**
- Produces: 列表行里的 `<button class="btn-quiet share-toggle" type="button" data-share-note="<ULID>" aria-expanded="false" aria-controls="share-pop-<ULID>">分享</button>`；Task 2 的脚本按 `[data-share-note]` 选中它，并把面板插进同一个 `<li class="note-row">`。
- Produces: CSS 类 `.share-toggle`、`.share-pop`（含 `[data-flip="up"]`）、`.share-url`、`.share-url-text`、`.share-foot`、`.share-exp`、`.share-copy`、`.share-note`；`.note-row` 变为 `position: relative`。

- [ ] **Step 1: 写失败的测试**

在 `internal/httpapi/ui_test.go` 的 `TestListAndEditorPages` 里，`href="/n/` 那段断言之后加：

```go
	if !strings.Contains(body, `data-share-note="`+created.ID+`"`) {
		t.Fatalf("list page missing the share button")
	}
```

在同文件 `TestTrashPageListsDeletedNotes` 末尾加：

```go
	if strings.Contains(body, "data-share-note=") {
		t.Fatalf("trash page must not offer sharing")
	}
```

- [ ] **Step 2: 跑测试确认失败**

Run: `go test ./internal/httpapi -run 'TestListAndEditorPages|TestTrashPageListsDeletedNotes' -v`
Expected: `TestListAndEditorPages` FAIL with `list page missing the share button`。

- [ ] **Step 3: 模板加按钮**

`web/templates/list.html` 里，「看」链接与「移到回收站」按钮之间插入：

```html
            <button class="btn-quiet share-toggle" type="button" data-share-note="{{.ID}}" aria-expanded="false" aria-controls="share-pop-{{.ID}}" aria-label="分享链接：{{.Title}}">分享</button>
```

- [ ] **Step 4: 加样式**

`web/src/app.css`：`.note-row` 规则里补一行 `position: relative;`，并在 `.row-action` 那段之后追加：

```css
.share-toggle { font-size: 12px; padding: 4px 6px; }

.share-pop {
  position: absolute;
  top: 100%;
  right: 12px;
  z-index: 10;
  margin-top: 6px;
  width: min(380px, calc(100vw - 36px));
  padding: 10px 12px;
  border: 1px solid var(--rule);
  border-radius: 3px;
  background: var(--paper);
  font-size: 13px;
}

.share-pop[data-flip="up"] { top: auto; bottom: 100%; margin-top: 0; margin-bottom: 6px; }

.share-url {
  display: block;
  font-family: var(--mono);
  font-size: 12px;
  line-height: 1.5;
  color: var(--ink);
  overflow-wrap: anywhere;
}

.share-foot { display: flex; align-items: center; gap: 12px; margin-top: 8px; }
.share-exp { flex: 1 1 auto; font-size: 12px; color: var(--ink-2); }
.share-copy { font-size: 12px; padding: 4px 10px; }
.share-note { margin: 6px 0 0; font-size: 12px; color: var(--ink-2); }
.share-note:empty { display: none; }
```

再在 `@media (max-width: 480px)` 块里补：

```css
  .share-pop { left: 0; right: 0; width: auto; }
```

- [ ] **Step 5: 跑测试确认通过，并重建 CSS 产物**

Run: `go test ./internal/httpapi -run 'TestListAndEditorPages|TestTrashPageListsDeletedNotes' -v` → 两个都 PASS。
Run: `cd web && node build.mjs` → 无输出即成功；`git status --short web/dist` 应显示 `app.css` 已改。

- [ ] **Step 6: 提交**

```bash
git add web/templates/list.html web/src/app.css web/dist/app.css internal/httpapi/ui_test.go
git commit -m "feat(share): add the share button to each list row"
```

---

### Task 2: 面板交互：铸造、开合与复制

**Files:**
- Modify: `web/src/app.ts`（文件末尾追加；沿用文件顶部的 `send`、`loginHref`、`showError`、`hideError`）
- Modify: `README.md:55` 附近的「### 临时分享链接」小节
- Rebuild: `web/dist/app.js`

**Interfaces:**
- Consumes: Task 1 的 `[data-share-note]` 按钮与 `.share-*` 样式；`POST /api/notes/{id}/share` 返回 `{id, noteId, token, path, url, createdAt, expiresAt}`。
- Produces: 无（页面内自足）。

- [ ] **Step 1: 在 `web/src/app.ts` 末尾实现**

常量与类型：

```ts
const SHARE_MIN_REMAINING_MS = 5000;   // 距到期不足 5 秒就重铸
const SHARE_FEEDBACK_MS = 1600;        // 「已复制」显示时长

type ShareLink = { url: string; expiresAt: number };  // expiresAt 是毫秒时间戳
```

需要的函数与签名（实现者写函数体，行为见各步）：

- `async function mintShareLink(id: string): Promise<ShareLink>` —— `send("POST", "/api/notes/"+encodeURIComponent(id)+"/share")`；401 时 `location.href = loginHref()` 并抛 `{ status: 401 }`；404 抛 `{ status: 404 }`；其它非 2xx 抛 `{ status: res.status }`；网络异常抛 `{ status: 0 }`。成功时把 `expiresAt` 解析成毫秒。
- `function sharePopFor(li: HTMLElement, id: string): HTMLElement` —— 若 `li` 内已有 `#share-pop-<id>` 就返回它；否则创建并 append：

```ts
pop.className = "share-pop";
pop.id = "share-pop-" + id;
pop.setAttribute("role", "group");
pop.setAttribute("aria-label", "分享链接");
pop.innerHTML =
  '<a class="share-url" target="_blank" rel="noopener"><span class="share-url-text"></span></a>' +
  '<div class="share-foot"><span class="share-exp"></span>' +
  '<button class="btn share-copy" type="button">复制</button></div>' +
  '<p class="share-note" role="status" aria-live="polite"></p>';
```

- `async function ensureShareLink(pop: HTMLElement, id: string): Promise<ShareLink>` —— 读 `pop.dataset.shareUrl` / `pop.dataset.shareExpires`；未过期（`expires - Date.now() > SHARE_MIN_REMAINING_MS`）则直接返回；否则 `mintShareLink` 后写回 dataset，并统一由调用方渲染。
- `function formatShareUntil(ms: number): string` —— 本地时间 `有效至 HH:MM`，用 `toLocaleTimeString("zh-CN", { hour: "2-digit", minute: "2-digit", hour12: false })`。
- `async function copyShareUrl(pop: HTMLElement, url: string): Promise<"clipboard" | "exec" | "manual">` —— 依次尝试 `navigator.clipboard.writeText`、隐藏 `<textarea>` + `document.execCommand("copy")`；都失败时把 `.share-url-text` 的内容用 `Range` 选中并返回 `"manual"`。
- `async function toggleSharePop(toggle: HTMLButtonElement, id: string): Promise<void>` —— 见 Step 2。
- `function closeSharePop(): void` —— 隐藏并移除当前面板（留下缓存元素）、`aria-expanded="false"`、焦点还给按钮。

模块级只允许有一个打开态：

```ts
let openShare: { pop: HTMLElement; toggle: HTMLButtonElement } | null = null;
```

- [ ] **Step 2: 开合行为**

`toggleSharePop`：

1. 若 `openShare?.pop === 该行面板` → `closeSharePop()` 并 return（再点一次关）。
2. 否则先 `closeSharePop()`，再取 `sharePopFor`，把面板插好（若尚未在 DOM 中），`toggle.setAttribute("aria-expanded", "true")`，`openShare = { pop, toggle }`。
3. 先 `delete pop.dataset.flip`，让面板回到默认的向下位置，再量一次：`const r = pop.getBoundingClientRect(); if (r.bottom > window.innerHeight - 8) pop.dataset.flip = "up";` —— 顺序反了会用上一次的翻转状态量这次的位置。
4. 若本次需要铸造（`ensureShareLink` 未命中缓存）：`.share-exp` 写 `生成中…`、`.share-url-text` 清空、`toggle.disabled = true`；失败按 status 分派：401 已在 `mintShareLink` 里跳转；404 → `.share-note` 写 `这篇笔记不在了（可能已被删除）。刷新列表。`；0 → `生成链接失败：连不上服务。检查网络后重试。`；其它 → `生成链接失败：服务返回 N。稍后重试。`。成功后清空 `.share-note`。
5. 填充：`.share-url` 的 `href`、`.share-url-text` 文本都设为 `url`；`.share-exp` 设 `formatShareUntil(expiresAt)`；`.share-note` 清空。
6. `toggle.disabled = false`（`finally`），焦点移到 `.share-copy`。

- [ ] **Step 3: 复制行为与全局关闭**

在 `.share-copy` 的 click 里调用 `copyShareUrl`：成功（`"clipboard"`/`"exec"`）→ 按钮文案 `已复制`、`.share-note` 写 `链接已复制`，`SHARE_FEEDBACK_MS` 后按钮恢复 `复制`；`"manual"` → `.share-note` 写 `已选中，按 Ctrl/Cmd+C 复制`。

事件注册（文件末尾，一次）：

```ts
document.addEventListener("click", async (ev) => {
  const toggle = (ev.target as Element | null)?.closest<HTMLButtonElement>("[data-share-note]");
  if (!toggle) return;
  await toggleSharePop(toggle, toggle.dataset.shareNote ?? "");
});
document.addEventListener("keydown", (ev) => { if (ev.key === "Escape") closeSharePop(); });
document.addEventListener("pointerdown", (ev) => {
  if (!openShare) return;
  const t = ev.target as Node | null;
  if (t && (openShare.pop.contains(t) || openShare.toggle.contains(t))) return;
  closeSharePop();
});
```

`closeSharePop` 用 `hidden` 属性关面板，不清 `dataset`（缓存要留着）。

- [ ] **Step 4: 重建产物并自检**

Run: `cd web && node build.mjs` → 无输出即成功。
Run: `grep -c "share-url-text" web/dist/app.js` → 期望大于 0（证明新代码进了产物，不是忘了重建）。
Run: `go test ./...` → 全 PASS（模板改动未破坏既有页面测试）。

- [ ] **Step 5: 浏览器手工验证**

```bash
go build -o /tmp/nbshare-ui/notebook ./cmd/notebook
/tmp/nbshare-ui/notebook user add -username admin -admin -data /tmp/nbshare-ui/data   # 记下打印的密码
/tmp/nbshare-ui/notebook serve -data /tmp/nbshare-ui/data -addr 127.0.0.1:18087
```

登录后建两篇笔记，逐条确认：

1. 每行末尾有「分享」；回收站页没有。
2. 点「分享」→ 行下方出现面板，链接以 `http://127.0.0.1:18087/s/sh_` 开头，写着 `有效至 HH:MM`。
3. 点「复制」→ 按钮变「已复制」；`pbpaste` 得到的正是那条链接，无痕窗口打开返回 200。
4. 关掉再开同一行 → 链接与刚才完全一致（缓存命中）。
5. 点另一行的「分享」→ 前一个面板关闭；Esc 关闭；点空白处关闭；`aria-expanded` 同步为 `false`。
6. 把窗口缩到很矮（或滚到最后一行）点「分享」→ 面板翻到行上方，不超出视口。
7. 点浏览器控制台无 CSP 报错、无 404。
8. 打开无痕窗口登录，进列表页后手动清掉该站 cookie 再点「分享」→ 跳到 `/login?next=…`，不是错误提示。
9. 停掉服务，改用 `-addr 0.0.0.0:18087` 起，通过 `http://<本机局域网 IP>:18087` 打开（非安全上下文，`navigator.clipboard` 不存在）→ 点「复制」仍成功，「已复制」正常出现。

验证完 `pkill -f "notebook serve -data /tmp/nbshare-ui/data"` 并 `rm -rf /tmp/nbshare-ui`。

- [ ] **Step 6: 文档与提交**

在 `README.md`「### 临时分享链接」的第一段后补一句：

```markdown
也可以在「全部笔记」列表里点每行的「分享」：面板显示链接和到期时间，点「复制」即可发给对方。
```

```bash
git add web/src/app.ts web/dist/app.js README.md
git commit -m "feat(share): open a copy-ready share popover from the note list"
```
