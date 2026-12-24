# 笔记文件上传与附件链接 — 设计

状态：待批准
日期：2026-12-24
关联：上传 `internal/httpapi/assets.go`、配置存储 `internal/store`、管理页 `internal/httpapi/admin_page.go` 与 `web/templates/admin.html`、编辑器 `web/src/editor.ts` 与 `web/templates/editor.html`、预览 `web/src/preview-frame.ts`、样式 `web/src/app.css`、构建 `web/build.mjs`

## 意图

在新建笔记和修改笔记的编辑区里，除了现在粘贴/拖入图片，再能上传 PDF、Word、Excel、压缩包、音视频等文件。上传成功后，在光标处插入一行 Markdown：链接文字是原文件名，地址指向刚上传的文件，例如 `[季度报告.pdf](assets/3f2a9c…-季度报告.pdf)`。保存后成品页里能看到这个链接并点击下载。

哪些扩展名可以传、单个文件最大多少，由管理员在管理页里改，保存即生效，不用登服务器重启。大小上限最高 100 MB。

## 目标

- 编辑区写入侧的工具栏出现「上传文件」按钮；点击后可多选文件，逐个上传、逐个在光标处插入链接。
- 拖拽或粘贴非图片文件，若扩展名在允许列表内，也按附件插入链接；图片仍按现有方式插入 `![](assets/…)`，行为不变。
- 插入格式固定为 `[原文件名](assets/<hash>-<slug><ext>)`：链接文字是用户上传时的文件名（含中文原样保留，`[`、`]`、`\` 转义），存储名沿用现有内容寻址规则。
- 上传失败（类型不在列表、超过大小上限、网络或服务端错误）时该文件不插入，状态栏说明原因；同一批里成功的照常插入。
- 管理页新增 `/admin/uploads`，可编辑允许的扩展名列表与单文件上限（1–100 MB 的整数），保存后下一次上传立即按新策略校验；顶部导航多一个管理员可见的「上传」入口。
- 编辑器里预览附件链接可点击，在新标签页打开（下载）。
- 现有图片粘贴/拖入的大小上限跟随新配置，不再写死 10 MB；4 种图片类型仍始终可用。

## 非目标

- 不做页内预览或播放：音视频、Office 文档一律作为附件下载；PDF 沿用现有的 `inline` 打开。
- 不做断点续传、分片上传、上传进度百分比；只显示「上传中 1/3…」这类状态。
- 不改上传文件的存储位置、内容寻址命名、回收站、备份、分享与合集页的资产服务规则——附件和图片共用 `assets/`，分享链接能看到的附件范围与图片一致。
- 不改启动参数/环境变量，不引入配置文件。
- 不改 Markdown 渲染器；`assets/…` 的普通链接已经能被渲染、保留和清理。

## 约束与现状

- 上传接口 `POST /api/notes/{id}/assets`（`internal/httpapi/assets.go`）目前只收 `file` 字段里的单个文件，按内容嗅探限定 PNG/JPEG/WebP/GIF，硬上限 `maxAssetBytes = 10 << 20`，按 `sha256[:16]-slug.ext` 存进笔记的 `assets/`，响应 `{name, markdown, url, sizeBytes, type}`。
- 渲染与资源提取（`internal/render/artifact_source.go`）已经识别成品里指向 `assets/…` 的普通链接，分享页（`/s/{token}/assets/…`）、合集页、回收站、备份都按同一目录处理，不需要新链路。
- 资产服务（`internal/httpapi/artifact.go`）固定只对 4 种图片和 PDF 发 `Content-Disposition: inline`，其余一律 `attachment` 且带 `X-Content-Type-Options: nosniff`。放宽上传白名单不会改变这个响应规则。
- 编辑器预览框（`web/src/preview-frame.ts`）目前只把 `img` 的相对地址补成笔记资产地址；`a` 链接原样保留，点击事件还会阻止非 http(s) 链接的默认行为，所以附件链接在预览里点了没反应。
- 管理页是无 JS 的服务端表单（`/admin/users`），管理员才能访问，非管理员一律 404；表单 POST 后重定向带回执。`notebook.db` 当前 `schemaVersion = 6`，迁移步骤是幂等 SQL 列表。
- 服务配置目前只有启动参数，没有配置文件；按已确认的决定，这项配置放数据库、由管理页改。
- 页面 CSP 是 nonce 白名单，不能内联 `style`/`onclick`；`web/dist` 是提交的构建产物，改 `web/src` 后要 `cd web && node build.mjs` 重建；前端测试是 `cd web && npm test`（`node --test`）。
- 新建笔记会先创建笔记再进编辑器，所以新建和修改两条路径都有笔记 id，可以走同一个上传接口。

## 考虑过的做法

- **A. 扩展现有 assets 管线（选定）**：策略存库、管理页可改；上传接口按「图片嗅探」或「扩展名对白名单」二选一放行；编辑器复用同一个接口，插入链接。渲染、分享、备份、清理都不用动。代价是附件与图片共用一个目录和一套上限，且要新增配置存储与管理页。
- **B. 另建 `attachments/` 目录和独立上传接口**：隔离更干净，图片仍限 10 MB；但渲染、资源提取、分享、合集页、回收站、备份清理都要各认一套，改动面大很多，收益不明显，不取。
- **C. 启动参数/配置文件**：实现最省，但增减类型要登服务器改 systemd 并重启。已由用户排除，不取。

## 设计

### 上传策略与存储

- 新增包 `internal/upload`（纯逻辑，可单测）：`Policy{Extensions []string, MaxBytes int64}`。
  - 默认扩展名：`pdf doc docx xls xlsx ppt pptx csv txt md zip rar 7z tar gz mp3 wav m4a mp4 mov webm`。
  - 默认上限与硬上限：100 MiB（`100 << 20` 字节）；可配 1–100 MiB 的整数。
  - 归一化与校验：去首尾空白、去前导 `.`、转小写、去重；只接受 1–10 位的 `a-z0-9`；上限必须是 1–100 的整数 MB；列表可为空（等于关闭附件上传，只保留图片粘贴）。非法输入报错，不落库。
- `notebook.db` 升到 `schemaVersion = 7`，新增迁移：`CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT NOT NULL)`。键 `upload` 存 `{"extensions":[...],"maxBytes":...}` 的 JSON；行缺失或内容无法解析时回退到默认策略（记一条日志）。写入是单条 upsert。`reindex` 不碰这张表，备份照常带上 `notebook.db`。
- 策略在每次上传和管理页渲染时从库里读，不做缓存，所以管理页保存后立即生效。

### 上传接口

`POST /api/notes/{id}/assets` 仍是唯一入口，请求形态不变（multipart，`file` 字段，一次一个文件）。

1. 先读当前策略，用 `maxBytes + 1 MiB` 限制整个请求体；超限返回 413 `asset_too_large`，文案带上当前上限。
2. 嗅探前 512 字节：若是 4 种图片之一，按图片放行（不受扩展名列表影响），存储扩展名取自嗅探结果，与原行为一致。
3. 否则取原文件名最后一个 `.` 后的后缀（小写）；无后缀或不在 `policy.Extensions` 内返回 415 `unsupported_file_type`，文案说明该类型未在允许列表。内容嗅探结果只用于响应里的 `type`，不决定是否放行。
4. 大小以 `LimitReader(maxBytes+1)` 为准，超出删除临时文件并返回 413；`FileHeader.Size` 不单独作为依据。
5. 存储名沿用 `sha256[:16]-slug<ext>`，同名同内容视为重复上传成功，同名不同内容 409，逻辑不变。
6. 响应新增 `filename`（上传时的原始文件名，去掉路径部分）和 `linkMarkdown`；`linkMarkdown` 为 `[转义后的原文件名](assets/<name>)`。图片的 `markdown` 仍是 `![](assets/<name>)`；非图片的 `markdown` 就是 `linkMarkdown`。`type` 为嗅探出的类型，认不出时 `application/octet-stream`。

服务端仍固定只对 4 种图片和 PDF 内联，其余下载；管理员即使把 `html`、`svg` 加进允许列表，它们也只会作为附件下载，不会在笔记页的同源里执行。

### 管理页

- 路由 `GET /admin/uploads`、`POST /admin/uploads`，复用管理页的鉴权（非管理员 404）。
- 表单两个字段：扩展名（多行文本框，逗号、空格或换行分隔，保存后归一化回显）、单文件上限（数字输入，单位 MB，范围 1–100）。
- 校验失败以 400 重渲染并显示错误；成功重定向到 `?done=saved` 显示一行回执。导航在管理员可见的「用户」旁加「上传」。
- 页面上写明：上限最高 100 MB；修改立即生效；图片粘贴始终可用；列空即关闭附件上传。

### 编辑器

- 写入区 `.md-toolbar` 左端加「上传文件」按钮（模板里写死，图标加文字，`title` 带当前允许类型）；语法按钮由 `markdown-toolbar.ts` 追加到同一容器，不再整体覆盖容器内容。旁边一个隐藏的 `<input type="file" multiple>`，`accept` 由当前策略生成。
- 编辑器页面（`handleEditorPage`）把当前策略写进 `.editor-root` 的 `data-upload-exts` 与 `data-upload-max-mb`，客户端用来生成 `accept` 和做上传前预检；服务端仍是最终裁决。
- 选择、拖入、粘贴的文件分两路：图片走现有图片链路（插入 `![]`）；其余按扩展名和大小预检，通过的逐个上传、逐个把响应里的 `linkMarkdown` 插到光标处（沿用图片插入的锚点映射，上传期间用户打的字不会被吞），不合规的跳过并在状态栏说明。同批成功的照常插入，失败的不插入。
- 上传顺序进行，每次一个请求；期间按钮禁用，状态栏显示「上传中 2/3…」，完成后恢复。新增 `web/src/attachment-upload.ts` 放分类、预检、文案等纯逻辑，配 `attachment-upload.test.ts`。
- 图片批量逻辑（`image-paste.ts`）里写死的 `MAX_IMAGE_BYTES` 改为从页面策略读取，测试同步调整。

### 预览

`preview-frame.ts` 在改写 `img` 地址的同时改写 `a[href]` 的相对 `assets/…` 地址为笔记根下的资产地址；点击事件对这类链接改为 `window.open(href, "_blank", "noopener,noreferrer")`，其余非 http(s) 链接行为不变。

## 测试

- Go：策略默认值/归一化/上限校验；设置读写与 v7 迁移；管理页 GET/POST（管理员可用、非管理员 404、超 100 MB 被拒并回显、保存后策略生效）；上传接口（列表内扩展名放行、列表外 415、上限边界 413、图片嗅探路径不变、`linkMarkdown` 文件名转义、响应字段齐全）。
- 前端：`attachment-upload.test.ts`（分类、预检、多文件插入文本）、`image-paste.test.ts` 适配可配上限、预览地址改写若抽成函数则补单测；`npm test` 通过，`node build.mjs` 重建 `web/dist`。
- 手动冒烟：管理页改列表与上限并保存；编辑器多选上传、拖拽附件、粘贴图片；保存后成品页点链接下载；预览里点击链接新标签打开；分享链接页里附件可下载；超限与非法类型有明确提示。

## 留给实现者

- 具体函数/变量命名与测试组织。
- 上传状态栏文案与按钮图标的最终样式（沿用现有 `.btn-quiet`/`.md-btn` 观感，不引入新色板）。
- 管理页表单的具体排版与回执文案。
