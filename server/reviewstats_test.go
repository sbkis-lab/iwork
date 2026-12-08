package main

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

func TestReviewStatsCountWhatTheOperatorDecided(t *testing.T) {
	r := newCrig(t)
	r.script()
	r.post("/review", url.Values{"pr": {"acme/web#9 acme/api#7"}})
	r.wait(1, "ready")
	ctx := context.Background()
	c, _ := r.store.CodeReview(ctx, 1)
	if st, n, _ := r.store.ReviewStats(ctx, defaultReviewTemplate); n != 0 || len(st) != 0 {
		t.Fatalf("an undecided review is not counted: %d %+v", n, st)
	}
	var picked, dropped Finding
	for _, f := range c.Findings {
		switch f.Source {
		case "finder":
			picked = f
		case "master":
			dropped = f
		}
	}
	if picked.ID == 0 || dropped.ID == 0 {
		t.Fatalf("findings: %+v state %s note %s runs %d said %s", c.Findings, c.State, c.Note, len(c.Runs), r.read("said-finder"))
	}
	r.post(fmt.Sprintf("/review/1/finding/%d/pick", picked.ID), url.Values{"pick": {"1"}})
	r.post(fmt.Sprintf("/review/1/finding/%d/dismiss", dropped.ID), url.Values{"why": {"intentional"}})
	if page := r.page("/review/1"); !strings.Contains(page, "The author meant it") {
		t.Error("the page says why it was set aside")
	}
	st, n, err := r.store.ReviewStats(ctx, defaultReviewTemplate)
	if err != nil || n != 1 {
		t.Fatalf("%v %d", err, n)
	}
	by := map[string]AgentStat{}
	for _, s := range st {
		by[s.Role] = s
	}
	if m := by["master"]; st[0].Role != "master" || m.Dismissed != 1 || m.Reasons["intentional"] != 1 || m.CostUSD == 0 {
		t.Errorf("master: %+v", m)
	}
	if f := by["finder"]; f.Picked != 1 || f.Raised != 1 || f.CostUSD == 0 {
		t.Errorf("finder: %+v", f)
	}
	r.post(fmt.Sprintf("/review/1/finding/%d/reopen", dropped.ID), nil)
	if st, _, _ := r.store.ReviewStats(ctx, defaultReviewTemplate); st[0].Reasons["intentional"] != 0 {
		t.Error("bringing a finding back forgets why it was set aside")
	}
	if page := r.page("/agents/reviews/default"); !strings.Contains(page, "How its agents did") || !strings.Contains(page, "Bug finder") {
		t.Errorf("the template page shows them: %.400s", page)
	}
}
