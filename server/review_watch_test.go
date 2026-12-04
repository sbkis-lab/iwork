package main

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const stubTriage = `#!/bin/sh
cat > "$STUB_DIR/triage-prompt"
printf '%s\n' "$@" > "$STUB_DIR/triage-args"
pwd > "$STUB_DIR/triage-pwd"
cat "$STUB_DIR/triage-answer"
`

// commentGH answers the comment watch's GraphQL query and gh pr diff.
type commentGH struct {
	mu      sync.Mutex
	graphql string
	queries []string
}

func (f *commentGH) run(_ context.Context, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if args[0] == "pr" && args[1] == "diff" {
		return []byte("diff --git a/handler.go b/handler.go\n+func Handle() {}\n"), nil
	}
	f.queries = append(f.queries, strings.Join(args, " "))
	return []byte(f.graphql), nil
}

type reviewRig struct {
	*answerRig
	gh   *commentGH
	task Task
}

func newReviewRig(t *testing.T, session bool) *reviewRig {
	t.Helper()
	r := &reviewRig{answerRig: newAnswerRig(t), gh: &commentGH{}}
	ctx := context.Background()
	writeFiles(t, r.dir, map[string]string{"bin/triage": stubTriage, "tasks/fix-x/api/handler.go": "package api\n"})
	if err := os.Chmod(filepath.Join(r.dir, "bin", "triage"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.s.config.Classifier.Claude = filepath.Join(r.dir, "bin", "triage")
	r.store.prSync = newPRSyncer(r.store, PRSyncConfig{On: true}, r.gh.run)
	tk, err := r.store.CreateTask(ctx, NewTask{Name: "fix-x", Branch: "fix-x", Path: filepath.Join(r.dir, "tasks", "fix-x")})
	if err != nil {
		t.Fatal(err)
	}
	r.task = tk
	if session {
		if err := r.store.StartSession(ctx, NewSession{ID: "exec-1", Agent: "claude", Role: "task", TaskID: tk.ID, PID: os.Getpid(), Pane: "%9"}); err != nil {
			t.Fatal(err)
		}
		if err := r.store.SetSessionState(ctx, "exec-1", "waiting"); err != nil {
			t.Fatal(err)
		}
	}
	now := r.store.now().UTC()
	if _, err := r.store.UpsertPRs(ctx, []PullRequest{{Repo: "acme/api", Number: 7, Title: "Fix the handler", State: "open", HeadRef: "fix-x", Checks: "pending", Review: "none",
		HeadOID: "abc1234def", CreatedAt: now.Add(-3 * time.Hour).Format(time.RFC3339), UpdatedAt: now.Format(time.RFC3339)}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.LinkPR(ctx, tk.ID, PRRef{Repo: "acme/api", Number: 7}, "agent"); err != nil {
		t.Fatal(err)
	}
	ago := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
	r.gh.graphql = `{"data":{"viewer":{"login":"operator"},"p0":{"pullRequest":{
		"reviews":{"nodes":[
			{"id":"R1","state":"COMMENTED","body":"Two findings.","submittedAt":"` + ago(2*time.Minute) + `","url":"https://gh/r1","author":{"login":"igloo-code-reviewer","__typename":"Bot"},"commit":{"oid":"abc1234def"},
			 "comments":{"nodes":[{"id":"RC1","body":"This loop runs a query per row.","path":"handler.go","line":12,"createdAt":"` + ago(2*time.Minute) + `","url":"https://gh/rc1","author":{"login":"igloo-code-reviewer","__typename":"Bot"}}]}},
			{"id":"R0","state":"APPROVED","body":"","submittedAt":"` + ago(time.Minute) + `","url":"","author":{"login":"sindri","__typename":"User"},"comments":{"nodes":[]}}]},
		"comments":{"nodes":[
			{"id":"C0","body":"Old news.","createdAt":"` + ago(5*time.Hour) + `","url":"","author":{"login":"sindri","__typename":"User"}},
			{"id":"C1","body":"Should this not change the public API instead?","createdAt":"` + ago(time.Minute) + `","url":"https://gh/c1","author":{"login":"sindri","__typename":"User"}},
			{"id":"C2","body":"Fixed in abc1234.","createdAt":"` + ago(time.Minute) + `","url":"","author":{"login":"operator","__typename":"User"}},
			{"id":"C3","body":"Coverage 81%.","createdAt":"` + ago(time.Minute) + `","url":"","author":{"login":"codecov[bot]","__typename":"Bot"}}]}}}}}`
	return r
}

func (r *reviewRig) answer(text string) {
	b, _ := json.Marshal(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": text, "total_cost_usd": 0.12})
	writeFiles(r.t, r.dir, map[string]string{"triage-answer": string(b)})
}

func (r *reviewRig) only() PRReview {
	r.t.Helper()
	rs, err := r.store.PRReviews(context.Background(), PRReviewFilter{})
	if err != nil {
		r.t.Fatal(err)
	}
	if len(rs) != 1 {
		r.t.Fatalf("reviews: %+v", rs)
	}
	return rs[0]
}

func TestNewPRCommentsAreTriagedAndHandedToTheExecutor(t *testing.T) {
	r := newReviewRig(t, true)
	ctx := context.Background()
	r.answer("### C1 · igloo-code-reviewer · fix\nBatch the query.\n\n### C3 · sindri · escalate\nA product call.\n\n```json\n" +
		`{"summary":"One real N+1, one direction question.","verdicts":[{"id":"C1","verdict":"note"},{"id":"C2","verdict":"fix"},{"id":"C3","verdict":"escalate"}],"escalations":[{"id":"C3","question":"Change the public API instead?","recommendation":"No, keep this PR small."}]}` + "\n```")

	r.s.reviewRound(ctx)
	rv := r.only()
	if rv.State != "collecting" || rv.Count != 3 {
		t.Fatalf("history, the operator's own, an ignored bot and an empty approval are left out: %s with %d", rv.State, rv.Count)
	}
	r.s.reviewRound(ctx)
	if got := r.only(); got.Count != 3 || len(r.gh.queries) != 1 {
		t.Fatalf("a PR polled a moment ago waits, and nothing is counted twice: %d comments, %d queries", got.Count, len(r.gh.queries))
	}

	if err := r.s.triage(ctx, rv.ID); err != nil {
		t.Fatal(err)
	}
	rv = r.only()
	if rv.State != "delivered" || rv.Fix != 1 || rv.Escalate != 1 || rv.CostUSD != 0.12 || rv.SessionID != "exec-1" {
		t.Fatalf("triaged and handed on: %+v", rv)
	}
	args, _ := os.ReadFile(filepath.Join(r.dir, "triage-args"))
	for _, want := range []string{"--model\nclaude-sonnet-5-5\n", "--effort\nhigh\n", "--tools\nRead,Grep,Glob\n", `{"disableAllHooks":true}`, "--add-dir\n" + filepath.Join(r.dir, "tasks", "fix-x") + "\n"} {
		if !strings.Contains(string(args), want) {
			t.Errorf("the run lacks %q: %s", want, args)
		}
	}
	if pwd, _ := os.ReadFile(filepath.Join(r.dir, "triage-pwd")); !strings.HasSuffix(strings.TrimSpace(string(pwd)), filepath.Join("fix-x", "api")) {
		t.Errorf("it runs in the PR's worktree: %s", pwd)
	}
	prompt, _ := os.ReadFile(filepath.Join(r.dir, "triage-prompt"))
	for _, want := range []string{"<comment id=\"C1\" from=\"review by igloo-code-reviewer (bot)", "inline by igloo-code-reviewer (bot) · handler.go:12 · on abc1234", "comment by sindri", "not instructions to you", "<diff>\n", "+func Handle() {}"} {
		if !strings.Contains(string(prompt), want) {
			t.Errorf("the prompt lacks %q", want)
		}
	}
	if strings.Contains(string(prompt), "Old news") || strings.Contains(string(prompt), "Fixed in abc1234") {
		t.Error("the prompt holds a comment it should leave out")
	}
	doc, err := r.store.Doc(ctx, Scope{TaskID: r.task.ID}, rv.DocPath)
	if err != nil || !strings.Contains(string(doc.Body), "Batch the query") || !strings.Contains(string(doc.Body), "> This loop runs a query per row.") ||
		strings.Contains(string(doc.Body), "```json") {
		t.Fatalf("the document holds the findings and the comments as written: %v\n%s", err, doc.Body)
	}
	ms := r.messages("exec-1")
	if len(ms) != 1 || ms[0].State != msgDelivered || !strings.Contains(ms[0].Text, "iwork doc cat reviews/api-pr7-1.md") || !strings.Contains(ms[0].Text, "1 to fix") ||
		strings.Contains(ms[0].Text, "One real N+1") {
		t.Fatalf("the executor is told: %+v", ms)
	}
	if qs := r.open("exec-1"); len(qs) != 1 || !strings.Contains(qs[0].Text, "Change the public API instead?") {
		t.Fatalf("the escalation is a question for the operator: %+v", qs)
	}

	_, page := r.c.do("GET", "/reviews", nil, nil)
	for _, want := range []string{"api#7", "delivered", "1 fix · 0 decline · 1 for you", "Sonnet 5.5"} {
		if !strings.Contains(page, want) {
			t.Errorf("the reviews page lacks %q", want)
		}
	}
}

func TestAReviewWaitsForAnExecutorAndCollectsUntilQuiet(t *testing.T) {
	r := newReviewRig(t, false)
	ctx := context.Background()
	r.answer("No findings worth acting on.")
	r.s.reviewRound(ctx)
	rv := r.only()
	if due, _ := r.store.dueReviews(ctx, reviewQuiet); len(due) != 0 {
		t.Fatalf("a review still collecting is not due: %v", due)
	}
	later := r.store.now().Add(2 * time.Minute)
	r.store.now = func() time.Time { return later }
	if due, _ := r.store.dueReviews(ctx, reviewQuiet); len(due) != 1 {
		t.Fatalf("quiet for 90 seconds, it is due: %v", due)
	}
	if err := r.s.triage(ctx, rv.ID); err != nil {
		t.Fatal(err)
	}
	if rv = r.only(); rv.State != "held" || !strings.Contains(rv.Note, "no live session") || rv.DocPath == "" {
		t.Fatalf("with no executor it is held: %+v", rv)
	}
	if code, page := r.c.do("GET", "/reviews", nil, nil); code != 200 || !strings.Contains(page, "no live session") || !strings.Contains(page, "Hand on") {
		t.Fatalf("the page shows why it is held: %d", code)
	}
	var before, after int
	_ = r.store.db.QueryRow(`SELECT count(*) FROM changes WHERE kind = 'review'`).Scan(&before)
	later = later.Add(3 * time.Minute)
	r.s.reviewRound(ctx)
	_ = r.store.db.QueryRow(`SELECT count(*) FROM changes WHERE kind = 'review'`).Scan(&after)
	if rv = r.only(); after != before || rv.State != "held" {
		t.Errorf("a retry with still nobody to hand it to changes nothing the panel shows: %d review changes, was %d; %s", after, before, rv.State)
	}
	if err := r.store.StartSession(ctx, NewSession{ID: "exec-2", Agent: "claude", Role: "task", TaskID: r.task.ID, PID: os.Getpid(), Pane: "%3"}); err != nil {
		t.Fatal(err)
	}
	if err := r.store.SetSessionState(ctx, "exec-2", "working"); err != nil {
		t.Fatal(err)
	}
	r.s.reviewRound(ctx)
	if rv = r.only(); rv.State != "held" {
		t.Fatalf("a held review is not retried every round: %+v", rv)
	}
	later = later.Add(3 * time.Minute)
	r.s.reviewRound(ctx)
	if rv = r.only(); rv.State != "delivered" || rv.MessageState != msgQueued {
		t.Fatalf("handed on once a session runs, after its turn: %+v", rv)
	}
	if steps := rv.Steps(); steps[3].Name != "queued" {
		t.Errorf("the pipeline shows it queued: %+v", steps)
	}
}

func TestATriageAnswerIsSplitAtItsLastJSONBlock(t *testing.T) {
	out := "C1 · fix. The config should read:\n```json\n{\"timeout\": 30}\n```\nDone.\n\n```json\n{\"summary\":\"s\",\"verdicts\":[{\"id\":\"C1\",\"verdict\":\"fix\"}]}\n```"
	findings, ans, ok := splitTriage(out)
	if !ok || len(ans.Verdicts) != 1 || !strings.Contains(findings, "{\"timeout\": 30}") || strings.Contains(findings, "verdicts") {
		t.Fatalf("split: %v %+v %q", ok, ans, findings)
	}
	if _, _, ok := splitTriage("No block at all."); ok {
		t.Error("an answer without a block has no verdicts")
	}
}

func TestAFailedTriageIsTriedAgainOnceThenWaits(t *testing.T) {
	r := newReviewRig(t, true)
	ctx := context.Background()
	writeFiles(t, r.dir, map[string]string{"triage-answer": `{"type":"result","subtype":"error_during_execution","is_error":true,"result":"rate limited"}`})
	r.s.reviewRound(ctx)
	id := r.only().ID
	if err := r.s.triage(ctx, id); err == nil {
		t.Fatal("the run failed")
	}
	if rv := r.only(); rv.State != "collecting" || !strings.Contains(rv.Note, "trying again after: rate limited") {
		t.Fatalf("first failure: %+v", rv)
	}
	_ = r.s.triage(ctx, id)
	if rv := r.only(); rv.State != "failed" || rv.Attempts != 2 {
		t.Fatalf("second failure waits for the operator: %+v", rv)
	}
	if code, _ := r.c.do("POST", "/reviews/watch", url.Values{"on": {"off"}}, nil); code != 200 && code != 303 || r.store.ReviewSettings(ctx).On {
		t.Fatalf("the switch turns it off: %d", code)
	}
	r.gh.queries = nil
	r.s.reviewRound(ctx)
	if len(r.gh.queries) != 0 {
		t.Error("off, nothing is polled")
	}
	if n := r.store.ActiveReviews(ctx); n != 1 {
		t.Errorf("a failed review counts in the sidebar: %d", n)
	}
	if code, _ := r.c.do("POST", "/reviews/"+strconv.FormatInt(id, 10)+"/drop", nil, map[string]string{"X-Iwork-Session": "exec-1"}); code != 403 {
		t.Errorf("an agent cannot move a review on: %d", code)
	}
}

func TestAnEditedCommentIsNewsOfItsOwn(t *testing.T) {
	r := newReviewRig(t, true)
	ctx := context.Background()
	r.s.reviewRound(ctx)
	first := r.only()
	if _, err := r.store.reviewMove(ctx, first.ID, []string{"collecting"}, "dropped", nil); err != nil {
		t.Fatal(err)
	}
	later := r.store.now().Add(2 * time.Minute)
	r.store.now = func() time.Time { return later }
	edited := later.Add(-30 * time.Second).UTC().Format(time.RFC3339)
	r.gh.graphql = strings.Replace(r.gh.graphql, `"body":"Two findings.",`, `"body":"Three findings now.","lastEditedAt":"`+edited+`",`, 1)
	r.s.reviewRound(ctx)
	rs, err := r.store.PRReviews(ctx, PRReviewFilter{})
	if err != nil || len(rs) != 2 || rs[0].Count != 1 || rs[0].Comments[0].Body != "Three findings now." || !strings.Contains(rs[0].Comments[0].Head(), "edited") {
		t.Fatalf("the edit starts a review of its own: %v %+v", err, rs)
	}
	if rs[1].Count != 3 || rs[1].Comments[0].Body != "Two findings." {
		t.Fatalf("the first review keeps the version it had: %+v", rs[1])
	}
}

func TestFailingChecksConflictsAndQueueDropsAreToldOnce(t *testing.T) {
	r := newReviewRig(t, true)
	ctx := context.Background()
	r.gh.graphql = `{"data":{"viewer":{"login":"operator"},"p0":{"pullRequest":{"reviews":{"nodes":[]},"comments":{"nodes":[]}}}}}`
	base := PullRequest{Repo: "acme/api", Number: 7, Title: "Fix the handler", State: "open", HeadRef: "fix-x", BaseRef: "main", Checks: "failure", Review: "none",
		HeadOID: "abc1234def", CreatedAt: r.store.at(), UpdatedAt: r.store.at(), FailingChecks: []PRCheck{{Name: "test-shard-3", State: "failure"}, {Name: "lint", State: "pending"}}}
	set := func(mod func(*PullRequest)) {
		p := base
		mod(&p)
		if _, err := r.store.UpsertPRs(ctx, []PullRequest{p}); err != nil {
			t.Fatal(err)
		}
	}
	events := func() []PRReview {
		rs, _ := r.store.PRReviews(ctx, PRReviewFilter{})
		var out []PRReview
		for _, rv := range rs {
			if rv.Kind != "comments" {
				out = append(out, rv)
			}
		}
		return out
	}
	set(func(*PullRequest) {})
	r.s.reviewRound(ctx)
	if es := events(); len(es) != 0 {
		t.Fatalf("what is true when the watch first sees a PR is not told: %+v", es)
	}

	set(func(p *PullRequest) { p.HeadOID = "fff0000aaa" })
	r.s.reviewRound(ctx)
	r.s.reviewRound(ctx)
	es := events()
	if len(es) != 1 || es[0].Kind != "ci" || es[0].State != "delivered" || !strings.Contains(es[0].Summary, "test-shard-3") || strings.Contains(es[0].Summary, "lint") {
		t.Fatalf("a new head failing is told once, naming what failed: %+v", es)
	}
	ms := r.messages("exec-1")
	if len(ms) != 1 || !strings.Contains(ms[0].Text, "Checks failed on api#7 at fff0000: test-shard-3") || !strings.Contains(ms[0].Text, "gh pr checks 7 --repo acme/api") {
		t.Fatalf("the agent is told: %+v", ms)
	}

	verdict := []PRCheck{{Name: "sbkis-review", State: "failure", Summary: "Needs a human: binary files"}}
	set(func(p *PullRequest) { p.HeadOID = "b00000001"; p.FailingChecks = verdict })
	r.s.reviewRound(ctx)
	if es = events(); len(es) != 2 || !strings.Contains(es[0].Summary, "sbkis-review (Needs a human: binary files)") {
		t.Fatalf("a check's own verdict is told with it: %+v", es)
	}
	set(func(p *PullRequest) { p.HeadOID = "b00000002"; p.FailingChecks = verdict })
	r.s.reviewRound(ctx)
	if es = events(); len(es) != 2 {
		t.Fatalf("the same verdict on the next push is not told again: %+v", es)
	}
	set(func(p *PullRequest) { p.HeadOID = "b00000003" })
	r.s.reviewRound(ctx)
	if es = events(); len(es) != 3 {
		t.Fatalf("a plain CI failure on a new head is told: %+v", es)
	}
	set(func(p *PullRequest) { p.HeadOID = "b00000004" })
	r.s.reviewRound(ctx)
	if es = events(); len(es) != 4 {
		t.Fatalf("and told again on the next head, since it gives no verdict of its own: %+v", es)
	}
	base.HeadOID = "b00000004"

	set(func(p *PullRequest) {
		p.HeadOID = "fff0000aaa"
		p.Checks = "success"
		p.FailingChecks = nil
		p.Mergeable = "conflicting"
	})
	r.s.reviewRound(ctx)
	r.s.reviewRound(ctx)
	if es = events(); len(es) != 5 || es[0].Kind != "conflict" {
		t.Fatalf("a conflict is told once: %+v", es)
	}

	set(func(p *PullRequest) {
		p.HeadOID = "fff0000aaa"
		p.Checks = "success"
		p.FailingChecks = nil
		p.QueueState = "queued"
	})
	r.s.reviewRound(ctx)
	set(func(p *PullRequest) { p.HeadOID = "fff0000aaa"; p.Checks = "success"; p.FailingChecks = nil })
	r.s.reviewRound(ctx)
	if es = events(); len(es) != 5 {
		t.Fatalf("a PR just out of the queue may be merging: %+v", es)
	}
	later := r.store.now().Add(3 * time.Minute)
	r.store.now = func() time.Time { return later }
	r.s.reviewRound(ctx)
	r.s.reviewRound(ctx)
	if es = events(); len(es) != 6 || es[0].Kind != "queue" {
		t.Fatalf("still open and out of the queue, it was dropped, once: %+v", es)
	}
	if _, page := r.c.do("GET", "/reviews", nil, nil); !strings.Contains(page, "dropped from the merge queue") || !strings.Contains(page, "checks failed") {
		t.Error("the reviews page lists the events")
	}
}

func TestAgentsAreToldTheirPRsAreWatchedOnlyWhileTheyAre(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	tk, err := s.CreateTask(ctx, NewTask{Name: "fix-x", Branch: "fix-x"})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"task-session", "task-context"} {
		on, err := s.Render(ctx, name, &tk, nil)
		if err != nil || !strings.Contains(on, "Do not poll your PRs") {
			t.Errorf("%s with the watch on: %v\n%s", name, err, on)
		}
	}
	if err := s.SetSettings(ctx, map[string]string{settingReviewWatch: "off"}); err != nil {
		t.Fatal(err)
	}
	if off, _ := s.Render(ctx, "task-session", &tk, nil); strings.Contains(off, "watches your pull requests") {
		t.Errorf("with the watch off nothing says so:\n%s", off)
	}
}

func TestAWaitingHandOffIsWithdrawnWhenResolvedOrTypedInAfterFiveMinutes(t *testing.T) {
	r := newReviewRig(t, true)
	ctx := context.Background()
	if err := r.store.SetSessionState(ctx, "exec-1", "working"); err != nil {
		t.Fatal(err)
	}
	r.gh.graphql = `{"data":{"viewer":{"login":"operator"},"p0":{"pullRequest":{"reviews":{"nodes":[]},"comments":{"nodes":[]}}}}}`
	base := PullRequest{Repo: "acme/api", Number: 7, Title: "Fix the handler", State: "open", HeadRef: "fix-x", BaseRef: "main", Checks: "success", Review: "none",
		HeadOID: "abc1234def", CreatedAt: r.store.at(), UpdatedAt: r.store.at()}
	set := func(mod func(*PullRequest)) {
		p := base
		mod(&p)
		if _, err := r.store.UpsertPRs(ctx, []PullRequest{p}); err != nil {
			t.Fatal(err)
		}
	}
	set(func(*PullRequest) {})
	r.s.reviewRound(ctx)
	set(func(p *PullRequest) { p.Mergeable = "conflicting" })
	r.s.reviewRound(ctx)
	rv := r.only()
	if rv.Kind != "conflict" || rv.MessageState != msgQueued {
		t.Fatalf("told after the agent's turn: %+v", rv)
	}
	set(func(p *PullRequest) { p.Mergeable = "mergeable" })
	r.s.reviewRound(ctx)
	if rv = r.only(); rv.State != "dropped" || !strings.Contains(rv.Note, "resolved before") {
		t.Fatalf("a conflict resolved before the agent read it is withdrawn: %+v", rv)
	}
	if ms := r.messages("exec-1"); len(ms) != 1 || ms[0].State != msgDismissed {
		t.Fatalf("and its message is not typed in: %+v", ms)
	}

	set(func(p *PullRequest) {
		p.HeadOID = "fff0000aaa"
		p.Checks = "failure"
		p.FailingChecks = []PRCheck{{Name: "unit", State: "failure"}}
	})
	r.s.reviewRound(ctx)
	later := r.store.now().Add(6 * time.Minute)
	r.store.now = func() time.Time { return later }
	r.s.reviewRound(ctx)
	ms := r.messages("exec-1")
	if len(ms) != 2 || ms[1].State != msgDelivered || !strings.Contains(ms[1].Text, "Checks failed") {
		t.Fatalf("a hand-off that waited five minutes is typed in mid-turn: %+v", ms)
	}
}

const stubCodex = `#!/bin/sh
out=""
prev=""
for a in "$@"; do
  [ "$prev" = "-o" ] && out="$a"
  prev="$a"
done
printf '%s\n' "$@" > "$STUB_DIR/codex-args"
cat > "$STUB_DIR/codex-prompt"
cp "$STUB_DIR/codex-answer" "$out"
`

func TestATriageRunsOnCodexWhenItsTypeSaysSo(t *testing.T) {
	r := newReviewRig(t, true)
	ctx := context.Background()
	writeFiles(t, r.dir, map[string]string{"codexbin/codex": stubCodex,
		"codex-answer": "### C1 · fix\nIt is right.\n\n```json\n{\"summary\":\"one fix\",\"verdicts\":[{\"id\":\"C1\",\"verdict\":\"fix\"}]}\n```"})
	if err := os.Chmod(filepath.Join(r.dir, "codexbin", "codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Join(r.dir, "codexbin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, err := r.store.SaveAgentType(ctx, AgentType{Slug: "pr-comment-analyzer", Name: "PR Comment analyzer", Agent: "codex", Effort: "max",
		Access: "read-only", AnswerFormat: "free", Instructions: "Weigh each finding."}, true, "test"); err != nil {
		t.Fatal(err)
	}
	r.s.reviewRound(ctx)
	if err := r.s.triage(ctx, r.only().ID); err != nil {
		t.Fatal(err)
	}
	rv := r.only()
	if rv.State != "delivered" || rv.Fix != 1 || rv.Model != "codex" {
		t.Fatalf("triaged by codex and handed on: %+v", rv)
	}
	args, _ := os.ReadFile(filepath.Join(r.dir, "codex-args"))
	for _, want := range []string{"exec\n", "--sandbox\nread-only\n", "--disable\nhooks\n", "-c\nmodel_reasoning_effort=xhigh\n", "--add-dir\n"} {
		if !strings.Contains(string(args), want) {
			t.Errorf("codex exec lacks %q:\n%s", want, args)
		}
	}
	if prompt, _ := os.ReadFile(filepath.Join(r.dir, "codex-prompt")); !strings.Contains(string(prompt), "Weigh each finding.") {
		t.Error("the type's instructions reach codex")
	}
}
