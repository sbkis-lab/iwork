package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeGH stands in for gh: it answers GraphQL queries from canned PRs and
// releases, compares from a table, and records every call.
type fakeGH struct {
	login    string
	search   [][]map[string]any // pages of search nodes
	byNumber map[string]map[string]any
	releases map[string][]map[string]any
	compare  map[string]string // "repo commit tag" -> status
	err      error
	calls    [][]string
}

func ghNode(repo string, number int, state, head string, extra map[string]any) map[string]any {
	n := map[string]any{
		"number": number, "title": fmt.Sprintf("PR %d", number), "url": fmt.Sprintf("https://github.com/%s/pull/%d", repo, number),
		"isDraft": false, "state": state, "createdAt": "2026-12-01T09:00:00Z", "updatedAt": "2026-12-01T10:00:00Z",
		"mergedAt": nil, "headRefName": head, "baseRefName": "main", "author": map[string]any{"login": "someone"},
		"repository": map[string]any{"nameWithOwner": repo}, "mergeCommit": nil, "reviewDecision": "REVIEW_REQUIRED",
		"commits": map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{"statusCheckRollup": map[string]any{"state": "PENDING"}}}}},
	}
	for k, v := range extra {
		n[k] = v
	}
	return n
}

func (f *fakeGH) run(ctx context.Context, args ...string) ([]byte, error) {
	f.calls = append(f.calls, args)
	if f.err != nil {
		return nil, f.err
	}
	if len(args) >= 2 && args[0] == "api" && args[1] != "graphql" {
		// repos/O/R/compare/SHA...TAG --jq .status
		path := strings.TrimPrefix(args[1], "repos/")
		repo, rest, _ := strings.Cut(path, "/compare/")
		commit, tag, _ := strings.Cut(rest, "...")
		return []byte(f.compare[repo+" "+commit+" "+tag] + "\n"), nil
	}
	vars := map[string]string{}
	for i := 2; i+1 < len(args); i += 2 {
		k, v, _ := strings.Cut(args[i+1], "=")
		vars[k] = v
	}
	q := vars["query"]
	data := map[string]any{"viewer": map[string]any{"login": f.login}}
	if strings.Contains(q, "search(") {
		page := 0
		if c := vars["after"]; c != "" {
			fmt.Sscanf(c, "page%d", &page)
		}
		var nodes []map[string]any
		if page < len(f.search) {
			nodes = f.search[page]
		}
		more := page+1 < len(f.search)
		data["search"] = map[string]any{"pageInfo": map[string]any{"hasNextPage": more, "endCursor": fmt.Sprintf("page%d", page+1)}, "nodes": nodes}
	}
	for _, line := range strings.Split(q, "\n") {
		line = strings.TrimSpace(line)
		alias, rest, ok := strings.Cut(line, ": repository(owner: ")
		if !ok {
			continue
		}
		var owner, name string
		var number int
		if strings.Contains(rest, "pullRequest(") {
			fmt.Sscanf(strings.NewReplacer(",", " ", ")", " ", "{", " ").Replace(rest), "%q name: %q pullRequest(number: %d", &owner, &name, &number)
			if n, ok := f.byNumber[fmt.Sprintf("%s/%s#%d", owner, name, number)]; ok {
				data[alias] = map[string]any{"pullRequest": n}
			} else {
				data[alias] = nil
			}
			continue
		}
		fmt.Sscanf(strings.NewReplacer(",", " ", ")", " ").Replace(rest), "%q name: %q", &owner, &name)
		data[alias] = map[string]any{"releases": map[string]any{"nodes": f.releases[owner+"/"+name]}}
	}
	return json.Marshal(map[string]any{"data": data})
}

func newSyncer(s *Store, f *fakeGH) *prSyncer {
	p := newPRSyncer(s, PRSyncConfig{On: true, Days: 10, GH: "gh"}, f.run)
	s.prSync = p
	return p
}

func changesOf(t *testing.T, s *Store, kind string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM changes WHERE kind = ?`, kind).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestParsePRRef(t *testing.T) {
	for in, want := range map[string]PRRef{
		"https://github.com/acme/api/pull/12":       {"acme/api", 12},
		"https://github.com/acme/api/pull/12/files": {"acme/api", 12},
		"acme/rent-frontend-v2#2389":                {"acme/rent-frontend-v2", 2389},
		"rent-frontend-v2#2389":                     {"rent-frontend-v2", 2389},
		"  https://github.com/a.b/c_d/pull/1?x=1  ": {"a.b/c_d", 1},
	} {
		if got, ok := parsePRRef(in); !ok || got != want {
			t.Errorf("%q: %+v %v, want %+v", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "api#x", "#12", "https://gitlab.com/a/b/pull/1", "a/b/c#1", "api#0"} {
		if r, ok := parsePRRef(in); ok {
			t.Errorf("%q must not parse: %+v", in, r)
		}
	}
}

func TestResolveARepoWithoutItsOwner(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if _, err := s.ResolvePRRef(ctx, "api#3", ""); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "<owner>/api") {
		t.Fatalf("an unknown repo says how to write it: %v", err)
	}
	if r, err := s.ResolvePRRef(ctx, "api#3", "acme/api"); err != nil || r != (PRRef{"acme/api", 3}) {
		t.Fatalf("the caller's hint: %+v %v", r, err)
	}
	if r, err := s.ResolvePRRef(ctx, "api#3", "acme/web"); err == nil {
		t.Fatalf("a hint for another repo is not taken: %+v", r)
	}
	if _, err := s.UpsertPRs(ctx, []PullRequest{{Repo: "acme/API", Number: 1, State: "open", Checks: "none", Review: "none"}}); err != nil {
		t.Fatal(err)
	}
	if r, err := s.ResolvePRRef(ctx, "api#3", ""); err != nil || r != (PRRef{"acme/API", 3}) {
		t.Fatalf("found among known PRs, without case: %+v %v", r, err)
	}
	if _, err := s.UpsertPRs(ctx, []PullRequest{{Repo: "other/api", Number: 1, State: "open", Checks: "none", Review: "none"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResolvePRRef(ctx, "api#3", ""); err == nil || !strings.Contains(err.Error(), "could be") {
		t.Fatalf("two owners are ambiguous: %v", err)
	}
}

func TestPRSyncRecordsLinksAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	fixedClock(s)
	p, err := s.CreateProject(ctx, "billing", "")
	if err != nil {
		t.Fatal(err)
	}
	task, err := s.CreateTask(ctx, NewTask{Name: "feat-x", ProjectID: p.ID, Branch: "feat/x", Repos: []TaskRepo{{Repo: "api", Branch: "feat/x"}, {Repo: "web", Branch: "feat/x-web"}}})
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeGH{login: "the-account", search: [][]map[string]any{
		{ghNode("acme/api", 12, "OPEN", "feat/x", nil), {}},
		{ghNode("acme/Web", 4, "OPEN", "feat/x-web", map[string]any{"isDraft": true, "reviewDecision": nil}),
			ghNode("acme/other", 9, "OPEN", "feat/x", nil),
			ghNode("acme/api", 2, "MERGED", "feat/x", map[string]any{"createdAt": "2025-01-01T00:00:00Z", "mergedAt": "2025-01-02T00:00:00Z"})},
	}, byNumber: map[string]map[string]any{
		"acme/api#77": ghNode("acme/api", 77, "MERGED", "someone-else", map[string]any{"mergedAt": "2026-11-01T00:00:00Z", "mergeCommit": map[string]any{"oid": "abc123"},
			"reviewDecision": "APPROVED", "commits": map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{"statusCheckRollup": map[string]any{"state": "SUCCESS"}}}}}}),
	}}
	sy := newSyncer(s, f)
	if _, err := s.LinkPR(ctx, task.ID, PRRef{"acme/api", 77}, "agent"); err != nil {
		t.Fatal(err)
	}
	if prs, _ := s.TaskPRs(ctx, task.ID); len(prs) != 1 || prs[0].SyncedAt != "" || prs[0].Summary() != "not synced yet" {
		t.Fatalf("a link before any sync: %+v", prs)
	}
	if err := sy.round(ctx); err != nil {
		t.Fatal(err)
	}
	first := strings.Join(f.calls[0], " ")
	if !strings.Contains(first, "q=is:pr author:@me created:>=2026-11-22") || !strings.Contains(first, "p0: repository(owner: \"acme\", name: \"api\") { pullRequest(number: 77)") {
		t.Fatalf("one query: the account's recent PRs and the linked one outside them: %s", first)
	}
	if len(f.calls) != 2 || !strings.Contains(strings.Join(f.calls[1], " "), "after=page1") || strings.Contains(strings.Join(f.calls[1], " "), "pullRequest(number") {
		t.Fatalf("the second page only pages: %v", f.calls)
	}
	st := s.PRSyncStatus()
	if !st.On || st.Account != "the-account" || st.LastSuccess == "" || st.LastError != "" {
		t.Fatalf("status: %+v", st)
	}
	prs, err := s.TaskPRs(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]PullRequest{}
	for _, x := range prs {
		got[x.Ref().String()] = x
	}
	if len(got) != 3 || got["acme/api#12"].LinkedBy != "branch" || got["acme/Web#4"].LinkedBy != "branch" || got["acme/api#77"].LinkedBy != "agent" {
		t.Fatalf("linked by branch in the task's repos, and by hand: %+v", prs)
	}
	if x := got["acme/api#77"]; x.State != "merged" || x.Checks != "success" || x.Review != "approved" || x.MergeCommit != "abc123" || x.Author != "someone" {
		t.Fatalf("the linked PR was filled in: %+v", x)
	}
	if x := got["acme/Web#4"]; !x.Draft || x.Review != "none" || x.Checks != "pending" || x.Summary() != "open, draft, checks running" {
		t.Fatalf("draft, no review decision: %+v %q", x, x.Summary())
	}
	if all, _ := s.PRs(ctx, PRFilter{}); len(all) != 5 {
		t.Fatalf("every PR seen is kept, linked or not: %d", len(all))
	}

	before := changesOf(t, s, "pr")
	f.calls = nil
	if err := sy.round(ctx); err != nil {
		t.Fatal(err)
	}
	if after := changesOf(t, s, "pr"); after != before {
		t.Fatalf("a round that finds nothing new announces nothing: %d then %d", before, after)
	}
	if strings.Contains(strings.Join(f.calls[0], " "), "pullRequest(number: 77)") {
		t.Fatal("a merged PR is not looked up again")
	}

	if err := s.UnlinkPR(ctx, task.ID, PRRef{"acme/api", 12}); err != nil {
		t.Fatal(err)
	}
	if err := sy.round(ctx); err != nil {
		t.Fatal(err)
	}
	if prs, _ := s.TaskPRs(ctx, task.ID); len(prs) != 2 {
		t.Fatalf("a removed link stays removed by branch: %+v", prs)
	}
	if added, err := s.LinkPR(ctx, task.ID, PRRef{"acme/api", 12}, "operator"); err != nil || !added {
		t.Fatalf("and comes back by hand: %v %v", added, err)
	}
	if err := s.UnlinkPR(ctx, task.ID, PRRef{"acme/api", 999}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unlinking what is not linked: %v", err)
	}
	if prs, _ := s.ProjectPRs(ctx, p.ID); len(prs) != 3 || prs[0].TaskName != "feat-x" {
		t.Fatalf("the project's PRs: %+v", prs)
	}
}

func TestPRSyncSaysWhyItIsOff(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if st := s.PRSyncStatus(); st.On || st.Reason == "" {
		t.Fatalf("a server that never set it up: %+v", st)
	}
	off := newPRSyncer(s, PRSyncConfig{On: false}, nil)
	s.prSync = off
	if st := s.PRSyncStatus(); st.On || !strings.Contains(st.Reason, "IWORK_PR_SYNC=off") {
		t.Fatalf("turned off: %+v", st)
	}
	f := &fakeGH{err: errGHMissing}
	sy := newSyncer(s, f)
	_ = sy.round(ctx)
	if st := s.PRSyncStatus(); st.On || !strings.Contains(st.Reason, "not installed") {
		t.Fatalf("no gh: %+v", st)
	}
	f.err = &ghError{code: 4, stderr: "To get started with GitHub CLI, please run:  gh auth login"}
	_ = sy.round(ctx)
	if st := s.PRSyncStatus(); st.On || !strings.Contains(st.Reason, "not logged in") {
		t.Fatalf("no login: %+v", st)
	}
	f.err = &ghError{code: 1, stderr: "HTTP 502"}
	_ = sy.round(ctx)
	if st := s.PRSyncStatus(); !strings.Contains(st.LastError, "502") {
		t.Fatalf("a failed round is recorded: %+v", st)
	}
	f.err = nil
	if err := sy.round(ctx); err != nil {
		t.Fatal(err)
	}
	if st := s.PRSyncStatus(); !st.On || st.Reason != "" || st.LastError != "" {
		t.Fatalf("it comes back on, and a clean round clears the error: %+v", st)
	}
}

// The real path: gh is a program, run with its arguments, its output read.
func TestPRSyncRunsGH(t *testing.T) {
	dir := t.TempDir()
	body, _ := json.Marshal(map[string]any{"data": map[string]any{"viewer": map[string]any{"login": "stub"},
		"search": map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{ghNode("acme/api", 1, "OPEN", "b", nil)}}}})
	writeFiles(t, dir, map[string]string{"answer.json": string(body)})
	stub := filepath.Join(dir, "gh")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + dir + "/args'\n[ \"$GH_PROMPT_DISABLED\" = 1 ] || exit 9\ncat '" + dir + "/answer.json'\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s := newStore(t)
	s.ConfigurePRSync(PRSyncConfig{On: true, Days: 3, GH: stub})
	if err := s.prSync.round(ctx); err != nil {
		t.Fatal(err)
	}
	if st := s.PRSyncStatus(); st.Account != "stub" {
		t.Fatalf("status: %+v", st)
	}
	if prs, _ := s.PRs(ctx, PRFilter{}); len(prs) != 1 || prs[0].Ref().String() != "acme/api#1" {
		t.Fatalf("recorded: %+v", prs)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	if !strings.HasPrefix(string(args), "api graphql -f query=") {
		t.Fatalf("gh was run as: %s", args)
	}
}

func at(s *Store, rfc string) {
	t, _ := time.Parse(time.RFC3339, rfc)
	s.now = func() time.Time { return t }
}

func linksOf(t *testing.T, s *Store, r PRRef) map[string]string {
	t.Helper()
	rows, err := s.db.Query(`SELECT t.name, l.linked_by FROM task_prs l JOIN tasks t ON t.id = l.task_id
		WHERE l.repo = ? AND l.number = ? AND l.unlinked_at IS NULL`, r.Repo, r.Number)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var name, by string
		_ = rows.Scan(&name, &by)
		out[name] = by
	}
	return out
}

func TestABranchPRIsLinkedToOneLiveTask(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	at(s, "2026-12-01T08:00:00Z")
	a, err := s.CreateTask(ctx, NewTask{Name: "feat-a", Branch: "feat/x", Repos: []TaskRepo{{Repo: "api", Branch: "feat/x"}}})
	if err != nil {
		t.Fatal(err)
	}
	at(s, "2026-12-01T08:30:00Z")
	b, err := s.CreateTask(ctx, NewTask{Name: "feat-b", Branch: "feat/x", Repos: []TaskRepo{{Repo: "api", Branch: "feat/x"}}})
	if err != nil {
		t.Fatal(err)
	}
	at(s, "2026-12-01T10:00:00Z")
	pr := func(n int, head string) PullRequest {
		return PullRequest{Repo: "Acme/API", Number: n, State: "open", HeadRef: head, Checks: "none", Review: "none", CreatedAt: "2026-12-01T09:00:00Z"}
	}
	if _, err := s.UpsertPRs(ctx, []PullRequest{pr(1, "feat/x")}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.LinkPRsByBranch(ctx); err != nil || n != 1 {
		t.Fatalf("one link: %d %v", n, err)
	}
	if got := linksOf(t, s, PRRef{"acme/api", 1}); len(got) != 1 || got["feat-b"] != "branch" {
		t.Fatalf("the task whose branch was seen last: %v", got)
	}
	if n, _ := s.LinkPRsByBranch(ctx); n != 0 {
		t.Fatal("linked again")
	}
	if err := s.UnlinkPR(ctx, b.ID, PRRef{"acme/api", 1}); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.LinkPRsByBranch(ctx); n != 0 || len(linksOf(t, s, PRRef{"acme/api", 1})) != 0 {
		t.Fatal("a link removed by hand comes back, or goes to the other task")
	}

	if err := s.RemoveRepos(ctx, b.ID, []string{"api"}, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.recordBranch(ctx, s.db, a.ID, "API", "feat/scanned", "api-2", "scan", s.at()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertPRs(ctx, []PullRequest{pr(2, "feat/x"), pr(3, "feat/scanned")}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.LinkPRsByBranch(ctx); err != nil || n != 2 {
		t.Fatalf("two links: %d %v", n, err)
	}
	if got := linksOf(t, s, PRRef{"acme/api", 2}); len(got) != 1 || got["feat-a"] != "branch" {
		t.Fatalf("the task that still has the branch checked out: %v", got)
	}
	if got := linksOf(t, s, PRRef{"acme/api", 3}); len(got) != 1 || got["feat-a"] != "branch" {
		t.Fatalf("a branch only the scan saw: %v", got)
	}
	if _, err := s.LinkPR(ctx, b.ID, PRRef{"acme/api", 4}, "agent"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertPRs(ctx, []PullRequest{pr(4, "feat/scanned")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LinkPRsByBranch(ctx); err != nil {
		t.Fatal(err)
	}
	if got := linksOf(t, s, PRRef{"acme/api", 4}); len(got) != 1 || got["feat-b"] != "agent" {
		t.Fatalf("a PR a live task already links is not linked by branch to another: %v", got)
	}
}

func TestShippedEntriesLinkTheirPRs(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	fixedClock(s)
	live, _ := s.CreateTask(ctx, NewTask{Name: "feat-live", Branch: "feat/live"})
	gone, _ := s.CreateTask(ctx, NewTask{Name: "feat-gone", Branch: "feat/gone"})
	if err := s.CloseTask(ctx, gone.ID, "removed", ""); err != nil {
		t.Fatal(err)
	}
	for _, e := range []struct{ task, kind, text, at string }{
		{live.ID, "shipped", "https://github.com/acme/api/pull/5", "2026-10-01T00:00:00Z"},
		{live.ID, "shipped", "again: https://github.com/Acme/Api/pull/5 and https://github.com/acme/web/pull/6/files", "2026-10-02T00:00:00Z"},
		{gone.ID, "shipped", "https://github.com/acme/api/pull/7", "2026-10-03T00:00:00Z"},
		{live.ID, "note", "see https://github.com/acme/api/pull/8", "2026-10-04T00:00:00Z"},
	} {
		if _, err := s.db.Exec(`INSERT INTO log_entries(task_id, kind, text, at) VALUES(?,?,?,?)`, e.task, e.kind, e.text, e.at); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := s.LinkLoggedPRs(ctx); err != nil || n != 3 {
		t.Fatalf("linked %d: %v", n, err)
	}
	prs, _ := s.TaskPRs(ctx, live.ID)
	if len(prs) != 2 || prs[0].LinkedBy != "agent" {
		t.Fatalf("the live task's: %+v", prs)
	}
	for _, p := range prs {
		if p.Number == 5 && p.LinkedAt != "2026-10-01T00:00:00Z" {
			t.Fatalf("linked when it was logged: %+v", p)
		}
	}
	if prs, _ := s.TaskPRs(ctx, gone.ID); len(prs) != 1 || prs[0].Number != 7 {
		t.Fatalf("a closed task's: %+v", prs)
	}
	if err := s.UnlinkPR(ctx, live.ID, PRRef{"acme/web", 6}); err != nil {
		t.Fatal(err)
	}
	before := totalChanges(t, s)
	if n, err := s.LinkLoggedPRs(ctx); err != nil || n != 0 || totalChanges(t, s) != before {
		t.Fatalf("a second run links nothing and writes nothing: %d %v", n, err)
	}
	if prs, _ := s.TaskPRs(ctx, live.ID); len(prs) != 1 {
		t.Fatalf("a link removed by hand stays removed: %+v", prs)
	}
	if _, err := s.AppendLog(ctx, Scope{TaskID: live.ID}, "shipped", "https://github.com/acme/api/pull/9"); err != nil {
		t.Fatal(err)
	}
	if got := linksOf(t, s, PRRef{"acme/api", 9}); got["feat-live"] != "agent" {
		t.Fatalf("a shipped entry links as it is written: %v", got)
	}
}

func TestDormantLinksAreLookedUpInBatchesAndNotEveryRound(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	fixedClock(s)
	gone, _ := s.CreateTask(ctx, NewTask{Name: "feat-gone", Branch: "feat/gone"})
	if err := s.CloseTask(ctx, gone.ID, "removed", ""); err != nil {
		t.Fatal(err)
	}
	f := &fakeGH{login: "me", byNumber: map[string]map[string]any{}}
	for n := 1; n <= 100; n++ {
		if _, err := s.LinkPR(ctx, gone.ID, PRRef{"acme/api", n}, "agent"); err != nil {
			t.Fatal(err)
		}
		if n%2 == 0 {
			f.byNumber[fmt.Sprintf("acme/api#%d", n)] = ghNode("acme/api", n, "MERGED", "b", map[string]any{"mergeCommit": map[string]any{"oid": "abc"}})
		}
	}
	sy := newSyncer(s, f)
	if err := sy.round(ctx); err != nil || len(f.calls) != 3 {
		t.Fatalf("100 lookups in 3 queries: %d calls, %v", len(f.calls), err)
	}
	synced := 0
	prs, _ := s.TaskPRs(ctx, gone.ID)
	for _, p := range prs {
		if p.SyncedAt != "" {
			synced++
		}
	}
	if len(prs) != 100 || synced != 50 {
		t.Fatalf("the found ones are filled in: %d of %d", synced, len(prs))
	}
	f.calls = nil
	_ = sy.round(ctx)
	if len(f.calls) != 1 || strings.Contains(strings.Join(f.calls[0], " "), "pullRequest(") {
		t.Fatalf("found ones and missing ones are not asked again the same day: %v", f.calls)
	}
	s.now = func() time.Time { return time.Date(2026, 12, 3, 11, 0, 0, 0, time.UTC) }
	f.calls = nil
	_ = sy.round(ctx)
	if len(f.calls) != 2 || strings.Count(strings.Join(f.calls[0], " ")+strings.Join(f.calls[1], " "), "pullRequest(") != 50 {
		t.Fatalf("the missing ones a day later: %d calls", len(f.calls))
	}
}
