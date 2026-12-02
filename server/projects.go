package main

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

type Project struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	CreatedOn     string `json:"created_on"`
	CreatedOnName string `json:"created_on_name"`
	CreatedAt     string `json:"created_at"`
	ArchivedAt    string `json:"archived_at,omitempty"`
}

type Workspace struct {
	ServerID   string `json:"server_id"`
	ServerName string `json:"server_name"`
	Path       string `json:"path"`
}

const projectCols = `p.id, p.name, p.created_on, coalesce(sv.name, ''), p.created_at, coalesce(p.archived_at, '')`
const projectFrom = ` FROM projects p LEFT JOIN servers sv ON sv.id = p.created_on `

func scanProject(row interface{ Scan(...any) error }) (Project, error) {
	var p Project
	err := row.Scan(&p.ID, &p.Name, &p.CreatedOn, &p.CreatedOnName, &p.CreatedAt, &p.ArchivedAt)
	return p, err
}

func (s *Store) CreateProject(ctx context.Context, name, sessionID string) (Project, error) {
	if !ValidName(name) {
		return Project{}, invalidf("invalid project name %q", name)
	}
	if _, err := s.ResolveProject(ctx, name); err == nil {
		return Project{}, ErrExists
	}
	id := newID()
	err := s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO projects(id, name, created_on, created_at, created_by) VALUES(?,?,?,?,?)`,
			id, name, s.Self, s.at(), nullable(sessionID))
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE") {
				return ErrExists
			}
			return err
		}
		if err := s.putDocTx(ctx, tx, Scope{ProjectID: id, SessionID: sessionID}, "PROJECT.md", "project", []byte(defaultProjectBrief(name))); err != nil {
			return err
		}
		return s.change(ctx, tx, "project", id, "")
	})
	if err != nil {
		return Project{}, err
	}
	return s.Project(ctx, id)
}

func defaultProjectBrief(name string) string {
	return "# " + name + "\n\n" +
		"One line on what this project is for — replace this.\n\n" +
		"## Where we are\n\n_Nothing recorded yet._\n\n" +
		"## Constraints and decisions that stick\n\n-\n"
}

func (s *Store) Project(ctx context.Context, id string) (Project, error) {
	p, err := scanProject(s.db.QueryRowContext(ctx, `SELECT `+projectCols+projectFrom+`WHERE p.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

// ResolveProject takes what a person or a marker gives: the id, the name in any
// case, or an unambiguous prefix of the id of at least six characters.
func (s *Store) ResolveProject(ctx context.Context, ref string) (Project, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return Project{}, ErrNotFound
	}
	p, err := scanProject(s.db.QueryRowContext(ctx, `SELECT `+projectCols+projectFrom+`WHERE p.id = ? OR p.name = ? COLLATE NOCASE`, ref, ref))
	if err == nil {
		return p, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return p, err
	}
	if len(ref) < 6 {
		return p, ErrNotFound
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+projectCols+projectFrom+`WHERE substr(p.id, 1, ?) = ? LIMIT 2`, len(ref), strings.ToLower(ref))
	if err != nil {
		return p, err
	}
	defer rows.Close()
	var found []Project
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return p, err
		}
		found = append(found, p)
	}
	switch len(found) {
	case 0:
		return Project{}, ErrNotFound
	case 1:
		return found[0], nil
	}
	return Project{}, conflictf("%q is the start of more than one project id", ref)
}

func (s *Store) Projects(ctx context.Context, archived bool) ([]Project, error) {
	return s.queryProjects(ctx, archived, "")
}

// LocalProjects are the ones this machine has a hand in: a master workspace
// here, or a live task whose worktrees are here. resurrect and the like act
// on these, never on another machine's.
func (s *Store) LocalProjects(ctx context.Context) ([]Project, error) {
	return s.queryProjects(ctx, false, s.Self)
}

func (s *Store) queryProjects(ctx context.Context, archived bool, server string) ([]Project, error) {
	q := `SELECT ` + projectCols + projectFrom + `WHERE 1 = 1 `
	var args []any
	if !archived {
		q += `AND p.archived_at IS NULL `
	}
	if server != "" {
		q += `AND (p.id IN (SELECT project_id FROM project_workspaces WHERE server_id = ?)
			OR p.id IN (SELECT t.project_id FROM tasks t JOIN task_locations l ON l.task_id = t.id WHERE l.server_id = ? AND l.removed_at IS NULL AND t.status = 'active')) `
		args = append(args, server, server)
	}
	rows, err := s.db.QueryContext(ctx, q+`ORDER BY p.name COLLATE NOCASE`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Project
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// DeleteProject removes the project and everything recorded in it, its tasks
// included. The CLI refuses unless the operator asked for exactly that.
func (s *Store) DeleteProject(ctx context.Context, id string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		// Rows these tasks wrote outside the project's cascade would block
		// deleting the tasks. Their own project-less rows go with them; what they
		// wrote in a project they left is that project's memory, so it stays:
		// unattributed, and documents under the path they were shown at there.
		const mine = `(SELECT id FROM tasks WHERE project_id = ?)`
		for _, q := range []string{
			`DELETE FROM log_entries WHERE project_id IS NULL AND task_id IN ` + mine,
			`DELETE FROM todos WHERE project_id IS NULL AND task_id IN ` + mine,
			`DELETE FROM documents WHERE project_id IS NULL AND task_id IN ` + mine,
			`UPDATE log_entries SET task_id = NULL WHERE task_id IN ` + mine,
			`UPDATE todos SET task_id = NULL WHERE task_id IN ` + mine,
			`UPDATE documents SET path = 'tasks/' || (SELECT name FROM tasks WHERE id = documents.task_id) || '/' || path,
				task_id = NULL WHERE task_id IN ` + mine,
			`UPDATE todos SET closed_by_task = NULL WHERE closed_by_task IN ` + mine,
		} {
			if _, err := tx.ExecContext(ctx, q, id); err != nil {
				return err
			}
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM projects WHERE id = ?`, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return s.change(ctx, tx, "project", id, "")
	})
}

func (s *Store) ArchiveProject(ctx context.Context, id string, archived bool) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		var v any
		if archived {
			v = s.at()
		}
		if _, err := tx.ExecContext(ctx, `UPDATE projects SET archived_at = ? WHERE id = ?`, v, id); err != nil {
			return err
		}
		return s.change(ctx, tx, "project", id, "")
	})
}

// RegisterWorkspace records the folder this machine runs the project's master
// in, which is also where Claude Code files the master's memory.
func (s *Store) RegisterWorkspace(ctx context.Context, projectID, path string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO project_workspaces(project_id, server_id, path, created_at) VALUES(?,?,?,?)
			ON CONFLICT(project_id, server_id) DO UPDATE SET path = excluded.path`, projectID, s.Self, path, s.at())
		if err != nil {
			return err
		}
		return s.change(ctx, tx, "project", projectID, "")
	})
}

func (s *Store) Workspaces(ctx context.Context, projectID string) ([]Workspace, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT w.server_id, coalesce(sv.name, ''), w.path FROM project_workspaces w
		LEFT JOIN servers sv ON sv.id = w.server_id WHERE w.project_id = ? ORDER BY sv.name`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Workspace
	for rows.Next() {
		var w Workspace
		if err := rows.Scan(&w.ServerID, &w.ServerName, &w.Path); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// ProjectGoal is the first line of PROJECT.md that is neither blank nor a heading.
func (s *Store) ProjectGoal(ctx context.Context, projectID string) string {
	d, err := s.Doc(ctx, Scope{ProjectID: projectID}, "PROJECT.md")
	if err != nil {
		return ""
	}
	for _, l := range strings.Split(string(d.Body), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		return l
	}
	return ""
}
