package httpapi

// Administrative pages: the no-JS counterpart of /api/admin/users.
//
// The two actions that mint a credential (creating an account, resetting a
// password) render the page with the temp password in the body instead of
// redirecting, because a redirect is the one place it would be lost. The page
// is marked no-store for the same reason. Enabling and disabling redirect back
// with a flash so a reload cannot flip the switch a second time.

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"notebook/internal/account"
	"notebook/internal/auth"
	"notebook/internal/store"
)

// adminUser is one row of the users table as the page shows it.
type adminUser struct {
	ID                string
	Username          string
	Role              string
	Status            string
	Disabled          bool
	Created           string
	CreatedDatetime   string
	LastLogin         string
	LastLoginDatetime string
}

type adminPageData struct {
	basePage
	Users []adminUser

	// Error is a red line above the table; OK is a quiet success line.
	Error string
	OK    string

	// TempPassword is set only by create and reset. When it is set the page
	// also shows NoticeTitle (who the password belongs to) and hides the rest
	// of the success chatter.
	NoticeTitle  string
	TempUsername string
	TempPassword string
}

// adminPageActor resolves the caller and refuses anyone who is not an enabled
// administrator, answering exactly like a missing page for everyone else.
func (s *Server) adminPageActor(w http.ResponseWriter, r *http.Request) (auth.User, bool) {
	u, ok := s.pageUser(w, r)
	if !ok {
		return auth.User{}, false
	}
	if u.Role != store.RoleAdmin {
		s.renderNotFound(w, r, u)
		return auth.User{}, false
	}
	if s.db == nil {
		http.Error(w, "服务还没准备好，稍后重试。", http.StatusServiceUnavailable)
		return auth.User{}, false
	}
	return u, true
}

// handleAdminUsersPage renders GET /admin/users.
func (s *Server) handleAdminUsersPage(w http.ResponseWriter, r *http.Request) {
	u, ok := s.adminPageActor(w, r)
	if !ok {
		return
	}
	flash := ""
	switch r.URL.Query().Get("done") {
	case "disabled":
		flash = "账号已停用，它现在的登录状态已经退出。"
	case "enabled":
		flash = "账号已启用。"
	}
	s.renderAdmin(w, r, u, http.StatusOK, "", flash, "", "", "")
}

// handleAdminCreateUserPage implements POST /admin/users.
func (s *Server) handleAdminCreateUserPage(w http.ResponseWriter, r *http.Request) {
	u, ok := s.adminPageActor(w, r)
	if !ok {
		return
	}
	if !s.parseAdminForm(w, r, u) {
		return
	}
	username, err := account.NormalizeUsername(r.PostFormValue("username"))
	if err != nil {
		s.renderAdmin(w, r, u, http.StatusBadRequest,
			"用户名��� 3–32 个字符，只能用 a–z、0–9、下划线或连字符。", "", "", "", "")
		return
	}
	role, ok := parseRole(r.PostFormValue("role"))
	if !ok {
		s.renderAdmin(w, r, u, http.StatusBadRequest, "角色只能是成员或管理员。", "", "", "", "")
		return
	}

	tempPassword, err := account.NewTempPassword()
	if err != nil {
		log.Printf("httpapi: admin page: temp password: %v", err)
		http.Error(w, "账号创建失败，刷新重试。", http.StatusInternalServerError)
		return
	}
	hash, err := auth.HashPassword(tempPassword)
	if err != nil {
		log.Printf("httpapi: admin page: hash temp password: %v", err)
		http.Error(w, "账号创建失败，刷新重试。", http.StatusInternalServerError)
		return
	}
	id, err := account.NewUserID()
	if err != nil {
		log.Printf("httpapi: admin page: user id: %v", err)
		http.Error(w, "账号创建失败，刷新重试。", http.StatusInternalServerError)
		return
	}

	created := store.User{ID: id, Username: username, Hash: hash, Role: role, CreatedAt: time.Now().UTC()}
	if err := s.db.CreateUser(r.Context(), created); err != nil {
		if errors.Is(err, store.ErrDuplicate) {
			s.renderAdmin(w, r, u, http.StatusConflict, "这个用户名已经有人用了，换一个。", "", "", "", "")
			return
		}
		log.Printf("httpapi: admin page: create user %q: %v", username, err)
		http.Error(w, "账号创建失败，刷新重试。", http.StatusInternalServerError)
		return
	}
	s.recordAudit(r, actorFrom(r), store.AuditCreateUser, created.ID)

	s.renderAdmin(w, r, u, http.StatusOK, "",
		"", "已创建账号 "+username, username, tempPassword)
}

// handleAdminResetPasswordPage implements POST /admin/users/{id}/reset.
func (s *Server) handleAdminResetPasswordPage(w http.ResponseWriter, r *http.Request) {
	u, ok := s.adminPageActor(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	target, err := s.db.UserByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.renderAdmin(w, r, u, http.StatusNotFound, "没有这个账号，可能已经被删掉了。", "", "", "", "")
			return
		}
		log.Printf("httpapi: admin page: read user %q: %v", id, err)
		http.Error(w, "密码重置失败，刷新重试。", http.StatusInternalServerError)
		return
	}

	tempPassword, err := account.NewTempPassword()
	if err != nil {
		log.Printf("httpapi: admin page: temp password: %v", err)
		http.Error(w, "密码重置失败，刷新重试。", http.StatusInternalServerError)
		return
	}
	hash, err := auth.HashPassword(tempPassword)
	if err != nil {
		log.Printf("httpapi: admin page: hash temp password: %v", err)
		http.Error(w, "密码重置失败，刷新重试。", http.StatusInternalServerError)
		return
	}

	// One transaction: the new hash, the revocation of the user's other
	// sessions and the audit row commit together or not at all.
	if err := s.db.ResetUserPassword(r.Context(), target.ID, hash, actorFrom(r)); err != nil {
		log.Printf("httpapi: admin page: reset password of %q: %v", target.ID, err)
		http.Error(w, "密码重置失败，刷新重试。", http.StatusInternalServerError)
		return
	}

	s.renderAdmin(w, r, u, http.StatusOK, "",
		"", "已重置 "+target.Username+" 的密码", target.Username, tempPassword)
}

// handleAdminToggleUserPage implements POST /admin/users/{id}/toggle.
func (s *Server) handleAdminToggleUserPage(w http.ResponseWriter, r *http.Request) {
	u, ok := s.adminPageActor(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	target, err := s.db.UserByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.renderAdmin(w, r, u, http.StatusNotFound, "没有这个账号，可能已经被删掉了。", "", "", "", "")
			return
		}
		log.Printf("httpapi: admin page: read user %q: %v", id, err)
		http.Error(w, "操作失败，刷新重试。", http.StatusInternalServerError)
		return
	}
	// Disabling yourself would lock the only person who can undo it out of the
	// admin page; ask another administrator to do it instead.
	if target.ID == u.ID {
		s.renderAdmin(w, r, u, http.StatusBadRequest, "不能停用自己的账号。", "", "", "", "")
		return
	}

	disabled := !target.Disabled
	if err := s.db.SetUserDisabledGuarded(r.Context(), target.ID, disabled); err != nil {
		if errors.Is(err, store.ErrLastAdmin) {
			s.renderAdmin(w, r, u, http.StatusConflict,
				"这是最后一位启用中的管理员，停用后就没人能管理账号了。", "", "", "", "")
			return
		}
		log.Printf("httpapi: admin page: set disabled of %q: %v", target.ID, err)
		http.Error(w, "操作失败，刷新重试。", http.StatusInternalServerError)
		return
	}
	// Session resolution already refuses a disabled user, but dropping the rows
	// keeps a stale cookie from lingering around.
	if err := s.db.DeleteUserSessions(r.Context(), target.ID); err != nil {
		log.Printf("httpapi: admin page: delete sessions of %q: %v", target.ID, err)
	}
	action, done := store.AuditEnableUser, "enabled"
	if disabled {
		action, done = store.AuditDisableUser, "disabled"
	}
	s.recordAudit(r, actorFrom(r), action, target.ID)

	http.Redirect(w, r, "/admin/users?done="+done, http.StatusSeeOther)
}

// parseAdminForm bounds and reads the posted form. On failure it has already
// rendered the page with the error, so the caller only has to return.
func (s *Server) parseAdminForm(w http.ResponseWriter, r *http.Request, actor auth.User) bool {
	r.Body = http.MaxBytesReader(w, r.Body, loginBodyLimit)
	if err := r.ParseForm(); err != nil {
		status := http.StatusBadRequest
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		s.renderAdmin(w, r, actor, status, "请求格式不对，重新提交一次。", "", "", "", "")
		return false
	}
	return true
}

// renderAdmin loads the user list and renders the page. Every field is
// optional so each caller passes only what its outcome needs.
func (s *Server) renderAdmin(w http.ResponseWriter, r *http.Request, actor auth.User, status int, msg, ok, noticeTitle, tempUsername, tempPassword string) {
	nonce, err := newNonce()
	if err != nil {
		http.Error(w, "页面渲染失败", http.StatusInternalServerError)
		return
	}
	data := adminPageData{
		basePage:     newBasePage(actor, "用户 · 笔记", "admin", nonce),
		Error:        msg,
		OK:           ok,
		NoticeTitle:  noticeTitle,
		TempUsername: tempUsername,
		TempPassword: tempPassword,
	}
	users, err := s.adminUserRows(r, actor)
	if err != nil {
		log.Printf("httpapi: admin page: list users: %v", err)
		http.Error(w, "用户列表加载失败，刷新重试。", http.StatusInternalServerError)
		return
	}
	data.Users = users

	// A temp password must never be stored by a proxy or the browser cache.
	w.Header().Set("Cache-Control", "no-store")
	writePage(w, status, "admin", fmt.Sprintf(appCSP, nonce), data)
}

// adminUserRows reads every other account, newest last.
func (s *Server) adminUserRows(r *http.Request, actor auth.User) ([]adminUser, error) {
	rows, err := s.db.QueryContext(r.Context(),
		"SELECT id, username, role, disabled, created_at, last_login_at FROM users WHERE id <> ? "+
			"ORDER BY created_at, username", actor.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []adminUser
	for rows.Next() {
		var (
			id        string
			username  string
			role      string
			disabled  int
			createdAt string
			lastLogin sql.NullString
		)
		if err := rows.Scan(&id, &username, &role, &disabled, &createdAt, &lastLogin); err != nil {
			return nil, err
		}
		item := adminUser{
			ID:       id,
			Username: username,
			Role:     "成员",
			Status:   "正常",
			Disabled: disabled != 0,
		}
		if role == store.RoleAdmin {
			item.Role = "管理员"
		}
		if item.Disabled {
			item.Status = "已停用"
		}
		if t, err := time.Parse(time.RFC3339, createdAt); err == nil {
			item.Created = t.Local().Format("2006-01-02")
			item.CreatedDatetime = t.UTC().Format(time.RFC3339)
		} else {
			item.Created = createdAt
		}
		if lastLogin.Valid && lastLogin.String != "" {
			if t, err := time.Parse(time.RFC3339, lastLogin.String); err == nil {
				item.LastLogin = t.Local().Format("2006-01-02 15:04")
				item.LastLoginDatetime = t.UTC().Format(time.RFC3339)
			} else {
				item.LastLogin = lastLogin.String
			}
		}
		out = append(out, item)
	}
	return out, rows.Err()
}
