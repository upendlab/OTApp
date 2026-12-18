package apple

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"howett.net/plist"
	"otapp/internal/config"
)

const ascBaseURL = "https://api.appstoreconnect.apple.com/v1"

var (
	ErrDeviceLimitReached = errors.New("当前测试名额已满（已达苹果开发者账号 100 台设备上限），请联系管理员")
	ErrNotConfigured      = errors.New("未配置苹果开发者 API 凭证（key_id / issuer_id / p8_path）")
)

type Client struct {
	cfg        *config.Config
	httpClient *http.Client

	mu        sync.Mutex
	cachedKey *ecdsa.PrivateKey
	token     string
	tokenExp  time.Time
}

func NewClient(cfg *config.Config) *Client {
	return &Client{
		cfg: cfg,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

func (c *Client) IsConfigured() bool {
	apple := c.cfg.Snapshot().Apple
	return apple.KeyID != "" && apple.IssuerID != "" && apple.P8Path != ""
}

// ResetAuthCache clears cached ECDSA key and JWT token after credentials are updated.
func (c *Client) ResetAuthCache() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cachedKey = nil
	c.token = ""
	c.tokenExp = time.Time{}
}

type apiErrorResponse struct {
	Errors []struct {
		Status string `json:"status"`
		Code   string `json:"code"`
		Title  string `json:"title"`
		Detail string `json:"detail"`
	} `json:"errors"`
}

func (e *apiErrorResponse) Summary() string {
	if len(e.Errors) == 0 {
		return ""
	}
	parts := make([]string, 0, len(e.Errors))
	for _, item := range e.Errors {
		parts = append(parts, fmt.Sprintf("[%s] %s: %s", item.Code, item.Title, item.Detail))
	}
	return strings.Join(parts, "; ")
}

func (e *apiErrorResponse) IsDeviceLimit() bool {
	for _, item := range e.Errors {
		combined := strings.ToLower(item.Code + " " + item.Title + " " + item.Detail)
		if strings.Contains(combined, "limit") ||
			strings.Contains(combined, "maximum") ||
			strings.Contains(combined, "100") ||
			strings.Contains(combined, "exceeded") {
			return true
		}
	}
	return false
}

func (e *apiErrorResponse) IsDuplicateDevice() bool {
	for _, item := range e.Errors {
		combined := strings.ToLower(item.Code + " " + item.Title + " " + item.Detail)
		if strings.Contains(combined, "already exists") ||
			strings.Contains(combined, "duplicate") ||
			strings.Contains(combined, "already registered") {
			return true
		}
	}
	return false
}

func (c *Client) loadPrivateKey(p8Path string) (*ecdsa.PrivateKey, error) {
	if c.cachedKey != nil {
		return c.cachedKey, nil
	}
	pemBytes, err := os.ReadFile(p8Path)
	if err != nil {
		return nil, fmt.Errorf("read p8 key %s: %w", p8Path, err)
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("invalid PEM in .p8 file")
	}
	keyAny, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse PKCS8 private key: %w", err)
	}
	ecKey, ok := keyAny.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New(".p8 key is not an ECDSA key")
	}
	c.cachedKey = ecKey
	return ecKey, nil
}

func (c *Client) getToken() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	apple := c.cfg.Snapshot().Apple
	if apple.KeyID == "" || apple.IssuerID == "" || apple.P8Path == "" {
		return "", ErrNotConfigured
	}
	if c.token != "" && time.Now().Add(2*time.Minute).Before(c.tokenExp) {
		return c.token, nil
	}

	key, err := c.loadPrivateKey(apple.P8Path)
	if err != nil {
		return "", err
	}

	now := time.Now().UTC()
	exp := now.Add(18 * time.Minute)

	headerJSON, _ := json.Marshal(map[string]any{
		"alg": "ES256",
		"kid": apple.KeyID,
		"typ": "JWT",
	})
	claimsJSON, _ := json.Marshal(map[string]any{
		"iss": apple.IssuerID,
		"iat": now.Unix(),
		"exp": exp.Unix(),
		"aud": "appstoreconnect-v1",
	})

	enc := base64.RawURLEncoding
	signingInput := enc.EncodeToString(headerJSON) + "." + enc.EncodeToString(claimsJSON)
	digest := sha256.Sum256([]byte(signingInput))

	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return "", fmt.Errorf("sign JWT: %w", err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])

	c.token = signingInput + "." + enc.EncodeToString(sig)
	c.tokenExp = exp
	return c.token, nil
}

func (c *Client) doRequest(method, fullURL string, reqBody any, respOut any) (int, []byte, error) {
	token, err := c.getToken()
	if err != nil {
		return 0, nil, err
	}

	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return 0, nil, err
		}
		bodyReader = bytes.NewReader(b)
	}

	req, err := http.NewRequest(method, fullURL, bodyReader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("apple api %s %s: %w", method, fullURL, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if respOut != nil && len(raw) > 0 {
			if err := json.Unmarshal(raw, respOut); err != nil {
				return resp.StatusCode, raw, fmt.Errorf("decode apple response: %w", err)
			}
		}
		return resp.StatusCode, raw, nil
	}

	var apiErr apiErrorResponse
	_ = json.Unmarshal(raw, &apiErr)
	if apiErr.IsDeviceLimit() {
		return resp.StatusCode, raw, ErrDeviceLimitReached
	}
	summary := apiErr.Summary()
	if summary == "" {
		summary = strings.TrimSpace(string(raw))
	}
	return resp.StatusCode, raw, &APIError{
		StatusCode: resp.StatusCode,
		Parsed:     &apiErr,
		Message:    summary,
	}
}

type APIError struct {
	StatusCode int
	Parsed     *apiErrorResponse
	Message    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("Apple API HTTP %d: %s", e.StatusCode, e.Message)
}

// RegisterDevice registers an iOS device UDID with App Store Connect.
// If it already exists on the Apple account, it fetches and returns the existing device ID.
func (c *Client) RegisterDevice(udid, deviceName string) (string, error) {
	if deviceName == "" {
		deviceName = "iOS-" + udid
		if len(deviceName) > 50 {
			deviceName = deviceName[:50]
		}
	}

	payload := map[string]any{
		"data": map[string]any{
			"type": "devices",
			"attributes": map[string]any{
				"name":     deviceName,
				"platform": "IOS",
				"udid":     udid,
			},
		},
	}

	var out struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_, _, err := c.doRequest(http.MethodPost, ascBaseURL+"/devices", payload, &out)
	if err == nil {
		return out.Data.ID, nil
	}

	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Parsed != nil && apiErr.Parsed.IsDuplicateDevice() {
		id, findErr := c.findDeviceByUDID(udid)
		if findErr == nil && id != "" {
			return id, nil
		}
	}
	return "", err
}

func (c *Client) findDeviceByUDID(udid string) (string, error) {
	u := ascBaseURL + "/devices?filter[udid]=" + url.QueryEscape(udid)
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_, _, err := c.doRequest(http.MethodGet, u, nil, &out)
	if err != nil {
		return "", err
	}
	if len(out.Data) == 0 {
		return "", fmt.Errorf("device %s not found on Apple account", udid)
	}
	return out.Data[0].ID, nil
}

type Device struct {
	ID         string `json:"id"`
	Attributes struct {
		UDID   string `json:"udid"`
		Name   string `json:"name"`
		Model  string `json:"model"`
		Class  string `json:"deviceClass"`
		Status string `json:"status"`
		Added  string `json:"addedDate"`
	} `json:"attributes"`
}

func (c *Client) ListIOSDevices(enabledOnly bool) ([]Device, error) {
	nextURL := ascBaseURL + "/devices?filter[platform]=IOS&limit=200"
	if enabledOnly {
		nextURL += "&filter[status]=ENABLED"
	}
	var devices []Device
	seen := map[string]bool{}
	for nextURL != "" {
		if seen[nextURL] || !strings.HasPrefix(nextURL, ascBaseURL+"/devices?") {
			return nil, errors.New("invalid Apple device pagination")
		}
		seen[nextURL] = true
		var out struct {
			Data  []Device `json:"data"`
			Links struct {
				Next string `json:"next"`
			} `json:"links"`
		}
		_, _, err := c.doRequest(http.MethodGet, nextURL, nil, &out)
		if err != nil {
			return nil, err
		}
		if out.Data == nil {
			return nil, errors.New("missing Apple device list")
		}
		devices = append(devices, out.Data...)
		nextURL = out.Links.Next
	}
	return devices, nil
}

func (c *Client) ListEnabledIOSDevices() (deviceIDs []string, udids []string, err error) {
	devices, err := c.ListIOSDevices(true)
	if err != nil {
		return nil, nil, err
	}
	for _, d := range devices {
		deviceIDs = append(deviceIDs, d.ID)
		udids = append(udids, d.Attributes.UDID)
	}
	return deviceIDs, udids, nil
}

// RefreshAdHocProfile regenerates the Ad-Hoc .mobileprovision including all enabled iOS devices
// and saves it to destPath. Supports wildcard Bundle IDs (e.g. "com.company.*").
func (c *Client) RefreshAdHocProfile(targetAppBundleID, destPath string) error {
	bundleResID, err := c.resolveBundleIDResource(targetAppBundleID)
	if err != nil {
		return err
	}

	certID, err := c.resolveCertResource()
	if err != nil {
		return err
	}

	deviceIDs, _, err := c.ListEnabledIOSDevices()
	if err != nil {
		return err
	}
	if len(deviceIDs) == 0 {
		return errors.New("no enabled iOS devices found on Apple account")
	}

	profileName := c.cfg.Snapshot().Apple.ProfileName
	if profileName == "" {
		profileName = "OTApp_Wildcard_AdHoc"
	}

	// Delete existing profile with the same name so Apple creates a fresh one with all devices
	if err := c.deleteProfilesByName(profileName); err != nil {
		return fmt.Errorf("cleanup old profile %s: %w", profileName, err)
	}

	devRefs := make([]map[string]string, 0, len(deviceIDs))
	for _, id := range deviceIDs {
		devRefs = append(devRefs, map[string]string{"type": "devices", "id": id})
	}

	reqPayload := map[string]any{
		"data": map[string]any{
			"type": "profiles",
			"attributes": map[string]any{
				"name":        profileName,
				"profileType": "IOS_APP_ADHOC",
			},
			"relationships": map[string]any{
				"bundleId": map[string]any{
					"data": map[string]string{"type": "bundleIds", "id": bundleResID},
				},
				"certificates": map[string]any{
					"data": []map[string]string{{"type": "certificates", "id": certID}},
				},
				"devices": map[string]any{
					"data": devRefs,
				},
			},
		},
	}

	var out struct {
		Data struct {
			ID         string `json:"id"`
			Attributes struct {
				ProfileContent string `json:"profileContent"`
			} `json:"attributes"`
		} `json:"data"`
	}
	_, _, err = c.doRequest(http.MethodPost, ascBaseURL+"/profiles", reqPayload, &out)
	if err != nil {
		return fmt.Errorf("create adhoc profile: %w", err)
	}

	rawProfile, err := base64.StdEncoding.DecodeString(out.Data.Attributes.ProfileContent)
	if err != nil {
		return fmt.Errorf("decode profileContent base64: %w", err)
	}

	tmpPath := destPath + ".tmp"
	if err := os.WriteFile(tmpPath, rawProfile, 0o644); err != nil {
		return err
	}
	return os.Rename(tmpPath, destPath)
}

func (c *Client) resolveBundleIDResource(targetAppBundleID string) (string, error) {
	apple := c.cfg.Snapshot().Apple
	if apple.BundleIDResourceID != "" {
		return apple.BundleIDResourceID, nil
	}

	var out struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				Identifier string `json:"identifier"`
				Platform   string `json:"platform"`
			} `json:"attributes"`
		} `json:"data"`
	}
	_, _, err := c.doRequest(http.MethodGet, ascBaseURL+"/bundleIds?filter[platform]=IOS&limit=200", nil, &out)
	if err != nil {
		return "", fmt.Errorf("list bundleIds: %w", err)
	}

	pattern := strings.TrimSpace(apple.BundleIDPattern)

	// 1. Exact match with configured pattern
	if pattern != "" {
		for _, b := range out.Data {
			if b.Attributes.Identifier == pattern {
				return b.ID, nil
			}
		}
	}
	// 2. Exact match with app's bundle ID
	if targetAppBundleID != "" {
		for _, b := range out.Data {
			if b.Attributes.Identifier == targetAppBundleID {
				return b.ID, nil
			}
		}
	}
	// 3. Wildcard match (e.g., com.company.* or *)
	for _, b := range out.Data {
		if matchWildcardBundleID(b.Attributes.Identifier, targetAppBundleID) {
			return b.ID, nil
		}
	}

	// 4. Auto-create bundle ID if configured pattern is provided
	toCreate := pattern
	if toCreate == "" {
		toCreate = targetAppBundleID
	}
	if toCreate == "" {
		return "", errors.New("no matching Bundle ID found in Apple Developer account; configure apple.bundle_id_pattern")
	}

	createBody := map[string]any{
		"data": map[string]any{
			"type": "bundleIds",
			"attributes": map[string]any{
				"identifier": toCreate,
				"name":       "OTApp " + strings.ReplaceAll(toCreate, "*", "Wildcard"),
				"platform":   "IOS",
			},
		},
	}
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_, _, err = c.doRequest(http.MethodPost, ascBaseURL+"/bundleIds", createBody, &created)
	if err != nil {
		return "", fmt.Errorf("create bundleId %s: %w", toCreate, err)
	}
	return created.Data.ID, nil
}

func matchWildcardBundleID(pattern, bundleID string) bool {
	if !strings.Contains(pattern, "*") {
		return pattern == bundleID
	}
	if pattern == "*" {
		return true
	}
	if strings.HasSuffix(pattern, ".*") {
		prefix := strings.TrimSuffix(pattern, "*")
		return strings.HasPrefix(bundleID, prefix)
	}
	prefix := strings.TrimSuffix(pattern, "*")
	return strings.HasPrefix(bundleID, prefix)
}

func (c *Client) resolveCertResource() (string, error) {
	if certID := c.cfg.Snapshot().Apple.CertID; certID != "" {
		return certID, nil
	}

	var out struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				CertificateType string `json:"certificateType"`
				ExpirationDate  string `json:"expirationDate"`
			} `json:"attributes"`
		} `json:"data"`
	}
	_, _, err := c.doRequest(http.MethodGet, ascBaseURL+"/certificates?limit=100", nil, &out)
	if err != nil {
		return "", fmt.Errorf("list certificates: %w", err)
	}

	now := time.Now().UTC()
	var fallbackID string
	for _, cert := range out.Data {
		exp, _ := time.Parse(time.RFC3339, cert.Attributes.ExpirationDate)
		if !exp.IsZero() && exp.Before(now) {
			continue
		}
		switch cert.Attributes.CertificateType {
		case "IOS_DISTRIBUTION", "DISTRIBUTION":
			return cert.ID, nil
		case "IOS_DEVELOPMENT", "DEVELOPMENT":
			if fallbackID == "" {
				fallbackID = cert.ID
			}
		}
	}
	if fallbackID != "" {
		return fallbackID, nil
	}
	return "", errors.New("no valid iOS Distribution/Ad-Hoc certificate found in Apple Developer account")
}

func (c *Client) deleteProfilesByName(name string) error {
	u := ascBaseURL + "/profiles?filter[name]=" + url.QueryEscape(name)
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_, _, err := c.doRequest(http.MethodGet, u, nil, &out)
	if err != nil {
		return err
	}
	for _, p := range out.Data {
		_, _, delErr := c.doRequest(http.MethodDelete, ascBaseURL+"/profiles/"+p.ID, nil, nil)
		if delErr != nil {
			return delErr
		}
	}
	return nil
}

// ProfileContainsUDID checks whether an existing .mobileprovision file already includes udid.
func ProfileContainsUDID(profilePath, udid string) bool {
	raw, err := os.ReadFile(profilePath)
	if err != nil {
		return false
	}
	start := bytes.Index(raw, []byte("<?xml"))
	if start < 0 {
		start = bytes.Index(raw, []byte("<plist"))
	}
	endTag := []byte("</plist>")
	end := bytes.Index(raw, endTag)
	if start < 0 || end < start {
		return false
	}
	plistBytes := raw[start : end+len(endTag)]

	var parsed struct {
		ProvisionedDevices   []string `plist:"ProvisionedDevices"`
		ProvisionsAllDevices bool     `plist:"ProvisionsAllDevices"`
	}
	if _, err := plist.Unmarshal(plistBytes, &parsed); err != nil {
		return false
	}
	if parsed.ProvisionsAllDevices {
		return true
	}
	for _, d := range parsed.ProvisionedDevices {
		if strings.EqualFold(strings.TrimSpace(d), strings.TrimSpace(udid)) {
			return true
		}
	}
	return false
}
