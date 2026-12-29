package signer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"otapp/internal/apple"
	"otapp/internal/config"
	"otapp/internal/db"
)

const failureLifetime = 15 * time.Minute

type StatusState string

const (
	StatePending StatusState = "pending"
	StateReady   StatusState = "ready"
	StateFailed  StatusState = "failed"
)

type TaskStatus struct {
	State    StatusState `json:"status"`
	finished time.Time
	Message  string `json:"message"`
}

type Manager struct {
	cfg   *config.Config
	store *db.Store
	asc   *apple.Client

	taskMu sync.Mutex
	tasks  map[string]*TaskStatus

	locks     keyedLocks
	deviceMu  sync.Mutex
	jobs      sync.WaitGroup
	closed    bool
	ctx       context.Context
	cancel    context.CancelFunc
	slots     chan struct{}
	admitted  chan struct{}
	completed atomic.Uint64
	failures  atomic.Uint64
	elapsedMS atomic.Uint64
}

func NewManager(cfg *config.Config, store *db.Store, asc *apple.Client) *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{
		ctx:      ctx,
		cancel:   cancel,
		slots:    make(chan struct{}, 2),
		admitted: make(chan struct{}, 10),
		cfg:      cfg,
		store:    store,
		asc:      asc,
		tasks:    make(map[string]*TaskStatus),
	}
}

var safeIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func SanitizeUDID(udid string) string {
	udid = strings.TrimSpace(udid)
	if safeIDRe.MatchString(udid) {
		return udid
	}
	return ""
}

func taskKey(appID string, releaseID int64, udid string) string {
	return fmt.Sprintf("%s:%d:%s", appID, releaseID, udid)
}

func (m *Manager) SignedIPAPath(appID string, releaseID int64, udid string) string {
	return filepath.Join(m.cfg.ReleaseSignedIPADir(appID, releaseID), udid+".ipa")
}

// ResetAppleCache clears cached Apple API credentials when settings change.
func (m *Manager) ResetAppleCache() {
	if m.asc != nil {
		m.asc.ResetAuthCache()
	}
}

type resolvedSigning struct {
	p12Path               string
	p12Password           string
	staticMobileprovision string
	bundleIDPattern       string
	profileName           string
	maxDevices            int
}

func (m *Manager) resolveSigning(app *db.App) resolvedSigning {
	snap := m.cfg.Snapshot().Apple
	res := resolvedSigning{
		p12Path:               snap.P12Path,
		p12Password:           snap.P12Password,
		staticMobileprovision: snap.StaticMobileProvision,
		bundleIDPattern:       snap.BundleIDPattern,
		profileName:           snap.ProfileName,
		maxDevices:            snap.MaxDevices,
	}

	var cpID int64
	if app.CertProfileID > 0 {
		cpID = app.CertProfileID
	}

	var rel *db.AppRelease
	if app.ActiveReleaseID > 0 && m.store != nil {
		if r, err := m.store.GetRelease(app.ID, app.ActiveReleaseID); err == nil {
			rel = r
			if rel.CertProfileID > 0 {
				cpID = rel.CertProfileID
			}
		}
	}

	if cpID > 0 && m.store != nil {
		if cp, err := m.store.GetCertProfile(cpID); err == nil {
			if cp.P12Path != "" {
				res.p12Path = cp.P12Path
				res.p12Password = cp.P12Password
			}
			if cp.StaticMobileprovision != "" {
				res.staticMobileprovision = cp.StaticMobileprovision
			}
			if cp.BundleIDPattern != "" {
				res.bundleIDPattern = cp.BundleIDPattern
			}
			if cp.ProfileName != "" {
				res.profileName = cp.ProfileName
			}
		}
	}

	// App-level overrides
	if strings.TrimSpace(app.CustomBundleIDPattern) != "" {
		res.bundleIDPattern = strings.TrimSpace(app.CustomBundleIDPattern)
	}
	if strings.TrimSpace(app.CustomMobileprovision) != "" {
		res.staticMobileprovision = strings.TrimSpace(app.CustomMobileprovision)
	}
	if strings.TrimSpace(app.CustomP12Path) != "" {
		res.p12Path = strings.TrimSpace(app.CustomP12Path)
		if app.HasCustomP12Password || app.CustomP12Password != "" {
			res.p12Password = app.CustomP12Password
		}
	}

	// Release-level overrides (highest priority)
	if rel != nil {
		if strings.TrimSpace(rel.CustomBundleIDPattern) != "" {
			res.bundleIDPattern = strings.TrimSpace(rel.CustomBundleIDPattern)
		}
		if strings.TrimSpace(rel.CustomMobileprovision) != "" {
			res.staticMobileprovision = strings.TrimSpace(rel.CustomMobileprovision)
		}
		if strings.TrimSpace(rel.CustomP12Path) != "" {
			res.p12Path = strings.TrimSpace(rel.CustomP12Path)
			if rel.HasCustomP12Password || rel.CustomP12Password != "" {
				res.p12Password = rel.CustomP12Password
			}
		}
	}

	return res
}

// EffectiveBundleID returns the Bundle ID used inside the signed IPA and manifest.plist.
// If a wildcard pattern like "com.example.*" is configured and the app's original Bundle ID
// doesn't match it, we map it to "com.example.<appID>" so zsign & iOS accept it.
func (m *Manager) EffectiveBundleID(app *db.App) string {
	pattern := strings.TrimSpace(m.resolveSigning(app).bundleIDPattern)
	if pattern == "" || pattern == "*" {
		return app.BundleID
	}
	if strings.Contains(pattern, "*") {
		prefix := strings.TrimSuffix(pattern, "*")
		if strings.HasPrefix(app.BundleID, prefix) {
			return app.BundleID
		}
		return prefix + app.ID
	}
	return pattern
}

func (m *Manager) setStatus(key string, state StatusState, msg string) {
	m.taskMu.Lock()
	defer m.taskMu.Unlock()
	// A ready result exists only while its file exists.
	if state == StateReady {
		delete(m.tasks, key)
		return
	}
	st := &TaskStatus{State: state, Message: msg}
	if state == StateFailed {
		st.finished = time.Now()
	}
	m.tasks[key] = st
}

func (m *Manager) getTaskStatus(key string) (TaskStatus, bool) {
	m.taskMu.Lock()
	defer m.taskMu.Unlock()
	st, ok := m.tasks[key]
	if !ok || (st.State == StateFailed && time.Since(st.finished) > failureLifetime) {
		delete(m.tasks, key)
		return TaskStatus{}, false
	}
	return *st, true
}

// EnsureAsync kicks off background signing for (app, activeRelease, udid) if not already ready or in progress.
func (m *Manager) EnsureAsync(app *db.App, udid, product, osVersion string) {
	key := taskKey(app.ID, app.ActiveReleaseID, udid)
	signedPath := m.SignedIPAPath(app.ID, app.ActiveReleaseID, udid)
	if st, err := os.Stat(signedPath); err == nil && st.Size() > 0 {
		now := time.Now()
		_ = os.Chtimes(signedPath, now, now)
		m.setStatus(key, StateReady, "签名就绪，可以安装")
		return
	}

	m.taskMu.Lock()
	cur, exists := m.tasks[key]
	if exists && cur.State == StatePending {
		m.taskMu.Unlock()
		return
	}
	if m.closed {
		m.taskMu.Unlock()
		return
	}
	select {
	case m.admitted <- struct{}{}:
	default:
		// Status polling will retry admission without retaining an unbounded backlog.
		m.taskMu.Unlock()
		return
	}
	m.jobs.Add(1)
	m.tasks[key] = &TaskStatus{State: StatePending, Message: "正在为您专属签名，请稍候..."}
	m.taskMu.Unlock()

	snapshot := *app
	go func() {
		defer m.jobs.Done()
		defer func() { <-m.admitted }()
		select {
		case m.slots <- struct{}{}:
		case <-m.ctx.Done():
			m.setStatus(key, StateFailed, "服务正在关闭")
			return
		}
		start := time.Now()
		defer func() {
			<-m.slots
			m.completed.Add(1)
			m.elapsedMS.Add(uint64(time.Since(start).Milliseconds()))
		}()
		m.runSign(&snapshot, udid, product, osVersion)
	}()
}

// GetStatus returns current signing status; if neither cached IPA nor active task exists,
// it automatically starts signing in the background.
func (m *Manager) GetStatus(app *db.App, udid string) TaskStatus {
	key := taskKey(app.ID, app.ActiveReleaseID, udid)
	signedPath := m.SignedIPAPath(app.ID, app.ActiveReleaseID, udid)
	if st, err := os.Stat(signedPath); err == nil && st.Size() > 0 {
		now := time.Now()
		_ = os.Chtimes(signedPath, now, now)
		m.setStatus(key, StateReady, "签名就绪，可以安装")
		return TaskStatus{State: StateReady, Message: "签名就绪，可以安装"}
	}

	if status, ok := m.getTaskStatus(key); ok {
		return status
	}

	m.EnsureAsync(app, udid, "", "")
	if status, ok := m.getTaskStatus(key); ok {
		return status
	}
	return TaskStatus{State: StatePending, Message: "等待签名资源，请稍候..."}
}

func (m *Manager) runSign(app *db.App, udid, product, osVersion string) {
	key := taskKey(app.ID, app.ActiveReleaseID, udid)
	defer m.locks.acquire("task:" + key)()

	signedPath := m.SignedIPAPath(app.ID, app.ActiveReleaseID, udid)
	if st, err := os.Stat(signedPath); err == nil && st.Size() > 0 {
		m.setStatus(key, StateReady, "签名就绪，可以安装")
		return
	}

	resolved := m.resolveSigning(app)
	profilePath, err := m.ensureDeviceAndProfile(app, resolved, udid, product, osVersion, key)
	if err != nil {
		log.Printf("[signer] device/profile error for app=%s rel=%d udid=%s: %v", app.ID, app.ActiveReleaseID, udid, err)
		m.failures.Add(1)
		m.setStatus(key, StateFailed, err.Error())
		return
	}

	m.setStatus(key, StatePending, "正在重签安装包（约需 3 秒）...")
	if err := m.runZsign(app, resolved, profilePath, signedPath); err != nil {
		log.Printf("[signer] zsign error for app=%s rel=%d udid=%s: %v", app.ID, app.ActiveReleaseID, udid, err)
		m.failures.Add(1)
		m.setStatus(key, StateFailed, err.Error())
		return
	}

	m.setStatus(key, StateReady, "签名就绪，可以安装")
}

func (m *Manager) ensureDeviceAndProfile(app *db.App, resolved resolvedSigning, udid, product, osVersion, tKey string) (string, error) {
	if staticPath := strings.TrimSpace(resolved.staticMobileprovision); staticPath != "" {
		if _, err := os.Stat(staticPath); err == nil {
			if _, devErr := m.store.GetDevice(udid); errors.Is(devErr, db.ErrNotFound) {
				_ = m.store.UpsertDevice(&db.Device{UDID: udid, Product: product, OSVersion: osVersion})
			}
			return staticPath, nil
		}
		return "", fmt.Errorf("描述文件不存在: %s", staticPath)
	}

	profileDir := m.cfg.ProfilesDir()
	if app.ActiveReleaseID > 0 {
		// If release/app uses a custom cert profile, cache its profile per app/release
		if app.CertProfileID > 0 || app.CustomP12Path != "" {
			profileDir = m.cfg.ReleaseProfilesDir(app.ID, app.ActiveReleaseID)
		}
	}
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		return "", err
	}
	profilePath := filepath.Join(profileDir, sanitizeFilename(resolved.profileName)+".mobileprovision")

	name := strings.TrimSpace(resolved.profileName)
	if name == "" {
		name = "OTApp_Wildcard_AdHoc"
	}
	// Apple deletes by name. Also serialize aliases that sanitize to the same local file.
	defer m.locks.acquire("remote:" + name)()
	defer m.locks.acquire("file:" + profilePath)()
	dev, err := m.store.GetDevice(udid)
	if err == nil && dev != nil {
		if product != "" || osVersion != "" {
			_ = m.store.UpsertDevice(&db.Device{UDID: udid, Product: product, OSVersion: osVersion})
		}
		if apple.ProfileContainsUDID(profilePath, udid) {
			return profilePath, nil
		}
		m.setStatus(tKey, StatePending, "正在同步苹果描述文件...")
		if err := m.asc.RefreshAdHocProfile(app.BundleID, profilePath, name); err != nil {
			return "", err
		}
		return profilePath, nil
	}
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return "", fmt.Errorf("查询设备池失败: %w", err)
	}

	if err := m.registerDevice(resolved, udid, product, osVersion, tKey); err != nil {
		return "", err
	}
	m.setStatus(tKey, StatePending, "正在更新苹果 Ad-Hoc 描述文件...")
	if err := m.asc.RefreshAdHocProfile(app.BundleID, profilePath, name); err != nil {
		return "", err
	}
	return profilePath, nil
}

func (m *Manager) registerDevice(resolved resolvedSigning, udid, product, osVersion, tKey string) error {
	m.deviceMu.Lock()
	defer m.deviceMu.Unlock()
	if _, err := m.store.GetDevice(udid); err == nil {
		return nil
	} else if !errors.Is(err, db.ErrNotFound) {
		return err
	}
	count, err := m.store.CountDevices()
	if err != nil {
		return fmt.Errorf("统计设备池失败: %w", err)
	}
	if count >= resolved.maxDevices {
		return apple.ErrDeviceLimitReached
	}

	if !m.asc.IsConfigured() {
		return apple.ErrNotConfigured
	}

	m.setStatus(tKey, StatePending, "正在向苹果注册您的设备 UDID...")
	devLabel := udid
	if product != "" {
		devLabel = product + "-" + udid
	}
	if _, err := m.asc.RegisterDevice(udid, devLabel); err != nil {
		return err
	}

	if err := m.store.UpsertDevice(&db.Device{
		UDID:      udid,
		Product:   product,
		OSVersion: osVersion,
	}); err != nil {
		return fmt.Errorf("保存设备记录失败: %w", err)
	}

	return nil
}
func (m *Manager) runZsign(app *db.App, resolved resolvedSigning, profilePath, signedPath string) error {
	if _, err := os.Stat(app.IPAPath); err != nil {
		return fmt.Errorf("原始 IPA 文件不存在: %w", err)
	}
	p12Path := strings.TrimSpace(resolved.p12Path)
	p12Pass := resolved.p12Password
	if p12Path == "" {
		return errors.New("未配置发布证书 p12_path")
	}
	if _, err := os.Stat(p12Path); err != nil {
		return fmt.Errorf("证书文件不存在 (%s): %w", p12Path, err)
	}

	zsignBin, err := m.resolveZsign()
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(signedPath), 0o755); err != nil {
		return fmt.Errorf("创建签名缓存目录失败: %w", err)
	}

	tmpOut := signedPath + ".tmp.ipa"
	_ = os.Remove(tmpOut)

	args := []string{
		"-k", p12Path,
		"-p", p12Pass,
		"-m", profilePath,
		"-o", tmpOut,
		"-f",
	}

	effBundleID := m.EffectiveBundleID(app)
	if effBundleID != "" && effBundleID != app.BundleID {
		args = append(args, "-b", effBundleID)
	}
	args = append(args, app.IPAPath)

	ctx, cancel := context.WithTimeout(m.ctx, 5*time.Minute)
	defer cancel()
	defer os.Remove(tmpOut)
	if err := executeSign(ctx, zsignBin, args...); err != nil {
		return err
	}
	if err := os.Rename(tmpOut, signedPath); err != nil {
		_ = os.Remove(tmpOut)
		return fmt.Errorf("保存签名包失败: %w", err)
	}
	return nil
}

func (m *Manager) resolveZsign() (string, error) {
	zsignCfg := m.cfg.Snapshot().Paths.Zsign
	candidates := []string{zsignCfg, "./zsign", "./zsign.exe"}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c, nil
		}
	}
	if p, err := exec.LookPath("zsign"); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("未找到 zsign 可执行文件（已检查 %s）", zsignCfg)
}

// DeleteReleaseSignedCache deletes signed IPA cache files for a single release and clears its task entries.
func (m *Manager) DeleteReleaseSignedCache(appID string, releaseID int64) {
	_ = os.RemoveAll(m.cfg.ReleaseSignedIPADir(appID, releaseID))

	m.taskMu.Lock()
	prefix := fmt.Sprintf("%s:%d:", appID, releaseID)
	for k := range m.tasks {
		if strings.HasPrefix(k, prefix) {
			delete(m.tasks, k)
		}
	}
	m.taskMu.Unlock()
}

// DeleteAppSignedCache deletes all signed IPA cache files for a given appID and clears task entries.
func (m *Manager) DeleteAppSignedCache(appID string) {
	_ = os.RemoveAll(m.cfg.AppSignedIPADir(appID))

	m.taskMu.Lock()
	prefix := appID + ":"
	for k := range m.tasks {
		if strings.HasPrefix(k, prefix) {
			delete(m.tasks, k)
		}
	}
	m.taskMu.Unlock()
}

// CleanExpiredSignedCache removes signed IPAs untouched for older than maxAgeDays.
func (m *Manager) CleanExpiredSignedCache(maxAgeDays int) int {
	m.taskMu.Lock()
	for key, st := range m.tasks {
		if st.State == StateFailed && time.Since(st.finished) > failureLifetime {
			delete(m.tasks, key)
		}
	}
	m.taskMu.Unlock()
	if maxAgeDays <= 0 {
		return 0
	}
	cutoff := time.Now().Add(-time.Duration(maxAgeDays) * 24 * time.Hour)
	root := m.cfg.SignedIPADir()
	removed := 0
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".ipa") {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return nil
		}
		if info.ModTime().Before(cutoff) {
			if rmErr := os.Remove(p); rmErr == nil {
				removed++
			}
		}
		return nil
	})
	return removed
}

func sanitizeFilename(name string) string {
	if name == "" {
		return "adhoc"
	}
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}
