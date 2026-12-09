package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
	// Account is the one its last turn ran under, AccountName its email, and
	// Behind that its machine's CLI is logged in to another one since.
	Account     string `json:"-"`
	AccountName string `json:"-"`
	Behind      bool   `json:"-"`
	// PlanID is the plan this session leads.
	PlanID int64 `json:"plan_id,omitempty"`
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
	PlanID     int64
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
		n.ProjectID, n.PlanID = t.ProjectID, 0
	case "master", "project":
		if _, err := s.Project(ctx, n.ProjectID); err != nil {
			return err
		}
		n.TaskID = ""
		if n.PlanID > 0 {
			p, err := s.Plan(ctx, n.PlanID)
			if err != nil {
				return err
			}
			if p.ProjectID != n.ProjectID || n.Role != "project" {
				return invalidf("plan %s's lead is a session of project %s", p.Ref(), p.ProjectName)
			}
		}
	case "assistant":
		n.TaskID, n.ProjectID, n.PlanID = "", "", 0
	default:
		return invalidf("role is task, master, project or assistant")
	}
	agentType := ""
	switch n.Role {
	case "task":
		t, _ := s.Task(ctx, n.TaskID)
		agentType = t.AgentType
	case "master":
		agentType = s.MasterType(ctx).Slug
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		now := s.at()
		var exists int
		_ = tx.QueryRowContext(ctx, `SELECT count(*) FROM sessions WHERE id = ?`, n.ID).Scan(&exists)
		event := "started"
		if exists > 0 {
			event = "resumed"
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO sessions(id, agent, role, task_id, project_id, server_id, pid, pane, transcript, started_at, state, state_at, agent_type, plan_id)
			VALUES(?,?,?,?,?,?,?,?,?,?, 'idle', ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET agent = excluded.agent, role = excluded.role, task_id = excluded.task_id,
				project_id = excluded.project_id, server_id = excluded.server_id, pid = excluded.pid, pane = excluded.pane,
				transcript = excluded.transcript, ended_at = NULL, end_reason = NULL, state = 'idle', state_at = excluded.state_at,
				agent_type = excluded.agent_type, plan_id = excluded.plan_id`,
			n.ID, n.Agent, n.Role, nullable(n.TaskID), nullable(n.ProjectID), s.Self, nullablePositive(n.PID), nullable(n.Pane), nullable(n.Transcript), now, now, agentType, nullablePositive(n.PlanID))
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO session_events(session_id, event, pid, pane, server_id, at) VALUES(?,?,?,?,?,?)`,
			n.ID, event, nullablePositive(n.PID), nullable(n.Pane), s.Self, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM session_attention WHERE session_id = ?`, n.ID); err != nil {
			return err
		}
		return s.change(ctx, tx, "session", n.ProjectID, n.TaskID)
	})
}

// RegisterSession is StartSession for the hooks, which claim the master role
// only for a session 'iwork master' started. A project has one master: while
// another live session holds the role, the claim registers a plain project
// session, and note says so. A claim from the master's own process (a /clear
// starts a new session in it) is the same master carrying on; a claude the
// master runs in its pane is another process, and is refused like any other.
func (s *Store) RegisterSession(ctx context.Context, n NewSession) (role, note string, err error) {
	// A plan's lead works in the project's workspace beside the master and is
	// never made it, whatever ran there before.
	if n.PlanID > 0 {
		n.Role = "project"
		if note, err = s.claimLead(ctx, &n); err != nil {
			return "", "", err
		}
		return n.Role, note, s.StartSession(ctx, n)
	}
	if n.Role == "master" || n.Role == "project" {
		n.Role = s.keptRole(ctx, n)
	}
	// A master made from the panel never had IWORK_MASTER_OF, so after a /clear
	// its process starts a session that claims nothing: it is the same master
	// carrying on all the same.
	if n.Role == "project" && n.TaskID == "" {
		if m, ok := s.lastMaster(ctx, n.ProjectID, n.ID); ok && sameAgent(m, n, s.Self) {
			n.Role = "master"
		}
	}
	if n.Role == "master" {
		if m, ok := s.LiveMaster(ctx, n.ProjectID, n.ID); ok {
			if sameAgent(m, n, s.Self) {
				if _, err := s.RetireMaster(ctx, n.ProjectID); err != nil {
					return "", "", err
				}
			} else {
				n.Role = "project"
				p, _ := s.Project(ctx, n.ProjectID)
				note = fmt.Sprintf("Project '%s' already has a master: session %s on %s. This session is a plain project session, not the master; "+
					"'iwork master --take-over %s' starts a new master in its place.", p.Name, m.ID, m.ServerName, p.Name)
			}
		}
	}
	return n.Role, note, s.StartSession(ctx, n)
}

// keptRole is the role a session in a project's workspace registers for. Its
// environment says how its process was started, which is not always what it is
// now: the panel makes and retires masters, and some run from before
// IWORK_MASTER_OF. Claude Code registers a session again each time it compacts,
// so one still running keeps its role, and the last session to be the master
// is the master again when its conversation is resumed.
func (s *Store) keptRole(ctx context.Context, n NewSession) string {
	var x Session
	var pid sql.NullInt64
	var pane, ended sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT role, server_id, pid, pane, ended_at FROM sessions
		WHERE id = ? AND project_id = ? AND task_id IS NULL`, n.ID, n.ProjectID).Scan(&x.Role, &x.ServerID, &pid, &pane, &ended)
	if err != nil {
		return n.Role
	}
	x.PID, x.Pane = int(pid.Int64), pane.String
	if !ended.Valid && sameAgent(x, n, s.Self) {
		return x.Role
	}
	if x.Role != "master" {
		return n.Role
	}
	if !ended.Valid {
		return "master"
	}
	var later int
	err = s.db.QueryRowContext(ctx, `SELECT count(*) FROM sessions WHERE project_id = ? AND role = 'master' AND task_id IS NULL AND id <> ?
		AND (ended_at IS NULL OR ended_at > ?)`, n.ProjectID, n.ID, ended.String).Scan(&later)
	if err != nil || later > 0 {
		return n.Role
	}
	return "master"
}

// sameAgent is whether a registration comes from the process the session x
// runs in: the same pid on the same machine, or, where neither has a pid, the
// same tmux pane.
func sameAgent(x Session, n NewSession, self string) bool {
	if x.ServerID != self {
		return false
	}
	if x.PID > 0 || n.PID > 0 {
		return x.PID == n.PID
	}
	return x.Pane != "" && x.Pane == n.Pane
}

// LiveMaster is the project's registered master that is still running, other
// than the session except.
func (s *Store) LiveMaster(ctx context.Context, projectID, except string) (Session, bool) {
	ss, err := s.LiveSessions(ctx, SessionFilter{ProjectID: projectID})
	if err != nil {
		return Session{}, false
	}
	for _, x := range ss {
		if x.Role == "master" && x.TaskID == "" && x.ID != except {
			return x, true
		}
	}
	return Session{}, false
}

// PromoteMaster makes a live project session the project's master, retiring
// the one there is (it carries on as a plain project session). It returns
// the sessions retired.
func (s *Store) PromoteMaster(ctx context.Context, projectID, sessionID string) ([]string, error) {
	ss, err := s.LiveSessions(ctx, SessionFilter{ProjectID: projectID})
	if err != nil {
		return nil, err
	}
	var target *Session
	for i := range ss {
		if ss[i].ID == sessionID {
			target = &ss[i]
		}
	}
	switch {
	case target == nil:
		return nil, ErrNotFound
	case target.TaskID != "":
		return nil, invalidf("a task's session cannot be its project's master")
	case target.Agent != "claude":
		return nil, invalidf("only a Claude Code session can be the master")
	case target.PlanID > 0:
		return nil, invalidf("this session leads plan p%d; it cannot be the master too", target.PlanID)
	case target.Role == "master":
		return nil, nil
	}
	retired, err := s.RetireMaster(ctx, projectID)
	if err != nil {
		return nil, err
	}
	masterType := s.MasterType(ctx).Slug
	return retired, s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET role = 'master', agent_type = ? WHERE id = ? AND ended_at IS NULL`, masterType, sessionID); err != nil {
			return err
		}
		return s.change(ctx, tx, "session", projectID, "")
	})
}

// lastMaster is the project's newest master session other than except, live
// or ended in the last quarter hour.
func (s *Store) lastMaster(ctx context.Context, projectID, except string) (Session, bool) {
	var x Session
	var pid sql.NullInt64
	var pane, ended sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT id, server_id, pid, pane, ended_at FROM sessions
		WHERE project_id = ? AND role = 'master' AND task_id IS NULL AND id <> ? ORDER BY started_at DESC LIMIT 1`, projectID, except).
		Scan(&x.ID, &x.ServerID, &pid, &pane, &ended)
	if err != nil {
		return x, false
	}
	x.PID, x.Pane = int(pid.Int64), pane.String
	if ended.Valid {
		at, err := time.Parse(time.RFC3339, ended.String)
		if err != nil || s.now().Sub(at) > 15*time.Minute {
			return x, false
		}
	}
	return x, true
}

// RetireMaster takes the role from the project's master, which carries on as
// a plain project session; nothing is stopped. It returns the sessions retired.
func (s *Store) RetireMaster(ctx context.Context, projectID string) ([]string, error) {
	var ids []string
	err := s.tx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `UPDATE sessions SET role = 'project' WHERE project_id = ? AND role = 'master' AND ended_at IS NULL RETURNING id`, projectID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil || len(ids) == 0 {
			return err
		}
		return s.change(ctx, tx, "session", projectID, "")
	})
	return ids, err
}

// nullablePositive is NULL for a pid or a row id that is not set.
func nullablePositive[T int | int64](n T) any {
	if n <= 0 {
		return nil
	}
	return n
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
		coalesce(x.pane, ''), coalesce(x.transcript, ''), x.started_at, x.state, x.state_at,
		coalesce(sa.account, ''), coalesce(nullif(ac.email, ''), sa.account, ''),
		coalesce((SELECT l.account FROM agent_logins l WHERE l.server_id = x.server_id AND l.agent = x.agent ORDER BY l.checked_at DESC LIMIT 1), ''),
		coalesce(x.plan_id, 0)
		FROM sessions x LEFT JOIN tasks t ON t.id = x.task_id LEFT JOIN projects p ON p.id = x.project_id
		LEFT JOIN session_accounts sa ON sa.id = (SELECT max(id) FROM session_accounts WHERE session_id = x.id)
		LEFT JOIN agent_accounts ac ON ac.agent = x.agent AND ac.account = sa.account
		LEFT JOIN servers sv ON sv.id = x.server_id WHERE `+strings.Join(where, " AND ")+`
		ORDER BY x.role = 'master' DESC, t.name, x.started_at`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var x Session
		var seen, login string
		if err := rows.Scan(&x.ID, &x.Agent, &x.Role, &x.TaskID, &x.TaskName, &x.ProjectID, &x.ProjectName, &x.ServerID, &x.ServerName,
			&seen, &x.PID, &x.Pane, &x.Transcript, &x.StartedAt, &x.State, &x.StateAt, &x.Account, &x.AccountName, &login, &x.PlanID); err != nil {
			return nil, err
		}
		x.Behind = x.Account != "" && login != "" && x.Account != login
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
