# Notebook Implementation Plan

> **执行状态（2026-12-14）：** T1–T13 已按本计划落地，执行中的裁定与最终实现偏差见 [设计文档附录](../specs/2026-12-14-notebook-design.md#附录实现偏差2026-12-14m1m5-落地后回填)；计划里的函数签名与错误码以代码为准。


> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 单二进制的个人笔记服务：登录、写 markdown、自动保存，服务端把 mermaid 烙成 SVG，每篇在磁盘上留一份零 JS、可 file:// 打开的 `index.html`。

**Architecture:** Go 标准库 HTTP + `embed` 前端；SQLite（`modernc.org/sqlite`，纯 Go）只存账号、会话与派生索引；真相是 `data/notes/<userID>/<ULID>/note.md` 的 front-matter + 正文，rename 是唯一提交点。渲染 worker 单 goroutine、状态存 DB、写回前比 revision。

**Tech Stack:** Go 1.22+、`modernc.org/sqlite`、`yuin/goldmark`（GFM + Footnote + goldmark-highlighting）、`alecthomas/chroma/v2`、`chromedp/headless-shell`、`oklog/ulid/v2`、`golang.org/x/crypto/argon2`、esbuild（构建期）。

**Spec:** `docs/superpowers/specs/2026-12-14-notebook-design.md`（v3）。评审记录：`docs/superpowers/specs/2026-12-14-notebook-review.md`。

## Global Constraints

- 纯 Go、无 cgo；`CGO_ENABLED=0 go build` 必须成功，产物是单个二进制。
- 监听 `127.0.0.1:8087`（flag `-addr`），默认只回环。
- 真相只有 `note.md`；DB 与 `meta.json` 都可丢弃、可 `reindex` 重建。
- 成品 HTML 零 script、零外链、CSP `default-src none; img-src self data:; style-src unsafe-inline; base-uri none; object-src none; form-action none`。
- 非 owner 一律 404，不 403。
- 错误体统一 `{"error":{"code":"...","message":"..."}}`。
- 所有时间存 UTC RFC3339；ULID 作 id。
- 单篇正文 ≤2MB、图片单文件 ≤10MB、mermaid ≤20 块。

## File Structure

```
cmd/notebook/main.go             flag 解析、装配、启动 HTTP 与 worker
internal/config/config.go        data 根目录、监听地址、chromium 路径
internal/note/note.go            front-matter 编解码
internal/note/atomic.go          临时文件 + fsync + rename（唯一提交点）
internal/note/paths.go           ULID 路径、越界校验、conflict 副本
internal/store/store.go          打开/迁移/事务
internal/store/users.go          用户与审计
internal/store/notes.go          派生索引（含渲染状态）
internal/store/sessions.go       会话
internal/auth/password.go        argon2id
internal/auth/session.go         cookie、中间件、Origin 校验
internal/httpapi/*.go            login/notes/render/assets/admin 处理器
internal/render/pipeline.go      markdown -> HTML（goldmark + chroma）
internal/render/mermaid.go       chromedp 渲染 + SVG 消毒
internal/render/worker.go        队列、CAS 写回、降级
internal/render/page.go          成品页模板与占位页
internal/backup/backup.go        backup/restore
internal/reindex/reindex.go      从目录重建索引
web/src/*.ts, web/src/note.css   esbuild 源码；web/dist 产物（提交进仓库）
```

## Review Focus

1. 中文标题、emoji、`/`、`"` 在 front-matter 与路径里的往返：标题含引号或换行时，解析回来必须逐字节等于原值，目录名仍是 ULID。
2. 两个标签页同 revision 保存：后到的必须 412，且不能覆盖，且能 fork 成新笔记。
3. 崩溃：`rename` 成功后进程被杀 → 重启后正文与 revision 正确、DB 自动补齐。
4. 带图笔记用 `file://` 打开：图片必须显示（`img-src` 不得拦）。
5. 大输入：2MB 正文、20 个 mermaid、100 张图：保存仍 <300ms，渲染不 OOM，超限返回 413 而不是 500。

---

### Task 1: 骨架、配置与健康检查

**Files:**
- Create: `go.mod`, `cmd/notebook/main.go`, `internal/config/config.go`, `internal/note/paths.go`, `internal/httpapi/router.go`
- Test: `internal/note/paths_test.go`, `internal/httpapi/router_test.go`

**Interfaces:**
- Produces: `config.Load(args []string) (Config, error)`；`Config{Addr, DataDir, ChromiumPath string}`；`note.NoteDir(dataDir, userID, id string) (string, error)`；`note.ValidULID(s string) bool`；`httpapi.New(cfg config.Config, deps Deps) http.Handler`。

- [ ] **Step 1: 写失败的测试**

```go
func TestNotePathRejectsTraversal(t *testing.T) {
    if _, err := note.NoteDir("/d", "u1", "../u2/n1"); err == nil { t.Fatal("want error") }
    p, err := note.NoteDir("/d", "u1", "01J2K3M4N5P6Q7R8S9T0V1W2X3")
    if err != nil || p != "/d/notes/u1/01J2K3M4N5P6Q7R8S9T0V1W2X3" { t.Fatalf("%s %v", p, err) }
}
func TestHealthz(t *testing.T) {
    h := httpapi.New(config.Config{DataDir: t.TempDir()}, httpapi.Deps{})
    w := httptest.NewRecorder(); h.ServeHTTP(w, httptest.NewRequest("GET", "/healthz", nil))
    if w.Code != 200 { t.Fatalf("code %d", w.Code) }
}
```

- [ ] **Step 2: 跑测试确认失败** — `go test ./internal/note ./internal/httpapi` 期望 `no required module provides package` 或未定义符号。
- [ ] **Step 3: 实现** `note.ValidULID` 用 `ulid.MustParse` 的 Parse 版本（26 字符 Crockford、大小写不敏感）；`NoteDir` 先校验 ULID 再 `filepath.Join`，并用 `filepath.Rel` 拒绝 `..`。`httpapi.New` 只注册 `/healthz` 与静态壳，返回 `200 {"ok":true}`。
- [ ] **Step 4: 跑测试确认通过** — `go test ./... `。
- [ ] **Step 5: 提交** — `git add -A && git commit -m "feat: project skeleton, config, health check"`。

### Task 2: note.md 编解码与原子写

**Files:**
- Create: `internal/note/note.go`, `internal/note/atomic.go`
- Test: `internal/note/note_test.go`, `internal/note/atomic_test.go`

**Interfaces:**
- Produces: `type Front struct{ ID, Title, Owner string; CreatedAt, UpdatedAt time.Time; Revision int; DeletedAt *time.Time }`；`type Doc struct{ Front Front; Body string }`；`Parse([]byte) (Doc, error)`；`Encode(Doc) ([]byte, error)`；`Read(path string) (Doc, error)`；`WriteAtomic(path string, d Doc) (Doc, error)`（改写 `UpdatedAt`/`Revision` 由调用方决定）；`BackupConflict(path string, now time.Time) (string, error)`。

- [ ] **Step 1: 写失败的测试**

```go
func TestRoundTripKeepsTitleVerbatim(t *testing.T) {
    in := note.Doc{Front: note.Front{ID: "01J", Title: `设计: "a/b" 🎯`, Owner: "u1", Revision: 3},
        Body: "# 你好\n\n```mermaid\ngraph LR; A-->B\n```\n"}
    b, err := note.Encode(in); if err != nil { t.Fatal(err) }
    out, err := note.Parse(b); if err != nil { t.Fatal(err) }
    if out.Front.Title != in.Front.Title || out.Body != in.Body { t.Fatalf("%q %q", out.Front.Title, out.Body) }
}
func TestWriteAtomicLeavesNoTempOnSuccess(t *testing.T) {
    d := t.TempDir(); p := filepath.Join(d, "note.md")
    if _, err := note.WriteAtomic(p, note.Doc{Front: note.Front{ID: "01J", Revision: 1}, Body: "x"}); err != nil { t.Fatal(err) }
    entries, _ := os.ReadDir(d); if len(entries) != 1 { t.Fatalf("left %d files", len(entries)) }
}
```

- [ ] **Step 2: 跑测试确认失败** — `go test ./internal/note -run RoundTrip -v` 期望 undefined。
- [ ] **Step 3: 实现** YAML front-matter 用 `gopkg.in/yaml.v3` 编解码 `Front`，`Title` 用双引号 style 强制转义（`yaml.Node` 的 `Style: yaml.DoubleQuotedStyle`），保证引号/emoji 往返无损；`Body` 去掉首尾的分隔 `---` 行。`WriteAtomic`：同目录 `os.CreateTemp` → `Write` → `f.Sync` → `f.Close` → `os.Rename` → 打开父目录 `Sync`。`BackupConflict` 复制到同目录 `note.conflict-<unix>.md`。
- [ ] **Step 4: 跑测试确认通过** — `go test ./internal/note -v`。
- [ ] **Step 5: 提交** — `git commit -am "feat(note): front-matter codec and fsync+rename atomic write"`。

### Task 3: SQLite schema、用户与 argon2id

**Files:**
- Create: `internal/store/store.go`, `internal/store/users.go`, `internal/auth/password.go`
- Test: `internal/store/users_test.go`, `internal/auth/password_test.go`

**Interfaces:**
- Produces: `store.Open(path string) (*DB, error)`；`(*DB) Migrate() error`；`type User struct{ ID, Username, Hash, Role string; Disabled bool; CreatedAt, LastLoginAt time.Time }`；`(*DB) CreateUser(ctx, u User) error`；`(*DB) UserByName(ctx, name string) (User, error)`；`(*DB) SetUserDisabled(ctx, id string, v bool) error`；`auth.HashPassword(pw string) (string, error)`；`auth.VerifyPassword(encoded, pw string) bool`。

- [ ] **Step 1: 写失败的测试**

```go
func TestHashVerifyAndTimingSafeMiss(t *testing.T) {
    h, err := auth.HashPassword("correct horse"); if err != nil { t.Fatal(err) }
    if !auth.VerifyPassword(h, "correct horse") { t.Fatal("should verify") }
    if auth.VerifyPassword(h, "wrong") { t.Fatal("must not verify") }
}
func TestCreateUserRejectsDuplicate(t *testing.T) {
    db := openTestDB(t) // store.Open(tempfile) + Migrate
    u := store.User{ID: "01J", Username: "alice", Hash: "x", Role: "user"}
    if err := db.CreateUser(context.Background(), u); err != nil { t.Fatal(err) }
    if err := db.CreateUser(context.Background(), u); err == nil { t.Fatal("want unique violation") }
}
```

- [ ] **Step 2: 跑测试确认失败** — `go test ./internal/auth ./internal/store` 期望 undefined。
- [ ] **Step 3: 实现** schema 照 spec §6（`users/sessions/notes/audit_log`），`notes.body_text` 与 `rendered_revision/render_status/render_error/render_started_at` 都要有；`PRAGMA journal_mode=WAL`、`foreign_keys=ON`、`busy_timeout=5000`。argon2id `m=64MB,t=3,p=4`，编码 `$argon2id$v=19$m=65536,t=3,p=4$salt$hash`；未知用户也必须跑一次 dummy hash 并用 `subtle.ConstantTimeCompare`。
- [ ] **Step 4: 跑测试确认通过** — `go test ./internal/auth ./internal/store -v`。
- [ ] **Step 5: 提交** — `git commit -am "feat(store): schema, users, argon2id"`。

### Task 4: 会话、登录与 CSRF

**Files:**
- Create: `internal/store/sessions.go`, `internal/auth/session.go`, `internal/httpapi/login.go`
- Test: `internal/httpapi/login_test.go`

**Interfaces:**
- Produces: `(*DB) CreateSession(ctx, userID string, ttl time.Duration) (token string, err error)`；`(*DB) SessionUser(ctx, token string) (User, error)`；`(*DB) DeleteUserSessions(ctx, userID string) error`；`auth.RequireUser(next http.Handler) http.Handler`（从 ctx 取 `auth.User`）；`auth.CheckOrigin(r *http.Request, allowedHost string) error`。

- [ ] **Step 1: 写失败的测试**

```go
func TestLoginSetsCookieAndRejectsCrossOrigin(t *testing.T) {
    h := newTestServer(t) // 建 admin + hash
    bad := httptest.NewRequest("POST", "/api/login", strings.NewReader(`{"username":"a","password":"p"}`))
    bad.Header.Set("Origin", "http://evil.example")
    if w := serve(h, bad); w.Code != 403 { t.Fatalf("cross-origin got %d, want 403", w.Code) }
    ok := httptest.NewRequest("POST", "/api/login", strings.NewReader(`{"username":"a","password":"p"}`))
    ok.Header.Set("Origin", "http://127.0.0.1:8087"); ok.Header.Set("Content-Type", "application/json")
    w := serve(h, ok); if w.Code != 204 { t.Fatalf("code %d", w.Code) }
    if !strings.Contains(w.Header().Get("Set-Cookie"), "HttpOnly") { t.Fatal("cookie flags") }
}
```

- [ ] **Step 2: 跑测试确认失败** — `go test ./internal/httpapi -run Login -v` 期望 404/未定义。
- [ ] **Step 3: 实现** session token = 32 字节随机、base64url；库里存 `sha256(token)`；cookie `nb_session`，`HttpOnly, SameSite=Lax, Path=/, Max-Age=604800`。所有非 GET 先 `CheckOrigin`：Origin 缺失退回 Referer，必须等于 `http://127.0.0.1:8087` 或 `http://localhost:8087`，并校验 `Host`。登录失败按用户名与 IP 双桶限速（内存，5 次/5 分钟），未知用户跑 dummy hash。
- [ ] **Step 4: 跑测试确认通过** — `go test ./internal/httpapi -v`。
- [ ] **Step 5: 提交** — `git commit -am "feat(auth): sessions, login, origin check"`。

### Task 5: 笔记 CRUD、412 与 fork

**Files:**
- Create: `internal/store/notes.go`, `internal/httpapi/notes.go`
- Test: `internal/httpapi/notes_test.go`, `internal/note/conflict_test.go`

**Interfaces:**
- Produces: `(*DB) UpsertNote(ctx, n Note) error`；`(*DB) NoteByID(ctx, id string) (Note, error)`；`(*DB) ListNotes(ctx, userID, q string, limit int) ([]Note, error)`；`(*DB) SoftDelete(ctx, id string) error`；`(*DB) Restore(ctx, id string) error`；handlers: `POST /api/notes`、`GET /api/notes`、`GET /api/notes/{id}`、`PUT /api/notes/{id}`、`DELETE /api/notes/{id}`、`POST /api/notes/{id}/restore`、`POST /api/notes/{id}/fork`。

- [ ] **Step 1: 写失败的测试**

```go
func TestSaveRejectsStaleRevisionAndForceKeepsConflictCopy(t *testing.T) {
    s, id := newNote(t, "rev-1")
    if w := putNote(s, id, 1, "rev-2"); w.Code != 200 { t.Fatalf("first save %d", w.Code) }
    w := putNote(s, id, 1, "rev-3")
    if w.Code != 412 { t.Fatalf("stale save got %d, want 412", w.Code) }
    if !strings.Contains(w.Body.String(), "currentRevision") { t.Fatal("body must carry currentRevision") }
    if w := putForce(s, id, "rev-4"); w.Code != 200 { t.Fatal("force should win") }
    if n := countConflictCopies(t, id); n != 1 { t.Fatalf("conflict copies = %d", n) }
}
```

- [ ] **Step 2: 跑测试确认失败** — `go test ./internal/httpapi -run Save -v`。
- [ ] **Step 3: 实现** PUT 流程：读 `note.md` → 比 `If-Match`（引号 ETag；`*` 表示强制）→ 拼新 front-matter（`revision+1`、`updatedAt=now`）→ `WriteAtomic` → 异步 `UpsertNote` + `Enqueue`。冲突先 `BackupConflict` 再写。`fork` 复制 `note.md` 到新 ULID、标题加 "（副本）"。列表按 `updated_at DESC`，`q` 用 `title LIKE ? OR body_text LIKE ?`。
- [ ] **Step 4: 跑测试确认通过** — `go test ./internal/httpapi ./internal/note -v`。
- [ ] **Step 5: 提交** — `git commit -am "feat(notes): CRUD with 412 conflict handling and fork"`。

### Task 6: 渲染管线 A —— markdown 到 HTML 与占位页

**Files:**
- Create: `internal/render/pipeline.go`, `internal/render/page.go`
- Test: `internal/render/pipeline_test.go`

**Interfaces:**
- Produces: `render.Markdown(src []byte) (html string, mermaid []string, err error)`；`render.Page(html string, css []byte, title string) []byte`；`render.Placeholder(title string) []byte`。

- [ ] **Step 1: 写失败的测试**

```go
func TestRawHTMLDroppedAndFootnoteWorks(t *testing.T) {
    h, _, _ := render.Markdown([]byte("<script>alert(1)</script>\n\n脚注[^1]\n\n[^1]: 内容\n"))
    if strings.Contains(h, "<script") { t.Fatal("raw html must not survive") }
    if !strings.Contains(h, "footnote") { t.Fatal("footnote extension missing") }
}
func TestMermaidExtractedNotHighlighted(t *testing.T) {
    _, mm, _ := render.Markdown([]byte("```mermaid\ngraph LR; A-->B\n```\n"))
    if len(mm) != 1 || !strings.Contains(mm[0], "graph LR") { t.Fatalf("%v", mm) }
}
```

- [ ] **Step 2: 跑测试确认失败** — `go test ./internal/render -v`。
- [ ] **Step 3: 实现** goldmark 用 `extension.GFM` + `extension.Footnote`；highlighter 用 goldmark-highlighting（`WithClasses(true)`，`chromahtml.WithClasses(true)`），自定义 `chromahtml.Highlighter` 在 `language-mermaid` 时原样返回并在 AST 后处理里抽出源码。**不要**用 `html.WithUnsafe()`。`Page` 输出 doctype + 内联 CSS + meta CSP（无 script-src）。
- [ ] **Step 4: 跑测试确认通过** — `go test ./internal/render -v`。
- [ ] **Step 5: 提交** — `git commit -am "feat(render): markdown pipeline with footnotes and mermaid extraction"`。

### Task 7: 渲染管线 B —— mermaid 经 chromedp + SVG 消毒

**Files:**
- Create: `internal/render/mermaid.go`, `internal/render/sanitize.go`
- Test: `internal/render/sanitize_test.go`, `internal/render/mermaid_test.go`（`//go:build chromium`）

**Interfaces:**
- Produces: `type MermaidRenderer interface{ RenderAll(ctx context.Context, srcs []string) ([]string, error) }`；`render.NewChromedpRenderer(execPath string) MermaidRenderer`；`render.SanitizeSVG(svg string) (string, error)`。

- [ ] **Step 1: 写失败的测试**

```go
func TestSanitizeSVGStripsScriptsAndForeignObject(t *testing.T) {
    bad := `<svg xmlns="http://www.w3.org/2000/svg"><foreignObject><img src=x onerror="alert(1)"></foreignObject><a href="javascript:alert(1)">x</a><path d="M0 0"/></svg>`
    out, err := render.SanitizeSVG(bad); if err != nil { t.Fatal(err) }
    for _, forbidden := range []string{"foreignObject", "onerror", "javascript:"} {
        if strings.Contains(out, forbidden) { t.Fatalf("%q survived: %s", forbidden, out) }
    }
    if !strings.Contains(out, "<path") { t.Fatal("allowed elements must survive") }
}
```

- [ ] **Step 2: 跑测试确认失败** — `go test ./internal/render -run Sanitize -v`。
- [ ] **Step 3: 实现** 消毒用白名单（`svg,g,path,rect,circle,ellipse,line,polyline,polygon,text,tspan,marker,defs,style,class,id,transform,d,fill,stroke,viewBox`），属性名以 `on` 开头一律丢、`href` 只允许 `#` 开头。chromedp：`ExecPath` 指到**文件**；每次 `os.MkdirTemp` 建 profile 并 `--user-data-dir` 指过去、结束 `RemoveAll`；`--host-resolver-rules="MAP * ~NOTFOUND"`、`--no-proxy-server`、`--disable-background-networking`；超时 `context.WithTimeout(10s)` 后 `Kill` 进程。
- [ ] **Step 4: 跑测试确认通过** — `go test ./internal/render -v`；有 chromium 时 `go test -tags chromium ./internal/render -run Mermaid`。
- [ ] **Step 5: 提交** — `git commit -am "feat(render): sandboxed mermaid rendering with svg sanitizer"`。

### Task 8: 渲染 worker —— 队列、CAS 与降级

**Files:**
- Create: `internal/render/worker.go`
- Test: `internal/render/worker_test.go`

**Interfaces:**
- Consumes: `store.NextQueued`, `note.Read`, `note.WriteAtomic`, `render.Markdown`, `render.Page`。
- Produces: `type Job struct{ NoteID, UserID string; Revision int }`；`type Queue interface{ Enqueue(Job); Retry(noteID string) error }`；`render.NewWorker(db *store.DB, mm MermaidRenderer, notesDir string) *Worker`；`(*Worker) Run(ctx context.Context)`；`(*Worker) Enqueue(Job)`。

- [ ] **Step 1: 写失败的测试**

```go
func TestWorkerDropsStaleRenderAndRequeues(t *testing.T) {
    f := newFakeEnv(t)            // 内存 DB + 假 mermaid + 临时目录
    w := f.worker()
    f.save(t, "n1", 1, "v1")      // 入队 rev1
    f.blockMermaid(true)          // 渲染卡住
    w.Enqueue(render.Job{NoteID: "n1", UserID: "u1", Revision: 1})
    go w.Run(context.Background())
    f.save(t, "n1", 2, "v2")      // 渲染期间保存 rev2
    f.blockMermaid(false); f.waitIdle()
    body, _ := os.ReadFile(f.indexPath("n1"))
    if !strings.Contains(string(body), "v2") { t.Fatal("stale render overwrote newer content") }
    if got := f.status("n1"); got != "ready" { t.Fatalf("status %s", got) }
}
```

- [ ] **Step 2: 跑测试确认失败** — `go test ./internal/render -run Worker -v`。
- [ ] **Step 3: 实现** `Run` 从 DB 取 `queued`（`ORDER BY updated_at LIMIT 1`），置 `rendering` + `render_started_at`；渲染 → 写前重读 `note.md` 的 revision，不等则把状态置回 `queued` 并继续；相等则 `WriteAtomic`（`temp+fsync+rename`）写 `index.html`，更新 `rendered_revision`，`render_status = ready | queued`。启动时 `ResetRendering()`。整页失败保留旧文件置 `failed`；单图失败只退化该图。
- [ ] **Step 4: 跑测试确认通过** — `go test ./internal/render -run Worker -v`。
- [ ] **Step 5: 提交** — `git commit -am "feat(render): db-backed worker with CAS write-back"`。

### Task 9: 成品路由与鉴权

**Files:**
- Create: `internal/httpapi/artifact.go`
- Test: `internal/httpapi/artifact_test.go`

**Interfaces:**
- Produces: `GET /n/{id}/`（`http.ServeFile`）、`GET /n/{id}/assets/{name}`、`/n/{id}` 301。

- [ ] **Step 1: 写失败的测试**

```go
func TestArtifactRequiresOwnerAndTrailingSlash(t *testing.T) {
    s := newServerWithTwoUsers(t) // alice 的笔记 n1，bob 已登录
    if w := serveAs(s, bob, "GET", "/n/n1/"); w.Code != 404 { t.Fatalf("cross-user got %d", w.Code) }
    if w := serveAs(s, alice, "GET", "/n/n1"); w.Code != 301 { t.Fatalf("no-slash got %d", w.Code) }
    if w := serveAs(s, alice, "GET", "/n/n1/"); w.Code != 200 { t.Fatalf("owner got %d", w.Code) }
}
```

- [ ] **Step 2: 跑测试确认失败** — `go test ./internal/httpapi -run Artifact -v`。
- [ ] **Step 3: 实现** 路由注册 `/n/{id}/` 与 `/n/{id}/assets/`；处理器先 `RequireUser`，再比对 `note.owner`，不符 404。assets 用 `http.FileServer(http.Dir(assetsDir))` 并加 `X-Content-Type-Options: nosniff`。
- [ ] **Step 4: 跑测试确认通过** — `go test ./internal/httpapi -run Artifact -v`。
- [ ] **Step 5: 提交** — `git commit -am "feat(http): owner-only artifact routes with trailing-slash redirect"`。

### Task 10: 资产上传与删除、恢复

**Files:**
- Create: `internal/httpapi/assets.go`
- Test: `internal/httpapi/assets_test.go`

**Interfaces:**
- Produces: `POST /api/notes/{id}/assets` → `{"markdown":"![](assets/ab12...-photo.webp)","url":...}`；`DELETE /api/notes/{id}`；`POST /api/notes/{id}/restore`。

- [ ] **Step 1: 写失败的测试**

```go
func TestUploadSniffsTypeAndRejectsSvg(t *testing.T) {
    s := newNoteServer(t)
    if w := upload(s, "x.png", []byte("<svg onload=alert(1)>")); w.Code != 415 { t.Fatalf("svg got %d", w.Code) }
    w := upload(s, "../../evil.png", pngBytes)
    if w.Code != 200 { t.Fatalf("png got %d", w.Code) }
    if strings.Contains(w.Body.String(), "..") { t.Fatal("slug kept traversal") }
}
```

- [ ] **Step 2: 跑测试确认失败** — `go test ./internal/httpapi -run Upload -v`。
- [ ] **Step 3: 实现** `io.LimitReader` 10MB；`http.DetectContentType` 嗅探，只放行 image/png|jpeg|webp|gif；文件名 `<sha256 前 16>-<slug>.<ext>`，slug 取 `filepath.Base(原文件名)` 后只留 `[a-z0-9-]`；删除改写 front-matter 的 `deletedAt` 并把目录移到 `data/trash/<uid>/<id>/`；恢复反向移动，目标存在返回 409。
- [ ] **Step 4: 跑测试确认通过** — `go test ./internal/httpapi -run "Upload|Trash" -v`。
- [ ] **Step 5: 提交** — `git commit -am "feat(http): asset upload and soft delete with restore"`。


### Task 10b: 管理与预览端点

**Files:**
- Create: `internal/httpapi/admin.go`, `internal/httpapi/preview.go`
- Test: `internal/httpapi/admin_test.go`, `internal/httpapi/preview_test.go`

**Interfaces:**
- Produces: `GET/POST /api/admin/users`、`PATCH /api/admin/users/{id}`、`GET /api/audit`、`POST /api/preview`；`auth.RequireAdmin(next http.Handler) http.Handler`；`store.AppendAudit(ctx, actorID, action, targetID string) error`。

- [ ] **Step 1: 写失败的测试**

```go
func TestAdminRoutesRejectNonAdminAndAuditReset(t *testing.T) {
    s := newServerWithRoles(t) // alice=user, root=admin
    if w := serveAs(s, alice, "GET", "/api/admin/users"); w.Code != 403 { t.Fatalf("non-admin got %d", w.Code) }
    w := serveAs(s, root, "PATCH", "/api/admin/users/"+aliceID, `{"resetPassword":true}`)
    if w.Code != 200 { t.Fatalf("reset got %d", w.Code) }
    if n := countAudit(s, "reset_password"); n != 1 { t.Fatalf("audit rows = %d", n) }
}
func TestPreviewCapsBodySize(t *testing.T) {
    if w := serveAs(s, alice, "POST", "/api/preview", strings.Repeat("a", 3<<20)); w.Code != 413 {
        t.Fatalf("oversize preview got %d", w.Code)
    }
}
```

- [ ] **Step 2: 跑测试确认失败** — `go test ./internal/httpapi -run "Admin|Preview" -v`。
- [ ] **Step 3: 实现** 管理员建号返回一次性 `tempPassword` 并写审计；`resetPassword` 生成新临时密码、删该用户全部 session、写 `reset_password` 审计；停用同样删 session。`/api/preview` 要求登录、正文 ≤256KB（超限 413）、每用户 5 req/s（内存令牌桶，超限 429），返回 `{"html":...}`。
- [ ] **Step 4: 跑测试确认通过** — `go test ./internal/httpapi -run "Admin|Preview" -v`。
- [ ] **Step 5: 提交** — `git commit -am "feat(http): admin endpoints and preview with limits"`。

### Task 11: reindex、备份与恢复

**Files:**
- Create: `internal/reindex/reindex.go`, `internal/backup/backup.go`, `cmd/notebook/main.go`（子命令）
- Test: `internal/reindex/reindex_test.go`, `internal/backup/backup_test.go`

**Interfaces:**
- Produces: `reindex.Run(ctx context.Context, dataDir string, db *store.DB) (Stats, error)`；`backup.Create(ctx, cfg config.Config) (Snapshot, error)`；`backup.Restore(ctx, cfg config.Config, snapshot string) error`。CLI：`notebook reindex [--dry-run]`、`notebook backup [--now]`、`notebook restore <path>`、`notebook render --stale`、`notebook purge --older-than N`。

- [ ] **Step 1: 写失败的测试**

```go
func TestReindexRebuildsFromFrontMatterAndSkipsTrash(t *testing.T) {
    d, db := seedNotes(t)               // 2 篇活跃 + 1 篇在 trash
    if err := db.ExecRaw("DELETE FROM notes").Error(); err != nil { t.Fatal(err) }
    st, err := reindex.Run(context.Background(), d, db); if err != nil { t.Fatal(err) }
    if st.Notes != 2 { t.Fatalf("reindexed %d notes, want 2", st.Notes) }
    if got := db.CountNotesWithDeleted(); got != 1 { t.Fatalf("trash = %d", got) }
}
```

- [ ] **Step 2: 跑测试确认失败** — `go test ./internal/reindex -v`。
- [ ] **Step 3: 实现** reindex 扫 `data/notes/*/*/note.md` 与 `data/trash/*/*/note.md`，以 front-matter 为准 upsert，`deletedAt != null` 的进 trash 分组；正文取 `Body` 写 `body_text`（去 markdown 标记的纯文本，可用 goldmark AST 抽取）。backup：`VACUUM INTO` + `tar.zst` 到 `data/backups/<date>` + 可选 `rsync` 到 `-offsite`；restore 先把当前 `data/` 改名 `data.bak-<ts>` 再解包 + reindex。
- [ ] **Step 4: 跑测试确认通过** — `go test ./internal/reindex ./internal/backup -v`；再手动跑一次 `notebook backup --now` 与 `notebook restore`。
- [ ] **Step 5: 提交** — `git commit -am "feat: reindex, backup and restore"`。

### Task 12: 前端壳（按 frontend-design 的产出实现）

**Files:**
- Create: `web/src/app.ts`, `web/src/editor.ts`, `web/src/note.css`, `web/build.mjs`, `internal/httpapi/ui.go`
- Test: `internal/httpapi/ui_test.go`

**Interfaces:**
- Consumes: 所有 `/api/*`（见 spec §7 API 表）。
- Produces: `GET /login`、`GET /`、`GET /edit/{id}`、`GET /trash`、`GET /admin/users` 的 HTML 壳；`web/dist/app.js`、`app.css`。

- [ ] **Step 1: 写失败的测试**

```go
func TestPagesRequireLogin(t *testing.T) {
    s := newServer(t)
    for _, path := range []string{"/", "/edit/01J"} {
        if w := serve(s, "GET", path); w.Code != 303 { t.Fatalf("%s got %d", path, w.Code) }
    }
    if w := serve(s, "GET", "/login"); w.Code != 200 { t.Fatalf("login page %d", w.Code) }
}
```

- [ ] **Step 2: 跑测试确认失败** — `go test ./internal/httpapi -run Pages -v`。
- [ ] **Step 3: 实现** 视觉与排版全部以 `docs/superpowers/specs/2026-12-14-notebook-frontend-design.md` 为准（token、字体栈、断点、暗色）。编辑器：CodeMirror 6 + 800ms 防抖保存 + ⌘S；预览 `POST /api/preview` 结果写入 `iframe sandbox`（`srcdoc`，不含 script）；412 时横幅 + localStorage 草稿 + 覆盖/另存副本两个按钮。esbuild 产物提交进仓库，`//go:embed web/dist`。
- [ ] **Step 4: 跑测试确认通过** — `go test ./internal/httpapi -run Pages -v`，`node web/build.mjs`，浏览器手验三处页面。
- [ ] **Step 5: 提交** — `git commit -am "feat(web): editor shell per frontend design"`。

### Task 13: 部署与冒烟

**Files:**
- Create: `deploy/notebook.service`, `deploy/notebook-backup.service`, `deploy/notebook-backup.timer`, `deploy/README.md`
- Test: `scripts/smoke.sh`

- [ ] **Step 1: 写冒烟脚本（先失败）** — `scripts/smoke.sh`：`curl -fsS http://127.0.0.1:8087/healthz`，登录拿 cookie，建笔记，`PUT` 带正文含 mermaid，轮询 `/n/{id}/` 直到 200 且含 `<svg`，`file://` 打开带图笔记断言图片可加载（用 `chromium --headless --dump-dom`）。
- [ ] **Step 2: 跑脚本确认失败** — 本机没起服务，期望 connection refused。
- [ ] **Step 3: 实现** systemd user unit（`Restart=always`、`Environment=NODE_ENV` 不需要）；部署文档写清：拷 `chrome-headless-shell` 整目录到 `/opt/notebook/chrome`（含 `icudtl.dat`）、`chmod -R a+rX`、`--user-data-dir` 指 `/home/ubuntu/.cache/notebook-chrome`、`loginctl enable-linger`、`ssh -L 8087:127.0.0.1:8087`。
- [ ] **Step 4: 跑脚本确认通过** — 在 rocai_server 上跑 `scripts/smoke.sh`，输出全绿。
- [ ] **Step 5: 提交** — `git commit -am "chore: deploy units and smoke script"`。

---

## 交付顺序与依赖

T1 → T2 → T3 → T4 → T5 是严格串行（每一步的接口被下一步消费）。T6 可与 T5 并行；T7 依赖 T6 的 `MermaidRenderer` 接口；T8 依赖 T6/T7/T5；T9/T10 依赖 T5；T11 依赖 T2/T3；T10b 依赖 T4；T12 依赖 T5/T10b 与前端设计文档；T13 最后。

## 自审记录

- spec §7 API 表 20 个端点 → T4（login/logout/me/password）、T5（notes CRUD + fork）、T9（artifact）、T10（assets/delete/restore + admin 除外）覆盖；`/api/admin/*` 与 `/api/audit` 在 T10 的 admin 子步骤里，若拆出来需新增任务。
- spec §12 的 5 条集成测试 → T5（412/fork）、T8（CAS）、T11（reindex/backup）、T9（鉴权）；`file://` 带图在 T13 冒烟里。
- 已知未覆盖：`/api/preview` 的限流与 413 在 T12 里没有专门测试，实现时补一条。
