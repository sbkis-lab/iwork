package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"regexp"
	"strings"
)

type LogEntry struct {
	ID          int64  `json:"id"`
	ProjectID   string `json:"project_id"`
	ProjectName string `json:"project"`
	TaskID      string `json:"task_id"`
	TaskName    string `json:"task"`
	ServerName  string `json:"server"`
	SessionID   string `json:"session_id"`
	Kind        string `json:"kind"`
	Text        string `json:"text"`
	At          string `json:"at"`
}

type Todo struct {
	ID          int64  `json:"id"`
	Handle      string `json:"handle"`
	ProjectID   string `json:"project_id"`
	ProjectName string `json:"project"`
	TaskID      string `json:"task_id"`
	TaskName    string `json:"task"`
	ServerName  string `json:"server"`
	Text        string `json:"text"`
	Status      string `json:"status"`
	Supersedes  string `json:"supersedes"`
	CreatedAt   string `json:"created_at"`
	ClosedAt    string `json:"closed_at"`
	ClosedBy    string `json:"closed_by"`
}

// AmbiguousError lists the todos a handle prefix matched, for --nth.
type AmbiguousError struct{ Todos []Todo }

func (e *AmbiguousError) Error() string { return "the handle matches more than one todo" }

var supersedesRe = regexp.MustCompile(`(?i)\bsupersedes (t[0-9a-f]{8})\b`)

func (s *Store) AppendLog(ctx context.Context, sc Scope, kind, text string) (LogEntry, error) {
	if err := sc.valid(); err != nil {
		return LogEntry{}, err
	}
	text, kind = oneline(text), strings.TrimSpace(kind)
	if text == "" {
		return LogEntry{}, invalidf("nothing to log")
	}
	if kind == "" {
		kind = "note"
	}
	if !logKindRe.MatchString(kind) {
		return LogEntry{}, invalidf("invalid kind %q", kind)
	}
	var id int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO log_entries(project_id, task_id, session_id, server_id, kind, text, at) VALUES(?,?,?,?,?,?,?)`,
			nullable(sc.ProjectID), nullable(sc.TaskID), nullable(sc.SessionID), nullable(s.Self), kind, text, s.at())
		if err != nil {
			return err
		}
		id, _ = res.LastInsertId()
		return s.change(ctx, tx, "log", sc.ProjectID, sc.TaskID)
	})
	if err != nil {
		return LogEntry{}, err
	}
	es, err := s.queryLog(ctx, `WHERE e.id = ?`, id)
	if err != nil || len(es) == 0 {
		return LogEntry{}, err
	}
	return es[0], nil
}

const logSelect = `SELECT e.id, coalesce(e.project_id, ''), coalesce(p.name, ''), coalesce(e.task_id, ''), coalesce(t.name, ''),
	coalesce(sv.name, ''), coalesce(e.session_id, ''), e.kind, e.text, e.at
	FROM log_entries e LEFT JOIN projects p ON p.id = e.project_id LEFT JOIN tasks t ON t.id = e.task_id
	LEFT JOIN servers sv ON sv.id = e.server_id `

func (s *Store) queryLog(ctx context.Context, where string, args ...any) ([]LogEntry, error) {
	rows, err := s.db.QueryContext(ctx, logSelect+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LogEntry
	for rows.Next() {
		var e LogEntry
		if err := rows.Scan(&e.ID, &e.ProjectID, &e.ProjectName, &e.TaskID, &e.TaskName, &e.ServerName, &e.SessionID, &e.Kind, &e.Text, &e.At); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

type LogFilter struct {
	ProjectID string
	TaskID    string
	// OnlyTask: entries written by the task, not the project's whole log.
	Kind   string
	Query  string
	Limit  int
	Before int64
	Asc    bool
}

func (s *Store) Log(ctx context.Context, f LogFilter) ([]LogEntry, error) {
	where := []string{"1 = 1"}
	var args []any
	if f.ProjectID != "" {
		where = append(where, "e.project_id = ?")
		args = append(args, f.ProjectID)
	}
	if f.TaskID != "" {
		where = append(where, "e.task_id = ?")
		args = append(args, f.TaskID)
	}
	if f.Kind != "" {
		where = append(where, "e.kind = ?")
		args = append(args, f.Kind)
	}
	if f.Query != "" {
		where = append(where, "instr(lower(e.text), lower(?)) > 0")
		args = append(args, f.Query)
	}
	if f.Before > 0 {
		where = append(where, "e.id < ?")
		args = append(args, f.Before)
	}
	order := " ORDER BY e.id DESC"
	if f.Asc {
		order = " ORDER BY e.id ASC"
	}
	q := "WHERE " + strings.Join(where, " AND ") + order
	if f.Limit > 0 {
		q += " LIMIT ?"
		args = append(args, f.Limit)
	}
	return s.queryLog(ctx, q, args...)
}

func newHandle() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return "t" + hex.EncodeToString(b[:])
}

// todoScopeWhere matches the todos a handle is looked up among: the project's,
// or for a task outside any project, the task's own.
func todoScopeWhere(sc Scope) (string, []any) {
	if sc.ProjectID != "" {
		return "d.project_id = ?", []any{sc.ProjectID}
	}
	return "d.task_id = ? AND d.project_id IS NULL", []any{sc.TaskID}
}

func (s *Store) AddTodo(ctx context.Context, sc Scope, text string) (Todo, error) {
	if err := sc.valid(); err != nil {
		return Todo{}, err
	}
	text = oneline(text)
	if text == "" {
		return Todo{}, invalidf("nothing to capture")
	}
	var id int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		scope, args := todoScopeWhere(sc)
		var handle string
		for attempt := 0; ; attempt++ {
			handle = newHandle()
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM todos d WHERE d.handle = ? AND `+scope, append([]any{handle}, args...)...).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				break
			}
			if attempt > 20 {
				return conflictf("could not find a free todo handle")
			}
		}
		var supersedes any
		if m := supersedesRe.FindStringSubmatch(text); m != nil {
			var old int64
			if tx.QueryRowContext(ctx, `SELECT d.id FROM todos d WHERE d.handle = ? AND `+scope+` ORDER BY d.id DESC LIMIT 1`,
				append([]any{strings.ToLower(m[1])}, args...)...).Scan(&old) == nil {
				supersedes = old
			}
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO todos(handle, project_id, task_id, session_id, server_id, text, supersedes, created_at) VALUES(?,?,?,?,?,?,?,?)`,
			handle, nullable(sc.ProjectID), nullable(sc.TaskID), nullable(sc.SessionID), nullable(s.Self), text, supersedes, s.at())
		if err != nil {
			return err
		}
		id, _ = res.LastInsertId()
		return s.change(ctx, tx, "todo", sc.ProjectID, sc.TaskID)
	})
	if err != nil {
		return Todo{}, err
	}
	ts, err := s.queryTodos(ctx, `WHERE d.id = ?`, id)
	if err != nil || len(ts) == 0 {
		return Todo{}, err
	}
	return ts[0], nil
}

const todoSelect = `SELECT d.id, d.handle, coalesce(d.project_id, ''), coalesce(p.name, ''), coalesce(d.task_id, ''), coalesce(t.name, ''),
	coalesce(sv.name, ''), d.text, d.status, coalesce(old.handle, ''), d.created_at, coalesce(d.closed_at, ''), coalesce(ct.name, '')
	FROM todos d LEFT JOIN projects p ON p.id = d.project_id LEFT JOIN tasks t ON t.id = d.task_id
	LEFT JOIN servers sv ON sv.id = d.server_id LEFT JOIN todos old ON old.id = d.supersedes
	LEFT JOIN tasks ct ON ct.id = d.closed_by_task `

func (s *Store) queryTodos(ctx context.Context, where string, args ...any) ([]Todo, error) {
	rows, err := s.db.QueryContext(ctx, todoSelect+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Todo
	for rows.Next() {
		var d Todo
		if err := rows.Scan(&d.ID, &d.Handle, &d.ProjectID, &d.ProjectName, &d.TaskID, &d.TaskName, &d.ServerName, &d.Text, &d.Status,
			&d.Supersedes, &d.CreatedAt, &d.ClosedAt, &d.ClosedBy); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

type TodoFilter struct {
	ProjectID string
	TaskID    string
	Status    string
	Query     string
	Asc       bool
}

func (s *Store) Todos(ctx context.Context, f TodoFilter) ([]Todo, error) {
	where := []string{"1 = 1"}
	var args []any
	if f.ProjectID != "" {
		where = append(where, "d.project_id = ?")
		args = append(args, f.ProjectID)
	}
	if f.TaskID != "" {
		where = append(where, "d.task_id = ?")
		args = append(args, f.TaskID)
	}
	switch f.Status {
	case "open", "done", "dropped":
		where = append(where, "d.status = ?")
		args = append(args, f.Status)
	case "closed":
		where = append(where, "d.status != 'open'")
	}
	if f.Query != "" {
		where = append(where, "instr(lower(d.text), lower(?)) > 0")
		args = append(args, f.Query)
	}
	order := " ORDER BY d.id DESC"
	if f.Asc {
		order = " ORDER BY d.id ASC"
	}
	return s.queryTodos(ctx, "WHERE "+strings.Join(where, " AND ")+order, args...)
}

// SetTodoStatus closes (or reopens) a todo by handle: an exact handle first,
// then handles it is a prefix of; several matches need nth (1-based), in the
// order they were captured.
func (s *Store) SetTodoStatus(ctx context.Context, sc Scope, handle, status string, nth int) (Todo, error) {
	if err := sc.valid(); err != nil {
		return Todo{}, err
	}
	handle = strings.ToLower(strings.TrimSpace(handle))
	if !handleRe.MatchString(handle) {
		return Todo{}, invalidf("'%s' is not a todo id (expected something like t1a2f9c04)", handle)
	}
	switch status {
	case "open", "done", "dropped":
	default:
		return Todo{}, invalidf("status is open, done or dropped")
	}
	scope, args := todoScopeWhere(sc)
	matches, err := s.queryTodos(ctx, `WHERE d.handle = ? AND `+scope+` ORDER BY d.id`, append([]any{handle}, args...)...)
	if err != nil {
		return Todo{}, err
	}
	if len(matches) == 0 {
		matches, err = s.queryTodos(ctx, `WHERE substr(d.handle, 1, ?) = ? AND `+scope+` ORDER BY d.id`, append([]any{len(handle), handle}, args...)...)
		if err != nil {
			return Todo{}, err
		}
	}
	var target Todo
	switch {
	case len(matches) == 0:
		return Todo{}, ErrNotFound
	case len(matches) > 1 && nth == 0:
		return Todo{}, &AmbiguousError{Todos: matches}
	case len(matches) > 1:
		if nth < 1 || nth > len(matches) {
			return Todo{}, invalidf("--nth %d is out of range (1-%d)", nth, len(matches))
		}
		target = matches[nth-1]
	case nth != 0:
		return Todo{}, invalidf("--nth only applies when an id matches more than one todo")
	default:
		target = matches[0]
	}
	return s.setTodoStatus(ctx, target, status, sc.SessionID, sc.TaskID)
}

// setTodoStatus records who closed the todo: the session and the task it was
// closed from, either of which may be none (the panel).
func (s *Store) setTodoStatus(ctx context.Context, target Todo, status, sessionID, taskID string) (Todo, error) {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var closedAt, bySession, byTask any
		if status != "open" {
			closedAt, bySession, byTask = s.at(), nullable(sessionID), nullable(taskID)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE todos SET status = ?, closed_at = ?, closed_by_session = ?, closed_by_task = ? WHERE id = ?`,
			status, closedAt, bySession, byTask, target.ID); err != nil {
			return err
		}
		return s.change(ctx, tx, "todo", target.ProjectID, target.TaskID)
	})
	if err != nil {
		return Todo{}, err
	}
	ts, err := s.queryTodos(ctx, `WHERE d.id = ?`, target.ID)
	if err != nil || len(ts) == 0 {
		return Todo{}, err
	}
	return ts[0], nil
}
