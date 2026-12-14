package handler

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"otapp/internal/config"
)

const adminCookieName = "ota_admin_token"

func (s *Server) signToken(expUnix int64) string {
	payload := strconv.FormatInt(expUnix, 10)
	mac := hmac.New(sha256.New, []byte(s.cfg.SessionSecret()))
	_, _ = mac.Write([]byte(payload))
	sig := hex.EncodeToString(mac.Sum(nil))
	return payload + "." + sig
}

func (s *Server) verifyToken(token string) bool {
	if !s.cfg.HasAdminCredentials() {
		return false
	}
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return false
	}
	expUnix, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || time.Now().Unix() > expUnix {
		return false
	}
	expected := s.signToken(expUnix)
	return subtle.ConstantTimeCompare([]byte(token), []byte(expected)) == 1
}

func (s *Server) isAuthenticated(r *http.Request) bool {
	if c, err := r.Cookie(adminCookieName); err == nil && s.verifyToken(c.Value) {
		return true
	}
	return s.hasAdminBearerToken(r)
}

func (s *Server) hasAdminBearerToken(r *http.Request) bool {
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		tok := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		return s.verifyToken(tok)
	}
	return false
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.isAuthenticated(r) {
			writeJSONError(w, http.StatusUnauthorized, "未登录或登录已过期")
			return
		}
		next(w, r)
	}
}

func (s *Server) issueAuthCookie(w http.ResponseWriter, r *http.Request) (string, time.Time) {
	exp := time.Now().Add(7 * 24 * time.Hour)
	token := s.signToken(exp.Unix())

	isHTTPS := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{
		Name:     adminCookieName,
		Value:    token,
		Path:     "/",
		Expires:  exp,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPS,
	})
	return token, exp
}

// AdminSetupCode is for the operator's startup log while setup is pending.
func (s *Server) AdminSetupCode() string {
	if s.cfg.HasAdminCredentials() {
		return ""
	}
	return s.setupCode
}

func (s *Server) handleAdminSetup(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	code := s.AdminSetupCode()
	if code == "" {
		writeJSONError(w, http.StatusConflict, "管理员账号已设置，请登录")
		return
	}
	var req struct {
		Code     string `json:"setup_code"`
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(req.Code)), []byte(code)) != 1 {
		writeJSONError(w, http.StatusForbidden, "初始化码无效")
		return
	}
	switch err := s.cfg.InitializeAdmin(s.store, req.Username, req.Password); {
	case errors.Is(err, config.ErrAdminAlreadyConfigured):
		writeJSONError(w, http.StatusConflict, "管理员账号已设置，请登录")
	case errors.Is(err, config.ErrInvalidAdminCredentials):
		writeJSONError(w, http.StatusBadRequest, err.Error())
	case err != nil:
		writeJSONError(w, http.StatusInternalServerError, "保存管理员账号失败")
	default:
		s.issueAuthCookie(w, r)
		writeJSON(w, http.StatusCreated, map[string]string{"message": "管理员账号已设置"})
	}
}

func (s *Server) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	if !s.cfg.HasAdminCredentials() {
		writeJSONError(w, http.StatusBadRequest, "尚未初始化管理员账号，请先完成设置")
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if !s.cfg.CheckAdminCredentials(req.Username, req.Password) {
		writeJSONError(w, http.StatusUnauthorized, "账号或密码错误")
		return
	}

	token, exp := s.issueAuthCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]string{
		"token":   token,
		"message": fmt.Sprintf("登录成功，有效期至 %s", exp.Format("2006-01-02 15:04")),
	})
}

func (s *Server) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     adminCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, map[string]string{"message": "已退出登录"})
}
