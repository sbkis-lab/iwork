package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The assistant on Now is the operator's own Claude Code, run headless by this
// server one turn at a time, in a folder of its own that is neither a task nor
// a project. It reads iwork and proposes tasks and projects; the operator
// starts them. What it may run is an allowlist enforced three ways: Claude
// Code's own permission rules in dontAsk mode, its --tools, and a PreToolUse
// hook (iworkd assistant-guard) that refuses anything off the list even when
// the operator's own settings would allow it.

type AssistantConfig struct {
	// Claude is the claude binary; empty turns the assistant off.
	Claude string
	// Dir is the folder it runs in, marked with .iwork/assistant.
	Dir       string
	Model     string
	Allow     []string
	Deny      []string
	TurnLimit time.Duration
	// Guard is the iworkd binary Claude Code runs as its PreToolUse hook.
	Guard string
	// ServerURL is how the assistant's iwork commands and its iwork MCP
	// server reach this server, and Token what they present to it.
	ServerURL string
	Token     string
	// Roots are the folders Read, Grep and Glob may look in; RepoDir is the one
	// of them that holds the repositories.
	Roots   []string
	RepoDir string
}

// The allowlist in Claude Code's permission syntax, which the guard reads the
// same way. A Bash pattern ending in :* is that command alone or followed by
// arguments; * elsewhere matches anything. An MCP pattern names tools by glob.
var defaultAssistantAllow = []string{
	"Bash(iwork search:*)",
	"Bash(iwork context:*)",
	"Bash(iwork todos:*)",
	"Bash(iwork pr -p:*)",
	"Bash(iwork pr --review:*)",
	"Bash(iwork queue)",
	"Bash(iwork queue -a)",
	"Bash(iwork task show:*)",
	"Bash(iwork task list:*)",
	"Bash(iwork project list:*)",
	"Bash(iwork project show:*)",
	"Bash(iwork project agents:*)",
	"Bash(iwork session tail:*)",
	"Bash(iwork doc ls:*)",
	"Bash(iwork doc cat:*)",
	"Bash(iwork brief:*)",
	"Bash(iwork report:*)",
	"Bash(iwork whoami:*)",
	"Bash(iwork guide:*)",
	"Bash(iwork --complete-repos:*)",
	"Bash(iwork todo --fix:*)",
	"Bash(iwork todo --improve:*)",
	"Bash(iwork todo --check:*)",
	"Bash(iwork todo --decide:*)",
	"Bash(iwork decided:*)",
	"Bash(iwork propose:*)",
	"Bash(gh pr view:*)",
	"Bash(gh pr list:*)",
	"Bash(gh pr diff:*)",
	"Bash(gh pr checks:*)",
	"Bash(gh search prs:*)",
	"Read",
	"Grep",
	"Glob",
	"Bash(gh search code:*)",
	"ToolSearch",
	"mcp__iwork__propose_task",
	"mcp__iwork__propose_project",
	"mcp__iwork__search",
	"mcp__iwork__context",
	"mcp__sentry__get_*",
	"mcp__sentry__search_*",
	"mcp__sentry__find_*",
	"mcp__claude_ai_Datadog__get_*",
	"mcp__claude_ai_Datadog__search_*",
	"mcp__claude_ai_Datadog__list_*",
	"mcp__claude_ai_Datadog__analyze_*",
	"mcp__claude_ai_Datadog__aggregate_*",
	"mcp__claude_ai_Datadog__load_*",
	"mcp__claude_ai_Linear__get_*",
	"mcp__claude_ai_Linear__list_*",
	"mcp__claude_ai_Slack__slack_read_*",
	"mcp__claude_ai_Slack__slack_search_*",
}

// assistantDeny is refused whatever IWORK_ASSISTANT_TOOLS says. Storing a
// brief or a report is a write; reading one is not.
var assistantDeny = []string{
	"Write", "Edit", "MultiEdit", "NotebookEdit",
	"Bash(iwork rm:*)", "Bash(iwork cull:*)", "Bash(iwork park:*)", "Bash(iwork server:*)",
	"Bash(iwork migrate:*)", "Bash(iwork export:*)", "Bash(iwork install-hooks:*)", "Bash(iwork setup:*)",
	"Bash(iwork config:*)", "Bash(iwork template:*)", "Bash(iwork project delete:*)",
	"Bash(iwork brief* -f*)", "Bash(iwork brief* --file*)", "Bash(iwork report* -f*)", "Bash(iwork report* --file*)",
}

// assistantTools reads IWORK_ASSISTANT_TOOLS: empty for the defaults, a list
// (commas or newlines) in their place, or one starting with + added to them.
func assistantTools(spec string) []string {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return append([]string{}, defaultAssistantAllow...)
	}
	var out []string
	if strings.HasPrefix(spec, "+") {
		out = append(out, defaultAssistantAllow...)
		spec = spec[1:]
	}
	for _, f := range strings.FieldsFunc(spec, func(r rune) bool { return r == ',' || r == '\n' }) {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

func toolName(pattern string) string {
	name, _, _ := strings.Cut(pattern, "(")
	return name
}

// claudeAllow is the allowlist as Claude Code is given it. It has no globs
// inside a tool name, so an MCP glob becomes its whole server, which the
// guard then narrows.
func claudeAllow(allow []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range allow {
		if strings.HasPrefix(p, "mcp__") && strings.Contains(p, "*") {
			server := p
			if rest, ok := strings.CutPrefix(p, "mcp__"); ok {
				if name, _, ok := strings.Cut(rest, "__"); ok {
					server = "mcp__" + name
				}
			}
			p = server
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// builtinTools are the built-in tools the allowlist names, for --tools; with
// any MCP tool, ToolSearch too, which loads them.
func builtinTools(allow []string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(n string) {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	for _, p := range allow {
		if strings.HasPrefix(p, "mcp__") {
			add("ToolSearch")
			continue
		}
		add(toolName(p))
	}
	return out
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }

func (c AssistantConfig) allow() []string {
	allow := c.Allow
	if allow == nil {
		allow = defaultAssistantAllow
	}
	mcp, search := false, false
	for _, p := range allow {
		mcp = mcp || strings.HasPrefix(p, "mcp__")
		search = search || p == "ToolSearch"
	}
	if mcp && !search {
		return append(append([]string{}, allow...), "ToolSearch")
	}
	return allow
}

func (c AssistantConfig) deny() []string {
	return append(append([]string{}, assistantDeny...), c.Deny...)
}

const defaultAssistantModel = "claude-sonnet-5-5"

// Each turn runs Claude Code and the operator's MCP servers.
const assistantMaxTurns = 3

type modelChoice struct{ ID, Label string }

// models are what the panel offers: the configured model first, then the rest.
func (c AssistantConfig) models() []modelChoice {
	out := []modelChoice{{c.Model, c.Model}}
	for _, m := range claudeModels {
		if m.ID == c.Model {
			out[0].Label = m.Label
		} else {
			out = append(out, m)
		}
	}
	return out
}

func (c AssistantConfig) offers(model string) bool {
	for _, m := range c.models() {
		if m.ID == model {
			return true
		}
	}
	return false
}

// mcpConfig is the iwork MCP server as --mcp-config takes it: the thread's id
// names the conversation its proposals land in.
func (c AssistantConfig) mcpConfig(thread string) string {
	headers := map[string]string{mcpThreadHeader: thread}
	if c.Token != "" {
		headers["Authorization"] = "Bearer " + c.Token
	}
	cfg, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"iwork": map[string]any{
		"type": "http", "url": strings.TrimRight(c.ServerURL, "/") + "/mcp", "headers": headers}}})
	return string(cfg)
}

// claudeArgs is one turn's command line; the prompt goes on stdin, so no
// prompt can be read as a flag or swallowed by --allowedTools. The operator's
// own MCP servers stay: iwork's, from mcpFile, is added to them, not put in
// their place. The file carries the server's token, which on the command line
// any process of the machine could read.
func (c AssistantConfig) claudeArgs(system, resume, newSession, mcpFile string) []string {
	args := []string{"-p", "--output-format", "stream-json", "--verbose", "--include-partial-messages",
		"--model", c.Model, "--permission-mode", "dontAsk", "--permission-prompts", "none",
		"--tools", strings.Join(builtinTools(c.allow()), ","), "--append-system-prompt", system}
	// Claude Code lets a call through when a hook exits with anything but 2, so
	// a guard that cannot run (moved, deleted) must still refuse; and the
	// operator's disableAllHooks must not switch it off.
	hook := map[string]any{"type": "command", "command": shellQuote(c.Guard) + " assistant-guard || exit 2"}
	settings, _ := json.Marshal(map[string]any{"disableAllHooks": false, "hooks": map[string]any{
		"PreToolUse": []any{map[string]any{"matcher": "*", "hooks": []any{hook}}}}})
	args = append(args, "--settings", string(settings))
	if mcpFile != "" {
		args = append(args, "--mcp-config", mcpFile)
	}
	if resume != "" {
		args = append(args, "--resume", resume)
	} else {
		args = append(args, "--session-id", newSession)
	}
	args = append(args, "--allowedTools")
	args = append(args, claudeAllow(c.allow())...)
	args = append(args, "--disallowedTools")
	return append(args, c.deny()...)
}

// findClaude is the claude binary: the flag, else PATH, else where its
// installers put it, since a server started at login has a short PATH.
func findClaude(flag string) string {
	if flag != "" && flag != "claude" {
		return flag
	}
	if p, err := exec.LookPath("claude"); err == nil {
		return p
	}
	home, _ := os.UserHomeDir()
	for _, p := range []string{filepath.Join(home, ".local", "bin", "claude"), filepath.Join(home, ".claude", "local", "claude"),
		"/opt/homebrew/bin/claude", "/usr/local/bin/claude"} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}

const assistantClaudeMD = `# iwork assistant

iworkd runs the assistant on the panel's Now page in this folder. It is not a
task or a project: there is no code here, and nothing is written here. Run
'iwork guide' for how iwork works; the assistant's own instructions come with
each turn.
`

// prepareAssistantDir makes the folder and marks it, so the hooks register
// its sessions as the assistant's and never as a task's or a master's.
func prepareAssistantDir(dir, serverID string, refuseUnder ...string) error {
	if dir == "" {
		return errors.New("no folder for the assistant")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	for _, top := range refuseUnder {
		if top == "" {
			continue
		}
		if rel, err := filepath.Rel(top, abs); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("the assistant's folder %s is inside %s, where it would be taken for a task or a project", abs, top)
		}
	}
	if err := os.MkdirAll(filepath.Join(abs, ".iwork"), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(abs, ".iwork", "assistant"), []byte("IWORK_ASSISTANT=1\nIWORK_SERVER_ID="+serverID+"\n"), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(abs, "CLAUDE.md"), []byte(assistantClaudeMD), 0o644)
}

func claudeTool(cfg AssistantConfig) ToolSpec {
	sp := ToolSpec{Name: "claude", About: "Claude Code, run headless for the assistant on Now and to tell which finished turns need you", Schedule: "when you ask iwork something or an agent's turn ends",
		Classify: classifyClaude}
	if cfg.Claude == "" {
		sp.Off = "Claude Code (claude) was not found on this machine, so the assistant is off"
	}
	return sp
}

func classifyClaude(err error) (bool, string, string) {
	msg := strings.ToLower(err.Error())
	switch {
	case errors.Is(err, exec.ErrNotFound) || strings.Contains(msg, "executable file not found") || strings.Contains(msg, "no such file"):
		return true, "Claude Code (claude) is not installed here", "install Claude Code, or start iworkd with --claude <path>"
	case strings.Contains(msg, "/login") || strings.Contains(msg, "not logged in") || strings.Contains(msg, "invalid api key") ||
		strings.Contains(msg, "authentication") || strings.Contains(msg, "oauth token"):
		return true, "Claude Code is not logged in", "run claude, then /login"
	case strings.Contains(msg, "rate limit") || strings.Contains(msg, "usage limit") || strings.Contains(msg, "429") || strings.Contains(msg, "overloaded"):
		return false, "", "wait for the limit to reset"
	}
	return false, "", ""
}

type AssistantThread struct {
	ID              string `json:"id"`
	ClaudeSessionID string `json:"claude_session_id"`
	Title           string `json:"title"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`
	ServerID        string `json:"server_id"`
}

// ProposedTask is what 'iwork propose task' stores: exactly what the panel's
// New task form sends. Template, Agent, Model, Effort and Why live in columns
// of their own, since the operator changes most of them before Start.
type ProposedTask struct {
	Branch  string   `json:"branch"`
	Repos   []string `json:"repos"`
	Project string   `json:"project,omitempty"`
	From    string   `json:"from,omitempty"`
	Message string   `json:"message,omitempty"`
	Brief   string   `json:"brief,omitempty"`
	Agent   string   `json:"agent,omitempty"`
	Model   string   `json:"model,omitempty"`
	Effort  string   `json:"effort,omitempty"`
	Why     string   `json:"why,omitempty"`
	// Template is the task template the assistant suggests; empty is the
	// default for where the task starts.
	Template string `json:"template,omitempty"`
}

type ProposedProject struct {
	Name string `json:"name"`
	Goal string `json:"goal,omitempty"`
}

type AssistantAction struct {
	ID        int64            `json:"id"`
	ThreadID  string           `json:"thread"`
	Kind      string           `json:"kind"`
	Task      *ProposedTask    `json:"task,omitempty"`
	Project   *ProposedProject `json:"project,omitempty"`
	State     string           `json:"state"`
	Result    string           `json:"result,omitempty"`
	CreatedAt string           `json:"created_at"`
	DecidedAt string           `json:"decided_at,omitempty"`
}

func (p ProposedTask) request() SpawnRequest {
	return SpawnRequest{Project: p.Project, Branch: p.Branch, Repos: p.Repos, From: p.From, Message: p.Message, Brief: p.Brief,
		Agent: p.Agent, Model: p.Model, Effort: p.Effort, Template: p.Template}
}

const threadTitleMax = 80

func (s *Store) CreateThread(ctx context.Context, title string) (AssistantThread, error) {
	title = oneline(title)
	if title == "" {
		title = "New conversation"
	}
	if len(title) > threadTitleMax {
		title = runePrefix(title, threadTitleMax) + "…"
	}
	now := s.at()
	t := AssistantThread{ID: newID(), Title: title, CreatedAt: now, UpdatedAt: now, ServerID: s.Self}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO assistant_threads(id, title, created_at, updated_at, server_id) VALUES(?,?,?,?,?)`,
			t.ID, t.Title, now, now, nullable(s.Self)); err != nil {
			return err
		}
		return s.change(ctx, tx, "assistant", "", "")
	})
	return t, err
}

const threadCols = `id, coalesce(claude_session_id, ''), title, created_at, updated_at, coalesce(server_id, '')`

func scanThread(row interface{ Scan(...any) error }) (AssistantThread, error) {
	var t AssistantThread
	err := row.Scan(&t.ID, &t.ClaudeSessionID, &t.Title, &t.CreatedAt, &t.UpdatedAt, &t.ServerID)
	return t, err
}

func (s *Store) Thread(ctx context.Context, id string) (AssistantThread, error) {
	t, err := scanThread(s.db.QueryRowContext(ctx, `SELECT `+threadCols+` FROM assistant_threads WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	return t, err
}

// Threads are this server's conversations, the most recent first: the
// Claude Code sessions behind them are on this machine.
func (s *Store) Threads(ctx context.Context, limit int) ([]AssistantThread, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+threadCols+` FROM assistant_threads WHERE server_id = ? ORDER BY updated_at DESC, id LIMIT ?`, s.Self, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AssistantThread
	for rows.Next() {
		t, err := scanThread(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// TouchThread marks a turn, and with sessionID the Claude Code session every
// later turn resumes (set once).
func (s *Store) TouchThread(ctx context.Context, id, sessionID string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE assistant_threads SET updated_at = ?, claude_session_id = coalesce(claude_session_id, ?) WHERE id = ?`,
			s.at(), nullable(sessionID), id); err != nil {
			return err
		}
		return s.change(ctx, tx, "assistant", "", "")
	})
}

func (s *Store) AddAction(ctx context.Context, threadID string, a AssistantAction) (AssistantAction, error) {
	if _, err := s.Thread(ctx, threadID); err != nil {
		return a, err
	}
	var payload any
	switch {
	case a.Kind == "task" && a.Task != nil:
		a.Task.Message = strings.TrimSpace(a.Task.Message)
		a.Task.Why = oneline(a.Task.Why)
		if err := a.Task.request().validate(); err != nil {
			return a, invalidf("%v", err)
		}
		// The operator may type any model id; an agent proposing one must name a
		// real Claude model, not one it half remembers.
		if a.Task.Model != "" && a.Task.Agent != "codex" && !slices.Contains(modelIDs(), a.Task.Model) {
			return a, invalidf("unknown model %s; use %s", a.Task.Model, strings.Join(modelIDs(), ", "))
		}
		if err := s.knownTemplate(ctx, a.Task.Template); err != nil {
			return a, err
		}
		task := *a.Task
		task.Agent, task.Model, task.Effort, task.Why, task.Template = "", "", "", "", ""
		payload = task
	case a.Kind == "project" && a.Project != nil:
		a.Project.Goal = oneline(a.Project.Goal)
		if !ValidName(a.Project.Name) {
			return a, invalidf("invalid project name %q", a.Project.Name)
		}
		if _, err := s.ResolveProject(ctx, a.Project.Name); err == nil {
			return a, conflictf("project '%s' already exists", a.Project.Name)
		}
		payload = a.Project
	default:
		return a, invalidf("a proposal is a task or a project")
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return a, err
	}
	a.ThreadID, a.State, a.CreatedAt = threadID, "pending", s.at()
	err = s.tx(ctx, func(tx *sql.Tx) error {
		var agent, model, effort, why, template string
		if a.Task != nil {
			agent, model, effort, why, template = a.Task.Agent, a.Task.Model, a.Task.Effort, a.Task.Why, a.Task.Template
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO assistant_actions(thread_id, kind, payload, agent, model, effort, why, template, state, created_at)
			VALUES(?,?,?,?,?,?,?,?,'pending',?)`, threadID, a.Kind, string(body), agent, model, effort, why, template, a.CreatedAt)
		if err != nil {
			return err
		}
		a.ID, _ = res.LastInsertId()
		return s.change(ctx, tx, "assistant", "", "")
	})
	return a, err
}

const actionCols = `id, thread_id, kind, payload, agent, model, effort, why, template, state, result, created_at, coalesce(decided_at, '')`

func scanAction(row interface{ Scan(...any) error }) (AssistantAction, error) {
	var a AssistantAction
	var payload, agent, model, effort, why, template string
	if err := row.Scan(&a.ID, &a.ThreadID, &a.Kind, &payload, &agent, &model, &effort, &why, &template, &a.State, &a.Result, &a.CreatedAt, &a.DecidedAt); err != nil {
		return a, err
	}
	switch a.Kind {
	case "task":
		a.Task = &ProposedTask{}
		_ = json.Unmarshal([]byte(payload), a.Task)
		a.Task.Agent, a.Task.Model, a.Task.Effort, a.Task.Why, a.Task.Template = agent, model, effort, why, template
	case "project":
		a.Project = &ProposedProject{}
		_ = json.Unmarshal([]byte(payload), a.Project)
	}
	return a, nil
}

func (s *Store) Action(ctx context.Context, id int64) (AssistantAction, error) {
	a, err := scanAction(s.db.QueryRowContext(ctx, `SELECT `+actionCols+` FROM assistant_actions WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	return a, err
}

func (s *Store) Actions(ctx context.Context, threadID string) ([]AssistantAction, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+actionCols+` FROM assistant_actions WHERE thread_id = ? ORDER BY id`, threadID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AssistantAction
	for rows.Next() {
		a, err := scanAction(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// PendingActions are the proposals of this machine's conversations still
// waiting for the operator, the oldest first.
func (s *Store) PendingActions(ctx context.Context) ([]AssistantAction, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+actionCols+` FROM assistant_actions
		WHERE state = 'pending' AND thread_id IN (SELECT id FROM assistant_threads WHERE server_id = ?) ORDER BY created_at, id`, s.Self)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AssistantAction
	for rows.Next() {
		a, err := scanAction(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// SetActionChoice records the model and effort the operator picked on a
// proposal that has not started.
func (s *Store) SetActionChoice(ctx context.Context, id int64, template, model, effort string) error {
	if err := s.knownTemplate(ctx, template); err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE assistant_actions SET template = ?, model = ?, effort = ? WHERE id = ? AND kind = 'task' AND state IN ('pending', 'failed')`,
			template, model, effort, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return conflictf("this proposal cannot be changed any more")
		}
		return s.change(ctx, tx, "assistant", "", "")
	})
}

// DecideAction moves a pending (or failed, to retry) action on; one already
// started or discarded stays as it is.
func (s *Store) DecideAction(ctx context.Context, id int64, state, result string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE assistant_actions SET state = ?, result = ?, decided_at = ? WHERE id = ? AND state IN ('pending', 'failed')`,
			state, result, s.at(), id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			var cur string
			if err := tx.QueryRowContext(ctx, `SELECT state FROM assistant_actions WHERE id = ?`, id).Scan(&cur); errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return conflictf("this proposal was already %s", cur)
		}
		return s.change(ctx, tx, "assistant", "", "")
	})
}

// assistant runs the turns. One turn at a time per thread; any number of
// threads at once.
type assistant struct {
	s     *Server
	cfg   AssistantConfig
	base  context.Context
	stop  context.CancelFunc
	wg    sync.WaitGroup
	mu    sync.Mutex
	turns map[string]*turn
	// lastErr is why a thread's last turn failed, until its next one starts.
	lastErr  map[string]string
	starting map[int64]bool
	realDir  string
}

type turn struct {
	cancel  context.CancelFunc
	prompt  string
	model   string
	started time.Time
	mu      sync.Mutex
	live    strings.Builder
	doing   string
	stopped bool
	// blocks counts the text blocks that have ended: live is the current one,
	// and a stream that sees blocks change knows the rest is in the transcript.
	blocks int
	wake   chan struct{}
	done   chan struct{}
}

// bump wakes the streams watching the turn; t.mu must be held.
func (t *turn) bump() {
	close(t.wake)
	t.wake = make(chan struct{})
}

// state is what a stream has to tell, with the channel that closes on the
// next change; it is read in one step so no change falls between the two.
func (t *turn) state() (TurnView, <-chan struct{}) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.viewLocked(), t.wake
}

func (t *turn) viewLocked() TurnView {
	return TurnView{Running: true, Prompt: t.prompt, Live: t.live.String(), Doing: t.doing, Blocks: t.blocks, Started: t.started.UTC().Format(time.RFC3339)}
}

// TurnView is a running turn as the panel shows it: the text streaming in
// before the transcript has it, and the tool it is in.
type TurnView struct {
	Running bool
	Prompt  string
	Live    string
	Doing   string
	Blocks  int
	Started string
}

func newAssistant(s *Server, cfg AssistantConfig) *assistant {
	if cfg.Model == "" {
		cfg.Model = defaultAssistantModel
	}
	if cfg.TurnLimit <= 0 {
		cfg.TurnLimit = 10 * time.Minute
	}
	a := &assistant{s: s, cfg: cfg, turns: map[string]*turn{}, lastErr: map[string]string{}, starting: map[int64]bool{}}
	a.base, a.stop = context.WithCancel(context.Background())
	if cfg.Dir != "" {
		a.realDir = cfg.Dir
		if real, err := filepath.EvalSymlinks(cfg.Dir); err == nil {
			a.realDir = real
		}
	}
	return a
}

func (a *assistant) on() bool { return a.cfg.Claude != "" && a.cfg.Dir != "" }

// Shutdown stops every turn and waits for their processes to go.
func (a *assistant) Shutdown(wait time.Duration) {
	a.stop()
	done := make(chan struct{})
	go func() {
		a.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(wait):
	}
}

func (a *assistant) view(threadID string) (TurnView, string) {
	a.mu.Lock()
	t := a.turns[threadID]
	errText := a.lastErr[threadID]
	a.mu.Unlock()
	if t == nil {
		return TurnView{}, errText
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.viewLocked(), ""
}

// current is a thread's running turn, nil when none runs.
func (a *assistant) current(threadID string) *turn {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.turns[threadID]
}

// lastError is why a thread's last turn failed or that it was stopped.
func (a *assistant) lastError(threadID string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastErr[threadID]
}

func (a *assistant) running(threadID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.turns[threadID] != nil
}

// Stop ends a thread's running turn; false when none runs.
func (a *assistant) Stop(threadID string) bool {
	a.mu.Lock()
	t := a.turns[threadID]
	a.mu.Unlock()
	if t == nil {
		return false
	}
	t.mu.Lock()
	t.stopped = true
	t.mu.Unlock()
	t.cancel()
	<-t.done
	return true
}

const assistantPromptMax = 64 << 10

// Send starts a turn: a new thread when threadID is empty. It returns once
// Claude Code has started; the turn runs on.
func (a *assistant) Send(ctx context.Context, threadID, prompt, model string) (AssistantThread, error) {
	prompt = strings.TrimSpace(strings.ReplaceAll(prompt, "\r\n", "\n"))
	if prompt == "" {
		return AssistantThread{}, invalidf("ask something")
	}
	if model == "" {
		model = a.cfg.Model
	} else if !a.cfg.offers(model) {
		return AssistantThread{}, invalidf("the assistant does not run on %q", model)
	}
	if len(prompt) > assistantPromptMax {
		return AssistantThread{}, invalidf("a prompt may be at most 64 KiB")
	}
	if !a.on() {
		err := errors.New("the assistant is off: Claude Code (claude) was not found on this machine (iworkd serve --claude <path>)")
		_ = a.s.store.RecordToolRun(ctx, ToolRun{Tool: "claude", Op: "assistant turn", Started: time.Now(), Err: err})
		return AssistantThread{}, err
	}
	if st, err := os.Stat(a.cfg.Guard); a.cfg.Guard == "" || err != nil || st.Mode()&0o111 == 0 {
		return AssistantThread{}, errors.New("the assistant is off: iworkd cannot find its own binary to guard the assistant's tools")
	}
	var th AssistantThread
	var err error
	if threadID == "" {
		th, err = a.s.store.CreateThread(ctx, prompt)
	} else if th, err = a.s.store.Thread(ctx, threadID); err == nil && th.ServerID != a.s.store.Self {
		err = invalidf("this conversation is on another machine")
	}
	if err != nil {
		return th, err
	}

	a.mu.Lock()
	if a.turns[th.ID] != nil {
		a.mu.Unlock()
		return th, conflictf("a turn is already running in this conversation; wait for it or stop it")
	}
	if len(a.turns) >= assistantMaxTurns {
		a.mu.Unlock()
		return th, conflictf("%d conversations are already working; wait for one to finish", len(a.turns))
	}
	runCtx, cancel := context.WithTimeout(a.base, a.cfg.TurnLimit)
	t := &turn{cancel: cancel, prompt: prompt, model: model, started: time.Now(), wake: make(chan struct{}), done: make(chan struct{})}
	a.turns[th.ID] = t
	delete(a.lastErr, th.ID)
	a.mu.Unlock()

	if err := a.start(ctx, runCtx, th, prompt, t); err != nil {
		cancel()
		a.mu.Lock()
		delete(a.turns, th.ID)
		a.lastErr[th.ID] = err.Error()
		a.mu.Unlock()
		close(t.done)
		_ = a.s.store.RecordToolRun(ctx, ToolRun{Tool: "claude", Op: "assistant turn", Started: t.started, Err: err})
		return th, err
	}
	_ = a.s.store.TouchThread(ctx, th.ID, "")
	return th, nil
}

func (a *assistant) env(threadID string) []string {
	path := os.Getenv("PATH")
	env := headlessEnv(func(k string) bool { return k == "PATH" || strings.HasPrefix(k, "IWORK_ASSISTANT_") })
	if bin := a.s.config.IworkBin; bin != "" {
		path = filepath.Dir(bin) + string(os.PathListSeparator) + path
	}
	env = append(env, "PATH="+path, "IWORK_ASSISTANT_THREAD="+threadID,
		"IWORK_ASSISTANT_ALLOW="+strings.Join(a.cfg.allow(), "\n"), "IWORK_ASSISTANT_DENY="+strings.Join(a.cfg.deny(), "\n"),
		"IWORK_ASSISTANT_ROOTS="+strings.Join(append([]string{a.cfg.Dir}, a.cfg.Roots...), "\n"),
		"IWORK_NO_TMUX=1", "IWORK_SERVER_AUTOSTART=off")
	if a.cfg.ServerURL != "" {
		env = append(env, "IWORK_SERVER_URL="+a.cfg.ServerURL)
	}
	if a.s.config.Token != "" {
		env = append(env, "IWORK_SERVER_TOKEN="+a.s.config.Token)
	}
	return env
}

func (a *assistant) start(reqCtx, runCtx context.Context, th AssistantThread, prompt string, t *turn) error {
	system, err := a.s.store.RenderAssistant(reqCtx, a.s.repoChoices(reqCtx), a.cfg.RepoDir)
	if err != nil {
		return err
	}
	session := th.ClaudeSessionID
	fresh := ""
	if session == "" {
		fresh = newID()
	}
	cfg := a.cfg
	cfg.Model = t.model
	cfg.Token = a.s.config.Token
	mcp := ""
	if cfg.ServerURL != "" {
		if mcp, err = writePrivate("iwork-assistant-mcp-*.json", []byte(cfg.mcpConfig(th.ID))); err != nil {
			return err
		}
	}
	started := false
	defer func() {
		if !started && mcp != "" {
			os.Remove(mcp)
		}
	}()
	cmd := exec.CommandContext(runCtx, cfg.Claude, cfg.claudeArgs(system, session, fresh, mcp)...)
	cmd.Dir = a.cfg.Dir
	cmd.Env = a.env(th.ID)
	cmd.Stdin = strings.NewReader(prompt)
	// Its own process group, so a stop or a shutdown also ends the MCP
	// servers and commands it started.
	inOwnGroup(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr := &tailBuffer{max: 4 << 10}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	started = true
	a.wg.Add(1)
	go func() {
		a.run(runCtx, th, t, cmd, stdout, stderr)
		if mcp != "" {
			os.Remove(mcp)
		}
	}()
	return nil
}

type streamLine struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	SessionID string `json:"session_id"`
	IsError   bool   `json:"is_error"`
	Result    string `json:"result"`
	Event     struct {
		Type         string `json:"type"`
		ContentBlock struct {
			Type string `json:"type"`
			Name string `json:"name"`
		} `json:"content_block"`
		Delta struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"delta"`
	} `json:"event"`
	Message struct {
		Content []transcriptBlock `json:"content"`
	} `json:"message"`
}

func (a *assistant) run(ctx context.Context, th AssistantThread, t *turn, cmd *exec.Cmd, stdout io.Reader, stderr *tailBuffer) {
	defer a.wg.Done()
	started := time.Now()
	store := a.s.store
	bg := context.Background()
	var session, resultErr string
	var sawResult bool
	r := bufio.NewReaderSize(stdout, 64<<10)
	for {
		line, err := r.ReadBytes('\n')
		observeClaudeLine(started, line)
		if len(line) > 0 && len(line) <= maxLineBytes {
			var l streamLine
			if json.Unmarshal(line, &l) == nil {
				switch l.Type {
				case "system":
					if l.Subtype == "init" && l.SessionID != "" && session == "" {
						session = l.SessionID
						a.registerSession(bg, th.ID, session, cmd.Process.Pid)
					}
				case "stream_event":
					t.mu.Lock()
					switch {
					case l.Event.Type == "content_block_delta" && l.Event.Delta.Type == "text_delta":
						t.live.WriteString(l.Event.Delta.Text)
					case l.Event.Type == "content_block_start" && l.Event.ContentBlock.Type == "tool_use":
						t.doing = l.Event.ContentBlock.Name
					}
					t.bump()
					t.mu.Unlock()
				case "assistant":
					t.mu.Lock()
					for _, b := range l.Message.Content {
						switch b.Type {
						case "text":
							t.live.Reset()
							t.blocks++
						case "tool_use":
							t.doing = toolLine(b.Name, b.Input)
						}
					}
					t.bump()
					t.mu.Unlock()
				case "user":
					t.mu.Lock()
					t.doing = ""
					t.bump()
					t.mu.Unlock()
				case "result":
					sawResult = true
					if l.IsError || (l.Subtype != "" && l.Subtype != "success") {
						resultErr = strings.TrimSpace(l.Result)
						if resultErr == "" {
							resultErr = strings.ReplaceAll(l.Subtype, "_", " ")
						}
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	waitErr := cmd.Wait()
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)

	t.mu.Lock()
	stopped := t.stopped
	t.mu.Unlock()
	var turnErr error
	switch {
	case stopped:
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		turnErr = fmt.Errorf("the turn ran past %s and was stopped", a.cfg.TurnLimit)
	case errors.Is(ctx.Err(), context.Canceled):
		turnErr = errors.New("the server stopped during the turn")
	case resultErr != "":
		turnErr = errors.New(resultErr)
	case waitErr != nil && !sawResult:
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = waitErr.Error()
		}
		turnErr = fmt.Errorf("claude exited without an answer: %s", lastLine(msg))
	}
	run := ToolRun{Tool: "claude", Op: "assistant: " + th.Title, Started: t.started, Err: turnErr}
	if stopped {
		run.Note = "stopped by the operator"
	}
	_ = store.RecordToolRun(bg, run)
	if session != "" {
		_ = store.EndSession(bg, session, "turn ended")
	}
	a.mu.Lock()
	delete(a.turns, th.ID)
	switch {
	case turnErr != nil:
		a.lastErr[th.ID] = turnErr.Error()
	case stopped:
		a.lastErr[th.ID] = "Stopped."
	}
	a.mu.Unlock()
	t.cancel()
	close(t.done)
	_ = store.TouchThread(bg, th.ID, session)
}

// registerSession records the turn's Claude Code session as the assistant's,
// whether or not the operator's hooks are installed to do it too.
func (a *assistant) registerSession(ctx context.Context, threadID, session string, pid int) {
	_ = a.s.store.TouchThread(ctx, threadID, session)
	transcript := a.transcriptPath(ctx, session)
	_ = a.s.store.StartSession(ctx, NewSession{ID: session, Agent: "claude", Role: "assistant", PID: pid, Transcript: transcript})
}

// transcriptPath is where Claude Code keeps the session: as the hooks
// recorded it, else where Claude Code puts a session of this folder.
func (a *assistant) transcriptPath(ctx context.Context, session string) string {
	if _, p, err := a.s.store.sessionFile(ctx, session); err == nil && p != "" {
		return p
	}
	if a.s.config.ClaudeDir == "" || a.realDir == "" {
		return ""
	}
	return filepath.Join(a.s.config.ClaudeDir, claudeSlug(a.realDir), session+".jsonl")
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	b   bytes.Buffer
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b.Write(p)
	if over := t.b.Len() - t.max; over > 0 {
		t.b.Next(over)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.b.String()
}
