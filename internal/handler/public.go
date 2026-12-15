package handler

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"otapp/internal/db"
	"otapp/internal/mobileconfig"
	"otapp/internal/qrcode"
	"otapp/internal/signer"
)

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/admin", http.StatusFound)
}

func (s *Server) renderUnavailable(w http.ResponseWriter, code int, title, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	_ = s.unavail.Execute(w, map[string]string{
		"Title":   title,
		"Message": message,
	})
}

func sharePath(app *db.App) string {
	return "/s/" + app.Platform + "/" + url.PathEscape(app.DistributionSlug())
}

func (s *Server) handleLanding(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id := strings.TrimSpace(r.PathValue("id"))
	platform := r.PathValue("platform")
	var app *db.App
	var err error
	if platform == "" {
		app, err = s.store.GetAppByShareSlug(id)
	} else {
		app, err = s.store.GetAppByDistributionSlug(platform, id)
	}
	if errors.Is(err, db.ErrNotFound) {
		s.renderUnavailable(w, http.StatusNotFound, "应用不存在", "该分享链接无效或应用已被删除。")
		return
	}
	if err != nil {
		s.renderUnavailable(w, http.StatusInternalServerError, "服务异常", "读取应用信息失败，请稍后重试。")
		return
	}
	if app.Status != 1 {
		s.renderUnavailable(w, http.StatusGone, "链接已失效", "该应用已被管理员下架，暂无法安装。")
		return
	}

	if app.FileSize == 0 && app.IPAPath != "" {
		if st, statErr := os.Stat(app.IPAPath); statErr == nil {
			app.FileSize = st.Size()
		}
	}

	udid := signer.SanitizeUDID(r.URL.Query().Get("udid"))
	hasIcon := false
	if app.IconPath != "" {
		if _, statErr := os.Stat(app.IconPath); statErr == nil {
			hasIcon = true
		}
	}

	initial := "A"
	if rRune, _ := utf8.DecodeRuneInString(app.Name); rRune != utf8.RuneError && rRune != 0 {
		initial = strings.ToUpper(string(rRune))
	}

	extText := packageExtension(app.Platform, app.FileName)

	shareURL := s.baseURL(r) + sharePath(app)
	uploadedAt := app.CreatedAt
	var activeRelease *db.AppRelease
	if app.ActiveReleaseID > 0 {
		release, err := s.store.GetRelease(app.ID, app.ActiveReleaseID)
		if err != nil {
			s.renderUnavailable(w, http.StatusInternalServerError, "服务异常", "读取当前版本失败，请稍后重试。")
			return
		}
		uploadedAt = release.CreatedAt
		activeRelease = release
	}
	// Old share pages still issue the ID filename used by installed QCS clients.
	projectURL := platform != "" && app.ProjectSlug != "" && id == app.ProjectSlug
	downloadURL := s.signedPackageURL(app, activeRelease, projectURL, time.Now())
	if app.Platform == db.PlatformWindows && downloadURL == "" {
		s.renderUnavailable(w, http.StatusNotFound, "暂无可用版本", "Windows 安装包暂不可用。")
		return
	}

	type historyView struct {
		ID           int64
		Version      string
		Build        string
		FileName     string
		FileSizeText string
		ReleaseNotes string
		CreatedAtISO string
		IconURL      string
	}
	var history []historyView
	if releases, relErr := s.store.ListReleases(app.ID); relErr == nil && len(releases) > 1 {
		for idx, rel := range releases {
			if (app.ActiveReleaseID > 0 && rel.ID == app.ActiveReleaseID) || (app.ActiveReleaseID == 0 && idx == 0) {
				continue
			}
			iconURL := ""
			if rel.IconPath != "" {
				if _, statErr := os.Stat(rel.IconPath); statErr == nil {
					iconURL = fmt.Sprintf("/icons/%s/%d.png", url.PathEscape(app.ID), rel.ID)
				}
			}
			history = append(history, historyView{
				ID:           rel.ID,
				Version:      rel.Version,
				Build:        rel.Build,
				FileName:     rel.FileName,
				FileSizeText: formatBytes(rel.FileSize),
				ReleaseNotes: rel.ReleaseNotes,
				CreatedAtISO: rel.CreatedAt.UTC().Format(time.RFC3339),
				IconURL:      iconURL,
			})
		}
	}

	type platformLink struct{ Path, Label string }
	var otherPlatforms []platformLink
	if app.ProjectID > 0 {
		for _, platform := range distributionPlatforms {
			if platform == app.Platform {
				continue
			}
			if other, err := s.store.GetProjectAppBySlug(platform, app.ProjectSlug); err == nil && other.Status == 1 {
				otherPlatforms = append(otherPlatforms, platformLink{sharePath(other), platformLabels[platform]})
			}
		}
	}
	shaShort := app.SHA256
	if len(shaShort) > 12 {
		shaShort = shaShort[:12]
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = s.landing.Execute(w, map[string]any{
		"App":            app,
		"UDID":           udid,
		"HasIcon":        hasIcon,
		"Initial":        initial,
		"IsAndroid":      app.Platform == db.PlatformAndroid,
		"IsWindows":      app.Platform == db.PlatformWindows,
		"PlatformLabel":  platformLabels[app.Platform],
		"ExtText":        extText,
		"ExtLabel":       strings.ToUpper(extText),
		"FileSizeText":   formatBytes(app.FileSize),
		"SHA256Short":    shaShort,
		"CreatedAtISO":   uploadedAt.UTC().Format(time.RFC3339),
		"ShareURL":       shareURL,
		"OtherPlatforms": otherPlatforms,
		"DownloadURL":    downloadURL,
		"History":        history,
	})
}

func (s *Server) handleInstallCompat(w http.ResponseWriter, r *http.Request) {
	appID := strings.TrimSpace(r.URL.Query().Get("app"))
	udid := signer.SanitizeUDID(r.URL.Query().Get("udid"))
	if appID == "" {
		apps, err := s.store.ListApps()
		if err == nil {
			for _, a := range apps {
				if a.Status == 1 {
					appID = a.ID
					break
				}
			}
		}
	}
	if appID == "" {
		s.renderUnavailable(w, http.StatusNotFound, "暂无可用应用", "请先在后台上传并启用应用。")
		return
	}
	app, err := s.store.GetApp(appID)
	if err != nil {
		s.renderUnavailable(w, http.StatusNotFound, "?????", "????????????")
		return
	}
	target := sharePath(app)
	if udid != "" {
		target += "?udid=" + url.QueryEscape(udid)
	}
	http.Redirect(w, r, target, http.StatusFound)
}

func (s *Server) handleMobileconfig(w http.ResponseWriter, r *http.Request) {
	appID := strings.TrimSpace(r.URL.Query().Get("app"))
	if appID == "" {
		http.Error(w, "missing app parameter", http.StatusBadRequest)
		return
	}
	app, err := s.store.GetApp(appID)
	if err != nil || app.Status != 1 {
		http.Error(w, "app not available", http.StatusNotFound)
		return
	}
	if app.Platform != db.PlatformIOS {
		http.Error(w, "mobileconfig is only for iOS apps", http.StatusBadRequest)
		return
	}

	mc := s.cfg.Snapshot().Mobileconfig
	callbackURL := s.baseURL(r) + "/callback?app=" + url.QueryEscape(app.ID)
	profileBytes, err := mobileconfig.BuildUDIDProfile(
		app.Name,
		mc.Organization,
		callbackURL,
		mc.SignCert,
		mc.SignKey,
		mc.SignChain,
	)
	if err != nil {
		http.Error(w, "failed to generate mobileconfig: "+err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/x-apple-aspen-config")
	w.Header().Set("Content-Disposition", `attachment; filename="udid.mobileconfig"`)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(profileBytes)
}

func (s *Server) handleCallback(w http.ResponseWriter, r *http.Request) {
	appID := strings.TrimSpace(r.URL.Query().Get("app"))
	if appID == "" {
		http.Error(w, "missing app parameter", http.StatusBadRequest)
		return
	}
	app, err := s.store.GetApp(appID)
	if err != nil || app.Status != 1 {
		http.Error(w, "app not available", http.StatusNotFound)
		return
	}
	if app.Platform != db.PlatformIOS {
		http.Error(w, "callback is only for iOS apps", http.StatusBadRequest)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 2*1024*1024))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	cb, err := mobileconfig.ParseCallbackPayload(body)
	if err != nil {
		http.Error(w, "invalid apple callback payload: "+err.Error(), http.StatusBadRequest)
		return
	}

	udid := signer.SanitizeUDID(cb.UDID)
	if udid == "" {
		http.Error(w, "invalid UDID", http.StatusBadRequest)
		return
	}

	s.signer.EnsureAsync(app, udid, cb.Product, cb.Version)

	redirectURL := s.baseURL(r) + sharePath(app) + "?udid=" + url.QueryEscape(udid)
	http.Redirect(w, r, redirectURL, http.StatusMovedPermanently)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	appID := strings.TrimSpace(r.URL.Query().Get("app"))
	udid := signer.SanitizeUDID(r.URL.Query().Get("udid"))
	if appID == "" || udid == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少 app 或 udid 参数")
		return
	}
	app, err := s.store.GetApp(appID)
	if err != nil || app.Status != 1 {
		writeJSONError(w, http.StatusNotFound, "应用不存在或已下架")
		return
	}
	if app.Platform != db.PlatformIOS {
		writeJSONError(w, http.StatusBadRequest, "仅 iOS 应用支持签名")
		return
	}

	st := s.signer.GetStatus(app, udid)
	resp := map[string]any{
		"status":  st.State,
		"message": st.Message,
	}
	if st.State == signer.StateReady {
		resp["manifest_url"] = fmt.Sprintf("%s/manifest/%s_%s.plist", s.baseURL(r), url.PathEscape(app.ID), url.PathEscape(udid))
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleRetry(w http.ResponseWriter, r *http.Request) {
	appID := strings.TrimSpace(r.URL.Query().Get("app"))
	udid := signer.SanitizeUDID(r.URL.Query().Get("udid"))
	if appID == "" || udid == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少参数")
		return
	}
	app, err := s.store.GetApp(appID)
	if err != nil || app.Status != 1 {
		writeJSONError(w, http.StatusNotFound, "应用不存在或已下架")
		return
	}
	if app.Platform != db.PlatformIOS {
		writeJSONError(w, http.StatusBadRequest, "仅 iOS 应用支持签名")
		return
	}
	s.signer.DeleteAppSignedCache(app.ID)
	s.signer.EnsureAsync(app, udid, "", "")
	writeJSON(w, http.StatusOK, map[string]string{"status": "pending"})
}

func (s *Server) handleManifest(w http.ResponseWriter, r *http.Request) {
	file := strings.TrimSpace(r.PathValue("file"))
	if !strings.HasSuffix(file, ".plist") {
		http.NotFound(w, r)
		return
	}
	stem := strings.TrimSuffix(file, ".plist")
	var appID, udid string
	if idx := strings.IndexByte(stem, '_'); idx > 0 {
		appID = stem[:idx]
		udid = signer.SanitizeUDID(stem[idx+1:])
	} else {
		appID = strings.TrimSpace(r.URL.Query().Get("app"))
		udid = signer.SanitizeUDID(stem)
	}
	if appID == "" || udid == "" {
		http.NotFound(w, r)
		return
	}

	app, err := s.store.GetApp(appID)
	if err != nil || app.Status != 1 || app.Platform != db.PlatformIOS {
		http.NotFound(w, r)
		return
	}

	base := s.baseURL(r)
	ipaPath := fmt.Sprintf("/download/%s_%s.ipa", url.PathEscape(app.ID), url.PathEscape(udid))
	ipaURL := base + s.signedDownloadURL(ipaPath, "", time.Now())
	iconURL := ""
	if app.IconPath != "" {
		if _, err := os.Stat(app.IconPath); err == nil {
			iconURL = fmt.Sprintf("%s/icons/%s.png", base, url.PathEscape(app.ID))
		}
	}

	manifestXML := mobileconfig.BuildOTAManifest(
		ipaURL,
		iconURL,
		s.signer.EffectiveBundleID(app),
		app.Version,
		app.Name,
	)

	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(manifestXML)
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	if !s.validDownloadSignature(r, time.Now()) {
		http.Error(w, "下载链接无效或已过期", http.StatusForbidden)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	file := strings.TrimSpace(r.PathValue("file"))
	if strings.HasSuffix(file, ".ipa") {
		s.handleDownloadIPA(w, r, file)
		return
	}

	fileName, filePath, err := s.resolveDownloadPackage(file, r.URL.Query().Get("release"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	switch filepath.Ext(fileName) {
	case ".apk":
		w.Header().Set("Content-Type", "application/vnd.android.package-archive")
	case ".zip":
		w.Header().Set("Content-Type", "application/zip")
	case ".exe":
		w.Header().Set("Content-Type", "application/vnd.microsoft.portable-executable")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", fileName))
	http.ServeFile(w, r, filePath)
}

// Both callers verify the signature, which binds the original filename and release.
func (s *Server) resolveDownloadPackage(file, release string) (string, string, error) {
	ext := filepath.Ext(file)
	var platform string
	switch ext {
	case ".exe", ".zip":
		platform = db.PlatformWindows
	case ".apk":
		platform = db.PlatformAndroid
	default:
		return "", "", db.ErrNotFound
	}
	var app *db.App
	var rel *db.AppRelease
	var err error
	projectFile := strings.Contains(file, "_"+platform+"_")
	if projectFile {
		relID, parseErr := strconv.ParseInt(release, 10, 64)
		if parseErr != nil || relID <= 0 {
			return "", "", db.ErrNotFound
		}
		rel, err = s.store.GetReleaseByID(relID)
		if err != nil {
			return "", "", err
		}
		// Use the signed release to find the application even after a project is renamed.
		app, err = s.store.GetApp(rel.AppID)
	} else {
		stem := strings.TrimSuffix(file, ext)
		appID, _, _ := strings.Cut(stem, "_")
		app, err = s.store.GetApp(signer.SanitizeUDID(appID))
	}
	if err != nil || app.Status != 1 || app.Platform != platform {
		return "", "", db.ErrNotFound
	}
	if release := strings.TrimSpace(release); !projectFile && release != "" {
		relID, parseErr := strconv.ParseInt(release, 10, 64)
		if parseErr != nil || relID <= 0 {
			return "", "", db.ErrNotFound
		}
		rel, err = s.store.GetRelease(app.ID, relID)
		if err != nil {
			return "", "", err
		}
	}
	filePath, version := app.IPAPath, app.Version
	if rel != nil {
		filePath, version = rel.FilePath, rel.Version
	}
	if "."+packageExtension(platform, filePath) != ext {
		return "", "", db.ErrNotFound
	}
	info, err := os.Stat(filePath)
	if err != nil || !info.Mode().IsRegular() {
		return "", "", db.ErrNotFound
	}
	if projectFile {
		return file, filePath, nil
	}
	return distributionPackageName(app, version, ext[1:]), filePath, nil
}

func (s *Server) handleDownloadIPA(w http.ResponseWriter, r *http.Request, file string) {
	stem := strings.TrimSuffix(file, ".ipa")
	idx := strings.IndexByte(stem, '_')
	if idx <= 0 {
		http.NotFound(w, r)
		return
	}
	appID := stem[:idx]
	udid := signer.SanitizeUDID(stem[idx+1:])
	if appID == "" || udid == "" {
		http.NotFound(w, r)
		return
	}

	app, err := s.store.GetApp(appID)
	if err != nil || app.Status != 1 || app.Platform != db.PlatformIOS {
		http.NotFound(w, r)
		return
	}

	signedPath := s.signer.SignedIPAPath(app.ID, app.ActiveReleaseID, udid)
	if _, err := os.Stat(signedPath); err != nil {
		http.NotFound(w, r)
		return
	}

	now := time.Now()
	_ = os.Chtimes(signedPath, now, now)

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", distributionPackageName(app, app.Version, "ipa")))
	http.ServeFile(w, r, signedPath)
}

func (s *Server) handleIcon(w http.ResponseWriter, r *http.Request) {
	file := strings.TrimSpace(r.PathValue("file"))
	if !strings.HasSuffix(file, ".png") {
		http.NotFound(w, r)
		return
	}
	id := strings.TrimSuffix(file, ".png")
	if signer.SanitizeUDID(id) == "" {
		http.NotFound(w, r)
		return
	}
	var iconPath string
	if app, err := s.store.GetApp(id); err == nil {
		if app.IconPath != "" {
			iconPath = app.IconPath
		} else if app.ActiveReleaseID > 0 {
			iconPath = filepath.Join(s.cfg.ReleaseIconsDir(id, app.ActiveReleaseID), "icon.png")
		}
	}
	if iconPath == "" {
		iconPath = filepath.Join(s.cfg.AppIconsDir(id), "icon.png")
	}
	if _, err := os.Stat(iconPath); err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	http.ServeFile(w, r, iconPath)
}

func (s *Server) handleReleaseIcon(w http.ResponseWriter, r *http.Request) {
	appID := signer.SanitizeUDID(r.PathValue("appId"))
	file := strings.TrimSpace(r.PathValue("file"))
	if appID == "" || !strings.HasSuffix(file, ".png") {
		http.NotFound(w, r)
		return
	}
	relID, err := strconv.ParseInt(strings.TrimSuffix(file, ".png"), 10, 64)
	if err != nil || relID <= 0 {
		http.NotFound(w, r)
		return
	}
	rel, err := s.store.GetRelease(appID, relID)
	if err != nil || rel.IconPath == "" {
		http.NotFound(w, r)
		return
	}
	if _, err := os.Stat(rel.IconPath); err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	http.ServeFile(w, r, rel.IconPath)
}

func (s *Server) handleQRCode(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	app, err := s.store.GetApp(id)
	if errors.Is(err, db.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "failed to load app", http.StatusInternalServerError)
		return
	}

	var iconBytes []byte
	if app.IconPath != "" {
		iconBytes, _ = os.ReadFile(app.IconPath)
	}

	shareURL := s.baseURL(r) + sharePath(app)
	posterPNG, err := qrcode.GeneratePoster(shareURL, app.Name, app.Version, app.Build, iconBytes)
	if err != nil {
		http.Error(w, "failed to generate qrcode: "+err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "image/png")
	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="qrcode_%s.png"`, app.ID))
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	_, _ = w.Write(posterPNG)
}

func formatBytes(n int64) string {
	if n <= 0 {
		return ""
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

func safeASCIIFilename(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		}
	}
	out := strings.Trim(b.String(), "._-")
	if out == "" {
		return "app"
	}
	return out
}
