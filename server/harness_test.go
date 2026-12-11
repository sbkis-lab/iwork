package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func jsonLine(t *testing.T, v any) string {
	t.Helper()
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func turnLine(ts, text string) string {
	return `{"parentUuid":"p","isSidechain":false,"type":"user","timestamp":"` + ts + `","message":{"role":"user","content":"` + text + `"}}` + "\n"
}

func replyLine(ts, text, model string, in, created, read int) string {
	return fmt.Sprintf(`{"parentUuid":"p","isSidechain":false,"type":"assistant","timestamp":"%s","version":"2.1.9","effort":"high","requestedModel":"%s","message":{"role":"assistant","model":"%s","content":[{"type":"text","text":"%s"}],"usage":{"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":5}}}`+"\n",
		ts, model, model, text, in, created, read)
}

func blobLine(n int) string {
	return `{"type":"api-request-blob","message":{"content":[{"type":"text","text":"` + strings.Repeat("x", n) + `"}]}}` + "\n"
}

func noticeLine(t *testing.T, ts, id, status string) string {
	body := "<task-notification>\n<task-id>" + id + "</task-id>\n<tool-use-id>t</tool-use-id>\n<status>" + status + "</status>\n<summary>done</summary>\n</task-notification>"
	return jsonLine(t, map[string]any{"type": "queue-operation", "operation": "enqueue", "timestamp": ts, "content": body})
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func appendTo(t *testing.T, path, s string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
}

func texts(items []TranscriptItem) []string {
	var out []string
	for _, it := range items {
		out = append(out, it.Text)
	}
	return out
}

func TestTailSkipsHugeLinesBetweenTurns(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	var b strings.Builder
	var want []string
	for i := 0; i < 6; i++ {
		b.WriteString(blobLine(2 << 20))
		b.WriteString(turnLine("2026-01-01T10:00:00Z", fmt.Sprintf("question %d", i)))
		b.WriteString(replyLine("2026-01-01T10:00:01Z", fmt.Sprintf("answer %d", i), "claude-opus-5-5", 1, 0, 100))
		want = append(want, fmt.Sprintf("question %d", i), fmt.Sprintf("answer %d", i))
	}
	b.WriteString(blobLine(2 << 20))
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	h := claudeHarness{dir: dir}
	got, err := h.Tail(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(texts(got), "|") != strings.Join(want, "|") {
		t.Fatalf("the turns between and after huge lines: %v", texts(got))
	}
}

func TestTailGrowsFromAppendedBytes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	if err := os.WriteFile(path, []byte(turnLine("2026-01-01T10:00:00Z", "one")+blobLine(1000)), 0o600); err != nil {
		t.Fatal(err)
	}
	h := claudeHarness{dir: dir}
	got, _ := h.Tail(path)
	if strings.Join(texts(got), "|") != "one" {
		t.Fatalf("first read: %v", texts(got))
	}
	whole := turnLine("2026-01-01T10:00:02Z", "two")
	appendTo(t, path, whole[:20])
	got, _ = h.Tail(path)
	if strings.Join(texts(got), "|") != "one" {
		t.Fatalf("a line still being written must wait: %v", texts(got))
	}
	appendTo(t, path, whole[20:]+blobLine(5000)+turnLine("2026-01-01T10:00:03Z", "three"))
	got, _ = h.Tail(path)
	if strings.Join(texts(got), "|") != "one|two|three" {
		t.Fatalf("appended: %v", texts(got))
	}
	for i := 0; i < transcriptItems+5; i++ {
		appendTo(t, path, turnLine("2026-01-01T10:00:04Z", fmt.Sprintf("n%d", i)))
	}
	if got, _ = h.Tail(path); len(got) != transcriptItems || got[len(got)-1].Text != fmt.Sprintf("n%d", transcriptItems+4) {
		t.Fatalf("trimmed to the newest %d: %d items, last %q", transcriptItems, len(got), got[len(got)-1].Text)
	}
	if err := os.WriteFile(path, []byte(turnLine("2026-01-01T10:00:00Z", "fresh")), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ = h.Tail(path); strings.Join(texts(got), "|") != "fresh" {
		t.Fatalf("a rewritten file is read again: %v", texts(got))
	}
}

func TestPagesReadBackwardsToTheStart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	var b strings.Builder
	for i := 0; i < 230; i++ {
		if i%25 == 0 {
			b.WriteString(blobLine(600 << 10))
		}
		b.WriteString(turnLine("2026-01-01T10:00:00Z", fmt.Sprintf("m%03d", i)))
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	h := claudeHarness{dir: dir}
	var all []string
	before, pages := int64(0), 0
	for {
		items, earlier, err := h.Page(path, before, 80)
		if err != nil {
			t.Fatal(err)
		}
		all = append(texts(items), all...)
		pages++
		if earlier == 0 {
			break
		}
		before = earlier
	}
	if pages != 3 || len(all) != 230 {
		t.Fatalf("%d pages, %d items", pages, len(all))
	}
	for i, s := range all {
		if s != fmt.Sprintf("m%03d", i) {
			t.Fatalf("item %d is %q: pages must join without gaps or repeats", i, s)
		}
	}
	if _, _, err := (claudeHarness{dir: t.TempDir()}).Page(path, 0, 80); err == nil {
		t.Error("a page of a file outside the directory")
	}
}

func TestClaudeInfo(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	data := turnLine("2026-01-01T10:00:00Z", "hi") +
		replyLine("2026-01-01T10:00:01Z", "ok", "claude-opus-5-5", 2, 4273, 615326) +
		`{"type":"permission-mode","permissionMode":"auto"}` + "\n" +
		`{"parentUuid":"p","isSidechain":false,"type":"assistant","version":"2.1.9","perTurnEffort":"max","message":{"model":"<synthetic>","content":[{"type":"text","text":"x"}],"usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`
	if err := os.WriteFile(path, []byte(data+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	info := claudeHarness{dir: dir}.Info(path, true)
	if info.Model != "Opus 5.5" || info.Effort != "max" || info.Version != "2.1.9" || info.Permission != "auto" || info.ContextTokens != 619601 || info.ContextWindow != 1000000 {
		t.Fatalf("a session past 200k has the bigger window: %+v", info)
	}
	if got := info.Line(); got != "Opus 5.5 · max · 620k / 1M ctx (61%)" {
		t.Errorf("line %q", got)
	}
	info = claudeHarness{dir: dir}.Info(path, true)
	if info.ContextTokens != 619601 {
		t.Error("a repeat read is answered from the cache")
	}
	if (claudeHarness{dir: t.TempDir()}).Info(path, true).Model != "" {
		t.Error("info of a file outside the directory")
	}
}

func TestClassifySubagent(t *testing.T) {
	now := time.Now()
	started := now.Add(-20 * time.Minute)
	last := now.Add(-11 * time.Minute)
	facts := sessionFacts{Started: started, Last: last}
	for _, c := range []struct {
		name    string
		meta    subagentMeta
		mod     time.Time
		notices map[string]notice
		state   string
	}{
		{"writing now", subagentMeta{}, now.Add(-time.Minute), nil, "running"},
		{"silent for ten minutes", subagentMeta{}, now.Add(-11 * time.Minute), nil, "stale"},
		{"told completed", subagentMeta{}, now.Add(-time.Minute), map[string]notice{"x": {"completed", now}}, "done"},
		{"told failed", subagentMeta{}, now.Add(-time.Minute), map[string]notice{"x": {"failed", now}}, "failed"},
		{"told killed", subagentMeta{}, now.Add(-time.Minute), map[string]notice{"x": {"killed", now}}, "failed"},
		{"resumed after its notice", subagentMeta{}, now.Add(-time.Minute), map[string]notice{"x": {"completed", now.Add(-5 * time.Minute)}}, "running"},
		{"finished by its own meta", subagentMeta{Finished: true}, now.Add(-time.Minute), nil, "done"},
	} {
		a := classifySubagent("x", c.meta, facts, c.mod, c.notices, now)
		if a.State != c.state {
			t.Errorf("%s: %s, want %s", c.name, a.State, c.state)
		}
		if c.state == "running" && (a.Elapsed < 19*time.Minute || a.Elapsed > 21*time.Minute) {
			t.Errorf("%s: a running agent's time is since it started: %v", c.name, a.Elapsed)
		}
		if c.state == "done" && a.Elapsed != 9*time.Minute {
			t.Errorf("%s: a finished agent's time is its last entry minus its start: %v", c.name, a.Elapsed)
		}
	}
}

func subagentTree(t *testing.T, claude string, now time.Time) (parent string) {
	parent = filepath.Join(claude, "slug", "sess.jsonl")
	subs := filepath.Join(claude, "slug", "sess", "subagents")
	mk := func(id, meta string, started, mod time.Time) {
		body := fmt.Sprintf(`{"isSidechain":true,"type":"user","timestamp":"%s","message":{"role":"user","content":"the prompt"}}`+"\n", stamp(started)) +
			replyLine(stamp(mod), "work", "claude-sonnet-5-5", 1, 100, 50000)
		writeFiles(t, subs, map[string]string{"agent-" + id + ".jsonl": body, "agent-" + id + ".meta.json": meta})
		if err := os.Chtimes(filepath.Join(subs, "agent-"+id+".jsonl"), mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	mk("run1", `{"agentType":"general-purpose","description":"Fix the server","model":"opus","effort":"high"}`, now.Add(-9*time.Minute), now.Add(-20*time.Second))
	mk("done1", `{"description":"Review it","model":"sonnet"}`, now.Add(-8*time.Minute), now.Add(-3*time.Minute))
	mk("fail1", `{"description":"Broke"}`, now.Add(-8*time.Minute), now.Add(-4*time.Minute))
	mk("stale1", `{"description":"Quiet one"}`, now.Add(-14*time.Minute), now.Add(-12*time.Minute))
	mk("old1", `{"description":"Long gone"}`, now.Add(-90*time.Minute), now.Add(-80*time.Minute))
	parent2 := turnLine(stamp(now.Add(-10*time.Minute)), "go") + replyLine(stamp(now.Add(-time.Minute)), "ok", "claude-opus-5-5", 1, 0, 10) +
		noticeLine(t, stamp(now.Add(-2*time.Minute)), "done1", "completed") + noticeLine(t, stamp(now.Add(-3*time.Minute)), "fail1", "failed")
	writeFiles(t, claude, map[string]string{"slug/sess.jsonl": parent2})
	return parent
}

func TestSubagentsOfASession(t *testing.T) {
	claude := t.TempDir()
	now := time.Now()
	parent := subagentTree(t, claude, now)
	info := claudeHarness{dir: claude}.Info(parent, true)
	var got []string
	for _, a := range info.Subagents {
		got = append(got, a.ID+":"+a.State)
	}
	if strings.Join(got, " ") != "run1:running done1:done fail1:failed stale1:stale" {
		t.Fatalf("%v", got)
	}
	run := info.Subagents[0]
	if run.Description != "Fix the server" || run.Label() != "opus/high" || run.ContextTokens != 50101 || info.Running() != 1 {
		t.Errorf("%+v", run)
	}
	if !strings.HasPrefix(run.StateLabel(), "running 9m") {
		t.Errorf("label %q", run.StateLabel())
	}
	if done := info.Subagents[1]; done.Elapsed != 5*time.Minute || done.StateLabel() != "done in 5m" {
		t.Errorf("a finished agent's time is the time it ran: %+v %q", done, done.StateLabel())
	}
	if n := len(claudeHarness{dir: claude}.Info(parent, false).Subagents); n != 0 {
		t.Errorf("subagents were not asked for: %d", n)
	}
}

func TestSubagentsStayInsideTheClaudeDir(t *testing.T) {
	claude, outside := t.TempDir(), t.TempDir()
	now := time.Now()
	parent := subagentTree(t, claude, now)
	subs := filepath.Join(claude, "slug", "sess", "subagents")

	secret := filepath.Join(outside, "agent-evil.jsonl")
	body := fmt.Sprintf(`{"isSidechain":true,"type":"user","timestamp":"%s","message":{"content":"x"}}`+"\n", stamp(now))
	writeFiles(t, outside, map[string]string{"agent-evil.jsonl": body, "agent-evil.meta.json": `{"description":"Outside"}`})
	if err := os.Symlink(secret, filepath.Join(subs, "agent-evil.jsonl")); err != nil {
		t.Fatal(err)
	}
	for _, a := range (claudeHarness{dir: claude}).Info(parent, true).Subagents {
		if a.ID == "evil" {
			t.Fatal("a symlinked agent file outside the Claude dir was read")
		}
	}

	if err := os.RemoveAll(filepath.Join(claude, "slug", "sess")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, outside, map[string]string{"agent-x.jsonl": body})
	if err := os.Symlink(outside, filepath.Join(claude, "slug", "sess")); err != nil {
		t.Fatal(err)
	}
	if n := len((claudeHarness{dir: claude}).Info(parent, true).Subagents); n != 0 {
		t.Fatalf("a symlinked subagents directory outside the Claude dir was listed: %d", n)
	}
}

func TestTileFragmentCarriesTheSubagentStrip(t *testing.T) {
	claude := t.TempDir()
	now := time.Now()
	parent := subagentTree(t, claude, now)
	ctx := t.Context()
	s, c := newTestServer(t, ServeConfig{ClaudeDir: claude})
	p, _ := s.CreateProject(ctx, "billing", "")
	if err := s.StartSession(ctx, NewSession{ID: "m1", Agent: "claude", Role: "master", ProjectID: p.ID, Transcript: parent}); err != nil {
		t.Fatal(err)
	}
	_, body := c.do("GET", "/s/m1/tail", nil, nil)
	for _, want := range []string{"Fix the server", "opus/high", "running 9m", "1 subagent running", "Opus 5.5", `id="info-m1" hx-swap-oob="innerHTML"`, "done in 5m"} {
		if !strings.Contains(body, want) {
			t.Errorf("the polled fragment lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "Long gone") {
		t.Error("an agent that finished long ago is listed")
	}
	_, page := c.do("GET", "/p/billing", nil, nil)
	if !strings.Contains(page, `id="info-m1"`) || !strings.Contains(page, "Fix the server") || !strings.Contains(page, `href="/s/m1"`) {
		t.Error("the project page renders the same strip, and links the full conversation")
	}
}

func TestFullSessionPagesAndLoadEarlier(t *testing.T) {
	claude := t.TempDir()
	var b strings.Builder
	for i := 0; i < 200; i++ {
		b.WriteString(turnLine("2026-01-01T10:00:00Z", fmt.Sprintf("msg%03d", i)))
	}
	writeFiles(t, claude, map[string]string{"slug/a.jsonl": b.String()})
	ctx := t.Context()
	s, c := newTestServer(t, ServeConfig{ClaudeDir: claude})
	p, _ := s.CreateProject(ctx, "billing", "")
	if err := s.StartSession(ctx, NewSession{ID: "m1", Role: "master", ProjectID: p.ID, Transcript: filepath.Join(claude, "slug", "a.jsonl")}); err != nil {
		t.Fatal(err)
	}
	code, body := c.do("GET", "/s/m1", nil, nil)
	if code != 200 || !strings.Contains(body, "msg199") || strings.Contains(body, "msg100") || !strings.Contains(body, "Load earlier") {
		t.Fatalf("the newest page and a way to the earlier ones: %d", code)
	}
	i := strings.Index(body, "/s/m1?before=")
	if i < 0 {
		t.Fatal("no before link")
	}
	link := body[i : i+strings.Index(body[i:], `"`)]
	_, more := c.do("GET", link, nil, nil)
	if !strings.Contains(more, "msg100") || strings.Contains(more, "<html") || strings.Contains(more, "msg199") {
		t.Fatalf("the earlier page is a fragment of older items: %s", more[:min(len(more), 300)])
	}
	if code, _ := c.do("GET", "/s/nobody", nil, nil); code != 404 {
		t.Errorf("an unknown session: %d", code)
	}
}

const codexFixture = `{"timestamp":"2026-03-20T08:55:27.000Z","type":"session_meta","payload":{"id":"abc","cwd":"/work","cli_version":"0.98.0","base_instructions":{"text":"long"}}}
{"timestamp":"2026-03-20T08:56:20.000Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t1","model_context_window":258400}}
{"timestamp":"2026-03-20T08:56:20.100Z","type":"turn_context","payload":{"model":"gpt-5.3-codex","collaboration_mode":{"mode":"default","settings":{"model":"gpt-5.3-codex","reasoning_effort":"medium"}}}}
{"timestamp":"2026-03-20T08:56:21.000Z","type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"permissions"}]}}
{"timestamp":"2026-03-20T08:56:21.100Z","type":"event_msg","payload":{"type":"user_message","message":"find the invoice code","images":[]}}
{"timestamp":"2026-03-20T08:56:21.200Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"find the invoice code"}]}}
{"timestamp":"2026-03-20T08:56:22.000Z","type":"event_msg","payload":{"type":"token_count","info":null,"rate_limits":{"primary":{"used_percent":7.0}}}}
{"timestamp":"2026-03-20T08:56:23.000Z","type":"response_item","payload":{"type":"reasoning","summary":[],"encrypted_content":"zzz"}}
{"timestamp":"2026-03-20T08:56:24.000Z","type":"event_msg","payload":{"type":"agent_message","message":"Looking for it."}}
{"timestamp":"2026-03-20T08:56:25.000Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"rg -n Invoice .\",\"workdir\":\"/work\"}","call_id":"c1"}}
{"timestamp":"2026-03-20T08:56:26.000Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"Chunk ID: 1e55e0\nWall time: 0.05 seconds\nProcess exited with code 2\nOriginal token count: 9\nOutput:\nrg: bad regex\nmore"}}
{"timestamp":"2026-03-20T08:56:27.000Z","type":"response_item","payload":{"type":"custom_tool_call","status":"completed","call_id":"c2","name":"apply_patch","input":"*** Begin Patch\n*** Update File: a.py\n"}}
{"timestamp":"2026-03-20T08:56:28.000Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"c2","output":"{\"output\":\"Success. Updated a.py\",\"metadata\":{}}"}}
{"timestamp":"2026-03-20T08:56:29.000Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":90000,"total_tokens":99000},"last_token_usage":{"input_tokens":22000,"cached_input_tokens":5000,"output_tokens":480,"total_tokens":22480},"model_context_window":258400},"rate_limits":null}}
`

func TestCodexHarness(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"2026/03/20/rollout-x.jsonl": codexFixture})
	path := filepath.Join(dir, "2026", "03", "20", "rollout-x.jsonl")
	h := codexHarness{dir: dir}
	items, err := h.Tail(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []TranscriptItem{
		{Kind: "user", Text: "find the invoice code"},
		{Kind: "assistant", Text: "Looking for it."},
		{Kind: "tool", Text: "exec_command: rg -n Invoice ."},
		{Kind: "result", Text: "rg: bad regex …", Err: true},
		{Kind: "tool", Text: "apply_patch: *** Begin Patch …"},
		{Kind: "result", Text: "Success. Updated a.py"},
	}
	if len(items) != len(want) {
		t.Fatalf("%d items: %+v", len(items), items)
	}
	for i := range want {
		if items[i].Kind != want[i].Kind || items[i].Text != want[i].Text || items[i].Err != want[i].Err {
			t.Errorf("item %d: %+v, want %+v", i, items[i], want[i])
		}
	}
	info := h.Info(path, true)
	if info.Product != "Codex" || info.Model != "gpt-5.3-codex" || info.Effort != "medium" || info.Version != "0.98.0" || info.ContextTokens != 22480 || info.ContextWindow != 258400 || len(info.Subagents) != 0 {
		t.Fatalf("%+v", info)
	}
	if got := info.Line(); got != "gpt-5.3-codex · medium · 22.5k / 258k ctx (8%)" {
		t.Errorf("line %q", got)
	}
	appendTo(t, path, `{"timestamp":"2026-03-20T09:00:00.000Z","type":"turn_context","payload":{"model":"gpt-5.4","effort":"xhigh"}}`+"\n"+
		`{"timestamp":"2026-03-20T09:00:01.000Z","type":"event_msg","payload":{"type":"agent_message","message":"Done."}}`+"\n")
	if info = h.Info(path, true); info.Model != "gpt-5.4" || info.Effort != "xhigh" || info.ContextTokens != 22480 {
		t.Errorf("a later turn: %+v", info)
	}
	if items, _ = h.Tail(path); items[len(items)-1].Text != "Done." {
		t.Errorf("appended: %+v", items[len(items)-1])
	}
	pageItems, earlier, err := h.Page(path, 0, 3)
	if err != nil || len(pageItems) < 3 || earlier == 0 {
		t.Errorf("page: %d items, earlier %d, %v", len(pageItems), earlier, err)
	}
	if _, err := (codexHarness{dir: t.TempDir()}).Tail(path); err == nil {
		t.Error("a rollout outside the Codex dir was read")
	}
}

func TestHarnessChosenByAgent(t *testing.T) {
	claude, codex := t.TempDir(), t.TempDir()
	writeFiles(t, claude, map[string]string{"slug/a.jsonl": transcriptFixture})
	writeFiles(t, codex, map[string]string{"r.jsonl": codexFixture})
	ctx := t.Context()
	s, c := newTestServer(t, ServeConfig{ClaudeDir: claude, CodexDir: codex})
	p, _ := s.CreateProject(ctx, "billing", "")
	for id, n := range map[string]NewSession{
		"cl": {ID: "cl", Agent: "claude", Role: "master", ProjectID: p.ID, Transcript: filepath.Join(claude, "slug", "a.jsonl")},
		"cx": {ID: "cx", Agent: "codex", Role: "master", ProjectID: p.ID, Transcript: filepath.Join(codex, "r.jsonl")},
		"mx": {ID: "mx", Agent: "codex", Role: "master", ProjectID: p.ID, Transcript: filepath.Join(claude, "slug", "a.jsonl")},
	} {
		if err := s.StartSession(ctx, n); err != nil {
			t.Fatal(id, err)
		}
	}
	if _, body := c.do("GET", "/s/cl/tail", nil, nil); !strings.Contains(body, "fix the flaky test") {
		t.Error("a claude session is read as claude")
	}
	if _, body := c.do("GET", "/s/cx/tail", nil, nil); !strings.Contains(body, "find the invoice code") || !strings.Contains(body, "gpt-5.3-codex") || !strings.Contains(body, "258k") {
		t.Errorf("a codex session is read as codex: %s", body)
	}
	if _, body := c.do("GET", "/s/mx/tail", nil, nil); strings.Contains(body, "flaky") {
		t.Error("a codex session whose file is a Claude one is not read from the Claude dir")
	}
	srv := NewServer(s, ServeConfig{ClaudeDir: claude, CodexDir: codex})
	if _, ok := srv.harness("").(claudeHarness); !ok {
		t.Error("no agent means claude")
	}
	if _, ok := srv.harness("codex").(codexHarness); !ok {
		t.Error("codex")
	}
}

func TestContextWindows(t *testing.T) {
	none := parseContextWindows("")
	for _, c := range []struct {
		model, requested string
		used, want       int
	}{
		{"claude-opus-5-5", "", 100000, 200000},
		{"claude-opus-5-5", "claude-opus-5-5[1m]", 100000, 1000000},
		{"claude-sonnet-4-5[1m]", "", 100000, 1000000},
		{"claude-opus-5-5", "", 250000, 1000000},
		{"claude-opus-5-5", "", 2000000, 1000000},
		{"some-other-model", "", 100, 0},
	} {
		if got := none.Claude(c.model, c.requested, c.used); got != c.want {
			t.Errorf("%+v: %d", c, got)
		}
	}
	w := parseContextWindows("claude-opus-5-5=500000, claude-opus=300k,bad,x=0,claude-haiku=1m")
	for model, want := range map[string]int{
		"claude-opus-5-5":  500000,
		"claude-opus-4-1":  300000,
		"claude-haiku-5-5": 1000000,
		"claude-sonnet-5":  200000,
	} {
		if got := w.Claude(model, "", 1000); got != want {
			t.Errorf("%s: %d, want %d", model, got, want)
		}
	}
	if got := w.Claude("claude-opus-5-5", "", 600000); got != 1000000 {
		t.Errorf("an override that the session outgrew: %d", got)
	}
}

func TestInfoLabels(t *testing.T) {
	for n, want := range map[int]string{0: "0", 999: "999", 1500: "1.5k", 22480: "22.5k", 100000: "100k", 619601: "620k", 258400: "258k", 1000000: "1M", 1500000: "1.5M"} {
		if got := tokenLabel(n); got != want {
			t.Errorf("tokenLabel(%d) = %q, want %q", n, got, want)
		}
	}
	for id, want := range map[string]string{
		"claude-opus-5-5": "Opus 5.5", "claude-sonnet-4-5-20250929": "Sonnet 4.5", "claude-opus-4-20250514": "Opus 4",
		"claude-opus-4-7[1m]": "Opus 4.7", "gpt-5.4": "gpt-5.4", "<synthetic>": "<synthetic>", "": "",
	} {
		if got := modelName(id); got != want {
			t.Errorf("modelName(%q) = %q, want %q", id, got, want)
		}
	}
	i := SessionInfo{Model: "Opus 5.5", Effort: "high", ContextTokens: 610000}
	if i.Line() != "Opus 5.5 · high · 610k ctx" {
		t.Errorf("no percentage while the window is unknown: %q", i.Line())
	}
	i.ContextWindow = 1000000
	if i.Line() != "Opus 5.5 · high · 610k / 1M ctx (61%)" {
		t.Errorf("%q", i.Line())
	}
}
