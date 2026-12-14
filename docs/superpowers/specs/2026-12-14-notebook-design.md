# Notebook 设计文档

- 日期：2026-12-14
- 状态：待批准
- 一句话：一个 Go 写的自托管多用户笔记系统，源是 markdown，成品是可直接双击打开的静态 HTML。

## 1. 意图与原因

现有的 `/root/.daily`（rocai_server 上，10 篇、648K）是一个**只进不出**的归档：每篇笔记一个 `<标题>-<日期>/` 目录，含 `index.html`（渲染死的快照，CSP `default-src 'none'`、无脚本无样式）、`manifest.json`（源数据：title/savedDate/items[]）和 `assets/`。它的问题是：没有账号、不能改、不能检索、写一篇就得靠外部工具生成一坨 HTML。

本项目把它升级成：**有登录、每人管自己的笔记、能持续编辑、仍然把成品落成磁盘上的 HTML 文件**。保留"归档成品"这个最值钱的性质（离线可看、可直接发人、十年后还能打开），同时把"可编辑"补上。

## 2. 目标 / 非目标 / 反目标

**目标**
1. 多用户：登录、会话、管理员建号/停用/重置密码；用户只能看到自己的笔记。
2. 笔记 CRUD：标题、markdown 正文、图片、保存即持久化。
3. 渲染：markdown（GFM：表格、任务列表、删除线、脚注）+ 代码高亮 + mermaid 流程图 + 图片。
4. 成品：每篇笔记在磁盘上有一个**自包含、零 JS、可 file:// 直接打开**的 `index.html`。
5. 单二进制部署：`go build` 出一个文件，前端资源 `embed` 进去。
6. 列表、搜索（标题+正文子串）、最近编辑排序。

**非目标（v1 明确不做）**
- 多人协作编辑、实时同步、评论。
- 版本历史 / 回滚（源 markdown 在磁盘上，外部 git 可以兜底）。
- 公开分享链接、匿名访问、API token。
- 旧 `.daily` 笔记的反向转换/导入（它们保持只读归档）。
- 移动端 App、离线 PWA、插件系统、主题市场。
- 富文本所见即所得（已选"左写右预览"）。

**反目标（技术上做到了也算失败）**
- 成品 HTML 依赖 CDN、外部字体或 JS 才能正确显示。
- 笔记正文存在数据库里、磁盘上只剩缓存。
- 管理员能悄悄读别人的笔记：不提供"浏览他人笔记"的界面；若采用邀请口令，管理员也拿不到用户密码。

## 3. 约束

- 语言 Go（用户指定），HTML 落盘（用户指定），源与成品分离（用户已确认）。
- mermaid **在保存时**由服务器无头 Chrome 渲染成内联 SVG（方案 A，用户已确认）。已验证：rocai_server 上 Playwright 的 `chrome-headless-shell` 149 可被 `ubuntu` 账号执行（整目录拷出、`chmod -R a+rX` 后用 `--dump-dom` 输出正常）。
- 部署目标：rocai_server（45.145.229.23）的 `ubuntu` 账号，无 sudo；Go 需自行下载到 `/home/ubuntu/go`；chromium 放 `/opt/notebook/chrome`（root 拷入并放开读权限）。**root 的密钥登录是可用的**：`/opt` 安装、二进制投放、chromium 拷贝都由 root 做，只有服务进程以 ubuntu 运行。§4 里 `/tmp` 下那次 chromium 只是可行性实验，不作为部署依赖。
- 两台机器当前都没有 Go；VPS 上 ubuntu 的系统 node 是 v12（不用于构建，前端产物本地构建后提交/嵌入）。
- 单机、个人/小团队规模（预期 <10 用户、<5000 篇笔记）。

## 4. 方案（已选 A）

**A. 保存时服务端把 mermaid 烙成内联 SVG（选定）**
成品纯静态、零 JS、CSP 与现有归档一致；代价是每次生成多 0.5–1.5s、服务器多一个 190MB 的 chromium 依赖、图在成品里不可交互。

**B. 前端渲染 mermaid（否决）**
保存即时、图可交互，但成品从此依赖 JS，要么内联 3MB 的 mermaid.min.js 要么不再自包含，与"归档成品"的初衷相悖。

**C. 先 A 后升级为可交互（暂缓）**
成品永远带 SVG，源保留 ```mermaid 块，查看页若 JS 可用再原地升级。复杂度略高，作为 A 之后的自然演进，v1 不做。

选 A 的理由：笔记里的流程图是**插图**不是控件；"关掉 JS 也能看"是现有归档唯一不可替代的性质。编辑页不受此约束——左边的编辑器、右边的实时预览可以随意用 JS。

## 5. 架构

```
浏览器 ──HTTP──> Go 单二进制（net/http, embed 前端）
                    ├── 认证/会话（cookie + SQLite）
                    ├── 笔记 API（读写 note.md、assets/）
                    ├── 渲染 worker（单队列，按笔记合并任务）
                    │      ├── goldmark → HTML 片段
                    │      ├── chroma → 代码高亮
                    │      └── chromedp ──> /opt/notebook/chrome ──> mermaid SVG
                    └── 静态成品直出（index.html 原样返回，不经模板）
磁盘：data/notes/<userID>/<noteID>/{note.md, meta.json, assets/, index.html}
      data/notebook.db（users / sessions / note 索引 / FTS5）
```

**为什么 SQLite 只存索引**：真相在文件系统，数据库丢了可以从目录重建（`notebook reindex`）；这样"笔记内容直接存磁盘"不是口号。用 `modernc.org/sqlite`（纯 Go，无需 cgo，交叉编译和单二进制更省事）。

## 6. 数据模型

```
users(id TEXT PK, username TEXT UNIQUE, pass_hash TEXT, role TEXT,  -- admin|user
      disabled INTEGER, created_at, last_login_at)
sessions(id TEXT PK, user_id, created_at, expires_at, ua TEXT)
notes(id TEXT PK, user_id, title, created_at, updated_at, revision INTEGER,
      status TEXT,        -- queued|rendering|ready|failed
      deleted_at INTEGER, -- 软删除；非空即进回收站
      status_msg TEXT, size_bytes INTEGER, has_mermaid INTEGER)
notes_fts(note_id, title, body)   -- FTS5（不可用则退化为 LIKE 查询）
```

`meta.json`（每篇一份，人类可读，便于脱离系统阅读）：
```json
{"id":"01J...","title":"KYA 架构","createdAt":"...","updatedAt":"...","revision":7}
```

**目录命名**：`noteID` 用 ULID，标题只存在 meta.json 与数据库里——彻底避开中文标题、`/`、emoji 造成的路径问题（现有 `.daily` 用标题当目录名，是它最容易烂的地方）。

## 7. 关键流程

**登录**：`POST /login` → argon2id 校验 → 建 session（32 字节随机，HttpOnly / SameSite=Lax / Secure 视部署而定）→ 失败按用户名+IP 双维度限速（5 次/5 分钟，内存计数）。首次启动用 `-init-admin=name` 生成一次性口令打印到 stdout。

**保存**：编辑器 800ms 防抖自动保存 + ⌘S 立即保存。
`PUT /api/notes/{id}` 带 `If-Match: revision`：写 `note.md`（临时文件 + `rename` 原子替换）→ 更新 meta/DB，`revision+1` → 入渲染队列（同一篇的排队任务合并，只跑最新版本）→ 返回新 revision。revision 不匹配返回 409，前端提示"别处改过，刷新"。

**渲染 worker**（单 goroutine 串行，简单、够用）：
1. goldmark 解析 markdown（`WithUnsafe(false)`，raw HTML 一律转义；GFM 表格/任务列表/脚注/删除线全开）。
2. 抽出 ```mermaid 块，替换成占位 `<div data-mermaid="k">`。
3. 收集全部 mermaid 源码，起**一个** chromedp 会话加载本地 mermaid.min.js，一次性渲染所有图，取回每个 SVG（超时 10s，单图失败只影响该图）。
4. chroma 代码高亮（class-based，CSS 内联在成品里）。
5. 生成 `index.html`：`<!doctype html>` + 内嵌约 4KB 的 `<style>`（排版/表格/代码/图片/打印样式）+ 正文，CSP：`default-src 'none'; img-src 'self' data:; style-src 'unsafe-inline'; base-uri 'none'; object-src 'none'`——**仍然没有 script-src**。
6. 原子写回，状态 `ready`；失败则 `failed` + 原因，**保留上一版成品**并标记 stale。

**降级**（两种情形，不要混）：
- **还没有可用成品**（新建或首版失败）：生成一份降级成品，mermaid 块退化为 `<pre class="mermaid-src">` 原文 + 顶部一行"图表未生成"提示，保证笔记可读。
- **已有上一版成品**：旧成品原样保留，不覆盖；DB 记 `failed` + 原因，编辑页徽标显示失败，`/n/{id}` 继续返回旧文件（此时"陈旧"是明确的失败态，而非正常窗口）。
- 重试：编辑页的"重新生成"按钮，或 `notebook render --stale`。

**查看**：`GET /n/{id}` 直接 `http.ServeFile` 返回 `index.html`（不经模板、不加任何包装），所以线上看到的就是磁盘上那份文件；`assets/` 同源直出（改 `Content-Type`、禁目录列举）。

**陈旧窗口是接受的**：自动保存后成品要等渲染完成（0.5–1.5s），这段时间 `/n/{id}` 返回的是旧成品。理由：看成品的人只有作者本人，而作者此刻正看着编辑器里的新内容；硬要同步就得把保存拖到 1.5s。为此产品页不复用缓存（`Cache-Control: no-cache`，编辑页跳转时带 `?v=<revision>`），避免浏览器拿旧缓存。

**上传**：`POST /api/notes/{id}/assets`，multipart，单文件 ≤10MB，白名单 png/jpeg/webp/gif，按内容嗅探而非扩展名，文件名 `<sha256 前 16>-<slug>.<ext>`，同哈希去重；返回 markdown 片段 `![](assets/xxx.png)` 由前端插入。

**删除 = 软删除**：`DELETE /api/notes/{id}` 只是 `deleted_at = now()`，目录移到 `data/trash/`，列表与搜索默认过滤；`/trash` 页可恢复（移回原 user 目录）或彻底删除。30 天后自动清理（启动时扫描），也可 `notebook purge --older-than 0` 立刻清。理由：没有版本历史时，笔记目录是唯一副本，误删不可逆的代价太大。

**下载**：`GET /api/notes/{id}/bundle.zip` 返回 `index.html + assets/ + note.md + meta.json`，供"发给不能登录的人"。仍不发公开链接（反目标）。

## 8. 前端

- **无需 Node 的运行期**：源码在 `web/`，用 esbuild 打包成 `web/dist`（CodeMirror 6 + markdown-it + mermaid + 少量原生 JS），构建产物提交进仓库，Go `//go:embed web/dist` 打进二进制。
- 页面：`/login`、`/`（笔记列表 + 搜索）、`/edit/{id}`（左 CodeMirror 写、右实时预览）、`/n/{id}`（成品，可直接给外部看）、`/admin/users`。
- 预览走服务端 `POST /api/preview`，复用 goldmark + chroma 这同一条管线（不碰 chromium），延迟约 30ms，从根上避免"两套 markdown 引擎慢慢漂移"；mermaid 块在预览里由客户端 mermaid.js 渲染，版本与主题与烘焙时**完全一致**，接受像素级差异。CSS 与成品共用同一个样式源（`web/src/note.css`，构建时同时内联进成品）。
- 编辑器：自动保存、⌘S、字数、渲染状态徽标（rendering/ready/failed）、图片拖拽上传与粘贴上传。

## 9. 安全

- 路径：所有 `{id}` 走 ULID 正则；文件路径由 `filepath.Join` 生成后再校验前缀，禁止 `..`。
- XSS：goldmark 禁 raw HTML；成品无脚本；标题在列表页做 HTML 转义。
- CSRF：`SameSite=Lax` + 所有写操作要求自定义头 `X-Requested-With: fetch`（跨站表单无法携带）。
- 密码：argon2id（`golang.org/x/crypto/argon2`），参数 m=64MB,t=1,p=4。
- 会话：7 天滑动过期；登出删记录；改密踢掉该用户全部会话。
- 上传：类型嗅探 + 大小上限 + 禁止 SVG（内联脚本风险）。

## 10. 部署

```
/opt/notebook/notebook             # 二进制（root 装，a+x）
/opt/notebook/chrome/              # chrome-headless-shell 整目录（a+rX）
/home/ubuntu/notebook-data/        # data/（ubuntu 拥有）
~/.config/systemd/user/notebook.service   # 监听 127.0.0.1:8087
```
- `systemctl --user enable --now notebook` + `loginctl enable-linger ubuntu`。
- **默认只监听回环**，本机访问走 `ssh -L 8087:127.0.0.1:8087 rocai_server`；如果要公网/域名，再在自己家目录放一个 Caddy 二进制做 TLS 反代（无 sudo 也能跑），这一条留作部署时的可选项。
- 备份：`data/` 整个目录 `tar` 即可（源 + 成品 + 图），无需数据库导出；`notebook reindex` 可从目录重建 SQLite。

## 11. 失败模式

| 情况 | 处理 |
|---|---|
| chromium 挂/超时 | 该图降级为源码块 + 页面提示，状态 failed，笔记仍可读可存；可重试 |
| 渲染中用户再次保存 | 队列合并，只渲染最新 revision |
| 磁盘写满 | 写前置检查 + 明确 500 文案；旧成品保留 |
| 数据库损坏 | `reindex` 从 `meta.json` 与目录重建；users/sessions 需备份 |
| 两个人同时编辑同一篇 | revision 冲突 409，前端提示刷新（不做合并） |

## 12. 测试

- 单元：goldmark 渲染 golden 测试（含表格/脚注/任务列表/raw HTML 转义）；mermaid 块提取与占位替换；auth（argon2、会话过期、限速）；路径穿越；上传嗅探。
- 集成：`httptest` 跑完整"建号→登录→建笔记→保存→取成品"，断言磁盘上出现的文件与 HTML 结构；mermaid 渲染用假渲染器（接口注入）避免测试依赖 chromium。
- 手动 smoke：真实 chromium 渲一张 flowchart 与一张 sequence，检查 SVG 内联、file:// 打开正常。

## 13. 里程碑

- **M1 骨架**：Go 模块、embed、SQLite 迁移、登录/登出/会话、`-init-admin`。
- **M2 笔记**：列表、编辑页（CodeMirror + 预览）、保存/409、上传。
- **M3 渲染管线**：goldmark + chroma + chromedp + 成品生成 + 降级；查看页。
- **M4 管理**：用户管理页、搜索、reindex 命令。
- **M5 部署**：VPS 装 Go、拷 chromium、systemd user、SSH 隧道联调。

## 14. 留给实现者的决定

- CodeMirror 的具体扩展集（行号/vim/主题）、暗色主题的具体色板。
- 列表页的"摘要"取正文前 N 字还是首段。
- FTS5 与 LIKE 的切换策略细节（用编译期探测还是启动探测）。
- Caddy 反代是否启用（取决于有没有域名）。
- 是否需要"导出单文件 HTML"（把图片 base64 内联）——v1 不做，留口子。
