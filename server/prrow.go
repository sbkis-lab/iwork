package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// A pull request is listed by one component, the "prrow" template, wherever
// it appears. A prRow is a PR with what that component shows beyond it: how
// it relates to other open PRs, the task that links it, who is on it, and the
// actions on it.

// prRel is another PR a row names: the one it is stacked on, or its pair in
// another repo.
type prRel struct {
	Label string
	URL   string
}

type prRels struct {
	StackedOn *PullRequest
	Pairs     []PullRequest
}

// prTask is a task that links a PR.
type prTask struct {
	ID, Name, ProjectID, ProjectName string
	Active                           bool
}

// prSaid is what a reviewer last did on a PR.
type prSaid struct {
	Login, State, When string
}

type prRow struct {
	PullRequest
	// View is where the row is drawn (page, attn, review, inbox, task, project,
	// merged); its forms carry it, so an action answers with the row in its shape.
	View  string
	Why   string
	Level string
	// Note is what the reason says on hover.
	Note    string
	Stacked *prRel
	Pairs   []prRel
	// Under says the row sits under the PR it is stacked on.
	Under bool
	// ProjectID and ProjectName are the project of the task that links the PR.
	ProjectID, ProjectName string
	// Asked are the people whose review is pending, Said what people's latest
	// reviews were, Bots what the bots' were; Assigned are its assignees.
	Asked    []string
	Said     []prSaid
	Bots     []prSaid
	Assigned []string
	Actions  []prAction
	// Open is the action whose confirmation the row shows.
	Open     string
	baseKey  string
	pairKeys []string
	// CanReview is whether the row offers a code review; ReviewID is the open
	// one the PR is in.
	CanReview                bool
	ReviewID                 int64
	ReviewState, ReviewLabel string
}

func (r prRow) key() string { return strings.ToLower(r.Ref().String()) }

// HasTask is whether the row names the task that links its PR: not on that
// task's own page.
func (r prRow) HasTask() bool { return r.View != "task" && r.TaskID != "" }

// DomID names the row's controls in the page, which needs ids without a slash.
func (r prRow) DomID() string {
	return strings.NewReplacer("/", "-", ".", "_").Replace(strings.ToLower(r.Repo)) + "-" + strconv.Itoa(r.Number)
}

// BotTip lists what the bots said, for the hover of "3 bot reviews".
func (r prRow) BotTip() string {
	var lines []string
	for _, b := range r.Bots {
		lines = append(lines, b.Login+": "+strings.ReplaceAll(b.State, "_", " ")+" "+ago(b.When))
	}
	return strings.Join(lines, "\n")
}

func (r prRow) AskedList() string { return strings.Join(r.Asked, ", ") }

// prList is a list of rows with those the window leaves out, which a line
// under it shows in place.
type prList struct {
	Key         string
	Rows, Older []prRow
	// Blocks are Rows with a review's PRs together, where the page groups them.
	Blocks []prBlock
}

// prRowCtx is what rows are built from, read once per request: the open PRs
// that relate, the tasks that link PRs, what each repo allows, and which
// logins are bots.
type prRowCtx struct {
	rels  map[string]prRels
	tasks map[string][]prTask
	repos map[string]PRRepo
	bots  map[string]bool
	// account is this machine's gh login: "you" in the rows, and the PRs it
	// wrote are the ones the panel acts on.
	account string
	// reviews are the open code reviews each PR is in.
	reviews map[string]CodeReview
}

func (s *Server) newRowCtx(ctx context.Context, open []PullRequest) *prRowCtx {
	tasks := s.store.prTasks(ctx)
	return &prRowCtx{rels: prRelations(open, tasks), tasks: tasks, repos: s.store.PRRepos(ctx), bots: s.store.PRSettings(ctx).botSet(),
		account: s.store.GHAccount(ctx), reviews: s.reviewsOnPRs(ctx).In}
}

func (c *prRowCtx) row(p PullRequest, view string) prRow {
	r := prRow{PullRequest: p, View: view, Assigned: p.Assignees}
	key := strings.ToLower(p.Ref().String())
	if r.TaskID == "" {
		if ts := c.tasks[key]; len(ts) > 0 {
			r.TaskID, r.TaskName, r.ProjectID, r.ProjectName = ts[0].ID, ts[0].Name, ts[0].ProjectID, ts[0].ProjectName
		}
	}
	if rel, ok := c.rels[key]; ok {
		if rel.StackedOn != nil {
			r.Stacked = &prRel{Label: "#" + strconv.Itoa(rel.StackedOn.Number), URL: prURL(*rel.StackedOn)}
			r.baseKey = strings.ToLower(rel.StackedOn.Ref().String())
		}
		for _, q := range rel.Pairs {
			r.Pairs = append(r.Pairs, prRel{Label: repoName(q.Repo) + "#" + strconv.Itoa(q.Number), URL: prURL(q)})
			r.pairKeys = append(r.pairKeys, strings.ToLower(q.Ref().String()))
		}
	}
	if p.State == "open" && (view == "page" || view == "open" || view == "opengrp" || view == "review" || view == "attn" || view == "task") {
		r.CanReview = true
		if c, ok := c.reviews[key]; ok {
			r.ReviewID, r.ReviewState, r.ReviewLabel = c.ID, c.State, c.StateLabel()
		}
	}
	if p.State == "open" {
		people := reviewPeople(p, c.bots)
		for _, a := range people.Asked {
			if c.account != "" && strings.EqualFold(a.Login, c.account) {
				r.Asked = append([]string{"you"}, r.Asked...)
			} else {
				r.Asked = append(r.Asked, a.Login)
			}
		}
		for _, x := range people.Said {
			r.Said = append(r.Said, prSaid{x.Login, x.State, x.ReviewedAt})
		}
		for _, x := range people.Bots {
			r.Bots = append(r.Bots, prSaid{x.Login, x.State, x.ReviewedAt})
		}
	}
	// Someone else's PR is theirs to merge, re-run or mark ready, unless a task
	// of the operator's has taken it on.
	if strings.EqualFold(p.Author, c.account) || len(c.tasks[key]) > 0 {
		repo, known := c.repos[strings.ToLower(p.Repo)]
		r.Actions = prActionsFor(p, repo, known)
	}
	return r
}

func (c *prRowCtx) rows(prs []PullRequest, view string) []prRow {
	out := make([]prRow, len(prs))
	for i, p := range prs {
		out[i] = c.row(p, view)
	}
	return out
}

// plainRows are PRs as rows with nothing worked out.
func plainRows(prs []PullRequest) []prRow {
	out := make([]prRow, len(prs))
	for i, p := range prs {
		out[i] = prRow{PullRequest: p}
	}
	return out
}

// isBot is whether a reviewer is a bot: GitHub says so, its login ends in
// [bot], or the operator listed it (GitHub Apps that show up as users).
func (r PRReviewer) isBot(extra map[string]bool) bool {
	l := strings.ToLower(r.Login)
	return r.Bot || strings.HasSuffix(l, "[bot]") || extra[l]
}

// prPeople separates the people on a PR from the bots. Asked are people whose
// review is pending; Said are people's latest reviews that count (a comment,
// changes requested or an approval, not a dismissed one); Bots are bots'.
// The PR's author reviewing their own PR is neither.
type prPeople struct {
	Asked, Said, Bots []PRReviewer
}

func reviewPeople(p PullRequest, bots map[string]bool) prPeople {
	var out prPeople
	for _, r := range p.Reviewers {
		if strings.EqualFold(r.Login, p.Author) {
			continue
		}
		if r.isBot(bots) {
			if r.State != "" && r.State != "dismissed" {
				out.Bots = append(out.Bots, r)
			}
			continue
		}
		if r.Requested {
			out.Asked = append(out.Asked, r)
		}
		if r.State != "" && r.State != "dismissed" {
			out.Said = append(out.Said, r)
		}
	}
	sort.SliceStable(out.Said, func(i, j int) bool { return out.Said[i].ReviewedAt > out.Said[j].ReviewedAt })
	return out
}

// waitingOn are the people asked to review who have not been answered since:
// no person has reviewed after their request.
func (pp prPeople) waitingOn(p PullRequest) []PRReviewer {
	var out []PRReviewer
	for _, a := range pp.Asked {
		since := a.RequestedAt
		if since == "" {
			since = p.CreatedAt
		}
		answered := false
		for _, s := range pp.Said {
			if s.ReviewedAt > since {
				answered = true
			}
		}
		if !answered {
			out = append(out, a)
		}
	}
	return out
}

// prTasks are the tasks that link each PR ("owner/repo#N" in lower case), live
// ones first and the newest link first.
func (s *Store) prTasks(ctx context.Context) map[string][]prTask {
	out := map[string][]prTask{}
	rows, err := s.db.QueryContext(ctx, `SELECT l.repo, l.number, t.id, t.name, coalesce(t.project_id, ''), coalesce(p.name, ''), t.status = 'active' FROM task_prs l JOIN tasks t ON t.id = l.task_id
		LEFT JOIN projects p ON p.id = t.project_id WHERE l.unlinked_at IS NULL ORDER BY t.status = 'active' DESC, l.linked_at DESC`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var r PRRef
		var t prTask
		if rows.Scan(&r.Repo, &r.Number, &t.ID, &t.Name, &t.ProjectID, &t.ProjectName, &t.Active) == nil {
			k := strings.ToLower(r.String())
			out[k] = append(out[k], t)
		}
	}
	return out
}

// prRelations finds, among the open PRs, which are stacked on another (their
// base branch is the head of one in the same repo) and which pair with one in
// another repo (linked to the same task, with the same head branch name).
func prRelations(open []PullRequest, tasks map[string][]prTask) map[string]prRels {
	out := map[string]prRels{}
	heads := map[string][]PullRequest{}
	byTask := map[string][]PullRequest{}
	headKey := func(repo, branch string) string { return strings.ToLower(repo) + " " + branch }
	for _, p := range open {
		if p.State != "open" {
			continue
		}
		// A head the same as its base is a fork's main: nothing stacks on it.
		if p.HeadRef != "" && p.HeadRef != p.BaseRef {
			heads[headKey(p.Repo, p.HeadRef)] = append(heads[headKey(p.Repo, p.HeadRef)], p)
		}
		for _, t := range tasks[strings.ToLower(p.Ref().String())] {
			byTask[t.ID] = append(byTask[t.ID], p)
		}
	}
	for _, p := range open {
		if p.State != "open" {
			continue
		}
		key := strings.ToLower(p.Ref().String())
		var rel prRels
		if p.BaseRef != "" {
			for _, q := range heads[headKey(p.Repo, p.BaseRef)] {
				if q.Number != p.Number && (rel.StackedOn == nil || q.CreatedAt > rel.StackedOn.CreatedAt) {
					q := q
					rel.StackedOn = &q
				}
			}
		}
		seen := map[string]bool{}
		for _, t := range tasks[key] {
			for _, q := range byTask[t.ID] {
				qk := strings.ToLower(q.Ref().String())
				if !strings.EqualFold(q.Repo, p.Repo) && p.HeadRef != "" && q.HeadRef == p.HeadRef && !seen[qk] {
					seen[qk] = true
					rel.Pairs = append(rel.Pairs, q)
				}
			}
		}
		sort.SliceStable(rel.Pairs, func(i, j int) bool { return rel.Pairs[i].Ref().String() < rel.Pairs[j].Ref().String() })
		if rel.StackedOn != nil || len(rel.Pairs) > 0 {
			out[key] = rel
		}
	}
	return out
}

// arrangeRows keeps a list's order except that a PR stacked on another one in
// the list sits right under it, and PRs that pair sit together at the place
// of the first of them.
func arrangeRows(rows []prRow) []prRow {
	if len(rows) < 2 {
		return rows
	}
	at := map[string]int{}
	for i, r := range rows {
		at[r.key()] = i
	}
	stackedHere := func(r prRow) bool {
		j, ok := at[r.baseKey]
		return ok && r.baseKey != "" && j != at[r.key()]
	}
	done := make([]bool, len(rows))
	out := make([]prRow, 0, len(rows))
	var place func(i, depth int)
	place = func(i, depth int) {
		if done[i] {
			return
		}
		done[i] = true
		r := rows[i]
		r.Under = depth > 0
		out = append(out, r)
		for _, k := range r.pairKeys {
			if j, ok := at[k]; ok && !done[j] && !stackedHere(rows[j]) {
				place(j, depth)
			}
		}
		for j, c := range rows {
			if !done[j] && c.baseKey == r.key() {
				place(j, depth+1)
			}
		}
	}
	for i, r := range rows {
		if !stackedHere(r) {
			place(i, 0)
		}
	}
	for i := range rows {
		place(i, 0)
	}
	return out
}

// An action the operator can take on a PR from its row. Each asks first: the
// row shows Ask with a confirming button, and only that one sends anything.
type prAction struct {
	Key     string
	Label   string
	Ask     string
	Confirm string
	// Method is the merge method a merge or auto-merge will use; empty for a
	// merge queue, which has its own.
	Method string
	Quiet  bool
	// Runs are the workflow runs a re-run covers.
	Runs []string
}

var actionsRunRe = regexp.MustCompile(`/actions/runs/([0-9]+)`)

// maxRerunRuns keeps one click from restarting a whole pipeline's worth of runs.
const maxRerunRuns = 5

// failedRuns are the workflow runs of the failing checks, from their details
// URLs, each once.
func failedRuns(p PullRequest) []string {
	var runs []string
	for _, c := range p.FailingChecks {
		if c.State != "failure" {
			continue
		}
		if m := actionsRunRe.FindStringSubmatch(c.URL); m != nil && !contains(runs, m[1]) && len(runs) < maxRerunRuns {
			runs = append(runs, m[1])
		}
	}
	return runs
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// mergeMethod is the method a merge uses: squash if the repo allows it, else
// a merge commit, else rebase; empty when it allows none.
func mergeMethod(r PRRepo) string {
	switch {
	case r.Squash:
		return "squash"
	case r.Merge:
		return "merge"
	case r.Rebase:
		return "rebase"
	}
	return ""
}

func mergeLabel(method string) (label, ask string) {
	switch method {
	case "squash":
		return "Squash and merge", "Squash and merge %s?"
	case "rebase":
		return "Rebase and merge", "Rebase and merge %s?"
	}
	return "Merge", "Merge %s with a merge commit?"
}

// prActionsFor is what the operator may do to a PR as the last sync saw it.
// Nothing here goes round a protection: a merge is offered only when GitHub
// calls the PR clean, and never with administrator rights.
func prActionsFor(p PullRequest, repo PRRepo, known bool) []prAction {
	if p.SyncedAt == "" || p.State != "open" {
		return nil
	}
	ref := repoName(p.Repo) + "#" + strconv.Itoa(p.Number)
	var out []prAction
	if p.Draft {
		return append(out, prAction{Key: "ready", Label: "Ready for review", Ask: "Mark " + ref + " ready for review?", Confirm: "Ready for review"})
	}
	if p.InQueue {
		// GitHub's own page is where a queued PR is taken out: gh has no
		// command that does.
		return nil
	}
	approved := p.Review == "approved"
	noReviewNeeded := p.Review == "none" && p.MergeState == "clean"
	mergeableNow := p.Mergeable == "mergeable" && (p.MergeState == "clean" || p.MergeState == "has_hooks") &&
		(approved || noReviewNeeded) && (p.Checks == "success" || p.Checks == "none")
	switch {
	case p.AutoMerge != "":
		out = append(out, prAction{Key: "disable-auto", Label: "Cancel auto-merge", Ask: "Turn off auto-merge of " + ref + "?", Confirm: "Turn off", Quiet: true})
	case known && mergeableNow && p.QueueRequired:
		out = append(out, prAction{Key: "queue", Label: "Add to merge queue", Ask: "Add " + ref + " to the merge queue?", Confirm: "Add to queue"})
	case known && mergeableNow && mergeMethod(repo) != "":
		m := mergeMethod(repo)
		label, ask := mergeLabel(m)
		out = append(out, prAction{Key: "merge", Label: label, Ask: fmt.Sprintf(ask, ref), Confirm: "Merge", Method: m})
	case known && repo.AutoMerge && approved && p.Checks == "pending" && p.Mergeable != "conflicting":
		if p.QueueRequired {
			out = append(out, prAction{Key: "auto", Label: "Merge when checks pass", Ask: "Add " + ref + " to the merge queue once its checks pass?", Confirm: "Turn on"})
		} else if m := mergeMethod(repo); m != "" {
			out = append(out, prAction{Key: "auto", Label: "Auto-merge", Method: m,
				Ask: fmt.Sprintf("Merge %s (%s) automatically once its checks pass?", ref, m), Confirm: "Turn on auto-merge"})
		}
	}
	if p.MergeState == "behind" {
		out = append(out, prAction{Key: "update", Label: "Update branch", Ask: "Update the branch of " + ref + " with " + p.BaseRef + "?", Confirm: "Update branch", Quiet: true})
	}
	if runs := failedRuns(p); p.Checks == "failure" && len(runs) > 0 {
		ask := "Re-run the failed checks of " + ref + "?"
		if len(runs) > 1 {
			ask = "Re-run the failed checks of " + ref + " (" + strconv.Itoa(len(runs)) + " workflow runs)?"
		}
		out = append(out, prAction{Key: "rerun", Label: "Re-run failed checks", Ask: ask, Confirm: "Re-run", Quiet: true, Runs: runs})
	}
	return out
}

func findAction(as []prAction, key string) (prAction, bool) {
	for _, a := range as {
		if a.Key == key {
			return a, true
		}
	}
	return prAction{}, false
}

// ghArgs are the gh commands an action runs, in order. The head commit the
// operator saw travels with a merge, so a push in between is refused by
// GitHub; --admin is never passed.
func (a prAction) ghArgs(p PullRequest) [][]string {
	repo, n := []string{"-R", p.Repo}, strconv.Itoa(p.Number)
	merge := func(extra ...string) []string {
		args := append([]string{"pr", "merge", n}, extra...)
		if p.HeadOID != "" {
			args = append(args, "--match-head-commit", p.HeadOID)
		}
		return append(args, repo...)
	}
	switch a.Key {
	case "merge":
		return [][]string{merge("--" + a.Method)}
	case "queue":
		return [][]string{merge()}
	case "auto":
		if a.Method == "" {
			return [][]string{merge()}
		}
		return [][]string{merge("--auto", "--"+a.Method)}
	case "disable-auto":
		return [][]string{append([]string{"pr", "merge", n, "--disable-auto"}, repo...)}
	case "update":
		return [][]string{append([]string{"pr", "update-branch", n}, repo...)}
	case "ready":
		return [][]string{append([]string{"pr", "ready", n}, repo...)}
	case "rerun":
		var out [][]string
		for _, run := range a.Runs {
			out = append(out, append([]string{"run", "rerun", run, "--failed"}, repo...))
		}
		return out
	}
	return nil
}

// ghMessage is what gh said when it refused, on one line.
func ghMessage(err error) string {
	var ge *ghError
	msg := err.Error()
	if errors.As(err, &ge) && ge.stderr != "" {
		msg = ge.stderr
	}
	msg = strings.Join(strings.Fields(msg), " ")
	if len(msg) > 400 {
		msg = msg[:400] + "..."
	}
	return msg
}

// ghDown is gh itself not working, as against GitHub refusing a request.
func ghDown(err error) bool {
	l := strings.ToLower(err.Error())
	return errors.Is(err, errGHMissing) || ghNotLoggedIn(err) || strings.Contains(l, "rate limit") || strings.Contains(l, "http 5")
}

// runGH runs one action's gh command through the server's runner and records
// the call among the tools'; GitHub refusing it is not the tool failing.
func (p *prSyncer) runGH(ctx context.Context, op string, args []string) error {
	start := time.Now()
	_, err := p.gh(ctx, args...)
	run := ToolRun{Tool: "gh", Op: op, Started: start}
	switch {
	case err == nil:
	case ghDown(err):
		run.Err = err
	default:
		run.Note = ghMessage(err)
	}
	_ = p.store.RecordToolRun(ctx, run)
	return err
}

var prViews = map[string]bool{"page": true, "attn": true, "open": true, "opengrp": true, "review": true, "inbox": true, "task": true, "project": true}

// prRowFor is a PR's row as the page draws it in a view, with the reason it
// is there when the view is a list of those needing the operator.
func (s *Server) prRowFor(ctx context.Context, rc *prRowCtx, p PullRequest, view string) prRow {
	row := rc.row(p, view)
	switch view {
	case "attn", "open", "opengrp":
		if a, ok := attentionOf(p, time.Now(), s.store.PRSettings(ctx)); ok {
			row.Why, row.Level, row.Note = a.Why, a.Level, a.Note
		}
	case "review":
		if login := s.store.GHAccount(ctx); p.WaitingFor(login) {
			since := p.RequestedAt(login)
			row.Why, row.Level = "requested "+dur(since)+" ago", "review"
		}
	}
	return row
}

// uiPRAction does what the operator confirmed on a PR's row: merge it, turn
// auto-merge on or off, update its branch, mark it ready, re-run its failed
// checks. It is the operator's alone, from the panel: a request that comes
// from an agent session is refused. Nothing is sent to GitHub until the
// request says it is confirmed; then the PR is read again first, so what runs
// is what is true now, and read again after, so the row shows what happened.
func (s *Server) uiPRAction(w http.ResponseWriter, r *http.Request) {
	if actor(Scope{SessionID: strings.TrimSpace(r.Header.Get("X-Iwork-Session"))}) == "agent" {
		http.Error(w, "Only the operator changes a pull request, from the panel.", http.StatusForbidden)
		return
	}
	ctx := r.Context()
	ref := PRRef{Repo: r.PathValue("owner") + "/" + r.PathValue("repo")}
	n, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || n <= 0 || !repoOwnRe.MatchString(ref.Repo) {
		s.uiError(w, r, 404, "Not a pull request.")
		return
	}
	ref.Number = n
	key := r.PathValue("action")
	view := r.FormValue("view")
	if !prViews[view] {
		view = "page"
	}
	pr, err := s.store.PR(ctx, ref)
	if err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	open, _ := s.store.PRs(ctx, PRFilter{State: "open"})
	rc := s.newRowCtx(ctx, open)
	name := repoName(pr.Repo) + "#" + strconv.Itoa(pr.Number)
	if _, ok := findAction(rc.row(pr, view).Actions, key); !ok {
		refuse(w, r, http.StatusConflict, name+" cannot be done that way now ("+pr.Summary()+"). The page will show what can be.", "/prs")
		return
	}
	if r.FormValue("confirm") != "1" {
		row := s.prRowFor(ctx, rc, pr, view)
		row.Open = key
		s.fragment(w, "prrow", row)
		return
	}
	syncer := s.store.prSync
	if syncer == nil {
		refuse(w, r, http.StatusServiceUnavailable, "gh is not set up on this server.", "/prs")
		return
	}
	fresh, err := syncer.refresh(ctx, ref)
	if err != nil {
		msg := "Could not check " + name + " with GitHub first, so nothing was done: " + ghMessage(err)
		_ = s.store.RecordToolRun(ctx, ToolRun{Tool: "gh", Op: key + " " + name, Started: time.Now(), Note: msg})
		refuse(w, r, http.StatusBadGateway, msg, "/prs")
		return
	}
	freshOpen, _ := s.store.PRs(ctx, PRFilter{State: "open"})
	rc = s.newRowCtx(ctx, freshOpen)
	act, ok := findAction(rc.row(fresh, view).Actions, key)
	if !ok || r.FormValue("method") != act.Method {
		msg := name + " changed since it was shown (" + fresh.Summary() + "), so nothing was done."
		_ = s.store.RecordToolRun(ctx, ToolRun{Tool: "gh", Op: key + " " + name, Started: time.Now(), Note: msg})
		refuse(w, r, http.StatusConflict, msg, "/prs")
		return
	}
	for _, args := range act.ghArgs(fresh) {
		if err := syncer.runGH(ctx, act.Key+" "+name, args); err != nil {
			_, _ = syncer.refresh(ctx, ref)
			refuse(w, r, http.StatusBadGateway, ghMessage(err), "/prs")
			return
		}
	}
	after, err := syncer.refresh(ctx, ref)
	if err != nil {
		after = fresh
	}
	if background(r) {
		s.fragment(w, "prrow", s.prRowFor(ctx, rc, after, view))
		return
	}
	back(w, r, "/prs")
}
