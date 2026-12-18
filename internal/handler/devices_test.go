package handler

import (
	"errors"
	"testing"

	"otapp/internal/apple"
	"otapp/internal/config"
)

func TestDevicePoolCache(t *testing.T) {
	var pool devicePool
	a := config.AppleConfig{KeyID: "k", IssuerID: "i", P8Path: "p"}
	pool.refresh(deviceAccount(a), func() ([]apple.Device, error) {
		if !pool.snapshot(a).Syncing {
			t.Fatal("expected in progress")
		}
		return []apple.Device{{ID: "1"}}, nil
	})
	failed := func() ([]apple.Device, error) { return nil, errors.New("offline") }
	pool.refresh(deviceAccount(a), failed)
	if got := pool.snapshot(a); got.Error == "" || got.Updated == "" || len(got.Devices) != 1 || got.Syncing {
		t.Fatal(got)
	}
	a.IssuerID = "other"
	if got := pool.snapshot(a); got.Updated != "" {
		t.Fatal("shared across teams")
	}
	pool.refresh(deviceAccount(a), failed)
	if got := pool.snapshot(a); got.Updated != "" || len(got.Devices) != 0 {
		t.Fatal(got)
	}
}
