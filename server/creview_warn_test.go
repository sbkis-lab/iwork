package main

import "testing"

func TestPRViewWarn(t *testing.T) {
	open := PullRequest{SyncedAt: "2026-01-01T00:00:00Z", State: "open"}
	with := func(f func(*PullRequest)) PullRequest { p := open; f(&p); return p }
	for _, c := range []struct {
		name string
		v    prView
		want string
	}{
		{"nothing", prView{PR: open}, ""},
		{"not synced", prView{PR: PullRequest{State: "merged"}}, ""},
		{"approved", prView{PR: with(func(p *PullRequest) { p.Review = "approved" })}, "Already approved on GitHub: your verdict comes on top of that."},
		{"changes requested", prView{PR: with(func(p *PullRequest) { p.Review = "changes_requested" })}, ""},
		{"approved and queued", prView{PR: with(func(p *PullRequest) { p.Review, p.InQueue, p.QueuePosition = "approved", true, 2 })}, "Approved and in the merge queue (#2): it may merge before the author reads this."},
		{"queued", prView{PR: with(func(p *PullRequest) { p.InQueue = true })}, "In the merge queue: it may merge before the author reads this."},
		{"auto-merge", prView{PR: with(func(p *PullRequest) { p.AutoMerge = "squash" })}, "Auto-merge is on: it may merge before the author reads this."},
		{"approved with auto-merge", prView{PR: with(func(p *PullRequest) { p.Review, p.AutoMerge = "approved", "squash" })}, "Approved, and auto-merge is on: it may merge before the author reads this."},
		{"merged", prView{PR: with(func(p *PullRequest) { p.State = "merged" })}, "Already merged: comments now go on a merged PR."},
		{"closed", prView{PR: with(func(p *PullRequest) { p.State = "closed" })}, "Already closed: comments now go on a closed PR."},
		{"sent", prView{ReviewPR: ReviewPR{PostState: "posted"}, PR: with(func(p *PullRequest) { p.State = "merged" })}, ""},
		{"yours", prView{ReviewPR: ReviewPR{Own: true}, PR: with(func(p *PullRequest) { p.InQueue = true })}, ""},
	} {
		if got := c.v.Warn(); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
