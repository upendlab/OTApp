package handler

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"otapp/internal/apk"
	"otapp/internal/config"
	"otapp/internal/db"
	"otapp/internal/ipa"
	"otapp/internal/signer"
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
	apps, err := s.store.ListApps()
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
	writeJSON(w, http.StatusOK, map[string]any{
		"apps":         apps,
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

type parsedPackage struct {
	Platform string
	Name     string
	BundleID string
	Version  string
	Build    string
	IconPNG  []byte
}

type uploadFormResult struct {
	AppID           string
	ProjectID       string
	TmpPath         string
	OrigFilename    string
	FileSize        int64
	SHA256          string
	CustomIconPNG   []byte
	CustomName      string
	Version         string
	Build           string
	ReleaseNotes    string
	HasReleaseNotes bool
}

func (s *Server) handleAdminUploadApp(w http.ResponseWriter, r *http.Request) {
	up, err := s.readPackageUploadStream(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp && up.TmpPath != "" {
			_ = os.Remove(up.TmpPath)
		}
	}()

	meta, err := detectAndParsePackage(up)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	shortID, err := s.store.GenerateShortID()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	appName := meta.Name
	if up.CustomName != "" {
		appName = up.CustomName
	}

	now := time.Now().UTC()
	app := &db.App{
		ID:           shortID,
		Platform:     meta.Platform,
		Name:         appName,
		BundleID:     meta.BundleID,
		Version:      meta.Version,
		Build:        meta.Build,
		FileSize:     up.FileSize,
		SHA256:       up.SHA256,
		ReleaseNotes: up.ReleaseNotes,
		Status:       1,
		CreatedAt:    now,
	}
	if err := s.store.CreateApp(app); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "写入数据库失败: "+err.Error())
		return
	}

	rel := &db.AppRelease{
		AppID:        app.ID,
		Version:      app.Version,
		Build:        app.Build,
		FileSize:     app.FileSize,
		SHA256:       app.SHA256,
		ReleaseNotes: app.ReleaseNotes,
		CreatedAt:    now,
	}
	if err := s.store.CreateRelease(rel); err != nil {
		_ = s.store.DeleteApp(app.ID)
		writeJSONError(w, http.StatusInternalServerError, "创建版本记录失败: "+err.Error())
		return
	}

	rollbackRelease := func() {
		s.cleanupReleaseAssets(app.ID, rel.ID)
		_ = s.store.DeleteApp(app.ID)
	}

	destPath, storedFileName, err := s.packageDestPath(meta.Platform, shortID, rel.ID, meta.Version, meta.Build, up.OrigFilename)
	if err != nil {
		rollbackRelease()
		writeJSONError(w, http.StatusInternalServerError, "创建应用目录失败: "+err.Error())
		return
	}
	if err := moveFile(up.TmpPath, destPath); err != nil {
		rollbackRelease()
		writeJSONError(w, http.StatusInternalServerError, "保存安装包失败: "+err.Error())
		return
	}
	cleanupTmp = false

	iconBytes := up.CustomIconPNG
	if len(iconBytes) == 0 {
		iconBytes = meta.IconPNG
	}
	var iconPath string
	if len(iconBytes) > 0 {
		iconDir := s.cfg.ReleaseIconsDir(shortID, rel.ID)
		if err := os.MkdirAll(iconDir, 0o755); err != nil {
			rollbackRelease()
			writeJSONError(w, http.StatusInternalServerError, "创建图标目录失败: "+err.Error())
			return
		}
		iconPath = filepath.Join(iconDir, "icon.png")
		if err := os.WriteFile(iconPath, iconBytes, 0o644); err != nil {
			rollbackRelease()
			writeJSONError(w, http.StatusInternalServerError, "保存图标失败: "+err.Error())
			return
		}
	}

	app.FileName = storedFileName
	app.IPAPath = destPath
	app.IconPath = iconPath
	app.ActiveReleaseID = rel.ID
	if err = s.store.UpdateRelease(app.ID, rel.ID, rel.Version, rel.Build, storedFileName, destPath, rel.ReleaseNotes); err == nil {
		err = s.store.UpdateReleasePaths(app.ID, rel.ID, destPath, iconPath)
	}
	if err == nil {
		err = s.store.UpdateAppPackage(app)
	}
	if err != nil {
		rollbackRelease()
		writeJSONError(w, http.StatusInternalServerError, "保存版本信息失败: "+err.Error())
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"app":       app,
		"share_url": s.baseURL(r) + sharePath(app),
	})
}

func (s *Server) handleAdminReplacePackage(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	existing, err := s.store.GetApp(id)
	if errors.Is(err, db.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "应用不存在")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	up, err := s.readPackageUploadStream(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	defer os.Remove(up.TmpPath)
	s.replacePackage(w, existing, up, false)
}

func (s *Server) handleAdminUpdatePackage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	if !s.hasAdminBearerToken(r) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeJSONError(w, http.StatusUnauthorized, "请提供有效的管理员令牌")
		return
	}

	up, err := s.readPackageUploadStream(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	defer os.Remove(up.TmpPath)
	if up.AppID == "" {
		writeJSONError(w, http.StatusBadRequest, "请填写软件 ID")
		return
	}
	var projectID int64
	if up.ProjectID != "" {
		projectID, err = strconv.ParseInt(up.ProjectID, 10, 64)
		if err != nil || projectID <= 0 {
			writeJSONError(w, http.StatusBadRequest, "项目 ID 必须为正整数")
			return
		}
	}
	existing, err := s.store.GetApp(up.AppID)
	switch {
	case errors.Is(err, db.ErrNotFound):
		writeJSONError(w, http.StatusNotFound, "应用不存在")
	case err != nil:
		writeJSONError(w, http.StatusInternalServerError, "无法读取应用")
	case existing.ProjectID != 0 && projectID == 0:
		writeJSONError(w, http.StatusBadRequest, "该应用已关联项目，请填写项目 ID")
	case existing.ProjectID != projectID:
		writeJSONError(w, http.StatusConflict, "项目 ID 与应用归属不匹配")
	case existing.IPAPath == "":
		writeJSONError(w, http.StatusNotFound, "应用没有可更新的安装包")
	default:
		s.replacePackage(w, existing, up, true)
	}
}

func (s *Server) replacePackage(w http.ResponseWriter, existing *db.App, up *uploadFormResult, checkBundleID bool) {
	meta, err := detectAndParsePackage(up)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if existing.Platform != "" && meta.Platform != existing.Platform {
		switch existing.Platform {
		case db.PlatformWindows:
			writeJSONError(w, http.StatusBadRequest, "包类型不匹配：当前应用为 Windows，请上传 .exe 或 .zip 文件")
		case db.PlatformAndroid:
			writeJSONError(w, http.StatusBadRequest, "包类型不匹配：当前应用为 Android，请上传 .apk 文件")
		default:
			writeJSONError(w, http.StatusBadRequest, "包类型不匹配：当前应用为 iOS，请上传 .ipa 文件")
		}
		return
	}
	if checkBundleID && existing.BundleID != "" && meta.BundleID != existing.BundleID {
		writeJSONError(w, http.StatusConflict, "安装包标识与现有应用不匹配")
		return
	}

	updated := *existing
	updated.Platform = meta.Platform
	if existing.ProjectID == 0 {
		if up.CustomName != "" {
			updated.Name = up.CustomName
		} else if meta.Platform != db.PlatformWindows && meta.Name != "" {
			updated.Name = meta.Name
		}
	}
	updated.BundleID = meta.BundleID
	updated.Version = meta.Version
	updated.Build = meta.Build
	updated.FileSize = up.FileSize
	updated.SHA256 = up.SHA256
	if up.HasReleaseNotes {
		updated.ReleaseNotes = up.ReleaseNotes
	}

	iconBytes := up.CustomIconPNG
	if len(iconBytes) == 0 {
		iconBytes = meta.IconPNG
	}
	if len(iconBytes) == 0 && existing.IconPath != "" {
		iconBytes, _ = os.ReadFile(existing.IconPath)
	}

	id := existing.ID
	err = s.store.PublishPackageUpdate(existing, &updated, func(release *db.AppRelease) error {
		destPath, fileName, err := s.packageDestPath(meta.Platform, id, release.ID, meta.Version, meta.Build, up.OrigFilename)
		if err != nil {
			return fmt.Errorf("创建应用目录失败: %w", err)
		}
		if err := moveFile(up.TmpPath, destPath); err != nil {
			return fmt.Errorf("保存安装包失败: %w", err)
		}
		release.FilePath = destPath
		release.FileName = fileName
		if len(iconBytes) > 0 {
			iconDir := s.cfg.ReleaseIconsDir(id, release.ID)
			if err := os.MkdirAll(iconDir, 0o755); err == nil {
				iconPath := filepath.Join(iconDir, "icon.png")
				if err := os.WriteFile(iconPath, iconBytes, 0o644); err == nil {
					release.IconPath = iconPath
				}
			}
		}
		if meta.Platform == db.PlatformIOS {
			s.signer.DeleteReleaseSignedCache(id, release.ID)
		}
		return nil
	}, func(releaseID int64) {
		s.cleanupReleaseAssets(id, releaseID)
	})
	switch {
	case errors.Is(err, db.ErrNotFound):
		writeJSONError(w, http.StatusNotFound, "应用不存在")
	case errors.Is(err, db.ErrPackageChanged):
		writeJSONError(w, http.StatusConflict, "应用归属或当前版本已变更，请重试")
	case err != nil:
		writeJSONError(w, http.StatusInternalServerError, "更新安装包失败: "+err.Error())
	default:
		writeJSON(w, http.StatusOK, map[string]any{"app": &updated})
	}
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

	raw, err := io.ReadAll(io.LimitReader(file, 8<<20))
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

	raw, err := io.ReadAll(io.LimitReader(file, 8<<20))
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

func (s *Server) packageDestPath(platform, id string, releaseID int64, version, build, filename string) (string, string, error) {
	ext := packageExtension(platform, filename)
	if ext == "" || releaseID <= 0 {
		return "", "", errors.New("安装包格式或版本 ID 无效")
	}
	ext = "." + ext
	var dir string
	switch platform {
	case db.PlatformIOS:
		dir = s.cfg.ReleaseRawIPADir(id, releaseID)
	case db.PlatformAndroid:
		dir = s.cfg.ReleaseRawAPKDir(id, releaseID)
	case db.PlatformWindows:
		dir = s.cfg.ReleaseRawWindowsDir(id, releaseID)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", err
	}

	verSafe := safeASCIIFilename(version)
	bldSafe := safeASCIIFilename(build)
	stem := fmt.Sprintf("v%s_b%s", verSafe, bldSafe)
	if platform == db.PlatformWindows && build == "" {
		stem = "v" + verSafe
	}
	if verSafe == "app" && bldSafe == "app" {
		stem = "release"
	}

	base := stem + ext
	candidate := filepath.Join(dir, base)
	for n := 2; ; n++ {
		_, err := os.Stat(candidate)
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			return "", "", err
		}
		base = fmt.Sprintf("%s_%d%s", stem, n, ext)
		candidate = filepath.Join(dir, base)
	}
	return candidate, base, nil
}

func detectAndParsePackage(up *uploadFormResult) (*parsedPackage, error) {
	pkgPath, origFilename := up.TmpPath, up.OrigFilename
	kind, err := detectPackageKind(pkgPath, origFilename)
	if err != nil {
		return nil, err
	}

	switch kind {
	case db.PlatformWindows:
		if err := validateWindowsVersion(up.Version, up.Build); err != nil {
			return nil, err
		}
		base := filepath.Base(strings.ReplaceAll(origFilename, "\\", "/"))
		name := strings.TrimSpace(strings.TrimSuffix(base, filepath.Ext(base)))
		if name == "" {
			name = "Windows 应用"
		}
		return &parsedPackage{Platform: kind, Name: name, Version: up.Version, Build: up.Build}, nil
	case db.PlatformAndroid:
		meta, err := apk.ParseFile(pkgPath, origFilename)
		if err != nil {
			return nil, fmt.Errorf("解析 APK 失败: %w", err)
		}
		return &parsedPackage{
			Platform: db.PlatformAndroid,
			Name:     meta.Name,
			BundleID: meta.PackageName,
			Version:  meta.Version,
			Build:    meta.Build,
			IconPNG:  meta.IconPNG,
		}, nil
	case db.PlatformIOS:
		meta, err := ipa.ParseFile(pkgPath)
		if err != nil {
			return nil, fmt.Errorf("解析 IPA 失败: %w", err)
		}
		return &parsedPackage{
			Platform: db.PlatformIOS,
			Name:     meta.Name,
			BundleID: meta.BundleID,
			Version:  meta.Version,
			Build:    meta.Build,
			IconPNG:  meta.IconPNG,
		}, nil
	default:
		return nil, errors.New("不支持的安装包格式，请上传 .ipa、.apk、.exe 或 .zip 文件")
	}
}

func detectPackageKind(pkgPath, origFilename string) (string, error) {
	ext := packageExtension(db.PlatformWindows, origFilename)
	if ext == "exe" {
		return db.PlatformWindows, validateWindowsEXE(pkgPath)
	}
	zr, err := zip.OpenReader(pkgPath)
	if err != nil {
		return "", fmt.Errorf("安装包格式无效（非有效 ZIP 压缩包）: %w", err)
	}
	defer zr.Close()

	var hasManifest, hasPayload, hasFile bool
	for _, f := range zr.File {
		if f.Mode().IsRegular() {
			hasFile = true
		}
		if f.Name == "AndroidManifest.xml" {
			hasManifest = true
		} else if strings.HasPrefix(f.Name, "Payload/") && strings.HasSuffix(f.Name, "/Info.plist") {
			hasPayload = true
		}
		if hasManifest && hasPayload {
			break
		}
	}

	lower := strings.ToLower(origFilename)
	if strings.HasSuffix(lower, ".apk") && hasManifest {
		return db.PlatformAndroid, nil
	}
	if strings.HasSuffix(lower, ".ipa") && hasPayload {
		return db.PlatformIOS, nil
	}
	if hasManifest {
		return db.PlatformAndroid, nil
	}
	if hasPayload {
		return db.PlatformIOS, nil
	}
	if ext == "zip" && hasFile {
		return db.PlatformWindows, nil
	}
	return "", errors.New("无法识别安装包，请上传有效的 APK、IPA、EXE 或非空 ZIP 文件")
}

func (s *Server) readPackageUploadStream(r *http.Request) (*uploadFormResult, error) {
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, fmt.Errorf("解析上传流失败: %w", err)
	}

	res := &uploadFormResult{}
	cleanup := func() {
		if res.TmpPath != "" {
			_ = os.Remove(res.TmpPath)
			res.TmpPath = ""
		}
	}

	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("读取上传分段失败: %w", err)
		}

		switch part.FormName() {
		case "package", "ipa", "apk", "exe", "zip", "file":
			if res.TmpPath != "" {
				_ = part.Close()
				continue
			}
			tmpFile, err := os.CreateTemp(s.cfg.Snapshot().Paths.DataDir, "upload_*.pkg")
			if err != nil {
				_ = part.Close()
				cleanup()
				return nil, fmt.Errorf("创建临时文件失败: %w", err)
			}
			res.TmpPath = tmpFile.Name()
			res.OrigFilename = part.FileName()
			hasher := sha256.New()
			n, copyErr := io.Copy(io.MultiWriter(tmpFile, hasher), part)
			closeErr := tmpFile.Close()
			_ = part.Close()
			if copyErr != nil {
				cleanup()
				return nil, fmt.Errorf("写入安装包失败: %w", copyErr)
			}
			if closeErr != nil {
				cleanup()
				return nil, closeErr
			}
			res.FileSize = n
			res.SHA256 = hex.EncodeToString(hasher.Sum(nil))

		case "icon":
			raw, readErr := io.ReadAll(io.LimitReader(part, 8<<20))
			_ = part.Close()
			if readErr == nil && len(raw) > 0 {
				clean, normErr := normalizePNG(raw)
				if normErr != nil {
					cleanup()
					return nil, fmt.Errorf("自定义图标格式无效: %w", normErr)
				}
				res.CustomIconPNG = clean
			}

		case "name":
			raw, _ := io.ReadAll(io.LimitReader(part, 1024))
			_ = part.Close()
			res.CustomName = strings.TrimSpace(string(raw))

		case "release_notes":
			raw, _ := io.ReadAll(io.LimitReader(part, 64<<10))
			_ = part.Close()
			res.ReleaseNotes = strings.TrimSpace(string(raw))
			res.HasReleaseNotes = true

		case "app_id", "project_id", "version", "build":
			raw, readErr := io.ReadAll(io.LimitReader(part, 129))
			if readErr != nil || len(raw) > 128 || part.FileName() != "" {
				cleanup()
				return nil, fmt.Errorf("%s 格式无效", part.FormName())
			}
			_ = part.Close()
			value := strings.TrimSpace(string(raw))
			switch part.FormName() {
			case "app_id":
				res.AppID = value
			case "project_id":
				res.ProjectID = value
			case "version":
				res.Version = value
			case "build":
				res.Build = value
			}

		default:
			_ = part.Close()
		}
	}

	if res.TmpPath == "" {
		return nil, errors.New("请选择 .ipa、.apk、.exe 或 .zip 文件上传")
	}
	return res, nil
}

func normalizePNG(raw []byte) ([]byte, error) {
	img, err := ipa.DecodePNG(raw)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func moveFile(src, dst string) error {
	_ = os.Remove(dst)
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()

	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	_ = os.Remove(src)
	return nil
}

type settingsDTO struct {
	Domain                string `json:"domain"`
	AdminUsername         string `json:"admin_username"`
	AppleKeyID            string `json:"apple_key_id"`
	AppleIssuerID         string `json:"apple_issuer_id"`
	AppleP8Path           string `json:"apple_p8_path"`
	AppleP12Path          string `json:"apple_p12_path"`
	HasP12Password        bool   `json:"has_p12_password"`
	AppleProfileName      string `json:"apple_profile_name"`
	AppleBundleIDPattern  string `json:"apple_bundle_id_pattern"`
	AppleBundleIDResID    string `json:"apple_bundle_id_resource_id"`
	AppleCertID           string `json:"apple_cert_id"`
	AppleStaticProvision  string `json:"apple_static_mobileprovision"`
	AppleMaxDevices       int    `json:"apple_max_devices"`
	MobileconfigOrg       string `json:"mobileconfig_organization"`
	MobileconfigSignCert  string `json:"mobileconfig_sign_cert"`
	MobileconfigSignKey   string `json:"mobileconfig_sign_key"`
	MobileconfigSignChain string `json:"mobileconfig_sign_chain"`
	SignedCacheDays       int    `json:"signed_cache_days"`
}

func snapshotToSettingsDTO(snap config.Snapshot) settingsDTO {
	return settingsDTO{
		Domain:                snap.Server.Domain,
		AdminUsername:         snap.Server.AdminUsername,
		AppleKeyID:            snap.Apple.KeyID,
		AppleIssuerID:         snap.Apple.IssuerID,
		AppleP8Path:           snap.Apple.P8Path,
		AppleP12Path:          snap.Apple.P12Path,
		HasP12Password:        snap.Apple.P12Password != "",
		AppleProfileName:      snap.Apple.ProfileName,
		AppleBundleIDPattern:  snap.Apple.BundleIDPattern,
		AppleBundleIDResID:    snap.Apple.BundleIDResourceID,
		AppleCertID:           snap.Apple.CertID,
		AppleStaticProvision:  snap.Apple.StaticMobileProvision,
		AppleMaxDevices:       snap.Apple.MaxDevices,
		MobileconfigOrg:       snap.Mobileconfig.Organization,
		MobileconfigSignCert:  snap.Mobileconfig.SignCert,
		MobileconfigSignKey:   snap.Mobileconfig.SignKey,
		MobileconfigSignChain: snap.Mobileconfig.SignChain,
		SignedCacheDays:       snap.Cleanup.SignedCacheDays,
	}
}

func (s *Server) handleAdminGetSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"settings": snapshotToSettingsDTO(s.cfg.Snapshot()),
	})
}

func (s *Server) handleAdminUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Domain                *string `json:"domain"`
		AdminUsername         *string `json:"admin_username"`
		NewPassword           *string `json:"new_password"`
		AppleKeyID            *string `json:"apple_key_id"`
		AppleIssuerID         *string `json:"apple_issuer_id"`
		AppleP8Path           *string `json:"apple_p8_path"`
		AppleP12Path          *string `json:"apple_p12_path"`
		AppleP12Password      *string `json:"apple_p12_password"`
		ClearP12Password      bool    `json:"clear_p12_password"`
		AppleProfileName      *string `json:"apple_profile_name"`
		AppleBundleIDPattern  *string `json:"apple_bundle_id_pattern"`
		AppleBundleIDResID    *string `json:"apple_bundle_id_resource_id"`
		AppleCertID           *string `json:"apple_cert_id"`
		AppleStaticProvision  *string `json:"apple_static_mobileprovision"`
		AppleMaxDevices       *int    `json:"apple_max_devices"`
		MobileconfigOrg       *string `json:"mobileconfig_organization"`
		MobileconfigSignCert  *string `json:"mobileconfig_sign_cert"`
		MobileconfigSignKey   *string `json:"mobileconfig_sign_key"`
		MobileconfigSignChain *string `json:"mobileconfig_sign_chain"`
		SignedCacheDays       *int    `json:"signed_cache_days"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求格式错误")
		return
	}

	var newUsername string
	if req.AdminUsername != nil {
		u := strings.TrimSpace(*req.AdminUsername)
		if u == "" {
			writeJSONError(w, http.StatusBadRequest, "管理员账号不能为空")
			return
		}
		newUsername = u
	}

	var newHash string
	if req.NewPassword != nil && strings.TrimSpace(*req.NewPassword) != "" {
		pw := strings.TrimSpace(*req.NewPassword)
		if len(pw) < 4 {
			writeJSONError(w, http.StatusBadRequest, "新管理员密码至少需要 4 位字符")
			return
		}
		h, err := config.HashPassword(pw)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "生成密码哈希失败")
			return
		}
		newHash = h
	}

	s.cfg.Update(func(c *config.Config) {
		if req.Domain != nil {
			c.Server.Domain = *req.Domain
		}
		if newUsername != "" {
			c.Server.AdminUsername = newUsername
		}
		if newHash != "" {
			c.Server.AdminPasswordHash = newHash
			c.Server.AdminPassword = ""
		}
		if req.AppleKeyID != nil {
			c.Apple.KeyID = strings.TrimSpace(*req.AppleKeyID)
		}
		if req.AppleIssuerID != nil {
			c.Apple.IssuerID = strings.TrimSpace(*req.AppleIssuerID)
		}
		if req.AppleP8Path != nil {
			c.Apple.P8Path = strings.TrimSpace(*req.AppleP8Path)
		}
		if req.AppleP12Path != nil {
			c.Apple.P12Path = strings.TrimSpace(*req.AppleP12Path)
		}
		if req.ClearP12Password {
			c.Apple.P12Password = ""
		} else if req.AppleP12Password != nil && *req.AppleP12Password != "" {
			c.Apple.P12Password = *req.AppleP12Password
		}
		if req.AppleProfileName != nil {
			c.Apple.ProfileName = strings.TrimSpace(*req.AppleProfileName)
		}
		if req.AppleBundleIDPattern != nil {
			c.Apple.BundleIDPattern = strings.TrimSpace(*req.AppleBundleIDPattern)
		}
		if req.AppleBundleIDResID != nil {
			c.Apple.BundleIDResourceID = strings.TrimSpace(*req.AppleBundleIDResID)
		}
		if req.AppleCertID != nil {
			c.Apple.CertID = strings.TrimSpace(*req.AppleCertID)
		}
		if req.AppleStaticProvision != nil {
			c.Apple.StaticMobileProvision = strings.TrimSpace(*req.AppleStaticProvision)
		}
		if req.AppleMaxDevices != nil && *req.AppleMaxDevices > 0 {
			c.Apple.MaxDevices = *req.AppleMaxDevices
		}
		if req.MobileconfigOrg != nil {
			c.Mobileconfig.Organization = strings.TrimSpace(*req.MobileconfigOrg)
		}
		if req.MobileconfigSignCert != nil {
			c.Mobileconfig.SignCert = strings.TrimSpace(*req.MobileconfigSignCert)
		}
		if req.MobileconfigSignKey != nil {
			c.Mobileconfig.SignKey = strings.TrimSpace(*req.MobileconfigSignKey)
		}
		if req.MobileconfigSignChain != nil {
			c.Mobileconfig.SignChain = strings.TrimSpace(*req.MobileconfigSignChain)
		}
		if req.SignedCacheDays != nil && *req.SignedCacheDays > 0 {
			c.Cleanup.SignedCacheDays = *req.SignedCacheDays
		}
	})

	if err := s.cfg.SaveToStore(s.store); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "保存配置到 SQLite 失败: "+err.Error())
		return
	}
	s.signer.ResetAppleCache()

	writeJSON(w, http.StatusOK, map[string]any{
		"settings": snapshotToSettingsDTO(s.cfg.Snapshot()),
	})
}

func (s *Server) handleAdminUploadCert(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		writeJSONError(w, http.StatusBadRequest, "解析证书表单失败: "+err.Error())
		return
	}

	kind := strings.TrimSpace(r.FormValue("kind"))
	var targetFilename string
	switch kind {
	case "p8":
		targetFilename = "asc_authkey.p8"
	case "p12":
		targetFilename = "adhoc_cert.p12"
	case "mobileprovision":
		targetFilename = "static.mobileprovision"
	case "sign_cert":
		targetFilename = "mc_sign.crt"
	case "sign_key":
		targetFilename = "mc_sign.key"
	case "sign_chain":
		targetFilename = "mc_chain.crt"
	default:
		writeJSONError(w, http.StatusBadRequest, "不支持的证书类型")
		return
	}

	file, _, err := r.FormFile("file")
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "请选择要上传的证书或密钥文件")
		return
	}
	defer file.Close()

	data, err := io.ReadAll(io.LimitReader(file, 10<<20))
	if err != nil || len(data) == 0 {
		writeJSONError(w, http.StatusBadRequest, "读取文件失败或文件为空")
		return
	}

	certsDir := s.cfg.CertsDir()
	if err := os.MkdirAll(certsDir, 0o755); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "创建证书目录失败: "+err.Error())
		return
	}
	destPath := filepath.Join(certsDir, targetFilename)
	if err := os.WriteFile(destPath, data, 0o600); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "写入证书文件失败: "+err.Error())
		return
	}

	s.cfg.Update(func(c *config.Config) {
		switch kind {
		case "p8":
			c.Apple.P8Path = destPath
		case "p12":
			c.Apple.P12Path = destPath
		case "mobileprovision":
			c.Apple.StaticMobileProvision = destPath
		case "sign_cert":
			c.Mobileconfig.SignCert = destPath
		case "sign_key":
			c.Mobileconfig.SignKey = destPath
		case "sign_chain":
			c.Mobileconfig.SignChain = destPath
		}
	})

	if err := s.cfg.SaveToStore(s.store); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "保存路径到 SQLite 失败: "+err.Error())
		return
	}
	s.signer.ResetAppleCache()

	writeJSON(w, http.StatusOK, map[string]any{
		"path":     destPath,
		"settings": snapshotToSettingsDTO(s.cfg.Snapshot()),
	})
}

func (s *Server) handleAdminListReleases(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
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
	releases, err := s.store.ListReleases(id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if releases == nil {
		releases = []db.AppRelease{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"app":      app,
		"releases": releases,
	})
}

func (s *Server) handleAdminUpdateRelease(w http.ResponseWriter, r *http.Request) {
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

	rel, err := s.store.GetRelease(appID, relID)
	if errors.Is(err, db.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "版本记录不存在")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var req struct {
		Version      string `json:"version"`
		Build        string `json:"build"`
		ReleaseNotes string `json:"release_notes"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 128<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求格式错误")
		return
	}

	newVer := strings.TrimSpace(req.Version)
	if newVer == "" {
		writeJSONError(w, http.StatusBadRequest, "版本号不能为空")
		return
	}
	newBuild := strings.TrimSpace(req.Build)
	if newBuild == "" {
		newBuild = rel.Build
	}
	newNotes := strings.TrimSpace(req.ReleaseNotes)
	if app.Platform == db.PlatformWindows {
		if err := validateWindowsVersion(newVer, newBuild); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	oldPath := rel.FilePath
	newPath := rel.FilePath
	newFileName := rel.FileName

	if newVer != rel.Version || newBuild != rel.Build {
		dstPath, dstName, pathErr := s.packageDestPath(app.Platform, app.ID, relID, newVer, newBuild, rel.FileName)
		if pathErr != nil {
			writeJSONError(w, http.StatusInternalServerError, "生成新版本文件名失败: "+pathErr.Error())
			return
		}
		if oldPath != "" && oldPath != dstPath {
			if _, statErr := os.Stat(oldPath); statErr == nil {
				if mvErr := moveFile(oldPath, dstPath); mvErr != nil {
					writeJSONError(w, http.StatusInternalServerError, "重命名安装包失败: "+mvErr.Error())
					return
				}
			}
		}
		newPath = dstPath
		newFileName = dstName
	}

	if err := s.store.UpdateRelease(appID, relID, newVer, newBuild, newFileName, newPath, newNotes); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "更新版本信息失败: "+err.Error())
		return
	}

	isActive := app.ActiveReleaseID == relID || (app.ActiveReleaseID == 0 && app.IPAPath == oldPath)
	if isActive {
		if updatedApp, actErr := s.store.ActivateRelease(appID, relID); actErr == nil {
			app = updatedApp
		}
		if app.Platform == db.PlatformIOS {
			s.signer.DeleteReleaseSignedCache(app.ID, relID)
		}
	}

	updatedRel, _ := s.store.GetRelease(appID, relID)
	writeJSON(w, http.StatusOK, map[string]any{
		"app":     app,
		"release": updatedRel,
	})
}

func (s *Server) handleAdminActivateRelease(w http.ResponseWriter, r *http.Request) {
	appID := strings.TrimSpace(r.PathValue("id"))
	relID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("releaseId")), 10, 64)
	if err != nil || relID <= 0 {
		writeJSONError(w, http.StatusBadRequest, "无效的版本 ID")
		return
	}
	app, err := s.store.ActivateRelease(appID, relID)
	if errors.Is(err, db.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "应用或版本不存在")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if app.Platform == db.PlatformIOS {
		s.signer.DeleteReleaseSignedCache(app.ID, relID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"app": app})
}

func (s *Server) handleAdminDeleteRelease(w http.ResponseWriter, r *http.Request) {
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

	rel, err := s.store.GetRelease(appID, relID)
	if errors.Is(err, db.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "版本记录不存在")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if app.ActiveReleaseID == relID || (app.ActiveReleaseID == 0 && app.IPAPath == rel.FilePath) {
		writeJSONError(w, http.StatusBadRequest, "无法删除当前正在分发的版本，请先切换其他版本")
		return
	}

	if err := s.store.DeleteRelease(appID, relID); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if rel.FilePath != "" {
		_ = os.Remove(rel.FilePath)
	}
	if rel.IconPath != "" {
		_ = os.Remove(rel.IconPath)
	}
	if rel.CustomP12Path != "" {
		_ = os.Remove(rel.CustomP12Path)
	}
	if rel.CustomMobileprovision != "" {
		_ = os.Remove(rel.CustomMobileprovision)
	}
	s.cleanupReleaseAssets(appID, relID)
	writeJSON(w, http.StatusOK, map[string]string{"message": "deleted"})
}

type parsedSigningMultipart struct {
	certProfileID int64
	p12Path       string
	p12Pass       string
	updatePass    bool
	clearPass     bool
	provPath      string
	bundlePattern string
}

func parseSigningMultipart(r *http.Request, certDir string, curCertProfileID int64, curP12Path, curProvPath, curBundlePattern string) (*parsedSigningMultipart, int, string) {
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		return nil, http.StatusBadRequest, "解析表单失败: " + err.Error()
	}

	res := &parsedSigningMultipart{
		certProfileID: curCertProfileID,
		p12Path:       curP12Path,
		provPath:      curProvPath,
		bundlePattern: curBundlePattern,
	}

	if r.Form.Has("cert_profile_id") {
		rawID := strings.TrimSpace(r.FormValue("cert_profile_id"))
		if rawID == "" || rawID == "0" {
			res.certProfileID = 0
		} else if parsedID, err := strconv.ParseInt(rawID, 10, 64); err == nil && parsedID > 0 {
			res.certProfileID = parsedID
		} else {
			return nil, http.StatusBadRequest, "无效的证书版本 ID"
		}
	}

	if r.Form.Has("custom_bundle_id_pattern") {
		res.bundlePattern = strings.TrimSpace(r.FormValue("custom_bundle_id_pattern"))
	}
	if r.FormValue("clear_p12") == "1" {
		if res.p12Path != "" {
			_ = os.Remove(res.p12Path)
		}
		res.p12Path = ""
	}
	if r.FormValue("clear_mobileprovision") == "1" {
		if res.provPath != "" {
			_ = os.Remove(res.provPath)
		}
		res.provPath = ""
	}

	saveUploadedCert := func(formField, filename string) (string, bool, error) {
		f, _, ferr := r.FormFile(formField)
		if ferr != nil {
			if errors.Is(ferr, http.ErrMissingFile) {
				return "", false, nil
			}
			return "", false, ferr
		}
		defer f.Close()
		data, rerr := io.ReadAll(io.LimitReader(f, 10<<20))
		if rerr != nil || len(data) == 0 {
			return "", false, errors.New("证书文件为空或读取失败")
		}
		if err := os.MkdirAll(certDir, 0o755); err != nil {
			return "", false, err
		}
		dst := filepath.Join(certDir, filename)
		if err := os.WriteFile(dst, data, 0o600); err != nil {
			return "", false, err
		}
		return dst, true, nil
	}

	if dst, ok, err := saveUploadedCert("p12", "adhoc_cert.p12"); err != nil {
		return nil, http.StatusBadRequest, "保存 .p12 失败: " + err.Error()
	} else if ok {
		res.p12Path = dst
	}

	if dst, ok, err := saveUploadedCert("mobileprovision", "adhoc.mobileprovision"); err != nil {
		return nil, http.StatusBadRequest, "保存 .mobileprovision 失败: " + err.Error()
	} else if ok {
		res.provPath = dst
	}

	res.p12Pass = r.FormValue("custom_p12_password")
	res.updatePass = res.p12Pass != ""
	res.clearPass = r.FormValue("clear_p12_password") == "1" || r.FormValue("clear_p12") == "1"
	return res, 0, ""
}

func (s *Server) handleAdminUpdateAppSigning(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if signer.SanitizeUDID(id) == "" {
		writeJSONError(w, http.StatusBadRequest, "无效的应用 ID")
		return
	}
	app, err := s.store.GetApp(id)
	if errors.Is(err, db.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "应用不存在")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	parsed, status, msg := parseSigningMultipart(
		r,
		s.cfg.AppDefaultCertsDir(app.ID),
		app.CertProfileID,
		app.CustomP12Path,
		app.CustomMobileprovision,
		app.CustomBundleIDPattern,
	)
	if status != 0 {
		writeJSONError(w, status, msg)
		return
	}

	if err := s.store.UpdateAppSigning(app.ID, parsed.certProfileID, parsed.p12Path, parsed.p12Pass, parsed.provPath, parsed.bundlePattern, parsed.updatePass, parsed.clearPass); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "更新应用签名配置失败: "+err.Error())
		return
	}

	if app.Platform == db.PlatformIOS {
		s.signer.DeleteAppSignedCache(app.ID)
	}

	updated, err := s.store.GetApp(app.ID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"app": updated})
}

func (s *Server) handleAdminUpdateReleaseSigning(w http.ResponseWriter, r *http.Request) {
	appID := strings.TrimSpace(r.PathValue("id"))
	if signer.SanitizeUDID(appID) == "" {
		writeJSONError(w, http.StatusBadRequest, "无效的应用 ID")
		return
	}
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
	rel, err := s.store.GetRelease(appID, relID)
	if errors.Is(err, db.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "版本记录不存在")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	parsed, status, msg := parseSigningMultipart(
		r,
		s.cfg.ReleaseCertsDir(appID, relID),
		rel.CertProfileID,
		rel.CustomP12Path,
		rel.CustomMobileprovision,
		rel.CustomBundleIDPattern,
	)
	if status != 0 {
		writeJSONError(w, status, msg)
		return
	}

	if err := s.store.UpdateReleaseSigning(appID, relID, parsed.certProfileID, parsed.p12Path, parsed.p12Pass, parsed.provPath, parsed.bundlePattern, parsed.updatePass, parsed.clearPass); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "更新版本签名配置失败: "+err.Error())
		return
	}

	if app.Platform == db.PlatformIOS {
		s.signer.DeleteReleaseSignedCache(appID, relID)
	}

	updatedRel, err := s.store.GetRelease(appID, relID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"release": updatedRel})
}

func (s *Server) syncActiveGlobalCertToConfig(cp *db.CertProfile) error {
	if cp == nil || cp.Scope != "global" {
		return nil
	}
	s.cfg.Update(func(c *config.Config) {
		c.Apple.KeyID = cp.KeyID
		c.Apple.IssuerID = cp.IssuerID
		c.Apple.P8Path = cp.P8Path
		c.Apple.P12Path = cp.P12Path
		c.Apple.P12Password = cp.P12Password
		c.Apple.ProfileName = cp.ProfileName
		c.Apple.BundleIDPattern = cp.BundleIDPattern
		c.Apple.BundleIDResourceID = cp.BundleIDResourceID
		c.Apple.CertID = cp.CertID
		c.Apple.StaticMobileProvision = cp.StaticMobileprovision
	})
	if err := s.cfg.SaveToStore(s.store); err != nil {
		return err
	}
	s.signer.ResetAppleCache()
	return nil
}

func saveCertProfileFiles(r *http.Request, cp *db.CertProfile, certDir string) error {
	saveFile := func(field, filename string) (string, bool, error) {
		f, _, ferr := r.FormFile(field)
		if ferr != nil {
			if errors.Is(ferr, http.ErrMissingFile) {
				return "", false, nil
			}
			return "", false, ferr
		}
		defer f.Close()
		data, rerr := io.ReadAll(io.LimitReader(f, 10<<20))
		if rerr != nil || len(data) == 0 {
			return "", false, errors.New("证书文件为空或读取失败")
		}
		if err := os.MkdirAll(certDir, 0o755); err != nil {
			return "", false, err
		}
		dst := filepath.Join(certDir, filename)
		if err := os.WriteFile(dst, data, 0o600); err != nil {
			return "", false, err
		}
		return dst, true, nil
	}

	if dst, ok, err := saveFile("p8", "asc_authkey.p8"); err != nil {
		return fmt.Errorf("保存 .p8 失败: %w", err)
	} else if ok {
		cp.P8Path = dst
	}
	if dst, ok, err := saveFile("p12", "adhoc_cert.p12"); err != nil {
		return fmt.Errorf("保存 .p12 失败: %w", err)
	} else if ok {
		cp.P12Path = dst
	}
	if dst, ok, err := saveFile("mobileprovision", "static.mobileprovision"); err != nil {
		return fmt.Errorf("保存 .mobileprovision 失败: %w", err)
	} else if ok {
		cp.StaticMobileprovision = dst
	}
	return nil
}

func (s *Server) handleAdminListCertProfiles(w http.ResponseWriter, r *http.Request) {
	scope := strings.TrimSpace(r.URL.Query().Get("scope"))
	if scope == "" {
		scope = "global"
	}
	list, err := s.store.ListCertProfiles(scope)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if scope == "global" && len(list) == 0 {
		snap := s.cfg.Snapshot()
		if snap.Apple.P12Path != "" || snap.Apple.KeyID != "" || snap.Apple.P8Path != "" || snap.Apple.StaticMobileProvision != "" {
			seed := &db.CertProfile{
				Name:                  "默认全局证书",
				Scope:                 "global",
				KeyID:                 snap.Apple.KeyID,
				IssuerID:              snap.Apple.IssuerID,
				P8Path:                snap.Apple.P8Path,
				P12Path:               snap.Apple.P12Path,
				P12Password:           snap.Apple.P12Password,
				ProfileName:           snap.Apple.ProfileName,
				BundleIDPattern:       snap.Apple.BundleIDPattern,
				BundleIDResourceID:    snap.Apple.BundleIDResourceID,
				CertID:                snap.Apple.CertID,
				StaticMobileprovision: snap.Apple.StaticMobileProvision,
				IsActive:              true,
			}
			if err := s.store.CreateCertProfile(seed); err == nil {
				list, _ = s.store.ListCertProfiles("global")
			}
		}
	}
	if list == nil {
		list = []db.CertProfile{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"certs": list})
}

func (s *Server) handleAdminCreateCertProfile(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		writeJSONError(w, http.StatusBadRequest, "解析证书表单失败: "+err.Error())
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		writeJSONError(w, http.StatusBadRequest, "证书版本名称不能为空")
		return
	}
	scope := strings.TrimSpace(r.FormValue("scope"))
	if scope == "" {
		scope = "global"
	}

	cp := &db.CertProfile{
		Name:                  name,
		Scope:                 scope,
		KeyID:                 strings.TrimSpace(r.FormValue("key_id")),
		IssuerID:              strings.TrimSpace(r.FormValue("issuer_id")),
		P8Path:                strings.TrimSpace(r.FormValue("p8_path")),
		P12Path:               strings.TrimSpace(r.FormValue("p12_path")),
		P12Password:           r.FormValue("p12_password"),
		ProfileName:           strings.TrimSpace(r.FormValue("profile_name")),
		BundleIDPattern:       strings.TrimSpace(r.FormValue("bundle_id_pattern")),
		BundleIDResourceID:    strings.TrimSpace(r.FormValue("bundle_id_resource_id")),
		CertID:                strings.TrimSpace(r.FormValue("cert_id")),
		StaticMobileprovision: strings.TrimSpace(r.FormValue("static_mobileprovision")),
	}

	if err := s.store.CreateCertProfile(cp); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "创建证书版本失败: "+err.Error())
		return
	}

	certDir := s.cfg.GlobalCertVersionDir(cp.ID)
	if scope != "global" {
		certDir = filepath.Join(s.cfg.AppDefaultCertsDir(scope), fmt.Sprintf("v%d", cp.ID))
	}
	if err := saveCertProfileFiles(r, cp, certDir); err != nil {
		_ = os.RemoveAll(certDir)
		_ = s.store.DeleteCertProfile(cp.ID)
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	_ = s.store.UpdateCertProfile(cp, cp.P12Password != "", false)

	wantActive := r.FormValue("activate") == "1" || r.FormValue("activate") == "true"
	if !wantActive && scope == "global" {
		if existing, err := s.store.ListCertProfiles("global"); err == nil && len(existing) == 1 {
			wantActive = true
		}
	}
	if wantActive {
		if activated, err := s.store.ActivateCertProfile(cp.ID); err == nil {
			cp = activated
			_ = s.syncActiveGlobalCertToConfig(cp)
		}
	}

	saved, err := s.store.GetCertProfile(cp.ID)
	if err != nil {
		saved = cp
	}
	writeJSON(w, http.StatusCreated, map[string]any{"cert": saved})
}

func (s *Server) handleAdminUpdateCertProfile(w http.ResponseWriter, r *http.Request) {
	certID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("certId")), 10, 64)
	if err != nil || certID <= 0 {
		writeJSONError(w, http.StatusBadRequest, "无效的证书 ID")
		return
	}
	cp, err := s.store.GetCertProfile(certID)
	if errors.Is(err, db.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "证书版本不存在")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if err := r.ParseMultipartForm(16 << 20); err != nil {
		writeJSONError(w, http.StatusBadRequest, "解析表单失败: "+err.Error())
		return
	}

	if v := strings.TrimSpace(r.FormValue("name")); v != "" {
		cp.Name = v
	}
	if r.Form.Has("key_id") {
		cp.KeyID = strings.TrimSpace(r.FormValue("key_id"))
	}
	if r.Form.Has("issuer_id") {
		cp.IssuerID = strings.TrimSpace(r.FormValue("issuer_id"))
	}
	if r.Form.Has("profile_name") {
		cp.ProfileName = strings.TrimSpace(r.FormValue("profile_name"))
	}
	if r.Form.Has("bundle_id_pattern") {
		cp.BundleIDPattern = strings.TrimSpace(r.FormValue("bundle_id_pattern"))
	}
	if r.Form.Has("bundle_id_resource_id") {
		cp.BundleIDResourceID = strings.TrimSpace(r.FormValue("bundle_id_resource_id"))
	}
	if r.Form.Has("cert_id") {
		cp.CertID = strings.TrimSpace(r.FormValue("cert_id"))
	}
	if r.Form.Has("static_mobileprovision") {
		cp.StaticMobileprovision = strings.TrimSpace(r.FormValue("static_mobileprovision"))
	}

	certDir := s.cfg.GlobalCertVersionDir(cp.ID)
	if cp.Scope != "global" {
		certDir = filepath.Join(s.cfg.AppDefaultCertsDir(cp.Scope), fmt.Sprintf("v%d", cp.ID))
	}
	if err := saveCertProfileFiles(r, cp, certDir); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	pass := r.FormValue("p12_password")
	updatePass := pass != ""
	if updatePass {
		cp.P12Password = pass
	}
	clearPass := r.FormValue("clear_p12_password") == "1"

	if err := s.store.UpdateCertProfile(cp, updatePass, clearPass); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "更新证书版本失败: "+err.Error())
		return
	}

	updated, _ := s.store.GetCertProfile(cp.ID)
	if updated != nil && updated.IsActive && updated.Scope == "global" {
		_ = s.syncActiveGlobalCertToConfig(updated)
	}
	writeJSON(w, http.StatusOK, map[string]any{"cert": updated})
}

func (s *Server) handleAdminActivateCertProfile(w http.ResponseWriter, r *http.Request) {
	certID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("certId")), 10, 64)
	if err != nil || certID <= 0 {
		writeJSONError(w, http.StatusBadRequest, "无效的证书 ID")
		return
	}
	cp, err := s.store.ActivateCertProfile(certID)
	if errors.Is(err, db.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "证书版本不存在")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if cp.Scope == "global" {
		if err := s.syncActiveGlobalCertToConfig(cp); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "同步全局证书配置失败: "+err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"cert":     cp,
		"settings": snapshotToSettingsDTO(s.cfg.Snapshot()),
	})
}

func (s *Server) handleAdminDeleteCertProfile(w http.ResponseWriter, r *http.Request) {
	certID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("certId")), 10, 64)
	if err != nil || certID <= 0 {
		writeJSONError(w, http.StatusBadRequest, "无效的证书 ID")
		return
	}
	cp, err := s.store.GetCertProfile(certID)
	if errors.Is(err, db.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "证书版本不存在")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if cp.IsActive {
		writeJSONError(w, http.StatusBadRequest, "无法删除当前正在使用的证书版本，请先切换其他证书版本")
		return
	}
	if err := s.store.DeleteCertProfile(certID); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if cp.Scope == "global" {
		_ = os.RemoveAll(s.cfg.GlobalCertVersionDir(certID))
	} else {
		_ = os.RemoveAll(filepath.Join(s.cfg.AppDefaultCertsDir(cp.Scope), fmt.Sprintf("v%d", certID)))
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": "deleted"})
}

func (s *Server) handleAdminListBackups(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"backups": s.store.ListBackups(s.cfg.BackupsDir()),
	})
}

func (s *Server) handleAdminCreateBackup(w http.ResponseWriter, r *http.Request) {
	if err := s.store.RotateBackup(s.cfg.BackupsDir()); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "备份失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"backups": s.store.ListBackups(s.cfg.BackupsDir()),
	})
}

func (s *Server) handleAdminDownloadBackup(w http.ResponseWriter, r *http.Request) {
	slot := strings.TrimSpace(r.PathValue("slot"))
	if slot == "current" {
		if err := s.store.RotateBackup(s.cfg.BackupsDir()); err != nil {
			http.Error(w, "snapshot failed: "+err.Error(), http.StatusInternalServerError)
			return
		}
		baks := s.store.ListBackups(s.cfg.BackupsDir())
		if len(baks) > 1 && baks[1].Exists {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", `attachment; filename="dist.db"`)
			http.ServeFile(w, r, baks[1].Path)
			return
		}
	}
	for _, b := range s.store.ListBackups(s.cfg.BackupsDir()) {
		if b.Slot == slot && b.Exists {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, b.FileName))
			http.ServeFile(w, r, b.Path)
			return
		}
	}
	http.NotFound(w, r)
}
