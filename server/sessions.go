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
	// PromotedFrom is the task a master was that task's agent in, and whose
	// folder it still runs in (TaskToMaster).
	PromotedFrom string `json:"promoted_from,omitempty"`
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
	// PromotedFrom is set for the master promoted from that task carrying on
	// from the task's folder (see taskMasterCarriesOn).
	PromotedFrom string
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
		if n.Role != "master" {
			n.PromotedFrom = ""
		}
		// A master resumed from its project's workspace keeps the task it was
		// promoted from; any other role drops it.
		_, err := tx.ExecContext(ctx, `INSERT INTO sessions(id, agent, role, task_id, project_id, server_id, pid, pane, transcript, started_at, state, state_at, agent_type, plan_id, promoted_from)
			VALUES(?,?,?,?,?,?,?,?,?,?, 'idle', ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET agent = excluded.agent, role = excluded.role, task_id = excluded.task_id,
				project_id = excluded.project_id, server_id = excluded.server_id, pid = excluded.pid, pane = excluded.pane,
				transcript = excluded.transcript, ended_at = NULL, end_reason = NULL, state = 'idle', state_at = excluded.state_at,
				agent_type = excluded.agent_type, plan_id = excluded.plan_id,
				promoted_from = CASE WHEN excluded.role = 'master' THEN coalesce(excluded.promoted_from, sessions.promoted_from) END`,
			n.ID, n.Agent, n.Role, nullable(n.TaskID), nullable(n.ProjectID), s.Self, nullablePositive(n.PID), nullable(n.Pane), nullable(n.Transcript), now, now, agentType, nullablePositive(n.PlanID), nullable(n.PromotedFrom))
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
	// A task's agent made its project's master (TaskToMaster) still runs in
	// the task folder, whose marker registers it as the task's on every start.
	taskID := n.TaskID
	if n.Role == "task" && n.ProjectID != "" && s.taskMasterCarriesOn(ctx, n) {
		n.Role, n.TaskID, n.PromotedFrom = "master", "", taskID
	}
	// A master made from the panel never had IWORK_MASTER_OF, so after a /clear
	// its process starts a session that claims nothing: it is the same master
	// carrying on all the same.
	if n.Role == "project" && n.TaskID == "" {
		if m, ok := s.lastMaster(ctx, n.ProjectID, n.ID); ok && sameAgent(m.Session, n, s.Self) {
			n.Role = "master"
		}
	}
	if n.Role == "master" {
		if m, ok := s.LiveMaster(ctx, n.ProjectID, n.ID); ok {
			if sameAgent(m, n, s.Self) {
				if _, err := s.RetireMaster(ctx, n.ProjectID); err != nil {
					return "", "", err
				}
			} else if taskID != "" {
				n.Role, n.TaskID = "task", taskID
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
	if !ended.Valid || !s.masterSince(ctx, n.ProjectID, n.ID, ended.String) {
		return "master"
	}
	return n.Role
}

// masterSince is whether a master other than except was live after at.
func (s *Store) masterSince(ctx context.Context, projectID, except, at string) bool {
	var later int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM sessions WHERE project_id = ? AND role = 'master' AND task_id IS NULL AND id <> ?
		AND (ended_at IS NULL OR ended_at > ?)`, projectID, except, at).Scan(&later)
	return err != nil || later > 0
}

// taskMasterCarriesOn is whether a registration from the folder of task
// n.TaskID is the master promoted from that task carrying on: the session
// itself compacting or resumed, or a new one from a /clear in its process. One
// that was retired, or promoted from another task, is the task's.
func (s *Store) taskMasterCarriesOn(ctx context.Context, n NewSession) bool {
	var role, from string
	var ended sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT role, coalesce(promoted_from, ''), ended_at FROM sessions
		WHERE id = ? AND project_id = ? AND task_id IS NULL`, n.ID, n.ProjectID).Scan(&role, &from, &ended)
	if err == nil {
		return role == "master" && from == n.TaskID && (!ended.Valid || !s.masterSince(ctx, n.ProjectID, n.ID, ended.String))
	}
	if s.SessionExists(ctx, n.ID) {
		return false
	}
	m, ok := s.lastMaster(ctx, n.ProjectID, n.ID)
	if !ok || m.PromotedFrom != n.TaskID || !sameAgent(m.Session, n, s.Self) {
		return false
	}
	// A pid or a pane seen again is not enough: the pid may have been reused,
	// and another agent may be started in the master's pane once it is gone.
	if m.Ended {
		return m.EndReason == "clear"
	}
	return m.PID > 0 && sessionAlive(m.PID, m.StateAt)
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
	retired, _, err := s.promoteMaster(ctx, projectID, sessionID, "")
	return retired, err
}

// promoteMaster is PromoteMaster, which with fromTask also takes a session of
// that task (see TaskToMaster): it leaves the task, and the task's open todos
// become the project's. moved is how many did.
func (s *Store) promoteMaster(ctx context.Context, projectID, sessionID, fromTask string) (retired []string, moved int64, err error) {
	ss, err := s.LiveSessions(ctx, SessionFilter{ProjectID: projectID})
	if err != nil {
		return nil, 0, err
	}
	var target *Session
	for i := range ss {
		if ss[i].ID == sessionID {
			target = &ss[i]
		}
	}
	if target == nil {
		return nil, 0, ErrNotFound
	}
	if err := masterable(*target, fromTask); err != nil || target.Role == "master" {
		return nil, 0, err
	}
	masterType := s.MasterType(ctx).Slug
	err = s.tx(ctx, func(tx *sql.Tx) error {
		var err error
		if retired, err = s.retireMaster(ctx, tx, projectID); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE sessions SET role = 'master', agent_type = ?, task_id = NULL, promoted_from = coalesce(?, promoted_from)
			WHERE id = ? AND ended_at IS NULL AND role <> 'master' AND coalesce(task_id, '') = ?`, masterType, nullable(fromTask), sessionID, fromTask)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return conflictf("session %s ended or changed meanwhile; nothing was changed", sessionID)
		}
		if fromTask != "" {
			// Plain open todos of the project, for the master to queue as tasks.
			res, err := tx.ExecContext(ctx, `UPDATE todos SET task_id = NULL, project_id = ?, assigned_task_id = NULL, assigned_at = NULL,
				assigned_session = NULL, queued_at = NULL, returned_from_task_id = NULL WHERE task_id = ? AND status = 'open'`, projectID, fromTask)
			if err != nil {
				return err
			}
			if moved, _ = res.RowsAffected(); moved > 0 {
				var name string
				_ = tx.QueryRowContext(ctx, `SELECT name FROM tasks WHERE id = ?`, fromTask).Scan(&name)
				text := fmt.Sprintf("%d open todo(s) of task %s became the project's when its session became the master", moved, name)
				if _, err := s.insertLog(ctx, tx, Scope{ProjectID: projectID, TaskID: fromTask, SessionID: sessionID}, "note", text); err != nil {
					return err
				}
				if err := s.change(ctx, tx, "todo", projectID, fromTask); err != nil {
					return err
				}
			}
		}
		return s.change(ctx, tx, "session", projectID, fromTask)
	})
	if err != nil {
		return nil, 0, err
	}
	return retired, moved, nil
}

// masterable is why the live session x cannot be its project's master, if it
// cannot. A task's session can only when it is being taken from fromTask.
func masterable(x Session, fromTask string) error {
	switch {
	case x.TaskID != "" && x.TaskID != fromTask:
		return invalidf("a task's session cannot be its project's master")
	case x.Agent != "claude":
		return invalidf("only a Claude Code session can be the master")
	case x.PlanID > 0:
		return invalidf("this session leads plan p%d; it cannot be the master too", x.PlanID)
	}
	return nil
}

type masterRow struct {
	Session
	Ended     bool
	EndReason string
}

// lastMaster is the project's newest master session other than except, live
// or ended in the last quarter hour.
func (s *Store) lastMaster(ctx context.Context, projectID, except string) (masterRow, bool) {
	var x masterRow
	var pid sql.NullInt64
	var pane, ended sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT id, server_id, pid, pane, ended_at, coalesce(end_reason, ''), state_at, coalesce(promoted_from, '') FROM sessions
		WHERE project_id = ? AND role = 'master' AND task_id IS NULL AND id <> ? ORDER BY started_at DESC LIMIT 1`, projectID, except).
		Scan(&x.ID, &x.ServerID, &pid, &pane, &ended, &x.EndReason, &x.StateAt, &x.PromotedFrom)
	if err != nil {
		return x, false
	}
	x.PID, x.Pane, x.Ended = int(pid.Int64), pane.String, ended.Valid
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
		var err error
		ids, err = s.retireMaster(ctx, tx, projectID)
		return err
	})
	return ids, err
}

func (s *Store) retireMaster(ctx context.Context, tx *sql.Tx, projectID string) ([]string, error) {
	var ids []string
	rows, err := tx.QueryContext(ctx, `UPDATE sessions SET role = 'project' WHERE project_id = ? AND role = 'master' AND ended_at IS NULL RETURNING id`, projectID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(ids) == 0 {
		return ids, err
	}
	return ids, s.change(ctx, tx, "session", projectID, "")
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
		coalesce(x.plan_id, 0), coalesce(x.promoted_from, '')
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
			&seen, &x.PID, &x.Pane, &x.Transcript, &x.StartedAt, &x.State, &x.StateAt, &x.Account, &x.AccountName, &login, &x.PlanID, &x.PromotedFrom); err != nil {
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
