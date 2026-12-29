package handler

import (
	"net/http"
	"sync"
	"time"
)

type timings struct {
	Count   uint64 `json:"count"`
	TotalUS int64  `json:"total_us"`
	MaxUS   int64  `json:"max_us"`
}

type requestStats struct {
	mu     sync.Mutex
	routes map[string]timings
}

func (s *requestStats) record(pattern string, d time.Duration) {
	if pattern == "" {
		pattern = "unmatched"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.routes == nil {
		s.routes = make(map[string]timings)
	}
	t := s.routes[pattern]
	t.Count++
	t.TotalUS += d.Microseconds()
	t.MaxUS = max(t.MaxUS, d.Microseconds())
	s.routes[pattern] = t
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	routes := map[string]timings{}
	s.stats.mu.Lock()
	for k, v := range s.stats.routes {
		routes[k] = v
	}
	s.stats.mu.Unlock()
	var disk any
	if n, err := freeSpace(s.cfg.Snapshot().Paths.DataDir); err == nil {
		disk = n
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"routes":               routes,
		"disk_available_bytes": disk,
		"database":             s.store.Stats(),
		"signing":              s.signer.Stats(),
		"uploading":            len(s.uploads),
	})
}
