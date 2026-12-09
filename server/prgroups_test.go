package main

import (
	"strings"
	"testing"
)

func TestAReviewsPRsListTogether(t *testing.T) {
	pr := func(repo string, n int) PullRequest {
		return PullRequest{Repo: repo, Number: n, Title: repo, State: "open"}
	}
	rows := []prRow{
		{PullRequest: pr("o/a", 1), CanReview: true},
		{PullRequest: pr("o/b", 2), CanReview: true},
		{PullRequest: pr("o/c", 3), CanReview: true},
		{PullRequest: pr("o/d", 4), CanReview: true},
		{PullRequest: pr("o/e", 5), CanReview: true},
		{PullRequest: pr("o/f", 6), CanReview: true},
	}
	review := CodeReview{ID: 7, Title: "claim blacklist", State: "ready", PRs: []ReviewPR{{Repo: "o/b", Number: 2}, {Repo: "o/d", Number: 4}, {Repo: "o/x", Number: 9}}}
	cr := reviewsOnPRs{In: map[string]CodeReview{}, Groups: []reviewGroupOffer{
		{PRs: []PullRequest{pr("o/c", 3), pr("o/f", 6)}, Why: "same ticket", Refs: "o/c#3 o/f#6"},
		{PRs: []PullRequest{pr("o/e", 5), pr("o/y", 1)}, Why: "same branch", Refs: "o/e#5 o/y#1"},
	}}
	for _, p := range review.PRs {
		cr.In[strings.ToLower(p.Ref().String())] = review
	}
	placed := map[string]bool{}
	bs := groupBlocks(rows, cr, placed)
	var got []string
	for _, b := range bs {
		var rs []string
		for _, r := range b.Rows {
			rs = append(rs, r.Repo)
			if b.Grouped() == r.CanReview {
				t.Errorf("%s: a row in a group has no review button of its own, one alone keeps it", r.Repo)
			}
		}
		got = append(got, strings.Join(rs, "+"))
	}
	if strings.Join(got, " ") != "o/a o/b+o/d o/c+o/f o/e" {
		t.Fatalf("blocks: %v", got)
	}
	if bs[1].Review == nil || strings.Join(bs[1].Elsewhere, ",") != "x#9" || bs[2].Offer == nil {
		t.Fatalf("review %v, elsewhere %v, offer %v", bs[1].Review, bs[1].Elsewhere, bs[2].Offer)
	}
	if !placed["o/c#3 o/f#6"] || placed["o/e#5 o/y#1"] {
		t.Fatalf("placed %v: a suggestion with one PR here stays above the list", placed)
	}
}
