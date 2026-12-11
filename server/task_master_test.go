package main

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
)

func TestATaskTurnedIntoAProjectKeepsItsSessionAsTheMaster(t *testing.T) {
	r := newAnswerRig(t)
	ctx := context.Background()
	tk := r.agent("feat-one", "sess-task", "%1", "waiting")
	split, err := r.store.AddTodo(ctx, Scope{TaskID: tk.ID}, "split the importer")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.SetTodoQueued(ctx, split.ID, true); err != nil {
		t.Fatal(err)
	}
	done, err := r.store.AddTodo(ctx, Scope{TaskID: tk.ID}, "already done")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.SetTodoStatus(ctx, Scope{TaskID: tk.ID}, done.Handle, "done", 0); err != nil {
		t.Fatal(err)
	}
	p, err := r.store.CreateProject(ctx, "billing", "")
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := r.c.do("POST", "/api/tasks/feat-one/master", url.Values{"check": {"1"}}, nil); code != 200 {
		t.Fatalf("the check passes on a task in no project, which the CLI attaches next: %d", code)
	}
	if code, body := r.c.do("POST", "/api/tasks/feat-one/master", url.Values{}, nil); code != 400 || !strings.Contains(body, "in no project") {
		t.Fatalf("the change itself needs the project: %d %q", code, body)
	}
	if err := r.store.AttachTask(ctx, tk.ID, p.ID, ""); err != nil {
		t.Fatal(err)
	}

	if code, _ := r.c.do("POST", "/api/tasks/feat-one/master", nil, map[string]string{"X-Iwork-Session": "sess-task"}); code != 403 {
		t.Fatalf("an agent cannot turn its task into a project: %d", code)
	}
	if code, body := r.c.do("POST", "/api/tasks/feat-one/master", url.Values{"check": {"1"}}, nil); code != 200 || body != "sess-task\n" {
		t.Fatalf("the check names the session it would take: %d %q", code, body)
	}
	if m, ok := r.store.LiveMaster(ctx, p.ID, ""); ok {
		t.Fatalf("the check changes nothing: %+v", m)
	}
	code, body := r.c.do("POST", "/api/tasks/feat-one/master", url.Values{}, nil)
	if code != 200 {
		t.Fatalf("turn into a project: %d %s", code, body)
	}
	if f := strings.Split(strings.TrimSuffix(body, "\n"), "\t"); len(f) != 5 || f[0] != "sess-task" || f[1] != "billing" || f[2] != "1" || f[4] != "" {
		t.Fatalf("it answers the session, the project, the todos moved, and that it was told: %q", body)
	}
	m, ok := r.store.LiveMaster(ctx, p.ID, "")
	if !ok || m.ID != "sess-task" || m.TaskID != "" {
		t.Fatalf("the task's session is the project's master: %+v", m)
	}
	if ms := r.messages("sess-task"); len(ms) != 1 || !strings.Contains(ms[0].Text, "turned task 'feat-one' into project 'billing'") ||
		!strings.Contains(ms[0].Text, "iwork handoff --task") || !strings.Contains(ms[0].Text, "master session for project 'billing'") {
		t.Fatalf("it is told, with a word on the handoff and the master's brief: %+v", ms)
	}
	open, _ := r.store.Todos(ctx, TodoFilter{ProjectID: p.ID, Status: "open"})
	if len(open) != 1 || open[0].TaskID != "" || open[0].Text != "split the importer" || open[0].QueuedAt != "" || open[0].AssignedTaskID != "" {
		t.Fatalf("the task's open todo is a plain open todo of the project, for the master to queue: %+v", open)
	}
	if es, _ := r.store.Log(ctx, LogFilter{ProjectID: p.ID}); len(es) != 1 || !strings.Contains(es[0].Text, "1 open todo(s) of task feat-one became the project's") {
		t.Fatalf("one line in the log says so: %+v", es)
	}
	if code, body := r.c.do("GET", "/api/tasks/feat-one/master", nil, nil); code != 200 || !strings.HasPrefix(body, "live\tsess-task\tbilling\t") {
		t.Fatalf("the task answers the master it holds: %d %q", code, body)
	}
	if t2, _ := r.store.Task(ctx, tk.ID); !strings.Contains(r.s.archivableHere(t2), "run the master of project billing (session sess-task)") {
		t.Fatalf("the panel's archive names the master: %q", r.s.archivableHere(t2))
	}
	if closed, _ := r.store.Todos(ctx, TodoFilter{TaskID: tk.ID}); len(closed) != 1 || closed[0].Status != "done" {
		t.Fatalf("a closed one stays with the task: %+v", closed)
	}

	register := func(id string, pid int) string {
		t.Helper()
		role, _, err := r.store.RegisterSession(ctx, NewSession{ID: id, Agent: "claude", Role: "task", TaskID: tk.ID, ProjectID: p.ID, PID: pid, Pane: "%1"})
		if err != nil {
			t.Fatal(err)
		}
		return role
	}
	if got := register("sess-task", os.Getpid()); got != "master" {
		t.Fatalf("compacting in the task folder, it is still the master: %q", got)
	}
	if m, _ := r.store.LiveMaster(ctx, p.ID, ""); m.ID != "sess-task" || m.TaskID != "" {
		t.Fatalf("and not the task's again: %+v", m)
	}
	if err := r.store.EndSession(ctx, "sess-task", "clear"); err != nil {
		t.Fatal(err)
	}
	if got := register("sess-2", os.Getpid()); got != "master" {
		t.Fatalf("a /clear in its process carries on as the master: %q", got)
	}
	tk, _ = r.store.Task(ctx, tk.ID)
	if m, ok := r.store.PromotedMaster(ctx, tk); !ok || m.ID != "sess-2" {
		t.Fatalf("the new session is the master promoted from the task: %+v", m)
	}
	if got := register("sess-2", os.Getpid()); got != "master" {
		t.Fatalf("and stays it when it compacts: %q", got)
	}
	if got := register("fresh", os.Getppid()); got != "task" {
		t.Fatalf("another agent in the task folder is the task's: %q", got)
	}
	if code, body := r.c.do("POST", "/api/tasks/feat-one/detach", url.Values{}, nil); code != 409 || !strings.Contains(body, "runs the master of project billing (session sess-2)") {
		t.Fatalf("the task cannot leave the project while it runs the master: %d %q", code, body)
	}
	if _, err := r.store.RetireMaster(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if got := register("sess-2", os.Getpid()); got != "task" {
		t.Fatalf("retired, it goes back to the task when it compacts: %q", got)
	}
	if err := r.store.DetachTask(ctx, tk.ID, ""); err != nil {
		t.Fatalf("with the master retired the task may leave: %v", err)
	}
}

func TestTurningATaskIntoAProjectRefusesWhatCannotBeTheMaster(t *testing.T) {
	r := newAnswerRig(t)
	ctx := context.Background()
	p, err := r.store.CreateProject(ctx, "billing", "")
	if err != nil {
		t.Fatal(err)
	}
	newTask := func(name string, sessions ...[2]string) {
		t.Helper()
		tk, err := r.store.CreateTask(ctx, NewTask{Name: name, Branch: name, ProjectID: p.ID})
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range sessions {
			if err := r.store.StartSession(ctx, NewSession{ID: x[0], Agent: x[1], Role: "task", TaskID: tk.ID, PID: os.Getpid()}); err != nil {
				t.Fatal(err)
			}
		}
	}
	newTask("idle")
	newTask("codex", [2]string{"cx", "codex"})
	newTask("two", [2]string{"a", "claude"}, [2]string{"b", "claude"})
	for _, c := range []struct{ task, session, want string }{
		{"idle", "", "has no live session"},
		{"codex", "", "no live Claude Code session"},
		{"codex", "cx", "only a Claude Code session"},
		{"two", "", "has 2 live Claude Code sessions"},
		{"two", "zz", "is not running in task"},
	} {
		code, body := r.c.do("POST", "/api/tasks/"+c.task+"/master", url.Values{"session": {c.session}}, nil)
		if code != 400 || !strings.Contains(body, c.want) {
			t.Errorf("%s %q: %d %q, want %q", c.task, c.session, code, body, c.want)
		}
	}
	if _, ok := r.store.LiveMaster(ctx, p.ID, ""); ok {
		t.Fatal("no refusal made a master")
	}
	if code, body := r.c.do("POST", "/api/tasks/two/master", url.Values{"session": {"b"}}, nil); code != 200 || !strings.HasPrefix(body, "b\t") {
		t.Fatalf("naming one of several: %d %q", code, body)
	}
	if code, _ := r.c.do("POST", "/t/two/project", url.Values{}, map[string]string{"X-Iwork-Session": "a"}); code != 403 {
		t.Fatalf("an agent cannot use the panel's form either: %d", code)
	}

	var b strings.Builder
	data := pageData{"T": Task{ID: "t1", Name: "loose"}, "JoinProjects": []Project{p}, "MasterCandidates": []Session{{ID: "a"}, {ID: "b"}}}
	if err := pages["task"].ExecuteTemplate(&b, "toproject", data); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`action="/t/t1/project"`, "<option>billing</option>", `name="name"`, `<option value="b">`} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("the form for a task in no project, with two sessions, lacks %s", want)
		}
	}
}

// The role is kept from the task folder only by the master promoted from that
// task, in its own process: not a pid or a pane that merely matches.
func TestOnlyTheMasterPromotedFromATaskKeepsTheRoleFromItsFolder(t *testing.T) {
	setup := func(t *testing.T, pid int) (*answerRig, Project, Task, Task) {
		r := newAnswerRig(t)
		ctx := context.Background()
		p, err := r.store.CreateProject(ctx, "billing", "")
		if err != nil {
			t.Fatal(err)
		}
		a, _ := r.store.CreateTask(ctx, NewTask{Name: "feat-a", Branch: "feat-a", ProjectID: p.ID})
		b, _ := r.store.CreateTask(ctx, NewTask{Name: "feat-b", Branch: "feat-b", ProjectID: p.ID})
		if err := r.store.StartSession(ctx, NewSession{ID: "m", Agent: "claude", Role: "task", TaskID: a.ID, PID: pid, Pane: "%1"}); err != nil {
			t.Fatal(err)
		}
		if _, err := r.store.TaskToMaster(ctx, a.ID, "m"); err != nil {
			t.Fatal(err)
		}
		return r, p, a, b
	}
	register := func(t *testing.T, r *answerRig, p Project, task Task, id string, pid int) string {
		t.Helper()
		role, _, err := r.store.RegisterSession(context.Background(), NewSession{ID: id, Agent: "claude", Role: "task", TaskID: task.ID, ProjectID: p.ID, PID: pid, Pane: "%1"})
		if err != nil {
			t.Fatal(err)
		}
		return role
	}
	ctx := context.Background()

	t.Run("a /clear in another task's folder", func(t *testing.T) {
		r, p, _, b := setup(t, os.Getpid())
		_ = r.store.EndSession(ctx, "m", "clear")
		if got := register(t, r, p, b, "n", os.Getpid()); got != "task" {
			t.Fatalf("the same pid from another task's folder: %q", got)
		}
	})
	t.Run("ended other than by /clear", func(t *testing.T) {
		r, p, a, _ := setup(t, os.Getpid())
		_ = r.store.EndSession(ctx, "m", "prompt_input_exit")
		if got := register(t, r, p, a, "n", os.Getpid()); got != "task" {
			t.Fatalf("an agent started after the master exited: %q", got)
		}
	})
	t.Run("a pane alone", func(t *testing.T) {
		r, p, a, _ := setup(t, 0)
		if got := register(t, r, p, a, "n", 0); got != "task" {
			t.Fatalf("the master's pane, with no pid to tell the process by: %q", got)
		}
	})
	t.Run("a stale live row", func(t *testing.T) {
		r, p, a, _ := setup(t, os.Getpid())
		if _, err := r.store.db.Exec(`UPDATE sessions SET state_at = '2020-01-01T00:00:00Z' WHERE id = 'm'`); err != nil {
			t.Fatal(err)
		}
		if got := register(t, r, p, a, "n", os.Getpid()); got != "task" {
			t.Fatalf("a pid that started after the master was last seen is another process: %q", got)
		}
	})
	t.Run("its own process", func(t *testing.T) {
		r, p, a, _ := setup(t, os.Getpid())
		if got := register(t, r, p, a, "n", os.Getpid()); got != "master" {
			t.Fatalf("a /clear whose end has not arrived yet: %q", got)
		}
	})
}

func TestAPromotionThatFailsLeavesTheOldMaster(t *testing.T) {
	r := newAnswerRig(t)
	ctx := context.Background()
	p, err := r.store.CreateProject(ctx, "billing", "")
	if err != nil {
		t.Fatal(err)
	}
	tk, _ := r.store.CreateTask(ctx, NewTask{Name: "feat-a", Branch: "feat-a", ProjectID: p.ID})
	if _, _, err := r.store.RegisterSession(ctx, NewSession{ID: "old", Agent: "claude", Role: "master", ProjectID: p.ID, PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	if err := r.store.StartSession(ctx, NewSession{ID: "new", Agent: "claude", Role: "task", TaskID: tk.ID, PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.AddTodo(ctx, Scope{TaskID: tk.ID}, "stays"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.db.Exec(`CREATE TRIGGER no_promotion BEFORE UPDATE OF role ON sessions WHEN NEW.id = 'new' BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.TaskToMaster(ctx, tk.ID, "new"); err == nil {
		t.Fatal("the promotion was refused")
	}
	if m, ok := r.store.LiveMaster(ctx, p.ID, ""); !ok || m.ID != "old" {
		t.Fatalf("the old master is still the master: %+v", m)
	}
	if ds, _ := r.store.Todos(ctx, TodoFilter{TaskID: tk.ID, Status: "open"}); len(ds) != 1 {
		t.Fatalf("and the task keeps its todo: %+v", ds)
	}
}

func TestARetiredMasterPromotedAgainKeepsItsTask(t *testing.T) {
	r := newAnswerRig(t)
	ctx := context.Background()
	p, err := r.store.CreateProject(ctx, "billing", "")
	if err != nil {
		t.Fatal(err)
	}
	tk, _ := r.store.CreateTask(ctx, NewTask{Name: "feat-a", Branch: "feat-a", ProjectID: p.ID})
	if err := r.store.StartSession(ctx, NewSession{ID: "m", Agent: "claude", Role: "task", TaskID: tk.ID, PID: os.Getpid(), Pane: "%1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.TaskToMaster(ctx, tk.ID, "m"); err != nil {
		t.Fatal(err)
	}
	if got := r.store.MasterTask(ctx, p.ID); got != "feat-a" {
		t.Fatalf("the project's master runs in feat-a: %q", got)
	}
	if _, err := r.store.RetireMaster(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if got := r.store.MasterTask(ctx, p.ID); got != "" {
		t.Fatalf("retired, it is no master to resurrect: %q", got)
	}
	if _, err := r.store.PromoteMaster(ctx, p.ID, "m"); err != nil {
		t.Fatal(err)
	}
	if m, ok := r.store.PromotedMaster(ctx, tk); !ok || m.ID != "m" {
		t.Fatalf("made the master again, it is still the one from feat-a: %+v", m)
	}
	role, _, err := r.store.RegisterSession(ctx, NewSession{ID: "m", Agent: "claude", Role: "task", TaskID: tk.ID, ProjectID: p.ID, PID: os.Getpid(), Pane: "%1"})
	if err != nil || role != "master" {
		t.Fatalf("compacting in the task folder keeps it the master: %q %v", role, err)
	}
	if code, body := r.c.do("GET", "/api/projects/billing/master", nil, nil); code != 200 || !strings.Contains(body, "task\tfeat-a\n") {
		t.Fatalf("the project's master names its task: %d %q", code, body)
	}
}
