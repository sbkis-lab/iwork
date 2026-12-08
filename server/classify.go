package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
)

// When an agent's turn ends, iworkd asks the operator's own Claude Code, run
// headless with no tools and no MCP servers, whether the agent's last message
// needs the operator (see attention.go). The message is untrusted text: the
// prompt says so, the answer is parsed defensively, and nothing in it is ever
// run. A call that fails leaves the session as it was before classification
// existed: waiting.

const (
	classifyWorkers  = 2
	classifyQueueLen = 64
	classifyTimeout  = 60 * time.Second
	// A message shorter than this has nothing to classify: it is a question if
	// it ends with one, else it is done.
	classifyMinChars = 40
	classifyMessage  = 6000
	classifyPrompt   = 1000
)

type ClassifierConfig struct {
	// Claude is the claude binary; empty turns the classifier off.
	Claude string
	// Dir is the folder it runs in: not a task or a project, and with hooks
	// disabled for the run, so nothing registers its session.
	Dir     string
	Timeout time.Duration
}

type classifyJob struct {
	sessionID string
	turnKey   string
	// operator is the operator's messages of the turn, message the agent's last
	// one, and open the questions already open that the turn may have settled.
	operator string
	message  string
	open     []QuestionItem
	// answersOnly reads only whether the operator's new message answered the
	// open questions, before the agent has replied.
	answersOnly bool
}

func (j classifyJob) key() string {
	if j.answersOnly {
		return j.sessionID + "\x00answers\x00" + shortHash(j.operator)
	}
	return j.sessionID + "\x00" + j.turnKey
}

type classifier struct {
	s    *Server
	cfg  ClassifierConfig
	jobs chan classifyJob
	mu   sync.Mutex
	// queued are the turns waiting or being classified, so one is never twice.
	queued  map[string]bool
	running atomic.Int32
	peak    atomic.Int32
}

func newClassifier(s *Server, cfg ClassifierConfig) *classifier {
	if cfg.Timeout <= 0 {
		cfg.Timeout = classifyTimeout
	}
	c := &classifier{s: s, cfg: cfg, jobs: make(chan classifyJob, classifyQueueLen), queued: map[string]bool{}}
	if c.on() {
		for range classifyWorkers {
			go c.work()
		}
	}
	return c
}

func (c *classifier) on() bool { return c.cfg.Claude != "" && c.cfg.Dir != "" }

// submit queues a turn, false when it is already queued or the queue is full;
// either way the session stays waiting, as it would without a classifier.
func (c *classifier) submit(j classifyJob) bool {
	if !c.on() {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.queued[j.key()] {
		return false
	}
	select {
	case c.jobs <- j:
		c.queued[j.key()] = true
		return true
	default:
		return false
	}
}

func (c *classifier) work() {
	for {
		select {
		case <-c.s.streams.Done():
			return
		case j := <-c.jobs:
			n := c.running.Add(1)
			for p := c.peak.Load(); n > p && !c.peak.CompareAndSwap(p, n); p = c.peak.Load() {
			}
			c.classify(c.s.streams, j)
			c.running.Add(-1)
			c.mu.Lock()
			delete(c.queued, j.key())
			c.mu.Unlock()
		}
	}
}

// classify runs one job and records the result on the session's turn layer.
func (c *classifier) classify(ctx context.Context, j classifyJob) {
	store := c.s.store
	started := time.Now()
	run := ToolRun{Tool: "claude", Op: "classify turn", Started: started}
	defer func() { _ = store.RecordToolRun(context.Background(), run) }()
	cs := store.ClassifySettings(ctx)
	if !cs.Enabled {
		run.Note = "turned off"
		return
	}
	prompt, err := store.RenderTurnClassifier(ctx, j.operator, j.message, j.open)
	if err != nil {
		run.Err = err
		return
	}
	reply, err := c.invoke(ctx, cs.Model, prompt)
	if err != nil {
		run.Err = err
		return
	}
	cl, err := parseClassification(reply)
	if err != nil {
		run.Note = "left unclassified: " + err.Error()
		return
	}
	c.apply(ctx, j, cl, &run)
}

// apply records a classification: the turn's kind, the open questions it
// settled, and the questions it found. A turn that was over by then still
// settles questions, but opens none.
func (c *classifier) apply(ctx context.Context, j classifyJob, cl Classification, run *ToolRun) {
	store := c.s.store
	ctx = context.WithoutCancel(ctx)
	if j.answersOnly {
		var closed []int64
		for _, id := range cl.Resolved {
			for _, q := range j.open {
				if q.ID == id {
					closed = append(closed, id)
				}
			}
		}
		run.Op = "read an answer"
		if len(closed) > 0 {
			_, run.Err = store.CloseQuestions(ctx, QuestionFilter{SessionID: j.sessionID}, closed, questionAnswered, byInSession, "")
		}
		return
	}
	row := cl.row(j.sessionID, j.turnKey)
	current, err := store.UpdateTurnAttention(ctx, row)
	if err != nil {
		run.Err = err
		return
	}
	var closed []int64
	for _, id := range cl.Resolved {
		for _, q := range j.open {
			if q.ID == id {
				closed = append(closed, id)
			}
		}
	}
	if len(closed) > 0 {
		if _, err := store.CloseQuestions(ctx, QuestionFilter{SessionID: j.sessionID}, closed, questionAnswered, byInSession, ""); err != nil {
			run.Err = err
			return
		}
	}
	if !current {
		run.Note = "its turn was over by then"
		return
	}
	for _, q := range cl.Questions {
		if _, _, err := store.AddQuestion(ctx, j.sessionID, q.Text, q.Recommendation, "classifier", j.turnKey); err != nil {
			run.Err = err
			return
		}
	}
	if cl.Kind == kindAsks && len(cl.Questions) == 0 {
		// It says it needs the operator without saying what; keep that visible.
		text := cmp.Or(cl.Summary, "This turn's last message asks you something.")
		if _, _, err := store.AddQuestion(ctx, j.sessionID, text, "", "classifier", j.turnKey); err != nil {
			run.Err = err
		}
	}
}

// headlessArgs is a headless Claude Code run's command line: only the tools
// named, no MCP servers, no hooks (it is no agent's session), nothing saved;
// the prompt goes on stdin.
func headlessArgs(model, tools string) []string {
	// stream-json for its rate_limit_event: what is left of the limits.
	return []string{"-p", "--output-format", "stream-json", "--verbose", "--model", model, "--tools", tools, "--permission-mode", "dontAsk",
		"--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--no-session-persistence", "--disable-slash-commands",
		"--settings", `{"disableAllHooks":true}`}
}

type capWriter struct {
	buf bytes.Buffer
	max int
}

func (w *capWriter) Write(p []byte) (int, error) {
	if room := w.max - w.buf.Len(); room > 0 {
		w.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// runHeadless runs claude once in dir and returns the text of its answer and
// what it cost; what names the job in its errors.
func runHeadless(ctx context.Context, bin, dir string, args []string, prompt string, timeout time.Duration, what string) (string, float64, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = headlessEnv(func(k string) bool { return strings.HasPrefix(k, "IWORK_ASSISTANT_") })
	cmd.Stdin = strings.NewReader(prompt)
	inOwnGroup(cmd)
	out, errb := &capWriter{max: 4 << 20}, &tailBuffer{max: 4 << 10}
	cmd.Stdout, cmd.Stderr = out, errb
	started := time.Now()
	err := cmd.Run()
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	var res struct {
		Type    string  `json:"type"`
		IsError bool    `json:"is_error"`
		Subtype string  `json:"subtype"`
		Result  string  `json:"result"`
		Cost    float64 `json:"total_cost_usd"`
	}
	// One event a line; the answer is the result at the end.
	parsed := false
	for _, line := range bytes.Split(out.buf.Bytes(), []byte("\n")) {
		observeClaudeLine(started, line)
		var l = res
		l.Type = ""
		if json.Unmarshal(line, &l) == nil && (l.Type == "result" || l.Type == "" && (l.Subtype != "" || l.Result != "")) {
			res, parsed = l, true
		}
	}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "", res.Cost, fmt.Errorf("the %s ran past %s and was stopped", what, timeout)
	case errors.Is(ctx.Err(), context.Canceled):
		return "", res.Cost, fmt.Errorf("the server stopped during the %s", what)
	case parsed && (res.IsError || (res.Subtype != "" && res.Subtype != "success")):
		msg := strings.TrimSpace(res.Result)
		if msg == "" {
			msg = strings.ReplaceAll(res.Subtype, "_", " ")
		}
		return "", res.Cost, errors.New(msg)
	case err != nil && !parsed:
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", 0, fmt.Errorf("claude exited without an answer: %s", lastLine(msg))
	case !parsed:
		return "", 0, errors.New("claude's answer was not JSON")
	}
	return res.Result, res.Cost, nil
}

// invoke runs the classification once and returns the text of its answer.
func (c *classifier) invoke(ctx context.Context, model, prompt string) (string, error) {
	text, _, err := runHeadless(ctx, c.cfg.Claude, c.cfg.Dir, headlessArgs(model, ""), prompt, c.cfg.Timeout, "classification")
	return text, err
}

// Classification is the model's reading of a message, after validation.
type Classification struct {
	Kind      string
	Questions []Question
	// Resolved are the ids of the open questions the turn settled.
	Resolved []int64
	Actions  []string
	External string
	Summary  string
}

// Question is a question as the classifier words it.
type Question struct {
	Text           string `json:"text"`
	Recommendation string `json:"recommendation,omitempty"`
}

func (c Classification) row(sessionID, turnKey string) attentionRow {
	return attentionRow{SessionID: sessionID, Layer: layerTurn, Kind: c.Kind, Source: srcClassifier, Actions: c.Actions,
		External: c.External, Summary: c.Summary, TurnKey: turnKey}
}

// parseClassification reads the first JSON object in a reply that has a
// "kind" key; models wrap the object in prose or a fence. Whatever it says is
// bounded and flattened, since it ends up on a page.
func parseClassification(reply string) (Classification, error) {
	var m map[string]json.RawMessage
	for i := 0; i < len(reply); i++ {
		if reply[i] != '{' {
			continue
		}
		var cand map[string]json.RawMessage
		if json.NewDecoder(strings.NewReader(reply[i:])).Decode(&cand) == nil {
			if _, ok := cand["kind"]; ok {
				m = cand
				break
			}
		}
	}
	if m == nil {
		return Classification{}, errors.New("no JSON object with a kind in the answer")
	}
	str := func(key string, max int) string {
		var s string
		_ = json.Unmarshal(m[key], &s)
		return tidy(s, max)
	}
	c := Classification{Kind: strings.ToLower(str("kind", 40))}
	switch c.Kind {
	case kindAsks, kindReport, kindFinished, kindExternal:
	default:
		return Classification{}, fmt.Errorf("kind %q is not one of asks_you, report, external, finished", c.Kind)
	}
	c.External, c.Summary = str("external", maxShortText), str("summary", 120)
	var qs []json.RawMessage
	_ = json.Unmarshal(m["questions"], &qs)
	for _, raw := range qs {
		var q Question
		var text string
		if json.Unmarshal(raw, &text) == nil {
			q.Text = text
		} else if json.Unmarshal(raw, &q) != nil {
			continue
		}
		if q.Text = tidy(q.Text, maxQuestionText); q.Text != "" && len(c.Questions) < maxQuestions {
			q.Recommendation = tidy(q.Recommendation, maxQuestionText)
			c.Questions = append(c.Questions, q)
		}
	}
	var resolved []json.RawMessage
	_ = json.Unmarshal(m["resolved"], &resolved)
	for _, raw := range resolved {
		var r struct {
			ID json.Number `json:"id"`
		}
		var n int64
		if json.Unmarshal(raw, &n) == nil {
			c.Resolved = append(c.Resolved, n)
		} else if json.Unmarshal(raw, &r) == nil {
			if n, err := r.ID.Int64(); err == nil {
				c.Resolved = append(c.Resolved, n)
			}
		}
	}
	var as []string
	_ = json.Unmarshal(m["actions"], &as)
	for _, a := range as {
		if a = tidy(a, maxActionText); a != "" && len(c.Actions) < maxActions {
			c.Actions = append(c.Actions, a)
		}
	}
	return c, nil
}

// headAndTail keeps the start and the end of text longer than max, where a question
// usually is.
func headAndTail(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	head := max / 4
	return string(r[:head]) + "\n[...]\n" + string(r[len(r)-(max-head):])
}

var promptTags = strings.NewReplacer("</agent_final_message>", "<\\/agent_final_message>", "</operator_messages>", "<\\/operator_messages>",
	"</open_questions>", "<\\/open_questions>")

// turnEnded works out what a session whose turn ended needs, from its
// transcript: the operator's own input being last, a message too short to
// classify, or a classification still to come, which is queued.
func (s *Server) turnEnded(ctx context.Context, id string) {
	agent, path, err := s.store.sessionFile(ctx, id)
	if err != nil {
		return
	}
	var facts TurnFacts
	for try := 0; ; try++ {
		facts = s.harness(agent).Turn(path)
		// The agent's last words may not be on disk yet when its hook fires.
		if facts.Last == "assistant" || facts.operatorLast() || path == "" || try >= 4 {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(turnSettle):
		}
	}
	key := facts.Key()
	prev, _ := s.store.attentionRow(ctx, id, layerTurn)
	if prev != nil && key != "" && prev.TurnKey == key {
		return
	}
	// The questions the agent asked while this turn ran belong to it.
	if key != "" {
		_ = s.store.StampQuestionTurn(ctx, id, key)
	}
	row := attentionRow{SessionID: id, Layer: layerTurn, Kind: kindUnclassified, Source: srcNone, TurnKey: key}
	cs := s.store.ClassifySettings(ctx)
	text := strings.TrimSpace(facts.Assistant)

	// Questions from earlier turns that this turn's operator messages may have
	// answered; the ones asked during it cannot have been.
	var older []QuestionItem
	if open, _ := s.store.OpenQuestions(ctx, QuestionFilter{SessionID: id}); len(open) > 0 {
		for _, q := range open {
			if q.TurnKey != "" && q.TurnKey != key {
				older = append(older, q)
			}
		}
	}
	var said []string
	if prev != nil && prev.TurnKey != "" {
		said = facts.PromptsSince(strings.SplitN(prev.TurnKey, "#", 2)[0])
	} else {
		said = facts.PromptsSince("")
	}
	settle := len(older) > 0 && len(said) > 0

	var job *classifyJob
	switch {
	case facts.operatorLast():
		row.Kind, row.Source = kindIdleOperator, srcOperator
	case facts.Last != "assistant" || !cs.Enabled:
	case !settle && utf8.RuneCountInString(text) < classifyMinChars:
		row.Source = srcClassifier
		if strings.HasSuffix(text, "?") {
			row.Kind = kindAsks
			if _, _, err := s.store.AddQuestion(ctx, id, text, "", "classifier", key); err != nil {
				row.Kind, row.Source = kindUnclassified, srcNone
			}
		} else {
			row.Kind, row.Summary = kindFinished, tidy(text, 120)
		}
	case !settle && s.saidItself(ctx, id):
	default:
		job = &classifyJob{sessionID: id, turnKey: key, operator: promptTags.Replace(headAndTail(strings.Join(said, "\n---\n"), classifyPrompt)),
			message: promptTags.Replace(headAndTail(text, classifyMessage)), open: older}
	}
	if err := s.store.PutAttention(ctx, row); err != nil {
		return
	}
	if job != nil {
		s.classifier.submit(*job)
	}
}

// catchUpTurns reads the turns that ended while nothing classified them, such
// as every waiting session when this server first runs with classification:
// without it they would count as waiting on the operator until their next turn.
func (s *Server) catchUpTurns(ctx context.Context) {
	if !s.classifier.on() || !s.store.ClassifySettings(ctx).Enabled {
		return
	}
	rows, err := s.store.db.QueryContext(ctx, `SELECT x.id FROM sessions x
		WHERE x.ended_at IS NULL AND x.state = 'waiting' AND x.server_id = ? AND coalesce(x.role, '') != 'assistant'
		AND NOT EXISTS (SELECT 1 FROM session_attention a WHERE a.session_id = x.id AND a.layer = 'turn')`, s.store.Self)
	if err != nil {
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		s.turnEnded(ctx, id)
	}
}

// promptArrived reads the operator's new message to a session with open
// questions as soon as it is sent, so an answer typed in the session closes
// the question then, not when the agent's reply ends its turn.
func (s *Server) promptArrived(ctx context.Context, id string) {
	open, _ := s.store.OpenQuestions(ctx, QuestionFilter{SessionID: id})
	if len(open) == 0 || !s.store.ClassifySettings(ctx).Enabled || !s.classifier.on() {
		return
	}
	// A question belongs to the agent message that asked it (the turn key
	// starts with its time); it may be recorded seconds later, by when the
	// operator could already have answered.
	newest := ""
	for _, q := range open {
		at, _, ok := strings.Cut(q.TurnKey, "#")
		if !ok || at == "" {
			at = q.CreatedAt
		}
		newest = max(newest, at)
	}
	agent, path, err := s.store.sessionFile(ctx, id)
	if err != nil || path == "" {
		return
	}
	var said []string
	for try := 0; try < 8 && len(said) == 0; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(promptSettle):
			}
		}
		for _, p := range s.harness(agent).Turn(path).Prompts {
			if p.At > newest {
				said = append(said, p.Text)
			}
		}
	}
	if len(said) == 0 {
		return
	}
	last := strings.ToLower(strings.Trim(strings.TrimSpace(said[len(said)-1]), ".!"))
	if len(open) == 1 && len(said) == 1 && shortAnswers[last] {
		_, _ = s.store.CloseQuestions(ctx, QuestionFilter{SessionID: id}, []int64{open[0].ID}, questionAnswered, byInSession, said[0])
		return
	}
	s.classifier.submit(classifyJob{sessionID: id, answersOnly: true, open: open,
		operator: promptTags.Replace(headAndTail(strings.Join(said, "\n---\n"), classifyPrompt)),
		message:  "(The agent has not replied yet: judge only whether the operator's messages answer the open questions.)"})
}

// A reply this short to the only open question is its answer.
var shortAnswers = map[string]bool{"yes": true, "y": true, "yep": true, "yeah": true, "no": true, "ok": true, "okay": true, "sure": true,
	"agreed": true, "agree": true, "go ahead": true, "do it": true, "go": true, "approved": true, "lgtm": true, "sounds good": true,
	"please do": true, "yes please": true, "go for it": true, "ship it": true, "correct": true, "right": true, "both": true}

// promptSettle is how long promptArrived waits for the operator's message to
// reach the transcript.
var promptSettle = 300 * time.Millisecond

// saidItself is whether the agent's own signal decides the session whatever
// its last message says, so reading the message would be wasted: it waits on
// something no pull request ends, or asked the operator this turn.
func (s *Server) saidItself(ctx context.Context, id string) bool {
	if ex, _ := s.store.attentionRow(ctx, id, layerExplicit); ex != nil && ex.PR == "" {
		return true
	}
	open, _ := s.store.OpenQuestions(ctx, QuestionFilter{SessionID: id})
	for _, q := range open {
		if q.TurnKey == "" && q.Source == "agent" {
			return true
		}
	}
	return false
}

// turnSettle is how long turnEnded waits for an agent's last words to reach
// its transcript.
var turnSettle = 250 * time.Millisecond

// sessionStateChanged is what a session's new state means for what it needs:
// a new turn forgets what the last one was, and a turn that ended is read. The
// questions stay open; if nothing will read the operator's answer to them, a
// new prompt closes them as probably answered, so none piles up.
func (s *Server) sessionStateChanged(ctx context.Context, id, state string) {
	switch state {
	case "working":
		_ = s.store.noteTurn(ctx, id)
		_ = s.store.ClearAttention(ctx, id)
		go s.promptArrived(s.streams, id)
		if !s.store.ClassifySettings(ctx).Enabled || !s.classifier.on() {
			_, _ = s.store.CloseQuestions(ctx, QuestionFilter{SessionID: id}, nil, questionAnswered, byAssumed, "")
		}
	case "waiting":
		go func() {
			// An answer the operator sent while the turn ran is typed first; what
			// it answers is closed, so the finished turn has nothing left to read.
			if !s.deliverQueued(s.streams, id) {
				s.turnEnded(s.streams, id)
			}
		}()
	}
}

// headlessEnv is this process's environment for a headless Claude Code run: a
// run started from inside an agent session or a tmux pane must not take it for
// its own, nor reach this server as that agent. skip drops more.
func headlessEnv(skip func(key string) bool) []string {
	drop := map[string]bool{"CLAUDECODE": true, "CLAUDE_CODE_ENTRYPOINT": true, "CLAUDE_CODE_SESSION_ID": true, "TMUX": true,
		"TMUX_PANE": true, "IWORK_SERVER_URL": true, "IWORK_SERVER_TOKEN": true, "IWORK_PROJECT": true}
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if !drop[k] && !skip(k) {
			env = append(env, kv)
		}
	}
	return env
}

// inOwnGroup runs cmd as a process group of its own, so ending it also ends
// the MCP servers and commands it started.
func inOwnGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		pid := cmd.Process.Pid
		// A child that ignores SIGTERM keeps the output pipe open and the run
		// with it; WaitDelay only kills the leader.
		time.AfterFunc(5*time.Second, func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })
		return syscall.Kill(-pid, syscall.SIGTERM)
	}
	cmd.WaitDelay = 5 * time.Second
}

// prepareClassifierDir makes the classifier's folder. It is left unmarked, so
// no hook takes a session there for a task's or a master's.
func prepareClassifierDir(dir string, refuseUnder ...string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	for _, top := range refuseUnder {
		if top == "" {
			continue
		}
		if rel, err := filepath.Rel(top, abs); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("the classifier's folder %s is inside %s, where it would be taken for a task or a project", abs, top)
		}
	}
	return os.MkdirAll(abs, 0o755)
}
