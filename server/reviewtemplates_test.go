package main

import (
	"context"
	"net/url"
	"strings"
	"testing"
)

func TestReviewTemplates(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	got := s.ActiveReviewTemplate(ctx)
	if got.Slug != defaultReviewTemplate || got.Lead != reviewMasterSlug || len(got.Members) != 1 || got.Members[0].Key != "finder" || got.Edited {
		t.Fatalf("new reviews start with iwork's default: %+v", got)
	}
	sec := ReviewTemplate{Slug: "with-security", Name: "With security", Lead: reviewMasterSlug, LeadTask: "Lead.",
		Members: []ReviewMember{{AgentType: reviewFinderSlug, Lens: "Bugs."}, {Key: "security", AgentType: reviewFinderSlug, Lens: "Permissions.", Repos: []string{"api"}, Paths: []string{"app/auth/"}}}}
	for _, bad := range []func(ReviewTemplate) ReviewTemplate{
		func(t ReviewTemplate) ReviewTemplate { t.Members[1].Key = "master"; return t },
		func(t ReviewTemplate) ReviewTemplate { t.Members[1].Key = "review-finder"; return t },
		func(t ReviewTemplate) ReviewTemplate { t.Members[1].Lens = ""; return t },
		func(t ReviewTemplate) ReviewTemplate { t.Lead = "nobody"; return t },
		func(t ReviewTemplate) ReviewTemplate { t.Members[1].Paths = []string{"["}; return t },
	} {
		x := sec
		x.Members = append([]ReviewMember(nil), sec.Members...)
		if _, err := s.SaveReviewTemplate(ctx, bad(x), true, "operator"); err == nil {
			t.Errorf("saved %+v", x)
		}
	}
	saved, err := s.SaveReviewTemplate(ctx, sec, true, "operator")
	if err != nil || saved.Members[0].Key != reviewFinderSlug || saved.Members[1].Label() != "Security" {
		t.Fatalf("%v %+v", err, saved)
	}
	if err := s.UseReviewTemplate(ctx, "with-security"); err != nil || s.ActiveReviewTemplate(ctx).Slug != "with-security" {
		t.Fatalf("switch: %v", err)
	}
	if err := s.DeleteReviewTemplate(ctx, "with-security"); err == nil {
		t.Error("the one new reviews use is not deleted")
	}
	if err := s.DeleteAgentType(ctx, reviewFinderSlug); err == nil {
		t.Error("an agent type a review template has stays")
	}
	def, _ := s.ReviewTemplate(ctx, defaultReviewTemplate)
	def.Members = nil
	if got, err := s.SaveReviewTemplate(ctx, def, false, "operator"); err != nil || !got.Edited || len(got.Members) != 0 {
		t.Fatalf("the default can be edited: %v %+v", err, got)
	}
	if err := s.ResetReviewTemplate(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ReviewTemplate(ctx, defaultReviewTemplate); got.Edited || len(got.Members) != 1 {
		t.Errorf("reset: %+v", got)
	}
}

func TestAReviewMemberReadsWhatItIsFor(t *testing.T) {
	api := ReviewPR{Repo: "acme/api", Number: 7}
	web := ReviewPR{Repo: "acme/web", Number: 9}
	changed := map[string][]string{api.Ref().String(): {"app/auth/tokens.py", "README.md"}, web.Ref().String(): {"src/pages/Lease.vue"}}
	for _, c := range []struct {
		m    ReviewMember
		prs  []ReviewPR
		want bool
	}{
		{ReviewMember{}, []ReviewPR{api}, true},
		{ReviewMember{SkipSmall: true}, []ReviewPR{api}, false},
		{ReviewMember{Repos: []string{"web"}}, []ReviewPR{api}, false},
		{ReviewMember{Repos: []string{"acme/web"}}, []ReviewPR{api, web}, true},
		{ReviewMember{Paths: []string{"auth/"}}, []ReviewPR{api}, true},
		{ReviewMember{Paths: []string{"*.vue"}}, []ReviewPR{api}, false},
		{ReviewMember{Paths: []string{"*.vue"}}, []ReviewPR{api, web}, true},
		{ReviewMember{Repos: []string{"api"}, Paths: []string{"*.vue"}}, []ReviewPR{api, web}, false},
	} {
		if got := c.m.applies(c.prs, changed, true); got != c.want {
			t.Errorf("%+v on %d PRs: %v", c.m, len(c.prs), got)
		}
	}
}

func TestAReviewRunsTheTemplatesAgents(t *testing.T) {
	r := newCrig(t)
	r.script()
	ctx := context.Background()
	if _, err := r.store.SaveReviewTemplate(ctx, ReviewTemplate{Slug: "three", Name: "Three", Lead: reviewMasterSlug, LeadTask: "You lead this review, as a test.",
		Members: []ReviewMember{{Key: "finder", AgentType: reviewFinderSlug, Lens: "Bugs."}, {Key: "money", AgentType: reviewFinderSlug, Lens: "Ledger entries balance.", Repos: []string{"api"}}, {Key: "screens", AgentType: reviewFinderSlug, Lens: "UI.", Paths: []string{"*.vue"}}}}, true, "operator"); err != nil {
		t.Fatal(err)
	}
	if err := r.store.UseReviewTemplate(ctx, "three"); err != nil {
		t.Fatal(err)
	}
	r.calls("money", toolCall("add_finding", finding("Unbalanced entry", "bug", "app/leases.py", 8, 11, "refund(lease)", 10)))
	r.post("/review", url.Values{"pr": {"acme/api#7,acme/web#9"}})
	c := r.wait(1, "ready")
	var roles []string
	for _, v := range c.Reviewers() {
		roles = append(roles, v.Role)
	}
	if got := strings.Join(roles, " "); got != "master finder money" {
		t.Errorf("the master, the finder and the money agent read it, the screens one has nothing to read: %s", got)
	}
	if p := r.read("prompt-money"); !strings.Contains(p, "Ledger entries balance.") || !strings.Contains(p, "You are money on this review") {
		t.Errorf("the money agent's prompt: %.600s", p)
	}
	if p := r.read("prompt-master"); !strings.Contains(p, "as a test.") || !strings.Contains(p, "- money: Ledger entries balance.") {
		t.Errorf("the master is told who reads beside it: %.900s", p)
	}
	if c.Template.Slug != "three" || !strings.Contains(r.page("/review/1"), "Read with <a href=\"/agents/reviews/three\">Three</a>") {
		t.Errorf("the review keeps its template: %+v", c.Template.Slug)
	}
	if !strings.Contains(r.read("prompt-check"), "Unbalanced entry") {
		t.Error("the master checks every agent's findings")
	}
}
