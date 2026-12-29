package db

import (
	"database/sql"
	"errors"
)

var ErrProjectAppConflict = errors.New("project platform or app already linked")

type Project struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	ShareSlug string `json:"share_slug"`
}

func (app *App) DistributionSlug() string {
	if app.ProjectSlug != "" {
		return app.ProjectSlug
	}
	return app.ShareSlug
}

func (s *Store) ListProjects() ([]Project, error) {
	rows, err := s.readers.Query(`SELECT id, name, share_slug FROM projects ORDER BY name COLLATE NOCASE, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	projects := []Project{}
	for rows.Next() {
		var p Project
		if err := rows.Scan(&p.ID, &p.Name, &p.ShareSlug); err != nil {
			return nil, err
		}
		projects = append(projects, p)
	}
	return projects, rows.Err()
}

func (s *Store) GetProject(id int64) (*Project, error) {
	p := &Project{ID: id}
	err := s.readers.QueryRow(`SELECT name, share_slug FROM projects WHERE id = ?`, id).Scan(&p.Name, &p.ShareSlug)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return p, nil
}

func (s *Store) CreateProject(p *Project) error {
	res, err := s.db.Exec(`
		INSERT INTO projects(name, share_slug)
		SELECT ?, ? WHERE NOT EXISTS (
			SELECT 1 FROM apps WHERE share_slug COLLATE NOCASE = ? OR id COLLATE NOCASE = ?
			UNION ALL SELECT 1 FROM projects WHERE share_slug = ?
		)
	`, p.Name, p.ShareSlug, p.ShareSlug, p.ShareSlug, p.ShareSlug)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrLinkTaken
	}
	p.ID, err = res.LastInsertId()
	return err
}

func (s *Store) UpdateProject(p Project) error {
	res, err := s.db.Exec(`
		UPDATE projects SET name = ?, share_slug = ?
		WHERE id = ? AND NOT EXISTS (
			SELECT 1 FROM apps WHERE share_slug COLLATE NOCASE = ? OR id COLLATE NOCASE = ?
			UNION ALL SELECT 1 FROM projects WHERE share_slug = ? AND id != ?
		)
	`, p.Name, p.ShareSlug, p.ID, p.ShareSlug, p.ShareSlug, p.ShareSlug, p.ID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n > 0 {
		return err
	}
	if _, err := s.GetProject(p.ID); err != nil {
		return err
	}
	return ErrLinkTaken
}

func (s *Store) SetProjectApp(projectID int64, platform, appID string) error {
	if _, err := s.GetProject(projectID); err != nil {
		return err
	}
	if appID == "" {
		_, err := s.db.Exec(`UPDATE apps SET project_id = 0 WHERE project_id = ? AND platform = ?`, projectID, platform)
		return err
	}
	res, err := s.db.Exec(`
		UPDATE apps SET project_id = ?
		WHERE id = ? AND platform = ? AND project_id IN (0, ?)
		AND NOT EXISTS (SELECT 1 FROM apps WHERE project_id = ? AND platform = ? AND id != ?)
	`, projectID, appID, platform, projectID, projectID, platform, appID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n > 0 {
		return err
	}
	return ErrProjectAppConflict
}

func (s *Store) GetAppByDistributionSlug(platform, slug string) (*App, error) {
	a, err := scanApp(s.readers.QueryRow(`
		SELECT `+appSelectCols+` FROM apps
		WHERE platform = ? AND (share_slug = ? OR project_id = (
			SELECT id FROM projects WHERE share_slug COLLATE BINARY = ?
		))
	`, platform, slug, slug).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func (s *Store) GetProjectAppBySlug(platform, slug string) (*App, error) {
	a, err := scanApp(s.readers.QueryRow(`
		SELECT `+appSelectCols+` FROM apps
		WHERE platform = ? AND project_id = (SELECT id FROM projects WHERE share_slug COLLATE BINARY = ?)
	`, platform, slug).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}
