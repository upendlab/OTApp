package handler

import (
	"fmt"
	"net/http"
	"strings"
)

func (s *Server) handleAdminListBackups(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"backups": s.store.ListBackups(s.cfg.BackupsDir()),
	})
}

func (s *Server) handleAdminCreateBackup(w http.ResponseWriter, r *http.Request) {
	if err := s.store.RotateBackup(s.cfg.BackupsDir()); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "备份失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"backups": s.store.ListBackups(s.cfg.BackupsDir()),
	})
}

func (s *Server) handleAdminDownloadBackup(w http.ResponseWriter, r *http.Request) {
	slot := strings.TrimSpace(r.PathValue("slot"))
	if slot == "current" {
		if err := s.store.RotateBackup(s.cfg.BackupsDir()); err != nil {
			http.Error(w, "snapshot failed: "+err.Error(), http.StatusInternalServerError)
			return
		}
		baks := s.store.ListBackups(s.cfg.BackupsDir())
		if len(baks) > 1 && baks[1].Exists {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", `attachment; filename="dist.db"`)
			http.ServeFile(w, r, baks[1].Path)
			return
		}
	}
	for _, b := range s.store.ListBackups(s.cfg.BackupsDir()) {
		if b.Slot == slot && b.Exists {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, b.FileName))
			http.ServeFile(w, r, b.Path)
			return
		}
	}
	http.NotFound(w, r)
}
