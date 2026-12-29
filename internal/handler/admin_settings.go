package handler

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"otapp/internal/config"
)

type settingsDTO struct {
	Domain                string `json:"domain"`
	AdminUsername         string `json:"admin_username"`
	AppleKeyID            string `json:"apple_key_id"`
	AppleIssuerID         string `json:"apple_issuer_id"`
	AppleP8Path           string `json:"apple_p8_path"`
	AppleP12Path          string `json:"apple_p12_path"`
	HasP12Password        bool   `json:"has_p12_password"`
	AppleProfileName      string `json:"apple_profile_name"`
	AppleBundleIDPattern  string `json:"apple_bundle_id_pattern"`
	AppleBundleIDResID    string `json:"apple_bundle_id_resource_id"`
	AppleCertID           string `json:"apple_cert_id"`
	AppleStaticProvision  string `json:"apple_static_mobileprovision"`
	AppleMaxDevices       int    `json:"apple_max_devices"`
	MobileconfigOrg       string `json:"mobileconfig_organization"`
	MobileconfigSignCert  string `json:"mobileconfig_sign_cert"`
	MobileconfigSignKey   string `json:"mobileconfig_sign_key"`
	MobileconfigSignChain string `json:"mobileconfig_sign_chain"`
	SignedCacheDays       int    `json:"signed_cache_days"`
}

func snapshotToSettingsDTO(snap config.Snapshot) settingsDTO {
	return settingsDTO{
		Domain:                snap.Server.Domain,
		AdminUsername:         snap.Server.AdminUsername,
		AppleKeyID:            snap.Apple.KeyID,
		AppleIssuerID:         snap.Apple.IssuerID,
		AppleP8Path:           snap.Apple.P8Path,
		AppleP12Path:          snap.Apple.P12Path,
		HasP12Password:        snap.Apple.P12Password != "",
		AppleProfileName:      snap.Apple.ProfileName,
		AppleBundleIDPattern:  snap.Apple.BundleIDPattern,
		AppleBundleIDResID:    snap.Apple.BundleIDResourceID,
		AppleCertID:           snap.Apple.CertID,
		AppleStaticProvision:  snap.Apple.StaticMobileProvision,
		AppleMaxDevices:       snap.Apple.MaxDevices,
		MobileconfigOrg:       snap.Mobileconfig.Organization,
		MobileconfigSignCert:  snap.Mobileconfig.SignCert,
		MobileconfigSignKey:   snap.Mobileconfig.SignKey,
		MobileconfigSignChain: snap.Mobileconfig.SignChain,
		SignedCacheDays:       snap.Cleanup.SignedCacheDays,
	}
}

func (s *Server) handleAdminGetSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"settings": snapshotToSettingsDTO(s.cfg.Snapshot()),
	})
}

func (s *Server) handleAdminUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Domain                *string `json:"domain"`
		AdminUsername         *string `json:"admin_username"`
		NewPassword           *string `json:"new_password"`
		AppleKeyID            *string `json:"apple_key_id"`
		AppleIssuerID         *string `json:"apple_issuer_id"`
		AppleP8Path           *string `json:"apple_p8_path"`
		AppleP12Path          *string `json:"apple_p12_path"`
		AppleP12Password      *string `json:"apple_p12_password"`
		ClearP12Password      bool    `json:"clear_p12_password"`
		AppleProfileName      *string `json:"apple_profile_name"`
		AppleBundleIDPattern  *string `json:"apple_bundle_id_pattern"`
		AppleBundleIDResID    *string `json:"apple_bundle_id_resource_id"`
		AppleCertID           *string `json:"apple_cert_id"`
		AppleStaticProvision  *string `json:"apple_static_mobileprovision"`
		AppleMaxDevices       *int    `json:"apple_max_devices"`
		MobileconfigOrg       *string `json:"mobileconfig_organization"`
		MobileconfigSignCert  *string `json:"mobileconfig_sign_cert"`
		MobileconfigSignKey   *string `json:"mobileconfig_sign_key"`
		MobileconfigSignChain *string `json:"mobileconfig_sign_chain"`
		SignedCacheDays       *int    `json:"signed_cache_days"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求格式错误")
		return
	}

	var newUsername string
	if req.AdminUsername != nil {
		u := strings.TrimSpace(*req.AdminUsername)
		if u == "" {
			writeJSONError(w, http.StatusBadRequest, "管理员账号不能为空")
			return
		}
		newUsername = u
	}

	var newHash string
	if req.NewPassword != nil && strings.TrimSpace(*req.NewPassword) != "" {
		pw := strings.TrimSpace(*req.NewPassword)
		if len(pw) < 4 {
			writeJSONError(w, http.StatusBadRequest, "新管理员密码至少需要 4 位字符")
			return
		}
		h, err := config.HashPassword(pw)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "生成密码哈希失败")
			return
		}
		newHash = h
	}

	s.cfg.Update(func(c *config.Config) {
		if req.Domain != nil {
			c.Server.Domain = *req.Domain
		}
		if newUsername != "" {
			c.Server.AdminUsername = newUsername
		}
		if newHash != "" {
			c.Server.AdminPasswordHash = newHash
			c.Server.AdminPassword = ""
		}
		if req.AppleKeyID != nil {
			c.Apple.KeyID = strings.TrimSpace(*req.AppleKeyID)
		}
		if req.AppleIssuerID != nil {
			c.Apple.IssuerID = strings.TrimSpace(*req.AppleIssuerID)
		}
		if req.AppleP8Path != nil {
			c.Apple.P8Path = strings.TrimSpace(*req.AppleP8Path)
		}
		if req.AppleP12Path != nil {
			c.Apple.P12Path = strings.TrimSpace(*req.AppleP12Path)
		}
		if req.ClearP12Password {
			c.Apple.P12Password = ""
		} else if req.AppleP12Password != nil && *req.AppleP12Password != "" {
			c.Apple.P12Password = *req.AppleP12Password
		}
		if req.AppleProfileName != nil {
			c.Apple.ProfileName = strings.TrimSpace(*req.AppleProfileName)
		}
		if req.AppleBundleIDPattern != nil {
			c.Apple.BundleIDPattern = strings.TrimSpace(*req.AppleBundleIDPattern)
		}
		if req.AppleBundleIDResID != nil {
			c.Apple.BundleIDResourceID = strings.TrimSpace(*req.AppleBundleIDResID)
		}
		if req.AppleCertID != nil {
			c.Apple.CertID = strings.TrimSpace(*req.AppleCertID)
		}
		if req.AppleStaticProvision != nil {
			c.Apple.StaticMobileProvision = strings.TrimSpace(*req.AppleStaticProvision)
		}
		if req.AppleMaxDevices != nil && *req.AppleMaxDevices > 0 {
			c.Apple.MaxDevices = *req.AppleMaxDevices
		}
		if req.MobileconfigOrg != nil {
			c.Mobileconfig.Organization = strings.TrimSpace(*req.MobileconfigOrg)
		}
		if req.MobileconfigSignCert != nil {
			c.Mobileconfig.SignCert = strings.TrimSpace(*req.MobileconfigSignCert)
		}
		if req.MobileconfigSignKey != nil {
			c.Mobileconfig.SignKey = strings.TrimSpace(*req.MobileconfigSignKey)
		}
		if req.MobileconfigSignChain != nil {
			c.Mobileconfig.SignChain = strings.TrimSpace(*req.MobileconfigSignChain)
		}
		if req.SignedCacheDays != nil && *req.SignedCacheDays > 0 {
			c.Cleanup.SignedCacheDays = *req.SignedCacheDays
		}
	})

	if err := s.cfg.SaveToStore(s.store); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "保存配置到 SQLite 失败: "+err.Error())
		return
	}
	s.signer.ResetAppleCache()

	writeJSON(w, http.StatusOK, map[string]any{
		"settings": snapshotToSettingsDTO(s.cfg.Snapshot()),
	})
}

func (s *Server) handleAdminUploadCert(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(nil, r.Body, 32<<20)
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		writeJSONError(w, http.StatusBadRequest, "解析证书表单失败: "+err.Error())
		return
	}

	kind := strings.TrimSpace(r.FormValue("kind"))
	var targetFilename string
	switch kind {
	case "p8":
		targetFilename = "asc_authkey.p8"
	case "p12":
		targetFilename = "adhoc_cert.p12"
	case "mobileprovision":
		targetFilename = "static.mobileprovision"
	case "sign_cert":
		targetFilename = "mc_sign.crt"
	case "sign_key":
		targetFilename = "mc_sign.key"
	case "sign_chain":
		targetFilename = "mc_chain.crt"
	default:
		writeJSONError(w, http.StatusBadRequest, "不支持的证书类型")
		return
	}

	file, _, err := r.FormFile("file")
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "请选择要上传的证书或密钥文件")
		return
	}
	defer file.Close()

	data, err := readBounded(file, 10<<20)
	if err != nil || len(data) == 0 {
		writeJSONError(w, http.StatusBadRequest, "读取文件失败或文件为空")
		return
	}

	certsDir := s.cfg.CertsDir()
	if err := os.MkdirAll(certsDir, 0o755); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "创建证书目录失败: "+err.Error())
		return
	}
	destPath := filepath.Join(certsDir, targetFilename)
	if err := os.WriteFile(destPath, data, 0o600); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "写入证书文件失败: "+err.Error())
		return
	}

	s.cfg.Update(func(c *config.Config) {
		switch kind {
		case "p8":
			c.Apple.P8Path = destPath
		case "p12":
			c.Apple.P12Path = destPath
		case "mobileprovision":
			c.Apple.StaticMobileProvision = destPath
		case "sign_cert":
			c.Mobileconfig.SignCert = destPath
		case "sign_key":
			c.Mobileconfig.SignKey = destPath
		case "sign_chain":
			c.Mobileconfig.SignChain = destPath
		}
	})

	if err := s.cfg.SaveToStore(s.store); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "保存路径到 SQLite 失败: "+err.Error())
		return
	}
	s.signer.ResetAppleCache()

	writeJSON(w, http.StatusOK, map[string]any{
		"path":     destPath,
		"settings": snapshotToSettingsDTO(s.cfg.Snapshot()),
	})
}
