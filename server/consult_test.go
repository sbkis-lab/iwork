package main

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stubCompanion keeps each prompt it gets and answers with the file's text.
const stubCompanion = `#!/bin/sh
n=$(ls "$STUB_DIR" | grep -c '^consult-prompt')
cat > "$STUB_DIR/consult-prompt-$n"
printf '{"type":"result","subtype":"success","result":"Use the existing ledger helper (answer %s).","total_cost_usd":0.05}\n' "$n"
`

// ask starts a consult and waits for it, as iwork consult does.
func ask(t *testing.T, s *Server, req consultRequest) (Consult, error) {
	t.Helper()
	c, err := s.startConsult(context.Background(), req)
	if err != nil {
		return c, err
	}
	for range 500 {
		if c, err = s.store.Consult(context.Background(), c.ID); err != nil || c.State != "running" {
			return c, err
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("consult %s never finished", c.Ref())
	return c, nil
}

func TestAConsultAsksATaskCompanion(t *testing.T) {
	r := newAnswerRig(t)
	ctx := context.Background()
	stub := filepath.Join(r.dir, "stub")
	writeFiles(t, r.dir, map[string]string{"bin/companion": stubCompanion, "tasks/fix-y/api/ledger.go": "package api\n", "stub/.keep": ""})
	if err := os.Chmod(filepath.Join(r.dir, "bin", "companion"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STUB_DIR", stub)
	r.s.config.Classifier.Claude = filepath.Join(r.dir, "bin", "companion")
	sp, err := r.store.AgentType(ctx, "sparring-partner")
	if err != nil {
		t.Fatal(err)
	}
	sp.Agent, sp.Model, sp.Limits.MaxConsults = "claude", "claude-sonnet-5-5", 2
	if _, err := r.store.SaveAgentType(ctx, sp, false, "operator"); err != nil {
		t.Fatal(err)
	}
	plain, err := r.store.CreateTask(ctx, NewTask{Name: "plain", Branch: "plain", Path: filepath.Join(r.dir, "tasks", "fix-y")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ask(t, r.s, consultRequest{Task: plain, Agent: "sparring-partner", Question: "Which helper?"}); err == nil || !strings.Contains(err.Error(), "no companions") {
		t.Errorf("a task without companions: %v", err)
	}
	tk, err := r.store.CreateTask(ctx, NewTask{Name: "fix-y", Branch: "fix-y", Path: filepath.Join(r.dir, "tasks", "fix-y"), Template: "sparring"})
	if err != nil {
		t.Fatal(err)
	}
	if text, _ := r.store.TaskContext(ctx, tk.ID, 0); !strings.Contains(text, "sparring-partner (Sparring partner, consult; 0 of 2 used)") {
		t.Errorf("the context names the companion: %s", text)
	}
	if _, err := ask(t, r.s, consultRequest{Task: tk, Agent: "accounting-validator", Question: "Is it right?"}); err == nil || !strings.Contains(err.Error(), "it can consult sparring-partner") {
		t.Errorf("a type the template does not name: %v", err)
	}
	c, err := ask(t, r.s, consultRequest{Task: tk, Agent: "Sparring partner", Question: "Should I write a new ledger helper?"})
	if err != nil || c.State != "done" || !strings.Contains(c.Answer, "existing ledger helper") || c.CostUSD != 0.05 {
		t.Fatalf("%v %+v", err, c)
	}
	if _, err := ask(t, r.s, consultRequest{Task: tk, Agent: "sparring-partner", Question: "And the migration?"}); err != nil {
		t.Fatal(err)
	}
	second, _ := os.ReadFile(filepath.Join(stub, "consult-prompt-1"))
	if !strings.Contains(string(second), "Should I write a new ledger helper?") || !strings.Contains(string(second), "And the migration?") {
		t.Errorf("the second consult carries the first: %s", second)
	}
	if _, err := ask(t, r.s, consultRequest{Task: tk, Agent: "sparring-partner", Question: "One more?"}); err == nil || !strings.Contains(err.Error(), "used its 2 consults") {
		t.Errorf("the limit: %v", err)
	}
	if !strings.Contains(string(second), "</question-") || strings.Contains(string(second), "<question>") {
		t.Errorf("the material is fenced with the prompt's own tags: %s", second)
	}
	cs, _ := r.store.Consults(ctx, ConsultFilter{TaskID: tk.ID})
	if len(cs) != 2 || cs[0].TaskName != "fix-y" || cs[0].TypeName != "Sparring partner" {
		t.Errorf("the log: %+v", cs)
	}
	if _, page := r.c.do("GET", "/agents/consults", nil, nil); !strings.Contains(page, "And the migration?") || !strings.Contains(page, "existing ledger helper") {
		t.Errorf("the consult log page: %.2000s", page)
	}
}

func TestAConsultTheServerStoppedDuringIsFailed(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	id, err := s.startConsult(ctx, Consult{TaskID: "t1", AgentType: "sparring-partner", Question: "?"})
	if err != nil {
		t.Fatal(err)
	}
	s.failStaleConsults(ctx)
	if c, _ := s.Consult(ctx, id); c.State != "failed" || !strings.Contains(c.Error, "server stopped") {
		t.Errorf("%+v", c)
	}
	if used, running, _ := s.consultCount(ctx, ConsultFilter{TaskID: "t1", AgentType: "sparring-partner"}); used != 0 || running != 0 {
		t.Errorf("a lost consult is not charged: %d %d", used, running)
	}
	if _, _, err := s.consultCount(ctx, ConsultFilter{AgentType: "sparring-partner"}); err == nil {
		t.Error("a count names a task or a plan")
	}
}

// planRig is a project with a workspace on this machine and a plan made with
// a template whose analyzer may answer twice and must have answered before
// the plan is ready.
func planRig(t *testing.T) (*answerRig, Plan, string) {
	t.Helper()
	r := newAnswerRig(t)
	ctx := context.Background()
	stub := filepath.Join(r.dir, "stub")
	writeFiles(t, r.dir, map[string]string{"bin/companion": stubCompanion, "projects/billing/CLAUDE.md": "# billing\n", "stub/.keep": ""})
	if err := os.Chmod(filepath.Join(r.dir, "bin", "companion"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STUB_DIR", stub)
	r.s.config.Classifier.Claude = filepath.Join(r.dir, "bin", "companion")
	proj, err := r.store.CreateProject(ctx, "billing", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.store.RegisterWorkspace(ctx, proj.ID, filepath.Join(r.dir, "projects", "billing")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.SavePlanTemplate(ctx, PlanTemplate{Slug: "checked", Name: "Checked", Lead: planLeadSlug,
		Companions: []PlanCompanion{{AgentType: planAnalyzerSlug, Max: 2}}, ReadyNeeds: planAnalyzerSlug}, true, "operator"); err != nil {
		t.Fatal(err)
	}
	p, err := r.store.CreatePlan(ctx, Scope{ProjectID: proj.ID}, "Paid plans", "checked")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.AddStory(ctx, p.ID, StoryEdit{Actor: ptr("Tenant"), Title: ptr("pays by card"), Change: ptr("new"), Today: ptr("pays by transfer only")}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.PutPlanSection(ctx, Scope{ProjectID: proj.ID}, p.ID, "today", []byte("# Today\n\nInvoices are paid by transfer.\n")); err != nil {
		t.Fatal(err)
	}
	return r, p, stub
}

func TestALeadConsultsItsPlansCompanions(t *testing.T) {
	r, p, stub := planRig(t)
	ctx := context.Background()
	if _, err := ask(t, r.s, consultRequest{Plan: &p, Agent: "sparring-partner", Question: "Sound?"}); err == nil || !strings.Contains(err.Error(), "it can consult plan-analyzer") {
		t.Errorf("a companion the plan template does not name: %v", err)
	}
	if _, err := ask(t, r.s, consultRequest{Plan: &p, Agent: "plan-analyzer", Question: "Sound?", Attach: ConsultAttach{Diff: true}}); err == nil || !strings.Contains(err.Error(), "a plan has none") {
		t.Errorf("a plan has no diff to attach: %v", err)
	}
	if v, _ := r.store.PlanView(ctx, p.ID); v.Ready[len(v.Ready)-1].OK || !strings.Contains(v.Ready[len(v.Ready)-1].Check, "Plan analyzer has reviewed the plan as it is now") {
		t.Errorf("before the analyzer answers, the plan is not ready: %+v", v.Ready)
	}
	c, err := ask(t, r.s, consultRequest{Plan: &p, Agent: "Plan analyzer", Question: "Does today hold?"})
	if err != nil || c.State != "done" || c.PlanID != p.ID || c.TaskID != "" || c.Template != "checked" || !strings.Contains(c.Answer, "existing ledger helper") {
		t.Fatalf("%v %+v", err, c)
	}
	prompt, _ := os.ReadFile(filepath.Join(stub, "consult-prompt-0"))
	for _, want := range []string{"the lead of a plan consults", "Plan p1: Paid plans", "pays by transfer only", "Invoices are paid by transfer.", "You read; you never edit", "The lead asks:", "Its steps name no repository yet"} {
		if !strings.Contains(string(prompt), want) {
			t.Errorf("the prompt lacks %q: %s", want, prompt)
		}
	}
	if v, _ := r.store.PlanView(ctx, p.ID); !v.Ready[len(v.Ready)-1].OK {
		t.Errorf("an answer from the analyzer meets its rule: %+v", v.Ready)
	}
	if _, err := ask(t, r.s, consultRequest{Plan: &p, Agent: "plan-analyzer", Question: "And the steps?"}); err != nil {
		t.Fatal(err)
	}
	second, _ := os.ReadFile(filepath.Join(stub, "consult-prompt-1"))
	if !strings.Contains(string(second), "Does today hold?") || !strings.Contains(string(second), "consulted you before in this plan") {
		t.Errorf("the second consult carries the first: %s", second)
	}
	if _, err := ask(t, r.s, consultRequest{Plan: &p, Agent: "plan-analyzer", Question: "Once more?"}); err == nil || !strings.Contains(err.Error(), "this plan has used its 2 consults") {
		t.Errorf("the cap: %v", err)
	}
	other, err := r.store.CreatePlan(ctx, Scope{ProjectID: p.ProjectID}, "Refunds", "checked")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ask(t, r.s, consultRequest{Plan: &other, Agent: "plan-analyzer", Question: "Refunds?"}); err != nil {
		t.Errorf("the cap is counted per plan: %v", err)
	}
	if cs, _ := r.store.Consults(ctx, ConsultFilter{PlanID: p.ID}); len(cs) != 2 || cs[0].PlanTitle != "Paid plans" {
		t.Errorf("the plan's consults: %+v", cs)
	}
	if _, page := r.c.do("GET", "/plans/1", nil, nil); !strings.Contains(page, "Does today hold?") || !strings.Contains(page, "existing ledger helper") || !strings.Contains(page, "Plan analyzer 2 of 2") {
		t.Errorf("the plan page shows its consults: %.3000s", page)
	}
	if _, page := r.c.do("GET", "/agents/consults", nil, nil); !strings.Contains(page, `href="/plans/1">plan p1</a>`) {
		t.Errorf("the consult log names the plan: %.3000s", page)
	}
	if text, _ := r.store.RenderPlanSession(ctx, p.ID); !strings.Contains(text, "plan-analyzer (Plan analyzer; 2 of 2 used)") || !strings.Contains(text, "Plan analyzer has reviewed the\nplan as it is now") {
		t.Errorf("the lead's context lists its companions and the rule: %s", text)
	}
	if text, _ := r.store.RenderPlanSession(ctx, p.ID); !strings.Contains(text, "  task-executor:") || strings.Contains(text, "  plan-analyzer:") || strings.Contains(text, "  project-master:") {
		t.Errorf("a step runs as a type a task can, not a role or a companion: %s", text)
	}
	if _, err := r.store.AddStep(ctx, p.ID, StepEdit{Title: ptr("check it"), AgentType: ptr(planAnalyzerSlug)}); !errors.Is(err, ErrInvalid) {
		t.Errorf("a companion is not a step's type: %v", err)
	}
	if _, err := r.store.AddStep(ctx, p.ID, StepEdit{Title: ptr("review it"), AgentType: ptr(reviewMasterSlug)}); !errors.Is(err, ErrInvalid) {
		t.Errorf("a review master is not a step's type: %v", err)
	}
}

func TestALeadsConsultReachesTheServerWithItsPlan(t *testing.T) {
	r, p, _ := planRig(t)
	ctx := context.Background()
	for _, n := range []NewSession{{ID: "lead", PlanID: p.ID}, {ID: "stray"}} {
		n.Agent, n.Role, n.ProjectID, n.PID = "claude", "project", p.ProjectID, os.Getpid()
		if _, _, err := r.store.RegisterSession(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	form := url.Values{"project": {"billing"}, "plan": {p.Ref()}, "agent": {"plan-analyzer"}, "question": {"Holds?"}}
	if code, body := r.c.do("POST", "/api/consult", form, map[string]string{"X-Iwork-Session": "stray"}); code != 403 || !strings.Contains(body, "not its lead") {
		t.Fatalf("a session that does not lead the plan: %d %s", code, body)
	}
	code, body := r.c.do("POST", "/api/consult", form, map[string]string{"X-Iwork-Session": "lead"})
	if code != 202 || strings.TrimSpace(body) != "c1" {
		t.Fatalf("a lead's consult: %d %s", code, body)
	}
	for range 500 {
		if code, body = r.c.do("GET", "/api/consults/c1", nil, nil); code != 202 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if code != 200 || !strings.Contains(body, "Plan analyzer answers") {
		t.Fatalf("its answer: %d %s", code, body)
	}
	if code, body := r.c.do("POST", "/api/consult", url.Values{"project": {"billing"}, "agent": {"plan-analyzer"}, "question": {"Holds?"}}, nil); code != 400 || !strings.Contains(body, "plan's lead") {
		t.Errorf("a project session that is no lead: %d %s", code, body)
	}
	if _, err := r.store.EditPlan(context.Background(), p.ID, PlanEdit{State: ptr("dropped")}); err != nil {
		t.Fatal(err)
	}
	if code, body := r.c.do("POST", "/api/consult", url.Values{"project": {"billing"}, "plan": {p.Ref()}, "agent": {"plan-analyzer"}, "question": {"Holds?"}}, nil); code != 409 {
		t.Errorf("a dropped plan consults nobody: %d %s", code, body)
	}
}
