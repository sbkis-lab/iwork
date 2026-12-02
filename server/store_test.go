package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestTaskLifecycle(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	p, err := s.CreateProject(ctx, "billing", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateProject(ctx, "BILLING", ""); !errors.Is(err, ErrExists) {
		t.Fatalf("project names are case-insensitive: %v", err)
	}
	task, err := s.CreateTask(ctx, NewTask{Name: "feat-x", ProjectID: p.ID, Branch: "feat/x", Repos: []TaskRepo{{Repo: "api", Branch: "feat/x"}}, Path: "/tmp/feat-x"})
	if err != nil {
		t.Fatal(err)
	}
	if task.CreatedOn != s.Self || task.Location == nil || task.Location.ServerID != s.Self || len(task.Repos) != 1 {
		t.Fatalf("a new task records its server and folder: %+v", task)
	}
	if _, err := s.CreateTask(ctx, NewTask{Name: "feat-x", Branch: "feat/x"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("one live task per name across every machine: %v", err)
	}
	for _, ref := range []string{task.ID, task.Name, task.ID[:8]} {
		if got, err := s.ResolveTask(ctx, ref); err != nil || got.ID != task.ID {
			t.Errorf("resolve %q: %v", ref, err)
		}
	}
	stacked, err := s.CreateTask(ctx, NewTask{Name: "feat-y", ProjectID: p.ID, Branch: "feat/y", BaseTaskID: task.ID})
	if err != nil || stacked.Base() != "feat-x" {
		t.Fatalf("stacked on a task: %+v %v", stacked, err)
	}
	if err := s.AddRepos(ctx, task.ID, []TaskRepo{{Repo: "web", Branch: "feat/other"}}, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveRepos(ctx, task.ID, []string{"api"}, ""); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Task(ctx, task.ID)
	if len(got.Repos) != 1 || got.Repos[0].Repo != "web" || got.Repos[0].Branch != "feat/other" {
		t.Fatalf("repos: %+v", got.Repos)
	}
	if err := s.DetachTask(ctx, task.ID, ""); err != nil {
		t.Fatal(err)
	}
	other, _ := s.CreateProject(ctx, "other", "")
	if err := s.AttachTask(ctx, task.ID, other.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.AttachTask(ctx, task.ID, p.ID, ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("a task belongs to one project: %v", err)
	}
	if err := s.CloseTask(ctx, task.ID, "culled", ""); err != nil {
		t.Fatal(err)
	}
	closed, _ := s.Task(ctx, task.ID)
	if closed.Status != "closed" || closed.Location != nil {
		t.Fatalf("closing ends its location: %+v", closed)
	}
	again, err := s.CreateTask(ctx, NewTask{Name: "feat-x", Branch: "feat/x"})
	if err != nil || again.ID == task.ID {
		t.Fatalf("a closed task's name can be used again, as a new task: %v", err)
	}
	if got, _ := s.ResolveTask(ctx, "feat-x"); got.ID != again.ID {
		t.Fatal("a name resolves to the live task")
	}
	events, _ := s.TaskEvents(ctx, task.ID, "")
	var names []string
	for _, e := range events {
		names = append(names, e.Event)
	}
	if strings.Join(names, ",") != "created,repo_added,repo_removed,detached,attached,closed" {
		t.Fatalf("history: %v", names)
	}
}

func TestMemoryBelongsToTasksAndProjects(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	loose, _ := s.CreateTask(ctx, NewTask{Name: "fix-alone", Branch: "fix/alone"})
	sc := Scope{TaskID: loose.ID}
	if _, err := s.AppendLog(ctx, sc, "decision", "decided\nbefore joining"); err != nil {
		t.Fatal(err)
	}
	todo, err := s.AddTodo(ctx, sc, "follow up")
	if err != nil || !handleRe.MatchString(todo.Handle) || len(todo.Handle) != 9 {
		t.Fatalf("todo: %+v %v", todo, err)
	}
	if _, err := s.PutDoc(ctx, sc, "report.md", "", []byte("found it")); err != nil {
		t.Fatal(err)
	}
	if d, _ := s.Doc(ctx, sc, "report.md"); d.Kind != "report" {
		t.Fatalf("report.md in a task is a report: %q", d.Kind)
	}
	p, _ := s.CreateProject(ctx, "billing", "")
	if err := s.AttachTask(ctx, loose.ID, p.ID, ""); err != nil {
		t.Fatal(err)
	}
	es, _ := s.Log(ctx, LogFilter{ProjectID: p.ID})
	if len(es) != 1 || es[0].Text != "decided before joining" {
		t.Fatalf("what a task recorded comes with it into the project, on one line: %+v", es)
	}
	if ts, _ := s.Todos(ctx, TodoFilter{ProjectID: p.ID, Status: "open"}); len(ts) != 1 {
		t.Fatalf("its todos too: %+v", ts)
	}
	if d, err := s.Doc(ctx, Scope{ProjectID: p.ID, TaskID: loose.ID}, "report.md"); err != nil || d.FullPath() != "tasks/fix-alone/report.md" {
		t.Fatalf("its documents too: %+v %v", d, err)
	}

	psc := Scope{ProjectID: p.ID}
	a, _ := s.AddTodo(ctx, psc, "one")
	if _, err := s.db.Exec(`UPDATE todos SET handle = 't1234abcd' WHERE id = ?`, a.ID); err != nil {
		t.Fatal(err)
	}
	b, _ := s.AddTodo(ctx, psc, "two")
	if _, err := s.db.Exec(`UPDATE todos SET handle = 't1234abce' WHERE id = ?`, b.ID); err != nil {
		t.Fatal(err)
	}
	var amb *AmbiguousError
	if _, err := s.SetTodoStatus(ctx, psc, "t1234abc", "done", 0); !errors.As(err, &amb) || len(amb.Todos) != 2 {
		t.Fatalf("a prefix matching two needs --nth: %v", err)
	}
	if got, err := s.SetTodoStatus(ctx, psc, "t1234abc", "done", 2); err != nil || got.Handle != "t1234abce" || got.Status != "done" {
		t.Fatalf("--nth 2: %+v %v", got, err)
	}
	if _, err := s.SetTodoStatus(ctx, psc, "t1234abcd", "dropped", 1); err == nil {
		t.Fatal("--nth on a unique id refuses")
	}
	sup, _ := s.AddTodo(ctx, psc, "Supersedes t1234abcd: the better way")
	if sup.Supersedes != "t1234abcd" {
		t.Fatalf("supersedes is a link: %+v", sup)
	}
}

func TestDocumentsKeepTheirHistory(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	p, _ := s.CreateProject(ctx, "billing", "")
	sc := Scope{ProjectID: p.ID}
	if g := s.ProjectGoal(ctx, p.ID); g != "One line on what this project is for — replace this." {
		t.Fatalf("goal: %q", g)
	}
	for _, body := range []string{"v1", "v2", "v2"} {
		if _, err := s.PutDoc(ctx, sc, "notes/plan.md", "", []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	d, _ := s.Doc(ctx, sc, "notes/plan.md")
	if revs, _ := s.Revisions(ctx, d.ID); len(revs) != 1 {
		t.Fatalf("one earlier version, an unchanged write adds none: %d", len(revs))
	}
	if err := s.DeleteDoc(ctx, sc, "notes/plan.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Doc(ctx, sc, "notes/plan.md"); !errors.Is(err, ErrNotFound) {
		t.Fatal("a deleted document is gone from view")
	}
	if revs, _ := s.Revisions(ctx, d.ID); len(revs) != 2 {
		t.Fatalf("and its last body is kept: %d", len(revs))
	}
	if _, err := s.PutDoc(ctx, sc, "notes/plan.md", "", []byte("v3")); err != nil {
		t.Fatalf("its path can be used again: %v", err)
	}
	for _, bad := range []string{"../x", "/abs", "a//b", "a/./b"} {
		if _, err := s.PutDoc(ctx, sc, bad, "", []byte("x")); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q must be refused", bad)
		}
	}
}

func TestSessionsAndWhoIsLive(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	p, _ := s.CreateProject(ctx, "billing", "")
	task, _ := s.CreateTask(ctx, NewTask{Name: "feat-x", ProjectID: p.ID, Branch: "feat/x"})
	if err := s.StartSession(ctx, NewSession{ID: "s1", Role: "task", TaskID: task.ID, PID: os.Getpid(), Pane: "%3"}); err != nil {
		t.Fatal(err)
	}
	if err := s.StartSession(ctx, NewSession{ID: "m1", Role: "master", ProjectID: p.ID}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSessionState(ctx, "s1", "waiting"); err != nil {
		t.Fatal(err)
	}
	live, _ := s.LiveSessions(ctx, SessionFilter{ProjectID: p.ID})
	if len(live) != 2 || live[0].Role != "master" || live[1].State != "waiting" || live[1].ProjectID != p.ID {
		t.Fatalf("live: %+v", live)
	}
	if err := s.EndSession(ctx, "s1", "prompt_input_exit"); err != nil {
		t.Fatal(err)
	}
	if err := s.StartSession(ctx, NewSession{ID: "s1", Role: "task", TaskID: task.ID, PID: 999999999}); err != nil {
		t.Fatal(err)
	}
	live, _ = s.LiveSessions(ctx, SessionFilter{TaskID: task.ID})
	if len(live) != 0 {
		t.Fatalf("a resumed session whose process is gone is not live: %+v", live)
	}
	if n, _ := s.Reap(ctx); n != 1 {
		t.Fatalf("the reaper ends it for every machine to see: %d", n)
	}

	// A session another machine reported, on a machine that has gone quiet.
	if _, err := s.db.Exec(`INSERT INTO servers(id, name, hostname, os_user, platform, version, schema_version, created_at, last_seen_at)
		VALUES('other', 'Desktop', 'desk', 'u', 'linux/amd64', 'dev', 1, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO sessions(id, role, task_id, project_id, server_id, pid, started_at, state_at) VALUES('far', 'task', ?, ?, 'other', 1, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`, task.ID, p.ID); err != nil {
		t.Fatal(err)
	}
	live, _ = s.LiveSessions(ctx, SessionFilter{TaskID: task.ID})
	if len(live) != 1 || !live[0].Unknown || live[0].ServerName != "Desktop" {
		t.Fatalf("another machine's session is listed on its word, marked unknown when it stops reporting: %+v", live)
	}
}

func TestContextAndSearch(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	p, _ := s.CreateProject(ctx, "billing", "")
	x, _ := s.CreateTask(ctx, NewTask{Name: "feat-x", ProjectID: p.ID, Branch: "feat/x", Repos: []TaskRepo{{Repo: "api", Branch: "feat/x"}}, Path: "/tmp/x"})
	y, _ := s.CreateTask(ctx, NewTask{Name: "feat-y", ProjectID: p.ID, Branch: "feat/y", BaseTaskID: x.ID})
	_, _ = s.PutDoc(ctx, Scope{ProjectID: p.ID, TaskID: x.ID}, "BRIEF.md", "", []byte("Make Hvítibjörn's trial start at approval."))
	_, _ = s.AppendLog(ctx, Scope{ProjectID: p.ID, TaskID: x.ID}, "decision", "trial starts at approval")
	_, _ = s.AppendLog(ctx, Scope{ProjectID: p.ID, TaskID: y.ID}, "decision", "sibling's cursor pagination")
	_, _ = s.AddTodo(ctx, Scope{ProjectID: p.ID, TaskID: y.ID}, "retries need backoff")
	_, _ = s.PutDoc(ctx, Scope{ProjectID: p.ID}, "notes/master-handoff-2026-12-01-0900.md", "", []byte("older"))
	_, _ = s.PutDoc(ctx, Scope{ProjectID: p.ID}, "notes/master-handoff-2026-12-02-0900.md", "", []byte("newer"))

	text, err := s.TaskContext(ctx, x.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Task: feat-x  (id " + x.ID + ")", "Make Hvítibjörn's trial start at approval.", "decision: trial starts at approval",
		"Project: billing", "Other tasks (live):\n  feat-y  ", "stacked on feat-x", "retries need backoff — from feat-y",
		"Latest handoff: notes/master-handoff-2026-12-02-0900.md"} {
		if !strings.Contains(text, want) {
			t.Errorf("task context lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Other tasks (live):\n  feat-x") {
		t.Error("a task is not its own sibling")
	}

	hits, err := s.Search(ctx, "hvitibjorn", SearchFilter{ProjectID: p.ID})
	if err != nil || len(hits) != 1 || hits[0].Source != "doc" || hits[0].TaskName != "feat-x" {
		t.Fatalf("accent-insensitive search finds the brief: %+v %v", hits, err)
	}
	if hits, _ := s.Search(ctx, "pagin", SearchFilter{ProjectID: p.ID}); len(hits) != 1 || hits[0].Source != "log" {
		t.Fatalf("the last word matches as a prefix: %+v", hits)
	}
	if hits, _ := s.Search(ctx, "backoff", SearchFilter{TaskID: x.ID}); len(hits) != 0 {
		t.Fatalf("a task-scoped search sees only that task: %+v", hits)
	}
	if hits, _ := s.Search(ctx, `"quoted" OR (weird*`, SearchFilter{}); hits == nil {
		_ = hits // punctuation is words, not syntax: no error
	}
	if _, err := s.Search(ctx, `"quoted" OR (weird*`, SearchFilter{}); err != nil {
		t.Fatalf("punctuation must not break the query: %v", err)
	}
}

func TestTemplatesRenderForTheTask(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	p, _ := s.CreateProject(ctx, "billing", "")
	task, _ := s.CreateTask(ctx, NewTask{Name: "feat-x", ProjectID: p.ID, Branch: "feat/x", Repos: []TaskRepo{{Repo: "api", Branch: "feat/x"}}})
	out, err := s.Render(ctx, "task-context", &task, &p)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# Task: feat-x", task.ID, p.ID, "- `api` on `feat/x`", "iwork context"} {
		if !strings.Contains(out, want) {
			t.Errorf("task-context lacks %q", want)
		}
	}
	if err := s.SetTemplate(ctx, "task-context", "", "{{.Task.Name broken", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a template that does not parse is refused: %v", err)
	}
	_ = s.SetTemplate(ctx, "task-context", "", "server-wide {{.Task.Name}}", "")
	_ = s.SetTemplate(ctx, "task-context", p.ID, "for billing {{.Task.Name}}", "")
	if out, _ := s.Render(ctx, "task-context", &task, &p); out != "for billing feat-x" {
		t.Fatalf("a project's own template wins: %q", out)
	}
	loose, _ := s.CreateTask(ctx, NewTask{Name: "fix-y", Branch: "fix/y"})
	if out, _ := s.Render(ctx, "task-context", &loose, nil); out != "server-wide fix-y" {
		t.Fatalf("elsewhere the server-wide one: %q", out)
	}
	_ = s.ResetTemplate(ctx, "task-context", "")
	if _, src, _ := s.Template(ctx, "task-context", ""); src != "default" {
		t.Fatalf("reset goes back to the built-in one: %s", src)
	}
	for _, n := range TemplateNames {
		if _, err := s.Render(ctx, n, &task, &p); err != nil {
			t.Errorf("default %s does not render: %v", n, err)
		}
	}
}

func TestMachineIdentity(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := OpenStore(filepath.Join(dir, "iwork.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	first, err := s.Register(ctx, filepath.Join(dir, "state"), "http://127.0.0.1:1")
	if err != nil || !first.Self || first.Name == "" || first.Platform == "" {
		t.Fatalf("register: %+v %v", first, err)
	}
	again, _ := s.Register(ctx, filepath.Join(dir, "state"), "")
	if again.ID != first.ID {
		t.Fatal("the identity file keeps the id")
	}
	lost, _ := s.Register(ctx, filepath.Join(dir, "elsewhere"), "")
	if fingerprint() != "" && lost.ID != first.ID {
		t.Fatal("with the identity file lost, the hardware fingerprint reclaims the machine's row")
	}
	if err := s.RenameServer(ctx, first.ID, "the old laptop"); err != nil {
		t.Fatal(err)
	}
	if si, _ := s.Server(ctx, first.ID); si.Name != "the old laptop" {
		t.Fatalf("renamed: %+v", si)
	}
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	if si, _ := s.Server(ctx, first.ID); !si.Online {
		t.Fatal("this machine is always online to itself")
	}
}

func TestASessionWhosePidWasReusedIsNotLive(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	task, err := s.CreateTask(ctx, NewTask{Name: "feat-x", Branch: "feat/x"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StartSession(ctx, NewSession{ID: "s1", Role: "task", TaskID: task.ID, PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	if live, _ := s.LiveSessions(ctx, SessionFilter{TaskID: task.ID}); len(live) != 1 {
		t.Fatalf("a session whose agent is running is live: %+v", live)
	}
	start, ok := processStart(os.Getpid())
	if !ok {
		t.Skip("no process start times on this platform")
	}
	if time.Since(start) < 0 || time.Since(start) > time.Hour {
		t.Fatalf("this test's own start time is off: %v", start)
	}
	// As if the session went quiet before this process existed: the pid is now
	// someone else's.
	before := start.Add(-time.Hour).UTC().Format(time.RFC3339)
	if _, err := s.db.Exec(`UPDATE sessions SET state_at = ? WHERE id = 's1'`, before); err != nil {
		t.Fatal(err)
	}
	if live, _ := s.LiveSessions(ctx, SessionFilter{TaskID: task.ID}); len(live) != 0 {
		t.Fatalf("a reused pid keeps the session live: %+v", live)
	}
	if n, err := s.Reap(ctx); err != nil || n != 1 {
		t.Fatalf("reap ends it: %d %v", n, err)
	}
}

func TestDeleteProjectKeepsWhatItsTasksWroteInAnotherProject(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	first, _ := s.CreateProject(ctx, "first", "")
	second, _ := s.CreateProject(ctx, "second", "")
	task, err := s.CreateTask(ctx, NewTask{Name: "feat-x", ProjectID: first.ID, Branch: "feat/x"})
	if err != nil {
		t.Fatal(err)
	}
	sc := Scope{ProjectID: first.ID, TaskID: task.ID}
	if _, err := s.AppendLog(ctx, sc, "decision", "made in first"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddTodo(ctx, sc, "left in first"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutDoc(ctx, sc, "plan.md", "", []byte("plan")); err != nil {
		t.Fatal(err)
	}
	if err := s.DetachTask(ctx, task.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.AttachTask(ctx, task.ID, second.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteProject(ctx, second.ID); err != nil {
		t.Fatalf("deleting the project the task moved to: %v", err)
	}
	if _, err := s.Task(ctx, task.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the task goes with its project: %v", err)
	}
	if _, err := s.Project(ctx, first.ID); err != nil {
		t.Fatalf("the earlier project stays: %v", err)
	}
	log, err := s.Log(ctx, LogFilter{ProjectID: first.ID})
	if err != nil || len(log) != 1 || log[0].Text != "made in first" || log[0].TaskID != "" {
		t.Fatalf("the earlier project keeps its decision, unattributed: %+v %v", log, err)
	}
	if _, err := s.Doc(ctx, Scope{ProjectID: first.ID}, "tasks/feat-x/plan.md"); err != nil {
		t.Fatalf("and the document, where the project showed it: %v", err)
	}
}

// Two processes on one database: a transaction that reads before it writes
// must wait for the other writer, not fail with "database is locked".
func TestWritersOnOneDatabaseWaitForEachOther(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "iwork.db")
	a, err := OpenStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := OpenStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	readThenWrite := func(tx *sql.Tx, name string, between func()) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM repo_groups`).Scan(&n); err != nil {
			return err
		}
		between()
		_, err := tx.ExecContext(ctx, `INSERT INTO repo_groups(name, repos, updated_at) VALUES(?, 'api', '')`, name)
		return err
	}
	aIn, bRead := make(chan struct{}), make(chan struct{})
	errs := make(chan error, 2)
	go func() {
		errs <- a.tx(ctx, func(tx *sql.Tx) error {
			return readThenWrite(tx, "a", func() {
				close(aIn)
				// With deferred transactions b reads now too, and one of the
				// two writes fails; with immediate ones b is still waiting.
				select {
				case <-bRead:
				case <-time.After(300 * time.Millisecond):
				}
			})
		})
	}()
	go func() {
		<-aIn
		errs <- b.tx(ctx, func(tx *sql.Tx) error { return readThenWrite(tx, "b", func() { close(bRead) }) })
	}()
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("a writer failed instead of waiting: %v", err)
		}
	}
}

func TestSearchIndexFollowsRowsAndLeavesArchivesOut(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	p, _ := s.CreateProject(ctx, "billing", "")
	sc := Scope{ProjectID: p.ID}
	e, err := s.AppendLog(ctx, sc, "decision", "use cursors for pagination")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendLog(ctx, sc, "note", "something else"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutDoc(ctx, sc, "archive/LOG.md", "archive", []byte("- decision: use cursors for pagination\n")); err != nil {
		t.Fatal(err)
	}
	hits := func(q string) []SearchHit {
		t.Helper()
		h, err := s.Search(ctx, q, SearchFilter{})
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	if h := hits("cursors"); len(h) != 1 || h[0].Source != "log" || h[0].Ref != strconv.FormatInt(e.ID, 10) {
		t.Fatalf("the entry is found once, not again in its archived original: %+v", h)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE log_entries SET text = 'use offsets' WHERE id = ?`, e.ID); err != nil {
		t.Fatal(err)
	}
	if len(hits("cursors")) != 0 || len(hits("offsets")) != 1 {
		t.Fatal("an edited entry is found by its new text only")
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM log_entries WHERE id = ?`, e.ID); err != nil {
		t.Fatal(err)
	}
	if len(hits("offsets")) != 0 {
		t.Fatal("a deleted entry leaves the index")
	}
	var indexed, keys int
	_ = s.db.QueryRowContext(ctx, `SELECT count(*) FROM search`).Scan(&indexed)
	_ = s.db.QueryRowContext(ctx, `SELECT count(*) FROM search_keys`).Scan(&keys)
	if indexed != keys || keys == 0 {
		t.Fatalf("every indexed row has its key: %d rows, %d keys", indexed, keys)
	}
	var plan strings.Builder
	rows, err := s.db.QueryContext(ctx, `EXPLAIN QUERY PLAN SELECT id FROM search_keys WHERE source = 'log' AND ref = CAST(? AS TEXT)`, 1)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id, parent, unused int
		var detail string
		_ = rows.Scan(&id, &parent, &unused, &detail)
		plan.WriteString(detail)
	}
	rows.Close()
	if !strings.Contains(plan.String(), "ref=?") {
		t.Fatalf("the triggers' key lookup scans instead of using the index: %s", plan.String())
	}
}

func TestAttachAndDetachMoveTheTasksSessions(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	p, _ := s.CreateProject(ctx, "billing", "")
	task, _ := s.CreateTask(ctx, NewTask{Name: "fix-y", Branch: "fix/y"})
	if err := s.StartSession(ctx, NewSession{ID: "sess-1", Role: "task", TaskID: task.ID}); err != nil {
		t.Fatal(err)
	}
	if err := s.AttachTask(ctx, task.ID, p.ID, ""); err != nil {
		t.Fatal(err)
	}
	if live, _ := s.LiveSessions(ctx, SessionFilter{ProjectID: p.ID}); len(live) != 1 {
		t.Fatalf("an attached task's session is the project's: %+v", live)
	}
	if err := s.DetachTask(ctx, task.ID, ""); err != nil {
		t.Fatal(err)
	}
	if live, _ := s.LiveSessions(ctx, SessionFilter{ProjectID: p.ID}); len(live) != 0 {
		t.Fatalf("a detached task's session leaves the project: %+v", live)
	}
	if err := s.EndSession(ctx, "sess-1", "done"); err != nil {
		t.Fatal(err)
	}
	if err := s.EndSession(ctx, "sess-1", "done"); err != nil {
		t.Fatal(err)
	}
	var ended int
	_ = s.db.QueryRowContext(ctx, `SELECT count(*) FROM session_events WHERE session_id = 'sess-1' AND event = 'ended'`).Scan(&ended)
	if ended != 1 {
		t.Fatalf("ending a session twice records one end: %d", ended)
	}
}

func TestTemplatesThatCannotRenderAreRefused(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	for _, c := range []struct{ name, body string }{
		{"task-context", "{{.Tsk.Name}}"},
		{"project-context", "{{.Task.Name}}"},
		{"agent-guide", "{{.Task.Name}}"},
	} {
		if err := s.SetTemplate(ctx, c.name, "", c.body, ""); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s %q is refused: %v", c.name, c.body, err)
		}
	}
	if err := s.SetTemplate(ctx, "task-context", "", "{{.Task.Name}}{{with .Project}} in {{.Name}}{{end}}", ""); err != nil {
		t.Fatalf("a task template that handles no project: %v", err)
	}
}

func TestDocumentPathsThatCannotShareATree(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	p, _ := s.CreateProject(ctx, "billing", "")
	sc := Scope{ProjectID: p.ID}
	if _, err := s.PutDoc(ctx, sc, "notes/plan.md", "", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutDoc(ctx, sc, "notes", "", []byte("x")); !errors.Is(err, ErrConflict) {
		t.Fatalf("a file where a folder of documents is: %v", err)
	}
	if _, err := s.PutDoc(ctx, sc, "notes/plan.md/more", "", []byte("x")); !errors.Is(err, ErrConflict) {
		t.Fatalf("a folder where a document is: %v", err)
	}
	if _, err := s.PutDoc(ctx, sc, "notes2", "", []byte("x")); err != nil {
		t.Fatalf("a name that only starts the same: %v", err)
	}
	for _, bad := range []string{"a\nb", "a\tb", "a\x00b"} {
		if _, ok := CleanDocPath(bad); ok {
			t.Errorf("%q is a valid path", bad)
		}
	}
}

func TestACopiedIdentityFileMakesANewMachine(t *testing.T) {
	if fingerprint() == "" {
		t.Skip("no hardware id on this machine")
	}
	ctx := context.Background()
	dir := t.TempDir()
	s, err := OpenStore(filepath.Join(dir, "iwork.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	state := filepath.Join(dir, "state")
	first, err := s.Register(ctx, state, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE servers SET fingerprint = 'another-machine' WHERE id = ?`, first.ID); err != nil {
		t.Fatal(err)
	}
	here, err := s.Register(ctx, state, "")
	if err != nil || here.ID == first.ID {
		t.Fatalf("a file naming another machine's row: %+v %v", here, err)
	}
	b, _ := os.ReadFile(filepath.Join(state, "server.json"))
	if !strings.Contains(string(b), here.ID) {
		t.Fatalf("the identity file names the new row: %s", b)
	}
}

func TestSchemaUpgradedUnderARunningServer(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if err := s.schemaReadable(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE meta SET value = ? WHERE key = 'min_reader_schema'`, strconv.Itoa(s.known+1)); err != nil {
		t.Fatal(err)
	}
	if err := s.schemaReadable(ctx); !errors.Is(err, ErrSchemaTooNew) {
		t.Fatalf("a database another machine upgraded past this binary: %v", err)
	}
}

func TestDeleteProjectWithAReusedTaskName(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	p, _ := s.CreateProject(ctx, "billing", "")
	for i := 0; i < 2; i++ {
		task, err := s.CreateTask(ctx, NewTask{Name: "feat-x", ProjectID: p.ID, Branch: "feat/x"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.PutDoc(ctx, Scope{ProjectID: p.ID, TaskID: task.ID}, "plan.md", "", []byte("plan")); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err := s.CloseTask(ctx, task.ID, "removed", ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := s.DeleteProject(ctx, p.ID); err != nil {
		t.Fatalf("two tasks named feat-x, each with plan.md: %v", err)
	}
	if _, err := s.Project(ctx, p.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the project is gone: %v", err)
	}
}

func TestCreateProjectNameMayLookLikeAnIDPrefix(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	first, _ := s.CreateProject(ctx, "billing", "")
	if _, err := s.CreateProject(ctx, first.ID[:8], ""); err != nil {
		t.Fatalf("a name that starts another project's id: %v", err)
	}
	if _, err := s.CreateProject(ctx, "BILLING", ""); !errors.Is(err, ErrExists) {
		t.Fatalf("names stay unique whatever their case: %v", err)
	}
}

func TestClosedTaskCannotBeChanged(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	p, _ := s.CreateProject(ctx, "billing", "")
	task, err := s.CreateTask(ctx, NewTask{Name: "feat-x", Branch: "feat/x", Repos: []TaskRepo{{Repo: "api", Branch: "feat/x"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CloseTask(ctx, task.ID, "removed", ""); err != nil {
		t.Fatal(err)
	}
	for what, err := range map[string]error{
		"move":   s.MoveTask(ctx, task.ID, "/tmp/feat-x", ""),
		"repos":  s.AddRepos(ctx, task.ID, []TaskRepo{{Repo: "web", Branch: "feat/x"}}, ""),
		"unrepo": s.RemoveRepos(ctx, task.ID, []string{"api"}, ""),
		"attach": s.AttachTask(ctx, task.ID, p.ID, ""),
	} {
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s on a closed task: %v", what, err)
		}
	}
}

func TestClipKeepsWholeCharacters(t *testing.T) {
	if got := clipText(strings.Repeat("a", 79) + "ö and more"); !utf8.ValidString(got) || !strings.HasSuffix(got, "a…") {
		t.Errorf("clipText: %q", got)
	}
	if got := clip("aöb", 2); !strings.HasPrefix(got, "a\n[") {
		t.Errorf("clip: %q", got)
	}
}

func TestReadersDoNotUpgradeTheDatabase(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if _, err := openDB(filepath.Join(dir, "missing.db"), false); err == nil {
		t.Fatal("a reader opened a database that does not exist")
	}
	if _, err := os.Stat(filepath.Join(dir, "missing.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a reader created the database")
	}
	path := filepath.Join(dir, "iwork.db")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenStoreAsIs(path); err == nil || !strings.Contains(err.Error(), "start the server") {
		t.Fatalf("a database behind this binary: %v", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if tracked, _, err := inspectDB(ctx, db); err != nil || tracked {
		t.Fatalf("the reader migrated it: %v %v", tracked, err)
	}
	s, err := OpenStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = OpenStoreAsIs(path)
	if err != nil {
		t.Fatalf("a current database: %v", err)
	}
	s.Close()
}

func TestRevokedAndRevisedEntriesLeaveWhatAgentsSee(t *testing.T) {
	defer inUTC()()
	ctx := context.Background()
	s := newStore(t)
	p, _ := s.CreateProject(ctx, "billing", "")
	task, _ := s.CreateTask(ctx, NewTask{Name: "feat-x", ProjectID: p.ID, Branch: "feat/x"})
	sc := Scope{ProjectID: p.ID, TaskID: task.ID}
	offset, _ := s.AppendLog(ctx, sc, "decision", "offset pagination")
	if offset.Status != "active" {
		t.Fatalf("a new entry is active: %+v", offset)
	}
	cursor, err := s.ReviseLog(ctx, offset.ID, "cursor pagination", "operator", Scope{})
	if err != nil {
		t.Fatal(err)
	}
	if cursor.Replaces != offset.ID || cursor.ProjectID != p.ID || cursor.TaskID != task.ID || cursor.Kind != "decision" {
		t.Fatalf("the replacement takes the old entry's place: %+v", cursor)
	}
	old, _ := s.LogEntryByID(ctx, offset.ID)
	if old.Status != "superseded" || old.ReplacedBy != cursor.ID || old.Replacement != "cursor pagination" || old.StatusBy != "operator" {
		t.Fatalf("the old entry is kept and points at its replacement: %+v", old)
	}
	if _, err := s.ReviseLog(ctx, offset.ID, "again", "operator", Scope{}); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), cursor.Ref()) {
		t.Fatalf("a replaced entry names the one to change instead: %v", err)
	}
	keyset, err := s.ReviseLog(ctx, cursor.ID, "keyset pagination", "operator", Scope{})
	if err != nil || keyset.Replaces != cursor.ID {
		t.Fatalf("a replacement can be replaced in turn: %+v %v", keyset, err)
	}

	retries, _ := s.AppendLog(ctx, sc, "decision", "no retries")
	var keyBefore, keyAfter int64
	_ = s.db.QueryRow(`SELECT id FROM search_keys WHERE source = 'log' AND ref = ?`, strconv.FormatInt(retries.ID, 10)).Scan(&keyBefore)
	revoked, err := s.RevokeLog(ctx, retries.ID, "the gateway 502s\non cold start", "operator")
	if err != nil || revoked.Status != "revoked" || revoked.StatusReason != "the gateway 502s on cold start" || revoked.StatusAt == "" {
		t.Fatalf("revoke: %+v %v", revoked, err)
	}
	_ = s.db.QueryRow(`SELECT id FROM search_keys WHERE source = 'log' AND ref = ?`, strconv.FormatInt(retries.ID, 10)).Scan(&keyAfter)
	if keyBefore == 0 || keyBefore != keyAfter {
		t.Fatalf("a status change must not re-index the entry: %d, then %d", keyBefore, keyAfter)
	}
	if _, err := s.RevokeLog(ctx, retries.ID, "", "operator"); !errors.Is(err, ErrConflict) {
		t.Fatalf("revoked twice: %v", err)
	}
	if _, err := s.RevokeLog(ctx, 9999, "", "operator"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an unknown entry: %v", err)
	}

	active, _ := s.Log(ctx, LogFilter{ProjectID: p.ID})
	all, _ := s.Log(ctx, LogFilter{ProjectID: p.ID, Status: "all"})
	if len(active) != 1 || active[0].ID != keyset.ID || len(all) != 4 {
		t.Fatalf("agents see the active entry only (%d), the panel all of them (%d)", len(active), len(all))
	}
	if _, err := s.Log(ctx, LogFilter{Status: "bogus"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an unknown status: %v", err)
	}

	text, err := s.TaskContext(ctx, task.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		keyset.Ref() + " decision (replaces " + cursor.Ref() + "): keyset pagination",
		"Revised in the last 7 days:",
		retries.Ref() + " decision, revoked on 2", "by the operator (the gateway 502s on cold start): no retries",
		offset.Ref() + " decision, replaced by " + cursor.Ref() + " on ", "    now: cursor pagination",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("context lacks %q:\n%s", want, text)
		}
	}
	if strings.Count(text, "no retries") != 1 || strings.Count(text, "offset pagination") != 1 {
		t.Errorf("a revoked or replaced entry is listed as standing:\n%s", text)
	}
	if hits, _ := s.Search(ctx, "retries", SearchFilter{ProjectID: p.ID}); len(hits) != 1 || hits[0].Title != "decision "+retries.Ref()+", revoked" {
		t.Fatalf("search labels a revoked entry: %+v", hits)
	}
	if view, _ := s.View(ctx, p.ID, "LOG.md"); !strings.Contains(view, "decision: ~~no retries~~ ("+retries.Ref()+" revoked ") {
		t.Fatalf("the LOG.md view keeps it, struck through:\n%s", view)
	}

	later := time.Now().Add(8 * 24 * time.Hour)
	s.now = func() time.Time { return later }
	if text, _ := s.TaskContext(ctx, task.ID, 0); strings.Contains(text, "Revised in the last") {
		t.Fatalf("revisions older than a week drop out:\n%s", text)
	}

	// What a v1 server writes on an upgraded database is active.
	if _, err := s.db.Exec(`INSERT INTO log_entries(project_id, kind, text, at) VALUES(?, 'decision', 'from an older server', ?)`, p.ID, s.at()); err != nil {
		t.Fatal(err)
	}
	if es, _ := s.Log(ctx, LogFilter{ProjectID: p.ID, Query: "older server"}); len(es) != 1 || es[0].Status != "active" {
		t.Fatalf("an entry written without a status: %+v", es)
	}
}

func TestWorkQueue(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	p, _ := s.CreateProject(ctx, "billing", "")
	raiser, _ := s.CreateTask(ctx, NewTask{Name: "feat-a", ProjectID: p.ID, Branch: "feat/a"})
	worker, _ := s.CreateTask(ctx, NewTask{Name: "feat-b", ProjectID: p.ID, Branch: "feat/b"})
	sc := Scope{ProjectID: p.ID, TaskID: raiser.ID}
	var todos []Todo
	for _, text := range []string{"first", "second", "third"} {
		d, _ := s.AddTodo(ctx, sc, text)
		todos = append(todos, d)
	}
	changes := func() (n int) {
		_ = s.db.QueryRow(`SELECT count(*) FROM changes`).Scan(&n)
		return n
	}
	before := changes()
	first, err := s.QueueTodo(ctx, sc, todos[0].Handle, 0)
	if err != nil || first.QueuedAt == "" {
		t.Fatalf("queue: %+v %v", first, err)
	}
	if changes() == before {
		t.Fatal("queuing records a change, which the panels follow")
	}
	if _, err := s.QueueTodo(ctx, sc, todos[1].Handle, 0); err != nil {
		t.Fatal(err)
	}
	if again, _ := s.QueueTodo(ctx, sc, todos[0].Handle, 0); again.QueuedAt != first.QueuedAt {
		t.Fatal("queuing again keeps its place")
	}
	queue, _ := s.Queue(ctx, QueueFilter{ProjectID: p.ID})
	if len(queue) != 2 || queue[0].ID != todos[0].ID || queue[1].ID != todos[1].ID {
		t.Fatalf("the queue, oldest first: %+v", queue)
	}
	if d, err := s.UnqueueTodo(ctx, sc, todos[1].Handle, 0); err != nil || d.QueuedAt != "" {
		t.Fatalf("unqueue: %+v %v", d, err)
	}
	done, _ := s.AddTodo(ctx, sc, "already done")
	_, _ = s.SetTodoStatus(ctx, sc, done.Handle, "done", 0)
	if _, err := s.QueueTodo(ctx, sc, done.Handle, 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a closed todo cannot be queued: %v", err)
	}
	if _, err := s.AssignTodos(ctx, worker.ID, []int64{done.ID}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nor assigned: %v", err)
	}

	other, _ := s.CreateProject(ctx, "other", "")
	elsewhere, _ := s.AddTodo(ctx, Scope{ProjectID: other.ID}, "from another project")
	assigned, err := s.AssignTodos(ctx, worker.ID, []int64{todos[0].ID, todos[2].ID, elsewhere.ID})
	if err != nil || len(assigned) != 3 || assigned[0].AssignedTaskName != "feat-b" || assigned[0].QueuedAt != "" {
		t.Fatalf("assign: %+v %v", assigned, err)
	}
	if queue, _ := s.Queue(ctx, QueueFilter{ProjectID: p.ID}); len(queue) != 0 {
		t.Fatalf("assigned todos leave the queue: %+v", queue)
	}
	if queue, _ := s.Queue(ctx, QueueFilter{WithAssigned: true}); len(queue) != 3 {
		t.Fatalf("the whole queue with what is in progress: %+v", queue)
	}
	text, _ := s.TaskContext(ctx, worker.ID, 0)
	for _, want := range []string{"Todos assigned to this task:", "(" + todos[0].Handle + ") first — from billing, feat-a",
		"(" + elsewhere.Handle + ") from another project — from other, project", "'iwork done <id>'", "'iwork drop <id>'",
		"(" + todos[2].Handle + ") third — from feat-a, ", "in progress (task feat-b)"} {
		if !strings.Contains(text, want) {
			t.Errorf("the worker's context lacks %q:\n%s", want, text)
		}
	}
	workerScope := Scope{ProjectID: p.ID, TaskID: worker.ID}
	if _, err := s.SetTodoStatus(ctx, workerScope, elsewhere.Handle, "done", 0); err != nil {
		t.Fatalf("the worker closes a todo it was given from another project: %v", err)
	}
	if _, err := s.SetTodoStatus(ctx, workerScope, todos[2].Handle, "done", 0); err != nil {
		t.Fatal(err)
	}

	if err := s.CloseTask(ctx, worker.ID, "removed", ""); err != nil {
		t.Fatal(err)
	}
	back, _ := s.TodoByID(ctx, todos[0].ID)
	if back.AssignedTaskID != "" || back.QueuedAt == "" || back.ReturnedFromTaskName != "feat-b" {
		t.Fatalf("an open todo goes back to the queue when its task closes: %+v", back)
	}
	third, _ := s.TodoByID(ctx, todos[2].ID)
	if third.QueuedAt != "" || third.AssignedTaskName != "feat-b" {
		t.Fatalf("a finished one stays with the task that did it: %+v", third)
	}
	if text, _ := s.ProjectContext(ctx, p.ID, "", 0); !strings.Contains(text, "first — from feat-a, ") || !strings.Contains(text, "queued, back from task feat-b") {
		t.Fatalf("the project shows where it came back from:\n%s", text)
	}
	if _, err := s.AssignTodos(ctx, worker.ID, []int64{todos[0].ID}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a closed task takes no todos: %v", err)
	}
	if reopened, _ := s.SetTodoStatus(ctx, sc, todos[2].Handle, "open", 0); reopened.QueuedAt == "" || reopened.AssignedTaskID != "" || reopened.ReturnedFromTaskName != "feat-b" {
		t.Fatalf("reopened after its task closed, a todo is queued again: %+v", reopened)
	}

	// Deleting a project gives back what its tasks held from other projects.
	doomed, _ := s.CreateProject(ctx, "doomed", "")
	holder, _ := s.CreateTask(ctx, NewTask{Name: "feat-c", ProjectID: doomed.ID, Branch: "feat/c"})
	if _, err := s.AssignTodos(ctx, holder.ID, []int64{todos[1].ID}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteProject(ctx, doomed.ID); err != nil {
		t.Fatal(err)
	}
	if d, _ := s.TodoByID(ctx, todos[1].ID); d.AssignedTaskID != "" || d.QueuedAt == "" {
		t.Fatalf("a todo held by a deleted project's task: %+v", d)
	}
}
