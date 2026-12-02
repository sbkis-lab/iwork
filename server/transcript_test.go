package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const transcriptFixture = `{"type":"user","timestamp":"2026-01-01T10:00:00Z","message":{"role":"user","content":"fix the flaky test"}}
{"type":"assistant","timestamp":"2026-01-01T10:00:01Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"hmm"},{"type":"text","text":"Looking at it."},{"type":"tool_use","id":"x","name":"Bash","input":{"command":"go test ./...\nsecond line"}}]}}
{"type":"user","timestamp":"2026-01-01T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"x","content":[{"type":"text","text":"ok  example 0.1s\nmore"}]}]}}
{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"y","is_error":true,"content":"exit 1"}]}}
{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit","input":{"file_path":"server/ui.go","old_string":"a"}}]}}
this line is not json
{"type":"api-request-blob","message":{"content":[{"type":"text","text":"a copy of the request"}]}}
{"type":"future-kind","message":{"content":"unknown"}}
{"type":"user","isMeta":true,"message":{"content":"injected"}}
{"type":"user","message":{"content":"<command-name>/clear</command-name>"}}
{"type":"assistant","message":{"content":{"unexpected":"shape"}}}
{"type":"assistant","message":{"content":[{"type":"text","text":"Done."}]}}
`

func TestParseTranscript(t *testing.T) {
	got := parseTranscript([]byte(transcriptFixture), 40)
	want := []TranscriptItem{
		{Kind: "user", Text: "fix the flaky test"},
		{Kind: "assistant", Text: "Looking at it."},
		{Kind: "tool", Text: "Bash: go test ./... …"},
		{Kind: "result", Text: "ok  example 0.1s …"},
		{Kind: "result", Text: "exit 1", Err: true},
		{Kind: "tool", Text: "Edit: server/ui.go"},
		{Kind: "assistant", Text: "Done."},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d items: %+v", len(got), got)
	}
	for i := range want {
		if got[i].Kind != want[i].Kind || got[i].Text != want[i].Text || got[i].Err != want[i].Err {
			t.Errorf("item %d: got %+v, want %+v", i, got[i], want[i])
		}
	}
	if last := parseTranscript([]byte(transcriptFixture), 2); len(last) != 2 || last[1].Text != "Done." {
		t.Errorf("the last n: %+v", last)
	}
}

func TestParseTranscriptCompactionAndReminders(t *testing.T) {
	data := `{"type":"user","isCompactSummary":true,"message":{"role":"user","content":"This session is being continued from a previous conversation that ran out of context. Summary: did things.\n<system-reminder>\nnoise\n</system-reminder>"}}
{"type":"user","message":{"role":"user","content":[{"type":"text","text":"This session is being continued from a previous conversation. More."}]}}
{"type":"user","message":{"role":"user","content":"<system-reminder>\ninjected\n</system-reminder>\nplease also run vet<system-reminder>more</system-reminder>"}}
{"type":"user","message":{"role":"user","content":"<system-reminder>only a reminder</system-reminder>"}}
{"type":"user","message":{"role":"user","content":"cut short <system-reminder>never closed"}}
`
	got := parseTranscript([]byte(data), 40)
	want := []TranscriptItem{
		{Kind: "compact", Text: "This session is being continued from a previous conversation that ran out of context. Summary: did things."},
		{Kind: "compact", Text: "This session is being continued from a previous conversation. More."},
		{Kind: "user", Text: "please also run vet"},
		{Kind: "user", Text: "cut short"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d items: %+v", len(got), got)
	}
	for i := range want {
		if got[i].Kind != want[i].Kind || got[i].Text != want[i].Text {
			t.Errorf("item %d: got %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestReadTranscriptTailStartsAtAWholeLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	pad := `{"type":"user","message":{"content":"` + strings.Repeat("x", 4000) + `"}}` + "\n"
	if err := os.WriteFile(path, []byte(pad+transcriptFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	window := int64(len(transcriptFixture)) + 100
	items, err := readTranscriptTail(path, window, window, 40)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) == 0 || items[0].Text != "fix the flaky test" {
		t.Fatalf("a cut first line must be skipped, not misread: %+v", items)
	}
	if items, _ := readTranscriptTail(path, window, 1<<20, 40); len(items) != 8 {
		t.Fatalf("too little in the window: it should look further back, got %d items", len(items))
	}
}

func TestTranscriptOnlyFromTheClaudeDir(t *testing.T) {
	claude, outside := t.TempDir(), t.TempDir()
	inPath := filepath.Join(claude, "slug", "a.jsonl")
	outPath := filepath.Join(outside, "b.jsonl")
	writeFiles(t, claude, map[string]string{"slug/a.jsonl": transcriptFixture})
	writeFiles(t, outside, map[string]string{"b.jsonl": transcriptFixture})
	link := filepath.Join(claude, "slug", "link.jsonl")
	if err := os.Symlink(outPath, link); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		path string
		ok   bool
	}{
		{inPath, true},
		{outPath, false},
		{link, false},
		{filepath.Join(claude, "slug", "..", "..", filepath.Base(outside), "b.jsonl"), false},
		{claude, false},
		{"", false},
	} {
		if _, ok := insideDir(claude, c.path); ok != c.ok {
			t.Errorf("insideDir(%q) = %v", c.path, ok)
		}
	}
	if _, ok := insideDir("", inPath); ok {
		t.Error("no Claude dir configured")
	}

	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{ClaudeDir: claude})
	p, _ := s.CreateProject(ctx, "billing", "")
	for id, path := range map[string]string{"in": inPath, "out": outPath} {
		if err := s.StartSession(ctx, NewSession{ID: id, Role: "master", ProjectID: p.ID, Transcript: path}); err != nil {
			t.Fatal(err)
		}
	}
	if code, body := c.do("GET", "/s/in/tail", nil, nil); code != 200 || !strings.Contains(body, "fix the flaky test") {
		t.Errorf("a transcript in the Claude dir: %d %s", code, body)
	}
	if _, body := c.do("GET", "/s/out/tail", nil, nil); strings.Contains(body, "flaky") || !strings.Contains(body, "No transcript") {
		t.Errorf("a transcript outside the Claude dir was served: %s", body)
	}
	if _, body := c.do("GET", "/s/nobody/tail", nil, nil); !strings.Contains(body, "No transcript") {
		t.Errorf("an unknown session: %s", body)
	}
	if _, body := c.do("GET", "/p/billing", nil, nil); !strings.Contains(body, "fix the flaky test") || !strings.Contains(body, `hx-get="/s/in/tail"`) {
		t.Error("the project page shows the master's tile")
	}
}

func TestTaskPageShowsItsSession(t *testing.T) {
	claude := t.TempDir()
	writeFiles(t, claude, map[string]string{"slug/a.jsonl": transcriptFixture})
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{ClaudeDir: claude})
	task, err := s.CreateTask(ctx, NewTask{Name: "feat-x", Branch: "feat/x"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StartSession(ctx, NewSession{ID: "s1", Role: "task", TaskID: task.ID, Transcript: filepath.Join(claude, "slug", "a.jsonl")}); err != nil {
		t.Fatal(err)
	}
	if _, body := c.do("GET", "/t/feat-x", nil, nil); !strings.Contains(body, "fix the flaky test") || !strings.Contains(body, `hx-get="/s/s1/tail"`) {
		t.Error("a live session's transcript is on its task's page, polled")
	}
	if err := s.EndSession(ctx, "s1", "prompt_input_exit"); err != nil {
		t.Fatal(err)
	}
	_, body := c.do("GET", "/t/feat-x", nil, nil)
	if !strings.Contains(body, "fix the flaky test") || strings.Contains(body, `hx-get="/s/s1/tail"`) {
		t.Error("with no agent running, the last session is shown, and not polled")
	}
}
