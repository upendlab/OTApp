package handler

import (
	"bytes"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"otapp/internal/config"
)

func TestPackageUploadLimits(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: cfg, uploads: make(chan struct{}, 1), maxPackage: 4}
	for _, tc := range []struct {
		body string
		code int
	}{{"1234", 200}, {"12345", 413}} {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		part, err := mw.CreateFormFile("file", "app.apk")
		if err != nil {
			t.Fatal(err)
		}
		part.Write([]byte(tc.body))
		mw.Close()
		r := httptest.NewRequest("POST", "/", &buf)
		r.ContentLength = -1
		r.Header.Set("Content-Type", mw.FormDataContentType())
		w := httptest.NewRecorder()
		result, ok := s.receivePackage(w, r)
		if w.Code != tc.code || ok != (tc.code == 200) {
			t.Fatalf("response %d %s", w.Code, w.Body)
		}
		if ok {
			os.Remove(result.TmpPath)
		}
		if matches, _ := filepath.Glob(filepath.Join(dir, "upload_*.pkg")); len(matches) > 0 {
			t.Fatal(matches)
		}
	}
	s.uploads <- struct{}{}
	w := httptest.NewRecorder()
	s.receivePackage(w, httptest.NewRequest("POST", "/", nil))
	if w.Code != 429 {
		t.Fatal(w.Code)
	}
	t.Setenv("OTAPP_MAX_PACKAGE_MB", "3")
	if n, e := packageLimit(); e != nil || n != 3<<20 {
		t.Fatal(n, e)
	}
	t.Setenv("OTAPP_MAX_PACKAGE_MB", "-1")
	if _, e := packageLimit(); e == nil {
		t.Fatal("invalid limit accepted")
	}
}

func TestStaleUploadCleanup(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"upload_123.pkg", "upload_456.pkg", "other.pkg"} {
		p := filepath.Join(dir, name)
		if e := os.WriteFile(p, []byte("data"), 0600); e != nil {
			t.Fatal(e)
		}
		if name != "upload_456.pkg" {
			old := time.Now().Add(-2 * time.Hour)
			if e := os.Chtimes(p, old, old); e != nil {
				t.Fatal(e)
			}
		}
	}
	staged := filepath.Join(dir, "raw_apk", "app", ".publish-123")
	if err := os.MkdirAll(filepath.Dir(staged), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staged, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(staged, old, old); err != nil {
		t.Fatal(err)
	}
	CleanStaleUploads(dir)
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatal("staged package not removed")
	}
	for _, name := range []string{"upload_123.pkg", "upload_456.pkg", "other.pkg"} {
		_, err := os.Stat(filepath.Join(dir, name))
		if os.IsNotExist(err) != (name == "upload_123.pkg") {
			t.Fatal(name, err)
		}
	}
}
