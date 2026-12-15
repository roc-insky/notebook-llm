# 笔记临时分享链接 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 给单篇笔记签发 30 分钟有效的只读能力链接，任何人或程序拿着 `https://host/s/<token>/` 就能取到成品页及其图片，不需要账号。

**Architecture:** 新增 `share_links` 表（只存 token 的 SHA-256）。`/api/notes/{id}/share` 与 `/api/notes/{id}/shares` 负责签发/列表/撤销，仍走登录鉴权。匿名侧新增 `/s/{token}`、`/s/{token}/`、`/s/{token}/assets/{name...}` 三条路由：先按 token 解析出 `(userID, noteID)`，再复用 `/n/` 现有的取页与 `assetFS` 代码；不写第二份渲染/资源逻辑。

**Tech Stack:** Go 1.22（`http.ServeMux` 方法与路径通配符）、`database/sql` + SQLite、`crypto/rand`、`crypto/sha256`、标准库 `net/http/httptest` 测试。

**Spec:** `docs/superpowers/specs/2026-12-15-note-share-link-design.md`

## Global Constraints

- 有效期固定 30 分钟（`store.ShareTTL = 30 * time.Minute`），不做可配置时长。
- 服务端只存 `sha256(token)` 的十六进制；明文只在 `POST .../share` 的响应里出现一次，列表接口不返回 token/url。
- token = `sh_` + 32 字节 `crypto/rand` 的 base64url（无填充）编码；行 id = `s-` + hash 前 24 个十六进制字符（与 `api_tokens` 的 `t-` 风格一致）。
- 过期、撤销、token 不存在、笔记在回收站 → 一律 404，不区分原因，也不回 403。
- 分享 token 只是链接凭据，不是 API 凭据：拿它调 `/api/*` 仍然 401。
- 不新增第三方依赖；不改 `/n/` 的访问方式；不加界面入口；`/s/` 页面保留 `frame-ancestors 'none'`（不支持 iframe 嵌入）。
- 数据库沿用 `migrations [][]string` + `CREATE TABLE IF NOT EXISTS`，`schemaVersion` 从 2 升到 3。
- 所有时间列都是 UTC RFC3339 文本（`formatTime`），排序与大小比较靠定宽格式。
- 执行前从 `main` 切分支 `feat/note-share-link`。

## Review Focus

1. **分享 token 被当成 API 凭据**：把 `sh_...` 放进 `Authorization: Bearer` 或 `sid` cookie 调 `/api/*`，必须 401，不能因为"URL 里有 token"而放行。
2. **缺尾斜杠的分享链接**：`/s/{token}` 必须 301 到 `/s/{token}/` 并保留 query，否则页面里的 `assets/x.png` 解析到上一层，整页裂图。
3. **子树越界**：`/s/{token}/note.md`、`/s/{token}/assets/../note.md`、`/s/{token}/assets` 都必须是 404，分享链接不能借此读到笔记源文件或目录列表。
4. **过期与撤销的即时性**：`expires_at <= now` 即失效（同一秒边界也算过期）；撤销后页面与资源同时 404，不是只有页面失效。
5. **笔记进回收站**：链接立即 404，且不能再对回收站里的笔记签发新链接。

每一条都在下面某个任务的测试里钉住，文件名后标注了 `(Review Focus #n)`。

---

### Task 1: `share_links` 表与 store 方法

**Files:**
- Modify: `internal/store/store.go:34`（`schemaVersion` 2 → 3）
- Modify: `internal/store/store.go:118`（在 `migrations` 的 v2 之后追加 v3 步骤）
- Modify: `internal/store/users_test.go:183`、`internal/store/users_test.go:351`、`internal/store/api_tokens_test.go:144`（硬编码的 `want 2` → `want 3`）
- Modify: `internal/store/users_test.go:189`（建表清单加 `share_links`）
- Create: `internal/store/share_links.go`
- Test: `internal/store/share_links_test.go`

**Interfaces:**
- Consumes: `openTestDB(t)`（`internal/store/users_test.go:16`）、`db.CreateUser`、`db.SetUserDisabledGuarded`、`formatTime`/`parseTime`、`ErrNotFound`。
- Produces:
  ```go
  const (
      ShareTokenPrefix = "sh_"
      ShareTTL         = 30 * time.Minute
  )

  type ShareLink struct {
      ID        string
      UserID    string
      NoteID    string
      CreatedAt time.Time
      ExpiresAt time.Time
  }

  func (db *DB) CreateShareLink(ctx context.Context, userID, noteID string, ttl time.Duration) (string, ShareLink, error)
  func (db *DB) ResolveShareLink(ctx context.Context, token string) (ShareLink, error)
  func (db *DB) ListShareLinks(ctx context.Context, userID, noteID string) ([]ShareLink, error)
  func (db *DB) RevokeShareLink(ctx context.Context, userID, noteID, shareID string) error
  func (db *DB) DeleteExpiredShareLinks(ctx context.Context, before time.Time) (int64, error)
  ```

- [ ] **Step 1: 写失败的 store 测试**

`internal/store/share_links_test.go`，`package store_test`：

```go
func TestShareLinkLifecycle(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	u := store.User{ID: "u-alice", Username: "alice", Hash: "x", Role: store.RoleUser}
	if err := db.CreateUser(ctx, u); err != nil { t.Fatalf("CreateUser: %v", err) }

	raw, link, err := db.CreateShareLink(ctx, u.ID, "01JNOTE", store.ShareTTL)
	if err != nil { t.Fatalf("CreateShareLink: %v", err) }
	if !strings.HasPrefix(raw, store.ShareTokenPrefix) { t.Fatalf("token %q missing prefix", raw) }
	if link.ID != "s-"+hashPrefix(raw) { t.Fatalf("id = %q", link.ID) }
	if link.UserID != u.ID || link.NoteID != "01JNOTE" { t.Fatalf("link = %+v", link) }

	// 明文不落库：表里只有 sha256(raw)。
	var stored string
	if err := db.QueryRowContext(ctx, "SELECT token_hash FROM share_links WHERE id = ?", link.ID).Scan(&stored); err != nil {
		t.Fatalf("select token_hash: %v", err)
	}
	if stored == raw || stored != hashHex(raw) { t.Fatalf("token_hash = %q, want sha256 hex", stored) }

	got, err := db.ResolveShareLink(ctx, raw)
	if err != nil { t.Fatalf("ResolveShareLink: %v", err) }
	if got.ID != link.ID || got.NoteID != link.NoteID { t.Fatalf("resolved %+v, want %+v", got, link) }

	list, err := db.ListShareLinks(ctx, u.ID, "01JNOTE")
	if err != nil { t.Fatalf("ListShareLinks: %v", err) }
	if len(list) != 1 || list[0].ID != link.ID { t.Fatalf("list = %+v", list) }

	if err := db.RevokeShareLink(ctx, u.ID, "01JNOTE", link.ID); err != nil { t.Fatalf("RevokeShareLink: %v", err) }
	if _, err := db.ResolveShareLink(ctx, raw); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("resolve after revoke: err = %v, want ErrNotFound", err)
	}
	if list, _ := db.ListShareLinks(ctx, u.ID, "01JNOTE"); len(list) != 0 { t.Fatalf("list after revoke = %+v", list) }
	if err := db.RevokeShareLink(ctx, u.ID, "01JNOTE", link.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("revoke twice: err = %v, want ErrNotFound", err)
	}
}
```

同文件里再写三个测试，断言如下（辅助函数 `hashHex`/`hashPrefix` 用 `crypto/sha256` + `encoding/hex`，`hashPrefix` 取 `hashHex(s)[:24]`）：

- `TestShareLinkRejectsDeadTokens`：
  `CreateShareLink(..., -time.Minute)` 造出的过期链接 → `ResolveShareLink` 返回 `ErrNotFound`；`expires_at` 等于"现在"的链接（ttl 传 `0`）同样 `ErrNotFound`（Review Focus #4 的同秒边界）。
  未知 token `"sh_nope"`、空串、前缀不对的 `"nb_x"` → 全部 `ErrNotFound`。
  造一条有效链接后 `db.SetUserDisabledGuarded(ctx, u.ID, true)` → `ResolveShareLink` 返回 `ErrNotFound`。
- `TestShareLinkOwnershipScoping`：
  alice 建链接；bob `ListShareLinks(bob.ID, note)` 为空、`RevokeShareLink(bob.ID, note, link.ID)` 返回 `ErrNotFound`，且 alice 的链接仍能解析。
  另建 note B 的链接，`ListShareLinks(alice.ID, A)` 只返回 A 的那条。
- `TestDeleteExpiredShareLinks`：
  三条链接：`ttl: -25h`（早于 24h 线）、`ttl: -1h`（刚过期）、`ttl: 30m`。
  `DeleteExpiredShareLinks(ctx, time.Now().UTC().Add(-24*time.Hour))` 返回 1，表里只剩刚过期与有效两条。

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./internal/store -run 'TestShareLink|TestDeleteExpired' -v`
Expected: FAIL —— `undefined: store.ShareTTL` / `db.CreateShareLink undefined`。

- [ ] **Step 3: 升 schema 到 v3 并实现 `share_links.go`**

`internal/store/store.go`：`const schemaVersion = 3`，在 v2 的 `},`（第 118 行）之后追加：

```go
	// v3 — temporary share links. Only the hash of the token is stored, so the
	// URL cannot be recovered from the database after creation. No last_used_at:
	// a 30-minute link is not worth a write per asset request.
	{
		`CREATE TABLE IF NOT EXISTS share_links (
			id         TEXT PRIMARY KEY,
			user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			note_id    TEXT NOT NULL,
			token_hash TEXT NOT NULL UNIQUE,
			created_at TEXT NOT NULL,
			expires_at TEXT NOT NULL,
			revoked_at TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_share_links_note ON share_links(note_id)`,
		`CREATE INDEX IF NOT EXISTS idx_share_links_expires ON share_links(expires_at)`,
	},
```

`internal/store/share_links.go`（文件头注释说明能力链接与"明文只出现一次"）。实现要点：

- `CreateShareLink`：`userID`/`noteID` 为空返回错误；32 字节 `rand.Read`，`token := ShareTokenPrefix + base64.RawURLEncoding.EncodeToString(raw)`，`hash := hashShareToken(token)`（`sha256` hex，与 `hashAPIToken` 同形），`id := "s-" + hash[:24]`，`now := time.Now().UTC()`，`expiresAt := now.Add(ttl)`；`INSERT INTO share_links (id, user_id, note_id, token_hash, created_at, expires_at) VALUES (?,?,?,?,?,?)`；返回 `token, ShareLink{...}`。允许 `ttl <= 0`（HTTP 层永远传 `ShareTTL`，测试用它造死链接）。
- `ResolveShareLink`：`strings.TrimSpace`，空或 `!strings.HasPrefix(token, ShareTokenPrefix)` 直接 `ErrNotFound`；查询
  `SELECT s.id, s.user_id, s.note_id, s.created_at, s.expires_at, u.disabled FROM share_links s JOIN users u ON u.id = s.user_id WHERE s.token_hash = ? AND s.revoked_at IS NULL AND s.expires_at > ?`（参数 `hashShareToken(token), formatTime(time.Now().UTC())`）；`sql.ErrNoRows` → `ErrNotFound`，`disabled != 0` → `ErrNotFound`。
- `ListShareLinks`：`WHERE user_id = ? AND note_id = ? AND revoked_at IS NULL AND expires_at > ? ORDER BY created_at DESC`，扫描进切片，空结果返回 `nil, nil`。
- `RevokeShareLink`：`UPDATE share_links SET revoked_at = ? WHERE id = ? AND user_id = ? AND note_id = ? AND revoked_at IS NULL`，`RowsAffected() == 0` → `ErrNotFound`（照 `RevokeAPIToken`，`internal/store/api_tokens.go:111`）。
- `DeleteExpiredShareLinks`：`DELETE FROM share_links WHERE expires_at <= ?`，返回行数（照 `DeleteExpiredSessions`，`internal/store/sessions.go:144`）。

同时更新三处硬编码的版本断言：`TestMigrateIsIdempotentAndVersioned`（`users_test.go:183`）、`TestMigratePersistsAcrossReopen`（`:351`）、`TestMigrateAddsAPITokensToV1Database`（`api_tokens_test.go:144`）都改成 `want 3`；把 `"share_links"` 加进 `users_test.go:189` 的表清单。这些既有测试是升级 schema 的回归网，不能改成跳过。

- [ ] **Step 4: 运行测试确认通过**

Run: `go test ./internal/store -v`
Expected: 全 PASS，含 `TestMigrateIsIdempotentAndVersioned`、`TestMigrateAddsAPITokensToV1Database`、`TestMigratePersistsAcrossReopen`。

- [ ] **Step 5: 提交**

```bash
git add internal/store
git commit -m "feat(share): add share_links table and store methods"
```

---

### Task 2: 分享链接的 REST 接口

**Files:**
- Create: `internal/httpapi/shares.go`
- Modify: `internal/httpapi/server.go:66-74`（启动清理处追加过期链接清理）
- Modify: `internal/httpapi/server.go:94`（`/api/notes/{id}/render` 之后注册三条路由）
- Test: `internal/httpapi/shares_test.go`

**Interfaces:**
- Consumes: `store.CreateShareLink`、`store.ListShareLinks`、`store.RevokeShareLink`、`store.ShareTTL`（Task 1）；`resolveNote`（`internal/httpapi/notes.go:631`）、`writeNoteJSON`（`internal/httpapi/notes.go:912`）、`requireMethods`（`internal/httpapi/server.go:235`）。
- Produces:
  ```go
  // POST /api/notes/{id}/share  → 201
  type shareLinkJSON struct {
      ID        string    `json:"id"`
      NoteID    string    `json:"noteId"`
      Token     string    `json:"token"`
      Path      string    `json:"path"`
      URL       string    `json:"url"`
      CreatedAt time.Time `json:"createdAt"`
      ExpiresAt time.Time `json:"expiresAt"`
  }
  // GET /api/notes/{id}/shares → 200 {"items":[{id,noteId,createdAt,expiresAt}, ...]}
  type shareItemJSON struct {
      ID        string    `json:"id"`
      NoteID    string    `json:"noteId"`
      CreatedAt time.Time `json:"createdAt"`
      ExpiresAt time.Time `json:"expiresAt"`
  }
  func shareURL(r *http.Request, path string) string // scheme://Host+path
  ```

- [ ] **Step 1: 写失败的 HTTP 测试**

`internal/httpapi/shares_test.go`，`package httpapi_test`。先加辅助：

```go
type shareBody struct {
	ID        string    `json:"id"`
	NoteID    string    `json:"noteId"`
	Token     string    `json:"token"`
	Path      string    `json:"path"`
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type shareItemsBody struct {
	Items []struct {
		ID        string    `json:"id"`
		NoteID    string    `json:"noteId"`
		CreatedAt time.Time `json:"createdAt"`
		ExpiresAt time.Time `json:"expiresAt"`
	} `json:"items"`
}

func (e *testEnv) shareNote(u store.User, noteID string) shareBody {
	e.T.Helper()
	rec := serveAs(e, u, http.MethodPost, "/api/notes/"+noteID+"/share")
	if rec.Code != http.StatusCreated {
		e.T.Fatalf("create share: %d %s", rec.Code, rec.Body.String())
	}
	return decodeJSON[shareBody](e.T, rec)
}
```

测试与断言：

- `TestShareCreateRequiresOwner`：
  匿名 `POST /api/notes/{id}/share` → 401；bob 对 alice 的笔记 → 404；id 用小写或非法 ULID → 404。
  对已进回收站的笔记（`DELETE /api/notes/{id}` 之后）→ 404（Review Focus #5 的签发侧）。
- `TestShareCreateReturnsCapabilityURL`：
  alice 的笔记 → 201；`Token` 以 `sh_` 开头且长度 > 20；`Path == "/s/"+Token+"/"`；`URL == "http://example.com"+Path`（`serveAs` 的 Host 是 `example.com`）；`ID` 以 `s-` 开头；`ExpiresAt` 落在 `now+30m ± 5s`。
- `TestShareURLHonoursForwardedProto`：
  `req := newRequest(e, http.MethodPost, ...)`；`req.AddCookie(...)`；`req.Header.Set("X-Forwarded-Proto", "https")`；`serve` 后 `URL` 以 `https://example.com/s/` 开头。
- `TestShareListAndRevoke`：
  同一笔记建两条链接（顺序 sleep 不需要：按 `created_at DESC`，同一秒内顺序不保证，断言改成"集合含两条"）。
  `GET /shares` → 200，两条 id 都在，且响应原始 body 不包含任何 token 明文（`strings.Contains(rec.Body.String(), one.Token)` 为 false）。
  bob `GET /shares` → 404；bob `DELETE /shares/{id}` → 404。
  alice `DELETE /shares/{id}` → 204；再 `GET` 只剩一条；重复 `DELETE` → 404。
  `DELETE /shares/{id}` 在别人的笔记上 → 404。
- `TestShareListRejectsNonOwnerAndAnonymous`：
  匿名 `GET /shares` → 401。
- `TestShareTokenIsNotAnAPICredential`：
  建链接后，`GET /api/notes` 带 `Authorization: Bearer <token>` → 401；带 `Cookie: sid=<token>` → 401（Review Focus #1）。

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./internal/httpapi -run TestShare -v`
Expected: FAIL —— 404（路由不存在）/ `undefined: decodeJSON`（若复用 notes_test 的泛型即可用，确认同包）。

- [ ] **Step 3: 实现 `shares.go` 与路由、启动清理**

`internal/httpapi/shares.go`：

```go
func (s *Server) handleNoteShare(w http.ResponseWriter, r *http.Request)      // POST /api/notes/{id}/share
func (s *Server) handleNoteShares(w http.ResponseWriter, r *http.Request)     // GET  /api/notes/{id}/shares
func (s *Server) handleNoteShareRevoke(w http.ResponseWriter, r *http.Request) // DELETE /api/notes/{id}/shares/{shareId}
```

- 三个 handler 都先 `u, ok := auth.UserFrom(r.Context())`（照 `tokens.go` 的写法），再 `requireMethods`。
- 创建：`doc, _, ok := s.resolveNote(w, r, u)`；`doc.Front.DeletedAt != nil` → 404 `"note not found"`；`token, link, err := s.db.CreateShareLink(r.Context(), u.ID, doc.Front.ID, store.ShareTTL)`；`path := "/s/" + token + "/"`；`writeNoteJSON(w, http.StatusCreated, shareLinkJSON{...})`，`Token` 只在此出现。
- 列表：`s.db.ListShareLinks(r.Context(), u.ID, doc.Front.ID)`，映射成 `shareItemJSON`（不含 token/path/url——明文不可恢复，这是设计决定，注释说明），`writeNoteJSON(w, http.StatusOK, struct{ Items []shareItemJSON `json:"items"` }{items})`；空列表序列化为 `{"items":[]}`（初始化 `items := make([]shareItemJSON, 0, len(links))`）。
- 撤销：`s.db.RevokeShareLink(r.Context(), u.ID, doc.Front.ID, r.PathValue("shareId"))`；`ErrNotFound` → 404 `"not found"`；成功 `w.WriteHeader(http.StatusNoContent)`。
- `shareURL`：`scheme := "http"`；`r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")` → `"https"`；`return scheme + "://" + r.Host + path`。注释写明这只是尽力而为，`path` 才是恒正确的值。

`internal/httpapi/server.go`：

```go
	mux.Handle("/api/notes/{id}/share", auth.RequireUser(http.HandlerFunc(s.handleNoteShare)))
	mux.Handle("/api/notes/{id}/shares", auth.RequireUser(http.HandlerFunc(s.handleNoteShares)))
	mux.Handle("/api/notes/{id}/shares/{shareId}", auth.RequireUser(http.HandlerFunc(s.handleNoteShareRevoke)))
```

启动清理（与删过期会话同处，`server.go:66-74` 的 `if s.db != nil {` 块内追加）：

```go
		if n, err := s.db.DeleteExpiredShareLinks(context.Background(), time.Now().UTC().Add(-24*time.Hour)); err != nil {
			log.Printf("httpapi: delete expired share links: %v", err)
		} else if n > 0 {
			log.Printf("httpapi: deleted %d expired share links", n)
		}
```

- [ ] **Step 4: 运行测试确认通过**

Run: `go test ./internal/httpapi -run TestShare -v && go test ./...`
Expected: 新测试 PASS，全套 PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/httpapi/shares.go internal/httpapi/shares_test.go internal/httpapi/server.go
git commit -m "feat(share): mint, list and revoke share links over the API"
```

---

### Task 3: 匿名 `/s/{token}/` 取页与资源

**Files:**
- Modify: `internal/httpapi/notes.go:631-685`（`resolveNote` 拆成薄包装 + 按 owner/id 显式解析的 `resolveNoteByID`）
- Modify: `internal/httpapi/artifact.go:177-263`（`handleAsset` 的取资源主体抽成 `serveNoteAsset`）
- Modify: `internal/httpapi/artifact.go:265-280`（`resolveArtifact` 改为转调 `loadArtifactNote`）
- Modify: `internal/httpapi/shares.go`（创建/列表/撤销改用 `loadArtifactNote`，去掉重复的回收站检查）
- Create: `internal/httpapi/share.go`（匿名侧三个 handler）
- Modify: `internal/httpapi/server.go:98-100`（`/n/` 三条路由之后注册 `/s/` 路由）
- Modify: `README.md:55`（「API 与 token」补一段分享链接）
- Modify: `docs/superpowers/specs/2026-12-15-note-share-link-design.md:4`（状态改「已批准」）
- Test: `internal/httpapi/share_test.go`

**Interfaces:**
- Consumes: `store.ResolveShareLink`、`store.ShareLink`（Task 1）；`shareBody`/`shareNote` 测试辅助（Task 2）；`serveArtifactPage`、`newAssetFS`、`artifactCSP`（`internal/httpapi/artifact.go`）。
- Produces:
  ```go
  func (s *Server) resolveNoteByID(w http.ResponseWriter, r *http.Request, ownerID, id string) (note.Doc, string, bool)
  func (s *Server) loadArtifactNote(w http.ResponseWriter, r *http.Request, ownerID, id string) (note.Doc, string, bool)
  func (s *Server) serveNoteAsset(w http.ResponseWriter, r *http.Request, doc note.Doc, notePath, prefix, name string)
  func (s *Server) shareLink(w http.ResponseWriter, r *http.Request) (store.ShareLink, bool)
  ```

- [ ] **Step 1: 写失败的 HTTP 测试**

`internal/httpapi/share_test.go`，`package httpapi_test`：

```go
func sharePath(token string) string { return "/s/" + token + "/" }
```

- `TestSharePageServesAnonymousPageAndAssets`（Review Focus #1 的反面：无凭据也能取全）：
  alice 建笔记 `n := e.createNote(alice, "t", "b")`；`writePageFile(e, alice, n.ID, "<html><body><img src=\"assets/pic.png\"></body></html>")`；`writeAssetFile(e, alice, n.ID, "pic.png", pngMagic)`；`writeAssetFile(e, alice, n.ID, "notes.txt", []byte("hello"))`；`sh := e.shareNote(alice, n.ID)`。
  页面：`serve(e, newRequest(e, http.MethodGet, sharePath(sh.Token)))` → 200，body 等于写进去的 HTML，头满足 `assertArtifactHeaders` 再加 `Referrer-Policy: no-referrer`。
  图片：`GET sharePath+"assets/pic.png"` → 200，body `== pngMagic`，`Content-Disposition: inline`，`Content-Type: image/png`。
  附件：`GET sharePath+"assets/notes.txt"` → 200，`Content-Disposition: attachment`。
  改页即时可见：`writePageFile` 覆盖成 `"<html>v2</html>"` 后再 GET，body 是 v2。
- `TestShareRedirectKeepsQuery`（Review Focus #2）：
  `GET "/s/"+sh.Token` → 301，`Location == sharePath(sh.Token)`；再发 `"/s/"+sh.Token+"?print=1"` → `Location == sharePath(sh.Token)+"?print=1"`。
  未知 token 的 `GET /s/sh_nope` → 404（先解析再跳转，死 token 不跳）。
  方法：`POST sharePath(sh.Token)` → 405，`Allow` 头为 `"GET, HEAD"`。
- `TestShareSubtreeDoesNotLeak`（Review Focus #3）：
  `GET sharePath+"note.md"` → 404；`GET sharePath+"assets"` → 404。
  `GET sharePath+"assets/../note.md"`：`http.ServeMux` 会先把不干净的路径 301 到 `sharePath+"note.md"`，所以断言写成"若 301 则跟随 `Location` 再断言"，最终必须 404 且 body 不含笔记正文。
  `GET sharePath+"assets/index.html"`：写一个 `assets/index.html`，断言返回它的字节（不是成品页），且 `Content-Disposition: attachment`（`.html` 不在 `inlineAssetExts` 里）。
- `TestShareDeadLinksAre404`（Review Focus #4、#5）：
  过期：`raw, link, _ := e.DB.CreateShareLink(ctx, alice.ID, n.ID, -time.Minute)`，然后页面与 `assets/pic.png` 都 404。
  撤销：`sh := e.shareNote(...)`；`DELETE /api/notes/{id}/shares/{sh.ID}`（alice，204）；页面与资源都 404。
  回收站：`sh2 := e.shareNote(...)`；`serveAs(e, alice, http.MethodDelete, "/api/notes/"+n.ID)`；页面 404，且重新 `POST .../share` → 404。
- `TestShareRouteFailsClosedOnBadBearer`（Review Focus #1）：
  `GET sharePath(sh.Token)` 带 `Authorization: Bearer nb_not-a-real-token` → 401：`withSession` 对无效 Bearer 直接拒绝，不因为 `/s/` 免登录就放行。API 侧"分享 token 不是 API 凭据"由 Task 2 的 `TestShareTokenIsNotAnAPICredential` 覆盖。

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./internal/httpapi -run TestShare -v`
Expected: FAIL —— `TestSharePageServes...` 404（`/s/` 路由还没注册）。

- [ ] **Step 3: 抽取共用解析/服务代码**

`internal/httpapi/notes.go` —— `resolveNote` 变成两行包装，原函数体移入新函数并把 `u.ID` 换成 `ownerID`（`row.UserID != ownerID`、`notePath(w, ownerID, id)`、`doc.Front.Owner != ownerID`）：

```go
func (s *Server) resolveNote(w http.ResponseWriter, r *http.Request, u auth.User) (note.Doc, string, bool) {
	return s.resolveNoteByID(w, r, u.ID, r.PathValue("id"))
}

// resolveNoteByID is resolveNote with the owner and id passed explicitly, so a
// share link (whose URL carries a token, not a note id) can resolve the note
// behind it.
func (s *Server) resolveNoteByID(w http.ResponseWriter, r *http.Request, ownerID, id string) (note.Doc, string, bool)
```

`internal/httpapi/artifact.go` —— `resolveArtifact` 保留原签名供 `/n/` 三条路由使用，改为转调新函数：

```go
func (s *Server) resolveArtifact(w http.ResponseWriter, r *http.Request, u auth.User) (note.Doc, string, bool) {
	id, ok := artifactID(w, r)
	if !ok {
		return note.Doc{}, "", false
	}
	return s.loadArtifactNote(w, r, u.ID, id)
}

// loadArtifactNote is the shared ownership check of the artifact routes: the id
// must be canonical, the note must exist, belong to ownerID, and not be in the
// trash. /n/ takes ownerID from the session, /s/ from the share link.
func (s *Server) loadArtifactNote(w http.ResponseWriter, r *http.Request, ownerID, id string) (note.Doc, string, bool) {
	if !note.ValidULID(id) || id != strings.ToUpper(id) {
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return note.Doc{}, "", false
	}
	doc, notePath, ok := s.resolveNoteByID(w, r, ownerID, id)
	if !ok {
		return note.Doc{}, "", false
	}
	if doc.Front.DeletedAt != nil {
		writeError(w, http.StatusNotFound, "not_found", "note not found")
		return note.Doc{}, "", false
	}
	return doc, notePath, true
}
```

`internal/httpapi/artifact.go` —— 把 `handleAsset` 从 `fsys, err := newAssetFS(...)` 到函数末尾的整段移入：

```go
// serveNoteAsset serves one file from the note's assets directory. prefix is the
// URL prefix before "assets/" that StripPrefix removes; name is the {name...}
// path value. /n/ and /s/ differ only in that prefix.
func (s *Server) serveNoteAsset(w http.ResponseWriter, r *http.Request, doc note.Doc, notePath, prefix, name string)
```

`handleAsset` 剩下：取用户、`requireMethods`、`artifactID`、拼 `prefix := "/n/" + id + "/assets/"`、`HasPrefix` 检查、`resolveArtifact`、`s.serveNoteAsset(w, r, doc, notePath, prefix, r.PathValue("name"))`。行为必须与现在逐字节一致（既有 `artifact_test.go` 是回归网）。

`internal/httpapi/shares.go` —— 三个 handler 的笔记解析换成 `s.loadArtifactNote(w, r, u.ID, r.PathValue("id"))`，删掉手写的 `DeletedAt` 检查。

- [ ] **Step 4: 实现匿名 handler 与路由**

`internal/httpapi/share.go`：

```go
// shareLink resolves the {token} path value. Every failure is a 404: an unknown,
// expired, revoked or disabled-owner token must look the same to the caller.
func (s *Server) shareLink(w http.ResponseWriter, r *http.Request) (store.ShareLink, bool) {
	if s.db == nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return store.ShareLink{}, false
	}
	link, err := s.db.ResolveShareLink(r.Context(), r.PathValue("token"))
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return store.ShareLink{}, false
	case err != nil:
		slog.Error("resolve share link", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return store.ShareLink{}, false
	}
	return link, true
}
```

- `handleShareRedirect`（`/s/{token}`）：`requireMethods(GET, HEAD)`；`shareLink` 先解析（死 token 直接 404，不跳到死页）；`target := "/s/" + r.PathValue("token") + "/"`，`RawQuery != ""` 时补 `"?" + RawQuery`；`http.Redirect(w, r, target, http.StatusMovedPermanently)`（与 `/n/` 一致）。
- `handleSharePage`（`/s/{token}/`）：`requireMethods`；`shareLink`；`if r.URL.Path != "/s/"+token+"/"` → 404（子树不是路由）；`doc, notePath, ok := s.loadArtifactNote(w, r, link.UserID, link.NoteID)`；`w.Header().Set("Referrer-Policy", "no-referrer")`；`s.serveArtifactPage(w, r, doc, filepath.Dir(notePath))`。
- `handleShareAsset`（`/s/{token}/assets/{name...}`）：`requireMethods`；`shareLink`；`prefix := "/s/" + token + "/assets/"`；`!strings.HasPrefix(r.URL.Path, prefix)` → 404；`loadArtifactNote`；`s.serveNoteAsset(w, r, doc, notePath, prefix, r.PathValue("name"))`。

所有 404 都走既有 JSON 错误信封（`writeError`，与 `/n/` 一致），不另做 HTML 错误页。

`internal/httpapi/server.go`（`/n/` 三条之后、HTML 段落之前）：

```go
	// Share links are capability URLs: the token in the path is the only
	// credential, so these routes deliberately sit outside auth.RequireUser.
	mux.Handle("/s/{token}", http.HandlerFunc(s.handleShareRedirect))
	mux.Handle("/s/{token}/", http.HandlerFunc(s.handleSharePage))
	mux.Handle("/s/{token}/assets/{name...}", http.HandlerFunc(s.handleShareAsset))
```

- [ ] **Step 5: 运行测试确认通过**

Run: `go test ./internal/httpapi -v && go test ./... && go vet ./...`
Expected: 全 PASS（含既有 `artifact_test.go` 的 `/n/` 回归），`go vet` 无输出。

- [ ] **Step 6: 补文档**

`README.md` 的「API 与 token」（第 55 行起）追加：

````markdown
### 临时分享链接

给单篇笔记签发 30 分钟有效的只读链接，拿到链接的人不需要账号：

```bash
# 生成（需登录或长期 token）
curl -s -b cookies.txt -X POST http://127.0.0.1:8087/api/notes/<id>/share
# → {"id":"s-...","token":"sh_...","path":"/s/<token>/","url":"http://.../s/<token>/","expiresAt":"..."}

# 任何人或程序直接取页面与图片
curl -s http://127.0.0.1:8087/s/<token>/
curl -s http://127.0.0.1:8087/s/<token>/assets/<name>
```

`GET /api/notes/{id}/shares` 列出未过期的链接（不含 token 明文，数据库只存哈希）；
`DELETE /api/notes/{id}/shares/{shareId}` 立即撤销。过期、撤销、笔记进回收站一律 404。
分享 token 不是 API 凭据，拿它调 `/api/*` 仍然 401。
````

同时把设计文档第 4 行 `状态：待批准` 改成 `状态：已批准（2026-12-15）`。

- [ ] **Step 7: 提交**

```bash
git add internal/httpapi/share.go internal/httpapi/share_test.go internal/httpapi/artifact.go \
        internal/httpapi/notes.go internal/httpapi/shares.go internal/httpapi/server.go \
        README.md docs/superpowers/specs/2026-12-15-note-share-link-design.md
git commit -m "feat(share): serve notes anonymously through /s/{token}/"
```

---

## 执行备注

- 三个任务按顺序做：Task 2 的测试依赖 Task 1 的 `ShareTTL`，Task 3 依赖 Task 2 的 `shareNote` 辅助。
- 每个任务结束后先跑 `go test ./...` 再提交，提交前 `git status` 确认没有夹带别的改动。
- 中途若要改动 `internal/httpapi/shares.go` 的响应字段，同步改 `shares_test.go` 的结构体，否则 JSON 字段拼写错误只会表现为零值。
