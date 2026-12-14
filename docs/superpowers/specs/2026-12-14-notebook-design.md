# Notebook 设计文档

- 日期：2026-12-14
- 状态：待批准
- 版本：v2（2026-12-14，评审后骨架修订：鉴权 / 单一提交点 / 备份；口径以本版为准）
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
- **管理员在磁盘层面是全权的——这件事明说，不假装。** 界面不提供"浏览他人笔记"；但管理员可以重置任意用户的密码（带审计日志，被重置者下次登录会看到提示），也可以直接读 `data/notes/`。在单机部署里承诺"管理员读不到"是假话，写清楚比藏起来好。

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
磁盘：data/notes/<userID>/<noteID>/{note.md, assets/, index.html}
      note.md 的 front-matter 是唯一真相（id / title / owner / revision / updatedAt）
      data/notebook.db（users / sessions / audit_log / 派生索引）
      data/backups/<YYYY-MM-DD>.tar.zst（每日快照，另有一份在异地）
      data/notebook.db（users / sessions / note 索引）
```

**为什么 SQLite 只存索引**：真相在文件系统，数据库丢了可以从目录重建（`notebook reindex`）；这样"笔记内容直接存磁盘"不是口号。用 `modernc.org/sqlite`（纯 Go，无需 cgo，交叉编译和单二进制更省事）。

**单一提交点**：一次保存只有一次真正落盘的动作——把新 `note.md` 写到临时文件、`fsync`、`rename` 覆盖。DB 与 index.html 都是之后异步更新的派生副本；任何时刻崩掉，重启都以 `note.md` 为准重建（见 §10）。这条决定了崩溃时最多丢掉"索引"，永远丢不掉正文。

## 6. 数据模型

```
users(id TEXT PK, username TEXT UNIQUE, pass_hash TEXT, role TEXT,  -- admin|user
      disabled INTEGER, created_at, last_login_at)
sessions(id TEXT PK, user_id, created_at, expires_at, ua TEXT)
audit_log(id, actor_id, action, target_id, at)  -- reset_password|disable|delete
-- 以下是派生索引：整表可删，reindex 从 note.md 的 front-matter 重建
notes(id TEXT PK, user_id, title, created_at, updated_at, revision INTEGER,
      body_text TEXT,            -- 正文纯文本，搜索用（派生）
      rendered_revision INTEGER, -- 成品对应的 revision；NULL 表示还没有成品
      render_status TEXT,        -- queued|rendering|ready|failed
      render_error TEXT, render_started_at INTEGER,
      deleted_at INTEGER,        -- 软删除；非空即进回收站
      size_bytes INTEGER, has_mermaid INTEGER)
```

**`note.md` 的 front-matter（唯一真相）**：
```yaml
---
id: 01J...
title: KYA 架构
owner: 01J...            # userID
createdAt: 2026-12-14T09:00:00Z
updatedAt: 2026-12-14T10:12:00Z
revision: 7
deletedAt: null          # 非空即在回收站
---
```

数据库索引是派生副本：正文与元数据只认 `note.md`，索引不一致时以 front-matter 为准（`notebook reindex` 重建）。`index.html` 是产物，不承载元数据。

**目录命名**：`noteID` 用 ULID，标题只存在 front-matter、数据库与成品标题里——彻底避开中文标题、`/`、emoji 造成的路径问题（现有 `.daily` 用标题当目录名，是它最容易烂的地方）。

## 7. 关键流程

**登录**：`POST /login` → argon2id 校验 → 建 session（32 字节随机，HttpOnly / SameSite=Lax / Secure 视部署而定）→ 失败按用户名限速（5 次/5 分钟，内存计数）；来自 loopback 的请求只按用户名计——ssh 隧道下所有客户端都显示为 127.0.0.1，按 IP 分会把所有人一起锁住。首个账号用 `notebook user add -admin` 创建（要对数据目录加排它锁，所以在服务首次启动之前，或停服务之后执行）。

**保存**：编辑器 800ms 防抖自动保存 + ⌘S 立即保存。
`PUT /api/notes/{id}` 带 `{"revision": N}`（兼容 `If-Match`）：在内存里拼出新 front-matter + 正文 → 写临时文件 → `fsync` → `rename` 覆盖 `note.md`。**这一步是唯一提交点**，到这一刻保存才算成功；之后异步更新 DB 索引并入渲染队列（同一篇的排队任务合并，只跑最新版本）→ 返回新 revision。
- 崩溃语义：rename 成功即保存成功。之后的索引更新丢了，重启由 `notebook reindex` 从 front-matter 补回，正文不丢、revision 不回退。
- 冲突：`revision` 不匹配返回 **412**（标准 ETag 语义，响应体带 `currentRevision`），前端按 412 处理，不当成 409。
- 逃生口（必须有，否则输掉的那份会消失）：412 时前端把 buffer 存进 `localStorage`（键 `draft:<id>`，带 baseRevision），横幅给两个动作——**用我的覆盖**（`PUT` 带 `?force=1`，服务端覆盖前先把旧内容复制到同目录 `note.conflict-<ts>.md`；这个备份不归 purge 管，需要人工清理）或**另存为副本**（`POST /api/notes/{id}/fork` 建新笔记并跳过去）。两条路都不会让用户的编辑蒸发。

**渲染 worker**（单 goroutine，队列就存在 DB 里，不是内存）：
1. 取任务：`SELECT id, revision FROM notes WHERE render_status='queued' ORDER BY updated_at LIMIT 1`，置 `rendering` + `render_started_at`。启动时把所有 `rendering` 重置成 `queued`（进程被 kill 留下的），所以重启不会卡死。
2. goldmark 解析：GFM + `extension.Footnote`；raw HTML 不放开（`WithUnsafe()` 不开，默认丢弃并留注释）。mermaid 块在 AST 层抽成占位节点；chroma 走 goldmark-highlighting 扩展（`WithClasses(true)`），高亮器跳过 `language-mermaid`。
3. 一个 chromedp 会话渲染全部 mermaid → SVG（超时 10s，单图失败只影响该图），取回的 SVG 过消毒白名单。
4. 生成 `index.html`：`<!doctype html>` + 内嵌约 4KB `<style>` + 正文，CSP `default-src 'none'; img-src 'self' data:; style-src 'unsafe-inline'; base-uri 'none'; object-src 'none'; form-action 'none'`——仍然没有 `script-src`。
5. **CAS 写回**：写盘前重读当前 revision，若 `current_revision != rev_at_start`，丢弃这次结果、状态置回 `queued` 重跑；绝不把旧内容标成 `ready`。写盘同样走 临时文件 + fsync + rename。
6. 成功：`rendered_revision = rev_at_start`；`render_status = (rendered_revision == revision) ? 'ready' : 'queued'`（后者是已经又过期了，继续排）。

**成品永远存在**：新建笔记时立刻写一份零 JS 占位 `index.html`（标题 + "正文生成中"），所以 `/n/{id}/` 第一秒就有东西可看。

**降级分两层**：
- 单张 mermaid 失败 → 该图退化成 `<pre class="mermaid-src">` 原文 + 顶部一行提示，整页照常生成（内容是新的，只是图缺）。
- 整页生成失败（磁盘错、渲染器 panic）→ 保留旧成品、`render_status='failed'` + `render_error`，`/n/{id}/` 继续返回旧文件。重试：编辑页"重新生成"，或 `notebook render --stale`（定义：`rendered_revision < revision OR render_status='failed'`）。

**查看**：`GET /n/{id}/` 直接 `http.ServeFile` 返回 `index.html`（不经模板、不加任何包装），所以线上看到的就是磁盘上那份文件。不带斜杠的 `/n/{id}` **301** 到带斜杠的形态——成品里的 `assets/x.png` 是相对路径，否则会解析成 `/n/assets/x.png` 而 404。

**鉴权**：`/n/{id}/` 与 `/n/{id}/assets/*` 都要求登录且 `note.owner == session.userID`，不匹配一律 **404**（不是 403，避免探测 id 是否存在）。没有匿名出口——产品反目标就是不发公开链接；要给不能登录的人看，目前只能由作者自己另存 HTML。

**陈旧窗口是接受的**：自动保存后成品要等渲染完成（0.5–1.5s），这段时间 `/n/{id}/` 返回的是 `rendered_revision < revision` 的旧成品，编辑页徽标显示"待更新"。理由：看成品的人只有作者本人，而作者此刻正看着编辑器里的新内容；硬要同步就得把保存拖到 1.5s。为此产品页不复用缓存（`Cache-Control: no-cache`，跳转带 `?v=<rendered_revision>`）。

**上传**：`POST /api/notes/{id}/assets`，multipart，单文件 ≤10MB，白名单 png/jpeg/webp/gif，按内容嗅探而非扩展名，文件名 `<sha256 前 16>-<slug>.<ext>`，同哈希去重；返回 markdown 片段 `![](assets/xxx.png)` 由前端插入。

**删除 = 软删除**：front-matter 写 `deletedAt`（同样 临时文件 + fsync + rename），目录移到 `data/trash/<userID>/<noteID>/`（保留两级，否则 DB 丢了不知道还给谁）；列表与搜索按 `deletedAt` 过滤。恢复：按 front-matter 的 `owner` 移回原处，目标已存在则 409。回收站不自动过期：`notebook purge -older-than DAYS`（默认 30 天）显式清理。理由：没有版本历史时，笔记目录是唯一副本。

**没有打包下载端点**：成品 `index.html` 已经是自包含的（内联 CSS 与 SVG），需要转发时由作者另存；发公开链接仍是反目标。

### API 表

除 `/api/login` 外都要求登录；所有非 GET 校验 `Origin` + `X-Requested-With`。错误统一 `{"error":{"code":"...","message":"..."}}`，非 owner 一律 404。

| 方法 | 路径 | 请求 | 响应 | 错误 |
|---|---|---|---|---|
| POST | /api/login | {username,password} | 204 + Set-Cookie | 401, 429 |
| POST | /api/logout | — | 204 | 401 |
| GET | /api/me | — | {id,username,role} | 401 |
| POST | /api/password | {old,new} | 204 | 400, 401 |
| GET | /api/notes?q=&cursor=&limit= | — | {items:[{id,title,updatedAt,revision,renderedRevision,status}],next} | — |
| POST | /api/notes | {title?} | 201 {id,revision} | — |
| GET | /api/notes/{id} | — | {id,title,body,revision,updatedAt,status} | 404 |
| PUT | /api/notes/{id} | {title?,body,revision}（或 `If-Match`） | {id,revision,status} | 412(带 currentRevision), 413, 404 |
| DELETE | /api/notes/{id} | — | 204 | 404 |
| POST | /api/notes/{id}/restore | — | 201 | 404, 409 |
| POST | /api/notes/{id}/fork | — | 201 {id} | 404 |
| POST | /api/notes/{id}/render | — | 202 | 404 |
| POST | /api/notes/{id}/assets | multipart: file | {markdown,url} | 413, 415 |
| GET | /api/notes/{id}/assets/{name} | — | 字节流 | 404 |
| POST | /api/preview | {body} | {html} | 413 |
| GET | /api/admin/users | — | {items} | 403 |
| POST | /api/admin/users | {username,role} | 201 {id,tempPassword} | 403, 409 |
| PATCH | /api/admin/users/{id} | {disabled?,role?,resetPassword?} | 200 {tempPassword?} | 403 |
| GET | /api/audit?limit= | — | {items} | 403 |

**搜索**：v1 用 `body_text LIKE '%q%'`（5000 篇 × 几 KB 是毫秒级）。不用 FTS5——它的默认 tokenizer 把整段中文当一个 token，`MATCH '架构'` 搜不到；要让中文可搜得靠 trigram（≥3 字）或外部分词，v1 不值得。规模真的上去再换。

## 8. 前端

- **无需 Node 的运行期**：源码在 `web/`，用 esbuild 打包成 `web/dist`（CodeMirror 6 + mermaid + 少量原生 JS），构建产物提交进仓库，Go `//go:embed web/dist` 打进二进制。
- 页面：`/login`、`/`（笔记列表 + 搜索）、`/edit/{id}`（左 CodeMirror 写、右实时预览）、`/n/{id}`（成品，可直接给外部看）、`/admin/users`。
- 预览走服务端 `POST /api/preview`，复用 goldmark + chroma 同一条管线（不碰 chromium），从根上避免"两套 markdown 引擎慢慢漂移"；返回的 HTML 放进 `iframe sandbox`（不带脚本），**不用 innerHTML**。mermaid 块在预览里由客户端 mermaid.js 渲染，版本与主题与烘焙时一致。CSS 与成品共用同一个样式源（`web/src/note.css`，构建时同时内联进成品）。
- 编辑器：自动保存、⌘S、字数、渲染状态徽标（rendering/ready/failed）、图片拖拽上传与粘贴上传。

## 9. 安全

- 路径：所有 `{id}` 走 ULID 正则；文件路径由 `filepath.Join` 生成后再校验前缀，禁止 `..`。
- XSS：goldmark 禁 raw HTML；成品无脚本；标题在列表页做 HTML 转义。
- CSRF：`SameSite=Lax` + 所有写操作要求自定义头 `X-Requested-With: fetch`（跨站表单无法携带）。
- 密码：argon2id（`golang.org/x/crypto/argon2`），参数 m=64MB,t=3,p=4。
- 会话：7 天滑动过期；登出删记录；改密踢掉该用户全部会话。
- 管理员权力留痕：重置密码 / 停用 / 删除他人笔记都写 `audit_log`；被重置的用户下次登录看到"你的密码在 X 时被管理员重置"。界面不提供浏览他人笔记，但磁盘层面管理员全权（见 §2 反目标）。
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
- **备份是功能，不是建议**：`notebook backup` 一次做三件事——`VACUUM INTO` 出 DB 快照；把 `data/notes` 与 `data/trash` 打包成 `data/backups/<YYYY-MM-DD>.tar.zst`（保留 30 份）；把快照同步到异地（默认 `rsync` 到第二台机器或对象存储，地址写在配置里）。
- 调度：systemd timer 每日 03:00 跑；失败写日志，并在下次登录时提示"已 N 天没有成功备份"。
- **演练**：每月 1 号自动把最新备份解到临时目录，跑一次 `notebook reindex --dry-run` 校验（front-matter 可解析、目录结构完整），结果写审计日志。没演练过的备份等于没有备份。
- 恢复：`notebook restore <snapshot>` 把目录和 DB 放回去再 reindex；恢复前先把当前 `data/` 改名留底。

## 11. 失败模式

| 情况 | 处理 |
|---|---|
| chromium 挂/超时 | 该图降级为源码块 + 页面提示，状态 failed，笔记仍可读可存；可重试 |
| 渲染中用户再次保存 | 队列合并，只渲染最新 revision |
| 磁盘写满 | 写前置检查 + 明确 500 文案；旧成品保留 |
| 崩在 rename 之后、索引更新之前 | 重启后 reindex 以 front-matter 为准补齐，正文不丢、revision 不回退 |
| 超过 24h 没有成功备份 | 目前没有自动检测；运维靠 timer 日志与每月恢复演练（`notebook backup --now` 可手动补） |
| 渲染结果已过期（CAS 失败） | 丢弃并重新入队；绝不把旧 revision 标成 ready |
| 进程在渲染中被 kill | 启动时把 `rendering` 重置为 `queued`，5 秒内自动恢复 |
| 数据库损坏 | `reindex` 从 `note.md` 与目录重建笔记；users/sessions/audit 只在 DB 里，必须靠备份 |
| 两个人同时编辑同一篇 | revision 冲突返回 412，前端保留草稿并给「覆盖」或「另存为副本」（不做合并） |

## 12. 测试

- 单元：goldmark 渲染 golden 测试（含表格/脚注/任务列表/raw HTML 转义）；mermaid 块提取与占位替换；auth（argon2、会话过期、限速）；路径穿越；上传嗅探。
- 集成：`httptest` 跑完整"建号→登录→建笔记→保存→取成品"，断言磁盘上出现的文件与 HTML 结构；mermaid 渲染用假渲染器（接口注入）避免测试依赖 chromium。
- 集成：A 登录后访问 B 的 `/n/{id}/` 与 assets 必须 404；未登录访问 `/n/{id}/` 跳登录。
- 集成：模拟"rename 成功后进程被杀"→ 重启 reindex → 正文是最新的、revision 正确。
- 集成：渲染中途保存新版本 → 旧结果被丢弃、最终成品对应最新 revision。
- 集成：412 → fork 出新笔记 → 两篇内容都在；`If-Match: *` 覆盖前生成了 `.conflict-<ts>.md`。
- 集成：删除 → 目录到 `data/trash/<uid>/<id>` → 恢复回原位；DB 清空后 reindex 仍能认出回收站。
- 集成：backup → 清空 data → restore → reindex → 笔记数量与内容一致。
- 手动 smoke：真实 chromium 渲一张 flowchart 与一张 sequence，检查 SVG 内联、file:// 打开正常。

## 13. 里程碑

- **M1 骨架**：Go 模块、embed、SQLite 迁移、登录/登出/会话、首个管理员、**note.md front-matter 与单一提交点**、`/n/{id}/` 的鉴权。
- **M2 笔记**：列表、编辑页（CodeMirror + 预览）、保存/412、上传。
- **M3 渲染管线**：goldmark + chroma + chromedp + 成品生成 + 占位页 + CAS 写回 + 降级；查看页。
- **M4 管理**：用户管理页、搜索、reindex 命令。
- **M5 部署与备份**：VPS 装 Go、拷 chromium、systemd user、SSH 隧道联调、`notebook backup` + timer + 一次真实 restore 演练。

## 14. 留给实现者的决定

- CodeMirror 的具体扩展集（行号/vim/主题）、暗色主题的具体色板。
- 列表页的"摘要"取正文前 N 字还是首段。
- 搜索规模上去之后换什么（trigram 还是外部分词）；v1 已定为 `LIKE`。
- Caddy 反代是否启用（取决于有没有域名）。
- 是否需要"导出单文件 HTML"（把图片 base64 内联）——v1 不做，留口子。

## 附录：实现偏差（2026-12-14，M1–M5 落地后回填）

设计文档保留原始决策，这一节记录代码实际长成的样子；两者冲突时以本节与代码为准。

- **没有 meta.json、bundle.zip、FTS5、`-init-admin`**：正文与元数据只在 `note.md`；没有打包下载端点；搜索用 `LIKE`；首个账号靠 `notebook user add -admin`（需独占数据目录）。
- **保存的前置条件**：以 JSON body 的 `revision` 为主，`If-Match` 作为兼容；`?force=1` 或 `If-Match: *` 才是显式覆盖，覆盖前写 `note.conflict-<unix>.md`（同秒冲突会加 `-1`、`-2` 后缀，不覆盖已有备份）。冲突统一 **412**，响应带 `currentRevision` 与 `title`。
- **会话**：argon2id `m=64MiB, t=3, p=4`；7 天滑动过期，cookie 的 `Max-Age` 跟会话自身 TTL 走，空闲续期只在超过 1 小时后才回写一次。
- **渲染失败是可见状态**：没有成品且 `render_status='failed'` 时，`/n/{id}/` 返回零 JS 的失败页（含 `render_error` 与重试指引），不再显示「正文生成中」。保存出新 revision、编辑器里的「重试生成」、或停服务后 `notebook render -stale` 都会把它重新排队。
- **渲染器隔离**：每次渲染用独立 `--user-data-dir` 临时目录；host resolver 规则把一切外部主机映射为 NOTFOUND；单张 mermaid 失败只留占位符，整页失败保留旧成品。
- **资产**：文件名 `<sha256 前 16>-<slug>.<ext>`，扩展名只来自内容嗅探；PNG/JPEG/WebP/GIF 之外一律 415（SVG 也在内）。
- **外链图片**：渲染 worker（不是保存路径）把 `![x](https://…)` 下载进该笔记 `assets/`，成品改引用本地副本，源 `note.md` 保留原 URL。扩展名同样只来自嗅探；同一 URL 重渲直接按文件名复用，不需要 DB 或 sidecar，离线也能重渲。每篇 ≤32 张、单张 ≤10 MiB、单请求 10s、整轮 30s；失败保留原 URL 并记 warn，不伪造本地文件。SSRF：仅 http(s)、拒带凭据的 URL，连接时校验解析后的 IP（拒回环、私网、链路本地、CGNAT、组播、未指定与文档保留段），重定向 ≤3 且逐跳重验。预览端点不下载，所以编辑时外链图仍显示不出来。
- **列表**：`?q=` 是 `title LIKE OR body_text LIKE`（转义 `%`/`_`），只有 `limit`（默认 50、上限 200），没有 cursor 分页。
- **回收站**：不自动过期，`notebook purge -older-than DAYS`（默认 30）显式清理；`note.conflict-*.md` 不归 purge 管。
- **备份**：快照 = `notebook.db`（VACUUM INTO）+ `notes.tar.zst`（只含 `notes/`，不含 `trash/`）+ `manifest.json`；保留 14 份；`-offsite DIR` 是对该目录的本地拷贝，不是远端同步。
- **管理端**：`/admin/users` 建号、重置密码（发一次性临时密码并踢掉该用户全部会话）、停用/启用；写操作进 `audit_log`。
- **已知缺口**：没有备份时效检测（设计里的「24h 未备份横幅」未做）；`indexNote` 失败只记日志；`moveNoteDir` 跨设备回退可能留下双目录（EXDEV 罕见）。
