package handler

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"otapp/internal/config"
	"otapp/internal/db"
)

func TestDownloadSignature(t *testing.T) {
	cfg, err := config.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Update(func(c *config.Config) { c.Server.SessionSecret = "test-key" })
	s := &Server{cfg: cfg}
	now := time.Unix(1700000000, 0)
	link := s.signedDownloadURL("/download/abc.apk", "12", now)
	valid := func(raw string, at time.Time) bool {
		return s.validDownloadSignature(httptest.NewRequest("GET", raw, nil), at)
	}
	if !valid(link, now) {
		t.Fatal("valid signature rejected")
	}
	if valid(link, now.Add(downloadLinkTTL)) {
		t.Fatal("expired signature accepted")
	}
	for _, bad := range []string{strings.Replace(link, "abc.apk", "xyz.apk", 1), strings.Replace(link, "release=12", "release=13", 1), link + "&release=13", "/download/abc.apk"} {
		if valid(bad, now) {
			t.Errorf("invalid link accepted: %s", bad)
		}
	}
	r := httptest.NewRequest("GET", link, nil)
	r.Header.Set("Range", "bytes=1-2")
	if !s.validDownloadSignature(r, now) {
		t.Fatal("range request rejected")
	}
}

func TestESAVerifyAPK(t *testing.T) {
	cfg, err := config.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Update(func(c *config.Config) { c.Server.SessionSecret = "test-key" })
	store, err := db.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s := &Server{cfg: cfg, store: store, mux: http.NewServeMux()}
	s.registerRoutes()

	apkPath := filepath.Join(t.TempDir(), "demo.apk")
	if err := os.WriteFile(apkPath, []byte("APK test body"), 0600); err != nil {
		t.Fatal(err)
	}
	app := &db.App{ID: "demo", ShareSlug: "_demo", Platform: db.PlatformAndroid, Status: 1, IPAPath: apkPath}
	for _, item := range []*db.App{app, {ID: "other", Platform: db.PlatformAndroid, Status: 1}} {
		if err := store.CreateApp(item); err != nil {
			t.Fatal(err)
		}
	}
	rel := &db.AppRelease{AppID: app.ID, Version: "1", FilePath: apkPath}
	otherRel := &db.AppRelease{AppID: "other", Version: "1", FilePath: apkPath}
	for _, item := range []*db.AppRelease{rel, otherRel} {
		if err := store.CreateRelease(item); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Now()
	path := "/download/demo.apk"
	release := strconv.FormatInt(rel.ID, 10)
	valid := s.signedDownloadURL(path, release, now)
	legacy := s.signedDownloadURL(path, "", now)

	check := func(t *testing.T, method, target string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, target, nil)
		response := httptest.NewRecorder()
		s.ServeHTTP(response, req)
		if response.Code != want {
			t.Fatalf("%s returned %d, want %d", method, response.Code, want)
		}
		return response
	}

	for _, link := range []string{valid, legacy} {
		response := check(t, http.MethodHead, esaAPKVerificationPrefix+link, http.StatusOK)
		if response.Body.Len() != 0 || response.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("verification served data or was cacheable: %#v", response.Header())
		}
		response = check(t, http.MethodGet, link, http.StatusOK)
		if response.Body.String() != "APK test body" || response.Header().Get("Content-Disposition") != `attachment; filename="_demo.apk"` {
			t.Fatal("download lost the original file or link-name filename")
		}
	}

	for name, link := range map[string]string{
		"expired":          s.signedDownloadURL(path, release, now.Add(-downloadLinkTTL-time.Minute)),
		"tampered path":    strings.Replace(valid, "demo.apk", "other.apk", 1),
		"tampered release": strings.Replace(valid, "release="+release, "release=999", 1),
		"tampered expiry":  strings.Replace(valid, "expires=", "expires=1", 1),
		"tampered HMAC":    strings.Replace(valid, "signature=", "signature=0", 1),
		"duplicate param":  valid + "&release=" + release,
		"missing HMAC":     path + "?release=" + release,
		"malformed query":  valid + "&x=%zz",
	} {
		t.Run(name, func(t *testing.T) {
			check(t, http.MethodHead, esaAPKVerificationPrefix+link, http.StatusForbidden)
			check(t, http.MethodGet, link, http.StatusForbidden)
		})
	}
	foreign := s.signedDownloadURL(path, strconv.FormatInt(otherRel.ID, 10), now)
	check(t, http.MethodHead, esaAPKVerificationPrefix+foreign, http.StatusForbidden)
	check(t, http.MethodGet, foreign, http.StatusNotFound)

	if err := store.UpdateAppStatus(app.ID, 0); err != nil {
		t.Fatal(err)
	}
	check(t, http.MethodHead, esaAPKVerificationPrefix+valid, http.StatusForbidden)
	check(t, http.MethodGet, valid, http.StatusNotFound)
}
