package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Every call the server makes to an outside tool on its own (gh for the PR
// sync, the iwork CLI for the panel's task starter, and whatever comes next)
// is recorded here, so the panel can show what runs behind the scenes and
// whether it works. Each server writes its own rows; every panel reads all.

type ToolSpec struct {
	Name     string
	About    string
	Schedule string
	// Off is why the tool is turned off on this server. Its calls are still
	// logged, but its state stays off.
	Off string
	// Classify tells an error that means the tool is not set up here (off,
	// with why) from a failure, and names the fix an error calls for.
	Classify func(error) (notSetUp bool, reason, fix string)
}

type ToolStatus struct {
	ServerID     string `json:"server_id"`
	ServerName   string `json:"server"`
	Self         bool   `json:"self"`
	Online       bool   `json:"online"`
	Tool         string `json:"tool"`
	State        string `json:"state"`
	Reason       string `json:"reason,omitempty"`
	Fix          string `json:"fix,omitempty"`
	About        string `json:"about,omitempty"`
	Account      string `json:"account,omitempty"`
	Schedule     string `json:"schedule,omitempty"`
	LastOK       string `json:"last_ok,omitempty"`
	LastErrorAt  string `json:"last_error_at,omitempty"`
	LastError    string `json:"last_error,omitempty"`
	Failures     int    `json:"failures"`
	FailingSince string `json:"failing_since,omitempty"`
	CallsHour    int    `json:"calls_last_hour"`
	UpdatedAt    string `json:"updated_at"`
}

type ToolCall struct {
	ID         int64  `json:"id"`
	ServerID   string `json:"server_id"`
	ServerName string `json:"server"`
	Tool       string `json:"tool"`
	Op         string `json:"op"`
	StartedAt  string `json:"started_at"`
	DurationMS int64  `json:"duration_ms"`
	OK         bool   `json:"ok"`
	Error      string `json:"error,omitempty"`
}

// ToolRun is one call as its caller saw it. Err is the tool failing; Note is
// worth showing but is not a failure (GitHub answering with some lookups
// refused).
type ToolRun struct {
	Tool    string
	Op      string
	Started time.Time
	Err     error
	Note    string
}

const (
	toolCallsKept    = 200
	toolFailingAfter = 3 * time.Minute
	toolFailingCount = 3
	toolTextMax      = 300
)

type toolSpecs struct {
	mu    sync.Mutex
	specs map[string]ToolSpec
}

func (t *toolSpecs) get(name string) ToolSpec {
	t.mu.Lock()
	defer t.mu.Unlock()
	if sp, ok := t.specs[name]; ok {
		return sp
	}
	return ToolSpec{Name: name}
}

func (t *toolSpecs) set(sp ToolSpec) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.specs == nil {
		t.specs = map[string]ToolSpec{}
	}
	t.specs[sp.Name] = sp
}

// Needs is whether the operator has to act: the tool is failing, or is not
// set up and something would fix it. One off by choice has no fix.
func (t ToolStatus) Needs() bool {
	return (t.Self || t.Online) && (t.State == "failing" || (t.State == "off" && t.Fix != ""))
}

// Tip is the chip's tooltip: what the tool does, as whom, and what went wrong.
func (t ToolStatus) Tip() string {
	lines := []string{t.Tool + ": " + t.State}
	if t.About != "" {
		lines = append(lines, t.About)
	}
	var as []string
	if t.Account != "" {
		as = append(as, "as "+t.Account)
	}
	if t.Schedule != "" {
		as = append(as, t.Schedule)
	}
	if len(as) > 0 {
		lines = append(lines, strings.Join(as, ", "))
	}
	if t.LastOK != "" {
		lines = append(lines, "last success "+ago(t.LastOK))
	}
	if t.Reason != "" {
		lines = append(lines, t.Reason)
	}
	if t.LastError != "" && t.State != "ok" {
		lines = append(lines, "last error "+ago(t.LastErrorAt)+": "+t.LastError)
	}
	if t.Fix != "" {
		lines = append(lines, "fix: "+t.Fix)
	}
	return strings.Join(lines, "\n")
}

func clipTool(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > toolTextMax {
		return runePrefix(s, toolTextMax) + "…"
	}
	return s
}

func toolError(err error) string {
	if err == nil {
		return ""
	}
	line, _, _ := strings.Cut(strings.TrimSpace(err.Error()), "\n")
	return clipTool(line)
}

const toolStatusCols = `ts.server_id, sv.name, sv.last_seen_at, ts.tool, ts.state, ts.reason, ts.fix, ts.about, ts.account, ts.schedule,
	coalesce(ts.last_ok_at, ''), coalesce(ts.last_error_at, ''), ts.last_error, ts.failures, coalesce(ts.failing_since, ''), ts.updated_at`

func (s *Store) scanToolStatus(row interface{ Scan(...any) error }, extra ...any) (ToolStatus, error) {
	var t ToolStatus
	var seen string
	err := row.Scan(append([]any{&t.ServerID, &t.ServerName, &seen, &t.Tool, &t.State, &t.Reason, &t.Fix, &t.About, &t.Account, &t.Schedule,
		&t.LastOK, &t.LastErrorAt, &t.LastError, &t.Failures, &t.FailingSince, &t.UpdatedAt}, extra...)...)
	t.Self = t.ServerID == s.Self
	t.Online = s.serverOnline(t.ServerID, seen)
	return t, err
}

func (s *Store) toolRow(ctx context.Context, q execQuerier, tool string) (ToolStatus, bool, error) {
	t, err := s.scanToolStatus(q.QueryRowContext(ctx, `SELECT `+toolStatusCols+` FROM tool_status ts JOIN servers sv ON sv.id = ts.server_id
		WHERE ts.server_id = ? AND ts.tool = ?`, s.Self, tool))
	if errors.Is(err, sql.ErrNoRows) {
		return ToolStatus{ServerID: s.Self, Tool: tool, State: "ok"}, false, nil
	}
	return t, err == nil, err
}

// saveTool writes a tool's row, and a change for the panels only when what
// they show at a glance changed: not on every successful call.
func (s *Store) saveTool(ctx context.Context, tx *sql.Tx, old ToolStatus, found bool, t ToolStatus) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO tool_status(server_id, tool, state, reason, fix, about, account, schedule, last_ok_at, last_error_at,
			last_error, failures, failing_since, updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(server_id, tool) DO UPDATE SET state = excluded.state, reason = excluded.reason, fix = excluded.fix, about = excluded.about,
			account = excluded.account, schedule = excluded.schedule, last_ok_at = excluded.last_ok_at, last_error_at = excluded.last_error_at,
			last_error = excluded.last_error, failures = excluded.failures, failing_since = excluded.failing_since, updated_at = excluded.updated_at`,
		s.Self, t.Tool, t.State, t.Reason, t.Fix, t.About, t.Account, t.Schedule, nullable(t.LastOK), nullable(t.LastErrorAt),
		t.LastError, t.Failures, nullable(t.FailingSince), s.at())
	if err != nil {
		return err
	}
	if found && old.State == t.State && old.Reason == t.Reason && old.Account == t.Account && old.Fix == t.Fix {
		return nil
	}
	return s.change(ctx, tx, "tool", "", "")
}

// RegisterTool announces a tool this server runs, what it is for and when.
func (s *Store) RegisterTool(ctx context.Context, sp ToolSpec) error {
	s.tools.set(sp)
	if s.Self == "" {
		return nil
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		old, found, err := s.toolRow(ctx, tx, sp.Name)
		if err != nil {
			return err
		}
		t := old
		t.About, t.Schedule = sp.About, sp.Schedule
		switch {
		case sp.Off != "":
			t.State, t.Reason, t.Fix = "off", sp.Off, ""
		case old.State == "off":
			// Turned back on, or set up since: the first call says how it is.
			t.State, t.Reason, t.Fix = "ok", "", ""
		}
		return s.saveTool(ctx, tx, old, found, t)
	})
}

func (s *Store) SetToolAccount(ctx context.Context, tool, account string) error {
	if s.Self == "" || account == "" {
		return nil
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		old, found, err := s.toolRow(ctx, tx, tool)
		if err != nil || old.Account == account {
			return err
		}
		t := old
		t.Account = account
		return s.saveTool(ctx, tx, old, found, t)
	})
}

// RecordToolRun logs a call and moves the tool's state: ok after a success;
// retrying after a failure, and failing once failures have gone on for
// toolFailingCount calls or toolFailingAfter; off when the error says the
// tool is not set up here.
func (s *Store) RecordToolRun(ctx context.Context, r ToolRun) error {
	if s.Self == "" {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	sp := s.tools.get(r.Tool)
	now := s.now().UTC()
	took := time.Since(r.Started)
	if r.Started.IsZero() || took < 0 {
		took = 0
	}
	at, started := now.Format(time.RFC3339), now.Add(-took).Format(time.RFC3339)
	msg := toolError(r.Err)
	return s.tx(ctx, func(tx *sql.Tx) error {
		old, found, err := s.toolRow(ctx, tx, r.Tool)
		if err != nil {
			return err
		}
		t := old
		if !found {
			t.About, t.Schedule = sp.About, sp.Schedule
		}
		switch {
		case r.Err == nil:
			t.LastOK, t.Failures, t.FailingSince = at, 0, ""
			if sp.Off == "" {
				t.State, t.Reason, t.Fix = "ok", "", ""
			}
		default:
			t.LastError, t.LastErrorAt = msg, at
			var notSetUp bool
			var reason, fix string
			if sp.Classify != nil {
				notSetUp, reason, fix = sp.Classify(r.Err)
			}
			switch {
			case sp.Off != "":
			case notSetUp:
				t.State, t.Reason, t.Fix, t.Failures, t.FailingSince = "off", reason, fix, 0, ""
			default:
				t.Failures++
				if t.FailingSince == "" {
					t.FailingSince = started
				}
				t.State, t.Reason, t.Fix = "retrying", "", fix
				since, _ := time.Parse(time.RFC3339, t.FailingSince)
				if t.Failures >= toolFailingCount || now.Sub(since) > toolFailingAfter {
					t.State = "failing"
				}
			}
		}
		text := msg
		if text == "" {
			text = clipTool(r.Note)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO tool_calls(server_id, tool, op, started_at, duration_ms, ok, error) VALUES(?,?,?,?,?,?,?)`,
			s.Self, r.Tool, clipTool(r.Op), started, took.Milliseconds(), r.Err == nil, text); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM tool_calls WHERE server_id = ? AND tool = ? AND id <= (
			SELECT id FROM tool_calls WHERE server_id = ? AND tool = ? ORDER BY id DESC LIMIT 1 OFFSET ?)`,
			s.Self, r.Tool, s.Self, r.Tool, toolCallsKept); err != nil {
			return err
		}
		return s.saveTool(ctx, tx, old, found, t)
	})
}

// RunTool runs fn as one call of tool and records how it went.
func (s *Store) RunTool(ctx context.Context, tool, op string, fn func() error) error {
	start := time.Now()
	err := fn()
	_ = s.RecordToolRun(ctx, ToolRun{Tool: tool, Op: op, Started: start, Err: err})
	return err
}

// ToolStatuses are the tools of one server, or with serverID empty of every
// server, this one's first.
func (s *Store) ToolStatuses(ctx context.Context, serverID string) ([]ToolStatus, error) {
	q := `SELECT ` + toolStatusCols + `, (SELECT count(*) FROM tool_calls c WHERE c.server_id = ts.server_id AND c.tool = ts.tool AND c.started_at >= ?)
		FROM tool_status ts JOIN servers sv ON sv.id = ts.server_id`
	args := []any{s.now().Add(-time.Hour).UTC().Format(time.RFC3339)}
	if serverID != "" {
		q += ` WHERE ts.server_id = ?`
		args = append(args, serverID)
	}
	q += ` ORDER BY ts.server_id != ?, sv.name, ts.tool`
	args = append(args, s.Self)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ToolStatus
	for rows.Next() {
		var n int
		t, err := s.scanToolStatus(rows, &n)
		if err != nil {
			return nil, err
		}
		t.CallsHour = n
		out = append(out, t)
	}
	return out, rows.Err()
}

type ToolCallFilter struct {
	ServerID string
	Tool     string
	Limit    int
	// Failed keeps only the calls that did not go well.
	Failed bool
}

// ToolCalls are the most recent calls, newest first.
func (s *Store) ToolCalls(ctx context.Context, f ToolCallFilter) ([]ToolCall, error) {
	var where []string
	var args []any
	if f.ServerID != "" {
		where = append(where, "c.server_id = ?")
		args = append(args, f.ServerID)
	}
	if f.Tool != "" {
		where = append(where, "c.tool = ?")
		args = append(args, f.Tool)
	}
	if f.Failed {
		where = append(where, "(c.ok = 0 OR c.error != '')")
	}
	q := `SELECT c.id, c.server_id, coalesce(sv.name, ''), c.tool, c.op, c.started_at, c.duration_ms, c.ok, c.error
		FROM tool_calls c LEFT JOIN servers sv ON sv.id = c.server_id`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	if f.Limit <= 0 {
		f.Limit = 100
	}
	q += " ORDER BY c.started_at DESC, c.id DESC LIMIT ?"
	args = append(args, f.Limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ToolCall
	for rows.Next() {
		var c ToolCall
		if err := rows.Scan(&c.ID, &c.ServerID, &c.ServerName, &c.Tool, &c.Op, &c.StartedAt, &c.DurationMS, &c.OK, &c.Error); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// toolsNeedingYou are the tools, on any machine still reporting, the
// operator has to do something about.
func toolsNeedingYou(ts []ToolStatus) []ToolStatus {
	var out []ToolStatus
	for _, t := range ts {
		if t.Needs() {
			out = append(out, t)
		}
	}
	return out
}

// toolChips are what the top bar shows: this machine's tools, and another
// machine's only when it needs the operator.
func toolChips(ts []ToolStatus) []ToolStatus {
	var out []ToolStatus
	for _, t := range ts {
		if t.Self || t.Needs() {
			out = append(out, t)
		}
	}
	return out
}

func (s *Store) selfTools(ctx context.Context) []ToolStatus {
	ts, _ := s.ToolStatuses(ctx, s.Self)
	if ts == nil {
		ts = []ToolStatus{}
	}
	return ts
}

func plural(n int, thing string) string {
	if n == 1 {
		return "1 " + thing
	}
	return strconv.Itoa(n) + " " + thing + "s"
}

func toolStatusText(ts []ToolStatus) string {
	var b strings.Builder
	for _, t := range ts {
		fmt.Fprintf(&b, "%s\t%s\t%s\t%s\t%s\t%s\n", t.ServerName, t.Tool, t.State, t.LastOK, t.Reason, t.LastError)
	}
	return b.String()
}
