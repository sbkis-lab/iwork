package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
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
	if !strings.Contains(page, `id="next-waiting" href="/t/`+looseWaits.ID+`"`) {
		t.Error("next waiting from a task that waits on nothing is the agent that began to wait last")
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
	if got := next("/"); got != "/t/"+b.ID {
		t.Fatalf("from Now: %s", got)
	}
	if got := next("/t/" + b.ID); got != "/t/"+a.ID {
		t.Fatalf("after the newest: %s", got)
	}
	if got := next("/t/" + a.ID); got != "/p/"+q.ID {
		t.Fatalf("after the agents, the decisions: %s", got)
	}
	if got := next("/p/" + q.ID); got != "/t/"+b.ID {
		t.Fatalf("it wraps around: %s", got)
	}
}

// A question left for days stays below a new one, also when its agent has had
// turns since that asked nothing new.
func TestTheInboxPutsTheNewestQuestionFirst(t *testing.T) {
	ctx := context.Background()
	r := newAttnRig(t, true)
	now := time.Now().UTC()
	ask := func(task, session, text string, ago time.Duration) {
		t.Helper()
		clockAt(r.store, now.Add(-ago))
		if _, _, err := r.store.AddQuestion(ctx, session, text, "", "agent", session+"#1"); err != nil {
			t.Fatal(err)
		}
	}
	for _, x := range []string{"old", "new", "both"} {
		r.task("t-"+x, "s-"+x, "claude", r.transcript(r.claudeDir, x+".jsonl", cUser("go", tsAt(1)), cAssistant("Asked.", tsAt(2))), "waiting")
	}
	ask("t-old", "s-old", "Left for later?", 72*time.Hour)
	ask("t-both", "s-both", "Also left for later?", 72*time.Hour)
	ask("t-new", "s-new", "Quick one?", 2*time.Hour)
	ask("t-both", "s-both", "Asked just now?", time.Hour)
	clockAt(r.store, now.Add(-time.Minute))
	if err := r.store.SetSessionState(ctx, "s-old", "waiting"); err != nil {
		t.Fatal(err)
	}
	clockAt(r.store, now)
	_, page := r.c.do("GET", "/", nil, nil)
	inbox := page[strings.Index(page, `id="inbox"`):strings.Index(page, `id="active"`)]
	if !inOrder(inbox, "newest first", ">t-both<", ">t-new<", ">t-old<") {
		t.Errorf("the inbox:\n%s", inbox)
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
	if !inOrder(inbox, `data-g="question"`, `Questions <span class="count">1</span>`, `class="ib-row k-agent"`, `data-g="decide"`, `Decisions <span class="count">`) {
		t.Error("the inbox is grouped by kind, each group labelled with its count")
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

func TestReviewsWaitingShowOnNowThePRsPageAndThroughTheAPI(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	clockAt(s, time.Now().UTC())
	if code, out := c.do("GET", "/api/prs?review=1", nil, nil); code != 409 || !strings.Contains(out, "does not know which GitHub account") {
		t.Fatalf("before a sync has learned the account: %d %s", code, out)
	}
	now := time.Now().UTC()
	ts := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
	pr := func(n int, author, checks string, created time.Duration, rs ...PRReviewer) PullRequest {
		return PullRequest{Repo: "acme/api", Number: n, Title: "PR number " + strconv.Itoa(n), URL: "https://github.com/acme/api/pull/" + strconv.Itoa(n),
			Author: author, State: "open", Checks: checks, Review: "none", CreatedAt: ts(created), UpdatedAt: ts(created), Reviewers: rs}
	}
	if _, err := s.UpsertPRs(ctx, []PullRequest{
		pr(1, "someone", "failure", 96*time.Hour, PRReviewer{Login: "me", Requested: true, RequestedAt: ts(72 * time.Hour)}),
		pr(2, "someone", "success", 30*time.Hour, PRReviewer{Login: "me", Requested: true, RequestedAt: ts(5 * time.Hour)}, PRReviewer{Login: "bob", Requested: true}),
		pr(3, "me", "failure", 10*time.Hour),
		pr(4, "someone", "success", 50*time.Hour, PRReviewer{Login: "me", State: "approved", ReviewedAt: ts(20 * time.Hour)}),
		pr(5, "bob", "success", 50*time.Hour, PRReviewer{Login: "bob", Requested: true}),
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetToolAccount(ctx, "gh", "me"); err != nil {
		t.Fatal(err)
	}
	task, _ := s.CreateTask(ctx, NewTask{Name: "feat-x", Branch: "feat-x"})
	if _, err := s.LinkPR(ctx, task.ID, PRRef{"acme/api", 2}, "agent"); err != nil {
		t.Fatal(err)
	}

	code, out := c.do("GET", "/api/prs?review=1", nil, nil)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != 200 || len(lines) != 2 || !strings.HasPrefix(lines[0], "acme/api#1  PR number 1  by someone  requested ") || !strings.Contains(lines[0], "  checks failing  https://github.com/acme/api/pull/1") ||
		!strings.HasPrefix(lines[1], "acme/api#2  ") || !strings.Contains(lines[1], "checks pass") {
		t.Fatalf("what waits for me, asked longest ago first: %d %q", code, out)
	}
	_, js := c.do("GET", "/api/prs?review=1&format=json", nil, map[string]string{"Accept": "application/json"})
	var got struct {
		Account string        `json:"account"`
		PRs     []PullRequest `json:"prs"`
	}
	if err := json.Unmarshal([]byte(js), &got); err != nil || got.Account != "me" || len(got.PRs) != 2 || !got.PRs[0].WaitingForYou || got.PRs[0].Reviewers[0].Login != "me" {
		t.Fatalf("json: %v %s", err, js)
	}
	if _, all := c.do("GET", "/api/prs", nil, nil); !strings.Contains(all, "acme/api#2  open, checks pass, waiting for your review") {
		t.Fatalf("the plain list says which wait: %s", all)
	}

	_, now2 := c.do("GET", "/", nil, nil)
	inbox := now2[strings.Index(now2, `id="inbox"`):strings.Index(now2, `id="active"`)]
	if !inOrder(inbox, "checks failing", "api#3", "review requested", "api#2", "feat-x", "review requested", "api#1") {
		t.Errorf("each PR waiting for the review is an inbox row, the newest request first, after checks failing, which come first:\n%s", inbox)
	}
	if strings.Count(inbox, "k-pr") != 3 || strings.Contains(inbox, "api#5") {
		t.Errorf("someone else's PRs are not nagged about:\n%s", inbox)
	}
	if !strings.Contains(now2, "<b>3</b> PRs need attention") {
		t.Errorf("the counter counts them")
	}
	if !strings.Contains(now2, `<span class="yr">your review</span>`) {
		t.Errorf("a PR chip of a waiting PR says so")
	}

	_, page := c.do("GET", "/prs", nil, nil)
	if !inOrder(page, "Waiting for your review", "api#2", "api#1", "Reviewed by you", "api#4", "you: approved", "Your open PRs", "api#3") {
		t.Errorf("the PRs page, newest first:\n%s", page)
	}
	if !strings.Contains(page, `<time class="pr-time" title="last activity on GitHub: `) || !strings.Contains(page, ">30h</time>") {
		t.Errorf("each PR says when it last moved on GitHub")
	}
	if _, err := s.UpsertPRs(ctx, []PullRequest{pr(6, "someone", "success", 10*24*time.Hour, PRReviewer{Login: "me", Requested: true})}); err != nil {
		t.Fatal(err)
	}
	if _, page = c.do("GET", "/prs", nil, nil); !inOrder(page, "id=\"reviews\"", "api#2", "api#1", "1 older · show", "api#6") || !strings.Contains(page, "show 1 older needing you") {
		t.Errorf("a PR opened more than a week ago waits behind a line that shows it in place:\n%s", page)
	}
	if _, now3 := c.do("GET", "/", nil, nil); !strings.Contains(now3, "+1 older") || !strings.Contains(now3, "<b>3</b> PRs need attention") {
		t.Errorf("Now's counter does not count it, and says one is left out")
	}
	if _, page = c.do("GET", "/prs?all=1", nil, nil); !inOrder(page, "Waiting for your review", "api#2", "api#1", "api#6") {
		t.Errorf("all shows it, still newest first:\n%s", page)
	}
}

func TestProposalsAreInboxRowsThatOpenTheirConversation(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	base := time.Now().UTC()
	older, _ := s.CreateThread(ctx, "an export error")
	newer, _ := s.CreateThread(ctx, "a project idea")
	elsewhere, _ := s.CreateThread(ctx, "on another machine")
	if _, err := s.db.Exec(`UPDATE assistant_threads SET server_id = NULL WHERE id = ?`, elsewhere.ID); err != nil {
		t.Fatal(err)
	}
	clockAt(s, base.Add(-3*time.Hour))
	task, err := s.AddAction(ctx, older.ID, AssistantAction{Kind: "task", Task: &ProposedTask{Branch: "investigate/export", Repos: []string{"api"}, Message: "Why does the export fail?\nSee Sentry."}})
	if err != nil {
		t.Fatal(err)
	}
	clockAt(s, base.Add(-time.Hour))
	proj, _ := s.AddAction(ctx, newer.ID, AssistantAction{Kind: "project", Project: &ProposedProject{Name: "exports", Goal: "Exports that work"}})
	clockAt(s, base.Add(-5*time.Hour))
	_, _ = s.AddAction(ctx, elsewhere.ID, AssistantAction{Kind: "project", Project: &ProposedProject{Name: "theirs"}})
	done, _ := s.AddAction(ctx, older.ID, AssistantAction{Kind: "project", Project: &ProposedProject{Name: "decided"}})
	_ = s.DecideAction(ctx, done.ID, "discarded", "")
	clockAt(s, base)

	b, err := NewServer(s, ServeConfig{}).board(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Proposals) != 2 || b.NeedsYou() != 2 {
		t.Fatalf("this machine's pending proposals wait on the operator, and count in Now's badge: %d, %d", len(b.Proposals), b.NeedsYou())
	}

	_, now := c.do("GET", "/", nil, nil)
	inbox := now[strings.Index(now, `id="inbox"`):strings.Index(now, `id="active"`)]
	tid, pid := strconv.FormatInt(task.ID, 10), strconv.FormatInt(proj.ID, 10)
	if !inOrder(inbox, `class="ib-row k-proposal"`, ">proposal<", ">exports<", "Exports that work", `class="ib-row k-proposal"`, ">investigate/export<", "Why does the export fail?") {
		t.Errorf("a proposal is an inbox row, the newest first, titled by its branch or project:\n%s", inbox)
	}
	for _, want := range []string{`data-thread="` + older.ID + `" data-act="` + tid + `"`, `data-thread="` + newer.ID + `" data-act="` + pid + `"`, `href="/?thread=` + older.ID + `&amp;act=` + tid + `"`} {
		if !strings.Contains(inbox, want) {
			t.Errorf("a row opens the drawer on its conversation with the proposal expanded: lacks %s in %s", want, inbox)
		}
	}
	if strings.Contains(inbox, "theirs") || strings.Contains(inbox, "decided") {
		t.Errorf("only pending proposals of this machine:\n%s", inbox)
	}
	if !strings.Contains(now, `data-f="proposal"`) || !strings.Contains(now, "<b>2</b> proposals to start") {
		t.Errorf("the counters count them")
	}

	_ = s.DecideAction(ctx, task.ID, "discarded", "")
	_ = s.DecideAction(ctx, proj.ID, "started", "")
	_, now = c.do("GET", "/", nil, nil)
	if strings.Contains(now, "k-proposal") || strings.Contains(now, "proposals to start") {
		t.Errorf("a decided proposal leaves the inbox")
	}
}
