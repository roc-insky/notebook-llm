# 笔记文件上传与附件链接 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 在笔记编辑器里支持上传可配置类型、可配置大小上限（最高 100 MiB）的附件，并在光标处插入 `[原文件名](assets/<hash>-<slug><ext>)` 链接；管理员在 `/admin/uploads` 改配置立即生效。

**Architecture:** 扩展现有 `assets` 管线：新增纯逻辑包 `internal/upload` 负责策略归一化/校验/编解码与链接 Markdown；策略存 `notebook.db` 的新 `settings` 表（schema v7）；上传接口先嗅探 4 种图片，否则按扩展名白名单放行；编辑器与预览只做前端接入。

**Tech Stack:** Go 1.22（单二进制、标准库、SQLite `modernc.org/sqlite`）、`html/template`、CodeMirror 6、原生 TS 模块（`node --test`，Node ≥ 22.18）、esbuild（`web/dist` 提交）。

**Spec:** `docs/superpowers/specs/2026-12-24-note-file-attachments-design.md`

## Global Constraints

- 默认扩展名（顺序固定）：`pdf doc docx xls xlsx ppt pptx csv txt md zip rar 7z tar gz mp3 wav m4a mp4 mov webm`。
- 默认与硬上限 `100 << 20` 字节；可配上限为 1–100 的整数 MB（`1 << 20` 的整数倍）。
- 4 种图片（PNG/JPEG/WebP/GIF）由内容嗅探判定，始终可传，不受扩展名列表影响；扩展名列表可为空（= 关闭附件上传）。
- 存储名沿用 `sha256[:16]-slug<ext>`；附件与图片共用笔记的 `assets/`；不新建 `attachments/` 目录或接口。
- 上传响应在现有 `{name, markdown, url, sizeBytes, type}` 上新增 `filename`、`linkMarkdown`；`linkMarkdown = "[" + 转义(原文件名basename) + "](assets/<name>)"`，转义字符：`\`、`[`、`]`（前加 `\`）。图片 `markdown` 仍为 `![](assets/<name>)`；非图片 `markdown` 等于 `linkMarkdown`。
- 失败码：列表外/无后缀 → `415 unsupported_file_type`；超大小 → `413 asset_too_large`（请求体与文件都以当前上限裁决）。
- `settings` 表：`CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT NOT NULL)`，键 `"upload"`，值 `{"extensions":[...],"maxBytes":...}`；行缺失/损坏回退默认策略并记日志；每次上传与管理页渲染现读，不缓存。
- 资产响应规则不变：只对 4 种图片与 PDF 发 `inline`，其余 `Content-Disposition: attachment` + `X-Content-Type-Options: nosniff`。
- 管理页非管理员一律 404；CSP 是 nonce 白名单，不写内联 `style`/`onclick`。
- 不新增 Go/npm 依赖；`web/dist` 是提交产物，改 `web/src` 后必须 `cd web && node build.mjs` 并一并提交。
- 测试命令：`go test ./...`；`cd web && npm test`。

## Review Focus

- 请求体超过 `maxBytes + 1 MiB` 时 `MaxBytesReader` 在 multipart 解析阶段就触发：必须仍返回 413 `asset_too_large`，不能变成 400 `invalid_multipart` 或 500。由 Task 4 的 `TestUploadOversizeRequestBodyReturns413` 钉住。
- 文件名带 `[]`、`\`、Windows 路径或 `../` 时：链接文字正确转义，`filename` 只留 basename，存储名仍是安全 slug。由 Task 1 的 `TestLinkMarkdown`/`TestBaseName` 与 Task 4 的 `TestUploadFilenameStripsPath` 钉住。
- 管理员把 `html` 等主动加进允许列表：上传成功但必须以下载 + `nosniff` 提供，绝不在同源内联。由 Task 4 的 `TestUploadAttachmentServedAsDownload` 钉住。
- 扩展名列表为空：附件上传关闭并明确提示，但图片粘贴/拖入/上传仍可用。由 Task 1 的 `TestParseFormAllowsEmptyExtensions`、Task 5 的 `TestEditorPageWithEmptyUploadPolicy`、Task 6 的 `TestClassifyAttachmentsEmptyPolicy`、Task 4 的 `TestUploadImageIgnoresExtensionPolicy` 钉住。
- 数据库中的策略行被写坏或列被手动清空：上传与管理页都要回退默认值而不是 500。由 Task 3 的 `TestAdminUploadsFallsBackOnCorruptSetting` 与 Task 4 的 `TestUploadFallsBackOnCorruptPolicy` 钉住。

---

### Task 1: `internal/upload` 策略与链接 Markdown 纯逻辑

**Files:**
- Create: `internal/upload/upload.go`
- Test: `internal/upload/upload_test.go`

**Interfaces:**
- Consumes: 无（只用标准库）
- Produces:
  - `const SettingKey = "upload"`
  - `const DefaultMaxBytes int64 = 100 << 20`
  - `type Policy struct { Extensions []string `json:"extensions"`; MaxBytes int64 `json:"maxBytes"` }`
  - `var ErrExtensions, ErrMaxBytes, ErrPolicyJSON error`
  - `func DefaultPolicy() Policy`
  - `func ParseForm(extText, maxMBText string) (Policy, error)`
  - `func (p Policy) Validate() error`（扩展名必须已归一化且匹配 `^[a-z0-9]{1,10}$`；`MaxBytes` 必须是 1–100 MiB 且为 MiB 整数倍）
  - `func (p Policy) ExtensionsText() string`（`", "` 连接）
  - `func (p Policy) Accept() string`（每个扩展名前加点，`,` 连接）
  - `func (p Policy) MaxMB() int`
  - `func (p Policy) Allows(ext string) bool`（`ext` 自动去前导 `.` 并转小写）
  - `func Encode(p Policy) (string, error)`
  - `func Decode(raw string) (Policy, error)`（归一化 + `Validate`，任何错误都包 `ErrPolicyJSON`）
  - `func FileExt(name string) string`（最后一个 `.` 之后的小写后缀，无后缀/仅开头点返回 `""`）
  - `func BaseName(name string) string`（按 `/` 和 `\` 取最后一段）
  - `func LinkMarkdown(filename, storedName string) string`

- [ ] **Step 1: 写失败测试**

```go
package upload

import (
	"errors"
	"reflect"
	"testing"
)

func TestDefaultPolicy(t *testing.T) {
	p := DefaultPolicy()
	want := []string{"pdf", "doc", "docx", "xls", "xlsx", "ppt", "pptx", "csv", "txt", "md",
		"zip", "rar", "7z", "tar", "gz", "mp3", "wav", "m4a", "mp4", "mov", "webm"}
	if !reflect.DeepEqual(p.Extensions, want) {
		t.Fatalf("extensions = %v, want %v", p.Extensions, want)
	}
	if p.MaxBytes != 100<<20 || p.MaxMB() != 100 {
		t.Fatalf("max = %d / %d, want 100 MiB", p.MaxBytes, p.MaxMB())
	}
	if p.ExtensionsText() != "pdf, doc, docx, xls, xlsx, ppt, pptx, csv, txt, md, zip, rar, 7z, tar, gz, mp3, wav, m4a, mp4, mov, webm" {
		t.Fatalf("extensions text = %q", p.ExtensionsText())
	}
	if p.Accept() != ".pdf,.doc,.docx,.xls,.xlsx,.ppt,.pptx,.csv,.txt,.md,.zip,.rar,.7z,.tar,.gz,.mp3,.wav,.m4a,.mp4,.mov,.webm" {
		t.Fatalf("accept = %q", p.Accept())
	}
}

func TestParseFormNormalizesExtensions(t *testing.T) {
	p, err := ParseForm(".PDF, doc\nDoc\txlsx,,..", "1")
	if err != nil {
		t.Fatalf("ParseForm: %v", err)
	}
	if want := []string{"pdf", "doc", "xlsx"}; !reflect.DeepEqual(p.Extensions, want) {
		t.Fatalf("extensions = %v, want %v", p.Extensions, want)
	}
	if p.MaxBytes != 1<<20 {
		t.Fatalf("maxBytes = %d, want 1 MiB", p.MaxBytes)
	}
}

func TestParseFormAllowsEmptyExtensions(t *testing.T) {
	p, err := ParseForm("  \n ", "100")
	if err != nil {
		t.Fatalf("ParseForm: %v", err)
	}
	if len(p.Extensions) != 0 || p.MaxBytes != 100<<20 {
		t.Fatalf("policy = %+v, want empty extensions and 100 MiB", p)
	}
}

func TestParseFormRejectsBadExtension(t *testing.T) {
	for _, in := range []string{"pdf, ..doc", "pdf, abcdefghijk", "pdf, exe/", "pdf, 文档"} {
		if _, err := ParseForm(in, "10"); !errors.Is(err, ErrExtensions) {
			t.Fatalf("ParseForm(%q) err = %v, want ErrExtensions", in, err)
		}
	}
}

func TestParseFormAcceptsTenCharExtension(t *testing.T) {
	if _, err := ParseForm("abcdefghij", "10"); err != nil {
		t.Fatalf("10-char extension rejected: %v", err)
	}
}

func TestParseFormRejectsBadMax(t *testing.T) {
	for _, in := range []string{"0", "101", "1.5", "abc", "-1", ""} {
		if _, err := ParseForm("pdf", in); !errors.Is(err, ErrMaxBytes) {
			t.Fatalf("ParseForm(max=%q) err = %v, want ErrMaxBytes", in, err)
		}
	}
	for _, in := range []string{"1", "100", " 42 "} {
		if _, err := ParseForm("pdf", in); err != nil {
			t.Fatalf("ParseForm(max=%q): %v", in, err)
		}
	}
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	in := Policy{Extensions: []string{"pdf", "zip"}, MaxBytes: 1 << 20}
	raw, err := Encode(in)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	out, err := Decode(raw)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if !reflect.DeepEqual(out, in) {
		t.Fatalf("round trip = %+v, want %+v", out, in)
	}
	// 解码时也归一化大写扩展名。
	out, err = Decode(`{"extensions":["PDF"],"maxBytes":1048576}`)
	if err != nil || !reflect.DeepEqual(out.Extensions, []string{"pdf"}) {
		t.Fatalf("Decode uppercase = %+v, %v", out, err)
	}
}

func TestDecodeRejectsBadJSON(t *testing.T) {
	for _, raw := range []string{
		"not json",
		`{"extensions":["pdf"],"maxBytes":0}`,
		`{"extensions":["pdf"],"maxBytes":1048577}`,
		`{"extensions":["pdf"],"maxBytes":201326592}`,
		`{"extensions":["..doc"],"maxBytes":1048576}`,
	} {
		if _, err := Decode(raw); !errors.Is(err, ErrPolicyJSON) {
			t.Fatalf("Decode(%q) err = %v, want ErrPolicyJSON", raw, err)
		}
	}
}

func TestAllows(t *testing.T) {
	p := Policy{Extensions: []string{"pdf", "doc"}, MaxBytes: 1 << 20}
	if !p.Allows("PDF") || !p.Allows(".doc") || p.Allows("exe") || p.Allows("") {
		t.Fatalf("Allows behaviour wrong for policy %+v", p)
	}
}

func TestFileExt(t *testing.T) {
	cases := map[string]string{
		"季度报告.PDF":   "pdf",
		"archive.tar.gz": "gz",
		"README":         "",
		".bashrc":        "",
		"a.":             "",
		"x/报告.docx":     "docx",
	}
	for name, want := range cases {
		if got := FileExt(name); got != want {
			t.Fatalf("FileExt(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestBaseName(t *testing.T) {
	cases := map[string]string{
		`C:\fakepath\季度报告.pdf`: "季度报告.pdf",
		"../../evil.png":      "evil.png",
		"plain.txt":           "plain.txt",
		"":                    "",
	}
	for name, want := range cases {
		if got := BaseName(name); got != want {
			t.Fatalf("BaseName(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestLinkMarkdown(t *testing.T) {
	got := LinkMarkdown(`季度[1]\报告.pdf`, "3f2a9c-季度.pdf")
	want := `[季度\[1\]\\报告.pdf](assets/3f2a9c-季度.pdf)`
	if got != want {
		t.Fatalf("LinkMarkdown = %q, want %q", got, want)
	}
}
```

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./internal/upload`
Expected: 编译失败（包内函数未定义）。

- [ ] **Step 3: 实现 `internal/upload/upload.go`**

签名照 Interfaces。实现要点：
- 扩展名解析：按 `[\s,]+` 切分，每段 `strings.TrimPrefix(strings.TrimSpace(s), ".")`、`strings.ToLower`，空段跳过；不匹配 `^[a-z0-9]{1,10}$` 返回 `ErrExtensions`；保序去重。`Validate` 对 `Policy.Extensions` 直接做同样字符检查（不转小写，要求已归一化）。
- `ParseForm`：`maxMBText` 去空白后 `strconv.Atoi`，必须是 1–100 的整数，否则 `ErrMaxBytes`；`MaxBytes = int64(mb) << 20`。
- `Decode`：`json.Unmarshal` 失败或 `Validate` 失败都返回 `fmt.Errorf("%w: ...", ErrPolicyJSON, ...)`；解码前把扩展名按解析规则归一化，越界/非整数 MiB 的上限由 `Validate` 拒绝。
- `FileExt`：`i := strings.LastIndex(name, ".")`；`i <= 0 || i == len(name)-1` 返回 `""`；否则返回 `strings.ToLower(name[i+1:])`。
- `BaseName`：把 `\` 换成 `/` 后取最后一段。
- `LinkMarkdown`：对 `filename` 用 `strings.NewReplacer(`\`, `\\`, `[`, `\[`, `]`, `\]`)` 转义，再拼 `[escaped](assets/<storedName>)`。

- [ ] **Step 4: 运行测试确认通过**

Run: `go test ./internal/upload`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/upload
git commit -m "feat: add upload policy and attachment link helpers"
```

---

### Task 2: `settings` 表与 v7 迁移

**Files:**
- Modify: `internal/store/store.go`（`schemaVersion = 6` → `7`，`migrations` 末尾追加 v7）
- Create: `internal/store/settings.go`
- Test: `internal/store/settings_test.go`
- Modify: `internal/store/users_test.go`（两处 `want 6` → `7`）、`internal/store/api_tokens_test.go`（`want 6` → `7`）

**Interfaces:**
- Consumes: 无
- Produces:
  - `func (db *DB) Setting(ctx context.Context, key string) (value string, ok bool, err error)`（不存在返回 `("", false, nil)`）
  - `func (db *DB) SetSetting(ctx context.Context, key, value string) error`（单条 upsert：`INSERT INTO settings(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`）

- [ ] **Step 1: 写失败测试**

```go
package store_test

import (
	"context"
	"testing"
)

func TestSettingMissingReturnsNotOK(t *testing.T) {
	db := openTestDB(t)
	v, ok, err := db.Setting(context.Background(), "upload")
	if err != nil || ok || v != "" {
		t.Fatalf("Setting missing = %q, %v, %v", v, ok, err)
	}
}

func TestSettingRoundTripAndUpsert(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	if err := db.SetSetting(ctx, "upload", `{"extensions":["pdf"],"maxBytes":1048576}`); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	v, ok, err := db.Setting(ctx, "upload")
	if err != nil || !ok || v != `{"extensions":["pdf"],"maxBytes":1048576}` {
		t.Fatalf("Setting = %q, %v, %v", v, ok, err)
	}
	if err := db.SetSetting(ctx, "upload", `{"extensions":[],"maxBytes":104857600}`); err != nil {
		t.Fatalf("SetSetting overwrite: %v", err)
	}
	v, _, _ = db.Setting(ctx, "upload")
	if v != `{"extensions":[],"maxBytes":104857600}` {
		t.Fatalf("Setting after overwrite = %q", v)
	}
}
```

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./internal/store -run TestSetting`
Expected: 编译失败（`Setting`/`SetSetting` 未定义）。

- [ ] **Step 3: 实现迁移与方法**

在 `internal/store/store.go` 的 `migrations` 末尾追加：

```go
	// v7 — service settings. The upload policy lives under the key "upload";
	// the JSON shape is owned by internal/upload.
	{
		`CREATE TABLE IF NOT EXISTS settings (
			key   TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`,
	},
```

`internal/store/settings.go`：

```go
package store

import (
	"context"
	"database/sql"
	"errors"
)

// Setting returns one settings row. A missing key is (zero, false, nil), not
// an error, so callers can fall back to defaults.
func (db *DB) Setting(ctx context.Context, key string) (string, bool, error) {
	var value string
	err := db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return value, true, nil
}

// SetSetting inserts or replaces one settings row.
func (db *DB) SetSetting(ctx context.Context, key, value string) error {
	_, err := db.ExecContext(ctx,
		`INSERT INTO settings(key, value) VALUES(?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}
```

同步把 `internal/store/users_test.go` 与 `internal/store/api_tokens_test.go` 里断言 `user_version` 为 6 的三处改成 7（`migrating a v1 database` 那条消息文案同步改）。

- [ ] **Step 4: 运行测试确认通过**

Run: `go test ./internal/store`
Expected: PASS（含原有用例）。

- [ ] **Step 5: 提交**

```bash
git add internal/store
git commit -m "feat: store upload policy in settings table"
```

---

### Task 3: 管理页 `/admin/uploads` 与策略读写

**Files:**
- Create: `internal/httpapi/upload_policy.go`
- Create: `internal/httpapi/admin_uploads.go`
- Create: `web/templates/admin_uploads.html`
- Modify: `internal/httpapi/server.go:154-157`（紧跟现有 admin 路由后注册）
- Modify: `web/templates/base.html:22`（管理员导航加「上传」）
- Test: `internal/httpapi/admin_uploads_test.go`

**Interfaces:**
- Consumes: `upload.DefaultPolicy/ParseForm/Decode/Encode/SettingKey/ErrExtensions/ErrMaxBytes`、`db.Setting/SetSetting`
- Produces:
  - `type adminUploadsPageData struct { basePage; ExtensionsText string; MaxMBText string; Error string; OK string }`
  - `func (s *Server) uploadPolicy(ctx context.Context) upload.Policy`
  - `func (s *Server) saveUploadPolicy(ctx context.Context, p upload.Policy) error`
  - 路由 `GET /admin/uploads`、`POST /admin/uploads`，表单字段 `extensions`、`maxMB`，成功 303 到 `/admin/uploads?done=saved`

- [ ] **Step 1: 写失败测试**

```go
package httpapi_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"notebook/internal/store"
	"notebook/internal/upload"
)

func TestAdminUploadsRefusesNonAdmin(t *testing.T) {
	e := newTestServer(t)
	e.newUser("admin", "admin-password-1", store.RoleAdmin)
	member := e.newUser("member", "member-password-1", store.RoleUser)
	if rec := serveAs(e, member, http.MethodGet, "/admin/uploads"); rec.Code != http.StatusNotFound {
		t.Fatalf("GET as member = %d, want 404", rec.Code)
	}
	rec := postPageForm(e, &member, "/admin/uploads", url.Values{"extensions": {"pdf"}, "maxMB": {"1"}})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("POST as member = %d, want 404", rec.Code)
	}
	if _, ok, _ := e.DB.Setting(context.Background(), upload.SettingKey); ok {
		t.Fatalf("member changed upload policy")
	}
}

func TestAdminUploadsShowsDefaults(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)
	rec := serveAs(e, admin, http.MethodGet, "/admin/uploads")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`action="/admin/uploads"`,
		`name="extensions"`,
		`name="maxMB"`,
		"pdf, doc, docx", // 默认列表回显
		`value="100"`,    // 默认上限
		"100 MB",         // 页面上限说明
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("admin uploads page missing %q", want)
		}
	}
}

func TestAdminUploadsSavesPolicy(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)
	rec := postPageForm(e, &admin, "/admin/uploads", url.Values{"extensions": {".PDF, zip\nZIP"}, "maxMB": {"1"}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin/uploads?done=saved" {
		t.Fatalf("POST = %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	raw, ok, err := e.DB.Setting(context.Background(), upload.SettingKey)
	if err != nil || !ok {
		t.Fatalf("Setting = %q, %v, %v", raw, ok, err)
	}
	p, err := upload.Decode(raw)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(p.Extensions) != 2 || p.Extensions[0] != "pdf" || p.Extensions[1] != "zip" || p.MaxBytes != 1<<20 {
		t.Fatalf("saved policy = %+v", p)
	}
	rec = serveAs(e, admin, http.MethodGet, "/admin/uploads?done=saved")
	if !strings.Contains(rec.Body.String(), "上传设置已保存") {
		t.Fatalf("saved flash missing: %s", rec.Body.String())
	}
	rec = serveAs(e, admin, http.MethodGet, "/admin/uploads")
	body := rec.Body.String()
	if !strings.Contains(body, "pdf, zip") || !strings.Contains(body, `value="1"`) {
		t.Fatalf("saved policy not echoed: %s", body)
	}
}

func TestAdminUploadsRejectsInvalidInput(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)
	rec := postPageForm(e, &admin, "/admin/uploads", url.Values{"extensions": {"pdf, exe/"}, "maxMB": {"10"}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "扩展名") {
		t.Fatalf("bad extension = %d %s", rec.Code, rec.Body.String())
	}
	rec = postPageForm(e, &admin, "/admin/uploads", url.Values{"extensions": {"pdf"}, "maxMB": {"101"}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "1–100") {
		t.Fatalf("bad max = %d %s", rec.Code, rec.Body.String())
	}
	if _, ok, _ := e.DB.Setting(context.Background(), upload.SettingKey); ok {
		t.Fatalf("invalid input wrote the setting")
	}
}

func TestAdminUploadsFallsBackOnCorruptSetting(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)
	if err := e.DB.SetSetting(context.Background(), upload.SettingKey, "not json"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	rec := serveAs(e, admin, http.MethodGet, "/admin/uploads")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "pdf, doc") {
		t.Fatalf("corrupt setting page = %d %s", rec.Code, rec.Body.String())
	}
}
```

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./internal/httpapi -run TestAdminUploads`
Expected: 路由 404 / 编译失败。

- [ ] **Step 3: 实现策略读写与管理页**

`internal/httpapi/upload_policy.go`：

```go
package httpapi

import (
	"context"
	"log"

	"notebook/internal/upload"
)

// uploadPolicy reads the live upload policy. A missing row, a database error
// or an unparsable value all fall back to the defaults; the server must keep
// accepting images even when the stored setting is damaged.
func (s *Server) uploadPolicy(ctx context.Context) upload.Policy {
	if s.db == nil {
		return upload.DefaultPolicy()
	}
	raw, ok, err := s.db.Setting(ctx, upload.SettingKey)
	if err != nil {
		log.Printf("httpapi: read upload policy: %v", err)
		return upload.DefaultPolicy()
	}
	if !ok {
		return upload.DefaultPolicy()
	}
	p, err := upload.Decode(raw)
	if err != nil {
		log.Printf("httpapi: upload policy setting is invalid, using defaults: %v", err)
		return upload.DefaultPolicy()
	}
	return p
}

func (s *Server) saveUploadPolicy(ctx context.Context, p upload.Policy) error {
	raw, err := upload.Encode(p)
	if err != nil {
		return err
	}
	return s.db.SetSetting(ctx, upload.SettingKey, raw)
}
```

`internal/httpapi/admin_uploads.go`：

- `handleAdminUploadsPage`：`adminPageActor` → 读 `uploadPolicy(r.Context())` → `done=saved` 时 OK 文案「上传设置已保存，下一次上传立即生效。」→ `renderAdminUploads(w, r, u, http.StatusOK, p.ExtensionsText(), strconv.Itoa(p.MaxMB()), "", ok)`。
- `handleAdminSaveUploadsPage`：`adminPageActor` → 用 `http.MaxBytesReader(w, r.Body, loginBodyLimit)` + `r.ParseForm()`（`MaxBytesError` → 413，否则 400，重渲染时回显当前策略并给「请求格式不对，重新提交一次。」）→ `p, err := upload.ParseForm(r.PostFormValue("extensions"), r.PostFormValue("maxMB"))`：
  - `errors.Is(err, upload.ErrExtensions)` → 400，回显提交的 `extensions`/`maxMB`，错误「扩展名只能包含字母和数字（1–10 位），用逗号、空格或换行分隔。」
  - `errors.Is(err, upload.ErrMaxBytes)` → 400，错误「单文件上限必须是 1–100 之间的整数 MB。」
  - 其他 err → 500。
  - `saveUploadPolicy` 失败 → 500；成功 `http.Redirect(w, r, "/admin/uploads?done=saved", http.StatusSeeOther)`。
- `renderAdminUploads`：`newNonce` → `adminUploadsPageData{basePage: newBasePage(actor, "上传 · 笔记", "uploads", nonce), ExtensionsText: extText, MaxMBText: maxText, Error: msg, OK: ok}` → `Cache-Control: no-store` → `writePage(w, status, "admin_uploads", fmt.Sprintf(appCSP, nonce), data)`。

`web/templates/admin_uploads.html`（完整内容，沿用 `admin.html` 的 class）：

```html
{{define "content"}}
{{template "appbar" .}}
<main class="page">
  <div class="page-head">
    <h1 class="page-title">上传</h1>
  </div>

  {{if .OK}}<p class="form-ok" role="status">{{.OK}}</p>{{end}}
  {{if .Error}}<p class="form-error" role="alert">{{.Error}}</p>{{end}}

  <form class="admin-create" method="post" action="/admin/uploads" novalidate>
    <div class="field">
      <label for="uploadExtensions">允许的扩展名</label>
      <textarea class="input" id="uploadExtensions" name="extensions" rows="4" autocomplete="off" spellcheck="false">{{.ExtensionsText}}</textarea>
    </div>
    <div class="field">
      <label for="uploadMaxMB">单文件上限（MB）</label>
      <input class="input" id="uploadMaxMB" name="maxMB" type="number" min="1" max="100" step="1" value="{{.MaxMBText}}" required>
    </div>
    <button class="btn btn-primary" type="submit">保存</button>
  </form>

  <p class="hint">扩展名用逗号、空格或换行分隔，保存时自动转成小写并去重，只接受字母和数字（1–10 位）。单文件上限是 1–100 之间的整数 MB，最高 100 MB。修改立即生效，不用重启服务。</p>
  <p class="hint">列表留空即关闭附件上传。图片（PNG、JPEG、WebP、GIF）始终可以通过粘贴或拖入上传。除图片和 PDF 外的文件一律作为附件下载。</p>
</main>
{{end}}
```

`internal/httpapi/server.go` 在 `/admin/users` 相关路由后加：

```go
	mux.HandleFunc("GET /admin/uploads", s.handleAdminUploadsPage)
	mux.HandleFunc("POST /admin/uploads", s.handleAdminSaveUploadsPage)
```

`web/templates/base.html` 导航：

```html
    {{if .IsAdmin}}<a href="/admin/users" {{if eq .Nav "admin"}}aria-current="page"{{end}}>用户</a>{{end}}
    {{if .IsAdmin}}<a href="/admin/uploads" {{if eq .Nav "uploads"}}aria-current="page"{{end}}>上传</a>{{end}}
```

- [ ] **Step 4: 运行测试确认通过**

Run: `go test ./internal/httpapi -run 'TestAdminUploads|TestAdminPage'`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/httpapi/upload_policy.go internal/httpapi/admin_uploads.go internal/httpapi/admin_uploads_test.go internal/httpapi/server.go web/templates/admin_uploads.html web/templates/base.html
git commit -m "feat: add admin upload policy page"
```

---

### Task 4: 上传接口按策略校验并返回附件字段

**Files:**
- Modify: `internal/httpapi/assets.go`
- Modify: `internal/httpapi/assets_test.go`（`testMaxAssetBytes` 用途、`uploadJSON` 字段、超限用例改为 1 MiB 策略）
- Create: `internal/httpapi/upload_attachment_test.go`
- Modify: `README.md:146`（10 MB 描述改为配置说明）

**Interfaces:**
- Consumes: `upload.Policy/FileExt/BaseName/LinkMarkdown/DefaultPolicy`、`s.uploadPolicy(ctx)`
- Produces:
  - `assetPayload` 增补 `Filename string \`json:"filename"\``、`LinkMarkdown string \`json:"linkMarkdown"\``
  - `receivedAsset` 增补 `isImage bool`；`receiveAsset(w, r, policy upload.Policy)` 签名变更
  - `assetExts` 仅作为「嗅探出的 4 种图片 → 存储扩展名」映射保留

- [ ] **Step 1: 写失败测试**

`assets_test.go` 调整：
- 删掉 `testMaxAssetBytes` 或改为 `defaultUploadMaxBytes = upload.DefaultMaxBytes`；`uploadJSON` 加 `Filename`、`LinkMarkdown`。
- `TestUploadRejectsOversizedFile`：先通过 `configureUploads(t, e, admin, "png pdf", "1")` 把策略设成 1 MiB；`oversized` 为 `1<<20 + 1` 字节，期望 413；`limit` 为 `1<<20` 字节，期望 200。
- 现有图片断言补上 `Filename == "pic.png"`/`"evil.png"`、`LinkMarkdown == "[....](assets/...)"`。

新增 `internal/httpapi/upload_attachment_test.go`：

```go
package httpapi_test

import (
	"context"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"notebook/internal/store"
	"notebook/internal/upload"
)

// configureUploads saves a policy through the no-JS admin form.
func configureUploads(t *testing.T, e *testEnv, admin store.User, exts, maxMB string) {
	t.Helper()
	rec := postPageForm(e, &admin, "/admin/uploads", url.Values{"extensions": {exts}, "maxMB": {maxMB}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("configure uploads = %d %s", rec.Code, rec.Body.String())
	}
}

func TestUploadAttachmentByExtension(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "assets", "body")
	data := []byte("%PDF-1.4\nhello")

	rec := uploadAs(e, alice, n.ID, uploadPart{filename: "季度[1]报告.pdf", data: data})
	if rec.Code != http.StatusOK {
		t.Fatalf("pdf upload = %d %s", rec.Code, rec.Body.String())
	}
	got := decodeJSON[uploadJSON](t, rec)
	name := assetHashPrefix(data) + "-1.pdf"
	if got.Name != name {
		t.Fatalf("name = %q, want %q", got.Name, name)
	}
	wantLink := `[季度\[1\]报告.pdf](assets/` + name + `)`
	if got.Filename != "季度[1]报告.pdf" || got.LinkMarkdown != wantLink || got.Markdown != wantLink {
		t.Fatalf("payload = %+v, want filename and link %q", got, wantLink)
	}
	if got.Type != "application/pdf" || got.SizeBytes != int64(len(data)) {
		t.Fatalf("type/size = %q/%d", got.Type, got.SizeBytes)
	}
	if got.URL != "/n/"+n.ID+"/assets/"+name {
		t.Fatalf("url = %q", got.URL)
	}
}

func TestUploadFilenameStripsPath(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "assets", "body")
	rec := uploadAs(e, alice, n.ID, uploadPart{filename: `C:\fakepath\报告.pdf`, data: []byte("%PDF-1.4\nx")})
	if rec.Code != http.StatusOK {
		t.Fatalf("upload = %d %s", rec.Code, rec.Body.String())
	}
	got := decodeJSON[uploadJSON](t, rec)
	if got.Filename != "报告.pdf" || got.LinkMarkdown != "[报告.pdf](assets/"+got.Name+")" {
		t.Fatalf("payload = %+v", got)
	}
}

func TestUploadAttachmentRejectsUnlistedExtension(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "assets", "body")
	rec := uploadAs(e, alice, n.ID, uploadPart{filename: "installer.exe", data: []byte("MZ not allowed")})
	if rec.Code != http.StatusUnsupportedMediaType || !strings.Contains(rec.Body.String(), "unsupported_file_type") {
		t.Fatalf("exe upload = %d %s", rec.Code, rec.Body.String())
	}
	if names := readDirNames(t, filepath.Join(noteDirOf(e, alice, n.ID), assetsName)); len(names) != 0 {
		t.Fatalf("rejected upload left files: %v", names)
	}
}

func TestUploadAttachmentRespectsConfiguredLimit(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)
	alice := e.newUser("alice", "pw", "")
	configureUploads(t, e, admin, "pdf zip", "1")
	n := e.createNote(alice, "assets", "body")

	big := make([]byte, 1<<20+1)
	copy(big, []byte("PK\x03\x04"))
	rec := uploadAs(e, alice, n.ID, uploadPart{filename: "big.zip", data: big})
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "asset_too_large") || !strings.Contains(rec.Body.String(), "1 MiB") {
		t.Fatalf("oversized attachment = %d %s", rec.Code, rec.Body.String())
	}
	limit := make([]byte, 1<<20)
	copy(limit, []byte("PK\x03\x04"))
	if rec := uploadAs(e, alice, n.ID, uploadPart{filename: "limit.zip", data: limit}); rec.Code != http.StatusOK {
		t.Fatalf("exact limit = %d %s", rec.Code, rec.Body.String())
	}
}

func TestUploadOversizeRequestBodyReturns413(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)
	alice := e.newUser("alice", "pw", "")
	configureUploads(t, e, admin, "zip", "1")
	n := e.createNote(alice, "assets", "body")

	// 大于 maxBytes + 1 MiB 的请求体在 ParseMultipartForm 就会撞上 MaxBytesReader。
	huge := make([]byte, 2<<20+4<<10)
	copy(huge, []byte("PK\x03\x04"))
	rec := uploadAs(e, alice, n.ID, uploadPart{filename: "huge.zip", data: huge})
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "asset_too_large") {
		t.Fatalf("oversized request = %d %s", rec.Code, rec.Body.String())
	}
}

func TestUploadImageIgnoresExtensionPolicy(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)
	alice := e.newUser("alice", "pw", "")
	configureUploads(t, e, admin, "", "100")
	n := e.createNote(alice, "assets", "body")

	rec := uploadAs(e, alice, n.ID, uploadPart{filename: "photo.pdf", data: pngMagic})
	if rec.Code != http.StatusOK {
		t.Fatalf("image with empty list = %d %s", rec.Code, rec.Body.String())
	}
	got := decodeJSON[uploadJSON](t, rec)
	if !strings.HasPrefix(got.Name, assetHashPrefix(pngMagic)+"-photo.") || !strings.HasSuffix(got.Name, ".png") {
		t.Fatalf("stored image name = %q", got.Name)
	}
	if got.Markdown != "![](assets/"+got.Name+")" || got.LinkMarkdown != "[photo.pdf](assets/"+got.Name+")" {
		t.Fatalf("image payload = %+v", got)
	}
}

func TestUploadAttachmentServedAsDownload(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)
	alice := e.newUser("alice", "pw", "")
	configureUploads(t, e, admin, "html pdf", "10")
	n := e.createNote(alice, "assets", "body")

	html := []byte("<script>alert(1)</script>")
	rec := uploadAs(e, alice, n.ID, uploadPart{filename: "page.html", data: html})
	got := decodeJSON[uploadJSON](t, rec)
	served := serveAs(e, alice, http.MethodGet, got.URL)
	if served.Code != http.StatusOK {
		t.Fatalf("GET html = %d", served.Code)
	}
	if cd := served.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment") {
		t.Fatalf("html Content-Disposition = %q, want attachment", cd)
	}
	if served.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing nosniff: %v", served.Header())
	}

	pdf := []byte("%PDF-1.4\npdf")
	rec = uploadAs(e, alice, n.ID, uploadPart{filename: "doc.pdf", data: pdf})
	got = decodeJSON[uploadJSON](t, rec)
	served = serveAs(e, alice, http.MethodGet, got.URL)
	if cd := served.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "inline") {
		t.Fatalf("pdf Content-Disposition = %q, want inline", cd)
	}
}

func TestUploadFallsBackOnCorruptPolicy(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "assets", "body")
	if err := e.DB.SetSetting(context.Background(), upload.SettingKey, "corrupt"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	rec := uploadAs(e, alice, n.ID, uploadPart{filename: "报告.pdf", data: []byte("%PDF-1.4\nx")})
	if rec.Code != http.StatusOK {
		t.Fatalf("upload with corrupt setting = %d %s", rec.Code, rec.Body.String())
	}
}

func TestUploadPolicyAppliesImmediately(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "assets", "body")
	pdf := []byte("%PDF-1.4\nx")
	zip := []byte("PK\x03\x04x")

	configureUploads(t, e, admin, "zip", "10")
	if rec := uploadAs(e, alice, n.ID, uploadPart{filename: "a.pdf", data: pdf}); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("pdf under zip-only = %d", rec.Code)
	}
	if rec := uploadAs(e, alice, n.ID, uploadPart{filename: "a.zip", data: zip}); rec.Code != http.StatusOK {
		t.Fatalf("zip under zip-only = %d %s", rec.Code, rec.Body.String())
	}
	configureUploads(t, e, admin, "pdf", "10")
	if rec := uploadAs(e, alice, n.ID, uploadPart{filename: "b.zip", data: []byte("PK\x03\x04y")}); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("zip under pdf-only = %d", rec.Code)
	}
	if rec := uploadAs(e, alice, n.ID, uploadPart{filename: "b.pdf", data: []byte("%PDF-1.4\ny")}); rec.Code != http.StatusOK {
		t.Fatalf("pdf under pdf-only = %d %s", rec.Code, rec.Body.String())
	}
}
```

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./internal/httpapi -run TestUpload`
Expected: 新增字段/策略用例失败。

- [ ] **Step 3: 修改 `internal/httpapi/assets.go`**

1. `handleNoteAssets` 在 `resolveNote` 之后读策略：`policy := s.uploadPolicy(r.Context())`，调用 `s.receiveAsset(w, r, policy)`。
2. `receiveAsset` 签名加 `policy upload.Policy`：
   - 请求体上限：`http.MaxBytesReader(w, r.Body, policy.MaxBytes+assetRequestSlack)`；413 文案用 `fmt.Sprintf("asset exceeds %d MiB", policy.MaxMB())`，错误码 `asset_too_large`。
   - `fh.Size > policy.MaxBytes` 同样 413。
   - 嗅探后：
     ```go
     sniffExt, isImage := assetExts[mediaType]
     ext := sniffExt
     if !isImage {
         extName := upload.FileExt(fh.Filename)
         if extName == "" || !policy.Allows(extName) {
             writeError(w, http.StatusUnsupportedMediaType, "unsupported_file_type", "file type is not allowed")
             return receivedAsset{}, cleanupForm, false
         }
         ext = "." + extName
     }
     ```
   - `io.LimitReader(f, policy.MaxBytes+1)`，`written > policy.MaxBytes` → 413 同文案。
   - 返回 `receivedAsset{tmpPath, filename: upload.BaseName(fh.Filename), ext, mediaType, isImage}`。
3. `storeAsset` 响应：
   ```go
   link := upload.LinkMarkdown(up.filename, name)
   markdown := link
   if up.isImage {
       markdown = "![](assets/" + name + ")"
   }
   writeNoteJSON(w, http.StatusOK, assetPayload{
       Name: name, Filename: up.filename, Markdown: markdown, LinkMarkdown: link,
       URL: "/n/" + doc.Front.ID + "/assets/" + name, SizeBytes: int64(len(data)), Type: up.mediaType,
   })
   ```
   `up.filename` 对新建/旧路径都已是 basename（仅 `receiveAsset` 构造）。
4. 注释同步：原「10 MiB」/「SVG not allowed」说明改为「图片靠嗅探，其他靠扩展名白名单；服务端响应仍只对 4 图 + PDF 内联」。
5. `README.md:146` 的 `（multipart 字段 file，≤10 MB）` 改为 `（multipart 字段 file；图片始终可用，其他扩展名与 1–100 MB 上限由管理页 /admin/uploads 配置）`。

- [ ] **Step 4: 运行测试确认通过**

Run: `go test ./internal/httpapi -run TestUpload`
Expected: PASS；再跑 `go test ./internal/httpapi ./internal/upload ./internal/store` 确认无回归。

- [ ] **Step 5: 提交**

```bash
git add internal/httpapi/assets.go internal/httpapi/assets_test.go internal/httpapi/upload_attachment_test.go README.md
git commit -m "feat: upload attachments by configured extension policy"
```

---

### Task 5: 编辑器页面注入上传策略与上传按钮骨架

**Files:**
- Modify: `internal/httpapi/ui.go`（`editorPageData` 与 `handleEditorPage`）
- Modify: `web/templates/editor.html`
- Test: `internal/httpapi/ui_test.go`

**Interfaces:**
- Consumes: `upload.Policy.ExtensionsText/Accept/MaxMB`、`s.uploadPolicy(ctx)`
- Produces: `editorPageData` 新增字段：
  - `UploadExts string`（空格连接）
  - `UploadMaxMB int`
  - `UploadAccept string`（`policy.Accept()`）
  - `UploadTitle string`（允许类型非空：`"上传文件（pdf doc …）"`；空：`"附件上传已关闭"`）
  - `UploadDisabled bool`（`len(policy.Extensions) == 0`）

- [ ] **Step 1: 写失败测试**

在 `internal/httpapi/ui_test.go` 添加：

```go
func TestEditorPageShowsUploadPolicy(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "笔记", "body")
	raw, err := upload.Encode(upload.Policy{Extensions: []string{"pdf", "doc"}, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if err := e.DB.SetSetting(context.Background(), upload.SettingKey, raw); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	rec := serveAs(e, alice, http.MethodGet, "/edit/"+n.ID)
	body := rec.Body.String()
	for _, want := range []string{
		`data-upload-exts="pdf doc"`,
		`data-upload-max-mb="1"`,
		`id="upload-file"`,
		`id="upload-input"`,
		`accept=".pdf,.doc"`,
		`title="上传文件（pdf doc）"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("editor page missing %q", want)
		}
	}
}

func TestEditorPageWithEmptyUploadPolicy(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	n := e.createNote(alice, "笔记", "body")
	raw, err := upload.Encode(upload.Policy{Extensions: []string{}, MaxBytes: 10 << 20})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if err := e.DB.SetSetting(context.Background(), upload.SettingKey, raw); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	rec := serveAs(e, alice, http.MethodGet, "/edit/"+n.ID)
	body := rec.Body.String()
	for _, want := range []string{
		`data-upload-exts=""`,
		`data-upload-max-mb="10"`,
		`accept=""`,
		`title="附件上传已关闭"`,
		`disabled`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("editor page missing %q", want)
		}
	}
}
```

（`context`、`net/http`、`strings`、`notebook/internal/upload` 按实际 import 补齐。）

- [ ] **Step 2: 运行测试确认失败**

Run: `go test ./internal/httpapi -run 'TestEditorPage.*Upload|TestEditorPageWithEmptyUploadPolicy'`
Expected: 失败（缺少属性/按钮）。

- [ ] **Step 3: 实现页面数据与模板**

`ui.go` 的 `editorPageData` 增加上述 5 个字段；`handleEditorPage` 在 `writePage` 前：

```go
	policy := s.uploadPolicy(ctx)
	exts := strings.Join(policy.Extensions, " ")
	uploadTitle := "附件上传已关闭"
	if len(policy.Extensions) > 0 {
		uploadTitle = "上传文件（" + exts + "）"
	}
```

并填充 `UploadExts: exts, UploadMaxMB: policy.MaxMB(), UploadAccept: policy.Accept(), UploadTitle: uploadTitle, UploadDisabled: len(policy.Extensions) == 0`。

`web/templates/editor.html`：
- `.editor` 根元素增加 `data-upload-exts="{{.UploadExts}}" data-upload-max-mb="{{.UploadMaxMB}}"`。
- 工具栏改为：

```html
      <div class="md-toolbar" id="md-toolbar" role="toolbar" aria-label="Markdown 语法">
        <button class="md-btn md-upload" type="button" id="upload-file" title="{{.UploadTitle}}" aria-label="上传文件"{{if .UploadDisabled}} disabled{{end}}>上传文件</button>
        <input type="file" id="upload-input" accept="{{.UploadAccept}}" multiple hidden>
      </div>
```

- [ ] **Step 4: 运行测试确认通过**

Run: `go test ./internal/httpapi -run 'TestEditorPage|TestListAndEditorPages'`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/httpapi/ui.go internal/httpapi/ui_test.go web/templates/editor.html
git commit -m "feat: expose upload policy and button in editor page"
```

---

### Task 6: 前端纯逻辑模块（策略解析、附件分类、预览地址、上传响应）

**Files:**
- Create: `web/src/attachment-upload.ts`
- Create: `web/src/preview-links.ts`
- Create: `web/src/attachment-upload.test.ts`
- Create: `web/src/preview-links.test.ts`
- Modify: `web/src/image-paste.ts`
- Modify: `web/src/image-paste.test.ts`
- Modify: `web/package.json`（test 脚本追加两个测试文件）

**Interfaces:**
- `attachment-upload.ts` 导出：
  - `export type UploadPolicy = { extensions: string[]; maxBytes: number }`
  - `export function parseUploadPolicy(exts: string | undefined, maxMB: string | undefined): UploadPolicy`
  - `export function fileExtension(name: string): string`
  - `export type AttachmentBatch<T> = { accepted: T[]; tooLarge: number; unsupported: number; empty: number }`
  - `export function classifyAttachments<T extends { name: string; type: string; size: number }>(files: Iterable<T>, policy: UploadPolicy): AttachmentBatch<T>`
  - `export function attachmentRejectionText(batch: { tooLarge: number; unsupported: number; empty: number }, policy: UploadPolicy): string`
  - `export function attachmentFailureText(result: Extract<AssetUpload, { ok: false }>, policy: UploadPolicy): string`
- `preview-links.ts` 导出：
  - `export function resolveImageSrc(src: string, assetsBase: string): string`
  - `export function resolveAssetHref(href: string, assetsBase: string): string`
- `image-paste.ts` 签名变更：
  - 删除 `MAX_IMAGE_BYTES` 与 `IMAGE_BATCH_REJECTED_TEXT`
  - `pickImages(files, maxBytes: number): T[]`
  - `classifyImages(files, maxBytes: number): ImageBatch<T>`
  - `imageBatchRejectedText(maxBytes: number): string`（`有图片超过 ${maxBytes >> 20} MB 或格式不支持，整批没有插入`）
  - 新增 `export type AssetUpload = { ok: true; markdown: string; linkMarkdown: string } | { ok: false; reason: UploadFailureReason; status?: number }`、`export type UploadFailureReason = "auth" | "too_large" | "unsupported" | "conflict" | "server" | "network"`、`export async function uploadAsset(fetchImpl, noteId, file): Promise<AssetUpload>`
  - 保留 `uploadImage(fetchImpl, noteId, file): Promise<UploadResult>` 作为 `uploadAsset` 的包装（只把 `markdown` 给调用方），原行为不变

- [ ] **Step 1: 写失败测试**

`web/src/attachment-upload.test.ts`：

```ts
import { test } from "node:test";
import assert from "node:assert/strict";
import {
  parseUploadPolicy,
  fileExtension,
  classifyAttachments,
  attachmentRejectionText,
  attachmentFailureText,
} from "./attachment-upload.ts";

test("parseUploadPolicy 解析 data 属性并过滤非法项", () => {
  assert.deepEqual(parseUploadPolicy("pdf DOC\nzip", "1"), {
    extensions: ["pdf", "doc", "zip"],
    maxBytes: 1024 * 1024,
  });
  assert.deepEqual(parseUploadPolicy("pdf, ..doc, exe/", "101"), {
    extensions: ["pdf"],
    maxBytes: 100 * 1024 * 1024,
  });
  assert.deepEqual(parseUploadPolicy(undefined, undefined), {
    extensions: [],
    maxBytes: 100 * 1024 * 1024,
  });
});

test("fileExtension 取最后一个后缀并转小写", () => {
  assert.equal(fileExtension("季度报告.PDF"), "pdf");
  assert.equal(fileExtension("a.tar.gz"), "gz");
  assert.equal(fileExtension("README"), "");
  assert.equal(fileExtension(".bashrc"), "");
  assert.equal(fileExtension("a."), "");
});

test("classifyAttachments 按空文件/超限/扩展名分类并保序", () => {
  const policy = { extensions: ["pdf", "zip"], maxBytes: 100 };
  const batch = classifyAttachments(
    [
      { name: "ok.pdf", type: "", size: 10 },
      { name: "big.pdf", type: "", size: 101 },
      { name: "none.exe", type: "", size: 1 },
      { name: "empty.pdf", type: "", size: 0 },
      { name: "noext", type: "", size: 5 },
      { name: "ok.ZIP", type: "", size: 100 },
    ],
    policy,
  );
  assert.deepEqual(batch.accepted.map((f) => f.name), ["ok.pdf", "ok.ZIP"]);
  assert.equal(batch.tooLarge, 1);
  assert.equal(batch.unsupported, 2);
  assert.equal(batch.empty, 1);
  assert.equal(attachmentRejectionText(batch, policy), "有1 个文件超过上限 100 MB，2 个文件类型不在允许列表，1 个空文件，未插入");
});

test("classifyAttachments 空列表拒绝所有附件", () => {
  const policy = { extensions: [], maxBytes: 100 };
  const batch = classifyAttachments([{ name: "a.pdf", type: "", size: 1 }], policy);
  assert.equal(batch.accepted.length, 0);
  assert.equal(batch.unsupported, 1);
});

test("attachmentFailureText 按原因给中文提示", () => {
  const policy = { extensions: ["pdf"], maxBytes: 5 * 1024 * 1024 };
  assert.equal(attachmentFailureText({ ok: false, reason: "too_large" }, policy), "文件超过上限 5 MB");
  assert.equal(attachmentFailureText({ ok: false, reason: "unsupported" }, policy), "该文件类型不在允许列表");
  assert.equal(attachmentFailureText({ ok: false, reason: "network" }, policy), "文件上传失败，检查连接后重试");
  assert.equal(attachmentFailureText({ ok: false, reason: "server", status: 500 }, policy), "文件上传失败（HTTP 500）");
  assert.equal(attachmentFailureText({ ok: false, reason: "conflict" }, policy), "同名文件已存在且内容不同");
});
```

（提示文案以 Step 3 固定文案为准；`attachmentRejectionText` 的拼接字符串严格按下方实现。）

`web/src/preview-links.test.ts`：

```ts
import { test } from "node:test";
import assert from "node:assert/strict";
import { resolveImageSrc, resolveAssetHref } from "./preview-links.ts";

test("resolveImageSrc 保留原图地址改写规则", () => {
  const base = "/n/1/assets/";
  assert.equal(resolveImageSrc("assets/a.png", base), "/n/1/assets/a.png");
  assert.equal(resolveImageSrc("./a.png", base), "/n/1/assets/a.png");
  assert.equal(resolveImageSrc("https://x/a.png", base), "https://x/a.png");
  assert.equal(resolveImageSrc("/x.png", base), "/x.png");
  assert.equal(resolveImageSrc("", base), "");
});

test("resolveAssetHref 只改写相对 assets 链接", () => {
  const base = "/n/1/assets/";
  assert.equal(resolveAssetHref("assets/doc%20(1).pdf", base), "/n/1/assets/doc%20(1).pdf");
  assert.equal(resolveAssetHref("./assets/x.zip", base), "/n/1/assets/x.zip");
  assert.equal(resolveAssetHref("assets2/x", base), "assets2/x");
  assert.equal(resolveAssetHref("report.pdf", base), "report.pdf");
  assert.equal(resolveAssetHref("https://x/y", base), "https://x/y");
  assert.equal(resolveAssetHref("/n/1/assets/x", base), "/n/1/assets/x");
  assert.equal(resolveAssetHref("#part", base), "#part");
});
```

`image-paste.test.ts`：把 `pickImages(files)` 改为 `pickImages(files, max)`；`classifyImages(files)` 改为 `classifyImages(files, max)`；`IMAGE_BATCH_REJECTED_TEXT` 改为 `imageBatchRejectedText(100 * 1024 * 1024)` 并按新文案断言。补 `uploadAsset` 用例：200 返回 `{ok:true, markdown, linkMarkdown}`；200 缺 `linkMarkdown` → `{ok:false, reason:"server", status:200}`；413 → `too_large`；415 → `unsupported`；409 → `conflict`；401 → `auth`；网络异常 → `network`；`uploadImage` 仍只返回 `markdown`。现有 `uploadImage` 用例的 200 响应夹具要补上 `linkMarkdown` 字段（它们与 `uploadAsset` 共用解析逻辑）。

- [ ] **Step 2: 运行测试确认失败**

Run: `cd web && npm test`
Expected: 失败（新模块不存在 / 函数签名不匹配）。

- [ ] **Step 3: 实现模块**

`attachment-upload.ts` 关键规则：
- `parseUploadPolicy`：`exts` 按 `/[\s,]+/` 切分，`trim`、去前导 `.`、转小写，保留匹配 `/^[a-z0-9]{1,10}$/`，去重保序；`maxMB` 用 `/^\d+$/` 且 `1..100`，否则默认 100；`maxBytes = maxMB * 1024 * 1024`。
- `fileExtension`：同 `upload.FileExt`（`lastIndexOf(".") <= 0` 或末位 → `""`）。
- `classifyAttachments`：遍历顺序分类：`size === 0` → empty；`size > policy.maxBytes` → tooLarge；`!policy.extensions.includes(fileExtension(file.name))` → unsupported；否则 accepted。
- `attachmentRejectionText`：`tooLarge` 项 `` `${tooLarge} 个文件超过上限 ${policy.maxBytes >> 20} MB` ``、`unsupported` 项 `` `${unsupported} 个文件类型不在允许列表` ``、`empty` 项 `` `${empty} 个空文件` ``，用 `，` 连接，非空时返回 `` `有${parts.join("，")}，未插入` ``，空则 `""`。
- `attachmentFailureText`：`too_large` → `` `文件超过上限 ${policy.maxBytes >> 20} MB` ``；`unsupported` → `该文件类型不在允许列表`；`conflict` → `同名文件已存在且内容不同`；`network` → `文件上传失败，检查连接后重试`；`auth` → `登录已过期`；`server`/其他 → `` result.status ? `文件上传失败（HTTP ${result.status}）` : "文件上传失败" ``。
- `preview-links.ts`：`resolveImageSrc` 抽取现有 `rewriteAssets` 逻辑（相对地址去 `./`，`assets/` 开头用 `noteBase = assetsBase.replace(/assets\/$/, "")` 前缀，否则 `assetsBase` 前缀）；`resolveAssetHref` 对空、`#`、`/` 开头、带 scheme 的地址原样返回，其余去 `./` 后仅当以 `assets/` 开头改成 `noteBase + clean`。
- `image-paste.ts`：抽出 `uploadFile`（POST `/api/notes/{id}/assets`，状态码映射保持原样，JSON 必须同时含字符串 `markdown` 与 `linkMarkdown`，否则 `server`）；`uploadAsset` 返回两者；`uploadImage` 调 `uploadAsset` 并去掉 `linkMarkdown`。`pickImages`/`classifyImages` 使用传入 `maxBytes`；`imageBatchRejectedText(maxBytes)` 生成文案。

`web/package.json`：

```json
"test": "node --test src/image-paste.test.ts src/markdown-toolbar.test.ts src/tag-state.test.ts src/editor-sync.test.ts src/attachment-upload.test.ts src/preview-links.test.ts"
```

- [ ] **Step 4: 运���测试确认通过**

Run: `cd web && npm test`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add web/src/attachment-upload.ts web/src/attachment-upload.test.ts web/src/preview-links.ts web/src/preview-links.test.ts web/src/image-paste.ts web/src/image-paste.test.ts web/package.json
git commit -m "feat: add attachment upload and preview link helpers"
```

---

### Task 7: 编辑器接入上传按钮、附件拖放/粘贴与顺序上传

**Files:**
- Modify: `web/src/editor.ts`
- Modify: `web/src/app.css`
- Modify: `web/dist/editor.js`、`web/dist/app.css`（由 `cd web && node build.mjs` 生成）

**Interfaces:**
- Consumes: Task 5 的 DOM（`#upload-file`、`#upload-input`、`.editor-root` 的 `data-upload-exts`/`data-upload-max-mb`）、Task 6 的 `parseUploadPolicy/classifyAttachments/attachmentRejectionText/attachmentFailureText/uploadAsset/classifyImages/imageBatchRejectedText`
- Produces: 编辑器内函数 `insertFiles(files: File[], pos: number): Promise<void>`、`insertAttachments(files: File[], pos: number, rejectedText: string): Promise<void>`（局部，不导出）

- [ ] **Step 1: 改造工具栏渲染**

在 `web/src/editor.ts` 中把 `toolbar.innerHTML = ACTIONS.map(...)` 替换为逐个 `createElement("button")` 并 `toolbar.append(button)`，保留既有 `mousedown` preventDefault 与 `click` 委托（`button[data-md]`）。模板里的上传按钮和隐藏 input 因此在最左端保留。

- [ ] **Step 2: 读取策略并接线按钮**

在 `view` 创建后（`runAction` 附近）加：

```ts
const editorRoot = document.getElementById("editor-root");
const policy = parseUploadPolicy(editorRoot?.dataset.uploadExts, editorRoot?.dataset.uploadMaxMb);
const uploadButton = document.getElementById("upload-file") as HTMLButtonElement | null;
const uploadInput = document.getElementById("upload-input") as HTMLInputElement | null;
if (uploadInput) uploadInput.accept = policy.extensions.map((e) => "." + e).join(",");
```

事件：

```ts
uploadButton?.addEventListener("click", () => {
  if (uploadButton.disabled) return;
  uploadInput?.click();
});
uploadInput?.addEventListener("change", () => {
  const files = Array.from(uploadInput.files ?? []);
  uploadInput.value = "";
  if (files.length > 0) void insertFiles(files, view.state.selection.main.from);
});
```

（`insertFiles` 需在点击前已定义或使用函数声明；失败文案里 `too_large` 图片文案改为 `` `图片太大，上限 ${policy.maxBytes >> 20} MB` ``，`uploadFailureText` 增加 `maxBytes` 参数，`insertImages` 内调用同步调整。）

- [ ] **Step 3: 实现 `insertAttachments` 与 `insertFiles`**

`insertAttachments`：沿用图片的 `anchor`/`pendingAnchors`/`mapAnchor` 模式；依次 `await uploadAsset(fetch, noteId, file)`：
- `auth`：与 `insertImages` 一样 `writeDraft()` 后跳登录页并 return。
- 失败：`failures.push(\`${file.name}：${attachmentFailureText(result, policy)}\`)`，不插入，继续下一个。
- 成功：`const text = (inserted > 0 ? "\n" : "") + result.linkMarkdown;`，按 `anchor.pos` 与 `keepCaret` 规则 dispatch，随后 `anchor.pos = insertPos + text.length`（因为 update listener 以 `assoc:-1` 映射锚点，不手动前移会让下一条插到前一条前面），`inserted++`；保留 `hadFocus` 时 `view.focus()`。
- 循环中每轮 `setState("saving", \`上传中 ${i + 1}/${files.length}…\`)`。
- 循环结束：`rejectedText` 与 `failures` 非空时 `setState("error", [rejectedText, ...failures].filter(Boolean).join("；"), ...)`；否则交给现有自动保存更新状态，不必额外设置。

`insertFiles`：把 `files` 分成 `type.startsWith("image/")` 与其余；图片部分用 `classifyImages(imageFiles, policy.maxBytes)`，有拒绝则 `setState("error", imageBatchRejectedText(policy.maxBytes))` 且整批图片不插，否则 `await insertImages(batch.images, pos)`；非图片部分用 `classifyAttachments(otherFiles, policy)`，`accepted.length === 0` 时仅 `setState("error", attachmentRejectionText(batch, policy))`（文案非空时），否则 `await insertAttachments(accepted, pos, attachmentRejectionText(batch, policy))`。图片先于附件处理。

- [ ] **Step 4: 统一粘贴/拖拽入口**

- `handlePaste`：保留 `text/plain` 非空直接 `return false`；`const files = Array.from(data.files ?? []);` 若为空 `return false`；否则 `event.preventDefault(); void insertFiles(files, view.state.selection.main.from); return true;`。
- `handleDragOver`：若 `event.dataTransfer?.types.includes("Files")` 或 `hasImageCandidate(files)`，`preventDefault()`、`dropEffect = "copy"`、返回 `true`，否则 `false`。
- `handleDrop`：`const files = Array.from(event.dataTransfer?.files ?? []);` 空则 `return false`；否则 `preventDefault()`，`pos = view.posAtCoords(...) ?? selection.main.head`，`void insertFiles(files, pos); return true;`。
- 删除不再使用的 `classifyImages` 旧调用、`IMAGE_BATCH_REJECTED_TEXT` 引用，import 更新为 Task 6 导出。

- [ ] **Step 5: 样式**

`web/src/app.css` 在 `.md-btn` 规则附近加：

```css
.md-upload {
  width: auto;
  padding: 0 8px;
  font-size: 12px;
}
```

（若 `.md-btn` 已有覆盖宽度的规则，确保 `.md-upload` 写在后面。）

- [ ] **Step 6: 跑测试与构建**

Run: `cd web && npm test && node build.mjs`
Expected: 测试 PASS；构建输出 6 个文件；`git status --short` 只显示 `web/src/editor.ts`、`web/src/app.css`、`web/dist/editor.js`、`web/dist/app.css`（或同名产物）改动。

- [ ] **Step 7: 提交**

```bash
git add web/src/editor.ts web/src/app.css web/dist/editor.js web/dist/app.css
git commit -m "feat: upload note attachments from the editor"
```

---

### Task 8: 预览框改写附件链接并新标签打开

**Files:**
- Modify: `web/src/preview-frame.ts`
- Modify: `web/dist/preview-frame.js`（构建产物）

**Interfaces:**
- Consumes: `preview-links.ts` 的 `resolveImageSrc`、`resolveAssetHref`
- Produces: 无新导出

- [ ] **Step 1: 替换改写与点击逻辑**

- 顶部 `import { resolveImageSrc, resolveAssetHref } from "./preview-links.ts";`（若 `build.mjs` 打包时 import 带 `.ts` 与现有 style 不符，查看 `editor.ts` 现有 import 写法并保持一致；esbuild 两者都接受）。
- `rewriteAssets` 改为：

```ts
const rewriteAssets = () => {
  for (const img of Array.from(article.querySelectorAll("img"))) {
    const src = img.getAttribute("src") ?? "";
    if (src === "") continue;
    const next = resolveImageSrc(src, assetsBase);
    if (next !== src) img.setAttribute("src", next);
  }
  for (const a of Array.from(article.querySelectorAll("a"))) {
    const href = a.getAttribute("href") ?? "";
    const next = resolveAssetHref(href, assetsBase);
    if (next !== href) a.setAttribute("href", next);
  }
};
```

- 点击委托：`if (/^https?:/i.test(href) || href.startsWith(assetsBase)) window.open(href, "_blank", "noopener,noreferrer");`（`assetBase` 为空时 `startsWith("")` 会误开所有链接，改为 `assetsBase !== "" && href.startsWith(assetsBase)`）。
- 注释同步说明 `a[href]` 相对资产链接也补前缀、点击新标签打开。

- [ ] **Step 2: 跑测试与构建**

Run: `cd web && npm test && node build.mjs`
Expected: PASS；`git status --short` 显示 `web/src/preview-frame.ts` 与 `web/dist/preview-frame.js`（可能带动其他产物 hash 变化，一并提交）。

- [ ] **Step 3: 提交**

```bash
git add web/src/preview-frame.ts web/dist
git commit -m "feat: open attachment links from editor preview in a new tab"
```

---

### Task 9: 全量验证与手动冒烟

**Files:** 无新增；如有 README 文案遗漏（`docs` 可补），在本任务修正。

- [ ] **Step 1: 静态与自动化检查**

Run:
```bash
gofmt -l internal
go vet ./...
go test ./...
cd web && npm test && node build.mjs
```
Expected: `gofmt -l` 无输出；vet 通过；全部 Go/前端测试 PASS；构建成功且 `git status --short` 不再有未提交的 dist 变化（若重建产生差异，回到对应任务修正后提交）。

- [ ] **Step 2: 手动冒烟（本地起服务）**

Run: `go run ./cmd/notebook`（按 README 启动说明，使用临时数据目录），宿主浏览器操作并确认：
1. 管理员打开 `/admin/uploads`：默认列表与 100 MB 显示；改成 `pdf doc zip` 与 1 MB 保存，出现「上传设置已保存」。
2. 普通用户编辑器：工具栏最左有「上传文件」；多选一个 200 KB PDF 和一个 2 MB ZIP，状态栏依次显示「上传中 1/2…」「上传中 2/2…」，PDF 插入 `[原文件名.pdf](assets/…)`，ZIP 被跳过并提示超过上限。
3. 拖入一个 PDF、粘贴一张截图：PDF 插入链接，截图插入 `![]`；把列表清空后刷新编辑器，上传按钮禁用且标题为「附件上传已关闭」，粘贴截图仍可用。
4. 保存后打开成品页 `/n/{id}/`：点击附件链接下载；PDF 在新标签内联打开。
5. 编辑器预览（看模式）里点击附件链接：新标签打开下载，不顶掉预览框。
6. 生成单篇分享链接 `/s/{token}` 打开：附件链接可下载。
7. 管理页输入 `101` MB 与非法扩展名 `pdf, exe/`：400 回显错误且原文保留。

- [ ] **Step 3: 提交剩余改动（若有）**

```bash
git add -A
git commit -m "docs: update upload notes after manual smoke"
```

（若 Step 2 无文档改动则跳过本步，不要提交空 commit。）
