package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeHeldClaude speaks Claude Code's stream-json the way the holder uses it:
// a message that says "ask" asks for a permission and waits for the answer,
// "long" holds its turn until an interrupt.
const fakeHeldClaude = `#!/bin/sh
d="$STUB_DIR"
printf '%s\n' "$@" >> "$d/args"
printf '%s\n' "$IWORK_HELD" > "$d/held"
reply() { printf '%s\n' "$1"; }
while IFS= read -r line; do
  case "$line" in
    *'"subtype":"initialize"'*) reply '{"type":"control_response","response":{"subtype":"success"}}' ;;
    *'"subtype":"interrupt"'*)
      [ -f "$d/asked" ] && reply '{"type":"control_cancel_request","request_id":"perm-1"}'
      reply '{"type":"result","subtype":"error_during_execution"}' ;;
    *'"type":"control_response"'*) rm -f "$d/asked"; printf '%s\n' "$line" >> "$d/answers"; reply '{"type":"result","subtype":"success"}' ;;
    *'"type":"user"'*)
      printf '%s\n' "$line" >> "$d/messages"
      case "$line" in
        *ask*) : > "$d/asked"; reply '{"type":"control_request","request_id":"perm-1","request":{"subtype":"can_use_tool","tool_name":"Write","description":"notes.txt","input":{"file_path":"notes.txt"},"permission_suggestions":[{"type":"setMode","mode":"acceptEdits","destination":"session"}]}}' ;;
        *long*) ;;
        *) reply '{"type":"result","subtype":"success"}' ;;
      esac ;;
  esac
done
`

// fakeHeldCodex is 'codex exec --json': one turn, then it exits. "slow" holds
// the turn until it is interrupted or a second has passed.
const fakeHeldCodex = `#!/bin/sh
d="$STUB_DIR"
printf '%s\n' "$*" >> "$d/codex-args"
text="$(cat)"
printf '%s\n' "$text" >> "$d/codex-messages"
printf '{"type":"thread.started","thread_id":"0190aaaa-bbbb-7ccc-8ddd-eeeeeeeeeeee"}\n'
case "$text" in *slow*) trap 'exit 130' INT; sleep 1 & wait ;; esac
printf '{"type":"turn.completed"}\n'
`

type holdClient struct {
	t   *testing.T
	c   net.Conn
	r   *bufio.Scanner
	enc *json.Encoder
}

func dialHold(t *testing.T, socket string) *holdClient {
	t.Helper()
	var c net.Conn
	var err error
	for range 200 {
		if c, err = net.Dial("unix", socket); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return &holdClient{t, c, bufio.NewScanner(c), json.NewEncoder(c)}
}

// next is the next thing the holder says of the given type.
func (h *holdClient) next(typ string) holdOut {
	h.t.Helper()
	_ = h.c.SetReadDeadline(time.Now().Add(5 * time.Second))
	for h.r.Scan() {
		var o holdOut
		if json.Unmarshal(h.r.Bytes(), &o) == nil && o.Type == typ {
			return o
		}
	}
	h.t.Fatalf("no %s from the holder: %v", typ, h.r.Err())
	return holdOut{}
}

// The panel reaches an agent iwork runs itself: messages, its permission
// requests, a stop, and nothing once its holder is gone.
func TestThePanelWorksAnAgentWithoutATerminal(t *testing.T) {
	r := newAnswerRig(t)
	stub := t.TempDir()
	t.Setenv("STUB_DIR", stub)
	writeFiles(t, stub, map[string]string{"claude": fakeHeldClaude})
	if err := os.Chmod(filepath.Join(stub, "claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Unix socket paths are limited to about 100 bytes, which TMPDIR on macOS
	// plus a session id goes past.
	held, err := os.MkdirTemp("/tmp", "ih")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(held) })
	r.s.config.HeldDir, r.s.config.Assistant.Claude, r.s.config.TasksDir = held, filepath.Join(stub, "claude"), filepath.Dir(stub)
	r.s.config.RunHolder = func(args, env []string) {
		h, prompt, err := holdFromArgs(args[1:])
		if err != nil {
			t.Error(err)
			return
		}
		go func() {
			if err := h.run(prompt); err != nil {
				t.Error(err)
			}
		}()
	}
	read := func(name string) string { b, _ := os.ReadFile(filepath.Join(stub, name)); return string(b) }

	elsewhere, err := os.MkdirTemp("", "elsewhere")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(elsewhere) })
	if code, _ := r.c.do("POST", "/api/held", url.Values{"dir": {elsewhere}, "prompt": {"x"}}, nil); code != 400 {
		t.Errorf("a folder outside the tasks and projects is refused: %d", code)
	}
	if code, _ := r.c.do("POST", "/api/held", url.Values{"dir": {stub}, "resume": {"../../x"}}, nil); code != 400 {
		t.Errorf("a session id that is no id is refused: %d", code)
	}
	if env := heldEnv([]string{"IWORK_MASTER_OF=billing", "PATH=/nowhere", "IWORK_MASTER_OF=../x"}); len(env) != 1 || env[0] != "IWORK_MASTER_OF=billing" {
		t.Errorf("only a master's project passes: %q", env)
	}
	code, body := r.c.do("POST", "/api/held", url.Values{"dir": {stub}, "prompt": {"Start on the bug"}, "arg": {"--model", "sonnet"}}, nil)
	id := strings.TrimSpace(body)
	if code != 200 || len(id) != 36 {
		t.Fatalf("start: %d %s", code, body)
	}
	t.Cleanup(func() { _ = r.s.holdCall(context.Background(), id, holdIn{Type: "stop"}) })
	// What the hooks register for it.
	r.agent("fix-bug", id, heldPane, "working")
	if mode, _ := r.store.answerMode(r.target(id)); mode != "send" {
		t.Errorf("the panel can send to it: %q", mode)
	}

	rr := hxDo(t, r.c, "POST", "/s/"+id+"/message", url.Values{"text": {"ask before you write"}}, hx)
	if rr.code >= 300 {
		t.Fatalf("message: %d %s", rr.code, rr.body)
	}
	var perms []holdPermission
	for i := 0; i < 200 && len(perms) == 0; i++ {
		time.Sleep(10 * time.Millisecond)
		perms = r.s.HeldPermissions(id)
	}
	if len(perms) != 1 || perms[0].Show() != "notes.txt" {
		t.Fatalf("its permission request: %+v", perms)
	}
	if st := r.of(id).State; st != "waiting" {
		t.Errorf("it waits on the operator: %s", st)
	}
	_, page := r.c.do("GET", "/s/"+id, nil, nil)
	if !strings.Contains(page, "It asks to use Write") || !strings.Contains(page, "notes.txt") || !strings.Contains(page, "Stop its turn") || !strings.Contains(page, "Allow for this session") {
		t.Error("the session page shows the request and a stop")
	}
	if rr := hxDo(t, r.c, "POST", "/s/"+id+"/permission", url.Values{"req": {"perm-1"}, "allow": {"0"}, "note": {"not there"}}, hx); rr.code >= 300 {
		t.Fatalf("deny: %d %s", rr.code, rr.body)
	}
	for i := 0; i < 200 && read("answers") == ""; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if a := read("answers"); !strings.Contains(a, `"behavior":"deny"`) || !strings.Contains(a, "not there") {
		t.Errorf("the answer reached Claude: %s", a)
	}
	for i := 0; i < 200 && len(r.s.HeldPermissions(id)) > 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if len(r.s.HeldPermissions(id)) != 0 {
		t.Error("an answered request is gone")
	}
	if rr := hxDo(t, r.c, "POST", "/s/"+id+"/interrupt", nil, hx); rr.code >= 300 {
		t.Errorf("stop: %d %s", rr.code, rr.body)
	}
	if !strings.Contains(read("messages"), "Start on the bug") {
		t.Errorf("the first prompt went first: %s", read("messages"))
	}

	if err := r.s.holdCall(context.Background(), id, holdIn{Type: "stop"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200 && r.s.heldAlive(id); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if mode, _ := r.store.answerMode(r.target(id)); mode != "" {
		t.Errorf("a stopped agent is not running: %q", mode)
	}

	// After a reboot, resurrect starts it again on the same conversation.
	if _, list := r.c.do("GET", "/api/held", nil, nil); !strings.Contains(list, "fix-bug\t"+id+"\tclaude\t") || !strings.Contains(list, "stopped") {
		t.Errorf("the list: %q", list)
	}
	if _, out := r.c.do("POST", "/api/held/resume", url.Values{"dry": {"1"}}, nil); out != "fix-bug\twould start it again\n" || r.s.heldAlive(id) {
		t.Errorf("a dry run: %q", out)
	}
	if _, out := r.c.do("POST", "/api/held/resume", nil, nil); out != "fix-bug\tstarted again\n" || !r.s.heldAlive(id) {
		t.Fatalf("resumed: %q", out)
	}
	if args := read("args"); !strings.Contains(args, "--resume\n"+id) || strings.Count(args, "--model\nsonnet") != 2 {
		t.Errorf("on its conversation, with its arguments: %s", args)
	}
	// update-agents restarts the running ones, leaving one at work alone.
	_ = r.store.SetSessionState(context.Background(), id, "working")
	if _, out := r.c.do("POST", "/api/held/restart", nil, nil); !strings.Contains(out, "left alone") {
		t.Errorf("at work: %q", out)
	}
	if _, out := r.c.do("POST", "/api/held/restart", url.Values{"busy": {"1"}}, nil); out != "fix-bug\trestarted\n" || !r.s.heldAlive(id) {
		t.Errorf("restarted: %q", out)
	}
}

func (r *answerRig) target(id string) deliveryTarget {
	ts, _ := r.store.deliveryTargets(context.Background(), id)
	return ts[id]
}

// A Codex agent is registered by the id Codex gives it, and goes with its task.
func TestTheServerFollowsACodexAgentByItsThread(t *testing.T) {
	r := newAnswerRig(t)
	stub := t.TempDir()
	t.Setenv("STUB_DIR", stub)
	writeFiles(t, stub, map[string]string{"bin/codex": fakeHeldCodex})
	if err := os.Chmod(filepath.Join(stub, "bin", "codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Join(stub, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	held, err := os.MkdirTemp("/tmp", "ih")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(held) })
	r.s.config.HeldDir, r.s.config.TasksDir = held, filepath.Dir(stub)
	r.s.config.RunHolder = func(args, env []string) {
		h, prompt, err := holdFromArgs(args[1:])
		if err != nil {
			t.Error(err)
			return
		}
		go func() { _ = h.run(prompt) }()
	}
	tk, err := r.store.CreateTask(context.Background(), NewTask{Name: "cx-task", Branch: "cx-task"})
	if err != nil {
		t.Fatal(err)
	}
	if code, body := r.c.do("POST", "/api/held", url.Values{"dir": {stub}, "agent": {"codex"}, "task": {tk.ID}, "prompt": {"go"}}, nil); code != 200 {
		t.Fatalf("start: %d %s", code, body)
	}
	const thread = "0190aaaa-bbbb-7ccc-8ddd-eeeeeeeeeeee"
	for i := 0; i < 300 && !r.store.SessionExists(context.Background(), thread); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if x := r.target(thread); x.Pane != heldPane || x.TaskID != tk.ID || x.Agent != "codex" {
		t.Fatalf("registered by its thread: %+v", x)
	}
	if mode, _ := r.store.answerMode(r.target(thread)); mode != "send" {
		t.Errorf("the panel sends to it: %q", mode)
	}
	if _, out := r.c.do("POST", "/api/held/stop", url.Values{"task": {tk.ID}}, nil); strings.TrimSpace(out) != "1" {
		t.Errorf("stopped with its task: %q", out)
	}
	for i := 0; i < 100 && r.s.heldAlive(thread); i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if _, out := r.c.do("POST", "/api/held/resume", nil, nil); out != "cx-task\tstarted again\n" {
		t.Errorf("resumed by its thread: %q", out)
	}
	if err := r.s.holdCall(context.Background(), thread, holdIn{Type: "message", Text: "and on"}); err != nil {
		t.Fatal(err)
	}
	args := func() string { b, _ := os.ReadFile(filepath.Join(stub, "codex-args")); return string(b) }
	for i := 0; i < 200 && strings.Count(args(), "\n") < 2; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(args(), "resume "+thread) {
		t.Errorf("the next message goes on with the same conversation: %s", args())
	}
	_, _ = r.c.do("POST", "/api/held/stop", url.Values{"task": {tk.ID}}, nil)
}

func TestAHolderRunsCodexATurnAtATime(t *testing.T) {
	stub := t.TempDir()
	t.Setenv("STUB_DIR", stub)
	writeFiles(t, stub, map[string]string{"codex": fakeHeldCodex})
	if err := os.Chmod(filepath.Join(stub, "codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	sockDir, err := os.MkdirTemp("/tmp", "ih")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	socket := filepath.Join(sockDir, "h.sock")
	h := newHolder("holder-1", stub, socket, "codex", filepath.Join(stub, "codex"), []string{"--sandbox", "workspace-write"}, false)
	go func() { _ = h.run("") }()
	c := dialHold(t, socket)
	c.next("hello")
	_ = c.enc.Encode(holdIn{Type: "message", Text: "first"})
	if th := c.next("thread"); th.Thread != "0190aaaa-bbbb-7ccc-8ddd-eeeeeeeeeeee" {
		t.Fatalf("the thread: %+v", th)
	}
	c.next("idle")
	// Reachable by the id Codex's hooks register the session with.
	if c2, err := net.Dial("unix", filepath.Join(sockDir, "0190aaaa-bbbb-7ccc-8ddd-eeeeeeeeeeee.sock")); err != nil {
		t.Errorf("by its thread: %v", err)
	} else {
		c2.Close()
	}
	read := func(name string) string { b, _ := os.ReadFile(filepath.Join(stub, name)); return string(b) }

	// A message while a turn runs waits for it, then gets its own turn.
	_ = c.enc.Encode(holdIn{Type: "message", Text: "slow one"})
	c.next("working")
	_ = c.enc.Encode(holdIn{Type: "message", Text: "and then this"})
	c.next("idle")
	if m := read("codex-messages"); !strings.Contains(m, "first\nslow one\nand then this") {
		t.Errorf("one turn each, in order: %q", m)
	}
	args := strings.Split(strings.TrimSpace(read("codex-args")), "\n")
	if len(args) != 3 || !strings.HasPrefix(args[0], "exec --json --skip-git-repo-check -c approval_policy=\"never\" --sandbox workspace-write -") ||
		!strings.HasSuffix(args[2], "resume 0190aaaa-bbbb-7ccc-8ddd-eeeeeeeeeeee -") {
		t.Errorf("a new conversation, then the same one: %q", args)
	}
	// An image goes as one --image each, after the thread, and a message of
	// files alone still says something.
	shot := filepath.Join(stub, "s.png")
	_ = os.WriteFile(shot, []byte("\x89PNG\r\n\x1a\nimage"), 0o600)
	_ = c.enc.Encode(holdIn{Type: "message", Files: []string{shot}})
	c.next("idle")
	if a := read("codex-args"); !strings.Contains(a, "resume 0190aaaa-bbbb-7ccc-8ddd-eeeeeeeeeeee --image="+shot+" -") {
		t.Errorf("the image: %s", a)
	}
	if m := read("codex-messages"); !strings.Contains(m, "See the attached files.") {
		t.Errorf("files alone: %s", m)
	}
	// An interrupt stops the turn and drops what waited behind it.
	_ = c.enc.Encode(holdIn{Type: "message", Text: "slow again"})
	c.next("working")
	_ = c.enc.Encode(holdIn{Type: "message", Text: "never sent"})
	_ = c.enc.Encode(holdIn{Type: "interrupt"})
	c.next("idle")
	if strings.Contains(read("codex-messages"), "never sent") {
		t.Error("the queue goes with an interrupt")
	}
	_ = c.enc.Encode(holdIn{Type: "stop"})
	time.Sleep(100 * time.Millisecond)
	if _, err := os.Lstat(filepath.Join(sockDir, "0190aaaa-bbbb-7ccc-8ddd-eeeeeeeeeeee.sock")); !os.IsNotExist(err) {
		t.Error("its link goes with it")
	}
}

func TestAHolderRunsAnAgentWithoutATerminal(t *testing.T) {
	stub := t.TempDir()
	t.Setenv("STUB_DIR", stub)
	writeFiles(t, stub, map[string]string{"claude": fakeHeldClaude})
	if err := os.Chmod(filepath.Join(stub, "claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A short path: Unix socket paths are limited to about 100 bytes.
	sockDir, err := os.MkdirTemp("", "ih")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	socket := filepath.Join(sockDir, "s.sock")
	h := newHolder("sess-1", stub, socket, "claude", filepath.Join(stub, "claude"), []string{"--model", "sonnet"}, false)
	h.idle = time.Minute
	done := make(chan error, 1)
	go func() { done <- h.run("Fix the bug") }()

	c := dialHold(t, socket)
	if hello := c.next("hello"); hello.Session != "sess-1" {
		t.Errorf("hello: %+v", hello)
	}
	if fi, err := os.Stat(socket); err != nil || fi.Mode().Perm()&0o077 != 0 {
		t.Errorf("only the operator can open the socket: %v %v", fi.Mode(), err)
	}
	read := func(name string) string { b, _ := os.ReadFile(filepath.Join(stub, name)); return string(b) }
	for i := 0; i < 200 && !strings.Contains(read("messages"), "Fix the bug"); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	args := read("args")
	for _, want := range []string{"--input-format\nstream-json", "--permission-prompt-tool\nstdio", "--model\nsonnet", "--session-id\nsess-1"} {
		if !strings.Contains(args, want) {
			t.Errorf("no %q in %s", strings.ReplaceAll(want, "\n", " "), args)
		}
	}
	if !strings.Contains(read("messages"), "Fix the bug") || strings.TrimSpace(read("held")) != "sess-1" {
		t.Errorf("the first prompt is the first message, with IWORK_HELD for the hooks: %q %q", read("messages"), read("held"))
	}

	// A permission waits for the operator, and is still there for a server
	// that connects later.
	_ = c.enc.Encode(holdIn{Type: "message", Text: "ask first"})
	p := c.next("permission")
	if p.Perm == nil || p.Perm.ID != "perm-1" || p.Perm.Tool != "Write" {
		t.Fatalf("permission: %+v", p)
	}
	late := dialHold(t, socket)
	if hello := late.next("hello"); len(hello.Pending) != 1 || !hello.Working {
		t.Errorf("a server that comes later sees it: %+v", hello)
	}
	_ = late.enc.Encode(holdIn{Type: "permission", ID: "perm-1", Allow: true, Always: true})
	c.next("answered")
	c.next("idle")
	if a := read("answers"); !strings.Contains(a, `"behavior":"allow"`) || !strings.Contains(a, `"updatedInput":{"file_path":"notes.txt"}`) || !strings.Contains(a, `"updatedPermissions":[{"type":"setMode"`) {
		t.Errorf("the answer: %s", a)
	}
	_ = c.enc.Encode(holdIn{Type: "permission", ID: "perm-1", Allow: true})
	if e := c.next("error"); !strings.Contains(e.Error, "no permission request") {
		t.Errorf("an answer twice: %+v", e)
	}

	// A long turn is stopped.
	_ = c.enc.Encode(holdIn{Type: "message", Text: "long job"})
	c.next("working")
	_ = c.enc.Encode(holdIn{Type: "interrupt"})
	c.next("idle")

	// A request Claude gives up on, after an interrupt, is no longer waiting.
	_ = c.enc.Encode(holdIn{Type: "message", Text: "ask again"})
	c.next("permission")
	_ = c.enc.Encode(holdIn{Type: "interrupt"})
	if a := c.next("answered"); a.ID != "perm-1" {
		t.Errorf("cancelled: %+v", a)
	}
	if again := dialHold(t, socket).next("hello"); len(again.Pending) != 0 {
		t.Errorf("nothing waits after it: %+v", again.Pending)
	}

	// Claude left with nothing to do is ended, which is not the end of the
	// holder: the next message goes on with the same conversation.
	_ = c.enc.Encode(holdIn{Type: "message", Text: "long again"})
	c.next("working")
	h.idleCheck(time.Now().Add(time.Hour))
	if hello := dialHold(t, socket).next("hello"); !hello.Running {
		t.Fatal("one at work is not idle")
	}
	_ = c.enc.Encode(holdIn{Type: "interrupt"})
	c.next("idle")
	h.idleCheck(time.Now())
	h.idleCheck(time.Now().Add(time.Hour))
	c.next("exited")
	_ = c.enc.Encode(holdIn{Type: "message", Text: "and again"})
	c.next("idle")
	if args := read("args"); !strings.Contains(args, "--resume\nsess-1") {
		t.Errorf("started again on the same session: %s", args)
	}

	_ = c.enc.Encode(holdIn{Type: "stop"})
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the holder did not stop")
	}
	if _, err := os.Stat(socket); !os.IsNotExist(err) {
		t.Error("its socket goes with it")
	}
}

func TestOldLogsOfHoldersThatAreGoneAreRemoved(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "ih")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	const (
		oldGone  = "00000000-0000-0000-0000-000000000001"
		recent   = "00000000-0000-0000-0000-000000000002"
		oldAlive = "00000000-0000-0000-0000-000000000003"
	)
	long := time.Now().Add(-8 * 24 * time.Hour)
	for id, mod := range map[string]time.Time{oldGone: long, recent: time.Now().Add(-24 * time.Hour), oldAlive: long} {
		f := filepath.Join(dir, id+".log")
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(f, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	other := filepath.Join(dir, "notes.log")
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(other, long, long); err != nil {
		t.Fatal(err)
	}
	s := &Server{}
	s.config.HeldDir = dir
	l, err := net.Listen("unix", s.heldSocket(oldAlive))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	s.removeStaleHeldLogs(time.Now())

	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	if exists(filepath.Join(dir, oldGone+".log")) {
		t.Error("the old log of a holder that is gone stays")
	}
	for _, keep := range []string{recent, oldAlive} {
		if !exists(filepath.Join(dir, keep+".log")) {
			t.Errorf("log %s was removed", keep)
		}
	}
	if !exists(other) {
		t.Error("a file that is not a session's log was removed")
	}
}

// A screenshot from the panel reaches an agent iwork runs as an image, and one
// in a terminal by its path; the conversation shows it in place.
func TestScreenshotsGoToAgentsFromThePanel(t *testing.T) {
	r := newAnswerRig(t)
	stub := t.TempDir()
	t.Setenv("STUB_DIR", stub)
	writeFiles(t, stub, map[string]string{"claude": fakeHeldClaude})
	if err := os.Chmod(filepath.Join(stub, "claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	held, err := os.MkdirTemp("/tmp", "ih")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(held) })
	uploads := filepath.Join(t.TempDir(), "uploads")
	r.s.config.HeldDir, r.s.config.Assistant.Claude, r.s.config.TasksDir, r.s.config.UploadDir = held, filepath.Join(stub, "claude"), filepath.Dir(stub), uploads
	r.s.config.RunHolder = func(args, env []string) {
		h, prompt, _ := holdFromArgs(args[1:])
		go func() { _ = h.run(prompt) }()
	}
	_, body := r.c.do("POST", "/api/held", url.Values{"dir": {stub}}, nil)
	id := strings.TrimSpace(body)
	t.Cleanup(func() { _ = r.s.holdCall(context.Background(), id, holdIn{Type: "stop"}) })
	r.agent("shot-task", id, heldPane, "idle")

	png := []byte("\x89PNG\r\n\x1a\nnot really")
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "../../Screen Shot.png")
	_, _ = fw.Write(png)
	_ = mw.Close()
	req, _ := http.NewRequest("POST", r.c.base+"/s/"+id+"/upload", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var up struct {
		Path, URL string
		Image     bool
	}
	_ = json.NewDecoder(resp.Body).Decode(&up)
	resp.Body.Close()
	if resp.StatusCode != 200 || !up.Image || !within(uploads, up.Path) || !strings.HasSuffix(up.Path, "-Screen-Shot.png") {
		t.Fatalf("upload: %d %+v", resp.StatusCode, up)
	}
	if code, _ := r.c.do("GET", up.URL, nil, nil); code != 200 {
		t.Errorf("the panel shows it: %d", code)
	}

	if rr := hxDo(t, r.c, "POST", "/s/"+id+"/message", url.Values{"text": {"look at this"}, "file": {up.Path}}, hx); rr.code >= 300 {
		t.Fatalf("message: %d %s", rr.code, rr.body)
	}
	read := func(name string) string { b, _ := os.ReadFile(filepath.Join(stub, name)); return string(b) }
	for i := 0; i < 200 && !strings.Contains(read("messages"), "look at this"); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if m := read("messages"); !strings.Contains(m, `"type":"image"`) || !strings.Contains(m, `"media_type":"image/png"`) || !strings.Contains(m, base64.StdEncoding.EncodeToString(png)) {
		t.Errorf("Claude gets it as an image: %s", m)
	}
	for _, other := range []string{"/etc/passwd", filepath.Join(uploads, "other-session", "a.png"), filepath.Join(uploads, "seen", "x.png")} {
		_ = os.MkdirAll(filepath.Dir(other), 0o700)
		if !strings.HasPrefix(other, "/etc") {
			_ = os.WriteFile(other, png, 0o600)
		}
		if rr := hxDo(t, r.c, "POST", "/s/"+id+"/message", url.Values{"text": {"x"}, "file": {other}}, hx); rr.code < 400 {
			t.Errorf("only a file kept for this session goes with its message: %s", other)
		}
	}
	fake := filepath.Join(uploads, id, "fake.png")
	_ = os.WriteFile(fake, []byte("<html>not an image</html>"), 0o600)
	if body, err := content("", []string{fake}); err != nil || !strings.Contains(fmt.Sprint(body), "Attached: "+fake) {
		t.Errorf("a .png that is no image goes by its path: %v %v", body, err)
	}
	if got := (OutMessage{Text: "see", Files: []string{up.Path}}).typed(); got != "see\nAttached: "+up.Path {
		t.Errorf("in a terminal, by its path: %q", got)
	}

	// In the transcript: written once, shown by its URL.
	setSeenDir(filepath.Join(uploads, "seen"))
	t.Cleanup(func() { setSeenDir("") })
	line := `{"type":"user","timestamp":"2026-12-08T10:00:00Z","message":{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + base64.StdEncoding.EncodeToString(png) + `"}},{"type":"text","text":"this one"}]}}`
	items := parseTranscriptLine([]byte(line))
	if len(items) != 2 || items[0].Kind != "image" || !strings.HasPrefix(items[0].Text, "/seen/") || items[1].Text != "this one" {
		t.Fatalf("items: %+v", items)
	}
	if code, img := r.c.do("GET", items[0].Text, nil, nil); code != 200 || img != string(png) {
		t.Errorf("served: %d", code)
	}
}
