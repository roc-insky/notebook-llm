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

### 标签与动态合集链接

标签属于账号，名字去掉首尾空格后 1–80 个字符、同账号内不区分大小写唯一（保留你输入的大小写）。标签关系保存在笔记的 front-matter 和索引里；删除标签不会改动任何笔记正文，只会移除关联并让它名下的所有合集链接立即失效；改名保留关联和链接。删掉后用同名新建的标签不会恢复旧的关联或链接。

```sh
# 标签目录（q 可选，子串匹配）
curl -sS -b /tmp/nb.cookies 'https://notebook.example/api/tags?q=读'
# → {"items":[{"id":"<tagID>","name":"读书"}]}

curl -sS -b /tmp/nb.cookies -H 'Content-Type: application/json' \
  -d '{"name":"读书"}' https://notebook.example/api/tags
curl -sS -b /tmp/nb.cookies -X PATCH -H 'Content-Type: application/json' \
  -d '{"name":"阅读"}' https://notebook.example/api/tags/<tagID>
curl -sS -b /tmp/nb.cookies -X DELETE https://notebook.example/api/tags/<tagID>
```

笔记接口的 JSON 里多了 `tagIds`（这篇笔记保存的标签 id，排序去重）和 `sharedTagIds`（其中当前至少有一条有效分享链接的标签）。`POST /api/notes` 与 `PUT /api/notes/{id}` 可以带 `tagIds`：更新时省略表示保持原样，`[]` 表示清空，`null` 会被拒绝。只改标签可以只发 `{"revision":<n>,"tagIds":[...]}`，不用带标题或正文；只改正文时不要带 `tagIds`，普通保存不会改变标签。`PUT` 的 `revision` 过期返回 412，`?force=1` 用请求里的标题和正文覆盖当前版本；正文和标签各自成功保存都会让 `revision` 加一。

如果把一篇笔记新加入某个正被分享的标签（或恢复这样的笔记），服务端会先返回 409 要求确认公开范围：

```json
{"error":{"code":"tag_exposure_confirmation_required","message":"..."},
 "confirmation":"...","tags":[{"id":"<tagID>","name":"读书","lifetimes":["30m","long"]}]}
```

客户端必须展示服务端返回的 `tags`（标签名与链接类型），确认后用同一个请求加 `X-Tag-Exposure-Confirmation: <confirmation>` 重试；`confirmation` 是一次性的，绑定这次改动范围和当前有效链接。如果期间链接范围变了，重试会拿到新的 409，需要重新向用户确认。如果只是撤销/过期了一部分链接、公开范围变小，服务端仍会接受原来的确认。不涉及已分享标签的正文保存永远不会触发确认。

合集链接（标签的动态公开合集）：

```sh
# 生成，lifetime 必填：30m 或 long（管理页面默认选 30m）
curl -sS -b /tmp/nb.cookies -H 'Content-Type: application/json' \
  -d '{"lifetime":"long"}' https://notebook.example/api/tags/<tagID>/shares
# → {"id":"<shareID>","url":"https://notebook.example/collections/<token>/",
#    "path":"/collections/<token>/","createdAt":"...","expiresAt":null}

curl -sS -b /tmp/nb.cookies https://notebook.example/api/tags/<tagID>/shares
# → {"items":[{"id":"<shareID>","lifetime":"long","createdAt":"...","expiresAt":null}]}

curl -sS -b /tmp/nb.cookies -X DELETE \
  https://notebook.example/api/tags/<tagID>/shares/<shareID>
curl -sS -b /tmp/nb.cookies -X POST \
  https://notebook.example/api/tags/<tagID>/shares/<shareID>/replace
```

- 公开地址是 `/collections/<token>/`，单篇是 `/collections/<token>/notes/<id>/`，资源在 `/collections/<token>/notes/<id>/assets/<name>`；不需要账号。
- **动态公开**：合集列出该标签下当前所有未删除的笔记（按时间倒序分页）。链接发出后，把新笔记加入这个标签、或把笔记从标签移除，都会立刻反映在公开页面上，不需要重新生成链接。标题或正文保存后，单篇页面在新版渲染完成前会暂时返回 503，不会继续展示旧内容；此时旧资源也不可访问。只改标签不会使仍属于该合集的笔记重新等待渲染。合集只提供渲染结果中引用的 `assets/<name>` 相对路径；请使用上传时生成的 Markdown 链接。
- 完整的 `url`/`path`（含 `token`）只在生成或替换的响应里出现一次，之后列表里只有 id、类型、创建时间和到期时间；库里只存 token 的 SHA-256。链接一旦关闭页面就无法再查看，只能重新生成或替换；服务端无法找回旧链接。页面上「替换旧链接」会原子地撤销指定的一条长期链接并生成新链接；替换成功会返回完整新链接，失败时以刷新后的链接列表为准（例如旧链接已失效、已撤销或不是长期链接时返回 409/404），不要假设旧地址仍然可用。替换成功后旧地址立即失效，需要把新地址重新发给收件人。
- 30m 链接在到期时间后失效；long 链接不自动到期。到期、单独撤销、删除标签、删除/移走笔记都会让对应地址返回 404。仅把笔记从标签移除即可让它从合集消失（连同单篇地址和资源）。
- 合集响应带 `Cache-Control: no-store` 和 `Referrer-Policy: no-referrer`，页面里也有 `no-referrer` 的 referrer meta。应用自身不记录请求行，也不把完整 token 写进日志或页面；但**入口层代理的访问日志会记录原始 URL**，生产部署必须按 deploy/README.md 的清单关闭或脱敏 `/collections/` 与 `/s/` 路径的访问日志。
- **备份恢复会使全部合集链接失效**：`notebook restore` 激活恢复后的数据库前会撤销其中所有合集链接（单篇分享链接保持原有行为），恢复后旧合集地址一律 404，需要重新生成。恢复前的旧进程/旧链接不会因为备份里还有记录而继续可用。

写入接口与限制：`POST /api/notes`（创建，返回 `id` 与 `revision`）、`PUT /api/notes/{id}`（带当前 `revision` 更新，过期返回 412）、`DELETE /api/notes/{id}`（软删除进回收站）、`POST /api/notes/{id}/assets`（multipart 字段 `file`；图片始终可用，其他扩展名与 1–100 MB 上限由管理页 /admin/uploads 配置）。正文 ≤2 MiB；标题是纯文本，日期放进标题即可，系统没有单独的「日记」类型。token 与密码相互独立：改密码不会撤销 token，需要单独撤销。

## 测试

```sh
go test ./...                              # 单元与 HTTP 集成测试
go test -tags chromium ./internal/render   # 真 Chrome 渲染 Mermaid（需要本机 Chrome）
```

前端（编辑器）的纯逻辑测试用 `node --test`（需要 Node >= 22.18），打包用 esbuild、产物已提交：

```sh
cd web && npm test       # image-paste、markdown-toolbar、标签状态、编辑器保存/草稿队列等纯逻辑
cd web && node build.mjs
```

## 部署

生产实例跑在一台 VPS 上，以非特权用户运行、只监听 `127.0.0.1:8087`，通过 SSH 隧道访问，每天由 systemd timer 备份。完整步骤、日志查看、备份与恢复演练见 [deploy/README.md](deploy/README.md)。

## 设计文档

- [设计](docs/superpowers/specs/2026-12-14-notebook-design.md)
- [前端设计](docs/superpowers/specs/2026-12-14-notebook-frontend-design.md)
- [设计评审](docs/superpowers/specs/2026-12-14-notebook-design-review.md) 与 [实现前评审](docs/superpowers/specs/2026-12-14-notebook-review.md)
- [实施计划](docs/superpowers/plans/2026-12-14-notebook-implementation.md)
- [标签与合集分享设计](docs/superpowers/specs/2026-12-20-note-tags-design.md) 与 [实施计划](docs/superpowers/plans/2026-12-20-note-tags.md)

## 已知边界

- 单实例：一个数据目录同一时刻只有一个进程（flock）。
- 资产只接受 PNG/JPEG/WebP/GIF，且扩展名取自嗅探出的真实类型；SVG/HTML/PDF 一律拒绝，避免同源执行脚本。
- 搜索是标题或正文的 `LIKE %q%` 子串匹配（转义 `%`/`_`），不分词、不排序打分。
- 成品页刻意零 JavaScript：没有复制按钮、没有页内导航；「看/改」入口在列表页与编辑器里。
- 备份与数据在同一块盘上；`-offsite DIR` 只是把这个快照再复制到一个本地目录（可以是另一块盘或挂载点），不会自己传远端。

## 图片示例
<img width="2138" height="1252" alt="image" src="https://github.com/user-attachments/assets/11a0ae11-896d-4bc1-87be-8724378c20c9" />
<img width="1474" height="1386" alt="image" src="https://github.com/user-attachments/assets/d850ad6a-f47b-4d3b-8527-5daed8cc620b" />

