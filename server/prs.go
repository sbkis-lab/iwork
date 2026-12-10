package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// A pull request as the last sync saw it. One a task links before any sync
// has seen it has only Repo and Number, and an empty SyncedAt.
type PullRequest struct {
	Repo        string `json:"repo"`
	Number      int    `json:"number"`
	Title       string `json:"title"`
	URL         string `json:"url"`
	Author      string `json:"author"`
	State       string `json:"state"`
	Draft       bool   `json:"draft"`
	HeadRef     string `json:"head_ref"`
	BaseRef     string `json:"base_ref"`
	Checks      string `json:"checks"`
	Review      string `json:"review"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
	MergedAt    string `json:"merged_at"`
	MergeCommit string `json:"merge_commit"`
	SyncedAt    string `json:"synced_at"`
	// Whether it can merge and what is in the way (mergeable, conflicting or
	// unknown; clean, blocked, behind, dirty, unstable, has_hooks, draft or
	// unknown), empty until a sync has asked.
	Mergeable  string `json:"mergeable,omitempty"`
	MergeState string `json:"merge_state,omitempty"`
	// AutoMerge is the method auto-merge will use, empty when it is off.
	AutoMerge     string `json:"auto_merge,omitempty"`
	AutoMergeBy   string `json:"auto_merge_by,omitempty"`
	AutoMergeAt   string `json:"auto_merge_at,omitempty"`
	InQueue       bool   `json:"in_queue,omitempty"`
	QueuePosition int    `json:"queue_position,omitempty"`
	QueueState    string `json:"queue_state,omitempty"`
	QueueAt       string `json:"queue_enqueued_at,omitempty"`
	// QueueRequired is whether its base branch merges through a queue.
	QueueRequired bool   `json:"queue_required,omitempty"`
	MergedBy      string `json:"merged_by,omitempty"`
	HeadOID       string `json:"head_oid,omitempty"`
	// The checks of its last commit that fail or still run.
	FailingChecks []PRCheck `json:"failing_checks,omitempty"`
	// ReleasedIn is the release holding a merged PR; ReleaseKnown says a sync
	// has looked, so an empty ReleasedIn then means not released yet.
	ReleasedIn   string   `json:"released_in,omitempty"`
	ReleaseKnown bool     `json:"release_known,omitempty"`
	Assignees    []string `json:"assignees,omitempty"`
	// Who is asked for review and what each reviewer last did, by login.
	Reviewers []PRReviewer `json:"reviewers,omitempty"`
	// Worked out when read, against the gh account of the machine reading: the
	// database is shared, so whose review is waiting is nothing the sync stores.
	WaitingForYou bool        `json:"waiting_for_you,omitempty"`
	Yours         *PRReviewer `json:"you,omitempty"`
	// Asks are who asked whom, as a sync saw it; not stored.
	Asks []PRAsk `json:"-"`
	// Set on the lists of a task's or a project's PRs.
	TaskID   string `json:"task_id,omitempty"`
	TaskName string `json:"task,omitempty"`
	LinkedBy string `json:"linked_by,omitempty"`
	LinkedAt string `json:"linked_at,omitempty"`
}

// PRAsk is someone asking a login for a review, or assigning it.
type PRAsk struct{ Kind, Login, By, At string }

// ask is the newest one of a kind for login.
func (p PullRequest) ask(kind, login string) PRAsk {
	for _, a := range slices.Backward(p.Asks) {
		if a.Kind == kind && strings.EqualFold(a.Login, login) {
			return a
		}
	}
	return PRAsk{}
}

// PRCheck is a check run or status that fails (State failure) or has not
// finished (pending), with where its details are.
type PRCheck struct {
	Name  string `json:"name"`
	State string `json:"state"`
	URL   string `json:"url,omitempty"`
	// Summary is the check's own verdict line, when it gives one.
	Summary string `json:"summary,omitempty"`
}

// PRRepo is the merge methods a repository allows.
type PRRepo struct {
	Repo      string `json:"repo"`
	Squash    bool   `json:"squash"`
	Merge     bool   `json:"merge"`
	Rebase    bool   `json:"rebase"`
	AutoMerge bool   `json:"auto_merge"`
}

// PRReviewer is a login a PR asks for review, or that has reviewed it, or
// both: GitHub drops a request once its reviewer reviews and adds it again on
// a re-request. State is the reviewer's latest verdict (approved,
// changes_requested, commented or dismissed), empty before any.
type PRReviewer struct {
	Login string `json:"login"`
	// Bot is GitHub's own word for the account: a Bot, not a User.
	Bot         bool   `json:"bot,omitempty"`
	Requested   bool   `json:"requested,omitempty"`
	RequestedAt string `json:"requested_at,omitempty"`
	State       string `json:"state,omitempty"`
	ReviewedAt  string `json:"reviewed_at,omitempty"`
	// Commit is the commit the latest review was given on.
	Commit string `json:"commit,omitempty"`
}

func sortReviewers(rs []PRReviewer) {
	sort.SliceStable(rs, func(i, j int) bool { return strings.ToLower(rs[i].Login) < strings.ToLower(rs[j].Login) })
}

func (p PullRequest) reviewer(login string) (PRReviewer, bool) {
	if login == "" {
		return PRReviewer{}, false
	}
	for _, r := range p.Reviewers {
		if strings.EqualFold(r.Login, login) {
			return r, true
		}
	}
	return PRReviewer{}, false
}

// WaitingFor is whether the PR waits for login's review: open, not a draft,
// and asking login.
// ApprovedNow is whether login's approval stands: given on the PR's newest
// commit, and not asked for again since.
func (p PullRequest) ApprovedNow(login string) bool {
	r, ok := p.reviewer(login)
	return ok && r.State == "approved" && r.Commit != "" && r.Commit == p.HeadOID && !(r.Requested && r.RequestedAt > r.ReviewedAt)
}

func (p PullRequest) WaitingFor(login string) bool {
	r, ok := p.reviewer(login)
	return ok && r.Requested && p.State == "open" && !p.Draft
}

// RequestedAt is when login was last asked; a request older than the sync's
// window into the PR's history counts from the PR's opening.
func (p PullRequest) RequestedAt(login string) string {
	if r, ok := p.reviewer(login); ok && r.RequestedAt != "" {
		return r.RequestedAt
	}
	return p.CreatedAt
}

// same is whether two PRs hold what a sync records, leaving out what is
// worked out on reading.
func (p PullRequest) same(o PullRequest) bool {
	a, b := p, o
	a.Asks, b.Asks = nil, nil
	a.Reviewers, b.Reviewers, a.WaitingForYou, b.WaitingForYou, a.Yours, b.Yours = nil, nil, false, false, nil, nil
	return reflect.DeepEqual(a, b) && slices.Equal(p.Reviewers, o.Reviewers)
}

type PRRef struct {
	Repo   string
	Number int
}

func (r PRRef) String() string { return r.Repo + "#" + strconv.Itoa(r.Number) }

func (p PullRequest) Ref() PRRef { return PRRef{p.Repo, p.Number} }

// Summary is its state in a few words: "open, draft, checks failing, approved".
func (p PullRequest) Summary() string {
	if p.SyncedAt == "" {
		return "not synced yet"
	}
	parts := []string{p.State}
	if p.Draft && p.State == "open" {
		parts = append(parts, "draft")
	}
	if p.State == "open" {
		switch p.Checks {
		case "success":
			parts = append(parts, "checks pass")
		case "failure":
			parts = append(parts, "checks failing")
		case "pending":
			parts = append(parts, "checks running")
		}
		switch p.Review {
		case "approved":
			parts = append(parts, "approved")
		case "changes_requested":
			parts = append(parts, "changes requested")
		case "review_required":
			parts = append(parts, "review required")
		}
		if p.WaitingForYou {
			parts = append(parts, "waiting for your review")
		}
	}
	return strings.Join(parts, ", ")
}

var (
	prURLRe   = regexp.MustCompile(`^https?://github\.com/([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)/pull/([0-9]+)(?:[/?#].*)?$`)
	prRefRe   = regexp.MustCompile(`^([A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)?)#([0-9]+)$`)
	repoOwnRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
)

// parsePRRef reads a PR URL, owner/repo#N or repo#N. The last has no owner;
// ResolvePRRef finds it.
func parsePRRef(s string) (PRRef, bool) {
	s = strings.TrimSpace(s)
	m := prURLRe.FindStringSubmatch(s)
	if m == nil {
		m = prRefRe.FindStringSubmatch(s)
	}
	if m == nil {
		return PRRef{}, false
	}
	n, err := strconv.Atoi(m[2])
	if err != nil || n <= 0 {
		return PRRef{}, false
	}
	return PRRef{Repo: m[1], Number: n}, true
}

func repoName(repo string) string {
	if i := strings.LastIndexByte(repo, '/'); i >= 0 {
		return repo[i+1:]
	}
	return repo
}

// ResolvePRRef reads a PR reference. A repo given without its owner is
// looked up among the PRs and links iwork knows; hint, when not empty, is the
// owner/name the caller found for it (the CLI reads the repo's git remote).
func (s *Store) ResolvePRRef(ctx context.Context, ref, hint string) (PRRef, error) {
	r, ok := parsePRRef(ref)
	if !ok {
		return PRRef{}, invalidf("'%s' is not a pull request (a URL, owner/repo#N or repo#N)", ref)
	}
	repo, err := s.resolveRepo(ctx, r.Repo, hint)
	if err != nil {
		return PRRef{}, err
	}
	r.Repo = repo
	return r, nil
}

func (s *Store) resolveRepo(ctx context.Context, repo, hint string) (string, error) {
	if strings.Contains(repo, "/") {
		return repo, nil
	}
	if repoOwnRe.MatchString(hint) && strings.EqualFold(repoName(hint), repo) {
		return hint, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT repo FROM (
		SELECT repo FROM pull_requests UNION SELECT repo FROM task_prs UNION SELECT gate_repo FROM todos WHERE gate_repo IS NOT NULL)
		WHERE lower(substr(repo, instr(repo, '/') + 1)) = lower(?)`, repo)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var found []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return "", err
		}
		found = append(found, r)
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return "", invalidf("cannot tell whose repo '%s' is; write it as <owner>/%s", repo, repo)
	}
	return "", invalidf("'%s' could be %s; write it with its owner", repo, strings.Join(found, " or "))
}

const prCols = `pr.repo, pr.number, pr.title, pr.url, pr.author, pr.state, pr.draft, pr.head_ref, pr.base_ref, pr.checks, pr.review,
	coalesce(pr.created_at, ''), coalesce(pr.updated_at, ''), coalesce(pr.merged_at, ''), coalesce(pr.merge_commit, ''), pr.synced_at,
	pr.mergeable, pr.merge_state, pr.auto_merge, pr.auto_merge_by, coalesce(pr.auto_merge_at, ''), pr.queue_state, pr.queue_position,
	coalesce(pr.queue_enqueued_at, ''), pr.queue_required, pr.merged_by, pr.head_oid, pr.failing_checks, pr.released_in, pr.assignees`

// prColsLinked is prCols for a PR that may not be synced yet, joined to its link.
const prColsLinked = `coalesce(pr.repo, l.repo), coalesce(pr.number, l.number), coalesce(pr.title, ''), coalesce(pr.url, ''), coalesce(pr.author, ''),
	coalesce(pr.state, ''), coalesce(pr.draft, 0), coalesce(pr.head_ref, ''), coalesce(pr.base_ref, ''), coalesce(pr.checks, 'none'),
	coalesce(pr.review, 'none'), coalesce(pr.created_at, ''), coalesce(pr.updated_at, ''), coalesce(pr.merged_at, ''),
	coalesce(pr.merge_commit, ''), coalesce(pr.synced_at, ''),
	coalesce(pr.mergeable, ''), coalesce(pr.merge_state, ''), coalesce(pr.auto_merge, ''), coalesce(pr.auto_merge_by, ''),
	coalesce(pr.auto_merge_at, ''), coalesce(pr.queue_state, ''), coalesce(pr.queue_position, 0), coalesce(pr.queue_enqueued_at, ''),
	coalesce(pr.queue_required, 0), coalesce(pr.merged_by, ''), coalesce(pr.head_oid, ''), coalesce(pr.failing_checks, '[]'), pr.released_in, coalesce(pr.assignees, '[]')`

func scanPR(row interface{ Scan(...any) error }, extra ...any) (PullRequest, error) {
	var p PullRequest
	var failing, assigned string
	var released sql.NullString
	err := row.Scan(append([]any{&p.Repo, &p.Number, &p.Title, &p.URL, &p.Author, &p.State, &p.Draft, &p.HeadRef, &p.BaseRef,
		&p.Checks, &p.Review, &p.CreatedAt, &p.UpdatedAt, &p.MergedAt, &p.MergeCommit, &p.SyncedAt,
		&p.Mergeable, &p.MergeState, &p.AutoMerge, &p.AutoMergeBy, &p.AutoMergeAt, &p.QueueState, &p.QueuePosition,
		&p.QueueAt, &p.QueueRequired, &p.MergedBy, &p.HeadOID, &failing, &released, &assigned}, extra...)...)
	p.InQueue = p.QueueState != ""
	if failing != "" && failing != "[]" {
		_ = json.Unmarshal([]byte(failing), &p.FailingChecks)
	}
	if assigned != "" && assigned != "[]" {
		_ = json.Unmarshal([]byte(assigned), &p.Assignees)
	}
	p.ReleasedIn, p.ReleaseKnown = released.String, released.Valid
	return p, err
}

func (s *Store) PR(ctx context.Context, r PRRef) (PullRequest, error) {
	p, err := scanPR(s.db.QueryRowContext(ctx, `SELECT `+prCols+` FROM pull_requests pr WHERE pr.repo = ? AND pr.number = ?`, r.Repo, r.Number))
	if errors.Is(err, sql.ErrNoRows) {
		return PullRequest{Repo: r.Repo, Number: r.Number}, ErrNotFound
	}
	if err == nil {
		prs := []PullRequest{p}
		s.fillReviewers(ctx, prs, s.GHAccount(ctx))
		p = prs[0]
	}
	return p, err
}

// GHAccount is the GitHub login gh runs as on this machine, as the last sync
// learned it; empty before any has.
func (s *Store) GHAccount(ctx context.Context) string {
	var a string
	_ = s.db.QueryRowContext(ctx, `SELECT account FROM tool_status WHERE server_id = ? AND tool = 'gh'`, s.Self).Scan(&a)
	return a
}

// ghAccounts are the logins gh runs as on any machine of this database, in
// lower case: the operator's own, whichever machine synced them.
func (s *Store) ghAccounts(ctx context.Context) map[string]bool {
	out := map[string]bool{}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT lower(account) FROM tool_status WHERE tool = 'gh' AND account != ''`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var a string
		if rows.Scan(&a) == nil {
			out[a] = true
		}
	}
	return out
}

type prQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

const reviewersChunk = 300

// loadReviewers reads the reviewers of the given PRs, by lower-case ref.
func loadReviewers(ctx context.Context, q prQueryer, refs []PRRef) (map[string][]PRReviewer, error) {
	out := map[string][]PRReviewer{}
	for len(refs) > 0 {
		chunk := refs[:min(len(refs), reviewersChunk)]
		refs = refs[len(chunk):]
		args := make([]any, 0, 2*len(chunk))
		for _, r := range chunk {
			args = append(args, r.Repo, r.Number)
		}
		rows, err := q.QueryContext(ctx, `SELECT repo, number, login, requested, coalesce(requested_at, ''), coalesce(state, ''), coalesce(reviewed_at, ''), bot, commit_oid
			FROM pr_reviewers WHERE (repo, number) IN (VALUES `+strings.TrimSuffix(strings.Repeat("(?, ?), ", len(chunk)), ", ")+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var r PRRef
			var x PRReviewer
			if err := rows.Scan(&r.Repo, &r.Number, &x.Login, &x.Requested, &x.RequestedAt, &x.State, &x.ReviewedAt, &x.Bot, &x.Commit); err != nil {
				rows.Close()
				return nil, err
			}
			k := strings.ToLower(r.String())
			out[k] = append(out[k], x)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	for _, rs := range out {
		sortReviewers(rs)
	}
	return out, nil
}

// fillReviewers adds each PR's reviewers, and what they mean for login.
func (s *Store) fillReviewers(ctx context.Context, prs []PullRequest, login string) {
	refs := make([]PRRef, len(prs))
	for i, p := range prs {
		refs[i] = p.Ref()
	}
	by, err := loadReviewers(ctx, s.db, refs)
	if err != nil {
		return
	}
	for i := range prs {
		p := &prs[i]
		p.Reviewers = by[strings.ToLower(p.Ref().String())]
		if r, ok := p.reviewer(login); ok {
			p.Yours = &r
			p.WaitingForYou = p.WaitingFor(login)
		}
	}
}

// ReviewRequests are the open PRs waiting for login's review, the one asked
// longest ago first.
func (s *Store) ReviewRequests(ctx context.Context, login string) ([]PullRequest, error) {
	if login == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+prCols+` FROM pull_requests pr JOIN pr_reviewers r ON r.repo = pr.repo AND r.number = pr.number
		WHERE r.login = ? AND r.requested = 1 AND pr.state = 'open' AND pr.draft = 0`, login)
	if err != nil {
		return nil, err
	}
	var out []PullRequest
	for rows.Next() {
		p, err := scanPR(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.fillReviewers(ctx, out, login)
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].RequestedAt(login), out[j].RequestedAt(login)
		if a != b {
			return a < b
		}
		return out[i].Ref().String() < out[j].Ref().String()
	})
	return out, nil
}

type PRFilter struct {
	ProjectID string
	TaskID    string
	// open, closed or merged; empty is every state.
	State string
	Limit int
}

// PRs lists pull requests: every one the syncs have seen, or with a task or
// project, those linked to it (including links no sync has filled in yet),
// newest first.
func (s *Store) PRs(ctx context.Context, f PRFilter) ([]PullRequest, error) {
	var where []string
	var args []any
	linked := f.TaskID != "" || f.ProjectID != ""
	q := `SELECT ` + prCols + ` FROM pull_requests pr`
	if linked {
		q = `SELECT ` + prColsLinked + `, l.task_id, t.name, l.linked_by, l.linked_at
			FROM task_prs l JOIN tasks t ON t.id = l.task_id LEFT JOIN pull_requests pr ON pr.repo = l.repo AND pr.number = l.number`
		where = append(where, "l.unlinked_at IS NULL")
		if f.TaskID != "" {
			where = append(where, "l.task_id = ?")
			args = append(args, f.TaskID)
		}
		if f.ProjectID != "" {
			where = append(where, "t.project_id = ?")
			args = append(args, f.ProjectID)
		}
	}
	if f.State != "" {
		switch f.State {
		case "open", "closed", "merged":
		default:
			return nil, invalidf("state is open, closed or merged")
		}
		where = append(where, "pr.state = ?")
		args = append(args, f.State)
	}
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY coalesce(pr.created_at, '9999') DESC, 1, 2"
	if f.Limit > 0 {
		q += " LIMIT ?"
		args = append(args, f.Limit)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PullRequest
	for rows.Next() {
		var p PullRequest
		var err error
		if linked {
			var task, name, by, at string
			p, err = scanPR(rows, &task, &name, &by, &at)
			p.TaskID, p.TaskName, p.LinkedBy, p.LinkedAt = task, name, by, at
		} else {
			p, err = scanPR(rows)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	s.fillReviewers(ctx, out, s.GHAccount(ctx))
	return out, nil
}

func (s *Store) TaskPRs(ctx context.Context, taskID string) ([]PullRequest, error) {
	return s.PRs(ctx, PRFilter{TaskID: taskID})
}

func (s *Store) ProjectPRs(ctx context.Context, projectID string) ([]PullRequest, error) {
	return s.PRs(ctx, PRFilter{ProjectID: projectID})
}

// UpsertPRs records what a sync saw. Several servers may sync overlapping PRs
// into one database, so a row is replaced whole and the last writer wins; a
// change is announced only when something the panel shows changed.
func (s *Store) UpsertPRs(ctx context.Context, prs []PullRequest) (int, error) {
	changed := 0
	now := s.at()
	me, bots := s.ghAccounts(ctx), s.PRSettings(ctx).botSet()
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var notices []Notice
		for _, p := range prs {
			if p.Repo == "" || p.Number <= 0 {
				continue
			}
			old, err := scanPR(tx.QueryRowContext(ctx, `SELECT `+prCols+` FROM pull_requests pr WHERE pr.repo = ? AND pr.number = ?`, p.Repo, p.Number))
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			p.SyncedAt, old.SyncedAt = "", ""
			// The release a merged PR is in is learned apart from the PR.
			p.ReleasedIn, p.ReleaseKnown = old.ReleasedIn, old.ReleaseKnown
			if err == nil {
				by, rerr := loadReviewers(ctx, tx, []PRRef{p.Ref()})
				if rerr != nil {
					return rerr
				}
				old.Reviewers = by[strings.ToLower(p.Ref().String())]
			}
			notices = append(notices, prNotices(old, err == nil, p, me, bots, s.now())...)
			if err == nil && old.same(p) {
				if _, err := tx.ExecContext(ctx, `UPDATE pull_requests SET synced_at = ? WHERE repo = ? AND number = ?`, now, p.Repo, p.Number); err != nil {
					return err
				}
				continue
			}
			failing, assigned := "[]", "[]"
			if len(p.FailingChecks) > 0 {
				b, _ := json.Marshal(p.FailingChecks)
				failing = string(b)
			}
			if len(p.Assignees) > 0 {
				b, _ := json.Marshal(p.Assignees)
				assigned = string(b)
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO pull_requests(repo, number, title, url, author, state, draft, head_ref, base_ref, checks, review,
				created_at, updated_at, merged_at, merge_commit, synced_at, mergeable, merge_state, auto_merge, auto_merge_by, auto_merge_at,
				queue_state, queue_position, queue_enqueued_at, queue_required, merged_by, head_oid, failing_checks, assignees)
				VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
				ON CONFLICT(repo, number) DO UPDATE SET repo = excluded.repo, title = excluded.title, url = excluded.url, author = excluded.author,
					state = excluded.state, draft = excluded.draft, head_ref = excluded.head_ref, base_ref = excluded.base_ref,
					checks = excluded.checks, review = excluded.review, created_at = excluded.created_at, updated_at = excluded.updated_at,
					merged_at = excluded.merged_at, merge_commit = excluded.merge_commit, synced_at = excluded.synced_at,
					mergeable = excluded.mergeable, merge_state = excluded.merge_state, auto_merge = excluded.auto_merge,
					auto_merge_by = excluded.auto_merge_by, auto_merge_at = excluded.auto_merge_at, queue_state = excluded.queue_state,
					queue_position = excluded.queue_position, queue_enqueued_at = excluded.queue_enqueued_at,
					queue_required = excluded.queue_required, merged_by = excluded.merged_by, head_oid = excluded.head_oid,
					failing_checks = excluded.failing_checks, assignees = excluded.assignees`,
				p.Repo, p.Number, p.Title, p.URL, p.Author, p.State, p.Draft, p.HeadRef, p.BaseRef, p.Checks, p.Review,
				nullable(p.CreatedAt), nullable(p.UpdatedAt), nullable(p.MergedAt), nullable(p.MergeCommit), now,
				p.Mergeable, p.MergeState, p.AutoMerge, p.AutoMergeBy, nullable(p.AutoMergeAt), p.QueueState, p.QueuePosition,
				nullable(p.QueueAt), p.QueueRequired, p.MergedBy, p.HeadOID, failing, assigned)
			if err != nil {
				return fmt.Errorf("%s: %w", p.Ref(), err)
			}
			if err := replaceReviewers(ctx, tx, p); err != nil {
				return fmt.Errorf("%s: %w", p.Ref(), err)
			}
			changed++
		}
		if changed == 0 {
			return nil
		}
		if err := s.addNotices(ctx, tx, notices); err != nil {
			return err
		}
		return s.change(ctx, tx, "pr", "", "")
	})
	return changed, err
}

// SetReleasedIn records that a sync looked for the release holding a merged
// PR: its tag, or empty when there is none yet.
func (s *Store) SetReleasedIn(ctx context.Context, r PRRef, tag string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE pull_requests SET released_in = ? WHERE repo = ? AND number = ? AND released_in IS NOT ?`, tag, r.Repo, r.Number, tag)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return s.tx(ctx, func(tx *sql.Tx) error { return s.change(ctx, tx, "pr", "", "") })
	}
	return nil
}

// UpsertPRRepos records the merge methods the synced repositories allow.
func (s *Store) UpsertPRRepos(ctx context.Context, repos []PRRepo) error {
	now := s.at()
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, r := range repos {
			if _, err := tx.ExecContext(ctx, `INSERT INTO pr_repos(repo, squash_allowed, merge_allowed, rebase_allowed, auto_merge_allowed, synced_at) VALUES(?,?,?,?,?,?)
				ON CONFLICT(repo) DO UPDATE SET squash_allowed = excluded.squash_allowed, merge_allowed = excluded.merge_allowed,
					rebase_allowed = excluded.rebase_allowed, auto_merge_allowed = excluded.auto_merge_allowed, synced_at = excluded.synced_at`,
				r.Repo, r.Squash, r.Merge, r.Rebase, r.AutoMerge, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// PRRepos are the merge methods each repo allows, by lower-case name.
func (s *Store) PRRepos(ctx context.Context) map[string]PRRepo {
	out := map[string]PRRepo{}
	rows, err := s.db.QueryContext(ctx, `SELECT repo, squash_allowed, merge_allowed, rebase_allowed, auto_merge_allowed FROM pr_repos`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var r PRRepo
		if rows.Scan(&r.Repo, &r.Squash, &r.Merge, &r.Rebase, &r.AutoMerge) == nil {
			out[strings.ToLower(r.Repo)] = r
		}
	}
	return out
}

func replaceReviewers(ctx context.Context, tx *sql.Tx, p PullRequest) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM pr_reviewers WHERE repo = ? AND number = ?`, p.Repo, p.Number); err != nil {
		return err
	}
	for _, r := range p.Reviewers {
		if _, err := tx.ExecContext(ctx, `INSERT INTO pr_reviewers(repo, number, login, requested, requested_at, state, reviewed_at, bot, commit_oid) VALUES(?,?,?,?,?,?,?,?,?)`,
			p.Repo, p.Number, r.Login, r.Requested, nullable(r.RequestedAt), nullable(r.State), nullable(r.ReviewedAt), r.Bot, r.Commit); err != nil {
			return err
		}
	}
	return nil
}

// LinkPR links a PR to a task; by is agent, operator or branch. A link by
// hand brings back one that was removed; a link by branch never does.
func (s *Store) LinkPR(ctx context.Context, taskID string, r PRRef, by string) (bool, error) {
	switch by {
	case "agent", "operator", "branch":
	default:
		return false, invalidf("linked_by is agent, operator or branch")
	}
	t, err := s.Task(ctx, taskID)
	if err != nil {
		return false, err
	}
	var added bool
	err = s.tx(ctx, func(tx *sql.Tx) error {
		added, err = s.linkPR(ctx, tx, t, r, by)
		return err
	})
	return added, err
}

func (s *Store) linkPR(ctx context.Context, tx *sql.Tx, t Task, r PRRef, by string) (bool, error) {
	q := `INSERT INTO task_prs(task_id, repo, number, linked_by, linked_at) VALUES(?,?,?,?,?)
		ON CONFLICT(task_id, repo, number) DO UPDATE SET linked_by = excluded.linked_by, linked_at = excluded.linked_at, unlinked_at = NULL
		WHERE task_prs.unlinked_at IS NOT NULL`
	if by == "branch" {
		q = `INSERT INTO task_prs(task_id, repo, number, linked_by, linked_at) VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING`
	}
	res, err := tx.ExecContext(ctx, q, t.ID, r.Repo, r.Number, by, s.at())
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil
	}
	return true, s.change(ctx, tx, "pr", t.ProjectID, t.ID)
}

func (s *Store) UnlinkPR(ctx context.Context, taskID string, r PRRef) error {
	t, err := s.Task(ctx, taskID)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE task_prs SET unlinked_at = ? WHERE task_id = ? AND repo = ? AND number = ? AND unlinked_at IS NULL`,
			s.at(), t.ID, r.Repo, r.Number)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return s.change(ctx, tx, "pr", t.ProjectID, t.ID)
	})
}

// LinkPRsByBranch links live tasks to the PRs opened from one of their
// branches (any the CLI reported or the scan saw), in a repo matched by name
// without its owner. A PR merged or closed before the task existed is an older
// use of the same branch name. A PR is linked by branch to one live task only:
// when several recorded its branch, the one created before the PR, with the
// branch checked out or seen last, and created latest. A PR whose link someone
// removed from one of those tasks is left alone.
func (s *Store) LinkPRsByBranch(ctx context.Context) (int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.id, coalesce(t.project_id, ''), pr.repo, pr.number, l.unlinked_at IS NOT NULL
		FROM task_branches b JOIN tasks t ON t.id = b.task_id AND t.status = 'active'
		JOIN pull_requests pr ON pr.head_ref = b.branch AND lower(substr(pr.repo, instr(pr.repo, '/') + 1)) = b.repo
		LEFT JOIN task_prs l ON l.task_id = t.id AND l.repo = pr.repo AND l.number = pr.number
		WHERE (pr.state = 'open' OR pr.created_at >= t.created_at)
			AND NOT EXISTS (SELECT 1 FROM task_prs x JOIN tasks xt ON xt.id = x.task_id AND xt.status = 'active'
				WHERE x.repo = pr.repo AND x.number = pr.number AND x.unlinked_at IS NULL)
		ORDER BY pr.repo, pr.number, t.created_at <= coalesce(pr.created_at, '') DESC, b.current DESC, b.last_seen DESC, t.created_at DESC, t.id`)
	if err != nil {
		return 0, err
	}
	type link struct {
		task Task
		ref  PRRef
	}
	var best []link
	at := map[string]int{}
	removed := map[string]bool{}
	for rows.Next() {
		var l link
		var unlinked bool
		if err := rows.Scan(&l.task.ID, &l.task.ProjectID, &l.ref.Repo, &l.ref.Number, &unlinked); err != nil {
			rows.Close()
			return 0, err
		}
		key := strings.ToLower(l.ref.String())
		if unlinked {
			removed[key] = true
		}
		if _, seen := at[key]; !seen {
			at[key] = len(best)
			best = append(best, l)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	var todo []link
	for _, l := range best {
		if !removed[strings.ToLower(l.ref.String())] {
			todo = append(todo, l)
		}
	}
	if len(todo) == 0 {
		return 0, nil
	}
	n := 0
	err = s.tx(ctx, func(tx *sql.Tx) error {
		for _, l := range todo {
			added, err := s.linkPR(ctx, tx, l.task, l.ref, "branch")
			if err != nil {
				return err
			}
			if added {
				n++
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

var prURLInTextRe = regexp.MustCompile(`https?://github\.com/([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)/pull/([0-9]+)`)

// linkPRsInText links each PR URL in a shipped entry's text to its task, as an
// agent's link made when the entry was. A link removed by hand stays removed.
func (s *Store) linkPRsInText(ctx context.Context, tx *sql.Tx, taskID, projectID, text, at string) (int, error) {
	n := 0
	for _, m := range prURLInTextRe.FindAllStringSubmatch(text, -1) {
		num, err := strconv.Atoi(m[2])
		if err != nil || num <= 0 {
			continue
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO task_prs(task_id, repo, number, linked_by, linked_at) VALUES(?,?,?,'agent',?) ON CONFLICT DO NOTHING`,
			taskID, m[1], num, at)
		if err != nil {
			return n, err
		}
		if k, _ := res.RowsAffected(); k > 0 {
			n++
		}
	}
	if n > 0 {
		return n, s.change(ctx, tx, "pr", projectID, taskID)
	}
	return 0, nil
}

// LinkLoggedPRs links the PRs named in every task's shipped entries, closed
// tasks' included, for those logged before entries were linked as they were
// written. Running it again links nothing new.
func (s *Store) LinkLoggedPRs(ctx context.Context) (int, error) {
	linked := map[string]bool{}
	rows, err := s.db.QueryContext(ctx, `SELECT task_id, repo, number FROM task_prs`)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var task string
		var r PRRef
		if err := rows.Scan(&task, &r.Repo, &r.Number); err != nil {
			rows.Close()
			return 0, err
		}
		linked[task+" "+strings.ToLower(r.String())] = true
	}
	rows.Close()
	rows, err = s.db.QueryContext(ctx, `SELECT e.task_id, coalesce(t.project_id, ''), e.text, e.at FROM log_entries e JOIN tasks t ON t.id = e.task_id
		WHERE e.kind = 'shipped' AND e.status = 'active' AND e.text LIKE '%github.com/%/pull/%' ORDER BY e.id`)
	if err != nil {
		return 0, err
	}
	type entry struct{ task, project, text, at string }
	var es []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.task, &e.project, &e.text, &e.at); err != nil {
			rows.Close()
			return 0, err
		}
		for _, m := range prURLInTextRe.FindAllStringSubmatch(e.text, -1) {
			if !linked[e.task+" "+strings.ToLower(m[1]+"#"+m[2])] {
				es = append(es, e)
				break
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(es) == 0 {
		return 0, err
	}
	n := 0
	err = s.tx(ctx, func(tx *sql.Tx) error {
		for _, e := range es {
			k, err := s.linkPRsInText(ctx, tx, e.task, e.project, e.text, e.at)
			if err != nil {
				return err
			}
			n += k
		}
		return nil
	})
	return n, err
}

// livePRTasks maps each PR a live task links ("owner/repo#N", lower case)
// to that task.
func (s *Store) livePRTasks(ctx context.Context) map[string]Task {
	out := map[string]Task{}
	rows, err := s.db.QueryContext(ctx, `SELECT l.repo, l.number, t.id, t.name FROM task_prs l JOIN tasks t ON t.id = l.task_id
		WHERE t.status = 'active' AND l.unlinked_at IS NULL ORDER BY l.linked_at`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var r PRRef
		var t Task
		if rows.Scan(&r.Repo, &r.Number, &t.ID, &t.Name) == nil {
			out[strings.ToLower(r.String())] = t
		}
	}
	return out
}

// operatorRepos are the repos the operator works in: where login authored or
// reviewed a PR, or a task linked one, since the given time.
func (s *Store) operatorRepos(ctx context.Context, login string, since time.Time) ([]string, error) {
	at := since.UTC().Format(time.RFC3339)
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT repo FROM (
			SELECT pr.repo FROM pull_requests pr WHERE ? != '' AND coalesce(pr.updated_at, pr.created_at, '') >= ?
				AND (lower(pr.author) = lower(?) OR EXISTS (SELECT 1 FROM pr_reviewers r WHERE r.repo = pr.repo AND r.number = pr.number
					AND lower(r.login) = lower(?) AND r.state IS NOT NULL))
			UNION SELECT repo FROM task_prs WHERE unlinked_at IS NULL AND linked_at >= ?) ORDER BY lower(repo)`, login, at, login, login, at)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// prsToRefresh are the PRs a sync looks up by number because its search may
// not reach them: linked to a live task, or named by the gate of an open
// todo, and not merged or closed already; and those linked to a closed task
// that no sync has seen yet. Those last are dormant: looked up until found,
// but not every round.
func (s *Store) prsToRefresh(ctx context.Context) (refs []PRRef, dormant map[string]bool, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT repo, number, max(live) FROM (
			SELECT l.repo, l.number, 1 AS live FROM task_prs l JOIN tasks t ON t.id = l.task_id WHERE t.status = 'active' AND l.unlinked_at IS NULL
			UNION ALL SELECT gate_repo, gate_number, 1 FROM todos WHERE status = 'open' AND gate_kind IN ('merge', 'deploy') AND gate_opened_at IS NULL
			UNION ALL SELECT p.repo, p.number, 1 FROM code_review_prs p JOIN code_reviews c ON c.id = p.review_id WHERE c.state != 'closed' AND p.number > 0
			UNION ALL SELECT l.repo, l.number, 0 FROM task_prs l WHERE l.unlinked_at IS NULL) x
		WHERE NOT EXISTS (SELECT 1 FROM pull_requests pr WHERE pr.repo = x.repo AND pr.number = x.number
			AND (pr.state = 'closed' OR (pr.state = 'merged' AND pr.merge_commit IS NOT NULL) OR x.live = 0))
		GROUP BY lower(repo), number ORDER BY repo, number`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	dormant = map[string]bool{}
	for rows.Next() {
		var r PRRef
		var live bool
		if err := rows.Scan(&r.Repo, &r.Number, &live); err != nil {
			return nil, nil, err
		}
		refs = append(refs, r)
		if !live {
			dormant[strings.ToLower(r.String())] = true
		}
	}
	return refs, dormant, rows.Err()
}
