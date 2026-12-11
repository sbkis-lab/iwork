package main

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestCountingTheLastReviewReadiesAPlanWhoseConsultsAreUsedUp(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	proj, _ := s.CreateProject(ctx, "billing", "")
	if _, err := s.SavePlanTemplate(ctx, PlanTemplate{Slug: "one", Name: "One", Lead: planLeadSlug,
		Companions: []PlanCompanion{{AgentType: planAnalyzerSlug, Max: 1}}, ReadyNeeds: planAnalyzerSlug}, true, "operator"); err != nil {
		t.Fatal(err)
	}
	p, err := s.CreatePlan(ctx, Scope{ProjectID: proj.ID}, "Paid plans", "one")
	if err != nil {
		t.Fatal(err)
	}
	view := func() PlanView {
		t.Helper()
		v, err := s.PlanView(ctx, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	asked := func() ReadyItem { v := view(); return v.Ready[len(v.Ready)-1] }

	now := time.Now()
	clockAt(s, now)
	if _, err := s.CountReview(ctx, p.ID, 1, view().ChangedAt); err == nil {
		t.Fatal("there is no review to count yet")
	}
	if _, page := c.do("GET", "/plans/1", nil, nil); strings.Contains(page, "count-review") {
		t.Fatal("no button without a done consult")
	}
	analyzed(t, s, p)
	clockAt(s, now.Add(time.Hour))
	if _, err := s.EditPlan(ctx, p.ID, PlanEdit{Summary: ptr("Tenants pay by card.")}); err != nil {
		t.Fatal(err)
	}
	before := view()
	item := asked()
	if item.OK || len(item.Missing) != 1 || !strings.Contains(item.Missing[0], "All 1 of Plan analyzer's consults for this plan are used: the operator can raise its limit in the plan template, or count its last review.") || item.Countable == 0 {
		t.Fatalf("used up, and a review to count: %+v", item)
	}
	if _, page := c.do("GET", "/plans/1", nil, nil); !strings.Contains(page, `hx-post="/plans/1/count-review"`) || !strings.Contains(page, "Count the last review (c1, ") {
		t.Fatalf("the page offers it: %.4000s", page)
	}

	c.do("POST", "/plans/1/count-review", url.Values{"consult": {"1"}, "changed_at": {"2000-01-01T00:00:00Z"}}, nil)
	if asked().OK {
		t.Fatal("a page drawn before the last change counts nothing")
	}
	if code, body := c.do("POST", "/plans/1/count-review", url.Values{"consult": {"1"}, "changed_at": {before.ChangedAt}}, nil); code >= 400 {
		t.Fatalf("count: %d %s", code, body)
	}
	after := view()
	if !asked().OK || after.UpdatedAt != before.UpdatedAt || after.ChangedAt != before.ChangedAt {
		t.Fatalf("counted, and not a change to the plan: %+v / %s vs %s", asked(), after.UpdatedAt, before.UpdatedAt)
	}
	if n := len(after.Decisions); n != 1 || !strings.HasPrefix(after.Decisions[0].Text, "Counted Plan analyzer's review c1 as covering the plan as it was at ") || !strings.HasSuffix(after.Decisions[0].Text, ", without a new consult.") {
		t.Fatalf("the decision: %+v", after.Decisions)
	}
	if after.ReviewCountedConsult != 1 {
		t.Fatalf("the mark is in the plan: %+v", after.Plan)
	}

	clockAt(s, now.Add(2*time.Hour))
	if _, err := s.EditPlan(ctx, p.ID, PlanEdit{Summary: ptr("Tenants pay by card or transfer.")}); err != nil {
		t.Fatal(err)
	}
	if asked().OK {
		t.Fatal("a change after the count needs a review again")
	}
}

func TestAReviewIsNotCountedForAPlanThatIsClosed(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	proj, _ := s.CreateProject(ctx, "billing", "")
	p, _ := s.CreatePlan(ctx, Scope{ProjectID: proj.ID}, "Paid plans", "")
	analyzed(t, s, p)
	if _, err := s.EditPlan(ctx, p.ID, PlanEdit{State: ptr("dropped")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CountReview(ctx, p.ID, 1, ""); err == nil {
		t.Fatal("a dropped plan is closed")
	}
}

func TestADefaultPlanTemplateAllowsTwentyAnalyzerConsults(t *testing.T) {
	if got := builtinPlanTemplate().Companions[0].Max; got != 20 {
		t.Fatalf("max: %d", got)
	}
}
