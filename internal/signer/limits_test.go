package signer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"otapp/internal/config"
	"otapp/internal/db"
)

func TestSignLimits(t *testing.T) {
	var w limitedLog
	if n, e := w.Write([]byte(strings.Repeat("a", 65536))); n != 65536 || e != nil || w.buf.Len() != 32768 {
		t.Fatal(n, e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := executeSign(ctx, os.Args[0], "-test.run=^$"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	var locks keyedLocks
	var wg sync.WaitGroup
	count := 0
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); defer locks.acquire("profile")(); count++ }()
	}
	wg.Wait()
	if count != 100 || len(locks.entries) != 0 {
		t.Fatal(count, len(locks.entries))
	}
	m := NewManager(nil, nil, nil)
	m.setStatus("failed", StateFailed, "error")
	m.tasks["failed"].finished = time.Now().Add(-time.Hour)
	m.CleanExpiredSignedCache(0)
	if len(m.tasks) != 0 {
		t.Fatal("stale failure retained")
	}
	m.Shutdown(context.Background())
}

func TestExpiredIPARestartsSigning(t *testing.T) {
	m := testCacheManager(t)
	app := &db.App{ID: "sample", ActiveReleaseID: 1}
	p := m.SignedIPAPath(app.ID, 1, "device")
	if e := os.MkdirAll(filepath.Dir(p), 0755); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(p, []byte("ipa"), 0600); e != nil {
		t.Fatal(e)
	}
	if m.GetStatus(app, "device").State != StateReady {
		t.Fatal("not ready")
	}
	old := time.Now().Add(-192 * time.Hour)
	if e := os.Chtimes(p, old, old); e != nil {
		t.Fatal(e)
	}
	if m.CleanExpiredSignedCache(7) != 1 {
		t.Fatal("not expired")
	}
	// Occupy workers so the check does not contact Apple or launch an external process.
	for i := 0; i < cap(m.slots); i++ {
		m.slots <- struct{}{}
	}
	st := m.GetStatus(app, "device")
	if st.State != StatePending || len(m.admitted) != 1 {
		t.Fatal(st)
	}
	m.EnsureAsync(app, "device", "", "")
	if len(m.admitted) != 1 {
		t.Fatal("duplicate job")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m.Shutdown(ctx)
	if len(m.admitted) != 0 {
		t.Fatal("queue not drained")
	}
}

func testCacheManager(t *testing.T) *Manager {
	cfg, err := config.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return NewManager(cfg, nil, nil)
}

func TestSignDeadline(t *testing.T) {
	if os.Getenv("OTAPP_TEST_SIGN_CHILD") == "1" {
		time.Sleep(10 * time.Second)
		return
	}
	t.Setenv("OTAPP_TEST_SIGN_CHILD", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if err := executeSign(ctx, os.Args[0], "-test.run=^TestSignDeadline$"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}
