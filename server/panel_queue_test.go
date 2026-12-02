package main

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestPanelRevokesAndChangesADecision(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	p, _ := s.CreateProject(ctx, "billing", "")
	e, _ := s.AppendLog(ctx, Scope{ProjectID: p.ID}, "decision", "use cursors")
	id := strconv.FormatInt(e.ID, 10)

	if code, _ := c.do("POST", "/log/"+id+"/revoke", url.Values{"reason": {" "}}, nil); code != 400 {
		t.Fatalf("a revoke without a reason: %d", code)
	}
	if code, out := c.do("POST", "/log/"+id+"/revise", url.Values{"text": {"use keyset pagination"}}, nil); code != 200 {
		t.Fatalf("change: %d %s", code, out)
	}
	old, _ := s.LogEntryByID(ctx, e.ID)
	if old.Status != "superseded" || old.StatusBy != "operator" || old.Replacement != "use keyset pagination" {
		t.Fatalf("the old entry after a change: %+v", old)
	}
	if code, _ := c.do("POST", "/log/"+id+"/revoke", url.Values{"reason": {"no"}}, nil); code != 409 {
		t.Fatalf("revoking a replaced entry: %d", code)
	}
	newID := strconv.FormatInt(old.ReplacedBy, 10)
	if code, _ := c.do("POST", "/log/"+newID+"/revoke", url.Values{"reason": {"went with offsets"}}, nil); code != 200 {
		t.Fatalf("revoke: %d", code)
	}
	if e, _ := s.LogEntryByID(ctx, old.ReplacedBy); e.Status != "revoked" || e.StatusReason != "went with offsets" || e.StatusBy != "operator" {
		t.Fatalf("revoked: %+v", e)
	}

	_, now := c.do("GET", "/", nil, nil)
	decisions := now[strings.Index(now, `id="pane-decisions"`):strings.Index(now, `id="pane-todos"`)]
	if strings.Contains(decisions, "use cursors") || strings.Contains(decisions, "keyset") {
		t.Error("Now lists revised decisions among the latest")
	}
	revised := now[strings.Index(now, `id="pane-revised"`):]
	if !strings.Contains(revised, "revoked: went with offsets") || !strings.Contains(revised, "replaced by") {
		t.Error("Now's Revised tab shows why")
	}
	if _, now := c.do("GET", "/?revised=1", nil, nil); !strings.Contains(now, `id="pane-revised" role="tabpanel" aria-labelledby="tab-revised">`) {
		t.Error("an old link to revised decisions opens the Revised tab")
	}
	if _, page := c.do("GET", "/p/billing", nil, nil); !strings.Contains(page, "use cursors") || !strings.Contains(page, `id="d`+id+`"`) {
		t.Error("the project log keeps every entry")
	}
}

func TestPanelQueuesTodos(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	p, _ := s.CreateProject(ctx, "billing", "")
	d, _ := s.AddTodo(ctx, Scope{ProjectID: p.ID}, "retry webhooks")
	id := strconv.FormatInt(d.ID, 10)

	if code, _ := c.do("POST", "/todos/"+id+"/queue", nil, nil); code != 200 {
		t.Fatalf("queue: %d", code)
	}
	if q, _ := s.Queue(ctx, QueueFilter{}); len(q) != 1 || q[0].ID != d.ID {
		t.Fatalf("queued: %+v", q)
	}
	if _, page := c.do("GET", "/", nil, nil); !strings.Contains(page, `name="todo" value="`+id+`"`) {
		t.Error("Now shows the queue with a box to tick")
	}
	if code, _ := c.do("POST", "/todos/"+id+"/unqueue", nil, nil); code != 200 {
		t.Fatalf("unqueue: %d", code)
	}
	if q, _ := s.Queue(ctx, QueueFilter{}); len(q) != 0 {
		t.Fatalf("still queued: %+v", q)
	}
	if code, _ := c.do("POST", "/queue", url.Values{"project": {p.ID}, "text": {"rotate keys"}}, nil); code != 200 {
		t.Fatalf("add to queue: %d", code)
	}
	if q, _ := s.Queue(ctx, QueueFilter{ProjectID: p.ID}); len(q) != 1 || q[0].Text != "rotate keys" {
		t.Fatalf("added and queued: %+v", q)
	}
	if code, _ := c.do("POST", "/queue", url.Values{"text": {"no project"}}, nil); code != 400 {
		t.Fatalf("add without a project: %d", code)
	}
	if _, page := c.do("GET", "/p/billing?unqueued=1", nil, nil); !strings.Contains(page, "retry webhooks") {
		t.Error("the project's queue with open todos")
	}
}

func TestPanelStartsATaskFromQueuedTodos(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	record := filepath.Join(dir, "args")
	stub := filepath.Join(dir, "iwork")
	// Records its arguments and the brief it was given, and creates nothing.
	script := "#!/bin/sh\n[ \"$1\" = --complete-repos ] && exit 0\nprintf '%s\\n' \"$@\" > " + record + "\n" +
		"while [ $# -gt 0 ]; do [ \"$1\" = --brief ] && cat \"$2\" > " + record + ".brief; shift; done\necho started\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s, c := newTestServer(t, ServeConfig{AllowSpawn: true, IworkBin: stub})
	p, _ := s.CreateProject(ctx, "billing", "")
	from, _ := s.CreateTask(ctx, NewTask{Name: "feat-a", ProjectID: p.ID, Branch: "feat/a"})
	a, _ := s.AddTodo(ctx, Scope{ProjectID: p.ID, TaskID: from.ID}, "retry webhooks")
	b, _ := s.AddTodo(ctx, Scope{ProjectID: p.ID}, "rotate keys")
	for _, d := range []Todo{a, b} {
		_, _ = s.SetTodoQueued(ctx, d.ID, true)
	}
	ida, idb := strconv.FormatInt(a.ID, 10), strconv.FormatInt(b.ID, 10)

	code, form := c.do("GET", "/new?todo="+ida+"&todo="+idb, nil, nil)
	if code != 200 || !strings.Contains(form, "("+a.Handle+") retry webhooks — from feat-a") || !strings.Contains(form, "iwork done") ||
		!strings.Contains(form, `<option selected>billing</option>`) || !strings.Contains(form, `type="hidden" name="todo" value="`+idb+`"`) {
		t.Fatalf("the prefilled form: %d\n%s", code, form)
	}

	// The stub creates nothing, so the task iwork would have made is put in place.
	made, _ := s.CreateTask(ctx, NewTask{Name: "feat-queue", ProjectID: p.ID, Branch: "feat/queue"})
	code, out := c.do("POST", "/new", url.Values{"project": {"billing"}, "branch": {"feat/queue"}, "repos": {"api"},
		"brief": {"# From the queue\r\n- rotate keys\r\n"}, "todo": {ida, idb}}, nil)
	if code != 200 || !strings.Contains(out, "2 todos assigned to") {
		t.Fatalf("start: %d\n%s", code, out)
	}
	args, _ := os.ReadFile(record)
	if got := strings.Fields(string(args)); len(got) < 4 || got[0] != "--detach" || got[1] != "--brief" || got[3] != "feat/queue" {
		t.Fatalf("iwork was run with %q", got)
	} else if _, err := os.Stat(got[2]); !os.IsNotExist(err) {
		t.Error("the brief's temporary file was left behind")
	}
	if brief, _ := os.ReadFile(record + ".brief"); string(brief) != "# From the queue\n- rotate keys\n" {
		t.Errorf("the brief iwork got: %q", brief)
	}
	for _, d := range []Todo{a, b} {
		if d, _ := s.TodoByID(ctx, d.ID); d.AssignedTaskID != made.ID || d.QueuedAt != "" {
			t.Errorf("%s not assigned to the new task: %+v", d.Handle, d)
		}
	}

	off, c2 := newTestServer(t, ServeConfig{})
	op, _ := off.CreateProject(ctx, "billing", "")
	d, _ := off.AddTodo(ctx, Scope{ProjectID: op.ID}, "x")
	if _, page := c2.do("GET", "/new?todo="+strconv.FormatInt(d.ID, 10), nil, nil); !strings.Contains(page, "is off on this server") || !strings.Contains(page, d.Handle) {
		t.Error("with spawning off the form still shows and says why")
	}
}
