package main

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// CodeReview is a review the operator does with iwork (migration 0022).
type CodeReview struct {
	ID       int64
	Title    string
	State    string
	Note     string
	Overview ReviewOverview
	// Template is the one it was read with; empty before its first read.
	Template    ReviewTemplate
	StartedBy   string
	ServerID    string
	CreatedAt   string
	UpdatedAt   string
	ReadyAt     string
	SubmittedAt string
	PRs         []ReviewPR
	Findings    []Finding
	Runs        []ReviewRun
	// Repos are read beside the pull requests; they are not part of the change.
	Repos []ReviewRepo
	// Ended is "merged" or "closed" once none of its pull requests is open:
	// nothing is left to send, so it waits for nobody.
	Ended string
}

// ReviewRepo is a repository a review's agents opened, at one commit of its
// main or, with PR, of that pull request: the clone's folder, and its
// owner/name when it is on GitHub. Base is where a pull request left its base.
type ReviewRepo struct {
	Name, Repo, OID string
	PR              int
	Base            string
}

type ReviewPR struct {
	// Clone is set on a repository beside the pull requests, which has no number.
	Clone string

	Repo                      string
	Number                    int
	Title, Body, Author       string
	Own                       bool
	BaseRef, BaseOID, HeadOID string
	// ReadBase and ReadHead are the commits the master last finished reading.
	ReadBase, ReadHead string
	// TriedAt is when its review was last sent to GitHub.
	TriedAt                                string
	Verdict, Summary                       string
	PostState, PostNote, PostURL, PostedAt string
	// Rounds are the times its review was sent, oldest first.
	Rounds []ReviewRound
	News   ReviewNews
	// Past is set on one put back at older commits to show code as it was.
	Past bool
}

func (p ReviewPR) Ref() PRRef { return PRRef{p.Repo, p.Number} }
func (p ReviewPR) Short() string {
	if p.Number == 0 {
		return p.Name()
	}
	return repoName(p.Repo) + "#" + strconv.Itoa(p.Number)
}
func (p ReviewPR) Name() string { return cmp.Or(p.Clone, repoName(p.Repo)) }

// beside is a pull request read beside the change, not part of it.
func (p ReviewPR) beside() bool { return p.Clone != "" && p.Number != 0 }

// place is how the page names where code is.
func (p ReviewPR) place() string {
	if p.beside() {
		return p.Short()
	}
	return p.Name()
}
func (p ReviewPR) URL() string {
	return "https://github.com/" + p.Repo + "/pull/" + strconv.Itoa(p.Number)
}

// CodeRef points at lines of a file at the commits a review reads.
type CodeRef struct {
	PR    string `json:"pr"`
	Path  string `json:"path"`
	Old   bool   `json:"old,omitempty"`
	Start int    `json:"start_line"`
	End   int    `json:"end_line"`
	// Key are the lines it is about; KeyText is the text of one of them, which
	// is how iwork knows the pointer is right.
	Key     []int  `json:"key_lines,omitempty"`
	KeyText string `json:"key_text,omitempty"`
}

type EvidenceOption struct {
	Title  string   `json:"title"`
	Points []string `json:"points"`
	Better bool     `json:"better,omitempty"`
}

// Evidence is what a finding rests on: code, words someone wrote, a command's
// output as a check reported it, or two ways of building a thing side by side.
type Evidence struct {
	Kind    string   `json:"kind"`
	Label   string   `json:"label,omitempty"`
	Code    *CodeRef `json:"code,omitempty"`
	Text    string   `json:"text,omitempty"`
	Source  string   `json:"source,omitempty"`
	Checked bool     `json:"checked,omitempty"`
	// Gone is code a later push changed, which the page must not draw from
	// the new commit.
	Gone    bool             `json:"gone,omitempty"`
	Options []EvidenceOption `json:"options,omitempty"`
}

type Finding struct {
	ID        int64
	ReviewID  int64
	Num       int
	Source    string
	Area      string
	Severity  string
	Tags      []string
	Title     string
	Why       string
	IfMerged  string
	Relation  string
	Evidence  []Evidence
	Repo      string
	Number    int
	Path      string
	Line      int
	OldSide   bool
	Comment   string
	Edited    bool
	State     string
	Stale     string
	PostedAt  string
	CreatedAt string
	// Round is the sending it last went out with, 0 for one never sent; Outcome
	// is what became of it since.
	Round      int
	EvidenceAt reviewCommits
	Outcome    string
	Checked    Checked
	// DismissReason is why the operator set it aside, when they said.
	DismissReason string
}

// Ref names a finding on the page: F3, or Y1 for one the operator wrote.
func (f Finding) Ref() string {
	if f.Source == "operator" {
		return "Y" + strconv.Itoa(f.Num)
	}
	return "F" + strconv.Itoa(f.Num)
}

func (f Finding) Picked() bool { return f.State == "picked" }
func (f Finding) PR() PRRef    { return PRRef{f.Repo, f.Number} }

// lastFinding is the newest finding's ID: those made later have higher ones.
func (c CodeReview) lastFinding() int64 {
	var last int64
	for _, f := range c.Findings {
		last = max(last, f.ID)
	}
	return last
}

// Where is the line its comment goes on.
func (f Finding) Where() string {
	s := repoName(f.Repo) + "#" + strconv.Itoa(f.Number)
	if f.Path == "" {
		return s + ", in the summary"
	}
	return s + " · " + f.Path + ":" + strconv.Itoa(f.Line)
}

func (f Finding) SeverityLabel() string {
	return map[string]string{"blocking": "blocking", "should_fix": "should fix", "question": "question"}[f.Severity]
}

// findingAreas are in the order a reader needs them: what the change stands on
// before what is built on it.
var (
	findingAreas      = []string{"foundation", "intent", "behaviour", "exposure", "contract", "bug"}
	findingSeverities = []string{"blocking", "should_fix", "question"}
)

type Answer struct {
	Label string `json:"label"`
	Tone  string `json:"tone"`
	Text  string `json:"text"`
}

type Claim struct {
	Text     string   `json:"text"`
	PR       string   `json:"pr"`
	Inferred bool     `json:"inferred,omitempty"`
	Holds    string   `json:"holds"`
	Actual   string   `json:"actual"`
	Findings []string `json:"findings,omitempty"`
	Code     *CodeRef `json:"code,omitempty"`
}

type Unsaid struct {
	Text     string   `json:"text"`
	Findings []string `json:"findings,omitempty"`
}

type TableColumn struct {
	Name     string   `json:"name"`
	Type     string   `json:"type,omitempty"`
	Change   string   `json:"change"`
	Detail   string   `json:"detail,omitempty"`
	Existing string   `json:"existing_rows,omitempty"`
	UsedBy   string   `json:"found_in,omitempty"`
	Findings []string `json:"findings,omitempty"`
}

type TableChange struct {
	Name    string        `json:"name"`
	PR      string        `json:"pr"`
	Status  string        `json:"status"`
	Columns []TableColumn `json:"columns"`
	More    int           `json:"unchanged_columns,omitempty"`
	Code    *CodeRef      `json:"code,omitempty"`
}

type TableLink struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Kind  string `json:"kind"`
	Label string `json:"label,omitempty"`
}

type FlowStep struct {
	PR       string   `json:"pr"`
	Title    string   `json:"title"`
	Detail   string   `json:"detail,omitempty"`
	Status   string   `json:"status"`
	Gate     string   `json:"gate,omitempty"`
	Findings []string `json:"findings,omitempty"`
	Code     *CodeRef `json:"code,omitempty"`
}

type BehaviourChange struct {
	Before   string   `json:"before"`
	After    string   `json:"after"`
	Said     string   `json:"said"`
	Note     string   `json:"note,omitempty"`
	Findings []string `json:"findings,omitempty"`
	Code     *CodeRef `json:"code,omitempty"`
}

// Story is something an actor does or gets, and what the change does to it. Its
// path is the request through the code, drawn as a sequence diagram.
type Story struct {
	Actor    string     `json:"actor"`
	Title    string     `json:"title"`
	Status   string     `json:"status"`
	Before   string     `json:"before,omitempty"`
	After    string     `json:"after,omitempty"`
	Said     string     `json:"said"`
	Path     []PathStep `json:"path,omitempty"`
	Tables   []string   `json:"tables,omitempty"`
	Findings []string   `json:"findings,omitempty"`
	Code     *CodeRef   `json:"code,omitempty"`
}

type PathStep struct {
	From     string   `json:"from"`
	To       string   `json:"to"`
	Action   string   `json:"action"`
	Status   string   `json:"status"`
	Findings []string `json:"findings,omitempty"`
	Code     *CodeRef `json:"code,omitempty"`
}

// RepoEffect is what the change does to a repository outside it.
type RepoEffect struct {
	Repo     string   `json:"repo"`
	Effect   string   `json:"effect"`
	Text     string   `json:"text"`
	Findings []string `json:"findings,omitempty"`
	Code     *CodeRef `json:"code,omitempty"`
}

// ReviewOverview is what the page opens with: what the change is and whether it
// stands on the right ground, before any single finding.
type ReviewOverview struct {
	Title      string            `json:"title,omitempty"`
	Summary    string            `json:"summary,omitempty"`
	New        *Answer           `json:"new_or_changed,omitempty"`
	Foundation *Answer           `json:"foundation,omitempty"`
	Flag       *Answer           `json:"behind_a_flag,omitempty"`
	Intent     *Answer           `json:"does_what_it_says,omitempty"`
	Claims     []Claim           `json:"claims,omitempty"`
	Unsaid     []Unsaid          `json:"not_mentioned,omitempty"`
	Tables     []TableChange     `json:"tables,omitempty"`
	Links      []TableLink       `json:"table_links,omitempty"`
	Flow       []FlowStep        `json:"flow,omitempty"`
	AlsoRuns   []FlowStep        `json:"also_runs,omitempty"`
	Behaviour  []BehaviourChange `json:"behaviour,omitempty"`
	Stories    []Story           `json:"stories,omitempty"`
	Others     []RepoEffect      `json:"other_repos,omitempty"`
}

type ReviewNote struct {
	ID        int64
	Role      string
	Text      string
	State     string
	CreatedAt string
}

// Tokens is what a turn used, the same for both agents: Input is uncached input,
// Cached what was read from the cache, CacheWrite what was written to it, and
// Output includes reasoning.
type Tokens struct {
	Input, Cached, CacheWrite, Output int64
}

func (t Tokens) Total() int64 { return t.Input + t.Cached + t.CacheWrite + t.Output }

// Breakdown spells the counts out for a tooltip, leaving out any that are 0.
func (t Tokens) Breakdown() string {
	var parts []string
	for _, p := range []struct {
		n     int64
		label string
	}{{t.Input, "input"}, {t.Cached, "cached"}, {t.CacheWrite, "cache writes"}, {t.Output, "output"}} {
		if p.n != 0 {
			parts = append(parts, commas(p.n)+" "+p.label)
		}
	}
	return strings.Join(parts, " · ")
}

// commas writes n with thousands separators.
func commas(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if neg {
		s = "-" + s
	}
	return s
}

// tokenCount is a short count for the page: 850, 12.3k, 1.2M.
func tokenCount(n int64) string {
	// tenths rounds half up, so 1,250,000 reads 1.3M.
	short := func(n, unit int64, suffix string) string {
		t := (n*10 + unit/2) / unit
		out := strconv.FormatInt(t/10, 10)
		if t%10 != 0 {
			out += "." + strconv.FormatInt(t%10, 10)
		}
		return out + suffix
	}
	switch {
	case n < 1000:
		return strconv.FormatInt(n, 10)
	case n < 999950: // from here it would round to 1000k
		return short(n, 1000, "k")
	}
	return short(n, 1000000, "M")
}

func (t Tokens) add(o Tokens) Tokens {
	return Tokens{t.Input + o.Input, t.Cached + o.Cached, t.CacheWrite + o.CacheWrite, t.Output + o.Output}
}

// minus is t less o, each kind floored at 0.
func (t Tokens) minus(o Tokens) Tokens {
	return Tokens{max(t.Input-o.Input, 0), max(t.Cached-o.Cached, 0), max(t.CacheWrite-o.CacheWrite, 0), max(t.Output-o.Output, 0)}
}

type ReviewRun struct {
	ID                                        int64
	Role, Step, Agent, Model, Effort, Session string
	State, Note                               string
	Cost                                      float64
	Tokens                                    Tokens
	StartedAt, FinishedAt                     string
}

// Ran is what a turn ran on, in one line: Claude · Opus 5.5 · high.
func (r ReviewRun) Ran() string {
	agent := map[string]string{"claude": "Claude", "codex": "Codex"}[r.Agent]
	parts := []string{cmp.Or(agent, r.Agent, "Unknown agent"), modelLabel(r.Model, "its default model")}
	if r.Effort != "" {
		parts = append(parts, r.Effort)
	}
	return strings.Join(parts, " · ")
}

// Reviewer is one of a review's agents and what it ran on, newest last: a
// session is kept to the end, so there is more than one only when it was lost.
type Reviewer struct {
	Role, Who string
	Ran       []string
	Cost      float64
	Tokens    Tokens
}

func (r Reviewer) Now() string { return r.Ran[len(r.Ran)-1] }

// Reviewers are the agents that read this review, whatever the templates say
// now: the master first, the others in the order they started.
func (c CodeReview) Reviewers() []Reviewer {
	roles := []string{"master"}
	for _, m := range c.Template.Members {
		roles = append(roles, m.Key)
	}
	for _, r := range c.Runs {
		if !slices.Contains(roles, r.Role) {
			roles = append(roles, r.Role)
		}
	}
	var out []Reviewer
	for _, role := range roles {
		v := Reviewer{Role: role}
		for _, r := range c.Runs {
			if r.Role != role {
				continue
			}
			v.Who, v.Cost = roleName(role), v.Cost+r.Cost
			v.Tokens = v.Tokens.add(r.Tokens)
			if ran := r.Ran(); len(v.Ran) == 0 || v.Now() != ran {
				v.Ran = append(v.Ran, ran)
			}
		}
		if len(v.Ran) > 0 {
			out = append(out, v)
		}
	}
	return out
}

func (c CodeReview) pr(ref string) (*ReviewPR, bool) {
	ref = strings.ToLower(strings.TrimSpace(ref))
	for i := range c.PRs {
		p := &c.PRs[i]
		if ref == strings.ToLower(p.Short()) || ref == strings.ToLower(p.Ref().String()) {
			return p, true
		}
	}
	// With one PR per repository, the repository's name is enough.
	var found *ReviewPR
	for i := range c.PRs {
		if p := &c.PRs[i]; ref == strings.ToLower(p.Name()) || ref == strings.ToLower(p.Repo) {
			if found != nil {
				return nil, false
			}
			found = p
		}
	}
	return found, found != nil
}

// sources are everything a pointer may point into: the pull requests, and each
// repository beside them as one with no number that changes nothing.
func (c CodeReview) sources() []ReviewPR {
	out := slices.Clone(c.PRs)
	for _, r := range c.Repos {
		out = append(out, ReviewPR{Clone: r.Name, Repo: r.Repo, Number: r.PR, BaseOID: cmp.Or(r.Base, r.OID), HeadOID: r.OID})
	}
	return out
}

func (c CodeReview) source(ref string) (*ReviewPR, bool) {
	if p, ok := c.pr(ref); ok {
		return p, true
	}
	ref = strings.TrimSpace(ref)
	for _, p := range c.sources()[len(c.PRs):] {
		named := strings.EqualFold(ref, p.Name()) || ref != "" && strings.EqualFold(ref, p.Repo)
		if p.Number != 0 {
			named = strings.EqualFold(ref, p.Short()) || strings.EqualFold(ref, p.Ref().String()) || strings.EqualFold(ref, p.Name()+"#"+strconv.Itoa(p.Number))
		}
		if named {
			return &p, true
		}
	}
	return nil, false
}

func (c CodeReview) prNames() string {
	var out []string
	for _, p := range c.PRs {
		out = append(out, p.Short())
	}
	return strings.Join(out, ", ")
}

func (c CodeReview) finding(ref string) (Finding, bool) {
	for _, f := range c.Findings {
		if strings.EqualFold(f.Ref(), strings.TrimSpace(ref)) {
			return f, true
		}
	}
	return Finding{}, false
}

// Busy is a review whose agents are still on their first read.
func (c CodeReview) Busy() bool {
	return c.State == "queued" || c.State == "preparing" || c.State == "reading" || c.State == "checking"
}

func (c CodeReview) Cost() float64 {
	var sum float64
	for _, r := range c.Runs {
		sum += r.Cost
	}
	return sum
}

func (c CodeReview) Tokens() Tokens {
	var sum Tokens
	for _, r := range c.Runs {
		sum = sum.add(r.Tokens)
	}
	return sum
}

// StateClass is the state the badge is coloured by.
// past is a review the list shows under its past ones.
func (c CodeReview) past() bool {
	return c.State == "submitted" || c.State == "closed" || c.StateClass() == "ended"
}

func (c CodeReview) StateClass() string {
	if c.Ended != "" && (c.State == "ready" || c.State == "failed") {
		return "ended"
	}
	return c.State
}

func (c CodeReview) StateLabel() string {
	if c.Ended != "" && (c.State == "ready" || c.State == "failed") {
		if c.Ended == "approved" {
			return "approved on GitHub"
		}
		if len(c.PRs) > 1 {
			return "PRs " + c.Ended
		}
		return "PR " + c.Ended
	}
	return map[string]string{"queued": "waiting to start", "preparing": "fetching the code", "reading": "agents are reading", "checking": "checking the findings",
		"ready": "ready for you", "failed": "stopped", "submitted": "submitted", "closed": "closed"}[c.State]
}

const codeReviewCols = `id, title, state, note, overview, template, started_by, server_id, created_at, updated_at, coalesce(ready_at, ''), coalesce(submitted_at, '')`

func scanCodeReview(row interface{ Scan(...any) error }) (CodeReview, error) {
	var c CodeReview
	var overview, tmpl string
	err := row.Scan(&c.ID, &c.Title, &c.State, &c.Note, &overview, &tmpl, &c.StartedBy, &c.ServerID, &c.CreatedAt, &c.UpdatedAt, &c.ReadyAt, &c.SubmittedAt)
	if err == nil {
		_ = json.Unmarshal([]byte(overview), &c.Overview)
		if tmpl != "" {
			_ = json.Unmarshal([]byte(tmpl), &c.Template)
		}
	}
	return c, err
}

// CreateCodeReview starts a review's record. A PR already in a review that is
// still open is not put in a second one: that one is returned.
func (s *Store) CreateCodeReview(ctx context.Context, refs []PRRef, title, by string) (id int64, existed bool, err error) {
	if len(refs) == 0 {
		return 0, false, invalidf("choose at least one pull request")
	}
	if len(refs) > 12 {
		return 0, false, invalidf("a review covers at most 12 pull requests")
	}
	account := s.ghAccounts(ctx)
	type row struct {
		ref PRRef
		pr  PullRequest
	}
	var rows []row
	for _, r := range refs {
		p, err := s.PR(ctx, r)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return 0, false, err
		}
		rows = append(rows, row{r, p})
	}
	now := s.at()
	err = s.tx(ctx, func(tx *sql.Tx) error {
		in := func(where string) (map[int64]int, error) {
			found := map[int64]int{}
			for _, r := range rows {
				var other int64
				e := tx.QueryRowContext(ctx, `SELECT c.id FROM code_reviews c JOIN code_review_prs p ON p.review_id = c.id
					WHERE p.repo = ? COLLATE NOCASE AND p.number = ? AND c.server_id = ? AND c.state `+where+` ORDER BY c.id DESC LIMIT 1`, r.ref.Repo, r.ref.Number, s.Self).Scan(&other)
				if e == nil {
					found[other]++
				} else if !errors.Is(e, sql.ErrNoRows) {
					return nil, e
				}
			}
			return found, nil
		}
		open, e := in("NOT IN ('submitted', 'closed')")
		if e != nil {
			return e
		}
		sent, e := in("= 'submitted'")
		if e != nil {
			return e
		}
		for other, n := range open {
			if n == len(rows) {
				id, existed = other, true
				return nil
			}
			return conflictf("one of these pull requests is already in review %d; close that review first to review them together", other)
		}
		// One that was sent goes on there: it knows what was said.
		for other, n := range sent {
			if n == len(rows) {
				id, existed = other, true
				return nil
			}
		}
		res, e := tx.ExecContext(ctx, `INSERT INTO code_reviews(title, state, started_by, server_id, created_at, updated_at) VALUES(?, 'queued', ?, ?, ?, ?)`, title, by, s.Self, now, now)
		if e != nil {
			return e
		}
		id, _ = res.LastInsertId()
		for i, r := range rows {
			if _, e := tx.ExecContext(ctx, `INSERT INTO code_review_prs(review_id, position, repo, number, title, author, own, base_ref) VALUES(?,?,?,?,?,?,?,?)`,
				id, i, r.ref.Repo, r.ref.Number, r.pr.Title, r.pr.Author, account[strings.ToLower(r.pr.Author)], r.pr.BaseRef); e != nil {
				return e
			}
		}
		return s.change(ctx, tx, "codereview", "", "")
	})
	return id, existed, err
}

func (s *Store) CodeReview(ctx context.Context, id int64) (CodeReview, error) {
	c, err := scanCodeReview(s.db.QueryRowContext(ctx, `SELECT `+codeReviewCols+` FROM code_reviews WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	if err != nil {
		return c, err
	}
	if c.PRs, err = s.reviewPRs(ctx, id); err != nil {
		return c, err
	}
	if c.Findings, err = s.reviewFindings(ctx, id); err != nil {
		return c, err
	}
	if c.Runs, err = s.reviewRuns(ctx, id); err != nil {
		return c, err
	}
	c.Ended = s.reviewEnded(ctx, c.PRs)
	c.Repos, err = s.reviewRepos(ctx, id)
	return c, err
}

func (s *Store) reviewRepos(ctx context.Context, id int64) ([]ReviewRepo, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, repo, oid, pr, base_oid FROM code_review_repos WHERE review_id = ? ORDER BY opened_at, name, pr`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReviewRepo
	for rows.Next() {
		var r ReviewRepo
		if err := rows.Scan(&r.Name, &r.Repo, &r.OID, &r.PR, &r.Base); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) addReviewRepo(ctx context.Context, id int64, r ReviewRepo) error {
	return s.reviewWrite(ctx, id, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO code_review_repos(review_id, name, repo, oid, pr, base_oid, opened_at) VALUES(?,?,?,?,?,?,?)`, id, r.Name, r.Repo, r.OID, r.PR, r.Base, s.at())
		return err
	})
}

func (s *Store) reviewPRs(ctx context.Context, id int64) ([]ReviewPR, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT repo, number, title, body, author, own, base_ref, base_oid, head_oid, read_base, read_head, verdict, summary, post_state, post_note, post_url, tried_at, coalesce(posted_at, ''), news
		FROM code_review_prs WHERE review_id = ? ORDER BY position`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReviewPR
	for rows.Next() {
		var p ReviewPR
		var news string
		if err := rows.Scan(&p.Repo, &p.Number, &p.Title, &p.Body, &p.Author, &p.Own, &p.BaseRef, &p.BaseOID, &p.HeadOID, &p.ReadBase, &p.ReadHead, &p.Verdict, &p.Summary, &p.PostState, &p.PostNote, &p.PostURL, &p.TriedAt, &p.PostedAt, &news); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(news), &p.News)
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// There is one connection: the rows above let go of it first.
	rows.Close()
	rounds, err := s.reviewRounds(ctx, id)
	for _, r := range rounds {
		for i := range out {
			if out[i].Ref() == (PRRef{r.Repo, r.Number}) {
				out[i].Rounds = append(out[i].Rounds, r)
			}
		}
	}
	return out, err
}

// reviewFindings are in the order the page shows them; withdrawn ones are gone.
func (s *Store) reviewFindings(ctx context.Context, id int64) ([]Finding, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, review_id, num, source, area, severity, tags, title, why, if_merged, relation, evidence, repo, number, path, line, old_side, comment, edited, state, stale,
		coalesce(posted_at, ''), created_at, round, evidence_at, outcome, checked, dismiss_reason FROM code_review_findings WHERE review_id = ? AND state != 'withdrawn'`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Finding
	for rows.Next() {
		var f Finding
		var tags, evidence, evidenceAt, checked string
		if err := rows.Scan(&f.ID, &f.ReviewID, &f.Num, &f.Source, &f.Area, &f.Severity, &tags, &f.Title, &f.Why, &f.IfMerged, &f.Relation, &evidence, &f.Repo, &f.Number, &f.Path, &f.Line, &f.OldSide,
			&f.Comment, &f.Edited, &f.State, &f.Stale, &f.PostedAt, &f.CreatedAt, &f.Round, &evidenceAt, &f.Outcome, &checked, &f.DismissReason); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(tags), &f.Tags)
		_ = json.Unmarshal([]byte(evidence), &f.Evidence)
		_ = json.Unmarshal([]byte(evidenceAt), &f.EvidenceAt)
		_ = json.Unmarshal([]byte(checked), &f.Checked)
		out = append(out, f)
	}
	sort.SliceStable(out, func(i, j int) bool { return findingLess(out[i], out[j]) })
	return out, rows.Err()
}

func findingLess(a, b Finding) bool {
	rank := func(f Finding) int {
		if f.Source == "operator" {
			return len(findingAreas)
		}
		return slices.Index(findingAreas, f.Area)
	}
	return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(slices.Index(findingSeverities, a.Severity), slices.Index(findingSeverities, b.Severity)), cmp.Compare(a.ID, b.ID)) < 0
}

func (s *Store) reviewRuns(ctx context.Context, id int64) ([]ReviewRun, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, role, step, agent, model, effort, session, state, note, cost_usd, input_tokens, cached_tokens, cache_write_tokens, output_tokens, started_at, coalesce(finished_at, '') FROM code_review_runs WHERE review_id = ? ORDER BY id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReviewRun
	for rows.Next() {
		var r ReviewRun
		if err := rows.Scan(&r.ID, &r.Role, &r.Step, &r.Agent, &r.Model, &r.Effort, &r.Session, &r.State, &r.Note, &r.Cost, &r.Tokens.Input, &r.Tokens.Cached, &r.Tokens.CacheWrite, &r.Tokens.Output, &r.StartedAt, &r.FinishedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) ReviewNotes(ctx context.Context, id int64) ([]ReviewNote, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, role, text, state, created_at FROM code_review_notes WHERE review_id = ? ORDER BY id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReviewNote
	for rows.Next() {
		var n ReviewNote
		if err := rows.Scan(&n.ID, &n.Role, &n.Text, &n.State, &n.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// CodeReviews lists this machine's reviews, newest first, with their PRs only.
func (s *Store) CodeReviews(ctx context.Context, where string, args ...any) ([]CodeReview, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+codeReviewCols+` FROM code_reviews WHERE server_id = ?`+where+` ORDER BY id DESC LIMIT 200`, append([]any{s.Self}, args...)...)
	if err != nil {
		return nil, err
	}
	var out []CodeReview
	for rows.Next() {
		c, err := scanCodeReview(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].PRs, err = s.reviewPRs(ctx, out[i].ID); err != nil {
			return nil, err
		}
		out[i].Ended = s.reviewEnded(ctx, out[i].PRs)
	}
	return out, nil
}

// reviewEnded is what settled a review's pull requests without it: "merged"
// or "closed" when none is open, "approved" when you approved each open one
// on GitHub at its newest commit and were not asked again; empty while one
// still waits on you.
func (s *Store) reviewEnded(ctx context.Context, prs []ReviewPR) string {
	me := s.ghAccounts(ctx)
	var open, approved, merged int
	for _, p := range prs {
		pr, err := s.PR(ctx, p.Ref())
		if err != nil || pr.State == "open" {
			open++
			for login := range me {
				if err == nil && pr.ApprovedNow(login) {
					approved++
					break
				}
			}
		} else if pr.State == "merged" {
			merged++
		}
	}
	switch {
	case len(prs) == 0 || open > approved:
		return ""
	case approved > 0:
		return "approved"
	case merged > 0:
		return "merged"
	}
	return "closed"
}

// reviewWrite runs one or more writes to a review as one change.
func (s *Store) reviewWrite(ctx context.Context, id int64, fn func(tx *sql.Tx) error) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE code_reviews SET updated_at = ? WHERE id = ?`, s.at(), id); err != nil {
			return err
		}
		return s.change(ctx, tx, "codereview", "", "")
	})
}

// moveCodeReview changes a review's state if it is in one of from; false when
// something else moved it first.
func (s *Store) moveCodeReview(ctx context.Context, id int64, from []string, to, note string) (bool, error) {
	moved := false
	err := s.reviewWrite(ctx, id, func(tx *sql.Tx) error {
		args := []any{to, note, to, s.at(), to, s.at(), id}
		for _, f := range from {
			args = append(args, f)
		}
		res, err := tx.ExecContext(ctx, `UPDATE code_reviews SET state = ?, note = ?, ready_at = CASE WHEN ? = 'ready' THEN ? ELSE ready_at END,
			closed_at = CASE WHEN ? = 'closed' THEN ? ELSE NULL END WHERE id = ? AND state IN (?`+strings.Repeat(",?", len(from)-1)+`)`, args...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		moved = n > 0
		return err
	})
	return moved, err
}

// moveReview puts a review at new commits together with where its findings and
// overview point in them, so nothing ever points into code it was not checked
// against. On the first read there are no findings yet.
func (s *Store) moveReview(ctx context.Context, id int64, prs []ReviewPR, findings []Finding, o *ReviewOverview) error {
	return s.reviewWrite(ctx, id, func(tx *sql.Tx) error {
		for _, p := range prs {
			if _, err := tx.ExecContext(ctx, `UPDATE code_review_prs SET title = ?, body = ?, author = ?, own = ?, base_ref = ?, base_oid = ?, head_oid = ?,
				verdict = CASE WHEN verdict = '' AND ? THEN 'agent' ELSE verdict END WHERE review_id = ? AND repo = ? AND number = ?`,
				p.Title, p.Body, p.Author, p.Own, p.BaseRef, p.BaseOID, p.HeadOID, p.Own, id, p.Repo, p.Number); err != nil {
				return err
			}
		}
		for _, f := range findings {
			evidence, _ := json.Marshal(f.Evidence)
			if _, err := tx.ExecContext(ctx, `UPDATE code_review_findings SET evidence = ?, path = ?, line = ?, old_side = ?, stale = ?, updated_at = ? WHERE id = ? AND posted_at IS NULL`,
				string(evidence), f.Path, f.Line, f.OldSide, f.Stale, s.at(), f.ID); err != nil {
				return err
			}
		}
		if o == nil {
			return nil
		}
		b, err := json.Marshal(*o)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE code_reviews SET overview = ? WHERE id = ?`, string(b), id)
		return err
	})
}

// markRead records that the master has read the commits the review is at.
func (s *Store) markRead(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE code_review_prs SET read_base = base_oid, read_head = head_oid WHERE review_id = ?`, id)
	return err
}

// notSending is the part of a write to a finding that keeps it as it was while
// its review is on its way to GitHub: what is sent is what the page showed.
const notSending = ` AND posted_at IS NULL AND NOT EXISTS (SELECT 1 FROM code_review_prs p WHERE p.review_id = code_review_findings.review_id AND p.repo = code_review_findings.repo
	AND p.number = code_review_findings.number AND p.post_state = 'posting')`

var errSent = conflictf("its review has been sent, or is being sent")

// PutFinding adds a finding, or with an ID replaces what an agent may change of
// one. What the operator decided about it stays, and so does a comment they
// edited; but one they ticked is unticked when its words or its line change,
// unless asked says they asked for that.
func (s *Store) PutFinding(ctx context.Context, f Finding, asked bool) (Finding, error) {
	tags, _ := json.Marshal(f.Tags)
	evidence, _ := json.Marshal(f.Evidence)
	now := s.at()
	err := s.reviewWrite(ctx, f.ReviewID, func(tx *sql.Tx) error {
		if f.ID != 0 {
			res, err := tx.ExecContext(ctx, `UPDATE code_review_findings SET area = ?, severity = ?, tags = ?, title = ?, why = ?, if_merged = ?, relation = ?, evidence = ?, evidence_at = ?,
				state = CASE WHEN state = 'picked' AND NOT ? AND (path != ? OR line != ? OR (NOT edited AND comment != ?)) THEN 'open' ELSE state END,
				repo = ?, number = ?, path = ?, line = ?, old_side = ?, comment = CASE WHEN edited THEN comment ELSE ? END, stale = '', updated_at = ? WHERE id = ? AND review_id = ?`+notSending,
				f.Area, f.Severity, string(tags), f.Title, f.Why, f.IfMerged, f.Relation, string(evidence), f.EvidenceAt.String(), asked, f.Path, f.Line, f.Comment,
				f.Repo, f.Number, f.Path, f.Line, f.OldSide, f.Comment, now, f.ID, f.ReviewID)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return errSent
			}
			return nil
		}
		// Withdrawn numbers are not used again: a conversation may still name them.
		if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(num), 0) + 1 FROM code_review_findings WHERE review_id = ? AND (source = 'operator') = ? AND num < 100000`, f.ReviewID, f.Source == "operator").Scan(&f.Num); err != nil {
			return err
		}
		f.State = cmp.Or(f.State, "open")
		res, err := tx.ExecContext(ctx, `INSERT INTO code_review_findings(review_id, num, source, area, severity, tags, title, why, if_merged, relation, evidence, repo, number, path, line, old_side, comment, state, created_at, updated_at)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, f.ReviewID, f.Num, f.Source, f.Area, f.Severity, string(tags), f.Title, f.Why, f.IfMerged, f.Relation, string(evidence), f.Repo, f.Number, f.Path, f.Line,
			f.OldSide, f.Comment, f.State, now, now)
		if err != nil {
			return err
		}
		f.ID, err = res.LastInsertId()
		return err
	})
	return f, err
}

// settleFinding is the operator's (or, withdrawing, an agent's) say on one.
func (s *Store) settleFinding(ctx context.Context, reviewID, id int64, state string) error {
	return s.settleFindingWhy(ctx, reviewID, id, state, "")
}

var dismissReasons = []string{"wrong", "intentional", "low-value", "duplicate"}

// settleFindingWhy keeps why a finding was set aside; any other state clears it.
func (s *Store) settleFindingWhy(ctx context.Context, reviewID, id int64, state, reason string) error {
	if state != "dismissed" || !slices.Contains(dismissReasons, reason) {
		reason = ""
	}
	return s.reviewWrite(ctx, reviewID, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE code_review_findings SET state = ?, stale = CASE WHEN ? = 'picked' THEN '' ELSE stale END, dismiss_reason = ?, updated_at = ? WHERE id = ? AND review_id = ?`+notSending, state, state, reason, s.at(), id, reviewID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return errSent
		}
		return nil
	})
}

// pickOpen ticks those of the findings that are still open, so one the operator
// set aside meanwhile stays as they left it.
func (s *Store) pickOpen(ctx context.Context, reviewID int64, ids []int64) error {
	return s.reviewWrite(ctx, reviewID, func(tx *sql.Tx) error {
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `UPDATE code_review_findings SET state = 'picked', updated_at = ? WHERE id = ? AND review_id = ? AND state = 'open'`+notSending, s.at(), id, reviewID); err != nil {
				return err
			}
		}
		return nil
	})
}

// EditComment keeps the operator's wording; no refresh is sent, since the page
// it was typed on already shows it.
func (s *Store) EditComment(ctx context.Context, reviewID, id int64, text string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE code_review_findings SET comment = ?, edited = 1, updated_at = ? WHERE id = ? AND review_id = ?`+notSending, text, s.at(), id, reviewID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errSent
	}
	return nil
}

var findingRefRe = regexp.MustCompile(`\bF(\d+)\b`)

// renumberFindings gives the findings their numbers in the order they are shown
// and rewrites every mention of them. It runs once, before the operator first
// sees the review as ready; after that a number never changes. It returns what
// each ref became; one that was withdrawn became nothing.
func (s *Store) renumberFindings(ctx context.Context, id int64) (map[string]string, error) {
	c, err := s.CodeReview(ctx, id)
	if err != nil {
		return nil, err
	}
	refs := map[string]string{}
	gone, err := s.withdrawnRefs(ctx, id)
	if err != nil {
		return nil, err
	}
	for _, r := range gone {
		refs[r] = ""
	}
	n := 0
	for _, f := range c.Findings {
		if f.Source != "operator" {
			n++
			refs[f.Ref()] = "F" + strconv.Itoa(n)
		}
	}
	o := c.Overview
	o.rewriteRefs(refs)
	overview, err := json.Marshal(o)
	if err != nil {
		return nil, err
	}
	return refs, s.reviewWrite(ctx, id, func(tx *sql.Tx) error {
		// Out of the way first: the numbers are unique within a review.
		if _, err := tx.ExecContext(ctx, `UPDATE code_review_findings SET num = num + 100000 WHERE review_id = ? AND source != 'operator'`, id); err != nil {
			return err
		}
		for _, f := range c.Findings {
			if f.Source == "operator" {
				continue
			}
			num, _ := strconv.Atoi(strings.TrimPrefix(refs[f.Ref()], "F"))
			if _, err := tx.ExecContext(ctx, `UPDATE code_review_findings SET num = ?, why = ?, if_merged = ?, relation = ? WHERE id = ?`,
				num, rewriteRefs(f.Why, refs), rewriteRefs(f.IfMerged, refs), rewriteRefs(f.Relation, refs), f.ID); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `UPDATE code_reviews SET overview = ? WHERE id = ?`, string(overview), id)
		return err
	})
}

func (s *Store) withdrawnRefs(ctx context.Context, id int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT num FROM code_review_findings WHERE review_id = ? AND source != 'operator' AND state = 'withdrawn'`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, "F"+strconv.Itoa(n))
	}
	return out, rows.Err()
}

func rewriteRefs(text string, refs map[string]string) string {
	return findingRefRe.ReplaceAllStringFunc(text, func(m string) string {
		to, ok := refs[m]
		switch {
		case !ok:
			return m
		case to == "":
			return "a dropped finding"
		}
		return to
	})
}

func (o *ReviewOverview) rewriteRefs(refs map[string]string) {
	text := func(ps ...*string) {
		for _, p := range ps {
			*p = rewriteRefs(*p, refs)
		}
	}
	list := func(l *[]string) {
		var out []string
		for _, r := range *l {
			if to, ok := refs[r]; ok && to != "" {
				out = append(out, to)
			} else if !ok {
				out = append(out, r)
			}
		}
		*l = out
	}
	text(&o.Summary)
	for _, a := range []*Answer{o.New, o.Foundation, o.Flag, o.Intent} {
		if a != nil {
			text(&a.Text)
		}
	}
	for i := range o.Claims {
		text(&o.Claims[i].Actual)
		list(&o.Claims[i].Findings)
	}
	for i := range o.Unsaid {
		text(&o.Unsaid[i].Text)
		list(&o.Unsaid[i].Findings)
	}
	for i := range o.Tables {
		for j := range o.Tables[i].Columns {
			k := &o.Tables[i].Columns[j]
			text(&k.Detail, &k.Existing, &k.UsedBy)
			list(&k.Findings)
		}
	}
	for _, steps := range [][]FlowStep{o.Flow, o.AlsoRuns} {
		for i := range steps {
			text(&steps[i].Detail)
			list(&steps[i].Findings)
		}
	}
	for i := range o.Behaviour {
		text(&o.Behaviour[i].Before, &o.Behaviour[i].After, &o.Behaviour[i].Note)
		list(&o.Behaviour[i].Findings)
	}
	for i := range o.Stories {
		x := &o.Stories[i]
		text(&x.Before, &x.After)
		list(&x.Findings)
		for j := range x.Path {
			text(&x.Path[j].Action)
			list(&x.Path[j].Findings)
		}
	}
	for i := range o.Others {
		text(&o.Others[i].Text)
		list(&o.Others[i].Findings)
	}
}

func (s *Store) SetOverview(ctx context.Context, id int64, o ReviewOverview) error {
	b, err := json.Marshal(o)
	if err != nil {
		return err
	}
	return s.reviewWrite(ctx, id, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE code_reviews SET overview = ?, title = CASE WHEN ? != '' THEN ? ELSE title END WHERE id = ?`, string(b), o.Title, o.Title, id)
		return err
	})
}

func (s *Store) setReviewTitle(ctx context.Context, id int64, title string) error {
	return s.reviewWrite(ctx, id, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE code_reviews SET title = ? WHERE id = ? AND ? != ''`, title, id, title)
		return err
	})
}

func (s *Store) AddReviewNote(ctx context.Context, id int64, role, text, state string) (int64, error) {
	var note int64
	err := s.reviewWrite(ctx, id, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO code_review_notes(review_id, role, text, state, created_at) VALUES(?,?,?,?,?)`, id, role, text, state, s.at())
		if err != nil {
			return err
		}
		note, err = res.LastInsertId()
		return err
	})
	return note, err
}

// takeWaitingNotes hands the master every message the operator sent since its
// last turn, once.
func (s *Store) takeWaitingNotes(ctx context.Context, id int64) ([]string, error) {
	var out []string
	err := s.reviewWrite(ctx, id, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT text FROM code_review_notes WHERE review_id = ? AND state = 'waiting' ORDER BY id`, id)
		if err != nil {
			return err
		}
		for rows.Next() {
			var t string
			if err := rows.Scan(&t); err != nil {
				rows.Close()
				return err
			}
			out = append(out, t)
		}
		rows.Close()
		_, err = tx.ExecContext(ctx, `UPDATE code_review_notes SET state = '' WHERE review_id = ? AND state = 'waiting'`, id)
		return err
	})
	return out, err
}

func (s *Store) startReviewRun(ctx context.Context, id int64, r ReviewRun) (ReviewRun, error) {
	r.State, r.StartedAt = "running", s.at()
	err := s.reviewWrite(ctx, id, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO code_review_runs(review_id, role, step, agent, model, effort, session, state, started_at) VALUES(?,?,?,?,?,?,?,'running',?)`,
			id, r.Role, r.Step, r.Agent, r.Model, r.Effort, r.Session, r.StartedAt)
		if err != nil {
			return err
		}
		r.ID, err = res.LastInsertId()
		return err
	})
	return r, err
}

func (s *Store) endReviewRun(ctx context.Context, id int64, r ReviewRun) error {
	return s.reviewWrite(ctx, id, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE code_review_runs SET state = ?, note = ?, session = ?, model = ?, effort = ?, cost_usd = ?, input_tokens = ?, cached_tokens = ?, cache_write_tokens = ?, output_tokens = ?, finished_at = ? WHERE id = ?`, r.State, r.Note, r.Session, r.Model, r.Effort, r.Cost, r.Tokens.Input, r.Tokens.Cached, r.Tokens.CacheWrite, r.Tokens.Output, s.at(), r.ID)
		return err
	})
}

func (s *Store) setVerdict(ctx context.Context, id int64, ref PRRef, verdict string) error {
	return s.reviewWrite(ctx, id, func(tx *sql.Tx) error {
		var own bool
		var post string
		err := tx.QueryRowContext(ctx, `SELECT own, post_state FROM code_review_prs WHERE review_id = ? AND repo = ? AND number = ?`, id, ref.Repo, ref.Number).Scan(&own, &post)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if post == "posted" || post == "posting" {
			return conflictf("the review of %s has been submitted", ref)
		}
		if !slices.Contains(verdictsFor(own), verdict) {
			return invalidf("%s cannot be settled as '%s'%s", ref, verdict, map[bool]string{true: ": GitHub takes no approval or change request from a PR's own author"}[own])
		}
		_, err = tx.ExecContext(ctx, `UPDATE code_review_prs SET verdict = ? WHERE review_id = ? AND repo = ? AND number = ?`, verdict, id, ref.Repo, ref.Number)
		return err
	})
}

// claimVerdict sets the verdict of a PR nobody has chosen one for; false when
// someone has, or it has been sent.
func (s *Store) claimVerdict(ctx context.Context, id int64, ref PRRef, verdict string) (bool, error) {
	set := false
	err := s.reviewWrite(ctx, id, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE code_review_prs SET verdict = ? WHERE review_id = ? AND repo = ? AND number = ? AND verdict = '' AND post_state = ''`, verdict, id, ref.Repo, ref.Number)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		set = n > 0
		return err
	})
	return set, err
}

// releaseVerdict takes back a verdict claimVerdict set, unless someone changed
// it since or it was sent.
func (s *Store) releaseVerdict(ctx context.Context, id int64, ref PRRef, verdict string) error {
	return s.reviewWrite(ctx, id, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE code_review_prs SET verdict = '' WHERE review_id = ? AND repo = ? AND number = ? AND verdict = ? AND post_state = ''`, id, ref.Repo, ref.Number, verdict)
		return err
	})
}

// resetVerdict puts a PR back to what the operator had chosen.
func (s *Store) resetVerdict(ctx context.Context, id int64, ref PRRef, verdict string) error {
	return s.reviewWrite(ctx, id, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE code_review_prs SET verdict = ? WHERE review_id = ? AND repo = ? AND number = ? AND post_state = ''`, verdict, id, ref.Repo, ref.Number)
		return err
	})
}

// setReviewSummary keeps the words that open a PR's review; like a comment's,
// they come from the page that shows them, so nothing is told to refresh.
func (s *Store) setReviewSummary(ctx context.Context, id int64, ref PRRef, text string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE code_review_prs SET summary = ? WHERE review_id = ? AND repo = ? AND number = ? AND post_state NOT IN ('posting', 'posted')`, text, id, ref.Repo, ref.Number)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return conflictf("the review of %s has been submitted", ref)
	}
	return nil
}

// verdictsFor are the ways a PR's review can end. The operator's own goes to
// the agent working on it, or is posted as comments.
func verdictsFor(own bool) []string {
	if own {
		return []string{"agent", "comment", "skip"}
	}
	return []string{"approve", "comment", "changes", "skip"}
}

// AutoReviewPolicy is what iwork does by itself for one audience's PRs: Start
// starts their reviews, Submit sends what those reviews find of Severities.
// Each counts only what came after it was turned on.
type AutoReviewPolicy struct {
	Start       bool
	StartSince  string
	Submit      bool
	SubmitSince string
	Severities  []string
}

func (p AutoReviewPolicy) starts() bool  { return p.Start && p.StartSince != "" }
func (p AutoReviewPolicy) submits() bool { return p.Submit && p.SubmitSince != "" }

type CodeReviewSettings struct {
	Own, Colleagues AutoReviewPolicy
	Settle          time.Duration
	Cap             int
}

func (s CodeReviewSettings) For(own bool) AutoReviewPolicy {
	if own {
		return s.Own
	}
	return s.Colleagues
}

// autoReviewKeys are the settings of one audience's policy.
type autoReviewKeys struct{ start, submit, send string }

var (
	ownReviewKeys       = autoReviewKeys{settingCodeReviewOwn, settingCodeReviewOwnSubmit, settingCodeReviewOwnSend}
	colleagueReviewKeys = autoReviewKeys{settingCodeReviewAuto, settingCodeReviewColleagueSubmit, settingCodeReviewColleagueSend}
	sendSeverities      = map[string][]string{"blocking": {"blocking"}, "blocking and should fix": {"blocking", "should_fix"}, "all": findingSeverities}
)

func (s *Store) CodeReviewSettings(ctx context.Context) CodeReviewSettings {
	stored := s.settingValues(ctx)
	get := func(key string) string {
		if v, ok := stored[key]; ok {
			return v
		}
		d, _ := settingDef(key)
		return d.Default
	}
	since := func(key string) string {
		var at string
		_ = s.db.QueryRowContext(ctx, `SELECT updated_at FROM settings WHERE key = ?`, key).Scan(&at)
		return at
	}
	policy := func(k autoReviewKeys) AutoReviewPolicy {
		p := AutoReviewPolicy{Start: get(k.start) == "on", Submit: get(k.submit) == "on", Severities: sendSeverities[get(k.send)]}
		if p.Start {
			p.StartSince = since(k.start)
		}
		if p.Submit {
			p.SubmitSince = since(k.submit)
		}
		return p
	}
	set := CodeReviewSettings{Own: policy(ownReviewKeys), Colleagues: policy(colleagueReviewKeys)}
	set.Cap, _ = strconv.Atoi(get(settingCodeReviewCap))
	minutes, _ := strconv.Atoi(get(settingCodeReviewSettle))
	set.Settle = time.Duration(max(minutes, 1)) * time.Minute
	return set
}

// readyReviews counts this machine's reviews that wait for the operator.
func (s *Store) readyReviews(ctx context.Context) int {
	cs, _ := s.CodeReviews(ctx, ` AND server_id = '`+strings.ReplaceAll(s.Self, "'", "")+`' AND state IN ('ready', 'failed')`)
	n := 0
	for _, c := range cs {
		if c.StateClass() != "ended" {
			n++
		}
	}
	return n
}

// stopLostRuns marks the turns a server that is gone was running.
func (s *Store) stopLostRuns(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE code_review_runs SET state = 'stopped', note = 'the server stopped', finished_at = ? WHERE state = 'running'
		AND review_id IN (SELECT id FROM code_reviews WHERE server_id = ?)`, s.at(), s.Self)
	if err != nil {
		return err
	}
	// Whether GitHub got a review that was being posted is not known.
	_, err = s.db.ExecContext(ctx, `UPDATE code_review_prs SET post_state = 'unsure', post_note = 'The server stopped while this was being sent. Check the pull request before you send it again.' WHERE post_state = 'posting'
		AND review_id IN (SELECT id FROM code_reviews WHERE server_id = ?)`, s.Self)
	return err
}

// reviewedPRs are the PRs any review of this database has covered.
func (s *Store) reviewedPRs(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT lower(repo), number FROM code_review_prs`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var r PRRef
		if err := rows.Scan(&r.Repo, &r.Number); err != nil {
			return nil, err
		}
		out[r.String()] = true
	}
	return out, rows.Err()
}

var ticketRe = regexp.MustCompile(`\b[A-Z][A-Z0-9]{1,9}-\d+\b`)

// reviewTogether groups PRs that look like one feature: in different
// repositories, by one author, and sharing a branch name or a ticket.
func reviewTogether(prs []PullRequest) [][]PullRequest {
	keys := func(p PullRequest) []string {
		author := strings.ToLower(p.Author)
		var out []string
		if p.HeadRef != "" && p.HeadRef != p.BaseRef {
			out = append(out, author+" branch "+p.HeadRef)
		}
		for _, t := range ticketRe.FindAllString(p.Title+" "+strings.ToUpper(p.HeadRef), -1) {
			out = append(out, author+" ticket "+t)
		}
		return out
	}
	by := map[string][]int{}
	for i, p := range prs {
		for _, k := range keys(p) {
			by[k] = append(by[k], i)
		}
	}
	used := make([]bool, len(prs))
	var out [][]PullRequest
	for i, p := range prs {
		if used[i] {
			continue
		}
		var best []int
		for _, k := range keys(p) {
			var group []int
			repos := map[string]bool{}
			for _, j := range by[k] {
				if !used[j] && !slices.Contains(group, j) {
					group = append(group, j)
					repos[strings.ToLower(prs[j].Repo)] = true
				}
			}
			if len(repos) > 1 && len(group) > len(best) {
				best = group
			}
		}
		if len(best) < 2 {
			continue
		}
		var group []PullRequest
		for _, j := range best {
			used[j] = true
			group = append(group, prs[j])
		}
		out = append(out, group)
	}
	return out
}

func reviewTitle(prs []PullRequest) string {
	if len(prs) == 0 {
		return "Review"
	}
	return cmp.Or(strings.TrimSpace(prs[0].Title), fmt.Sprintf("%s#%d", repoName(prs[0].Repo), prs[0].Number))
}
