# notebook

一个单机笔记服务：Go 写一个二进制，笔记以 Markdown 存盘，每次保存由服务端把它渲染成一份不依赖 JavaScript 的 HTML 成品。

- 登录、多用户、每人只能看到自己的笔记；管理员在 `/admin/users` 建号、重置密码、停用账号。
- 编辑器左写 Markdown、右实时预览（≥1024px 分栏，更窄时上下堆叠或切换）。
- 成品页支持标题、表格、代码高亮（Chroma）、脚注、图片，以及保存时由无头 Chrome 渲染成内联 SVG 的 Mermaid 图。
- 外链图片在渲染时下载进该笔记的 `assets/`，成品只引用本地副本；源 `note.md` 保留原始 URL。下载失败或响应不是图片时保留远端 URL（成品显示破图），只下载 http(s) 公网地址。
- 保存是原子写：`note.md` 用临时文件 + fsync + rename 落盘，`data/` 里的正文与成品就是真相；`notebook.db` 存账号、会话、审计和**可重建的**笔记索引。

## 快速开始

需要 Go 1.22+。首次运行要有一个账号（`user add` 需要独占数据目录，所以先建号再起服务）：

```sh
go build -o notebook ./cmd/notebook
./notebook user add -username admin -admin -data ./data   # 打印初始密码，只打印一次
./notebook serve -data ./data                             # 默认 127.0.0.1:8087
```

浏览器打开 <http://127.0.0.1:8087>，用上面的账号登录，第一件事去「账号」页改密码。

Mermaid 渲染需要一个 `chrome-headless-shell` 可执行文件，用 `-chromium PATH` 指定。找不到时服务照常启动：不含 Mermaid 的笔记照常渲染；含图的页面里图会退化成占位，正文照常出页。渲染器本身起不来（路径错、启动失败）时整页渲染失败、旧成品保留，编辑器显示「图表失败」并给出「重试生成」。

## 数据目录

```
data/
  notebook.db                      # users / sessions / audit_log + 笔记索引（笔记可重建，账号不行）
  notes/<userID>/<noteID>/
    note.md                        # 唯一真相：front-matter + 正文
    index.html                     # 渲染成品（零 JS，内联 CSS 与 SVG）
    assets/                        # 上传与下载的外链图片，文件名是 sha256 前 16 位 + slug + 真实扩展名
  trash/<userID>/<noteID>/         # 回收站，同一套结构
  backups/<UTC 时间戳>/             # notebook backup 的快照
  notebook.lock                    # 数据目录 flock，保证同一时刻只有一个进程
```

`note.md` 的 front-matter 携带 `id`、`title`、`owner`、`createdAt`、`updatedAt`、`revision`、`deletedAt`。改标题、恢复、删除都会写这里，数据库和 `index.html` 都从它派生——所以数据库丢了，笔记本身不受影响；但 users/sessions/audit_log 只存在 DB 里，只能靠备份（`reindex` 不重建账号）。

## 命令行

| 命令 | 作用 |
| --- | --- |
| `notebook serve` | 起 HTTP 服务与渲染 worker（默认动词） |
| `notebook user add\|list\|reset-password\|disable\|enable` | 账号维护；`add` 与 `reset-password` 打印一次性密码 |
| `notebook reindex` | 扫描 `notes/` 与 `trash/` 重建**笔记索引**（不动账号/会话/审计），可 `-dry-run` |
| `notebook render -stale\|-all` | 把过期（缺失/失败/落后）或全部笔记重新排入队列；真正的渲染由随后启动的 `serve` 消费 |
| `notebook backup` | 生成一份校验过的快照（`-now` 立即，`-offsite DIR` 额外复制到该本地目录） |
| `notebook restore <snapshot> -force` | 校验 manifest 后替换数据目录 |
| `notebook purge -older-than DAYS` | 永久删除回收站里超期的笔记 |

除 `serve` 外的动词都要独占数据目录，因此必须先停服务（`reindex -dry-run` 只读，例外）；这正是防止两个进程互相覆盖的手段。

## API 与 token

JSON API 用会话 cookie 或 API token 认证。token 在「账号」页生成（只显示一次），也可以先用密码登录后调 `POST /api/tokens` 生成；之后每个请求带 `Authorization: Bearer <token>` 即可，不必再传用户名密码。撤销 token 立即生效，脚本随即得到 401。

```sh
# 用密码换会话（curl 的 cookie 罐）
curl -sS -c /tmp/nb.cookies -H 'Content-Type: application/json' \
  -d '{"username":"admin","password":"..."}' https://notebook.example/api/login

# 生成一个长期 token
curl -sS -b /tmp/nb.cookies -H 'Content-Type: application/json' \
  -d '{"name":"daily-diary"}' https://notebook.example/api/tokens
# → {"id":"t-...","token":"nb_...", ...}

# 之后只用 token
curl -sS -H "Authorization: Bearer nb_..." https://notebook.example/api/notes
curl -sS -H "Authorization: Bearer nb_..." -H 'Content-Type: application/json' \
  -d '{"title":"2026-12-15 日记","body":"..."}' https://notebook.example/api/notes
```

### 临时分享链接

给单篇笔记签发一条 30 分钟有效的只读链接，拿到链接的人不需要账号：

```sh
# 生成（需登录或长期 token）
curl -sS -b /tmp/nb.cookies -X POST https://notebook.example/api/notes/<id>/share
# → {"id":"s-...","noteId":"...","token":"sh_...","path":"/s/<token>/",
#    "url":"https://notebook.example/s/<token>/","expiresAt":"..."}

# 任何人或程序直接取页面与图片
curl -sS https://notebook.example/s/<token>/
curl -sS https://notebook.example/s/<token>/assets/<name>
```

也可以在「全部笔记」列表里点每行的「分享」：面板显示链接和到期时间，点「复制」即可发给对方。

`token` 只在生成时出现一次，库里只存它的 SHA-256；`GET /api/notes/{id}/shares` 列出仍未过期的链接（不含 token 明文），`DELETE /api/notes/{id}/shares/{shareId}` 立即撤销。过期、撤销、笔记进回收站一律 404。分享 token 不是 API 凭据，拿它调 `/api/*` 仍然 401，它只能读这一篇笔记的成品页和资源。

写入接口与限制：`POST /api/notes`（创建，返回 `id` 与 `revision`）、`PUT /api/notes/{id}`（带当前 `revision` 更新，过期返回 409）、`DELETE /api/notes/{id}`（软删除进回收站）、`POST /api/notes/{id}/assets`（multipart 字段 `file`，≤10 MB）。正文 ≤2 MiB；标题是纯文本，日期放进标题即可，系统没有单独的「日记」类型。token 与密码相互独立：改密码不会撤销 token，需要单独撤销。

## 测试

```sh
go test ./...                              # 单元与 HTTP 集成测试
go test -tags chromium ./internal/render   # 真 Chrome 渲染 Mermaid（需要本机 Chrome）
```

前端（编辑器）的纯逻辑测试用 `node --test`（需要 Node >= 22.18），打包用 esbuild、产物已提交：

```sh
cd web && npm test       # image-paste 辅助函数
cd web && node build.mjs
```

## 部署

生产实例跑在一台 VPS 上，以非特权用户运行、只监听 `127.0.0.1:8087`，通过 SSH 隧道访问，每天由 systemd timer 备份。完整步骤、日志查看、备份与恢复演练见 [deploy/README.md](deploy/README.md)。

## 设计文档

- [设计](docs/superpowers/specs/2026-12-14-notebook-design.md)
- [前端设计](docs/superpowers/specs/2026-12-14-notebook-frontend-design.md)
- [设计评审](docs/superpowers/specs/2026-12-14-notebook-design-review.md) 与 [实现前评审](docs/superpowers/specs/2026-12-14-notebook-review.md)
- [实施计划](docs/superpowers/plans/2026-12-14-notebook-implementation.md)

## 已知边界

- 单实例：一个数据目录同一时刻只有一个进程（flock）。
- 资产只接受 PNG/JPEG/WebP/GIF，且扩展名取自嗅探出的真实类型；SVG/HTML/PDF 一律拒绝，避免同源执行脚本。
- 搜索是标题或正文的 `LIKE %q%` 子串匹配（转义 `%`/`_`），不分词、不排序打分。
- 成品页刻意零 JavaScript：没有复制按钮、没有页内导航；「看/改」入口在列表页与编辑器里。
- 备份与数据在同一块盘上；`-offsite DIR` 只是把这个快照再复制到一个本地目录（可以是另一块盘或挂载点），不会自己传远端。
