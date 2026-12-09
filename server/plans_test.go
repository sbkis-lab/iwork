package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

func ptr[T any](v T) *T { return &v }

func TestAPlanIsReadyOnlyWhenItsStoriesStepsAndQuestionsAre(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	proj, _ := s.CreateProject(ctx, "billing", "")
	p, err := s.CreatePlan(ctx, Scope{ProjectID: proj.ID}, "Paid plans", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreatePlan(ctx, Scope{}, "no project", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a plan belongs to a project: %v", err)
	}
	ready := func() PlanView {
		t.Helper()
		v, err := s.PlanView(ctx, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if v := ready(); v.IsReady() || len(v.Ready) != 4 {
		t.Fatalf("an empty plan is not ready: %+v", v.Ready)
	}

	st, err := s.AddStory(ctx, p.ID, StoryEdit{Actor: ptr("Tenant"), Title: ptr("pays by card"), Change: ptr("new")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddStory(ctx, p.ID, StoryEdit{Actor: ptr("Tenant"), Title: ptr("x"), Change: ptr("better")}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a story's change is one of four: %v", err)
	}
	if _, err := s.AddCriterion(ctx, p.ID, CriterionEdit{Story: &st.ID, Text: ptr("Given a card, when paying, then it is charged")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddCriterion(ctx, p.ID, CriterionEdit{Text: ptr("Docs updated")}); err != nil {
		t.Fatal(err)
	}
	one, _ := s.AddStep(ctx, p.ID, StepEdit{Title: ptr("schema"), Brief: ptr("Add the tables."), DoD: ptr("migrated"), Repos: ptr("rent-api"), Size: ptr("small")})
	two, _ := s.AddStep(ctx, p.ID, StepEdit{Title: ptr("ui"), Brief: ptr("Add the page.")})
	if _, err := s.AddStep(ctx, p.ID, StepEdit{Title: ptr("x"), Size: ptr("huge")}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a size is small, medium or large: %v", err)
	}

	if _, err := s.AddLink(ctx, p.ID, fmt.Sprintf("step:%d", two.ID), "depends-on", fmt.Sprintf("step:%d", one.ID), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddLink(ctx, p.ID, fmt.Sprintf("step:%d", one.ID), "depends_on", fmt.Sprintf("step:%d", two.ID), ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("a cycle of dependencies is refused: %v", err)
	}
	if _, err := s.AddLink(ctx, p.ID, fmt.Sprintf("step:%d", one.ID), "covers", "story:999", ""); !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "has no story 999") {
		t.Fatalf("a link to a story the plan does not have: %v", err)
	}
	if _, err := s.AddLink(ctx, p.ID, fmt.Sprintf("step:%d", one.ID), "covers", fmt.Sprintf("story:%d", st.ID), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutPlanSection(ctx, Scope{ProjectID: proj.ID}, p.ID, "why", []byte("# Why\n\nMoney.\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddLink(ctx, p.ID, fmt.Sprintf("step:%d", one.ID), "builds_on", "section:why", ""); err != nil {
		t.Fatal(err)
	}

	lead := Scope{ProjectID: proj.ID, PlanID: p.ID}
	q, err := s.CreateTodo(ctx, lead, NewTodo{Text: "Stripe or Adyen?", Kind: "decide"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendLog(ctx, lead, "decision", "chose cards first because most tenants have one"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendLog(ctx, Scope{ProjectID: proj.ID}, "decision", "not the plan's"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddLink(ctx, p.ID, fmt.Sprintf("step:%d", two.ID), "depends_on", "todo:"+q.Handle, ""); err != nil {
		t.Fatal(err)
	}

	v := ready()
	if len(v.Decisions) != 1 || len(v.Questions) != 1 || len(v.Questions[0].Blocks) != 1 {
		t.Fatalf("the plan's own decisions and questions, and what the question blocks: %+v %+v", v.Decisions, v.Questions)
	}
	if len(v.Stories) != 1 || len(v.Stories[0].Criteria) != 1 || len(v.DoD) != 1 {
		t.Fatalf("criteria go under their story or the feature's DoD: %+v %+v", v.Stories, v.DoD)
	}
	if b := v.Steps[0].BuildsOn; len(b) != 1 || b[0].Ref != "section:why" {
		t.Fatalf("a section link names the section: %+v", b)
	}
	if v.IsReady() || v.Ready[0].OK != true || v.Ready[1].OK || v.Ready[2].OK {
		t.Fatalf("the open question and step 2's missing DoD hold it back: %+v", v.Ready)
	}
	if !strings.Contains(v.Text(), "Ready to execute: not yet") || !strings.Contains(v.Text(), "no definition of done") {
		t.Fatalf("show says what is missing:\n%s", v.Text())
	}

	if err := s.EditStep(ctx, p.ID, two.ID, StepEdit{DoD: ptr("page renders")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetTodoStatus(ctx, lead, q.Handle, "done", 0); err != nil {
		t.Fatal(err)
	}
	if v := ready(); v.IsReady() || !strings.Contains(v.Text(), "no answer from Plan analyzer since the plan last changed") {
		t.Fatalf("the default template waits for the analyzer: %+v", v.Ready)
	}
	analyzed(t, s, p)
	if v := ready(); !v.IsReady() {
		t.Fatalf("with the question answered, the DoD written and the analyzer heard it is ready: %+v", v.Ready)
	}
	clockAt(s, time.Now().Add(time.Hour))
	if err := s.EditStep(ctx, p.ID, two.ID, StepEdit{Brief: ptr("Render the page.")}); err != nil {
		t.Fatal(err)
	}
	if v := ready(); v.IsReady() || v.Ready[3].OK {
		t.Fatalf("a change after the analyzer's answer needs another: %+v", v.Ready)
	}
	analyzed(t, s, p)
	if v := ready(); !v.IsReady() {
		t.Fatalf("the analyzer has read the plan as it is now: %+v", v.Ready)
	}

	if err := s.RemoveStep(ctx, p.ID, one.ID); err != nil {
		t.Fatal(err)
	}
	if v := ready(); len(v.Steps[0].DependsOn) != 1 || v.Steps[0].DependsOn[0].Kind != "todo" {
		t.Fatalf("removing a step drops the links to and from it: %+v", v.Steps[0].DependsOn)
	}

	if _, err := s.EditPlan(ctx, p.ID, PlanEdit{State: ptr("approved")}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("approving waits for its ready check: %v", err)
	}
	if _, err := s.EditPlan(ctx, p.ID, PlanEdit{State: ptr("dropped")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddStory(ctx, p.ID, StoryEdit{Actor: ptr("a"), Title: ptr("b"), Change: ptr("new")}); !errors.Is(err, ErrConflict) {
		t.Fatalf("a dropped plan is closed: %v", err)
	}
	if ps, _ := s.Plans(ctx, PlanFilter{ProjectID: proj.ID, Open: true}); len(ps) != 0 {
		t.Fatalf("a dropped plan is not open: %+v", ps)
	}
}

// analyzed records a done consult of the plan analyzer, as if the lead had
// asked it now.
func analyzed(t *testing.T, s *Store, p Plan) {
	t.Helper()
	ctx := context.Background()
	id, err := s.startConsult(ctx, Consult{PlanID: p.ID, ProjectID: p.ProjectID, AgentType: planAnalyzerSlug, Question: "Holds?", Agent: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.finishConsult(ctx, id, "Holds.", 0, time.Second, nil); err != nil {
		t.Fatal(err)
	}
}

func TestItemsKeepTheirPlaceWhenOneMoves(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	proj, _ := s.CreateProject(ctx, "billing", "")
	p, _ := s.CreatePlan(ctx, Scope{ProjectID: proj.ID}, "Order", "")
	var ids []int64
	for _, n := range []string{"a", "b", "c"} {
		st, err := s.AddStep(ctx, p.ID, StepEdit{Title: ptr(n)})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, st.ID)
	}
	if err := s.EditStep(ctx, p.ID, ids[2], StepEdit{Position: ptr(1)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddStep(ctx, p.ID, StepEdit{Title: ptr("d"), Position: ptr(2)}); err != nil {
		t.Fatal(err)
	}
	v, _ := s.PlanView(ctx, p.ID)
	var got []string
	for _, st := range v.Steps {
		got = append(got, fmt.Sprintf("%s%d", st.Title, st.Position))
	}
	if strings.Join(got, " ") != "c1 d2 a3 b4" {
		t.Fatalf("order: %v", got)
	}
}

func TestAPlanLeadIsAProjectSessionAndNeverTheMaster(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	proj, _ := s.CreateProject(ctx, "billing", "")
	p, _ := s.CreatePlan(ctx, Scope{ProjectID: proj.ID}, "Paid plans", "")
	role, _, err := s.RegisterSession(ctx, NewSession{ID: "lead", Agent: "claude", Role: "master", ProjectID: proj.ID, PID: os.Getpid(), PlanID: p.ID})
	if err != nil || role != "project" {
		t.Fatalf("a lead registers as a project session even when asked to master: %q %v", role, err)
	}
	if _, ok := s.LiveMaster(ctx, proj.ID, ""); ok {
		t.Fatal("no master came of it")
	}
	if x, ok := s.LivePlanLead(ctx, p); !ok || x.ID != "lead" {
		t.Fatalf("it is the plan's live lead: %+v", x)
	}
	if _, err := s.PromoteMaster(ctx, proj.ID, "lead"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a lead is not made master: %v", err)
	}
	other, _ := s.CreateProject(ctx, "other", "")
	if _, _, err := s.RegisterSession(ctx, NewSession{ID: "stray", Agent: "claude", Role: "project", ProjectID: other.ID, PlanID: p.ID}); err == nil {
		t.Fatal("a lead of another project's plan is refused")
	}
	text, err := s.ProjectContext(ctx, proj.ID, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "do not take one over") || !strings.Contains(text, "p1  Paid plans  (drafting, lead live)") {
		t.Fatalf("the master's context lists the plan and its lead:\n%s", text)
	}
	out, err := s.RenderPlanSession(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"you lead plan p1, 'Paid plans'", "must not", "data-model", "Ready to execute means"} {
		if !strings.Contains(out, want) {
			t.Errorf("the lead's start text lacks %q:\n%s", want, out)
		}
	}
}

func TestPlansOverTheAPIAndThePanel(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	proj, _ := s.CreateProject(ctx, "billing", "")
	if _, err := s.CreateProject(ctx, "other", ""); err != nil {
		t.Fatal(err)
	}
	code, ref := c.do("POST", "/api/plans", url.Values{"project": {"billing"}, "title": {"Paid plans"}}, nil)
	if code != 201 || strings.TrimSpace(ref) != "p1" {
		t.Fatalf("new: %d %q", code, ref)
	}
	post := func(path string, form url.Values, want int) string {
		t.Helper()
		code, body := c.do("POST", path, form, nil)
		if code != want {
			t.Fatalf("POST %s: %d %s", path, code, body)
		}
		return strings.TrimSpace(body)
	}
	story := post("/api/plans/p1/stories", url.Values{"actor": {"Operator"}, "title": {"sees prices"}, "change": {"changed"}, "today": {"none"}}, 201)
	post("/api/plans/p1/criteria", url.Values{"story": {story}, "text": {"Given a plan, then a price shows"}}, 201)
	step := post("/api/plans/p1/steps", url.Values{"title": {"price table"}, "brief": {"Add it."}, "dod": {"shown"}, "repos": {"rent-api"}}, 201)
	post("/api/plans/p1/links", url.Values{"from": {"step:" + step}, "relation": {"covers"}, "to": {"story:" + story}}, 200)
	post("/api/plans/p1/steps/"+step, url.Values{"size": {"medium"}}, 200)
	post("/api/plans/p1/steps/99", url.Values{"size": {"medium"}}, 404)
	post("/api/plans/p1/stories/"+story, url.Values{"project": {"other"}, "title": {"x"}}, 409)
	post("/api/log", url.Values{"project": {"billing"}, "plan": {"p1"}, "kind": {"decision"}, "text": {"prices in cents"}}, 201)
	post("/api/log", url.Values{"project": {"other"}, "plan": {"p1"}, "kind": {"decision"}, "text": {"wrong project"}}, 409)
	if code, body := c.doBody("PUT", "/api/plans/p1/sections/data-model?project=billing", "# Data\n\n```mermaid\ngraph TD; a-->b\n```\n", nil); code != 200 || strings.TrimSpace(body) != "plans/1/data-model.md" {
		t.Fatalf("put section: %d %q", code, body)
	}
	if code, _ := c.doBody("PUT", "/api/plans/p1/sections/nonsense?project=billing", "x", nil); code != 400 {
		t.Fatalf("an unknown section: %d", code)
	}
	if code, body := c.do("GET", "/api/plans/p1/sections/data-model", nil, nil); code != 200 || !strings.Contains(body, "graph TD") {
		t.Fatalf("cat section: %d %q", code, body)
	}

	analyzed(t, s, Plan{ID: 1, ProjectID: proj.ID})
	_, text := c.do("GET", "/api/plans/p1", nil, nil)
	for _, want := range []string{"Plan p1: Paid plans", "story 1  Operator: sees prices  (changed)", "medium; repos rent-api", "Covers: story 1: sees prices", "prices in cents", "data-model", "Ready to execute: yes"} {
		if !strings.Contains(text, want) {
			t.Errorf("show lacks %q:\n%s", want, text)
		}
	}
	_, js := c.do("GET", "/api/plans/p1?format=json", nil, nil)
	var got struct{ Plan PlanView }
	if err := json.Unmarshal([]byte(js), &got); err != nil || got.Plan.Title != "Paid plans" || len(got.Plan.Steps) != 1 {
		t.Fatalf("json: %v %s", err, js)
	}
	if _, list := c.do("GET", "/api/plans?project=billing", nil, nil); !strings.HasPrefix(list, "p1\tdrafting\tbilling\tPaid plans") {
		t.Fatalf("list: %q", list)
	}
	if _, lead := c.do("GET", "/api/plans/p1/lead", nil, nil); !strings.HasPrefix(lead, "plan\tp1\t1\t"+proj.ID+"\tbilling") || strings.Contains(lead, "live") {
		t.Fatalf("lead: %q", lead)
	}
	if code, body := c.do("GET", "/api/render/plan-session?project=billing&plan=p1", nil, nil); code != 200 || !strings.Contains(body, "you lead plan p1") {
		t.Fatalf("render: %d %s", code, body)
	}

	for _, page := range []struct{ path, want string }{
		{"/plans/1", "Ready to execute?"},
		{"/plans/1", "sees prices"},
		{"/plans/1", "Start it with <code>iwork plan lead p1</code>"},
		{"/plans/1", "language-mermaid"},
		{"/p/billing", "/plans/1"},
		{"/new?kind=plan", "First message to the lead"},
		{"/new?kind=project", "Create project"},
		{"/new", "Start task"},
	} {
		code, body := c.do("GET", page.path, nil, nil)
		if code != 200 || !strings.Contains(body, page.want) {
			t.Errorf("GET %s: %d, want %q", page.path, code, page.want)
		}
	}
	if code, _ := c.do("POST", "/plans", url.Values{"title": {"Fresh"}, "project": {"newproj"}}, nil); code != 303 && code != 200 {
		t.Fatalf("new plan from the panel: %d", code)
	}
	if _, err := s.ResolveProject(ctx, "newproj"); err != nil {
		t.Fatalf("a plan for a new name makes the project: %v", err)
	}

	_, page := c.do("GET", "/plans/1", nil, nil)
	link := regexp.MustCompile(`href="(/doc\?[^"]*data-model[^"]*)"`).FindStringSubmatch(page)
	if link == nil {
		t.Fatal("the plan page links the section's document")
	}
	if code, body := c.do("GET", html.UnescapeString(link[1]), nil, nil); code != 200 || !strings.Contains(body, "graph TD") {
		t.Fatalf("following %s: %d", link[1], code)
	}

	htmx := func(form url.Values) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequest("POST", c.base+"/plans", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("HX-Request", "true")
		req.Header.Set("X-Iwork-Nav", "1")
		stay := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		res, err := stay.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res, string(b)
	}
	// htmx follows the redirect of a form that navigates, and the page it
	// lands on reads the message from the cookie.
	if res, _ := htmx(url.Values{"title": {"Over htmx"}, "project": {"billing"}}); res.StatusCode != 303 || res.Header.Get("Location") != "/plans/3" ||
		!strings.Contains(res.Header.Get("Set-Cookie"), flashCookie) {
		t.Fatalf("an htmx post lands on the plan: %d %v", res.StatusCode, res.Header)
	}
	res, body := htmx(url.Values{"title": {"  "}, "project": {"emptied"}})
	if res.StatusCode != 200 || res.Header.Get("HX-Retarget") != "#main" || !strings.Contains(body, "A plan needs a title") {
		t.Fatalf("a refused post shows the form again: %d %q", res.StatusCode, res.Header.Get("HX-Retarget"))
	}
	if _, err := s.ResolveProject(ctx, "emptied"); err == nil {
		t.Fatal("a refused plan leaves no project behind")
	}
}

func TestADependencyCycleThroughATodoIsRefusedAndAnyOpenTodoBlocks(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	proj, _ := s.CreateProject(ctx, "billing", "")
	p, _ := s.CreatePlan(ctx, Scope{ProjectID: proj.ID}, "Paid plans", "")
	one, _ := s.AddStep(ctx, p.ID, StepEdit{Title: ptr("one"), Brief: ptr("b"), DoD: ptr("d")})
	two, _ := s.AddStep(ctx, p.ID, StepEdit{Title: ptr("two"), Brief: ptr("b"), DoD: ptr("d")})
	// Not the plan's: anyone in the project may have recorded it.
	q, err := s.CreateTodo(ctx, Scope{ProjectID: proj.ID}, NewTodo{Text: "migrate the ledger first", Kind: "fix"})
	if err != nil {
		t.Fatal(err)
	}
	link := func(from, to string) error {
		_, err := s.AddLink(ctx, p.ID, from, "depends_on", to, "")
		return err
	}
	if err := link(fmt.Sprintf("step:%d", two.ID), "todo:"+q.Handle); err != nil {
		t.Fatal(err)
	}
	if err := link("todo:"+q.Handle, fmt.Sprintf("step:%d", one.ID)); err != nil {
		t.Fatal(err)
	}
	if err := link(fmt.Sprintf("step:%d", one.ID), fmt.Sprintf("step:%d", two.ID)); !errors.Is(err, ErrConflict) {
		t.Fatalf("step 1 -> step 2 -> todo -> step 1 is a cycle: %v", err)
	}
	v, _ := s.PlanView(ctx, p.ID)
	if v.Ready[1].OK || len(v.Ready[1].Missing) != 1 || !strings.Contains(v.Ready[1].Missing[0], q.Handle) {
		t.Fatalf("an open todo a step depends on blocks it, whoever made it: %+v", v.Ready[1])
	}
	if !strings.Contains(v.Text(), "migrate the ledger first") {
		t.Fatalf("the checklist names it:\n%s", v.Text())
	}
}

func TestOneLeadPerPlanAndOnlyLeadsCarryAPlan(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	proj, _ := s.CreateProject(ctx, "billing", "")
	p, _ := s.CreatePlan(ctx, Scope{ProjectID: proj.ID}, "Paid plans", "")
	register := func(id string, pid int) (string, string) {
		t.Helper()
		role, note, err := s.RegisterSession(ctx, NewSession{ID: id, Agent: "claude", Role: "project", ProjectID: proj.ID, PID: pid, PlanID: p.ID})
		if err != nil {
			t.Fatal(err)
		}
		return role, note
	}
	if _, note := register("lead", os.Getpid()); note != "" {
		t.Fatalf("the first is the lead: %q", note)
	}
	if role, note := register("second", os.Getppid()); role != "project" || !strings.Contains(note, "already has a lead: session lead") {
		t.Fatalf("a second is told it is not: %q %q", role, note)
	}
	if x, _ := s.SessionHead(ctx, "second"); x.PlanID != 0 {
		t.Fatalf("and carries no plan: %+v", x)
	}
	if _, note := register("lead-2", os.Getpid()); note != "" {
		t.Fatalf("the lead's own process after a /clear carries on: %q", note)
	}
	if x, ok := s.LivePlanLead(ctx, p); !ok || x.ID != "lead-2" {
		t.Fatalf("as the one lead: %+v", x)
	}
	if x, _ := s.SessionHead(ctx, "lead-2"); x.PlanID != p.ID {
		t.Fatalf("the session page knows a lead: %+v", x)
	}

	task, _ := s.CreateTask(ctx, NewTask{Name: "fix-y", Branch: "fix/y", ProjectID: proj.ID})
	if err := s.StartSession(ctx, NewSession{ID: "task-1", Role: "task", TaskID: task.ID, PlanID: p.ID}); err != nil {
		t.Fatal(err)
	}
	if x, _ := s.SessionHead(ctx, "task-1"); x.PlanID != 0 {
		t.Fatalf("a task's session leads no plan: %+v", x)
	}

	if err := s.StartSession(ctx, NewSession{ID: "held-lead", Role: "project", ProjectID: proj.ID, PlanID: p.ID, Pane: heldPane}); err != nil {
		t.Fatal(err)
	}
	held, err := s.currentHeld(ctx)
	if err != nil || len(held) != 1 || held[0].ID != "held-lead" || heldName(held[0]) != "lead of plan p1" {
		t.Fatalf("a held lead is brought back after a reboot: %+v %v", held, err)
	}
	if _, err := s.EditPlan(ctx, p.ID, PlanEdit{State: ptr("dropped")}); err != nil {
		t.Fatal(err)
	}
	if held, _ := s.currentHeld(ctx); len(held) != 0 {
		t.Fatalf("not once its plan is dropped: %+v", held)
	}
	if _, err := s.EditPlan(ctx, p.ID, PlanEdit{State: ptr("drafting")}); err != nil {
		t.Fatalf("a dropped plan can be taken up again: %v", err)
	}
	if _, err := s.db.Exec(`UPDATE plans SET state = 'done' WHERE id = ?`, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EditPlan(ctx, p.ID, PlanEdit{State: ptr("drafting")}); !errors.Is(err, ErrConflict) {
		t.Fatalf("a done plan is not moved back by hand: %v", err)
	}
}
