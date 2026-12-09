package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

type client struct {
	t       *testing.T
	base    string
	token   string
	session string
}

func (c client) do(method, path string, form url.Values, hdr map[string]string) (int, string) {
	c.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, _ := http.NewRequest(method, c.base+path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if c.session != "" {
		req.Header.Set("X-Iwork-Session", c.session)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// doBody sends a raw JSON body.
func (c client) doBody(method, path, body string, hdr map[string]string) (int, string) {
	c.t.Helper()
	req, _ := http.NewRequest(method, c.base+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func (c client) put(path, body string) (int, string) {
	c.t.Helper()
	req, _ := http.NewRequest("PUT", c.base+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/octet-stream")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func newTestServer(t *testing.T, cfg ServeConfig) (*Store, client) {
	t.Helper()
	s := newStore(t)
	srv := httptest.NewServer(NewServer(s, cfg))
	t.Cleanup(srv.Close)
	return s, client{t: t, base: srv.URL, token: cfg.Token}
}

func field(line string, i int) string {
	f := strings.Split(strings.TrimSpace(line), "\t")
	if i < len(f) {
		return f[i]
	}
	return ""
}

// The calls the CLI makes, in the order an operator and an agent make them.
func TestAPIWhatTheCLIDoes(t *testing.T) {
	_, c := newTestServer(t, ServeConfig{})
	code, out := c.do("POST", "/api/projects", url.Values{"name": {"billing"}}, nil)
	if code != 201 {
		t.Fatalf("create project: %d %s", code, out)
	}
	pid := field(out, 0)
	if code, _ := c.do("POST", "/api/projects/"+pid+"/workspace", url.Values{"path": {"/tmp/billing"}}, nil); code != 200 {
		t.Fatalf("workspace: %d", code)
	}
	code, out = c.do("POST", "/api/tasks", url.Values{"name": {"feat-x"}, "branch": {"feat/x"}, "project": {"billing"},
		"repo": {"api", "web:feat/x-web"}, "path": {"/tmp/feat-x"}}, nil)
	if code != 201 || field(out, 1) != pid {
		t.Fatalf("create task: %d %s", code, out)
	}
	tid := field(out, 0)
	if code, out := c.do("POST", "/api/tasks", url.Values{"name": {"feat-x"}, "branch": {"feat/x"}}, nil); code != 409 || !strings.Contains(out, "already exists") {
		t.Fatalf("a second live feat-x: %d %s", code, out)
	}
	_, out = c.do("GET", "/api/tasks/feat-x", nil, nil)
	if field(out, 1) != tid || field(out, 3) != "billing" || field(out, 7) != "/tmp/feat-x" {
		t.Fatalf("task line: %q", out)
	}

	if code, out := c.do("POST", "/api/sessions", url.Values{"id": {"s1"}, "role": {"task"}, "task": {tid}, "pid": {strconv.Itoa(os.Getpid())}, "pane": {"%3"}}, nil); code != 201 {
		t.Fatalf("session: %d %s", code, out)
	}
	agent := c
	agent.session = "s1"
	if code, _ := agent.do("POST", "/api/log", url.Values{"task": {tid}, "kind": {"decision"}, "text": {"use cursors"}}, nil); code != 201 {
		t.Fatalf("log: %d", code)
	}
	if code, out := agent.do("POST", "/api/log", url.Values{"task": {tid}, "kind": {"shipped"}, "text": {"https://x/pull/1"}, "once": {"1"}}, nil); code != 201 {
		t.Fatalf("once: %d %s", code, out)
	}
	if code, out := agent.do("POST", "/api/log", url.Values{"task": {tid}, "kind": {"shipped"}, "text": {"https://x/pull/1"}, "once": {"1"}}, nil); code != 200 || !strings.Contains(out, "already") {
		t.Fatalf("a PR is logged once: %d %s", code, out)
	}
	code, handle := agent.do("POST", "/api/todos", url.Values{"task": {tid}, "text": {"add backoff"}}, nil)
	handle = strings.TrimSpace(handle)
	if code != 201 || !handleRe.MatchString(handle) {
		t.Fatalf("todo: %d %q", code, handle)
	}
	if code, out := agent.do("POST", "/api/todos/"+handle+"/done", url.Values{"task": {tid}}, nil); code != 200 {
		t.Fatalf("done: %d %s", code, out)
	}
	if code, out := agent.do("POST", "/api/todos/tffffffff/done", url.Values{"task": {tid}}, nil); code != 404 {
		t.Fatalf("an unknown todo: %d %s", code, out)
	}
	if code, out := c.put("/api/doc?project=billing&path=tasks/feat-x/BRIEF.md", "# Brief\nDo it, 100%.\n"); code != 200 || strings.TrimSpace(out) != "tasks/feat-x/BRIEF.md" {
		t.Fatalf("a brief stored through the project, by task name: %d %s", code, out)
	}
	if code, out := c.do("GET", "/api/doc?task=feat-x&path=BRIEF.md", nil, nil); code != 200 || !strings.Contains(out, "100%") {
		t.Fatalf("read back by the task: %d %s", code, out)
	}
	if code, _ := c.put("/api/doc?project=billing&path=LOG.md", "x"); code != 409 {
		t.Fatalf("LOG.md is a view: %d", code)
	}
	if _, out := c.do("GET", "/api/doc?project=billing&path=LOG.md", nil, nil); !strings.Contains(out, "  feat-x  decision: use cursors") {
		t.Fatalf("the LOG.md view: %q", out)
	}
	if _, out := c.do("GET", "/api/docs?project=billing&scope=all", nil, nil); !strings.Contains(out, "tasks/feat-x/BRIEF.md\tbrief\t") {
		t.Fatalf("docs: %q", out)
	}
	_, out = c.do("GET", "/api/context?task=feat-x", nil, nil)
	for _, want := range []string{"Task: feat-x", "Do it, 100%.", "decision: use cursors", "Project: billing"} {
		if !strings.Contains(out, want) {
			t.Errorf("context lacks %q:\n%s", want, out)
		}
	}
	if _, out := c.do("GET", "/api/search?q=cursors&task=feat-x", nil, nil); !strings.HasPrefix(out, "[log decision d1] billing/feat-x: use «cursors»") {
		t.Fatalf("search: %q", out)
	}
	if _, out := c.do("GET", "/api/render/task-context?task=feat-x", nil, nil); !strings.Contains(out, tid) {
		t.Fatalf("render: %q", out)
	}
	if code, _ := c.do("POST", "/api/sessions/s1/state", url.Values{"state": {"waiting"}}, nil); code != 200 {
		t.Fatal("state")
	}
	_, out = c.do("GET", "/api/sessions?project=billing&format=json", nil, nil)
	var listing struct {
		APIVersion int              `json:"api_version"`
		Agents     []map[string]any `json:"agents"`
	}
	_ = json.Unmarshal([]byte(out), &listing)
	if listing.APIVersion != apiVersion || len(listing.Agents) != 1 || listing.Agents[0]["state"] != "waiting" ||
		listing.Agents[0]["pane"] != "%3" || listing.Agents[0]["task"] != "feat-x" || listing.Agents[0]["session"] != "s1" {
		t.Fatalf("agents json: %s", out)
	}
	if code, _ := c.do("POST", "/api/sessions/s1/end", url.Values{"reason": {"prompt_input_exit"}}, nil); code != 200 {
		t.Fatal("end")
	}
	if code, out := c.do("POST", "/api/tasks/feat-x/close", url.Values{"reason": {"removed"}}, nil); code != 200 || field(out, 2) != "closed" {
		t.Fatalf("close: %d %s", code, out)
	}
	if code, out := c.do("PUT", "/api/repo-groups/stack", url.Values{"repos": {"api web"}}, nil); code != 200 {
		t.Fatalf("repo group: %d %s", code, out)
	}
	if _, out := c.do("GET", "/api/repo-groups", nil, nil); strings.TrimSpace(out) != "stack\tapi web" {
		t.Fatalf("repo groups: %q", out)
	}
	if code, _ := c.do("DELETE", "/api/projects/billing", nil, nil); code != 200 {
		t.Fatal("delete project")
	}
	if code, _ := c.do("GET", "/api/tasks/"+tid, nil, nil); code != 404 {
		t.Fatal("its tasks go with it")
	}
}

func TestEveryResponseCarriesTheBuildID(t *testing.T) {
	saved := buildID
	defer func() { buildID = saved }()
	buildID = "abc123def456"
	_, c := newTestServer(t, ServeConfig{Token: "secret"})
	anon := client{t: t, base: c.base}
	for _, path := range []string{"/api/health", "/api/projects"} {
		res, err := http.Get(c.base + path)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if got := res.Header.Get("X-Iwork-Build"); got != buildID {
			t.Fatalf("%s (refused without a token, %d): X-Iwork-Build %q", path, res.StatusCode, got)
		}
	}
	code, out := anon.do("GET", "/api/health", nil, nil)
	var health struct {
		Build string `json:"build"`
	}
	if err := json.Unmarshal([]byte(out), &health); code != 200 || err != nil || health.Build != buildID {
		t.Fatalf("health reports the build: %d %s %v", code, out, err)
	}
}

func TestAPIHandshakeAuthAndOrigin(t *testing.T) {
	_, c := newTestServer(t, ServeConfig{Token: "secret"})
	anon := client{t: t, base: c.base}
	if code, _ := anon.do("GET", "/api/projects", nil, nil); code != 401 {
		t.Fatalf("no token: %d", code)
	}
	if code, _ := anon.do("GET", "/api/health", nil, nil); code != 200 {
		t.Fatalf("health is open: %d", code)
	}
	if code, out := c.do("GET", "/api/projects", nil, map[string]string{"X-Iwork-Api": strconv.Itoa(apiVersion + 1)}); code != 426 || !strings.Contains(out, "restart the server") {
		t.Fatalf("a newer CLI: %d %s", code, out)
	}
	if code, _ := c.do("POST", "/api/projects", url.Values{"name": {"x"}}, map[string]string{"Origin": "https://evil.example"}); code != 403 {
		t.Fatalf("cross-origin POST: %d", code)
	}
	_, strict := newTestServer(t, ServeConfig{MinClientAPI: apiVersion + 1})
	if code, out := strict.do("GET", "/api/projects", nil, map[string]string{"X-Iwork-Api": strconv.Itoa(apiVersion)}); code != 426 || !strings.Contains(out, "update iwork") {
		t.Fatalf("an older CLI: %d %s", code, out)
	}
	s := newStore(t)
	h := NewServer(s, ServeConfig{})
	req := httptest.NewRequest("GET", "/api/projects", nil)
	req.Host = "attacker.example:7420"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("a rebound hostname: %d", rec.Code)
	}
}

func TestPanelPagesRender(t *testing.T) {
	ctx := context.Background()
	projects, tasks := writeFixture(t)
	claude := t.TempDir()
	s, c := newTestServer(t, ServeConfig{ClaudeDir: claude})
	if _, err := Import(ctx, s, ImportOptions{ProjectsDir: projects, TasksDir: tasks, WriteMarkers: true}); err != nil {
		t.Fatal(err)
	}
	mem := filepath.Join(claude, claudeSlug(filepath.Join(projects, "billing")), "memory")
	writeFiles(t, mem, map[string]string{"MEMORY.md": "- [habit](habit.md)\n", "habit.md": "# Habit\n\n<script>alert(1)</script>\n"})
	p := mustProject(t, s, "billing")
	two, _ := s.ResolveTask(ctx, "feat-two")
	brief, _ := s.Doc(ctx, Scope{ProjectID: p.ID, TaskID: two.ID}, "BRIEF.md")
	for _, page := range []struct{ path, want string }{
		{"/", "billing"},
		{"/", "Machines"},
		{"/", "fix-alone"},
		{"/p/billing", "Roll out paid plans."},
		{"/p/" + p.ID + "?kind=decision", "spec converted to markdown"},
		{"/t/feat-two", "Do the thing."},
		{"/t/feat-two", "stacked on"},
		{"/doc?id=" + brief.ID, "<h1>Brief</h1>"},
		{"/doc?id=" + brief.ID + "&edit=1", "<textarea"},
		{"/doc?project=billing&path=LOG.md", "A view of the project"},
		{"/doc?project=billing&path=notes/diagram.png", "<img"},
		{"/todos", "open one"},
		{"/todos?status=closed", "closed one"},
		{"/search?q=hvitibjorn", "Hvítibjörn"},
		{"/memories", "billing"},
		{"/memories/" + claudeSlug(filepath.Join(projects, "billing")) + "/habit.md", "<h1>Habit</h1>"},
		{"/templates", "task-context"},
		{"/templates/task-context", "iwork context"},
		{"/new", "Start task"},
	} {
		code, body := c.do("GET", page.path, nil, nil)
		if code != 200 || !strings.Contains(body, page.want) {
			t.Errorf("GET %s: %d, want %q", page.path, code, page.want)
		}
		if strings.Contains(body, "<script>alert(1)") {
			t.Errorf("GET %s renders raw HTML from a document", page.path)
		}
	}
	if code, _ := c.do("GET", "/memories/-etc/passwd.md", nil, nil); code == 200 {
		t.Error("memory outside this machine's projects and tasks")
	}
	if code, _ := c.do("POST", "/p/billing/capture", url.Values{"kind": {"todo"}, "text": {"from the panel"}}, nil); code != 200 && code != 303 {
		t.Fatalf("capture: %d", code)
	}
	if ts, _ := s.Todos(ctx, TodoFilter{ProjectID: p.ID, Query: "from the panel"}); len(ts) != 1 {
		t.Fatal("capture from the panel")
	}
	if code, _ := c.do("POST", "/templates/task-session", url.Values{"body": {"edited {{.Task.Name}}"}}, nil); code != 200 && code != 303 {
		t.Fatal("template save")
	}
	if _, src, _ := s.Template(ctx, "task-session", ""); src != "server" {
		t.Fatal("the panel edits the server-wide template")
	}
}

func TestPutDocTakesTheBodyAsTheDocument(t *testing.T) {
	s, c := newTestServer(t, ServeConfig{})
	p, _ := s.CreateProject(context.Background(), "billing", "")
	if code, out := c.do("PUT", "/api/doc?project=billing&path=notes/a.md", url.Values{"text": {"x"}}, nil); code != 415 {
		t.Fatalf("a form body: %d %s", code, out)
	}
	if code, out := c.put("/api/doc?project=billing&path=notes/a.md&kind=handoff", "a=b&c=d"); code != 200 {
		t.Fatalf("put: %d %s", code, out)
	}
	d, err := s.Doc(context.Background(), Scope{ProjectID: p.ID}, "notes/a.md")
	if err != nil || string(d.Body) != "a=b&c=d" || d.Kind != "handoff" {
		t.Fatalf("stored as sent: %+v %q %v", d, d.Body, err)
	}
}

func TestPanelEditorRefusesToOverwriteANewerVersion(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	p, _ := s.CreateProject(ctx, "billing", "")
	opened, _ := s.PutDoc(ctx, Scope{ProjectID: p.ID}, "notes/a.md", "", []byte("first"))
	if _, err := s.PutDoc(ctx, Scope{ProjectID: p.ID}, "notes/a.md", "", []byte("an agent's newer text")); err != nil {
		t.Fatal(err)
	}
	code, out := c.do("POST", "/doc", url.Values{"id": {opened.ID}, "sha256": {opened.SHA}, "body": {"from the editor"}}, nil)
	if code != 409 || !strings.Contains(out, "not saved") {
		t.Fatalf("saving over a newer version: %d", code)
	}
	if d, _ := s.Doc(ctx, Scope{ProjectID: p.ID}, "notes/a.md"); string(d.Body) != "an agent's newer text" {
		t.Fatalf("the newer text stays: %q", d.Body)
	}
	current, _ := s.Doc(ctx, Scope{ProjectID: p.ID}, "notes/a.md")
	if code, _ := c.do("POST", "/doc", url.Values{"id": {current.ID}, "sha256": {current.SHA}, "body": {"from the editor"}}, nil); code != 200 && code != 303 {
		t.Fatalf("saving over the version opened: %d", code)
	}
}

func TestPanelErrorPagesKeepTheirSecurityHeaders(t *testing.T) {
	s := newStore(t)
	rec := httptest.NewRecorder()
	NewServer(s, ServeConfig{}).ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1/p/nothing", nil))
	if rec.Code != 404 || rec.Header().Get("Content-Security-Policy") == "" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("an error page: %d %v", rec.Code, rec.Header())
	}
}

func TestWritesWithAnUnknownScopeChangeNothing(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	if code, out := c.do("POST", "/api/projects", url.Values{"name": {"billing"}, "task": {"nope"}}, nil); code != 404 {
		t.Fatalf("create project from an unknown task: %d %s", code, out)
	}
	if _, err := s.ResolveProject(ctx, "billing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the project was created anyway: %v", err)
	}
	if code, out := c.put("/api/templates/task-session?task=nope", "edited"); code != 404 {
		t.Fatalf("set a template from an unknown task: %d %s", code, out)
	}
	if code, out := c.put("/api/templates/task-session", strings.Repeat("x", maxTemplateBytes+1)); code != 400 {
		t.Fatalf("an oversized template: %d %s", code, out)
	}
	if _, src, _ := s.Template(ctx, "task-session", ""); src != "default" {
		t.Fatalf("the template changed: %s", src)
	}
}

func TestPanelEditorKeepsLineEndsAndLeadingNewline(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	p, _ := s.CreateProject(ctx, "billing", "")
	for _, tc := range []struct{ path, before, sent, want string }{
		{"notes/win.md", "a\r\nb\r\n", "\r\nfirst\r\nsecond\r\n", "\r\nfirst\r\nsecond\r\n"},
		{"notes/unix.md", "a\nb\n", "\r\nfirst\r\nsecond\r\n", "\nfirst\nsecond\n"},
	} {
		d, _ := s.PutDoc(ctx, Scope{ProjectID: p.ID}, tc.path, "", []byte(tc.before))
		_, page := c.do("GET", "/doc?edit=1&id="+d.ID, nil, nil)
		if !strings.Contains(page, "spellcheck=\"false\">\n") {
			t.Fatalf("the textarea would swallow a leading newline: %s", page)
		}
		if code, _ := c.do("POST", "/doc", url.Values{"id": {d.ID}, "sha256": {d.SHA}, "body": {tc.sent}}, nil); code != 200 && code != 303 {
			t.Fatalf("save %s: %d", tc.path, code)
		}
		if got, _ := s.Doc(ctx, Scope{ProjectID: p.ID}, tc.path); string(got.Body) != tc.want {
			t.Errorf("%s saved as %q, want %q", tc.path, got.Body, tc.want)
		}
	}
}

func TestNewTaskFormOffersReposAndGroups(t *testing.T) {
	dir := t.TempDir()
	stub := filepath.Join(dir, "iwork")
	args := filepath.Join(dir, "args")
	script := "#!/bin/sh\nif [ \"$1\" = --complete-repos ]; then printf 'web\\napi\\n@stack\\n'; exit 0; fi\nprintf '%s\\n' \"$@\" > " + args + "\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s, c := newTestServer(t, ServeConfig{IworkBin: stub, AllowSpawn: true})
	if err := s.SetRepoGroup(context.Background(), "stack", "api web"); err != nil {
		t.Fatal(err)
	}
	code, page := c.do("GET", "/new", nil, nil)
	for _, want := range []string{`value="api"`, `value="web"`, `value="@stack"`, "api web"} {
		if code != 200 || !strings.Contains(page, want) {
			t.Fatalf("the form offers %s: %d", want, code)
		}
	}
	code, page = c.do("POST", "/new", url.Values{"branch": {"feat/x"}, "repo": {"@stack", "api"}, "repos": {"extra api"}}, nil)
	got, _ := os.ReadFile(args)
	if code != 200 || string(got) != "--detach\nfeat/x\n-r\n@stack\napi\nextra\n" {
		t.Fatalf("ticked and typed repos reach iwork once each: %d %q\n%s", code, got, page)
	}
}

func TestAPIRevisesEntriesAndRunsTheQueue(t *testing.T) {
	s, c := newTestServer(t, ServeConfig{})
	ctx := context.Background()
	p, _ := s.CreateProject(ctx, "billing", "")
	other, _ := s.CreateProject(ctx, "other", "")
	task, _ := s.CreateTask(ctx, NewTask{Name: "feat-x", ProjectID: p.ID, Branch: "feat/x"})
	worker, _ := s.CreateTask(ctx, NewTask{Name: "feat-y", ProjectID: p.ID, Branch: "feat/y"})
	sc := Scope{ProjectID: p.ID, TaskID: task.ID}
	e, _ := s.AppendLog(ctx, sc, "decision", "offset pagination")
	ref := e.Ref()

	if code, out := c.do("POST", "/api/log/"+ref+"/revoke", url.Values{"project": {"other"}}, nil); code != 404 || !strings.Contains(out, "entry "+ref+" not found") {
		t.Fatalf("another project's entry is not reachable from this one: %d %s", code, out)
	}
	if code, out := c.do("POST", "/api/log/x1/revoke", url.Values{"project": {"billing"}}, nil); code != 400 {
		t.Fatalf("a malformed id: %d %s", code, out)
	}
	code, out := c.do("POST", "/api/log/"+ref+"/revise", url.Values{"task": {"feat-x"}, "text": {"cursor pagination"}}, nil)
	newRef := strings.TrimSpace(out)
	if code != 200 || newRef == ref || !strings.HasPrefix(newRef, "d") {
		t.Fatalf("revise: %d %s", code, out)
	}
	if code, out := c.do("POST", "/api/log/"+ref+"/revoke", url.Values{"task": {"feat-x"}}, nil); code != 409 || !strings.Contains(out, newRef) {
		t.Fatalf("revoking what was replaced: %d %s", code, out)
	}
	if code, out := c.do("POST", "/api/log/"+strings.TrimPrefix(newRef, "d")+"/revoke?format=json", url.Values{"project": {"billing"}, "reason": {"wrong"}}, nil); code != 200 || !strings.Contains(out, `"status": "revoked"`) || !strings.Contains(out, `"status_by": "operator"`) {
		t.Fatalf("revoke by bare id: %d %s", code, out)
	}
	_, out = c.do("GET", "/api/log?project=billing", nil, nil)
	if strings.Contains(out, "pagination") {
		t.Fatalf("the log shows active entries by default: %s", out)
	}
	_, out = c.do("GET", "/api/log?project=billing&status=all", nil, nil)
	if !strings.Contains(out, `"status": "superseded"`) || !strings.Contains(out, `"status_reason": "wrong"`) {
		t.Fatalf("status=all: %s", out)
	}
	if _, out := c.do("GET", "/api/context?task=feat-x", nil, nil); !strings.Contains(out, "Revised in the last 7 days:") {
		t.Fatalf("context: %s", out)
	}

	var handles []string
	for _, text := range []string{"add backoff", "trim logs"} {
		code, h := c.do("POST", "/api/todos", url.Values{"task": {"feat-x"}, "text": {text}}, nil)
		if code != 201 {
			t.Fatal(code)
		}
		handles = append(handles, strings.TrimSpace(h))
	}
	theirs, _ := s.AddTodo(ctx, Scope{ProjectID: other.ID}, "elsewhere")
	for _, h := range handles {
		if code, out := c.do("POST", "/api/todos/"+h+"/queue", url.Values{"task": {"feat-x"}}, nil); code != 200 || strings.TrimSpace(out) != h {
			t.Fatalf("queue: %d %s", code, out)
		}
	}
	if code, _ := c.do("POST", "/api/todos/"+theirs.Handle+"/queue", url.Values{"project": {"other"}}, nil); code != 200 {
		t.Fatal("queue in another project")
	}
	if _, out := c.do("GET", "/api/queue?project=billing", nil, nil); !strings.HasPrefix(out, "("+handles[0]+") add backoff — from billing, feat-x\n") || strings.Contains(out, "elsewhere") {
		t.Fatalf("the project's queue: %q", out)
	}
	if _, out := c.do("GET", "/api/queue?format=json", nil, nil); strings.Count(out, `"queued_at": "2`) != 3 {
		t.Fatalf("the whole queue: %s", out)
	}
	if code, out := c.do("POST", "/api/todos/"+handles[1]+"/unqueue", url.Values{"task": {"feat-x"}}, nil); code != 200 {
		t.Fatalf("unqueue: %d %s", code, out)
	}
	code, out = c.do("POST", "/api/tasks/feat-y/todos", url.Values{"todo": {handles[0], strconv.FormatInt(theirs.ID, 10)}}, nil)
	if code != 200 || strings.Fields(out)[0] != handles[0] || strings.Fields(out)[1] != theirs.Handle {
		t.Fatalf("assign by handle and by id: %d %s", code, out)
	}
	if _, out := c.do("GET", "/api/queue?assigned=1", nil, nil); !strings.Contains(out, "add backoff — from billing, feat-x — in progress (task feat-y)") {
		t.Fatalf("in progress: %q", out)
	}
	if code, out := c.do("POST", "/api/tasks/feat-y/todos", url.Values{"todo": {"tffffffff"}}, nil); code != 404 {
		t.Fatalf("an unknown todo: %d %s", code, out)
	}
	if code, _ := c.do("POST", "/api/todos/"+handles[0]+"/queue", url.Values{"task": {"feat-x"}}, map[string]string{"Origin": "https://evil.example"}); code != 403 {
		t.Fatal("a cross-site write is refused")
	}
	if _, out := c.do("GET", "/api/context?task=feat-y", nil, nil); !strings.Contains(out, "Todos assigned to this task:") || !strings.Contains(out, theirs.Handle) {
		t.Fatalf("the worker's context: %s", out)
	}
	if code, _ := c.do("POST", "/api/todos/"+theirs.Handle+"/done", url.Values{"task": {worker.ID}}, nil); code != 200 {
		t.Fatal("the worker closes a todo from another project that it was given")
	}
	if code, out := c.do("POST", "/api/tasks/feat-y/close", url.Values{"reason": {"removed"}}, nil); code != 200 {
		t.Fatalf("close: %d %s", code, out)
	}
	if _, out := c.do("GET", "/api/queue?project=billing", nil, nil); !strings.Contains(out, "add backoff — from billing, feat-x — back from task feat-y") {
		t.Fatalf("back in the queue: %q", out)
	}
}

// A long first prompt becomes the task's brief, which iwork fetches from the
// server by id: no file is written, and the CLI makes the pointer the agent is
// started on.
func TestALongFirstPromptBecomesTheBrief(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	stub := filepath.Join(dir, "iwork")
	args := filepath.Join(dir, "args")
	script := "#!/bin/sh\nif [ \"$1\" = --complete-repos ]; then exit 0; fi\nprintf '%s\\n' \"$@\" > " + args + "\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s, c := newTestServer(t, ServeConfig{IworkBin: stub, AllowSpawn: true})
	long := "Look into the scraper: " + strings.Repeat("the API answered with an empty body; ", 12)
	if code, page := c.do("POST", "/new", url.Values{"branch": {"fix/x"}, "repo": {"api"}, "message": {long}, "brief": {"Linear IGLOO-9277"}}, nil); code != 200 {
		t.Fatalf("start: %d %s", code, page)
	}
	got := strings.Split(strings.TrimSpace(readFile(t, args)), "\n")
	if len(got) != 6 || got[0] != "--detach" || got[1] != "--brief-from" || got[3] != "fix/x" || strings.Contains(strings.Join(got, " "), "-m") {
		t.Fatalf("the agent is started on a brief reference, with no prompt of its own:\n%q", got)
	}
	brief, err := s.PendingBrief(context.Background(), got[2])
	if err != nil || !strings.HasPrefix(brief, strings.TrimSpace(long)) || !strings.Contains(brief, "Linear IGLOO-9277") {
		t.Errorf("the server holds the prompt and the brief it came with: %q, %v", brief, err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "iwork-brief-*")); len(left) != 0 {
		t.Errorf("no file is written for the brief: %v", left)
	}

	short := "Fix the typo in the README."
	c.do("POST", "/new", url.Values{"branch": {"fix/y"}, "repo": {"api"}, "message": {short}}, nil)
	if got := readFile(t, args); !strings.Contains(got, "-m\n"+short+"\n") || strings.Contains(got, "--brief-from") {
		t.Errorf("a short prompt with no brief is typed as it is:\n%s", got)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The task page's + adds repositories the way iwork add-repo does, for a task
// on this machine, from the operator only.
func TestAddingRepositoriesToATaskFromThePanel(t *testing.T) {
	dir := t.TempDir()
	stub := filepath.Join(dir, "iwork")
	args := filepath.Join(dir, "args")
	script := "#!/bin/sh\nif [ \"$1\" = --complete-repos ]; then printf 'api\\nweb\\nshared-lib\\n'; exit 0; fi\nprintf '%s\\n' \"$@\" > " + args + "\necho added\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s, c := newTestServer(t, ServeConfig{IworkBin: stub, AllowSpawn: true})
	ctx := context.Background()
	here, err := s.CreateTask(ctx, NewTask{Name: "feat-here", Branch: "feat/here", Path: filepath.Join(dir, "feat-here"), Repos: []TaskRepo{{Repo: "api", Branch: "feat/here"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, page := c.do("GET", "/t/"+here.ID, nil, nil); !strings.Contains(page, "/t/"+here.ID+"/repos/add") {
		t.Fatalf("a task on this machine offers + Add:\n%s", page)
	}
	if _, form := c.do("GET", "/t/"+here.ID+"/repos/add", nil, nil); !strings.Contains(form, `value="web"`) || !strings.Contains(form, `value="shared-lib"`) || strings.Contains(form, `value="api"`) {
		t.Fatalf("the picker offers the repositories the task does not have:\n%s", form)
	}
	rr := hxDo(t, c, "POST", "/t/"+here.ID+"/repos", url.Values{"repo": {"web"}, "repos": {"shared-lib web"}}, hx)
	if rr.code != 200 && rr.code != 204 {
		t.Fatalf("%d %s", rr.code, rr.body)
	}
	if got, _ := os.ReadFile(args); string(got) != "add-repo\nfeat-here\n-r\nweb\nshared-lib\n" {
		t.Fatalf("iwork add-repo with each repository once: %q", got)
	}

	elsewhere, _ := s.CreateTask(ctx, NewTask{Name: "feat-there", Branch: "feat/there"})
	if _, page := c.do("GET", "/t/"+elsewhere.ID, nil, nil); strings.Contains(page, "/repos/add") {
		t.Error("a task with no folder on this machine offers no + Add")
	}
	if rr = hxDo(t, c, "POST", "/t/"+elsewhere.ID+"/repos", url.Values{"repo": {"web"}}, hx); rr.code != 409 || !strings.Contains(rr.body, "another machine") {
		t.Errorf("refused for a task elsewhere: %d %s", rr.code, rr.body)
	}
	if rr = hxDo(t, c, "POST", "/t/"+here.ID+"/repos", url.Values{"repos": {"bad;name"}}, hx); rr.code != 409 || !strings.Contains(rr.body, "invalid repo name") {
		t.Errorf("a malformed name is refused: %d %s", rr.code, rr.body)
	}
	agent := c
	agent.session = "s-agent"
	if code, _ := agent.do("POST", "/t/"+here.ID+"/repos", url.Values{"repo": {"web"}}, hx); code != 403 {
		t.Errorf("not for an agent: %d", code)
	}
}
