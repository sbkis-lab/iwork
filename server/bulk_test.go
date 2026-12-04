package main

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

func TestBulkTodosAppliesWhatItCanInOneTransaction(t *testing.T) {
	ctx := context.Background()
	s, sc, _ := gateFixture(t)
	a, _ := s.CreateTodo(ctx, sc, NewTodo{Text: "a", Kind: "fix"})
	b, _ := s.CreateTodo(ctx, sc, NewTodo{Text: "b", Kind: "fix"})
	waiting, _ := s.CreateTodo(ctx, sc, NewTodo{Text: "c", Kind: "check", After: "2999-01-01"})
	closed, _ := s.AddTodo(ctx, sc, "d")
	if _, err := s.SetTodoStatus(ctx, sc, closed.Handle, "done", 0); err != nil {
		t.Fatal(err)
	}
	changes := func() (n int) {
		s.db.QueryRow(`SELECT count(*) FROM changes`).Scan(&n)
		return
	}

	before := changes()
	res, err := s.BulkTodos(ctx, []int64{a.ID, b.ID, waiting.ID, closed.ID, 999999, a.ID}, "queue", "")
	if err != nil || res.Applied != 2 || len(res.Failed) != 3 {
		t.Fatalf("queue: %+v %v", res, err)
	}
	reasons := map[int64]string{}
	for _, f := range res.Failed {
		reasons[f.ID] = f.Reason
	}
	if !strings.Contains(reasons[waiting.ID], "waiting on 2999-01-01") || !strings.Contains(reasons[closed.ID], "only an open todo") || reasons[999999] != "it no longer exists" {
		t.Fatalf("what was refused, and why: %+v", res.Failed)
	}
	if changes() != before+2 || !strings.HasPrefix(res.Summary, "2 queued; 3 not: ") {
		t.Fatalf("a change per todo done, none for the others: %d %q", changes()-before, res.Summary)
	}
	if d, _ := s.TodoByID(ctx, a.ID); d.QueuedAt == "" {
		t.Fatal("not queued")
	}
	if d, _ := s.TodoByID(ctx, waiting.ID); d.QueuedAt != "" {
		t.Fatal("a waiting todo was queued")
	}

	if res, err = s.BulkTodos(ctx, []int64{a.ID, b.ID}, "kind", "decide"); err != nil || res.Applied != 2 {
		t.Fatalf("kind: %+v %v", res, err)
	}
	if d, _ := s.TodoByID(ctx, b.ID); d.Kind != "decide" {
		t.Fatalf("kind: %q", d.Kind)
	}
	if _, err = s.BulkTodos(ctx, []int64{a.ID}, "kind", "chore"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an unknown kind refuses all: %v", err)
	}

	if res, err = s.BulkTodos(ctx, []int64{a.ID, b.ID}, "gate", "acme/api#5 merges"); err != nil || res.Applied != 2 {
		t.Fatalf("gate: %+v %v", res, err)
	}
	if d, _ := s.TodoByID(ctx, a.ID); !d.Waiting() || d.QueuedAt != "" {
		t.Fatalf("gated: %+v", d)
	}
	if _, err = s.BulkTodos(ctx, []int64{a.ID}, "gate", "nowhere#5 merges"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an owner nobody knows refuses all: %v", err)
	}
	if d, _ := s.TodoByID(ctx, a.ID); d.Gate == nil || d.Gate.Number != 5 {
		t.Fatalf("and changes nothing: %+v", d.Gate)
	}
	if res, err = s.BulkTodos(ctx, []int64{a.ID, b.ID}, "gate", ""); err != nil || res.Applied != 2 || res.Summary != "2 no longer waiting" {
		t.Fatalf("cleared: %+v %v", res, err)
	}

	if res, err = s.BulkTodos(ctx, []int64{a.ID, closed.ID}, "done", ""); err != nil || res.Applied != 1 || len(res.Failed) != 1 || res.Failed[0].Reason != "it is done" {
		t.Fatalf("done: %+v %v", res, err)
	}
	if res, err = s.BulkTodos(ctx, []int64{a.ID, closed.ID, b.ID}, "reopen", ""); err != nil || res.Applied != 2 || len(res.Failed) != 1 {
		t.Fatalf("reopen: %+v %v", res, err)
	}
	if res, err = s.BulkTodos(ctx, []int64{a.ID, b.ID}, "drop", ""); err != nil || res.Applied != 2 {
		t.Fatalf("drop: %+v %v", res, err)
	}
	if d, _ := s.TodoByID(ctx, a.ID); d.Status != "dropped" || d.ClosedBy != "" {
		t.Fatalf("dropped by the operator: %+v", d)
	}
	if _, err = s.BulkTodos(ctx, nil, "done", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nothing selected: %v", err)
	}
	if _, err = s.BulkTodos(ctx, []int64{a.ID}, "explode", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an unknown action: %v", err)
	}
}

func TestBulkRevokeWithdrawsDecisionsForOneReason(t *testing.T) {
	ctx := context.Background()
	s, sc, _ := gateFixture(t)
	one, _ := s.AppendLog(ctx, sc, "decision", "use sqlite")
	two, _ := s.AppendLog(ctx, sc, "decision", "use bash")
	gone, _ := s.AppendLog(ctx, sc, "decision", "use perl")
	if _, err := s.RevokeLog(ctx, gone.ID, "no", "operator"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BulkRevoke(ctx, []int64{one.ID}, "  ", "operator"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a reason is required: %v", err)
	}
	res, err := s.BulkRevoke(ctx, []int64{one.ID, two.ID, gone.ID, 999999}, "superseded by the new plan", "operator")
	if err != nil || res.Applied != 2 || len(res.Failed) != 2 {
		t.Fatalf("revoke: %+v %v", res, err)
	}
	if e, _ := s.LogEntryByID(ctx, two.ID); e.Status != "revoked" || e.StatusReason != "superseded by the new plan" || e.StatusBy != "operator" {
		t.Fatalf("revoked: %+v", e)
	}
}

func TestPanelBulkRoutes(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	b := newPanelBrowser(t, c)
	p, _ := s.CreateProject(ctx, "billing", "")
	sc := Scope{ProjectID: p.ID}
	x, _ := s.AddTodo(ctx, sc, "retry webhooks")
	y, _ := s.CreateTodo(ctx, sc, NewTodo{Text: "wait for legal", Kind: "check", After: "legal signs off"})
	e, _ := s.AppendLog(ctx, sc, "decision", "use sqlite")
	id := func(n int64) string { return strconv.FormatInt(n, 10) }

	code, page := b.post("/todos/bulk", "/p/billing", url.Values{"todo": {id(x.ID), id(y.ID)}, "action": {"queue"}})
	if code != 200 || !strings.Contains(page, "1 queued; 1 not: "+y.Handle) || !strings.Contains(page, `class="flash"`) {
		t.Fatalf("without the script, the summary is a flash on the page: %d", code)
	}
	if d, _ := s.TodoByID(ctx, x.ID); d.QueuedAt == "" {
		t.Fatal("not queued")
	}
	if _, page = b.post("/todos/bulk", "/p/billing", url.Values{"todo": {"x"}, "action": {"queue"}}); !strings.Contains(page, "is not an id") {
		t.Fatal("a bad id is refused with a message")
	}

	fetch := func(path string, form url.Values) (int, string) {
		r := hxDo(t, c, "POST", path, form, hx)
		return r.code, r.body + r.h.Get("HX-Trigger")
	}
	code, out := fetch("/todos/bulk", url.Values{"todo": {id(x.ID), id(y.ID), "999999"}, "action": {"kind"}, "kind": {"fix"}})
	if code != 204 || !strings.Contains(out, `"iwork:bulk"`) || !strings.Contains(out, "it no longer exists") {
		t.Fatalf("as the script asks: %d %s", code, out)
	}
	if code, out = fetch("/todos/bulk", url.Values{"todo": {id(x.ID)}, "action": {"gate"}, "after": {"nowhere#5 merges"}}); code != 400 || !strings.Contains(out, "cannot tell whose repo") {
		t.Fatalf("a refused request is its message: %d %s", code, out)
	}
	if code, out = fetch("/todos/bulk", url.Values{"action": {"done"}}); code != 400 {
		t.Fatalf("nothing selected: %d %s", code, out)
	}

	if code, out = fetch("/log/bulk", url.Values{"entry": {id(e.ID)}}); code != 400 || !strings.Contains(out, "say why") {
		t.Fatalf("revoke needs a reason: %d %s", code, out)
	}
	if code, out = fetch("/log/bulk", url.Values{"entry": {id(e.ID)}, "reason": {"changed course"}}); code != 204 || !strings.Contains(out, "1 revoked") {
		t.Fatalf("revoke: %d %s", code, out)
	}

	if code, out := fetch("/todos/"+id(y.ID)+"/queue", nil); code != 409 || !strings.Contains(out, "waits") {
		t.Fatalf("a row action the script made is refused with its message: %d %q", code, out)
	}
	if code, out := fetch("/todos/"+id(x.ID)+"/unqueue", nil); code != 204 || !strings.Contains(out, "iwork:changed") {
		t.Fatalf("one the page cannot draw is left to its refresh: %d %q", code, out)
	}
	if code, out := fetch("/todos/"+id(x.ID)+"/nope", nil); code != 400 || strings.Contains(out, "<html") {
		t.Fatalf("and an error is its message: %d %q", code, out)
	}
	_, page = c.do("GET", "/p/billing", nil, nil)
	if !strings.Contains(page, `class="sel" data-t="todo" value="`+id(x.ID)+`"`) || !strings.Contains(page, `class="selall"`) || !strings.Contains(page, `id="selbar"`) {
		t.Fatal("rows have a tick, lists have a select-all, and the page has the bar")
	}
}
