package main

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// The builtins are seeded by migration 0016 and kept in Go for resets; the two
// must say the same.
func TestTheMigrationSeedsTheBuiltins(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	for _, b := range builtinAgentTypes {
		got, err := s.AgentType(ctx, b.Slug)
		if err != nil {
			t.Fatalf("%s: %v", b.Slug, err)
		}
		if !got.Builtin || got.Version != 1 || typeEdited(got) {
			t.Errorf("%s differs from its seed: %+v", b.Slug, got)
		}
	}
	for _, b := range builtinTemplates {
		got, err := s.TaskTemplate(ctx, b.Slug)
		if err != nil {
			t.Fatalf("%s: %v", b.Slug, err)
		}
		if !got.Builtin || templateEdited(got) {
			t.Errorf("%s differs from its seed: %+v", b.Slug, got)
		}
	}
	ts, _ := s.AgentTypes(ctx)
	tt, _ := s.TaskTemplates(ctx)
	if len(ts) != len(builtinAgentTypes) || len(tt) != len(builtinTemplates) || tt[0].Slug != defaultTemplateSlug {
		t.Fatalf("seeded %d types and %d templates, Default first: %+v", len(ts), len(tt), tt)
	}
	acc, _ := s.TaskTemplate(ctx, "accounting-work")
	if acc.Roles() != "Sparring partner (consult), Accounting validator (sign-off)" {
		t.Fatalf("accounting work: %q", acc.Roles())
	}
	if d := s.ScopeDefaults(ctx); d != (ScopeDefaults{MasterType: masterTypeSlug, InProject: defaultTemplateSlug, Standalone: defaultTemplateSlug}) {
		t.Fatalf("defaults: %+v", d)
	}
}

func TestAgentTypesAreEditedResetAndDeleted(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	sec := AgentType{Slug: "security-reviewer", Name: "Security reviewer", Instructions: "  Look for auth bypasses.\r\n", Agent: "claude",
		Effort: "high", Knowledge: Knowledge{Repos: []string{"api", "api", " "}}, Limits: Limits{MaxConsults: 5}}
	got, err := s.SaveAgentType(ctx, sec, true, "operator")
	if err != nil {
		t.Fatal(err)
	}
	if got.Instructions != "Look for auth bypasses." || got.Access != "read-only" || got.AnswerFormat != "free" ||
		!reflect.DeepEqual(got.Knowledge.Repos, []string{"api"}) || got.Version != 1 || got.Builtin || got.UpdatedBy != "operator" {
		t.Fatalf("saved: %+v", got)
	}
	if _, err := s.SaveAgentType(ctx, sec, true, "operator"); !errors.Is(err, ErrConflict) {
		t.Fatalf("a second create: %v", err)
	}
	for name, bad := range map[string]AgentType{
		"slug":   {Slug: "Bad Slug", Name: "x"},
		"name":   {Slug: "x"},
		"agent":  {Slug: "x", Name: "x", Agent: "gemini"},
		"effort": {Slug: "x", Name: "x", Effort: "huge"},
		"access": {Slug: "x", Name: "x", Access: "root"},
		"format": {Slug: "x", Name: "x", AnswerFormat: "json"},
		"model":  {Slug: "x", Name: "x", Model: "--dangerous"},
		"repo":   {Slug: "x", Name: "x", Knowledge: Knowledge{Repos: []string{"../etc"}}},
		"limits": {Slug: "x", Name: "x", Limits: Limits{MaxConsults: -1}},
	} {
		if _, err := s.SaveAgentType(ctx, bad, true, "operator"); !errors.Is(err, ErrInvalid) {
			t.Errorf("a bad %s was taken: %v", name, err)
		}
	}
	sec.Model = "claude-opus-5-5"
	if got, err = s.SaveAgentType(ctx, sec, false, "operator"); err != nil || got.Version != 2 || got.Model != "claude-opus-5-5" {
		t.Fatalf("an edit counts a version: %+v %v", got, err)
	}

	sp, _ := s.AgentType(ctx, "sparring-partner")
	sp.Agent = "claude"
	if got, _ = s.SaveAgentType(ctx, sp, false, "operator"); !typeEdited(got) || !got.Builtin {
		t.Fatalf("an edited builtin: %+v", got)
	}
	if got, err = s.ResetAgentType(ctx, "sparring-partner", "operator"); err != nil || typeEdited(got) || got.Agent != "codex" {
		t.Fatalf("reset: %+v %v", got, err)
	}
	if _, err := s.ResetAgentType(ctx, "security-reviewer", "operator"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a type of the operator's has no builtin to go back to: %v", err)
	}
	if err := s.DeleteAgentType(ctx, "sparring-partner"); !errors.Is(err, ErrConflict) {
		t.Fatalf("a builtin was deleted: %v", err)
	}
	if _, err := s.SaveTaskTemplate(ctx, TaskTemplate{Slug: "secure", Name: "Secure", Executor: executorTypeSlug,
		Members: []TemplateMember{{AgentType: "security-reviewer", Role: "sign-off"}}}, true, "operator"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteAgentType(ctx, "security-reviewer"); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "Secure") {
		t.Fatalf("a type a template uses was deleted: %v", err)
	}
	if err := s.DeleteTaskTemplate(ctx, "secure"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteAgentType(ctx, "security-reviewer"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AgentType(ctx, "security-reviewer"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("still there: %v", err)
	}
}

func TestTemplatesKeepTheirCompanionsInOrder(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	tmpl := TaskTemplate{Slug: "review-heavy", Name: "Review heavy", Executor: executorTypeSlug, Members: []TemplateMember{
		{AgentType: "accounting-validator", Role: "sign-off"}, {AgentType: "sparring-partner", Role: "consult"}}}
	got, err := s.SaveTaskTemplate(ctx, tmpl, true, "operator")
	if err != nil {
		t.Fatal(err)
	}
	if got.ExecutorName != "Task executor" || got.Roles() != "Accounting validator (sign-off), Sparring partner (consult)" {
		t.Fatalf("saved: %+v", got)
	}
	for name, bad := range map[string]TaskTemplate{
		"executor as companion": {Slug: "x", Name: "x", Executor: executorTypeSlug, Members: []TemplateMember{{AgentType: executorTypeSlug, Role: "consult"}}},
		"twice": {Slug: "x", Name: "x", Executor: executorTypeSlug, Members: []TemplateMember{
			{AgentType: "sparring-partner", Role: "consult"}, {AgentType: "sparring-partner", Role: "watch"}}},
		"a role":         {Slug: "x", Name: "x", Executor: executorTypeSlug, Members: []TemplateMember{{AgentType: "sparring-partner", Role: "boss"}}},
		"an unknown one": {Slug: "x", Name: "x", Executor: executorTypeSlug, Members: []TemplateMember{{AgentType: "nobody", Role: "consult"}}},
		"no executor":    {Slug: "x", Name: "x", Executor: "nobody"},
	} {
		if _, err := s.SaveTaskTemplate(ctx, bad, true, "operator"); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s was taken: %v", name, err)
		}
	}
	p, _ := s.CreateProject(ctx, "billing", "")
	if err := s.SetProjectTemplate(ctx, p.ID, "review-heavy"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetScopeDefaults(ctx, ScopeDefaults{MasterType: masterTypeSlug, InProject: "review-heavy", Standalone: defaultTemplateSlug}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteTaskTemplate(ctx, "review-heavy"); !errors.Is(err, ErrConflict) {
		t.Fatalf("a default was deleted: %v", err)
	}
	if err := s.DeleteTaskTemplate(ctx, defaultTemplateSlug); !errors.Is(err, ErrConflict) {
		t.Fatalf("a builtin was deleted: %v", err)
	}
	if err := s.SetScopeDefaults(ctx, ScopeDefaults{MasterType: masterTypeSlug, InProject: defaultTemplateSlug, Standalone: defaultTemplateSlug}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteTaskTemplate(ctx, "review-heavy"); err != nil {
		t.Fatal(err)
	}
	if got := s.ProjectTemplate(ctx, p.ID); got != "" {
		t.Fatalf("the project still names a deleted template: %q", got)
	}
	if err := s.SetScopeDefaults(ctx, ScopeDefaults{MasterType: "nobody", InProject: defaultTemplateSlug, Standalone: defaultTemplateSlug}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an unknown master type: %v", err)
	}
	if err := s.SetProjectTemplate(ctx, p.ID, "nobody"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an unknown project template: %v", err)
	}
}

// The template a task starts with: the one named, else its project's own, else
// the default for tasks in a project, else (no project) the one for tasks
// outside any.
func TestTheDefaultTemplateFollowsWhereTheTaskStarts(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	billing, _ := s.CreateProject(ctx, "billing", "")
	other, _ := s.CreateProject(ctx, "other", "")
	if got := s.DefaultTemplate(ctx, billing.ID, true); got != defaultTemplateSlug {
		t.Fatalf("nothing set: %s", got)
	}
	if err := s.SetScopeDefaults(ctx, ScopeDefaults{MasterType: masterTypeSlug, InProject: "sparring", Standalone: "accounting-work"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetProjectTemplate(ctx, billing.ID, "accounting-work"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		named, project string
		in             bool
		want           string
	}{
		{"", billing.ID, true, "accounting-work"},
		{"", other.ID, true, "sparring"},
		{"", "", true, "sparring"},
		{"", "", false, "accounting-work"},
		{"default", billing.ID, true, "default"},
	} {
		tmpl, exec, err := s.ResolveTemplate(ctx, c.named, c.project, c.in)
		if err != nil || tmpl.Slug != c.want || exec.Slug != executorTypeSlug {
			t.Errorf("%+v: %s %s %v", c, tmpl.Slug, exec.Slug, err)
		}
	}
	if _, _, err := s.ResolveTemplate(ctx, "nobody", "", false); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an unknown template: %v", err)
	}
	if _, err := s.db.Exec(`UPDATE settings SET value = 'gone' WHERE key = ?`, settingTemplateProject); err != nil {
		t.Fatal(err)
	}
	if got := s.DefaultTemplate(ctx, other.ID, true); got != defaultTemplateSlug {
		t.Fatalf("a default that is gone is passed over: %s", got)
	}
}

func TestATaskRecordsItsTemplateAndItsRole(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	p, _ := s.CreateProject(ctx, "billing", "")
	if _, err := s.CreateTask(ctx, NewTask{Name: "x", ProjectID: p.ID, Branch: "x", Template: "nobody"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an unknown template: %v", err)
	}
	task, err := s.CreateTask(ctx, NewTask{Name: "feat-ledger", ProjectID: p.ID, Branch: "feat/ledger", Template: "accounting-work"})
	if err != nil {
		t.Fatal(err)
	}
	if task.Template != "accounting-work" || task.AgentType != executorTypeSlug {
		t.Fatalf("recorded: %+v", task)
	}
	text, _ := s.TaskContext(ctx, task.ID, 0)
	if !strings.Contains(text, "template Accounting work; you are its Task executor") || strings.Contains(text, "Your role") {
		t.Fatalf("context:\n%s", text)
	}
	md, _ := s.Render(ctx, "task-context", &task, &p)
	if !strings.Contains(md, "- Template: Accounting work; you are its Task executor") || strings.Contains(md, "Your role") {
		t.Fatalf("task-context:\n%s", md)
	}

	exec, _ := s.AgentType(ctx, executorTypeSlug)
	exec.Instructions = "Write the ledger tests first."
	if _, err := s.SaveAgentType(ctx, exec, false, "operator"); err != nil {
		t.Fatal(err)
	}
	text, _ = s.TaskContext(ctx, task.ID, 0)
	if !strings.Contains(text, "Your role (Task executor):\n  Write the ledger tests first.") {
		t.Fatalf("context:\n%s", text)
	}
	md, _ = s.Render(ctx, "task-context", &task, &p)
	if !strings.Contains(md, "## Your role: Task executor\n\nWrite the ledger tests first.") {
		t.Fatalf("task-context:\n%s", md)
	}
	session, _ := s.Render(ctx, "task-session", &task, &p)
	if !strings.Contains(session, "This task runs the template 'Accounting work', and you are its Task executor") {
		t.Fatalf("task-session:\n%s", session)
	}

	old, _ := s.CreateTask(ctx, NewTask{Name: "feat-old", ProjectID: p.ID, Branch: "feat/old"})
	if md, _ := s.Render(ctx, "task-context", &old, &p); strings.Contains(md, "Template:") || strings.Contains(md, "Your role") {
		t.Fatalf("a task from before templates:\n%s", md)
	}

	master := s.MasterType(ctx)
	master.Instructions = "Plan in small tasks."
	if _, err := s.SaveAgentType(ctx, master, false, "operator"); err != nil {
		t.Fatal(err)
	}
	if md, _ := s.Render(ctx, "master-session", nil, &p); !strings.Contains(md, "Your role, as the project's Project master:\nPlan in small tasks.") {
		t.Fatalf("master-session:\n%s", md)
	}
}

func TestSpawnPassesTheTemplateBeforeTheOverrides(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	record := filepath.Join(dir, "args")
	stub := filepath.Join(dir, "iwork")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\n[ \"$1\" = --complete-repos ] && exit 0\nprintf '%s\\n' \"$@\" > "+record+"\necho started\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s, c := newTestServer(t, ServeConfig{AllowSpawn: true, IworkBin: stub})
	_ = s
	code, out := c.do("POST", "/new", url.Values{"branch": {"fix/ledger"}, "repos": {"accounting-api"}, "template": {"accounting-work"},
		"model": {"claude-sonnet-5-5"}}, nil)
	if code != 200 || !strings.Contains(out, "Started.") {
		t.Fatalf("start: %d\n%s", code, out)
	}
	b, _ := os.ReadFile(record)
	if got := strings.Join(strings.Fields(string(b)), " "); got != "--detach --template accounting-work --model claude-sonnet-5-5 fix/ledger -r accounting-api" {
		t.Fatalf("argv: %s", got)
	}
	if code, out := c.do("POST", "/new", url.Values{"branch": {"fix/x"}, "repos": {"api"}, "template": {"nobody"}}, nil); code != 200 || !strings.Contains(out, "no template nobody") {
		t.Fatalf("an unknown template: %d\n%s", code, out)
	}
	req := SpawnRequest{Branch: "fix/x", Repos: []string{"api"}, Template: "sparring", Effort: "high"}
	if got := req.command(); got != "iwork --detach --template sparring --effort high fix/x -r api" {
		t.Fatalf("command: %s", got)
	}
	if err := (SpawnRequest{Branch: "fix/x", Repos: []string{"api"}, Template: "--rm"}).validate(); err == nil {
		t.Fatal("a template that is not a slug was taken")
	}
	_ = ctx
}

func TestTheResolveEndpointAnswersBeforeAnyWorktree(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	p, _ := s.CreateProject(ctx, "billing", "")
	_ = s.SetProjectTemplate(ctx, p.ID, "accounting-work")
	for q, want := range map[string]string{
		"project=billing":                   "accounting-work\tAccounting work\ttask-executor\t\t\t",
		"project=newproject":                "default\tDefault\ttask-executor\t\t\t",
		"template=sparring&project=billing": "sparring\tSparring\ttask-executor\t\t\t",
		"":                                  "default\tDefault\ttask-executor\t\t\t",
	} {
		code, body := c.do("GET", "/api/task-templates/resolve?"+q, nil, nil)
		if code != 200 || body != want+"\n" {
			t.Errorf("%s: %d %q", q, code, body)
		}
	}
	exec, _ := s.AgentType(ctx, executorTypeSlug)
	exec.Agent, exec.Model, exec.Effort = "codex", "gpt-5-codex", "high"
	_, _ = s.SaveAgentType(ctx, exec, false, "operator")
	if _, body := c.do("GET", "/api/task-templates/resolve", nil, nil); body != "default\tDefault\ttask-executor\tcodex\tgpt-5-codex\thigh\n" {
		t.Fatalf("the executor's run: %q", body)
	}
	if code, body := c.do("GET", "/api/task-templates/resolve?template=nobody", nil, nil); code != 400 || !strings.Contains(body, "no template 'nobody'") {
		t.Fatalf("unknown: %d %s", code, body)
	}
	code, body := c.do("POST", "/api/tasks", url.Values{"name": {"feat-x"}, "branch": {"feat/x"}, "project": {"billing"}, "template": {"sparring"}, "agent_type": {executorTypeSlug}}, nil)
	if code != 201 {
		t.Fatalf("create: %d %s", code, body)
	}
	task, _ := s.ResolveTask(ctx, "feat-x")
	if task.Template != "sparring" || task.AgentType != executorTypeSlug {
		t.Fatalf("recorded: %+v", task)
	}
}

func TestOnlyTheOperatorChangesAgentTypes(t *testing.T) {
	s, c := newTestServer(t, ServeConfig{})
	ctx := context.Background()
	put := func(path, body string, hdr map[string]string) (int, string) {
		return c.doBody("PUT", path, body, hdr)
	}
	code, body := put("/api/agent-types/db-reviewer", `{"name":"DB reviewer","access":"can-test","answer_format":"verdict","limits":{"max_consults":3}}`, nil)
	if code != 201 || !strings.Contains(body, `"slug": "db-reviewer"`) {
		t.Fatalf("create: %d %s", code, body)
	}
	if code, _ := put("/api/agent-types/db-reviewer", `{"name":"DB"}`, map[string]string{"X-Iwork-Session": "sess-1"}); code != 403 {
		t.Fatalf("an agent changed a type: %d", code)
	}
	if code, body := put("/api/task-templates/db-work", `{"name":"DB work","executor":"task-executor","members":[{"agent_type":"db-reviewer","role":"sign-off"}]}`, nil); code != 201 {
		t.Fatalf("template: %d %s", code, body)
	}
	got, _ := s.TaskTemplate(ctx, "db-work")
	if got.Roles() != "DB reviewer (sign-off)" {
		t.Fatalf("members: %+v", got)
	}
	if code, body := c.do("DELETE", "/api/agent-types/db-reviewer", nil, nil); code != 409 {
		t.Fatalf("a type in use was deleted: %d %s", code, body)
	}
	if code, _ := c.do("POST", "/api/agent-types/sparring-partner/reset", nil, nil); code != 200 {
		t.Fatalf("reset: %d", code)
	}
	if code, body := c.do("GET", "/api/task-templates?format=json", nil, nil); code != 200 || !strings.Contains(body, `"master_type": "project-master"`) {
		t.Fatalf("list: %d %s", code, body)
	}
}

// A project has one master: only a session started as one claims the role,
// a second claim while one is live registers a plain project session, the
// master's own pane carries on as the master, and a take-over retires it.
func TestAProjectHasOneMaster(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	p, _ := s.CreateProject(ctx, "billing", "")
	register := func(id, role, pane string) string {
		code, body := c.do("POST", "/api/sessions", url.Values{"id": {id}, "role": {role}, "project": {"billing"}, "pane": {pane}}, nil)
		if code != 201 {
			t.Fatalf("%s: %d %s", id, code, body)
		}
		return body
	}
	if body := register("m1", "master", "%1"); body != "m1\tmaster\t\n" {
		t.Fatalf("the first master: %q", body)
	}
	body := register("m2", "master", "%2")
	if field(body, 1) != "project" || !strings.Contains(body, "already has a master: session m1") || !strings.Contains(body, "iwork master --take-over billing") {
		t.Fatalf("a second master: %q", body)
	}
	if body := register("p1", "project", "%5"); field(body, 1) != "project" {
		t.Fatalf("a plain session: %q", body)
	}
	if m, ok := s.LiveMaster(ctx, p.ID, ""); !ok || m.ID != "m1" {
		t.Fatalf("the master: %+v %v", m, ok)
	}
	code, text := c.do("GET", "/api/projects/billing/master", nil, nil)
	if code != 200 || !strings.Contains(text, "type\tproject-master\tclaude\t\t\n") || !strings.Contains(text, "live\tm1\t") {
		t.Fatalf("master info: %d %q", code, text)
	}

	// /clear in the master's pane is a new session id in the same pane.
	if body := register("m3", "master", "%1"); field(body, 1) != "master" {
		t.Fatalf("the master's own pane: %q", body)
	}
	if m, _ := s.LiveMaster(ctx, p.ID, ""); m.ID != "m3" {
		t.Fatalf("the master after /clear: %s", m.ID)
	}

	// With pids, the process decides: a claude the master runs in its own
	// pane is not the master, the master's own process after /clear is.
	other, _ := s.CreateProject(ctx, "ledger", "")
	pid, nested := strconv.Itoa(os.Getpid()), strconv.Itoa(os.Getppid())
	for _, r := range []struct{ id, pid, want string }{{"l1", pid, "master"}, {"l2", nested, "project"}, {"l3", pid, "master"}} {
		code, body := c.do("POST", "/api/sessions", url.Values{"id": {r.id}, "role": {"master"}, "project": {"ledger"}, "pane": {"%7"}, "pid": {r.pid}}, nil)
		if code != 201 || field(body, 1) != r.want {
			t.Fatalf("%s: %d %q", r.id, code, body)
		}
	}
	if m, _ := s.LiveMaster(ctx, other.ID, ""); m.ID != "l3" {
		t.Fatalf("the ledger's master: %s", m.ID)
	}

	if code, text := c.do("POST", "/api/projects/billing/master/retire", nil, nil); code != 200 || strings.TrimSpace(text) != "m3" {
		t.Fatalf("retire: %d %q", code, text)
	}
	if _, ok := s.LiveMaster(ctx, p.ID, ""); ok {
		t.Fatal("a retired master is still the master")
	}
	ss, _ := s.LiveSessions(ctx, SessionFilter{ProjectID: p.ID})
	roles := map[string]string{}
	for _, x := range ss {
		roles[x.ID] = x.Role
	}
	if roles["m3"] != "project" || roles["m1"] != "project" || roles["m2"] != "project" {
		t.Fatalf("retired, not stopped: %v", roles)
	}
	if body := register("m4", "master", "%9"); field(body, 1) != "master" {
		t.Fatalf("the master after a take-over: %q", body)
	}
	var agentType string
	_ = s.db.QueryRow(`SELECT agent_type FROM sessions WHERE id = 'm4'`).Scan(&agentType)
	if agentType != masterTypeSlug {
		t.Fatalf("the master's type: %q", agentType)
	}
	text, _ = s.ProjectContext(ctx, p.ID, "", 0)
	if !strings.Contains(text, "Master: live on ") || !strings.Contains(text, "session m4") {
		t.Fatalf("context names the master:\n%s", text)
	}
}

func TestNowAsksForAMasterWhereTasksRunWithoutOne(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{AllowSpawn: true, IworkBin: "/bin/true"})
	p, _ := s.CreateProject(ctx, "billing", "")
	task, _ := s.CreateTask(ctx, NewTask{Name: "feat-a", ProjectID: p.ID, Branch: "feat/a"})
	_, _ = s.CreateProject(ctx, "quiet", "")
	if err := s.StartSession(ctx, NewSession{ID: "t1", Role: "task", TaskID: task.ID}); err != nil {
		t.Fatal(err)
	}
	if err := s.StartSession(ctx, NewSession{ID: "p1", Role: "project", ProjectID: p.ID}); err != nil {
		t.Fatal(err)
	}
	_, page := c.do("GET", "/", nil, nil)
	if !strings.Contains(page, "has no master") || !strings.Contains(page, `hx-post="/p/`+p.ID+`/master"`) || strings.Contains(page, ">quiet</a> has no master") {
		t.Fatalf("the inbox:\n%s", page)
	}
	if err := s.StartSession(ctx, NewSession{ID: "m1", Role: "master", ProjectID: p.ID}); err != nil {
		t.Fatal(err)
	}
	if _, page := c.do("GET", "/", nil, nil); strings.Contains(page, "has no master") {
		t.Fatal("a project with a master is still asked for one")
	}
}

func TestThePanelEditsAgentsAndTemplates(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	hx := map[string]string{"HX-Request": "true"}
	if code, page := c.do("GET", "/agents", nil, nil); code != 200 || !strings.Contains(page, "Accounting validator") || !strings.Contains(page, "Accounting work") {
		t.Fatalf("the page: %d", code)
	}
	code, _ := c.do("POST", "/agents/types/new", url.Values{"slug": {"db-reviewer"}, "name": {"DB reviewer"}, "instructions": {"Check the indexes."},
		"access": {"can-test"}, "answer_format": {"verdict"}, "repos": {"api, web"}, "max_consults": {"4"}}, hx)
	if code != 204 {
		t.Fatalf("create a type: %d", code)
	}
	got, _ := s.AgentType(ctx, "db-reviewer")
	if got.Access != "can-test" || !reflect.DeepEqual(got.Knowledge.Repos, []string{"api", "web"}) || got.Limits.MaxConsults != 4 {
		t.Fatalf("the type: %+v", got)
	}
	if code, _ := c.do("POST", "/agents/types/db-reviewer", url.Values{"name": {"DB reviewer"}, "agent": {"gemini"}}, hx); code != 400 {
		t.Fatalf("a bad agent: %d", code)
	}
	code, _ = c.do("POST", "/agents/templates/new", url.Values{"slug": {"db-work"}, "name": {"DB work"}, "executor": {executorTypeSlug},
		"member_type": {"sparring-partner", "db-reviewer", ""}, "member_role": {"consult", "sign-off", "consult"}, "member_pos": {"2", "1", "3"}}, hx)
	if code != 204 {
		t.Fatalf("create a template: %d", code)
	}
	tmpl, _ := s.TaskTemplate(ctx, "db-work")
	if tmpl.Roles() != "DB reviewer (sign-off), Sparring partner (consult)" {
		t.Fatalf("reordered by position: %s", tmpl.Roles())
	}
	if code, page := c.do("GET", "/agents/templates/db-work", nil, nil); code != 200 || !strings.Contains(page, `name="member_type"`) {
		t.Fatalf("the template's page: %d", code)
	}
	if code, _ := c.do("POST", "/agents/defaults", url.Values{"master_type": {masterTypeSlug}, "in_project": {"db-work"}, "outside": {"default"}}, hx); code != 204 {
		t.Fatalf("defaults: %d", code)
	}
	if d := s.ScopeDefaults(ctx); d.InProject != "db-work" {
		t.Fatalf("defaults: %+v", d)
	}
	p, _ := s.CreateProject(ctx, "billing", "")
	if code, _ := c.do("POST", "/p/billing/template", url.Values{"template": {"accounting-work"}}, hx); code != 204 {
		t.Fatalf("project template: %d", code)
	}
	if s.ProjectTemplate(ctx, p.ID) != "accounting-work" {
		t.Fatal("the project's template was not set")
	}
	if _, page := c.do("GET", "/new?project=billing", nil, nil); !strings.Contains(page, `<option value="accounting-work" selected>`) ||
		!strings.Contains(page, `data-template="accounting-work" selected>billing`) {
		t.Fatalf("New task preselects the project's template:\n%s", page)
	}
	if code, _ := c.do("POST", "/agents/types/db-reviewer/delete", nil, hx); code != 400 {
		t.Fatalf("a type in a template was deleted: %d", code)
	}
	if code, _ := c.do("POST", "/agents/types/new", url.Values{"slug": {"x"}, "name": {"X"}}, map[string]string{"X-Iwork-Session": "s1"}); code != 403 {
		t.Fatalf("an agent made a type: %d", code)
	}
}

func TestProposalsCarryATemplate(t *testing.T) {
	r := newMCPRig(t, "")
	ctx := context.Background()
	text, isErr := r.call("propose_task", map[string]any{"branch": "fix/ledger", "repos": []string{"accounting-api"}, "message": "Fix rounding.",
		"brief": "b", "model": "claude-opus-5-5", "effort": "high", "why": "money", "template": "accounting-work"}, nil)
	if isErr {
		t.Fatalf("propose: %s", text)
	}
	acts, _ := r.s.Actions(ctx, r.thread)
	if len(acts) != 1 || acts[0].Task.Template != "accounting-work" || acts[0].Task.request().Template != "accounting-work" {
		t.Fatalf("stored: %+v", acts)
	}
	if text, isErr := r.call("propose_task", map[string]any{"branch": "fix/x", "repos": []string{"api"}, "template": "nobody"}, nil); !isErr ||
		!strings.Contains(text, "no template 'nobody'; the templates are default") {
		t.Fatalf("an unknown template: %s", text)
	}
	if err := r.s.SetActionChoice(ctx, acts[0].ID, "sparring", "claude-sonnet-5-5", "medium"); err != nil {
		t.Fatal(err)
	}
	a, _ := r.s.Action(ctx, acts[0].ID)
	if a.Task.Template != "sparring" || a.Task.Model != "claude-sonnet-5-5" {
		t.Fatalf("changed in the tray: %+v", a.Task)
	}
	v := r.c
	_ = v
	view := (&Server{store: r.s}).actionView(a, true, mustTemplates(t, r.s))
	if view.TemplateName != "Sparring" {
		t.Fatalf("the tray shows %q", view.TemplateName)
	}
}

func mustTemplates(t *testing.T, s *Store) []TaskTemplate {
	t.Helper()
	ts, err := s.TaskTemplates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

// 0016 adds agent types and templates, and widens the session roles: a v15
// database comes up with the builtins, keeps its sessions and searches, and
// takes a plain project session.
func TestAV15DatabaseGainsAgentTypes(t *testing.T) {
	body, err := os.ReadFile("testdata/db/v15.db")
	if err != nil {
		t.Skip("no v15 fixture")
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
	if ts, _ := s.AgentTypes(ctx); len(ts) != len(builtinAgentTypes) {
		t.Fatalf("%d types", len(ts))
	}
	var sessions, searches int
	_ = s.db.QueryRow(`SELECT count(*) FROM sessions`).Scan(&sessions)
	_ = s.db.QueryRow(`SELECT count(*) FROM search_log`).Scan(&searches)
	if sessions == 0 || searches == 0 {
		t.Fatalf("%d sessions, %d searches", sessions, searches)
	}
	p := mustProject(t, s, "billing")
	if err := s.StartSession(ctx, NewSession{ID: "plain", Role: "project", ProjectID: p.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordSearch(ctx, SearchRecord{Source: "cli", Actor: "agent", SessionID: "plain", ProjectID: p.ID, Role: "project", Query: "x", Scope: "project"}); err != nil {
		t.Fatal(err)
	}
	two, _ := s.ResolveTask(ctx, "feat-two")
	if two.Template != "" || two.AgentType != "" {
		t.Fatalf("a task from before templates: %+v", two)
	}
}
