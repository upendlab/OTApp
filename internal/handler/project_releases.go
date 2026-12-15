package handler

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"otapp/internal/db"
)

type publicRelease struct {
	ReleaseID    int64     `json:"release_id"`
	Version      string    `json:"version"`
	Build        string    `json:"build"`
	FileName     string    `json:"file_name"`
	PackageType  string    `json:"package_type,omitempty"`
	ReleaseNotes string    `json:"release_notes,omitempty"`
	FileSize     int64     `json:"file_size"`
	SHA256       string    `json:"sha256,omitempty"`
	PublishedAt  time.Time `json:"published_at"`
	DownloadURL  string    `json:"download_url,omitempty"`
	InstallURL   string    `json:"install_url,omitempty"`
}

func distributionPackageName(app *db.App, version, extension string) string {
	if app.ProjectSlug == "" {
		return app.ShareSlug + "." + extension
	}
	return app.ProjectSlug + "_" + app.Platform + "_" + safeASCIIFilename(version) + "." + extension
}

func (s *Server) signedPackageURL(app *db.App, release *db.AppRelease, projectURL bool, now time.Time) string {
	file := app.FileName
	if release != nil {
		file = release.FileName
	}
	ext := packageExtension(app.Platform, file)
	if ext == "" || app.Platform == db.PlatformIOS {
		return ""
	}
	filename := app.ID + "." + ext
	releaseID := ""
	if release != nil {
		releaseID = strconv.FormatInt(release.ID, 10)
		if projectURL {
			filename = distributionPackageName(app, release.Version, ext)
		}
	}
	return s.signedDownloadURL("/download/"+url.PathEscape(filename), releaseID, now)
}

func (s *Server) handleAppReleases(w http.ResponseWriter, r *http.Request) {
	s.handleReleases(w, r, r.PathValue("identifier"), r.URL.Query().Get("platform"), false)
}

func (s *Server) handleProjectReleases(w http.ResponseWriter, r *http.Request) {
	s.handleReleases(w, r, r.PathValue("project"), r.PathValue("platform"), true)
}

func (s *Server) handleReleases(w http.ResponseWriter, r *http.Request, identifier, platform string, projectOnly bool) {
	w.Header().Set("Cache-Control", "private, no-store")
	if !validShareSlug(identifier) || !slices.Contains(distributionPlatforms, platform) {
		writeJSONError(w, http.StatusBadRequest, "项目 ID 或平台无效")
		return
	}
	var app *db.App
	var err error
	if projectOnly {
		app, err = s.store.GetProjectAppBySlug(platform, identifier)
	} else {
		app, err = s.store.GetAppByDistributionSlug(platform, identifier)
		if err == nil && app.ProjectID != 0 && app.ProjectSlug != identifier {
			err = db.ErrNotFound
		}
	}
	if errors.Is(err, db.ErrNotFound) || (err == nil && app.Status != 1) {
		writeJSONError(w, http.StatusNotFound, "该平台没有已启用的项目应用")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "无法读取项目应用")
		return
	}
	releases, err := s.store.ListReleases(app.ID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "无法读取项目版本")
		return
	}
	versions := make([]publicRelease, 0, len(releases))
	var latest *publicRelease
	var active *db.AppRelease
	for i := range releases {
		release := &releases[i]
		extension := packageExtension(platform, release.FileName)
		entry := publicRelease{
			ReleaseID: release.ID, Version: release.Version, Build: release.Build,
			FileName: distributionPackageName(app, release.Version, extension),
			FileSize: release.FileSize, SHA256: release.SHA256, PublishedAt: release.CreatedAt,
		}
		if platform == db.PlatformWindows {
			entry.PackageType = extension
		}
		versions = append(versions, entry)
		if release.ID == app.ActiveReleaseID {
			active, latest = release, &entry
		}
	}
	if latest == nil && app.ActiveReleaseID == 0 && app.IPAPath != "" {
		// Packages imported before release records existed still work through their original URL.
		extension := packageExtension(platform, app.FileName)
		latest = &publicRelease{
			Version: app.Version, Build: app.Build, FileName: distributionPackageName(app, app.Version, extension),
			FileSize: app.FileSize, SHA256: app.SHA256, PublishedAt: app.CreatedAt,
		}
		if platform == db.PlatformWindows {
			latest.PackageType = extension
		}
		if len(versions) == 0 {
			versions = append(versions, *latest)
		}
	}
	base := s.baseURL(r)
	shareURL := base + sharePath(app)
	if latest != nil {
		if platform == db.PlatformIOS {
			// iOS uses the existing device registration and signing flow.
			latest.InstallURL = shareURL
		} else {
			path := s.signedPackageURL(app, active, app.ProjectID != 0, time.Now())
			if path == "" {
				writeJSONError(w, http.StatusNotFound, "当前版本的安装包不可用")
				return
			}
			latest.DownloadURL = base + path
			if platform == db.PlatformWindows {
				latest.ReleaseNotes = app.ReleaseNotes
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"identifier": identifier, "project_id": app.ProjectSlug, "platform": platform, "share_url": shareURL,
		"versions": versions, "latest": latest,
	})
}
