package main

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
)

func TestTodoListGroupsByStateAndNarrows(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	p, _ := s.CreateProject(ctx, "billing", "")
	other, _ := s.CreateProject(ctx, "other", "")
	a, _ := s.CreateTask(ctx, NewTask{Name: "feat-a", ProjectID: p.ID, Branch: "feat/a"})
	b, _ := s.CreateTask(ctx, NewTask{Name: "feat-b", ProjectID: p.ID, Branch: "feat/b"})
	if err := s.StartSession(ctx, NewSession{ID: "sess-a", Role: "task", TaskID: a.ID}); err != nil {
		t.Fatal(err)
	}
	inA, inB, inP := Scope{ProjectID: p.ID, TaskID: a.ID}, Scope{ProjectID: p.ID, TaskID: b.ID}, Scope{ProjectID: p.ID}
	plain, _ := s.AddTodo(ctx, inA, "plain")
	queued, _ := s.CreateTodo(ctx, inA, NewTodo{Text: "queued", Kind: "fix"})
	_, _ = s.SetTodoQueued(ctx, queued.ID, true)
	waiting, _ := s.CreateTodo(ctx, inA, NewTodo{Text: "waiting", Kind: "check", After: "the vendor replies"})
	ready, _ := s.CreateTodo(ctx, inB, NewTodo{Text: "ready", Kind: "decide", After: "the vendor replies"})
	if _, err := s.OpenGate(ctx, inB, ready.Handle, 0, "operator"); err != nil {
		t.Fatal(err)
	}
	taken, _ := s.CreateTodo(ctx, inP, NewTodo{Text: "taken", Kind: "improve"})
	if res, err := s.TakeTodos(ctx, a.ID, "sess-a", []string{taken.Handle}, false); err != nil || res.Applied != 1 {
		t.Fatalf("take: %+v %v", res, err)
	}
	done, _ := s.AddTodo(ctx, inA, "done lately")
	_, _ = s.SetTodoStatus(ctx, inA, done.Handle, "done", 0)
	stale, _ := s.AddTodo(ctx, inA, "done long ago")
	_, _ = s.SetTodoStatus(ctx, inA, stale.Handle, "done", 0)
	if _, err := s.db.ExecContext(ctx, `UPDATE todos SET closed_at = '2020-01-01T00:00:00Z' WHERE id = ?`, stale.ID); err != nil {
		t.Fatal(err)
	}
	_, _ = s.AddTodo(ctx, Scope{ProjectID: other.ID}, "elsewhere")

	list := func(q url.Values) string {
		t.Helper()
		q.Set("format", "text")
		code, out := c.do("GET", "/api/todos?"+q.Encode(), nil, nil)
		if code != 200 {
			t.Fatalf("%v: %d %s", q, code, out)
		}
		return out
	}
	handles := func(out string) []string {
		var hs []string
		for _, l := range strings.Split(out, "\n") {
			if f := strings.Fields(l); len(f) > 0 && strings.HasPrefix(f[0], "t") && len(f[0]) == 9 {
				hs = append(hs, f[0])
			}
		}
		return hs
	}

	out := list(url.Values{"task": {a.ID}, "only_task": {"1"}})
	want := "In progress (1)\n  " + taken.Handle + "  improve   in progress (feat-a, taken <1m ago) [project]\ttaken\n\n" +
		"Queued (1)\n  " + queued.Handle + "  fix       queued\tqueued\n\n" +
		"Waiting (1)\n  " + waiting.Handle + "  check     waiting on \"the vendor replies\"\twaiting\n\n" +
		"Open (1)\n  " + plain.Handle + "  unsorted  open\tplain\n"
	if out != want {
		t.Fatalf("a task lists its own and what it took, by state:\n%s", out)
	}
	if strings.Contains(out, "ready") || strings.Contains(out, "elsewhere") || strings.Contains(out, "done") {
		t.Fatalf("another task's todo, another project's and closed ones are left out:\n%s", out)
	}

	out = list(url.Values{"project": {p.ID}})
	if hs := handles(out); len(hs) != 5 || strings.Index(out, "In progress") > strings.Index(out, "Queued") || strings.Index(out, "Waiting") > strings.Index(out, "Ready") ||
		strings.Index(out, "Ready") > strings.Index(out, "Open (1)") || !strings.Contains(out, "ready (\"the vendor replies\", opened by the operator) [feat-b]\tready") {
		t.Fatalf("a project lists its tasks' todos, grouped in order, each with its task:\n%s", out)
	}

	if hs := handles(list(url.Values{"all": {"1"}})); len(hs) != 6 {
		t.Fatalf("all lists every project's: %v", hs)
	}
	if out = list(url.Values{"all": {"1"}}); !strings.Contains(out, "[other, project]\telsewhere") {
		t.Fatalf("across projects each says whose it is:\n%s", out)
	}

	if hs := handles(list(url.Values{"project": {p.ID}, "kind": {"unsorted"}})); len(hs) != 1 || hs[0] != plain.Handle {
		t.Fatalf("unsorted: %v", hs)
	}
	if hs := handles(list(url.Values{"project": {p.ID}, "kind": {"decide"}})); len(hs) != 1 || hs[0] != ready.Handle {
		t.Fatalf("a kind: %v", hs)
	}
	for state, h := range map[string]string{"in-progress": taken.Handle, "queued": queued.Handle, "waiting": waiting.Handle, "ready": ready.Handle, "open": plain.Handle} {
		if hs := handles(list(url.Values{"project": {p.ID}, "state": {state}})); len(hs) != 1 || hs[0] != h {
			t.Fatalf("state %s: %v", state, hs)
		}
	}

	out = list(url.Values{"project": {p.ID}, "state": {"all"}})
	if hs := handles(out); len(hs) != 6 || !strings.Contains(out, "Done (1)") || strings.Contains(out, stale.Handle) || !strings.Contains(out, "done <1m ago") {
		t.Fatalf("all adds what closed in the last week:\n%s", out)
	}

	code, body := c.do("GET", "/api/todos?task="+a.ID+"&only_task=1&format=json&state=queued", nil, nil)
	var res struct{ Todos []todoView }
	if err := json.Unmarshal([]byte(body), &res); code != 200 || err != nil || len(res.Todos) != 1 || res.Todos[0].State != "queued" || res.Todos[0].Handle != queued.Handle {
		t.Fatalf("JSON carries the state: %d %s", code, body)
	}
	for _, q := range []string{"", "project=" + p.ID + "&state=nope", "project=" + p.ID + "&kind=nope"} {
		if code, out := c.do("GET", "/api/todos?"+q, nil, nil); code != 400 {
			t.Fatalf("%q: %d %s", q, code, out)
		}
	}
}
