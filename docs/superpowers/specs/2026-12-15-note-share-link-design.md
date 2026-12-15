# 笔记临时分享链接：短设计

日期：2026-12-15
状态：已批准（2026-12-15）
一句话：加一个 REST 接口，给单篇笔记签发 30 分钟有效的只读链接；任何人或程序拿着链接就能看到成品页及其图片，不需要账号。

## 意图与原因

要把一篇笔记发给**没有账号的人**，或者交给一个**不能/不该持有长期凭据的第三方程序**（抓取、预览、嵌入前的抓取）。现在 `/n/{id}/` 和 `/api/*` 都要求登录（`sid` cookie 或 `nb_` 长期 token），而长期 token 一旦发出去就等同账号本身。

所以要一条**能力链接（capability URL）**：30 分钟自动失效、只读、只覆盖一篇笔记，漏出去损失有界，也不暴露内部 note id。

## 目标

- `POST /api/notes/{id}/share`（需登录或长期 token，仅笔记所有者）一次性返回：
  `{"id":"s-...","token":"sh_...","path":"/s/<token>/","url":"https://host/s/<token>/","expiresAt":"..."}`
- `GET /api/notes/{id}/shares` 列出该笔记未过期的分享链接；`DELETE /api/notes/{id}/shares/{shareId}` 立即撤销（发错了能收）。
- 匿名访问：
  - `GET /s/{token}/` → 成品页（与 `/n/{id}/` 同一份 `index.html`）
  - `GET /s/{token}/assets/{name...}` → 页面引用的图片/附件
  - `GET /s/{token}` → 跳转到带斜杠的形式
- 裸 HTTP 客户端（不带 cookie、不带 header、不跟随自定义逻辑）也能把页面和图取全。
- 有效期固定 30 分钟。过期、撤销、token 不存在、笔记被删进回收站 → 一律 404（不区分原因）。
- 分享链接只读：token 不是 API 凭据，拿它调 `/api/*` 仍然 401。

## 非目标

- 不做 iframe 嵌入：成品页保持 `frame-ancestors 'none'`。真需要嵌入时是另一个决定（要放宽 CSP）。
- 不做可配置时长、密码保护、访问次数限制、水印、二维码。
- 不改 `/n/` 的现有登录访问方式。
- 本次不加界面入口（账号页/编辑器里的「生成分享链接」按钮留待以后）；只有 API。
- 不把分享 token 写进笔记正文或 front-matter。

## 约束

- 服务端只存 `sha256(token)`；明文只在创建响应里出现一次。
- token 用 32 字节 `crypto/rand`、base64url 编码，前缀 `sh_`，便于在日志里认出。
- 必须复用 `/n/` 现有的成品页与 assets 服务代码（CSP、内容类型、`Content-Disposition`、防目录穿越的 `assetFS` 都在那里），不能写第二份。
- 数据库沿用 `internal/store/store.go` 的 `CREATE TABLE IF NOT EXISTS` 建表方式，单进程单写者。
- 链接里的 token 会进浏览器历史和反向代理访问日志，这是路径式方案接受的已知代价；30 分钟窗口是控制手段。

## 方案比较

1. **路径式 `/s/<token>/`（已选）**：token 是路径段，`assets/x.png` 自然解析到 `/s/<token>/assets/x.png`，同一张 token 覆盖页面与全部资源。任何 HTTP 客户端都能取全，不必存 cookie，也不必改写 HTML。链接形状与最初的 `?token=` 设想不同，但仍然是「token 拼在链接里」。
2. `?token=` + 首次访问换 cookie：链接形状最贴近原设，但只抓一次页面、不存 cookie 的客户端图片会 401；跨站嵌入时 cookie 还可能被浏览器拦。
3. `?token=` + 服务端改写资源 URL：单次抓取可用，但多一条动态改 HTML 的路径，将来产物里新增资源引用都得同步覆盖，脆弱。

## 已定的实现决定

- 新表 `share_links`：`id TEXT PRIMARY KEY`（`s-` + 哈希前缀，与 api_tokens 的 id 风格一致）、`user_id`、`note_id`、`token_hash TEXT NOT NULL UNIQUE`、`created_at`、`expires_at`、`revoked_at`。不存 `last_used_at`：30 分钟的链接不值得为每次取图多写一行。
- store 方法：`CreateShareLink`、`ResolveShareLink`（按 token_hash 查，join users 拒绝停用账号，校验 `revoked_at IS NULL` 且 `expires_at > now`）、`ListShareLinks(userID, noteID)`（未过期未撤销）、`RevokeShareLink(userID, noteID, id)`（不属于自己一律 ErrNotFound）、`DeleteExpiredShareLinks(before)`。
- 路由：`GET /s/{token}`（跳转）、`GET /s/{token}/`（成品页）、`GET /s/{token}/assets/{name...}`（资源）。其余方法 405。
- 复用方式：把「解析出 note.Doc 与 note 目录」抽成按 id 解析的内部函数，`/n/` 与 `/s/` 两条路由各自先完成各自的鉴权（用户 / token），再共用同一段取页与取资源代码。
- 分享页响应加 `Referrer-Policy: no-referrer`，保留 `Cache-Control: no-cache` 与现有 CSP。
- 返回的 `path` 恒有；`url` 由 `r.Host` 与 `r.TLS`/`X-Forwarded-Proto` 尽力拼出（本机 curl 得到 `http://127.0.0.1:8087/...`，反代后得到公网地址）。
- 过期行清理：进程启动时删除过期超过 24 小时的 `share_links`，与现有「启动时删过期会话」同处。
- 测试：store（创建/解析/过期/撤销/停用用户/他人笔记）+ HTTP 集成（免登录取页与图、`/s/{token}` 跳转、过期 404、撤销 404、他人笔记 404、笔记进回收站 404、创建接口未登录 401、非所有者 404）。

## 留给实现者

- `/s/{token}` 跳转用 301 还是 308（静态页用 301 即可，方法已经是 GET）。
- 分享页 404 的响应体：沿用 JSON 错误信封还是给一张简单 HTML（`/n/` 现在返回 JSON）。
- `serveArtifactPage` / `handleAsset` 的抽取粒度（公共函数 vs 各留一层薄封装）。
- README「API 与 token」一节的补充，以及 notebook skill 是否加一个 `share` 子命令（本次可只记 TODO）。
- 是否给 `POST /api/notes/{id}/share` 加频率限制（当前决定：不加，创建本身要登录）。
