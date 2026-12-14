package db

import (
	"database/sql"
	"errors"
)

// PublishPackageUpdate makes the release visible only after its files are ready.
// saveAssets and discardAssets must not query the store while the transaction is open.
func (s *Store) PublishPackageUpdate(previous, updated *App, saveAssets func(*AppRelease) error, discardAssets func(int64)) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var projectID, activeReleaseID int64
	var filePath, bundleID string
	err = tx.QueryRow(`SELECT project_id, active_release_id, ipa_path, bundle_id FROM apps WHERE id = ?`,
		previous.ID).Scan(&projectID, &activeReleaseID, &filePath, &bundleID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if projectID != previous.ProjectID || activeReleaseID != previous.ActiveReleaseID ||
		filePath != previous.IPAPath || bundleID != previous.BundleID {
		return ErrPackageChanged
	}

	// Preserve packages uploaded before release history was introduced.
	if _, err := tx.Exec(`
		INSERT INTO app_releases (app_id, version, build, file_name, file_path, file_size, sha256, icon_path, release_notes, created_at)
		SELECT id, version, build, file_name, ipa_path, file_size, sha256, icon_path, release_notes, created_at
		FROM apps WHERE id = ? AND ipa_path != '' AND NOT EXISTS (
			SELECT 1 FROM app_releases WHERE app_id = apps.id
		)
	`, previous.ID); err != nil {
		return err
	}

	release := &AppRelease{
		AppID: updated.ID, Version: updated.Version, Build: updated.Build,
		FileSize: updated.FileSize, SHA256: updated.SHA256, ReleaseNotes: updated.ReleaseNotes,
	}
	if err := createRelease(tx, release); err != nil {
		return err
	}
	if err := saveAssets(release); err != nil {
		discardAssets(release.ID)
		return err
	}
	if _, err := tx.Exec(`UPDATE app_releases SET file_name = ?, file_path = ?, icon_path = ? WHERE id = ?`,
		release.FileName, release.FilePath, release.IconPath, release.ID); err != nil {
		discardAssets(release.ID)
		return err
	}
	updated.FileName = release.FileName
	updated.IPAPath = release.FilePath
	updated.ActiveReleaseID = release.ID
	if release.IconPath != "" {
		updated.IconPath = release.IconPath
	}
	if err := updateAppPackage(tx, updated); err != nil {
		discardAssets(release.ID)
		return err
	}
	return tx.Commit()
}
