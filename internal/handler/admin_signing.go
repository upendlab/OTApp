package handler

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"otapp/internal/db"
	"otapp/internal/signer"
)

type parsedSigningMultipart struct {
	certProfileID int64
	p12Path       string
	p12Pass       string
	updatePass    bool
	clearPass     bool
	provPath      string
	bundlePattern string
}

func parseSigningMultipart(r *http.Request, certDir string, curCertProfileID int64, curP12Path, curProvPath, curBundlePattern string) (*parsedSigningMultipart, int, string) {
	r.Body = http.MaxBytesReader(nil, r.Body, 32<<20)
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		return nil, http.StatusBadRequest, "解析表单失败: " + err.Error()
	}

	res := &parsedSigningMultipart{
		certProfileID: curCertProfileID,
		p12Path:       curP12Path,
		provPath:      curProvPath,
		bundlePattern: curBundlePattern,
	}

	if r.Form.Has("cert_profile_id") {
		rawID := strings.TrimSpace(r.FormValue("cert_profile_id"))
		if rawID == "" || rawID == "0" {
			res.certProfileID = 0
		} else if parsedID, err := strconv.ParseInt(rawID, 10, 64); err == nil && parsedID > 0 {
			res.certProfileID = parsedID
		} else {
			return nil, http.StatusBadRequest, "无效的证书版本 ID"
		}
	}

	if r.Form.Has("custom_bundle_id_pattern") {
		res.bundlePattern = strings.TrimSpace(r.FormValue("custom_bundle_id_pattern"))
	}
	if r.FormValue("clear_p12") == "1" {
		if res.p12Path != "" {
			_ = os.Remove(res.p12Path)
		}
		res.p12Path = ""
	}
	if r.FormValue("clear_mobileprovision") == "1" {
		if res.provPath != "" {
			_ = os.Remove(res.provPath)
		}
		res.provPath = ""
	}

	saveUploadedCert := func(formField, filename string) (string, bool, error) {
		f, _, ferr := r.FormFile(formField)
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

	if dst, ok, err := saveUploadedCert("p12", "adhoc_cert.p12"); err != nil {
		return nil, http.StatusBadRequest, "保存 .p12 失败: " + err.Error()
	} else if ok {
		res.p12Path = dst
	}

	if dst, ok, err := saveUploadedCert("mobileprovision", "adhoc.mobileprovision"); err != nil {
		return nil, http.StatusBadRequest, "保存 .mobileprovision 失败: " + err.Error()
	} else if ok {
		res.provPath = dst
	}

	res.p12Pass = r.FormValue("custom_p12_password")
	res.updatePass = res.p12Pass != ""
	res.clearPass = r.FormValue("clear_p12_password") == "1" || r.FormValue("clear_p12") == "1"
	return res, 0, ""
}

func (s *Server) handleAdminUpdateAppSigning(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if signer.SanitizeUDID(id) == "" {
		writeJSONError(w, http.StatusBadRequest, "无效的应用 ID")
		return
	}
	app, err := s.store.GetApp(id)
	if errors.Is(err, db.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "应用不存在")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	parsed, status, msg := parseSigningMultipart(
		r,
		s.cfg.AppDefaultCertsDir(app.ID),
		app.CertProfileID,
		app.CustomP12Path,
		app.CustomMobileprovision,
		app.CustomBundleIDPattern,
	)
	if status != 0 {
		writeJSONError(w, status, msg)
		return
	}

	if err := s.store.UpdateAppSigning(app.ID, parsed.certProfileID, parsed.p12Path, parsed.p12Pass, parsed.provPath, parsed.bundlePattern, parsed.updatePass, parsed.clearPass); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "更新应用签名配置失败: "+err.Error())
		return
	}

	if app.Platform == db.PlatformIOS {
		s.signer.DeleteAppSignedCache(app.ID)
	}

	updated, err := s.store.GetApp(app.ID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"app": updated})
}

func (s *Server) handleAdminUpdateReleaseSigning(w http.ResponseWriter, r *http.Request) {
	appID := strings.TrimSpace(r.PathValue("id"))
	if signer.SanitizeUDID(appID) == "" {
		writeJSONError(w, http.StatusBadRequest, "无效的应用 ID")
		return
	}
	relID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("releaseId")), 10, 64)
	if err != nil || relID <= 0 {
		writeJSONError(w, http.StatusBadRequest, "无效的版本 ID")
		return
	}
	app, err := s.store.GetApp(appID)
	if errors.Is(err, db.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "应用不存在")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	rel, err := s.store.GetRelease(appID, relID)
	if errors.Is(err, db.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "版本记录不存在")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	parsed, status, msg := parseSigningMultipart(
		r,
		s.cfg.ReleaseCertsDir(appID, relID),
		rel.CertProfileID,
		rel.CustomP12Path,
		rel.CustomMobileprovision,
		rel.CustomBundleIDPattern,
	)
	if status != 0 {
		writeJSONError(w, status, msg)
		return
	}

	if err := s.store.UpdateReleaseSigning(appID, relID, parsed.certProfileID, parsed.p12Path, parsed.p12Pass, parsed.provPath, parsed.bundlePattern, parsed.updatePass, parsed.clearPass); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "更新版本签名配置失败: "+err.Error())
		return
	}

	if app.Platform == db.PlatformIOS {
		s.signer.DeleteReleaseSignedCache(appID, relID)
	}

	updatedRel, err := s.store.GetRelease(appID, relID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"release": updatedRel})
}
