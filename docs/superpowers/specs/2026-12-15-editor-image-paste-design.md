# 编辑器里粘贴/拖入图片 — 设计

状态：已批准
日期：2026-12-15
关联：资产上传接口 `POST /api/notes/{id}/assets`（`internal/httpapi/assets.go`）、预览帧 `web/src/preview-frame.ts`

## 意图

写笔记时截图是最快的记录方式，现在还得先跑 `nb upload --insert` 再回来补位置。要的是：光标停在哪、图就插在哪——⌘V 粘截图，或者把图片文件拖进编辑器，左边留一行 markdown 图片标签，右边预览里同一位置出现图片本身，保存和成品页都不用再管。

## 目标

- 编辑器（CodeMirror 6）里 ⌘V 粘贴剪贴板截图，图片插在光标处。
- 把一张或多张图片文件拖进编辑器，插在松开鼠标的位置。
- 插入的正文与上传接口返回的 `markdown` 完全一致：`![](assets/<hash>-<slug>.<ext>)`。
- 上传后预览按现有 350ms 防抖自动刷新，右侧出图；自动保存照旧。
- 上传中、上传失败都有可读的反馈，正文永远不出现半成品或坏链接。
- 不改任何 Go 代码、不加前端依赖。

## 非目标

- 不做工具栏上传按钮、不做文件选择对话框（用户只要拖入和粘贴）。
- 不做编辑器内嵌图片缩略图；左侧就是 markdown 文本。
- 不压缩、不缩放、不转码图片；10 MiB 上限沿用服务端。
- 不用 data URI 内联（正文膨胀，预览有 256 KB 上限）。
- 不改预览帧、不改成品页；相对 `assets/…` 地址两边都已正确解析。

## 约束与现状

- 上传：`POST /api/notes/{id}/assets`，multipart 字段 `file`，只收 `image/png|jpeg|webp|gif`，单张 ≤ 10 MiB；按内容哈希命名，同名不同内容返回 409，从不覆盖。返回 `{name, markdown, url, sizeBytes, type}`。
- 写请求需要同源 `Origin`（`auth.CheckOrigin`）；浏览器发的 `fetch` 自动带。其余写请求统一带 `X-Requested-With: fetch`，这里跟随。
- 笔记 id 一定存在：新建先 `POST /api/notes` 再进 `/edit/{id}`。
- 自动保存 800ms 防抖、预览 350ms 防抖、`pagehide` 时 `keepalive` 补存。
- 编辑器 CSP `img-src 'self' data:`、`connect-src 'self'`，同源上传和资产图片都在许可内，无需改策略。
- 前端没有测试框架（`web/` 只有 esbuild）；`web/dist` 是提交产物，改 `web/src` 必须重建。
- 宽屏左右分栏；<1024px 上下叠，<768px 「写/看」二选一——「左标签右图」只在宽屏成立，本次不为此改布局。

## 考虑过的做法

- **A. 传完再插**（选定）：拦下 paste/drop，先把文件传上去，成功后再把返回的 markdown 插进原来那个位置（位置随期间输入映射）。正文只出现最终结果；慢网、失败、关页面都不留垃圾。代价是右侧出图比粘贴晚一次上传的时间（通常 <1s）。
- **B. 先占位再替换**：粘贴立刻插 `![](assets/uploading-x.png)`，传完替换。左侧立刻有反应，但 800ms 的自动保存可能在替换前把占位符存档，慢网就留下注定 404 的标签，还要处理替换时文字已被改动。为不到一秒的反馈引入一类坏数据，不取。
- 已经排除：工具栏按钮/文件选择（用户明确不做）、编辑器内嵌缩略图、data URI。

## 设计

改 `web/src/editor.ts`、新增 `web/src/image-paste.ts`（纯逻辑，便于单测）与其测试 `web/src/image-paste.test.ts`，重建 `web/dist`。实现计划见 `docs/superpowers/plans/2026-12-15-editor-image-paste.md`。

### 拦截

- `EditorView.domEventHandlers` 增加 `paste`、`dragover`、`drop` 三项。
- `paste`：`event.clipboardData` 里取 `files`；**只有当 `getData("text/plain")` 为空**、且文件里有 `image/*` 时才接管（从网页/文档复制带图文字时仍按文字粘）——凡是「想贴图」的载荷都由我们接管，哪怕里面没有一张合格（超大、零字节、HEIC 之类），这样才有地方报错而不是悄无声息。`preventDefault()` 后返回 `true`；载荷里没有 `image/*` 就返回 `false`。
- `drop`：`event.dataTransfer.files` 里有 `image/*` 就接管，落点定为 `view.posAtCoords({x, y})`（同样包括一张都不合格的情况，接管后报错）；没有 `image/*` 就交回 CodeMirror 原有行为（拖文字、拖链接、拖 URL 照旧——注意 CodeMirror 自己会 `preventDefault` 并把文件当文本读入）。`dragover` 在命中 `image/*` 时 `preventDefault()` 并把 `dropEffect` 设为 `copy`，保证浏览器不把文件当导航打开。
- 允许集合在客户端先筛一遍（MIME 四类 + ≤10 MiB），不合格的提示一句，不发请求；服务端仍是最终裁决。

### 插入位置

- 粘贴：插入点取 `state.selection.main.from`（有选区时插在选区起点，**不**整体替换选区——替换会把上传期间新打的字一起吃掉）。
- 拖入：插入点取落点坐标。
- 每个待插入项只记一个位置 `{pos}`；`updateListener` 里对 `update.changes` 用 `mapPos(pos, -1)` 映射，所以上传期间继续打字、甚至正好打在插入点处，图也落在原处，且不会覆盖新打的字。
- 插入是一次 `changes: {from: pos, insert: text}` 的单点插入，不涉及范围替换。
- 一次事件里的多张图：并行上传，全部成功后按原顺序拼成多行（`\n` 连接）**一次事务**插入；任何一张失败则整批不插，只报错。
- 插入后仅在用户光标仍停在锚点时把光标移到插入内容末尾并 `scrollIntoView`；用户已经移到别处就不抢光标。焦点只在编辑器本来就有焦点时才恢复：拖入正文不会把焦点从标题栏等别的输入框抢过来。

### 上传与反馈

- `fetch` + `FormData`：`POST /api/notes/{id}/assets`，`credentials: "same-origin"`，带 `X-Requested-With: fetch`，不手动设 `Content-Type`。
- 上传中：复用 `#save-state` 状态行，`data-state="saving"`，文案「图片上传中…」（多张时带数量）；这是 `role="status"` 区域，读屏会播报。
- 失败面（状态行 `data-state="error"`，`title` 放细节）：
  - 401 → `location.href = "/login?next=…"`，与其它写请求一致。
  - 413 → 「图片太大，上限 10 MB」。
  - 415/409 → 「这种图片传不了」/「同名文件已存在且内容不同」。
  - 网络失败 → 「图片上传失败，检查连接后重试」。
  - 成功插入后不再单独提示：`onEdit()` 会把状态切回「未保存」，随后自动保存、预览刷新照常。
- 上传不改服务器上的 note revision，插入后走原有保存/预览链路，不额外发预览请求。

### 验证

- `cd web && node build.mjs` 重建 `web/dist` 并提交；`go build ./... && go test ./...` 全绿（无 Go 改动，回归用）。
- 浏览器手测（部署后用 bsk 模拟）：合成 `ClipboardEvent` / 带 `DataTransfer` 的 `DropEvent` 各塞一个 PNG，确认正文出现 `![](assets/…)`、`/api/notes/{id}` 落盘一致、预览 iframe 里 `img.naturalWidth > 0`、右侧位置与左侧行位置对应；再粘一张非图片文件确认不接管、粘「文字+图」确认按文字走。

## 留给实现者

- 各失败分支中文措辞，按全站现有语气（说清发生了什么、下一步做什么）。
- 一次拖入多张时是否要保持「每张一行」还是允许空行分隔；本设计取最朴素的多行。
- 状态行在上传未完成时被用户输入覆盖（`onEdit` 会改写文案）是否需要恢复；本设计不做额外恢复，避免和保存状态打架。
