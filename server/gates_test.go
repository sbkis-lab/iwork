package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// openFixture opens a copy of the database schema v was released with,
// upgraded to this binary's.
func openFixture(t *testing.T, v int) *Store {
	t.Helper()
	body, err := os.ReadFile(fmt.Sprintf("testdata/db/v%d.db", v))
	if err != nil {
		t.Skipf("no v%d fixture", v)
	}
	path := filepath.Join(t.TempDir(), "iwork.db")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := OpenStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestParseGate(t *testing.T) {
	for in, want := range map[string]TodoGate{
		"rent-frontend-v2#2389 deploys":       {Kind: "deploy", Repo: "rent-frontend-v2", Number: 2389},
		"acme/api#12 merges":                  {Kind: "merge", Repo: "acme/api", Number: 12},
		"api#12 is merged":                    {Kind: "merge", Repo: "api", Number: 12},
		"after api#12 Is Released.":           {Kind: "deploy", Repo: "api", Number: 12},
		"https://github.com/a/b/pull/3 ships": {Kind: "deploy", Repo: "a/b", Number: 3},
		"api#12 is deployed to production":    {Kind: "deploy", Repo: "api", Number: 12},
		"2026-12-24":                          {Kind: "date", Date: "2026-12-24"},
		"the billing team signs off":          {Kind: "manual"},
		"api#12 is reviewed":                  {Kind: "manual"},
		"api#12":                              {Kind: "manual"},
	} {
		got, err := parseGate(in)
		if err != nil {
			t.Errorf("%q: %v", in, err)
			continue
		}
		want.Text = oneline(in)
		if got != want {
			t.Errorf("%q: %+v, want %+v", in, got, want)
		}
	}
	if _, err := parseGate("2026-02-31"); err == nil {
		t.Error("a date that does not exist is refused")
	}
}

func gateFixture(t *testing.T) (*Store, Scope, Task) {
	t.Helper()
	ctx := context.Background()
	s := newStore(t)
	fixedClock(s)
	p, err := s.CreateProject(ctx, "billing", "")
	if err != nil {
		t.Fatal(err)
	}
	task, err := s.CreateTask(ctx, NewTask{Name: "feat-x", ProjectID: p.ID, Branch: "feat/x", Repos: []TaskRepo{{Repo: "api", Branch: "feat/x"}}})
	if err != nil {
		t.Fatal(err)
	}
	return s, Scope{ProjectID: p.ID, TaskID: task.ID}, task
}

func TestTodoKinds(t *testing.T) {
	ctx := context.Background()
	s, sc, _ := gateFixture(t)
	d, err := s.CreateTodo(ctx, sc, NewTodo{Text: "retries need backoff", Kind: "Fix"})
	if err != nil || d.Kind != "fix" || d.Gate != nil {
		t.Fatalf("a fix: %+v %v", d, err)
	}
	if _, err := s.CreateTodo(ctx, sc, NewTodo{Text: "x", Kind: "chore"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an unknown kind: %v", err)
	}
	old, err := s.AddTodo(ctx, sc, "from an older client")
	if err != nil || old.Kind != "" {
		t.Fatalf("no kind is unsorted, and allowed: %+v %v", old, err)
	}
	if d, err = s.SetTodoKind(ctx, sc, old.Handle, "decide", 0); err != nil || d.Kind != "decide" {
		t.Fatalf("sorted: %+v %v", d, err)
	}
	if d, err = s.SetTodoKind(ctx, sc, old.Handle, "unsorted", 0); err != nil || d.Kind != "" {
		t.Fatalf("and unsorted again: %+v %v", d, err)
	}
}

func TestAMergeGateHoldsATodoBackUntilThePRMerges(t *testing.T) {
	ctx := context.Background()
	s, sc, task := gateFixture(t)
	d, err := s.CreateTodo(ctx, sc, NewTodo{Text: "drop the old endpoint", Kind: "improve", After: "api#5 merges", GateRepo: "acme/api"})
	if err != nil {
		t.Fatal(err)
	}
	if !d.Waiting() || d.Gate.Kind != "merge" || d.Gate.Repo != "acme/api" || d.Gate.Number != 5 || d.Gate.Text != "api#5 merges" {
		t.Fatalf("gated: %+v %+v", d, d.Gate)
	}
	if _, err := s.SetTodoQueued(ctx, d.ID, true); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "acme/api#5 to merge") {
		t.Fatalf("a waiting todo cannot be queued: %v", err)
	}
	if _, err := s.AssignTodos(ctx, task.ID, []int64{d.ID}); !errors.Is(err, ErrConflict) {
		t.Fatalf("nor assigned: %v", err)
	}
	if _, err := s.CreateTodo(ctx, sc, NewTodo{Text: "x", Kind: "fix", After: "nowhere#5 merges"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a repo nobody knows the owner of: %v", err)
	}
	second, err := s.CreateTodo(ctx, sc, NewTodo{Text: "tell support", Kind: "check", After: "api#5 merges"})
	if err != nil || second.Gate.Repo != "acme/api" {
		t.Fatalf("the owner is known now, from the first gate: %+v %v", second, err)
	}

	if _, err := s.UpsertPRs(ctx, []PullRequest{{Repo: "acme/api", Number: 5, State: "open", Checks: "none", Review: "none"}}); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.OpenDueGates(ctx); n != 0 {
		t.Fatalf("an open PR opens nothing: %d", n)
	}
	if _, err := s.UpsertPRs(ctx, []PullRequest{{Repo: "acme/api", Number: 5, State: "merged", Checks: "none", Review: "none", MergeCommit: "c0ffee"}}); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.OpenDueGates(ctx); n != 2 {
		t.Fatalf("its merge opens both: %d", n)
	}
	d, _ = s.TodoByID(ctx, d.ID)
	if !d.Ready() || d.Gate.OpenedBy != "sync" {
		t.Fatalf("ready: %+v", d.Gate)
	}
	if _, err := s.SetTodoQueued(ctx, d.ID, true); err != nil {
		t.Fatalf("and can be queued now: %v", err)
	}
	late, err := s.CreateTodo(ctx, sc, NewTodo{Text: "too late to wait", Kind: "check", After: "acme/api#5 merges"})
	if err != nil || !late.Ready() {
		t.Fatalf("a gate on a PR merged already opens at once: %+v %v", late.Gate, err)
	}
}

func TestADeployGateOpensOnceAReleaseHoldsTheMerge(t *testing.T) {
	ctx := context.Background()
	s, sc, _ := gateFixture(t)
	d, err := s.CreateTodo(ctx, sc, NewTodo{Text: "Look at the staff org page", Kind: "check", After: "acme/web#7 deploys"})
	if err != nil {
		t.Fatal(err)
	}
	merged := ghNode("acme/web", 7, "MERGED", "feat/y", map[string]any{"mergedAt": "2026-12-01T12:00:00Z", "mergeCommit": map[string]any{"oid": "m3rge"}})
	f := &fakeGH{login: "me", search: [][]map[string]any{{}}, byNumber: map[string]map[string]any{"acme/web#7": merged},
		releases: map[string][]map[string]any{"acme/web": {
			{"tagName": "v2-rc", "isDraft": false, "isPrerelease": true, "publishedAt": "2026-12-02T08:00:00Z"},
			{"tagName": "v1.1", "isDraft": false, "isPrerelease": false, "publishedAt": "2026-12-01T13:00:00Z"},
			{"tagName": "v1.0", "isDraft": false, "isPrerelease": false, "publishedAt": "2026-11-20T00:00:00Z"},
		}},
		compare: map[string]string{"acme/web m3rge v1.1": "behind", "acme/web m3rge v2": "ahead"}}
	sy := newSyncer(s, f)
	if err := sy.round(ctx); err != nil {
		t.Fatal(err)
	}
	if d, _ = s.TodoByID(ctx, d.ID); !d.Waiting() {
		t.Fatalf("merged, but in no release yet: %+v", d.Gate)
	}
	compares := func() (n int) {
		for _, c := range f.calls {
			if strings.Contains(c[1], "/compare/") {
				n++
			}
		}
		return n
	}
	if n := compares(); n != 1 {
		t.Fatalf("only v1.1 is asked: a pre-release is not a deploy and v1.0 predates the merge (%d compares)", n)
	}
	if err := sy.round(ctx); err != nil {
		t.Fatal(err)
	}
	if n := compares(); n != 1 {
		t.Fatalf("a commit known to be in no release is not asked again until a new one appears: %d", n)
	}
	f.releases["acme/web"] = append([]map[string]any{{"tagName": "v2", "isDraft": false, "isPrerelease": false, "publishedAt": "2026-12-02T09:00:00Z"}}, f.releases["acme/web"]...)
	if err := sy.round(ctx); err != nil {
		t.Fatal(err)
	}
	if d, _ = s.TodoByID(ctx, d.ID); !d.Ready() || d.Gate.OpenedBy != "sync" {
		t.Fatalf("released in v2: %+v", d.Gate)
	}
}

func TestDateAndManualGates(t *testing.T) {
	ctx := context.Background()
	s, sc, _ := gateFixture(t)
	past, err := s.CreateTodo(ctx, sc, NewTodo{Text: "a", Kind: "check", After: "2026-12-01"})
	if err != nil || !past.Ready() {
		t.Fatalf("a date that has come opens at once: %+v %v", past.Gate, err)
	}
	future, err := s.CreateTodo(ctx, sc, NewTodo{Text: "b", Kind: "check", After: "2026-12-24"})
	if err != nil || !future.Waiting() {
		t.Fatalf("a date to come waits: %+v %v", future.Gate, err)
	}
	s.now = func() time.Time { return time.Date(2026, 12, 24, 12, 0, 0, 0, time.Local) }
	if n, _ := s.OpenDueGates(ctx); n != 1 {
		t.Fatalf("and opens on the day: %d", n)
	}

	manual, err := s.CreateTodo(ctx, sc, NewTodo{Text: "c", Kind: "decide", After: "legal signs off"})
	if err != nil || !manual.Waiting() || manual.Gate.Kind != "manual" {
		t.Fatalf("manual: %+v %v", manual.Gate, err)
	}
	if n, _ := s.OpenDueGates(ctx); n != 0 {
		t.Fatalf("nothing opens a manual gate by itself: %d", n)
	}
	d, err := s.OpenGate(ctx, sc, manual.Handle, 0, "operator")
	if err != nil || !d.Ready() || d.Gate.OpenedBy != "operator" {
		t.Fatalf("opened by hand: %+v %v", d.Gate, err)
	}
	if _, err := s.OpenGate(ctx, sc, manual.Handle, 0, "operator"); !errors.Is(err, ErrConflict) {
		t.Fatalf("twice: %v", err)
	}
	plain, _ := s.CreateTodo(ctx, sc, NewTodo{Text: "d", Kind: "fix"})
	if _, err := s.OpenGate(ctx, sc, plain.Handle, 0, "agent"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a todo without a gate: %v", err)
	}
}

func TestContextShowsKindsGatesAndPRs(t *testing.T) {
	defer inUTC()()
	ctx := context.Background()
	s, sc, task := gateFixture(t)
	if _, err := s.UpsertPRs(ctx, []PullRequest{
		{Repo: "acme/api", Number: 5, Title: "Cursor pagination", State: "open", HeadRef: "feat/x", Checks: "failure", Review: "approved", CreatedAt: "2026-12-01T09:00:00Z"},
		{Repo: "acme/web", Number: 7, Title: "Staff org page", State: "merged", MergedAt: "2026-12-01T12:00:00Z", MergeCommit: "m", Checks: "success", Review: "approved"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LinkPRsByBranch(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LinkPR(ctx, task.ID, PRRef{"acme/web", 7}, "agent"); err != nil {
		t.Fatal(err)
	}
	for _, n := range []NewTodo{
		{Text: "plain fix", Kind: "fix"},
		{Text: "drop the old endpoint", Kind: "improve", After: "acme/api#5 merges"},
		{Text: "tell support", Kind: "check", After: "acme/api#5 is merged"},
		{Text: "Look at the staff org page", Kind: "check", After: "acme/web#7 merges"},
		{Text: "which plan names", Kind: "decide", After: "2026-12-24"},
	} {
		if _, err := s.CreateTodo(ctx, sc, n); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.AddTodo(ctx, sc, "an old one"); err != nil {
		t.Fatal(err)
	}
	out, err := s.TaskContext(ctx, task.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Pull requests:\n",
		"\n  acme/api#5  open, checks failing, approved  Cursor pagination\n",
		"Ready follow-ups (what they waited on has happened):\n  (",
		") [check] Look at the staff org page — acme/web#7 merged; from feat-x\n",
		"Open todos (2; 1 unsorted, which 'iwork todo kind <id> <kind>' sorts):",
		") [fix] plain fix — from feat-x, ",
		"Waiting on (these cannot be queued until then):\n  acme/api#5 to merge  (now open, checks failing, approved)\n    (",
		") [improve] drop the old endpoint — from feat-x",
		") [check] tell support — from feat-x",
		"  2026-12-24\n    (",
		"Pull requests (1 open, 1 merged in the last 7 days):\n",
		"  acme/api#5  open, checks failing, approved  Cursor pagination  (task feat-x)\n",
		") [improve] drop the old endpoint — waiting on acme/api#5 to merge\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the context lacks %q:\n%s", want, out)
		}
	}
	if strings.Index(out, "Ready follow-ups") > strings.Index(out, "Master:") {
		t.Error("ready follow-ups come near the top of the project's part")
	}
	if !strings.Contains(out, "  acme/web#7  merged  Staff org page  (task feat-x)\n") {
		t.Errorf("a PR merged this week is in the project's summary:\n%s", out)
	}
}

func TestTodoKindsGatesAndPRsOverTheAPI(t *testing.T) {
	_, c := newTestServer(t, ServeConfig{})
	_, out := c.do("POST", "/api/projects", url.Values{"name": {"billing"}}, nil)
	pid := field(out, 0)
	if code, out := c.do("POST", "/api/tasks", url.Values{"name": {"feat-x"}, "branch": {"feat/x"}, "project": {pid}, "repo": {"api"}}, nil); code != 201 {
		t.Fatalf("task: %d %s", code, out)
	}
	sc := url.Values{"task": {"feat-x"}}
	with := func(kv ...string) url.Values {
		v := url.Values{"task": {"feat-x"}}
		for i := 0; i+1 < len(kv); i += 2 {
			v.Add(kv[i], kv[i+1])
		}
		return v
	}
	code, h := c.do("POST", "/api/todos", with("text", "check the page", "kind", "check", "after", "web#7 deploys", "gate_repo", "acme/web"), nil)
	h = strings.TrimSpace(h)
	if code != 201 || !handleRe.MatchString(h) {
		t.Fatalf("a gated todo: %d %q", code, h)
	}
	if code, out := c.do("POST", "/api/todos/"+h+"/queue", sc, nil); code != 409 || !strings.Contains(out, "acme/web#7 to be released") {
		t.Fatalf("it cannot be queued: %d %s", code, out)
	}
	if code, out := c.do("POST", "/api/todos/"+h+"/kind", with("kind", "decide"), nil); code != 200 {
		t.Fatalf("kind: %d %s", code, out)
	}
	if code, out := c.do("POST", "/api/todos/"+h+"/kind", with("kind", "nope"), nil); code != 400 {
		t.Fatalf("a bad kind: %d %s", code, out)
	}
	if code, out := c.do("POST", "/api/todos/"+h+"/open-gate", sc, nil); code != 200 {
		t.Fatalf("open the gate: %d %s", code, out)
	}
	if code, out := c.do("POST", "/api/todos/"+h+"/queue", sc, nil); code != 200 {
		t.Fatalf("queued once open: %d %s", code, out)
	}
	if code, out := c.do("POST", "/api/todos", with("text", "no kind, as an older iwork sends it"), nil); code != 201 {
		t.Fatalf("the server never requires a kind: %d %s", code, out)
	}

	if code, out := c.do("POST", "/api/prs/link", with("pr", "https://github.com/acme/api/pull/12"), nil); code != 201 || !strings.Contains(out, "acme/api#12  not synced yet") {
		t.Fatalf("link: %d %s", code, out)
	}
	if code, _ := c.do("POST", "/api/prs/link", with("pr", "acme/api#12"), nil); code != 200 {
		t.Fatalf("linking again changes nothing: %d", code)
	}
	if code, out := c.do("POST", "/api/prs/link", url.Values{"project": {pid}, "pr": {"acme/api#12"}}, nil); code != 400 {
		t.Fatalf("a link needs a task: %d %s", code, out)
	}
	if _, out := c.do("GET", "/api/prs?task=feat-x&only_task=1", nil, nil); !strings.Contains(out, "acme/api#12  not synced yet  (task feat-x, linked by operator)") {
		t.Fatalf("the task's PRs: %q", out)
	}
	if _, out := c.do("GET", "/api/prs?project=billing&format=json", nil, nil); !strings.Contains(out, `"linked_by": "operator"`) || !strings.Contains(out, `"sync"`) {
		t.Fatalf("the project's, as JSON: %s", out)
	}
	if code, out := c.do("POST", "/api/prs/unlink", with("pr", "api#12"), nil); code != 200 || strings.TrimSpace(out) != "acme/api#12" {
		t.Fatalf("unlink by repo#N: %d %s", code, out)
	}
	if code, _ := c.do("POST", "/api/prs/unlink", with("pr", "api#12"), nil); code != 404 {
		t.Fatalf("unlinking twice: %d", code)
	}
	if _, out := c.do("GET", "/api/prs/sync", nil, nil); !strings.HasPrefix(out, "off: ") {
		t.Fatalf("sync status: %q", out)
	}
	code, out = c.do("GET", "/api/health", nil, nil)
	if code != 200 || !strings.Contains(out, `"pr_sync"`) {
		t.Fatalf("health: %d %s", code, out)
	}
}

func TestAV3DatabaseComesUpUnsortedAndUngated(t *testing.T) {
	s := openFixture(t, 3)
	ctx := context.Background()
	p, err := s.ResolveProject(ctx, "billing")
	if err != nil {
		t.Fatal(err)
	}
	ts, err := s.Todos(ctx, TodoFilter{ProjectID: p.ID, Status: "open"})
	if err != nil || len(ts) == 0 {
		t.Fatalf("todos: %d %v", len(ts), err)
	}
	for _, d := range ts {
		if d.Kind != "" || d.Gate != nil {
			t.Fatalf("an old todo is unsorted and ungated: %+v", d)
		}
	}
	if _, err := s.SetTodoQueued(ctx, ts[0].ID, true); err != nil {
		t.Fatalf("and queues as before: %v", err)
	}
	if prs, err := s.PRs(ctx, PRFilter{}); err != nil || len(prs) != 0 {
		t.Fatalf("no PRs yet: %v %v", prs, err)
	}
}

func TestSetTodoGateGivesReplacesAndClears(t *testing.T) {
	ctx := context.Background()
	s, sc, task := gateFixture(t)
	changes := func() (n int) {
		s.db.QueryRow(`SELECT count(*) FROM changes`).Scan(&n)
		return
	}
	d, _ := s.AddTodo(ctx, sc, "drop the old endpoint")
	if _, err := s.SetTodoQueued(ctx, d.ID, true); err != nil {
		t.Fatal(err)
	}

	before := changes()
	d, err := s.SetTodoGate(ctx, sc, d.Handle, "api#5 merges", "acme/api", 0)
	if err != nil || !d.Waiting() || d.Gate.Kind != "merge" || d.Gate.Repo != "acme/api" || d.Gate.Number != 5 {
		t.Fatalf("given a gate: %+v %v", d.Gate, err)
	}
	if d.QueuedAt != "" || changes() != before+1 {
		t.Fatalf("a gated todo leaves the queue, and the change is recorded: %q %d", d.QueuedAt, changes()-before)
	}

	if d, err = s.SetTodoGate(ctx, sc, d.Handle, "2999-01-01", "", 0); err != nil || d.Gate.Kind != "date" || d.Gate.Repo != "" || d.Gate.Number != 0 || !d.Waiting() {
		t.Fatalf("replaced by a date: %+v %v", d.Gate, err)
	}
	if d, err = s.OpenGate(ctx, sc, d.Handle, 0, "operator"); err != nil || !d.Ready() {
		t.Fatalf("opened by hand: %+v %v", d.Gate, err)
	}
	if d, err = s.SetTodoGate(ctx, sc, d.Handle, "legal signs off", "", 0); err != nil || !d.Waiting() || d.Gate.Kind != "manual" || d.Gate.OpenedBy != "" {
		t.Fatalf("a new gate starts shut: %+v %v", d.Gate, err)
	}
	if _, err = s.SetTodoGate(ctx, sc, d.Handle, "nowhere#5 merges", "", 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an owner nobody knows: %v", err)
	}
	if _, err = s.SetTodoGate(ctx, sc, d.Handle, "2026-13-45", "", 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("not a date: %v", err)
	}
	if d, _ = s.TodoByID(ctx, d.ID); d.Gate == nil || d.Gate.Kind != "manual" {
		t.Fatalf("a refused gate leaves the old one: %+v", d.Gate)
	}

	if d, err = s.SetTodoGate(ctx, sc, d.Handle, "", "", 0); err != nil || d.Gate != nil || d.Waiting() {
		t.Fatalf("cleared: %+v %v", d.Gate, err)
	}
	if d, err = s.SetTodoGate(ctx, sc, d.Handle, "  ", "", 0); err != nil || d.Gate != nil {
		t.Fatalf("clearing what is not there: %+v %v", d.Gate, err)
	}

	if _, err := s.UpsertPRs(ctx, []PullRequest{{Repo: "acme/api", Number: 9, State: "merged", Checks: "none", Review: "none", MergeCommit: "c0ffee"}}); err != nil {
		t.Fatal(err)
	}
	if d, err = s.SetTodoGate(ctx, sc, d.Handle, "acme/api#9 merges", "", 0); err != nil || !d.Ready() || d.Gate.OpenedBy != "sync" {
		t.Fatalf("a PR merged already opens it at once: %+v %v", d.Gate, err)
	}
	if d, err = s.SetTodoGate(ctx, sc, d.Handle, "2020-01-01", "", 0); err != nil || !d.Ready() {
		t.Fatalf("so does a date gone by: %+v %v", d.Gate, err)
	}

	if _, err := s.AssignTodos(ctx, task.ID, []int64{d.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetTodoGate(ctx, sc, d.Handle, "api#5 merges", "", 0); !errors.Is(err, ErrConflict) {
		t.Fatalf("a todo a task is working on: %v", err)
	}
	if d, err = s.SetTodoGate(ctx, sc, d.Handle, "", "", 0); err != nil || d.Gate != nil {
		t.Fatalf("though its gate can go: %+v %v", d.Gate, err)
	}

	done, _ := s.AddTodo(ctx, sc, "already done")
	if _, err := s.SetTodoStatus(ctx, sc, done.Handle, "done", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetTodoGate(ctx, sc, done.Handle, "2999-01-01", "", 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a closed todo: %v", err)
	}

	other, _ := s.CreateProject(ctx, "other", "")
	if _, err := s.SetTodoGate(ctx, Scope{ProjectID: other.ID}, d.Handle, "2999-01-01", "", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another project's todo: %v", err)
	}
}

func TestSetTodoGateOverTheAPI(t *testing.T) {
	_, c := newTestServer(t, ServeConfig{})
	_, out := c.do("POST", "/api/projects", url.Values{"name": {"billing"}}, nil)
	pid := field(out, 0)
	c.do("POST", "/api/projects", url.Values{"name": {"other"}}, nil)
	_, h := c.do("POST", "/api/todos", url.Values{"project": {pid}, "text": {"retry webhooks"}, "kind": {"fix"}}, nil)
	h = strings.TrimSpace(h)
	form := func(kv ...string) url.Values {
		v := url.Values{"project": {pid}}
		for i := 0; i+1 < len(kv); i += 2 {
			v.Add(kv[i], kv[i+1])
		}
		return v
	}
	if code, out := c.do("POST", "/api/todos/"+h+"/gate", form("after", "web#7 deploys", "gate_repo", "acme/web"), nil); code != 200 || strings.TrimSpace(out) != h {
		t.Fatalf("set: %d %s", code, out)
	}
	if code, out := c.do("POST", "/api/todos/"+h+"/queue", form(), nil); code != 409 || !strings.Contains(out, "acme/web#7 to be released") {
		t.Fatalf("it waits now: %d %s", code, out)
	}
	if code, out := c.do("POST", "/api/todos/"+h+"/gate", form("after", "2999-01-01", "format", "json"), map[string]string{"Accept": "application/json"}); code != 200 || !strings.Contains(out, `"kind": "date"`) {
		t.Fatalf("replaced, as JSON: %d %s", code, out)
	}
	if code, out := c.do("POST", "/api/todos/"+h+"/gate", form("after", "nowhere#5 merges"), nil); code != 400 {
		t.Fatalf("an owner nobody knows: %d %s", code, out)
	}
	if code, out := c.do("POST", "/api/todos/t00000000/gate", form("after", "2999-01-01"), nil); code != 404 {
		t.Fatalf("no such todo: %d %s", code, out)
	}
	if code, out := c.do("POST", "/api/todos/"+h+"/gate", url.Values{"project": {"other"}, "after": {"2999-01-01"}}, nil); code != 404 {
		t.Fatalf("another project's scope: %d %s", code, out)
	}
	if code, out := c.do("POST", "/api/todos/"+h+"/gate", form("after", ""), nil); code != 200 {
		t.Fatalf("cleared: %d %s", code, out)
	}
	if code, out := c.do("POST", "/api/todos/"+h+"/queue", form(), nil); code != 200 {
		t.Fatalf("and it can be queued: %d %s", code, out)
	}
	if code, out := c.do("POST", "/api/todos/"+h+"/gate", form("after", "x", "nth", "0"), nil); code != 400 {
		t.Fatalf("a bad nth: %d %s", code, out)
	}
}
