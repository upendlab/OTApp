package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"otapp/internal/db"
)

var distributionPlatforms = []string{db.PlatformAndroid, db.PlatformIOS, db.PlatformWindows}

var platformLabels = map[string]string{
	db.PlatformAndroid: "Android",
	db.PlatformIOS:     "iOS",
	db.PlatformWindows: "Windows",
}

func validShareSlug(slug string) bool {
	return len(slug) >= 1 && len(slug) <= 64 && strings.Trim(slug, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_") == ""
}

func (s *Server) handleAdminSaveProject(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name      string `json:"name"`
		ShareSlug string `json:"share_slug"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 128<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	project := db.Project{Name: strings.TrimSpace(body.Name), ShareSlug: strings.TrimSpace(body.ShareSlug)}
	if project.Name == "" {
		writeJSONError(w, http.StatusBadRequest, "项目名称不能为空")
		return
	}
	if !validShareSlug(project.ShareSlug) {
		writeJSONError(w, http.StatusBadRequest, "项目链接名须为 1 至 64 个字符，仅支持英文字母、数字、下划线和连字符")
		return
	}

	status := http.StatusCreated
	var err error
	if r.Method == http.MethodPatch {
		project.ID, err = strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || project.ID <= 0 {
			writeJSONError(w, http.StatusBadRequest, "无效的项目 ID")
			return
		}
		status = http.StatusOK
		err = s.store.UpdateProject(project)
	} else {
		err = s.store.CreateProject(&project)
	}
	switch {
	case errors.Is(err, db.ErrLinkTaken):
		writeJSONError(w, http.StatusConflict, "链接名已被项目或应用占用")
	case errors.Is(err, db.ErrNotFound):
		writeJSONError(w, http.StatusNotFound, "项目不存在")
	case err != nil:
		writeJSONError(w, http.StatusInternalServerError, "保存项目失败")
	default:
		writeJSON(w, status, map[string]any{"project": project})
	}
}

func (s *Server) handleAdminSetProjectApp(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	platform := r.PathValue("platform")
	if err != nil || id <= 0 || !slices.Contains(distributionPlatforms, platform) {
		writeJSONError(w, http.StatusBadRequest, "无效的项目 ID 或平台")
		return
	}
	var body struct {
		AppID *string `json:"app_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 128<<10)).Decode(&body); err != nil || body.AppID == nil {
		writeJSONError(w, http.StatusBadRequest, "请选择要关联的应用")
		return
	}
	switch err := s.store.SetProjectApp(id, platform, strings.TrimSpace(*body.AppID)); {
	case errors.Is(err, db.ErrNotFound):
		writeJSONError(w, http.StatusNotFound, "项目不存在")
	case errors.Is(err, db.ErrProjectAppConflict):
		writeJSONError(w, http.StatusConflict, "应用无法关联，请检查平台、现有项目及平台占用情况")
	case err != nil:
		writeJSONError(w, http.StatusInternalServerError, "更新项目关联失败")
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
