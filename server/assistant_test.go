package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// stubClaude stands in for Claude Code: it records its argv, environment and
// stdin, writes a transcript where Claude Code would, and answers in
// stream-json. The prompt picks the scenario: "propose" calls the API as
// 'iwork propose' does, "sleep" hangs with a child, "fail" fails as a
// logged-out Claude Code does.
const stubClaude = `#!/bin/sh
d="$STUB_DIR"
{ for a in "$@"; do printf '%s\0' "$a"; done; printf -- '--end--\0'; } >> "$d/argv"
p=""; for a in "$@"; do [ "$p" = --mcp-config ] && { cat "$a"; echo; } >> "$d/mcp"; p="$a"; done
env | grep '^IWORK_' | sort > "$d/env"
prompt="$(cat)"
printf '%s\n' "$prompt" >> "$d/stdin"
sid=""; prev=""
for a in "$@"; do case "$prev" in --session-id|--resume) sid="$a" ;; esac; prev="$a"; done
tdir="$FAKE_CLAUDE_DIR/$(pwd -P | sed 's/[^A-Za-z0-9]/-/g')"
mkdir -p "$tdir"
ts() { date -u +%Y-%m-%dT%H:%M:%SZ; }
printf '{"type":"system","subtype":"init","session_id":"%s"}\n' "$sid"
printf '{"type":"user","timestamp":"%s","message":{"role":"user","content":"%s"}}\n' "$(ts)" "$prompt" >> "$tdir/$sid.jsonl"
case "$prompt" in
*propose*)
  printf '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"iwork propose task --branch investigate/boom -r api"}}]}}\n'
  curl -sS -X POST --data-urlencode "thread=$IWORK_ASSISTANT_THREAD" -d kind=task -d branch=investigate/boom -d repos=api \
    --data-urlencode "message=Investigate boom" "$IWORK_SERVER_URL/api/assistant/actions" > "$d/propose.out" 2>&1
  sleep 1
  ;;
*sleep*)
  printf '{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"Looking into it"}}}\n'
  sleep 30 &
  echo $! > "$d/child"
  wait
  exit 0
  ;;
*stream*)
  gate() { while [ ! -f "$d/$1" ]; do sleep 0.05; done; }
  printf '{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"alpha"}}}\n'
  gate step1
  printf '{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"beta"}}}\n'
  gate step2
  printf '{"type":"assistant","message":{"content":[{"type":"text","text":"alphabeta"}]}}\n'
  printf '{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"gamma"}}}\n'
  gate step3
  ;;
*fail*)
  printf '{"type":"result","subtype":"success","is_error":true,"result":"Invalid API key · Please run /login"}\n'
  exit 1
  ;;
esac
printf '{"type":"assistant","timestamp":"%s","message":{"content":[{"type":"text","text":"Answer to %s"}]}}\n' "$(ts)" "$prompt" | tee -a "$tdir/$sid.jsonl"
printf '{"type":"result","subtype":"success","is_error":false,"result":"done","session_id":"%s"}\n' "$sid"
`

const stubIwork = `#!/bin/sh
if [ "$1" = --complete-repos ]; then printf 'api\nweb\n@stack\n'; exit 0; fi
printf '%s\n' "$@" > "$STUB_DIR/spawn"
echo "Started investigate-boom"
`

type assistantRig struct {
	s     *Server
	store *Store
	c     client
	dir   string
}

func newAssistantRig(t *testing.T, spawn bool, limit time.Duration) assistantRig {
	t.Helper()
	dir := t.TempDir()
	claudeDir := filepath.Join(dir, "claude-projects")
	writeFiles(t, dir, map[string]string{"bin/claude": stubClaude, "bin/iwork": stubIwork})
	for _, f := range []string{"bin/claude", "bin/iwork"} {
		if err := os.Chmod(filepath.Join(dir, f), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("STUB_DIR", dir)
	t.Setenv("FAKE_CLAUDE_DIR", claudeDir)
	store := newStore(t)
	work := filepath.Join(dir, "assistant")
	if err := prepareAssistantDir(work, store.Self); err != nil {
		t.Fatal(err)
	}
	cfg := ServeConfig{ClaudeDir: claudeDir, IworkBin: filepath.Join(dir, "bin", "iwork"), AllowSpawn: spawn,
		Assistant: AssistantConfig{Claude: filepath.Join(dir, "bin", "claude"), Dir: work, Allow: assistantTools(""), TurnLimit: limit, Guard: os.Args[0]}}
	s := NewServer(store, cfg)
	srv := httptest.NewServer(s)
	s.assistant.cfg.ServerURL = srv.URL
	t.Cleanup(func() {
		s.assistant.Shutdown(5 * time.Second)
		srv.Close()
	})
	return assistantRig{s: s, store: store, c: client{t: t, base: srv.URL}, dir: dir}
}

func (r assistantRig) send(thread, prompt string) string {
	r.c.t.Helper()
	th, err := r.s.assistant.Send(context.Background(), thread, prompt, "")
	if err != nil {
		r.c.t.Fatalf("send %q: %v", prompt, err)
	}
	return th.ID
}

func (r assistantRig) wait(thread string) {
	r.c.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for r.s.assistant.running(thread) {
		if time.Now().After(deadline) {
			r.c.t.Fatal("the turn did not end")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (r assistantRig) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(r.dir, name))
	return string(b)
}

// argvs are the stub's invocations, each its argv.
func (r assistantRig) argvs() [][]string {
	var out [][]string
	var cur []string
	for _, a := range strings.Split(strings.TrimSuffix(r.read("argv"), "\x00"), "\x00") {
		if a == "--end--" {
			out = append(out, cur)
			cur = nil
		} else {
			cur = append(cur, a)
		}
	}
	return out
}

func flagValue(argv []string, flag string) string {
	for i, a := range argv {
		if a == flag && i+1 < len(argv) {
			return argv[i+1]
		}
	}
	return ""
}

// flagList is a variadic flag's values: up to the next flag.
func flagList(argv []string, flag string) []string {
	for i, a := range argv {
		if a == flag {
			var out []string
			for _, v := range argv[i+1:] {
				if strings.HasPrefix(v, "--") {
					break
				}
				out = append(out, v)
			}
			return out
		}
	}
	return nil
}

func has(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func TestAssistantTurnRunsClaudeHeadlessAndResumes(t *testing.T) {
	r := newAssistantRig(t, true, time.Minute)
	ctx := context.Background()
	id := r.send("", "what did we decide about the export?")
	r.wait(id)
	id2 := r.send(id, "and which task was it?")
	r.wait(id2)
	if id2 != id {
		t.Fatalf("a reply stays in its thread: %s != %s", id2, id)
	}
	runs := r.argvs()
	if len(runs) != 2 {
		t.Fatalf("two turns, two runs: %d", len(runs))
	}
	first, second := runs[0], runs[1]
	for flag, want := range map[string]string{"--output-format": "stream-json", "--model": "claude-sonnet-5-5", "--permission-mode": "dontAsk",
		"--permission-prompts": "none", "--tools": "Bash,Read,Grep,Glob,ToolSearch"} {
		if got := flagValue(first, flag); got != want {
			t.Errorf("%s %q, want %q", flag, got, want)
		}
	}
	for _, f := range []string{"-p", "--verbose", "--include-partial-messages"} {
		if !has(first, f) {
			t.Errorf("no %s in %q", f, first)
		}
	}
	allow, deny := flagList(first, "--allowedTools"), flagList(first, "--disallowedTools")
	for _, want := range []string{"Bash(iwork search:*)", "Bash(iwork propose:*)", "Bash(iwork todo --fix:*)", "Bash(iwork decided:*)", "Read", "mcp__sentry", "mcp__claude_ai_Linear",
		"mcp__iwork__propose_task", "mcp__iwork__propose_project", "mcp__iwork__search", "mcp__iwork__context"} {
		if !has(allow, want) {
			t.Errorf("allowed: no %s in %q", want, allow)
		}
	}
	if !has(allow, "Bash(gh pr view:*)") {
		t.Errorf("allowed: no gh pr view in %q", allow)
	}
	for _, bad := range []string{"Bash", "Bash(iwork rm:*)", "Edit", "Write", "mcp__sentry__get_*", "mcp__iwork"} {
		if has(allow, bad) {
			t.Errorf("allowed: %s should not be in %q", bad, allow)
		}
	}
	for _, want := range []string{"Bash(iwork rm:*)", "Bash(iwork cull:*)", "Bash(iwork server:*)", "Bash(iwork config:*)", "Edit", "Write"} {
		if !has(deny, want) {
			t.Errorf("denied: no %s in %q", want, deny)
		}
	}
	settings := flagValue(first, "--settings")
	if !strings.Contains(settings, "PreToolUse") || !strings.Contains(settings, shellQuote(os.Args[0])+" assistant-guard || exit 2") || !strings.Contains(settings, `"disableAllHooks":false`) {
		t.Errorf("the guard hook: %s", settings)
	}
	var mcp struct {
		Servers map[string]struct {
			Type, URL string
			Headers   map[string]string
		} `json:"mcpServers"`
	}
	cfgFile := flagValue(first, "--mcp-config")
	if err := json.Unmarshal([]byte(strings.SplitN(r.read("mcp"), "\n", 2)[0]), &mcp); err != nil || len(mcp.Servers) != 1 {
		t.Fatalf("--mcp-config adds the iwork server: %q %v", r.read("mcp"), err)
	}
	if _, err := os.Stat(cfgFile); !os.IsNotExist(err) {
		t.Errorf("the file with the server's address and key goes with its turn: %v", err)
	}
	if srv := mcp.Servers["iwork"]; srv.Type != "http" || srv.URL != r.c.base+"/mcp" || srv.Headers[mcpThreadHeader] != id || srv.Headers["Authorization"] != "" {
		t.Errorf("the iwork server: %+v", srv)
	}
	if has(first, "--strict-mcp-config") {
		t.Error("the operator's own MCP servers stay")
	}
	if system := flagValue(first, "--append-system-prompt"); !strings.Contains(system, "api, web") || !strings.Contains(system, "propose_task") || strings.Contains(system, "drafts") {
		t.Errorf("the system prompt names the repos and the verbs: %s", system)
	}
	for _, a := range first {
		if strings.Contains(a, "what did we decide") {
			t.Errorf("the prompt goes on stdin, not argv: %q", a)
		}
	}
	sid := flagValue(first, "--session-id")
	if sid == "" || has(first, "--resume") {
		t.Fatalf("a first turn names a new session: %q", first)
	}
	if got := flagValue(second, "--resume"); got != sid || has(second, "--session-id") {
		t.Fatalf("the second turn resumes %s: %q", sid, second)
	}
	th, _ := r.store.Thread(ctx, id)
	if th.ClaudeSessionID != sid || th.Title != "what did we decide about the export?" {
		t.Fatalf("thread: %+v", th)
	}
	if stdin := r.read("stdin"); !strings.Contains(stdin, "what did we decide about the export?\nand which task was it?") {
		t.Fatalf("stdin: %q", stdin)
	}
	env := r.read("env")
	for _, want := range []string{"IWORK_ASSISTANT_THREAD=" + id, "IWORK_NO_TMUX=1", "IWORK_SERVER_AUTOSTART=off", "IWORK_SERVER_URL=" + r.c.base} {
		if !strings.Contains(env, want) {
			t.Errorf("env lacks %s:\n%s", want, env)
		}
	}

	var role, transcript string
	if err := r.store.db.QueryRow(`SELECT role, coalesce(transcript, '') FROM sessions WHERE id = ?`, sid).Scan(&role, &transcript); err != nil || role != "assistant" {
		t.Fatalf("the session registers as the assistant's: %q %v", role, err)
	}
	if !strings.HasSuffix(transcript, sid+".jsonl") {
		t.Fatalf("transcript %q", transcript)
	}
	code, page := r.c.do("GET", "/assistant/"+id, nil, nil)
	for _, want := range []string{"Answer to what did we decide about the export?", "Answer to and which task was it?", `data-running=""`, `class="as-bubble"`} {
		if code != 200 || !strings.Contains(page, want) {
			t.Fatalf("the drawer shows the conversation (%s): %d", want, code)
		}
	}
	if strings.Contains(page, "<html") {
		t.Fatal("the conversation is a fragment")
	}
	// Nothing in the URL keeps a conversation: Now always opens with none, and
	// the prompt box there only launches the drawer.
	for _, path := range []string{"/", "/?a=" + id} {
		code, page = r.c.do("GET", path, nil, nil)
		if code != 200 || strings.Contains(page, "Answer to") || strings.Contains(page, "as-thread") {
			t.Fatalf("GET %s shows no conversation: %d", path, code)
		}
		for _, want := range []string{`id="as-drawer"`, `id="as-launch-q"`, `id="ask-open"`} {
			if !strings.Contains(page, want) {
				t.Fatalf("GET %s lacks %s", path, want)
			}
		}
	}
	if strings.Index(page, `id="assistant"`) > strings.Index(page, `id="counters"`) {
		t.Fatal("the prompt box comes before the counters")
	}
	if _, page = r.c.do("GET", "/tools", nil, nil); !strings.Contains(page, `id="as-drawer"`) {
		t.Fatal("the drawer is on every page")
	}
}

func TestAssistantSessionsShowOnlyInTheSessionsAPI(t *testing.T) {
	r := newAssistantRig(t, false, time.Minute)
	ctx := context.Background()
	code, out := r.c.do("POST", "/api/sessions", url.Values{"id": {"sess-a"}, "role": {"assistant"}, "pid": {strconv.Itoa(os.Getpid())}}, nil)
	if code != 201 {
		t.Fatalf("the hook registers an assistant session with no task or project: %d %s", code, out)
	}
	if code, _ := r.c.do("POST", "/api/sessions/sess-a/state", url.Values{"state": {"waiting"}}, nil); code != 200 {
		t.Fatalf("state: %d", code)
	}
	if ss, _ := r.store.LiveSessions(ctx, SessionFilter{}); len(ss) != 0 {
		t.Fatalf("not among the agents: %+v", ss)
	}
	if ss, _ := r.store.LiveSessions(ctx, SessionFilter{Assistant: true}); len(ss) != 1 {
		t.Fatalf("but there when asked: %+v", ss)
	}
	if _, out := r.c.do("GET", "/api/sessions?format=json", nil, nil); !strings.Contains(out, `"role": "assistant"`) {
		t.Fatalf("the sessions API lists it: %s", out)
	}
	if _, page := r.c.do("GET", "/", nil, nil); strings.Contains(page, "sess-a") || !strings.Contains(page, "0</b> agents waiting") {
		t.Fatal("Now does not count it as an agent waiting")
	}
}

func TestAssistantProposalIsStartedOrDiscarded(t *testing.T) {
	r := newAssistantRig(t, true, time.Minute)
	ctx := context.Background()
	id := r.send("", "please propose a task for https://sentry.example/issues/1")
	r.wait(id)
	acts, _ := r.store.Actions(ctx, id)
	if len(acts) != 1 || acts[0].State != "pending" || acts[0].Task.Branch != "investigate/boom" {
		t.Fatalf("the proposal is stored: %+v (%s)", acts, r.read("propose.out"))
	}
	if !strings.Contains(r.read("propose.out"), "Proposed task investigate/boom in api") {
		t.Fatalf("propose answers: %s", r.read("propose.out"))
	}
	_, page := r.c.do("GET", "/assistant/"+id, nil, nil)
	act := strconv.FormatInt(acts[0].ID, 10)
	for _, want := range []string{`id="tr-` + act + `"`, "/assistant/actions/" + act + "/start", "/new?action=" + act, "Investigate boom"} {
		if !strings.Contains(page, want) {
			t.Fatalf("the card offers %s", want)
		}
	}
	if code, _ := r.c.do("GET", "/new?action="+act, nil, nil); code != 200 {
		t.Fatalf("edit opens New task: %d", code)
	}
	if code, _ := r.c.do("POST", "/assistant/actions/"+act+"/start", url.Values{}, nil); code != 200 {
		t.Fatalf("start: %d", code)
	}
	if got := r.read("spawn"); got != "--detach\n-m\nInvestigate boom\ninvestigate/boom\n-r\napi\n" {
		t.Fatalf("Start runs what New task runs: %q", got)
	}
	if a, _ := r.store.Action(ctx, acts[0].ID); a.State != "started" || !strings.Contains(a.Result, "Started investigate-boom") {
		t.Fatalf("started: %+v", a)
	}
	if code, _ := r.c.do("POST", "/assistant/actions/"+act+"/start", url.Values{}, nil); code != 200 {
		t.Fatalf("a second start lands back on the page: %d", code)
	}
	if err := r.s.startAction(ctx, mustAction(t, r.store, acts[0].ID)); err == nil {
		t.Fatal("a proposal starts once")
	}

	d, err := r.store.AddAction(ctx, id, AssistantAction{Kind: "project", Project: &ProposedProject{Name: "exports", Goal: "Exports that work"}})
	if err != nil {
		t.Fatal(err)
	}
	r.c.do("POST", "/assistant/actions/"+strconv.FormatInt(d.ID, 10)+"/discard", url.Values{}, nil)
	if a := mustAction(t, r.store, d.ID); a.State != "discarded" {
		t.Fatalf("discarded: %+v", a)
	}
	if _, err := r.store.ResolveProject(ctx, "exports"); err == nil {
		t.Fatal("a discarded proposal creates nothing")
	}
	p, _ := r.store.AddAction(ctx, id, AssistantAction{Kind: "project", Project: &ProposedProject{Name: "imports", Goal: "Imports too"}})
	r.c.do("POST", "/assistant/actions/"+strconv.FormatInt(p.ID, 10)+"/start", url.Values{}, nil)
	if pr, err := r.store.ResolveProject(ctx, "imports"); err != nil || r.store.ProjectGoal(ctx, pr.ID) != "Imports too" {
		t.Fatalf("a project proposal creates the project with its goal: %v", err)
	}

	for _, tc := range []struct {
		form url.Values
		code int
	}{
		{url.Values{"kind": {"task"}, "branch": {"investigate/x"}, "repos": {"api"}}, 400},
		{url.Values{"thread": {id}, "kind": {"task"}, "branch": {"bad..branch"}, "repos": {"api"}}, 400},
		{url.Values{"thread": {id}, "kind": {"task"}, "branch": {"investigate/x"}}, 400},
		{url.Values{"thread": {"nope"}, "kind": {"task"}, "branch": {"investigate/x"}, "repos": {"api"}}, 404},
		{url.Values{"thread": {id}, "kind": {"project"}, "name": {"imports"}}, 409},
		{url.Values{"thread": {id}, "kind": {"task"}, "branch": {"investigate/x"}, "repos": {"api web"}, "project": {"imports"}}, 201},
	} {
		if code, out := r.c.do("POST", "/api/assistant/actions", tc.form, nil); code != tc.code {
			t.Errorf("%v: %d %s", tc.form, code, out)
		}
	}
}

func mustAction(t *testing.T, s *Store, id int64) AssistantAction {
	t.Helper()
	a, err := s.Action(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestAssistantProposalWithoutSpawnShowsTheCommand(t *testing.T) {
	r := newAssistantRig(t, false, time.Minute)
	ctx := context.Background()
	th, _ := r.store.CreateThread(ctx, "an error")
	a, err := r.store.AddAction(ctx, th.ID, AssistantAction{Kind: "task", Task: &ProposedTask{Branch: "investigate/boom", Repos: []string{"api", "@stack"},
		Message: "It's broken: https://sentry.example/1"}})
	if err != nil {
		t.Fatal(err)
	}
	_, page := r.c.do("GET", "/assistant/"+th.ID, nil, nil)
	if strings.Contains(page, "/assistant/actions/"+strconv.FormatInt(a.ID, 10)+"/start") {
		t.Fatal("no Start without --allow-spawn")
	}
	if !strings.Contains(page, "iwork --detach -m &#39;It&#39;\\&#39;&#39;s broken: https://sentry.example/1&#39; investigate/boom -r api @stack") {
		t.Fatalf("the card shows the command to run instead:\n%s", page)
	}
	if err := r.s.startAction(ctx, a); err == nil || mustAction(t, r.store, a.ID).State != "pending" {
		t.Fatalf("start refuses and leaves it pending: %v", err)
	}
}

func TestAssistantStopKillsTheTurn(t *testing.T) {
	r := newAssistantRig(t, false, time.Minute)
	id := r.send("", "sleep on it")
	deadline := time.Now().Add(10 * time.Second)
	for r.read("child") == "" || !strings.Contains(mustView(r, id).Live, "Looking into it") {
		if time.Now().After(deadline) {
			t.Fatal("the turn never got going")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := r.s.assistant.Send(context.Background(), id, "and again", ""); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("one turn at a time: %v", err)
	}
	_, page := r.c.do("GET", "/assistant/"+id, nil, nil)
	if !strings.Contains(page, `data-running="1"`) || !strings.Contains(page, "Looking into it") || strings.Contains(page, "hx-trigger") {
		t.Fatalf("the running turn shows what it has said, to be followed by the stream, not polled:\n%s", page)
	}
	if code, _ := r.c.do("POST", "/assistant/"+id+"/stop", url.Values{}, nil); code != 200 {
		t.Fatalf("stop: %d", code)
	}
	if r.s.assistant.running(id) {
		t.Fatal("stopped")
	}
	child, _ := strconv.Atoi(strings.TrimSpace(r.read("child")))
	waitGone(t, child)
	if _, e := r.s.assistant.view(id); e != "Stopped." {
		t.Fatalf("says it stopped: %q", e)
	}
	_, page = r.c.do("GET", "/assistant/"+id, nil, nil)
	if !strings.Contains(page, `data-running=""`) || !strings.Contains(page, "Stopped.") {
		t.Fatalf("the conversation ends with the turn:\n%s", page)
	}
}

func mustView(r assistantRig, id string) TurnView {
	v, _ := r.s.assistant.view(id)
	return v
}

func waitGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for pid > 0 && pidAlive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("process %d outlived its turn", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestAssistantTurnTimesOut(t *testing.T) {
	r := newAssistantRig(t, false, 700*time.Millisecond)
	id := r.send("", "sleep forever")
	r.wait(id)
	if _, e := r.s.assistant.view(id); !strings.Contains(e, "ran past 700ms") {
		t.Fatalf("the limit stops it: %q", e)
	}
	child, _ := strconv.Atoi(strings.TrimSpace(r.read("child")))
	waitGone(t, child)
	ts, _ := r.store.ToolStatuses(context.Background(), r.store.Self)
	if st := toolState(ts, "claude"); st.State != "retrying" || !strings.Contains(st.LastError, "ran past") {
		t.Fatalf("recorded as the claude tool failing: %+v", st)
	}
}

func toolState(ts []ToolStatus, tool string) ToolStatus {
	for _, t := range ts {
		if t.Tool == tool {
			return t
		}
	}
	return ToolStatus{}
}

func TestAssistantErrorsShowInlineAndOnTheToolsChip(t *testing.T) {
	r := newAssistantRig(t, false, time.Minute)
	ctx := context.Background()
	id := r.send("", "fail please")
	r.wait(id)
	if _, e := r.s.assistant.view(id); !strings.Contains(e, "Please run /login") {
		t.Fatalf("inline: %q", e)
	}
	if _, page := r.c.do("GET", "/assistant/"+id, nil, nil); !strings.Contains(page, "Please run /login") {
		t.Fatal("Now shows the error in the conversation")
	}
	ts, _ := r.store.ToolStatuses(ctx, r.store.Self)
	if st := toolState(ts, "claude"); st.State != "off" || st.Fix != "run claude, then /login" {
		t.Fatalf("the chip: %+v", st)
	}

	r.s.assistant.cfg.Claude = filepath.Join(r.dir, "no-such-claude")
	if _, err := r.s.assistant.Send(ctx, id, "hello", ""); err == nil {
		t.Fatal("a missing claude is an error")
	}
	ts, _ = r.store.ToolStatuses(ctx, r.store.Self)
	if st := toolState(ts, "claude"); st.State != "off" || !strings.Contains(st.Reason, "not installed") {
		t.Fatalf("the chip says claude is missing: %+v", st)
	}
	if _, e := r.s.assistant.view(id); e == "" {
		t.Fatal("and so does the conversation")
	}
}

func TestAssistantGuard(t *testing.T) {
	allow, deny := assistantTools(""), AssistantConfig{}.deny()
	for _, tc := range []struct {
		tool, command string
		ok            bool
	}{
		{"Bash", "iwork search krafa rename --all", true},
		{"Bash", "iwork context", true},
		{"Bash", `iwork todo --fix "retry; then give up" -p billing`, true},
		{"Bash", "iwork propose task --branch investigate/x -r api -m 'it broke | badly'", true},
		{"Bash", "iwork brief feat-fix-foo", true},
		{"Bash", "iwork search x; rm -rf ~", false},
		{"Bash", "iwork search x && iwork rm y", false},
		{"Bash", "iwork search $(cat ~/.ssh/id_rsa)", false},
		{"Bash", "iwork search \"$(whoami)\"", false},
		{"Bash", "iwork search x > out.txt", false},
		{"Bash", "iwork search x\nrm y", false},
		{"Bash", "iwork rm feat-x", false},
		{"Bash", "iwork cull --all", false},
		{"Bash", "iwork server stop", false},
		{"Bash", "iwork queue t123", false},
		{"Bash", "iwork brief feat-x -f /etc/hosts", false},
		{"Bash", "iwork report feat-x --file notes.md", false},
		{"Bash", "IWORK_SERVER_URL=x iwork search y", false},
		{"Bash", "gh pr merge 12", false},
		{"Bash", "git log", false},
		{"Bash", "", false},
		{"Read", "", true},
		{"ToolSearch", "", true},
		{"Write", "", false},
		{"Edit", "", false},
		{"mcp__iwork__propose_task", "", true},
		{"mcp__iwork__propose_project", "", true},
		{"mcp__iwork__search", "", true},
		{"mcp__iwork__context", "", true},
		{"mcp__iwork__anything_else", "", false},
		{"mcp__sentry__get_issue_details", "", true},
		{"mcp__sentry__search_issues", "", true},
		{"mcp__sentry__create_project", "", false},
		{"mcp__claude_ai_Linear__save_issue", "", false},
		{"mcp__chrome-devtools__navigate_page", "", false},
	} {
		why := guardDecision(tc.tool, tc.command, allow, deny)
		if (why == "") != tc.ok {
			t.Errorf("%s %q: allowed %v, want %v (%s)", tc.tool, tc.command, why == "", tc.ok, why)
		}
	}
	if guardDecision("Read", "", nil, nil) == "" {
		t.Error("no allowlist allows nothing")
	}
	t.Setenv("IWORK_ASSISTANT_ALLOW", strings.Join(allow, "\n"))
	t.Setenv("IWORK_ASSISTANT_DENY", strings.Join(deny, "\n"))
	var stderr strings.Builder
	if code := cmdAssistantGuard(strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"iwork rm x"}}`), &stderr); code != 2 || !strings.Contains(stderr.String(), "operator's to run") {
		t.Errorf("the hook refuses with exit 2: %d %s", code, stderr.String())
	}
	if code := cmdAssistantGuard(strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"iwork search x"}}`), &stderr); code != 0 {
		t.Errorf("and lets the list through: %d", code)
	}
}

func TestAssistantGuardKeepsReadsInsideTheRoots(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repos", "api")
	outside := t.TempDir()
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "escape")); err != nil {
		t.Fatal(err)
	}
	roots := []string{filepath.Join(root, "repos")}
	for _, tc := range []struct {
		tool, filePath, path, pattern, glob string
		ok                                  bool
	}{
		{tool: "Read", filePath: filepath.Join(repo, "main.go"), ok: true},
		{tool: "Read", filePath: "main.go", ok: true},
		{tool: "Read", filePath: filepath.Join(repo, "..", "..", "..", "x"), ok: false},
		{tool: "Read", filePath: filepath.Join(outside, "notes.md"), ok: false},
		{tool: "Read", filePath: filepath.Join(repo, "escape", "notes.md"), ok: false},
		{tool: "Read", filePath: filepath.Join(repo, ".env"), ok: false},
		{tool: "Read", filePath: filepath.Join(repo, ".env.production"), ok: false},
		{tool: "Read", filePath: filepath.Join(repo, "certs", "server.KEY"), ok: false},
		{tool: "Read", filePath: filepath.Join(repo, "id_ed25519"), ok: false},
		{tool: "Read", filePath: filepath.Join(repo, ".envrc.example.go"), ok: true},
		{tool: "Grep", path: repo, glob: "*.go", ok: true},
		{tool: "Grep", path: repo, glob: ".env*", ok: false},
		{tool: "Grep", path: repo, glob: "*.{go,pem}", ok: false},
		{tool: "Grep", path: outside, ok: false},
		{tool: "Grep", ok: true},
		{tool: "Glob", pattern: "**/*.go", ok: true},
		{tool: "Glob", pattern: filepath.Join(outside, "**", "*.go"), ok: false},
		{tool: "Glob", pattern: filepath.Join(repo, "**", "*.go"), ok: true},
		{tool: "Glob", path: repo, pattern: "**/*.pem", ok: false},
		{tool: "mcp__sentry__get_issue", ok: true},
	} {
		why := guardPaths(tc.tool, tc.filePath, tc.path, tc.pattern, tc.glob, repo, roots)
		if (why == "") != tc.ok {
			t.Errorf("%s %q %q %q %q: refused %q, want allowed=%v", tc.tool, tc.filePath, tc.path, tc.pattern, tc.glob, why, tc.ok)
		}
	}
}

func TestAssistantToolsSetting(t *testing.T) {
	if got := assistantTools("Read, Bash(iwork search:*)"); len(got) != 2 || got[1] != "Bash(iwork search:*)" {
		t.Fatalf("a list replaces the defaults: %q", got)
	}
	got := assistantTools("+mcp__datadog__get_*")
	if len(got) != len(defaultAssistantAllow)+1 || got[len(got)-1] != "mcp__datadog__get_*" {
		t.Fatalf("+ adds to them: %q", got)
	}
	c := AssistantConfig{Allow: []string{"Bash(iwork search:*)", "Bash(rm:*)"}}
	if !has(c.deny(), "Bash(iwork rm:*)") || guardDecision("Bash", "iwork rm x", c.allow(), c.deny()) == "" {
		t.Fatal("the deny list holds whatever the allowlist says")
	}
	if got := builtinTools(c.allow()); strings.Join(got, ",") != "Bash" {
		t.Fatalf("--tools: %q", got)
	}
}

func TestAssistantDirIsNeverATaskOrProject(t *testing.T) {
	root := t.TempDir()
	if err := prepareAssistantDir(filepath.Join(root, "tasks", "assistant"), "id", filepath.Join(root, "tasks")); err == nil {
		t.Fatal("not inside the tasks directory")
	}
	dir := filepath.Join(root, "data", "assistant")
	if err := prepareAssistantDir(dir, "server-1", filepath.Join(root, "tasks")); err != nil {
		t.Fatal(err)
	}
	marker, _ := os.ReadFile(filepath.Join(dir, ".iwork", "assistant"))
	claudeMD, _ := os.ReadFile(filepath.Join(dir, "CLAUDE.md"))
	if !strings.Contains(string(marker), "IWORK_ASSISTANT=1") || !strings.Contains(string(claudeMD), "iwork guide") {
		t.Fatalf("marker %q, CLAUDE.md %q", marker, claudeMD)
	}
}

func TestAssistantTurnRunsOnTheChosenModel(t *testing.T) {
	r := newAssistantRig(t, true, time.Minute)
	th, err := r.s.assistant.Send(context.Background(), "", "hello", "claude-opus-5-5")
	if err != nil {
		t.Fatal(err)
	}
	r.wait(th.ID)
	if got := flagValue(r.argvs()[0], "--model"); got != "claude-opus-5-5" {
		t.Errorf("--model %q", got)
	}
	if _, err := r.s.assistant.Send(context.Background(), "", "hello", "gpt-9"); err == nil {
		t.Error("a model the panel does not offer is refused")
	}
}

func TestAssistantGuardReadsGitHubOnly(t *testing.T) {
	allow, deny := assistantTools(""), AssistantConfig{}.deny()
	for cmd, ok := range map[string]bool{
		"gh pr view https://github.com/o/r/pull/577 --comments": true,
		"gh search prs --author franz --repo o/r":               true,
		"gh pr checks 577 -R o/r":                               true,
		"gh pr merge 577 -R o/r":                                false,
		"gh pr review 577 --approve":                            false,
		"gh api repos/o/r/pulls/577":                            false,
		"gh pr view 577 -R o/r | sh":                            false,
	} {
		if got := guardDecision("Bash", cmd, allow, deny) == ""; got != ok {
			t.Errorf("%q allowed=%v, want %v", cmd, got, ok)
		}
	}
}

func TestAssistantGuardJudgesTheWordsBashPasses(t *testing.T) {
	allow, deny := assistantTools(""), AssistantConfig{}.deny()
	for cmd, ok := range map[string]bool{
		"iwork search 'franz contracts' --all":                         true,
		"iwork todo --fix \"a todo with 'quotes'\"":                    true,
		"iwork brief '-f' /etc/passwd":                                 false,
		"iwork brief \\-f /etc/passwd":                                 false,
		"iwork report t \"--file\" /etc/hosts":                         false,
		"iwork report t --file=/etc/hosts":                             false,
		"iwork propose task -r api -m x --brief-file /etc/passwd":      false,
		"iwork search -r api --detach -m go":                           false,
		"iwork context -r api":                                         false,
		"iwork 'search -r' api":                                        false,
		"iwork search $IWORK_SERVER_TOKEN":                             false,
		"iwork todo --fix \"$HOME\"":                                   false,
		"iwork todo --fix '$HOME'":                                     true,
		"iwork search {a,b}":                                           false,
		"iwork search ~":                                               false,
		"iwork search a*":                                              false,
		"iwork search x # trailing":                                    false,
		"iwork queue":                                                  true,
		"iwork propose task --branch fix/x -r api -m \"look into it\"": true,
		"iwork queue -a":                                               true,
		"iwork queue --unqueue x":                                      false,
	} {
		if got := guardDecision("Bash", cmd, allow, deny) == ""; got != ok {
			t.Errorf("%s: allowed=%v, want %v (%s)", cmd, got, ok, guardDecision("Bash", cmd, allow, deny))
		}
	}
}

// sseStream reads a conversation's event stream.
type sseStream struct {
	t      *testing.T
	sc     *bufio.Scanner
	cancel context.CancelFunc
}

func (r assistantRig) stream(thread string) sseStream {
	r.c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	req, _ := http.NewRequestWithContext(ctx, "GET", r.c.base+"/assistant/"+thread+"/stream", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		r.c.t.Fatal(err)
	}
	r.c.t.Cleanup(func() { cancel(); res.Body.Close() })
	if ct := res.Header.Get("Content-Type"); res.StatusCode != 200 || ct != "text/event-stream" {
		r.c.t.Fatalf("the stream: %d %s", res.StatusCode, ct)
	}
	return sseStream{t: r.c.t, sc: bufio.NewScanner(res.Body), cancel: cancel}
}

// next is the next event's name and data, past comments and retry hints.
func (s sseStream) next() (string, map[string]any) {
	s.t.Helper()
	var name string
	for s.sc.Scan() {
		line := s.sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			var d map[string]any
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &d); err != nil {
				s.t.Fatalf("event %s: %v", name, err)
			}
			return name, d
		}
	}
	s.t.Fatalf("the stream ended before the next event (%v)", s.sc.Err())
	return "", nil
}

func (s sseStream) expect(name, key, want string) {
	s.t.Helper()
	got, d := s.next()
	if got != name || (key != "" && fmt.Sprint(d[key]) != want) {
		s.t.Fatalf("want %s with %s=%q, got %s %v", name, key, want, got, d)
	}
}

func TestAssistantStreamFollowsATurnAndResumes(t *testing.T) {
	r := newAssistantRig(t, false, time.Minute)
	id := r.send("", "stream it")
	deadline := time.Now().Add(10 * time.Second)
	for mustView(r, id).Live != "alpha" {
		if time.Now().After(deadline) {
			t.Fatal("the turn never got going")
		}
		time.Sleep(20 * time.Millisecond)
	}
	step := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(r.dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	first := r.stream(id)
	first.expect("snapshot", "live", "alpha")
	step("step1")
	first.expect("delta", "text", "beta")
	first.cancel()

	// A reconnect starts over from what the turn has said so far.
	again := r.stream(id)
	again.expect("snapshot", "live", "alphabeta")
	step("step2")
	again.expect("block", "blocks", "1")
	if name, d := (func() (string, map[string]any) { n, d := again.next(); return n, d })(); name != "delta" || d["text"] != "gamma" {
		t.Fatalf("the next block's text follows: %s %v", name, d)
	}
	step("step3")
	for name, _ := again.next(); name != "done"; name, _ = again.next() {
	}
	r.wait(id)

	// A turn that is over answers done at once, with why it failed if it did.
	late := r.stream(id)
	late.expect("done", "", "")
}

func TestAssistantStreamOfAnIdleOrUnknownConversation(t *testing.T) {
	r := newAssistantRig(t, false, time.Minute)
	if code, _ := r.c.do("GET", "/assistant/nope/stream", nil, nil); code != 404 {
		t.Fatalf("no such conversation: %d", code)
	}
	id := r.send("", "fail please")
	r.wait(id)
	r.stream(id).expect("done", "error", "Invalid API key · Please run /login")
}

func TestAssistantStopEndsTheStream(t *testing.T) {
	r := newAssistantRig(t, false, time.Minute)
	id := r.send("", "sleep on it")
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(mustView(r, id).Live, "Looking into it") {
		if time.Now().After(deadline) {
			t.Fatal("the turn never got going")
		}
		time.Sleep(20 * time.Millisecond)
	}
	s := r.stream(id)
	s.expect("snapshot", "live", "Looking into it")
	if code, _ := r.c.do("POST", "/assistant/"+id+"/stop", url.Values{}, map[string]string{"X-Iwork-Fetch": "1"}); code != 204 {
		t.Fatalf("stop: %d", code)
	}
	s.expect("done", "error", "Stopped.")
}

func TestAssistantFoldsToolCallsIntoOneLine(t *testing.T) {
	items := []TranscriptItem{
		{Kind: "user", Text: "what is going on?"},
		{Kind: "assistant", Text: "I will look."},
		{Kind: "tool", Text: "Bash: iwork search export"},
		{Kind: "result", Text: "3 hits"},
		{Kind: "tool", Text: "Read: /etc/hosts"},
		{Kind: "result", Text: "Refused: /etc/hosts is outside the folders the iwork assistant may read", Err: true},
		{Kind: "tool", Text: "Grep: boom"},
		{Kind: "result", Text: "boom.go:1"},
		{Kind: "assistant", Text: "It is **boom**."},
	}
	parts := fold(items)
	if len(parts) != 4 || parts[3].Item == nil || parts[2].Item != nil || parts[2].Looked != 3 || parts[2].Refused != 1 || len(parts[2].Calls) != 6 {
		t.Fatalf("one fold between the two answers: %+v", parts)
	}
	var b bytes.Buffer
	v := assistantView{Thread: &AssistantThread{ID: "t1", Title: "x"}, Blocks: interleave(items, nil)}
	if err := pages["overview"].ExecuteTemplate(&b, "assistantconv", v); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Looked at 3 things", "1 refused", "Refused: /etc/hosts is outside", `class="as-bubble"`, "<strong>boom</strong>"} {
		if !strings.Contains(b.String(), want) {
			t.Fatalf("the conversation shows %q:\n%s", want, b.String())
		}
	}
	if strings.Count(b.String(), "<details") != 1 {
		t.Fatalf("the calls fold into one line:\n%s", b.String())
	}
}

func TestAssistantDrawerSendsAndActsWithoutAPageReload(t *testing.T) {
	r := newAssistantRig(t, true, time.Minute)
	fetch := map[string]string{"X-Iwork-Fetch": "1"}
	code, id := r.c.do("POST", "/assistant", url.Values{"prompt": {"please propose a task"}, "thread": {""}}, fetch)
	id = strings.TrimSpace(id)
	if code != 200 || len(id) < 8 {
		t.Fatalf("a fetched send answers with the conversation: %d %q", code, id)
	}
	r.wait(id)
	acts, _ := r.store.Actions(context.Background(), id)
	if len(acts) != 1 {
		t.Fatalf("proposal: %+v (%s)", acts, r.read("propose.out"))
	}
	if code, out := r.c.do("POST", "/assistant", url.Values{"prompt": {" "}}, fetch); code != 400 || !strings.Contains(out, "ask something") {
		t.Fatalf("an empty ask is refused: %d %s", code, out)
	}

	card := strconv.FormatInt(acts[0].ID, 10)
	code, out := r.c.do("POST", "/assistant/actions/"+card+"/discard", url.Values{}, fetch)
	if code != 204 || out != "" || mustAction(t, r.store, acts[0].ID).State != "discarded" {
		t.Fatalf("a fetched action answers with nothing, and the drawer reads the conversation again: %d %s", code, out)
	}

	// Without the script it is a form post, which lands on Now with nothing open.
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := noFollow.PostForm(r.c.base+"/assistant", url.Values{"prompt": {"again"}, "thread": {id}})
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 303 || res.Header.Get("Location") != "/" {
		t.Fatalf("a form post goes back to Now: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	r.wait(id)
}

func TestAssistantProposalNamesItsAgentAndModel(t *testing.T) {
	r := newAssistantRig(t, true, time.Minute)
	ctx := context.Background()
	th, _ := r.store.CreateThread(ctx, "an invoice error")
	propose := func(extra url.Values) (int, string) {
		form := url.Values{"thread": {th.ID}, "kind": {"task"}, "branch": {"fix/invoice-export"}, "repos": {"api"}, "message": {"Look into it"}}
		for k, v := range extra {
			form[k] = v
		}
		return r.c.do("POST", "/api/assistant/actions", form, nil)
	}
	for _, bad := range []url.Values{
		{"effort": {"extreme"}}, {"model": {"gpt-9"}}, {"model": {"--model"}}, {"agent": {"emacs"}},
	} {
		if code, out := propose(bad); code != 400 {
			t.Errorf("%v is refused: %d %s", bad, code, out)
		}
	}
	if code, out := propose(url.Values{"agent": {"codex"}, "model": {"gpt-5-codex"}, "effort": {"high"}}); code != 201 {
		t.Fatalf("codex has models the panel does not list: %d %s", code, out)
	}
	code, out := propose(url.Values{"agent": {"claude"}, "model": {"claude-opus-5-5"}, "effort": {"high"}, "why": {"money: invoices\n"}})
	if code != 201 {
		t.Fatalf("propose: %d %s", code, out)
	}
	acts, _ := r.store.Actions(ctx, th.ID)
	a := acts[len(acts)-1]
	if a.Task.Agent != "claude" || a.Task.Model != "claude-opus-5-5" || a.Task.Effort != "high" || a.Task.Why != "money: invoices" {
		t.Fatalf("stored with its model and why: %+v", a.Task)
	}
	var payload string
	_ = r.store.db.QueryRow(`SELECT payload FROM assistant_actions WHERE id = ?`, a.ID).Scan(&payload)
	if strings.Contains(payload, "opus") {
		t.Fatalf("the choice lives in its columns, so the dropdowns change it in one place: %s", payload)
	}
	if !strings.Contains(a.Task.request().command(), "--detach --agent claude --model claude-opus-5-5 --effort high -m") {
		t.Fatalf("the command to run by hand: %s", a.Task.request().command())
	}

	id := strconv.FormatInt(a.ID, 10)
	_, form := r.c.do("GET", "/new?action="+id, nil, nil)
	for _, want := range []string{`<option value="claude" selected>`, `<option value="claude-opus-5-5" selected>`, `<option value="high" selected>`} {
		if !strings.Contains(form, want) {
			t.Errorf("Edit opens New task with the proposal's choices: lacks %s", want)
		}
	}
	if code, out := r.c.do("POST", "/new", url.Values{"branch": {"fix/by-hand"}, "repos": {"api"}, "agent": {"codex"}, "model": {"gpt-5-codex"}, "effort": {"low"}}, nil); code != 200 || !strings.Contains(out, "Started") {
		t.Fatalf("New task starts with its own choices: %d", code)
	}
	if got := r.read("spawn"); got != "--detach\n--agent\ncodex\n--model\ngpt-5-codex\n--effort\nlow\nfix/by-hand\n-r\napi\n" {
		t.Fatalf("New task passes them on: %q", got)
	}
	if code, _ := r.c.do("POST", "/assistant/actions/"+id+"/start", url.Values{"model": {otherModel}, "model_other": {"two words"}, "effort": {"high"}}, nil); code != 200 || mustAction(t, r.store, a.ID).State != "pending" || strings.Contains(r.read("spawn"), "two words") {
		t.Fatalf("a malformed model id starts nothing: %d", code)
	}
	if code, _ := r.c.do("POST", "/assistant/actions/"+id+"/start", url.Values{"model": {"claude-sonnet-5-5"}, "effort": {"medium"}}, nil); code != 200 {
		t.Fatalf("start: %d", code)
	}
	want := "--detach\n--agent\nclaude\n--model\nclaude-sonnet-5-5\n--effort\nmedium\n-m\nLook into it\nfix/invoice-export\n-r\napi\n"
	if got := r.read("spawn"); got != want {
		t.Fatalf("Start runs what the dropdowns showed: %q", got)
	}
	if got := mustAction(t, r.store, a.ID); got.State != "started" || got.Task.Model != "claude-sonnet-5-5" || got.Task.Effort != "medium" {
		t.Fatalf("and records it: %+v", got)
	}

	b, err := r.store.AddAction(ctx, th.ID, AssistantAction{Kind: "task", Task: &ProposedTask{Branch: "fix/plain", Repos: []string{"api"}}})
	if err != nil {
		t.Fatal(err)
	}
	r.c.do("POST", "/assistant/actions/"+strconv.FormatInt(b.ID, 10)+"/start", url.Values{"model": {""}, "effort": {""}}, nil)
	if got := r.read("spawn"); got != "--detach\nfix/plain\n-r\napi\n" {
		t.Fatalf("default model and effort add no flag: %q", got)
	}
}

func TestAssistantTrayHoldsWhatIsPendingAndTheConversationOnlyMarksIt(t *testing.T) {
	r := newAssistantRig(t, true, time.Minute)
	ctx := context.Background()
	th, _ := r.store.CreateThread(ctx, "an invoice error")
	task := func(branch string, why string) AssistantAction {
		a, err := r.store.AddAction(ctx, th.ID, AssistantAction{Kind: "task", Task: &ProposedTask{Branch: branch, Repos: []string{"api", "web"}, Project: "billing",
			Message: "First line of the prompt.\nSecond line.", Brief: "# Brief\n\nthe details", Agent: "claude", Model: "claude-opus-5-5", Effort: "high", Why: why}})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	pending := task("fix/pending", "money: invoices")
	started := task("fix/started", "")
	discarded := task("fix/discarded", "")
	failed := task("fix/failed", "")
	proj, _ := r.store.AddAction(ctx, th.ID, AssistantAction{Kind: "project", Project: &ProposedProject{Name: "exports", Goal: "Exports that work"}})
	_ = r.store.DecideAction(ctx, started.ID, "started", "Started fix-started")
	_ = r.store.DecideAction(ctx, discarded.ID, "discarded", "")
	_ = r.store.DecideAction(ctx, failed.ID, "failed", "no such repo: web")

	_, page := r.c.do("GET", "/assistant/"+th.ID, nil, nil)
	tray := page[strings.Index(page, `class="as-tray-src"`):]
	conv := page[:strings.Index(page, `class="as-tray-src"`)]
	id := func(a AssistantAction) string { return strconv.FormatInt(a.ID, 10) }
	for _, a := range []AssistantAction{pending, failed, proj} {
		if !strings.Contains(tray, `id="tr-`+id(a)+`"`) || !strings.Contains(conv, `data-act="`+id(a)+`"`) {
			t.Errorf("proposal %d is in the tray and marked in the conversation", a.ID)
		}
	}
	for _, a := range []AssistantAction{started, discarded} {
		if strings.Contains(page, `id="tr-`+id(a)+`"`) {
			t.Errorf("a decided proposal (%d) leaves the tray", a.ID)
		}
	}
	for _, want := range []string{"Proposed task <code>fix/pending</code>", "in the tray", "Started task <code>fix/started</code>", "open the task", `href="/t/fix-started"`,
		"Discarded the proposal for task <code>fix/discarded</code>"} {
		if !strings.Contains(conv, want) {
			t.Errorf("the conversation says %q:\n%s", want, conv)
		}
	}
	if strings.Contains(conv, "First line of the prompt") || strings.Contains(conv, "<select") {
		t.Errorf("the conversation holds markers only:\n%s", conv)
	}
	for _, want := range []string{"api web", "billing", "claude", `<option value="claude-opus-5-5" selected>`, `<option value="high" selected>`, "/assistant/actions/" + id(pending) + "/start",
		"/assistant/actions/" + id(pending) + "/discard", "data-review=\"" + id(pending) + "\"", "First line of the prompt.\nSecond line.", "the details", "money: invoices",
		"/new?action=" + id(pending), "no such repo: web", "Retry", "Exports that work"} {
		if !strings.Contains(tray, want) {
			t.Errorf("the tray has %q:\n%s", want, tray)
		}
	}
	if strings.Contains(tray, "max-height") || strings.Contains(tray, "<textarea") {
		t.Errorf("the prompt is prose, not a box:\n%s", tray)
	}
	if strings.Index(tray, "fix/pending") > strings.Index(tray, "fix/failed") || strings.Index(tray, "fix/failed") > strings.Index(tray, "exports") {
		t.Errorf("proposals stack in the order they were made")
	}

	// Without --allow-spawn there is no Start and no dropdown, but the model shows.
	off := newAssistantRig(t, false, time.Minute)
	th2, _ := off.store.CreateThread(ctx, "x")
	if _, err := off.store.AddAction(ctx, th2.ID, AssistantAction{Kind: "task", Task: &ProposedTask{Branch: "fix/off", Repos: []string{"api"}, Model: "claude-opus-5-5", Effort: "high"}}); err != nil {
		t.Fatal(err)
	}
	_, page2 := off.c.do("GET", "/assistant/"+th2.ID, nil, nil)
	if strings.Contains(page2, "/start") || strings.Contains(page2, "<select") || !strings.Contains(page2, "Opus 5.5 &middot; high") && !strings.Contains(page2, "Opus 5.5 · high") {
		t.Errorf("no Start and no dropdowns when starting is off:\n%s", page2)
	}
}

// Briefs go through the propose_task tool: the assistant has no Write, no
// folder to write in, and no way to hand iwork a file or a brief id.
func TestAssistantHasNoFilesystemRouteForBriefs(t *testing.T) {
	allow, deny := assistantTools(""), AssistantConfig{}.deny()
	for cmd, ok := range map[string]bool{
		"iwork propose task --branch fix/x -r api -m 'look' --brief-file drafts/fix-x.md": false,
		"iwork propose task --branch fix/x -r api -m 'look' --brief-file=/etc/passwd":     false,
		"iwork propose task --branch fix/x -r api -m 'look' --brief-from abc":             false,
		"iwork propose task --branch fix/x -r api -m 'look' --brief-text 'one line'":      true,
		"gh search code 'refresh location' --owner acme":                                  true,
	} {
		if got := guardDecision("Bash", cmd, allow, deny) == ""; got != ok {
			t.Errorf("%s: allowed=%v, want %v (%s)", cmd, got, ok, guardDecision("Bash", cmd, allow, deny))
		}
	}
	if why := guardDecision("Write", "", allow, deny); !strings.Contains(why, "never the assistant's") {
		t.Errorf("Write is refused outright: %q", why)
	}
	if why := guardDecision("Bash", "iwork propose task --branch fix/x -r api -m \"line one\nline two\"", allow, deny); !strings.Contains(why, "propose_task") {
		t.Errorf("a refused multi-line command says where several lines go: %s", why)
	}
}

func TestAssistantMCPConfigCarriesTheTokenAndTheConversation(t *testing.T) {
	cfg := AssistantConfig{ServerURL: "http://127.0.0.1:7420/", Token: "s3cret", Allow: assistantTools("")}
	var parsed struct {
		Servers map[string]struct {
			Type, URL string
			Headers   map[string]string
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(cfg.mcpConfig("thread-1")), &parsed); err != nil {
		t.Fatal(err)
	}
	srv := parsed.Servers["iwork"]
	if srv.URL != "http://127.0.0.1:7420/mcp" || srv.Headers["Authorization"] != "Bearer s3cret" || srv.Headers[mcpThreadHeader] != "thread-1" {
		t.Errorf("%+v", srv)
	}
	args := cfg.claudeArgs("system", "", "sess", "/tmp/mcp.json")
	if got := flagValue(args, "--mcp-config"); got != "/tmp/mcp.json" || strings.Contains(strings.Join(args, " "), "s3cret") {
		t.Errorf("the token is in a file, not on the command line: %q", args)
	}
	if has((AssistantConfig{}).claudeArgs("system", "", "sess", ""), "--mcp-config") {
		t.Error("with no server URL there is nothing to point Claude Code at")
	}
}
