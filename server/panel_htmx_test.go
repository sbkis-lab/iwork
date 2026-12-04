package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

type hxResp struct {
	code int
	body string
	h    http.Header
}

// hxDo makes a request the way htmx does, without following a redirect, so
// what the server answers with is what the test sees.
func hxDo(t *testing.T, c client, method, path string, form url.Values, hdr map[string]string) hxResp {
	t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, _ := http.NewRequest(method, c.base+path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return hxResp{res.StatusCode, string(b), res.Header}
}

var hx = map[string]string{"HX-Request": "true"}

func withRow(row string) url.Values { return url.Values{"row": {row}} }

// events is what a response's HX-Trigger says htmx should fire.
func events(t *testing.T, r hxResp) map[string]json.RawMessage {
	t.Helper()
	out := map[string]json.RawMessage{}
	if h := r.h.Get("HX-Trigger"); h != "" {
		if err := json.Unmarshal([]byte(h), &out); err != nil {
			t.Fatalf("HX-Trigger is not JSON: %q", h)
		}
	}
	return out
}

func TestPanelTodoActionsAnswerWithTheirRow(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	p, _ := s.CreateProject(ctx, "billing", "")
	d, _ := s.AddTodo(ctx, Scope{ProjectID: p.ID}, "retry webhooks")
	id := strconv.FormatInt(d.ID, 10)

	r := hxDo(t, c, "POST", "/todos/"+id+"/done", withRow("todo-here"), hx)
	if r.code != 200 || !strings.HasPrefix(r.body, `<li data-row="todo-here"`) || !strings.Contains(r.body, "s-done") || !strings.Contains(r.body, `hx-post="/todos/`+id+`/reopen"`) {
		t.Fatalf("done answers with the row as it now is: %d %s", r.code, r.body)
	}
	if strings.Contains(r.body, "<html") || r.h.Get("HX-Retarget") != "" {
		t.Fatal("a row is a fragment, not a page")
	}
	if got, _ := s.TodoByID(ctx, d.ID); got.Status != "done" {
		t.Fatalf("done: %q", got.Status)
	}

	r = hxDo(t, c, "POST", "/todos/"+id+"/reopen", withRow("todorow"), hx)
	if r.code != 200 || !strings.HasPrefix(r.body, `<tr data-row="todorow"`) || !strings.Contains(r.body, `hx-post="/todos/`+id+`/done"`) {
		t.Fatalf("a table row comes back as a table row: %d %s", r.code, r.body)
	}
	r = hxDo(t, c, "POST", "/todos/"+id+"/drop", withRow("todo"), hx)
	if r.code != 200 || !strings.Contains(r.body, "s-dropped") || !strings.Contains(r.body, "billing") {
		t.Fatalf("drop, in the list that names the project: %d %s", r.code, r.body)
	}

	if r = hxDo(t, c, "POST", "/todos/"+id+"/queue", withRow("queuerow"), hx); r.code != 400 || !strings.Contains(r.body, "only an open todo") {
		t.Fatalf("a dropped todo cannot be queued: %d %s", r.code, r.body)
	}
	if r = hxDo(t, c, "POST", "/todos/"+id+"/reopen", withRow("todo"), hx); r.code != 200 || !strings.Contains(r.body, "s-open") {
		t.Fatalf("reopen: %d %s", r.code, r.body)
	}
	r = hxDo(t, c, "POST", "/todos/"+id+"/queue", withRow("queuerow"), hx)
	if r.code != 200 || !strings.Contains(r.body, `hx-post="/todos/`+id+`/unqueue"`) || strings.Contains(r.body, "not queued") {
		t.Fatalf("queue: %d %s", r.code, r.body)
	}
	r = hxDo(t, c, "POST", "/todos/"+id+"/unqueue", withRow("todo-here"), hx)
	if r.code != 200 || !strings.Contains(r.body, `hx-post="/todos/`+id+`/queue"`) || strings.Contains(r.body, "badge queued") {
		t.Fatalf("unqueue: %d %s", r.code, r.body)
	}
}

func TestPanelRowsItCannotDrawAreLeftToTheRefresh(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	p, _ := s.CreateProject(ctx, "billing", "")
	d, _ := s.AddTodo(ctx, Scope{ProjectID: p.ID}, "retry webhooks")
	id := strconv.FormatInt(d.ID, 10)
	for _, row := range []string{"", "inbox", "../layout"} {
		r := hxDo(t, c, "POST", "/todos/"+id+"/queue", withRow(row), hx)
		if r.code != 204 || r.body != "" {
			t.Fatalf("row %q: %d %q", row, r.code, r.body)
		}
		if _, ok := events(t, r)["iwork:changed"]; !ok {
			t.Fatalf("row %q: the page is told to refresh: %v", row, r.h)
		}
	}
}

func TestPanelRefusalsAreMessagesBesideTheControl(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	b := newPanelBrowser(t, c)
	p, _ := s.CreateProject(ctx, "billing", "")
	waiting, _ := s.CreateTodo(ctx, Scope{ProjectID: p.ID}, NewTodo{Text: "drop the fallback", Kind: "improve", After: "legal signs off"})
	id := strconv.FormatInt(waiting.ID, 10)

	r := hxDo(t, c, "POST", "/todos/"+id+"/queue", withRow("todo-here"), hx)
	if r.code != 409 || !strings.Contains(r.body, "Not queued: "+waiting.Handle+" waits after legal signs off") || strings.Contains(r.body, "<") {
		t.Fatalf("a refused queue is its message and a status: %d %q", r.code, r.body)
	}
	if got, _ := s.TodoByID(ctx, waiting.ID); got.QueuedAt != "" {
		t.Fatal("a waiting todo was queued")
	}
	if r = hxDo(t, c, "POST", "/todos/"+id+"/kind", url.Values{"kind": {"nope"}}, hx); r.code != 400 || !strings.Contains(r.body, "nope") {
		t.Fatalf("a kind that does not exist: %d %q", r.code, r.body)
	}
	if r = hxDo(t, c, "POST", "/todos/999999/done", nil, hx); r.code != 404 || strings.Contains(r.body, "<html") {
		t.Fatalf("a todo that is gone: %d %q", r.code, r.body)
	}
	if r = hxDo(t, c, "POST", "/todos/"+id+"/nope", nil, hx); r.code != 400 {
		t.Fatalf("an action that does not exist: %d", r.code)
	}

	// Without the script the same refusal is a flash on the page it came from.
	r = hxDo(t, c, "POST", "/todos/"+id+"/queue", nil, map[string]string{"Referer": c.base + "/p/billing"})
	if r.code != 303 || r.h.Get("Location") != "/p/billing" || !strings.Contains(r.h.Get("Set-Cookie"), flashCookie) {
		t.Fatalf("a plain post redirects with a flash: %d %v", r.code, r.h)
	}
	if code, page := b.post("/todos/"+id+"/queue", "/p/billing", nil); code != 200 || !strings.Contains(page, "Not queued") {
		t.Fatalf("and the page shows it: %d", code)
	}
}

func TestPanelNonHtmxPostsStillRedirect(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	p, _ := s.CreateProject(ctx, "billing", "")
	d, _ := s.AddTodo(ctx, Scope{ProjectID: p.ID}, "retry webhooks")
	e, _ := s.AppendLog(ctx, Scope{ProjectID: p.ID}, "decision", "use sqlite")
	id, eid := strconv.FormatInt(d.ID, 10), strconv.FormatInt(e.ID, 10)

	for _, tc := range []struct {
		path string
		form url.Values
		want string
	}{
		{"/todos/" + id + "/done", nil, "/todos"},
		{"/todos/" + id + "/reopen", url.Values{"row": {"todo"}}, "/todos"},
		{"/log/" + eid + "/revoke", url.Values{"reason": {"changed course"}}, "/"},
		{"/p/billing/capture", url.Values{"kind": {"note"}, "text": {"hello"}}, "/p/" + p.ID},
		{"/queue", url.Values{"project": {p.ID}, "text": {"one more"}}, "/p/" + p.ID},
	} {
		r := hxDo(t, c, "POST", tc.path, tc.form, nil)
		if r.code != 303 || r.h.Get("Location") != tc.want || r.body != "" && strings.Contains(r.body, "<tr") {
			t.Errorf("%s: %d %q %q", tc.path, r.code, r.h.Get("Location"), r.body)
		}
		if r.h.Get("HX-Trigger") != "" {
			t.Errorf("%s: a plain post is sent no htmx events", tc.path)
		}
	}
}

func TestPanelDecisionsAnswerWithTheirRow(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	p, _ := s.CreateProject(ctx, "billing", "")
	sc := Scope{ProjectID: p.ID}
	e, _ := s.AppendLog(ctx, sc, "decision", "use cursors")
	id := strconv.FormatInt(e.ID, 10)

	if r := hxDo(t, c, "POST", "/log/"+id+"/revoke", url.Values{"reason": {" "}, "row": {"entry-here"}}, hx); r.code != 400 || !strings.Contains(r.body, "Say why") {
		t.Fatalf("a revoke without a reason: %d %q", r.code, r.body)
	}
	r := hxDo(t, c, "POST", "/log/"+id+"/revise", url.Values{"text": {"use keyset pagination"}, "row": {"logline"}}, hx)
	if r.code != 200 || !strings.HasPrefix(r.body, `<li data-row="logline"`) || !strings.Contains(r.body, "replaced by") || !strings.Contains(r.body, "inactive") {
		t.Fatalf("a change answers with the old row, now replaced: %d %s", r.code, r.body)
	}
	if _, ok := events(t, r)["iwork:changed"]; !ok {
		t.Fatal("the new entry is somewhere else on the page, so the page refreshes too")
	}
	old, _ := s.LogEntryByID(ctx, e.ID)
	newID := strconv.FormatInt(old.ReplacedBy, 10)
	r = hxDo(t, c, "POST", "/log/"+newID+"/revoke", url.Values{"reason": {"went with offsets"}, "row": {"entry-here"}}, hx)
	if r.code != 200 || !strings.HasPrefix(r.body, `<li data-row="entry-here"`) || !strings.Contains(r.body, "revoked: went with offsets") {
		t.Fatalf("revoke: %d %s", r.code, r.body)
	}
	if len(events(t, r)) != 0 {
		t.Fatal("a revoke changes the row and nothing else")
	}
	if r = hxDo(t, c, "POST", "/log/"+id+"/revoke", url.Values{"reason": {"no"}}, hx); r.code != 409 {
		t.Fatalf("revoking what was replaced: %d %q", r.code, r.body)
	}
	if r = hxDo(t, c, "POST", "/log/"+newID+"/revoke", url.Values{"reason": {"again"}}, hx); r.code != 409 {
		t.Fatalf("revoking what was revoked: %d %q", r.code, r.body)
	}
}

func TestPanelTakenTodoIsReleasedToTheQueue(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	p, _ := s.CreateProject(ctx, "billing", "")
	a, _ := s.CreateTask(ctx, NewTask{Name: "feat-a", ProjectID: p.ID, Branch: "feat/a"})
	if err := s.StartSession(ctx, NewSession{ID: "sess-a", Role: "task", TaskID: a.ID}); err != nil {
		t.Fatal(err)
	}
	d, _ := s.AddTodo(ctx, Scope{ProjectID: p.ID, TaskID: a.ID}, "plain")
	if _, err := s.TakeTodos(ctx, a.ID, "sess-a", []string{d.Handle}, false); err != nil {
		t.Fatal(err)
	}
	id := strconv.FormatInt(d.ID, 10)
	r := hxDo(t, c, "POST", "/todos/"+id+"/queue", withRow("todo-here"), hx)
	if r.code != 200 || strings.Contains(r.body, "in progress") || !strings.Contains(r.body, "badge queued") {
		t.Fatalf("taking it back from the task puts it in the queue: %d %s", r.code, r.body)
	}
}

func TestPanelBulkAnswersWithEvents(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	p, _ := s.CreateProject(ctx, "billing", "")
	sc := Scope{ProjectID: p.ID}
	x, _ := s.AddTodo(ctx, sc, "retry webhooks")
	y, _ := s.CreateTodo(ctx, sc, NewTodo{Text: "wait for legal", Kind: "check", After: "legal signs off"})
	e, _ := s.AppendLog(ctx, sc, "decision", "use sqlite")
	id := func(n int64) string { return strconv.FormatInt(n, 10) }

	r := hxDo(t, c, "POST", "/todos/bulk", url.Values{"todo": {id(x.ID), id(y.ID)}, "action": {"queue"}}, hx)
	if r.code != 204 || r.body != "" {
		t.Fatalf("nothing to swap: %d %q", r.code, r.body)
	}
	ev := events(t, r)
	if _, ok := ev["iwork:changed"]; !ok {
		t.Fatalf("the page refreshes what it shows: %v", ev)
	}
	var bulk struct {
		Summary string  `json:"summary"`
		Failed  []int64 `json:"failed"`
	}
	if err := json.Unmarshal(ev["iwork:bulk"], &bulk); err != nil || !strings.HasPrefix(bulk.Summary, "1 queued; 1 not: "+y.Handle) || len(bulk.Failed) != 1 || bulk.Failed[0] != y.ID {
		t.Fatalf("the bar is told what went through and what did not: %s %v", ev["iwork:bulk"], err)
	}
	if d, _ := s.TodoByID(ctx, x.ID); d.QueuedAt == "" {
		t.Fatal("not queued")
	}

	r = hxDo(t, c, "POST", "/todos/bulk", url.Values{"todo": {id(x.ID)}, "action": {"gate"}, "after": {"nowhere#5 merges"}}, hx)
	if r.code != 400 || !strings.Contains(r.body, "cannot tell whose repo") || strings.Contains(r.body, "<html") {
		t.Fatalf("a refused bulk request is its message: %d %q", r.code, r.body)
	}
	if r = hxDo(t, c, "POST", "/todos/bulk", url.Values{"action": {"done"}}, hx); r.code != 400 {
		t.Fatalf("nothing selected: %d %q", r.code, r.body)
	}
	if r = hxDo(t, c, "POST", "/log/bulk", url.Values{"entry": {id(e.ID)}}, hx); r.code != 400 || !strings.Contains(r.body, "say why") {
		t.Fatalf("revoke needs a reason: %d %q", r.code, r.body)
	}
	r = hxDo(t, c, "POST", "/log/bulk", url.Values{"entry": {id(e.ID)}, "reason": {"changed course"}}, hx)
	if err := json.Unmarshal(events(t, r)["iwork:bulk"], &bulk); r.code != 204 || err != nil || bulk.Summary != "1 revoked" || len(bulk.Failed) != 0 {
		t.Fatalf("revoke: %d %v %v", r.code, r.h, err)
	}
}

func TestPanelFormsThatChangeSeveralPartsRefreshThePage(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	p, _ := s.CreateProject(ctx, "billing", "")

	for _, tc := range []struct {
		path string
		form url.Values
	}{
		{"/p/billing/capture", url.Values{"kind": {"decision"}, "text": {"use sqlite"}}},
		{"/queue", url.Values{"project": {p.ID}, "text": {"one more"}}},
	} {
		r := hxDo(t, c, "POST", tc.path, tc.form, hx)
		if _, ok := events(t, r)["iwork:changed"]; !ok || r.code != 204 {
			t.Errorf("%s: %d %v", tc.path, r.code, r.h)
		}
	}
	r := hxDo(t, c, "POST", "/queue", url.Values{"project": {p.ID}, "text": {"later"}, "after": {"2999-01-01"}}, hx)
	var note struct{ Message string }
	if err := json.Unmarshal(events(t, r)["iwork:notice"], &note); err != nil || !strings.Contains(note.Message, "not queued: it waits after 2999-01-01") {
		t.Errorf("what the form did not do is a notice: %s", r.h.Get("HX-Trigger"))
	}
	if r = hxDo(t, c, "POST", "/queue", url.Values{"text": {"no project"}}, hx); r.code != 400 || strings.Contains(r.body, "<html") {
		t.Errorf("a missing project is a message: %d %q", r.code, r.body)
	}
	if todos, _ := s.Todos(ctx, TodoFilter{ProjectID: p.ID}); len(todos) != 2 {
		t.Errorf("todos: %d", len(todos))
	}

	r = hxDo(t, c, "POST", "/servers/self", url.Values{"name": {"Büro Mac"}}, hx)
	if r.code != 200 || !strings.Contains(r.body, `id="machine"`) || !strings.Contains(r.body, "hx-swap-oob") || !strings.Contains(r.body, "Büro Mac") {
		t.Errorf("a new name is also put in the top bar: %d %s", r.code, r.body)
	}
	if _, ok := events(t, r)["iwork:changed"]; !ok {
		t.Error("and the page refreshes")
	}
}

func TestPanelTriggerHeaderIsASCII(t *testing.T) {
	w := httptest.NewRecorder()
	trigger(w, map[string]any{"iwork:notice": map[string]any{"message": "Büro 🙂 · x<y"}})
	trigger(w, map[string]any{"iwork:changed": map[string]any{}})
	h := w.Header().Get("HX-Trigger")
	for _, c := range h {
		if c > 0x7f {
			t.Fatalf("header read as Latin-1 would be garbled: %q", h)
		}
	}
	var got map[string]map[string]string
	if err := json.Unmarshal([]byte(h), &got); err != nil || got["iwork:notice"]["message"] != "Büro 🙂 · x<y" || len(got) != 2 {
		t.Fatalf("both events survive, text intact: %q %v", h, err)
	}
}

func TestPanelNavigationSwapsOnlyMainAndTheSidebar(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	p, _ := s.CreateProject(ctx, "billing", "")
	_, _ = s.AddTodo(ctx, Scope{ProjectID: p.ID}, "retry webhooks")

	_, plain := c.do("GET", "/p/billing", nil, nil)
	for _, want := range []string{`<body hx-boost="true" hx-ext="morph">`, `hx-swap="morph:outerHTML"`, `/static/idiomorph-ext.min.js`, `<div class="shell" hx-history-elt>`, `data-project="` + p.ID + `"`, `hx-disinherit="hx-select hx-swap"`, `id="go"`} {
		if !strings.Contains(plain, want) {
			t.Errorf("the layout lacks %s", want)
		}
	}
	if strings.Contains(plain, "hx-swap-oob") {
		t.Error("a page loaded in full has no out-of-band parts")
	}
	r := hxDo(t, c, "GET", "/p/billing", nil, nil)
	if r.h.Get("HX-Retarget") != "" || !strings.Contains(r.h.Get("Vary"), "HX-Boosted") {
		t.Errorf("a page loaded in full is told nothing: %v", r.h)
	}

	boosted := map[string]string{"HX-Request": "true", "HX-Boosted": "true"}
	r = hxDo(t, c, "GET", "/p/billing", nil, boosted)
	if r.code != 200 || r.h.Get("HX-Retarget") != "#main" || r.h.Get("HX-Reselect") != "#main" || !strings.Contains(r.h.Get("HX-Reswap"), "outerHTML") || !strings.Contains(r.h.Get("HX-Reswap"), "transition:true") {
		t.Fatalf("a link swaps main, with a cross-fade: %v", r.h)
	}
	if !strings.Contains(r.body, `<nav id="side" class="side" aria-label="Projects and tasks" hx-swap-oob="outerHTML"`) || !strings.Contains(r.body, "<title>billing") || !strings.Contains(r.body, `id="main"`) {
		t.Fatal("the sidebar comes along out of band, and the title and main with it")
	}

	refresh := map[string]string{"HX-Request": "true", "HX-Target": "main"}
	r = hxDo(t, c, "GET", "/p/billing", nil, refresh)
	if strings.Contains(r.body, "np-item") || strings.Contains(r.body, "hx-swap-oob") || r.h.Get("HX-Retarget") != "" {
		t.Fatal("a refresh of main needs no sidebar and no retargeting")
	}

	r = hxDo(t, c, "GET", "/t/nope", nil, boosted)
	if r.code != 404 || !strings.Contains(r.body, "No task") || r.h.Get("HX-Retarget") != "#main" {
		t.Fatalf("a page that is not there is shown in place: %d %v", r.code, r.h)
	}
	r = hxDo(t, c, "GET", "/t/nope", nil, hx)
	if r.code != 404 || strings.Contains(r.body, "<html") {
		t.Fatalf("a background request wants the message only: %d", r.code)
	}
}

func TestPanelFormsThatNavigate(t *testing.T) {
	_, c := newTestServer(t, ServeConfig{})
	nav := map[string]string{"HX-Request": "true", "X-Iwork-Nav": "1"}
	r := hxDo(t, c, "POST", "/projects", url.Values{"name": {"billing"}}, nav)
	if r.code != 303 || !strings.HasPrefix(r.h.Get("Location"), "/p/") {
		t.Fatalf("the post redirects, and htmx follows it: %d %v", r.code, r.h)
	}
	r = hxDo(t, c, "POST", "/projects", url.Values{"name": {"billing"}}, nav)
	if r.code != 400 || strings.Contains(r.body, "<html") || !strings.Contains(r.body, "already exists") {
		t.Fatalf("a refusal stays beside the form: %d %q", r.code, r.body)
	}
	r = hxDo(t, c, "GET", "/p/billing", nil, nav)
	if r.h.Get("HX-Retarget") != "#main" || !strings.Contains(r.body, "hx-swap-oob") {
		t.Fatalf("the page a form lands on is swapped into main like a link's: %v", r.h)
	}
}

var formTag = regexp.MustCompile(`(?is)<form\b(?:[^>"']|"[^"]*"|'[^']*')*>`)

// formProblems is what is wrong with the forms in one template's source.
// A form that posts does so in the background (hx-post), so that no action
// reloads the page; one that must leave the page says so with data-full-post,
// and then must keep htmx from taking it over.
func formProblems(name, src string) []string {
	var out []string
	for _, tag := range formTag.FindAllString(src, -1) {
		if !regexp.MustCompile(`(?i)\bmethod="post"`).MatchString(tag) {
			continue
		}
		attr := func(a string) string {
			m := regexp.MustCompile(`(?i)\b` + a + `="([^"]*)"`).FindStringSubmatch(tag)
			if m == nil {
				return ""
			}
			return m[1]
		}
		has := func(a string) bool { return regexp.MustCompile(`(?i)[\s]` + a + `[\s=>]`).MatchString(tag) }
		switch {
		case strings.HasPrefix(attr("action"), "/assistant"):
			// The drawer posts these itself (app.js), to stream the answer.
		case has("data-full-post"):
			if attr("hx-boost") != "false" {
				out = append(out, name+": data-full-post needs hx-boost=\"false\": "+tag)
			}
		case !has("hx-post"):
			out = append(out, name+": a post form without hx-post reloads the page: "+tag)
		case attr("hx-post") != attr("action"):
			out = append(out, name+": hx-post and action differ: "+tag)
		case attr("hx-swap") == "" && attr("hx-push-url") == "":
			out = append(out, name+": a form must say what it swaps (hx-target and hx-swap, hx-swap=\"none\", or hx-push-url to navigate): "+tag)
		}
	}
	return out
}

func TestPanelEveryPostFormPostsInTheBackground(t *testing.T) {
	files, err := webFS.ReadDir("web/templates")
	if err != nil {
		t.Fatal(err)
	}
	forms := 0
	for _, f := range files {
		src, err := webFS.ReadFile("web/templates/" + f.Name())
		if err != nil {
			t.Fatal(err)
		}
		forms += len(formTag.FindAllString(string(src), -1))
		for _, p := range formProblems(f.Name(), string(src)) {
			t.Error(p)
		}
	}
	if forms < 15 {
		t.Fatalf("found %d forms: the check no longer reads the templates", forms)
	}

	for _, bad := range []string{
		`<form method="post" action="/x">`,
		`<form method="POST" action="/x" hx-post="/y" hx-swap="none">`,
		`<form method="post" action="/x" hx-post="/x">`,
		`<form method="post" action="/x" data-full-post>`,
	} {
		if len(formProblems("t", bad)) == 0 {
			t.Errorf("not caught: %s", bad)
		}
	}
	for _, ok := range []string{
		`<form method="get" action="/x">`,
		`<form method="post" action="/x" hx-post="/x" hx-swap="none">`,
		`<form method="post" action="/x" hx-post="/x" hx-push-url="true">`,
		`<form method="post" action="/x" data-full-post hx-boost="false">`,
		`<form method="post" action="/assistant/actions/{{.ID}}/start">`,
	} {
		if p := formProblems("t", ok); len(p) != 0 {
			t.Errorf("refused: %v", p)
		}
	}
}

func TestPanelScriptNeverReloadsThePage(t *testing.T) {
	b, err := os.ReadFile("web/static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	// The one reload allowed is the page catching up with a newer build of
	// the server, which a boosted navigation would otherwise draw with old styles.
	if n := strings.Count(string(b), "location.reload"); n != 1 || !strings.Contains(string(b), "if (theirs && theirs !== mine) location.reload();") {
		t.Errorf("app.js reloads the page other than when the server's build changed (%d reloads)", n)
	}
}
