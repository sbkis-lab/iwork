package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func ghRepo(repo string, squash, merge, rebase, auto bool) map[string]any {
	return map[string]any{"nameWithOwner": repo, "squashMergeAllowed": squash, "mergeCommitAllowed": merge, "rebaseMergeAllowed": rebase, "autoMergeAllowed": auto}
}

// ghCommits is a node's last commit with its rollup state and checks.
func ghCommits(state string, checks ...map[string]any) map[string]any {
	var nodes []any
	for _, c := range checks {
		nodes = append(nodes, c)
	}
	return map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{"statusCheckRollup": map[string]any{"state": state, "contexts": map[string]any{"nodes": nodes}}}}}}
}

func checkRun(name, status, conclusion, url string) map[string]any {
	return map[string]any{"__typename": "CheckRun", "name": name, "status": status, "conclusion": conclusion, "detailsUrl": url, "databaseId": 1}
}

// readyNode is an open PR GitHub calls clean: approved, checks passing.
func readyNode(repo string, n int, extra map[string]any) map[string]any {
	e := map[string]any{"reviewDecision": "APPROVED", "mergeable": "MERGEABLE", "mergeStateStatus": "CLEAN", "headRefOid": "cafe01",
		"repository": ghRepo(repo, true, true, false, true), "commits": ghCommits("SUCCESS", checkRun("tests", "COMPLETED", "SUCCESS", ""))}
	for k, v := range extra {
		e[k] = v
	}
	return ghNode(repo, n, "OPEN", "feat/n"+strconv.Itoa(n), e)
}

func TestTheSyncRecordsMergeStateChecksQueueAndRepoSettings(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	fixedClock(s)
	var many []any
	for i := 0; i < 15; i++ {
		many = append(many, checkRun(fmt.Sprintf("job-%d", i), "COMPLETED", "FAILURE", ""))
	}
	busy := ghNode("acme/api", 3, "OPEN", "feat/busy", map[string]any{"commits": map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{
		"statusCheckRollup": map[string]any{"state": "FAILURE", "contexts": map[string]any{"nodes": many}}}}}}})
	f := &fakeGH{login: "me", search: [][]map[string]any{{
		readyNode("acme/api", 1, map[string]any{
			"isMergeQueueEnabled": true, "isInMergeQueue": true, "mergeQueueEntry": map[string]any{"position": 3, "state": "AWAITING_CHECKS", "enqueuedAt": "2026-12-01T11:00:00Z"},
			"autoMergeRequest": map[string]any{"enabledAt": "2026-12-01T10:30:00Z", "mergeMethod": "SQUASH", "enabledBy": map[string]any{"login": "me"}},
			"assignees":        map[string]any{"nodes": []any{map[string]any{"login": "sindri"}}},
			"latestReviews": map[string]any{"nodes": []any{
				map[string]any{"author": map[string]any{"login": "chatgpt-codex-connector", "__typename": "Bot"}, "state": "COMMENTED", "submittedAt": "2026-12-01T10:10:00Z"},
				map[string]any{"author": map[string]any{"login": "sindri", "__typename": "User"}, "state": "COMMENTED", "submittedAt": "2026-12-01T10:20:00Z"}}},
		}),
		ghNode("acme/api", 2, "OPEN", "feat/broken", map[string]any{"mergeable": "CONFLICTING", "mergeStateStatus": "SOMETHING_NEW", "repository": ghRepo("acme/api", false, true, true, false),
			"commits": ghCommits("FAILURE",
				checkRun("lint", "COMPLETED", "FAILURE", "https://github.com/acme/api/actions/runs/777/job/888"),
				checkRun("tests", "IN_PROGRESS", "", "https://github.com/acme/api/actions/runs/778/job/889"),
				checkRun("docs", "COMPLETED", "SUCCESS", ""), checkRun("optional", "COMPLETED", "SKIPPED", ""),
				map[string]any{"__typename": "StatusContext", "context": "ci/legacy", "state": "ERROR", "targetUrl": "https://ci.example/1"},
				map[string]any{"__typename": "StatusContext", "context": "ci/ok", "state": "SUCCESS"})}),
		busy,
		ghNode("acme/api", 4, "MERGED", "feat/old", map[string]any{"mergedAt": "2026-11-30T10:00:00Z", "mergedBy": map[string]any{"login": "bob"}, "mergeCommit": map[string]any{"oid": "m4"}}),
	}}}
	sy := newSyncer(s, f)
	if err := sy.round(ctx); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"mergeable mergeStateStatus isInMergeQueue isMergeQueueEnabled", "autoMergeRequest { enabledAt mergeMethod enabledBy { login } }",
		"mergeQueueEntry { position state enqueuedAt }", "contexts(first: 100)", "squashMergeAllowed mergeCommitAllowed rebaseMergeAllowed autoMergeAllowed", "mergedBy { login }", "headRefOid", "assignees(first: 10)"} {
		if !strings.Contains(strings.Join(f.calls[0], " "), want) {
			t.Errorf("the one fragment asks for %q", want)
		}
	}
	one, _ := s.PR(ctx, PRRef{"acme/api", 1})
	if one.Mergeable != "mergeable" || one.MergeState != "clean" || one.HeadOID != "cafe01" || !one.QueueRequired || !one.InQueue || one.QueuePosition != 3 || one.QueueState != "awaiting_checks" ||
		one.AutoMerge != "squash" || one.AutoMergeBy != "me" || one.AutoMergeAt != "2026-12-01T10:30:00Z" || len(one.Assignees) != 1 || one.Assignees[0] != "sindri" || one.FailingChecks != nil {
		t.Fatalf("a PR in the queue with auto-merge on: %+v", one)
	}
	if len(one.Reviewers) != 2 || !one.Reviewers[0].Bot || one.Reviewers[0].Login != "chatgpt-codex-connector" || one.Reviewers[1].Bot {
		t.Fatalf("a review author's type is kept: %+v", one.Reviewers)
	}
	two, _ := s.PR(ctx, PRRef{"acme/api", 2})
	if two.Mergeable != "conflicting" || two.MergeState != "unknown" || two.InQueue || two.AutoMerge != "" || len(two.FailingChecks) != 3 ||
		two.FailingChecks[0] != (PRCheck{"lint", "failure", "https://github.com/acme/api/actions/runs/777/job/888", ""}) || two.FailingChecks[1] != (PRCheck{"ci/legacy", "failure", "https://ci.example/1", ""}) ||
		two.FailingChecks[2] != (PRCheck{"tests", "pending", "https://github.com/acme/api/actions/runs/778/job/889", ""}) {
		t.Fatalf("failing checks first, then those running; passing and skipped ones left out: %+v", two.FailingChecks)
	}
	if three, _ := s.PR(ctx, PRRef{"acme/api", 3}); len(three.FailingChecks) != maxFailingChecks {
		t.Fatalf("the failing checks are capped: %d", len(three.FailingChecks))
	}
	if four, _ := s.PR(ctx, PRRef{"acme/api", 4}); four.MergedBy != "bob" || four.State != "merged" {
		t.Fatalf("who merged: %+v", four)
	}
	// The repo's methods are the last PR seen's: the same for every PR of one.
	if r := s.PRRepos(ctx)["acme/api"]; !r.Squash || !r.Merge || r.Rebase || !r.AutoMerge {
		t.Fatalf("the repo allows: %+v", r)
	}

	before := changesOf(t, s, "pr")
	if err := sy.round(ctx); err != nil || changesOf(t, s, "pr") != before {
		t.Fatalf("a round that finds the same announces nothing: %v", err)
	}
}

func TestRecentlyMergedPRsAreSyncedFromTheReposWorkedInAndShowTheirRelease(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	now := time.Now().UTC()
	clockAt(s, now)
	ts := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
	merged := func(repo string, n int, by, author string, at time.Duration, extra map[string]any) map[string]any {
		e := map[string]any{"mergedAt": ts(at), "mergedBy": map[string]any{"login": by}, "mergeCommit": map[string]any{"oid": fmt.Sprintf("c%d", n)},
			"author": map[string]any{"login": author}, "reviewDecision": "APPROVED", "createdAt": ts(at + 5*time.Hour), "updatedAt": ts(at)}
		for k, v := range extra {
			e[k] = v
		}
		return ghNode(repo, n, "MERGED", "feat/m"+strconv.Itoa(n), e)
	}
	mine := ghNode("acme/api", 1, "OPEN", "feat/mine", map[string]any{"author": map[string]any{"login": "me"}, "createdAt": ts(5 * time.Hour), "updatedAt": ts(time.Hour)})
	f := &fakeGH{login: "me", search: [][]map[string]any{{mine}}, merged: [][]map[string]any{{
		merged("acme/api", 50, "bob", "alice", 3*time.Hour, nil),
		merged("acme/api", 51, "carol", "alice", 20*time.Minute, nil),
		merged("acme/api", 49, "erin", "dave", 40*time.Hour, nil),
		merged("acme/web", 7, "bob", "me", 2*time.Hour, nil),
	}}, releases: map[string][]map[string]any{
		"acme/api": {{"tagName": "v2.0.0", "isDraft": false, "isPrerelease": false, "publishedAt": ts(time.Hour)}},
		"acme/web": nil,
	}, compare: map[string]string{"acme/api c50 v2.0.0": "ahead"}}
	sy := newSyncer(s, f)
	if err := sy.round(ctx); err != nil {
		t.Fatal(err)
	}
	var mergedQ string
	for _, call := range f.calls {
		if q := strings.Join(call, " "); strings.Contains(q, "is:merged") {
			mergedQ += q
		}
	}
	from := now.AddDate(0, 0, -7).Format("2006-01-02")
	if strings.Count(mergedQ, "is:pr is:merged merged:>="+from) != 1 || !strings.Contains(mergedQ, "repo:acme/api") {
		t.Fatalf("one search for the PRs merged in the window, in the repos the account authored in: %s", mergedQ)
	}
	if got, _ := s.PR(ctx, PRRef{"acme/api", 50}); got.MergedBy != "bob" || !got.ReleaseKnown || got.ReleasedIn != "v2.0.0" {
		t.Fatalf("released: %+v", got)
	}
	if got, _ := s.PR(ctx, PRRef{"acme/api", 51}); !got.ReleaseKnown || got.ReleasedIn != "" {
		t.Fatalf("merged after the release: known, not released: %+v", got)
	}
	if got, _ := s.PR(ctx, PRRef{"acme/web", 7}); got.ReleaseKnown {
		t.Fatalf("a repo with no releases: not known: %+v", got)
	}

	if err := s.SetToolAccount(ctx, "gh", "me"); err != nil {
		t.Fatal(err)
	}
	_, page := c.do("GET", "/prs", nil, nil)
	sec := page[strings.Index(page, `id="merged"`):strings.Index(page, `id="mine"`)]
	minePart := page[strings.Index(page, `id="mine"`):]
	if !strings.Contains(minePart, "web#7") || strings.Contains(sec, "web#7") {
		t.Errorf("a PR the operator wrote is under Your merged PRs, not among the others':\n%s", minePart)
	}
	if !strings.Contains(minePart, `<span class="badge pr-merged">merged</span>`) || !strings.Contains(minePart, "<span>2h ago</span>") {
		t.Errorf("a PR under Your merged PRs carries the merged chip as the others' do:\n%s", minePart)
	}
	if !inOrder(sec, "Recently merged", "api#51", "merged 20m ago by carol", "not released yet", "api#50", "merged 3h ago by bob", "released in <b>v2.0.0</b>", "api#49") ||
		strings.Count(sec, "by alice") != 2 || !strings.Contains(sec, "api#49") || !strings.Contains(sec, "merged 1d ago by erin") {
		t.Fatalf("newest merged first, with who merged and what holds it:\n%s", sec)
	}
	if strings.Count(sec, `<div class="pr-acts">`) != 0 {
		t.Fatal("a merged PR has no actions")
	}
	if err := s.SetSettings(ctx, map[string]string{settingPRWindow: "1"}); err != nil {
		t.Fatal(err)
	}
	if _, page = c.do("GET", "/prs", nil, nil); !strings.Contains(page, "merged in the last day") || strings.Contains(page[strings.Index(page, `id="merged"`):], "api#49") {
		t.Fatalf("the window bounds the merged list too")
	}
	if _, page = c.do("GET", "/prs?all=1", nil, nil); !strings.Contains(page[strings.Index(page, `id="merged"`):], "api#49") {
		t.Fatalf("all shows older merges")
	}
}

func TestMergedSearchesFitGitHubsQueryLength(t *testing.T) {
	var repos []string
	for i := 0; i < 30; i++ {
		repos = append(repos, fmt.Sprintf("acme/service-number-%d", i))
	}
	qs := mergedQueries(append(repos, "not a repo"), "2026-11-25")
	if len(qs) < 2 {
		t.Fatalf("a long list is split: %v", qs)
	}
	seen := map[string]bool{}
	for _, q := range qs {
		if len(q) > searchQueryMax || !strings.HasPrefix(q, "is:pr is:merged merged:>=2026-11-25 repo:") {
			t.Errorf("a query within the limit: %d %q", len(q), q)
		}
		for _, f := range strings.Fields(q) {
			if r, ok := strings.CutPrefix(f, "repo:"); ok {
				seen[r] = true
			}
		}
	}
	if len(seen) != 30 {
		t.Fatalf("every repo is searched: %d", len(seen))
	}
	if got := mergedQueries(nil, "2026-11-25"); got != nil {
		t.Fatalf("no repos, no search: %v", got)
	}
	p := &prSyncer{cfg: PRSyncConfig{Days: 10}}
	if p.syncDays(PRSettings{WindowDays: 7}) != 10 || p.syncDays(PRSettings{WindowDays: 30}) != 30 || p.syncDays(PRSettings{WindowDays: 365}) != maxSyncDays || p.syncDays(PRSettings{}) != 10 {
		t.Fatal("the sync reaches back as far as the window, within a bound")
	}
	if mergedLookback(PRSettings{}) != 30 || mergedLookback(PRSettings{WindowDays: 7}) != 7 || mergedLookback(PRSettings{WindowDays: 90}) != 30 {
		t.Fatal("merged PRs are looked for within the window, at most thirty days back")
	}
}

func TestStackedAndPairedPRsAreFoundAndListedTogether(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	now := time.Now().UTC()
	clockAt(s, now)
	ts := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
	pr := func(repo string, n int, head, base string, age time.Duration) PullRequest {
		return PullRequest{Repo: repo, Number: n, Title: fmt.Sprintf("%s change %d", repoName(repo), n), URL: fmt.Sprintf("https://github.com/%s/pull/%d", repo, n), Author: "me",
			State: "open", HeadRef: head, BaseRef: base, Checks: "none", Review: "none", CreatedAt: ts(age), UpdatedAt: ts(age), SyncedAt: ts(age)}
	}
	if _, err := s.UpsertPRs(ctx, []PullRequest{
		pr("acme/api", 12, "feat/other", "main", time.Hour),
		pr("acme/api", 11, "feat/x-part-2", "feat/x", 2*time.Hour),
		pr("acme/api", 10, "feat/x", "main", 3*time.Hour),
		pr("acme/web", 4, "feat/x", "main", 4*time.Hour),
		pr("acme/web", 5, "feat/x", "main", 5*time.Hour),
		pr("acme/fork", 1, "main", "main", time.Hour),
		pr("acme/fork", 2, "feat/y", "main", time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	task, _ := s.CreateTask(ctx, NewTask{Name: "feat-x", Branch: "feat/x"})
	other, _ := s.CreateTask(ctx, NewTask{Name: "feat-other", Branch: "feat/other"})
	for _, r := range []PRRef{{"acme/api", 12}, {"acme/api", 11}, {"acme/api", 10}, {"acme/web", 4}} {
		if _, err := s.LinkPR(ctx, task.ID, r, "agent"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.LinkPR(ctx, other.ID, PRRef{"acme/web", 5}, "agent"); err != nil {
		t.Fatal(err)
	}

	open, _ := s.PRs(ctx, PRFilter{State: "open"})
	rels := prRelations(open, s.prTasks(ctx))
	if r := rels["acme/api#11"]; r.StackedOn == nil || r.StackedOn.Number != 10 || len(r.Pairs) != 0 {
		t.Fatalf("stacked on the PR whose head is its base: %+v", r)
	}
	if r := rels["acme/api#10"]; r.StackedOn != nil || len(r.Pairs) != 1 || r.Pairs[0].Ref().String() != "acme/web#4" {
		t.Fatalf("paired with the other repo's PR of the same task and branch: %+v", r)
	}
	if r := rels["acme/web#4"]; len(r.Pairs) != 1 || r.Pairs[0].Number != 10 {
		t.Fatalf("pairing goes both ways: %+v", r)
	}
	if _, ok := rels["acme/web#5"]; ok {
		t.Fatal("the same branch name in another task's PR is no pair")
	}
	if _, ok := rels["acme/fork#2"]; ok {
		t.Fatal("a fork's main is not what a PR is stacked on")
	}

	rc := &prRowCtx{rels: rels, tasks: s.prTasks(ctx), repos: map[string]PRRepo{}}
	var rows []prRow
	for _, p := range open {
		if strings.HasPrefix(p.Repo, "acme/api") || p.Number == 4 {
			rows = append(rows, rc.row(p, "page"))
		}
	}
	got := arrangeRows(newestFirstRows(rows))
	var order []string
	for _, r := range got {
		order = append(order, r.Ref().String()+map[bool]string{true: "*", false: ""}[r.Under])
	}
	if strings.Join(order, " ") != "acme/api#12 acme/api#10 acme/web#4 acme/api#11*" {
		t.Fatalf("a PR stacked on one in the list sits right under it, a pair beside it: %v", order)
	}

	_, page := c.do("GET", "/prs", nil, nil)
	if !inOrder(page, "api#12", "api#10", "pairs with <a href=\"https://github.com/acme/web/pull/4\"", "web#4", "api#11", "stacked on <a href=\"https://github.com/acme/api/pull/10\"") {
		t.Fatalf("the page says how they relate:\n%s", page)
	}
	if !strings.Contains(page, `class="prrow under"`) {
		t.Fatal("a stacked PR is indented under its base")
	}
}

func newestFirstRows(rows []prRow) []prRow {
	return newestFirst(rows, func(r prRow) string { return r.CreatedAt })
}

func TestWhatMayBeDoneToAPR(t *testing.T) {
	approved := PullRequest{Repo: "acme/rent-api", Number: 4508, State: "open", SyncedAt: "x", Review: "approved", Checks: "success", Mergeable: "mergeable", MergeState: "clean", BaseRef: "main", HeadOID: "beef"}
	all := PRRepo{Squash: true, Merge: true, Rebase: true, AutoMerge: true}
	keys := func(p PullRequest, r PRRepo) string {
		var out []string
		for _, a := range prActionsFor(p, r, true) {
			out = append(out, a.Key+"/"+a.Method)
		}
		return strings.Join(out, " ")
	}
	with := func(f func(*PullRequest)) PullRequest { p := approved; f(&p); return p }

	if got := keys(approved, all); got != "merge/squash" {
		t.Errorf("squash when it is allowed: %q", got)
	}
	if got := keys(approved, PRRepo{Merge: true, Rebase: true}); got != "merge/merge" {
		t.Errorf("else a merge commit: %q", got)
	}
	if got := keys(approved, PRRepo{Rebase: true}); got != "merge/rebase" {
		t.Errorf("else rebase: %q", got)
	}
	if got := keys(approved, PRRepo{}); got != "" {
		t.Errorf("a repo that allows no merge: %q", got)
	}
	if a := prActionsFor(approved, all, true)[0]; a.Ask != "Squash and merge rent-api#4508?" || a.Confirm != "Merge" {
		t.Errorf("the question: %+v", a)
	}
	if got := keys(with(func(p *PullRequest) { p.Review, p.MergeState = "none", "clean" }), all); got != "merge/squash" {
		t.Errorf("no review required, and GitHub calls it clean: %q", got)
	}
	if got := keys(with(func(p *PullRequest) { p.Review, p.MergeState = "none", "blocked" }), all); got != "" {
		t.Errorf("a review is missing: %q", got)
	}
	for name, p := range map[string]PullRequest{
		"changes requested": with(func(p *PullRequest) { p.Review = "changes_requested" }),
		"conflicts":         with(func(p *PullRequest) { p.Mergeable, p.MergeState = "conflicting", "dirty" }),
		"blocked":           with(func(p *PullRequest) { p.MergeState = "blocked" }),
		"unstable":          with(func(p *PullRequest) { p.MergeState = "unstable" }),
		"unknown":           with(func(p *PullRequest) { p.Mergeable, p.MergeState = "unknown", "unknown" }),
		"closed":            with(func(p *PullRequest) { p.State = "closed" }),
		"not synced":        with(func(p *PullRequest) { p.SyncedAt = "" }),
	} {
		if got := keys(p, all); got != "" {
			t.Errorf("%s offers %q", name, got)
		}
	}
	if got := keys(approved, PRRepo{Squash: true}); got != "merge/squash" || len(prActionsFor(approved, all, false)) != 0 {
		t.Errorf("a repo not synced yet offers no merge: %q", got)
	}

	queue := with(func(p *PullRequest) { p.QueueRequired = true })
	if a := prActionsFor(queue, all, true); len(a) != 1 || a[0].Key != "queue" || a[0].Label != "Add to merge queue" || a[0].Method != "" {
		t.Errorf("a queue is joined: %+v", a)
	}
	if got := keys(with(func(p *PullRequest) { p.InQueue, p.QueueState, p.QueueRequired = true, "queued", true }), all); got != "" {
		t.Errorf("a queued PR is left to GitHub: %q", got)
	}

	running := with(func(p *PullRequest) { p.Checks, p.MergeState = "pending", "blocked" })
	if got := keys(running, all); got != "auto/squash" {
		t.Errorf("approved, checks running: auto-merge: %q", got)
	}
	if got := keys(running, PRRepo{Squash: true}); got != "" {
		t.Errorf("a repo that does not allow auto-merge: %q", got)
	}
	if got := keys(with(func(p *PullRequest) { p.Checks, p.MergeState, p.Review = "pending", "blocked", "review_required" }), all); got != "" {
		t.Errorf("not approved: %q", got)
	}
	if got := keys(with(func(p *PullRequest) { p.AutoMerge = "squash" }), all); got != "disable-auto/" {
		t.Errorf("auto-merge on is turned off: %q", got)
	}

	if got := keys(with(func(p *PullRequest) { p.MergeState = "behind"; p.Checks = "success" }), all); got != "update/" {
		t.Errorf("behind its base: %q", got)
	}
	if got := keys(with(func(p *PullRequest) { p.Draft, p.MergeState = true, "draft" }), all); got != "ready/" {
		t.Errorf("a draft: %q", got)
	}
	failing := with(func(p *PullRequest) {
		p.Checks, p.MergeState, p.Review = "failure", "unstable", "review_required"
		p.FailingChecks = []PRCheck{{"lint", "failure", "https://github.com/acme/rent-api/actions/runs/11/job/1", ""}, {"unit", "failure", "https://github.com/acme/rent-api/actions/runs/11/job/2", ""},
			{"e2e", "failure", "https://github.com/acme/rent-api/actions/runs/12/job/3", ""}, {"ext", "failure", "https://ci.example/9", ""}, {"slow", "pending", "https://github.com/acme/rent-api/actions/runs/13/job/4", ""}}
	})
	if a := prActionsFor(failing, all, true); len(a) != 1 || a[0].Key != "rerun" || strings.Join(a[0].Runs, ",") != "11,12" || !strings.Contains(a[0].Ask, "2 workflow runs") {
		t.Errorf("a re-run covers each workflow run of a failing check, once: %+v", a)
	}
	if got := keys(with(func(p *PullRequest) {
		p.Checks, p.MergeState, p.FailingChecks = "failure", "unstable", []PRCheck{{"ext", "failure", "https://ci.example/9", ""}}
	}), all); got != "" {
		t.Errorf("no run to re-run: %q", got)
	}
}

func TestEveryActionsGHCommand(t *testing.T) {
	p := PullRequest{Repo: "acme/rent-api", Number: 4508, HeadOID: "beef", BaseRef: "main"}
	for _, c := range []struct {
		a    prAction
		want []string
	}{
		{prAction{Key: "merge", Method: "squash"}, []string{"pr merge 4508 --squash --match-head-commit beef -R acme/rent-api"}},
		{prAction{Key: "merge", Method: "merge"}, []string{"pr merge 4508 --merge --match-head-commit beef -R acme/rent-api"}},
		{prAction{Key: "merge", Method: "rebase"}, []string{"pr merge 4508 --rebase --match-head-commit beef -R acme/rent-api"}},
		{prAction{Key: "queue"}, []string{"pr merge 4508 --match-head-commit beef -R acme/rent-api"}},
		{prAction{Key: "auto", Method: "squash"}, []string{"pr merge 4508 --auto --squash --match-head-commit beef -R acme/rent-api"}},
		{prAction{Key: "auto"}, []string{"pr merge 4508 --match-head-commit beef -R acme/rent-api"}},
		{prAction{Key: "disable-auto"}, []string{"pr merge 4508 --disable-auto -R acme/rent-api"}},
		{prAction{Key: "update"}, []string{"pr update-branch 4508 -R acme/rent-api"}},
		{prAction{Key: "ready"}, []string{"pr ready 4508 -R acme/rent-api"}},
		{prAction{Key: "rerun", Runs: []string{"11", "12"}}, []string{"run rerun 11 --failed -R acme/rent-api", "run rerun 12 --failed -R acme/rent-api"}},
	} {
		var got []string
		for _, args := range c.a.ghArgs(p) {
			got = append(got, strings.Join(args, " "))
			for _, a := range args {
				if a == "--admin" {
					t.Errorf("%s: never --admin", c.a.Key)
				}
			}
		}
		if strings.Join(got, "|") != strings.Join(c.want, "|") {
			t.Errorf("%s/%s: %v, want %v", c.a.Key, c.a.Method, got, c.want)
		}
	}
}

// actionServer is a panel with a PR synced from the fake gh, ready to merge.
func actionServer(t *testing.T, node map[string]any) (*Store, client, *fakeGH) {
	t.Helper()
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	node["author"] = map[string]any{"login": "me"}
	f := &fakeGH{login: "me", byNumber: map[string]map[string]any{"acme/rent-api#12": node}}
	sy := newSyncer(s, f)
	if _, err := sy.refresh(ctx, PRRef{"acme/rent-api", 12}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetToolAccount(ctx, "gh", "me"); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	return s, c, f
}

func TestSomeoneElsesPROffersNoAction(t *testing.T) {
	ctx := context.Background()
	s, c, _ := actionServer(t, readyNode("acme/rent-api", 12, nil))
	if _, err := s.UpsertPRs(ctx, []PullRequest{{Repo: "acme/rent-api", Number: 12, Title: "theirs", URL: "https://github.com/acme/rent-api/pull/12",
		Author: "vignir", State: "open", Checks: "success", Review: "approved", Mergeable: "mergeable", MergeState: "clean"}}); err != nil {
		t.Fatal(err)
	}
	if _, page := c.do("GET", "/prs?all=1", nil, nil); strings.Contains(page, "Squash and merge") {
		t.Errorf("an approved PR the operator neither wrote nor took on in a task is its author's to merge:\n%s", page)
	}
}

func actionCalls(f *fakeGH) []string {
	var out []string
	for _, c := range f.calls {
		if len(c) > 0 && (c[0] == "pr" || c[0] == "run") {
			out = append(out, strings.Join(c, " "))
		}
	}
	return out
}

func TestAnActionAsksFirstAndOnlyTheConfirmationSendsIt(t *testing.T) {
	ctx := context.Background()
	node := readyNode("acme/rent-api", 12, nil)
	s, c, f := actionServer(t, node)
	f.after = func(args []string) {
		if args[0] == "pr" && args[1] == "merge" {
			f.byNumber["acme/rent-api#12"] = ghNode("acme/rent-api", 12, "MERGED", "feat/n12", map[string]any{"mergedAt": "2026-12-02T12:00:00Z", "mergedBy": map[string]any{"login": "me"},
				"mergeCommit": map[string]any{"oid": "m12"}, "repository": ghRepo("acme/rent-api", true, true, false, true)})
		}
	}

	_, page := c.do("GET", "/prs", nil, nil)
	if !strings.Contains(page, "<summary class=\"mini\">Squash and merge</summary>") || !strings.Contains(page, "Squash and merge rent-api#12?") ||
		!strings.Contains(page, `hx-post="/prs/acme/rent-api/12/merge"`) || !strings.Contains(page, ">cancel</button>") {
		t.Fatalf("the row offers the merge with its question already there:\n%s", page)
	}

	r := hxDo(t, c, "POST", "/prs/acme/rent-api/12/merge", url.Values{"view": {"page"}}, hx)
	if r.code != 200 || !strings.Contains(r.body, `id="pc-acme-rent-api-12-merge" open`) || !strings.Contains(r.body, "Squash and merge rent-api#12?") || len(f.calls) != 0 {
		t.Fatalf("a post that does not confirm sends nothing to GitHub, and asks: %d %s %v", r.code, r.body, f.calls)
	}

	if r = hxDo(t, c, "POST", "/prs/acme/rent-api/12/merge", url.Values{"confirm": {"1"}, "method": {"merge"}}, hx); r.code != 409 || len(actionCalls(f)) != 0 {
		t.Fatalf("it merges the way it was asked: %d %s", r.code, r.body)
	}

	r = hxDo(t, c, "POST", "/prs/acme/rent-api/12/merge", url.Values{"confirm": {"1"}, "method": {"squash"}, "view": {"page"}}, hx)
	if got := actionCalls(f); r.code != 200 || len(got) != 1 || got[0] != "pr merge 12 --squash --match-head-commit cafe01 -R acme/rent-api" {
		t.Fatalf("confirmed: %d %v %s", r.code, got, r.body)
	}
	if !strings.HasPrefix(r.body, `<div class="prrow"`) || !strings.Contains(r.body, `badge pr-merged`) || strings.Contains(r.body, "<details") {
		t.Fatalf("the row answers with the PR as GitHub now has it: %s", r.body)
	}
	var graphql int
	for _, call := range f.calls {
		if call[1] == "graphql" {
			graphql++
		}
	}
	if graphql < 2 {
		t.Fatalf("the PR is read before the merge and after it: %d lookups", graphql)
	}
	got, _ := s.PR(ctx, PRRef{"acme/rent-api", 12})
	if got.State != "merged" {
		t.Fatalf("recorded at once: %+v", got)
	}
	calls, _ := s.ToolCalls(ctx, ToolCallFilter{Tool: "gh", Limit: 50})
	found := false
	for _, call := range calls {
		found = found || (call.Op == "merge rent-api#12" && call.OK)
	}
	if !found {
		t.Fatalf("the Tools page shows the call: %+v", calls)
	}
}

func TestAnActionThatChangedSinceItWasShownIsNotSent(t *testing.T) {
	_, c, f := actionServer(t, readyNode("acme/rent-api", 12, nil))
	f.byNumber["acme/rent-api#12"] = readyNode("acme/rent-api", 12, map[string]any{"mergeStateStatus": "BLOCKED", "reviewDecision": "CHANGES_REQUESTED"})
	r := hxDo(t, c, "POST", "/prs/acme/rent-api/12/merge", url.Values{"confirm": {"1"}, "method": {"squash"}}, hx)
	if r.code != 409 || !strings.Contains(r.body, "changed since it was shown") || len(actionCalls(f)) != 0 {
		t.Fatalf("a push or a review in between: %d %s %v", r.code, r.body, f.calls)
	}
	f.err = errors.New("network down")
	if r = hxDo(t, c, "POST", "/prs/acme/rent-api/12/merge", url.Values{"confirm": {"1"}, "method": {"squash"}}, hx); r.code != 409 {
		t.Fatalf("what the page showed is no longer on offer: %d %s", r.code, r.body)
	}
}

func TestAGHRefusalIsToldBesideTheRowInGHsWords(t *testing.T) {
	ctx := context.Background()
	s, c, f := actionServer(t, readyNode("acme/rent-api", 12, nil))
	f.actionErr = &ghError{code: 1, stderr: "X Pull request acme/rent-api#12 is not mergeable: the base branch policy prohibits the merge.\nuse --admin to override"}
	r := hxDo(t, c, "POST", "/prs/acme/rent-api/12/merge", url.Values{"confirm": {"1"}, "method": {"squash"}}, hx)
	if r.code != 502 || !strings.Contains(r.body, "is not mergeable: the base branch policy prohibits the merge.") || strings.Contains(strings.TrimSpace(r.body), "\n") {
		t.Fatalf("gh's message, on one line: %d %q", r.code, r.body)
	}
	if st, _ := s.ToolStatuses(ctx, ""); len(st) == 0 || st[0].State == "failing" || st[0].State == "retrying" {
		t.Fatalf("GitHub refusing a merge is not gh failing: %+v", st)
	}
	f.actionErr = &ghError{code: 4, stderr: "To get started with GitHub CLI, please run: gh auth login"}
	if r = hxDo(t, c, "POST", "/prs/acme/rent-api/12/merge", url.Values{"confirm": {"1"}, "method": {"squash"}}, hx); r.code != 502 {
		t.Fatalf("not logged in: %d", r.code)
	}
	calls, _ := s.ToolCalls(ctx, ToolCallFilter{Tool: "gh", Limit: 50})
	var refused, down int
	for _, call := range calls {
		if call.Op == "merge rent-api#12" && call.OK {
			refused++
		}
		if call.Op == "merge rent-api#12" && !call.OK {
			down++
		}
	}
	if refused != 1 || down != 1 {
		t.Fatalf("GitHub's refusal is a call with a note, gh not logged in one that failed: %d %d %+v", refused, down, calls)
	}
}

func TestOnlyTheOperatorMayActOnAPR(t *testing.T) {
	ctx := context.Background()
	s, c, f := actionServer(t, readyNode("acme/rent-api", 12, nil))
	task, _ := s.CreateTask(ctx, NewTask{Name: "feat-x", Branch: "feat/x"})
	if err := s.StartSession(ctx, NewSession{ID: "sess-agent", Role: "task", TaskID: task.ID}); err != nil {
		t.Fatal(err)
	}
	for _, session := range []string{"sess-agent", "no-such-session"} {
		agent := c
		agent.session = session
		for _, confirm := range []string{"", "1"} {
			if code, out := agent.do("POST", "/prs/acme/rent-api/12/merge", url.Values{"confirm": {confirm}, "method": {"squash"}}, hx); code != 403 || !strings.Contains(out, "Only the operator") {
				t.Fatalf("session %q confirm %q: %d %s", session, confirm, code, out)
			}
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("an agent's request reaches no gh: %v", f.calls)
	}
	if code, _ := c.do("POST", "/prs/acme/rent-api/12/merge", url.Values{"confirm": {"1"}, "method": {"squash"}}, map[string]string{"Origin": "https://evil.example"}); code != 403 {
		t.Fatalf("a request from another site is refused like any panel write: %d", code)
	}
	if code, _ := c.do("GET", "/prs/acme/rent-api/12/merge", nil, nil); code != 405 {
		t.Fatalf("it is a POST: %d", code)
	}
	for _, tool := range assistantTools("") {
		if strings.Contains(strings.ToLower(tool), "merge") || strings.Contains(tool, "/prs/") {
			t.Fatalf("the assistant's allowlist has no way to merge: %s", tool)
		}
	}
}

// Each action runs the gh command it names, as the one panel click that
// confirmed it, never with --admin.
func TestEachActionRunsItsGHCommand(t *testing.T) {
	failingRuns := ghCommits("FAILURE", checkRun("lint", "COMPLETED", "FAILURE", "https://github.com/acme/rent-api/actions/runs/11/job/1"),
		checkRun("e2e", "COMPLETED", "FAILURE", "https://github.com/acme/rent-api/actions/runs/12/job/2"))
	for _, c := range []struct {
		name   string
		extra  map[string]any
		draft  bool
		repo   map[string]any
		key    string
		method string
		want   []string
	}{
		{"merge with a merge commit", nil, false, ghRepo("acme/rent-api", false, true, true, true), "merge", "merge", []string{"pr merge 12 --merge --match-head-commit cafe01 -R acme/rent-api"}},
		{"merge by rebase", nil, false, ghRepo("acme/rent-api", false, false, true, true), "merge", "rebase", []string{"pr merge 12 --rebase --match-head-commit cafe01 -R acme/rent-api"}},
		{"the merge queue", map[string]any{"isMergeQueueEnabled": true}, false, nil, "queue", "", []string{"pr merge 12 --match-head-commit cafe01 -R acme/rent-api"}},
		{"auto-merge", map[string]any{"mergeStateStatus": "BLOCKED", "commits": ghCommits("PENDING", checkRun("tests", "IN_PROGRESS", "", ""))}, false, nil, "auto", "squash",
			[]string{"pr merge 12 --auto --squash --match-head-commit cafe01 -R acme/rent-api"}},
		{"turning auto-merge off", map[string]any{"autoMergeRequest": map[string]any{"enabledAt": "2026-12-01T10:30:00Z", "mergeMethod": "SQUASH", "enabledBy": map[string]any{"login": "me"}}}, false, nil, "disable-auto", "",
			[]string{"pr merge 12 --disable-auto -R acme/rent-api"}},
		{"updating the branch", map[string]any{"mergeStateStatus": "BEHIND"}, false, nil, "update", "", []string{"pr update-branch 12 -R acme/rent-api"}},
		{"marking a draft ready", map[string]any{"isDraft": true, "mergeStateStatus": "DRAFT"}, true, nil, "ready", "", []string{"pr ready 12 -R acme/rent-api"}},
		{"re-running failed checks", map[string]any{"mergeStateStatus": "UNSTABLE", "reviewDecision": "REVIEW_REQUIRED", "commits": failingRuns}, false, nil, "rerun", "",
			[]string{"run rerun 11 --failed -R acme/rent-api", "run rerun 12 --failed -R acme/rent-api"}},
	} {
		extra := map[string]any{}
		for k, v := range c.extra {
			extra[k] = v
		}
		if c.repo != nil {
			extra["repository"] = c.repo
		}
		_, client, f := actionServer(t, readyNode("acme/rent-api", 12, extra))
		r := hxDo(t, client, "POST", "/prs/acme/rent-api/12/"+c.key, url.Values{"confirm": {"1"}, "method": {c.method}}, hx)
		got := actionCalls(f)
		if r.code != 200 || strings.Join(got, "|") != strings.Join(c.want, "|") {
			t.Errorf("%s: %d %v, want %v\n%s", c.name, r.code, got, c.want, r.body)
		}
		for _, call := range got {
			if strings.Contains(call, "--admin") {
				t.Errorf("%s: never --admin", c.name)
			}
		}
	}

	// A PR in the merge queue is left to GitHub: nothing is on offer.
	_, client, f := actionServer(t, readyNode("acme/rent-api", 12, map[string]any{"isMergeQueueEnabled": true, "isInMergeQueue": true,
		"mergeQueueEntry": map[string]any{"position": 2, "state": "QUEUED", "enqueuedAt": "2026-12-01T11:00:00Z"}}))
	if r := hxDo(t, client, "POST", "/prs/acme/rent-api/12/merge", url.Values{"confirm": {"1"}}, hx); r.code != 409 || len(actionCalls(f)) != 0 {
		t.Fatalf("a queued PR: %d %s", r.code, r.body)
	}
	_, page := client.do("GET", "/prs", nil, nil)
	if !strings.Contains(page, "in merge queue · #2") || strings.Contains(page, "Remove from queue") {
		t.Errorf("the row says where it is in the queue and links to GitHub (its ref) for more")
	}
}

// What the operator found: a requested reviewer, a person's comment and bots'
// reviews with the decision still REVIEW_REQUIRED is not "without review".
func TestAttentionTellsWhoIsOnAPRApartFromBots(t *testing.T) {
	now := time.Now().UTC()
	ts := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
	day := 24 * time.Hour
	base := PullRequest{Repo: "acme/rent-api", Number: 4492, Title: "Export", Author: "me", State: "open", Checks: "success", Review: "review_required",
		CreatedAt: ts(3 * day), UpdatedAt: ts(time.Hour), SyncedAt: ts(time.Hour)}
	bots := []PRReviewer{{Login: "chatgpt-codex-connector", Bot: true, State: "commented", ReviewedAt: ts(2 * time.Hour)},
		{Login: "github-code-quality", Bot: true, State: "commented", ReviewedAt: ts(2 * time.Hour)}, {Login: "igloo-code-reviewer", State: "commented", ReviewedAt: ts(2 * time.Hour)}}
	asked := PRReviewer{Login: "ekh-anadeainc", Requested: true, RequestedAt: ts(2 * day)}
	human := PRReviewer{Login: "sindri-igloo", State: "commented", ReviewedAt: ts(15 * time.Minute)}
	set := PRSettings{StaleReviewDays: 2, Bots: []string{"igloo-code-reviewer"}}
	with := func(rs ...PRReviewer) PullRequest { p := base; p.Reviewers = rs; return p }
	why := func(p PullRequest) (string, string, string) {
		a, ok := attentionOf(p, now, set)
		if !ok {
			return "", "", ""
		}
		return a.Why, a.Level, a.Note
	}

	p := with(append([]PRReviewer{asked, human}, bots...)...)
	if w, level, _ := why(p); w != "sindri-igloo commented 15m ago · approval needed" || level != "comment" || strings.Contains(w, "without review") {
		t.Fatalf("the real case: %q %q", w, level)
	}
	if w, _, _ := why(with(append([]PRReviewer{asked}, bots...)...)); w != "waiting on ekh-anadeainc 2d" {
		t.Fatalf("a reviewer was asked and no person has answered; bots do not count: %q", w)
	}
	if w, _, _ := why(with(PRReviewer{Login: "ekh-anadeainc", Requested: true, RequestedAt: ts(5 * time.Hour)})); w != "" {
		t.Fatalf("not waiting long enough: %q", w)
	}
	two := with(asked, PRReviewer{Login: "alice", Requested: true, RequestedAt: ts(3 * day)})
	if w, _, _ := why(two); w != "waiting on alice, ekh-anadeainc 3d" {
		t.Fatalf("several asked: %q", w)
	}
	if w, level, _ := why(with(asked, PRReviewer{Login: "sindri-igloo", State: "commented", ReviewedAt: ts(time.Hour)})); w != "sindri-igloo commented 1h ago · approval needed" || level != "comment" {
		t.Fatalf("a person answered after the request: %q", w)
	}
	if w, level, _ := why(with(PRReviewer{Login: "sindri-igloo", State: "changes_requested", ReviewedAt: ts(time.Hour)})); w != "sindri-igloo requested changes" || level != "changes" {
		t.Fatalf("changes requested by a person: %q", w)
	}
	if w, level, note := why(with(bots...)); w != "open 3d, no reviewer" || level != "stale" || note != "bots only: 3 bot reviews, no person has reviewed" {
		t.Fatalf("only bots reviewed: %q %q %q", w, level, note)
	}
	if w, _, note := why(with()); w != "open 3d, no reviewer" || note != "" {
		t.Fatalf("nobody asked, nobody reviewed: %q %q", w, note)
	}
	if w, _, _ := why(with(PRReviewer{Login: "me", State: "commented", ReviewedAt: ts(time.Hour)})); w != "open 3d, no reviewer" {
		t.Fatalf("the author's own comment is no review: %q", w)
	}
	if w, _, _ := why(with(PRReviewer{Login: "sindri-igloo", State: "dismissed", ReviewedAt: ts(time.Hour)})); w != "open 3d, no reviewer" {
		t.Fatalf("a dismissed review is no review: %q", w)
	}
	young := with()
	young.CreatedAt = ts(time.Hour)
	if w, _, _ := why(young); w != "" {
		t.Fatalf("not open long enough: %q", w)
	}
	draft := with()
	draft.Draft = true
	if w, _, _ := why(draft); w != "" {
		t.Fatalf("a draft needs no reviewer: %q", w)
	}
	set.Bots = nil
	if w, _, _ := why(with(bots...)); w != "sindri-igloo commented" && !strings.HasPrefix(w, "igloo-code-reviewer commented ") {
		t.Fatalf("a bot app not listed is a person: %q", w)
	}
}

func TestAPRRowSaysWhoIsOnIt(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	now := time.Now().UTC()
	clockAt(s, now)
	ts := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
	day := 24 * time.Hour
	if _, err := s.UpsertPRs(ctx, []PullRequest{{Repo: "acme/rent-api", Number: 4492, Title: "Export", URL: "https://github.com/acme/rent-api/pull/4492", Author: "me", State: "open", Checks: "success",
		Review: "review_required", CreatedAt: ts(3 * day), UpdatedAt: ts(time.Hour), SyncedAt: ts(time.Hour), Assignees: []string{"sindri-igloo"}, Reviewers: []PRReviewer{
			{Login: "ekh-anadeainc", Requested: true, RequestedAt: ts(2 * day)},
			{Login: "sindri-igloo", State: "commented", ReviewedAt: ts(15 * time.Minute)},
			{Login: "chatgpt-codex-connector", Bot: true, State: "commented", ReviewedAt: ts(2 * time.Hour)},
			{Login: "github-code-quality", Bot: true, State: "commented", ReviewedAt: ts(2 * time.Hour)},
			{Login: "igloo-code-reviewer", State: "commented", ReviewedAt: ts(2 * time.Hour)}}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetToolAccount(ctx, "gh", "me"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSettings(ctx, map[string]string{settingBotLogins: "igloo-code-reviewer"}); err != nil {
		t.Fatal(err)
	}
	_, page := c.do("GET", "/prs", nil, nil)
	att := page[strings.Index(page, `id="open"`):]
	if !strings.Contains(att, "sindri-igloo commented 15m ago · approval needed") || strings.Contains(att, "without review") || strings.Contains(att, "open 3d") {
		t.Fatalf("the reason:\n%s", att)
	}
	for _, want := range []string{"waiting on ekh-anadeainc", "sindri-igloo commented 15m ago", "assigned to sindri-igloo", "3 bot reviews", "chatgpt-codex-connector: commented 2h ago"} {
		if !strings.Contains(att, want) {
			t.Errorf("the row shows %q:\n%s", want, att)
		}
	}
	_, now1 := c.do("GET", "/", nil, nil)
	inbox := now1[strings.Index(now1, `id="inbox"`):strings.Index(now1, `id="active"`)]
	if !strings.Contains(inbox, `<span class="st st-wait">commented</span>`) || !strings.Contains(inbox, "3 bot reviews") {
		t.Errorf("the inbox row:\n%s", inbox)
	}
}

func TestYourOpenPRsIsOneListOfEveryPRTheOperatorOwns(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	now := time.Now().UTC()
	clockAt(s, now)
	ts := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
	pr := func(n int, author string, updated time.Duration, mod func(*PullRequest)) PullRequest {
		p := PullRequest{Repo: "acme/api", Number: n, Title: "PR number " + strconv.Itoa(n), URL: "https://github.com/acme/api/pull/" + strconv.Itoa(n), Author: author,
			State: "open", Checks: "success", Review: "none", HeadRef: "feat/b" + strconv.Itoa(n), BaseRef: "main", CreatedAt: ts(5 * time.Hour), UpdatedAt: ts(updated), SyncedAt: ts(updated)}
		if mod != nil {
			mod(&p)
		}
		return p
	}
	if _, err := s.UpsertPRs(ctx, []PullRequest{
		pr(1, "me", time.Hour, nil),
		pr(2, "me", 96*time.Hour, func(p *PullRequest) { p.Checks = "failure" }),
		pr(3, "me", 72*time.Hour, func(p *PullRequest) { p.Review = "approved" }),
		pr(4, "someone", 2*time.Hour, nil),
		pr(5, "someone", time.Minute, nil),
		pr(6, "me", time.Minute, func(p *PullRequest) { p.BaseRef = "feat/b2" }),
		pr(7, "me", 3*time.Hour, nil),
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetToolAccount(ctx, "gh", "me"); err != nil {
		t.Fatal(err)
	}
	proj, _ := s.CreateProject(ctx, "billing", "")
	inProject, _ := s.CreateTask(ctx, NewTask{Name: "feat-x", ProjectID: proj.ID, Branch: "feat-x"})
	loose, _ := s.CreateTask(ctx, NewTask{Name: "feat-y", Branch: "feat-y"})
	for task, n := range map[string]int{inProject.ID: 7, loose.ID: 4} {
		if _, err := s.LinkPR(ctx, task, PRRef{"acme/api", n}, "agent"); err != nil {
			t.Fatal(err)
		}
	}
	section := func(page string) string {
		return page[strings.Index(page, `id="open"`):strings.Index(page, `id="merged"`)]
	}
	approved := func(page string) string {
		return page[strings.Index(page, `id="approved"`):strings.Index(page, `id="queued"`)]
	}

	_, page := c.do("GET", "/prs", nil, nil)
	open := section(page)
	for n := 1; n <= 7; n++ {
		want := 1
		if n == 5 {
			want = 0
		}
		where := open
		if n == 3 {
			where = approved(page)
		}
		if got := strings.Count(page, `id="prr-acme-api-`+strconv.Itoa(n)+`"`); got != want || strings.Count(where, `id="prr-acme-api-`+strconv.Itoa(n)+`"`) != want {
			t.Errorf("api#%d is on the page %d times, wanted %d, under Your open PRs, or Your approved PRs when approved", n, got, want)
		}
	}
	if !strings.Contains(open, `Your open PRs <span class="count">5 · 1 need you</span>`) {
		t.Errorf("the header counts every PR and those needing the operator:\n%s", open)
	}
	if !inOrder(open, "prr-acme-api-2", "checks failing", "prr-acme-api-6", "prr-acme-api-1", "prr-acme-api-4", "prr-acme-api-7") || !strings.Contains(approved(page), "approved, not merged") {
		t.Errorf("those needing the operator first, then the rest by latest activity, a stacked PR under its base:\n%s", open)
	}
	if !strings.Contains(open, `<div class="prrow under" data-row="prrow" id="prr-acme-api-6">`) || strings.Count(open, `class="prrow under"`) != 1 {
		t.Errorf("api#6 is stacked under api#2")
	}
	if !strings.Contains(open, `>billing › feat-x</a>`) || !strings.Contains(open, `href="/t/`+inProject.ID+`"`) || !strings.Contains(open, `>feat-y</a>`) || strings.Contains(open, "billing › feat-y") {
		t.Errorf("the task, with its project when it has one, ends the meta line and links to the task:\n%s", open)
	}
	if strings.Contains(open, `class="prgh"`) || !strings.Contains(open, `data-group="none" class="on"`) {
		t.Errorf("ungrouped by default")
	}

	_, page = c.do("GET", "/prs?group=project", nil, nil)
	open = section(page)
	if !inOrder(open, `class="prgh"><a href="/p/`+proj.ID+`">billing</a>`, "prr-acme-api-7", `class="prgh">No project`, "prr-acme-api-2", "prr-acme-api-6", "prr-acme-api-1", "prr-acme-api-4") {
		t.Errorf("grouped by project, the rows in the same order within each group:\n%s", open)
	}
	if strings.Contains(open, ">billing › feat-x</a>") || !strings.Contains(open, ">feat-x</a>") || !strings.Contains(open, `data-group="project" class="on"`) || !strings.Contains(open, `data-explicit="1"`) {
		t.Errorf("the heading names the project, so the chip does not")
	}
	if !strings.Contains(open, `data-key="pm-opengrp-acme-api-2"`) {
		t.Errorf("a grouped row is drawn in its own view, so what an action answers with is grouped too")
	}
}
