package db

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

var ErrNotFound = errors.New("record not found")
var ErrLinkTaken = errors.New("distribution link already in use")
var ErrProjectOwnsAppInfo = errors.New("linked application name and share link are locked")
var ErrPackageChanged = errors.New("application package or project changed")

const (
	PlatformIOS     = "ios"
	PlatformAndroid = "android"
	PlatformWindows = "windows"
)

type App struct {
	ID                    string `json:"id"`
	ShareSlug             string `json:"share_slug"`
	ProjectID             int64  `json:"project_id"`
	ProjectSlug           string `json:"project_slug"`
	Platform              string `json:"platform"`
	Name                  string `json:"name"`
	BundleID              string `json:"bundle_id"`
	Version               string `json:"version"`
	Build                 string `json:"build"`
	FileName              string `json:"file_name"`
	FileSize              int64  `json:"file_size"`
	SHA256                string `json:"sha256"`
	ReleaseNotes          string `json:"release_notes"`
	IconPath              string `json:"icon_path"`
	IPAPath               string `json:"ipa_path"`
	CustomP12Path         string `json:"custom_p12_path"`
	CustomP12Password     string `json:"-"`
	HasCustomP12Password  bool   `json:"has_custom_p12_password"`
	CustomMobileprovision string `json:"custom_mobileprovision"`
	CustomBundleIDPattern string `json:"custom_bundle_id_pattern"`
	CertProfileID         int64  `json:"cert_profile_id"`
	ActiveReleaseID       int64  `json:"active_release_id"`
	Status                int    `json:"status"`

	CreatedAt time.Time `json:"created_at"`
}

type AppRelease struct {
	ID                    int64  `json:"id"`
	AppID                 string `json:"app_id"`
	Version               string `json:"version"`
	Build                 string `json:"build"`
	FileName              string `json:"file_name"`
	FilePath              string `json:"file_path"`
	FileSize              int64  `json:"file_size"`
	SHA256                string `json:"sha256"`
	IconPath              string `json:"icon_path"`
	ReleaseNotes          string `json:"release_notes"`
	CustomP12Path         string `json:"custom_p12_path"`
	CustomP12Password     string `json:"-"`
	HasCustomP12Password  bool   `json:"has_custom_p12_password"`
	CustomMobileprovision string `json:"custom_mobileprovision"`
	CustomBundleIDPattern string `json:"custom_bundle_id_pattern"`
	CertProfileID         int64  `json:"cert_profile_id"`

	CreatedAt time.Time `json:"created_at"`
}

type CertProfile struct {
	ID                    int64     `json:"id"`
	Scope                 string    `json:"scope"` // "global" or app_id
	Name                  string    `json:"name"`
	KeyID                 string    `json:"key_id"`
	IssuerID              string    `json:"issuer_id"`
	P8Path                string    `json:"p8_path"`
	P12Path               string    `json:"p12_path"`
	P12Password           string    `json:"-"`
	HasP12Password        bool      `json:"has_p12_password"`
	ProfileName           string    `json:"profile_name"`
	BundleIDPattern       string    `json:"bundle_id_pattern"`
	BundleIDResourceID    string    `json:"bundle_id_resource_id"`
	CertID                string    `json:"cert_id"`
	StaticMobileprovision string    `json:"static_mobileprovision"`
	IsActive              bool      `json:"is_active"`
	CreatedAt             time.Time `json:"created_at"`
}

type Device struct {
	UDID         string    `json:"udid"`
	Product      string    `json:"product"`
	OSVersion    string    `json:"os_version"`
	RegisteredAt time.Time `json:"registered_at"`
}

type BackupInfo struct {
	Slot      string `json:"slot"`  // "current", "1", "2"
	Label     string `json:"label"` // "当前主库", "上一次备份", "上上次备份"
	FileName  string `json:"file_name"`
	Path      string `json:"-"`
	Exists    bool   `json:"exists"`
	Size      int64  `json:"size"`
	UpdatedAt string `json:"updated_at"`
}

type Store struct {
	db       *sql.DB
	readers  *sql.DB
	dbPath   string
	backupMu sync.Mutex
}

func Open(dbPath string) (*Store, error) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA cache_size=-4000;",
		"PRAGMA busy_timeout=5000;",
		"PRAGMA temp_store=MEMORY;",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("exec %s: %w", p, err)
		}
	}

	s := &Store{db: db, dbPath: dbPath}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	s.readers = db
	if dbPath != "" && dbPath != ":memory:" && !strings.Contains(dbPath, "mode=memory") {
		sep := "?"
		if strings.Contains(dbPath, "?") {
			sep = "&"
		}
		readers, err := sql.Open("sqlite", dbPath+sep+"_pragma=query_only(1)&_pragma=busy_timeout(5000)&_pragma=cache_size(-1024)")
		if err != nil {
			db.Close()
			return nil, err
		}
		readers.SetMaxOpenConns(4)
		readers.SetMaxIdleConns(2)
		if err := readers.Ping(); err != nil {
			readers.Close()
			db.Close()
			return nil, err
		}
		s.readers = readers
	}
	return s, nil
}
func (s *Store) Close() error {
	if s.readers != s.db {
		return errors.Join(s.readers.Close(), s.db.Close())
	}
	return s.db.Close()
}

func (s *Store) migrate() error {
	schema := `
CREATE TABLE IF NOT EXISTS projects (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL,
	share_slug TEXT NOT NULL COLLATE NOCASE UNIQUE
);

CREATE TABLE IF NOT EXISTS apps (
	id TEXT PRIMARY KEY,
	platform TEXT NOT NULL DEFAULT 'ios',
	project_id INTEGER NOT NULL DEFAULT 0,
	name TEXT NOT NULL,
	bundle_id TEXT NOT NULL,
	version TEXT NOT NULL,
	build TEXT NOT NULL,
	file_name TEXT NOT NULL DEFAULT '',
	file_size INTEGER NOT NULL DEFAULT 0,
	sha256 TEXT NOT NULL DEFAULT '',
	release_notes TEXT NOT NULL DEFAULT '',
	icon_path TEXT NOT NULL DEFAULT '',
	ipa_path TEXT NOT NULL,
	custom_p12_path TEXT NOT NULL DEFAULT '',
	custom_p12_password TEXT NOT NULL DEFAULT '',
	custom_mobileprovision TEXT NOT NULL DEFAULT '',
	custom_bundle_id_pattern TEXT NOT NULL DEFAULT '',
	cert_profile_id INTEGER NOT NULL DEFAULT 0,
	active_release_id INTEGER NOT NULL DEFAULT 0,
	status INTEGER NOT NULL DEFAULT 1,
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS app_releases (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	app_id TEXT NOT NULL,
	version TEXT NOT NULL,
	build TEXT NOT NULL,
	file_name TEXT NOT NULL DEFAULT '',
	file_path TEXT NOT NULL,
	file_size INTEGER NOT NULL DEFAULT 0,
	sha256 TEXT NOT NULL DEFAULT '',
	icon_path TEXT NOT NULL DEFAULT '',
	release_notes TEXT NOT NULL DEFAULT '',
	custom_p12_path TEXT NOT NULL DEFAULT '',
	custom_p12_password TEXT NOT NULL DEFAULT '',
	custom_mobileprovision TEXT NOT NULL DEFAULT '',
	custom_bundle_id_pattern TEXT NOT NULL DEFAULT '',
	cert_profile_id INTEGER NOT NULL DEFAULT 0,
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_apps_created_id ON apps(created_at DESC,id DESC);
CREATE INDEX IF NOT EXISTS idx_app_releases_app_id ON app_releases(app_id, id DESC);

CREATE TABLE IF NOT EXISTS cert_profiles (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	scope TEXT NOT NULL DEFAULT 'global',
	name TEXT NOT NULL,
	key_id TEXT NOT NULL DEFAULT '',
	issuer_id TEXT NOT NULL DEFAULT '',
	p8_path TEXT NOT NULL DEFAULT '',
	p12_path TEXT NOT NULL DEFAULT '',
	p12_password TEXT NOT NULL DEFAULT '',
	profile_name TEXT NOT NULL DEFAULT '',
	bundle_id_pattern TEXT NOT NULL DEFAULT '',
	bundle_id_resource_id TEXT NOT NULL DEFAULT '',
	cert_id TEXT NOT NULL DEFAULT '',
	static_mobileprovision TEXT NOT NULL DEFAULT '',
	is_active INTEGER NOT NULL DEFAULT 0,
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_cert_profiles_scope ON cert_profiles(scope, id DESC);

CREATE TABLE IF NOT EXISTS devices (
	udid TEXT PRIMARY KEY,
	product TEXT NOT NULL DEFAULT '',
	os_version TEXT NOT NULL DEFAULT '',
	registered_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS settings (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL DEFAULT '',
	updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
`
	if _, err := s.db.Exec(schema); err != nil {
		return fmt.Errorf("migrate schema: %w", err)
	}

	if err := s.ensureColumns("apps", []struct{ name, ddl string }{
		{"share_slug", "ALTER TABLE apps ADD COLUMN share_slug TEXT NOT NULL DEFAULT ''"},
		{"project_id", "ALTER TABLE apps ADD COLUMN project_id INTEGER NOT NULL DEFAULT 0"},
		{"platform", "ALTER TABLE apps ADD COLUMN platform TEXT NOT NULL DEFAULT 'ios'"},
		{"file_name", "ALTER TABLE apps ADD COLUMN file_name TEXT NOT NULL DEFAULT ''"},
		{"file_size", "ALTER TABLE apps ADD COLUMN file_size INTEGER NOT NULL DEFAULT 0"},
		{"sha256", "ALTER TABLE apps ADD COLUMN sha256 TEXT NOT NULL DEFAULT ''"},
		{"release_notes", "ALTER TABLE apps ADD COLUMN release_notes TEXT NOT NULL DEFAULT ''"},
		{"custom_p12_path", "ALTER TABLE apps ADD COLUMN custom_p12_path TEXT NOT NULL DEFAULT ''"},
		{"custom_p12_password", "ALTER TABLE apps ADD COLUMN custom_p12_password TEXT NOT NULL DEFAULT ''"},
		{"custom_mobileprovision", "ALTER TABLE apps ADD COLUMN custom_mobileprovision TEXT NOT NULL DEFAULT ''"},
		{"custom_bundle_id_pattern", "ALTER TABLE apps ADD COLUMN custom_bundle_id_pattern TEXT NOT NULL DEFAULT ''"},
		{"cert_profile_id", "ALTER TABLE apps ADD COLUMN cert_profile_id INTEGER NOT NULL DEFAULT 0"},
		{"active_release_id", "ALTER TABLE apps ADD COLUMN active_release_id INTEGER NOT NULL DEFAULT 0"},
	}); err != nil {
		return err
	}

	if _, err := s.db.Exec(`UPDATE apps SET share_slug = id WHERE share_slug = ''; CREATE UNIQUE INDEX IF NOT EXISTS idx_apps_share_slug ON apps(share_slug); CREATE UNIQUE INDEX IF NOT EXISTS idx_apps_project_platform ON apps(project_id, platform) WHERE project_id > 0`); err != nil {
		return fmt.Errorf("migrate share links: %w", err)
	}

	if err := s.ensureColumns("app_releases", []struct{ name, ddl string }{
		{"icon_path", "ALTER TABLE app_releases ADD COLUMN icon_path TEXT NOT NULL DEFAULT ''"},
		{"custom_p12_path", "ALTER TABLE app_releases ADD COLUMN custom_p12_path TEXT NOT NULL DEFAULT ''"},
		{"custom_p12_password", "ALTER TABLE app_releases ADD COLUMN custom_p12_password TEXT NOT NULL DEFAULT ''"},
		{"custom_mobileprovision", "ALTER TABLE app_releases ADD COLUMN custom_mobileprovision TEXT NOT NULL DEFAULT ''"},
		{"custom_bundle_id_pattern", "ALTER TABLE app_releases ADD COLUMN custom_bundle_id_pattern TEXT NOT NULL DEFAULT ''"},
		{"cert_profile_id", "ALTER TABLE app_releases ADD COLUMN cert_profile_id INTEGER NOT NULL DEFAULT 0"},
	}); err != nil {
		return err
	}

	return nil
}

func (s *Store) ensureColumns(table string, alters []struct{ name, ddl string }) error {
	cols, err := s.tableColumns(table)
	if err != nil {
		return err
	}
	for _, c := range alters {
		if !cols[c.name] {
			if _, err := s.db.Exec(c.ddl); err != nil {
				return fmt.Errorf("alter %s add %s: %w", table, c.name, err)
			}
		}
	}
	return nil
}

func (s *Store) tableColumns(table string) (map[string]bool, error) {
	rows, err := s.db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	cols := make(map[string]bool)
	for rows.Next() {
		var (
			cid     int
			name    string
			typ     string
			notnull int
			dflt    sql.NullString
			pk      int
		)
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

const shortIDAlphabet = "abcdefghjkmnpqrstuvwxyz23456789"

// GenerateShortID returns a unique 6-character alphanumeric short code.
func (s *Store) GenerateShortID() (string, error) {
	buf := make([]byte, 6)
	for range 20 {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		idBytes := make([]byte, 6)
		for i := range 6 {
			idBytes[i] = shortIDAlphabet[int(buf[i])%len(shortIDAlphabet)]
		}
		candidate := string(idBytes)
		var exists int
		err := s.readers.QueryRow(`SELECT EXISTS(SELECT 1 FROM apps WHERE id COLLATE NOCASE = ? OR share_slug COLLATE NOCASE = ? UNION ALL SELECT 1 FROM projects WHERE share_slug = ?)`, candidate, candidate, candidate).Scan(&exists)
		if err != nil {
			return "", err
		}
		if exists == 0 {
			return candidate, nil
		}
	}
	return "", errors.New("failed to generate unique short id")
}

func (s *Store) CreateApp(app *App) error {
	if app.ShareSlug == "" {
		app.ShareSlug = app.ID
	}
	if app.Platform == "" {
		app.Platform = PlatformIOS
	}
	if app.CreatedAt.IsZero() {
		app.CreatedAt = time.Now().UTC()
	}
	res, err := s.db.Exec(`
		INSERT INTO apps (
			id, share_slug, platform, name, bundle_id, version, build, file_name, file_size, sha256,
			release_notes, icon_path, ipa_path,
			custom_p12_path, custom_p12_password, custom_mobileprovision, custom_bundle_id_pattern, cert_profile_id,
			active_release_id, status, created_at
		)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		WHERE NOT EXISTS (
			SELECT 1 FROM apps
			WHERE id COLLATE NOCASE IN (?, ?) OR share_slug COLLATE NOCASE IN (?, ?)
			UNION ALL SELECT 1 FROM projects WHERE share_slug IN (?, ?)
		)
	`, app.ID, app.ShareSlug, app.Platform, app.Name, app.BundleID, app.Version, app.Build, app.FileName, app.FileSize, app.SHA256,
		app.ReleaseNotes, app.IconPath, app.IPAPath,
		app.CustomP12Path, app.CustomP12Password, app.CustomMobileprovision, app.CustomBundleIDPattern, app.CertProfileID,
		app.ActiveReleaseID, app.Status, app.CreatedAt, app.ID, app.ShareSlug, app.ID, app.ShareSlug, app.ID, app.ShareSlug)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrLinkTaken
	}
	return err
}

const appSelectCols = `
	id, share_slug, project_id, COALESCE((SELECT projects.share_slug FROM projects WHERE projects.id = apps.project_id), ''),
	platform, name, bundle_id, version, build, file_name, file_size, sha256,
	release_notes, icon_path, ipa_path,
	custom_p12_path, custom_p12_password, custom_mobileprovision, custom_bundle_id_pattern, cert_profile_id,
	active_release_id, status, created_at
`

func scanApp(scan func(dest ...any) error) (App, error) {
	var a App
	err := scan(
		&a.ID, &a.ShareSlug, &a.ProjectID, &a.ProjectSlug, &a.Platform, &a.Name, &a.BundleID, &a.Version, &a.Build, &a.FileName, &a.FileSize, &a.SHA256,
		&a.ReleaseNotes, &a.IconPath, &a.IPAPath,
		&a.CustomP12Path, &a.CustomP12Password, &a.CustomMobileprovision, &a.CustomBundleIDPattern, &a.CertProfileID,
		&a.ActiveReleaseID, &a.Status, &a.CreatedAt,
	)
	if err != nil {
		return App{}, err
	}
	if a.Platform == "" {
		a.Platform = PlatformIOS
	}
	a.HasCustomP12Password = a.CustomP12Password != ""
	return a, nil
}

func (s *Store) GetApp(id string) (*App, error) {
	row := s.readers.QueryRow(`SELECT `+appSelectCols+` FROM apps WHERE id = ?`, id)
	a, err := scanApp(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func (s *Store) GetAppByShareSlug(slug string) (*App, error) {
	a, err := scanApp(s.readers.QueryRow(`SELECT `+appSelectCols+` FROM apps WHERE share_slug = ?`, slug).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func (s *Store) UpdateAppInfoAndSlug(id string, name, notes, slug *string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`
		UPDATE apps SET name = COALESCE(?, name), release_notes = COALESCE(?, release_notes),
			share_slug = COALESCE(?, share_slug)
		WHERE id = ?
		AND (project_id = 0 OR (name = COALESCE(?, name) AND share_slug = COALESCE(?, share_slug)))
		AND (? IS NULL OR share_slug = ? OR NOT EXISTS (
			SELECT 1 FROM apps WHERE id != ? AND (share_slug COLLATE NOCASE = ? OR id COLLATE NOCASE = ?)
			UNION ALL SELECT 1 FROM projects WHERE share_slug = ?
		))
	`, name, notes, slug, id, name, slug, slug, slug, id, slug, slug, slug)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		var projectID int64
		var currentName, currentSlug string
		err := tx.QueryRow(`SELECT project_id, name, share_slug FROM apps WHERE id = ?`, id).
			Scan(&projectID, &currentName, &currentSlug)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if projectID > 0 && ((name != nil && *name != currentName) || (slug != nil && *slug != currentSlug)) {
			return ErrProjectOwnsAppInfo
		}
		return ErrLinkTaken
	}
	if notes != nil {
		if _, err := tx.Exec(`
			UPDATE app_releases SET release_notes = ?
			WHERE app_id = ? AND id = (SELECT active_release_id FROM apps WHERE id = ?)
		`, *notes, id, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) ListApps() ([]App, error) {
	return s.ListAppsPage(-1, 0)
}
func (s *Store) ListAppsPage(limit, offset int) ([]App, error) {
	rows, err := s.readers.Query(`SELECT `+appSelectCols+` FROM apps ORDER BY created_at DESC,id DESC LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var apps []App
	for rows.Next() {
		a, err := scanApp(rows.Scan)
		if err != nil {
			return nil, err
		}
		apps = append(apps, a)
	}
	return apps, rows.Err()
}

func (s *Store) UpdateAppStatus(id string, status int) error {
	res, err := s.db.Exec(`UPDATE apps SET status = ? WHERE id = ?`, status, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UpdateAppIcon(id, iconPath string) error {
	res, err := s.db.Exec(`UPDATE apps SET icon_path = ? WHERE id = ?`, iconPath, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

type sqlExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func (s *Store) UpdateAppPackage(app *App) error {
	return updateAppPackage(s.db, app)
}

func updateAppPackage(exec sqlExecer, app *App) error {
	res, err := exec.Exec(`
		UPDATE apps SET platform = ?, name = CASE WHEN project_id = 0 THEN ? ELSE name END,
			bundle_id = ?, version = ?, build = ?, file_name = ?, file_size = ?, sha256 = ?, release_notes = ?, icon_path = ?, ipa_path = ?, active_release_id = ?
		WHERE id = ?
	`, app.Platform, app.Name, app.BundleID, app.Version, app.Build, app.FileName, app.FileSize, app.SHA256, app.ReleaseNotes, app.IconPath, app.IPAPath, app.ActiveReleaseID, app.ID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UpdateAppSigning(id string, certProfileID int64, p12Path, p12Pass, mobileprovisionPath, bundlePattern string, updateP12Pass, clearP12Pass bool) error {
	var res sql.Result
	var err error
	if clearP12Pass {
		res, err = s.db.Exec(`
			UPDATE apps SET cert_profile_id = ?, custom_p12_path = ?, custom_p12_password = '', custom_mobileprovision = ?, custom_bundle_id_pattern = ?
			WHERE id = ?
		`, certProfileID, p12Path, mobileprovisionPath, bundlePattern, id)
	} else if updateP12Pass {
		res, err = s.db.Exec(`
			UPDATE apps SET cert_profile_id = ?, custom_p12_path = ?, custom_p12_password = ?, custom_mobileprovision = ?, custom_bundle_id_pattern = ?
			WHERE id = ?
		`, certProfileID, p12Path, p12Pass, mobileprovisionPath, bundlePattern, id)
	} else {
		res, err = s.db.Exec(`
			UPDATE apps SET cert_profile_id = ?, custom_p12_path = ?, custom_mobileprovision = ?, custom_bundle_id_pattern = ?
			WHERE id = ?
		`, certProfileID, p12Path, mobileprovisionPath, bundlePattern, id)
	}
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteApp(id string) error {
	_, _ = s.db.Exec(`DELETE FROM app_releases WHERE app_id = ?`, id)
	_, _ = s.db.Exec(`DELETE FROM cert_profiles WHERE scope = ?`, id)
	res, err := s.db.Exec(`DELETE FROM apps WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

const releaseSelectCols = `
	id, app_id, version, build, file_name, file_path, file_size, sha256, icon_path, release_notes,
	custom_p12_path, custom_p12_password, custom_mobileprovision, custom_bundle_id_pattern, cert_profile_id,
	created_at
`

func scanRelease(scan func(dest ...any) error) (AppRelease, error) {
	var r AppRelease
	err := scan(
		&r.ID, &r.AppID, &r.Version, &r.Build, &r.FileName, &r.FilePath, &r.FileSize, &r.SHA256, &r.IconPath, &r.ReleaseNotes,
		&r.CustomP12Path, &r.CustomP12Password, &r.CustomMobileprovision, &r.CustomBundleIDPattern, &r.CertProfileID,
		&r.CreatedAt,
	)
	if err != nil {
		return AppRelease{}, err
	}
	r.HasCustomP12Password = r.CustomP12Password != ""
	return r, nil
}

func (s *Store) CreateRelease(rel *AppRelease) error {
	return createRelease(s.db, rel)
}

func createRelease(exec sqlExecer, rel *AppRelease) error {
	if rel.CreatedAt.IsZero() {
		rel.CreatedAt = time.Now().UTC()
	}
	res, err := exec.Exec(`
		INSERT INTO app_releases (
			app_id, version, build, file_name, file_path, file_size, sha256, icon_path, release_notes,
			custom_p12_path, custom_p12_password, custom_mobileprovision, custom_bundle_id_pattern, cert_profile_id,
			created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, rel.AppID, rel.Version, rel.Build, rel.FileName, rel.FilePath, rel.FileSize, rel.SHA256, rel.IconPath, rel.ReleaseNotes,
		rel.CustomP12Path, rel.CustomP12Password, rel.CustomMobileprovision, rel.CustomBundleIDPattern, rel.CertProfileID,
		rel.CreatedAt)
	if err != nil {
		return err
	}
	rel.ID, err = res.LastInsertId()
	return err
}

func (s *Store) ListReleases(appID string) ([]AppRelease, error) {
	rows, err := s.readers.Query(`SELECT `+releaseSelectCols+` FROM app_releases WHERE app_id = ? ORDER BY id DESC`, appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var list []AppRelease
	for rows.Next() {
		r, err := scanRelease(rows.Scan)
		if err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	return list, rows.Err()
}

func (s *Store) GetReleaseByID(releaseID int64) (*AppRelease, error) {
	release, err := scanRelease(s.readers.QueryRow(`SELECT `+releaseSelectCols+` FROM app_releases WHERE id = ?`, releaseID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &release, nil
}

func (s *Store) GetRelease(appID string, releaseID int64) (*AppRelease, error) {
	row := s.readers.QueryRow(`SELECT `+releaseSelectCols+` FROM app_releases WHERE app_id = ? AND id = ?`, appID, releaseID)
	r, err := scanRelease(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func (s *Store) UpdateReleasePaths(appID string, releaseID int64, filePath, iconPath string) error {
	res, err := s.db.Exec(`
		UPDATE app_releases SET file_path = ?, icon_path = ?
		WHERE app_id = ? AND id = ?
	`, filePath, iconPath, appID, releaseID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UpdateReleaseIcon(appID string, releaseID int64, iconPath string) error {
	res, err := s.db.Exec(`
		UPDATE app_releases SET icon_path = ?
		WHERE app_id = ? AND id = ?
	`, iconPath, appID, releaseID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UpdateRelease(appID string, releaseID int64, version, build, fileName, filePath, releaseNotes string) error {
	res, err := s.db.Exec(`
		UPDATE app_releases
		SET version = ?, build = ?, file_name = ?, file_path = ?, release_notes = ?
		WHERE app_id = ? AND id = ?
	`, version, build, fileName, filePath, releaseNotes, appID, releaseID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UpdateReleaseSigning(appID string, releaseID int64, certProfileID int64, p12Path, p12Pass, mobileprovisionPath, bundlePattern string, updateP12Pass, clearP12Pass bool) error {
	var res sql.Result
	var err error
	if clearP12Pass {
		res, err = s.db.Exec(`
			UPDATE app_releases SET cert_profile_id = ?, custom_p12_path = ?, custom_p12_password = '', custom_mobileprovision = ?, custom_bundle_id_pattern = ?
			WHERE app_id = ? AND id = ?
		`, certProfileID, p12Path, mobileprovisionPath, bundlePattern, appID, releaseID)
	} else if updateP12Pass {
		res, err = s.db.Exec(`
			UPDATE app_releases SET cert_profile_id = ?, custom_p12_path = ?, custom_p12_password = ?, custom_mobileprovision = ?, custom_bundle_id_pattern = ?
			WHERE app_id = ? AND id = ?
		`, certProfileID, p12Path, p12Pass, mobileprovisionPath, bundlePattern, appID, releaseID)
	} else {
		res, err = s.db.Exec(`
			UPDATE app_releases SET cert_profile_id = ?, custom_p12_path = ?, custom_mobileprovision = ?, custom_bundle_id_pattern = ?
			WHERE app_id = ? AND id = ?
		`, certProfileID, p12Path, mobileprovisionPath, bundlePattern, appID, releaseID)
	}
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteRelease(appID string, releaseID int64) error {
	res, err := s.db.Exec(`DELETE FROM app_releases WHERE app_id = ? AND id = ?`, appID, releaseID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) ActivateRelease(appID string, releaseID int64) (*App, error) {
	rel, err := s.GetRelease(appID, releaseID)
	if err != nil {
		return nil, err
	}
	res, err := s.db.Exec(`
		UPDATE apps
		SET version = ?, build = ?, file_name = ?, file_size = ?, sha256 = ?, icon_path = ?, release_notes = ?, ipa_path = ?, active_release_id = ?
		WHERE id = ?
	`, rel.Version, rel.Build, rel.FileName, rel.FileSize, rel.SHA256, rel.IconPath, rel.ReleaseNotes, rel.FilePath, rel.ID, appID)
	if err != nil {
		return nil, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return nil, ErrNotFound
	}
	return s.GetApp(appID)
}

const certProfileSelectCols = `
	id, scope, name, key_id, issuer_id, p8_path, p12_path, p12_password,
	profile_name, bundle_id_pattern, bundle_id_resource_id, cert_id, static_mobileprovision,
	is_active, created_at
`

func scanCertProfile(scan func(dest ...any) error) (CertProfile, error) {
	var c CertProfile
	var activeInt int
	err := scan(
		&c.ID, &c.Scope, &c.Name, &c.KeyID, &c.IssuerID, &c.P8Path, &c.P12Path, &c.P12Password,
		&c.ProfileName, &c.BundleIDPattern, &c.BundleIDResourceID, &c.CertID, &c.StaticMobileprovision,
		&activeInt, &c.CreatedAt,
	)
	if err != nil {
		return CertProfile{}, err
	}
	c.IsActive = activeInt == 1
	c.HasP12Password = c.P12Password != ""
	return c, nil
}

func (s *Store) CreateCertProfile(cp *CertProfile) error {
	if cp.Scope == "" {
		cp.Scope = "global"
	}
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now().UTC()
	}
	activeInt := 0
	if cp.IsActive {
		activeInt = 1
	}
	res, err := s.db.Exec(`
		INSERT INTO cert_profiles (
			scope, name, key_id, issuer_id, p8_path, p12_path, p12_password,
			profile_name, bundle_id_pattern, bundle_id_resource_id, cert_id, static_mobileprovision,
			is_active, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, cp.Scope, cp.Name, cp.KeyID, cp.IssuerID, cp.P8Path, cp.P12Path, cp.P12Password,
		cp.ProfileName, cp.BundleIDPattern, cp.BundleIDResourceID, cp.CertID, cp.StaticMobileprovision,
		activeInt, cp.CreatedAt)
	if err != nil {
		return err
	}
	id, _ := res.LastInsertId()
	cp.ID = id
	cp.HasP12Password = cp.P12Password != ""
	return nil
}

func (s *Store) GetCertProfile(id int64) (*CertProfile, error) {
	row := s.readers.QueryRow(`SELECT `+certProfileSelectCols+` FROM cert_profiles WHERE id = ?`, id)
	c, err := scanCertProfile(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func (s *Store) ListCertProfiles(scope string) ([]CertProfile, error) {
	rows, err := s.readers.Query(`SELECT `+certProfileSelectCols+` FROM cert_profiles WHERE scope = ? ORDER BY is_active DESC, id DESC`, scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var list []CertProfile
	for rows.Next() {
		c, err := scanCertProfile(rows.Scan)
		if err != nil {
			return nil, err
		}
		list = append(list, c)
	}
	return list, rows.Err()
}

func (s *Store) UpdateCertProfile(cp *CertProfile, updateP12Pass, clearP12Pass bool) error {
	var res sql.Result
	var err error
	if clearP12Pass {
		res, err = s.db.Exec(`
			UPDATE cert_profiles
			SET name = ?, key_id = ?, issuer_id = ?, p8_path = ?, p12_path = ?, p12_password = '',
			    profile_name = ?, bundle_id_pattern = ?, bundle_id_resource_id = ?, cert_id = ?, static_mobileprovision = ?
			WHERE id = ?
		`, cp.Name, cp.KeyID, cp.IssuerID, cp.P8Path, cp.P12Path, cp.ProfileName, cp.BundleIDPattern, cp.BundleIDResourceID, cp.CertID, cp.StaticMobileprovision, cp.ID)
	} else if updateP12Pass {
		res, err = s.db.Exec(`
			UPDATE cert_profiles
			SET name = ?, key_id = ?, issuer_id = ?, p8_path = ?, p12_path = ?, p12_password = ?,
			    profile_name = ?, bundle_id_pattern = ?, bundle_id_resource_id = ?, cert_id = ?, static_mobileprovision = ?
			WHERE id = ?
		`, cp.Name, cp.KeyID, cp.IssuerID, cp.P8Path, cp.P12Path, cp.P12Password, cp.ProfileName, cp.BundleIDPattern, cp.BundleIDResourceID, cp.CertID, cp.StaticMobileprovision, cp.ID)
	} else {
		res, err = s.db.Exec(`
			UPDATE cert_profiles
			SET name = ?, key_id = ?, issuer_id = ?, p8_path = ?, p12_path = ?,
			    profile_name = ?, bundle_id_pattern = ?, bundle_id_resource_id = ?, cert_id = ?, static_mobileprovision = ?
			WHERE id = ?
		`, cp.Name, cp.KeyID, cp.IssuerID, cp.P8Path, cp.P12Path, cp.ProfileName, cp.BundleIDPattern, cp.BundleIDResourceID, cp.CertID, cp.StaticMobileprovision, cp.ID)
	}
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) ActivateCertProfile(id int64) (*CertProfile, error) {
	cp, err := s.GetCertProfile(id)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`UPDATE cert_profiles SET is_active = 0 WHERE scope = ?`, cp.Scope); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE cert_profiles SET is_active = 1 WHERE id = ?`, cp.ID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetCertProfile(cp.ID)
}

func (s *Store) DeleteCertProfile(id int64) error {
	_, _ = s.db.Exec(`UPDATE apps SET cert_profile_id = 0 WHERE cert_profile_id = ?`, id)
	_, _ = s.db.Exec(`UPDATE app_releases SET cert_profile_id = 0 WHERE cert_profile_id = ?`, id)
	res, err := s.db.Exec(`DELETE FROM cert_profiles WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) GetDevice(udid string) (*Device, error) {
	row := s.readers.QueryRow(`SELECT udid, product, os_version, registered_at FROM devices WHERE udid = ?`, udid)
	var d Device
	err := row.Scan(&d.UDID, &d.Product, &d.OSVersion, &d.RegisteredAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

func (s *Store) UpsertDevice(d *Device) error {
	if d.RegisteredAt.IsZero() {
		d.RegisteredAt = time.Now().UTC()
	}
	_, err := s.db.Exec(`
		INSERT INTO devices (udid, product, os_version, registered_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(udid) DO UPDATE SET
			product = CASE WHEN excluded.product != '' THEN excluded.product ELSE devices.product END,
			os_version = CASE WHEN excluded.os_version != '' THEN excluded.os_version ELSE devices.os_version END
	`, d.UDID, d.Product, d.OSVersion, d.RegisteredAt)
	return err
}

func (s *Store) ListDevices() ([]Device, error) {
	rows, err := s.readers.Query(`SELECT udid, product, os_version, registered_at FROM devices ORDER BY registered_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var devices []Device
	for rows.Next() {
		var d Device
		if err := rows.Scan(&d.UDID, &d.Product, &d.OSVersion, &d.RegisteredAt); err != nil {
			return nil, err
		}
		devices = append(devices, d)
	}
	return devices, rows.Err()
}

func (s *Store) CountDevices() (int, error) {
	var count int
	err := s.readers.QueryRow(`SELECT COUNT(1) FROM devices`).Scan(&count)
	return count, err
}

func (s *Store) GetAllSettings() (map[string]string, error) {
	rows, err := s.readers.Query(`SELECT key, value FROM settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	res := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		res[k] = v
	}
	return res, rows.Err()
}

func (s *Store) InitializeAdmin(username, passwordHash string) (bool, error) {
	result, err := s.db.Exec(`
		WITH admin(key, value) AS (VALUES ('admin_username', ?), ('admin_password_hash', ?))
		INSERT INTO settings (key, value, updated_at)
		SELECT key, value, CURRENT_TIMESTAMP FROM admin
		WHERE (
			SELECT COUNT(*) FROM settings WHERE key IN ('admin_username', 'admin_password_hash') AND value != ''
		) < 2
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at
	`, username, passwordHash)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows == 2, err
}

func (s *Store) SetSettings(kv map[string]string) error {
	if len(kv) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`
		INSERT INTO settings (key, value, updated_at)
		VALUES (?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(key) DO UPDATE SET
			value = excluded.value,
			updated_at = CURRENT_TIMESTAMP
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for k, v := range kv {
		if _, err := stmt.Exec(k, v); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RotateBackup creates a consistent online SQLite snapshot via VACUUM INTO,
// verifies its integrity, and rotates two rolling backups:
// - dist.db (current live DB)
// - backups/dist.db.bak.1 (last backup)
// - backups/dist.db.bak.2 (previous backup)
func (s *Store) RotateBackup(backupsDir string) error {
	s.backupMu.Lock()
	defer s.backupMu.Unlock()

	if err := os.MkdirAll(backupsDir, 0o755); err != nil {
		return fmt.Errorf("create backups dir: %w", err)
	}

	tmpPath := filepath.Join(backupsDir, "dist.db.tmp")
	bak1 := filepath.Join(backupsDir, "dist.db.bak.1")
	bak2 := filepath.Join(backupsDir, "dist.db.bak.2")
	_ = os.Remove(tmpPath)

	escaped := strings.ReplaceAll(tmpPath, "'", "''")
	if _, err := s.db.Exec(`VACUUM INTO '` + escaped + `'`); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("sqlite VACUUM INTO: %w", err)
	}

	if err := verifySQLiteIntegrity(tmpPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("verify backup integrity: %w", err)
	}

	if _, err := os.Stat(bak1); err == nil {
		_ = os.Remove(bak2)
		if err := os.Rename(bak1, bak2); err != nil {
			_ = os.Remove(tmpPath)
			return fmt.Errorf("rotate bak.1 -> bak.2: %w", err)
		}
	}
	if err := os.Rename(tmpPath, bak1); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("promote tmp -> bak.1: %w", err)
	}
	return nil
}

// ListBackups returns metadata for current DB, last backup (bak.1), and previous backup (bak.2).
func (s *Store) ListBackups(backupsDir string) []BackupInfo {
	statSlot := func(slot, label, fileName, p string) BackupInfo {
		info := BackupInfo{
			Slot:     slot,
			Label:    label,
			FileName: fileName,
			Path:     p,
		}
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			info.Exists = true
			info.Size = st.Size()
			info.UpdatedAt = st.ModTime().UTC().Format(time.RFC3339)
		}
		return info
	}

	return []BackupInfo{
		statSlot("current", "当前主库", "dist.db", s.dbPath),
		statSlot("1", "上一次备份", "dist.db.bak.1", filepath.Join(backupsDir, "dist.db.bak.1")),
		statSlot("2", "上上次备份", "dist.db.bak.2", filepath.Join(backupsDir, "dist.db.bak.2")),
	}
}

func verifySQLiteIntegrity(path string) error {
	checkDB, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer checkDB.Close()

	var result string
	if err := checkDB.QueryRow(`PRAGMA integrity_check`).Scan(&result); err != nil {
		return err
	}
	if !strings.EqualFold(strings.TrimSpace(result), "ok") {
		return fmt.Errorf("integrity_check returned %q", result)
	}
	return nil
}

func (s *Store) CountApps() (int, error) {
	var n int
	err := s.readers.QueryRow("SELECT COUNT(*) FROM apps").Scan(&n)
	return n, err
}
func (s *Store) BackfillSize(app App) error {
	_, err := s.db.Exec("UPDATE apps SET file_size=? WHERE id=? AND ipa_path=? AND file_size=0", app.FileSize, app.ID, app.IPAPath)
	return err
}
func (s *Store) Stats() map[string]sql.DBStats {
	return map[string]sql.DBStats{"reader": s.readers.Stats(), "writer": s.db.Stats()}
}
