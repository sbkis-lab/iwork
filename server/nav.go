package main

import (
	"context"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Activity is when each live task and each project last saw something
// happen: an entry, a todo, or an agent starting, changing state or ending.
func (s *Store) Activity(ctx context.Context) (tasks, projects map[string]string, err error) {
	tasks, projects = map[string]string{}, map[string]string{}
	rows, err := s.db.QueryContext(ctx, `SELECT 't', t.id, max(t.created_at,
			coalesce((SELECT max(at) FROM log_entries WHERE task_id = t.id), ''),
			coalesce((SELECT max(created_at) FROM todos WHERE task_id = t.id), ''),
			coalesce((SELECT max(coalesce(ended_at, state_at)) FROM sessions WHERE task_id = t.id), ''))
		FROM tasks t WHERE t.status = 'active'
		UNION ALL
		SELECT 'p', p.id, max(p.created_at,
			coalesce((SELECT max(at) FROM log_entries WHERE project_id = p.id), ''),
			coalesce((SELECT max(created_at) FROM todos WHERE project_id = p.id), ''),
			coalesce((SELECT max(coalesce(ended_at, state_at)) FROM sessions WHERE project_id = p.id), ''))
		FROM projects p WHERE p.archived_at IS NULL`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var kind, id, at string
		if err := rows.Scan(&kind, &id, &at); err != nil {
			return nil, nil, err
		}
		if kind == "t" {
			tasks[id] = at
		} else {
			projects[id] = at
		}
	}
	return tasks, projects, rows.Err()
}

// NewestEntries is the newest active entry of each project, whichever of its
// tasks recorded it, keyed by "p:" and the project id; and of each task, keyed
// by its id.
func (s *Store) NewestEntries(ctx context.Context, projectIDs, taskIDs []string) (map[string]LogEntry, error) {
	out := map[string]LogEntry{}
	for _, by := range []struct {
		col string
		ids []string
	}{{"project_id", projectIDs}, {"task_id", taskIDs}} {
		if len(by.ids) == 0 {
			continue
		}
		args := make([]any, len(by.ids))
		for i, id := range by.ids {
			args[i] = id
		}
		es, err := s.queryLog(ctx, "WHERE e.id IN (SELECT max(id) FROM log_entries WHERE status = 'active' AND "+by.col+
			" IN ("+placeholders(len(by.ids))+") GROUP BY "+by.col+")", args...)
		if err != nil {
			return nil, err
		}
		for _, e := range es {
			if by.col == "project_id" {
				out["p:"+e.ProjectID] = e
			} else {
				out[e.TaskID] = e
			}
		}
	}
	return out, nil
}

// FindTodos are open todos whose handle starts with q or whose text holds it,
// handle matches first.
func (s *Store) FindTodos(ctx context.Context, q string, limit int) ([]Todo, error) {
	return s.queryTodos(ctx, `WHERE d.status = 'open' AND (substr(d.handle, 1, length(?1)) = lower(?1) OR instr(lower(d.text), lower(?1)) > 0)
		ORDER BY substr(d.handle, 1, length(?1)) = lower(?1) DESC, d.id DESC LIMIT ?2`, q, limit)
}

func (s *Store) OpenTodoCount(ctx context.Context) int {
	var n int
	_ = s.db.QueryRowContext(ctx, `SELECT count(*) FROM todos WHERE status = 'open'`).Scan(&n)
	return n
}

// unit is a project, a task or a project's master as the sidebar, Active work
// and the switcher show it.
type unit struct {
	Kind        string // project, task or master
	ID          string
	Name        string
	ProjectID   string
	ProjectName string
	// waiting, working, idle, or empty when no agent runs.
	State string
	// Needs is what waits on the operator: agents waiting, ready follow-ups
	// and open decide todos.
	Needs   int
	Waiting int
	LastAt  string
	Live    int
	// A project's master and live tasks, waiting first.
	Tasks []unit

	Current bool
	// Here is the page itself, not just the project a page is in.
	Here  bool
	Open  bool
	Shown []unit
	More  int
}

func (u unit) URL() string {
	if u.Kind == "task" {
		return "/t/" + u.ID
	}
	return "/p/" + u.ProjectID
}

// sortUnits puts whatever waits on the operator first, then the most recently
// active.
func sortUnits(us []unit) {
	sort.SliceStable(us, func(i, j int) bool {
		if (us[i].Needs > 0) != (us[j].Needs > 0) {
			return us[i].Needs > 0
		}
		return us[i].LastAt > us[j].LastAt
	})
}

func countState(ss []Session, state string) int {
	n := 0
	for _, x := range ss {
		if x.State == state {
			n++
		}
	}
	return n
}

// board is everything that says where work stands, read once per request and
// shared by the sidebar, Now, the switcher and "next waiting".
type board struct {
	now       time.Time
	Sessions  []Session
	All       []Project
	Projects  []unit
	Loose     []unit
	Decide    []Todo
	Ready     []Todo
	Tools     []ToolStatus
	NeedTools []ToolStatus
	Attention []prAttention
	// Proposals are the assistant's, waiting for Start or Discard.
	Proposals []AssistantAction
	// Reviews wait for the review of Account, the GitHub login this
	// machine's gh runs as.
	Reviews   []prAttention
	Account   string
	Queue     []Todo
	OpenTodos int
	AgentDocs int
}

func (s *Server) board(ctx context.Context) (*board, error) {
	st := s.store
	b := &board{now: st.now()}
	var err error
	if b.Sessions, err = s.liveSessions(ctx, SessionFilter{}); err != nil {
		return nil, err
	}
	if b.All, err = st.Projects(ctx, false); err != nil {
		return nil, err
	}
	tasks, err := st.Tasks(ctx, TaskFilter{Status: "active"})
	if err != nil {
		return nil, err
	}
	taskAt, projectAt, err := st.Activity(ctx)
	if err != nil {
		return nil, err
	}
	b.Decide = s.decideTodos(ctx, "")
	b.Ready, _ = st.ReadyFollowUps(ctx, "", "")
	b.Tools, _ = st.ToolStatuses(ctx, "")
	b.NeedTools = toolsNeedingYou(b.Tools)
	b.Account = st.GHAccount(ctx)
	b.Reviews = s.reviewsWaiting(ctx, b.Account)
	b.Attention = s.prsNeedingAttention(ctx)
	b.Proposals = s.proposals(ctx)
	b.Queue, _ = st.Queue(ctx, QueueFilter{})
	b.OpenTodos = st.OpenTodoCount(ctx)
	b.AgentDocs = st.AgentDocCount(ctx)

	needs := map[string]int{}
	for _, ts := range [][]Todo{b.Decide, b.Ready} {
		for _, t := range ts {
			if t.ProjectID != "" {
				needs["p:"+t.ProjectID]++
			}
			if t.TaskID != "" {
				needs[t.TaskID]++
			}
		}
	}
	byTask, byProject := map[string][]Session{}, map[string][]Session{}
	for _, x := range b.Sessions {
		if x.ProjectID != "" {
			byProject[x.ProjectID] = append(byProject[x.ProjectID], x)
		}
		if x.TaskID != "" {
			byTask[x.TaskID] = append(byTask[x.TaskID], x)
		}
	}
	live := map[string][]unit{}
	for _, t := range tasks {
		ss := byTask[t.ID]
		u := unit{Kind: "task", ID: t.ID, Name: t.Name, ProjectID: t.ProjectID, ProjectName: t.ProjectName,
			State: combineState(ss), Waiting: countState(ss, "waiting"), LastAt: taskAt[t.ID]}
		u.Needs = u.Waiting + needs[t.ID]
		if t.ProjectID == "" {
			b.Loose = append(b.Loose, u)
		} else {
			live[t.ProjectID] = append(live[t.ProjectID], u)
		}
	}
	for _, p := range b.All {
		ss := byProject[p.ID]
		u := unit{Kind: "project", ID: p.ID, Name: p.Name, ProjectID: p.ID, ProjectName: p.Name,
			State: combineState(ss), Waiting: countState(ss, "waiting"), LastAt: projectAt[p.ID], Live: len(live[p.ID])}
		u.Needs = u.Waiting + needs["p:"+p.ID]
		kids := live[p.ID]
		for _, x := range ss {
			if x.Role == "master" {
				m := unit{Kind: "master", ID: p.ID, Name: "master", ProjectID: p.ID, ProjectName: p.Name, State: x.State, LastAt: x.StateAt}
				if x.State == "waiting" {
					m.Waiting, m.Needs = 1, 1
				}
				kids = append(kids, m)
				break
			}
		}
		sortUnits(kids)
		u.Tasks = kids
		b.Projects = append(b.Projects, u)
	}
	sortUnits(b.Projects)
	sortUnits(b.Loose)
	return b, nil
}

const quietAfter = 14 * 24 * time.Hour

// quiet is a project with nothing live, nothing waiting and nothing done in
// two weeks: the sidebar folds those away.
func (b *board) quiet(u unit) bool {
	return u.Needs == 0 && len(u.Tasks) == 0 && u.LastAt < b.now.Add(-quietAfter).UTC().Format(time.RFC3339)
}

// PRCount is the PRs that need the operator: those to look at and those
// waiting for their review.
func (b *board) PRCount() int { return len(b.Attention) + len(b.Reviews) }

// NeedsYou is everything that waits on the operator, as Now's badge counts it.
func (b *board) NeedsYou() int {
	return countState(b.Sessions, "waiting") + len(b.Decide) + len(b.Ready) + len(b.NeedTools) + len(b.Proposals)
}

// liveTasks are every live task, in or outside a project, waiting first.
func (b *board) liveTasks() []unit {
	var out []unit
	for _, p := range b.Projects {
		for _, t := range p.Tasks {
			if t.Kind == "task" {
				out = append(out, t)
			}
		}
	}
	out = append(out, b.Loose...)
	sortUnits(out)
	return out
}

func (b *board) project(id string) (unit, bool) {
	if b == nil || id == "" {
		return unit{}, false
	}
	for _, p := range b.Projects {
		if p.ID == id {
			return p, true
		}
	}
	return unit{}, false
}

type navView struct {
	Path      string
	Projects  []unit
	Quiet     []unit
	QuietOpen bool
	Loose     []unit
	Older     []unit
	OlderOpen bool
	NowCount  int
	Queue     int
	PRs       int
	Todos     int
	AgentDocs int
	Spawn     bool
	Memories  bool
	// The query the sidebar refreshes itself with.
	Refresh string
}

const (
	navTasksShown = 8
	navLooseShown = 8
)

// shown is how many of us, sorted waiting first, a list shows before folding
// the rest away: at least n, and never one that waits on the operator.
func shown(us []unit, n int) int {
	k := 0
	for k < len(us) && us[k].Needs > 0 {
		k++
	}
	return min(len(us), max(n, k))
}

// nav is the sidebar for a page: projectID and taskID are the page's, marked
// current and opened.
func (b *board) nav(path, projectID, taskID string) navView {
	v := navView{Path: path, NowCount: b.NeedsYou(), Queue: len(b.Queue), PRs: b.PRCount(), Todos: b.OpenTodos, AgentDocs: b.AgentDocs}
	for _, p := range b.Projects {
		p.Current = p.ID == projectID
		p.Here = p.Current && taskID == ""
		p.Open = p.Current
		p.Tasks = append([]unit(nil), p.Tasks...)
		for i := range p.Tasks {
			p.Tasks[i].Current = taskID != "" && p.Tasks[i].Kind == "task" && p.Tasks[i].ID == taskID
		}
		n := shown(p.Tasks, navTasksShown)
		p.Shown, p.More = p.Tasks[:n], len(p.Tasks)-n
		if b.quiet(p) {
			v.Quiet = append(v.Quiet, p)
			v.QuietOpen = v.QuietOpen || p.Current
		} else {
			v.Projects = append(v.Projects, p)
		}
	}
	loose := append([]unit(nil), b.Loose...)
	for i := range loose {
		loose[i].Current = loose[i].ID == taskID
	}
	n := shown(loose, navLooseShown)
	v.Loose, v.Older = loose[:n], loose[n:]
	for _, t := range v.Older {
		v.OlderOpen = v.OlderOpen || t.Current
	}
	q := []string{"path=" + url.QueryEscape(path)}
	if projectID != "" {
		q = append(q, "project="+url.QueryEscape(projectID))
	}
	if taskID != "" {
		q = append(q, "task="+url.QueryEscape(taskID))
	}
	v.Refresh = strings.Join(q, "&")
	return v
}

// waitingThing is one stop of "next waiting".
type waitingThing struct {
	URL, Label, What string
}

// waitingList is what waits on the operator in the order "next waiting" walks
// it: agents waiting longest first, then ready follow-ups, then decide todos,
// one stop per page.
func (b *board) waitingList() []waitingThing {
	var out []waitingThing
	seen := map[string]bool{}
	add := func(w waitingThing) {
		if !seen[w.URL] {
			seen[w.URL] = true
			out = append(out, w)
		}
	}
	var ws []Session
	for _, x := range b.Sessions {
		if x.State == "waiting" {
			ws = append(ws, x)
		}
	}
	sort.SliceStable(ws, func(i, j int) bool { return ws[i].StateAt < ws[j].StateAt })
	for _, x := range ws {
		if x.Role == "master" {
			add(waitingThing{"/p/" + x.ProjectID, "master · " + x.ProjectName, "waiting " + dur(x.StateAt)})
		} else {
			add(waitingThing{"/t/" + x.TaskID, x.TaskName, "waiting " + dur(x.StateAt)})
		}
	}
	ready := append([]Todo(nil), b.Ready...)
	sort.SliceStable(ready, func(i, j int) bool { return ready[i].Gate.OpenedAt < ready[j].Gate.OpenedAt })
	for _, groups := range []struct {
		ts   []Todo
		what string
	}{{ready, "ready follow-up"}, {b.Decide, "decision for you"}} {
		for _, t := range groups.ts {
			if t.ProjectID != "" {
				add(waitingThing{"/p/" + t.ProjectID, t.ProjectName, groups.what})
			} else if t.TaskID != "" {
				add(waitingThing{"/t/" + t.TaskID, t.TaskName, groups.what})
			}
		}
	}
	return out
}

// next is the stop after the page at from, or the first one when from is not
// a stop; never from itself.
func (b *board) next(from string) (waitingThing, bool) {
	ws := b.waitingList()
	for i, w := range ws {
		if w.URL == from {
			if len(ws) == 1 {
				return waitingThing{}, false
			}
			return ws[(i+1)%len(ws)], true
		}
	}
	if len(ws) == 0 {
		return waitingThing{}, false
	}
	return ws[0], true
}

// uiNav is the sidebar alone, which refreshes itself on every change.
func (s *Server) uiNav(w http.ResponseWriter, r *http.Request) {
	b, err := s.board(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	q := r.URL.Query()
	s.fragment(w, "nav", s.navFor(b, q.Get("path"), q.Get("project"), q.Get("task")))
}

func (s *Server) navFor(b *board, path, projectID, taskID string) navView {
	v := b.nav(path, projectID, taskID)
	v.Spawn = s.config.AllowSpawn && s.config.IworkBin != ""
	v.Memories = s.config.ClaudeDir != ""
	return v
}

// uiNext goes to the next thing waiting on the operator after the page at
// from.
func (s *Server) uiNext(w http.ResponseWriter, r *http.Request) {
	b, err := s.board(r.Context())
	if err != nil {
		s.uiError(w, r, 500, err.Error())
		return
	}
	to, ok := b.next(r.URL.Query().Get("from"))
	if !ok {
		flash(w, r, "Nothing else is waiting on you.")
		to.URL = "/"
	}
	http.Redirect(w, r, to.URL, http.StatusSeeOther)
}

type switchItem struct {
	Kind     string `json:"kind"`
	Label    string `json:"label"`
	Sub      string `json:"sub,omitempty"`
	URL      string `json:"url"`
	State    string `json:"state,omitempty"`
	Needs    int    `json:"needs,omitempty"`
	External bool   `json:"external,omitempty"`
}

const (
	switchProjects = 8
	switchTasks    = 10
	switchPRs      = 8
	switchTodos    = 8
)

// prefixFirst keeps the order of items but puts those whose label starts
// with q first.
func prefixFirst(items []switchItem, q string) {
	sort.SliceStable(items, func(i, j int) bool {
		return strings.HasPrefix(strings.ToLower(items[i].Label), q) && !strings.HasPrefix(strings.ToLower(items[j].Label), q)
	})
}

// textHead is the start of s as it is stored, up to its first line break, so
// a search for it finds s.
func textHead(s string, n int) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return runePrefix(s, n)
}

// apiSwitch is what the switcher (Cmd-K) lists for q: pages, projects, tasks
// (live ones first), pull requests and open todos whose name, number, title,
// handle or text holds it.
func (s *Server) apiSwitch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	b, err := s.board(ctx)
	if err != nil {
		fail(w, err, "switch")
		return
	}
	has := func(s string) bool { return strings.Contains(strings.ToLower(s), q) }
	items := []switchItem{}
	take := func(group []switchItem, n int) {
		prefixFirst(group, q)
		items = append(items, group[:min(n, len(group))]...)
	}
	if q != "" {
		var pages []switchItem
		for _, p := range [][2]string{{"Now", "/"}, {"Work queue", "/#queue"}, {"Pull requests", "/prs"}, {"Todos", "/todos"},
			{"Search", "/search"}, {"Memories", "/memories"}, {"Documents", "/docs"}, {"Templates", "/templates"}, {"Tools", "/tools"}} {
			if has(p[0]) {
				pages = append(pages, switchItem{Kind: "page", Label: p[0], URL: p[1]})
			}
		}
		take(pages, 4)
	}
	var projects []switchItem
	for _, p := range b.Projects {
		if has(p.Name) {
			projects = append(projects, switchItem{Kind: "project", Label: p.Name, Sub: plural(p.Live, "live task"), URL: p.URL(), State: p.State, Needs: p.Needs})
		}
	}
	take(projects, switchProjects)
	var tasks []switchItem
	for _, t := range b.liveTasks() {
		if has(t.Name) {
			sub := "outside projects"
			if t.ProjectName != "" {
				sub = t.ProjectName
			}
			tasks = append(tasks, switchItem{Kind: "task", Label: t.Name, Sub: sub, URL: t.URL(), State: t.State, Needs: t.Needs})
		}
	}
	if q != "" && len(tasks) < switchTasks {
		closed, _ := s.store.Tasks(ctx, TaskFilter{Status: "closed"})
		var old []switchItem
		for _, t := range closed {
			if has(t.Name) {
				sub := "closed " + ago(t.ClosedAt)
				if t.ProjectName != "" {
					sub = t.ProjectName + " · " + sub
				}
				old = append(old, switchItem{Kind: "task", Label: t.Name, Sub: sub, URL: "/t/" + t.ID, State: "closed"})
			}
		}
		prefixFirst(tasks, q)
		prefixFirst(old, q)
		tasks = append(tasks, old...)
		items = append(items, tasks[:min(switchTasks, len(tasks))]...)
	} else {
		take(tasks, switchTasks)
	}
	if q != "" {
		prs, _ := s.store.PRs(ctx, PRFilter{})
		linked := s.store.livePRTasks(ctx)
		var hits []switchItem
		for _, p := range prs {
			ref := repoName(p.Repo) + "#" + strconv.Itoa(p.Number)
			if !has(p.Repo+"#"+strconv.Itoa(p.Number)) && !has(p.Title) {
				continue
			}
			it := switchItem{Kind: "pr", Label: ref + " " + p.Title, Sub: p.Summary(), URL: prURL(p), State: p.State, External: true}
			if t, ok := linked[strings.ToLower(p.Ref().String())]; ok {
				it.Sub += " · " + t.Name
				it.URL, it.External = "/t/"+t.ID, false
			}
			hits = append(hits, it)
		}
		sort.SliceStable(hits, func(i, j int) bool { return hits[i].State == "open" && hits[j].State != "open" })
		items = append(items, hits[:min(switchPRs, len(hits))]...)

		todos, _ := s.store.FindTodos(ctx, q, switchTodos)
		for _, t := range todos {
			it := switchItem{Kind: "todo", Label: t.Handle + " " + oneLine(t.Text, 90), URL: "/t/" + t.TaskID}
			where := t.TaskName
			if t.ProjectID != "" {
				where = t.ProjectName
				it.URL = "/todos?project=" + url.QueryEscape(t.ProjectID) + "&q=" + url.QueryEscape(textHead(t.Text, 40))
			}
			it.Sub = strings.Join(nonEmpty(t.Kind, where), " · ")
			items = append(items, it)
		}
	}
	writeJSON(w, map[string]any{"items": items})
}

type prGroup struct {
	Name, URL, Kind string
	Tasks           []prTaskGroup
	Count           int
}

type prTaskGroup struct {
	Name, URL, State string
	PRs              []PullRequest
}

// uiPRs lists the PRs needing attention, then every open PR under the live
// task that links it and that task's project.
func (s *Server) uiPRs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	b, err := s.board(ctx)
	if err != nil {
		s.uiError(w, r, 500, err.Error())
		return
	}
	open, _ := s.store.PRs(ctx, PRFilter{State: "open"})
	linked := s.store.livePRTasks(ctx)
	byTask := map[string][]PullRequest{}
	var loose []PullRequest
	var reviewed []PullRequest
	for _, p := range open {
		t, isLinked := linked[strings.ToLower(p.Ref().String())]
		switch {
		case p.WaitingForYou:
		case isLinked:
			byTask[t.ID] = append(byTask[t.ID], p)
		case p.Yours != nil && p.Yours.State != "" && !strings.EqualFold(p.Author, b.Account):
			reviewed = append(reviewed, p)
		default:
			loose = append(loose, p)
		}
	}
	sort.SliceStable(reviewed, func(i, j int) bool { return reviewed[i].Yours.ReviewedAt > reviewed[j].Yours.ReviewedAt })
	var groups []prGroup
	add := func(g prGroup, tasks []unit) {
		for _, t := range tasks {
			if prs := byTask[t.ID]; t.Kind == "task" && len(prs) > 0 {
				g.Tasks = append(g.Tasks, prTaskGroup{t.Name, t.URL(), t.State, prs})
				g.Count += len(prs)
			}
		}
		if g.Count > 0 {
			groups = append(groups, g)
		}
	}
	for _, p := range b.Projects {
		add(prGroup{Name: p.Name, URL: p.URL(), Kind: "project"}, p.Tasks)
	}
	for _, t := range b.Loose {
		add(prGroup{Name: t.Name, URL: t.URL(), Kind: "task"}, []unit{t})
	}
	if len(loose) > 0 {
		groups = append(groups, prGroup{Name: "Not linked to a live task", Tasks: []prTaskGroup{{PRs: loose}}, Count: len(loose)})
	}
	all := r.URL.Query().Get("all") == "1"
	older := 0
	reviews := recentFirst(b.Reviews, all, &older, func(a prAttention) string { return a.CreatedAt })
	attention := recentFirst(b.Attention, all, &older, func(a prAttention) string { return a.CreatedAt })
	reviewed = recentFirst(reviewed, all, &older, func(p PullRequest) string { return p.CreatedAt })
	var shown []prGroup
	for _, g := range groups {
		g.Count = 0
		var tasks []prTaskGroup
		for _, t := range g.Tasks {
			if t.PRs = recentFirst(t.PRs, all, &older, func(p PullRequest) string { return p.CreatedAt }); len(t.PRs) > 0 {
				tasks = append(tasks, t)
				g.Count += len(t.PRs)
			}
		}
		if g.Tasks = tasks; g.Count > 0 {
			shown = append(shown, g)
		}
	}
	s.render(w, r, "prs", pageData{"Title": "Pull requests", "Attention": attention, "Reviews": reviews, "Reviewed": reviewed, "Account": b.Account, "Groups": shown, "Open": len(open),
		"All": all, "Older": older, "RecentDays": prRecentDays, "Sync": s.store.PRSyncStatus(), "board": b})
}

// PRs opened longer ago than this are usually waiting on something else (a
// discussion, another reviewer), so the PR page leaves them out until asked.
const prRecentDays = 7

// recentFirst is newest first by when the PR was opened; unless all, it drops
// those opened more than prRecentDays ago and counts them in older.
func recentFirst[T any](items []T, all bool, older *int, created func(T) string) []T {
	cutoff := time.Now().AddDate(0, 0, -prRecentDays)
	var out []T
	for _, it := range items {
		if t, err := time.Parse(time.RFC3339, created(it)); !all && err == nil && t.Before(cutoff) {
			*older++
			continue
		}
		out = append(out, it)
	}
	sort.SliceStable(out, func(i, j int) bool { return created(out[i]) > created(out[j]) })
	return out
}
