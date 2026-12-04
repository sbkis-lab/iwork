package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mustProject(t *testing.T, s *Store, name string) Project {
	t.Helper()
	p, err := s.ResolveProject(context.Background(), name)
	if err != nil {
		t.Fatalf("project %s: %v", name, err)
	}
	return p
}

func TestImportStructuresEverything(t *testing.T) {
	ctx := context.Background()
	projects, tasks := writeFixture(t)
	s := newStore(t)
	reports, err := Import(ctx, s, ImportOptions{ProjectsDir: projects, TasksDir: tasks, WriteMarkers: true})
	if err != nil {
		t.Fatal(err)
	}
	r := reports[0]
	if r.Project != "billing" || r.Log != 5 || r.Todos != 6 || r.Sessions != 2 {
		t.Fatalf("report %+v", r)
	}
	if len(r.Unparsed) != 1 || !strings.Contains(r.Unparsed[0], "not an entry") {
		t.Errorf("the line that is not an entry is reported: %v", r.Unparsed)
	}
	p := mustProject(t, s, "billing")
	if p.CreatedOn != s.Self {
		t.Error("an imported project was created on this machine")
	}

	// feat-one was opened, closed, and opened again: two tasks, one live.
	all, _ := s.queryTasks(ctx, `WHERE t.name = 'feat-one' ORDER BY t.created_at`)
	if len(all) != 2 || all[0].Status != "closed" || all[1].Status != "active" {
		t.Fatalf("feat-one history: %+v", all)
	}
	live := all[1]
	if live.Location == nil || live.Location.Path != filepath.Join(tasks, "feat-one") || live.Location.ServerID != s.Self {
		t.Fatalf("the live feat-one lives in its folder on this machine: %+v", live.Location)
	}
	if len(live.Repos) != 1 || live.Repos[0].Repo != "api" || live.Repos[0].Branch != "feat/one-again" {
		t.Fatalf("repos read from the worktree: %+v", live.Repos)
	}
	two, _ := s.ResolveTask(ctx, "feat-two")
	if two.BaseRef != "feat/one" || two.ProjectID != p.ID {
		t.Fatalf("feat-two stacked on feat/one in billing: %+v", two)
	}
	old, err := s.ResolveTask(ctx, "feat-old")
	if err != nil || old.Status != "closed" {
		t.Fatalf("a task only the log names becomes a closed task: %+v %v", old, err)
	}

	es, _ := s.Log(ctx, LogFilter{ProjectID: p.ID, Asc: true})
	if es[0].TaskName != "feat-old" || es[1].TaskID != "" || es[3].Text != "Hvítibjörn trial lapsed before approval" {
		t.Fatalf("log linked to tasks: %+v", es)
	}
	todos, _ := s.Todos(ctx, TodoFilter{ProjectID: p.ID, Asc: true})
	if todos[1].Status != "done" || todos[2].Status != "dropped" || todos[2].Supersedes != "t0000aaaa" || todos[3].TaskID != "" {
		t.Fatalf("todos: %+v", todos)
	}
	if todos[0].TaskID != all[0].ID {
		t.Errorf("a todo raised by the first feat-one belongs to that task, not the reopened one")
	}

	sessions, _ := s.LiveSessions(ctx, SessionFilter{ProjectID: p.ID})
	if len(sessions) != 1 || sessions[0].Role != "master" {
		t.Fatalf("the master's registration is live, the ended task session is not: %+v", sessions)
	}

	kinds := map[string]string{}
	docs, _ := s.Docs(ctx, DocFilter{ProjectID: p.ID, WithTasks: true})
	for _, d := range docs {
		kinds[d.FullPath()] = d.Kind
	}
	for path, kind := range map[string]string{
		"PROJECT.md": "project", "AGENTS.md": "note", "notes/master-handoff-2026-10-01-1200.md": "handoff",
		"tasks/feat-two/BRIEF.md": "brief", "tasks/feat-two/report.md": "report", "tasks/feat-two/notes/q.sql": "note", "notes/diagram.png": "note",
	} {
		if kinds[path] != kind {
			t.Errorf("%s: kind %q, want %q", path, kinds[path], kind)
		}
	}
	for _, skipped := range []string{".env", ".DS_Store", "tmux-client-1.log", "notes/.keep", "tasks/feat-two/CLAUDE.md", "tasks/feat-two/api/main.go"} {
		if _, ok := kinds[skipped]; ok {
			t.Errorf("%s should not be imported", skipped)
		}
	}
	arch, err := s.Docs(ctx, DocFilter{ProjectID: p.ID, Kind: "archive"})
	if err != nil || len(arch) != 4 {
		t.Fatalf("the four originals are archived whole: %d %v", len(arch), err)
	}

	loose, err := s.ResolveTask(ctx, "fix-alone")
	if err != nil || loose.ProjectID != "" || loose.Repos[0].Branch != "fix/alone" {
		t.Fatalf("a task outside any project is registered: %+v %v", loose, err)
	}
	if _, err := s.Doc(ctx, Scope{TaskID: loose.ID}, "plan.md"); err != nil {
		t.Errorf("its loose plan is its document: %v", err)
	}

	m, ok := readMarker(filepath.Join(tasks, "feat-two", ".iwork", "task"))
	if !ok || m.TaskID != two.ID || m.ProjectID != p.ID {
		t.Fatalf("feat-two's marker names it: %+v", m)
	}
	if pm, ok := readMarker(filepath.Join(projects, "billing", ".iwork", "project")); !ok || pm.ProjectID != p.ID {
		t.Fatalf("the project's marker: %+v", pm)
	}
	if issues, _, err := Verify(ctx, s, projects, tasks, nil); err != nil || len(issues) > 0 {
		t.Fatalf("verify: %+v %v", issues, err)
	}
}

func TestReimportTakesOnlyWhatIsNew(t *testing.T) {
	ctx := context.Background()
	projects, tasks := writeFixture(t)
	s := newStore(t)
	if _, err := Import(ctx, s, ImportOptions{ProjectsDir: projects, TasksDir: tasks}); err != nil {
		t.Fatal(err)
	}
	again, err := Import(ctx, s, ImportOptions{ProjectsDir: projects, TasksDir: tasks})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range again {
		if r.Log+r.Todos+r.TodosUpdated+r.Tasks+r.Sessions+r.Docs != 0 {
			t.Fatalf("a second import changed things: %+v", r)
		}
	}
	dir := filepath.Join(projects, "billing")
	appendTo := func(name, line string) {
		f, _ := os.OpenFile(filepath.Join(dir, name), os.O_APPEND|os.O_WRONLY, 0)
		defer f.Close()
		f.WriteString(line)
	}
	appendTo("LOG.md", "- 2026-10-01 10:00  feat-two  decision: added after the first import\n")
	appendTo("LOG.md", "- 2026-10-01 10:01  feat-two  decision: still being writ")
	todo, _ := os.ReadFile(filepath.Join(dir, "TODO.md"))
	_ = os.WriteFile(filepath.Join(dir, "TODO.md"), []byte(strings.Replace(string(todo), "- [ ] (t0000aaaa)", "- [x] (t0000aaaa)", 1)), 0o644)
	third, err := Import(ctx, s, ImportOptions{ProjectsDir: projects, TasksDir: tasks})
	if err != nil {
		t.Fatal(err)
	}
	if r := third[0]; r.Log != 1 || r.TodosUpdated != 1 || r.Docs != 2 {
		t.Fatalf("catch-up: %+v (two archives changed, the half-written line waits)", r)
	}
	_ = os.WriteFile(filepath.Join(dir, "LOG.md"), []byte("# Log\n- 2026-10-01 10:00  x  note: only one\n"), 0o644)
	if _, err := Import(ctx, s, ImportOptions{ProjectsDir: projects}); err == nil || !strings.Contains(err.Error(), "rewritten") {
		t.Fatalf("a rewritten LOG.md stops the import: %v", err)
	}
}

// A resumed session registers again with a new pid; the pid and the time it
// was last seen alive must come from the same row, or the pid check reaps it.
func TestImportTakesASessionsLatestRegistration(t *testing.T) {
	ctx := context.Background()
	projects := t.TempDir()
	dir := filepath.Join(projects, "solo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	rows := "2026-11-19T09:51:17+0000\tregistered\t\tsess-m\t18312\t%36\t/t.jsonl\tmaster\t\n" +
		"2026-11-30T14:02:05+0000\tended\t\tsess-m\t18312\t%36\t/t.jsonl\tmaster\tother\n" +
		"2026-12-02T11:56:39+0000\tregistered\t\tsess-m\t51933\t%12\t/t.jsonl\tmaster\t\n"
	if err := os.WriteFile(filepath.Join(dir, "agents.tsv"), []byte(rows), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newStore(t)
	if _, err := Import(ctx, s, ImportOptions{ProjectsDir: projects}); err != nil {
		t.Fatal(err)
	}
	var pid int
	var stateAt, ended string
	if err := s.db.QueryRow(`SELECT pid, state_at, coalesce(ended_at, '') FROM sessions WHERE id = 'sess-m'`).Scan(&pid, &stateAt, &ended); err != nil {
		t.Fatal(err)
	}
	if pid != 51933 || stateAt != "2026-12-02T11:56:39Z" || ended != "" {
		t.Fatalf("pid %d, last seen %s, ended %q", pid, stateAt, ended)
	}
}

func TestImportLeavesHiddenDirectoriesAlone(t *testing.T) {
	ctx := context.Background()
	projects, tasks := writeFixture(t)
	for _, p := range []string{
		filepath.Join(projects, "billing", ".claude", "settings.local.json"),
		filepath.Join(tasks, "feat-two", ".cache", "notes.md"),
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("tool state"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := newStore(t)
	if _, err := Import(ctx, s, ImportOptions{ProjectsDir: projects, TasksDir: tasks}); err != nil {
		t.Fatal(err)
	}
	p, err := s.ResolveProject(ctx, "billing")
	if err != nil {
		t.Fatal(err)
	}
	docs, err := s.Docs(ctx, DocFilter{ProjectID: p.ID, WithTasks: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range docs {
		if strings.Contains("/"+d.FullPath(), "/.") {
			t.Errorf("imported %s", d.FullPath())
		}
	}
}

func TestReimportAfterTheFilesWereMovedAside(t *testing.T) {
	ctx := context.Background()
	projects, tasks := writeFixture(t)
	s := newStore(t)
	if _, err := Import(ctx, s, ImportOptions{ProjectsDir: projects, TasksDir: tasks}); err != nil {
		t.Fatal(err)
	}
	for _, f := range ViewNames {
		_ = os.Remove(filepath.Join(projects, "billing", f))
	}
	again, err := Import(ctx, s, ImportOptions{ProjectsDir: projects, TasksDir: tasks})
	if err != nil {
		t.Fatalf("a second migrate, after the first moved the files aside: %v", err)
	}
	for _, r := range again {
		if r.Log+r.Todos+r.TodosUpdated+r.Tasks+r.Sessions != 0 {
			t.Fatalf("an empty folder changed things: %+v", r)
		}
	}
}

func TestMarkersKeepIdsAcrossAFreshDatabase(t *testing.T) {
	ctx := context.Background()
	projects, tasks := writeFixture(t)
	first := newStore(t)
	if _, err := Import(ctx, first, ImportOptions{ProjectsDir: projects, TasksDir: tasks, WriteMarkers: true}); err != nil {
		t.Fatal(err)
	}
	two, _ := first.ResolveTask(ctx, "feat-two")
	one, _ := first.ResolveTask(ctx, "feat-one")
	loose, _ := first.ResolveTask(ctx, "fix-alone")
	p := mustProject(t, first, "billing")

	second := newStore(t)
	if _, err := Import(ctx, second, ImportOptions{ProjectsDir: projects, TasksDir: tasks, WriteMarkers: true}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"feat-two": two.ID, "feat-one": one.ID, "fix-alone": loose.ID} {
		got, _ := second.ResolveTask(ctx, name)
		if got.ID != want {
			t.Errorf("%s got a new id %s, its marker says %s", name, got.ID, want)
		}
	}
	if got := mustProject(t, second, "billing"); got.ID != p.ID {
		t.Errorf("the project got a new id")
	}
}

func TestImportDoesNotUndoServerEdits(t *testing.T) {
	ctx := context.Background()
	projects, tasks := writeFixture(t)
	s := newStore(t)
	if _, err := Import(ctx, s, ImportOptions{ProjectsDir: projects, TasksDir: tasks}); err != nil {
		t.Fatal(err)
	}
	p := mustProject(t, s, "billing")
	if _, err := s.PutDoc(ctx, Scope{ProjectID: p.ID}, "notes/plan.md", "", []byte("edited in the panel\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetTodoStatus(ctx, Scope{ProjectID: p.ID}, "t0000aaaa", "done", 0); err != nil {
		t.Fatal(err)
	}
	r, err := Import(ctx, s, ImportOptions{ProjectsDir: projects, TasksDir: tasks})
	if err != nil {
		t.Fatal(err)
	}
	if r[0].DocsKept != 1 || r[0].TodosUpdated != 0 {
		t.Fatalf("report: %+v", r[0])
	}
	d, _ := s.Doc(ctx, Scope{ProjectID: p.ID}, "notes/plan.md")
	if string(d.Body) != "edited in the panel\n" {
		t.Fatal("the panel edit was reverted")
	}
}

func TestExportWritesReadableFiles(t *testing.T) {
	ctx := context.Background()
	projects, tasks := writeFixture(t)
	s := newStore(t)
	if _, err := Import(ctx, s, ImportOptions{ProjectsDir: projects, TasksDir: tasks}); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "export")
	if _, err := Export(ctx, s, out, nil); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{
		"billing/LOG.md":                  "feat-two  note: Hvítibjörn trial lapsed before approval",
		"billing/TODO.md":                 "- [-] (t0000cccc) Supersedes t0000aaaa: dropped one — from feat-two",
		"billing/history.tsv":             "\topened\tfeat-two\tapi\tfeat-two\tfrom=feat/one\t",
		"billing/notes/plan.md":           "Steps.",
		"billing/tasks/feat-two/BRIEF.md": "Do the thing.",
		"_tasks/fix-alone/plan.md":        "loose plan",
		"billing/archive/LOG.md":          "this line is not an entry at all",
	} {
		b, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(file)))
		if err != nil || !strings.Contains(string(b), want) {
			t.Errorf("%s lacks %q (%v)", file, want, err)
		}
	}
	if _, err := Export(ctx, s, out, nil); err == nil {
		t.Error("export into a non-empty directory should refuse")
	}
	if _, err := os.Stat(filepath.Join(out, "billing", ".env")); !errors.Is(err, os.ErrNotExist) {
		t.Error("a secret was exported")
	}
}

func TestVerifyCoversTaskFoldersAndSkipsWhatTheImportSkips(t *testing.T) {
	ctx := context.Background()
	projects, tasks := writeFixture(t)
	big := filepath.Join(projects, "billing", "notes", "huge.bin")
	if err := os.WriteFile(big, make([]byte, maxDocumentBytes+1), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newStore(t)
	if _, err := Import(ctx, s, ImportOptions{ProjectsDir: projects, TasksDir: tasks, WriteMarkers: true}); err != nil {
		t.Fatal(err)
	}
	if issues, _, err := Verify(ctx, s, projects, tasks, nil); err != nil || len(issues) > 0 {
		t.Fatalf("a file too large to import is not missing: %+v %v", issues, err)
	}
	writeFiles(t, filepath.Join(tasks, "feat-two"), map[string]string{"notes/later.md": "written after the import\n"})
	issues, _, err := Verify(ctx, s, projects, tasks, nil)
	if err != nil || len(issues) != 1 || issues[0].Project != "task feat-two" || issues[0].Path != "notes/later.md" {
		t.Fatalf("a task folder's file the database lacks: %+v %v", issues, err)
	}
}

func TestExportKeepsTasksThatShareAName(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	p, _ := s.CreateProject(ctx, "billing", "")
	put := func(sc Scope, path, body string) {
		t.Helper()
		if _, err := s.PutDoc(ctx, sc, path, "", []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	task := func(n NewTask, closed bool) Task {
		t.Helper()
		x, err := s.CreateTask(ctx, n)
		if err != nil {
			t.Fatal(err)
		}
		if closed {
			if err := s.CloseTask(ctx, x.ID, "removed", ""); err != nil {
				t.Fatal(err)
			}
		}
		return x
	}
	old := task(NewTask{Name: "feat-x", ProjectID: p.ID, Branch: "feat/x"}, true)
	put(Scope{ProjectID: p.ID, TaskID: old.ID}, "plan.md", "old plan")
	cur := task(NewTask{Name: "feat-x", ProjectID: p.ID, Branch: "feat/x"}, false)
	put(Scope{ProjectID: p.ID, TaskID: cur.ID}, "plan.md", "new plan")
	gone := task(NewTask{Name: "fix-y", Branch: "fix/y"}, true)
	put(Scope{TaskID: gone.ID}, "notes.md", "first")
	again := task(NewTask{Name: "fix-y", Branch: "fix/y"}, false)
	put(Scope{TaskID: again.ID}, "notes.md", "second")

	out := filepath.Join(t.TempDir(), "export")
	if _, err := Export(ctx, s, out, nil); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{
		"billing/tasks/feat-x/plan.md":                         "new plan",
		"billing/tasks/feat-x~" + shortID(old.ID) + "/plan.md": "old plan",
		"_tasks/fix-y/notes.md":                                "second",
		"_tasks/fix-y~" + shortID(gone.ID) + "/notes.md":       "first",
	} {
		if b, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(file))); err != nil || string(b) != want {
			t.Errorf("%s: %q %v, want %q", file, b, err, want)
		}
	}
}

func TestVerifyAcceptsAPanelEdit(t *testing.T) {
	ctx := context.Background()
	projects, tasks := writeFixture(t)
	plan := filepath.Join(projects, "billing", "notes", "plan.md")
	earlier := time.Now().Add(-time.Hour)
	if err := os.Chtimes(plan, earlier, earlier); err != nil {
		t.Fatal(err)
	}
	s := newStore(t)
	if _, err := Import(ctx, s, ImportOptions{ProjectsDir: projects, TasksDir: tasks}); err != nil {
		t.Fatal(err)
	}
	p := mustProject(t, s, "billing")
	d, _ := s.Doc(ctx, Scope{ProjectID: p.ID}, "notes/plan.md")
	if _, err := s.PutDocOver(ctx, Scope{ProjectID: p.ID}, "notes/plan.md", "", []byte("edited in the panel\n"), d.SHA); err != nil {
		t.Fatal(err)
	}
	if issues, _, err := Verify(ctx, s, projects, tasks, nil); err != nil || len(issues) > 0 {
		t.Fatalf("an edit made after the import: %+v %v", issues, err)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(plan, later, later); err != nil {
		t.Fatal(err)
	}
	issues, _, err := Verify(ctx, s, projects, tasks, nil)
	if err != nil || len(issues) != 1 || issues[0].Problem != "content differs" {
		t.Fatalf("a file changed after the edit: %+v %v", issues, err)
	}
}
