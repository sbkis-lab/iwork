package main

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestPanelSortsTodosAndShowsTheirGates(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	b := newPanelBrowser(t, c)
	p, _ := s.CreateProject(ctx, "billing", "")
	sc := Scope{ProjectID: p.ID}
	plain, _ := s.AddTodo(ctx, sc, "retry webhooks")
	id := strconv.FormatInt(plain.ID, 10)

	if code, _ := b.post("/todos/"+id+"/kind", "/p/billing", url.Values{"kind": {"fix"}}); code != 200 {
		t.Fatalf("sorting: %d", code)
	}
	if d, _ := s.TodoByID(ctx, plain.ID); d.Kind != "fix" {
		t.Fatalf("kind: %q", d.Kind)
	}
	if code, page := b.post("/todos/"+id+"/kind", "/p/billing", url.Values{"kind": {"nope"}}); code != 200 || !strings.Contains(page, "not &#39;nope&#39;") {
		t.Fatalf("a kind that does not exist: %d", code)
	}

	waiting, _ := s.CreateTodo(ctx, sc, NewTodo{Text: "drop the fallback", Kind: "improve", After: "legal signs off"})
	wid := strconv.FormatInt(waiting.ID, 10)
	code, page := b.post("/todos/"+wid+"/queue", "/p/billing", nil)
	if code != 200 || !strings.Contains(page, "Not queued: "+waiting.Handle+" waits after legal signs off") || !strings.Contains(page, `class="flash"`) {
		t.Fatalf("queuing a waiting todo shows why instead of an error page: %d", code)
	}
	if d, _ := s.TodoByID(ctx, waiting.ID); d.QueuedAt != "" {
		t.Fatal("a waiting todo was queued")
	}
	if strings.Count(page, "Not queued") != 1 {
		t.Fatal("the message shows more than once")
	}
	if _, again := c.do("GET", "/p/billing", nil, nil); strings.Contains(again, "Not queued") {
		t.Fatal("the message outlives the page it was for")
	}
	if !strings.Contains(page, "after legal signs off") || !strings.Contains(page, "it happened") || !strings.Contains(page, `id="waiting-on"`) {
		t.Fatal("the project page does not show what the todo waits for")
	}

	if code, page := b.post("/todos/"+wid+"/open-gate", "/p/billing", nil); code != 200 || !strings.Contains(page, "Ready follow-ups") || !strings.Contains(page, "legal signs off: done") {
		t.Fatalf("opening the gate: %d", code)
	}
	if code, _ := b.post("/todos/"+wid+"/queue", "/p/billing", nil); code != 200 {
		t.Fatalf("queuing once it is ready: %d", code)
	}
	if d, _ := s.TodoByID(ctx, waiting.ID); d.QueuedAt == "" || d.Gate.OpenedBy != "operator" {
		t.Fatalf("after the gate opened: %+v", d)
	}

	if code, page := b.post("/queue", "/p/billing", url.Values{"project": {p.ID}, "text": {"check staging"}, "kind": {"check"}, "after": {"2999-01-01"}}); code != 200 || !strings.Contains(page, "not queued: it waits after 2999-01-01") {
		t.Fatalf("queue add with a gate: %d", code)
	}
	if code, _ := b.post("/p/"+p.ID+"/capture", "/p/billing", url.Values{"kind": {"todo"}, "todo_kind": {"decide"}, "text": {"which plan names"}}); code != 200 {
		t.Fatalf("capture: %d", code)
	}
	decide, _ := s.Todos(ctx, TodoFilter{ProjectID: p.ID, Kind: "decide"})
	if len(decide) != 1 || decide[0].Text != "which plan names" {
		t.Fatalf("decide todos: %+v", decide)
	}
	_, now := c.do("GET", "/", nil, nil)
	inbox := now[strings.Index(now, `id="inbox"`):strings.Index(now, `id="active"`)]
	if !strings.Contains(inbox, "which plan names") || !strings.Contains(inbox, "1 decision waiting for you") {
		t.Fatal("a decide todo is not in the inbox")
	}
	if _, proj := c.do("GET", "/p/billing", nil, nil); !strings.Contains(proj[strings.Index(proj, `id="main"`):strings.Index(proj, `id="queue"`)], "which plan names") {
		t.Fatal("a decide todo is not in the project's Needs you")
	}

	if _, list := c.do("GET", "/todos?kind=fix", nil, nil); !strings.Contains(list, "retry webhooks") || strings.Contains(list, "which plan names") {
		t.Fatal("the Todos page does not filter by kind")
	}
	if _, list := c.do("GET", "/todos?kind=unsorted", nil, nil); strings.Contains(list, "retry webhooks") {
		t.Fatal("unsorted lists a sorted todo")
	}
	if _, proj := c.do("GET", "/p/billing?tkind=decide", nil, nil); strings.Contains(proj[strings.Index(proj, "Open todos"):], "retry webhooks") {
		t.Fatal("the project's todo list does not filter by kind")
	}
}

func TestPanelShowsPRs(t *testing.T) {
	// Inside the PR window, whenever the test runs.
	recent := time.Now().UTC().Add(-24 * time.Hour).Format(time.RFC3339)
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	p, _ := s.CreateProject(ctx, "billing", "")
	task, _ := s.CreateTask(ctx, NewTask{Name: "feat-x", ProjectID: p.ID, Branch: "feat-x", Repos: []TaskRepo{{Repo: "api", Branch: "feat-x"}}})
	if _, err := s.UpsertPRs(ctx, []PullRequest{
		{Repo: "acme/api", Number: 12, Title: "Cursor pagination", State: "open", HeadRef: "feat-x", Checks: "failure", Review: "review_required",
			CreatedAt: recent},
		{Repo: "acme/web", Number: 7, Title: "Staff page", State: "open", HeadRef: "other", Checks: "success", Review: "approved",
			CreatedAt: recent},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LinkPRsByBranch(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTodo(ctx, Scope{ProjectID: p.ID}, NewTodo{Text: "drop offsets", Kind: "improve", After: "acme/api#12 merges"}); err != nil {
		t.Fatal(err)
	}

	_, page := c.do("GET", "/t/"+task.ID, nil, nil)
	if !strings.Contains(page, ">api#12</a>") || !strings.Contains(page, "checks fail") || !strings.Contains(page, "https://github.com/acme/api/pull/12") {
		t.Fatal("the task page does not show its PR")
	}
	_, proj := c.do("GET", "/p/billing", nil, nil)
	if !strings.Contains(proj, `id="prs"`) || !strings.Contains(proj, "Cursor pagination") || !strings.Contains(proj, "after api#12 merges") {
		t.Fatal("the project page does not show its PRs and what waits on them")
	}
	_, now := c.do("GET", "/", nil, nil)
	band := now[strings.Index(now, `id="inbox"`):strings.Index(now, `id="active"`)]
	if !strings.Contains(band, ">checks failing<") || !strings.Contains(band, ">approved<") || !strings.Contains(band, ">feat-x</a>") {
		t.Fatal("the inbox misses a PR")
	}
	if strings.Index(band, ">checks failing<") > strings.Index(band, ">approved<") {
		t.Fatal("failing checks come first")
	}
	if _, prs := c.do("GET", "/prs", nil, nil); !strings.Contains(prs, "approved, not merged") || !strings.Contains(prs, "Staff page") || !strings.Contains(prs, "billing › feat-x") {
		t.Fatal("the PRs page misses a PR")
	}
}

func TestPanelSetsChangesAndClearsAGate(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	b := newPanelBrowser(t, c)
	p, _ := s.CreateProject(ctx, "billing", "")
	d, _ := s.AddTodo(ctx, Scope{ProjectID: p.ID}, "retry webhooks")
	id := strconv.FormatInt(d.ID, 10)

	_, page := c.do("GET", "/p/billing", nil, nil)
	if !strings.Contains(page, "/todos/"+id+"/gate") || strings.Contains(page, ">clear</button>") {
		t.Fatal("an open todo offers to set a gate, and to clear one only once it has one")
	}
	if code, page := b.post("/todos/"+id+"/gate", "/p/billing", url.Values{"after": {"legal signs off"}}); code != 200 || !strings.Contains(page, "after legal signs off") || !strings.Contains(page, ">clear</button>") {
		t.Fatalf("set: %d", code)
	}
	if d, _ = s.TodoByID(ctx, d.ID); !d.Waiting() || d.Gate.Kind != "manual" {
		t.Fatalf("stored: %+v", d.Gate)
	}
	if code, _ := b.post("/todos/"+id+"/gate", "/p/billing", url.Values{"after": {"2999-01-01"}}); code != 200 {
		t.Fatalf("change: %d", code)
	}
	if d, _ = s.TodoByID(ctx, d.ID); d.Gate.Kind != "date" {
		t.Fatalf("changed: %+v", d.Gate)
	}
	if code, page := b.post("/todos/"+id+"/gate", "/p/billing", url.Values{"after": {"nowhere#5 merges"}}); code != 200 || !strings.Contains(page, "cannot tell whose repo") || !strings.Contains(page, `class="flash"`) {
		t.Fatalf("a refused gate says why: %d", code)
	}
	if code, _ := b.post("/todos/"+id+"/gate", "/p/billing", url.Values{"after": {""}}); code != 200 {
		t.Fatalf("clear: %d", code)
	}
	if d, _ = s.TodoByID(ctx, d.ID); d.Gate != nil {
		t.Fatalf("cleared: %+v", d.Gate)
	}
}
