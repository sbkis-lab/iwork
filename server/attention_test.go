package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stubClassifier stands in for Claude Code as the classifier runs it: it records
// its argv and stdin, waits if asked, and prints the envelope a test left.
const stubClassifier = `#!/bin/sh
d="$STUB_DIR"
{ for a in "$@"; do printf '%s\0' "$a"; done; printf -- '--end--\0'; } >> "$d/argv"
cat >> "$d/stdin"
printf '\n=====\n' >> "$d/stdin"
[ -f "$d/sleep" ] && sleep "$(cat "$d/sleep")"
cat "$d/envelope"
`

type attnRig struct {
	t         *testing.T
	s         *Server
	store     *Store
	c         client
	dir       string
	claudeDir string
	codexDir  string
}

// newAttnRig is a server whose classifier is the stub (or none).
func newAttnRig(t *testing.T, classifier bool) *attnRig {
	t.Helper()
	dir := t.TempDir()
	old := turnSettle
	turnSettle = 0
	t.Cleanup(func() { turnSettle = old })
	writeFiles(t, dir, map[string]string{"bin/claude": stubClassifier})
	if err := os.Chmod(filepath.Join(dir, "bin", "claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STUB_DIR", dir)
	r := &attnRig{t: t, dir: dir, claudeDir: filepath.Join(dir, "claude-projects"), codexDir: filepath.Join(dir, "codex")}
	for _, d := range []string{r.claudeDir, r.codexDir, filepath.Join(dir, "classifier")} {
		_ = os.MkdirAll(d, 0o755)
	}
	r.store = newStore(t)
	cfg := ServeConfig{ClaudeDir: r.claudeDir, CodexDir: r.codexDir}
	if classifier {
		cfg.Classifier = ClassifierConfig{Claude: filepath.Join(dir, "bin", "claude"), Dir: filepath.Join(dir, "classifier"), Timeout: 20 * time.Second}
	}
	r.s = NewServer(r.store, cfg)
	srv := httptest.NewServer(r.s)
	t.Cleanup(func() {
		r.s.EndStreams()
		srv.Close()
	})
	r.c = client{t: t, base: srv.URL}
	return r
}

// answer is what the stub's next runs reply with, as the model's text.
func (r *attnRig) answer(reply string) {
	r.t.Helper()
	b, _ := json.Marshal(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": reply})
	writeFiles(r.t, r.dir, map[string]string{"envelope": string(b)})
}

func (r *attnRig) runs() [][]string {
	b, _ := os.ReadFile(filepath.Join(r.dir, "argv"))
	if len(b) == 0 {
		return nil
	}
	var out [][]string
	var cur []string
	for _, a := range strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00") {
		if a == "--end--" {
			out = append(out, cur)
			cur = nil
		} else {
			cur = append(cur, a)
		}
	}
	return out
}

func (r *attnRig) stdin() string {
	b, _ := os.ReadFile(filepath.Join(r.dir, "stdin"))
	return string(b)
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 400; i++ {
		if ok() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func cLine(kind, role, ts string, content any) string {
	msg := map[string]any{"role": role, "content": content}
	if kind == "assistant" {
		msg["model"] = "claude-opus-5-5"
	}
	b, _ := json.Marshal(map[string]any{"type": kind, "timestamp": ts, "message": msg})
	return string(b)
}

func cUser(text, ts string) string { return cLine("user", "user", ts, text) }
func cAssistant(text, ts string) string {
	return cLine("assistant", "assistant", ts, []map[string]any{{"type": "text", "text": text}})
}

func cdx(typ, ts string, payload map[string]any) string {
	b, _ := json.Marshal(map[string]any{"timestamp": ts, "type": typ, "payload": payload})
	return string(b)
}

func (r *attnRig) transcript(dir, name string, lines ...string) string {
	r.t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		r.t.Fatal(err)
	}
	return p
}

func (r *attnRig) appendTo(path string, lines ...string) {
	r.t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		r.t.Fatal(err)
	}
	defer f.Close()
	_, _ = f.WriteString(strings.Join(lines, "\n") + "\n")
}

// task makes a task and a live session of agent in it, in state.
func (r *attnRig) task(name, sessionID, agent, transcript, state string) Task {
	r.t.Helper()
	ctx := context.Background()
	tk, err := r.store.CreateTask(ctx, NewTask{Name: name, Branch: name})
	if err != nil {
		r.t.Fatal(err)
	}
	if err := r.store.StartSession(ctx, NewSession{ID: sessionID, Agent: agent, Role: "task", TaskID: tk.ID, Transcript: transcript}); err != nil {
		r.t.Fatal(err)
	}
	if state != "idle" {
		if err := r.store.SetSessionState(ctx, sessionID, state); err != nil {
			r.t.Fatal(err)
		}
	}
	return tk
}

func (r *attnRig) live() map[string]Session {
	r.t.Helper()
	ss, err := r.s.liveSessions(context.Background(), SessionFilter{})
	if err != nil {
		r.t.Fatal(err)
	}
	out := map[string]Session{}
	for _, x := range ss {
		out[x.ID] = x
	}
	return out
}

func (r *attnRig) of(id string) Session {
	r.t.Helper()
	x, ok := r.live()[id]
	if !ok {
		r.t.Fatalf("no live session %s", id)
	}
	return x
}

func (r *attnRig) turnEnded(id string) { r.s.turnEnded(context.Background(), id) }

func tsAt(n int) string { return fmt.Sprintf("2026-12-02T10:%02d:00Z", n) }

const (
	longReport = "I pushed the fix to the branch and the tests I ran locally all pass; the change is small and contained to the export module."
	longAsk    = "The export can go two ways. Which plan should it use, A or B? I recommend A because it keeps the old columns."
)

// A session whose last transcript item is the operator's own input is idle,
// not waiting: a '!' shell command in Claude Code, a message or a shell command
// in Codex. The agent's own text last is still waiting.
func TestTheOperatorsOwnInputLastIsNotWaiting(t *testing.T) {
	r := newAttnRig(t, false)
	bash := r.transcript(r.claudeDir, "master.jsonl",
		cUser("please look at the tests", tsAt(1)), cAssistant(longReport, tsAt(2)),
		cUser("<bash-input>for t in a b c; do echo $t; done</bash-input>", tsAt(4)),
		cUser("<bash-stdout>a b c</bash-stdout><bash-stderr></bash-stderr>", tsAt(5)))
	r.task("claude-bash", "s-bash", "claude", bash, "waiting")
	typed := r.transcript(r.claudeDir, "typed.jsonl", cAssistant(longReport, tsAt(1)), cUser("and also the docs", tsAt(2)))
	r.task("claude-typed", "s-typed", "claude", typed, "waiting")
	agentLast := r.transcript(r.claudeDir, "agent.jsonl", cUser("do it", tsAt(1)), cAssistant(longReport, tsAt(2)))
	r.task("claude-agent", "s-agent", "claude", agentLast, "waiting")
	codexShell := r.transcript(r.codexDir, "rollout-1.jsonl",
		cdx("event_msg", tsAt(1), map[string]any{"type": "agent_message", "message": longReport}),
		cdx("response_item", tsAt(2), map[string]any{"type": "message", "role": "user", "content": []map[string]any{{"type": "input_text", "text": "<user_shell_command>\n<command>ls</command>\n</user_shell_command>"}}}))
	r.task("codex-shell", "s-cx-shell", "codex", codexShell, "waiting")
	codexMsg := r.transcript(r.codexDir, "rollout-2.jsonl",
		cdx("event_msg", tsAt(1), map[string]any{"type": "agent_message", "message": longReport}),
		cdx("event_msg", tsAt(2), map[string]any{"type": "user_message", "message": "one more thing"}))
	r.task("codex-msg", "s-cx-msg", "codex", codexMsg, "waiting")
	codexAgent := r.transcript(r.codexDir, "rollout-3.jsonl",
		cdx("event_msg", tsAt(1), map[string]any{"type": "user_message", "message": "go"}),
		cdx("event_msg", tsAt(2), map[string]any{"type": "agent_message", "message": longReport}))
	r.task("codex-agent", "s-cx-agent", "codex", codexAgent, "waiting")

	for _, id := range []string{"s-bash", "s-typed", "s-cx-shell", "s-cx-msg"} {
		x := r.of(id)
		if x.State != "idle" || x.Attn == nil || x.Attn.Kind != kindIdleOperator || x.Attn.Source != srcOperator || x.Needs() {
			t.Errorf("%s: %q %+v", id, x.State, x.Attn)
		}
	}
	for _, id := range []string{"s-agent", "s-cx-agent"} {
		if x := r.of(id); x.State != "waiting" || !x.Needs() || x.Attn.Kind != kindUnclassified {
			t.Errorf("%s: the agent's own text last is waiting, as before: %q %+v", id, x.State, x.Attn)
		}
	}
	// The command typed after the turn ended is noticed without any hook.
	r.appendTo(agentLast, cUser("<bash-input>git status</bash-input>", tsAt(3)))
	if x := r.of("s-agent"); x.State != "idle" || x.Attn.Kind != kindIdleOperator {
		t.Errorf("a command typed later: %q %+v", x.State, x.Attn)
	}
}

func TestOnlyOpenQuestionsAndUnclassifiedCountAsWaiting(t *testing.T) {
	ctx := context.Background()
	r := newAttnRig(t, true)
	for _, n := range []string{"a-ask", "b-report", "c-finished", "d-external", "e-plain"} {
		p := r.transcript(r.claudeDir, n+".jsonl", cUser("go", tsAt(1)), cAssistant(longReport, tsAt(2)))
		r.task(n, "s-"+n, "claude", p, "waiting")
	}
	for id, kind := range map[string]string{"s-b-report": kindReport, "s-c-finished": kindFinished, "s-d-external": kindExternal} {
		if err := r.store.PutAttention(ctx, attentionRow{SessionID: id, Layer: layerTurn, Kind: kind, Source: srcClassifier, External: "a review", Summary: "did a thing", TurnKey: "k#1"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := r.store.AddQuestion(ctx, "s-a-ask", "Which plan?", "plan A", "classifier", "k#1"); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for id, x := range r.live() {
		got[id] = fmt.Sprintf("%v %s", x.Needs(), x.Attn.Label)
	}
	want := map[string]string{"s-a-ask": "true needs you", "s-b-report": "false idle · reported: did a thing", "s-c-finished": "false idle · finished: did a thing",
		"s-d-external": "false waiting on a review", "s-e-plain": "true waiting"}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s: %q, want %q", id, got[id], w)
		}
	}
	b, err := r.s.board(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n := b.NeedsYou(); n != 2 {
		t.Errorf("Now's badge counts the question and the unclassified turn: %d", n)
	}
	var names []string
	for _, w := range b.waitingList() {
		names = append(names, w.Label)
	}
	if len(names) != 2 || !has(names, "a-ask") || !has(names, "e-plain") {
		t.Errorf("next waiting walks only those: %v", names)
	}
	_, now := r.c.do("GET", "/", nil, nil)
	inbox := now[strings.Index(now, `id="inbox"`):]
	if strings.Count(inbox, `class="ib-row k-agent"`) != 2 || !strings.Contains(now, "<b>2</b> agents waiting") {
		t.Errorf("Now's inbox and counter:\n%s", now)
	}
	for _, w := range []string{"idle · reported: did a thing", "waiting on a review", "classified"} {
		if !strings.Contains(now, w) {
			t.Errorf("Now does not say %q", w)
		}
	}
	_, nav := r.c.do("GET", "/nav?path=/", nil, nil)
	if !strings.Contains(nav, `title="2 waiting on you"`) || strings.Count(nav, `<span class="nb">1</span>`) != 2 {
		t.Errorf("sidebar badges: only the two tasks that need you:\n%s", nav)
	}
}

func TestExplicitWaitingEndsWhenItsPullRequestMoves(t *testing.T) {
	ctx := context.Background()
	r := newAttnRig(t, false)
	p := r.transcript(r.claudeDir, "t.jsonl", cUser("go", tsAt(1)), cAssistant(longReport, tsAt(2)))
	r.task("feat-w", "s-w", "claude", p, "waiting")
	pr := func(mod func(*PullRequest)) {
		x := PullRequest{Repo: "acme/api", Number: 7, Title: "t", URL: "https://github.com/acme/api/pull/7", Author: "me", State: "open", Checks: "pending", Review: "none",
			HeadOID: "abc", CreatedAt: "2026-12-02T09:00:00Z", UpdatedAt: "2026-12-02T09:00:00Z", SyncedAt: "2026-12-02T10:00:00Z"}
		mod(&x)
		if _, err := r.store.UpsertPRs(ctx, []PullRequest{x}); err != nil {
			t.Fatal(err)
		}
	}
	pr(func(*PullRequest) {})
	ref := PRRef{"acme/api", 7}
	if kept, err := r.store.WaitOnSomething(ctx, "s-w", "CI", &ref); err != nil || !kept {
		t.Fatal(kept, err)
	}
	check := func(what string, waiting bool) {
		t.Helper()
		if x := r.of("s-w"); x.Needs() != waiting {
			t.Errorf("%s: needs %v, %+v", what, x.Needs(), x.Attn)
		}
	}
	x := r.of("s-w")
	if x.State != "idle" || x.Attn.Source != srcExplicit || x.Attn.Label != "waiting on CI (acme/api#7)" || x.Attn.Tip != "from the agent" {
		t.Fatalf("it waits: %q %+v", x.State, x.Attn)
	}
	pr(func(p *PullRequest) { p.UpdatedAt = "2026-12-02T10:30:00Z" })
	check("nothing moved", false)
	pr(func(p *PullRequest) { p.Checks, p.SyncedAt = "success", "2026-12-02T10:40:00Z" })
	check("its checks finished", true)
	pr(func(p *PullRequest) { p.State, p.Checks = "merged", "success" })
	check("it merged", true)

	// Waiting on a review ends when someone reviews it.
	pr(func(p *PullRequest) { p.Checks, p.Reviewers = "success", []PRReviewer{{Login: "bob", Requested: true}} })
	if _, err := r.store.WaitOnSomething(ctx, "s-w", "bob's review", &ref); err != nil {
		t.Fatal(err)
	}
	check("asked for review", false)
	pr(func(p *PullRequest) {
		p.Review, p.Reviewers = "approved", []PRReviewer{{Login: "bob", State: "approved", ReviewedAt: "2026-12-02T11:00:00Z"}}
	})
	check("reviewed", true)

	// Without a pull request it lasts until the next turn starts.
	if _, err := r.store.WaitOnSomething(ctx, "s-w", "the deploy", nil); err != nil {
		t.Fatal(err)
	}
	check("a deploy", false)
	if code, _ := r.c.do("POST", "/api/sessions/s-w/state", url.Values{"state": {"working"}}, nil); code != 200 {
		t.Fatal(code)
	}
	if rows, _ := r.store.AttentionRows(ctx, []string{"s-w"}); rows["s-w"].Explicit != nil || rows["s-w"].Turn != nil {
		t.Fatalf("a new turn clears it: %+v", rows)
	}
	if x := r.of("s-w"); x.State != "working" {
		t.Fatalf("%+v", x)
	}
}
