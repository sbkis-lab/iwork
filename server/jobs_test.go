package main

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAPageSaysWhatIsBeingDoneToItAndTakesItOnce(t *testing.T) {
	dir := t.TempDir()
	stub, goOn := filepath.Join(dir, "iwork"), filepath.Join(dir, "go")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\necho run >> "+dir+"/runs\nwhile [ ! -f "+goOn+" ]; do sleep 0.05; done\necho done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s, c := newTestServer(t, ServeConfig{AllowSpawn: true, IworkBin: stub})
	ctx := context.Background()
	tk, err := s.CreateTask(ctx, NewTask{Name: "fix-x", Branch: "fix-x"})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan int)
	go func() {
		code, _ := c.do("POST", "/t/fix-x/archive", nil, nil)
		done <- code
	}()
	page := ""
	for range 200 {
		if _, page = c.do("GET", "/t/fix-x", nil, nil); strings.Contains(page, `id="doing"`) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(page, "Archiving: stopping its agents and removing its worktrees") {
		t.Fatal("the task's page says it is being archived")
	}
	if code, body := c.do("POST", "/t/"+tk.ID+"/archive", url.Values{}, map[string]string{"X-Iwork-Fetch": "1"}); code != 409 || !strings.Contains(body, "wait until this is done: Archiving") {
		t.Errorf("a second press: %d %s", code, body)
	}
	_ = os.WriteFile(goOn, nil, 0o644)
	if code := <-done; code != 200 && code != 303 {
		t.Errorf("archive: %d", code)
	}
	if _, page = c.do("GET", "/t/fix-x", nil, nil); strings.Contains(page, `id="doing"`) {
		t.Error("done, the page says so no longer")
	}
	if runs, _ := os.ReadFile(filepath.Join(dir, "runs")); strings.Count(string(runs), "run") != 1 {
		t.Errorf("iwork ran: %s", runs)
	}
}

func TestAServerIsNotTheAgentThatStartedIt(t *testing.T) {
	for _, k := range []string{"CLAUDE_CODE_SESSION_ID", "CLAUDE_CODE_MESSAGING_TOKEN", "TMUX_PANE", "CLAUDE_CONFIG_DIR"} {
		t.Setenv(k, "x")
	}
	forgetCaller()
	for k, want := range map[string]string{"CLAUDE_CODE_SESSION_ID": "", "CLAUDE_CODE_MESSAGING_TOKEN": "", "TMUX_PANE": "", "CLAUDE_CONFIG_DIR": "x"} {
		if got := os.Getenv(k); got != want {
			t.Errorf("%s: %q", k, got)
		}
	}
}
