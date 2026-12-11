package main

import (
	"cmp"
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
	// Quiet says what its idle agents wait on ("waiting on CI
	// (rent-api#4492)"), the waits on others before the idle ones; QuietMore
	// counts those not listed.
	Quiet     []quietLine
	QuietMore int
	LastAt    string
	Live      int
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

// sortUnits puts whatever waits on the operator first, then what is at work,
// then the most recently active.
func sortUnits(us []unit) {
	sort.SliceStable(us, func(i, j int) bool {
		if (us[i].Needs > 0) != (us[j].Needs > 0) {
			return us[i].Needs > 0
		}
		if us[i].busy() != us[j].busy() {
			return us[i].busy()
		}
		return us[i].LastAt > us[j].LastAt
	})
}

func (u unit) busy() bool { return u.State == "working" || u.State == "background" }

type quietLine struct {
	Who, Label, Tip string
}

const quietShown = 3

// quietOf is what the idle sessions that do not wait on the operator wait on.
// A wait on something is worth more than being idle, so those come first.
func quietOf(ss []Session) (lines []quietLine, more int) {
	var waits, idle []quietLine
	for _, x := range ss {
		if x.State != "idle" || x.Attn == nil || x.Attn.Needs {
			continue
		}
		who := x.TaskName
		switch x.Role {
		case "master":
			who = "master"
		case "project":
			who = "project session"
		}
		l := quietLine{who, x.Attn.Label, x.Attn.Tip}
		if x.Attn.Kind == kindExternal {
			waits = append(waits, l)
		} else {
			idle = append(idle, l)
		}
	}
	lines = append(waits, idle...)
	if len(lines) > quietShown {
		more, lines = len(lines)-quietShown, lines[:quietShown]
	}
	return lines, more
}

// sessionWho names a session of no task: the project's master, or a plain
// session in its workspace.
func sessionWho(x Session) string {
	if x.Role == "project" {
		return "project session"
	}
	return "master"
}

// countNeeds is how many of the sessions wait on the operator.
func countNeeds(ss []Session) int {
	n := 0
	for _, x := range ss {
		if x.Needs() {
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
	// AttentionOlder and ReviewsOlder are those opened before the PR window,
	// which neither the badge nor the counter counts.
	AttentionOlder []prAttention
	ReviewsOlder   []prAttention
	Set            PRSettings
	// Open is every open PR, and Rows what builds their rows.
	Open []PullRequest
	Rows *prRowCtx
	// Proposals are the assistant's, waiting for Start or Discard.
	Proposals []AssistantAction
	// Asked are the open questions of sessions that are no longer running.
	Asked []QuestionItem
	// Held are the agents whose terminal must be answered before a message
	// can be typed into it.
	Held []heldRow
	// NoMaster are the projects whose tasks have agents running and that
	// have no master.
	NoMaster []masterless
	// Reviews wait for the review of Account, the GitHub login this
	// machine's gh runs as.
	Reviews      []prAttention
	Account      string
	Queue        []Todo
	OpenTodos    int
	AgentDocs    int
	Triages      int
	ReviewsReady int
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
	b.Set = st.PRSettings(ctx)
	b.Open, _ = st.PRs(ctx, PRFilter{State: "open"})
	b.Rows = s.newRowCtx(ctx, b.Open)
	moved := func(a prAttention) string { return lastMoved(a.PullRequest) }
	b.Reviews, b.ReviewsOlder = windowSplit(s.reviewsWaiting(ctx, b.Account, b.Rows), b.Set.WindowDays, moved)
	b.Attention, b.AttentionOlder = windowSplit(s.prsNeedingAttention(ctx, b.Open, b.Rows, b.Set), b.Set.WindowDays, moved)
	b.Proposals = s.proposals(ctx)
	b.Asked = s.endedQuestions(ctx, b.Sessions)
	b.Held = s.heldRows(ctx)
	b.NoMaster = masterlessProjects(b.All, b.Sessions)
	b.Queue, _ = st.Queue(ctx, QueueFilter{})
	b.OpenTodos = st.OpenTodoCount(ctx)
	b.AgentDocs = st.AgentDocCount(ctx)
	b.Triages = st.ActiveReviews(ctx)
	b.ReviewsReady = st.readyReviews(ctx)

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
			State: combineState(ss), Waiting: countNeeds(ss), LastAt: taskAt[t.ID]}
		u.Needs = u.Waiting + needs[t.ID]
		u.Quiet, u.QuietMore = quietOf(ss)
		if t.ProjectID == "" {
			b.Loose = append(b.Loose, u)
		} else {
			live[t.ProjectID] = append(live[t.ProjectID], u)
		}
	}
	for _, p := range b.All {
		ss := byProject[p.ID]
		u := unit{Kind: "project", ID: p.ID, Name: p.Name, ProjectID: p.ID, ProjectName: p.Name,
			State: combineState(ss), Waiting: countNeeds(ss), LastAt: projectAt[p.ID], Live: len(live[p.ID])}
		u.Needs = u.Waiting + needs["p:"+p.ID]
		u.Quiet, u.QuietMore = quietOf(ss)
		kids := live[p.ID]
		for _, x := range ss {
			if x.Role == "master" {
				m := unit{Kind: "master", ID: p.ID, Name: "master", ProjectID: p.ID, ProjectName: p.Name, State: x.State, LastAt: x.StateAt}
				m.Quiet, m.QuietMore = quietOf([]Session{x})
				if x.Needs() {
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

// PRCount is the PRs opened within the window that need the operator: those
// to look at and those waiting for their review.
func (b *board) PRCount() int { return len(b.Attention) + len(b.Reviews) }

// PROlder is those the window leaves out.
func (b *board) PROlder() int { return len(b.AttentionOlder) + len(b.ReviewsOlder) }

// prCountTip says what the sidebar badge and Now's counter count.
func (b *board) prCountTip() string {
	tip := plural(b.PRCount(), "pull request") + " opened or active in " + b.Set.WindowLabel() + " need attention"
	if n := b.PROlder(); n > 0 {
		tip += "; " + strconv.Itoa(n) + " older not counted"
	}
	return tip
}

// lastMoved is when a PR was opened or last active, whichever is later: an old
// PR that starts moving again belongs with the recent ones.
func lastMoved(p PullRequest) string { return max(p.CreatedAt, p.UpdatedAt) }

// windowSplit divides items, in their order, into those that moved (were
// opened or active) within the PR window and the older ones; a window of 0
// leaves nothing out.
func windowSplit[T any](items []T, days int, moved func(T) string) (recent, older []T) {
	if days <= 0 {
		return items, nil
	}
	cutoff := time.Now().AddDate(0, 0, -days)
	for _, it := range items {
		if t, err := time.Parse(time.RFC3339, moved(it)); err == nil && t.Before(cutoff) {
			older = append(older, it)
		} else {
			recent = append(recent, it)
		}
	}
	return recent, older
}

// newestFirst orders items by when they were opened.
func newestFirst[T any](items []T, opened func(T) string) []T {
	out := append([]T(nil), items...)
	sort.SliceStable(out, func(i, j int) bool { return opened(out[i]) > opened(out[j]) })
	return out
}

// NeedsYou is everything that waits on the operator, as Now's badge counts it.
func (b *board) NeedsYou() int {
	return countNeeds(b.Sessions) + len(b.Decide) + len(b.Ready) + len(b.NeedTools) + len(b.Proposals) + len(b.Held)
}

// masterless is a project with work in flight and nobody coordinating it:
// Tasks of its tasks have an agent running, the first since Since.
type masterless struct {
	Project Project
	Tasks   int
	Since   string
}

func masterlessProjects(ps []Project, live []Session) []masterless {
	type acc struct {
		tasks  map[string]bool
		since  string
		master bool
	}
	by := map[string]*acc{}
	for _, x := range live {
		if x.ProjectID == "" {
			continue
		}
		a := by[x.ProjectID]
		if a == nil {
			a = &acc{tasks: map[string]bool{}}
			by[x.ProjectID] = a
		}
		switch {
		case x.Role == "master":
			a.master = true
		case x.TaskID != "":
			a.tasks[x.TaskID] = true
			if a.since == "" || x.StartedAt < a.since {
				a.since = x.StartedAt
			}
		}
	}
	var out []masterless
	for _, p := range ps {
		if a := by[p.ID]; a != nil && !a.master && len(a.tasks) > 0 {
			out = append(out, masterless{Project: p, Tasks: len(a.tasks), Since: a.since})
		}
	}
	return out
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
	NowCount  int
	Queue     int
	PRs       int
	PRTip     string
	Todos     int
	AgentDocs int
	Triages   int
	// ReviewsReady are the code reviews waiting for the operator.
	ReviewsReady int
	Spawn        bool
	Memories     bool
	// The query the sidebar refreshes itself with.
	Refresh string
}

const (
	navTasksShown = 8
	navLooseShown = 8
)

// shown is how many of us, sorted as sortUnits does, a list shows before
// folding the rest away: at least n, and never one that waits on the operator
// or is at work.
func shown(us []unit, n int) int {
	k := 0
	for k < len(us) && (us[k].Needs > 0 || us[k].busy()) {
		k++
	}
	return min(len(us), max(n, k))
}

// nav is the sidebar for a page: projectID and taskID are the page's, marked
// current and opened.
func (b *board) nav(path, projectID, taskID string) navView {
	v := navView{Path: path, NowCount: b.NeedsYou(), Queue: len(b.Queue), PRs: b.PRCount(), PRTip: b.prCountTip(), Todos: b.OpenTodos, AgentDocs: b.AgentDocs, Triages: b.Triages, ReviewsReady: b.ReviewsReady}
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
	// The page's own task is listed even when it is an older one, so the fold
	// need not open to show where the reader is.
	n := shown(loose, navLooseShown)
	v.Loose = loose[:n:n]
	for _, t := range loose[n:] {
		if t.Current {
			v.Loose = append(v.Loose, t)
		} else {
			v.Older = append(v.Older, t)
		}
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
// it, each newest first: agents, then ready follow-ups, then decide todos, one
// stop per page.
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
		if x.Needs() {
			ws = append(ws, x)
		}
	}
	sort.SliceStable(ws, func(i, j int) bool { return waitsSince(ws[i]) > waitsSince(ws[j]) })
	for _, x := range ws {
		if x.TaskID == "" {
			add(waitingThing{"/p/" + x.ProjectID, sessionWho(x) + " · " + x.ProjectName, "waiting " + dur(waitsSince(x))})
		} else {
			add(waitingThing{"/t/" + x.TaskID, x.TaskName, "waiting " + dur(waitsSince(x))})
		}
	}
	ready := append([]Todo(nil), b.Ready...)
	sort.SliceStable(ready, func(i, j int) bool { return ready[i].Gate.OpenedAt > ready[j].Gate.OpenedAt })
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
	started := time.Now()
	typed := strings.TrimSpace(r.URL.Query().Get("q"))
	q := strings.ToLower(typed)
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
			{"Search", "/search"}, {"Memories", "/memories"}, {"Documents", "/docs"}, {"Templates", "/templates"}, {"Repositories", "/repos"}, {"Clean up", "/cleanup"}, {"Archived", "/archived"}, {"Tools", "/tools"}, {"Settings", "/settings"}} {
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
	s.logSwitch(r, typed, items, time.Since(started))
	writeJSON(w, map[string]any{"items": items})
}

// mergedShown caps the Recently merged list, which GitHub's merges can fill.
const (
	mergedShown    = 40
	mergedShownAll = 100
)

// prOpenGroup is a run of the operator's open PRs under one heading; the
// ungrouped list is one group with no name.
type prOpenGroup struct {
	Name, URL string
	Rows      []prRow
}

// prOpen is the Your open PRs list: every open PR the operator wrote or a
// live task of theirs links, the ones needing them first, with those the
// window leaves out in a fold at the end.
type prOpen struct {
	Groups, Older []prOpenGroup
	Shown, Need   int
	Grouped       bool
}

func (o prOpen) OlderCount() (n int) {
	for _, g := range o.Older {
		n += len(g.Rows)
	}
	return n
}

// prsPageURL is the PRs page with the choices a link must keep.
func prsPageURL(all, grouped bool) string {
	var q []string
	if all {
		q = append(q, "all=1")
	}
	if grouped {
		q = append(q, "group=project")
	}
	if len(q) == 0 {
		return "/prs"
	}
	return "/prs?" + strings.Join(q, "&")
}

// yourOpenPRs lists the open PRs that are the operator's. Those that need them
// come first, by the order of their reasons and then by latest activity, and
// the rest follow by latest activity; a stacked PR sits under its base. The
// task that links a PR, with its project, is on the row; grouped, the rows sit
// under their project's heading instead.
// attended are rows that say what each PR needs of the operator, as Your open
// PRs does: an approved one waits to be merged.
func (s *Server) attended(b *board, prs []PullRequest) []prRow {
	now := time.Now()
	out := make([]prRow, len(prs))
	for i, p := range prs {
		out[i] = b.Rows.row(p, "page")
		if a, ok := attentionOf(p, now, b.Set); ok {
			out[i].Why, out[i].Level, out[i].Note = a.Why, a.Level, a.Note
		}
	}
	return arrangeRows(out)
}

func (s *Server) yourOpenPRs(ctx context.Context, b *board, mine []PullRequest, grouped, all bool) prOpen {
	now := time.Now()
	type item struct {
		row  prRow
		need bool
		sev  int
		at   string
	}
	view := "open"
	if grouped {
		view = "opengrp"
	}
	items := make([]item, len(mine))
	for i, p := range mine {
		it := item{row: b.Rows.row(p, view), at: cmp.Or(p.UpdatedAt, p.CreatedAt)}
		if a, ok := attentionOf(p, now, b.Set); ok {
			it.row.Why, it.row.Level, it.row.Note = a.Why, a.Level, a.Note
			it.need, it.sev = true, a.severity
		}
		items[i] = it
	}
	sort.SliceStable(items, func(i, j int) bool {
		x, y := items[i], items[j]
		switch {
		case x.need != y.need:
			return x.need
		case x.need && x.sev != y.sev:
			return x.sev < y.sev
		}
		return x.at > y.at
	})
	days := b.Set.WindowDays
	if all {
		days = 0
	}
	recent, older := windowSplit(items, days, func(it item) string { return lastMoved(it.row.PullRequest) })
	rowsOf := func(its []item) []prRow {
		out := make([]prRow, len(its))
		for i, it := range its {
			out[i] = it.row
		}
		return out
	}
	out := prOpen{Grouped: grouped, Shown: len(recent)}
	for _, it := range recent {
		if it.need {
			out.Need++
		}
	}
	out.Groups, out.Older = openGroups(rowsOf(recent), grouped), openGroups(rowsOf(older), grouped)
	return out
}

// openGroups arranges rows, already in order, as one list or, grouped, as one
// per project in the order their first rows come, the PRs of no project last.
func openGroups(rows []prRow, grouped bool) []prOpenGroup {
	if len(rows) == 0 {
		return nil
	}
	if !grouped {
		return []prOpenGroup{{Rows: arrangeRows(rows)}}
	}
	var out []prOpenGroup
	at := map[string]int{}
	var none []prRow
	for _, r := range rows {
		if r.ProjectID == "" {
			none = append(none, r)
			continue
		}
		i, ok := at[r.ProjectID]
		if !ok {
			i = len(out)
			at[r.ProjectID] = i
			out = append(out, prOpenGroup{Name: r.ProjectName, URL: "/p/" + r.ProjectID})
		}
		out[i].Rows = append(out[i].Rows, r)
	}
	if len(none) > 0 {
		out = append(out, prOpenGroup{Name: "No project", Rows: none})
	}
	for i := range out {
		out[i].Rows = arrangeRows(out[i].Rows)
	}
	return out
}

// uiPRs lists the PRs waiting for the operator's review, every open PR of
// theirs in one list, those they reviewed, and what merged lately. Each list
// leaves out the PRs opened before the window, with a line that shows them;
// ?all=1 shows every list whole, and ?group=project sorts Your open PRs under
// their projects.
func (s *Server) uiPRs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	b, err := s.board(ctx)
	if err != nil {
		s.uiError(w, r, 500, err.Error())
		return
	}
	rc := b.Rows
	accounts := s.store.ghAccounts(ctx)
	var mine, reviewed []PullRequest
	for _, p := range b.Open {
		linked := false
		for _, t := range rc.tasks[strings.ToLower(p.Ref().String())] {
			linked = linked || t.Active
		}
		switch {
		case p.WaitingForYou:
		// Until a sync has learned an account no PR can be told as theirs, and the
		// inbox counts them all.
		case linked || len(accounts) == 0 || strings.EqualFold(p.Author, b.Account) || accounts[strings.ToLower(p.Author)]:
			mine = append(mine, p)
		case p.Yours != nil && p.Yours.State != "":
			reviewed = append(reviewed, p)
		}
	}
	sort.SliceStable(reviewed, func(i, j int) bool { return reviewed[i].Yours.ReviewedAt > reviewed[j].Yours.ReviewedAt })
	// Approved and queued PRs of the operator's move to the right-hand column,
	// in the order they go: approved, in the merge queue, merged.
	var open, approved, queued []PullRequest
	for _, p := range mine {
		switch {
		case p.InQueue:
			queued = append(queued, p)
		case p.Review == "approved" && !p.Draft:
			approved = append(approved, p)
		default:
			open = append(open, p)
		}
	}
	mine = open
	all := r.URL.Query().Get("all") == "1"
	_, explicit := r.URL.Query()["group"]
	grouped := r.URL.Query().Get("group") == "project"
	days := b.Set.WindowDays
	if all {
		days = 0
	}
	opened := func(p PullRequest) string { return p.CreatedAt }
	recent, olderReviewed := windowSplit(newestFirst(reviewed, opened), days, lastMoved)
	reviewedList := prList{Key: "reviewed", Rows: arrangeRows(rc.rows(recent, "page")), Older: arrangeRows(rc.rows(olderReviewed, "page"))}
	reviews := prList{Key: "reviews", Rows: attentionRows(b.Reviews)}
	if all {
		reviews.Rows = attentionRows(append(append([]prAttention(nil), b.Reviews...), b.ReviewsOlder...))
	} else {
		reviews.Older = attentionRows(b.ReviewsOlder)
	}
	merged := s.recentlyMerged(ctx, rc, b.Set, all)
	lately, _ := windowSplit(newestFirst(mine, opened), b.Set.WindowDays, lastMoved)
	cr := s.reviewsOnPRs(ctx, waitingPRs(b), lately)
	placed := map[string]bool{}
	reviews.Blocks = groupBlocks(reviews.Rows, cr, placed)
	reviewedList.Blocks = groupBlocks(reviewedList.Rows, cr, placed)
	offers := cr.Groups[:0:0]
	for _, o := range cr.Groups {
		if !placed[o.Refs] {
			offers = append(offers, o)
		}
	}
	cr.Groups = offers
	s.render(w, r, "prs", pageData{"Title": "Pull requests", "Reviews": reviews, "Yours": s.yourOpenPRs(ctx, b, mine, grouped, all),
		"Reviewed": reviewedList, "Account": b.Account, "Merged": merged.List, "MergedOlder": merged.Older,
		"Mine": merged.Mine, "Approved": prList{Key: "approved", Rows: s.attended(b, newestFirst(approved, lastMoved))},
		"Queued": prList{Key: "queued", Rows: s.attended(b, newestFirst(queued, lastMoved))}, "Open": len(b.Open), "All": all, "Older": b.PROlder(), "Window": b.Set.WindowLabel(), "Sync": s.store.PRSyncStatus(),
		"CodeReviews": cr, "GroupExplicit": explicit, "Grouped": grouped, "NoneURL": prsPageURL(all, false), "ProjectURL": prsPageURL(all, true),
		"AllURL": prsPageURL(true, grouped), "WindowURL": prsPageURL(false, grouped), "board": b})
}

// waitingPRs are the PRs waiting for the operator's review.
func waitingPRs(b *board) []PullRequest {
	var out []PullRequest
	for _, a := range b.Reviews {
		out = append(out, a.PullRequest)
	}
	return out
}

// attentionRows are the rows of PRs waiting for a review, the one that moved
// last first: a new push or comment matters more than when it was opened.
func attentionRows(as []prAttention) []prRow {
	active := func(a prAttention) string { return cmp.Or(a.UpdatedAt, a.CreatedAt) }
	out := make([]prRow, len(as))
	for i, a := range newestFirst(as, active) {
		out[i] = a.Row
	}
	return out
}

type mergedPRs struct {
	List  prList
	Older int
	// Mine are the last PRs the operator's gh account wrote that merged,
	// whenever; List is everyone else's.
	Mine []PullRequest
}

const mineShown = 10

// recentlyMerged are the PRs merged within the window (at most thirty days
// back), newest first, and how many more the database holds.
func (s *Server) recentlyMerged(ctx context.Context, rc *prRowCtx, set PRSettings, all bool) mergedPRs {
	prs, _ := s.store.PRs(ctx, PRFilter{State: "merged"})
	sort.SliceStable(prs, func(i, j int) bool { return prs[i].MergedAt > prs[j].MergedAt })
	cutoff := time.Now().AddDate(0, 0, -mergedLookback(set)).UTC().Format(time.RFC3339)
	limit := mergedShown
	if all {
		limit = mergedShownAll
	}
	var shown, mine []PullRequest
	others := 0
	for _, p := range prs {
		if p.MergedAt == "" {
			continue
		}
		if rc.account != "" && strings.EqualFold(p.Author, rc.account) {
			if len(mine) < mineShown {
				mine = append(mine, p)
			}
			continue
		}
		others++
		if (!all && p.MergedAt < cutoff) || len(shown) >= limit {
			continue
		}
		shown = append(shown, p)
	}
	return mergedPRs{List: prList{Key: "merged", Rows: rc.rows(shown, "merged")}, Older: others - len(shown), Mine: mine}
}
