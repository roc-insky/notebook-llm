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
		"pdf, doc, docx",             // 默认列表回显
		`value="100"`,                // 默认上限
		"100 MB",                     // 页面上限说明
		`aria-current="page">上传</a>`, // admin nav entry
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

func TestAdminUploadsSavesEmptyList(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)
	rec := postPageForm(e, &admin, "/admin/uploads", url.Values{"extensions": {"  "}, "maxMB": {"5"}})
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
	if len(p.Extensions) != 0 || p.MaxBytes != 5<<20 {
		t.Fatalf("saved policy = %+v", p)
	}
	rec = serveAs(e, admin, http.MethodGet, "/admin/uploads")
	if !strings.Contains(rec.Body.String(), `value="5"`) {
		t.Fatalf("saved policy not echoed: %s", rec.Body.String())
	}
}

func TestAdminUploadsRejectsInvalidInput(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)

	// First rejection with no stored policy: invalid input must not write one.
	rec := postPageForm(e, &admin, "/admin/uploads", url.Values{"extensions": {"pdf, exe/"}, "maxMB": {"10"}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "扩展名") {
		t.Fatalf("bad extension = %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "pdf, exe/") || !strings.Contains(rec.Body.String(), `value="10"`) {
		t.Fatalf("submitted text not preserved on bad extension: %s", rec.Body.String())
	}
	if _, ok, _ := e.DB.Setting(context.Background(), upload.SettingKey); ok {
		t.Fatalf("invalid input wrote the setting")
	}

	// A stored policy makes the fallback visible: the 400 page must echo the
	// submitted fields, not the stored policy, and must leave the stored row
	// untouched.
	if err := e.DB.SetSetting(context.Background(), upload.SettingKey, `{"extensions":["zip"],"maxBytes":2097152}`); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	rec = postPageForm(e, &admin, "/admin/uploads", url.Values{"extensions": {"pdf, exe/"}, "maxMB": {"10"}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "扩展名") {
		t.Fatalf("bad extension with stored policy = %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "pdf, exe/") || !strings.Contains(rec.Body.String(), `value="10"`) {
		t.Fatalf("stored policy replaced the submitted text: %s", rec.Body.String())
	}
	rec = postPageForm(e, &admin, "/admin/uploads", url.Values{"extensions": {"pdf"}, "maxMB": {"101"}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "1–100") {
		t.Fatalf("bad max = %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `value="101"`) || !strings.Contains(rec.Body.String(), ">pdf</textarea>") {
		t.Fatalf("submitted text not preserved on bad max: %s", rec.Body.String())
	}
	raw, ok, err := e.DB.Setting(context.Background(), upload.SettingKey)
	if err != nil || !ok || raw != `{"extensions":["zip"],"maxBytes":2097152}` {
		t.Fatalf("stored policy changed by invalid input: %q, %v, %v", raw, ok, err)
	}
}

func TestAdminUploadsAuditsSaveOnly(t *testing.T) {
	e := newTestServer(t)
	admin := e.newUser("admin", "admin-password-1", store.RoleAdmin)

	// A rejected submission must not write an audit row.
	rec := postPageForm(e, &admin, "/admin/uploads", url.Values{"extensions": {"pdf, exe/"}, "maxMB": {"10"}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad extension = %d %s", rec.Code, rec.Body.String())
	}
	var n int
	if err := e.DB.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM audit_log WHERE action = $1 AND target_id = $2",
		store.AuditUploadPolicy, "upload").Scan(&n); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	if n != 0 {
		t.Fatalf("audit rows after rejected save = %d, want 0", n)
	}

	// A successful save writes exactly one row with actor, action and target.
	rec = postPageForm(e, &admin, "/admin/uploads", url.Values{"extensions": {"pdf"}, "maxMB": {"1"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("save = %d %s", rec.Code, rec.Body.String())
	}
	if err := e.DB.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM audit_log WHERE action = $1 AND target_id = $2 AND actor_id = $3",
		store.AuditUploadPolicy, "upload", admin.ID).Scan(&n); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	if n != 1 {
		t.Fatalf("upload_policy audit rows = %d, want 1", n)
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
