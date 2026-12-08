package main

import (
	"context"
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
	if used, running, _ := s.consultsUsed(ctx, "t1", "sparring-partner"); used != 0 || running != 0 {
		t.Errorf("a lost consult is not charged: %d %d", used, running)
	}
}
