package handler

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"otapp/internal/config"
	"otapp/internal/db"
)

func (s *Server) syncActiveGlobalCertToConfig(cp *db.CertProfile) error {
	if cp == nil || cp.Scope != "global" {
		return nil
	}
	s.cfg.Update(func(c *config.Config) {
		c.Apple.KeyID = cp.KeyID
		c.Apple.IssuerID = cp.IssuerID
		c.Apple.P8Path = cp.P8Path
		c.Apple.P12Path = cp.P12Path
		c.Apple.P12Password = cp.P12Password
		c.Apple.ProfileName = cp.ProfileName
		c.Apple.BundleIDPattern = cp.BundleIDPattern
		c.Apple.BundleIDResourceID = cp.BundleIDResourceID
		c.Apple.CertID = cp.CertID
		c.Apple.StaticMobileProvision = cp.StaticMobileprovision
	})
	if err := s.cfg.SaveToStore(s.store); err != nil {
		return err
	}
	s.signer.ResetAppleCache()
	return nil
}

func saveCertProfileFiles(r *http.Request, cp *db.CertProfile, certDir string) error {
	saveFile := func(field, filename string) (string, bool, error) {
		f, _, ferr := r.FormFile(field)
		if ferr != nil {
			if errors.Is(ferr, http.ErrMissingFile) {
				return "", false, nil
			}
			return "", false, ferr
		}
		defer f.Close()
		data, rerr := readBounded(f, 10<<20)
		if rerr != nil || len(data) == 0 {
			return "", false, errors.New("证书文件为空或读取失败")
		}
		if err := os.MkdirAll(certDir, 0o755); err != nil {
			return "", false, err
		}
		dst := filepath.Join(certDir, filename)
		if err := os.WriteFile(dst, data, 0o600); err != nil {
			return "", false, err
		}
		return dst, true, nil
	}

	if dst, ok, err := saveFile("p8", "asc_authkey.p8"); err != nil {
		return fmt.Errorf("保存 .p8 失败: %w", err)
	} else if ok {
		cp.P8Path = dst
	}
	if dst, ok, err := saveFile("p12", "adhoc_cert.p12"); err != nil {
		return fmt.Errorf("保存 .p12 失败: %w", err)
	} else if ok {
		cp.P12Path = dst
	}
	if dst, ok, err := saveFile("mobileprovision", "static.mobileprovision"); err != nil {
		return fmt.Errorf("保存 .mobileprovision 失败: %w", err)
	} else if ok {
		cp.StaticMobileprovision = dst
	}
	return nil
}

func (s *Server) handleAdminListCertProfiles(w http.ResponseWriter, r *http.Request) {
	scope := strings.TrimSpace(r.URL.Query().Get("scope"))
	if scope == "" {
		scope = "global"
	}
	list, err := s.store.ListCertProfiles(scope)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if scope == "global" && len(list) == 0 {
		snap := s.cfg.Snapshot()
		if snap.Apple.P12Path != "" || snap.Apple.KeyID != "" || snap.Apple.P8Path != "" || snap.Apple.StaticMobileProvision != "" {
			seed := &db.CertProfile{
				Name:                  "默认全局证书",
				Scope:                 "global",
				KeyID:                 snap.Apple.KeyID,
				IssuerID:              snap.Apple.IssuerID,
				P8Path:                snap.Apple.P8Path,
				P12Path:               snap.Apple.P12Path,
				P12Password:           snap.Apple.P12Password,
				ProfileName:           snap.Apple.ProfileName,
				BundleIDPattern:       snap.Apple.BundleIDPattern,
				BundleIDResourceID:    snap.Apple.BundleIDResourceID,
				CertID:                snap.Apple.CertID,
				StaticMobileprovision: snap.Apple.StaticMobileProvision,
				IsActive:              true,
			}
			if err := s.store.CreateCertProfile(seed); err == nil {
				list, _ = s.store.ListCertProfiles("global")
			}
		}
	}
	if list == nil {
		list = []db.CertProfile{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"certs": list})
}

func (s *Server) handleAdminCreateCertProfile(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(nil, r.Body, 32<<20)
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		writeJSONError(w, http.StatusBadRequest, "解析证书表单失败: "+err.Error())
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		writeJSONError(w, http.StatusBadRequest, "证书版本名称不能为空")
		return
	}
	scope := strings.TrimSpace(r.FormValue("scope"))
	if scope == "" {
		scope = "global"
	}

	cp := &db.CertProfile{
		Name:                  name,
		Scope:                 scope,
		KeyID:                 strings.TrimSpace(r.FormValue("key_id")),
		IssuerID:              strings.TrimSpace(r.FormValue("issuer_id")),
		P8Path:                strings.TrimSpace(r.FormValue("p8_path")),
		P12Path:               strings.TrimSpace(r.FormValue("p12_path")),
		P12Password:           r.FormValue("p12_password"),
		ProfileName:           strings.TrimSpace(r.FormValue("profile_name")),
		BundleIDPattern:       strings.TrimSpace(r.FormValue("bundle_id_pattern")),
		BundleIDResourceID:    strings.TrimSpace(r.FormValue("bundle_id_resource_id")),
		CertID:                strings.TrimSpace(r.FormValue("cert_id")),
		StaticMobileprovision: strings.TrimSpace(r.FormValue("static_mobileprovision")),
	}

	if err := s.store.CreateCertProfile(cp); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "创建证书版本失败: "+err.Error())
		return
	}

	certDir := s.cfg.GlobalCertVersionDir(cp.ID)
	if scope != "global" {
		certDir = filepath.Join(s.cfg.AppDefaultCertsDir(scope), fmt.Sprintf("v%d", cp.ID))
	}
	if err := saveCertProfileFiles(r, cp, certDir); err != nil {
		_ = os.RemoveAll(certDir)
		_ = s.store.DeleteCertProfile(cp.ID)
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	_ = s.store.UpdateCertProfile(cp, cp.P12Password != "", false)

	wantActive := r.FormValue("activate") == "1" || r.FormValue("activate") == "true"
	if !wantActive && scope == "global" {
		if existing, err := s.store.ListCertProfiles("global"); err == nil && len(existing) == 1 {
			wantActive = true
		}
	}
	if wantActive {
		if activated, err := s.store.ActivateCertProfile(cp.ID); err == nil {
			cp = activated
			_ = s.syncActiveGlobalCertToConfig(cp)
		}
	}

	saved, err := s.store.GetCertProfile(cp.ID)
	if err != nil {
		saved = cp
	}
	writeJSON(w, http.StatusCreated, map[string]any{"cert": saved})
}

func (s *Server) handleAdminUpdateCertProfile(w http.ResponseWriter, r *http.Request) {
	certID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("certId")), 10, 64)
	if err != nil || certID <= 0 {
		writeJSONError(w, http.StatusBadRequest, "无效的证书 ID")
		return
	}
	cp, err := s.store.GetCertProfile(certID)
	if errors.Is(err, db.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "证书版本不存在")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	r.Body = http.MaxBytesReader(nil, r.Body, 32<<20)
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		writeJSONError(w, http.StatusBadRequest, "解析表单失败: "+err.Error())
		return
	}

	if v := strings.TrimSpace(r.FormValue("name")); v != "" {
		cp.Name = v
	}
	if r.Form.Has("key_id") {
		cp.KeyID = strings.TrimSpace(r.FormValue("key_id"))
	}
	if r.Form.Has("issuer_id") {
		cp.IssuerID = strings.TrimSpace(r.FormValue("issuer_id"))
	}
	if r.Form.Has("profile_name") {
		cp.ProfileName = strings.TrimSpace(r.FormValue("profile_name"))
	}
	if r.Form.Has("bundle_id_pattern") {
		cp.BundleIDPattern = strings.TrimSpace(r.FormValue("bundle_id_pattern"))
	}
	if r.Form.Has("bundle_id_resource_id") {
		cp.BundleIDResourceID = strings.TrimSpace(r.FormValue("bundle_id_resource_id"))
	}
	if r.Form.Has("cert_id") {
		cp.CertID = strings.TrimSpace(r.FormValue("cert_id"))
	}
	if r.Form.Has("static_mobileprovision") {
		cp.StaticMobileprovision = strings.TrimSpace(r.FormValue("static_mobileprovision"))
	}

	certDir := s.cfg.GlobalCertVersionDir(cp.ID)
	if cp.Scope != "global" {
		certDir = filepath.Join(s.cfg.AppDefaultCertsDir(cp.Scope), fmt.Sprintf("v%d", cp.ID))
	}
	if err := saveCertProfileFiles(r, cp, certDir); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	pass := r.FormValue("p12_password")
	updatePass := pass != ""
	if updatePass {
		cp.P12Password = pass
	}
	clearPass := r.FormValue("clear_p12_password") == "1"

	if err := s.store.UpdateCertProfile(cp, updatePass, clearPass); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "更新证书版本失败: "+err.Error())
		return
	}

	updated, _ := s.store.GetCertProfile(cp.ID)
	if updated != nil && updated.IsActive && updated.Scope == "global" {
		_ = s.syncActiveGlobalCertToConfig(updated)
	}
	writeJSON(w, http.StatusOK, map[string]any{"cert": updated})
}

func (s *Server) handleAdminActivateCertProfile(w http.ResponseWriter, r *http.Request) {
	certID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("certId")), 10, 64)
	if err != nil || certID <= 0 {
		writeJSONError(w, http.StatusBadRequest, "无效的证书 ID")
		return
	}
	cp, err := s.store.ActivateCertProfile(certID)
	if errors.Is(err, db.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "证书版本不存在")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if cp.Scope == "global" {
		if err := s.syncActiveGlobalCertToConfig(cp); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "同步全局证书配置失败: "+err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"cert":     cp,
		"settings": snapshotToSettingsDTO(s.cfg.Snapshot()),
	})
}

func (s *Server) handleAdminDeleteCertProfile(w http.ResponseWriter, r *http.Request) {
	certID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("certId")), 10, 64)
	if err != nil || certID <= 0 {
		writeJSONError(w, http.StatusBadRequest, "无效的证书 ID")
		return
	}
	cp, err := s.store.GetCertProfile(certID)
	if errors.Is(err, db.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "证书版本不存在")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if cp.IsActive {
		writeJSONError(w, http.StatusBadRequest, "无法删除当前正在使用的证书版本，请先切换其他证书版本")
		return
	}
	if err := s.store.DeleteCertProfile(certID); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if cp.Scope == "global" {
		_ = os.RemoveAll(s.cfg.GlobalCertVersionDir(certID))
	} else {
		_ = os.RemoveAll(filepath.Join(s.cfg.AppDefaultCertsDir(cp.Scope), fmt.Sprintf("v%d", certID)))
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": "deleted"})
}
