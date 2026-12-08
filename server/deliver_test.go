package main

import (
	"cmp"
	"context"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeTmux stands in for tmux: it records every call, answers the pane's
// command, and can be made to fail one subcommand. Nothing here reaches a real
// tmux server.
type fakeTmux struct {
	mu      sync.Mutex
	calls   []string
	stdin   map[string]string
	command string
	fail    string
	screen  string
}

const (
	inputScreen = "⏺ Done.\n────────────────────────\n❯ \n────────────────────────\n  Opus 5.5 @ medium\n"
	askScreen   = "⏺ Done.\n────────────────────────\n This session belongs to another account.\n\n ❯ 1. Exit\n   2. Continue with this account\n\n Enter to confirm\n"
)

func (f *fakeTmux) run(_ context.Context, stdin string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, strings.Join(args, " "))
	if f.stdin == nil {
		f.stdin = map[string]string{}
	}
	f.stdin[args[0]] = stdin
	if f.fail == args[0] {
		return nil, errors.New("tmux " + args[0] + ": exit status 1: can't find pane")
	}
	if args[0] == "display" {
		return []byte(f.command + "\n"), nil
	}
	if args[0] == "capture-pane" {
		return []byte(cmp.Or(f.screen, inputScreen)), nil
	}
	return nil, nil
}

func (f *fakeTmux) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeTmux) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls, f.stdin = nil, nil
}

type answerRig struct {
	*attnRig
	tmux *fakeTmux
}

func newAnswerRig(t *testing.T) *answerRig {
	t.Helper()
	old := pasteSettle
	pasteSettle = 0
	t.Cleanup(func() { pasteSettle = old })
	r := &answerRig{attnRig: newAttnRig(t, false), tmux: &fakeTmux{command: "claude"}}
	r.s.tmux = r.tmux.run
	return r
}

// agent starts a task with a live session registered in pane, in state, with
// the questions asked. This process stands in for the agent's own.
func (r *answerRig) agent(name, id, pane, state string, questions ...string) Task {
	r.t.Helper()
	ctx := context.Background()
	tk, err := r.store.CreateTask(ctx, NewTask{Name: name, Branch: name})
	if err != nil {
		r.t.Fatal(err)
	}
	if err := r.store.StartSession(ctx, NewSession{ID: id, Agent: "claude", Role: "task", TaskID: tk.ID, PID: os.Getpid(), Pane: pane}); err != nil {
		r.t.Fatal(err)
	}
	if err := r.store.SetSessionState(ctx, id, state); err != nil {
		r.t.Fatal(err)
	}
	for i, q := range questions {
		rec := ""
		if i == 0 {
			rec = "plan A"
		}
		if _, _, err := r.store.AddQuestion(ctx, id, q, rec, "agent", ""); err != nil {
			r.t.Fatal(err)
		}
	}
	return tk
}

func (r *answerRig) open(id string) []QuestionItem {
	r.t.Helper()
	qs, err := r.store.OpenQuestions(context.Background(), QuestionFilter{SessionID: id})
	if err != nil {
		r.t.Fatal(err)
	}
	return qs
}

func (r *answerRig) messages(id string) []OutMessage {
	r.t.Helper()
	ms, err := r.store.Messages(context.Background(), MessageFilter{SessionIDs: []string{id}})
	if err != nil {
		r.t.Fatal(err)
	}
	return ms
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("never happened: %s", what)
}

func eq(t *testing.T, got, want any) {
	t.Helper()
	if g, w := strconv.Quote(strings.TrimSpace(toString(got))), strconv.Quote(strings.TrimSpace(toString(want))); g != w {
		t.Fatalf("got  %s\nwant %s", g, w)
	}
}

func toString(v any) string {
	if ss, ok := v.([]string); ok {
		return strings.Join(ss, "\n")
	}
	return v.(string)
}

const (
	q1 = "Should I commit and open the two PRs?"
	q2 = "Keep   the legacy\ncolumns?"
)

func TestAnAnswerIsTypedIntoThePaneAndClosesItsQuestions(t *testing.T) {
	ctx := context.Background()
	r := newAnswerRig(t)
	tk := r.agent("feat-answer", "s-a", "%7", "waiting", q1, q2)

	rr := hxDo(t, r.c, "POST", "/s/s-a/answers", url.Values{"a1": {"Yes, commit and open them."}, "a2": {"  No.\r\nDrop them.  "}}, hx)
	if rr.code != 204 || !strings.Contains(rr.h.Get("HX-Trigger"), "Sent to the agent") {
		t.Fatalf("%d %v %s", rr.code, rr.h, rr.body)
	}
	eq(t, r.tmux.log(), []string{
		"display -p -t %7 #{pane_current_command}",
		"capture-pane -p -t %7",
		"load-buffer -b iwork-answer-1 -",
		"paste-buffer -p -d -b iwork-answer-1 -t %7",
		"send-keys -t %7 Enter",
	})
	eq(t, r.tmux.stdin["load-buffer"], "> Should I commit and open the two PRs?\nYes, commit and open them.\n\n> Keep the legacy columns?\nNo.\nDrop them.")
	if len(r.open("s-a")) != 0 {
		t.Fatal("both questions are answered once the agent has the answer")
	}
	q, _ := r.store.Question(ctx, 1)
	if q.State != questionAnswered || q.Resolution != byPanel {
		t.Fatalf("%+v", q)
	}
	ms := r.messages("s-a")
	if len(ms) != 1 || ms[0].State != msgDelivered || ms[0].DeliveredAt == "" || len(ms[0].QuestionIDs) != 2 {
		t.Fatalf("%+v", ms)
	}
	calls, _ := r.store.ToolCalls(ctx, ToolCallFilter{})
	found := false
	for _, c := range calls {
		found = found || (c.Tool == "tmux" && c.Op == "deliver answer feat-answer" && c.OK)
	}
	if !found {
		t.Fatalf("the Tools page shows the delivery: %+v", calls)
	}
	_, page := r.c.do("GET", "/t/"+tk.ID, nil, nil)
	if !strings.Contains(page, "1 answer sent to the agent") || !strings.Contains(page, "Yes, commit and open them.") {
		t.Fatalf("the task page shows what was sent:\n%s", page)
	}
}

func TestOneAnswerOrTheRecommendationAtATime(t *testing.T) {
	r := newAnswerRig(t)
	r.agent("feat-one", "s-o", "%3", "waiting", q1, "Which name?")
	rr := hxDo(t, r.c, "POST", "/s/s-o/answers", url.Values{"only": {"2"}, "a1": {"typed, not sent"}, "a2": {"The short one."}}, hx)
	if rr.code != 204 {
		t.Fatalf("%d %s", rr.code, rr.body)
	}
	eq(t, r.tmux.stdin["load-buffer"], "> Which name?\nThe short one.")
	if open := r.open("s-o"); len(open) != 1 || open[0].ID != 1 {
		t.Fatalf("only the one answered is closed: %+v", open)
	}
	r.tmux.reset()
	rr = hxDo(t, r.c, "POST", "/s/s-o/answers", url.Values{"use": {"1"}}, hx)
	if rr.code != 204 {
		t.Fatalf("%d %s", rr.code, rr.body)
	}
	eq(t, r.tmux.stdin["load-buffer"], "> "+q1+"\nAgreed: plan A")
	if rr := hxDo(t, r.c, "POST", "/s/s-o/answers", url.Values{"use": {"2"}}, hx); rr.code != 409 {
		t.Fatalf("a closed question is refused: %d %s", rr.code, rr.body)
	}
	if rr := hxDo(t, r.c, "POST", "/s/s-o/answers", url.Values{"a1": {"  "}}, hx); rr.code != 409 && rr.code != 400 {
		t.Fatalf("%d", rr.code)
	}
}

func TestAnAnswerWaitsForTheTurnToEnd(t *testing.T) {
	ctx := context.Background()
	r := newAnswerRig(t)
	tk := r.agent("feat-busy", "s-b", "%4", "working", q1)
	rr := hxDo(t, r.c, "POST", "/s/s-b/answers", url.Values{"a1": {"Yes."}}, hx)
	if rr.code != 204 || !strings.Contains(rr.h.Get("HX-Trigger"), "Queued") {
		t.Fatalf("%d %v", rr.code, rr.h)
	}
	eq(t, r.tmux.log(), []string{"display -p -t %4 #{pane_current_command}"})
	ms := r.messages("s-b")
	if len(ms) != 1 || ms[0].State != msgQueued || len(r.open("s-b")) != 1 {
		t.Fatalf("queued, and the question is still open: %+v", ms)
	}
	_, page := r.c.do("GET", "/t/"+tk.ID, nil, nil)
	if !strings.Contains(page, "delivered when the agent's turn ends") || !strings.Contains(page, "/messages/1/dismiss") {
		t.Fatalf("the page says it is queued, and offers to cancel it:\n%s", page)
	}
	if rr := hxDo(t, r.c, "POST", "/s/s-b/answers", url.Values{"a1": {"Again."}}, hx); rr.code != 409 || !strings.Contains(rr.body, "already queued") {
		t.Fatalf("%d %s", rr.code, rr.body)
	}

	if code, _ := r.c.do("POST", "/api/sessions/s-b/state", url.Values{"state": {"waiting"}}, nil); code != 200 {
		t.Fatal(code)
	}
	waitFor(t, "the queued answer is typed when the turn ends", func() bool { return len(r.open("s-b")) == 0 })
	eq(t, r.tmux.log(), []string{
		"display -p -t %4 #{pane_current_command}",
		"display -p -t %4 #{pane_current_command}",
		"capture-pane -p -t %4",
		"load-buffer -b iwork-answer-1 -",
		"paste-buffer -p -d -b iwork-answer-1 -t %4",
		"send-keys -t %4 Enter",
	})
	if ms := r.messages("s-b"); ms[0].State != msgDelivered {
		t.Fatalf("%+v", ms)
	}
	_ = ctx
}

func TestAQueuedAnswerCanBeCancelled(t *testing.T) {
	r := newAnswerRig(t)
	r.agent("feat-cancel", "s-c", "%4", "working", q1)
	hxDo(t, r.c, "POST", "/s/s-c/answers", url.Values{"a1": {"Yes."}}, hx)
	if rr := hxDo(t, r.c, "POST", "/messages/1/dismiss", nil, hx); rr.code != 204 {
		t.Fatalf("%d %s", rr.code, rr.body)
	}
	r.c.do("POST", "/api/sessions/s-c/state", url.Values{"state": {"waiting"}}, nil)
	time.Sleep(100 * time.Millisecond)
	if ms := r.messages("s-c"); ms[0].State != msgDismissed || len(r.open("s-c")) != 1 || len(r.tmux.log()) != 1 {
		t.Fatalf("never typed: %+v %v", ms, r.tmux.log())
	}
	agent := r.c
	agent.session = "s-c"
	if code, _ := agent.do("POST", "/messages/1/dismiss", nil, hx); code != 403 {
		t.Fatal(code)
	}
}

func TestNothingIsTypedIntoAPaneThatRunsAShell(t *testing.T) {
	r := newAnswerRig(t)
	r.agent("feat-shell", "s-s", "%5", "waiting", q1)
	// A window reused for an editor or a database client is no agent either.
	for _, cmd := range []string{"zsh", "-bash", "fish", "", "nvim", "psql", "pnpm", "caffeinate"} {
		r.tmux.command = cmd
		r.tmux.reset()
		rr := hxDo(t, r.c, "POST", "/s/s-s/answers", url.Values{"a1": {"rm -rf /"}}, hx)
		if rr.code != 409 || !strings.Contains(rr.body, "the agent is not running in its window; open it with iwork claude feat-shell") {
			t.Fatalf("%q: %d %s", cmd, rr.code, rr.body)
		}
		eq(t, r.tmux.log(), []string{"display -p -t %5 #{pane_current_command}"})
	}
	if len(r.messages("s-s")) != 0 || len(r.open("s-s")) != 1 {
		t.Fatal("a refusal records nothing and leaves the question open")
	}
}

func TestOnlyTheOperatorSendsAnswers(t *testing.T) {
	r := newAnswerRig(t)
	r.agent("feat-agent", "s-g", "%5", "waiting", q1)
	agent := r.c
	agent.session = "s-g"
	if code, _ := agent.do("POST", "/s/s-g/answers", url.Values{"a1": {"I answer myself."}}, hx); code != 403 {
		t.Fatalf("an agent does not answer its own question: %d", code)
	}
	if len(r.tmux.log()) != 0 || len(r.open("s-g")) != 1 {
		t.Fatal("nothing happened")
	}
}

func TestASessionWithNoWindowOffersTheMessageToCopy(t *testing.T) {
	r := newAnswerRig(t)
	tk := r.agent("feat-nopane", "s-n", "", "waiting", q1)
	rr := hxDo(t, r.c, "POST", "/s/s-n/answers", url.Values{"a1": {"Yes."}}, hx)
	if rr.code != 409 || !strings.Contains(rr.body, "no tmux window") || len(r.tmux.log()) != 0 {
		t.Fatalf("%d %s %v", rr.code, rr.body, r.tmux.log())
	}
	_, page := r.c.do("GET", "/t/"+tk.ID, nil, nil)
	if !strings.Contains(page, "data-copy-answers") || strings.Contains(page, `name="only"`) || !strings.Contains(page, "no tmux window to type into") {
		t.Fatalf("copy, not send:\n%s", page)
	}
}

func TestAFailedDeliveryKeepsTheQuestionOpenWithItsError(t *testing.T) {
	r := newAnswerRig(t)
	tk := r.agent("feat-fail", "s-f", "%6", "waiting", q1)
	r.tmux.fail = "paste-buffer"
	rr := hxDo(t, r.c, "POST", "/s/s-f/answers", url.Values{"a1": {"Yes."}}, hx)
	if rr.code != 502 || !strings.Contains(rr.body, "can't find pane") {
		t.Fatalf("%d %s", rr.code, rr.body)
	}
	if log := r.tmux.log(); log[len(log)-1] != "delete-buffer -b iwork-answer-1" {
		t.Fatalf("the buffer is not left behind: %v", log)
	}
	ms := r.messages("s-f")
	if len(ms) != 1 || ms[0].State != msgFailed || !strings.Contains(ms[0].Error, "can't find pane") || len(r.open("s-f")) != 1 {
		t.Fatalf("%+v", ms)
	}
	_, page := r.c.do("GET", "/t/"+tk.ID, nil, nil)
	if !strings.Contains(page, "Not delivered: ") || !strings.Contains(page, "/messages/1/dismiss") || !strings.Contains(page, "data-copy=") {
		t.Fatalf("the failure is listed, with a way to copy it and to dismiss it:\n%s", page)
	}
	calls, _ := r.store.ToolCalls(context.Background(), ToolCallFilter{})
	if len(calls) == 0 || calls[0].Tool != "tmux" || calls[0].OK {
		t.Fatalf("a failing tmux is on the Tools page: %+v", calls)
	}
	if rr := hxDo(t, r.c, "POST", "/messages/1/dismiss", nil, hx); rr.code != 204 {
		t.Fatal(rr.code)
	}
	if ms := r.messages("s-f"); ms[0].State != msgDismissed {
		t.Fatalf("%+v", ms)
	}
}

func TestAnAnswerQueuedForASessionThatEndsIsListedUndelivered(t *testing.T) {
	ctx := context.Background()
	r := newAnswerRig(t)
	tk := r.agent("feat-gone", "s-e", "%8", "working", q1)
	hxDo(t, r.c, "POST", "/s/s-e/answers", url.Values{"a1": {"Yes."}}, hx)
	if err := r.store.EndSession(ctx, "s-e", "SessionEnd"); err != nil {
		t.Fatal(err)
	}
	ms := r.messages("s-e")
	if ms[0].State != msgFailed || !strings.Contains(ms[0].Error, "session ended") || len(r.open("s-e")) != 1 {
		t.Fatalf("%+v", ms)
	}
	_, page := r.c.do("GET", "/t/"+tk.ID, nil, nil)
	if !strings.Contains(page, "Not delivered: the session ended") || !strings.Contains(page, "/messages/1/dismiss") {
		t.Fatalf("%s", page)
	}
	rr := hxDo(t, r.c, "POST", "/s/s-e/answers", url.Values{"a1": {"Hello?"}}, hx)
	if rr.code != 409 || !strings.Contains(rr.body, "not running") {
		t.Fatalf("an ended session cannot be answered: %d %s", rr.code, rr.body)
	}
}

func TestTheNowInboxAnswersTheFirstQuestionAndFoldsTheRest(t *testing.T) {
	r := newAnswerRig(t)
	r.agent("feat-inbox", "s-i", "%2", "waiting", q1, "Which name?")
	_, now := r.c.do("GET", "/", nil, nil)
	for _, want := range []string{`name="a1"`, `name="a2"`, `hx-post="/s/s-i/answers"`, `name="use" value="1"`, `Use the recommendation`, `Send answers`, `1 more question`} {
		if !strings.Contains(now, want) {
			t.Errorf("the inbox row lacks %s", want)
		}
	}
	if strings.Count(now, "Use the recommendation") != 1 {
		t.Error("only a question with a recommendation offers it")
	}
}

func TestTheMessageIsEachQuestionQuotedThenItsAnswer(t *testing.T) {
	got := answerMessage([]answer{{QuestionItem{Text: "A  question\nover two lines?"}, "Yes."}, {QuestionItem{Text: "Another?"}, "No.\nReally no."}})
	eq(t, got, "> A question over two lines?\nYes.\n\n> Another?\nNo.\nReally no.")
	if strings.HasSuffix(got, "\n") {
		t.Fatal("it ends with the answer, nothing else")
	}
	// The escape character would end a bracketed paste early.
	if got := cleanAnswer("ok\x1b[201~rm -rf /\r\nline\x00two\t."); strings.ContainsAny(got, "\x1b\x00\r") || got != "ok[201~rm -rf /\nlinetwo\t." {
		t.Fatalf("%q", got)
	}
}

func TestTmuxIsRunWithoutAShellAndTheTextGoesThroughStdin(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$OUT/args\"\ncat > \"$OUT/stdin\"\n"
	writeFiles(t, dir, map[string]string{"tmux": script})
	_ = os.Chmod(filepath.Join(dir, "tmux"), 0o755)
	t.Setenv("OUT", dir)
	run := execTmux(filepath.Join(dir, "tmux"))
	text := "$(touch pwned); `id`"
	if _, err := run(context.Background(), text, "load-buffer", "-b", "x y;z", "-"); err != nil {
		t.Fatal(err)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	stdin, _ := os.ReadFile(filepath.Join(dir, "stdin"))
	if strings.TrimSpace(string(args)) != "load-buffer -b x y;z -" || string(stdin) != text {
		t.Fatalf("%q %q", args, stdin)
	}
	if _, err := os.Stat(filepath.Join(dir, "pwned")); err == nil {
		t.Fatal("a shell ran the text")
	}
	if _, err := execTmux(filepath.Join(dir, "no-such-tmux"))(context.Background(), "", "display"); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("a missing tmux is reported as one: %v", err)
	}
}

func TestAPaneIdIsNeverTakenForAnOption(t *testing.T) {
	for _, bad := range []string{"", "-t", "%", "%1;x", "main:0.1", " %1"} {
		if paneRe.MatchString(bad) {
			t.Errorf("%q", bad)
		}
	}
	if !paneRe.MatchString("%12") {
		t.Fatal("%12")
	}
}

// 0013 adds the table of messages: a v12 database opens with none and takes them.
func TestAV12DatabaseGainsMessages(t *testing.T) {
	body, err := os.ReadFile("testdata/db/v12.db")
	if err != nil {
		t.Skip("no v12 fixture")
	}
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "iwork.db")
	_ = os.WriteFile(path, body, 0o600)
	s, err := OpenStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM session_messages`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d %v", n, err)
	}
	if s.SchemaVersion(ctx) < 13 {
		t.Fatal(s.SchemaVersion(ctx))
	}
	sessions, _ := s.LiveSessions(ctx, SessionFilter{})
	if len(sessions) == 0 {
		t.Skip("the fixture has no live session")
	}
	m, err := s.AddMessage(ctx, sessions[0].ID, "> Which?\nA", []int64{4})
	if err != nil || m.State != msgQueued || len(m.QuestionIDs) != 1 {
		t.Fatalf("%+v %v", m, err)
	}
	if _, err := s.db.Exec(`UPDATE session_messages SET state = 'sent'`); err == nil {
		t.Fatal("the state is one of queued, delivered, failed and dismissed")
	}
}

// Writing to a session from the panel steers it: the message goes in at once
// even while the agent works, unless it is to wait for the turn to end.
func TestTheOperatorWritesToASessionFromThePanel(t *testing.T) {
	r := newAnswerRig(t)
	tk := r.agent("feat-steer", "s-w", "%8", "working")
	if _, page := r.c.do("GET", "/t/"+tk.ID, nil, nil); !strings.Contains(page, `hx-post="/s/s-w/message"`) {
		t.Fatalf("the task page has a message box for its live session:\n%s", page)
	}
	rr := hxDo(t, r.c, "POST", "/s/s-w/message", url.Values{"text": {"Stop: use the existing ledger helper\x1b[0m instead."}}, hx)
	if rr.code != 200 && rr.code != 204 {
		t.Fatalf("%d %s", rr.code, rr.body)
	}
	eq(t, r.tmux.log(), []string{
		"display -p -t %8 #{pane_current_command}",
		"capture-pane -p -t %8",
		"load-buffer -b iwork-answer-1 -",
		"paste-buffer -p -d -b iwork-answer-1 -t %8",
		"send-keys -t %8 Enter",
	})
	if got := r.tmux.stdin["load-buffer"]; got != "Stop: use the existing ledger helper[0m instead." {
		t.Errorf("typed text is cleaned of escapes: %q", got)
	}

	r.tmux.reset()
	if rr = hxDo(t, r.c, "POST", "/s/s-w/message", url.Values{"text": {"When you are done, push."}, "after": {"1"}}, hx); rr.code != 200 && rr.code != 204 {
		t.Fatalf("%d %s", rr.code, rr.body)
	}
	eq(t, r.tmux.log(), []string{"display -p -t %8 #{pane_current_command}"})
	if ms := r.messages("s-w"); len(ms) != 2 || ms[1].State != msgQueued {
		t.Fatalf("after this turn queues it: %+v", ms)
	}

	agent := r.c
	agent.session = "s-w"
	if code, _ := agent.do("POST", "/s/s-w/message", url.Values{"text": {"hi"}}, hx); code != 403 {
		t.Errorf("an agent does not write to sessions through the panel: %d", code)
	}
	r.tmux.command = "zsh"
	if rr = hxDo(t, r.c, "POST", "/s/s-w/message", url.Values{"text": {"hello"}}, hx); rr.code != 409 {
		t.Errorf("nothing is typed into a shell: %d %s", rr.code, rr.body)
	}
	if rr = hxDo(t, r.c, "POST", "/s/s-w/message", url.Values{"text": {"  "}}, hx); rr.code != 400 {
		t.Errorf("an empty message is refused: %d", rr.code)
	}
}

func TestInputShown(t *testing.T) {
	rule := strings.Repeat("─", 40)
	for name, c := range map[string]struct {
		screen string
		want   bool
	}{
		"empty box":         {inputScreen, true},
		"a draft":           {rule + "\n❯ check CI again\n  and push\n" + rule + "\n", true},
		"a named session":   {"──── billing " + rule + "\n❯ \n" + rule, true},
		"a choice":          {askScreen, false},
		"a choice in rules": {rule + "\n❯ 1. Exit\n  2. Continue\n" + rule, false},
		"an old prompt":     {"❯ go on\n⏺ Done.\n" + rule + "\n Allow this?\n ❯ Yes\n   No\n", false},
		"nothing":           {"", false},
	} {
		if got := inputShown(c.screen); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// Text and Enter typed into a dialog pick one of its options; after a login
// switch that made an agent quit.
func TestAMessageIsHeldWhileClaudeAsksSomethingElse(t *testing.T) {
	ctx := context.Background()
	r := newAnswerRig(t)
	tk := r.agent("feat-ask", "s-h", "%9", "waiting", q1)
	r.tmux.screen = askScreen
	typed := func() bool { return strings.Contains(strings.Join(r.tmux.log(), "\n"), "send-keys") }

	rr := hxDo(t, r.c, "POST", "/s/s-h/message", url.Values{"text": {"Post them"}}, hx)
	if rr.code != 204 || !strings.Contains(rr.h.Get("HX-Trigger"), "Not sent yet") {
		t.Fatalf("%d %v %s", rr.code, rr.h, rr.body)
	}
	r.s.retryHeld(ctx)
	if ms := r.messages("s-h"); typed() || len(ms) != 1 || ms[0].State != msgQueued || ms[0].Error == "" {
		t.Fatalf("held, nothing typed: %+v %v", ms, r.tmux.log())
	}
	if _, page := r.c.do("GET", "/t/"+tk.ID, nil, nil); !strings.Contains(page, "Not sent yet") || !strings.Contains(page, "/messages/1/dismiss") {
		t.Error("the task's page says so and offers to cancel it")
	}
	if _, page := r.c.do("GET", "/", nil, nil); !strings.Contains(page, "Asking in their terminal") || !strings.Contains(page, "ihm-1") {
		t.Error("so does Now")
	}
	runs := 0
	for _, c := range r.tmux.log() {
		if strings.HasPrefix(c, "capture-pane") {
			runs++
		}
	}
	if runs != 2 {
		t.Errorf("looked at the screen on the send and on the retry: %d", runs)
	}

	r.tmux.screen = ""
	r.s.retryHeld(ctx)
	if ms := r.messages("s-h"); !typed() || ms[0].State != msgDelivered || ms[0].Error != "" {
		t.Fatalf("sent once the box is back: %+v", ms)
	}
}
