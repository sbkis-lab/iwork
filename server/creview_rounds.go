package main

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A review's later rounds. What was sent is kept as it went out; when the
// operator asks, the master says what became of each finding, and the PR can be
// settled again with what is left.

// reviewCommits are the base and head of each PR of a review at some moment.
type reviewCommits map[string][2]string

func (m reviewCommits) String() string {
	if len(m) == 0 {
		return ""
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func (c CodeReview) commits() reviewCommits {
	m := reviewCommits{}
	for _, p := range c.PRs {
		m[p.Ref().String()] = [2]string{p.BaseOID, p.HeadOID}
	}
	return m
}

// at is the review with its PRs at the commits of another moment, to show code
// as it was then.
func (c CodeReview) at(m reviewCommits) CodeReview {
	c.PRs = slices.Clone(c.PRs)
	for i := range c.PRs {
		p := &c.PRs[i]
		if v, ok := m[p.Ref().String()]; ok && v != [2]string{p.BaseOID, p.HeadOID} {
			p.BaseOID, p.HeadOID, p.Past = v[0], v[1], true
		}
	}
	return c
}

type SentFinding struct {
	Ref     string `json:"ref"`
	Title   string `json:"title"`
	Comment string `json:"comment"`
	Path    string `json:"path,omitempty"`
	Line    int    `json:"line,omitempty"`
	// Was is what had become of it when it was sent again.
	Was string `json:"was,omitempty"`
}

// ReviewRound is one sending of a PR's review.
type ReviewRound struct {
	Repo                  string
	Number                int
	Verdict, Summary, URL string
	HeadOID, SentAt       string
	LastFinding           int64
	Findings              []SentFinding
}

func (r ReviewRound) Did() string {
	return map[string]string{"approve": "Approved", "comment": "Commented", "changes": "Requested changes", "agent": "Handed to its agent"}[r.Verdict]
}

func (r ReviewRound) CommitURL() string {
	return "https://github.com/" + r.Repo + "/commit/" + r.HeadOID
}

// ReviewNews is what was pushed to a PR since from, the commit its review last
// read: the author's own commits, without what they merged in or only rebased.
type ReviewNews struct {
	From      string `json:"from"`
	Head      string `json:"head"`
	Commits   int    `json:"commits"`
	Files     int    `json:"files"`
	Adds      int    `json:"adds"`
	Dels      int    `json:"dels"`
	Rewritten bool   `json:"rewritten,omitempty"`
}

// Checked is what the master found when it looked at a sent finding again.
type Checked struct {
	Note     string        `json:"note"`
	Evidence []Evidence    `json:"evidence,omitempty"`
	At       reviewCommits `json:"at"`
	When     string        `json:"when"`
	// What is left to say to the author, and where.
	Comment string `json:"comment,omitempty"`
	Path    string `json:"path,omitempty"`
	Line    int    `json:"line,omitempty"`
	Old     bool   `json:"old,omitempty"`
}

var findingOutcomes = []string{"fixed", "partly", "not_fixed", "disputed"}

func (f Finding) OutcomeLabel() string {
	return map[string]string{"fixed": "fixed", "partly": "partly fixed", "not_fixed": "not fixed", "disputed": "author disagrees"}[f.Outcome]
}

func (f Finding) OutcomeTone() string {
	return map[string]string{"fixed": "good", "partly": "warn", "not_fixed": "bad", "disputed": "warn"}[f.Outcome]
}

// unsettled is a finding that was sent, is not known to be fixed, and that the
// operator has not dismissed.
func (f Finding) unsettled() bool {
	return f.Round > 0 && f.Outcome != "fixed" && f.State != "dismissed"
}

// Last is the latest sending, Earlier those before it.
func (p ReviewPR) Last() ReviewRound { return p.lastRound() }
func (p ReviewPR) Earlier() []ReviewRound {
	if len(p.Rounds) < 2 {
		return nil
	}
	return p.Rounds[:len(p.Rounds)-1]
}

func (p ReviewPR) lastRound() ReviewRound {
	if len(p.Rounds) == 0 {
		return ReviewRound{}
	}
	return p.Rounds[len(p.Rounds)-1]
}

// isNew is whether a finding was made after the PR's review was last sent.
func (p ReviewPR) isNew(f Finding) bool {
	return f.Round == 0 && len(p.Rounds) > 0 && f.ID > p.lastRound().LastFinding
}

// allSent is whether nothing of the review is left to send.
func (c CodeReview) allSent() bool {
	sent := false
	for _, p := range c.PRs {
		if p.PostState != "posted" && p.Verdict != "skip" {
			return false
		}
		sent = sent || p.PostState == "posted"
	}
	return sent
}

// reopened is whether a PR that was sent before can be settled again now.
func (c CodeReview) reopened(before CodeReview) bool {
	for _, p := range c.PRs {
		if was, ok := before.pr(p.Ref().String()); ok && was.PostState == "posted" && p.PostState == "" {
			return true
		}
	}
	return false
}

// restState is the state of a review that was read and has no agent at work.
func (c CodeReview) restState() string {
	if c.allSent() {
		return "submitted"
	}
	return "ready"
}

func (s *Store) reviewRounds(ctx context.Context, id int64) ([]ReviewRound, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT repo, number, verdict, summary, url, head_oid, findings, sent_at, last_finding FROM code_review_rounds WHERE review_id = ? ORDER BY id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReviewRound
	for rows.Next() {
		var r ReviewRound
		var findings string
		if err := rows.Scan(&r.Repo, &r.Number, &r.Verdict, &r.Summary, &r.URL, &r.HeadOID, &findings, &r.SentAt, &r.LastFinding); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(findings), &r.Findings)
		out = append(out, r)
	}
	return out, rows.Err()
}

// addRound keeps what just went out, and marks its findings as sent.
func (s *Store) addRound(ctx context.Context, tx *sql.Tx, id int64, ref PRRef, link, at string, sent []Finding) error {
	commits := reviewCommits{}
	rows, err := tx.QueryContext(ctx, `SELECT repo, number, base_oid, head_oid FROM code_review_prs WHERE review_id = ?`, id)
	if err != nil {
		return err
	}
	for rows.Next() {
		var r PRRef
		var v [2]string
		if err := rows.Scan(&r.Repo, &r.Number, &v[0], &v[1]); err != nil {
			rows.Close()
			return err
		}
		commits[r.String()] = v
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	list := []SentFinding{}
	for _, f := range sent {
		list = append(list, SentFinding{Ref: f.Ref(), Title: f.Title, Comment: f.Comment, Path: f.Path, Line: f.Line, Was: f.Outcome})
	}
	b, err := json.Marshal(list)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO code_review_rounds(review_id, repo, number, verdict, summary, url, head_oid, findings, sent_at, last_finding)
		SELECT review_id, repo, number, verdict, summary, ?, head_oid, ?, ?, (SELECT coalesce(max(id), 0) FROM code_review_findings f WHERE f.review_id = code_review_prs.review_id) FROM code_review_prs WHERE review_id = ? AND repo = ? AND number = ?`, link, string(b), at, id, ref.Repo, ref.Number); err != nil {
		return err
	}
	for _, f := range sent {
		if _, err := tx.ExecContext(ctx, `UPDATE code_review_findings SET posted_at = ?, outcome = '', evidence_at = CASE WHEN evidence_at = '' THEN ? ELSE evidence_at END,
			round = (SELECT count(*) FROM code_review_rounds WHERE review_id = ? AND repo = ? AND number = ?) WHERE id = ?`, at, commits.String(), id, ref.Repo, ref.Number, f.ID); err != nil {
			return err
		}
	}
	return nil
}

// setOutcome records what became of a sent finding. One that is open to be sent
// again gets the new words at once, unless the operator wrote their own; one
// that still counts as sent keeps what was sent until its PR's next round.
func (s *Store) setOutcome(ctx context.Context, f Finding, outcome string, k Checked) error {
	b, err := json.Marshal(k)
	if err != nil {
		return err
	}
	return s.reviewWrite(ctx, f.ReviewID, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE code_review_findings SET outcome = ?, checked = ?, updated_at = ? WHERE id = ? AND round > 0 AND NOT EXISTS (SELECT 1 FROM code_review_prs p
			WHERE p.review_id = code_review_findings.review_id AND p.repo = code_review_findings.repo AND p.number = code_review_findings.number AND p.post_state = 'posting')`, outcome, string(b), s.at(), f.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return errSent
		}
		if outcome == "fixed" {
			_, err = tx.ExecContext(ctx, `UPDATE code_review_findings SET state = 'open', stale = '' WHERE id = ? AND posted_at IS NULL AND state = 'picked'`, f.ID)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE code_review_findings SET comment = CASE WHEN edited THEN comment ELSE ? END, path = ?, line = ?, old_side = ?, stale = '' WHERE id = ? AND posted_at IS NULL`,
				k.Comment, k.Path, k.Line, k.Old, f.ID)
		}
		return err
	})
}

// openRound lets a PR that was sent be settled again, and its findings that are
// not fixed be sent again: ticked, except where the author disagrees, which is
// the operator's to judge. For a PR that is open already only its findings change.
func (s *Store) openRound(ctx context.Context, c CodeReview, p ReviewPR) error {
	left := 0
	var again []Finding
	for _, f := range c.Findings {
		if f.PR() != p.Ref() || f.State == "dismissed" {
			continue
		}
		if f.Round > 0 && f.PostedAt != "" && f.Outcome != "" && f.Outcome != "fixed" {
			again = append(again, f)
		}
		if f.unsettled() && f.Outcome != "" || p.isNew(f) {
			left++
		}
	}
	verdict := ""
	if p.Own {
		verdict = map[bool]string{true: "agent", false: "skip"}[left > 0]
	}
	return s.reviewWrite(ctx, c.ID, func(tx *sql.Tx) error {
		// tried_at is moved on so that the last round's review on GitHub is never
		// taken for this one's.
		if _, err := tx.ExecContext(ctx, `UPDATE code_review_prs SET post_state = '', post_note = '', post_url = '', posted_at = NULL, summary = '', verdict = ?, tried_at = ?
			WHERE review_id = ? AND repo = ? AND number = ? AND post_state = 'posted'`, verdict, s.at(), c.ID, p.Repo, p.Number); err != nil {
			return err
		}
		for _, f := range again {
			k := f.Checked
			// A line it was given at older commits may be another one now.
			if k.At[p.Ref().String()] != [2]string{p.BaseOID, p.HeadOID} {
				k.Path, k.Line, k.Old = "", 0, false
			}
			state := map[bool]string{true: "open", false: "picked"}[f.Outcome == "disputed"]
			if _, err := tx.ExecContext(ctx, `UPDATE code_review_findings SET posted_at = NULL, state = ?, comment = ?, edited = 0, path = ?, line = ?, old_side = ?, stale = '', updated_at = ? WHERE id = ?`,
				state, k.Comment, k.Path, k.Line, k.Old, s.at(), f.ID); err != nil {
				return err
			}
		}
		return nil
	})
}

// asksAgain is whether a PR's author wants another look since the last round.
func (s *Server) asksAgain(ctx context.Context, p ReviewPR, pr PullRequest) bool {
	me := s.store.GHAccount(ctx)
	return !p.Own && me != "" && pr.WaitingFor(me) && pr.RequestedAt(me) > p.lastRound().SentAt
}

// openRounds opens the next round of each PR with something new to settle.
func (s *Server) openRounds(ctx context.Context, c CodeReview) error {
	for _, p := range c.PRs {
		if p.PostState == "posting" || p.PostState == "unsure" || len(p.Rounds) == 0 {
			continue
		}
		pr, err := s.store.PR(ctx, p.Ref())
		if err == nil && pr.State != "open" {
			continue
		}
		// Without a push, "not fixed" is no news: the author has not got to it.
		answered := slices.ContainsFunc(c.Findings, func(f Finding) bool {
			return f.PR() == p.Ref() && f.PostedAt != "" && f.Round == len(p.Rounds) && f.Outcome != "" && f.Outcome != "not_fixed"
		})
		if p.PostState == "posted" && !answered && p.HeadOID == p.lastRound().HeadOID && !s.asksAgain(ctx, p, pr) {
			continue
		}
		if err := s.store.openRound(ctx, c, p); err != nil {
			return err
		}
	}
	return nil
}

// toCheck are the findings the master owes the operator an answer on: those
// sent and not settled, but not one the operator left out of a later round.
func (s *Server) toCheck(ctx context.Context, c CodeReview) []Finding {
	open, posted := map[PRRef]bool{}, map[PRRef]bool{}
	for _, p := range c.PRs {
		pr, err := s.store.PR(ctx, p.Ref())
		open[p.Ref()] = err != nil || pr.State == "open"
		posted[p.Ref()] = p.PostState == "posted"
	}
	var out []Finding
	for _, f := range c.Findings {
		if f.unsettled() && open[f.PR()] && (f.PostedAt != "" || !posted[f.PR()]) {
			out = append(out, f)
		}
	}
	return out
}

func refsOf(fs []Finding) string {
	var out []string
	for _, f := range fs {
		out = append(out, f.Ref())
	}
	return strings.Join(out, ", ")
}

// sentLines are the findings to check, with the words their author got.
func sentLines(c CodeReview, fs []Finding) string {
	var b strings.Builder
	for _, f := range fs {
		said, at, was := f.Comment, "", f.Outcome
		if p, ok := c.pr(f.PR().String()); ok && f.Round <= len(p.Rounds) {
			r := p.Rounds[f.Round-1]
			at = " at " + shortOID(r.HeadOID)
			for _, x := range r.Findings {
				if x.Ref == f.Ref() {
					said, was = x.Comment, cmp.Or(was, x.Was)
				}
			}
		}
		fmt.Fprintf(&b, "%s [%s] %s (sent%s, on %s)\n   Why: %s\n   The author was told: %s\n", f.Ref(), strings.ReplaceAll(cmp.Or(f.Severity, "the operator's own"), "_", " "), f.Title, at, f.Where(), oneline(f.Why), oneline(said))
		if was != "" {
			fmt.Fprintf(&b, "   When you last checked: %s. %s\n", Finding{Outcome: was}.OutcomeLabel(), oneline(f.Checked.Note))
		}
	}
	return b.String()
}

// saidSince is what the authors answered since the findings were sent: on
// GitHub, or, when they were handed to a task's agent, in its own session.
func (s *Server) saidSince(ctx context.Context, c CodeReview, fs []Finding) []string {
	var out []string
	for _, p := range c.PRs {
		if !slices.ContainsFunc(fs, func(f Finding) bool { return f.PR() == p.Ref() }) {
			continue
		}
		first := ""
		for _, r := range p.Rounds {
			if r.Verdict == "agent" {
				continue
			}
			first = r.SentAt
			break
		}
		if first != "" {
			if text, err := s.prDiscussion(ctx, p.Ref(), onGitHubsClock(first)); err == nil {
				out = append(out, text)
			} else {
				out = append(out, p.Short()+": what was said on GitHub could not be read.")
			}
		}
		if p.lastRound().Verdict == "agent" {
			if text := s.agentSaid(ctx, p); text != "" {
				out = append(out, text)
			}
		}
	}
	return out
}

// agentSaid is what the agent of a PR's task wrote since it was handed the
// findings.
func (s *Server) agentSaid(ctx context.Context, p ReviewPR) string {
	task := s.activeTask(ctx, p.Ref())
	if task.ID == "" {
		return ""
	}
	x, err := s.store.tailSession(ctx, "task", task.ID)
	if err != nil || x.Transcript == "" || (x.ServerID != "" && x.ServerID != s.store.Self) {
		return ""
	}
	ms, err := s.tailMessages(x.Agent, x.Transcript, 30)
	if err != nil {
		return ""
	}
	var b strings.Builder
	for _, m := range ms {
		if m.Role == "assistant" && m.At >= p.lastRound().SentAt {
			b.WriteString("\n" + strings.TrimSpace(m.Text) + "\n")
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return "The agent working on " + p.Short() + ", since it was handed the findings:\n" + b.String()
}

type checkArgs struct {
	Ref       string     `json:"ref"`
	Outcome   string     `json:"outcome"`
	Note      string     `json:"note"`
	Evidence  []Evidence `json:"evidence"`
	Comment   string     `json:"comment"`
	CommentOn *commentOn `json:"comment_on"`
}

func reviewCheckFinding(s *Server, r *http.Request, raw json.RawMessage) (string, error) {
	var in checkArgs
	if err := decodeArgs(raw, &in); err != nil {
		return "", err
	}
	t, c, err := s.turnReview(r)
	if err != nil {
		return "", err
	}
	ctx := r.Context()
	f, ok := c.finding(in.Ref)
	k := Checked{Note: tidy(in.Note, 600), At: c.commits(), When: s.store.at()}
	switch {
	case !ok:
		return "", invalidf("there is no finding %s", in.Ref)
	case f.Round == 0:
		return "", invalidf("%s was never sent, so nobody was asked to fix it; use update_finding", f.Ref())
	case !slices.Contains(findingOutcomes, in.Outcome):
		return "", invalidf("outcome is one of %s", strings.Join(findingOutcomes, ", "))
	case k.Note == "":
		return "", invalidf("say in note what was done about it, or what is left")
	}
	if k.Evidence, err = s.checkEvidence(ctx, t, c, in.Evidence, in.Outcome != "disputed"); err != nil {
		return "", err
	}
	if in.Outcome == "disputed" && !slices.ContainsFunc(k.Evidence, func(e Evidence) bool { return e.Kind == "quote" && e.Checked }) {
		return "", invalidf("disputed needs the author's own words as a quote, copied exactly from what was said")
	}
	if in.Outcome != "fixed" {
		if k.Comment = cleanText(in.Comment, 3000); k.Comment == "" {
			return "", invalidf("%s is not settled, so give the comment the operator could send the author now", f.Ref())
		}
		if in.CommentOn == nil {
			return "", invalidf("say in comment_on where that comment goes; without a path it goes in the summary")
		}
		p, err := s.checkPlace(ctx, c, in.CommentOn)
		if err != nil {
			return "", err
		}
		if p.Ref() != f.PR() {
			return "", invalidf("%s was sent on %s, so what is left to say goes there too", f.Ref(), repoName(f.Repo)+"#"+strconv.Itoa(f.Number))
		}
		k.Path, k.Line, k.Old = in.CommentOn.Path, in.CommentOn.Line, in.CommentOn.Old
	}
	if err := s.store.setOutcome(ctx, f, in.Outcome, k); err != nil {
		return "", err
	}
	// In an answer to the operator, a round that is open takes it right away.
	if p, ok := c.pr(f.PR().String()); ok && t.step == "chat" && p.PostState == "" {
		if c, err = s.store.CodeReview(ctx, c.ID); err == nil {
			err = s.store.openRound(ctx, c, *p)
		}
	}
	return "Recorded: " + f.Ref() + " is " + Finding{Outcome: in.Outcome}.OutcomeLabel() + ".", err
}

// pinCommits keeps the commits a review is about to leave: what was sent points
// into them, and a force-push would let git drop them.
func (s *Server) pinCommits(ctx context.Context, c CodeReview) error {
	for _, p := range c.PRs {
		if p.HeadOID == "" {
			continue
		}
		dir, err := s.reviewRepo(ctx, p.Repo)
		if err != nil {
			return err
		}
		if err := s.gitWrite(ctx, dir, "update-ref", reviewRef(c.ID, p, "was-"+shortOID(p.HeadOID)), p.HeadOID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) setNews(ctx context.Context, id int64, ref PRRef, n ReviewNews) error {
	b, err := json.Marshal(n)
	if err != nil {
		return err
	}
	// Not reviewWrite: a push is not work on the review.
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE code_review_prs SET news = ? WHERE review_id = ? AND repo = ? AND number = ?`, string(b), id, ref.Repo, ref.Number); err != nil {
			return err
		}
		return s.change(ctx, tx, "codereview", "", "")
	})
}

const (
	newsRetry = 10 * time.Minute
	newsLimit = time.Minute
)

// readAt is the commit the master last finished reading; an update that did not
// finish leaves it behind the review's.
func (p ReviewPR) readAt() string { return cmp.Or(p.ReadHead, p.HeadOID) }

// followPRs looks at the PRs of reviews that were read: what was pushed since,
// and whether a review that was sent is the operator's turn again. tried holds
// the pushes that could not be read, so they are not asked for every minute.
func (s *Server) followPRs(ctx context.Context, tried map[string]time.Time) {
	for k, at := range tried {
		if s.store.now().Sub(at) > newsRetry {
			delete(tried, k)
		}
	}
	// Newest first: a PR in two reviews is followed in the later one.
	cs, err := s.store.CodeReviews(ctx, ` AND state != 'closed'`)
	if err != nil {
		return
	}
	seen := map[PRRef]bool{}
	for _, c := range cs {
		why := ""
		for _, p := range c.PRs {
			if seen[p.Ref()] {
				continue
			}
			seen[p.Ref()] = true
			pr, err := s.store.PR(ctx, p.Ref())
			if err != nil || pr.State != "open" || (c.State != "ready" && c.State != "submitted") {
				continue
			}
			moved, counted := p.news(pr)
			key := fmt.Sprint(c.ID, " ", p.Ref(), " ", p.readAt(), " ", pr.HeadOID)
			if _, waits := tried[key]; moved && !counted && !waits {
				tried[key] = s.store.now()
				if n, err := s.newsOf(ctx, c.ID, p); err == nil {
					_ = s.store.setNews(ctx, c.ID, p.Ref(), n)
				}
			}
			if c.State != "submitted" || p.PostState != "posted" {
				continue
			}
			if s.asksAgain(ctx, p, pr) {
				why = fmt.Sprintf("%s asks for your review of %s again.", cmp.Or(pr.Author, "The author"), p.Short())
			} else if p.Own && moved {
				switch s.agentState(ctx, p.Ref()) {
				case "done":
					why = fmt.Sprintf("%s has new commits, and its agent has finished its turn.", p.Short())
				case "":
					why = fmt.Sprintf("%s has new commits.", p.Short())
				}
			}
		}
		if why != "" {
			_, _ = s.store.moveCodeReview(ctx, c.ID, []string{"submitted"}, "ready", why)
		}
	}
}

// agentState is whether the agent of a PR's task is busy or done with its turn;
// empty when none runs.
func (s *Server) agentState(ctx context.Context, ref PRRef) string {
	task := s.activeTask(ctx, ref)
	if task.ID == "" {
		return ""
	}
	ss, err := s.liveSessions(ctx, SessionFilter{TaskID: task.ID})
	if err != nil {
		return "busy"
	}
	state := ""
	for _, x := range ss {
		if x.Role != "task" || x.Unknown {
			continue
		}
		if x.State != "waiting" && x.State != "idle" {
			return "busy"
		}
		state = "done"
	}
	return state
}

func (s *Server) newsOf(ctx context.Context, id int64, p ReviewPR) (ReviewNews, error) {
	ctx, cancel := context.WithTimeout(ctx, newsLimit)
	defer cancel()
	n := ReviewNews{From: p.readAt()}
	dir, err := s.reviewRepo(ctx, p.Repo)
	if err != nil {
		return n, err
	}
	head, base := reviewRef(id, p, "new"), reviewRef(id, p, "newbase")
	for _, spec := range []string{fmt.Sprintf("+refs/pull/%d/head:%s", p.Number, head), "+refs/heads/" + p.BaseRef + ":" + base} {
		if err := s.gitWrite(ctx, dir, "fetch", "--quiet", "--no-tags", "--no-recurse-submodules", "--no-write-fetch-head", s.githubRemote(p.Repo), spec); err != nil {
			return n, err
		}
	}
	read := func(args ...string) (string, error) {
		b, err := gitRead(ctx, dir, nil, args...)
		return strings.TrimSpace(string(b)), err
	}
	if n.Head, err = read("rev-parse", "--verify", head+"^{commit}"); err != nil {
		return n, err
	}
	if from, err := read("merge-base", n.From, n.Head); err != nil || from != n.From {
		n.Rewritten = true
	}
	out, err := read("log", "--no-merges", "--cherry-pick", "--right-only", "--numstat", "--format=commit %H", n.From+"..."+n.Head, "^"+base)
	if err != nil {
		return n, err
	}
	files := map[string]bool{}
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "commit ") {
			n.Commits++
		} else if x := strings.SplitN(l, "\t", 3); len(x) == 3 {
			adds, _ := strconv.Atoi(x[0])
			dels, _ := strconv.Atoi(x[1])
			n.Adds, n.Dels, files[x[2]] = n.Adds+adds, n.Dels+dels, true
		}
	}
	n.Files = len(files)
	return n, nil
}
