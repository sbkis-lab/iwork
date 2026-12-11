package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
)

type TaskRepo struct {
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
	Base   string `json:"base"`
}

type TaskLocation struct {
	ServerID   string `json:"server_id"`
	ServerName string `json:"server_name"`
	Path       string `json:"path"`
	Online     bool   `json:"online"`
}

type Task struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	ProjectID    string `json:"project_id"`
	ProjectName  string `json:"project_name"`
	Branch       string `json:"branch"`
	BaseTaskID   string `json:"base_task_id"`
	BaseTaskName string `json:"base_task_name"`
	BaseRef      string `json:"base_ref"`
	Status       string `json:"status"`
	CloseReason  string `json:"close_reason"`
	// CloseNote says what closing left behind; ClosedBy who closed it.
	CloseNote     string        `json:"close_note,omitempty"`
	ClosedBy      string        `json:"closed_by,omitempty"`
	CreatedOn     string        `json:"created_on"`
	CreatedOnName string        `json:"created_on_name"`
	CreatedAt     string        `json:"created_at"`
	ClosedAt      string        `json:"closed_at"`
	Repos         []TaskRepo    `json:"repos"`
	Location      *TaskLocation `json:"location"`
	// Template and AgentType are the task template and executor type it
	// started with; empty for a task from before them.
	Template  string `json:"template"`
	AgentType string `json:"agent_type"`
}

// Base is what the task was stacked on, for display: a task's name, or a ref.
func (t Task) Base() string {
	if t.BaseTaskName != "" {
		return t.BaseTaskName
	}
	return t.BaseRef
}

const taskCols = `t.id, t.name, coalesce(t.project_id, ''), coalesce(p.name, ''), t.branch, coalesce(t.base_task_id, ''),
	coalesce(bt.name, ''), t.base_ref, t.status, coalesce(t.close_reason, ''), t.created_on, coalesce(sv.name, ''),
	t.created_at, coalesce(t.closed_at, ''), t.template, t.agent_type, t.close_note, t.closed_by`
const taskFrom = ` FROM tasks t LEFT JOIN projects p ON p.id = t.project_id LEFT JOIN tasks bt ON bt.id = t.base_task_id
	LEFT JOIN servers sv ON sv.id = t.created_on `

func scanTask(row interface{ Scan(...any) error }) (Task, error) {
	var t Task
	err := row.Scan(&t.ID, &t.Name, &t.ProjectID, &t.ProjectName, &t.Branch, &t.BaseTaskID, &t.BaseTaskName, &t.BaseRef,
		&t.Status, &t.CloseReason, &t.CreatedOn, &t.CreatedOnName, &t.CreatedAt, &t.ClosedAt, &t.Template, &t.AgentType, &t.CloseNote, &t.ClosedBy)
	return t, err
}

func (s *Store) queryTasks(ctx context.Context, where string, args ...any) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+taskCols+taskFrom+where, args...)
	if err != nil {
		return nil, err
	}
	var out []Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if err := s.fillTask(ctx, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) fillTask(ctx context.Context, t *Task) error {
	rows, err := s.db.QueryContext(ctx, `SELECT repo, branch, base FROM task_repos WHERE task_id = ? AND removed_at IS NULL ORDER BY repo`, t.ID)
	if err != nil {
		return err
	}
	t.Repos = nil
	for rows.Next() {
		var r TaskRepo
		if err := rows.Scan(&r.Repo, &r.Branch, &r.Base); err != nil {
			rows.Close()
			return err
		}
		t.Repos = append(t.Repos, r)
	}
	rows.Close()
	var loc TaskLocation
	var seen string
	err = s.db.QueryRowContext(ctx, `SELECT l.server_id, coalesce(sv.name, ''), l.path, coalesce(sv.last_seen_at, '') FROM task_locations l
		LEFT JOIN servers sv ON sv.id = l.server_id WHERE l.task_id = ? AND l.removed_at IS NULL`, t.ID).Scan(&loc.ServerID, &loc.ServerName, &loc.Path, &seen)
	switch {
	case err == nil:
		loc.Online = s.serverOnline(loc.ServerID, seen)
		t.Location = &loc
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	return nil
}

func (s *Store) Task(ctx context.Context, id string) (Task, error) {
	ts, err := s.queryTasks(ctx, `WHERE t.id = ?`, id)
	if err != nil {
		return Task{}, err
	}
	if len(ts) == 0 {
		return Task{}, ErrNotFound
	}
	return ts[0], nil
}

// ResolveTask takes an id, a live task's name, an id prefix of six or more
// characters, or failing those the most recent closed task of that name.
func (s *Store) ResolveTask(ctx context.Context, ref string) (Task, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return Task{}, ErrNotFound
	}
	for _, q := range []struct {
		where string
		args  []any
	}{
		{`WHERE t.id = ?`, []any{ref}},
		{`WHERE t.name = ? AND t.status = 'active'`, []any{ref}},
	} {
		ts, err := s.queryTasks(ctx, q.where, q.args...)
		if err != nil {
			return Task{}, err
		}
		if len(ts) == 1 {
			return ts[0], nil
		}
	}
	if len(ref) >= 6 {
		ts, err := s.queryTasks(ctx, `WHERE substr(t.id, 1, ?) = ? LIMIT 2`, len(ref), strings.ToLower(ref))
		if err != nil {
			return Task{}, err
		}
		if len(ts) > 1 {
			return Task{}, conflictf("%q is the start of more than one task id", ref)
		}
		if len(ts) == 1 {
			return ts[0], nil
		}
	}
	ts, err := s.queryTasks(ctx, `WHERE t.name = ? ORDER BY t.created_at DESC LIMIT 1`, ref)
	if err != nil {
		return Task{}, err
	}
	if len(ts) == 0 {
		return Task{}, ErrNotFound
	}
	return ts[0], nil
}

// TaskInProject is the task a name means within a project: the live one, else
// the most recently created.
func (s *Store) TaskInProject(ctx context.Context, projectID, name string) (Task, error) {
	ts, err := s.queryTasks(ctx, `WHERE t.name = ? AND t.project_id = ? ORDER BY t.status = 'active' DESC, t.created_at DESC, t.id DESC LIMIT 1`, name, projectID)
	if err != nil {
		return Task{}, err
	}
	if len(ts) == 0 {
		return Task{}, ErrNotFound
	}
	return ts[0], nil
}

type TaskFilter struct {
	ProjectID string
	Status    string
	ServerID  string
	NoProject bool
}

func (s *Store) Tasks(ctx context.Context, f TaskFilter) ([]Task, error) {
	where := []string{"1 = 1"}
	var args []any
	if f.ProjectID != "" {
		where = append(where, "t.project_id = ?")
		args = append(args, f.ProjectID)
	}
	if f.NoProject {
		where = append(where, "t.project_id IS NULL")
	}
	if f.Status != "" {
		where = append(where, "t.status = ?")
		args = append(args, f.Status)
	}
	if f.ServerID != "" {
		where = append(where, "t.id IN (SELECT task_id FROM task_locations WHERE server_id = ? AND removed_at IS NULL)")
		args = append(args, f.ServerID)
	}
	return s.queryTasks(ctx, "WHERE "+strings.Join(where, " AND ")+" ORDER BY t.created_at DESC", args...)
}

type NewTask struct {
	Name       string
	ProjectID  string
	Branch     string
	BaseTaskID string
	BaseRef    string
	Repos      []TaskRepo
	Path       string
	SessionID  string
	Template   string
	AgentType  string
}

func (s *Store) taskEvent(ctx context.Context, q execQuerier, taskID, projectID, event, sessionID string, detail map[string]any) error {
	b, _ := json.Marshal(detail)
	if detail == nil {
		b = []byte("{}")
	}
	_, err := q.ExecContext(ctx, `INSERT INTO task_events(task_id, project_id, event, detail, session_id, server_id, at) VALUES(?,?,?,?,?,?,?)`,
		taskID, nullable(projectID), event, string(b), nullable(sessionID), nullable(s.Self), s.at())
	return err
}

// CreateTask is the row 'iwork <branch> -r ...' makes: from here on the task
// is addressed by its id, which its marker file and its agent carry.
func (s *Store) CreateTask(ctx context.Context, n NewTask) (Task, error) {
	if !ValidName(n.Name) {
		return Task{}, invalidf("invalid task name %q", n.Name)
	}
	if n.Branch == "" {
		return Task{}, invalidf("a task needs a branch")
	}
	if live, err := s.queryTasks(ctx, `WHERE t.name = ? AND t.status = 'active'`, n.Name); err != nil {
		return Task{}, err
	} else if len(live) > 0 {
		where := ""
		if l := live[0].Location; l != nil {
			where = " on " + l.ServerName
		}
		return Task{}, conflictf("a live task named %q already exists%s", n.Name, where)
	}
	if n.Template != "" {
		tt, err := s.TaskTemplate(ctx, n.Template)
		if err != nil {
			return Task{}, invalidf("no template '%s'", n.Template)
		}
		if n.AgentType == "" {
			n.AgentType = tt.Executor
		}
	}
	base := n.BaseRef
	if n.BaseTaskID != "" {
		bt, err := s.Task(ctx, n.BaseTaskID)
		if err != nil {
			return Task{}, err
		}
		base = bt.Name
	}
	id := newID()
	err := s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO tasks(id, name, project_id, branch, base_task_id, base_ref, created_on, created_at, created_by, template, agent_type)
			VALUES(?,?,?,?,?,?,?,?,?,?,?)`, id, n.Name, nullable(n.ProjectID), n.Branch, nullable(n.BaseTaskID), n.BaseRef, s.Self, s.at(), nullable(n.SessionID),
			n.Template, n.AgentType)
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE") {
				return conflictf("a live task named %q already exists", n.Name)
			}
			return err
		}
		for _, r := range n.Repos {
			if err := s.addRepoTx(ctx, tx, id, r); err != nil {
				return err
			}
		}
		if n.Path != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO task_locations(task_id, server_id, path, created_at) VALUES(?,?,?,?)`, id, s.Self, n.Path, s.at()); err != nil {
				return err
			}
		}
		detail := map[string]any{"repos": repoNames(n.Repos), "branch": n.Branch, "base": base, "path": n.Path}
		if n.Template != "" {
			detail["template"], detail["agent_type"] = n.Template, n.AgentType
		}
		if err := s.taskEvent(ctx, tx, id, n.ProjectID, "created", n.SessionID, detail); err != nil {
			return err
		}
		return s.change(ctx, tx, "task", n.ProjectID, id)
	})
	if err != nil {
		return Task{}, err
	}
	return s.Task(ctx, id)
}

func repoNames(rs []TaskRepo) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.Repo)
	}
	sort.Strings(out)
	return out
}

func (s *Store) addRepoTx(ctx context.Context, tx *sql.Tx, taskID string, r TaskRepo) error {
	if !ValidName(r.Repo) {
		return invalidf("invalid repo name %q", r.Repo)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO task_repos(task_id, repo, branch, base, added_at) VALUES(?,?,?,?,?)
		ON CONFLICT(task_id, repo) DO UPDATE SET branch = excluded.branch, base = excluded.base, removed_at = NULL`,
		taskID, r.Repo, r.Branch, r.Base, s.at())
	if err != nil {
		return err
	}
	return s.recordBranch(ctx, tx, taskID, r.Repo, r.Branch, r.Repo, "cli", s.at())
}

func (s *Store) AddRepos(ctx context.Context, taskID string, repos []TaskRepo, sessionID string) error {
	t, err := s.openTask(ctx, taskID)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, r := range repos {
			if err := s.addRepoTx(ctx, tx, taskID, r); err != nil {
				return err
			}
		}
		if err := s.taskEvent(ctx, tx, taskID, t.ProjectID, "repo_added", sessionID, map[string]any{"repos": repoNames(repos)}); err != nil {
			return err
		}
		return s.change(ctx, tx, "task", t.ProjectID, taskID)
	})
}

func (s *Store) RemoveRepos(ctx context.Context, taskID string, repos []string, sessionID string) error {
	t, err := s.openTask(ctx, taskID)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, r := range repos {
			if _, err := tx.ExecContext(ctx, `UPDATE task_repos SET removed_at = ? WHERE task_id = ? AND repo = ? AND removed_at IS NULL`, s.at(), taskID, r); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE task_branches SET current = 0, last_seen = ? WHERE task_id = ? AND repo = ? AND current = 1`,
				s.at(), taskID, canonRepo(r)); err != nil {
				return err
			}
		}
		sort.Strings(repos)
		if err := s.taskEvent(ctx, tx, taskID, t.ProjectID, "repo_removed", sessionID, map[string]any{"repos": repos}); err != nil {
			return err
		}
		return s.change(ctx, tx, "task", t.ProjectID, taskID)
	})
}

// openTask is a task that may still be changed: a closed one is history.
func (s *Store) openTask(ctx context.Context, taskID string) (Task, error) {
	t, err := s.Task(ctx, taskID)
	if err == nil && t.Status == "closed" {
		return t, invalidf("task %q is closed", t.Name)
	}
	return t, err
}

func (s *Store) AttachTask(ctx context.Context, taskID, projectID, sessionID string) error {
	t, err := s.openTask(ctx, taskID)
	if err != nil {
		return err
	}
	if t.ProjectID == projectID {
		return nil
	}
	if t.ProjectID != "" {
		return conflictf("task %q is already in project %q; a task belongs to one project", t.Name, t.ProjectName)
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE tasks SET project_id = ? WHERE id = ? AND project_id IS NULL`, projectID, taskID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return conflictf("task %q joined another project meanwhile; a task belongs to one project", t.Name)
		}
		// What the task recorded before it joined comes with it.
		for _, q := range []string{`UPDATE log_entries SET project_id = ? WHERE task_id = ? AND project_id IS NULL`,
			`UPDATE todos SET project_id = ? WHERE task_id = ? AND project_id IS NULL`,
			`UPDATE documents SET project_id = ? WHERE task_id = ? AND project_id IS NULL`,
			`UPDATE sessions SET project_id = ? WHERE task_id = ?`} {
			if _, err := tx.ExecContext(ctx, q, projectID, taskID); err != nil {
				return err
			}
		}
		if err := s.taskEvent(ctx, tx, taskID, projectID, "attached", sessionID, map[string]any{"repos": repoNames(t.Repos), "branch": t.Branch, "base": t.Base()}); err != nil {
			return err
		}
		return s.change(ctx, tx, "task", projectID, taskID)
	})
}

// DetachTask takes a task out of its project. What it recorded while in the
// project stays with the project: other tasks may depend on those decisions.
// Its documents stay keyed by the task: it keeps them, and the project shows them.
func (s *Store) DetachTask(ctx context.Context, taskID, sessionID string) error {
	t, err := s.Task(ctx, taskID)
	if err != nil {
		return err
	}
	if t.ProjectID == "" {
		return invalidf("task %q is not in a project", t.Name)
	}
	if m, ok := s.PromotedMaster(ctx, t); ok {
		return conflictf("task %q runs the master of project %s (session %s), which was its agent; retire the master or move it out of the task first", t.Name, m.ProjectName, m.ID)
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET project_id = NULL WHERE id = ?`, taskID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET project_id = NULL WHERE task_id = ?`, taskID); err != nil {
			return err
		}
		if err := s.taskEvent(ctx, tx, taskID, t.ProjectID, "detached", sessionID, nil); err != nil {
			return err
		}
		return s.change(ctx, tx, "task", t.ProjectID, taskID)
	})
}

func (s *Store) CloseTask(ctx context.Context, taskID, reason, sessionID string) error {
	return s.closeTask(ctx, taskID, reason, sessionID, "", "")
}

// ArchiveTask closes a task as archived: out of sight and out of resurrect,
// its memory kept, restorable. note says what was left on disk.
func (s *Store) ArchiveTask(ctx context.Context, taskID, sessionID, note, by string) error {
	return s.closeTask(ctx, taskID, "archived", sessionID, note, by)
}

// RestoreTask brings an archived task back to the active ones; its worktrees
// are the CLI's to recreate.
func (s *Store) RestoreTask(ctx context.Context, taskID, sessionID string) (Task, error) {
	t, err := s.Task(ctx, taskID)
	if err != nil {
		return t, err
	}
	if t.Status != "closed" || t.CloseReason != "archived" {
		return t, invalidf("task '%s' is not archived", t.Name)
	}
	var clash int
	_ = s.db.QueryRowContext(ctx, `SELECT count(*) FROM tasks WHERE name = ? AND status = 'active'`, t.Name).Scan(&clash)
	if clash > 0 {
		return t, invalidf("another active task is named '%s'; archive or rename it first", t.Name)
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET status = 'active', close_reason = NULL, closed_at = NULL, close_note = '', closed_by = '' WHERE id = ?`, taskID); err != nil {
			return err
		}
		if err := s.taskEvent(ctx, tx, taskID, t.ProjectID, "reopened", sessionID, map[string]any{"from": "archived"}); err != nil {
			return err
		}
		return s.change(ctx, tx, "task", t.ProjectID, taskID)
	})
	if err != nil {
		return t, err
	}
	return s.Task(ctx, taskID)
}

func (s *Store) closeTask(ctx context.Context, taskID, reason, sessionID, note, by string) error {
	switch reason {
	case "removed", "culled", "gone", "archived":
	default:
		return invalidf("invalid close reason %q", reason)
	}
	t, err := s.Task(ctx, taskID)
	if err != nil {
		return err
	}
	if t.Status == "closed" {
		return nil
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		now := s.at()
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET status = 'closed', close_reason = ?, closed_at = ?, close_note = ?, closed_by = ? WHERE id = ?`, reason, now, tidy(note, 2000), by, taskID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE task_locations SET removed_at = ? WHERE task_id = ? AND removed_at IS NULL`, now, taskID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE task_branches SET current = 0, last_seen = ? WHERE task_id = ? AND current = 1`, now, taskID); err != nil {
			return err
		}
		if err := s.taskEvent(ctx, tx, taskID, t.ProjectID, "closed", sessionID, map[string]any{"reason": reason, "note": note}); err != nil {
			return err
		}
		if err := s.requeueAssigned(ctx, tx, taskID, now); err != nil {
			return err
		}
		if _, err := s.closeQuestions(ctx, tx, "state = 'open' AND task_id = ?", []any{taskID}, questionDismissed, byTaskClose, ""); err != nil {
			return err
		}
		return s.change(ctx, tx, "task", t.ProjectID, taskID)
	})
}

// requeueAssigned puts the open todos a task was given back in the queue,
// noting which task they come back from.
func (s *Store) requeueAssigned(ctx context.Context, tx *sql.Tx, taskID, now string) error {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT coalesce(project_id, ''), coalesce(task_id, '') FROM todos
		WHERE assigned_task_id = ? AND status = 'open'`, taskID)
	if err != nil {
		return err
	}
	var scopes []Scope
	for rows.Next() {
		var sc Scope
		if err := rows.Scan(&sc.ProjectID, &sc.TaskID); err != nil {
			rows.Close()
			return err
		}
		scopes = append(scopes, sc)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(scopes) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE todos SET queued_at = ?, returned_from_task_id = assigned_task_id, assigned_task_id = NULL, assigned_at = NULL,
		assigned_session = NULL WHERE assigned_task_id = ? AND status = 'open'`, now, taskID); err != nil {
		return err
	}
	for _, sc := range scopes {
		if err := s.change(ctx, tx, "todo", sc.ProjectID, sc.TaskID); err != nil {
			return err
		}
	}
	return nil
}

// MoveTask records that the task's worktrees now live on this server, at path.
func (s *Store) MoveTask(ctx context.Context, taskID, path, sessionID string) error {
	t, err := s.openTask(ctx, taskID)
	if err != nil {
		return err
	}
	if l := t.Location; l != nil && l.ServerID == s.Self && l.Path == path {
		return nil
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		now := s.at()
		if _, err := tx.ExecContext(ctx, `UPDATE task_locations SET removed_at = ? WHERE task_id = ? AND removed_at IS NULL`, now, taskID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO task_locations(task_id, server_id, path, created_at) VALUES(?,?,?,?)`, taskID, s.Self, path, now); err != nil {
			return err
		}
		if err := s.taskEvent(ctx, tx, taskID, t.ProjectID, "moved", sessionID, map[string]any{"path": path}); err != nil {
			return err
		}
		return s.change(ctx, tx, "task", t.ProjectID, taskID)
	})
}

type TaskEvent struct {
	ID         int64          `json:"id"`
	TaskID     string         `json:"task_id"`
	TaskName   string         `json:"task_name"`
	ProjectID  string         `json:"project_id"`
	Event      string         `json:"event"`
	Detail     map[string]any `json:"detail"`
	ServerName string         `json:"server_name"`
	At         string         `json:"at"`
}

func (s *Store) TaskEvents(ctx context.Context, taskID, projectID string) ([]TaskEvent, error) {
	where, arg := `e.task_id = ?`, taskID
	if taskID == "" {
		where, arg = `e.project_id = ?`, projectID
	}
	rows, err := s.db.QueryContext(ctx, `SELECT e.id, e.task_id, t.name, coalesce(e.project_id, ''), e.event, e.detail, coalesce(sv.name, ''), e.at
		FROM task_events e JOIN tasks t ON t.id = e.task_id LEFT JOIN servers sv ON sv.id = e.server_id WHERE `+where+` ORDER BY e.id`, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TaskEvent
	for rows.Next() {
		var e TaskEvent
		var detail string
		if err := rows.Scan(&e.ID, &e.TaskID, &e.TaskName, &e.ProjectID, &e.Event, &detail, &e.ServerName, &e.At); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(detail), &e.Detail)
		out = append(out, e)
	}
	return out, rows.Err()
}
