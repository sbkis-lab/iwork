package main

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
)

func TestPlanTemplatesAreSavedResetAndDeleted(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ts, err := s.PlanTemplates(ctx)
	if err != nil || len(ts) != 1 {
		t.Fatalf("%v %+v", err, ts)
	}
	def := ts[0]
	if !def.Builtin || def.Edited || def.Lead != planLeadSlug || def.LeadName != "Plan lead" || len(def.Companions) != 1 ||
		def.Companions[0].AgentType != planAnalyzerSlug || def.Companions[0].Name != "Plan analyzer" {
		t.Fatalf("the default is a lead and a plan analyzer: %+v", def)
	}
	for name, bad := range map[string]PlanTemplate{
		"the default again":   {Slug: defaultPlanTemplate, Name: "x", Lead: planLeadSlug},
		"an unknown lead":     {Slug: "x", Name: "x", Lead: "nobody"},
		"the lead as one":     {Slug: "x", Name: "x", Lead: planLeadSlug, Companions: []PlanCompanion{{AgentType: planLeadSlug}}},
		"one twice":           {Slug: "x", Name: "x", Lead: planLeadSlug, Companions: []PlanCompanion{{AgentType: planAnalyzerSlug}, {AgentType: planAnalyzerSlug}}},
		"an unknown one":      {Slug: "x", Name: "x", Lead: planLeadSlug, Companions: []PlanCompanion{{AgentType: "nobody"}}},
		"a negative cap":      {Slug: "x", Name: "x", Lead: planLeadSlug, Companions: []PlanCompanion{{AgentType: planAnalyzerSlug, Max: -1}}},
		"a rule on no member": {Slug: "x", Name: "x", Lead: planLeadSlug, ReadyNeeds: "sparring-partner"},
	} {
		if _, err := s.SavePlanTemplate(ctx, bad, true, "operator"); err == nil {
			t.Errorf("%s: saved", name)
		}
	}
	mine, err := s.SavePlanTemplate(ctx, PlanTemplate{Slug: "sparring", Name: "Sparring", Lead: planLeadSlug, LeadInstructions: "  Keep it small.\r\n",
		Companions: []PlanCompanion{{AgentType: "sparring-partner", Max: 3}, {AgentType: planAnalyzerSlug}}, ReadyNeeds: planAnalyzerSlug}, true, "operator")
	if err != nil || mine.LeadInstructions != "Keep it small." || len(mine.Companions) != 2 || mine.Companions[0].Max != 3 || mine.ReadyNeedsName() != "Plan analyzer" {
		t.Fatalf("%v %+v", err, mine)
	}
	if _, err := s.SavePlanTemplate(ctx, mine, true, "operator"); !errors.Is(err, ErrConflict) {
		t.Errorf("a second one with the slug: %v", err)
	}

	def.Companions, def.ReadyNeeds = nil, ""
	if got, err := s.SavePlanTemplate(ctx, def, false, "operator"); err != nil || !got.Edited || len(got.Companions) != 0 || got.ReadyNeeds != "" {
		t.Fatalf("an edit of the default: %v %+v", err, got)
	}
	if err := s.ResetPlanTemplate(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.PlanTemplate(ctx, defaultPlanTemplate); got.Edited || len(got.Companions) != 1 {
		t.Errorf("reset: %+v", got)
	}

	proj, err := s.CreateProject(ctx, "billing", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreatePlan(ctx, Scope{ProjectID: proj.ID}, "x", "nope"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "default, sparring") {
		t.Errorf("an unknown template: %v", err)
	}
	if p, _ := s.CreatePlan(ctx, Scope{ProjectID: proj.ID}, "Plain", ""); p.Template != defaultPlanTemplate {
		t.Errorf("a plan without one records the default: %+v", p)
	}
	p, err := s.CreatePlan(ctx, Scope{ProjectID: proj.ID}, "Refunds", "sparring")
	if err != nil || p.Template != "sparring" {
		t.Fatalf("%v %+v", err, p)
	}
	if v, _ := s.PlanView(ctx, p.ID); v.Template.Slug != "sparring" || len(v.Companions) != 2 || v.Companions[0].Max != 3 || v.Companions[1].Max != 20 {
		t.Errorf("the plan's companions, each with its cap: %+v", v.Companions)
	}
	if err := s.DeletePlanTemplate(ctx, defaultPlanTemplate); !errors.Is(err, ErrConflict) {
		t.Errorf("the built-in one: %v", err)
	}
	if err := s.DeletePlanTemplate(ctx, "sparring"); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), p.Ref()) {
		t.Errorf("one an open plan uses: %v", err)
	}
	if err := s.DeleteAgentType(ctx, "sparring-partner"); !errors.Is(err, ErrConflict) {
		t.Errorf("a type a plan template names: %v", err)
	}
	if _, err := s.EditPlan(ctx, p.ID, PlanEdit{State: ptr("dropped")}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePlanTemplate(ctx, "sparring"); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.PlanView(ctx, p.ID); v.Template.Slug != defaultPlanTemplate {
		t.Errorf("a plan whose template is gone is read with the default: %+v", v.Template)
	}
}

func TestPlanTemplatesOnThePanel(t *testing.T) {
	s, c := newTestServer(t, ServeConfig{})
	ctx := context.Background()
	hx := map[string]string{"HX-Request": "true", "X-Iwork-Nav": "1"}
	form := url.Values{"slug": {"careful"}, "name": {"Careful"}, "lead": {planLeadSlug}, "lead_instructions": {"Ask before you assume."},
		"member_type": {"sparring-partner", planAnalyzerSlug, ""}, "member_max": {"", "4", ""}, "member_pos": {"2", "1", "3"}, "ready_needs": {planAnalyzerSlug}}
	if code, body := c.do("POST", "/agents/plans/new", form, map[string]string{"X-Iwork-Session": "sess-1"}); code != 403 {
		t.Errorf("an agent may not: %d %s", code, body)
	}
	if code, body := c.do("POST", "/agents/plans/new", form, hx); code != 200 {
		t.Fatalf("save: %d %s", code, body)
	}
	got, err := s.PlanTemplate(ctx, "careful")
	if err != nil || got.LeadInstructions != "Ask before you assume." || len(got.Companions) != 2 || got.Companions[0].AgentType != planAnalyzerSlug ||
		got.Companions[0].Max != 4 || got.Companions[1].Max != 0 || got.ReadyNeeds != planAnalyzerSlug {
		t.Fatalf("%v %+v", err, got)
	}
	form.Set("ready_needs", executorTypeSlug)
	if code, body := c.do("POST", "/agents/plans/careful", form, map[string]string{"HX-Request": "true"}); code != 400 || !strings.Contains(body, "not one") {
		t.Errorf("a rule on no companion: %d %s", code, body)
	}
	for _, page := range []struct{ path, want string }{
		{"/agents", "Plan templates"},
		{"/agents", `href="/agents/plans/careful"`},
		{"/agents/plans/default", "Plan analyzer"},
		{"/agents/plans/new?from=careful", "Copy of Careful"},
		{"/new?kind=plan", `<option value="careful">Careful</option>`},
	} {
		if code, body := c.do("GET", page.path, nil, nil); code != 200 || !strings.Contains(body, page.want) {
			t.Errorf("GET %s: %d, want %q", page.path, code, page.want)
		}
	}
	if code, _ := c.do("POST", "/plans", url.Values{"title": {"Fresh"}, "project": {"billing"}, "template": {"careful"}}, nil); code != 303 && code != 200 {
		t.Fatalf("a plan from the panel: %d", code)
	}
	if code, body := c.do("POST", "/api/plans", url.Values{"project": {"billing"}, "title": {"From the CLI"}, "template": {"careful"}}, nil); code != 201 || strings.TrimSpace(body) != "p2" {
		t.Fatalf("a plan with --template: %d %s", code, body)
	}
	for _, ref := range []string{"p1", "p2"} {
		if p, _ := s.ResolvePlan(ctx, ref); p.Template != "careful" {
			t.Errorf("%s keeps its template: %+v", ref, p)
		}
	}
	if _, lead := c.do("GET", "/api/plans/p1/lead", nil, nil); !strings.Contains(lead, "\ntype\tplan-lead\tclaude\t") {
		t.Errorf("the lead's type goes to 'iwork plan lead': %q", lead)
	}
	if code, _ := c.do("POST", "/agents/plans/careful/delete", nil, hx); code != 400 {
		t.Errorf("one an open plan uses: %d", code)
	}
}

func TestMermaidLoadsOnlyOnAPageWithADiagram(t *testing.T) {
	s, c := newTestServer(t, ServeConfig{})
	ctx := context.Background()
	proj, err := s.CreateProject(ctx, "billing", "")
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.CreatePlan(ctx, Scope{ProjectID: proj.ID}, "Paid plans", "")
	if err != nil {
		t.Fatal(err)
	}
	const tag = `<script src="/static/mermaid.tiny.js?v=`
	if _, page := c.do("GET", "/plans/1", nil, nil); strings.Contains(page, tag) || strings.Contains(page, "mermaid.tiny.js") {
		t.Errorf("a plan without a diagram loads no mermaid")
	}
	if _, err := s.PutPlanSection(ctx, Scope{ProjectID: proj.ID}, p.ID, "flows", []byte("# Flows\n\n```mermaid\ngraph TD; a-->b\n```\n")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/plans/1", "/doc?project=billing&path=plans/1/flows.md"} {
		code, page := c.do("GET", path, nil, nil)
		head, _, _ := strings.Cut(page, "</head>")
		if code != 200 || !strings.Contains(head, tag) || strings.Count(page, "mermaid.tiny.js") != 1 {
			t.Errorf("GET %s: %d, mermaid not loaded once in the head", path, code)
		}
	}
	for _, path := range []string{"/agents", "/p/billing", "/new"} {
		if _, page := c.do("GET", path, nil, nil); strings.Contains(page, "mermaid.tiny.js") {
			t.Errorf("GET %s loads mermaid", path)
		}
	}
	if code, body := c.do("GET", "/static/mermaid.tiny.js", nil, nil); code != 200 || !strings.Contains(body[:600], "@mermaid-js/tiny 12.3.0") || !strings.Contains(body, `globalThis["mermaid"]`) {
		t.Errorf("the vendored file: %d", code)
	}
}
