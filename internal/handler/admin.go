package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"otapp/internal/db"
)

func (s *Server) handleAdminPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	_ = s.admin.Execute(w, map[string]any{
		"Authenticated": s.isAuthenticated(r),
		"SetupRequired": !s.cfg.HasAdminCredentials(),
	})
}

func (s *Server) handleAdminListApps(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	q := r.URL.Query()
	page, size := 1, -1
	if q.Has("page") || q.Has("page_size") {
		size = 50
		if q.Has("page") {
			page, _ = strconv.Atoi(q.Get("page"))
		}
		if q.Has("page_size") {
			size, _ = strconv.Atoi(q.Get("page_size"))
		}
		if page < 1 || page > 10000000 || size < 1 || size > 200 {
			writeJSONError(w, 400, "页码或每页数量无效")
			return
		}
	}
	apps, err := s.store.ListAppsPage(size, (page-1)*size)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if apps == nil {
		apps = []db.App{}
	}
	for i := range apps {
		if apps[i].FileSize == 0 && apps[i].IPAPath != "" {
			if st, statErr := os.Stat(apps[i].IPAPath); statErr == nil {
				apps[i].FileSize = st.Size()
				_ = s.store.BackfillSize(apps[i])
			}
		}
	}
	projects, err := s.store.ListProjects()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	devCount, err := s.store.CountDevices()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	total := len(apps)
	if size > 0 {
		total, err = s.store.CountApps()
		if err != nil {
			writeJSONError(w, 500, err.Error())
			return
		}
	} else {
		size = total
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"apps":         apps,
		"total":        total,
		"page":         page,
		"page_size":    size,
		"projects":     projects,
		"device_count": devCount,
		"max_devices":  s.cfg.Snapshot().Apple.MaxDevices,
	})
}

func (s *Server) handleAdminListDevices(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodPost {
		s.refreshDevices()
	}
	devices, err := s.store.ListDevices()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if devices == nil {
		devices = []db.Device{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"devices":     devices,
		"apple":       s.pool.snapshot(s.cfg.Snapshot().Apple),
		"max_devices": s.cfg.Snapshot().Apple.MaxDevices,
	})
}

func (s *Server) handleAdminUpdateInfo(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var body struct {
		Name         *string `json:"name"`
		ReleaseNotes *string `json:"release_notes"`
		ShareSlug    *string `json:"share_slug"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 128<<10)).Decode(&body); err != nil ||
		(body.Name == nil && body.ReleaseNotes == nil && body.ShareSlug == nil) {
		writeJSONError(w, http.StatusBadRequest, "请提供要修改的应用信息")
		return
	}
	if body.Name != nil {
		*body.Name = strings.TrimSpace(*body.Name)
		if *body.Name == "" {
			writeJSONError(w, http.StatusBadRequest, "应用名称不能为空")
			return
		}
	}
	if body.ReleaseNotes != nil {
		*body.ReleaseNotes = strings.TrimSpace(*body.ReleaseNotes)
	}
	if body.ShareSlug != nil {
		*body.ShareSlug = strings.TrimSpace(*body.ShareSlug)
		if !validShareSlug(*body.ShareSlug) {
			writeJSONError(w, http.StatusBadRequest, "分享地址须为 1 至 64 个字符，仅支持英文字母、数字、下划线和连字符")
			return
		}
	}
	switch err := s.store.UpdateAppInfoAndSlug(id, body.Name, body.ReleaseNotes, body.ShareSlug); {
	case errors.Is(err, db.ErrProjectOwnsAppInfo):
		writeJSONError(w, http.StatusConflict, "已关联项目的应用只能编辑更新日志")
		return
	case errors.Is(err, db.ErrLinkTaken):
		writeJSONError(w, http.StatusConflict, "分享地址已被占用")
		return
	case errors.Is(err, db.ErrNotFound):
		writeJSONError(w, http.StatusNotFound, "应用不存在")
		return
	case err != nil:
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	app, err := s.store.GetApp(id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"app": app})
}

func (s *Server) handleAdminUpdateIcon(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	app, err := s.store.GetApp(id)
	if errors.Is(err, db.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "应用不存在")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	r.Body = http.MaxBytesReader(nil, r.Body, 32<<20)
	if err := r.ParseMultipartForm(10 << 20); err != nil {
		writeJSONError(w, http.StatusBadRequest, "读取图标表单失败: "+err.Error())
		return
	}
	file, _, err := r.FormFile("icon")
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "缺少 icon 文件")
		return
	}
	defer file.Close()

	raw, err := readBounded(file, 8<<20)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "读取图标失败")
		return
	}
	cleanPNG, err := normalizePNG(raw)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "无效的 PNG 图标: "+err.Error())
		return
	}

	relID := app.ActiveReleaseID
	var iconDir string
	if relID > 0 {
		iconDir = s.cfg.ReleaseIconsDir(app.ID, relID)
	} else {
		iconDir = s.cfg.AppIconsDir(app.ID)
	}
	if err := os.MkdirAll(iconDir, 0o755); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "创建图标目录失败")
		return
	}
	iconPath := filepath.Join(iconDir, "icon.png")
	if err := os.WriteFile(iconPath, cleanPNG, 0o644); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "保存图标失败")
		return
	}
	if relID > 0 {
		_ = s.store.UpdateReleaseIcon(app.ID, relID, iconPath)
	}
	if err := s.store.UpdateAppIcon(app.ID, iconPath); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"icon_path": iconPath})
}

func (s *Server) handleAdminUpdateReleaseIcon(w http.ResponseWriter, r *http.Request) {
	appID := strings.TrimSpace(r.PathValue("id"))
	relID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("releaseId")), 10, 64)
	if err != nil || relID <= 0 {
		writeJSONError(w, http.StatusBadRequest, "无效的版本 ID")
		return
	}
	app, err := s.store.GetApp(appID)
	if errors.Is(err, db.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "应用不存在")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, err := s.store.GetRelease(appID, relID); errors.Is(err, db.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "版本记录不存在")
		return
	} else if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	r.Body = http.MaxBytesReader(nil, r.Body, 32<<20)
	if err := r.ParseMultipartForm(10 << 20); err != nil {
		writeJSONError(w, http.StatusBadRequest, "读取图标表单失败: "+err.Error())
		return
	}
	file, _, err := r.FormFile("icon")
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "缺少 icon 文件")
		return
	}
	defer file.Close()

	raw, err := readBounded(file, 8<<20)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "读取图标失败")
		return
	}
	cleanPNG, err := normalizePNG(raw)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "无效的 PNG 图标: "+err.Error())
		return
	}

	iconDir := s.cfg.ReleaseIconsDir(appID, relID)
	if err := os.MkdirAll(iconDir, 0o755); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "创建图标目录失败")
		return
	}
	iconPath := filepath.Join(iconDir, "icon.png")
	if err := os.WriteFile(iconPath, cleanPNG, 0o644); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "保存图标失败")
		return
	}
	if err := s.store.UpdateReleaseIcon(appID, relID, iconPath); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if app.ActiveReleaseID == relID || app.ActiveReleaseID == 0 {
		_ = s.store.UpdateAppIcon(appID, iconPath)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"icon_path":  iconPath,
		"release_id": relID,
	})
}

func (s *Server) handleAdminToggleStatus(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var body struct {
		Status int `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if body.Status != 0 && body.Status != 1 {
		writeJSONError(w, http.StatusBadRequest, "status 只能为 0 或 1")
		return
	}
	err := s.store.UpdateAppStatus(id, body.Status)
	if errors.Is(err, db.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "应用不存在")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"status": body.Status})
}

func (s *Server) handleAdminDeleteApp(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if _, err := s.store.GetApp(id); errors.Is(err, db.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "应用不存在")
		return
	} else if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Snapshot SQLite before destructive deletion
	_ = s.store.RotateBackup(s.cfg.BackupsDir())

	if err := s.store.DeleteApp(id); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	_ = os.RemoveAll(s.cfg.AppRawAPKDir(id))
	_ = os.RemoveAll(s.cfg.AppRawIPADir(id))
	_ = os.RemoveAll(s.cfg.AppRawWindowsDir(id))
	_ = os.RemoveAll(s.cfg.AppIconsDir(id))
	_ = os.RemoveAll(s.cfg.AppCertsDir(id))
	_ = os.RemoveAll(s.cfg.AppProfilesDir(id))
	s.signer.DeleteAppSignedCache(id)

	writeJSON(w, http.StatusOK, map[string]string{"message": "deleted"})
}

func (s *Server) cleanupReleaseAssets(appID string, releaseID int64) {
	if appID == "" || releaseID <= 0 {
		return
	}
	_ = os.RemoveAll(s.cfg.ReleaseRawAPKDir(appID, releaseID))
	_ = os.RemoveAll(s.cfg.ReleaseRawIPADir(appID, releaseID))
	_ = os.RemoveAll(s.cfg.ReleaseRawWindowsDir(appID, releaseID))
	_ = os.RemoveAll(s.cfg.ReleaseIconsDir(appID, releaseID))
	_ = os.RemoveAll(s.cfg.ReleaseCertsDir(appID, releaseID))
	_ = os.RemoveAll(s.cfg.ReleaseProfilesDir(appID, releaseID))
	s.signer.DeleteReleaseSignedCache(appID, releaseID)
}
