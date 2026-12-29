package handler

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"otapp/internal/db"
)

func (s *Server) handleAdminUploadApp(w http.ResponseWriter, r *http.Request) {
	up, ok := s.receivePackage(w, r)
	if !ok {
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

	up, ok := s.receivePackage(w, r)
	if !ok {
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

	up, ok := s.receivePackage(w, r)
	if !ok {
		return
	}
	defer os.Remove(up.TmpPath)
	if up.AppID == "" {
		writeJSONError(w, http.StatusBadRequest, "请填写软件 ID")
		return
	}
	var projectID int64
	if up.ProjectID != "" {
		var err error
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
	// Stage on the destination volumes before taking the SQLite writer.
	pkg, err := stageFile(s.packageRoot(meta.Platform, id), up.TmpPath, nil)
	if err != nil {
		writeJSONError(w, 500, err.Error())
		return
	}
	defer os.Remove(pkg)
	var icon string
	if len(iconBytes) > 0 {
		icon, err = stageFile(s.cfg.AppIconsDir(id), "", iconBytes)
		if err != nil {
			writeJSONError(w, 500, err.Error())
			return
		}
		defer os.Remove(icon)
	}
	err = s.store.PublishPackageUpdate(existing, &updated, func(release *db.AppRelease) error {
		destPath, fileName, err := s.packageDestPath(meta.Platform, id, release.ID, meta.Version, meta.Build, up.OrigFilename)
		if err != nil {
			return fmt.Errorf("创建应用目录失败: %w", err)
		}
		if err := os.Rename(pkg, destPath); err != nil {
			return fmt.Errorf("保存安装包失败: %w", err)
		}
		release.FilePath = destPath
		release.FileName = fileName
		if icon != "" {
			dir := s.cfg.ReleaseIconsDir(id, release.ID)
			if err := os.MkdirAll(dir, 0755); err != nil {
				return err
			}
			release.IconPath = filepath.Join(dir, "icon.png")
			if err := os.Rename(icon, release.IconPath); err != nil {
				return err
			}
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
