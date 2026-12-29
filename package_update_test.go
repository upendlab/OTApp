package main

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"otapp/internal/apple"
	"otapp/internal/config"
	"otapp/internal/db"
	"otapp/internal/handler"
	"otapp/internal/signer"
)

func TestAdminPackageUpdate(t *testing.T) {
	cfg, err := config.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Update(func(c *config.Config) {
		c.Server.AdminUsername = "test-admin"
		c.Server.AdminPassword = "secret123"
		c.Server.SessionSecret = "fixedtestsecret"
	})
	store, err := db.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	srv, err := handler.NewServer(cfg, store, signer.NewManager(cfg, store, apple.NewClient(cfg)), webFS)
	if err != nil {
		t.Fatal(err)
	}

	original := buildDummyAPK(t)
	originalPath := filepath.Join(t.TempDir(), "original.apk")
	if err := os.WriteFile(originalPath, original, 0600); err != nil {
		t.Fatal(err)
	}
	for _, app := range []*db.App{
		{ID: "project-app", Name: "项目应用", Platform: db.PlatformAndroid, Version: "1.5.2", BundleID: "com.example.androidtest", IPAPath: originalPath, Status: 1},
		{ID: "standalone", Name: "独立应用", Platform: db.PlatformAndroid, Version: "1.5.2", IPAPath: originalPath, ReleaseNotes: "原更新日志", Status: 1},
		{ID: "empty-app", Name: "没有包的应用", Platform: db.PlatformAndroid, Status: 1},
		{ID: "other-app", Name: "另一个应用", Platform: db.PlatformAndroid, BundleID: "com.example.other", IPAPath: originalPath, Status: 1},
	} {
		if err := store.CreateApp(app); err != nil {
			t.Fatal(err)
		}
	}
	project := &db.Project{Name: "示例项目", ShareSlug: "sample-project"}
	if err := store.CreateProject(project); err != nil {
		t.Fatal(err)
	}
	if err := store.SetProjectApp(project.ID, db.PlatformAndroid, "project-app"); err != nil {
		t.Fatal(err)
	}
	projectID := strconv.FormatInt(project.ID, 10)

	login := httptest.NewRecorder()
	srv.ServeHTTP(login, httptest.NewRequest(http.MethodPost, "/api/admin/login",
		strings.NewReader(`{"username":"test-admin","password":"secret123"}`)))
	var credentials struct{ Token string }
	if err := decodeAPIData(login.Body, &credentials); login.Code != http.StatusOK || err != nil || credentials.Token == "" {
		t.Fatalf("login failed: status %d, err %v", login.Code, err)
	}

	get := func(url string, auth bool, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, url, nil)
		if auth {
			req.Header.Set("Authorization", "Bearer "+credentials.Token)
		}
		res := httptest.NewRecorder()
		srv.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("%s response %d: %s", url, res.Code, res.Body)
		}
		return res
	}
	get("/api/admin/metrics", false, 401)
	get("/api/admin/apps?page_size=201", true, 400)
	var page struct {
		Apps        []db.App
		Page, Total int
	}
	resp := get("/api/admin/apps?page=2&page_size=1", true, 200)
	if err := decodeAPIData(resp.Body, &page); err != nil || page.Page != 2 || page.Total != 4 || len(page.Apps) != 1 {
		t.Fatalf("unexpected page %+v %v", page, err)
	}
	stats := get("/api/admin/metrics", true, 200)
	if !strings.Contains(stats.Body.String(), "GET /api/admin/apps") || strings.Contains(stats.Body.String(), credentials.Token) {
		t.Fatal("unexpected metrics")
	}
	apk := buildVersionedDummyAPK(t, "2.0.0", 200)
	upload := func(t *testing.T, token string, cookieOnly bool, fields map[string]string, name string, data []byte, want int) *httptest.ResponseRecorder {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		part, err := form.CreateFormFile("package", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(data); err != nil {
			t.Fatal(err)
		}
		for key, value := range fields {
			if err := form.WriteField(key, value); err != nil {
				t.Fatal(err)
			}
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/admin/packages/update", &body)
		req.Header.Set("Content-Type", form.FormDataContentType())
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if cookieOnly {
			for _, cookie := range login.Result().Cookies() {
				req.AddCookie(cookie)
			}
		}
		res := httptest.NewRecorder()
		srv.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("status %d, want %d: %s", res.Code, want, res.Body.String())
		}
		return res
	}
	target := map[string]string{"app_id": "project-app", "project_id": projectID}
	upload(t, "", true, target, "next.apk", apk, http.StatusUnauthorized)
	upload(t, "invalid", false, target, "next.apk", apk, http.StatusUnauthorized)
	for _, test := range []struct {
		appID, projectID string
		status           int
	}{
		{"", projectID, http.StatusBadRequest},
		{"project-app", "", http.StatusBadRequest},
		{"project-app", "sample-project", http.StatusBadRequest},
		{"project-app", "999", http.StatusConflict},
		{"standalone", projectID, http.StatusConflict},
		{"missing", "", http.StatusNotFound},
		{"empty-app", "", http.StatusNotFound},
		{"other-app", "", http.StatusConflict},
	} {
		upload(t, credentials.Token, false, map[string]string{"app_id": test.appID, "project_id": test.projectID}, "next.apk", apk, test.status)
	}
	upload(t, credentials.Token, false, target, "wrong.ipa", buildDummyIPA(t), http.StatusBadRequest)
	blockedPath := cfg.AppRawAPKDir("project-app")
	if err := os.WriteFile(blockedPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	upload(t, credentials.Token, false, target, "next.apk", apk, http.StatusInternalServerError)
	if history, err := store.ListReleases("project-app"); err != nil || len(history) != 0 {
		t.Fatalf("failed upload changed the release history: %+v (%v)", history, err)
	}
	if err := os.Remove(blockedPath); err != nil {
		t.Fatal(err)
	}
	target["release_notes"] = "修复问题"
	target["name"] = "不覆盖项目应用名"
	updated := upload(t, credentials.Token, false, target, "next.apk", apk, http.StatusOK)
	var result struct{ App db.App }
	if err := decodeAPIData(updated.Body, &result); err != nil {
		t.Fatal(err)
	}
	if app := result.App; app.ID != "project-app" || app.ProjectID != project.ID ||
		app.Name != "项目应用" || app.Version != "2.0.0" || app.Build != "200" || app.ReleaseNotes != "修复问题" {
		t.Fatalf("unexpected application: %+v", app)
	}
	history, err := store.ListReleases(result.App.ID)
	if err != nil || len(history) != 2 || history[0].ID != result.App.ActiveReleaseID || history[1].FilePath != originalPath {
		t.Fatalf("unexpected release history: %+v (%v)", history, err)
	}
	if data, err := os.ReadFile(history[0].FilePath); err != nil || !bytes.Equal(data, apk) {
		t.Fatalf("published file differs from upload: %v", err)
	}
	upload(t, credentials.Token, false, map[string]string{"app_id": "standalone"}, "next.apk", apk, http.StatusOK)
	standalone, err := store.GetApp("standalone")
	if err != nil || standalone.ActiveReleaseID == 0 || standalone.ReleaseNotes != "原更新日志" {
		t.Fatalf("unexpected standalone application: %+v (%v)", standalone, err)
	}
}
