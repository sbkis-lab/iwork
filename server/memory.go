package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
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
	// active, revoked or superseded; only active entries are shown to agents.
	Status       string `json:"status"`
	StatusAt     string `json:"status_at"`
	StatusReason string `json:"status_reason"`
	StatusBy     string `json:"status_by"`
	ReplacedBy   int64  `json:"replaced_by"`
	Replacement  string `json:"replacement"`
	Replaces     int64  `json:"replaces"`
	PlanID       int64  `json:"plan_id,omitempty"`
}

// Ref is how agents name an entry: d123.
func (e LogEntry) Ref() string { return "d" + strconv.FormatInt(e.ID, 10) }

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
	// In the work queue since; empty when not queued.
	QueuedAt             string `json:"queued_at"`
	AssignedTaskID       string `json:"assigned_task_id"`
	AssignedTaskName     string `json:"assigned_task"`
	AssignedAt           string `json:"assigned_at"`
	AssignedSession      string `json:"assigned_session"` // the session that took it; empty when the operator assigned it
	ReturnedFromTaskID   string `json:"returned_from_task_id"`
	ReturnedFromTaskName string `json:"returned_from_task"`
	// fix, improve, check or decide; empty is unsorted.
	Kind   string    `json:"kind"`
	Gate   *TodoGate `json:"gate,omitempty"`
	PlanID int64     `json:"plan_id,omitempty"`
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
		var err error
		if id, err = s.insertLog(ctx, tx, sc, kind, text); err != nil {
			return err
		}
		return s.change(ctx, tx, "log", sc.ProjectID, sc.TaskID)
	})
	if err != nil {
		return LogEntry{}, err
	}
	return s.LogEntryByID(ctx, id)
}

func (s *Store) insertLog(ctx context.Context, tx *sql.Tx, sc Scope, kind, text string) (int64, error) {
	at := s.at()
	res, err := tx.ExecContext(ctx, `INSERT INTO log_entries(project_id, task_id, session_id, server_id, kind, text, at, plan_id) VALUES(?,?,?,?,?,?,?,?)`,
		nullable(sc.ProjectID), nullable(sc.TaskID), nullable(sc.SessionID), nullable(s.Self), kind, text, at, nullablePositive(sc.PlanID))
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err == nil && kind == "shipped" && sc.TaskID != "" {
		_, err = s.linkPRsInText(ctx, tx, sc.TaskID, sc.ProjectID, text, at)
	}
	return id, err
}

func (s *Store) LogEntryByID(ctx context.Context, id int64) (LogEntry, error) {
	es, err := s.queryLog(ctx, `WHERE e.id = ?`, id)
	if err != nil {
		return LogEntry{}, err
	}
	if len(es) == 0 {
		return LogEntry{}, ErrNotFound
	}
	return es[0], nil
}

func inactiveError(e LogEntry) error {
	if e.Status == "superseded" {
		return conflictf("%s was already replaced by d%d; change that one instead", e.Ref(), e.ReplacedBy)
	}
	return conflictf("%s was already revoked on %s", e.Ref(), localStamp(e.StatusAt))
}

// RevokeLog withdraws an entry. It is kept, with why, by whom and when, but
// agents are no longer shown it. by is a session id, or "operator".
func (s *Store) RevokeLog(ctx context.Context, id int64, reason, by string) (LogEntry, error) {
	e, err := s.LogEntryByID(ctx, id)
	if err != nil {
		return LogEntry{}, err
	}
	if e.Status != "active" {
		return LogEntry{}, inactiveError(e)
	}
	if err = s.tx(ctx, func(tx *sql.Tx) error { return s.revokeLogTx(ctx, tx, e, reason, by) }); err != nil {
		return LogEntry{}, err
	}
	return s.LogEntryByID(ctx, id)
}

func (s *Store) revokeLogTx(ctx context.Context, tx *sql.Tx, e LogEntry, reason, by string) error {
	res, err := tx.ExecContext(ctx, `UPDATE log_entries SET status = 'revoked', status_at = ?, status_reason = ?, status_by = ?
		WHERE id = ? AND status = 'active'`, s.at(), nullable(oneline(reason)), nullable(by), e.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return conflictf("%s was changed meanwhile", e.Ref())
	}
	return s.change(ctx, tx, "log", e.ProjectID, e.TaskID)
}

// ReviseLog records text as a new entry of the same kind, in the same project
// and task as the one it replaces, which is kept as superseded and points at
// it. The new entry is written by sc's session; by is as for RevokeLog.
func (s *Store) ReviseLog(ctx context.Context, id int64, text, by string, sc Scope) (LogEntry, error) {
	if text = oneline(text); text == "" {
		return LogEntry{}, invalidf("nothing to log")
	}
	old, err := s.LogEntryByID(ctx, id)
	if err != nil {
		return LogEntry{}, err
	}
	if old.Status != "active" {
		return LogEntry{}, inactiveError(old)
	}
	var newID int64
	err = s.tx(ctx, func(tx *sql.Tx) error {
		var err error
		if newID, err = s.insertLog(ctx, tx, Scope{ProjectID: old.ProjectID, TaskID: old.TaskID, SessionID: sc.SessionID, PlanID: old.PlanID}, old.Kind, text); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE log_entries SET status = 'superseded', status_at = ?, status_by = ?, replaced_by = ?
			WHERE id = ? AND status = 'active'`, s.at(), nullable(by), newID, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return conflictf("%s was changed meanwhile", old.Ref())
		}
		return s.change(ctx, tx, "log", old.ProjectID, old.TaskID)
	})
	if err != nil {
		return LogEntry{}, err
	}
	return s.LogEntryByID(ctx, newID)
}

const logSelect = `SELECT e.id, coalesce(e.project_id, ''), coalesce(p.name, ''), coalesce(e.task_id, ''), coalesce(t.name, ''),
	coalesce(sv.name, ''), coalesce(e.session_id, ''), e.kind, e.text, e.at, e.status, coalesce(e.status_at, ''),
	coalesce(e.status_reason, ''), coalesce(e.status_by, ''), coalesce(e.replaced_by, 0), coalesce(r.text, ''),
	coalesce((SELECT o.id FROM log_entries o WHERE o.replaced_by = e.id LIMIT 1), 0), coalesce(e.plan_id, 0)
	FROM log_entries e LEFT JOIN projects p ON p.id = e.project_id LEFT JOIN tasks t ON t.id = e.task_id
	LEFT JOIN servers sv ON sv.id = e.server_id LEFT JOIN log_entries r ON r.id = e.replaced_by `

func (s *Store) queryLog(ctx context.Context, where string, args ...any) ([]LogEntry, error) {
	rows, err := s.db.QueryContext(ctx, logSelect+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LogEntry
	for rows.Next() {
		var e LogEntry
		if err := rows.Scan(&e.ID, &e.ProjectID, &e.ProjectName, &e.TaskID, &e.TaskName, &e.ServerName, &e.SessionID, &e.Kind, &e.Text, &e.At,
			&e.Status, &e.StatusAt, &e.StatusReason, &e.StatusBy, &e.ReplacedBy, &e.Replacement, &e.Replaces, &e.PlanID); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

type LogFilter struct {
	ProjectID string
	TaskID    string
	Kind      string
	Query     string
	Limit     int
	Before    int64
	Asc       bool
	// Empty means active entries only, what agents see; "all" adds revoked and
	// superseded ones; any one status picks just those.
	Status string
	PlanID int64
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
	if f.PlanID > 0 {
		where = append(where, "e.plan_id = ?")
		args = append(args, f.PlanID)
	}
	if f.Query != "" {
		where = append(where, "instr(lower(e.text), lower(?)) > 0")
		args = append(args, f.Query)
	}
	if f.Before > 0 {
		where = append(where, "e.id < ?")
		args = append(args, f.Before)
	}
	switch f.Status {
	case "":
		where = append(where, "e.status = 'active'")
	case "all":
	case "active", "revoked", "superseded":
		where = append(where, "e.status = ?")
		args = append(args, f.Status)
	default:
		return nil, invalidf("status is active, revoked, superseded or all")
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
	return s.CreateTodo(ctx, sc, NewTodo{Text: text})
}

func (s *Store) CreateTodo(ctx context.Context, sc Scope, n NewTodo) (Todo, error) {
	if err := sc.valid(); err != nil {
		return Todo{}, err
	}
	text := oneline(n.Text)
	if text == "" {
		return Todo{}, invalidf("nothing to capture")
	}
	kind, err := todoKind(n.Kind)
	if err != nil {
		return Todo{}, err
	}
	var gate TodoGate
	if after := oneline(n.After); after != "" {
		if gate, err = s.gateFor(ctx, after, n.GateRepo); err != nil {
			return Todo{}, err
		}
	}
	var id int64
	err = s.tx(ctx, func(tx *sql.Tx) error {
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
		res, err := tx.ExecContext(ctx, `INSERT INTO todos(handle, project_id, task_id, session_id, server_id, text, supersedes, created_at,
			kind, gate_kind, gate_repo, gate_number, gate_date, gate_text, plan_id) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			handle, nullable(sc.ProjectID), nullable(sc.TaskID), nullable(sc.SessionID), nullable(s.Self), text, supersedes, s.at(),
			nullable(kind), nullable(gate.Kind), nullable(gate.Repo), gate.number(), nullable(gate.Date), nullable(gate.Text), nullablePositive(sc.PlanID))
		if err != nil {
			return err
		}
		id, _ = res.LastInsertId()
		return s.change(ctx, tx, "todo", sc.ProjectID, sc.TaskID)
	})
	if err != nil {
		return Todo{}, err
	}
	// A gate that is open already (a PR merged, a date passed) opens at once.
	if gate.Kind != "" {
		if _, err := s.OpenDueGates(ctx); err != nil {
			return Todo{}, err
		}
	}
	return s.TodoByID(ctx, id)
}

const todoSelect = `SELECT d.id, d.handle, coalesce(d.project_id, ''), coalesce(p.name, ''), coalesce(d.task_id, ''), coalesce(t.name, ''),
	coalesce(sv.name, ''), d.text, d.status, coalesce(old.handle, ''), d.created_at, coalesce(d.closed_at, ''), coalesce(ct.name, ''),
	coalesce(d.queued_at, ''), coalesce(d.assigned_task_id, ''), coalesce(ast.name, ''), coalesce(d.assigned_at, ''),
	coalesce(d.assigned_session, ''), coalesce(d.returned_from_task_id, ''), coalesce(rft.name, ''), coalesce(d.kind, ''), coalesce(d.gate_kind, ''), coalesce(d.gate_repo, ''),
	coalesce(d.gate_number, 0), coalesce(d.gate_date, ''), coalesce(d.gate_text, ''), coalesce(d.gate_opened_at, ''), coalesce(d.gate_opened_by, ''),
	coalesce(d.plan_id, 0)
	FROM todos d LEFT JOIN projects p ON p.id = d.project_id LEFT JOIN tasks t ON t.id = d.task_id
	LEFT JOIN servers sv ON sv.id = d.server_id LEFT JOIN todos old ON old.id = d.supersedes
	LEFT JOIN tasks ct ON ct.id = d.closed_by_task LEFT JOIN tasks ast ON ast.id = d.assigned_task_id
	LEFT JOIN tasks rft ON rft.id = d.returned_from_task_id `

func (s *Store) queryTodos(ctx context.Context, where string, args ...any) ([]Todo, error) {
	rows, err := s.db.QueryContext(ctx, todoSelect+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Todo
	for rows.Next() {
		var d Todo
		var g TodoGate
		if err := rows.Scan(&d.ID, &d.Handle, &d.ProjectID, &d.ProjectName, &d.TaskID, &d.TaskName, &d.ServerName, &d.Text, &d.Status,
			&d.Supersedes, &d.CreatedAt, &d.ClosedAt, &d.ClosedBy, &d.QueuedAt, &d.AssignedTaskID, &d.AssignedTaskName, &d.AssignedAt,
			&d.AssignedSession, &d.ReturnedFromTaskID, &d.ReturnedFromTaskName, &d.Kind, &g.Kind, &g.Repo, &g.Number, &g.Date, &g.Text, &g.OpenedAt, &g.OpenedBy, &d.PlanID); err != nil {
			return nil, err
		}
		if g.Kind != "" {
			d.Gate = &g
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

type TodoFilter struct {
	ProjectID      string
	TaskID         string
	AssignedTaskID string
	Status         string
	Query          string
	// A kind, or "unsorted" for those without one.
	Kind string
	Asc  bool
	// With TaskID: those assigned to that task as well as its own.
	OrAssigned bool
	// With no Status: the open ones and those closed since then (RFC 3339).
	ClosedSince string
	PlanID      int64
}

func (s *Store) Todos(ctx context.Context, f TodoFilter) ([]Todo, error) {
	where := []string{"1 = 1"}
	var args []any
	if f.ProjectID != "" {
		where = append(where, "d.project_id = ?")
		args = append(args, f.ProjectID)
	}
	if f.TaskID != "" && f.OrAssigned {
		where = append(where, "(d.task_id = ? OR d.assigned_task_id = ?)")
		args = append(args, f.TaskID, f.TaskID)
	} else if f.TaskID != "" {
		where = append(where, "d.task_id = ?")
		args = append(args, f.TaskID)
	}
	if f.AssignedTaskID != "" {
		where = append(where, "d.assigned_task_id = ?")
		args = append(args, f.AssignedTaskID)
	}
	switch f.Status {
	case "open", "done", "dropped":
		where = append(where, "d.status = ?")
		args = append(args, f.Status)
	case "closed":
		where = append(where, "d.status != 'open'")
	case "":
		if f.ClosedSince != "" {
			where = append(where, "(d.status = 'open' OR d.closed_at >= ?)")
			args = append(args, f.ClosedSince)
		}
	}
	if f.Query != "" {
		where = append(where, "instr(lower(d.text), lower(?)) > 0")
		args = append(args, f.Query)
	}
	if f.PlanID > 0 {
		where = append(where, "d.plan_id = ?")
		args = append(args, f.PlanID)
	}
	switch f.Kind {
	case "":
	case "unsorted":
		where = append(where, "d.kind IS NULL")
	default:
		where = append(where, "d.kind = ?")
		args = append(args, f.Kind)
	}
	order := " ORDER BY d.id DESC"
	if f.Asc {
		order = " ORDER BY d.id ASC"
	}
	return s.queryTodos(ctx, "WHERE "+strings.Join(where, " AND ")+order, args...)
}

// SetTodoStatus closes (or reopens) a todo by handle (see ResolveTodo).
func (s *Store) SetTodoStatus(ctx context.Context, sc Scope, handle, status string, nth int) (Todo, error) {
	switch status {
	case "open", "done", "dropped":
	default:
		return Todo{}, invalidf("status is open, done or dropped")
	}
	target, err := s.ResolveTodo(ctx, sc, handle, nth)
	if err != nil {
		return Todo{}, err
	}
	return s.setTodoStatus(ctx, target, status, sc.SessionID, sc.TaskID)
}

// todoLookupWhere is where a handle an agent gives is looked for: its scope's
// todos, and those assigned to its task, which may come from any project.
func todoLookupWhere(sc Scope) (string, []any) {
	where, args := todoScopeWhere(sc)
	if sc.TaskID == "" {
		return where, args
	}
	return "((" + where + ") OR d.assigned_task_id = ?)", append(args, sc.TaskID)
}

// ResolveTodo finds a todo by handle: an exact handle first, then handles it
// is a prefix of; several matches need nth (1-based), in the order they were
// captured.
func (s *Store) ResolveTodo(ctx context.Context, sc Scope, handle string, nth int) (Todo, error) {
	if err := sc.valid(); err != nil {
		return Todo{}, err
	}
	handle = strings.ToLower(strings.TrimSpace(handle))
	if !handleRe.MatchString(handle) {
		return Todo{}, invalidf("'%s' is not a todo id (expected something like t1a2f9c04)", handle)
	}
	scope, args := todoLookupWhere(sc)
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
	return target, nil
}

func (s *Store) TodoByID(ctx context.Context, id int64) (Todo, error) {
	ts, err := s.queryTodos(ctx, `WHERE d.id = ?`, id)
	if err != nil {
		return Todo{}, err
	}
	if len(ts) == 0 {
		return Todo{}, ErrNotFound
	}
	return ts[0], nil
}

// setTodoStatus records who closed the todo: the session and the task it was
// closed from, either of which may be none (the panel).
func (s *Store) setTodoStatus(ctx context.Context, target Todo, status, sessionID, taskID string) (Todo, error) {
	err := s.tx(ctx, func(tx *sql.Tx) error { return s.setStatusTx(ctx, tx, target, status, sessionID, taskID) })
	if err != nil {
		return Todo{}, err
	}
	return s.TodoByID(ctx, target.ID)
}

func (s *Store) setStatusTx(ctx context.Context, tx *sql.Tx, target Todo, status, sessionID, taskID string) error {
	var closedAt, bySession, byTask any
	if status != "open" {
		closedAt, bySession, byTask = s.at(), nullable(sessionID), nullable(taskID)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE todos SET status = ?, closed_at = ?, closed_by_session = ?, closed_by_task = ? WHERE id = ?`,
		status, closedAt, bySession, byTask, target.ID); err != nil {
		return err
	}
	// A closed todo leaves the queue but keeps the task it was assigned to.
	// Reopened after that task closed, it goes back to the queue, as it
	// would have had it been open when the task closed.
	q, args := `UPDATE todos SET queued_at = NULL, returned_from_task_id = NULL WHERE id = ?`, []any{target.ID}
	if status == "open" {
		q, args = `UPDATE todos SET queued_at = ?, returned_from_task_id = assigned_task_id, assigned_task_id = NULL, assigned_at = NULL,
			assigned_session = NULL WHERE id = ? AND assigned_task_id IN (SELECT id FROM tasks WHERE status = 'closed')`, []any{s.at(), target.ID}
	}
	if _, err := tx.ExecContext(ctx, q, args...); err != nil {
		return err
	}
	return s.change(ctx, tx, "todo", target.ProjectID, target.TaskID)
}

func (s *Store) QueueTodo(ctx context.Context, sc Scope, handle string, nth int) (Todo, error) {
	t, err := s.ResolveTodo(ctx, sc, handle, nth)
	if err != nil {
		return Todo{}, err
	}
	return s.SetTodoQueued(ctx, t.ID, true)
}

func (s *Store) UnqueueTodo(ctx context.Context, sc Scope, handle string, nth int) (Todo, error) {
	t, err := s.ResolveTodo(ctx, sc, handle, nth)
	if err != nil {
		return Todo{}, err
	}
	return s.SetTodoQueued(ctx, t.ID, false)
}

// SetTodoQueued puts an open todo in the work queue or takes it out. Queuing
// one assigned to a task takes it back from that task; unqueuing ends an
// assignment too, leaving a plain open todo.
func (s *Store) SetTodoQueued(ctx context.Context, id int64, queued bool) (Todo, error) {
	t, err := s.TodoByID(ctx, id)
	if err != nil {
		return Todo{}, err
	}
	if skip, err := queueCheck(t, queued); skip || err != nil {
		return t, err
	}
	if err = s.tx(ctx, func(tx *sql.Tx) error { return s.setQueuedTx(ctx, tx, t, queued) }); err != nil {
		return Todo{}, err
	}
	return s.TodoByID(ctx, id)
}

// queueCheck says whether queuing or unqueuing t is refused, or has nothing to
// do (skip).
func queueCheck(t Todo, queued bool) (skip bool, err error) {
	switch {
	case t.Status != "open" && queued:
		return false, invalidf("%s is %s; only an open todo can be queued", t.Handle, t.Status)
	case t.Status != "open":
		return true, nil
	case queued && t.Waiting():
		return false, waitingError(t, "queued")
	}
	return false, nil
}

func (s *Store) setQueuedTx(ctx context.Context, tx *sql.Tx, t Todo, queued bool) error {
	var q string
	var args []any
	switch {
	case queued && t.AssignedTaskID != "":
		q, args = `UPDATE todos SET queued_at = ?, returned_from_task_id = assigned_task_id, assigned_task_id = NULL, assigned_at = NULL,
			assigned_session = NULL WHERE id = ?`, []any{s.at(), t.ID}
	case queued:
		q, args = `UPDATE todos SET queued_at = coalesce(queued_at, ?) WHERE id = ?`, []any{s.at(), t.ID}
	default:
		q, args = `UPDATE todos SET queued_at = NULL, assigned_task_id = NULL, assigned_at = NULL, assigned_session = NULL,
			returned_from_task_id = NULL WHERE id = ?`, []any{t.ID}
	}
	if _, err := tx.ExecContext(ctx, q, args...); err != nil {
		return err
	}
	return s.change(ctx, tx, "todo", t.ProjectID, t.TaskID)
}

type QueueFilter struct {
	ProjectID string
	// A task outside any project: its own todos.
	TaskID string
	// Also the open todos assigned to a task, after the queued ones.
	WithAssigned bool
}

// Queue is the work queue: open todos waiting for a task, oldest first.
func (s *Store) Queue(ctx context.Context, f QueueFilter) ([]Todo, error) {
	where := []string{"d.status = 'open'", "d.queued_at IS NOT NULL"}
	var args []any
	if f.WithAssigned {
		where[1] = "(d.queued_at IS NOT NULL OR d.assigned_task_id IS NOT NULL)"
	}
	switch {
	case f.ProjectID != "":
		where = append(where, "d.project_id = ?")
		args = append(args, f.ProjectID)
	case f.TaskID != "":
		where = append(where, "d.task_id = ? AND d.project_id IS NULL")
		args = append(args, f.TaskID)
	}
	return s.queryTodos(ctx, "WHERE "+strings.Join(where, " AND ")+
		" ORDER BY d.assigned_task_id IS NOT NULL, coalesce(d.queued_at, d.assigned_at), d.id", args...)
}

// AssignTodos gives open todos to a live task to work through. They leave the
// queue, and go back to it if the task closes with them still open.
func (s *Store) AssignTodos(ctx context.Context, taskID string, ids []int64) ([]Todo, error) {
	if ids = uniqueIDs(ids); len(ids) == 0 {
		return nil, invalidf("name the todos to assign")
	}
	task, err := s.openTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	var todos []Todo
	for _, id := range ids {
		d, err := s.TodoByID(ctx, id)
		if err != nil {
			return nil, err
		}
		if err := assignCheck(d, "assigned"); err != nil {
			return nil, err
		}
		todos = append(todos, d)
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		now := s.at()
		for _, d := range todos {
			if err := s.assignTx(ctx, tx, task, d, "", now); err != nil {
				return err
			}
		}
		return s.change(ctx, tx, "task", task.ProjectID, task.ID)
	})
	if err != nil {
		return nil, err
	}
	out := make([]Todo, 0, len(todos))
	for _, d := range todos {
		d, err := s.TodoByID(ctx, d.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

func assignCheck(d Todo, verb string) error {
	if d.Status != "open" {
		return invalidf("%s is %s; only open todos can be %s", d.Handle, d.Status, verb)
	}
	if d.Waiting() {
		return waitingError(d, verb)
	}
	return nil
}

// assignTx gives d to task. It matches only while d is open and held by
// whoever held it when it was read, so a check made on that read still holds.
func (s *Store) assignTx(ctx context.Context, tx *sql.Tx, task Task, d Todo, sessionID, now string) error {
	res, err := tx.ExecContext(ctx, `UPDATE todos SET assigned_task_id = ?, assigned_at = ?, assigned_session = ?, queued_at = NULL, returned_from_task_id = NULL
		WHERE id = ? AND status = 'open' AND coalesce(assigned_task_id, '') = ?`, task.ID, now, nullable(sessionID), d.ID, d.AssignedTaskID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return conflictf("%s was closed or taken meanwhile", d.Handle)
	}
	return s.change(ctx, tx, "todo", d.ProjectID, d.TaskID)
}

// TakeTodos is an agent taking todos for the task it works in, as if the
// operator had assigned them, so no other agent starts on them. One another
// live task holds is refused unless steal. Each todo is reported on its own;
// one that is refused does not stop the others.
func (s *Store) TakeTodos(ctx context.Context, taskID, sessionID string, refs []string, steal bool) (BulkResult, error) {
	task, todos, res, err := s.claimTargets(ctx, taskID, refs)
	if err != nil {
		return BulkResult{}, err
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		now := s.at()
		for _, d := range todos {
			if err := assignCheck(d, "taken"); err != nil {
				res.fail(d.ID, d.Handle, err)
				continue
			}
			note := ""
			switch d.AssignedTaskID {
			case "":
			case task.ID:
				res.done(d, "already this task's")
				continue
			default:
				var status string
				if err := tx.QueryRowContext(ctx, `SELECT status FROM tasks WHERE id = ?`, d.AssignedTaskID).Scan(&status); err != nil {
					return err
				}
				if status != "closed" {
					if !steal {
						res.fail(d.ID, d.Handle, conflictf("%s is in progress in task %s; --steal takes it from there", d.Handle, d.AssignedTaskName))
						continue
					}
					note = "from task " + d.AssignedTaskName
				}
			}
			if err := s.assignTx(ctx, tx, task, d, sessionID, now); errors.Is(err, ErrConflict) {
				res.fail(d.ID, d.Handle, err)
				continue
			} else if err != nil {
				return err
			}
			res.done(d, note)
		}
		if res.Applied == 0 {
			return nil
		}
		return s.change(ctx, tx, "task", task.ProjectID, task.ID)
	})
	if err != nil {
		return BulkResult{}, err
	}
	res.summarize("taken")
	return res, nil
}

// ReleaseTodos hands todos a task holds back to the work queue, noting the
// task they come back from, as closing the task would.
func (s *Store) ReleaseTodos(ctx context.Context, taskID string, refs []string) (BulkResult, error) {
	task, todos, res, err := s.claimTargets(ctx, taskID, refs)
	if err != nil {
		return BulkResult{}, err
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		for _, d := range todos {
			switch {
			case d.AssignedTaskID != task.ID:
				res.fail(d.ID, d.Handle, invalidf("%s is not this task's to release", d.Handle))
			case d.Status != "open":
				res.fail(d.ID, d.Handle, invalidf("%s is %s", d.Handle, d.Status))
			default:
				if err := s.setQueuedTx(ctx, tx, d, true); err != nil {
					return err
				}
				res.done(d, "")
			}
		}
		if res.Applied == 0 {
			return nil
		}
		return s.change(ctx, tx, "task", task.ProjectID, task.ID)
	})
	if err != nil {
		return BulkResult{}, err
	}
	res.summarize("released")
	return res, nil
}

// claimTargets finds the todos an agent names for its task, where its own
// handles reach (see todoLookupWhere); a handle that finds none, or several,
// is a failure of its own.
func (s *Store) claimTargets(ctx context.Context, taskID string, refs []string) (Task, []Todo, BulkResult, error) {
	res := BulkResult{Failed: []BulkFailure{}}
	if len(refs) == 0 {
		return Task{}, nil, res, invalidf("name the todos")
	}
	task, err := s.openTask(ctx, taskID)
	if err != nil {
		return Task{}, nil, res, err
	}
	sc := Scope{ProjectID: task.ProjectID, TaskID: task.ID}
	seen := map[int64]bool{}
	var todos []Todo
	for _, ref := range refs {
		d, err := s.ResolveTodo(ctx, sc, ref, 0)
		var amb *AmbiguousError
		switch {
		case errors.As(err, &amb):
			res.fail(0, ref, fmt.Errorf("it matches %d todos; give more of its id", len(amb.Todos)))
		case errors.Is(err, ErrNotFound):
			res.fail(0, ref, fmt.Errorf("no such todo in %s", task.Name))
		case errors.Is(err, ErrInvalid):
			res.fail(0, ref, err)
		case err != nil:
			return Task{}, nil, res, err
		case !seen[d.ID]:
			seen[d.ID] = true
			todos = append(todos, d)
		}
	}
	return task, todos, res, nil
}
