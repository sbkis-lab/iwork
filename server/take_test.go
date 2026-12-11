package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func reasons(res BulkResult) map[string]string {
	out := map[string]string{}
	for _, f := range res.Failed {
		out[f.Handle] = f.Reason
	}
	return out
}

func notes(res BulkResult) map[string]string {
	out := map[string]string{}
	for _, d := range res.Done {
		out[d.Handle] = d.Note
	}
	return out
}

func TestAgentsTakeAndReleaseTodos(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	p, _ := s.CreateProject(ctx, "billing", "")
	a, _ := s.CreateTask(ctx, NewTask{Name: "feat-a", ProjectID: p.ID, Branch: "feat/a"})
	b, _ := s.CreateTask(ctx, NewTask{Name: "feat-b", ProjectID: p.ID, Branch: "feat/b"})
	for _, x := range []NewSession{{ID: "sess-a", Role: "task", TaskID: a.ID}, {ID: "sess-b", Role: "task", TaskID: b.ID}} {
		if err := s.StartSession(ctx, x); err != nil {
			t.Fatal(err)
		}
	}
	sc := Scope{ProjectID: p.ID, TaskID: a.ID}
	plain, _ := s.AddTodo(ctx, sc, "plain")
	queued, _ := s.AddTodo(ctx, sc, "queued")
	_, _ = s.SetTodoQueued(ctx, queued.ID, true)
	gated, err := s.CreateTodo(ctx, sc, NewTodo{Text: "gated", Kind: "check", After: "the vendor replies"})
	if err != nil {
		t.Fatal(err)
	}
	closed, _ := s.AddTodo(ctx, sc, "closed")
	_, _ = s.SetTodoStatus(ctx, sc, closed.Handle, "done", 0)

	res, err := s.TakeTodos(ctx, a.ID, "sess-a", []string{plain.Handle, queued.Handle, gated.Handle, closed.Handle, "t00000000", plain.Handle}, false)
	if err != nil {
		t.Fatal(err)
	}
	why := reasons(res)
	if res.Applied != 2 || len(res.Done) != 2 || len(res.Failed) != 3 {
		t.Fatalf("each todo is reported once: %+v", res)
	}
	if !strings.Contains(why[gated.Handle], `waiting on "the vendor replies"`) {
		t.Errorf("a todo whose gate is shut: %q", why[gated.Handle])
	}
	if !strings.Contains(why[closed.Handle], "is done") || !strings.Contains(why["t00000000"], "no such todo") {
		t.Errorf("a closed and an unknown todo: %v", why)
	}
	if !strings.Contains(res.Summary, "2 taken; 3 not") {
		t.Errorf("summary: %s", res.Summary)
	}
	for _, id := range []int64{plain.ID, queued.ID} {
		d, _ := s.TodoByID(ctx, id)
		if d.AssignedTaskID != a.ID || d.AssignedSession != "sess-a" || d.AssignedAt == "" || d.QueuedAt != "" {
			t.Fatalf("taken: %+v", d)
		}
	}
	if q, _ := s.Queue(ctx, QueueFilter{ProjectID: p.ID}); len(q) != 0 {
		t.Fatalf("a taken todo leaves the queue: %+v", q)
	}
	if res, _ := s.TakeTodos(ctx, a.ID, "sess-a", []string{plain.Handle}, false); notes(res)[plain.Handle] != "already this task's" {
		t.Fatalf("taking one again: %+v", res)
	}

	res, _ = s.TakeTodos(ctx, b.ID, "sess-b", []string{plain.Handle}, false)
	if res.Applied != 0 || !strings.Contains(reasons(res)[plain.Handle], "in progress in task feat-a") {
		t.Fatalf("another live task's todo is refused: %+v", res)
	}
	if d, _ := s.TodoByID(ctx, plain.ID); d.AssignedTaskID != a.ID {
		t.Fatalf("and stays where it was: %+v", d)
	}
	res, _ = s.TakeTodos(ctx, b.ID, "sess-b", []string{plain.Handle}, true)
	if notes(res)[plain.Handle] != "from task feat-a" {
		t.Fatalf("stealing says from where: %+v", res)
	}
	if d, _ := s.TodoByID(ctx, plain.ID); d.AssignedTaskID != b.ID || d.AssignedSession != "sess-b" {
		t.Fatalf("stolen: %+v", d)
	}

	res, _ = s.ReleaseTodos(ctx, a.ID, []string{plain.Handle, closed.Handle})
	if res.Applied != 0 || !strings.Contains(reasons(res)[plain.Handle], "not this task's") {
		t.Fatalf("a task releases only its own: %+v", res)
	}
	res, _ = s.ReleaseTodos(ctx, b.ID, []string{plain.Handle})
	if res.Applied != 1 || res.Summary != "1 released" {
		t.Fatalf("release: %+v", res)
	}
	d, _ := s.TodoByID(ctx, plain.ID)
	if d.AssignedTaskID != "" || d.AssignedSession != "" || d.QueuedAt == "" || d.ReturnedFromTaskName != "feat-b" {
		t.Fatalf("a released todo is back in the queue, from the task: %+v", d)
	}

	text, _ := s.TaskContext(ctx, a.ID, 0)
	if !strings.Contains(text, "("+queued.Handle+") queued") || !strings.Contains(text, "'iwork todo release <id>'") {
		t.Fatalf("the context lists what the task holds and how to give it back:\n%s", text)
	}
	if err := s.CloseTask(ctx, a.ID, "removed", ""); err != nil {
		t.Fatal(err)
	}
	d, _ = s.TodoByID(ctx, queued.ID)
	if d.AssignedTaskID != "" || d.AssignedSession != "" || d.QueuedAt == "" || d.ReturnedFromTaskName != "feat-a" {
		t.Fatalf("a closed task gives back what it took: %+v", d)
	}
	if _, err := s.TakeTodos(ctx, a.ID, "", []string{queued.Handle}, false); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a closed task takes nothing: %v", err)
	}
	if _, err := s.ReleaseTodos(ctx, b.ID, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("naming no todo: %v", err)
	}
}

func TestTakeAndReleaseOverTheAPI(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	p, _ := s.CreateProject(ctx, "billing", "")
	a, _ := s.CreateTask(ctx, NewTask{Name: "feat-a", ProjectID: p.ID, Branch: "feat/a"})
	if err := s.StartSession(ctx, NewSession{ID: "sess-a", Role: "task", TaskID: a.ID}); err != nil {
		t.Fatal(err)
	}
	one, _ := s.AddTodo(ctx, Scope{ProjectID: p.ID}, "one")
	two, _ := s.AddTodo(ctx, Scope{ProjectID: p.ID}, "two")
	_, _ = s.SetTodoGate(ctx, Scope{ProjectID: p.ID}, two.Handle, "the vendor replies", "", 0)
	agent := c
	agent.session = "sess-a"

	code, out := agent.do("POST", "/api/todos/take", url.Values{"task": {a.ID}, "todo": {one.Handle, two.Handle}}, nil)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != 200 || len(lines) != 2 || lines[0] != "ok\t"+one.Handle+"\t" || !strings.HasPrefix(lines[1], "refused\t"+two.Handle+"\t"+two.Handle+" is waiting on") {
		t.Fatalf("take: %d %q", code, out)
	}
	if d, _ := s.TodoByID(ctx, one.ID); d.AssignedSession != "sess-a" {
		t.Fatalf("the session that took it: %+v", d)
	}
	_, page := c.do("GET", "/t/feat-a", nil, nil)
	progress := strings.Index(page, "<h3>In progress</h3>")
	if progress < 0 || !strings.Contains(page[progress:], "in progress: feat-a · taken just now") || !strings.Contains(page, `title="Taken by session sess-a`) {
		t.Fatalf("the task page lists what it took first, with who took it and when:\n%s", page)
	}
	code, out = c.do("POST", "/api/todos/release?format=json", url.Values{"task": {"feat-a"}, "todo": {one.Handle}}, nil)
	var body struct{ Result BulkResult }
	if err := json.Unmarshal([]byte(out), &body); code != 200 || err != nil || body.Result.Applied != 1 || body.Result.Done[0].Handle != one.Handle {
		t.Fatalf("release as JSON: %d %s", code, out)
	}
	if code, out := c.do("POST", "/api/todos/take", url.Values{"project": {"billing"}, "todo": {one.Handle}}, nil); code != 400 || !strings.Contains(out, "task=") {
		t.Fatalf("a project alone takes nothing: %d %s", code, out)
	}
}

func TestServerAdvertisesTakingTodos(t *testing.T) {
	if !strings.Contains(","+serverFeatures+",", ",todo-take,") {
		t.Fatalf("features: %s", serverFeatures)
	}
}

// 0007 adds the session that took a todo; one assigned before it has none, and
// is still its task's: taking it from another live task needs a steal.
func TestAV6DatabaseKeepsItsAssignedTodos(t *testing.T) {
	body, err := os.ReadFile("testdata/db/v6.db")
	if err != nil {
		t.Skip("no v6 fixture")
	}
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "iwork.db")
	_ = os.WriteFile(path, body, 0o600)
	s, err := OpenStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Register(ctx, filepath.Join(filepath.Dir(path), "state"), ""); err != nil {
		t.Fatal(err)
	}
	two, _ := s.ResolveTask(ctx, "feat-two")
	held, _ := s.Todos(ctx, TodoFilter{AssignedTaskID: two.ID, Status: "open"})
	if len(held) != 1 || held[0].AssignedSession != "" || held[0].AssignedAt == "" {
		t.Fatalf("the todo a v6 database had assigned: %+v", held)
	}
	other, err := s.CreateTask(ctx, NewTask{Name: "feat-other", ProjectID: two.ProjectID, Branch: "feat/other"})
	if err != nil {
		t.Fatal(err)
	}
	if res, _ := s.TakeTodos(ctx, other.ID, "", []string{held[0].Handle}, false); res.Applied != 0 {
		t.Fatalf("taken from a live task without a steal: %+v", res)
	}
	if res, _ := s.TakeTodos(ctx, other.ID, "sess-9", []string{held[0].Handle}, true); notes(res)[held[0].Handle] != "from task feat-two" {
		t.Fatalf("steal: %+v", res)
	}
	if d, _ := s.TodoByID(ctx, held[0].ID); d.AssignedTaskID != other.ID || d.AssignedSession != "sess-9" {
		t.Fatalf("after the steal: %+v", d)
	}
}
