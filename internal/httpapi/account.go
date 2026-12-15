package httpapi

// The account page and the password-change API. A user who was handed a
// temporary password can finally replace it themselves; the administrator
// reset flow stays the only other way to set one.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"notebook/internal/account"
	"notebook/internal/auth"
	"notebook/internal/store"
)

// passwordMinRunes is the self-service minimum. account.ValidatePassword is
// still applied as well, so this handler inherits every rule the account
// package owns; the limit is deliberately a rune count, not a byte count.
const passwordMinRunes = 10

// accountPageData is the template input for GET /account.
type accountPageData struct {
	basePage
	OK            bool
	Error         string
	ResetAt       string
	ResetDatetime string
	Tokens        []store.APIToken
	NewToken      string
	TokenNotice   string
}

// passwordChangeRequest is the JSON body of POST /api/password.
type passwordChangeRequest struct {
	CurrentPassword string `json:"currentPassword"`
	NewPassword     string `json:"newPassword"`
}

// validateNewPassword applies the new-password rules shared by the API and the
// form. It returns an empty code when next is acceptable. current is the
// plaintext current password that already verified, so comparing the two never
// needs the stored hash.
func validateNewPassword(current, next string) (code, message string) {
	if utf8.RuneCountInString(next) < passwordMinRunes {
		return "password_too_short", fmt.Sprintf("new password must be at least %d characters", passwordMinRunes)
	}
	if err := account.ValidatePassword(next); err != nil {
		return "invalid_password", "new password is not acceptable"
	}
	if next == current {
		return "password_unchanged", "new password must differ from the current one"
	}
	return "", ""
}

// formPasswordMessage translates a rule code for the HTML form. The wrong
// current password copy is the API's generic "wrong password" on purpose: the
// form must not say which half of the pair was wrong.
func formPasswordMessage(code string) string {
	switch code {
	case "password_too_short":
		return fmt.Sprintf("新密码至少需要 %d 个字符。", passwordMinRunes)
	case "password_unchanged":
		return "新密码不能和当前密码相同。"
	default:
		return "新密码不符合要求。"
	}
}

// sessionToken returns the raw session cookie value, or "" when the request has
// none. Authenticated routes always have one.
func sessionToken(r *http.Request) string {
	if c, err := r.Cookie(auth.CookieName); err == nil {
		return c.Value
	}
	return ""
}

// handlePassword implements POST /api/password. The caller is authenticated
// (the route wraps auth.RequireUser); a wrong current password is therefore 403,
// not 401. On success the password hash changes, every other session of the user
// is deleted, the calling session survives, and one change_password audit row is
// written in the same transaction.
func (s *Server) handlePassword(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if s.db == nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	body, ok := decodePasswordChange(w, r)
	if !ok {
		return
	}

	user, err := s.db.UserByID(r.Context(), u.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// The session outlived its account. Treat it as unauthenticated.
			writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		log.Printf("httpapi: change password: load user: %v", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if !auth.VerifyPassword(user.Hash, body.CurrentPassword) {
		writeError(w, http.StatusForbidden, "wrong_password", "wrong password")
		return
	}
	if code, message := validateNewPassword(body.CurrentPassword, body.NewPassword); code != "" {
		writeError(w, http.StatusBadRequest, code, message)
		return
	}

	hash, err := auth.HashPassword(body.NewPassword)
	if err != nil {
		log.Printf("httpapi: change password: hash: %v", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	token := sessionToken(r)
	if token == "" {
		// RequireUser resolved a user, so this only happens if the middleware
		// contract changes; refuse rather than revoking the caller's own session.
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if err := s.db.ChangeUserPassword(r.Context(), u.ID, hash, token); err != nil {
		log.Printf("httpapi: change password: %v", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

// decodePasswordChange reads a single strict JSON object. Unknown fields are
// refused so a typo like "new_password" cannot silently leave the old secret in
// place.
func decodePasswordChange(w http.ResponseWriter, r *http.Request) (passwordChangeRequest, bool) {
	var body passwordChangeRequest
	r.Body = http.MaxBytesReader(w, r.Body, loginBodyLimit)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body too large")
			return passwordChangeRequest{}, false
		}
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body")
		return passwordChangeRequest{}, false
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body must be a single JSON object")
		return passwordChangeRequest{}, false
	}
	return body, true
}

// handleAccountPage renders GET /account. The page itself is the no-JS path:
// the form posts back to the same path.
func (s *Server) handleAccountPage(w http.ResponseWriter, r *http.Request) {
	u, ok := s.pageUser(w, r)
	if !ok {
		return
	}
	notice := ""
	if r.URL.Query().Get("revoked") == "1" {
		notice = "token 已撤销，使用它的脚本会立即失效。"
	}
	s.renderAccountWithToken(w, r, u, http.StatusOK, "", r.URL.Query().Get("ok") == "1", "", notice)
}

// handleAccountTokenCreate implements POST /account/tokens, the no-JS form
// path for issuing a token. The new secret is rendered once, in the page
// response; it is not stored anywhere a later page load could recover.
func (s *Server) handleAccountTokenCreate(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		s.renderLogin(w, r, http.StatusUnauthorized, "请先登录，再创建 token。", "/account", "")
		return
	}
	if s.db == nil {
		http.Error(w, "服务还没准备好，稍后重试。", http.StatusServiceUnavailable)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, loginBodyLimit)
	if err := r.ParseForm(); err != nil {
		status := http.StatusBadRequest
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		s.renderAccount(w, r, u, status, "请求格式不对，重新提交一次。", false)
		return
	}
	name := strings.TrimSpace(r.PostFormValue("name"))
	if name == "" || utf8.RuneCountInString(name) > store.APITokenNameMaxRunes {
		s.renderAccount(w, r, u, http.StatusBadRequest,
			fmt.Sprintf("token 名称需要 1–%d 个字符。", store.APITokenNameMaxRunes), false)
		return
	}

	token, _, err := s.db.CreateAPIToken(r.Context(), u.ID, name)
	if err != nil {
		log.Printf("httpapi: account form: create API token: %v", err)
		http.Error(w, "token 创建失败，刷新重试。", http.StatusInternalServerError)
		return
	}
	s.renderAccountWithToken(w, r, u, http.StatusOK, "", false, token, "")
}

// handleAccountTokenRevoke implements POST /account/tokens/{id}/revoke. It
// redirects back to the page so a refresh does not resubmit the form.
func (s *Server) handleAccountTokenRevoke(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		s.renderLogin(w, r, http.StatusUnauthorized, "请先登录，再撤销 token。", "/account", "")
		return
	}
	if s.db == nil {
		http.Error(w, "服务还没准备好，稍后重试。", http.StatusServiceUnavailable)
		return
	}
	if err := s.db.RevokeAPIToken(r.Context(), u.ID, r.PathValue("id")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.Error(w, "token 不存在或已撤销。", http.StatusNotFound)
			return
		}
		log.Printf("httpapi: account form: revoke API token: %v", err)
		http.Error(w, "token 撤销失败，刷新重试。", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/account?revoked=1", http.StatusSeeOther)
}

// handleAccountSubmit implements POST /account, the progressive-enhancement form
// path. It mirrors the API rules but re-renders the page with an inline error
// instead of a JSON envelope, and redirects to /account?ok=1 on success.
func (s *Server) handleAccountSubmit(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		// A page GET redirects to the login form, but a form POST that has
		// already lost its session is refused: a redirect would silently drop
		// the submitted passwords and look like the change was accepted.
		s.renderLogin(w, r, http.StatusUnauthorized, "请先登录，再修改密码。", "/account", "")
		return
	}
	if s.db == nil {
		http.Error(w, "服务还没准备好，稍后重试。", http.StatusServiceUnavailable)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, loginBodyLimit)
	if err := r.ParseForm(); err != nil {
		status := http.StatusBadRequest
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		s.renderAccount(w, r, u, status, "请求格式不对，重新提交一次。", false)
		return
	}
	current := r.PostFormValue("currentPassword")
	next := r.PostFormValue("newPassword")
	repeat := r.PostFormValue("repeatPassword")

	user, err := s.db.UserByID(r.Context(), u.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.renderLogin(w, r, http.StatusUnauthorized, "请先登录，再修改密码。", "/account", "")
			return
		}
		log.Printf("httpapi: account form: load user: %v", err)
		http.Error(w, "密码修改失败，刷新重试。", http.StatusInternalServerError)
		return
	}
	if !auth.VerifyPassword(user.Hash, current) {
		// 表单是中文的，错误也得是中文；措辞仍不区分「密码错」和「账号没了」。
		s.renderAccount(w, r, u, http.StatusForbidden, "当前密码不正确。", false)
		return
	}
	if code, _ := validateNewPassword(current, next); code != "" {
		s.renderAccount(w, r, u, http.StatusBadRequest, formPasswordMessage(code), false)
		return
	}
	if next != repeat {
		s.renderAccount(w, r, u, http.StatusBadRequest, "两次输入的新密码不一致。", false)
		return
	}

	hash, err := auth.HashPassword(next)
	if err != nil {
		log.Printf("httpapi: account form: hash: %v", err)
		http.Error(w, "密码修改失败，刷新重试。", http.StatusInternalServerError)
		return
	}
	token := sessionToken(r)
	if token == "" {
		http.Error(w, "密码修改失败，刷新重试。", http.StatusInternalServerError)
		return
	}
	if err := s.db.ChangeUserPassword(r.Context(), u.ID, hash, token); err != nil {
		log.Printf("httpapi: account form: change password: %v", err)
		http.Error(w, "密码修改失败，刷新重试。", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/account?ok=1", http.StatusSeeOther)
}

// renderAccount renders the account page and, when audit_log has a
// reset_password row targeting this user, the local time of the newest one.
func (s *Server) renderAccount(w http.ResponseWriter, r *http.Request, u auth.User, status int, message string, ok bool) {
	s.renderAccountWithToken(w, r, u, status, message, ok, "", "")
}

// renderAccountWithToken is renderAccount plus the two states only the token
// forms produce: the one-time secret and the "revoked" notice.
func (s *Server) renderAccountWithToken(w http.ResponseWriter, r *http.Request, u auth.User, status int, message string, ok bool, newToken, notice string) {
	nonce, err := newNonce()
	if err != nil {
		http.Error(w, "页面渲染失败", http.StatusInternalServerError)
		return
	}
	data := accountPageData{
		basePage:    newBasePage(u, "账号 · 笔记", "account", nonce),
		OK:          ok,
		Error:       message,
		NewToken:    newToken,
		TokenNotice: notice,
	}
	if s.db != nil {
		entry, found, err := s.db.LastAudit(r.Context(), store.AuditResetPassword, u.ID)
		if err != nil {
			// The notice is informative; a database hiccup must not block the
			// form that fixes the temporary password.
			log.Printf("httpapi: account page: last reset audit: %v", err)
		} else if found {
			local := entry.At.Local()
			data.ResetAt = local.Format("2006-01-02 15:04")
			data.ResetDatetime = local.Format(time.RFC3339)
		}

		// The list is informative too: never replace the page with an error
		// because it could not be loaded.
		tokens, err := s.db.ListAPITokens(r.Context(), u.ID)
		if err != nil {
			log.Printf("httpapi: account page: list API tokens: %v", err)
		} else {
			data.Tokens = tokens
		}
	}
	writePage(w, status, "account", fmt.Sprintf(appCSP, nonce), data)
}
