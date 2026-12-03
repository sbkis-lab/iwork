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
	from := now.AddDate(0, 0, -p.cfg.Days).UTC().Format("2006-01-02")
	prs, login, answered, err := p.fetch(ctx, []prSearch{
		{"search PRs", "is:pr author:@me created:>=" + from},
		{"search PRs asking for a review", "is:pr is:open user-review-requested:@me"},
		{"search PRs reviewed", "is:pr reviewed-by:@me updated:>=" + from},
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
	if _, err := p.store.LinkPRsByBranch(ctx); err != nil {
		return p.failed(err)
	}
	if _, err := p.store.OpenDueGates(ctx); err != nil {
		return p.failed(err)
	}
	deployErr := p.checkDeploys(ctx)
	if err == nil {
		err = deployErr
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
const ghPRFields = `number title url isDraft state createdAt updatedAt mergedAt headRefName baseRefName
	author { login } repository { nameWithOwner } mergeCommit { oid } reviewDecision
	commits(last: 1) { nodes { commit { statusCheckRollup { state } } } }
	reviewRequests(first: 30) { nodes { requestedReviewer { ... on User { login } } } }
	latestReviews(first: 30) { nodes { author { login } state submittedAt } }
	timelineItems(last: 30, itemTypes: [REVIEW_REQUESTED_EVENT]) { nodes { ... on ReviewRequestedEvent { createdAt requestedReviewer { ... on User { login } } } } }`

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
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"repository"`
	MergeCommit *struct {
		Oid string `json:"oid"`
	} `json:"mergeCommit"`
	ReviewDecision *string `json:"reviewDecision"`
	ReviewRequests struct {
		Nodes []struct {
			RequestedReviewer *ghLogin `json:"requestedReviewer"`
		} `json:"nodes"`
	} `json:"reviewRequests"`
	LatestReviews struct {
		Nodes []struct {
			Author      *ghLogin `json:"author"`
			State       string   `json:"state"`
			SubmittedAt string   `json:"submittedAt"`
		} `json:"nodes"`
	} `json:"latestReviews"`
	TimelineItems struct {
		Nodes []struct {
			CreatedAt         string   `json:"createdAt"`
			RequestedReviewer *ghLogin `json:"requestedReviewer"`
		} `json:"nodes"`
	} `json:"timelineItems"`
	Commits struct {
		Nodes []struct {
			Commit struct {
				StatusCheckRollup *struct {
					State string `json:"state"`
				} `json:"statusCheckRollup"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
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
	p.Reviewers = g.reviewers()
	if n := g.Commits.Nodes; len(n) > 0 && n[len(n)-1].Commit.StatusCheckRollup != nil {
		switch n[len(n)-1].Commit.StatusCheckRollup.State {
		case "SUCCESS":
			p.Checks = "success"
		case "FAILURE", "ERROR":
			p.Checks = "failure"
		case "PENDING", "EXPECTED":
			p.Checks = "pending"
		}
	}
	return p, true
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
			r.State, r.ReviewedAt = st, n.SubmittedAt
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
}

// fetch returns the PRs each search finds, one query per page, then those of
// extra that no search found, by number; a PR several searches find is kept
// once. answered is whether GitHub answered at all.
func (p *prSyncer) fetch(ctx context.Context, searches []prSearch, extra []PRRef) (out []PullRequest, login string, answered bool, err error) {
	var firstErr error
	keep := func(err error) {
		if firstErr == nil {
			firstErr = err
		}
	}
	seen := map[string]bool{}
	add := func(g ghPR) {
		if pr, ok := g.pullRequest(); ok && !seen[strings.ToLower(pr.Ref().String())] {
			seen[strings.ToLower(pr.Ref().String())] = true
			out = append(out, pr)
		}
	}
	for _, search := range searches {
		cursor := ""
		for page := 0; page < 20; page++ {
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
					return out, login, answered, err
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
				return out, login, answered, err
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
	return out, login, answered, firstErr
}

const releasesPerRepo = 5

// checkDeploys opens deploy gates whose PR has merged and whose merge commit
// is in a published release: GitHub's compare of the commit with the release
// tag says "ahead" or "identical" when the tag contains it.
func (p *prSyncer) checkDeploys(ctx context.Context) error {
	waits, err := p.store.deployWaits(ctx)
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
		if json.Unmarshal(data[alias[strings.ToLower(w.Repo)]], &rs) != nil {
			continue
		}
		for _, rel := range rs.Releases.Nodes {
			// Drafts and pre-releases are not what "deployed" means; a release
			// published before the merge cannot hold it.
			if rel.IsDraft || rel.IsPrerelease || rel.TagName == "" || rel.PublishedAt == "" || rel.PublishedAt < w.MergedAt {
				continue
			}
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
				continue
			}
			switch strings.TrimSpace(string(out)) {
			case "ahead", "identical":
				if _, err := p.store.openDeployGates(ctx, w.Ref()); err != nil {
					return err
				}
			default:
				p.notReleased[key] = true
				continue
			}
			break
		}
	}
	return qerr
}
