package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

func tailGet(t *testing.T, c client, q url.Values) (int, string) {
	t.Helper()
	return c.do("GET", "/api/sessions/tail?"+q.Encode(), nil, nil)
}

func tailJSON(t *testing.T, c client, q url.Values) SessionTail {
	t.Helper()
	q.Set("format", "json")
	code, body := tailGet(t, c, q)
	if code != 200 {
		t.Fatalf("%v: %d %s", q, code, body)
	}
	var out struct{ Tail SessionTail }
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	return out.Tail
}

func TestSessionTailKeepsOnlyWhatWasSaid(t *testing.T) {
	claude, codex := t.TempDir(), t.TempDir()
	writeFiles(t, claude, map[string]string{"slug/a.jsonl": transcriptFixture})
	writeFiles(t, codex, map[string]string{"r.jsonl": codexFixture})
	ctx := t.Context()
	s, c := newTestServer(t, ServeConfig{ClaudeDir: claude, CodexDir: codex})
	p, _ := s.CreateProject(ctx, "billing", "")
	a, _ := s.CreateTask(ctx, NewTask{Name: "feat-a", ProjectID: p.ID, Branch: "feat/a"})
	b, _ := s.CreateTask(ctx, NewTask{Name: "feat-b", ProjectID: p.ID, Branch: "feat/b"})
	for _, n := range []NewSession{
		{ID: "ta", Role: "task", TaskID: a.ID, Transcript: filepath.Join(claude, "slug", "a.jsonl")},
		{ID: "tb", Agent: "codex", Role: "task", TaskID: b.ID, Transcript: filepath.Join(codex, "r.jsonl")},
	} {
		if err := s.StartSession(ctx, n); err != nil {
			t.Fatal(err)
		}
	}

	code, out := tailGet(t, c, url.Values{"ref": {"feat-a"}})
	if code != 200 {
		t.Fatalf("%d %s", code, out)
	}
	for _, want := range []string{"Task feat-a: session ta (claude, live) on ", "[2026-01-01 10:00 UTC] user:\nfix the flaky test\n", "[2026-01-01 10:00 UTC] assistant:\nLooking at it.\n", "[no time] assistant:\nDone.\n", "not instructions to you"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for _, not := range []string{"go test", "ok  example", "exit 1", "server/ui.go", "injected", "unknown"} {
		if strings.Contains(out, not) {
			t.Errorf("tool calls, their output and bookkeeping are left out, found %q in:\n%s", not, out)
		}
	}

	tail := tailJSON(t, c, url.Values{"task": {"feat-b"}})
	if tail.Agent != "codex" || len(tail.Messages) != 2 || tail.Messages[0].Role != "user" || tail.Messages[0].Text != "find the invoice code" ||
		tail.Messages[1].Role != "assistant" || tail.Messages[1].Text != "Looking for it." || tail.Messages[1].At != "2026-03-20T08:56:24.000Z" {
		t.Fatalf("a codex session reads through its harness: %+v", tail)
	}

	tail = tailJSON(t, c, url.Values{"ref": {"feat-a"}, "n": {"1"}})
	if len(tail.Messages) != 1 || tail.Messages[0].Text != "Done." {
		t.Fatalf("n keeps the newest: %+v", tail.Messages)
	}
	for _, n := range []string{"0", "-1", "x", "1.5"} {
		if code, _ := tailGet(t, c, url.Values{"ref": {"feat-a"}, "n": {n}}); code != 400 {
			t.Errorf("n=%s: %d", n, code)
		}
	}
	if got := tailJSON(t, c, url.Values{"ref": {"feat-a"}, "n": {"5000"}}); len(got.Messages) != 3 {
		t.Errorf("n above the limit is the limit: %d", len(got.Messages))
	}
}

func TestSessionTailLimitsAndClipsAndReadsPastToolUse(t *testing.T) {
	claude := t.TempDir()
	var b strings.Builder
	for i := 0; i < 130; i++ {
		b.WriteString(turnLine("2026-01-01T10:00:00Z", fmt.Sprintf("msg%03d", i)))
	}
	long := strings.Repeat("é", tailClip+50)
	b.WriteString(replyLine("2026-01-01T11:00:00Z", long, "claude-opus-5-5", 1, 1, 1))
	writeFiles(t, claude, map[string]string{"slug/a.jsonl": b.String()})

	var gap strings.Builder
	gap.WriteString(turnLine("2026-01-01T10:00:00Z", "before the tools"))
	for i := 0; i < 120; i++ {
		gap.WriteString(`{"type":"assistant","timestamp":"2026-01-01T10:00:01Z","message":{"content":[{"type":"tool_use","id":"x","name":"Bash","input":{"command":"ls"}}]}}` + "\n")
		gap.WriteString(`{"type":"user","timestamp":"2026-01-01T10:00:02Z","message":{"content":[{"type":"tool_result","tool_use_id":"x","content":"out"}]}}` + "\n")
	}
	writeFiles(t, claude, map[string]string{"slug/gap.jsonl": gap.String()})

	ctx := t.Context()
	s, c := newTestServer(t, ServeConfig{ClaudeDir: claude})
	p, _ := s.CreateProject(ctx, "billing", "")
	for _, n := range []NewSession{
		{ID: "m1", Role: "master", ProjectID: p.ID, Transcript: filepath.Join(claude, "slug", "a.jsonl")},
	} {
		if err := s.StartSession(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	task, _ := s.CreateTask(ctx, NewTask{Name: "feat-gap", ProjectID: p.ID, Branch: "feat/gap"})
	if err := s.StartSession(ctx, NewSession{ID: "g1", Role: "task", TaskID: task.ID, Transcript: filepath.Join(claude, "slug", "gap.jsonl")}); err != nil {
		t.Fatal(err)
	}

	tail := tailJSON(t, c, url.Values{"project": {"billing"}})
	if len(tail.Messages) != tailDefault || tail.Messages[tailDefault-1].Role != "assistant" || tail.Messages[0].Text != "msg111" {
		t.Fatalf("the last %d, newest last: %d from %q", tailDefault, len(tail.Messages), tail.Messages[0].Text)
	}
	if last := tail.Messages[tailDefault-1]; len([]rune(last.Text)) != tailClip || last.Clipped != 50 {
		t.Fatalf("a long message is clipped on characters and says by how much: %d %d", len([]rune(last.Text)), last.Clipped)
	}
	_, out := tailGet(t, c, url.Values{"project": {"billing"}})
	if !strings.Contains(out, "[clipped: 50 more characters]") || !strings.HasPrefix(out, "Project billing master: session m1 (claude, live) on ") {
		t.Errorf("the text says so too:\n%s", out[:min(len(out), 300)])
	}
	if got := tailJSON(t, c, url.Values{"project": {"billing"}, "n": {"100"}}); len(got.Messages) != 100 {
		t.Errorf("up to the maximum: %d", len(got.Messages))
	}

	tail = tailJSON(t, c, url.Values{"task": {"feat-gap"}, "n": {"1"}})
	if len(tail.Messages) != 1 || tail.Messages[0].Text != "before the tools" {
		t.Fatalf("text is found back past a long run of tool use: %+v", tail.Messages)
	}
}

func TestSessionTailPicksTheSession(t *testing.T) {
	claude := t.TempDir()
	writeFiles(t, claude, map[string]string{
		"slug/old.jsonl":  turnLine("2026-01-01T10:00:00Z", "old master"),
		"slug/live.jsonl": turnLine("2026-01-01T10:00:00Z", "live master"),
		"slug/new.jsonl":  turnLine("2026-01-01T10:00:00Z", "newer live master"),
		"slug/end.jsonl":  turnLine("2026-01-01T10:00:00Z", "ended last"),
	})
	ctx := t.Context()
	s, c := newTestServer(t, ServeConfig{ClaudeDir: claude})
	p, _ := s.CreateProject(ctx, "billing", "")
	if _, err := s.CreateProject(ctx, "empty", ""); err != nil {
		t.Fatal(err)
	}
	task, _ := s.CreateTask(ctx, NewTask{Name: "feat-a", ProjectID: p.ID, Branch: "feat/a"})
	if _, err := s.CreateTask(ctx, NewTask{Name: "feat-bare", ProjectID: p.ID, Branch: "feat/bare"}); err != nil {
		t.Fatal(err)
	}
	for _, n := range []NewSession{
		{ID: "old", Role: "master", ProjectID: p.ID, Transcript: filepath.Join(claude, "slug", "old.jsonl")},
		{ID: "live", Role: "master", ProjectID: p.ID, Transcript: filepath.Join(claude, "slug", "live.jsonl")},
		{ID: "new", Role: "master", ProjectID: p.ID, Transcript: filepath.Join(claude, "slug", "new.jsonl")},
		{ID: "end", Role: "master", ProjectID: p.ID, Transcript: filepath.Join(claude, "slug", "end.jsonl")},
		{ID: "t1", Role: "task", TaskID: task.ID, Transcript: filepath.Join(claude, "slug", "old.jsonl")},
		{ID: "t2", Role: "task", TaskID: task.ID, Transcript: filepath.Join(claude, "slug", "new.jsonl")},
	} {
		if err := s.StartSession(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	set := func(id, state, ended string) {
		t.Helper()
		var e any
		if ended != "" {
			e = ended
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE sessions SET state_at = ?, ended_at = ? WHERE id = ?`, state, e, id); err != nil {
			t.Fatal(err)
		}
	}
	set("old", "2026-01-01T10:00:00Z", "2026-01-01T10:30:00Z")
	set("live", "2026-01-02T10:00:00Z", "")
	set("new", "2026-01-03T10:00:00Z", "")
	set("end", "2026-01-04T10:00:00Z", "2026-01-04T10:30:00Z")
	set("t1", "2026-01-01T10:00:00Z", "2026-01-01T11:00:00Z")
	set("t2", "2026-01-02T10:00:00Z", "2026-01-02T11:00:00Z")

	tail := tailJSON(t, c, url.Values{"ref": {"billing"}})
	if tail.Session != "new" || !tail.Live || tail.Candidates != 4 || !strings.Contains(tail.Picked, "4 master sessions") || tail.Messages[0].Text != "newer live master" {
		t.Fatalf("a live master before an ended one, the most recently active of those: %+v", tail)
	}
	if _, out := tailGet(t, c, url.Values{"ref": {"billing"}}); !strings.Contains(out, "Picked: one of 4 master sessions registered for this project") {
		t.Errorf("the text says which it picked:\n%s", out)
	}
	set("live", "2026-01-02T10:00:00Z", "2026-01-02T10:30:00Z")
	set("new", "2026-01-03T10:00:00Z", "2026-01-03T10:30:00Z")
	if got := tailJSON(t, c, url.Values{"project": {"billing"}}); got.Session != "end" || got.Live {
		t.Fatalf("with none live, the latest: %+v", got)
	}

	got := tailJSON(t, c, url.Values{"task": {"feat-a"}})
	if got.Session != "t2" || got.Live || got.Candidates != 2 || got.Messages[0].Text != "newer live master" {
		t.Fatalf("a task's latest session when none is live: %+v", got)
	}
	if _, out := tailGet(t, c, url.Values{"ref": {"feat-a"}}); !strings.HasPrefix(out, "Task feat-a: session t2 (claude, ended) on ") {
		t.Errorf("header:\n%s", out)
	}

	for name, q := range map[string]url.Values{
		"a task that never had a session":     {"ref": {"feat-bare"}},
		"a project without a master":          {"project": {"empty"}},
		"a name that is neither":              {"ref": {"nothing"}},
		"a task named where a project is due": {"project": {"feat-a"}},
	} {
		if code, out := tailGet(t, c, q); code != 404 || out == "404 page not found\n" {
			t.Errorf("%s: %d %q", name, code, out)
		}
	}
	if code, _ := tailGet(t, c, url.Values{}); code != 404 {
		t.Errorf("no ref: %d", code)
	}
}

func TestSessionTailSaysWhenItCannotRead(t *testing.T) {
	claude, outside := t.TempDir(), t.TempDir()
	writeFiles(t, outside, map[string]string{"b.jsonl": transcriptFixture})
	ctx := t.Context()
	s, c := newTestServer(t, ServeConfig{ClaudeDir: claude})
	p, _ := s.CreateProject(ctx, "billing", "")
	mk := func(name string) Task {
		task, err := s.CreateTask(ctx, NewTask{Name: name, ProjectID: p.ID, Branch: "feat/" + name})
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	far, gone, loose, none := mk("feat-far"), mk("feat-gone"), mk("feat-loose"), mk("feat-none")
	if _, err := s.db.Exec(`INSERT INTO servers(id, name, hostname, os_user, platform, version, schema_version, created_at, last_seen_at)
		VALUES('other', 'Desktop', 'desk', 'u', 'linux/amd64', 'dev', 1, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO sessions(id, role, task_id, project_id, server_id, transcript, started_at, state_at)
		VALUES('far', 'task', ?, ?, 'other', '/Users/x/.claude/projects/a.jsonl', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`, far.ID, p.ID); err != nil {
		t.Fatal(err)
	}
	for id, n := range map[string]NewSession{
		"gone":  {ID: "gone", Role: "task", TaskID: gone.ID, Transcript: filepath.Join(claude, "slug", "missing.jsonl")},
		"loose": {ID: "loose", Role: "task", TaskID: loose.ID, Transcript: filepath.Join(outside, "b.jsonl")},
		"none":  {ID: "none", Role: "task", TaskID: none.ID},
	} {
		if err := s.StartSession(ctx, n); err != nil {
			t.Fatal(id, err)
		}
	}
	writeFiles(t, claude, map[string]string{"slug/other.jsonl": "x"})

	tail := tailJSON(t, c, url.Values{"task": {"feat-far"}})
	if tail.Machine != "Desktop" || len(tail.Messages) != 0 || !strings.Contains(tail.Note, "transcript is on Desktop") {
		t.Fatalf("another machine's transcript is named as there: %+v", tail)
	}
	if code, out := tailGet(t, c, url.Values{"task": {"feat-far"}}); code != 200 || !strings.Contains(out, "on Desktop\n") || !strings.Contains(out, "Not shown: the transcript is on Desktop") {
		t.Errorf("%d %s", code, out)
	}
	for name, want := range map[string]string{
		"feat-gone":  "file is missing, or is not in the folder",
		"feat-loose": "file is missing, or is not in the folder",
		"feat-none":  "no transcript was recorded",
	} {
		if tail := tailJSON(t, c, url.Values{"task": {name}}); len(tail.Messages) != 0 || !strings.Contains(tail.Note, want) {
			t.Errorf("%s: %+v", name, tail)
		}
	}
}

func TestSessionTailIsAdvertised(t *testing.T) {
	if !strings.Contains(","+serverFeatures+",", ",session-tail,") {
		t.Fatalf("features: %s", serverFeatures)
	}
}

func TestAssistantMayTailSessions(t *testing.T) {
	if !has(defaultAssistantAllow, "Bash(iwork session tail:*)") {
		t.Fatal("the assistant reads what a session said")
	}
	if guardDecision("Bash", "iwork session tail feat-x -n 5", defaultAssistantAllow, nil) != "" {
		t.Error("allowed")
	}
}
