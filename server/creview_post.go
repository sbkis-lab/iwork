package main

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Submitting. Each PR gets one GitHub review, with the comments the operator
// ticked on their lines, so its author hears once. The operator's own PR goes to
// the agent working on it instead, unless they choose to post comments.

type ghReviewComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side"`
	Body string `json:"body"`
}

type ghReview struct {
	CommitID string            `json:"commit_id"`
	Event    string            `json:"event"`
	Body     string            `json:"body"`
	Comments []ghReviewComment `json:"comments,omitempty"`
}

var ghEvents = map[string]string{"approve": "APPROVE", "comment": "COMMENT", "changes": "REQUEST_CHANGES"}

// picks are the findings whose comments go with a PR's review.
func (c CodeReview) picks(p ReviewPR) []Finding {
	var out []Finding
	for _, f := range c.Findings {
		if f.Picked() && f.PostedAt == "" && f.Number == p.Number && strings.EqualFold(f.Repo, p.Repo) {
			out = append(out, f)
		}
	}
	return out
}

// buildReview puts each comment on its line when GitHub's own diff has that
// line, and in the body, with a link to the code, when it does not. onLine is
// the path GitHub files the line under, empty when its diff lacks it.
func buildReview(p ReviewPR, picks []Finding, onLine func(path string, line int, old bool) string) ghReview {
	out := ghReview{CommitID: p.HeadOID, Event: ghEvents[p.Verdict]}
	var body []string
	if t := strings.TrimSpace(p.Summary); t != "" {
		body = append(body, t)
	}
	for _, f := range picks {
		text := strings.TrimSpace(f.Comment)
		switch {
		case f.Path == "":
			body = append(body, text)
		case onLine(f.Path, f.Line, f.OldSide) != "":
			out.Comments = append(out.Comments, ghReviewComment{Path: onLine(f.Path, f.Line, f.OldSide), Line: f.Line, Side: map[bool]string{true: "LEFT", false: "RIGHT"}[f.OldSide], Body: text})
		default:
			commit := p.HeadOID
			if f.OldSide {
				commit = p.BaseOID
			}
			// In code, a path such as @scope/pkg mentions nobody.
			body = append(body, fmt.Sprintf("[%s](https://github.com/%s/blob/%s/%s#L%d): %s", codeSpan(fmt.Sprintf("%s:%d", f.Path, f.Line)), p.Repo, commit, (&url.URL{Path: f.Path}).EscapedPath(), f.Line, text))
		}
	}
	// GitHub wants words with a comment or a change request.
	if len(body) == 0 && p.Verdict != "approve" {
		body = append(body, map[bool]string{true: "One comment, on its line.", false: strconv.Itoa(len(out.Comments)) + " comments, on their lines."}[len(out.Comments) == 1])
	}
	out.Body = strings.Join(body, "\n\n")
	return out
}

// codeSpan is s as Markdown inline code, fenced by more backticks than it holds.
func codeSpan(s string) string {
	longest := 0
	for _, run := range backtickRunRe.FindAllString(s, -1) {
		longest = max(longest, len(run))
	}
	fence := strings.Repeat("`", longest+1)
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") {
		s = " " + s + " "
	}
	return fence + s + fence
}

// githubLines asks GitHub for its diff of the commits reviewed, since a comment
// on a line that is not in it makes GitHub refuse the whole review.
func (s *Server) githubLines(ctx context.Context, p ReviewPR) (func(string, int, bool) string, error) {
	out, err := s.store.prSync.gh(ctx, "api", fmt.Sprintf("repos/%s/compare/%s...%s", p.Repo, p.BaseOID, p.HeadOID), "--jq", `[.files[] | {filename, previous_filename, patch}]`)
	if err != nil {
		return nil, err
	}
	var files []struct {
		Filename, Patch string
		Previous        string `json:"previous_filename"`
	}
	if err := json.Unmarshal(out, &files); err != nil {
		return nil, err
	}
	by := map[string]*FileDiff{}
	for _, f := range files {
		d := &FileDiff{Status: "M", New: f.Filename, Old: cmp.Or(f.Previous, f.Filename)}
		if f.Patch == "" || parsePatch([]byte("diff --git a b\n"+f.Patch+"\n"), []*FileDiff{d}) != nil {
			continue
		}
		by["new "+d.New], by["old "+d.Old] = d, d
	}
	return func(path string, line int, old bool) string {
		// A renamed file's removed lines are commented on under its new name.
		if d := by[map[bool]string{true: "old ", false: "new "}[old]+path]; d != nil && d.anchor(line, old) {
			return d.New
		}
		return ""
	}, nil
}

var refusedRe = regexp.MustCompile(`HTTP 4\d\d`)

// claimPost takes a PR for sending, so two presses send once, and returns the
// review as it is then: from here until endPost nothing about the PR's comments
// can change.
func (s *Server) claimPost(ctx context.Context, id int64, ref PRRef) (CodeReview, ReviewPR, bool, error) {
	var was string
	claimed := false
	err := s.store.reviewWrite(ctx, id, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT post_state FROM code_review_prs WHERE review_id = ? AND repo = ? AND number = ?`, id, ref.Repo, ref.Number).Scan(&was); err != nil {
			return err
		}
		// An update may have begun since the caller looked; it moves the commits.
		var state string
		if err := tx.QueryRowContext(ctx, `SELECT state FROM code_reviews WHERE id = ?`, id).Scan(&state); err != nil {
			return err
		}
		if state != "ready" && state != "submitted" {
			return conflictf("the review is being updated; send it when that is done")
		}
		if was != "" && was != "unsure" {
			return nil
		}
		claimed = true
		_, err := tx.ExecContext(ctx, `UPDATE code_review_prs SET post_state = 'posting', post_note = '' WHERE review_id = ? AND repo = ? AND number = ?`, id, ref.Repo, ref.Number)
		return err
	})
	if err != nil || !claimed {
		return CodeReview{}, ReviewPR{}, false, err
	}
	c, err := s.store.CodeReview(ctx, id)
	if err != nil {
		return c, ReviewPR{}, false, errors.Join(err, s.store.endPost(ctx, id, ref, was, "", "", nil))
	}
	p, _ := c.pr(ref.String())
	out := *p
	out.PostState = was
	return c, out, true, nil
}

func (s *Store) endPost(ctx context.Context, id int64, ref PRRef, state, note, link string, sent []Finding) error {
	return s.reviewWrite(ctx, id, func(tx *sql.Tx) error {
		var at any
		if state == "posted" {
			at = s.at()
		}
		if _, err := tx.ExecContext(ctx, `UPDATE code_review_prs SET post_state = ?, post_note = ?, post_url = ?, posted_at = ? WHERE review_id = ? AND repo = ? AND number = ?`, state, note, link, at, id, ref.Repo, ref.Number); err != nil {
			return err
		}
		if state != "posted" {
			return nil
		}
		if err := s.addRound(ctx, tx, id, ref, link, at.(string), sent); err != nil {
			return err
		}
		var left int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM code_review_prs WHERE review_id = ? AND post_state != 'posted' AND verdict != 'skip'`, id).Scan(&left); err != nil || left > 0 {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE code_reviews SET state = 'submitted', submitted_at = ? WHERE id = ? AND state IN ('ready', 'submitted')`, at, id)
		return err
	})
}

// submitReview sends the reviews of the PRs given, or of every PR that is
// settled and not sent yet, and says how each went.
func (s *Server) submitReview(ctx context.Context, id int64, refs []PRRef) (string, error) {
	return s.sendReviews(ctx, id, refs, func(c CodeReview, p ReviewPR) ([]Finding, error) { return c.picks(p), nil })
}

// sendReviews is submitReview with the findings each PR's review carries chosen
// by choose, which can refuse to send a PR as it is; it is asked again once the
// PR is claimed, when nothing about it can change any more.
func (s *Server) sendReviews(ctx context.Context, id int64, refs []PRRef, choose func(CodeReview, ReviewPR) ([]Finding, error)) (string, error) {
	c, err := s.store.CodeReview(ctx, id)
	if err != nil {
		return "", err
	}
	if c.State != "ready" && c.State != "submitted" {
		return "", conflictf("the review is not ready: %s", c.StateLabel())
	}
	var todo []ReviewPR
	undecided := ""
	for _, p := range c.PRs {
		wanted := len(refs) == 0 && p.Verdict != "skip" && p.PostState != "posted"
		// Submitting sends what is decided; the others wait for their verdict.
		if wanted && p.Verdict == "" && p.PostState == "" {
			undecided = cmp.Or(undecided, p.Short())
			continue
		}
		for _, r := range refs {
			wanted = wanted || r == p.Ref()
		}
		if !wanted {
			continue
		}
		// Everything is checked before anything is sent.
		picks, refused := choose(c, p)
		switch {
		case refused != nil:
			return "", refused
		case p.PostState == "posted":
			return "", conflictf("the review of %s has been submitted", p.Short())
		case p.PostState == "posting":
			return "", conflictf("the review of %s is being sent", p.Short())
		case p.Verdict == "":
			return "", conflictf("choose a verdict for %s first", p.Short())
		case p.Verdict == "skip":
			continue
		case p.Verdict != "approve" && len(picks) == 0 && strings.TrimSpace(p.Summary) == "":
			return "", conflictf("there is nothing to say on %s: tick a finding, write a summary, or leave it out", p.Short())
		default:
			for _, f := range picks {
				if strings.TrimSpace(f.Comment) == "" {
					return "", conflictf("%s is ticked but its comment is empty", f.Ref())
				}
				if f.Stale != "" {
					return "", conflictf("%s is ticked, but the code it is about changed; untick it, or tick it again if it still holds", f.Ref())
				}
			}
		}
		todo = append(todo, p)
	}
	if len(todo) == 0 && undecided != "" {
		return "", conflictf("choose a verdict for %s first", undecided)
	}
	if len(todo) == 0 {
		return "", conflictf("there is nothing to submit")
	}
	// The operator pressed the button: leaving the page does not stop it halfway.
	ctx = context.WithoutCancel(ctx)
	var done, failed []string
	for _, p := range todo {
		c, p, claimed, err := s.claimPost(ctx, id, p.Ref())
		if err != nil {
			return "", err
		}
		if !claimed {
			failed = append(failed, p.Short()+" is already being sent.")
			continue
		}
		picks, err := choose(c, p)
		var link, note string
		unsure := false
		switch {
		case err != nil:
		case p.Verdict == "agent":
			err = s.handReview(ctx, c, p, picks)
		default:
			link, unsure, err = s.postReview(ctx, p, picks)
		}
		state := "posted"
		if err != nil {
			state, note = "", sentence(err.Error())
			if unsure {
				state = "unsure"
			}
			failed = append(failed, p.Short()+": "+note)
		} else {
			done = append(done, p.Short()+" "+map[string]string{"approve": "approved", "comment": "commented on", "changes": "sent back with changes requested", "agent": "handed to its agent"}[p.Verdict])
		}
		if err := s.store.endPost(ctx, id, p.Ref(), state, note, link, picks); err != nil {
			return "", err
		}
	}
	if len(failed) > 0 {
		msg := "Not sent: " + strings.Join(failed, " ")
		if len(done) > 0 {
			msg = "Sent: " + strings.Join(done, ", ") + ". " + msg
		}
		return "", conflictf("%s", msg)
	}
	return "Sent: " + strings.Join(done, ", ") + ".", nil
}

// postReview sends one review. unsure is true when GitHub may have taken it
// although no answer said so.
func (s *Server) postReview(ctx context.Context, p ReviewPR, picks []Finding) (link string, unsure bool, err error) {
	sync := s.store.prSync
	if sync == nil {
		return "", false, errors.New("gh is not set up on this server")
	}
	// An approval covers whatever the PR holds, so it is only given to what was
	// read. Comments stay useful on an older commit.
	if p.Verdict == "approve" {
		out, err := sync.gh(ctx, "pr", "view", strconv.Itoa(p.Number), "--repo", p.Repo, "--json", "headRefOid")
		var now struct{ HeadRefOid string }
		if err == nil {
			err = json.Unmarshal(out, &now)
		}
		if err != nil {
			return "", p.PostState == "unsure", fmt.Errorf("could not check %s for new commits, so nothing was sent: %s", p.Short(), ghMessage(err))
		}
		if now.HeadRefOid != p.HeadOID {
			return "", p.PostState == "unsure", errors.New("it has new commits you have not reviewed; update the review before you approve")
		}
	}
	onLine, err := s.githubLines(ctx, p)
	if err != nil {
		return "", p.PostState == "unsure", fmt.Errorf("GitHub's diff could not be read, so nothing was sent: %s", ghMessage(err))
	}
	rv := buildReview(p, picks, onLine)
	if p.PostState == "unsure" {
		link, err := s.findPosted(ctx, p, rv)
		if err != nil {
			return "", true, fmt.Errorf("could not check whether it was already sent: %s", ghMessage(err))
		}
		if link != "" {
			return link, false, nil
		}
	}
	b, err := json.Marshal(rv)
	if err != nil {
		return "", false, err
	}
	tmp, err := os.CreateTemp("", "iwork-review-*.json")
	if err != nil {
		return "", false, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return "", false, err
	}
	if err := tmp.Close(); err != nil {
		return "", false, err
	}
	start := time.Now()
	if err := s.store.triedPost(ctx, p); err != nil {
		return "", false, err
	}
	out, err := sync.gh(ctx, "api", "--method", "POST", fmt.Sprintf("repos/%s/pulls/%d/reviews", p.Repo, p.Number), "--input", tmp.Name())
	run := ToolRun{Tool: "gh", Op: "review " + p.Short(), Started: start}
	if err != nil {
		run.Note = ghMessage(err)
		_ = s.store.RecordToolRun(ctx, run)
		if refusedRe.MatchString(err.Error()) || errors.Is(err, errGHMissing) || ghNotLoggedIn(err) {
			return "", false, fmt.Errorf("GitHub refused it: %s", ghMessage(err))
		}
		return "", true, fmt.Errorf("GitHub did not answer (%s). It may have arrived: check the pull request, then try again", ghMessage(err))
	}
	_ = s.store.RecordToolRun(ctx, run)
	var res struct {
		URL string `json:"html_url"`
	}
	_ = json.Unmarshal(out, &res)
	if _, err := sync.refresh(ctx, p.Ref()); err != nil {
		run.Note = "the pull request could not be read again after"
	}
	return cmp.Or(res.URL, p.URL()), false, nil
}

// triedPost notes when a review went out, to recognise it on GitHub later.
func (s *Store) triedPost(ctx context.Context, p ReviewPR) error {
	_, err := s.db.ExecContext(ctx, `UPDATE code_review_prs SET tried_at = ? WHERE post_state = 'posting' AND repo = ? AND number = ?`, s.at(), p.Repo, p.Number)
	return err
}

// onGitHubsClock is a moment of ours, a little earlier in case its clock and
// ours differ.
func onGitHubsClock(at string) string {
	t, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return ""
	}
	return t.Add(-2 * time.Minute).UTC().Format(time.RFC3339)
}

// findPosted looks for a review that was sent without an answer: the operator's,
// on the same commit, submitted since it was sent.
func (s *Server) findPosted(ctx context.Context, p ReviewPR, rv ghReview) (string, error) {
	owner, name, ok := splitRepo(p.Repo)
	if !ok {
		return "", fmt.Errorf("not a repository: %s", p.Repo)
	}
	q := `query($o:String!,$r:String!,$n:Int!){viewer{login} repository(owner:$o,name:$r){pullRequest(number:$n){reviews(last:50){nodes{submittedAt url author{login} commit{oid}}}}}}`
	out, err := s.store.prSync.gh(ctx, "api", "graphql", "-f", "query="+q, "-f", "o="+owner, "-f", "r="+name, "-F", "n="+strconv.Itoa(p.Number))
	if err != nil {
		return "", err
	}
	var res struct {
		Data struct {
			Viewer     struct{ Login string }
			Repository struct {
				PullRequest *struct {
					Reviews struct {
						Nodes []struct {
							SubmittedAt, URL string
							Author           struct{ Login string }
							Commit           struct{ OID string }
						}
					}
				}
			}
		}
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return "", err
	}
	if res.Data.Repository.PullRequest == nil {
		return "", fmt.Errorf("GitHub did not return %s", p.Short())
	}
	since := onGitHubsClock(p.TriedAt)
	for _, g := range res.Data.Repository.PullRequest.Reviews.Nodes {
		if slices.ContainsFunc(p.Rounds, func(r ReviewRound) bool { return r.URL == g.URL }) {
			continue
		}
		if strings.EqualFold(g.Author.Login, res.Data.Viewer.Login) && g.Commit.OID == rv.CommitID && g.SubmittedAt >= since {
			return cmp.Or(g.URL, p.URL()), nil
		}
	}
	return "", nil
}

// activeTask is the task working on a PR; its ID is empty when there is none.
func (s *Server) activeTask(ctx context.Context, ref PRRef) prTask {
	for _, t := range s.store.prTasks(ctx)[strings.ToLower(ref.String())] {
		if t.Active {
			return t
		}
	}
	return prTask{}
}

// handReview gives the operator's comments on their own PR to the agent of the
// task that opened it, as a document it is told to read.
func (s *Server) handReview(ctx context.Context, c CodeReview, p ReviewPR, picks []Finding) error {
	task := s.activeTask(ctx, p.Ref())
	if task.ID == "" {
		return errors.New("no active task is linked to this pull request; post the findings as comments instead")
	}
	live, err := s.store.LiveSessions(ctx, SessionFilter{TaskID: task.ID})
	if err != nil {
		return err
	}
	var to *Session
	for i := range live {
		if live[i].Role == "task" && (to == nil || live[i].StartedAt > to.StartedAt) {
			to = &live[i]
		}
	}
	if to == nil {
		return fmt.Errorf("no agent is running in task %s; open it (iwork claude %s) and send this again", task.Name, task.Name)
	}
	doc, did := fmt.Sprintf("reviews/%s-pr%d-own-%d.md", p.Name(), p.Number, c.ID), "reviewed"
	if n := len(p.Rounds); n > 0 {
		doc, did = fmt.Sprintf("reviews/%s-pr%d-own-%d-round%d.md", p.Name(), p.Number, c.ID, n+1), "checked your fixes in"
	}
	if _, err := s.store.PutDoc(ctx, Scope{TaskID: task.ID, ProjectID: task.ProjectID}, doc, "report", []byte(ownReviewDoc(p, picks))); err != nil {
		return err
	}
	m, err := s.sendMessage(ctx, to.ID, fmt.Sprintf("I %s %s at %s and picked %s for you to act on. Read them: iwork doc cat %s. For each one, check it against the code, then fix the real cause; if you think one is wrong, tell me why instead of changing the code. Push when they are all dealt with, and tell me what you did about each.",
		did, p.Short(), shortOID(p.HeadOID), plural(len(picks), "finding"), doc), true)
	if err != nil {
		return err
	}
	if m.State == msgFailed {
		return errors.New("could not type it into the agent's session: " + m.Error)
	}
	return nil
}

func ownReviewDoc(p ReviewPR, picks []Finding) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Review of %s\n\n%s, at `%s`.\n", p.Short(), p.Title, shortOID(p.HeadOID))
	if t := strings.TrimSpace(p.Summary); t != "" {
		b.WriteString("\n" + t + "\n")
	}
	for _, f := range picks {
		fmt.Fprintf(&b, "\n## %s %s\n\n", f.Ref(), f.Title)
		if f.Path != "" {
			fmt.Fprintf(&b, "`%s:%d`%s\n\n", f.Path, f.Line, map[bool]string{true: " (before the change)"}[f.OldSide])
		}
		b.WriteString(strings.TrimSpace(f.Comment) + "\n")
		evidence := f.Evidence
		if f.Round > 0 {
			fmt.Fprintf(&b, "\nYou were handed this before. Now: %s. %s\n", map[bool]string{true: "you disagreed", false: f.OutcomeLabel()}[f.Outcome == "disputed"], f.Checked.Note)
			evidence = f.Checked.Evidence
		}
		if f.Why != "" {
			b.WriteString("\n" + f.Why + "\n")
		}
		if f.IfMerged != "" {
			b.WriteString("\nIf merged: " + f.IfMerged + "\n")
		}
		for _, e := range evidence {
			if e.Code != nil {
				fmt.Fprintf(&b, "\n- `%s %s:%d-%d` %s", e.Code.PR, e.Code.Path, e.Code.Start, e.Code.End, e.Label)
			}
		}
		b.WriteString("\n")
	}
	return b.String()
}

// endReviews waits for the agents a shutdown stopped, so their turns are
// recorded and the next server can go on from them.
func (s *Server) endReviews(wait time.Duration) {
	done := make(chan struct{})
	go func() {
		s.creviewWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(wait):
	}
}
