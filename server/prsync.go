package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The PR sync asks GitHub, through whoever 'gh' is logged in as on this
// machine, for the PRs that account opened in the last few days, the open ones
// that ask it for a review, those it reviewed in the last few days, and the
// ones tasks link to or todo gates name that none of those found: a search
// each, and the lookups in aliased queries. Several machines on one database
// each sync their own account.

type PRSyncConfig struct {
	On       bool
	Interval time.Duration
	Days     int
	// The gh binary, a name looked up on PATH or a path.
	GH string
}

type PRSyncStatus struct {
	On bool `json:"on"`
	// Why it is not syncing, when it is not.
	Reason      string `json:"reason,omitempty"`
	Account     string `json:"account,omitempty"`
	LastSuccess string `json:"last_success,omitempty"`
	LastError   string `json:"last_error,omitempty"`
	LastErrorAt string `json:"last_error_at,omitempty"`
	Interval    string `json:"interval,omitempty"`
	Days        int    `json:"days,omitempty"`
}

const minPRSyncInterval = 30 * time.Second

// ghRunner runs gh and returns what it printed; the tests stand in for it.
type ghRunner func(ctx context.Context, args ...string) ([]byte, error)

var errGHMissing = errors.New("gh is not installed")

type ghError struct {
	code   int
	stderr string
}

func (e *ghError) Error() string {
	line, _, _ := strings.Cut(e.stderr, "\n")
	return fmt.Sprintf("gh exited %d: %s", e.code, line)
}

// gh exits 4 when it has no login.
func ghNotLoggedIn(err error) bool {
	var ge *ghError
	return errors.As(err, &ge) && (ge.code == 4 || strings.Contains(ge.stderr, "gh auth login") || strings.Contains(ge.stderr, "HTTP 401"))
}

// ghTool is how gh shows among the server's tools.
func ghTool(cfg PRSyncConfig) ToolSpec {
	sp := ToolSpec{Name: "gh", About: "GitHub CLI: syncs pull requests, those waiting for your review, and checks releases for deploy gates",
		Schedule: fmt.Sprintf("every %s, PRs of the last %d days", cfg.Interval, cfg.Days)}
	if !cfg.On {
		sp.Off = "turned off (IWORK_PR_SYNC=off)"
	}
	sp.Classify = func(err error) (bool, string, string) {
		switch {
		case errors.Is(err, errGHMissing):
			return true, fmt.Sprintf("gh is not installed here (looked for '%s')", cfg.GH), "install gh, or set IWORK_GH to it"
		case ghNotLoggedIn(err):
			return true, "gh is not logged in on this machine", "run gh auth login"
		case strings.Contains(strings.ToLower(err.Error()), "rate limit"):
			return false, "", "wait for GitHub's rate limit to reset"
		}
		return false, "", ""
	}
	return sp
}

func execGH(bin string) ghRunner {
	return func(ctx context.Context, args ...string) ([]byte, error) {
		path, err := exec.LookPath(bin)
		if err != nil {
			return nil, errGHMissing
		}
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, path, args...)
		cmd.Env = append(os.Environ(), "GH_PROMPT_DISABLED=1", "NO_COLOR=1", "GH_NO_UPDATE_NOTIFIER=1")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			code := -1
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = ee.ExitCode()
			}
			return out, &ghError{code: code, stderr: strings.TrimSpace(stderr.String())}
		}
		return out, nil
	}
}

type prSyncer struct {
	store *Store
	cfg   PRSyncConfig
	gh    ghRunner

	mu     sync.Mutex
	status PRSyncStatus
	// Commits found in no release yet, by repo, commit and tag: asked again
	// only once a newer release appears.
	notReleased map[string]bool
	// Dormant PRs a lookup did not find (deleted, or out of this account's
	// reach), by "owner/repo#N" in lower case: asked again a day later.
	notFound map[string]time.Time
}

const dormantRetry = 24 * time.Hour

// ConfigurePRSync sets up this server's PR sync; Background runs it.
func (s *Store) ConfigurePRSync(cfg PRSyncConfig) {
	s.prSync = newPRSyncer(s, cfg, execGH(cfg.GH))
}

func newPRSyncer(s *Store, cfg PRSyncConfig, gh ghRunner) *prSyncer {
	if cfg.Interval < minPRSyncInterval {
		cfg.Interval = minPRSyncInterval
	}
	if cfg.Days < 1 {
		cfg.Days = 10
	}
	p := &prSyncer{store: s, cfg: cfg, gh: gh, notReleased: map[string]bool{}, notFound: map[string]time.Time{}}
	p.status = PRSyncStatus{On: cfg.On, Interval: cfg.Interval.String(), Days: cfg.Days}
	_ = s.RegisterTool(context.Background(), ghTool(cfg))
	if !cfg.On {
		p.status.Reason = "turned off (IWORK_PR_SYNC=off)"
	}
	return p
}

// PRSyncStatus is whether this server syncs PRs, as whom, and how it went.
func (s *Store) PRSyncStatus() PRSyncStatus {
	if s.prSync == nil {
		return PRSyncStatus{Reason: "not set up on this server"}
	}
	s.prSync.mu.Lock()
	defer s.prSync.mu.Unlock()
	return s.prSync.status
}

const defaultSyncInterval = 90 * time.Second

// syncLoop scans this machine's task folders for their branches, then syncs
// PRs when that is on, every PR-sync interval. Linking by branch follows a
// sync, or a scan that found something new when there is none.
func (s *Store) syncLoop(ctx context.Context) {
	interval := defaultSyncInterval
	if s.prSync != nil {
		interval = s.prSync.cfg.Interval
	}
	_, _ = s.LinkLoggedPRs(ctx)
	for {
		changed, _ := s.ScanWorktrees(ctx)
		if s.prSync != nil && s.prSync.cfg.On {
			_ = s.prSync.round(ctx)
		} else if changed > 0 {
			_, _ = s.LinkPRsByBranch(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

func (p *prSyncer) failed(err error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case errors.Is(err, errGHMissing):
		p.status.On, p.status.Reason = false, fmt.Sprintf("gh is not installed here (looked for '%s'); set IWORK_GH", p.cfg.GH)
	case ghNotLoggedIn(err):
		p.status.On, p.status.Reason = false, "gh is not logged in on this machine ('gh auth login')"
	default:
		p.status.LastError, p.status.LastErrorAt = err.Error(), p.store.at()
	}
	return err
}

// round is one sync: fetch, record, link by branch, then open the gates the
// new state decides.
func (p *prSyncer) round(ctx context.Context) error {
	refs, dormant, err := p.store.prsToRefresh(ctx)
	if err != nil {
		return p.failed(err)
	}
	now := p.store.now()
	var extra []PRRef
	for _, r := range refs {
		if at, ok := p.notFound[strings.ToLower(r.String())]; !ok || now.Sub(at) >= dormantRetry {
			extra = append(extra, r)
		}
	}
	set := p.store.PRSettings(ctx)
	from := now.AddDate(0, 0, -p.syncDays(set)).UTC().Format("2006-01-02")
	prs, repos, login, answered, err := p.fetch(ctx, []prSearch{
		// updated, not created: an old PR that moves again is fetched too.
		{op: "search PRs", query: "is:pr author:@me updated:>=" + from},
		{op: "search PRs asking for a review", query: "is:pr is:open user-review-requested:@me"},
		{op: "search PRs reviewed", query: "is:pr reviewed-by:@me updated:>=" + from},
		{op: "search PRs assigned", query: "is:pr is:open assignee:@me updated:>=" + from},
	}, extra)
	if !answered {
		return p.failed(err)
	}
	found := map[string]bool{}
	for _, pr := range prs {
		found[strings.ToLower(pr.Ref().String())] = true
	}
	for _, r := range extra {
		if k := strings.ToLower(r.String()); dormant[k] && !found[k] {
			p.notFound[k] = now
		} else {
			delete(p.notFound, k)
		}
	}
	if _, err := p.store.UpsertPRs(ctx, prs); err != nil {
		return p.failed(err)
	}
	if err := p.store.UpsertPRRepos(ctx, repos); err != nil {
		return p.failed(err)
	}
	mergedErr := p.fetchMerged(ctx, login, set)
	if _, err := p.store.LinkPRsByBranch(ctx); err != nil {
		return p.failed(err)
	}
	if _, err := p.store.OpenDueGates(ctx); err != nil {
		return p.failed(err)
	}
	deployErr := p.checkDeploys(ctx)
	if err == nil {
		err = errors.Join(mergedErr, deployErr)
	}
	_ = p.store.SetToolAccount(ctx, "gh", login)
	p.mu.Lock()
	p.status.On, p.status.Reason, p.status.LastSuccess = true, "", p.store.at()
	if login != "" {
		p.status.Account = login
	}
	// A lookup that keeps failing (a PR linked by a typo, a repo this account
	// cannot see) shows until it is fixed; one that passed is cleared.
	if err == nil {
		p.status.LastError, p.status.LastErrorAt = "", ""
	}
	p.mu.Unlock()
	if err != nil {
		return p.failed(err)
	}
	return nil
}

// The requests carry no time, so each one's is that of the newest request
// event for its login among the last few; a team's request has no login.
const ghPRFields = `number title url isDraft state createdAt updatedAt mergedAt headRefName baseRefName headRefOid
	author { login } repository { nameWithOwner squashMergeAllowed mergeCommitAllowed rebaseMergeAllowed autoMergeAllowed }
	mergeCommit { oid } mergedBy { login } reviewDecision mergeable mergeStateStatus isInMergeQueue isMergeQueueEnabled
	autoMergeRequest { enabledAt mergeMethod enabledBy { login } } mergeQueueEntry { position state enqueuedAt }
	commits(last: 1) { nodes { commit { statusCheckRollup { state contexts(first: 100) { nodes {
		__typename ... on CheckRun { name status conclusion detailsUrl databaseId title } ... on StatusContext { context state targetUrl description } } } } } } }
	reviewRequests(first: 30) { nodes { requestedReviewer { ... on User { login } } } }
	assignees(first: 10) { nodes { login } }
	latestReviews(first: 30) { nodes { author { login __typename } state submittedAt commit { oid } } }
	timelineItems(last: 30, itemTypes: [REVIEW_REQUESTED_EVENT]) { nodes { ... on ReviewRequestedEvent { createdAt actor { login } requestedReviewer { ... on User { login } } } } }
	assignedItems: timelineItems(last: 10, itemTypes: [ASSIGNED_EVENT]) { nodes { ... on AssignedEvent { createdAt actor { login } assignee { ... on User { login } } } } }`

// Aliased lookups per query: GitHub caps a query's cost, and a few dozen
// stays far below it.
const ghAliasesPerQuery = 40

func splitRepo(repo string) (owner, name string, ok bool) {
	if !repoOwnRe.MatchString(repo) {
		return "", "", false
	}
	owner, name, _ = strings.Cut(repo, "/")
	return owner, name, true
}

func prQuery(search bool, extra []PRRef) string {
	var b strings.Builder
	if search {
		b.WriteString("query($q: String!, $after: String) {\n  viewer { login }\n")
		b.WriteString("  search(query: $q, type: ISSUE, first: 50, after: $after) { pageInfo { hasNextPage endCursor } nodes { ... on PullRequest { ...pr } } }\n")
	} else {
		b.WriteString("query {\n  viewer { login }\n")
	}
	for i, r := range extra {
		owner, name, _ := splitRepo(r.Repo)
		fmt.Fprintf(&b, "  p%d: repository(owner: %q, name: %q) { pullRequest(number: %d) { ...pr } }\n", i, owner, name, r.Number)
	}
	if search || len(extra) > 0 {
		b.WriteString("}\nfragment pr on PullRequest { " + ghPRFields + " }\n")
	} else {
		b.WriteString("}\n")
	}
	return b.String()
}

type ghLogin struct {
	Login string `json:"login"`
	Type  string `json:"__typename"`
}

type ghPR struct {
	Number      int     `json:"number"`
	Title       string  `json:"title"`
	URL         string  `json:"url"`
	IsDraft     bool    `json:"isDraft"`
	State       string  `json:"state"`
	CreatedAt   string  `json:"createdAt"`
	UpdatedAt   string  `json:"updatedAt"`
	MergedAt    *string `json:"mergedAt"`
	HeadRefName string  `json:"headRefName"`
	BaseRefName string  `json:"baseRefName"`
	Author      *struct {
		Login string `json:"login"`
	} `json:"author"`
	Repository struct {
		NameWithOwner      string `json:"nameWithOwner"`
		SquashMergeAllowed bool   `json:"squashMergeAllowed"`
		MergeCommitAllowed bool   `json:"mergeCommitAllowed"`
		RebaseMergeAllowed bool   `json:"rebaseMergeAllowed"`
		AutoMergeAllowed   bool   `json:"autoMergeAllowed"`
	} `json:"repository"`
	MergeCommit *struct {
		Oid string `json:"oid"`
	} `json:"mergeCommit"`
	HeadRefOid          string   `json:"headRefOid"`
	MergedBy            *ghLogin `json:"mergedBy"`
	Mergeable           string   `json:"mergeable"`
	MergeStateStatus    string   `json:"mergeStateStatus"`
	IsInMergeQueue      bool     `json:"isInMergeQueue"`
	IsMergeQueueEnabled bool     `json:"isMergeQueueEnabled"`
	AutoMergeRequest    *struct {
		EnabledAt   string   `json:"enabledAt"`
		MergeMethod string   `json:"mergeMethod"`
		EnabledBy   *ghLogin `json:"enabledBy"`
	} `json:"autoMergeRequest"`
	MergeQueueEntry *struct {
		Position   int    `json:"position"`
		State      string `json:"state"`
		EnqueuedAt string `json:"enqueuedAt"`
	} `json:"mergeQueueEntry"`
	ReviewDecision *string `json:"reviewDecision"`
	ReviewRequests struct {
		Nodes []struct {
			RequestedReviewer *ghLogin `json:"requestedReviewer"`
		} `json:"nodes"`
	} `json:"reviewRequests"`
	Assignees struct {
		Nodes []ghLogin `json:"nodes"`
	} `json:"assignees"`
	LatestReviews struct {
		Nodes []struct {
			Author      *ghLogin `json:"author"`
			State       string   `json:"state"`
			SubmittedAt string   `json:"submittedAt"`
			Commit      *struct {
				OID string `json:"oid"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"latestReviews"`
	TimelineItems struct {
		Nodes []struct {
			CreatedAt         string   `json:"createdAt"`
			Actor             *ghLogin `json:"actor"`
			RequestedReviewer *ghLogin `json:"requestedReviewer"`
		} `json:"nodes"`
	} `json:"timelineItems"`
	AssignedItems struct {
		Nodes []struct {
			CreatedAt string   `json:"createdAt"`
			Actor     *ghLogin `json:"actor"`
			Assignee  *ghLogin `json:"assignee"`
		} `json:"nodes"`
	} `json:"assignedItems"`
	Commits struct {
		Nodes []struct {
			Commit struct {
				StatusCheckRollup *struct {
					State    string `json:"state"`
					Contexts struct {
						Nodes []ghCheck `json:"nodes"`
					} `json:"contexts"`
				} `json:"statusCheckRollup"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
}

// ghCheck is a check run or a commit status of the rollup.
type ghCheck struct {
	Type       string `json:"__typename"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	DetailsURL string `json:"detailsUrl"`
	Context    string `json:"context"`
	State      string `json:"state"`
	TargetURL  string `json:"targetUrl"`
	DatabaseID int64  `json:"databaseId"`
	// Title and Description are the check's own one-line verdict, when it gives one.
	Title       string `json:"title"`
	Description string `json:"description"`
}

// maxFailingChecks keeps a PR with a broken pipeline from storing every job.
const maxFailingChecks = 10

// failing says whether the check failed or has not finished; ok is false for
// one that passed, was skipped or is neutral.
func (c ghCheck) failing() (PRCheck, bool) {
	switch c.Type {
	case "CheckRun":
		out := PRCheck{Name: c.Name, URL: c.DetailsURL, Summary: tidy(c.Title, 200)}
		switch {
		case c.Status != "COMPLETED":
			out.State = "pending"
		case slices.Contains([]string{"FAILURE", "TIMED_OUT", "STARTUP_FAILURE", "CANCELLED", "ACTION_REQUIRED"}, c.Conclusion):
			out.State = "failure"
		default:
			return PRCheck{}, false
		}
		return out, out.Name != ""
	case "StatusContext":
		out := PRCheck{Name: c.Context, URL: c.TargetURL, Summary: tidy(c.Description, 200)}
		switch c.State {
		case "FAILURE", "ERROR":
			out.State = "failure"
		case "PENDING", "EXPECTED":
			out.State = "pending"
		default:
			return PRCheck{}, false
		}
		return out, out.Name != ""
	}
	return PRCheck{}, false
}

// failingChecks are the failing checks, then those still running, at most
// maxFailingChecks.
// checkOutcome is the PR's checks judged check by check, not GitHub's rollup
// state: the rollup calls a commit failed when a duplicate run was cancelled
// (a concurrency group cancelling the older of two) although the other run
// of the same check passed, and when a failed run was re-run and passed.
func checkOutcome(cs []ghCheck) (string, []PRCheck) {
	type named struct {
		passed, cancelled bool
		pending           *PRCheck
		failed            *PRCheck
		failedID, passID  int64
	}
	byName := map[string]*named{}
	var order []string
	for _, c := range cs {
		name := c.Name
		if c.Type == "StatusContext" {
			name = c.Context
		}
		if name == "" {
			continue
		}
		n := byName[name]
		if n == nil {
			n = &named{}
			byName[name] = n
			order = append(order, name)
		}
		if f, ok := c.failing(); ok {
			switch {
			case f.State == "pending":
				n.pending = &f
			case c.Type == "CheckRun" && c.Conclusion == "CANCELLED":
				n.cancelled = true
			case n.failed == nil || c.DatabaseID > n.failedID:
				n.failed, n.failedID = &f, c.DatabaseID
			}
			continue
		}
		if c.Conclusion == "SUCCESS" || c.State == "SUCCESS" {
			n.passed = true
			n.passID = max(n.passID, c.DatabaseID)
		}
	}
	var fail, pending []PRCheck
	passed := false
	for _, name := range order {
		n := byName[name]
		switch {
		case n.pending != nil:
			pending = append(pending, *n.pending)
		case n.failed != nil && !(n.passed && n.passID > n.failedID):
			fail = append(fail, *n.failed)
		case n.passed:
			passed = true
		}
	}
	out := append(fail, pending...)
	if len(out) > maxFailingChecks {
		out = out[:maxFailingChecks]
	}
	switch {
	case len(fail) > 0:
		return "failure", out
	case len(pending) > 0:
		return "pending", out
	case passed:
		return "success", out
	}
	return "none", out
}

func lowerOneOf(v string, ok ...string) string {
	v = strings.ToLower(v)
	if slices.Contains(ok, v) {
		return v
	}
	return "unknown"
}

// repoSettings are the merge methods the PR's repository allows.
func (g ghPR) repoSettings() PRRepo {
	r := g.Repository
	return PRRepo{Repo: r.NameWithOwner, Squash: r.SquashMergeAllowed, Merge: r.MergeCommitAllowed, Rebase: r.RebaseMergeAllowed, AutoMerge: r.AutoMergeAllowed}
}

func (g ghPR) pullRequest() (PullRequest, bool) {
	if g.Number <= 0 || g.Repository.NameWithOwner == "" {
		return PullRequest{}, false
	}
	p := PullRequest{Repo: g.Repository.NameWithOwner, Number: g.Number, Title: g.Title, URL: g.URL, Draft: g.IsDraft,
		State: strings.ToLower(g.State), HeadRef: g.HeadRefName, BaseRef: g.BaseRefName, CreatedAt: g.CreatedAt, UpdatedAt: g.UpdatedAt,
		Checks: "none", Review: "none"}
	switch p.State {
	case "open", "closed", "merged":
	default:
		return PullRequest{}, false
	}
	if g.Author != nil {
		p.Author = g.Author.Login
	}
	if g.MergedAt != nil {
		p.MergedAt = *g.MergedAt
	}
	if g.MergeCommit != nil {
		p.MergeCommit = g.MergeCommit.Oid
	}
	if g.ReviewDecision != nil {
		switch r := strings.ToLower(*g.ReviewDecision); r {
		case "approved", "changes_requested", "review_required":
			p.Review = r
		}
	}
	p.Reviewers, p.Asks = g.reviewers(), g.asks()
	p.HeadOID, p.QueueRequired = g.HeadRefOid, g.IsMergeQueueEnabled
	for _, a := range g.Assignees.Nodes {
		if a.Login != "" {
			p.Assignees = append(p.Assignees, a.Login)
		}
	}
	if g.Mergeable != "" {
		p.Mergeable = lowerOneOf(g.Mergeable, "mergeable", "conflicting", "unknown")
	}
	if g.MergeStateStatus != "" {
		p.MergeState = lowerOneOf(g.MergeStateStatus, "clean", "blocked", "behind", "dirty", "unstable", "has_hooks", "draft", "unknown")
	}
	if g.MergedBy != nil {
		p.MergedBy = g.MergedBy.Login
	}
	if a := g.AutoMergeRequest; a != nil {
		p.AutoMerge = lowerOneOf(a.MergeMethod, "squash", "merge", "rebase")
		if p.AutoMerge == "unknown" {
			p.AutoMerge = "merge"
		}
		p.AutoMergeAt = a.EnabledAt
		if a.EnabledBy != nil {
			p.AutoMergeBy = a.EnabledBy.Login
		}
	}
	if e := g.MergeQueueEntry; e != nil {
		p.QueuePosition, p.QueueState, p.QueueAt = e.Position, strings.ToLower(e.State), e.EnqueuedAt
	} else if g.IsInMergeQueue {
		p.QueueState = "queued"
	}
	p.InQueue = p.QueueState != ""
	if n := g.Commits.Nodes; len(n) > 0 && n[len(n)-1].Commit.StatusCheckRollup != nil {
		roll := n[len(n)-1].Commit.StatusCheckRollup
		p.Checks, p.FailingChecks = checkOutcome(roll.Contexts.Nodes)
		if len(roll.Contexts.Nodes) == 0 {
			switch roll.State {
			case "SUCCESS":
				p.Checks = "success"
			case "FAILURE", "ERROR":
				p.Checks = "failure"
			case "PENDING", "EXPECTED":
				p.Checks = "pending"
			}
		}
	}
	return p, true
}

func (g ghPR) asks() []PRAsk {
	var out []PRAsk
	add := func(kind, at string, by, whom *ghLogin) {
		if whom == nil || whom.Login == "" {
			return
		}
		a := PRAsk{Kind: kind, Login: whom.Login, At: at}
		if by != nil {
			a.By = by.Login
		}
		out = append(out, a)
	}
	for _, n := range g.TimelineItems.Nodes {
		add("review", n.CreatedAt, n.Actor, n.RequestedReviewer)
	}
	for _, n := range g.AssignedItems.Nodes {
		add("assigned", n.CreatedAt, n.Actor, n.Assignee)
	}
	return out
}

// reviewers merges who is asked, when, and each reviewer's latest verdict.
func (g ghPR) reviewers() []PRReviewer {
	by := map[string]*PRReviewer{}
	var order []string
	get := func(login string) *PRReviewer {
		k := strings.ToLower(login)
		if by[k] == nil {
			by[k] = &PRReviewer{Login: login}
			order = append(order, k)
		}
		return by[k]
	}
	for _, n := range g.ReviewRequests.Nodes {
		if n.RequestedReviewer != nil && n.RequestedReviewer.Login != "" {
			get(n.RequestedReviewer.Login).Requested = true
		}
	}
	for _, n := range g.TimelineItems.Nodes {
		if n.RequestedReviewer != nil {
			if r := by[strings.ToLower(n.RequestedReviewer.Login)]; r != nil && r.Requested {
				r.RequestedAt = n.CreatedAt
			}
		}
	}
	for _, n := range g.LatestReviews.Nodes {
		if n.Author == nil || n.Author.Login == "" {
			continue
		}
		switch st := strings.ToLower(n.State); st {
		case "approved", "changes_requested", "commented", "dismissed":
			r := get(n.Author.Login)
			r.State, r.ReviewedAt, r.Bot = st, n.SubmittedAt, n.Author.Type == "Bot"
			if n.Commit != nil {
				r.Commit = n.Commit.OID
			}
		}
	}
	out := make([]PRReviewer, 0, len(order))
	for _, k := range order {
		out = append(out, *by[k])
	}
	sortReviewers(out)
	return out
}

type ghResponse struct {
	Data   map[string]json.RawMessage `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

// graphql runs one query. GitHub answers a query with some lookups that failed
// (a PR deleted, a repo out of reach) with the rest of the data and a list of
// errors, and gh then exits non-zero: the data is kept, the error returned.
// op names the call among the server's tool calls. An answer with data
// counts as gh working, whatever lookups in it GitHub refused.
func (p *prSyncer) graphql(ctx context.Context, op, query string, vars ...string) (map[string]json.RawMessage, error) {
	args := []string{"api", "graphql", "-f", "query=" + query}
	for _, v := range vars {
		args = append(args, "-f", v)
	}
	start := time.Now()
	out, runErr := p.gh(ctx, args...)
	data, err := readGraphQL(out, runErr)
	run := ToolRun{Tool: "gh", Op: op, Started: start}
	if data == nil {
		run.Err = err
	} else if err != nil {
		run.Note = err.Error()
	}
	_ = p.store.RecordToolRun(ctx, run)
	return data, err
}

func readGraphQL(out []byte, runErr error) (map[string]json.RawMessage, error) {
	var res ghResponse
	if len(bytes.TrimSpace(out)) == 0 || json.Unmarshal(out, &res) != nil || res.Data == nil {
		if runErr == nil {
			runErr = errors.New("gh api graphql: no data in its answer")
		}
		return nil, runErr
	}
	if len(res.Errors) > 0 {
		return res.Data, fmt.Errorf("GitHub: %s", res.Errors[0].Message)
	}
	if ghNotLoggedIn(runErr) || errors.Is(runErr, errGHMissing) {
		return res.Data, runErr
	}
	return res.Data, nil
}

func viewerLogin(data map[string]json.RawMessage) string {
	var v struct {
		Login string `json:"login"`
	}
	_ = json.Unmarshal(data["viewer"], &v)
	return v.Login
}

type prSearch struct {
	// op names the call among the server's tool calls.
	op, query string
	// pages caps how many pages are read; 0 reads up to maxSearchPages.
	pages int
}

const maxSearchPages = 20

// fetch returns the PRs each search finds, one query per page, then those of
// extra that no search found, by number; a PR several searches find is kept
// once. answered is whether GitHub answered at all.
func (p *prSyncer) fetch(ctx context.Context, searches []prSearch, extra []PRRef) (out []PullRequest, repos []PRRepo, login string, answered bool, err error) {
	var firstErr error
	keep := func(err error) {
		if firstErr == nil {
			firstErr = err
		}
	}
	seen := map[string]bool{}
	seenRepo := map[string]bool{}
	add := func(g ghPR) {
		if pr, ok := g.pullRequest(); ok && !seen[strings.ToLower(pr.Ref().String())] {
			seen[strings.ToLower(pr.Ref().String())] = true
			out = append(out, pr)
			if k := strings.ToLower(pr.Repo); !seenRepo[k] {
				seenRepo[k] = true
				repos = append(repos, g.repoSettings())
			}
		}
	}
	for _, search := range searches {
		cursor := ""
		limit := search.pages
		if limit == 0 {
			limit = maxSearchPages
		}
		for page := 0; page < limit; page++ {
			vars := []string{"q=" + search.query}
			if cursor != "" {
				vars = append(vars, "after="+cursor)
			}
			op := search.op
			if page > 0 {
				op += fmt.Sprintf(", page %d", page+1)
			}
			data, err := p.graphql(ctx, op, prQuery(true, nil), vars...)
			if err != nil {
				if data == nil {
					return out, repos, login, answered, err
				}
				keep(err)
			}
			answered = true
			if l := viewerLogin(data); l != "" {
				login = l
			}
			var sr struct {
				PageInfo struct {
					HasNextPage bool   `json:"hasNextPage"`
					EndCursor   string `json:"endCursor"`
				} `json:"pageInfo"`
				Nodes []ghPR `json:"nodes"`
			}
			_ = json.Unmarshal(data["search"], &sr)
			for _, n := range sr.Nodes {
				add(n)
			}
			if !sr.PageInfo.HasNextPage || sr.PageInfo.EndCursor == "" {
				break
			}
			cursor = sr.PageInfo.EndCursor
		}
	}
	var rest []PRRef
	for _, r := range extra {
		if _, _, ok := splitRepo(r.Repo); ok && !seen[strings.ToLower(r.String())] {
			rest = append(rest, r)
		}
	}
	for len(rest) > 0 {
		chunk := rest[:min(len(rest), ghAliasesPerQuery)]
		rest = rest[len(chunk):]
		data, err := p.graphql(ctx, "look up "+plural(len(chunk), "linked or gated PR"), prQuery(false, chunk))
		if err != nil {
			if data == nil {
				return out, repos, login, answered, err
			}
			keep(err)
		}
		for i := range chunk {
			var repo struct {
				PullRequest *ghPR `json:"pullRequest"`
			}
			if json.Unmarshal(data["p"+strconv.Itoa(i)], &repo) == nil && repo.PullRequest != nil {
				add(*repo.PullRequest)
			}
		}
	}
	return out, repos, login, answered, firstErr
}

// maxSyncDays bounds how far back the account's own PRs are fetched when the
// PR window is wider than IWORK_PR_SYNC_DAYS.
const maxSyncDays = 90

// syncDays is how many days of the account's own PRs a round fetches: the
// window, when it is wider than the configured days.
func (p *prSyncer) syncDays(set PRSettings) int {
	return max(p.cfg.Days, min(set.WindowDays, maxSyncDays))
}

// mergedLookbackMax bounds the merged PRs searched for and listed, however
// wide the window.
const mergedLookbackMax = 30

func mergedLookback(set PRSettings) int {
	if set.WindowDays <= 0 || set.WindowDays > mergedLookbackMax {
		return mergedLookbackMax
	}
	return set.WindowDays
}

// searchQueryMax is GitHub's limit on the length of a search query.
const searchQueryMax = 256

// mergedQueries are the searches for PRs merged since from in repos: as many
// repo qualifiers to a query as its length allows.
func mergedQueries(repos []string, from string) []string {
	head := "is:pr is:merged merged:>=" + from
	var out []string
	cur := head
	n := 0
	for _, r := range repos {
		if _, _, ok := splitRepo(r); !ok {
			continue
		}
		part := " repo:" + r
		if len(head)+len(part) > searchQueryMax {
			continue
		}
		if len(cur)+len(part) > searchQueryMax {
			out = append(out, cur)
			cur, n = head, 0
		}
		cur += part
		n++
	}
	if n > 0 {
		out = append(out, cur)
	}
	return out
}

// mergedSearchPages caps what one merged search reads: a busy repo merges
// more than the panel has any use for.
const mergedSearchPages = 4

// fetchMerged records the PRs merged in the window in the repos the operator
// works in (where the account authored or reviewed a PR, or a task linked
// one, in the last 30 days), so the PR page can say what is going in.
func (p *prSyncer) fetchMerged(ctx context.Context, login string, set PRSettings) error {
	now := p.store.now()
	repos, err := p.store.operatorRepos(ctx, login, now.AddDate(0, 0, -30))
	if err != nil || len(repos) == 0 {
		return err
	}
	from := now.AddDate(0, 0, -mergedLookback(set)).UTC().Format("2006-01-02")
	var searches []prSearch
	for i, q := range mergedQueries(repos, from) {
		searches = append(searches, prSearch{op: fmt.Sprintf("search merged PRs, group %d", i+1), query: q, pages: mergedSearchPages})
	}
	if len(searches) == 0 {
		return nil
	}
	prs, found, _, answered, ferr := p.fetch(ctx, searches, nil)
	if !answered {
		return ferr
	}
	if _, err := p.store.UpsertPRs(ctx, prs); err != nil {
		return err
	}
	if err := p.store.UpsertPRRepos(ctx, found); err != nil {
		return err
	}
	return ferr
}

// refresh looks one PR up and records it: after an action on it, the page
// shows what GitHub now says.
func (p *prSyncer) refresh(ctx context.Context, r PRRef) (PullRequest, error) {
	prs, repos, _, _, err := p.fetch(ctx, nil, []PRRef{r})
	if len(prs) == 0 {
		if err == nil {
			err = fmt.Errorf("GitHub did not return %s", r)
		}
		return PullRequest{}, err
	}
	if _, uerr := p.store.UpsertPRs(ctx, prs); uerr != nil {
		return PullRequest{}, uerr
	}
	if uerr := p.store.UpsertPRRepos(ctx, repos); uerr != nil {
		return PullRequest{}, uerr
	}
	if prs[0].State == "merged" {
		_, _ = p.store.OpenDueGates(ctx)
	}
	return p.store.PR(ctx, r)
}

const releasesPerRepo = 5

// checkDeploys finds the release that holds each merged PR a deploy gate waits
// on and each one merged lately: GitHub's compare of the merge commit with a
// release tag says "ahead" or "identical" when the tag contains it. The oldest
// release published after the merge is asked first, since a release that holds
// the commit is followed by newer ones that do. A gate opens when its PR is
// released; the PR records which release (empty once a release newer than its
// merge exists that does not hold it).
func (p *prSyncer) checkDeploys(ctx context.Context) error {
	waits, err := p.store.releaseWaits(ctx, p.store.now().AddDate(0, 0, -mergedLookbackMax))
	if err != nil || len(waits) == 0 {
		return err
	}
	var repos []string
	alias := map[string]string{}
	for _, w := range waits {
		key := strings.ToLower(w.Repo)
		if _, seen := alias[key]; !seen {
			if _, _, ok := splitRepo(w.Repo); ok {
				alias[key] = "r" + strconv.Itoa(len(repos))
				repos = append(repos, w.Repo)
			}
		}
	}
	var b strings.Builder
	b.WriteString("query {\n")
	for i, r := range repos {
		owner, name, _ := splitRepo(r)
		fmt.Fprintf(&b, "  r%d: repository(owner: %q, name: %q) { releases(first: %d, orderBy: {field: CREATED_AT, direction: DESC}) { nodes { tagName isDraft isPrerelease publishedAt } } }\n",
			i, owner, name, releasesPerRepo)
	}
	b.WriteString("}\n")
	data, qerr := p.graphql(ctx, "list releases of "+plural(len(repos), "repo"), b.String())
	if data == nil {
		return qerr
	}
	type release struct {
		TagName      string `json:"tagName"`
		IsDraft      bool   `json:"isDraft"`
		IsPrerelease bool   `json:"isPrerelease"`
		PublishedAt  string `json:"publishedAt"`
	}
	for _, w := range waits {
		var rs struct {
			Releases struct {
				Nodes []release `json:"nodes"`
			} `json:"releases"`
		}
		if json.Unmarshal(data[alias[strings.ToLower(w.Repo)]], &rs) != nil || len(rs.Releases.Nodes) == 0 {
			continue
		}
		var after []release
		for _, rel := range rs.Releases.Nodes {
			// Drafts and pre-releases are not what "deployed" means; a release
			// published before the merge cannot hold it.
			if rel.IsDraft || rel.IsPrerelease || rel.TagName == "" || rel.PublishedAt == "" || rel.PublishedAt < w.MergedAt {
				continue
			}
			after = append(after, rel)
		}
		sort.SliceStable(after, func(i, j int) bool { return after[i].PublishedAt < after[j].PublishedAt })
		found, asked := "", true
		for _, rel := range after {
			key := strings.ToLower(w.Repo) + " " + w.MergeCommit + " " + rel.TagName
			if p.notReleased[key] {
				continue
			}
			tag := strings.ReplaceAll(url.PathEscape(rel.TagName), "%2F", "/")
			start := time.Now()
			out, err := p.gh(ctx, "api", "repos/"+w.Repo+"/compare/"+w.MergeCommit+"..."+tag, "--jq", ".status")
			_ = p.store.RecordToolRun(ctx, ToolRun{Tool: "gh", Op: "check release " + rel.TagName + " for " + repoName(w.Repo) + "#" + strconv.Itoa(w.Number),
				Started: start, Err: err})
			if err != nil {
				if qerr == nil {
					qerr = err
				}
				asked = false
				continue
			}
			switch strings.TrimSpace(string(out)) {
			case "ahead", "identical":
				found = rel.TagName
			default:
				p.notReleased[key] = true
				continue
			}
			break
		}
		switch {
		case found != "":
			if err := p.store.SetReleasedIn(ctx, w.Ref(), found); err != nil {
				return err
			}
			if _, err := p.store.openDeployGates(ctx, w.Ref()); err != nil {
				return err
			}
		case asked:
			if err := p.store.SetReleasedIn(ctx, w.Ref(), ""); err != nil {
				return err
			}
		}
	}
	return qerr
}
