package main

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"
)

// autoStarted starts a review of refs as the auto-review would.
func (r *crig) autoStarted(refs ...PRRef) CodeReview {
	r.t.Helper()
	if len(refs) == 0 {
		refs = []PRRef{{"acme/api", 7}}
	}
	if _, _, err := r.store.CreateCodeReview(context.Background(), refs, "Refunds", "iwork"); err != nil {
		r.t.Fatal(err)
	}
	r.s.startCodeReview(1)
	return r.waitRest(1)
}

// waitRest is the review once its job is done, ready or sent.
func (r *crig) waitRest(id int64) CodeReview {
	r.t.Helper()
	for range 600 {
		// Idle first: a review read before its job ended may be from mid-send.
		idle := r.s.reviewDoing(id) == nil
		c, err := r.store.CodeReview(context.Background(), id)
		if err != nil {
			r.t.Fatal(err)
		}
		if (c.State == "ready" || c.State == "submitted") && idle {
			return c
		}
		if c.State == "failed" {
			r.t.Fatalf("the review stopped: %s", c.Note)
		}
		time.Sleep(50 * time.Millisecond)
	}
	r.t.Fatal("the review did not come to rest")
	return CodeReview{}
}

func (r *crig) iworkNotes(id int64) []string {
	notes, _ := r.store.ReviewNotes(context.Background(), id)
	var out []string
	for _, n := range notes {
		if n.Role == "iwork" {
			out = append(out, n.Text)
		}
	}
	return out
}

func (r *crig) settings(kv ...string) {
	r.t.Helper()
	m := map[string]string{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	if err := r.store.SetSettings(context.Background(), m); err != nil {
		r.t.Fatal(err)
	}
}

// syncPR records what the PR sync saw of one of the rig's PRs: opened long
// after any setting was turned on, and asked of the operator when asked is set.
func (r *crig) syncPR(ref PRRef, author string, asked bool) {
	r.t.Helper()
	repo := map[string]testRepo{"acme/api": r.api, "acme/web": r.web}[ref.Repo]
	pr := PullRequest{Repo: ref.Repo, Number: ref.Number, Title: ref.String(), Author: author, State: "open", Checks: "none", Review: "none", BaseRef: "main",
		HeadOID: repo.git("rev-parse", "refs/pull/"+strings.TrimPrefix(ref.String(), ref.Repo+"#")+"/head"), CreatedAt: "2999-01-01T00:00:00Z"}
	if asked {
		pr.Reviewers = []PRReviewer{{Login: "me", Requested: true, RequestedAt: "2999-01-01T00:00:00Z"}}
	}
	if _, err := r.store.UpsertPRs(context.Background(), []PullRequest{pr}); err != nil {
		r.t.Fatal(err)
	}
}

func severity(f M, s string) M { f["severity"] = s; return f }

// twoFindings has the master, reading alone, find a blocking and a should-fix one.
func (r *crig) twoFindings() {
	r.calls("master", r.read("calls-master"),
		toolCall("add_finding", finding("Refunds on its own", "behaviour", "app/leases.py", 8, 11, "refund(lease)", 10)),
		toolCall("add_finding", severity(finding("Notifies after the refund", "behaviour", "app/leases.py", 8, 11, "notify(lease)", 11), "should_fix")))
}

func sentRefs(c CodeReview) (sent, kept []string) {
	for _, f := range c.Findings {
		if f.PostedAt != "" {
			sent = append(sent, f.Ref()+" "+f.Severity)
		} else {
			kept = append(kept, f.Ref()+" "+f.Severity)
		}
	}
	return sent, kept
}

func TestAutoSubmitPostsOnlyAComment(t *testing.T) {
	r := newCrig(t)
	r.script()
	r.twoFindings()
	r.account("me")
	r.settings(settingCodeReviewAuto, "on", settingCodeReviewColleagueSubmit, "on", settingCodeReviewColleagueSend, "blocking")
	r.syncPR(PRRef{"acme/api", 7}, "dana", true)
	c := r.autoStarted()
	if len(r.gh.posted) != 1 {
		t.Fatalf("one review is posted: %d %+v %v", len(r.gh.posted), c.Findings, r.iworkNotes(1))
	}
	if rv := r.gh.posted[0]; rv.Event != "COMMENT" || c.PRs[0].Verdict != "comment" || c.State != "submitted" {
		t.Errorf("never an approval or a change request: %s %s %s", rv.Event, c.PRs[0].Verdict, c.State)
	}
	sent, kept := sentRefs(c)
	if len(sent) == 0 || strings.Contains(strings.Join(sent, " "), "should_fix") || !strings.Contains(strings.Join(kept, " "), "should_fix") {
		t.Errorf("only the blocking ones go: sent %v, kept %v", sent, kept)
	}
	if notes := r.iworkNotes(1); len(notes) != 1 || !strings.HasPrefix(notes[0], "Sent automatically: ") || !strings.Contains(notes[0], "on api#7, posted as a comment review") {
		t.Errorf("the log says what was sent: %v", notes)
	}
}

func TestAutoSubmitLeavesWhatTheOperatorStartedAndWhatCameBefore(t *testing.T) {
	r := newCrig(t)
	r.script()
	r.twoFindings()
	r.account("me")
	r.settings(settingCodeReviewAuto, "on", settingCodeReviewColleagueSubmit, "on", settingCodeReviewColleagueSend, "all")
	r.syncPR(PRRef{"acme/api", 7}, "dana", true)
	r.must("/review", url.Values{"pr": {"acme/api#7"}})
	c := r.wait(1, "ready")
	for _, f := range c.Findings {
		if f.Picked() {
			t.Errorf("a review the operator started is theirs to send: %s is ticked", f.Ref())
		}
	}
	if len(r.gh.posted) != 0 || c.PRs[0].Verdict != "" || len(r.iworkNotes(1)) != 0 {
		t.Errorf("nothing is sent: %d %q %v", len(r.gh.posted), c.PRs[0].Verdict, r.iworkNotes(1))
	}

	// Started by iwork before the setting was turned on.
	if _, err := r.store.db.Exec(`UPDATE code_reviews SET started_by = 'iwork', created_at = '2001-01-01T00:00:00Z' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	r.s.autoSubmit(context.Background(), 1, 0)
	if len(r.gh.posted) != 0 || len(r.iworkNotes(1)) != 0 {
		t.Errorf("one that was waiting when it was turned on is not sent: %d %v", len(r.gh.posted), r.iworkNotes(1))
	}
}

func TestAutoSubmitSendsOnlyWhatQualifies(t *testing.T) {
	r := newCrig(t)
	r.script()
	r.twoFindings()
	r.account("me")
	ctx := context.Background()
	r.syncPR(PRRef{"acme/api", 7}, "dana", true)
	r.must("/review", url.Values{"pr": {"acme/api#7"}})
	c := r.wait(1, "ready")
	if len(c.Findings) < 2 {
		t.Fatalf("the script makes two findings: %+v", c.Findings)
	}
	r.settings(settingCodeReviewAuto, "on", settingCodeReviewColleagueSubmit, "on", settingCodeReviewColleagueSend, "blocking")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := r.store.db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE code_reviews SET started_by = 'iwork', created_at = '2999-01-01T00:00:00Z' WHERE id = 1`)
	f, other := c.Findings[0], c.Findings[1]
	exec(`UPDATE code_review_findings SET state = 'dismissed' WHERE id = ?`, other.ID)
	for _, x := range []struct{ why, finding, verdict string }{
		{"its code changed", "stale = 'app/leases.py changed'", ""},
		{"it has no comment", "comment = ''", ""},
		{"the operator dismissed it", "state = 'dismissed'", ""},
		{"the operator ticked it", "state = 'picked'", ""},
		{"it is a question", "severity = 'question'", ""},
		{"it was sent before", "round = 1, posted_at = '2026-01-01T00:00:00Z'", ""},
		{"the operator skips the PR", "", "skip"},
		{"the operator approves the PR", "", "approve"},
		{"the operator chose to comment", "", "comment"},
	} {
		exec(`UPDATE code_review_findings SET stale = '', comment = 'Is this meant?', state = 'open', severity = 'blocking', round = 0, posted_at = NULL WHERE id = ?`, f.ID)
		if x.finding != "" {
			exec(`UPDATE code_review_findings SET `+x.finding+` WHERE id = ?`, f.ID)
		}
		exec(`UPDATE code_review_prs SET verdict = ? WHERE review_id = 1`, x.verdict)
		r.s.autoSubmit(ctx, 1, 0)
		c, _ = r.store.CodeReview(ctx, 1)
		if len(r.gh.posted) != 0 || c.PRs[0].Verdict != x.verdict || len(r.iworkNotes(1)) != 0 || c.Findings[0].Picked() != (x.finding == "state = 'picked'") {
			t.Fatalf("%s, so nothing is sent or changed: %d %q %v %+v", x.why, len(r.gh.posted), c.PRs[0].Verdict, r.iworkNotes(1), c.Findings[0])
		}
	}
	exec(`UPDATE code_review_findings SET state = 'open' WHERE id = ?`, f.ID)
	r.s.autoSubmit(ctx, 1, f.ID)
	if len(r.gh.posted) != 0 {
		t.Fatal("a finding an earlier read made is not this read's to send")
	}
	r.syncPR(PRRef{"acme/api", 7}, "dana", false)
	r.s.autoSubmit(ctx, 1, 0)
	if len(r.gh.posted) != 0 {
		t.Fatal("a PR not asked of the operator is not the auto-review's to send")
	}

	// A PR where the operator ticked a finding of their own, or wrote the
	// summary, is theirs to send.
	r.syncPR(PRRef{"acme/api", 7}, "dana", true)
	exec(`UPDATE code_review_prs SET verdict = '' WHERE review_id = 1`)
	exec(`UPDATE code_review_findings SET state = 'picked', severity = 'question' WHERE id = ?`, other.ID)
	r.s.autoSubmit(ctx, 1, 0)
	exec(`UPDATE code_review_findings SET state = 'open' WHERE id = ?`, other.ID)
	exec(`UPDATE code_review_prs SET summary = 'My words.' WHERE review_id = 1`)
	r.s.autoSubmit(ctx, 1, 0)
	if c, _ = r.store.CodeReview(ctx, 1); len(r.gh.posted) != 0 || c.PRs[0].Verdict != "" || c.Findings[0].Picked() || len(r.iworkNotes(1)) != 0 {
		t.Fatalf("left to the operator: %d %q %+v %v", len(r.gh.posted), c.PRs[0].Verdict, c.Findings[0], r.iworkNotes(1))
	}

	exec(`UPDATE code_review_prs SET summary = '' WHERE review_id = 1`)
	exec("UPDATE code_review_findings SET comment = 'Ask @dana, not `@ops` or me@acme.com.' WHERE id = ?", f.ID)
	r.s.autoSubmit(ctx, 1, 0)
	c, _ = r.store.CodeReview(ctx, 1)
	if len(r.gh.posted) != 1 || len(c.PRs[0].Rounds) != 1 || len(c.PRs[0].Rounds[0].Findings) != 1 || c.PRs[0].Rounds[0].Findings[0].Ref != f.Ref() {
		t.Fatalf("only %s is sent: %d %+v", f.Ref(), len(r.gh.posted), c.PRs[0].Rounds)
	}
	rv := r.gh.posted[0]
	if text := rv.Body + strings.Join(func() (out []string) {
		for _, cm := range rv.Comments {
			out = append(out, cm.Body)
		}
		return
	}(), " "); !strings.Contains(text, "Ask `@dana`, not `@ops` or me@acme.com.") {
		t.Errorf("a mention notifies nobody: %q", text)
	}
	r.s.autoSubmit(ctx, 1, 0)
	if len(r.gh.posted) != 1 {
		t.Error("what was sent is not sent again")
	}
}

func TestAutoChooseYieldsToTheOperator(t *testing.T) {
	r := newCrig(t)
	r.script()
	r.twoFindings()
	r.account("me")
	ctx := context.Background()
	r.must("/review", url.Values{"pr": {"acme/api#7"}})
	c := r.wait(1, "ready")
	f, other := c.Findings[0], c.Findings[1]
	if ok, err := r.store.claimVerdict(ctx, 1, PRRef{"acme/api", 7}, "comment"); err != nil || !ok {
		t.Fatalf("an empty verdict is claimed: %v %v", ok, err)
	}
	if ok, _ := r.store.claimVerdict(ctx, 1, PRRef{"acme/api", 7}, "approve"); ok {
		t.Fatal("a verdict that is set is not claimed again")
	}
	ref := []PRRef{{"acme/api", 7}}
	if err := r.store.pickOpen(ctx, 1, []int64{f.ID, other.ID}); err != nil {
		t.Fatal(err)
	}
	// Between the auto-review's look and its send, the operator acts.
	for _, x := range []struct{ why, verdict string }{{"approves", "approve"}, {"asks for changes", "changes"}} {
		r.store.db.Exec(`UPDATE code_review_prs SET verdict = ? WHERE review_id = 1`, x.verdict)
		if _, err := r.s.sendReviews(ctx, 1, ref, autoChoose([]int64{f.ID, other.ID}, "comment")); err == nil || len(r.gh.posted) != 0 {
			t.Fatalf("the operator %s: nothing is sent: %v", x.why, err)
		}
	}
	r.store.db.Exec(`UPDATE code_review_prs SET verdict = 'comment' WHERE review_id = 1`)
	if _, err := r.s.sendReviews(ctx, 1, ref, autoChoose([]int64{f.ID}, "comment")); err == nil || len(r.gh.posted) != 0 {
		t.Fatalf("the operator ticked another finding: nothing is sent: %v", err)
	}
	if c, _ = r.store.CodeReview(ctx, 1); c.PRs[0].PostState != "" {
		t.Errorf("a refused send leaves it to send: %q", c.PRs[0].PostState)
	}
	if _, err := r.s.sendReviews(ctx, 1, ref, autoChoose([]int64{f.ID, other.ID}, "comment")); err != nil || len(r.gh.posted) != 1 || r.gh.posted[0].Event != "COMMENT" {
		t.Fatalf("as the auto-review left it, it goes: %v %d", err, len(r.gh.posted))
	}
}

func TestPickOpenLeavesWhatTheOperatorSetAside(t *testing.T) {
	r := newCrig(t)
	r.script()
	r.twoFindings()
	ctx := context.Background()
	r.must("/review", url.Values{"pr": {"acme/api#7"}})
	c := r.wait(1, "ready")
	if err := r.store.settleFinding(ctx, 1, c.Findings[0].ID, "dismissed"); err != nil {
		t.Fatal(err)
	}
	if err := r.store.pickOpen(ctx, 1, []int64{c.Findings[0].ID, c.Findings[1].ID}); err != nil {
		t.Fatal(err)
	}
	if c, _ = r.store.CodeReview(ctx, 1); c.Findings[0].State != "dismissed" || !c.Findings[1].Picked() {
		t.Errorf("only the open one is ticked: %+v", c.Findings)
	}
}

func TestAutoSubmitSendsEachPRApart(t *testing.T) {
	r := newCrig(t)
	r.script()
	r.calls("master", r.read("calls-master"),
		toolCall("add_finding", finding("Refunds on its own", "behaviour", "app/leases.py", 8, 11, "refund(lease)", 10)),
		toolCall("add_finding", M{"title": "Two", "area": "behaviour", "severity": "blocking", "why": "It changed.", "if_merged": "Shows 2.", "comment": "Why 2?",
			"evidence":   []M{{"kind": "code", "code": M{"pr": "web#9", "path": "src/a.ts", "start_line": 1, "end_line": 1, "key_text": "export const a = 2"}}},
			"comment_on": M{"pr": "web#9", "path": "src/a.ts", "line": 1}}))
	r.account("me")
	r.settings(settingCodeReviewAuto, "on", settingCodeReviewColleagueSubmit, "on")
	r.syncPR(PRRef{"acme/api", 7}, "dana", true)
	r.syncPR(PRRef{"acme/web", 9}, "dana", true)
	r.gh.fail, r.gh.failOn = &ghError{code: 1, stderr: "gh: Validation Failed (HTTP 422)"}, "acme/web/pulls/9"
	c := r.autoStarted(PRRef{"acme/api", 7}, PRRef{"acme/web", 9})
	if len(r.gh.posted) != 1 || c.PRs[0].PostState != "posted" || c.PRs[1].PostState != "" {
		t.Fatalf("api#7 goes though web#9 fails: %d %+v %v", len(r.gh.posted), c.PRs, r.iworkNotes(1))
	}
	notes := strings.Join(r.iworkNotes(1), "\n")
	if !strings.Contains(notes, "Sent automatically:") || !strings.Contains(notes, "Not sent automatically:") || !strings.Contains(notes, "on web#9") {
		t.Errorf("each says how it went: %s", notes)
	}
}

func TestAutoSubmitLeavesAPRItDidNotStart(t *testing.T) {
	r := newCrig(t)
	r.script()
	r.calls("master", r.read("calls-master"),
		toolCall("add_finding", finding("Refunds on its own", "behaviour", "app/leases.py", 8, 11, "refund(lease)", 10)),
		toolCall("add_finding", M{"title": "Two", "area": "behaviour", "severity": "blocking", "why": "It changed.", "if_merged": "Shows 2.", "comment": "Why 2?",
			"evidence":   []M{{"kind": "code", "code": M{"pr": "web#9", "path": "src/a.ts", "start_line": 1, "end_line": 1, "key_text": "export const a = 2"}}},
			"comment_on": M{"pr": "web#9", "path": "src/a.ts", "line": 1}}))
	r.account("me")
	r.settings(settingCodeReviewAuto, "on", settingCodeReviewColleagueSubmit, "on")
	r.syncPR(PRRef{"acme/api", 7}, "dana", true)
	// web#9 joined by a link: nobody asked the operator about it.
	r.syncPR(PRRef{"acme/web", 9}, "dana", false)
	c := r.autoStarted(PRRef{"acme/api", 7}, PRRef{"acme/web", 9})
	if len(r.gh.posted) != 1 || c.PRs[0].PostState != "posted" || c.PRs[1].PostState != "" || c.PRs[1].Verdict != "" {
		t.Fatalf("only api#7 goes: %d %+v", len(r.gh.posted), c.PRs)
	}
}

func TestAutoSubmitHandsYourOwnToItsAgentRoundByRound(t *testing.T) {
	r := newCrig(t)
	r.script()
	r.twoFindings()
	r.account("dana")
	ctx := context.Background()
	r.settings(settingCodeReviewOwn, "on", settingCodeReviewOwnSubmit, "on")
	r.syncPR(PRRef{"acme/api", 7}, "dana", false)
	task := r.agent("feat-refund", "s1", "%1", "waiting")
	if _, err := r.store.LinkPR(ctx, task.ID, PRRef{"acme/api", 7}, "agent"); err != nil {
		t.Fatal(err)
	}
	c := r.autoStarted()
	if c.State != "submitted" || len(c.PRs[0].Rounds) != 1 || c.PRs[0].Rounds[0].Verdict != "agent" || len(r.gh.posted) != 0 {
		t.Fatalf("handed to its agent: %s %+v %v", c.State, c.PRs[0].Rounds, r.iworkNotes(1))
	}
	if notes := r.iworkNotes(1); len(notes) != 1 || !strings.Contains(notes[0], "on api#7, handed to its agent") {
		t.Errorf("the log says so: %v", notes)
	}

	// The agent pushes; the update finds one thing more, and one sent before fixed.
	r.api.git("checkout", "-q", "feat")
	r.api.commit(map[string]string{"app/leases.py": "# one more line\n" + newPy})
	r.api.git("update-ref", "refs/pull/7/head", "HEAD")
	r.syncPR(PRRef{"acme/api", 7}, "dana", false)
	r.s.followPRs(ctx, map[string]time.Time{})
	if c, _ = r.store.CodeReview(ctx, 1); c.State != "ready" {
		t.Fatalf("its agent is done, so it is ready: %s %q", c.State, c.Note)
	}
	old := c.PRs[0].Rounds[0].Findings[0].Ref
	r.calls("update",
		check(old, "fixed", "refund(lease)", nil),
		toolCall("add_finding", finding("Refunds twice", "behaviour", "app/leases.py", 1, 3, "# one more line", 11)))
	c = r.update("submitted")
	if len(c.PRs[0].Rounds) != 2 {
		t.Fatalf("a second round went: %+v %v %s", c.PRs[0].Rounds, r.iworkNotes(1), r.read("said-update"))
	}
	if sent := c.PRs[0].Rounds[1].Findings; len(sent) != 1 || sent[0].Ref == old || sent[0].Title != "Refunds twice" {
		t.Errorf("only the new finding goes, not %s again: %+v", old, sent)
	}
}

func TestAutoSubmitThatFailsIsNotTriedAgain(t *testing.T) {
	r := newCrig(t)
	r.script()
	r.twoFindings()
	r.account("dana")
	ctx := context.Background()
	r.settings(settingCodeReviewOwn, "on", settingCodeReviewOwnSubmit, "on")
	r.syncPR(PRRef{"acme/api", 7}, "dana", false)
	c := r.autoStarted()
	notes := r.iworkNotes(1)
	if c.State != "ready" || c.PRs[0].PostState != "" || len(notes) != 1 || !strings.Contains(notes[0], "Not sent: api#7: No active task is linked") || !strings.Contains(notes[0], "not tried again") {
		t.Fatalf("no agent to hand it to: %s %q %v", c.State, c.PRs[0].PostState, notes)
	}
	// Its "agent" verdict was the review's own default, not one the auto-review claimed.
	if c.PRs[0].Verdict != "agent" || !c.Findings[0].Picked() {
		t.Errorf("left ticked for the operator to send: %q %+v", c.PRs[0].Verdict, c.Findings[0])
	}
	for range 3 {
		r.s.autoReview(ctx)
		r.s.followPRs(ctx, map[string]time.Time{})
	}
	push := func(line string) {
		r.api.git("checkout", "-q", "feat")
		r.api.commit(map[string]string{"app/leases.py": line + "\n" + newPy})
		r.api.git("update-ref", "refs/pull/7/head", "HEAD")
		r.syncPR(PRRef{"acme/api", 7}, "dana", false)
	}
	push("# one more line")
	r.update("ready")
	if got := r.iworkNotes(1); len(got) != 1 {
		t.Errorf("neither the loop nor an update tries it again: %v", got)
	}
	// What it ticked is now the operator's to send, so a new finding found
	// beside it is left with it.
	add := toolCall("add_finding", finding("Refunds twice", "behaviour", "app/leases.py", 8, 11, "notify(lease)", 11))
	r.calls("update", add)
	push("# two more lines")
	c = r.update("ready")
	if got := r.iworkNotes(1); len(got) != 1 || len(c.Findings) != 3 || c.Findings[1].Title != "Refunds twice" || c.Findings[1].Picked() {
		t.Errorf("the PR is left to the operator: %v %+v", got, c.Findings)
	}
}

func TestAutoReviewPolicyIsReadPerAudience(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	set := s.CodeReviewSettings(ctx)
	if set.Own.Start || set.Own.Submit || set.Colleagues.Submit || strings.Join(set.Own.Severities, ",") != "blocking,should_fix" {
		t.Fatalf("defaults: %+v", set)
	}
	if err := s.SetSettings(ctx, map[string]string{settingCodeReviewOwn: "on", settingCodeReviewOwnSubmit: "on", settingCodeReviewColleagueSend: "all"}); err != nil {
		t.Fatal(err)
	}
	set = s.CodeReviewSettings(ctx)
	if own := set.For(true); !own.starts() || !own.submits() || own.SubmitSince == "" {
		t.Errorf("own: %+v", own)
	}
	if col := set.For(false); col.starts() || col.submits() || len(col.Severities) != 3 {
		t.Errorf("colleagues: %+v", col)
	}
	if err := s.SetSettings(ctx, map[string]string{settingCodeReviewOwnSend: "some"}); err == nil {
		t.Error("only the choices are taken")
	}
}

func TestReleaseVerdictTakesBackOnlyItsOwn(t *testing.T) {
	r := newCrig(t)
	r.script()
	r.twoFindings()
	ctx := context.Background()
	r.must("/review", url.Values{"pr": {"acme/api#7"}})
	r.wait(1, "ready")
	ref := PRRef{"acme/api", 7}
	verdict := func() string {
		c, _ := r.store.CodeReview(ctx, 1)
		return c.PRs[0].Verdict
	}
	for _, x := range []struct{ why, verdict, post, want string }{
		{"it is still the one claimed", "comment", "", ""},
		{"the operator chose another since", "approve", "", "approve"},
		{"it was sent", "comment", "posted", "comment"},
		{"it may have been sent", "comment", "unsure", "comment"},
	} {
		r.store.db.Exec(`UPDATE code_review_prs SET verdict = ?, post_state = ? WHERE review_id = 1`, x.verdict, x.post)
		if err := r.store.releaseVerdict(ctx, 1, ref, "comment"); err != nil || verdict() != x.want {
			t.Errorf("%s: %q, want %q (%v)", x.why, verdict(), x.want, err)
		}
	}
}

func TestAutoSubmitThatGitHubRefusesLeavesTheVerdictOpen(t *testing.T) {
	r := newCrig(t)
	r.script()
	r.twoFindings()
	r.account("me")
	r.settings(settingCodeReviewAuto, "on", settingCodeReviewColleagueSubmit, "on")
	r.syncPR(PRRef{"acme/api", 7}, "dana", true)
	r.gh.fail = &ghError{code: 1, stderr: "gh: Validation Failed (HTTP 422)"}
	c := r.autoStarted()
	if notes := r.iworkNotes(1); len(r.gh.posted) != 0 || len(notes) != 1 || !strings.HasPrefix(notes[0], "Not sent automatically:") {
		t.Fatalf("refused: %d %v", len(r.gh.posted), notes)
	}
	if c.PRs[0].Verdict != "" || c.PRs[0].PostState != "" {
		t.Errorf("the verdict it set is taken back, so Submit asks the operator for one: %q %q", c.PRs[0].Verdict, c.PRs[0].PostState)
	}
	r.gh.fail = nil
	if code, body := r.post("/review/1/submit", nil); code != 409 || !strings.Contains(body, "choose a verdict for api#7") {
		t.Errorf("Submit does not send it as if the operator chose: %d %s", code, body)
	}
}

func TestQuietMentions(t *testing.T) {
	for _, x := range []struct{ in, want string }{
		{"Ask @dana.", "Ask `@dana`."},
		{"_@bob_ and x.@bob", "_`@bob`_ and x.`@bob`"},
		{"cc @acme/payments.", "cc `@acme/payments`."},
		{"me@acme.com stays", "me@acme.com stays"},
		{"`@ops` stays, @ops does not", "`@ops` stays, `@ops` does not"},
		{"a lone ` then @bob", "a lone ` then `@bob`"},
		{"``@a ` b`` then @c", "``@a ` b`` then `@c`"},
		{"a `span\nwith @bob` across lines", "a `span\nwith @bob` across lines"},
		{"one `\n\nnew paragraph @bob`", "one `\n\nnew paragraph `@bob``"},
		{"```\n@bob in a fence\n```\nafter @bob", "```\n@bob in a fence\n```\nafter `@bob`"},
		{"see https://x.com/?u=@bob and @bob", "see https://x.com/?u=@bob and `@bob`"},
		{"[l](https://x.com/?u=@bob) <https://x.com/@bob>", "[l](https://x.com/?u=@bob) <https://x.com/@bob>"},
		{"[@bob](https://x.com)", "[`@bob`](https://x.com)"},
	} {
		if got := quietMentions(x.in); got != x.want {
			t.Errorf("%q: %q, want %q", x.in, got, x.want)
		}
	}
}

func TestABodyLinkNamesItsPathInCode(t *testing.T) {
	none := func(string, int, bool) string { return "" }
	for _, x := range []struct{ path, want string }{
		{"app/a.py", "[`app/a.py:3`]("},
		{"@scope/pkg/index.ts", "[`@scope/pkg/index.ts:3`]("},
		{"odd`name.ts", "[``odd`name.ts:3``]("},
		{"`edge.ts", "[`` `edge.ts:3 ``]("},
	} {
		rv := buildReview(ReviewPR{Repo: "acme/api", Number: 7, Verdict: "comment", HeadOID: "h"}, []Finding{{Path: x.path, Line: 3, Comment: "Hm."}}, none)
		if !strings.HasPrefix(rv.Body, x.want) {
			t.Errorf("%s: %q", x.path, rv.Body)
		}
	}
}
