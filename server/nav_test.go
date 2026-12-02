package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// clockAt moves the store's clock, so rows are written as if at that time.
func clockAt(s *Store, t time.Time) { s.now = func() time.Time { return t } }

// inOrder reports whether each of names appears in page after the one before.
func inOrder(page string, names ...string) bool {
	i := 0
	for _, n := range names {
		j := strings.Index(page[i:], n)
		if j < 0 {
			return false
		}
		i += j + len(n)
	}
	return true
}

func nm(name string) string { return `<span class="nm">` + name + `</span>` }

func waitingSession(t *testing.T, s *Store, id, taskID, projectID, role string) {
	t.Helper()
	if err := s.StartSession(context.Background(), NewSession{ID: id, Role: role, TaskID: taskID, ProjectID: projectID}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSessionState(context.Background(), id, "waiting"); err != nil {
		t.Fatal(err)
	}
}

func TestSidebarPutsWhatWaitsFirstThenActivity(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	now := time.Now().UTC()
	day := 24 * time.Hour

	clockAt(s, now.Add(-30*day))
	_, _ = s.CreateProject(ctx, "quiet-one", "")
	clockAt(s, now.Add(-20*day))
	waits, _ := s.CreateProject(ctx, "agent-waits", "")
	tw, _ := s.CreateTask(ctx, NewTask{Name: "t-waiting", ProjectID: waits.ID, Branch: "t-waiting"})
	waitingSession(t, s, "s-tw", tw.ID, "", "task")
	clockAt(s, now.Add(-10*day))
	decides, _ := s.CreateProject(ctx, "decides", "")
	if _, err := s.CreateTodo(ctx, Scope{ProjectID: decides.ID}, NewTodo{Text: "which plan names", Kind: "decide"}); err != nil {
		t.Fatal(err)
	}
	looseOld, _ := s.CreateTask(ctx, NewTask{Name: "loose-old", Branch: "loose-old"})
	clockAt(s, now.Add(-9*day))
	looseWaits, _ := s.CreateTask(ctx, NewTask{Name: "loose-waits", Branch: "loose-waits"})
	waitingSession(t, s, "s-lw", looseWaits.ID, "", "task")
	clockAt(s, now.Add(-5*time.Hour))
	_, _ = s.CreateProject(ctx, "middle", "")
	clockAt(s, now.Add(-3*time.Hour))
	_, _ = s.CreateProject(ctx, "recent", "")
	clockAt(s, now.Add(-time.Hour))
	_, _ = s.CreateTask(ctx, NewTask{Name: "t-fresh", ProjectID: waits.ID, Branch: "t-fresh"})
	_, _ = s.CreateTask(ctx, NewTask{Name: "loose-new", Branch: "loose-new"})
	clockAt(s, now)
	_ = looseOld

	code, nav := c.do("GET", "/nav?path=/", nil, nil)
	if code != 200 {
		t.Fatalf("/nav: %d", code)
	}
	if !inOrder(nav, nm("decides"), nm("agent-waits"), nm("recent"), nm("middle"), "1 quiet project", nm("quiet-one")) {
		t.Errorf("projects: waiting first, then by activity, quiet ones folded:\n%s", nav)
	}
	if !inOrder(nav, nm("agent-waits"), nm("t-waiting"), nm("t-fresh")) {
		t.Error("a project's tasks: the waiting one first")
	}
	if !inOrder(nav, "outside projects", nm("loose-waits"), nm("loose-new"), nm("loose-old")) {
		t.Error("tasks outside projects: waiting first, then by activity")
	}
	if !strings.Contains(nav, `title="3 waiting on you"`) {
		t.Error("Now's badge counts two agents waiting and one decision")
	}

	_, page := c.do("GET", "/t/t-fresh", nil, nil)
	if !strings.Contains(page, `id="side"`) || !strings.Contains(page, `class="si sub on" href="/t/`) || !strings.Contains(page, `data-p="`+waits.ID+`" data-cur`) {
		t.Error("a task's page marks it and its project in the sidebar")
	}
	if !strings.Contains(page, `class="sibs"`) || !inOrder(page, `class="sibs"`, "t-waiting", `class="sib on"`) {
		t.Error("a task's page shows its project's other tasks, itself marked")
	}
	if !strings.Contains(page, `id="next-waiting" href="/t/`+tw.ID+`"`) {
		t.Error("next waiting from a task that waits on nothing is the agent that waited longest")
	}
	if _, frag := c.do("GET", "/t/t-fresh", nil, map[string]string{"HX-Request": "true", "HX-Target": "main"}); strings.Contains(frag, "np-item") {
		t.Error("the live refresh of main renders no sidebar")
	}
}

func TestNextWaitingWalksEverythingWaiting(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	now := time.Now().UTC()
	p, _ := s.CreateProject(ctx, "billing", "")
	a, _ := s.CreateTask(ctx, NewTask{Name: "a", ProjectID: p.ID, Branch: "a"})
	b, _ := s.CreateTask(ctx, NewTask{Name: "b", Branch: "b"})
	clockAt(s, now.Add(-2*time.Hour))
	waitingSession(t, s, "sa", a.ID, "", "task")
	clockAt(s, now.Add(-time.Hour))
	waitingSession(t, s, "sb", b.ID, "", "task")
	clockAt(s, now)
	q, _ := s.CreateProject(ctx, "pricing", "")
	_, _ = s.CreateTodo(ctx, Scope{ProjectID: q.ID}, NewTodo{Text: "annual or monthly", Kind: "decide"})

	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	next := func(from string) string {
		res, err := noFollow.Get(c.base + "/next?from=" + from)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.Header.Get("Location")
	}
	if got := next("/"); got != "/t/"+a.ID {
		t.Fatalf("from Now: %s", got)
	}
	if got := next("/t/" + a.ID); got != "/t/"+b.ID {
		t.Fatalf("after the oldest: %s", got)
	}
	if got := next("/t/" + b.ID); got != "/p/"+q.ID {
		t.Fatalf("after the agents, the decisions: %s", got)
	}
	if got := next("/p/" + q.ID); got != "/t/"+a.ID {
		t.Fatalf("it wraps around: %s", got)
	}
}

func TestSwitcherFindsProjectsTasksPRsAndTodos(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	p, _ := s.CreateProject(ctx, "billing", "")
	task, _ := s.CreateTask(ctx, NewTask{Name: "feat-billing-export", ProjectID: p.ID, Branch: "feat-billing-export", Repos: []TaskRepo{{Repo: "api", Branch: "feat-billing-export"}}})
	closed, _ := s.CreateTask(ctx, NewTask{Name: "fix-billing-old", Branch: "fix-billing-old"})
	if err := s.CloseTask(ctx, closed.ID, "removed", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertPRs(ctx, []PullRequest{{Repo: "acme/api", Number: 4508, Title: "Export invoices", State: "open", HeadRef: "feat-billing-export", Checks: "success", Review: "review_required", CreatedAt: "2026-12-01T09:00:00Z"}}); err != nil {
		t.Fatal(err)
	}
	_, _ = s.LinkPRsByBranch(ctx)
	d, _ := s.CreateTodo(ctx, Scope{ProjectID: p.ID}, NewTodo{Text: "Retry the billing webhook"})

	get := func(q string) []switchItem {
		code, out := c.do("GET", "/api/switch?q="+q, nil, nil)
		if code != 200 {
			t.Fatalf("%s: %d %s", q, code, out)
		}
		var res struct{ Items []switchItem }
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatal(err)
		}
		return res.Items
	}
	kinds := func(items []switchItem) string {
		var ks []string
		for _, it := range items {
			ks = append(ks, it.Kind+":"+strings.Fields(it.Label)[0])
		}
		return strings.Join(ks, " ")
	}
	if got := kinds(get("billing")); got != "project:billing task:feat-billing-export task:fix-billing-old todo:"+d.Handle {
		t.Errorf("billing: %s", got)
	}
	items := get("api%234508")
	if kinds(items) != "pr:api#4508" || items[0].URL != "/t/"+task.ID || items[0].External {
		t.Errorf("a PR by number goes to the task linking it: %+v", items)
	}
	if got := get(d.Handle[:5]); len(got) == 0 || got[0].Kind != "todo" || !strings.Contains(got[0].URL, "/todos?project="+p.ID) {
		t.Errorf("a todo by its handle: %+v", got)
	}
	if got := kinds(get("")); got != "project:billing task:feat-billing-export" {
		t.Errorf("with nothing typed, the live projects and tasks: %s", got)
	}
}

func TestNowIsAnInbox(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	p, _ := s.CreateProject(ctx, "billing", "")
	task, _ := s.CreateTask(ctx, NewTask{Name: "feat-x", ProjectID: p.ID, Branch: "feat-x"})
	waitingSession(t, s, "s1", task.ID, "", "task")
	_, _ = s.CreateTask(ctx, NewTask{Name: "loose-task", Branch: "loose-task"})
	_, _ = s.CreateTodo(ctx, Scope{ProjectID: p.ID}, NewTodo{Text: "which plan names", Kind: "decide"})

	_, now := c.do("GET", "/", nil, nil)
	for _, want := range []string{`id="counters"`, `id="inbox"`, `id="active"`, `id="queue"`, `id="running"`, `id="feed"`, `id="pane-revised"`, `id="side"`} {
		if !strings.Contains(now, want) {
			t.Errorf("Now lacks %s", want)
		}
	}
	for _, gone := range []string{"Tasks outside any project", `class="grid projects"`, "Needs you", "PRs needing attention"} {
		if strings.Contains(now, gone) {
			t.Errorf("Now still has %q", gone)
		}
	}
	inbox := now[strings.Index(now, `id="inbox"`):strings.Index(now, `id="active"`)]
	if !inOrder(inbox, `class="ib-row k-agent"`, ">feat-x<", `class="ib-row k-decide"`, "1 decision waiting for you") {
		t.Error("the inbox holds the waiting agent, then the one line of decisions")
	}
	active := now[strings.Index(now, `id="active"`):strings.Index(now, `id="queue"`)]
	if !inOrder(active, "<b>billing</b>", ">project<", "<b>loose-task</b>", ">task<") {
		t.Error("Active work has projects and tasks outside projects, waiting first")
	}
}

// backgroundSession is a session whose transcript started subagents, each
// running (written just now), done (its notice is in the parent) or stale
// (silent for twelve minutes, no notice).
func backgroundSession(t *testing.T, s *Store, claude, id, taskID, state string, subs map[string]string) {
	t.Helper()
	now := time.Now()
	parent := filepath.Join(claude, id, "sess.jsonl")
	dir := filepath.Join(claude, id, "sess", "subagents")
	body := turnLine(stamp(now.Add(-20*time.Minute)), "go") + replyLine(stamp(now.Add(-time.Minute)), "Started them", "claude-opus-5-5", 1, 0, 10)
	for sub, how := range subs {
		mod := map[string]time.Time{"running": now.Add(-20 * time.Second), "done": now.Add(-3 * time.Minute), "stale": now.Add(-12 * time.Minute)}[how]
		line := `{"isSidechain":true,"type":"user","timestamp":"` + stamp(now.Add(-15*time.Minute)) + `","message":{"role":"user","content":"the prompt"}}` + "\n"
		writeFiles(t, dir, map[string]string{"agent-" + sub + ".jsonl": line + replyLine(stamp(mod), "work", "claude-sonnet-5-5", 1, 0, 10)})
		if err := os.Chtimes(filepath.Join(dir, "agent-"+sub+".jsonl"), mod, mod); err != nil {
			t.Fatal(err)
		}
		if how == "done" {
			body += noticeLine(t, stamp(now.Add(-2*time.Minute)), sub, "completed")
		}
	}
	writeFiles(t, filepath.Dir(parent), map[string]string{"sess.jsonl": body})
	if err := s.StartSession(context.Background(), NewSession{ID: id, Role: "task", TaskID: taskID, Transcript: parent}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSessionState(context.Background(), id, state); err != nil {
		t.Fatal(err)
	}
}

func TestBackgroundWorkIsNotWaitingOnYou(t *testing.T) {
	ctx := context.Background()
	claude := t.TempDir()
	s, c := newTestServer(t, ServeConfig{ClaudeDir: claude})
	p, _ := s.CreateProject(ctx, "billing", "")
	task := func(name string) string {
		x, _ := s.CreateTask(ctx, NewTask{Name: name, ProjectID: p.ID, Branch: name})
		return x.ID
	}
	backgroundSession(t, s, claude, "bg", task("runs-agents"), "waiting", map[string]string{"r1": "running", "r2": "running", "d1": "done"})
	backgroundSession(t, s, claude, "fin", task("agents-finished"), "waiting", map[string]string{"d2": "done"})
	backgroundSession(t, s, claude, "busy", task("still-working"), "working", map[string]string{"r3": "running"})
	backgroundSession(t, s, claude, "quiet", task("agent-went-quiet"), "waiting", map[string]string{"s1": "stale"})

	_, out := c.do("GET", "/api/sessions?format=json", nil, nil)
	var res struct {
		Agents []struct {
			Session    string  `json:"session"`
			State      string  `json:"state"`
			Effective  string  `json:"effective_state"`
			Background *string `json:"background"`
		}
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, a := range res.Agents {
		got[a.Session] = a.State + "/" + a.Effective
		if a.Session == "bg" && (a.Background == nil || !strings.HasPrefix(*a.Background, "2 subagents · ")) {
			t.Errorf("what runs in the background: %v", a.Background)
		}
	}
	want := map[string]string{"bg": "waiting/background", "fin": "waiting/waiting", "busy": "working/working", "quiet": "waiting/waiting"}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s: %s, want %s", id, got[id], w)
		}
	}

	_, now := c.do("GET", "/", nil, nil)
	inbox := now[strings.Index(now, `id="inbox"`):strings.Index(now, `id="active"`)]
	if strings.Contains(inbox, "runs-agents") || !strings.Contains(inbox, "agents-finished") || !strings.Contains(inbox, "agent-went-quiet") {
		t.Error("only the sessions with nothing running in the background wait on you")
	}
	running := now[strings.Index(now, `id="running"`):strings.Index(now, `id="feed"`)]
	if !inOrder(running, "runs-agents", `class="badge background"`) && !inOrder(running, `class="badge background"`, "runs-agents") {
		t.Error("a session with background work is under Running, with its own badge")
	}
	if !strings.Contains(running, "2 subagents · ") {
		t.Error("Running says what runs in the background")
	}
	if _, nav := c.do("GET", "/nav?path=/", nil, nil); !strings.Contains(nav, `title="2 waiting on you"`) {
		t.Error("the sidebar does not count background work as waiting")
	}
}
