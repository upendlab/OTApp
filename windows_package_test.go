package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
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

// A PE32+ header fixture without executable code, for tests on any host.
func windowsTestPackages(t *testing.T) ([]byte, []byte) {
	t.Helper()
	exe := make([]byte, 1024)
	copy(exe, "MZ")
	binary.LittleEndian.PutUint32(exe[0x3c:], 128)
	pe := exe[128:]
	copy(pe, "PE")
	binary.LittleEndian.PutUint16(pe[4:], 0x8664)
	binary.LittleEndian.PutUint16(pe[6:], 1)
	binary.LittleEndian.PutUint16(pe[20:], 240)
	binary.LittleEndian.PutUint16(pe[22:], 0x22)
	binary.LittleEndian.PutUint16(pe[24:], 0x20b)
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	for name, data := range map[string][]byte{"bin/demo.exe": exe, "docs/readme.txt": []byte("Windows demo")} {
		part, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return exe, archive.Bytes()
}

func TestWindowsDistribution(t *testing.T) {
	cfg, err := config.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Update(func(c *config.Config) {
		c.Server.AdminUsername = "tester"
		c.Server.AdminPassword = "test-password"
		c.Server.SessionSecret = "windows-test"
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
	login := httptest.NewRecorder()
	srv.ServeHTTP(login, httptest.NewRequest("POST", "/api/admin/login", strings.NewReader(`{"username":"tester","password":"test-password"}`)))
	var auth struct{ Token string }
	if err := decodeAPIData(login.Body, &auth); err != nil || auth.Token == "" {
		t.Fatal("test login failed", err)
	}

	request := func(method, path, contentType string, body io.Reader, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, body)
		if strings.HasPrefix(path, "/api/admin/") {
			req.Header.Set("Authorization", "Bearer "+auth.Token)
		}
		req.Header.Set("Content-Type", contentType)
		res := httptest.NewRecorder()
		srv.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("%s %s returned %d, want %d: %.250s", method, path, res.Code, want, res.Body.String())
		}
		return res
	}
	get := func(path string, want int) *httptest.ResponseRecorder {
		t.Helper()
		return request("GET", path, "", nil, want)
	}
	upload := func(path, filename string, data []byte, fields map[string]string, want int) db.App {
		t.Helper()
		var buf bytes.Buffer
		form := multipart.NewWriter(&buf)
		part, err := form.CreateFormFile("package", filename)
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
		res := request("POST", path, form.FormDataContentType(), &buf, want)
		var result struct{ App db.App }
		if want < 300 {
			if err := decodeAPIData(res.Body, &result); err != nil {
				t.Fatal(err)
			}
		}
		return result.App
	}
	type release struct {
		ID          int64 `json:"release_id"`
		Version     string
		Build       string
		Type        string `json:"package_type"`
		Name        string `json:"file_name"`
		Size        int64  `json:"file_size"`
		SHA256      string
		Notes       string `json:"release_notes"`
		DownloadURL string `json:"download_url"`
		InstallURL  string `json:"install_url"`
	}
	type catalog struct {
		Platform string
		Latest   release
		Versions []release
	}
	checkCatalog := func(path, filename string, data []byte) catalog {
		t.Helper()
		res := get(path, 200)
		var result catalog
		if err := decodeAPIData(res.Body, &result); err != nil {
			t.Fatal(err)
		}
		item := result.Latest
		if result.Platform != "windows" || item.Name != filename || "."+item.Type != filepath.Ext(filename) || item.InstallURL != "" || item.DownloadURL == "" || item.Size != int64(len(data)) || item.SHA256 != fmt.Sprintf("%x", sha256.Sum256(data)) {
			t.Fatalf("unexpected Windows release: %+v", result)
		}
		u, err := url.Parse(item.DownloadURL)
		if err != nil || u.Query().Get("release") != strconv.FormatInt(item.ID, 10) {
			t.Fatalf("missing signed release ID: %v", err)
		}
		dl := get(u.RequestURI(), 200)
		if !bytes.Equal(dl.Body.Bytes(), data) || dl.Header().Get("Content-Disposition") != fmt.Sprintf("attachment; filename=%q", filename) {
			t.Fatalf("incorrect download: %s", dl.Header())
		}
		head := request(http.MethodHead, u.RequestURI(), "", nil, 200)
		if head.Body.Len() != 0 || head.Header().Get("Content-Length") != strconv.Itoa(len(data)) {
			t.Fatal("incorrect HEAD response")
		}
		return result
	}

	const apps = "/api/admin/apps"
	const update = "/api/admin/packages/update"
	exe, archive := windowsTestPackages(t)
	upload(apps, "demo.exe", exe, nil, 400)
	upload(apps, "fake.exe", archive, map[string]string{"version": "1"}, 400)
	upload(apps, "incomplete.exe", exe[:160], map[string]string{"version": "1"}, 400)
	upload(apps, "fake.zip", exe, map[string]string{"version": "1"}, 400)
	upload(apps, "bad.msi", exe, map[string]string{"version": "1"}, 400)

	portable := upload(apps, "portable.zip", archive, map[string]string{"version": "1", "name": "便携版"}, 201)
	query := "/api/apps/" + portable.ShareSlug + "/releases?platform=windows"
	checkCatalog(query, portable.ShareSlug+".zip", archive)
	standaloneUpdate := upload(update, "new.exe", exe, map[string]string{"app_id": portable.ID, "version": "2"}, 200)
	if standaloneUpdate.Name != "便携版" || standaloneUpdate.Version != "2" {
		t.Fatalf("unexpected standalone EXE update: %+v", standaloneUpdate)
	}
	checkCatalog(query, portable.ShareSlug+".exe", exe)

	app := upload(apps, "Desktop.EXE", exe, map[string]string{"version": "1.0"}, 201)
	if app.Name != "Desktop" || app.Platform != db.PlatformWindows || app.Build != "" || !strings.HasSuffix(app.IPAPath, ".exe") {
		t.Fatalf("invalid Windows app: %+v", app)
	}
	appPath := apps + "/" + app.ID
	standalone := "/api/apps/" + app.ShareSlug + "/releases?platform=windows"
	first := checkCatalog(standalone, app.ShareSlug+".exe", exe)
	page := get("/s/windows/"+app.ShareSlug, 200).Body.String()
	if !strings.Contains(page, "下载 EXE") || strings.Contains(page, "udid.mobileconfig") {
		t.Fatal("wrong Windows share page")
	}
	link := downloadFromMarkup(t, page, "exe")
	get(strings.Replace(link, ".exe?", ".zip?", 1), 403)
	get("/udid.mobileconfig?app="+app.ID, 400)
	get("/api/status?app="+app.ID+"&udid=test", 400)
	upload(update, "next.zip", archive, map[string]string{"app_id": app.ID}, 400)
	upload(update, "wrong.apk", buildDummyAPK(t), map[string]string{"app_id": app.ID}, 400)
	if history, err := store.ListReleases(app.ID); err != nil || len(history) != 1 {
		t.Fatal("invalid update changed history")
	}

	project := &db.Project{Name: "Suite", ShareSlug: "suite"}
	if err := store.CreateProject(project); err != nil {
		t.Fatal(err)
	}
	projectID := strconv.FormatInt(project.ID, 10)
	request("PUT", "/api/admin/projects/"+projectID+"/apps/windows", "application/json", strings.NewReader(`{"app_id":"`+app.ID+`"}`), 204)
	for _, platform := range []string{db.PlatformAndroid, db.PlatformIOS} {
		if err := store.CreateApp(&db.App{ID: platform + "-demo", Platform: platform, Name: platform, Status: 1}); err != nil {
			t.Fatal(err)
		}
		if err := store.SetProjectApp(project.ID, platform, platform+"-demo"); err != nil {
			t.Fatal(err)
		}
	}
	fields := map[string]string{"app_id": app.ID, "version": "2.0", "build": "20", "release_notes": "新版"}
	upload(update, "new.ZIP", archive, fields, 400)
	fields["project_id"] = projectID
	updated := upload(update, "new.ZIP", archive, fields, 200)
	if updated.Name != app.Name || updated.FileName != "v2.0_b20.zip" {
		t.Fatalf("unexpected update: %+v", updated)
	}
	const projectURL = "/api/projects/suite/windows/releases"
	const shareURL = "/s/windows/suite"
	get(standalone, 404)
	checkCatalog("/api/apps/suite/releases?platform=windows", "suite_windows_2.0.zip", archive)
	published := checkCatalog(projectURL, "suite_windows_2.0.zip", archive)
	if published.Latest.Build != "20" || published.Latest.Version != "2.0" || published.Latest.Notes != "新版" || len(published.Versions) != 2 || published.Versions[1].Type != "exe" || published.Versions[1].DownloadURL != "" {
		t.Fatalf("wrong release history: %+v", published)
	}
	page = get(shareURL, 200).Body.String()
	for _, text := range []string{"下载 ZIP", "全部解压", "/s/android/suite", "/s/ios/suite"} {
		if !strings.Contains(page, text) {
			t.Fatalf("missing %s in Windows share page", text)
		}
	}
	if !strings.Contains(get("/s/android/suite", 200).Body.String(), shareURL) {
		t.Fatal("missing Windows link")
	}
	if !bytes.Equal(get(link, 200).Body.Bytes(), exe) {
		t.Fatal("initial signed URL changed content")
	}
	zipLink := downloadFromMarkup(t, page, "zip")
	firstPath := fmt.Sprintf("%s/releases/%d", appPath, first.Latest.ID)
	zipPath := fmt.Sprintf("%s/releases/%d", appPath, published.Latest.ID)
	redirect := get(firstPath+"/download", 302)
	if !bytes.Equal(get(redirect.Header().Get("Location"), 200).Body.Bytes(), exe) {
		t.Fatal("wrong historical package")
	}
	request("PATCH", firstPath, "application/json", strings.NewReader(`{"version":"1.1","build":"11"}`), 200)
	request("POST", firstPath+"/activate", "", nil, 200)
	rolledBack := checkCatalog(projectURL, "suite_windows_1.1.exe", exe)
	if rolledBack.Latest.ID != first.Latest.ID || rolledBack.Versions[0].Type != "zip" {
		t.Fatal("rollback lost per-release format")
	}
	if !bytes.Equal(get(zipLink, 200).Body.Bytes(), archive) {
		t.Fatal("rollback changed old link")
	}
	request("DELETE", zipPath, "", nil, 200)
	if _, err := os.Stat(updated.IPAPath); !os.IsNotExist(err) {
		t.Fatal("ZIP still exists")
	}
	get(zipLink, 404)
	request("PATCH", appPath+"/status", "application/json", strings.NewReader(`{"status":0}`), 200)
	get(link, 404)
	get(shareURL, 410)
	get(projectURL, 404)
	request("DELETE", appPath, "", nil, 200)
	if _, err := os.Stat(cfg.AppRawWindowsDir(app.ID)); !os.IsNotExist(err) {
		t.Fatal("Windows directory still exists")
	}
}
