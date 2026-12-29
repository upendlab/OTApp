package signer

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"sync"
	"time"
)

// Count waiters as well as the current owner so a lock cannot disappear mid-handoff.
type keyedLocks struct {
	mu      sync.Mutex
	entries map[string]*lockEntry
}

type lockEntry struct {
	mu   sync.Mutex
	refs int
}

func (k *keyedLocks) acquire(key string) func() {
	k.mu.Lock()
	if k.entries == nil {
		k.entries = map[string]*lockEntry{}
	}
	e := k.entries[key]
	if e == nil {
		e = &lockEntry{}
		k.entries[key] = e
	}
	e.refs++
	k.mu.Unlock()
	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		k.mu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(k.entries, key)
		}
		k.mu.Unlock()
	}
}

type limitedLog struct{ buf bytes.Buffer }

func (l *limitedLog) Write(p []byte) (int, error) {
	n := min(len(p), (32<<10)-l.buf.Len())
	l.buf.Write(p[:n])
	return len(p), nil
}

func executeSign(ctx context.Context, bin string, args ...string) error {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.WaitDelay = 2 * time.Second
	var output limitedLog
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("签名超时或取消: %w", ctx.Err())
		}
		return fmt.Errorf("zsign 签名失败: %w (%s)", err, output.buf.String())
	}
	return nil
}

func (m *Manager) Shutdown(ctx context.Context) {
	m.taskMu.Lock()
	m.closed = true
	m.taskMu.Unlock()
	done := make(chan struct{})
	go func() { m.jobs.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		m.cancel()
		<-done
	}
	m.cancel()
}

func (m *Manager) Stats() map[string]uint64 {
	return map[string]uint64{
		"active":    uint64(len(m.slots)),
		"admitted":  uint64(len(m.admitted)),
		"completed": m.completed.Load(),
		"failed":    m.failures.Load(),
		"total_ms":  m.elapsedMS.Load(),
	}
}
