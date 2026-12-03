package main

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"syscall"
	"time"
)

type Session struct {
	ID          string `json:"session"`
	Agent       string `json:"agent"`
	Role        string `json:"role"`
	TaskID      string `json:"task_id"`
	TaskName    string `json:"task"`
	ProjectID   string `json:"project_id"`
	ProjectName string `json:"project"`
	ServerID    string `json:"server_id"`
	ServerName  string `json:"server"`
	PID         int    `json:"pid"`
	Pane        string `json:"pane"`
	Transcript  string `json:"transcript"`
	StartedAt   string `json:"started_at"`
	State       string `json:"state"`
	StateAt     string `json:"state_at"`
	// Unknown: the session's machine has stopped reporting, so whether the
	// agent is still running cannot be said from here.
	Unknown bool `json:"unknown"`
	// Effective is the state as the panel shows it (see Server.effective);
	// Background says what still runs when that is "background".
	Effective  string `json:"effective_state,omitempty"`
	Background string `json:"background,omitempty"`
	// Attn is what a session whose turn ended needs, and so whether that is
	// the operator (see attention.go); nil for one that is not between turns.
	Attn *Attention `json:"attention,omitempty"`
}

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// sessionAlive is pidAlive for a pid recorded at the session's last activity.
// After a reboot or a long while the pid can belong to some other process; that
// process started after the session last did anything, the agent never does.
func sessionAlive(pid int, lastActive string) bool {
	if !pidAlive(pid) {
		return false
	}
	at, err := time.Parse(time.RFC3339, lastActive)
	if err != nil {
		return true
	}
	start, ok := processStart(pid)
	return !ok || !start.After(at.Add(2*time.Second))
}

func (s *Store) serverOnline(id, lastSeen string) bool {
	if id == s.Self {
		return true
	}
	t, err := time.Parse(time.RFC3339, lastSeen)
	return err == nil && s.now().Sub(t) < offlineAfter
}

func (s *Store) SessionExists(ctx context.Context, id string) bool {
	var n int
	_ = s.db.QueryRowContext(ctx, `SELECT count(*) FROM sessions WHERE id = ?`, id).Scan(&n)
	return n > 0
}

type NewSession struct {
	ID         string
	Agent      string
	Role       string
	TaskID     string
	ProjectID  string
	PID        int
	Pane       string
	Transcript string
}

// StartSession registers an agent session against its task or project. The id
// is the agent's own; resuming a conversation registers it again, which
// reopens the same row.
func (s *Store) StartSession(ctx context.Context, n NewSession) error {
	if n.ID == "" {
		return invalidf("a session needs an id")
	}
	if n.Agent == "" {
		n.Agent = "claude"
	}
	switch n.Role {
	case "task":
		t, err := s.Task(ctx, n.TaskID)
		if err != nil {
			return err
		}
		n.ProjectID = t.ProjectID
	case "master":
		if _, err := s.Project(ctx, n.ProjectID); err != nil {
			return err
		}
		n.TaskID = ""
	case "assistant":
		n.TaskID, n.ProjectID = "", ""
	default:
		return invalidf("role is task, master or assistant")
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		now := s.at()
		var exists int
		_ = tx.QueryRowContext(ctx, `SELECT count(*) FROM sessions WHERE id = ?`, n.ID).Scan(&exists)
		event := "started"
		if exists > 0 {
			event = "resumed"
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO sessions(id, agent, role, task_id, project_id, server_id, pid, pane, transcript, started_at, state, state_at)
			VALUES(?,?,?,?,?,?,?,?,?,?, 'idle', ?)
			ON CONFLICT(id) DO UPDATE SET agent = excluded.agent, role = excluded.role, task_id = excluded.task_id,
				project_id = excluded.project_id, server_id = excluded.server_id, pid = excluded.pid, pane = excluded.pane,
				transcript = excluded.transcript, ended_at = NULL, end_reason = NULL, state = 'idle', state_at = excluded.state_at`,
			n.ID, n.Agent, n.Role, nullable(n.TaskID), nullable(n.ProjectID), s.Self, nullablePID(n.PID), nullable(n.Pane), nullable(n.Transcript), now, now)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO session_events(session_id, event, pid, pane, server_id, at) VALUES(?,?,?,?,?,?)`,
			n.ID, event, nullablePID(n.PID), nullable(n.Pane), s.Self, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM session_attention WHERE session_id = ?`, n.ID); err != nil {
			return err
		}
		return s.change(ctx, tx, "session", n.ProjectID, n.TaskID)
	})
}

func nullablePID(pid int) any {
	if pid <= 0 {
		return nil
	}
	return pid
}

func (s *Store) EndSession(ctx context.Context, id, reason string) error {
	var projectID, taskID sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT project_id, task_id FROM sessions WHERE id = ?`, id).Scan(&projectID, &taskID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		now := s.at()
		res, err := tx.ExecContext(ctx, `UPDATE sessions SET ended_at = ?, end_reason = ? WHERE id = ? AND ended_at IS NULL`, now, nullable(reason), id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO session_events(session_id, event, reason, server_id, at) VALUES(?, 'ended', ?, ?, ?)`, id, nullable(reason), s.Self, now); err != nil {
			return err
		}
		// Nothing will type a message that waited for a turn to end into a
		// session that is gone, and a resumed one is not the conversation it was for.
		if _, err := tx.ExecContext(ctx, `UPDATE session_messages SET state = 'failed', error = 'the session ended before its turn did, so this was never sent' WHERE session_id = ? AND state = 'queued'`, id); err != nil {
			return err
		}
		return s.change(ctx, tx, "session", projectID.String, taskID.String)
	})
}

func (s *Store) SetSessionState(ctx context.Context, id, state string) error {
	switch state {
	case "idle", "working", "waiting":
	default:
		return invalidf("state is idle, working or waiting")
	}
	var projectID, taskID sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT project_id, task_id FROM sessions WHERE id = ?`, id).Scan(&projectID, &taskID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET state = ?, state_at = ? WHERE id = ?`, state, s.at(), id); err != nil {
			return err
		}
		return s.change(ctx, tx, "session", projectID.String, taskID.String)
	})
}

type SessionFilter struct {
	ProjectID string
	TaskID    string
	ServerID  string
	// Assistant includes the sessions of the assistant on Now, which belong to
	// no task or project and are shown nowhere else.
	Assistant bool
}

// LiveSessions are the ones that started and have not ended. This server's
// own are pid-checked on the spot; another server's are taken on its word,
// and marked unknown once that server stops reporting.
func (s *Store) LiveSessions(ctx context.Context, f SessionFilter) ([]Session, error) {
	where := []string{"x.ended_at IS NULL"}
	if !f.Assistant {
		where = append(where, "x.role != 'assistant'")
	}
	var args []any
	if f.ProjectID != "" {
		where = append(where, "x.project_id = ?")
		args = append(args, f.ProjectID)
	}
	if f.TaskID != "" {
		where = append(where, "x.task_id = ?")
		args = append(args, f.TaskID)
	}
	if f.ServerID != "" {
		where = append(where, "x.server_id = ?")
		args = append(args, f.ServerID)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT x.id, x.agent, x.role, coalesce(x.task_id, ''), coalesce(t.name, ''), coalesce(x.project_id, ''),
		coalesce(p.name, ''), coalesce(x.server_id, ''), coalesce(sv.name, ''), coalesce(sv.last_seen_at, ''), coalesce(x.pid, 0),
		coalesce(x.pane, ''), coalesce(x.transcript, ''), x.started_at, x.state, x.state_at
		FROM sessions x LEFT JOIN tasks t ON t.id = x.task_id LEFT JOIN projects p ON p.id = x.project_id
		LEFT JOIN servers sv ON sv.id = x.server_id WHERE `+strings.Join(where, " AND ")+`
		ORDER BY x.role = 'master' DESC, t.name, x.started_at`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var x Session
		var seen string
		if err := rows.Scan(&x.ID, &x.Agent, &x.Role, &x.TaskID, &x.TaskName, &x.ProjectID, &x.ProjectName, &x.ServerID, &x.ServerName,
			&seen, &x.PID, &x.Pane, &x.Transcript, &x.StartedAt, &x.State, &x.StateAt); err != nil {
			return nil, err
		}
		if x.ServerID == s.Self {
			if x.PID > 0 && !sessionAlive(x.PID, x.StateAt) {
				continue
			}
		} else if !s.serverOnline(x.ServerID, seen) {
			x.Unknown = true
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// combineState is the state of a task or project with these sessions: the
// most pressing of theirs.
func combineState(ss []Session) string {
	rank := map[string]int{"waiting": 4, "working": 3, "background": 2, "idle": 1}
	state := ""
	for _, x := range ss {
		if rank[x.State] > rank[state] {
			state = x.State
		}
	}
	return state
}
