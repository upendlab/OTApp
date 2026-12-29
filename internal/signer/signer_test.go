package signer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"otapp/internal/apple"
	"otapp/internal/config"
	"otapp/internal/db"
)

func TestEffectiveBundleID(t *testing.T) {
	cfg := &config.Config{
		Apple: config.AppleConfig{BundleIDPattern: "com.acme.*"},
	}
	m := &Manager{cfg: cfg}

	if got := m.EffectiveBundleID(&db.App{ID: "a1b2c3", BundleID: "com.acme.wallet"}); got != "com.acme.wallet" {
		t.Fatalf("expected matching bundle ID preserved, got %s", got)
	}
	if got := m.EffectiveBundleID(&db.App{ID: "a1b2c3", BundleID: "com.other.game"}); got != "com.acme.a1b2c3" {
		t.Fatalf("expected wildcard fallback com.acme.a1b2c3, got %s", got)
	}
}

func TestDeviceCapAndCacheCleanup(t *testing.T) {
	tmpDir := t.TempDir()
	dataDir := filepath.Join(tmpDir, "data")

	cfg, err := config.New(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Update(func(c *config.Config) {
		c.Apple.MaxDevices = 2
	})
	store, err := db.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	_ = store.UpsertDevice(&db.Device{UDID: "udid-1"})
	_ = store.UpsertDevice(&db.Device{UDID: "udid-2"})

	m := NewManager(cfg, store, apple.NewClient(cfg))
	app := &db.App{ID: "x9k2m1", Name: "Test", BundleID: "com.acme.app", Version: "1.0", Build: "1"}

	_, err = m.ensureDeviceAndProfile(app, m.resolveSigning(app), "udid-3", "iPhone16,2", "18.0", "x9k2m1:0:udid-3")
	if err == nil || !strings.Contains(err.Error(), "100 台设备上限") {
		t.Fatalf("expected device limit error, got %v", err)
	}

	// Test signed cache expiration cleanup
	oldFile := m.SignedIPAPath("x9k2m1", 1, "udid-1")
	freshFile := m.SignedIPAPath("x9k2m1", 1, "udid-2")
	_ = os.MkdirAll(filepath.Dir(oldFile), 0o755)
	_ = os.WriteFile(oldFile, []byte("old"), 0o644)
	_ = os.WriteFile(freshFile, []byte("fresh"), 0o644)
	app.ActiveReleaseID = 1
	if m.GetStatus(app, "udid-1").State != StateReady {
		t.Fatal("expected cached IPA")
	}
	oldTime := time.Now().Add(-8 * 24 * time.Hour)
	_ = os.Chtimes(oldFile, oldTime, oldTime)

	removed := m.CleanExpiredSignedCache(7)
	if _, ok := m.getTaskStatus(taskKey(app.ID, 1, "udid-1")); ok {
		t.Fatal("expired file retained a ready task")
	}
	if removed != 1 {
		t.Fatalf("expected 1 expired file removed, got %d", removed)
	}
	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatal("expected oldFile to be removed")
	}
	if _, err := os.Stat(freshFile); err != nil {
		t.Fatal("expected freshFile to be kept")
	}
}
