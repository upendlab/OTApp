package handler

import (
	"crypto/rand"
	"embed"
	"encoding/json"
	"html/template"
	"net/http"
	"strings"
	"sync"
	"time"

	"otapp/internal/config"
	"otapp/internal/db"
	"otapp/internal/signer"
)

type Server struct {
	requests   sync.RWMutex
	draining   bool
	stats      requestStats
	uploads    chan struct{}
	maxPackage int64
	pool       devicePool
	cfg        *config.Config
	store      *db.Store
	signer     *signer.Manager
	landing    *template.Template
	unavail    *template.Template
	admin      *template.Template
	mux        *http.ServeMux
	setupCode  string
}

func NewServer(cfg *config.Config, store *db.Store, sig *signer.Manager, webFS embed.FS) (*Server, error) {
	landingTmpl, err := template.ParseFS(webFS, "web/landing.html")
	if err != nil {
		return nil, err
	}
	unavailTmpl, err := template.ParseFS(webFS, "web/unavailable.html")
	if err != nil {
		return nil, err
	}
	adminTmpl, err := template.ParseFS(webFS, "web/admin.html")
	if err != nil {
		return nil, err
	}

	if err := cfg.SyncWithStore(store); err != nil {
		return nil, err
	}

	limit, err := packageLimit()
	if err != nil {
		return nil, err
	}
	s := &Server{uploads: make(chan struct{}, 2), maxPackage: limit,
		cfg:     cfg,
		store:   store,
		signer:  sig,
		landing: landingTmpl,
		unavail: unavailTmpl,
		admin:   adminTmpl,
		mux:     http.NewServeMux(),
	}
	if !cfg.HasAdminCredentials() {
		s.setupCode = rand.Text()
	}
	s.registerRoutes()
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.requests.RLock()
	defer s.requests.RUnlock()
	if s.draining {
		http.Error(w, "服务正在关闭", 503)
		return
	}
	start := time.Now()
	defer func() { s.stats.record(r.Pattern, time.Since(start)) }()
	s.mux.ServeHTTP(w, r)
}

func (s *Server) registerRoutes() {
	// Public OTA routes
	s.mux.HandleFunc("GET /{$}", s.handleRoot)
	s.mux.HandleFunc("GET /s/{platform}/{id}", s.handleLanding)
	s.mux.HandleFunc("GET /s/{id}", s.handleLanding)
	s.mux.HandleFunc("GET /install", s.handleInstallCompat)
	s.mux.HandleFunc("GET /udid.mobileconfig", s.handleMobileconfig)
	s.mux.HandleFunc("POST /callback", s.handleCallback)
	s.mux.HandleFunc("GET /api/apps/{identifier}/releases", s.handleAppReleases)
	s.mux.HandleFunc("GET /api/projects/{project}/{platform}/releases", s.handleProjectReleases)
	s.mux.HandleFunc("GET /api/status", s.handleStatus)
	s.mux.HandleFunc("POST /api/retry", s.handleRetry)
	s.mux.HandleFunc("GET /manifest/{file}", s.handleManifest)
	s.mux.HandleFunc("GET /download/{file}", s.handleDownload)
	// Go's GET pattern also matches HEAD. Some CDN cache misses forward HEAD as GET.
	s.mux.HandleFunc("GET "+esaAPKVerificationPrefix+"/download/{file}", s.handleESAVerifyAPK)
	s.mux.HandleFunc("GET /icons/{appId}/{file}", s.handleReleaseIcon)
	s.mux.HandleFunc("GET /icons/{file}", s.handleIcon)
	s.mux.HandleFunc("GET /api/qrcode/{id}", s.handleQRCode)

	// Admin UI & APIs
	s.mux.HandleFunc("GET /admin", s.handleAdminPage)
	s.mux.HandleFunc("POST /api/admin/login", s.handleAdminLogin)
	s.mux.HandleFunc("POST /api/admin/setup", s.handleAdminSetup)
	s.mux.HandleFunc("POST /api/admin/logout", s.handleAdminLogout)
	s.mux.HandleFunc("POST /api/admin/packages/update", s.handleAdminUpdatePackage)
	s.mux.HandleFunc("POST /api/admin/projects", s.requireAuth(s.handleAdminSaveProject))
	s.mux.HandleFunc("PATCH /api/admin/projects/{id}", s.requireAuth(s.handleAdminSaveProject))
	s.mux.HandleFunc("PUT /api/admin/projects/{id}/apps/{platform}", s.requireAuth(s.handleAdminSetProjectApp))
	s.mux.HandleFunc("GET /api/admin/metrics", s.requireAuth(s.handleMetrics))
	s.mux.HandleFunc("GET /api/admin/apps", s.requireAuth(s.handleAdminListApps))
	s.mux.HandleFunc("POST /api/admin/apps", s.requireAuth(s.handleAdminUploadApp))
	s.mux.HandleFunc("PATCH /api/admin/apps/{id}", s.requireAuth(s.handleAdminUpdateInfo))
	s.mux.HandleFunc("GET /api/admin/apps/{id}/releases/{releaseId}/download", s.requireAuth(s.handleAdminReleaseDownload))
	s.mux.HandleFunc("GET /api/admin/apps/{id}/releases", s.requireAuth(s.handleAdminListReleases))
	s.mux.HandleFunc("POST /api/admin/apps/{id}/releases", s.requireAuth(s.handleAdminReplacePackage))
	s.mux.HandleFunc("PATCH /api/admin/apps/{id}/releases/{releaseId}", s.requireAuth(s.handleAdminUpdateRelease))
	s.mux.HandleFunc("PUT /api/admin/apps/{id}/releases/{releaseId}/icon", s.requireAuth(s.handleAdminUpdateReleaseIcon))
	s.mux.HandleFunc("POST /api/admin/apps/{id}/releases/{releaseId}/signing", s.requireAuth(s.handleAdminUpdateReleaseSigning))
	s.mux.HandleFunc("POST /api/admin/apps/{id}/releases/{releaseId}/activate", s.requireAuth(s.handleAdminActivateRelease))
	s.mux.HandleFunc("DELETE /api/admin/apps/{id}/releases/{releaseId}", s.requireAuth(s.handleAdminDeleteRelease))
	s.mux.HandleFunc("POST /api/admin/apps/{id}/signing", s.requireAuth(s.handleAdminUpdateAppSigning))
	s.mux.HandleFunc("PUT /api/admin/apps/{id}/ipa", s.requireAuth(s.handleAdminReplacePackage))
	s.mux.HandleFunc("PUT /api/admin/apps/{id}/package", s.requireAuth(s.handleAdminReplacePackage))
	s.mux.HandleFunc("PUT /api/admin/apps/{id}/icon", s.requireAuth(s.handleAdminUpdateIcon))
	s.mux.HandleFunc("PATCH /api/admin/apps/{id}/status", s.requireAuth(s.handleAdminToggleStatus))
	s.mux.HandleFunc("DELETE /api/admin/apps/{id}", s.requireAuth(s.handleAdminDeleteApp))
	s.mux.HandleFunc("GET /api/admin/devices", s.requireAuth(s.handleAdminListDevices))
	s.mux.HandleFunc("POST /api/admin/devices/sync", s.requireAuth(s.handleAdminListDevices))
	s.mux.HandleFunc("GET /api/admin/settings", s.requireAuth(s.handleAdminGetSettings))
	s.mux.HandleFunc("PUT /api/admin/settings", s.requireAuth(s.handleAdminUpdateSettings))
	s.mux.HandleFunc("POST /api/admin/settings/upload-cert", s.requireAuth(s.handleAdminUploadCert))
	s.mux.HandleFunc("GET /api/admin/certs", s.requireAuth(s.handleAdminListCertProfiles))
	s.mux.HandleFunc("POST /api/admin/certs", s.requireAuth(s.handleAdminCreateCertProfile))
	s.mux.HandleFunc("PUT /api/admin/certs/{certId}", s.requireAuth(s.handleAdminUpdateCertProfile))
	s.mux.HandleFunc("POST /api/admin/certs/{certId}/activate", s.requireAuth(s.handleAdminActivateCertProfile))
	s.mux.HandleFunc("DELETE /api/admin/certs/{certId}", s.requireAuth(s.handleAdminDeleteCertProfile))
	s.mux.HandleFunc("GET /api/admin/backups", s.requireAuth(s.handleAdminListBackups))
	s.mux.HandleFunc("POST /api/admin/backups", s.requireAuth(s.handleAdminCreateBackup))
	s.mux.HandleFunc("GET /api/admin/backups/{slot}/download", s.requireAuth(s.handleAdminDownloadBackup))
}

func (s *Server) baseURL(r *http.Request) string {
	scheme := "https"
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		scheme = strings.Split(proto, ",")[0]
	} else if r.TLS == nil && (strings.HasPrefix(r.Host, "localhost") || strings.HasPrefix(r.Host, "127.0.0.1")) {
		scheme = "http"
	}
	host := r.Host
	if fwdHost := r.Header.Get("X-Forwarded-Host"); fwdHost != "" {
		host = strings.Split(fwdHost, ",")[0]
	}
	return s.cfg.BaseURL(strings.TrimSpace(scheme), strings.TrimSpace(host))
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"code": "OK", "message": "success", "data": value})
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	code := "INTERNAL_ERROR"
	switch status {
	case http.StatusBadRequest:
		code = "BAD_REQUEST"
	case http.StatusUnauthorized:
		code = "UNAUTHORIZED"
	case http.StatusForbidden:
		code = "FORBIDDEN"
	case http.StatusNotFound:
		code = "NOT_FOUND"
	case http.StatusConflict:
		code = "CONFLICT"
	case http.StatusRequestEntityTooLarge:
		code = "PAYLOAD_TOO_LARGE"
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code": code, "message": message, "data": nil,
	})
}

// Drain waits for handlers that are still unwinding after a forced connection close.
func (s *Server) Drain() {
	s.requests.Lock()
	defer s.requests.Unlock()
	s.draining = true
}
