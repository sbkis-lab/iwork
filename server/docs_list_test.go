package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

type docsFixture struct {
	s                 *Store
	billing, other    Project
	task              Task
	agent, op, other2 Scope
}

func newDocsFixture(t *testing.T, s *Store) docsFixture {
	t.Helper()
	ctx := context.Background()
	f := docsFixture{s: s}
	f.billing, _ = s.CreateProject(ctx, "billing", "")
	f.other, _ = s.CreateProject(ctx, "other", "")
	if _, err := s.db.Exec(`UPDATE documents SET deleted_at = updated_at`); err != nil {
		t.Fatal(err)
	}
	f.task, _ = s.CreateTask(ctx, NewTask{Name: "feat-x", ProjectID: f.billing.ID, Branch: "feat/x"})
	for _, n := range []NewSession{{ID: "s1", Role: "task", TaskID: f.task.ID}, {ID: "m2", Role: "master", ProjectID: f.other.ID}} {
		if err := s.StartSession(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	f.agent = Scope{ProjectID: f.billing.ID, SessionID: "s1"}
	f.op = Scope{ProjectID: f.billing.ID}
	f.other2 = Scope{ProjectID: f.other.ID, SessionID: "m2"}
	return f
}

func (f docsFixture) put(t *testing.T, minute int, sc Scope, path, body string) {
	t.Helper()
	clockAt(f.s, time.Date(2026, 12, 2, 10, minute, 0, 0, time.UTC))
	if _, err := f.s.PutDoc(context.Background(), sc, path, "", []byte(body)); err != nil {
		t.Fatal(err)
	}
}

func paths(es []DocEntry) string {
	var out []string
	for _, e := range es {
		out = append(out, e.FullPath())
	}
	return strings.Join(out, " ")
}

func (f docsFixture) fill(t *testing.T) {
	t.Helper()
	f.put(t, 0, f.agent, "gone.md", "x")
	f.put(t, 1, f.agent, "notes/plan.md", "agent plan")
	f.put(t, 2, Scope{ProjectID: f.billing.ID, TaskID: f.task.ID, SessionID: "s1"}, "BRIEF.md", "brief")
	f.put(t, 3, f.other2, "notes/handoff-x.md", "handoff")
	f.put(t, 4, f.op, "notes/img.png", "\x89PNG\r\n\x1a\n\x00")
	f.put(t, 5, f.op, "notes/plan.md", "operator plan")
	if err := f.s.DeleteDoc(context.Background(), f.agent, "gone.md"); err != nil {
		t.Fatal(err)
	}
	f.put(t, 6, f.op, "orig.md", "original")
	if _, err := f.s.db.Exec(`UPDATE documents SET kind = 'archive' WHERE path = 'orig.md'`); err != nil {
		t.Fatal(err)
	}
}

func TestDocListOrderAndFilters(t *testing.T) {
	ctx := context.Background()
	f := newDocsFixture(t, newStore(t))
	f.fill(t)

	es, err := f.s.DocList(ctx, DocListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := paths(es), "notes/plan.md notes/img.png notes/handoff-x.md tasks/feat-x/BRIEF.md"; got != want {
		t.Fatalf("newest first, without deleted documents and archives: %q, want %q", got, want)
	}
	if es[0].ByAgent() || es[1].ByAgent() {
		t.Fatalf("the operator's writes are not an agent's: %+v", es[:2])
	}
	if e := es[2]; e.By != "other" || e.ByRole != "master" || e.ByURL != "/p/"+f.other.ID {
		t.Fatalf("a master's document names its project: %+v", e)
	}
	if e := es[3]; e.By != "feat-x" || e.ByRole != "task" || e.ByURL != "/t/"+f.task.ID {
		t.Fatalf("a task's document names its task: %+v", e)
	}

	cases := []struct {
		name string
		f    DocListFilter
		want string
	}{
		{"kind", DocListFilter{Kind: "handoff"}, "notes/handoff-x.md"},
		{"archive kind asked for", DocListFilter{Kind: "archive"}, "orig.md"},
		{"project holds its tasks", DocListFilter{ProjectID: f.billing.ID}, "notes/plan.md notes/img.png tasks/feat-x/BRIEF.md"},
		{"text in the path, any case", DocListFilter{Text: "IMG"}, "notes/img.png"},
		{"agent wrote last, operator not since", DocListFilter{AgentOnly: true}, "notes/handoff-x.md tasks/feat-x/BRIEF.md"},
		{"filters combine", DocListFilter{AgentOnly: true, ProjectID: f.billing.ID}, "tasks/feat-x/BRIEF.md"},
		{"first page", DocListFilter{Limit: 2}, "notes/plan.md notes/img.png"},
		{"second page", DocListFilter{Limit: 2, Offset: 2}, "notes/handoff-x.md tasks/feat-x/BRIEF.md"},
		{"past the end", DocListFilter{Limit: 2, Offset: 4}, ""},
	}
	for _, tc := range cases {
		got, err := f.s.DocList(ctx, tc.f)
		if err != nil {
			t.Fatal(err)
		}
		if paths(got) != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, paths(got), tc.want)
		}
	}
	if n := f.s.AgentDocCount(ctx); n != 2 {
		t.Fatalf("agent-written count: %d", n)
	}

	f.put(t, 7, f.agent, "notes/plan.md", "the agent again")
	got, _ := f.s.DocList(ctx, DocListFilter{AgentOnly: true, Text: "plan"})
	if paths(got) != "notes/plan.md" || f.s.AgentDocCount(ctx) != 3 {
		t.Fatalf("an agent edit after the operator's puts it back: %q, %d", paths(got), f.s.AgentDocCount(ctx))
	}
	f.put(t, 8, f.op, "notes/plan.md", "reviewed")
	if got, _ = f.s.DocList(ctx, DocListFilter{AgentOnly: true, Text: "plan"}); len(got) != 0 {
		t.Fatalf("the operator's edit clears it: %q", paths(got))
	}
}

func TestDocListAPIAndPage(t *testing.T) {
	s, c := newTestServer(t, ServeConfig{})
	f := newDocsFixture(t, s)
	f.fill(t)

	_, out := c.do("GET", "/api/docs?scope=everything", nil, nil)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 4 || field(lines[0], 4) != "notes/plan.md" || field(lines[0], 5) != "you-or-imported" || field(lines[0], 2) != "billing" {
		t.Fatalf("everything, newest first: %q", out)
	}
	if l := lines[3]; field(l, 3) != "feat-x" || field(l, 5) != "task:feat-x" || field(l, 1) != "brief" {
		t.Fatalf("the task's brief and its author: %q", l)
	}
	_, out = c.do("GET", "/api/docs?scope=everything&agent=1&project=billing&kind=brief&q=brief&limit=5", nil, nil)
	if strings.Count(out, "\n") != 1 || !strings.Contains(out, "BRIEF.md") {
		t.Fatalf("filters: %q", out)
	}
	if _, out = c.do("GET", "/api/docs?scope=everything&limit=1&offset=1", nil, nil); !strings.Contains(out, "img.png") || strings.Count(out, "\n") != 1 {
		t.Fatalf("paging: %q", out)
	}
	if _, out = c.do("GET", "/api/docs?scope=everything&format=json", nil, nil); !strings.Contains(out, `"by_role": "master"`) {
		t.Fatalf("json: %q", out)
	}
	if code, _ := c.do("GET", "/api/docs?scope=everything&kind=bogus", nil, nil); code != 400 {
		t.Fatalf("a bad kind: %d", code)
	}
	if code, _ := c.do("GET", "/api/docs?scope=everything&project=nope", nil, nil); code != 404 {
		t.Fatalf("an unknown project: %d", code)
	}
	if code, out := c.do("GET", "/api/docs", nil, nil); code != 400 || !strings.Contains(out, "name a project") {
		t.Fatalf("without scope=everything it still wants a project: %d %q", code, out)
	}
	if res, err := http.Get(c.base + "/api/health"); err != nil || !strings.Contains(res.Header.Get("X-Iwork-Features"), "doc-list-all") {
		t.Fatalf("features: %v", err)
	}

	_, page := c.do("GET", "/docs", nil, nil)
	if !inOrder(page, "notes/plan.md", "notes/img.png", "notes/handoff-x.md", "BRIEF.md") || !strings.Contains(page, ">binary<") || !strings.Contains(page, `title="2026-12-02T10:05:00Z"`) {
		t.Fatalf("page: %s", page)
	}
	if strings.Contains(page, "orig.md") {
		t.Fatal("archives are not listed unless asked for")
	}
	_, page = c.do("GET", "/docs?agent=1&project="+f.billing.ID, nil, nil)
	if !strings.Contains(page, "BRIEF.md") || strings.Contains(page, "img.png") || strings.Contains(page, "handoff-x.md") {
		t.Fatalf("filtered page: %s", page)
	}
	if !strings.Contains(page, `href="/docs"`) || !strings.Contains(page, `<span class="ct" title="2 last written by an agent">2</span>`) {
		t.Fatalf("sidebar badge: %s", page)
	}

	for i := 0; i < docsPageSize+1; i++ {
		f.put(t, 20, f.op, fmt.Sprintf("bulk/%03d.md", i), "x")
	}
	_, page = c.do("GET", "/docs", nil, nil)
	if !strings.Contains(page, `href="/docs?offset=100"`) || strings.Contains(page, ">newer<") {
		t.Fatalf("first page links only older: %s", page)
	}
	_, page = c.do("GET", "/docs?"+url.Values{"offset": {"100"}, "q": {"bulk"}}.Encode(), nil, nil)
	if !strings.Contains(page, ">newer<") || strings.Contains(page, ">older<") || !strings.Contains(page, "bulk/") {
		t.Fatalf("last page links only newer: %s", page)
	}
}
