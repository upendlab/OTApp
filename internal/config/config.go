package config

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

// SettingsStore abstracts SQLite persistence for app settings.
type SettingsStore interface {
	GetAllSettings() (map[string]string, error)
	SetSettings(kv map[string]string) error
	InitializeAdmin(username, passwordHash string) (bool, error)
}

var ErrAdminAlreadyConfigured = errors.New("管理员账号已设置")
var ErrInvalidAdminCredentials = errors.New("管理员凭据无效")

// Config holds bootstrap paths/listen address plus thread-safe runtime settings stored in SQLite.
type Config struct {
	mu           sync.RWMutex
	Server       ServerConfig
	Paths        PathsConfig
	Apple        AppleConfig
	Mobileconfig MobileconfigConfig
	Cleanup      CleanupConfig
}

type ServerConfig struct {
	Listen            string
	Domain            string
	TLSCert           string
	TLSKey            string
	AdminUsername     string
	AdminPassword     string
	AdminPasswordHash string
	SessionSecret     string
}

type PathsConfig struct {
	DataDir string
	Zsign   string
}

type AppleConfig struct {
	KeyID                 string
	IssuerID              string
	P8Path                string
	P12Path               string
	P12Password           string
	ProfileName           string
	BundleIDPattern       string
	BundleIDResourceID    string
	CertID                string
	StaticMobileProvision string
	MaxDevices            int
}

type MobileconfigConfig struct {
	SignCert     string
	SignKey      string
	SignChain    string
	Organization string
}

type CleanupConfig struct {
	SignedCacheDays int
}

// Snapshot is an immutable point-in-time copy of runtime configuration.
type Snapshot struct {
	Server       ServerConfig
	Paths        PathsConfig
	Apple        AppleConfig
	Mobileconfig MobileconfigConfig
	Cleanup      CleanupConfig
}

// New initializes default configuration, applies optional environment overrides, and prepares data directories.
func New(dataDir string) (*Config, error) {
	cfg := &Config{
		Server: ServerConfig{Listen: ":8188"},
		Paths: PathsConfig{
			DataDir: "./data",
			Zsign:   "./zsign",
		},
		Apple: AppleConfig{
			ProfileName: "OTApp_Wildcard_AdHoc",
			MaxDevices:  100,
		},
		Mobileconfig: MobileconfigConfig{
			Organization: "App Distribution",
		},
		Cleanup: CleanupConfig{
			SignedCacheDays: 7,
		},
	}

	applyEnvOverrides(cfg)
	if strings.TrimSpace(dataDir) != "" {
		cfg.Paths.DataDir = strings.TrimSpace(dataDir)
	}
	normalize(cfg)

	if err := ensureDirectories(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// EnsureDirs creates all runtime data subdirectories if missing.
func (c *Config) EnsureDirs() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	normalize(c)
	return ensureDirectories(c)
}

func applyEnvOverrides(cfg *Config) {
	setIfEnv(&cfg.Server.Listen, "OTA_LISTEN")
	setIfEnv(&cfg.Server.Domain, "OTA_DOMAIN")
	setIfEnv(&cfg.Server.AdminUsername, "OTA_ADMIN_USERNAME")
	setIfEnv(&cfg.Server.AdminPassword, "OTA_ADMIN_PASSWORD")
	setIfEnv(&cfg.Server.SessionSecret, "OTA_SESSION_SECRET")
	setIfEnv(&cfg.Server.TLSCert, "OTA_TLS_CERT")
	setIfEnv(&cfg.Server.TLSKey, "OTA_TLS_KEY")

	setIfEnv(&cfg.Paths.DataDir, "OTA_DATA_DIR")
	setIfEnv(&cfg.Paths.Zsign, "OTA_ZSIGN_PATH")

	setIfEnv(&cfg.Apple.KeyID, "APPLE_KEY_ID")
	setIfEnv(&cfg.Apple.IssuerID, "APPLE_ISSUER_ID")
	setIfEnv(&cfg.Apple.P8Path, "APPLE_P8_PATH")
	setIfEnv(&cfg.Apple.P12Path, "APPLE_P12_PATH")
	setIfEnv(&cfg.Apple.P12Password, "APPLE_P12_PASSWORD")
	setIfEnv(&cfg.Apple.ProfileName, "APPLE_PROFILE_NAME")
	setIfEnv(&cfg.Apple.BundleIDPattern, "APPLE_BUNDLE_ID")
	setIfEnv(&cfg.Apple.StaticMobileProvision, "APPLE_MOBILEPROVISION")
}

func setIfEnv(dst *string, key string) {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		*dst = v
	}
}

func normalize(cfg *Config) {
	if cfg.Server.Listen == "" {
		cfg.Server.Listen = ":8188"
	}
	cfg.Server.AdminUsername = strings.TrimSpace(cfg.Server.AdminUsername)
	cfg.Server.Domain = NormalizeDomain(cfg.Server.Domain)
	if cfg.Paths.DataDir == "" {
		cfg.Paths.DataDir = "./data"
	}
	if cfg.Paths.Zsign == "" {
		cfg.Paths.Zsign = "./zsign"
	}
	if cfg.Apple.ProfileName == "" {
		cfg.Apple.ProfileName = "OTApp_Wildcard_AdHoc"
	}
	if cfg.Apple.MaxDevices <= 0 {
		cfg.Apple.MaxDevices = 100
	}
	if cfg.Cleanup.SignedCacheDays <= 0 {
		cfg.Cleanup.SignedCacheDays = 7
	}
	if cfg.Mobileconfig.Organization == "" {
		cfg.Mobileconfig.Organization = "App Distribution"
	}
}

// NormalizeDomain trims whitespace and trailing slashes, prepending https:// when scheme is omitted.
func NormalizeDomain(domain string) string {
	domain = strings.TrimRight(strings.TrimSpace(domain), "/")
	if domain != "" && !strings.HasPrefix(domain, "http://") && !strings.HasPrefix(domain, "https://") {
		domain = "https://" + domain
	}
	return domain
}

func ensureDirectories(cfg *Config) error {
	dirs := []string{
		cfg.Paths.DataDir,
		filepath.Join(cfg.Paths.DataDir, "backups"),
		filepath.Join(cfg.Paths.DataDir, "certs"),
		filepath.Join(cfg.Paths.DataDir, "certs", "global"),
		filepath.Join(cfg.Paths.DataDir, "icons"),
		filepath.Join(cfg.Paths.DataDir, "raw_ipa"),
		filepath.Join(cfg.Paths.DataDir, "raw_apk"),
		filepath.Join(cfg.Paths.DataDir, "raw_windows"),
		filepath.Join(cfg.Paths.DataDir, "signed_ipa"),
		filepath.Join(cfg.Paths.DataDir, "profiles"),
		filepath.Join(cfg.Paths.DataDir, "profiles", "global"),
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return fmt.Errorf("create dir %s: %w", d, err)
		}
	}
	return nil
}

// Snapshot returns a thread-safe value copy of the current config.
func (c *Config) Snapshot() Snapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return Snapshot{
		Server:       c.Server,
		Paths:        c.Paths,
		Apple:        c.Apple,
		Mobileconfig: c.Mobileconfig,
		Cleanup:      c.Cleanup,
	}
}

// Update mutates configuration safely under write lock and normalizes derived values.
func (c *Config) Update(fn func(cfg *Config)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fn(c)
	normalize(c)
}

// SyncWithStore initializes SQLite settings on first run or loads existing SQLite settings into memory.
func (c *Config) SyncWithStore(store SettingsStore) error {
	kv, err := store.GetAllSettings()
	if err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if kv["initialized"] != "1" {
		if c.Server.SessionSecret == "" {
			c.Server.SessionSecret = randomHex(32)
		}
		if c.Server.AdminUsername != "" || c.Server.AdminPassword != "" {
			if err := validateNewAdminCredentials(c.Server.AdminUsername, c.Server.AdminPassword); err != nil {
				return fmt.Errorf("初始化管理员: %w", err)
			}
			hash, err := HashPassword(c.Server.AdminPassword)
			if err != nil {
				return err
			}
			c.Server.AdminPasswordHash = hash
			c.Server.AdminPassword = ""
		}
		normalize(c)
		seed := c.toSettingsMapLocked()
		seed["initialized"] = "1"
		seed["admin_setup_version"] = "1"
		if err := store.SetSettings(seed); err != nil {
			return err
		}
		return nil
	}

	c.applySettingsMapLocked(kv)
	updated := make(map[string]string)
	if kv["admin_setup_version"] != "1" {
		// Retire the factory credentials and revoke sessions issued while they were active.
		if c.Server.AdminUsername == "liyaqi" && c.Server.checkPassword("123456") {
			c.Server.AdminUsername = ""
			c.Server.AdminPasswordHash = ""
			c.Server.AdminPassword = ""
			c.Server.SessionSecret = ""
			updated["admin_username"] = ""
			updated["admin_password_hash"] = ""
		}
		updated["admin_setup_version"] = "1"
	}
	if c.Server.SessionSecret == "" {
		c.Server.SessionSecret = randomHex(32)
		updated["session_secret"] = c.Server.SessionSecret
	}
	if len(updated) > 0 {
		if err := store.SetSettings(updated); err != nil {
			return err
		}
	}
	normalize(c)
	return nil
}

// SaveToStore persists current mutable runtime settings to SQLite.
func (c *Config) SaveToStore(store SettingsStore) error {
	c.mu.RLock()
	m := c.toSettingsMapLocked()
	c.mu.RUnlock()
	m["initialized"] = "1"
	return store.SetSettings(m)
}

func (c *Config) toSettingsMapLocked() map[string]string {
	return map[string]string{
		"listen":                       c.Server.Listen,
		"domain":                       c.Server.Domain,
		"tls_cert":                     c.Server.TLSCert,
		"tls_key":                      c.Server.TLSKey,
		"zsign_path":                   c.Paths.Zsign,
		"admin_username":               c.Server.AdminUsername,
		"admin_password_hash":          c.Server.AdminPasswordHash,
		"session_secret":               c.Server.SessionSecret,
		"apple_key_id":                 c.Apple.KeyID,
		"apple_issuer_id":              c.Apple.IssuerID,
		"apple_p8_path":                c.Apple.P8Path,
		"apple_p12_path":               c.Apple.P12Path,
		"apple_p12_password":           c.Apple.P12Password,
		"apple_profile_name":           c.Apple.ProfileName,
		"apple_bundle_id_pattern":      c.Apple.BundleIDPattern,
		"apple_bundle_id_resource_id":  c.Apple.BundleIDResourceID,
		"apple_cert_id":                c.Apple.CertID,
		"apple_static_mobileprovision": c.Apple.StaticMobileProvision,
		"apple_max_devices":            strconv.Itoa(c.Apple.MaxDevices),
		"mobileconfig_organization":    c.Mobileconfig.Organization,
		"mobileconfig_sign_cert":       c.Mobileconfig.SignCert,
		"mobileconfig_sign_key":        c.Mobileconfig.SignKey,
		"mobileconfig_sign_chain":      c.Mobileconfig.SignChain,
		"cleanup_signed_cache_days":    strconv.Itoa(c.Cleanup.SignedCacheDays),
	}
}

func (c *Config) applySettingsMapLocked(kv map[string]string) {
	if v, ok := kv["listen"]; ok && v != "" {
		c.Server.Listen = v
	}
	if v, ok := kv["domain"]; ok {
		c.Server.Domain = v
	}
	if v, ok := kv["tls_cert"]; ok {
		c.Server.TLSCert = v
	}
	if v, ok := kv["tls_key"]; ok {
		c.Server.TLSKey = v
	}
	if v, ok := kv["zsign_path"]; ok && v != "" {
		c.Paths.Zsign = v
	}
	c.Server.AdminUsername = kv["admin_username"]
	c.Server.AdminPasswordHash = kv["admin_password_hash"]
	c.Server.AdminPassword = ""
	if v, ok := kv["session_secret"]; ok && v != "" {
		c.Server.SessionSecret = v
	}
	if v, ok := kv["apple_key_id"]; ok {
		c.Apple.KeyID = v
	}
	if v, ok := kv["apple_issuer_id"]; ok {
		c.Apple.IssuerID = v
	}
	if v, ok := kv["apple_p8_path"]; ok {
		c.Apple.P8Path = v
	}
	if v, ok := kv["apple_p12_path"]; ok {
		c.Apple.P12Path = v
	}
	if v, ok := kv["apple_p12_password"]; ok {
		c.Apple.P12Password = v
	}
	if v, ok := kv["apple_profile_name"]; ok {
		c.Apple.ProfileName = v
	}
	if v, ok := kv["apple_bundle_id_pattern"]; ok {
		c.Apple.BundleIDPattern = v
	}
	if v, ok := kv["apple_bundle_id_resource_id"]; ok {
		c.Apple.BundleIDResourceID = v
	}
	if v, ok := kv["apple_cert_id"]; ok {
		c.Apple.CertID = v
	}
	if v, ok := kv["apple_static_mobileprovision"]; ok {
		c.Apple.StaticMobileProvision = v
	}
	if v, ok := kv["apple_max_devices"]; ok && v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.Apple.MaxDevices = n
		}
	}
	if v, ok := kv["mobileconfig_organization"]; ok {
		c.Mobileconfig.Organization = v
	}
	if v, ok := kv["mobileconfig_sign_cert"]; ok {
		c.Mobileconfig.SignCert = v
	}
	if v, ok := kv["mobileconfig_sign_key"]; ok {
		c.Mobileconfig.SignKey = v
	}
	if v, ok := kv["mobileconfig_sign_chain"]; ok {
		c.Mobileconfig.SignChain = v
	}
	if v, ok := kv["cleanup_signed_cache_days"]; ok && v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.Cleanup.SignedCacheDays = n
		}
	}
}

func (c *Config) HasAdminCredentials() bool {
	return c.Snapshot().Server.hasAdminCredentials()
}

func (s ServerConfig) hasAdminCredentials() bool {
	return s.AdminUsername != "" && (s.AdminPasswordHash != "" || s.AdminPassword != "")
}

func validateNewAdminCredentials(username, password string) error {
	if username == "" || utf8.RuneCountInString(username) > 64 {
		return fmt.Errorf("%w：账号需为 1 至 64 个字符", ErrInvalidAdminCredentials)
	}
	if strings.TrimSpace(password) == "" || utf8.RuneCountInString(password) < 8 || len(password) > 1024 {
		return fmt.Errorf("%w：密码至少需 8 个字符且不超过 1024 字节", ErrInvalidAdminCredentials)
	}
	return nil
}

// InitializeAdmin persists the new account before enabling authentication.
func (c *Config) InitializeAdmin(store SettingsStore, username, password string) error {
	username = strings.TrimSpace(username)
	if err := validateNewAdminCredentials(username, password); err != nil {
		return err
	}
	hash, err := HashPassword(password)
	if err != nil {
		return fmt.Errorf("生成密码哈希失败: %w", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.Server.hasAdminCredentials() {
		return ErrAdminAlreadyConfigured
	}
	created, err := store.InitializeAdmin(username, hash)
	if err != nil {
		return fmt.Errorf("保存管理员账号失败: %w", err)
	}
	if !created {
		kv, err := store.GetAllSettings()
		if err != nil {
			return err
		}
		c.Server.AdminUsername = kv["admin_username"]
		c.Server.AdminPasswordHash = kv["admin_password_hash"]
		c.Server.AdminPassword = ""
		return ErrAdminAlreadyConfigured
	}
	c.Server.AdminUsername = username
	c.Server.AdminPasswordHash = hash
	c.Server.AdminPassword = ""
	return nil
}

// CheckAdminCredentials verifies both username and password.
func (c *Config) CheckAdminCredentials(username, plain string) bool {
	s := c.Snapshot().Server
	if !s.hasAdminCredentials() || subtle.ConstantTimeCompare([]byte(strings.TrimSpace(username)), []byte(s.AdminUsername)) != 1 {
		return false
	}
	return s.checkPassword(plain)
}

func (s ServerConfig) checkPassword(plain string) bool {
	if s.AdminPasswordHash != "" {
		return VerifyPassword(s.AdminPasswordHash, plain)
	}
	if s.AdminPassword != "" {
		return subtle.ConstantTimeCompare([]byte(plain), []byte(s.AdminPassword)) == 1
	}
	return false
}

// SessionSecret returns the active HMAC key, generating an ephemeral one if uninitialized.
func (c *Config) SessionSecret() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.Server.SessionSecret == "" {
		c.Server.SessionSecret = randomHex(32)
	}
	return c.Server.SessionSecret
}

func randomHex(nBytes int) string {
	buf := make([]byte, nBytes)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

// HashPassword produces a salted SHA-256 password hash string ("saltHex:digestHex").
func HashPassword(plain string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	sum := sha256.Sum256(append(salt, []byte(plain)...))
	return hex.EncodeToString(salt) + ":" + hex.EncodeToString(sum[:]), nil
}

// VerifyPassword checks a plaintext password against a "saltHex:digestHex" hash.
func VerifyPassword(stored, plain string) bool {
	saltHex, sumHex, ok := strings.Cut(stored, ":")
	if !ok {
		return false
	}
	salt, err := hex.DecodeString(saltHex)
	if err != nil {
		return false
	}
	expected, err := hex.DecodeString(sumHex)
	if err != nil {
		return false
	}
	actual := sha256.Sum256(append(salt, []byte(plain)...))
	return subtle.ConstantTimeCompare(actual[:], expected) == 1
}

func (c *Config) DBPath() string {
	return filepath.Join(c.Snapshot().Paths.DataDir, "dist.db")
}

func (c *Config) BackupsDir() string {
	return filepath.Join(c.Snapshot().Paths.DataDir, "backups")
}

func (c *Config) CertsDir() string {
	return filepath.Join(c.Snapshot().Paths.DataDir, "certs", "global")
}

func (c *Config) GlobalCertVersionDir(certID int64) string {
	return filepath.Join(c.Snapshot().Paths.DataDir, "certs", "global", fmt.Sprintf("v%d", certID))
}

func (c *Config) AppCertsDir(appID string) string {
	return filepath.Join(c.Snapshot().Paths.DataDir, "certs", appID)
}

func (c *Config) AppDefaultCertsDir(appID string) string {
	return filepath.Join(c.Snapshot().Paths.DataDir, "certs", appID, "app")
}

func (c *Config) ReleaseCertsDir(appID string, releaseID int64) string {
	return filepath.Join(c.Snapshot().Paths.DataDir, "certs", appID, fmt.Sprintf("%d", releaseID))
}

func (c *Config) IconsDir() string {
	return filepath.Join(c.Snapshot().Paths.DataDir, "icons")
}

func (c *Config) AppIconsDir(appID string) string {
	return filepath.Join(c.Snapshot().Paths.DataDir, "icons", appID)
}

func (c *Config) ReleaseIconsDir(appID string, releaseID int64) string {
	return filepath.Join(c.Snapshot().Paths.DataDir, "icons", appID, fmt.Sprintf("%d", releaseID))
}

func (c *Config) RawIPADir() string {
	return filepath.Join(c.Snapshot().Paths.DataDir, "raw_ipa")
}

func (c *Config) AppRawIPADir(appID string) string {
	return filepath.Join(c.Snapshot().Paths.DataDir, "raw_ipa", appID)
}

func (c *Config) ReleaseRawIPADir(appID string, releaseID int64) string {
	return filepath.Join(c.Snapshot().Paths.DataDir, "raw_ipa", appID, fmt.Sprintf("%d", releaseID))
}

func (c *Config) RawAPKDir() string {
	return filepath.Join(c.Snapshot().Paths.DataDir, "raw_apk")
}

func (c *Config) AppRawAPKDir(appID string) string {
	return filepath.Join(c.Snapshot().Paths.DataDir, "raw_apk", appID)
}

func (c *Config) ReleaseRawAPKDir(appID string, releaseID int64) string {
	return filepath.Join(c.Snapshot().Paths.DataDir, "raw_apk", appID, fmt.Sprintf("%d", releaseID))
}

func (c *Config) AppRawWindowsDir(appID string) string {
	return filepath.Join(c.Snapshot().Paths.DataDir, "raw_windows", appID)
}

func (c *Config) ReleaseRawWindowsDir(appID string, releaseID int64) string {
	return filepath.Join(c.AppRawWindowsDir(appID), fmt.Sprintf("%d", releaseID))
}

func (c *Config) SignedIPADir() string {
	return filepath.Join(c.Snapshot().Paths.DataDir, "signed_ipa")
}

func (c *Config) AppSignedIPADir(appID string) string {
	return filepath.Join(c.Snapshot().Paths.DataDir, "signed_ipa", appID)
}

func (c *Config) ReleaseSignedIPADir(appID string, releaseID int64) string {
	return filepath.Join(c.Snapshot().Paths.DataDir, "signed_ipa", appID, fmt.Sprintf("%d", releaseID))
}

func (c *Config) ProfilesDir() string {
	return filepath.Join(c.Snapshot().Paths.DataDir, "profiles", "global")
}

func (c *Config) AppProfilesDir(appID string) string {
	return filepath.Join(c.Snapshot().Paths.DataDir, "profiles", appID)
}

func (c *Config) ReleaseProfilesDir(appID string, releaseID int64) string {
	return filepath.Join(c.Snapshot().Paths.DataDir, "profiles", appID, fmt.Sprintf("%d", releaseID))
}

// BaseURL returns the configured HTTPS domain or falls back to request host.
func (c *Config) BaseURL(reqScheme, reqHost string) string {
	domain := c.Snapshot().Server.Domain
	if domain != "" {
		return domain
	}
	scheme := reqScheme
	if scheme == "" {
		scheme = "https"
	}
	return scheme + "://" + reqHost
}
