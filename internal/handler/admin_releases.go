package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"

	"otapp/internal/db"
)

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
