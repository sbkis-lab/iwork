package main

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// The operator answers an agent's open questions from the panel, and the answer
// is typed into the agent's tmux pane by the server on the agent's machine, so
// the agent gets it as the operator's next message. Only the operator's click
// sends anything, only into the pane registered for that session, and only
// while the pane still runs the agent: a pane that fell back to a shell would
// run the answer as a command. A turn that is still running is not
// interrupted; the message waits, and is typed when the turn ends.

const (
	msgQueued    = "queued"
	msgDelivered = "delivered"
	msgFailed    = "failed"
	msgDismissed = "dismissed"

	maxAnswerText = 8000
	// sentShown is how long a delivered answer stays on its task's page.
	sentShown = 24 * time.Hour
)

// OutMessage is what the operator sent an agent from the panel.
type OutMessage struct {
	ID          int64   `json:"id"`
	SessionID   string  `json:"session"`
	Text        string  `json:"text"`
	QuestionIDs []int64 `json:"questions"`
	State       string  `json:"state"`
	Error       string  `json:"error,omitempty"`
	CreatedAt   string  `json:"created_at"`
	DeliveredAt string  `json:"delivered_at,omitempty"`
	// Files are attached to it: paths in the server's uploads folder.
	Files []string `json:"files,omitempty"`
}

// typed is the message as text for an agent that cannot take a file with it:
// each file by its path, which the agent can read.
func (m OutMessage) typed() string {
	if len(m.Files) == 0 {
		return m.Text
	}
	var b strings.Builder
	b.WriteString(cmp.Or(strings.TrimSpace(m.Text), "See the attached files."))
	for _, f := range m.Files {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString("Attached: " + f)
	}
	return b.String()
}

// First is the message's first line, for a list.
func (m OutMessage) First() string {
	first, _, _ := strings.Cut(m.Text, "\n")
	return first
}

type MessageFilter struct {
	ID         int64
	SessionIDs []string
	// TaskID selects the messages of the sessions of one task.
	TaskID         string
	States         []string
	DeliveredSince string
}

const messageCols = "m.id, m.session_id, m.text, m.question_ids, m.state, m.error, m.created_at, coalesce(m.delivered_at, ''), m.files"

func scanMessage(rows interface{ Scan(...any) error }) (OutMessage, error) {
	var m OutMessage
	var ids, files string
	err := rows.Scan(&m.ID, &m.SessionID, &m.Text, &ids, &m.State, &m.Error, &m.CreatedAt, &m.DeliveredAt, &files)
	_ = json.Unmarshal([]byte(ids), &m.QuestionIDs)
	_ = json.Unmarshal([]byte(files), &m.Files)
	return m, err
}

// Messages are the ones the filter selects, oldest first.
func (s *Store) Messages(ctx context.Context, f MessageFilter) ([]OutMessage, error) {
	var where []string
	var args []any
	if f.ID > 0 {
		where, args = append(where, "m.id = ?"), append(args, f.ID)
	}
	if len(f.SessionIDs) > 0 {
		where = append(where, "m.session_id IN ("+placeholders(len(f.SessionIDs))+")")
		for _, id := range f.SessionIDs {
			args = append(args, id)
		}
	}
	if f.TaskID != "" {
		where, args = append(where, "m.session_id IN (SELECT id FROM sessions WHERE task_id = ?)"), append(args, f.TaskID)
	}
	if len(f.States) > 0 {
		where = append(where, "m.state IN ("+placeholders(len(f.States))+")")
		for _, st := range f.States {
			args = append(args, st)
		}
	}
	if f.DeliveredSince != "" {
		where, args = append(where, "m.delivered_at >= ?"), append(args, f.DeliveredSince)
	}
	q := "SELECT " + messageCols + " FROM session_messages m"
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	rows, err := s.db.QueryContext(ctx, q+" ORDER BY m.id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutMessage
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) message(ctx context.Context, id int64) (OutMessage, error) {
	ms, err := s.Messages(ctx, MessageFilter{ID: id})
	if err != nil {
		return OutMessage{}, err
	}
	if len(ms) == 0 {
		return OutMessage{}, ErrNotFound
	}
	return ms[0], nil
}

// AddMessage records a message to a session, waiting to be typed into it.
func (s *Store) AddMessage(ctx context.Context, sessionID, text string, questionIDs []int64) (OutMessage, error) {
	return s.addMessage(ctx, sessionID, text, questionIDs, nil)
}

func (s *Store) addMessage(ctx context.Context, sessionID, text string, questionIDs []int64, files []string) (OutMessage, error) {
	if files == nil {
		files = []string{}
	}
	projectID, taskID, err := s.sessionScope(ctx, sessionID)
	if err != nil {
		return OutMessage{}, err
	}
	var id int64
	err = s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO session_messages(session_id, text, question_ids, created_at, files) VALUES(?,?,?,?,?)`,
			sessionID, text, marshalJSON(questionIDs), s.at(), marshalJSON(files))
		if err != nil {
			return err
		}
		id, _ = res.LastInsertId()
		return s.change(ctx, tx, "session", projectID, taskID)
	})
	if err != nil {
		return OutMessage{}, err
	}
	return s.message(ctx, id)
}

// MessageDelivered marks a queued message typed into its session and closes
// the questions it answers, in one step: a question is answered exactly when
// the agent got the answer.
func (s *Store) MessageDelivered(ctx context.Context, m OutMessage) error {
	projectID, taskID, err := s.sessionScope(ctx, m.SessionID)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE session_messages SET state = 'delivered', error = '', delivered_at = ? WHERE id = ? AND state = 'queued'`, s.at(), m.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		if len(m.QuestionIDs) > 0 {
			args := []any{}
			for _, id := range m.QuestionIDs {
				args = append(args, id)
			}
			if _, err := s.closeQuestions(ctx, tx, "state = 'open' AND id IN ("+placeholders(len(m.QuestionIDs))+")", args, questionAnswered, byPanel, "sent to the agent"); err != nil {
				return err
			}
		}
		return s.change(ctx, tx, "session", projectID, taskID)
	})
}

// MessageFailed records why a queued message was not delivered. Its questions
// stay open.
func (s *Store) MessageFailed(ctx context.Context, id int64, why string) error {
	m, err := s.message(ctx, id)
	if err != nil {
		return err
	}
	projectID, taskID, err := s.sessionScope(ctx, m.SessionID)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE session_messages SET state = 'failed', error = ? WHERE id = ? AND state = 'queued'`, tidy(why, maxShortText), id); err != nil {
			return err
		}
		return s.change(ctx, tx, "session", projectID, taskID)
	})
}

// MessageHeld records why a queued message waits though no turn runs.
func (s *Store) MessageHeld(ctx context.Context, m OutMessage, why string) error {
	if m.Error == why {
		return nil
	}
	projectID, taskID, err := s.sessionScope(ctx, m.SessionID)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE session_messages SET error = ? WHERE id = ? AND state = 'queued'`, why, m.ID); err != nil {
			return err
		}
		return s.change(ctx, tx, "session", projectID, taskID)
	})
}

// DismissMessage puts away a message that waits or failed: it is never typed.
func (s *Store) DismissMessage(ctx context.Context, id int64) (OutMessage, error) {
	m, err := s.message(ctx, id)
	if err != nil {
		return m, err
	}
	projectID, taskID, err := s.sessionScope(ctx, m.SessionID)
	if err != nil {
		return m, err
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE session_messages SET state = 'dismissed' WHERE id = ? AND state IN ('queued', 'failed')`, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		return s.change(ctx, tx, "session", projectID, taskID)
	})
	if err != nil {
		return m, err
	}
	return s.message(ctx, id)
}

// deliveryTarget is where a session's agent runs, as far as typing into it is
// concerned.
type deliveryTarget struct {
	ID, Agent, Role, TaskID, TaskName, ProjectID, ProjectName string
	ServerID, ServerName, Pane, State, StateAt                string
	PID                                                       int
	Ended                                                     bool
}

func (s *Store) deliveryTargets(ctx context.Context, ids ...string) (map[string]deliveryTarget, error) {
	out := map[string]deliveryTarget{}
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := s.db.QueryContext(ctx, `SELECT x.id, x.agent, x.role, coalesce(x.task_id, ''), coalesce(t.name, ''), coalesce(x.project_id, ''), coalesce(p.name, ''),
		coalesce(x.server_id, ''), coalesce(sv.name, ''), coalesce(x.pane, ''), x.state, x.state_at, coalesce(x.pid, 0), x.ended_at IS NOT NULL
		FROM sessions x LEFT JOIN tasks t ON t.id = x.task_id LEFT JOIN projects p ON p.id = x.project_id LEFT JOIN servers sv ON sv.id = x.server_id
		WHERE x.id IN (`+placeholders(len(ids))+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var t deliveryTarget
		if err := rows.Scan(&t.ID, &t.Agent, &t.Role, &t.TaskID, &t.TaskName, &t.ProjectID, &t.ProjectName, &t.ServerID, &t.ServerName, &t.Pane, &t.State, &t.StateAt, &t.PID, &t.Ended); err != nil {
			return nil, err
		}
		out[t.ID] = t
	}
	return out, rows.Err()
}

// paneRe is a tmux pane id as the hooks register it. A pane is passed to tmux
// as a target, so nothing that could be read as an option gets there.
var paneRe = regexp.MustCompile(`^%[0-9]+$`)

// answerMode is how the panel offers to answer a session: send types into its
// pane, copy offers the message to paste, and none (empty) is a session that
// is not running.
func (s *Store) answerMode(t deliveryTarget) (mode, note string) {
	// A held agent is reached through its holder, which outlives Claude itself
	// and starts it again for the next message.
	if t.Pane == heldPane && t.ServerID == s.Self {
		if s.heldAlive != nil && s.heldAlive(t.ID) {
			return "send", ""
		}
		return "", ""
	}
	switch {
	case t.Ended || (t.ServerID == s.Self && t.PID > 0 && !sessionAlive(t.PID, t.StateAt)):
		return "", ""
	case t.ServerID != s.Self:
		return "copy", "This agent runs on " + t.ServerName + "; send from that machine's panel, or copy the message."
	case !paneRe.MatchString(t.Pane):
		return "copy", "This session has no tmux window to type into; copy the message and paste it in the session."
	}
	return "send", ""
}

// refusal is a send turned down before anything was typed: the reason is for
// the operator.
type refusal struct {
	Status int
	Msg    string
}

func (e *refusal) Error() string { return e.Msg }

func notRunning(t deliveryTarget) *refusal {
	hint := "iwork claude " + t.TaskName
	if t.TaskID == "" {
		hint = "iwork master " + t.ProjectName
	}
	return &refusal{http.StatusConflict, "the agent is not running in its window; open it with " + hint}
}

// agentCommand is what tmux reports as a pane's command while an agent runs
// in it: Claude Code shows as its version ("2.1.334") or claude, Codex as
// codex, either as node when started through node. A shell, an editor or
// anything else the window was reused for is never typed into.
var agentCommand = regexp.MustCompile(`^(claude|codex|node|[0-9]+\.[0-9]+\.[0-9]+([-+.][0-9a-z.]+)?)$`)

// tmuxRunner runs tmux with stdin and returns what it printed; the tests stand
// in for it.
type tmuxRunner func(ctx context.Context, stdin string, args ...string) ([]byte, error)

func execTmux(bin string) tmuxRunner {
	return func(ctx context.Context, stdin string, args ...string) ([]byte, error) {
		path, err := exec.LookPath(bin)
		if err != nil {
			return nil, exec.ErrNotFound
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, path, args...)
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return out, fmt.Errorf("tmux %s: %v: %s", args[0], err, strings.TrimSpace(stderr.String()))
		}
		return out, nil
	}
}

func tmuxTool() ToolSpec {
	return ToolSpec{Name: "tmux", About: "tmux: types the answers you send from the panel into the agent's window", Schedule: "when you send an answer or a queued one is due",
		Classify: func(err error) (bool, string, string) {
			if errors.Is(err, exec.ErrNotFound) {
				return true, "tmux is not installed here", "install tmux"
			}
			return false, "", ""
		}}
}

// pasteSettle is how long the pasted text gets to reach the agent before Enter
// submits it: Enter sent at once can land inside the paste.
var pasteSettle = 150 * time.Millisecond

// checkPane refuses unless the pane still runs the agent.
func (s *Server) checkPane(ctx context.Context, t deliveryTarget) error {
	if t.Pane == heldPane {
		if !s.heldAlive(t.ID) {
			return notRunning(t)
		}
		return nil
	}
	if !paneRe.MatchString(t.Pane) {
		return &refusal{http.StatusConflict, "this session has no tmux window to type into"}
	}
	out, err := s.tmux(ctx, "", "display", "-p", "-t", t.Pane, "#{pane_current_command}")
	if errors.Is(err, exec.ErrNotFound) {
		return &refusal{http.StatusServiceUnavailable, "tmux is not installed on this machine, so nothing can be typed into the agent's window"}
	}
	cmd := strings.ToLower(strings.TrimLeft(strings.TrimSpace(string(out)), "-"))
	if err != nil || !agentCommand.MatchString(cmd) {
		return notRunning(t)
	}
	return nil
}

// paste types the message into the pane as one bracketed paste, so its
// newlines do not submit early, then submits it. The text goes through a named
// buffer read from stdin and never through send-keys, which would take parts
// of it for key names.
func (s *Server) paste(ctx context.Context, pane string, m OutMessage) error {
	buf := "iwork-answer-" + strconv.FormatInt(m.ID, 10)
	if _, err := s.tmux(ctx, m.Text, "load-buffer", "-b", buf, "-"); err != nil {
		return err
	}
	if _, err := s.tmux(ctx, "", "paste-buffer", "-p", "-d", "-b", buf, "-t", pane); err != nil {
		_, _ = s.tmux(ctx, "", "delete-buffer", "-b", buf)
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(pasteSettle):
	}
	if _, err := s.tmux(ctx, "", "send-keys", "-t", pane, "Enter"); err != nil {
		return fmt.Errorf("the message was typed into the window but not submitted: %w", err)
	}
	return nil
}

// heldBack is a message not typed because the agent's window asks something
// else: it stays queued and is tried again.
type heldBack struct{ Msg string }

func (e *heldBack) Error() string { return e.Msg }

const heldWhy = "Claude's input box is not showing, so it is probably asking something in its terminal (after a login switch: which account to use). Answer it there; the message is sent once the box is back"

var choiceRe = regexp.MustCompile(`^❯[\s\p{Zs}]*[0-9]+\.`)

// inputShown is whether Claude Code's screen has its input box: a line with
// the prompt sign right under a rule, and a rule somewhere below it. A dialog
// takes the box's place, and text and Enter typed into one pick an option,
// which can be to quit.
func inputShown(screen string) bool {
	rule := func(l string) bool { return strings.HasPrefix(l, "─") && strings.Count(l, "─") >= 10 }
	lines := strings.Split(screen, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	for i := len(lines) - 1; i > 0; i-- {
		if strings.HasPrefix(lines[i], "❯") && rule(lines[i-1]) {
			return !choiceRe.MatchString(lines[i]) && slices.ContainsFunc(lines[i+1:], rule)
		}
	}
	return false
}

// checkInput holds a message back unless Claude's window would take it as one.
func (s *Server) checkInput(ctx context.Context, t deliveryTarget) error {
	if t.Agent != "claude" {
		return nil
	}
	screen, err := s.tmux(ctx, "", "capture-pane", "-p", "-t", t.Pane)
	if err != nil {
		return err
	}
	if !inputShown(string(screen)) {
		return &heldBack{heldWhy}
	}
	return nil
}

// notTyped records why a queued message did not reach its agent: held back, it
// stays queued; anything else failed.
func (s *Server) notTyped(ctx context.Context, m OutMessage, err error) error {
	var held *heldBack
	if errors.As(err, &held) {
		return s.store.MessageHeld(ctx, m, held.Msg)
	}
	return s.store.MessageFailed(ctx, m.ID, err.Error())
}

// heldRetry is how often messages held back are tried again: answering what
// the agent asked does not always start a turn whose end would send them.
const heldRetry = 15 * time.Second

func (s *Server) retryHeldLoop(ctx context.Context) {
	t := time.NewTicker(heldRetry)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			s.retryHeld(ctx)
		case <-ctx.Done():
			return
		}
	}
}

func (s *Server) retryHeld(ctx context.Context) {
	msgs, err := s.store.Messages(ctx, MessageFilter{States: []string{msgQueued}})
	if err != nil {
		return
	}
	seen := map[string]bool{}
	for _, m := range msgs {
		if m.Error == "" {
			continue
		}
		// One at a time for each agent: the first can open another dialog.
		if !seen[m.SessionID] {
			seen[m.SessionID] = true
			_ = s.typeQueuedNow(ctx, m.SessionID, m.ID)
		}
	}
}

// typeMessage delivers one message and records it for the Tools page. A pane
// that is not running the agent is a refusal, not a failure of tmux.
func (s *Server) typeMessage(ctx context.Context, t deliveryTarget, m OutMessage, check bool) error {
	if t.Pane == heldPane {
		if check && !s.heldAlive(t.ID) {
			return notRunning(t)
		}
		return s.holdCall(ctx, t.ID, holdIn{Type: "message", Text: m.Text, Files: m.Files})
	}
	start := time.Now()
	var err error
	if check {
		err = s.checkPane(ctx, t)
	}
	if err == nil {
		err = s.checkInput(ctx, t)
	}
	if err == nil {
		m.Text = m.typed()
		err = s.paste(ctx, t.Pane, m)
	}
	run := ToolRun{Tool: "tmux", Op: "deliver answer " + targetName(t), Started: start}
	var ref *refusal
	var held *heldBack
	switch {
	case errors.As(err, &held):
		if m.Error != "" {
			// Still held: the first try is on the page already.
			return err
		}
		run.Note = held.Msg
	case errors.As(err, &ref):
		run.Note = ref.Msg
	default:
		run.Err = err
	}
	_ = s.store.RecordToolRun(ctx, run)
	return err
}

func targetName(t deliveryTarget) string {
	switch {
	case t.TaskName != "":
		return t.TaskName
	case t.Role == "project":
		return "a session of " + t.ProjectName
	}
	return "master of " + t.ProjectName
}

// An answer is the operator's text for one question.
type answer struct {
	Q    QuestionItem
	Text string
}

// answerMessage is what the agent reads: for each question, the question
// quoted on one line and then the answer, the blocks a blank line apart.
func answerMessage(as []answer) string {
	blocks := make([]string, len(as))
	for i, a := range as {
		blocks[i] = "> " + strings.Join(strings.Fields(a.Q.Text), " ") + "\n" + a.Text
	}
	return strings.Join(blocks, "\n\n")
}

// cleanAnswer is typed text made safe to paste: the escape character would end
// a bracketed paste early and let the rest be typed as keys.
func cleanAnswer(s string) string {
	s = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(s)
	s = strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	return strings.TrimSpace(s)
}

// sendAnswers records the answers as one message and types it into the
// session's pane now, or when its turn ends if it is running one. A
// *refusal is a request turned down with nothing recorded.
func (s *Server) sendAnswers(ctx context.Context, sessionID string, as []answer) (OutMessage, error) {
	s.answerMu.Lock()
	defer s.answerMu.Unlock()
	ts, err := s.store.deliveryTargets(ctx, sessionID)
	if err != nil {
		return OutMessage{}, err
	}
	t, ok := ts[sessionID]
	if !ok {
		return OutMessage{}, ErrNotFound
	}
	switch mode, note := s.store.answerMode(t); {
	case mode == "":
		return OutMessage{}, notRunning(t)
	case mode != "send":
		return OutMessage{}, &refusal{http.StatusConflict, note}
	}
	if err := s.checkPane(ctx, t); err != nil {
		return OutMessage{}, err
	}
	var ids []int64
	for _, a := range as {
		ids = append(ids, a.Q.ID)
	}
	m, err := s.store.AddMessage(ctx, sessionID, answerMessage(as), ids)
	if err != nil {
		return m, err
	}
	if t.State == "working" {
		return m, nil
	}
	if err := s.typeMessage(ctx, t, m, false); err != nil {
		_ = s.notTyped(ctx, m, err)
		return s.store.message(ctx, m.ID)
	}
	if err := s.store.MessageDelivered(ctx, m); err != nil {
		return m, err
	}
	return s.store.message(ctx, m.ID)
}

// maxMessageText bounds a message the operator types to a session.
const maxMessageText = 20000

// sendMessage types the operator's own message into a session. Unlike an
// answer it goes at once even while the agent works, unless after: the agent
// CLIs take typed input mid-turn and read it at their next step, which is what
// steering needs. A *refusal is a request turned down with nothing recorded.
func (s *Server) sendMessage(ctx context.Context, sessionID, text string, after bool, files ...string) (OutMessage, error) {
	s.answerMu.Lock()
	defer s.answerMu.Unlock()
	ts, err := s.store.deliveryTargets(ctx, sessionID)
	if err != nil {
		return OutMessage{}, err
	}
	t, ok := ts[sessionID]
	if !ok {
		return OutMessage{}, ErrNotFound
	}
	switch mode, note := s.store.answerMode(t); {
	case mode == "":
		return OutMessage{}, notRunning(t)
	case mode != "send":
		return OutMessage{}, &refusal{http.StatusConflict, note}
	}
	if err := s.checkPane(ctx, t); err != nil {
		return OutMessage{}, err
	}
	m, err := s.store.addMessage(ctx, sessionID, text, nil, files)
	if err != nil {
		return m, err
	}
	if after && t.State == "working" {
		return m, nil
	}
	if err := s.typeMessage(ctx, t, m, false); err != nil {
		_ = s.notTyped(ctx, m, err)
		return s.store.message(ctx, m.ID)
	}
	if err := s.store.MessageDelivered(ctx, m); err != nil {
		return m, err
	}
	return s.store.message(ctx, m.ID)
}

func heldNote(m OutMessage) string {
	if m.Error == "" {
		return ""
	}
	return "Not sent yet: " + m.Error + "."
}

// uiSessionMessage sends what the operator typed in a session's message box.
func (s *Server) uiSessionMessage(w http.ResponseWriter, r *http.Request) {
	if actor(Scope{SessionID: strings.TrimSpace(r.Header.Get("X-Iwork-Session"))}) == "agent" {
		http.Error(w, "Only the operator writes to an agent's session, from the panel.", http.StatusForbidden)
		return
	}
	text := cleanAnswer(r.FormValue("text"))
	// re names what the message answers, for a form beside it (a plan's open
	// question) rather than in the session's own box.
	if re := tidy(r.FormValue("re"), 200); re != "" && text != "" {
		text = "Re " + re + ":\n" + text
	}
	files, err := s.attached(r.PathValue("id"), r.Form["file"])
	if err != nil {
		refuse(w, r, http.StatusBadRequest, err.Error(), "/")
		return
	}
	switch {
	case text == "" && len(files) == 0:
		refuse(w, r, http.StatusBadRequest, "Type a message first.", "/")
		return
	case len([]rune(text)) > maxMessageText:
		refuse(w, r, http.StatusBadRequest, fmt.Sprintf("A message is at most %d characters.", maxMessageText), "/")
		return
	}
	m, err := s.sendMessage(r.Context(), r.PathValue("id"), text, r.FormValue("after") != "", files...)
	var ref *refusal
	switch {
	case errors.As(err, &ref):
		refuse(w, r, ref.Status, ref.Msg, "/")
		return
	case err != nil:
		s.uiStoreError(w, r, err)
		return
	}
	switch m.State {
	case msgFailed:
		refuse(w, r, http.StatusBadGateway, "Could not send it: "+m.Error, "/")
		return
	case msgQueued:
		flash(w, r, cmp.Or(heldNote(m), "Queued: it is sent when the agent's turn ends."))
	default:
		flash(w, r, "Sent.")
	}
	back(w, r, "/")
}

// deliverQueued types the oldest message waiting for a session whose turn has
// just ended, and says whether it did. The next one waits for the next turn:
// the first starts one.
func (s *Server) deliverQueued(ctx context.Context, id string) bool {
	s.answerMu.Lock()
	defer s.answerMu.Unlock()
	msgs, err := s.store.Messages(ctx, MessageFilter{SessionIDs: []string{id}, States: []string{msgQueued}})
	if err != nil || len(msgs) == 0 {
		return false
	}
	ts, _ := s.store.deliveryTargets(ctx, id)
	t, ok := ts[id]
	if !ok || t.Ended || t.State == "working" {
		return false
	}
	m := msgs[0]
	if err := s.typeMessage(ctx, t, m, true); err != nil {
		_ = s.notTyped(ctx, m, err)
		return false
	}
	return s.store.MessageDelivered(ctx, m) == nil
}

// QForm is the form that answers one session's open questions, with the
// messages of that session that wait or failed.
type QForm struct {
	SessionID string
	// Mode is send, copy, or empty for a session that is not running.
	Mode, Note string
	Rows       []QRow
	Failed     []OutMessage
	// Held wait for the agent's terminal to be answered.
	Held []OutMessage
	// Lead is a form whose first question is shown by the row it sits in.
	Lead bool
}

// QRow is one question of a form: its text unless the row it sits in shows it
// (ShowText), its answered and dismiss buttons unless the row has them
// (Acts), and the message that already holds an answer to it, if any.
type QRow struct {
	Q              QuestionItem
	Queued         *OutMessage
	Mode           string
	ShowText, Acts bool
}

// answerForms groups open questions by session into forms, adding a form for a
// session that only has a message to show. msgs are the queued and failed
// messages of those sessions.
func (s *Server) answerForms(ctx context.Context, qs []QuestionItem, msgs []OutMessage, lead bool) []QForm {
	var order []string
	byID := map[string]*QForm{}
	form := func(id string) *QForm {
		f := byID[id]
		if f == nil {
			f = &QForm{SessionID: id, Lead: lead}
			byID[id] = f
			order = append(order, id)
		}
		return f
	}
	for _, q := range qs {
		f := form(q.SessionID)
		f.Rows = append(f.Rows, QRow{Q: q})
	}
	for _, m := range msgs {
		form(m.SessionID)
	}
	ts, _ := s.store.deliveryTargets(ctx, order...)
	var out []QForm
	for _, id := range order {
		f := byID[id]
		t, ok := ts[id]
		if !ok {
			continue
		}
		f.Mode, f.Note = s.store.answerMode(t)
		queued := map[int64]*OutMessage{}
		for i, m := range msgs {
			if m.SessionID != id {
				continue
			}
			if m.State == msgFailed {
				f.Failed = append(f.Failed, m)
				continue
			}
			if m.Error != "" && len(m.QuestionIDs) == 0 {
				f.Held = append(f.Held, m)
			}
			for _, qid := range m.QuestionIDs {
				queued[qid] = &msgs[i]
			}
		}
		for i := range f.Rows {
			r := &f.Rows[i]
			r.Queued, r.Mode = queued[r.Q.ID], f.Mode
			r.ShowText = !(lead && i == 0)
			r.Acts = r.ShowText
		}
		if len(f.Rows) > 0 || len(f.Failed) > 0 || len(f.Held) > 0 {
			out = append(out, *f)
		}
	}
	return out
}

// uiAnswers sends the operator's answers to a session's open questions: one
// question (only), one question's recommendation (use), or every question
// with an answer typed (neither).
func (s *Server) uiAnswers(w http.ResponseWriter, r *http.Request) {
	if actor(Scope{SessionID: strings.TrimSpace(r.Header.Get("X-Iwork-Session"))}) == "agent" {
		http.Error(w, "Only the operator answers an agent's questions, from the panel.", http.StatusForbidden)
		return
	}
	ctx := r.Context()
	id := r.PathValue("id")
	open, err := s.store.OpenQuestions(ctx, QuestionFilter{SessionID: id})
	if err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	only, use := r.FormValue("only"), r.FormValue("use")
	pick := cmp.Or(use, only)
	var as []answer
	picked := pick == ""
	for _, q := range open {
		qid := strconv.FormatInt(q.ID, 10)
		if pick != "" && pick != qid {
			continue
		}
		picked = true
		text := cleanAnswer(r.FormValue("a" + qid))
		if use != "" {
			if q.Recommendation == "" {
				refuse(w, r, http.StatusConflict, "That question has no recommendation to agree with.", "/")
				return
			}
			text = "Agreed: " + q.Recommendation
		}
		if len([]rune(text)) > maxAnswerText {
			refuse(w, r, http.StatusBadRequest, fmt.Sprintf("An answer is at most %d characters.", maxAnswerText), "/")
			return
		}
		if text != "" {
			as = append(as, answer{q, text})
		}
	}
	switch {
	case !picked:
		refuse(w, r, http.StatusConflict, "That question is already closed.", "/")
		return
	case len(as) == 0:
		refuse(w, r, http.StatusBadRequest, "Type an answer first.", "/")
		return
	}
	if queued, _ := s.store.Messages(ctx, MessageFilter{SessionIDs: []string{id}, States: []string{msgQueued}}); len(queued) > 0 {
		for _, m := range queued {
			for _, qid := range m.QuestionIDs {
				for _, a := range as {
					if a.Q.ID == qid {
						refuse(w, r, http.StatusConflict, a.Q.Ref()+" is already queued; cancel that message to send another answer.", "/")
						return
					}
				}
			}
		}
	}
	m, err := s.sendAnswers(ctx, id, as)
	var ref *refusal
	switch {
	case errors.As(err, &ref):
		refuse(w, r, ref.Status, ref.Msg, "/")
		return
	case err != nil:
		s.uiStoreError(w, r, err)
		return
	}
	switch m.State {
	case msgFailed:
		refuse(w, r, http.StatusBadGateway, "Could not send it to the agent: "+m.Error, "/")
		return
	case msgQueued:
		flash(w, r, cmp.Or(heldNote(m), "Queued: the agent is working, so it is sent when its turn ends."))
	default:
		flash(w, r, "Sent to the agent.")
	}
	back(w, r, "/")
}

// uiMessageDismiss cancels a queued message or puts away one that failed.
func (s *Server) uiMessageDismiss(w http.ResponseWriter, r *http.Request) {
	if actor(Scope{SessionID: strings.TrimSpace(r.Header.Get("X-Iwork-Session"))}) == "agent" {
		http.Error(w, "Only the operator dismisses a message, from the panel.", http.StatusForbidden)
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		s.uiError(w, r, 404, "No such message.")
		return
	}
	s.answerMu.Lock()
	_, err = s.store.DismissMessage(r.Context(), id)
	s.answerMu.Unlock()
	if err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	back(w, r, "/")
}
