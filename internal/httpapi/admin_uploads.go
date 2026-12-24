package httpapi

// The upload policy page: a no-JS form that edits the stored upload.Policy.
// Saving redirects with a flash so a reload cannot re-submit the form.

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"

	"notebook/internal/auth"
	"notebook/internal/store"
	"notebook/internal/upload"
)

type adminUploadsPageData struct {
	basePage
	ExtensionsText string
	MaxMBText      string
	Error          string
	OK             string
}

// handleAdminUploadsPage renders GET /admin/uploads.
func (s *Server) handleAdminUploadsPage(w http.ResponseWriter, r *http.Request) {
	u, ok := s.adminPageActor(w, r)
	if !ok {
		return
	}
	p := s.uploadPolicy(r.Context())
	flash := ""
	if r.URL.Query().Get("done") == "saved" {
		flash = "上传设置已保存，下一次上传立即生效。"
	}
	s.renderAdminUploads(w, r, u, http.StatusOK, p.ExtensionsText(), strconv.Itoa(p.MaxMB()), "", flash)
}

// handleAdminSaveUploadsPage implements POST /admin/uploads.
func (s *Server) handleAdminSaveUploadsPage(w http.ResponseWriter, r *http.Request) {
	u, ok := s.adminPageActor(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, loginBodyLimit)
	if err := r.ParseForm(); err != nil {
		status := http.StatusBadRequest
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		p := s.uploadPolicy(r.Context())
		s.renderAdminUploads(w, r, u, status, p.ExtensionsText(), strconv.Itoa(p.MaxMB()), "请求格式不对，重新提交一次。", "")
		return
	}

	extText := r.PostFormValue("extensions")
	maxText := r.PostFormValue("maxMB")
	p, err := upload.ParseForm(extText, maxText)
	if err != nil {
		// Validation failed: re-render with the admin's own submitted text,
		// not the stored policy, so the bad field can be corrected in place.
		switch {
		case errors.Is(err, upload.ErrExtensions):
			s.renderAdminUploads(w, r, u, http.StatusBadRequest, extText, maxText,
				"扩展名只能包含字母和数字（1–10 位），用逗号、空格或换行分隔。", "")
		case errors.Is(err, upload.ErrMaxBytes):
			s.renderAdminUploads(w, r, u, http.StatusBadRequest, extText, maxText,
				"单文件上限必须是 1–100 之间的整数 MB。", "")
		default:
			log.Printf("httpapi: admin uploads: parse form: %v", err)
			http.Error(w, "保存失败，刷新重试。", http.StatusInternalServerError)
		}
		return
	}
	if err := s.saveUploadPolicy(r.Context(), p); err != nil {
		log.Printf("httpapi: admin uploads: save policy: %v", err)
		http.Error(w, "保存失败，刷新重试。", http.StatusInternalServerError)
		return
	}
	s.recordAudit(r, actorFrom(r), store.AuditUploadPolicy, "upload")
	http.Redirect(w, r, "/admin/uploads?done=saved", http.StatusSeeOther)
}

// renderAdminUploads renders the upload policy page with the given form values
// and outcome messages.
func (s *Server) renderAdminUploads(w http.ResponseWriter, r *http.Request, actor auth.User, status int, extText, maxText, msg, ok string) {
	nonce, err := newNonce()
	if err != nil {
		http.Error(w, "页面渲染失败", http.StatusInternalServerError)
		return
	}
	data := adminUploadsPageData{
		basePage:       newBasePage(actor, "上传 · 笔记", "uploads", nonce),
		ExtensionsText: extText,
		MaxMBText:      maxText,
		Error:          msg,
		OK:             ok,
	}
	w.Header().Set("Cache-Control", "no-store")
	writePage(w, status, "admin_uploads", fmt.Sprintf(appCSP, nonce), data)
}
