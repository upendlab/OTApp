package handler

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const downloadLinkTTL = 30 * time.Minute

func (s *Server) signedDownloadURL(path, release string, now time.Time) string {
	expires := strconv.FormatInt(now.Add(downloadLinkTTL).Unix(), 10)
	mac := hmac.New(sha256.New, []byte(s.cfg.SessionSecret()))
	fmt.Fprintf(mac, "otapp-download-v1\n%s\n%s\n%s", path, release, expires)
	query := url.Values{"expires": {expires}, "signature": {hex.EncodeToString(mac.Sum(nil))}}
	if release != "" {
		query.Set("release", release)
	}
	return path + "?" + query.Encode()
}

func (s *Server) validDownloadSignature(r *http.Request, now time.Time) bool {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return false
	}
	if len(q["expires"]) != 1 || len(q["signature"]) != 1 || len(q["release"]) > 1 {
		return false
	}
	for k := range q {
		if k != "expires" && k != "signature" && k != "release" {
			return false
		}
	}
	expires, err := strconv.ParseInt(q.Get("expires"), 10, 64)
	if err != nil || expires <= now.Unix() || expires > now.Add(downloadLinkTTL).Unix() {
		return false
	}
	provided, err := hex.DecodeString(q.Get("signature"))
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(s.cfg.SessionSecret()))
	fmt.Fprintf(mac, "otapp-download-v1\n%s\n%s\n%s", r.URL.EscapedPath(), q.Get("release"), q.Get("expires"))
	return hmac.Equal(provided, mac.Sum(nil))
}

const esaAPKVerificationPrefix = "/internal/esa/verify-apk"

func (s *Server) handleESAVerifyAPK(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	// Keep the original escaped download path and raw query for HMAC verification.
	download := r.Clone(r.Context())
	download.URL.Path = strings.TrimPrefix(r.URL.Path, esaAPKVerificationPrefix)
	if r.URL.RawPath != "" {
		download.URL.RawPath = strings.TrimPrefix(r.URL.RawPath, esaAPKVerificationPrefix)
	}
	if !s.validDownloadSignature(download, time.Now()) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if _, _, err := s.resolveDownloadAPK(r.PathValue("file"), download.URL.Query().Get("release")); err != nil {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleAdminReleaseDownload(w http.ResponseWriter, r *http.Request) {
	id, release := r.PathValue("id"), r.PathValue("releaseId")
	app, err := s.store.GetApp(id)
	if err != nil || app.Platform != "android" || app.Status != 1 {
		http.NotFound(w, r)
		return
	}
	relID, err := strconv.ParseInt(release, 10, 64)
	if err != nil || relID <= 0 {
		http.NotFound(w, r)
		return
	}
	if _, err = s.store.GetRelease(id, relID); err != nil {
		http.NotFound(w, r)
		return
	}
	path := "/download/" + url.PathEscape(id) + ".apk"
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, s.signedDownloadURL(path, release, time.Now()), http.StatusFound)
}
