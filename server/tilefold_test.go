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

func TestMessagesThatArriveMidTurnAreShown(t *testing.T) {
	human := `{"type":"attachment","timestamp":"t1","attachment":{"type":"queued_command","prompt":"Why frozen? Address legit findings.","origin":{"kind":"human"}}}`
	peer := `{"type":"attachment","timestamp":"t2","attachment":{"type":"queued_command","prompt":"<cross-session-message from=\"uds:/tmp/x.sock\" from-name=\"feat-card\" from-mode=\"prompting\">\nUnderstood: no freeze.\n</cross-session-message>","origin":{"kind":"peer"}}}`
	asUser := `{"type":"user","isMeta":true,"origin":{"kind":"peer"},"timestamp":"t3","message":{"role":"user","content":"Another Claude session sent a message:\n<cross-session-message from=\"uds:/tmp/x.sock\" from-name=\"feat-card\">\nCI is green.\n<artifact-content-authored-by x>junk</artifact-content-authored-by>\n</cross-session-message>"}}`
	other := `{"type":"attachment","timestamp":"t4","attachment":{"type":"deferred_tools_record","tools":[]}}`
	var got []TranscriptItem
	for _, l := range []string{human, peer, asUser, other} {
		got = append(got, parseTranscriptLine([]byte(l))...)
	}
	if len(got) != 3 {
		t.Fatalf("items: %+v", got)
	}
	if got[0].Kind != "user" || got[0].Text != "Why frozen? Address legit findings." {
		t.Errorf("the operator's mid-turn message: %+v", got[0])
	}
	if got[1].Kind != "peer" || got[1].From != "feat-card" || got[1].Text != "Understood: no freeze." {
		t.Errorf("another session's, mid-turn: %+v", got[1])
	}
	if got[2].Kind != "peer" || got[2].Text != "CI is green." {
		t.Errorf("another session's, as a turn of its own: %+v", got[2])
	}
	if !conversationLine([]byte(`{"type":"attachment"`), 100) {
		t.Error("attachment lines are read")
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
