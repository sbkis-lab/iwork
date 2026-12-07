package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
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
        *ask*) : > "$d/asked"; reply '{"type":"control_request","request_id":"perm-1","request":{"subtype":"can_use_tool","tool_name":"Write","description":"notes.txt","input":{"file_path":"notes.txt"}}}' ;;
        *long*) ;;
        *) reply '{"type":"result","subtype":"success"}' ;;
      esac ;;
  esac
done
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
	if !strings.Contains(page, "It asks to use Write") || !strings.Contains(page, "notes.txt") || !strings.Contains(page, "Stop its turn") {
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
}

func (r *answerRig) target(id string) deliveryTarget {
	ts, _ := r.store.deliveryTargets(context.Background(), id)
	return ts[id]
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
	h := newHolder("sess-1", stub, socket, filepath.Join(stub, "claude"), []string{"--model", "sonnet"}, false)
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
	_ = late.enc.Encode(holdIn{Type: "permission", ID: "perm-1", Allow: true})
	c.next("answered")
	c.next("idle")
	if a := read("answers"); !strings.Contains(a, `"behavior":"allow"`) || !strings.Contains(a, `"updatedInput":{"file_path":"notes.txt"}`) {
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

	// Claude ending is not the end of the holder: the next message goes on
	// with the same conversation.
	h.stop()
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
