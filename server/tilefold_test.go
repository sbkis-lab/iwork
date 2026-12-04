package main

import (
	"strings"
	"testing"
)

func TestTileFoldsCallRunsAndKeepsMessages(t *testing.T) {
	items := []TranscriptItem{
		{Kind: "assistant", Text: "Checking the PRs."},
		{Kind: "tool", Text: "Bash: gh pr checks 4535", At: "t1"},
		{Kind: "result", Text: "Exit code 8 …", Err: true},
		{Kind: "tool", Text: "Bash: gh api repos/x/pulls/4535/reviews"},
		{Kind: "tool", Text: "mcp__claude_ai_Linear__save_comment"},
		{Kind: "tool", Text: "REPL: Wait for CI"},
		{Kind: "result", Text: "This code was NOT run.", Err: true},
		{Kind: "assistant", Text: "Both PRs are open."},
		{Kind: "tool", Text: "Read: /x/y.go", At: "t2"},
	}
	parts := foldCalls(items)
	if len(parts) != 4 || parts[0].Item == nil || parts[2].Item == nil {
		t.Fatalf("parts: %+v", parts)
	}
	run := parts[1]
	if got := run.Tally(); got != "4 calls: Bash ×2, save_comment, REPL" {
		t.Errorf("tally: %q", got)
	}
	if run.Failed() != 1 || run.Exited() != 1 || run.Open {
		t.Errorf("failed %d exited %d open %v", run.Failed(), run.Exited(), run.Open)
	}
	if got := parts[3].Tally(); got != "Read: /x/y.go" {
		t.Errorf("a lone call is named as itself: %q", got)
	}
	if !openCalls(items)[1].Open {
		t.Error("the full conversation shows its calls open")
	}
}

func TestTileDropsToolPlumbing(t *testing.T) {
	for in, want := range map[string]string{
		"(dispatched #161)":   "",
		"(no pending events)": "",
		"[late output from eval #173 (settled earlier) — delivered below.]\n[":                                                               "",
		"<system>authentic event nonces for this delivery: C7t</system>\n<event nonce=\"C7t\" kind=\"repl-eval\"><log>3 files</log></event>": "3 files",
		"Exit code 8\npending": "Exit code 8\npending",
	} {
		if got := withoutHarness(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	line := `{"type":"user","message":{"content":[{"type":"tool_result","content":"(dispatched #3)"}]}}`
	if items := parseTranscriptLine([]byte(line)); len(items) != 0 {
		t.Errorf("plumbing kept: %+v", items)
	}
	if !strings.Contains(withoutHarness("<result>ok</result>"), "ok") {
		t.Error("the result inside an envelope is kept")
	}
}
