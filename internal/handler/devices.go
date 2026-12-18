package handler

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"otapp/internal/apple"
	"otapp/internal/config"
)

type deviceSnapshot struct {
	Devices []apple.Device `json:"devices"`
	Updated string         `json:"updated"`
	Error   string         `json:"error"`
	Syncing bool           `json:"syncing"`
}

type devicePool struct {
	mu      sync.Mutex
	account [3]string
	state   deviceSnapshot
}

func deviceAccount(a config.AppleConfig) [3]string {
	return [3]string{a.IssuerID, a.KeyID, a.P8Path}
}

func (p *devicePool) snapshot(a config.AppleConfig) deviceSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	if a.IssuerID == "" || a.KeyID == "" || a.P8Path == "" {
		return deviceSnapshot{Error: "未配置 Apple API，请在系统设置中填写 Key ID、Issuer ID 并上传 .p8 密钥"}
	}
	if p.account != deviceAccount(a) {
		return deviceSnapshot{}
	}
	return p.state
}

func (s *Server) SyncDevices(stop <-chan struct{}) {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		s.refreshDevices()
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
	}
}

func (s *Server) refreshDevices() {
	a := s.cfg.Snapshot().Apple
	// Pin credentials across pages, including when an administrator rotates keys.
	client := apple.NewClient(&config.Config{Apple: a})
	if !client.IsConfigured() {
		return
	}
	s.pool.refresh(deviceAccount(a), func() ([]apple.Device, error) { return client.ListIOSDevices(false) })
}

func (p *devicePool) refresh(account [3]string, fetch func() ([]apple.Device, error)) {
	p.mu.Lock()
	if p.state.Syncing {
		p.mu.Unlock()
		return
	}
	if p.account != account {
		p.account = account
		p.state = deviceSnapshot{}
	}
	p.state.Syncing = true
	p.mu.Unlock()

	devices, err := fetch()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state.Syncing = false
	if err != nil {
		p.state.Error = "Apple 同步失败，请检查网络和 API 密钥"
		var apiErr *apple.APIError
		if errors.As(err, &apiErr) {
			p.state.Error = fmt.Sprintf("Apple 同步失败（HTTP %d），请检查凭据和设备访问权限", apiErr.StatusCode)
		}
		return
	}
	p.state = deviceSnapshot{Devices: devices, Updated: time.Now().UTC().Format(time.RFC3339)}
}
