package main

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// synced is what the PR sync last saw of api#7.
func (r *crig) synced(author string, asked string) {
	r.t.Helper()
	pr := PullRequest{Repo: "acme/api", Number: 7, Title: "Refund at lease end", Author: author, State: "open", Checks: "none", Review: "none", BaseRef: "main", HeadOID: r.api.git("rev-parse", "refs/pull/7/head"), CreatedAt: "2020-01-01T00:00:00Z"}
	if asked != "" {
		pr.Reviewers = []PRReviewer{{Login: "me", Requested: true, RequestedAt: asked}}
	}
	if _, err := r.store.UpsertPRs(context.Background(), []PullRequest{pr}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *crig) must(path string, form url.Values) {
	r.t.Helper()
	if code, body := r.post(path, form); code >= 300 {
		r.t.Fatalf("%s: %d %s", path, code, body)
	}
}

// update presses the button and waits for the master to be done.
func (r *crig) update(state string) CodeReview {
	r.t.Helper()
	before, _ := r.store.CodeReview(context.Background(), 1)
	r.must("/review/1/update", nil)
	for range 600 {
		// Idle first: a review read before its job ended may be from mid-send.
		idle := r.s.reviewDoing(1) == nil
		c, err := r.store.CodeReview(context.Background(), 1)
		if err != nil {
			r.t.Fatal(err)
		}
		if len(c.Runs) > len(before.Runs) && c.State == state && idle {
			return c
		}
		time.Sleep(20 * time.Millisecond)
	}
	c, _ := r.store.CodeReview(context.Background(), 1)
	r.t.Fatalf("the update did not end as %s: %s %q", state, c.State, c.Note)
	return c
}

func (r *crig) account(login string) {
	r.t.Helper()
	if err := r.store.RecordToolRun(context.Background(), ToolRun{Tool: "gh", Op: "sync", Started: time.Now()}); err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.store.db.Exec(`UPDATE tool_status SET account = ? WHERE tool = 'gh'`, login); err != nil {
		r.t.Fatal(err)
	}
}

func check(ref, outcome, key string, more M) string {
	in := M{"ref": ref, "outcome": outcome, "note": "It was looked at.", "evidence": []M{{"kind": "code", "code": M{"pr": "api#7", "path": "app/leases.py", "start_line": 1, "end_line": 3, "key_text": key}}}}
	for k, v := range more {
		in[k] = v
	}
	return toolCall("check_finding", in)
}

func TestAReviewGoesOnAfterItWasSent(t *testing.T) {
	r := newCrig(t)
	r.script()
	r.account("me")
	ctx := context.Background()
	r.must("/review", url.Values{"pr": {"acme/api#7 acme/web#9"}})
	c := r.wait(1, "ready")
	sentAt := c.PRs[0].HeadOID
	r.atHead(c)
	r.must(fmt.Sprintf("/review/1/finding/%d/pick", c.Findings[1].ID), url.Values{"pick": {"1"}})
	r.must("/review/1/comment", url.Values{"pr": {"api#7"}, "path": {"app/leases.py"}, "line": {"10"}, "text": {"Log it too."}})
	r.must("/review/1/verdict", url.Values{"pr": {"acme/api#7"}, "verdict": {"changes"}})
	r.must("/review/1/verdict", url.Values{"pr": {"acme/web#9"}, "verdict": {"approve"}})
	r.must("/review/1/submit", nil)
	c = r.wait(1, "submitted")
	if p := c.PRs[0]; len(p.Rounds) != 1 || p.Rounds[0].Verdict != "changes" || p.Rounds[0].HeadOID != sentAt || len(p.Rounds[0].Findings) != 2 || p.Rounds[0].Findings[0].Comment != "Is this meant?" {
		t.Fatalf("what was sent is kept: %+v", p.Rounds)
	}
	if page := r.page("/review/1"); !strings.Contains(page, "Requested changes") || !strings.Contains(page, shortOID(sentAt)) || !strings.Contains(page, "Check my findings") {
		t.Error("the page says what was sent, when and at which commit")
	}
	r.must("/review", url.Values{"pr": {"acme/api#7 acme/web#9"}})
	if cs, _ := r.store.CodeReviews(ctx, ""); len(cs) != 1 {
		t.Fatal("Review on PRs that were sent goes on in their review")
	}

	// The author merges main and pushes one commit of their own.
	r.api.git("checkout", "-q", "feat")
	r.api.git("merge", "-q", "--no-edit", "main")
	r.api.commit(map[string]string{"app/leases.py": "# one more line\n" + strings.Replace(newPy, "refund(lease)", "refund(lease, log=True)", 1)})
	r.api.git("update-ref", "refs/pull/7/head", "HEAD")
	r.synced("dana", "")
	r.s.followPRs(ctx, map[string]time.Time{})
	c, _ = r.store.CodeReview(ctx, 1)
	if n := c.PRs[0].News; n.Commits != 1 || n.Files != 1 || n.Adds != 2 || n.Dels != 1 || n.Rewritten || c.State != "submitted" {
		t.Errorf("only the author's own commits count: %+v, %s", n, c.State)
	}
	if page := r.page("/review/1"); !strings.Contains(page, "<b>1 commit</b> since") || !strings.Contains(page, "/pull/7/files/"+sentAt+"..") {
		t.Error("the page says what was pushed since")
	}
	if !strings.Contains(r.page("/review"), "1 new commit") {
		t.Error("so does the list")
	}
	r.synced("dana", "2999-01-01T00:00:00Z")
	r.s.followPRs(ctx, map[string]time.Time{})
	if c, _ = r.store.CodeReview(ctx, 1); c.State != "ready" || !strings.Contains(c.Note, "dana asks for your review of api#7 again") {
		t.Fatalf("asked again, it is the operator's turn: %s %q", c.State, c.Note)
	}

	writeFiles(t, r.stub, map[string]string{"fail-update": ""})
	if c = r.update("ready"); !strings.Contains(c.Note, "did not finish") || c.PRs[0].PostState != "posted" || !strings.Contains(r.page("/review/1"), "/pull/7/files/"+sentAt+"..") {
		t.Errorf("a check that fails leaves it as it was, and the changes one click away: %q", c.Note)
	}

	left := M{"comment": "It still refunds by itself.", "comment_on": M{"pr": "api#7", "path": "app/leases.py", "line": 11}}
	r.calls("update", toolCall("update_finding", M{"ref": "F2", "withdraw": true}), check("F1", "fixed", "refund(lease, log=True)", nil), check("F2", "not_fixed", "refund(lease, log=True)", nil),
		check("F2", "not_fixed", "refund(lease)", left), check("F2", "disputed", "refund(lease, log=True)", left), check("F2", "not_fixed", "refund(lease, log=True)", left),
		toolCall("add_finding", finding("Logs twice", "bug", "app/leases.py", 9, 12, "refund(lease, log=True)", 11)))
	r.calls("unrecorded", check("Y1", "fixed", "refund(lease, log=True)", nil))
	r.gh.talk = `{"data":{"repository":{"pullRequest":{"title":"T","state":"OPEN","author":{"login":"dana"},"comments":{"nodes":[{"body":"Ages ago.","createdAt":"2001-01-01T00:00:00Z","author":{"login":"dana"}},{"body":"The refund is meant, see the spec.","createdAt":"2999-01-01T00:00:00Z","author":{"login":"dana"}}]}}}}}`
	c = r.update("ready")
	for _, want := range []string{"so it stays; use check_finding", "F1 was never sent", "give the comment the operator could send", "do not hold", "needs the author's own words", "Recorded: F2 is not fixed"} {
		if !strings.Contains(r.read("said-update"), want) {
			t.Errorf("the tools did not say %q:\n%s", want, r.read("said-update"))
		}
	}
	if p := r.read("prompt-update"); !strings.Contains(p, "The author was told: Is this meant?") || !strings.Contains(p, "The refund is meant") || strings.Contains(p, "Ages ago") || !strings.Contains(p, "(F2, Y1)") {
		t.Errorf("the prompt:\n%s", p)
	}
	if p := r.read("prompt-unrecorded"); !strings.Contains(p, "what became of Y1.") {
		t.Errorf("only what is missing is asked for: %s", p)
	}
	api, web := c.PRs[0], c.PRs[1]
	if api.PostState != "" || api.Verdict != "" || web.PostState != "posted" {
		t.Errorf("only the PR with something to settle opens again: %+v %+v", api, web)
	}
	f2, _ := c.finding("F2")
	y1, _ := c.finding("Y1")
	if f2.Outcome != "not_fixed" || !f2.Picked() || f2.PostedAt != "" || f2.Comment != "It still refunds by itself." || f2.Line != 11 || y1.Outcome != "fixed" || y1.PostedAt == "" {
		t.Fatalf("what is left is ticked with its new words: %+v %+v", f2, y1)
	}
	if f1, _ := c.finding("F1"); api.isNew(f1) {
		t.Error("a finding that was left out is not new")
	}
	page := r.page("/review/1")
	for _, want := range []string{"1 fixed", "1 not fixed", "New since you sent it", "What you sent", "Is this meant?", "at " + shortOID(sentAt), "Send again"} {
		if !strings.Contains(page, want) {
			t.Errorf("the page does not show %q", want)
		}
	}

	r.atHead(c)
	r.must("/review/1/verdict", url.Values{"pr": {"acme/api#7"}, "verdict": {"changes"}})
	r.must("/review/1/submit", nil)
	c = r.wait(1, "submitted")
	if last := r.gh.posted[len(r.gh.posted)-1]; len(r.gh.posted) != 3 || last.Event != "REQUEST_CHANGES" || !strings.Contains(fmt.Sprint(last), "It still refunds by itself.") || strings.Contains(fmt.Sprint(last), "Log it too") {
		t.Fatalf("only what is left is sent: %+v", r.gh.posted)
	}
	if f2, _ = c.finding("F2"); f2.Round != 2 || f2.Outcome != "" || len(c.PRs[0].Rounds) != 2 || c.PRs[0].Rounds[1].Findings[0].Was != "not_fixed" {
		t.Errorf("the second round: %+v %+v", f2, c.PRs[0].Rounds)
	}

	// No push, but an answer: the author disagrees.
	r.synced("dana", "")
	r.calls("recheck", check("F2", "not_fixed", "refund(lease, log=True)", left))
	if c = r.update("submitted"); c.PRs[0].PostState != "posted" {
		t.Error("an author who has not got to it yet is not sent the same again")
	}
	said := M{"evidence": []M{{"kind": "quote", "source": "api#7", "text": "The refund is meant"}}, "comment": "Fair, thanks.", "comment_on": M{"pr": "api#7"}}
	r.calls("recheck", check("F2", "disputed", "", said))
	c = r.update("ready")
	if f2, _ = c.finding("F2"); f2.Outcome != "disputed" || f2.Picked() || f2.PostedAt != "" {
		t.Errorf("whether the author is right is the operator's call: %+v, %s", f2, r.read("said-recheck"))
	}
	// GitHub does not answer; the review it has on this commit is the last round's.
	r.must(fmt.Sprintf("/review/1/finding/%d/pick", f2.ID), url.Values{"pick": {"1"}})
	r.must("/review/1/verdict", url.Values{"pr": {"acme/api#7"}, "verdict": {"comment"}})
	r.gh.fail = &ghError{code: 1, stderr: "net/http: timeout awaiting response headers"}
	r.post("/review/1/submit", nil)
	r.gh.fail = nil
	r.gh.list = `{"data":{"viewer":{"login":"me"},"repository":{"pullRequest":{"reviews":{"nodes":[{"submittedAt":"2999-01-01T00:00:00Z","url":"` + c.PRs[0].Rounds[1].URL + `","author":{"login":"me"},"commit":{"oid":"` + c.PRs[0].HeadOID + `"}}]}}}}}`
	r.must("/review/1/submit", nil)
	if len(r.gh.posted) != 4 {
		t.Errorf("an earlier round's review is not taken for this one: %d", len(r.gh.posted))
	}

	clone := testRepo{t, filepath.Join(r.stub, "repos", "api")}
	if refs := clone.git("for-each-ref", "--format=%(refname)", "refs/iwork/review/1/7"); !strings.Contains(refs, "/was-"+shortOID(sentAt)) {
		t.Errorf("the commit that was sent is kept: %s", refs)
	}
	c, _ = r.store.CodeReview(ctx, 1)
	r.s.forgetCommits(ctx, c)
	if refs := clone.git("for-each-ref", "refs/iwork/review/1"); refs != "" {
		t.Errorf("refs of a review that is over: %s", refs)
	}
}

// Asked again with nothing pushed and nothing to check, the operator can still
// change their verdict.
func TestAskedAgainWithNothingNew(t *testing.T) {
	r := newCrig(t)
	r.script()
	r.account("me")
	ctx := context.Background()
	r.must("/review", url.Values{"pr": {"acme/web#9"}})
	c := r.wait(1, "ready")
	r.atHead(c)
	r.must("/review/1/verdict", url.Values{"pr": {"acme/web#9"}, "verdict": {"approve"}})
	r.must("/review/1/submit", nil)
	c = r.wait(1, "submitted")
	if _, err := r.store.UpsertPRs(ctx, []PullRequest{{Repo: "acme/web", Number: 9, Author: "dana", State: "open", Checks: "none", Review: "none", BaseRef: "main", HeadOID: c.PRs[0].HeadOID, CreatedAt: "2020-01-01T00:00:00Z",
		Reviewers: []PRReviewer{{Login: "me", Requested: true, RequestedAt: "2999-01-01T00:00:00Z"}}}}); err != nil {
		t.Fatal(err)
	}
	r.s.followPRs(ctx, map[string]time.Time{})
	if page := r.page("/review/1"); !strings.Contains(page, "dana asks for your review") || !strings.Contains(page, "Choose a new verdict") {
		t.Fatal("the page offers a new verdict")
	}
	runs := len(c.Runs)
	r.must("/review/1/update", nil)
	for range 200 {
		if c = r.wait(1, "ready"); c.PRs[0].PostState == "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if c.PRs[0].PostState != "" || c.PRs[0].Verdict != "" || len(c.Runs) != runs {
		t.Errorf("it opens without asking an agent: %+v", c.PRs[0])
	}
	// What is on its way keeps its commits, and an update keeps new ones from going.
	if _, _, ok, err := r.s.claimPost(ctx, 1, PRRef{"acme/web", 9}); !ok || err != nil {
		t.Fatal(ok, err)
	}
	r.must("/review/1/update", nil)
	for range 200 {
		if c = r.wait(1, "ready"); c.Note != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(c.Note, "was being sent") {
		t.Errorf("an update waits for what is being sent: %q", c.Note)
	}
}

// A review sent before there were rounds is its PR's first.
func TestReviewsSentBeforeRoundsHaveOne(t *testing.T) {
	body, err := os.ReadFile("testdata/db/v23.db")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "iwork.db")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	db := openRaw(t, path)
	for _, q := range []string{
		`INSERT INTO code_reviews(id, title, state, server_id, created_at, updated_at) SELECT 900, 'T', 'submitted', id, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z' FROM servers LIMIT 1`,
		`INSERT INTO code_review_prs(review_id, position, repo, number, base_oid, head_oid, verdict, post_state, posted_at) VALUES(900, 0, 'acme/api', 7, 'b1', 'h1', 'changes', 'posted', '2026-01-02T00:00:00Z'), (900, 1, 'acme/web', 9, 'b2', 'h2', '', '', NULL)`,
		`INSERT INTO code_review_findings(id, review_id, num, source, title, comment, repo, number, path, line, state, posted_at, created_at, updated_at) VALUES
			(9001, 900, 1, 'master', 'Sent', 'Fix it.', 'acme/api', 7, 'a.py', 3, 'picked', '2026-01-02T00:00:00Z', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z'),
			(9002, 900, 2, 'master', 'Left out', 'x', 'acme/api', 7, '', 0, 'open', NULL, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	s, err := OpenStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c, err := s.CodeReview(t.Context(), 900)
	if err != nil {
		t.Fatal(err)
	}
	p := c.PRs[0]
	if len(p.Rounds) != 1 || len(c.PRs[1].Rounds) != 0 || p.Rounds[0].HeadOID != "h1" || p.Rounds[0].LastFinding != 9002 || len(p.Rounds[0].Findings) != 1 || p.Rounds[0].Findings[0] != (SentFinding{Ref: "F1", Title: "Sent", Comment: "Fix it.", Path: "a.py", Line: 3}) {
		t.Errorf("%+v", p.Rounds)
	}
	if a, b := c.Findings[0], c.Findings[1]; a.Round != 1 || a.EvidenceAt["acme/web#9"] != [2]string{"b2", "h2"} || b.Round != 0 || b.EvidenceAt != nil {
		t.Errorf("%+v %+v", a, b)
	}
}

func TestOwnPRIsCheckedWhenItsAgentIsDone(t *testing.T) {
	r := newCrig(t)
	r.script()
	r.calls("master", r.read("calls-master"), toolCall("add_finding", finding("Refunds on its own", "behaviour", "app/leases.py", 8, 11, "refund(lease)", 10)))
	r.account("dana")
	ctx := context.Background()
	r.synced("dana", "")
	task := r.agent("feat-refund", "s1", "%1", "waiting")
	if _, err := r.store.LinkPR(ctx, task.ID, PRRef{"acme/api", 7}, "agent"); err != nil {
		t.Fatal(err)
	}
	r.must("/review", url.Values{"pr": {"acme/api#7"}})
	c := r.wait(1, "ready")
	r.must(fmt.Sprintf("/review/1/finding/%d/pick", c.Findings[0].ID), url.Values{"pick": {"1"}})
	r.must("/review/1/submit", nil)
	c = r.wait(1, "submitted")
	if len(c.PRs[0].Rounds) != 1 || c.PRs[0].Rounds[0].Verdict != "agent" || !strings.Contains(r.page("/review/1"), "Handed to its agent") {
		t.Fatalf("%+v", c.PRs[0].Rounds)
	}

	r.api.git("checkout", "-q", "feat")
	r.api.commit(map[string]string{"app/leases.py": oldPy + "\n\ndef refunds():\n    return []\n"})
	r.api.git("update-ref", "refs/pull/7/head", "HEAD")
	r.synced("dana", "")
	if err := r.store.SetSessionState(ctx, "s1", "working"); err != nil {
		t.Fatal(err)
	}
	r.s.followPRs(ctx, map[string]time.Time{})
	if c, _ = r.store.CodeReview(ctx, 1); c.State != "submitted" {
		t.Errorf("its agent is still at it: %s", c.State)
	}
	if err := r.store.SetSessionState(ctx, "s1", "waiting"); err != nil {
		t.Fatal(err)
	}
	r.s.followPRs(ctx, map[string]time.Time{})
	if c, _ = r.store.CodeReview(ctx, 1); c.State != "ready" || !strings.Contains(c.Note, "its agent has finished its turn") {
		t.Errorf("then it is the operator's turn: %s %q", c.State, c.Note)
	}

	claude := t.TempDir()
	r.s.config.ClaudeDir = claude
	writeFiles(t, claude, map[string]string{"slug/a.jsonl": replyLine("2001-01-01T10:00:00Z", "Long before.", "m", 1, 1, 1) + replyLine("2999-01-01T10:00:00Z", "I took the refund out.", "m", 1, 1, 1)})
	if _, err := r.store.db.Exec(`UPDATE sessions SET transcript = ? WHERE id = 's1'`, filepath.Join(claude, "slug", "a.jsonl")); err != nil {
		t.Fatal(err)
	}
	r.calls("update", check(c.Findings[0].Ref(), "fixed", "def refunds():", nil))
	c = r.update("ready")
	if p := r.read("prompt-update"); !strings.Contains(p, "I took the refund out.") || strings.Contains(p, "Long before.") {
		t.Errorf("what its agent said is read:\n%s", p)
	}
	if c.Findings[0].Outcome != "fixed" || c.PRs[0].Verdict != "skip" {
		t.Errorf("with nothing left there is nothing to hand over: %+v %s", c.PRs[0], r.read("said-update"))
	}
	if page := r.page("/review/1"); !strings.Contains(page, "Nothing is left to send") {
		t.Error("and the page says so")
	}
}

// A review whose pull request was merged has nothing left to send: it leaves
// the open ones and the count of reviews waiting for the operator.
func TestAReviewOfAMergedPRWaitsForNobody(t *testing.T) {
	r := newCrig(t)
	r.script()
	r.synced("dana", "")
	if code, body := r.post("/review", url.Values{"pr": {"acme/api#7"}}); code != 204 {
		t.Fatalf("start: %d %s", code, body)
	}
	r.wait(1, "ready")
	ctx := context.Background()
	if n := r.store.readyReviews(ctx); n != 1 {
		t.Fatalf("ready: %d", n)
	}
	pr, _ := r.store.PR(ctx, PRRef{"acme/api", 7})
	pr.State = "merged"
	if _, err := r.store.UpsertPRs(ctx, []PullRequest{pr}); err != nil {
		t.Fatal(err)
	}
	if n := r.store.readyReviews(ctx); n != 0 {
		t.Errorf("a merged PR's review waits for nobody: %d", n)
	}
	list := r.page("/review")
	done := list[strings.Index(list, "Done"):]
	if !strings.Contains(done, "/review/1") || !strings.Contains(done, "PR merged") {
		t.Errorf("it is listed with the done ones, as merged")
	}
	if page := r.page("/review/1"); !strings.Contains(page, "s-ended") || strings.Contains(page, ">ready for you<") {
		t.Error("its page says so")
	}
}

// Approving on GitHub settles a review as merging does, while the approval
// stands: a push or a new request for your review brings it back.
func TestAReviewYouApprovedOnGitHubWaitsForNobody(t *testing.T) {
	r := newCrig(t)
	r.script()
	r.account("me")
	r.synced("dana", "")
	if code, body := r.post("/review", url.Values{"pr": {"acme/api#7"}}); code != 204 {
		t.Fatalf("start: %d %s", code, body)
	}
	r.wait(1, "ready")
	ctx := context.Background()
	pr, _ := r.store.PR(ctx, PRRef{"acme/api", 7})
	approve := func(at, commit string) {
		t.Helper()
		pr.Reviewers = []PRReviewer{{Login: "me", State: "approved", ReviewedAt: at, Commit: commit}}
		if _, err := r.store.UpsertPRs(ctx, []PullRequest{pr}); err != nil {
			t.Fatal(err)
		}
	}
	approve("2030-01-01T00:00:00Z", pr.HeadOID)
	if n := r.store.readyReviews(ctx); n != 0 {
		t.Errorf("approved at its newest commit: %d waiting", n)
	}
	if page := r.page("/review/1"); !strings.Contains(page, "approved on GitHub") {
		t.Error("its page says so")
	}
	approve("2030-01-01T00:00:00Z", "0000000000000000000000000000000000000000")
	if n := r.store.readyReviews(ctx); n != 1 {
		t.Errorf("approved on code that has changed since: %d waiting", n)
	}
	pr.Reviewers = []PRReviewer{{Login: "me", State: "approved", ReviewedAt: "2030-01-01T00:00:00Z", Commit: pr.HeadOID, Requested: true, RequestedAt: "2030-01-02T00:00:00Z"}}
	if _, err := r.store.UpsertPRs(ctx, []PullRequest{pr}); err != nil {
		t.Fatal(err)
	}
	if n := r.store.readyReviews(ctx); n != 1 {
		t.Errorf("asked again after approving: %d waiting", n)
	}
}
