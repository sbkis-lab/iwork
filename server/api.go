package main

import (
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type ServeConfig struct {
	// The oldest CLI API this server accepts.
	MinClientAPI int
	Token        string
	TasksDir     string
	ProjectsDir  string
	ClaudeDir    string
	CodexDir     string
	// ContextWindows overrides the built-in model context sizes, as
	// "model=tokens,model=tokens".
	ContextWindows string
	IworkBin       string
	// Tmux is the tmux binary answers are typed with; empty is tmux on PATH.
	Tmux       string
	AllowSpawn bool
	Assistant  AssistantConfig
	Classifier ClassifierConfig
	// ReviewDir is where code reviews check out what their agents read; empty
	// turns code reviews off. ReviewRemote and ReviewRetry are for tests: where
	// a repository is fetched from, and the wait before a failed read is retried.
	ReviewDir string
	// LookDir is where 'iwork look' keeps its copies of repositories.
	LookDir string
	// HeldDir holds the sockets of the agents iwork runs without a terminal;
	// RunHolder stands in for starting a holder process, for tests.
	HeldDir   string
	RunHolder func(args, env []string)
	// UploadDir keeps the files the operator attaches to messages.
	UploadDir    string
	ReviewRemote func(repo string) string
	ReviewRetry  time.Duration
}

type Server struct {
	store      *Store
	host       string
	config     ServeConfig
	mux        *http.ServeMux
	streams    context.Context
	EndStreams context.CancelFunc
	assistant  *assistant
	classifier *classifier
	models     modelCatalog
	// reviewMu guards triaging, the reviews this server is triaging now.
	held     heldAgents
	reviewMu sync.Mutex
	triaging map[int64]bool
	// creviewMu guards the code reviews at work here: the turns whose agents
	// may write, what each is doing, and the diffs read for them.
	creviewMu    sync.Mutex
	creviewTurns map[string]*reviewTurn
	creviewLive  map[int64]*liveReview
	creviewTrees map[string]*treeSlot
	creviewRepos map[string]string
	creviewWG    sync.WaitGroup
	auto         autoState
	// lookMu guards what was looked at lately and the map's draft; looks keeps
	// one job at a time on each copy of a repository.
	lookMu sync.Mutex
	looked map[string]lookSeen
	draft  repoDraft
	looks  repoLocks
	jobs   jobs
	sweep  sweep
	// tmux types the operator's answers into agents' panes; answerMu keeps one
	// send or one delivery of queued answers at a time.
	tmux     tmuxRunner
	answerMu sync.Mutex

	switchMu   sync.Mutex
	switchSeen map[string]switchLast
}

func NewServer(store *Store, cfg ServeConfig) *Server {
	s := &Server{store: store, config: cfg, mux: http.NewServeMux(), tmux: execTmux(cmp.Or(cfg.Tmux, "tmux")), switchSeen: map[string]switchLast{}}
	s.held = heldAgents{pending: map[string][]holdPermission{}, watched: map[string]bool{}}
	store.failStaleConsults(context.Background())
	store.heldAlive = s.heldAlive
	if cfg.UploadDir != "" {
		setSeenDir(filepath.Join(cfg.UploadDir, "seen"))
	}
	store.repoDir = cfg.Assistant.RepoDir
	_ = store.RegisterTool(context.Background(), tmuxTool())
	s.streams, s.EndStreams = context.WithCancel(context.Background())
	if cfg.IworkBin != "" {
		_ = store.RegisterTool(context.Background(), iworkTool(cfg))
	}
	s.assistant = newAssistant(s, cfg.Assistant)
	s.classifier = newClassifier(s, cfg.Classifier)
	if cfg.Assistant.Claude != "" || cfg.Assistant.Dir != "" || cfg.Classifier.Claude != "" {
		tool := cfg.Assistant
		tool.Claude = cmp.Or(tool.Claude, cfg.Classifier.Claude)
		_ = store.RegisterTool(context.Background(), claudeTool(tool))
	}
	s.routes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Iwork-Api", strconv.Itoa(apiVersion))
	w.Header().Set("X-Iwork-Features", serverFeatures)
	if buildID != "" {
		w.Header().Set("X-Iwork-Build", buildID)
	}
	w.Header().Set("X-Iwork-Asset", assetVersion)
	if !s.sameOrigin(w, r) || !s.authorized(w, r) || !s.compatible(w, r) {
		return
	}
	s.mux.ServeHTTP(w, r)
}

// sameOrigin stops another website from driving this one through the browser.
// Without a token anything on localhost is trusted, so a page elsewhere could
// otherwise POST /new and start an agent with a prompt of its choosing, or
// rebind a hostname of its own to 127.0.0.1 and read the API.
func (s *Server) sameOrigin(w http.ResponseWriter, r *http.Request) bool {
	if s.config.Token == "" {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if host != "localhost" && host != "127.0.0.1" && host != "::1" && host != "[::1]" {
			http.Error(w, "this server answers to localhost only; set a token to serve other names", http.StatusForbidden)
			return false
		}
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Host != r.Host {
			http.Error(w, "cross-origin request refused", http.StatusForbidden)
			return false
		}
	}
	return true
}

// authorized takes the token as a bearer header (the CLI), a cookie (the
// browser), or once as ?token= on a page, which sets the cookie and redirects
// so the token does not stay in the address bar or the history.
func (s *Server) authorized(w http.ResponseWriter, r *http.Request) bool {
	if s.config.Token == "" || r.URL.Path == "/api/health" || strings.HasPrefix(r.URL.Path, "/static/") {
		return true
	}
	if tok := r.URL.Query().Get("token"); tok != "" && r.Method == http.MethodGet && !strings.HasPrefix(r.URL.Path, "/api/") && s.tokenOK(tok) {
		http.SetCookie(w, &http.Cookie{Name: "iwork_token", Value: tok, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
		q := r.URL.Query()
		q.Del("token")
		u := *r.URL
		u.RawQuery = q.Encode()
		http.Redirect(w, r, u.String(), http.StatusSeeOther)
		return false
	}
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") && s.tokenOK(strings.TrimPrefix(h, "Bearer ")) {
		return true
	}
	if c, err := r.Cookie("iwork_token"); err == nil && s.tokenOK(c.Value) {
		return true
	}
	if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/mcp" {
		http.Error(w, "unauthorized: set IWORK_SERVER_TOKEN", http.StatusUnauthorized)
	} else {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, "<!doctype html><title>iwork</title><p>This iwork server needs its token. Open it once with <code>?token=…</code>; <code>iwork server url</code> prints the link.</p>")
	}
	return false
}

func (s *Server) tokenOK(tok string) bool {
	return subtle.ConstantTimeCompare([]byte(tok), []byte(s.config.Token)) == 1
}

// compatible turns version skew between a CLI and its server into one clear
// message. A request without the header (curl, the browser) is served as is.
func (s *Server) compatible(w http.ResponseWriter, r *http.Request) bool {
	h := r.Header.Get("X-Iwork-Api")
	if h == "" || r.URL.Path == "/api/health" {
		return true
	}
	client, err := strconv.Atoi(h)
	if err != nil {
		writeText(w, http.StatusBadRequest, "X-Iwork-Api must be a number")
		return false
	}
	minClient := max(s.config.MinClientAPI, 1)
	switch {
	case client > apiVersion:
		writeText(w, http.StatusUpgradeRequired, fmt.Sprintf(
			"this iwork speaks API v%d but its server knows only up to v%d; restart the server from this iwork ('iwork server build', then 'iwork server restart')", client, apiVersion))
		return false
	case client < minClient:
		writeText(w, http.StatusUpgradeRequired, fmt.Sprintf(
			"this server needs iwork API v%d or newer and your iwork speaks v%d; update iwork (git pull in its checkout)", minClient, client))
		return false
	}
	return true
}

func (s *Server) routes() {
	m := s.mux
	m.HandleFunc("GET /api/health", s.health)
	m.HandleFunc("GET /api/servers", s.listServers)
	m.HandleFunc("POST /api/servers/self", s.renameSelf)

	m.HandleFunc("GET /api/projects", s.listProjects)
	m.HandleFunc("POST /api/projects", s.createProject)
	m.HandleFunc("GET /api/projects/{ref}", s.getProject)
	m.HandleFunc("DELETE /api/projects/{ref}", s.deleteProject)
	m.HandleFunc("POST /api/projects/{ref}/workspace", s.registerWorkspace)
	m.HandleFunc("GET /api/projects/{ref}/view/{name}", s.getView)

	m.HandleFunc("GET /api/tasks", s.listTasks)
	m.HandleFunc("POST /api/tasks", s.createTask)
	m.HandleFunc("POST /api/held", s.apiHeld)
	m.HandleFunc("GET /api/settings/{key}", s.apiSetting)
	m.HandleFunc("POST /api/held/stop", s.apiHeldStop)
	m.HandleFunc("GET /api/held", s.apiHeldList)
	m.HandleFunc("POST /api/held/resume", s.apiHeldResume)
	m.HandleFunc("POST /api/held/restart", s.apiHeldRestart)
	m.HandleFunc("GET /api/tasks/{ref}", s.getTask)
	m.HandleFunc("POST /api/tasks/{ref}/{action}", s.taskAction)

	m.HandleFunc("GET /api/log", s.getLog)
	m.HandleFunc("POST /api/log", s.postLog)
	m.HandleFunc("POST /api/log/{id}/{action}", s.logAction)
	m.HandleFunc("GET /api/todos", s.getTodos)
	m.HandleFunc("POST /api/todos", s.postTodo)
	m.HandleFunc("POST /api/todos/take", s.claimTodos(true))
	m.HandleFunc("POST /api/todos/release", s.claimTodos(false))
	m.HandleFunc("POST /api/todos/{handle}/{action}", s.todoAction)
	m.HandleFunc("GET /api/queue", s.getQueue)
	m.HandleFunc("GET /api/prs", s.listPRs)
	m.HandleFunc("POST /api/prs/link", s.linkPR)
	m.HandleFunc("POST /api/prs/unlink", s.unlinkPR)
	m.HandleFunc("GET /api/prs/sync", s.prSyncStatus)
	m.HandleFunc("GET /api/tools", s.listTools)
	m.HandleFunc("POST /api/tasks/{ref}/todos", s.assignTodos)
	m.HandleFunc("GET /api/docs", s.listDocs)
	m.HandleFunc("GET /api/doc", s.getDoc)
	m.HandleFunc("PUT /api/doc", s.putDoc)
	m.HandleFunc("DELETE /api/doc", s.deleteDoc)

	m.HandleFunc("GET /api/context", s.getContext)
	m.HandleFunc("GET /api/search", s.search)

	m.HandleFunc("GET /api/sessions", s.listSessions)
	m.HandleFunc("GET /api/sessions/tail", s.getSessionTail)
	m.HandleFunc("POST /api/sessions", s.startSession)
	m.HandleFunc("POST /api/sessions/attention", s.sessionAttention)
	m.HandleFunc("POST /api/consult", s.apiConsult)
	m.HandleFunc("GET /api/consults/{id}", s.apiConsultShow)
	m.HandleFunc("POST /api/questions/{id}/answered", s.answerQuestion)
	m.HandleFunc("POST /api/sessions/{id}/{action}", s.sessionAction)

	m.HandleFunc("GET /api/templates", s.listTemplates)
	m.HandleFunc("GET /api/templates/{name}", s.getTemplate)
	m.HandleFunc("PUT /api/templates/{name}", s.putTemplate)
	m.HandleFunc("DELETE /api/templates/{name}", s.resetTemplate)
	m.HandleFunc("GET /api/render/{name}", s.renderTemplate)

	m.HandleFunc("GET /api/repo-groups", s.listRepoGroups)
	m.HandleFunc("PUT /api/repo-groups/{name}", s.putRepoGroup)
	m.HandleFunc("DELETE /api/repo-groups/{name}", s.deleteRepoGroup)

	m.HandleFunc("GET /api/events", s.eventStream)

	m.HandleFunc("POST /api/assistant/actions", s.proposeAction)
	m.HandleFunc("POST /api/briefs", s.postBrief)
	m.HandleFunc("GET /api/briefs/{id}", s.getBrief)
	m.HandleFunc("POST /api/briefs/{id}/consumed", s.consumeBrief)
	m.HandleFunc("/mcp", s.mcp)
	s.agentRoutes(m)
	s.repoRoutes(m)
	s.planRoutes(m)
	s.uiRoutes()
}

func wantsJSON(r *http.Request) bool {
	return r.URL.Query().Get("format") == "json" || strings.Contains(r.Header.Get("Accept"), "application/json")
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func writeText(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	_, _ = io.WriteString(w, text)
}

// fail maps store errors onto statuses the CLI acts on; the body is a message
// it prints as is.
func fail(w http.ResponseWriter, err error, what string) {
	var amb *AmbiguousError
	switch {
	case errors.As(err, &amb):
		var lines []string
		for _, d := range amb.Todos {
			lines = append(lines, fmt.Sprintf("- [%s] (%s) %s — from %s", todoMark(d.Status), d.Handle, d.Text, unknownTask(d.TaskName)))
		}
		w.Header().Set("X-Iwork-Error", "ambiguous")
		writeText(w, http.StatusConflict, strings.Join(lines, "\n"))
	default:
		status, text := failText(err, what)
		writeText(w, status, text)
	}
}

// failText is the status and message a store error becomes, for the API and
// for the MCP tools alike.
func failText(err error, what string) (int, string) {
	switch {
	case errors.Is(err, ErrNotFound):
		if msg, ok := strings.CutPrefix(err.Error(), ErrNotFound.Error()+": "); ok {
			return http.StatusNotFound, msg
		}
		return http.StatusNotFound, what + " not found"
	case errors.Is(err, ErrExists):
		return http.StatusConflict, what + " already exists"
	case errors.Is(err, ErrConflict):
		return http.StatusConflict, strings.TrimPrefix(err.Error(), ErrConflict.Error()+": ")
	case errors.Is(err, ErrInvalid):
		return http.StatusBadRequest, strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": ")
	}
	return http.StatusInternalServerError, "iworkd: " + err.Error()
}

// scope resolves the project and task a request names (by id, name or id
// prefix) and the agent session it comes from. A task given without a
// project brings its own.
func (s *Server) scope(w http.ResponseWriter, r *http.Request) (Scope, *Project, *Task, bool) {
	ctx := r.Context()
	var sc Scope
	var proj *Project
	var task *Task
	if ref := r.FormValue("task"); ref != "" {
		t, err := s.store.ResolveTask(ctx, ref)
		if err != nil {
			fail(w, err, "task '"+ref+"'")
			return sc, nil, nil, false
		}
		task, sc.TaskID, sc.ProjectID = &t, t.ID, t.ProjectID
	}
	if ref := r.FormValue("project"); ref != "" {
		p, err := s.store.ResolveProject(ctx, ref)
		if err != nil {
			fail(w, err, "project '"+ref+"'")
			return sc, nil, nil, false
		}
		if task != nil && task.ProjectID != "" && task.ProjectID != p.ID {
			writeText(w, http.StatusConflict, fmt.Sprintf("task '%s' belongs to project '%s', not '%s'", task.Name, task.ProjectName, p.Name))
			return sc, nil, nil, false
		}
		proj, sc.ProjectID = &p, p.ID
	} else if sc.ProjectID != "" {
		p, err := s.store.Project(ctx, sc.ProjectID)
		if err == nil {
			proj = &p
		}
	}
	if id := strings.TrimSpace(r.Header.Get("X-Iwork-Session")); id != "" && s.store.SessionExists(ctx, id) {
		sc.SessionID = id
	}
	if ref := r.FormValue("plan"); ref != "" {
		p, err := s.store.ResolvePlan(ctx, ref)
		if err != nil {
			fail(w, err, "plan '"+ref+"'")
			return sc, nil, nil, false
		}
		if p.ProjectID != sc.ProjectID {
			writeText(w, http.StatusConflict, fmt.Sprintf("plan %s belongs to project '%s'", p.Ref(), p.ProjectName))
			return sc, nil, nil, false
		}
		sc.PlanID = p.ID
	}
	return sc, proj, task, true
}

func (s *Server) requireScope(w http.ResponseWriter, r *http.Request) (Scope, *Project, *Task, bool) {
	sc, p, t, ok := s.scope(w, r)
	if ok && sc.ProjectID == "" && sc.TaskID == "" {
		writeText(w, http.StatusBadRequest, "name a project or a task")
		return sc, p, t, false
	}
	return sc, p, t, ok
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	self, _ := s.store.Server(r.Context(), s.store.Self)
	writeJSON(w, map[string]any{"ok": true, "api_version": apiVersion, "min_client_api": max(s.config.MinClientAPI, 1),
		"schema_version": s.store.SchemaVersion(r.Context()), "version": version, "build": buildID, "server": self,
		"pr_sync": s.store.PRSyncStatus(), "tools": s.store.selfTools(r.Context())})
}

// listTools is every machine's tools and their recent calls; server=self, tool=
// and calls=N narrow it.
func (s *Server) listTools(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	server := q.Get("server")
	if server == "self" {
		server = s.store.Self
	}
	limit, _ := strconv.Atoi(q.Get("calls"))
	ts, err := s.store.ToolStatuses(r.Context(), server)
	if err != nil {
		fail(w, err, "tools")
		return
	}
	calls, err := s.store.ToolCalls(r.Context(), ToolCallFilter{ServerID: server, Tool: q.Get("tool"), Limit: limit})
	if err != nil {
		fail(w, err, "tool calls")
		return
	}
	if q.Get("tool") != "" {
		var only []ToolStatus
		for _, t := range ts {
			if t.Tool == q.Get("tool") {
				only = append(only, t)
			}
		}
		ts = only
	}
	if wantsJSON(r) {
		if ts == nil {
			ts = []ToolStatus{}
		}
		if calls == nil {
			calls = []ToolCall{}
		}
		writeJSON(w, map[string]any{"api_version": apiVersion, "tools": ts, "calls": calls})
		return
	}
	writeText(w, http.StatusOK, toolStatusText(ts))
}

func (s *Server) listServers(w http.ResponseWriter, r *http.Request) {
	ss, err := s.store.Servers(r.Context())
	if err != nil {
		fail(w, err, "servers")
		return
	}
	if wantsJSON(r) {
		writeJSON(w, map[string]any{"api_version": apiVersion, "servers": ss})
		return
	}
	var b strings.Builder
	for _, x := range ss {
		state := "offline"
		if x.Online {
			state = "online"
		}
		if x.Self {
			state = "this machine"
		}
		fmt.Fprintf(&b, "%s\t%s\t%s\t%s\t%s\n", x.Name, x.ID, state, x.Version, x.LastSeenAt)
	}
	writeText(w, http.StatusOK, b.String())
}

func (s *Server) renameSelf(w http.ResponseWriter, r *http.Request) {
	if err := s.store.RenameServer(r.Context(), s.store.Self, r.FormValue("name")); err != nil {
		fail(w, err, "server")
		return
	}
	writeText(w, http.StatusOK, "")
}

func (s *Server) listProjects(w http.ResponseWriter, r *http.Request) {
	var ps []Project
	var err error
	if r.URL.Query().Get("server") == "self" {
		ps, err = s.store.LocalProjects(r.Context())
	} else {
		ps, err = s.store.Projects(r.Context(), r.URL.Query().Get("archived") == "1")
	}
	if err != nil {
		fail(w, err, "projects")
		return
	}
	if wantsJSON(r) {
		writeJSON(w, map[string]any{"api_version": apiVersion, "projects": ps})
		return
	}
	var b strings.Builder
	for _, p := range ps {
		fmt.Fprintf(&b, "%s\t%s\n", p.Name, p.ID)
	}
	writeText(w, http.StatusOK, b.String())
}

func (s *Server) createProject(w http.ResponseWriter, r *http.Request) {
	sc, _, _, ok := s.scope(w, r)
	if !ok {
		return
	}
	p, err := s.store.CreateProject(r.Context(), r.FormValue("name"), sc.SessionID)
	if err != nil {
		fail(w, err, "project '"+r.FormValue("name")+"'")
		return
	}
	writeText(w, http.StatusCreated, p.ID+"\t"+p.Name)
}

func (s *Server) projectRef(w http.ResponseWriter, r *http.Request) (Project, bool) {
	p, err := s.store.ResolveProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		fail(w, err, "project '"+r.PathValue("ref")+"'")
		return p, false
	}
	return p, true
}

func (s *Server) getProject(w http.ResponseWriter, r *http.Request) {
	p, ok := s.projectRef(w, r)
	if !ok {
		return
	}
	if wantsJSON(r) {
		sum, err := s.projectSummary(r, p)
		if err != nil {
			fail(w, err, "project")
			return
		}
		writeJSON(w, map[string]any{"api_version": apiVersion, "project": sum})
		return
	}
	writeText(w, http.StatusOK, p.ID+"\t"+p.Name)
}

func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request) {
	p, ok := s.projectRef(w, r)
	if !ok {
		return
	}
	if err := s.store.DeleteProject(r.Context(), p.ID); err != nil {
		fail(w, err, "project")
		return
	}
	writeText(w, http.StatusOK, "deleted "+p.Name)
}

func (s *Server) registerWorkspace(w http.ResponseWriter, r *http.Request) {
	p, ok := s.projectRef(w, r)
	if !ok {
		return
	}
	path := r.FormValue("path")
	if path == "" {
		writeText(w, http.StatusBadRequest, "path is required")
		return
	}
	if err := s.store.RegisterWorkspace(r.Context(), p.ID, path); err != nil {
		fail(w, err, "workspace")
		return
	}
	writeText(w, http.StatusOK, "")
}

func (s *Server) getView(w http.ResponseWriter, r *http.Request) {
	p, ok := s.projectRef(w, r)
	if !ok {
		return
	}
	body, err := s.store.View(r.Context(), p.ID, r.PathValue("name"))
	if err != nil {
		fail(w, err, "'"+r.PathValue("name")+"'")
		return
	}
	writeText(w, http.StatusOK, body)
}

func taskLine(t Task) string {
	server, path := "", ""
	if t.Location != nil {
		server, path = t.Location.ServerName, t.Location.Path
	}
	return strings.Join([]string{t.Name, t.ID, t.Status, t.ProjectName, t.ProjectID, t.Branch, server, path}, "\t")
}

func (s *Server) listTasks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := TaskFilter{Status: q.Get("status")}
	if ref := q.Get("project"); ref != "" {
		p, err := s.store.ResolveProject(r.Context(), ref)
		if err != nil {
			fail(w, err, "project '"+ref+"'")
			return
		}
		f.ProjectID = p.ID
	}
	if q.Get("server") == "self" {
		f.ServerID = s.store.Self
	}
	ts, err := s.store.Tasks(r.Context(), f)
	if err != nil {
		fail(w, err, "tasks")
		return
	}
	if wantsJSON(r) {
		writeJSON(w, map[string]any{"api_version": apiVersion, "tasks": ts})
		return
	}
	var b strings.Builder
	for _, t := range ts {
		b.WriteString(taskLine(t) + "\n")
	}
	writeText(w, http.StatusOK, b.String())
}

// parseRepos reads repo=<name>:<branch>[:<base>] fields.
func parseRepos(r *http.Request) ([]TaskRepo, error) {
	var out []TaskRepo
	for _, v := range r.Form["repo"] {
		parts := strings.SplitN(v, ":", 3)
		repo := TaskRepo{Repo: parts[0]}
		if len(parts) > 1 {
			repo.Branch = parts[1]
		}
		if len(parts) > 2 {
			repo.Base = parts[2]
		}
		if !ValidName(repo.Repo) {
			return nil, invalidf("invalid repo %q", repo.Repo)
		}
		out = append(out, repo)
	}
	return out, nil
}

func (s *Server) createTask(w http.ResponseWriter, r *http.Request) {
	sc, _, _, ok := s.scope(w, r)
	if !ok {
		return
	}
	repos, err := parseRepos(r)
	if err != nil {
		fail(w, err, "repos")
		return
	}
	n := NewTask{Name: r.FormValue("name"), ProjectID: sc.ProjectID, Branch: r.FormValue("branch"), BaseRef: r.FormValue("base_ref"),
		Repos: repos, Path: r.FormValue("path"), SessionID: sc.SessionID, Template: r.FormValue("template"), AgentType: r.FormValue("agent_type")}
	for i := range n.Repos {
		if n.Repos[i].Branch == "" {
			n.Repos[i].Branch = n.Branch
		}
	}
	if ref := r.FormValue("base_task"); ref != "" {
		if bt, err := s.store.ResolveTask(r.Context(), ref); err == nil {
			n.BaseTaskID = bt.ID
		}
	}
	t, err := s.store.CreateTask(r.Context(), n)
	if err != nil {
		fail(w, err, "task '"+n.Name+"'")
		return
	}
	writeText(w, http.StatusCreated, t.ID+"\t"+t.ProjectID)
}

func (s *Server) taskRef(w http.ResponseWriter, r *http.Request) (Task, bool) {
	t, err := s.store.ResolveTask(r.Context(), r.PathValue("ref"))
	if err != nil {
		fail(w, err, "task '"+r.PathValue("ref")+"'")
		return t, false
	}
	return t, true
}

func (s *Server) getTask(w http.ResponseWriter, r *http.Request) {
	t, ok := s.taskRef(w, r)
	if !ok {
		return
	}
	if wantsJSON(r) {
		sessions, _ := s.store.LiveSessions(r.Context(), SessionFilter{TaskID: t.ID})
		s.effective(r.Context(), sessions)
		writeJSON(w, map[string]any{"api_version": apiVersion, "task": t, "sessions": sessions})
		return
	}
	writeText(w, http.StatusOK, taskLine(t))
}

func (s *Server) taskAction(w http.ResponseWriter, r *http.Request) {
	t, ok := s.taskRef(w, r)
	if !ok {
		return
	}
	sc, _, _, ok := s.scope(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	var err error
	switch r.PathValue("action") {
	case "attach":
		ref := r.FormValue("to")
		p, perr := s.store.ResolveProject(ctx, ref)
		if perr != nil {
			fail(w, perr, "project '"+ref+"'")
			return
		}
		err = s.store.AttachTask(ctx, t.ID, p.ID, sc.SessionID)
	case "detach":
		err = s.store.DetachTask(ctx, t.ID, sc.SessionID)
	case "repos":
		var repos []TaskRepo
		repos, err = parseRepos(r)
		if err == nil {
			for i := range repos {
				if repos[i].Branch == "" {
					repos[i].Branch = t.Branch
				}
			}
			err = s.store.AddRepos(ctx, t.ID, repos, sc.SessionID)
		}
	case "unrepo":
		err = s.store.RemoveRepos(ctx, t.ID, r.Form["repo"], sc.SessionID)
	case "close":
		if r.FormValue("reason") == "archived" {
			err = s.store.ArchiveTask(ctx, t.ID, sc.SessionID, r.FormValue("note"), cmp.Or(r.FormValue("by"), actor(sc)))
		} else {
			err = s.store.CloseTask(ctx, t.ID, r.FormValue("reason"), sc.SessionID)
		}
	case "restore":
		_, err = s.store.RestoreTask(ctx, t.ID, sc.SessionID)
	case "move":
		err = s.store.MoveTask(ctx, t.ID, r.FormValue("path"), sc.SessionID)
	default:
		writeText(w, http.StatusNotFound, "no such task action")
		return
	}
	if err != nil {
		fail(w, err, "task '"+t.Name+"'")
		return
	}
	t, _ = s.store.Task(ctx, t.ID)
	writeText(w, http.StatusOK, taskLine(t))
}

func (s *Server) getLog(w http.ResponseWriter, r *http.Request) {
	sc, _, _, ok := s.requireScope(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	f := LogFilter{ProjectID: sc.ProjectID, Kind: q.Get("kind"), Query: q.Get("q"), Limit: limit, Status: q.Get("status")}
	if q.Get("only_task") == "1" || sc.ProjectID == "" {
		f.TaskID = sc.TaskID
	}
	es, err := s.store.Log(r.Context(), f)
	if err != nil {
		fail(w, err, "log")
		return
	}
	writeJSON(w, map[string]any{"api_version": apiVersion, "entries": es})
}

func (s *Server) postLog(w http.ResponseWriter, r *http.Request) {
	sc, _, _, ok := s.requireScope(w, r)
	if !ok {
		return
	}
	text := r.FormValue("text")
	// The PostToolUse hook may see one 'gh pr create' more than once.
	if r.FormValue("once") == "1" {
		es, err := s.store.Log(r.Context(), LogFilter{ProjectID: sc.ProjectID, TaskID: sc.TaskID, Query: oneline(text)})
		if err == nil {
			for _, e := range es {
				if e.Text == oneline(text) {
					writeText(w, http.StatusOK, "already recorded")
					return
				}
			}
		}
	}
	e, err := s.store.AppendLog(r.Context(), sc, r.FormValue("kind"), text)
	if err != nil {
		fail(w, err, "log entry")
		return
	}
	writeText(w, http.StatusCreated, strconv.FormatInt(e.ID, 10))
}

func inScope(e LogEntry, sc Scope) bool {
	switch {
	case sc.ProjectID != "":
		return e.ProjectID == sc.ProjectID
	case sc.TaskID != "":
		return e.TaskID == sc.TaskID && e.ProjectID == ""
	}
	return true
}

// logAction revokes or revises an entry, named d123 or 123. A request that
// names a scope must name the entry's own, so a mistyped id cannot change
// another project's memory.
func (s *Server) logAction(w http.ResponseWriter, r *http.Request) {
	sc, _, _, ok := s.scope(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	ref := r.PathValue("id")
	id, err := strconv.ParseInt(strings.TrimPrefix(strings.ToLower(ref), "d"), 10, 64)
	if err != nil || id <= 0 {
		writeText(w, http.StatusBadRequest, fmt.Sprintf("'%s' is not an entry id (expected something like d123)", ref))
		return
	}
	what := fmt.Sprintf("entry d%d", id)
	e, err := s.store.LogEntryByID(ctx, id)
	if err == nil && !inScope(e, sc) {
		err = ErrNotFound
	}
	if err != nil {
		fail(w, err, what)
		return
	}
	by := "operator"
	if sc.SessionID != "" {
		by = sc.SessionID
	}
	switch r.PathValue("action") {
	case "revoke":
		e, err = s.store.RevokeLog(ctx, id, r.FormValue("reason"), by)
	case "revise":
		e, err = s.store.ReviseLog(ctx, id, r.FormValue("text"), by, sc)
	default:
		writeText(w, http.StatusNotFound, "no such log action")
		return
	}
	if err != nil {
		fail(w, err, what)
		return
	}
	if wantsJSON(r) {
		writeJSON(w, map[string]any{"api_version": apiVersion, "entry": e})
		return
	}
	writeText(w, http.StatusOK, e.Ref())
}

// getTodos lists a scope's todos: the project's with its tasks', or with
// only_task=1 a task's own and those assigned to it; all=1 names no scope.
// state narrows to one of todoStates, or all, which adds those closed in the
// last week; kind narrows to a kind. format=text is grouped by state, for the CLI.
func (s *Server) getTodos(w http.ResponseWriter, r *http.Request) {
	sc, _, _, ok := s.scope(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	every := q.Get("all") == "1"
	if !every && sc.ProjectID == "" && sc.TaskID == "" {
		writeText(w, http.StatusBadRequest, "name a project or a task, or pass all=1")
		return
	}
	f := TodoFilter{Status: q.Get("status"), Kind: strings.ToLower(q.Get("kind"))}
	if _, err := todoKind(f.Kind); err != nil {
		fail(w, err, "todos")
		return
	}
	if !every {
		f.ProjectID = sc.ProjectID
		if q.Get("only_task") == "1" || sc.ProjectID == "" {
			f.TaskID, f.OrAssigned = sc.TaskID, true
		}
	}
	state := q.Get("state")
	switch {
	case state == "all":
		f.Status, f.ClosedSince = "", s.store.now().Add(-7*24*time.Hour).UTC().Format(time.RFC3339)
	case state != "" && !slices.Contains(todoStates, state):
		writeText(w, http.StatusBadRequest, "state is in-progress, queued, waiting, ready, open or all")
		return
	case f.Status == "" || state != "":
		f.Status = "open"
	}
	f.Asc = state != "" || q.Get("format") == "text"
	ts, err := s.store.Todos(r.Context(), f)
	if err != nil {
		fail(w, err, "todos")
		return
	}
	views := make([]todoView, 0, len(ts))
	for _, d := range ts {
		if v := (todoView{Todo: d, State: todoStateName(d)}); state == "" || state == "all" || v.State == state {
			views = append(views, v)
		}
	}
	if q.Get("format") == "text" {
		writeText(w, http.StatusOK, todoListText(views, listOrigin(every, f)))
		return
	}
	writeJSON(w, map[string]any{"api_version": apiVersion, "todos": views})
}

func (s *Server) postTodo(w http.ResponseWriter, r *http.Request) {
	sc, _, _, ok := s.requireScope(w, r)
	if !ok {
		return
	}
	t, err := s.store.CreateTodo(r.Context(), sc, NewTodo{Text: r.FormValue("text"), Kind: r.FormValue("kind"),
		After: r.FormValue("after"), GateRepo: r.FormValue("gate_repo")})
	if err != nil {
		fail(w, err, "todo")
		return
	}
	if wantsJSON(r) {
		writeJSON(w, map[string]any{"api_version": apiVersion, "todo": t})
		return
	}
	writeText(w, http.StatusCreated, t.Handle)
}

func (s *Server) todoAction(w http.ResponseWriter, r *http.Request) {
	sc, _, _, ok := s.requireScope(w, r)
	if !ok {
		return
	}
	nth := 0
	if v := r.FormValue("nth"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeText(w, http.StatusBadRequest, "--nth needs a positive number")
			return
		}
		nth = n
	}
	handle := r.PathValue("handle")
	var t Todo
	var err error
	switch action := r.PathValue("action"); action {
	case "queue":
		t, err = s.store.QueueTodo(r.Context(), sc, handle, nth)
	case "unqueue":
		t, err = s.store.UnqueueTodo(r.Context(), sc, handle, nth)
	case "kind":
		t, err = s.store.SetTodoKind(r.Context(), sc, handle, r.FormValue("kind"), nth)
	case "open-gate":
		t, err = s.store.OpenGate(r.Context(), sc, handle, nth, actor(sc))
	case "gate":
		t, err = s.store.SetTodoGate(r.Context(), sc, handle, r.FormValue("after"), r.FormValue("gate_repo"), nth)
	default:
		status := map[string]string{"done": "done", "drop": "dropped", "reopen": "open"}[action]
		if status == "" {
			writeText(w, http.StatusBadRequest, "action is done, drop, reopen, queue, unqueue, kind, open-gate or gate")
			return
		}
		t, err = s.store.SetTodoStatus(r.Context(), sc, handle, status, nth)
	}
	if err != nil {
		fail(w, err, "todo with id '"+handle+"'")
		return
	}
	if wantsJSON(r) {
		writeJSON(w, map[string]any{"api_version": apiVersion, "todo": t})
		return
	}
	writeText(w, http.StatusOK, t.Handle)
}

// queueLine is one todo of the queue as the CLI prints it.
func queueLine(d Todo) string {
	line := fmt.Sprintf("(%s) %s%s — from %s", d.Handle, kindLabel(d), d.Text, todoOrigin(d))
	switch {
	case d.AssignedTaskName != "":
		line += " — in progress (task " + d.AssignedTaskName + ")"
	case d.ReturnedFromTaskName != "":
		line += " — back from task " + d.ReturnedFromTaskName
	}
	return line
}

// getQueue is the work queue: every project's without a scope, else the
// project's (a task outside any project: its own). assigned=1 adds the todos
// tasks are working on.
func (s *Server) getQueue(w http.ResponseWriter, r *http.Request) {
	sc, _, _, ok := s.scope(w, r)
	if !ok {
		return
	}
	f := QueueFilter{ProjectID: sc.ProjectID, WithAssigned: r.URL.Query().Get("assigned") == "1"}
	if sc.ProjectID == "" {
		f.TaskID = sc.TaskID
	}
	ts, err := s.store.Queue(r.Context(), f)
	if err != nil {
		fail(w, err, "queue")
		return
	}
	if wantsJSON(r) {
		if ts == nil {
			ts = []Todo{}
		}
		writeJSON(w, map[string]any{"api_version": apiVersion, "todos": ts})
		return
	}
	var b strings.Builder
	for _, d := range ts {
		b.WriteString(queueLine(d) + "\n")
	}
	writeText(w, http.StatusOK, b.String())
}

// assignTodos gives todos to a task: todo=<id or handle>, repeated. A handle
// is looked up in the scope the request names, else in the task's own.
func (s *Server) assignTodos(w http.ResponseWriter, r *http.Request) {
	t, ok := s.taskRef(w, r)
	if !ok {
		return
	}
	sc, _, _, ok := s.scope(w, r)
	if !ok {
		return
	}
	if sc.ProjectID == "" && sc.TaskID == "" {
		sc.ProjectID, sc.TaskID = t.ProjectID, t.ID
	}
	var ids []int64
	for _, ref := range r.Form["todo"] {
		if id, err := strconv.ParseInt(ref, 10, 64); err == nil {
			ids = append(ids, id)
			continue
		}
		d, err := s.store.ResolveTodo(r.Context(), sc, ref, 0)
		if err != nil {
			fail(w, err, "todo with id '"+ref+"'")
			return
		}
		ids = append(ids, d.ID)
	}
	todos, err := s.store.AssignTodos(r.Context(), t.ID, ids)
	if err != nil {
		fail(w, err, "todo")
		return
	}
	if wantsJSON(r) {
		writeJSON(w, map[string]any{"api_version": apiVersion, "todos": todos})
		return
	}
	var b strings.Builder
	for _, d := range todos {
		b.WriteString(d.Handle + "\n")
	}
	writeText(w, http.StatusOK, b.String())
}

// claimTodos takes todos for the task the request names, or releases them:
// todo=<handle>, repeated; steal=1 takes one another live task holds. The text
// answer is a line per todo: ok or refused, its handle, then a note or why.
func (s *Server) claimTodos(take bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sc, _, _, ok := s.scope(w, r)
		if !ok {
			return
		}
		if sc.TaskID == "" {
			writeText(w, http.StatusBadRequest, "a todo is taken or released by a task: name it with task=")
			return
		}
		var res BulkResult
		var err error
		if take {
			res, err = s.store.TakeTodos(r.Context(), sc.TaskID, sc.SessionID, r.Form["todo"], r.FormValue("steal") == "1")
		} else {
			res, err = s.store.ReleaseTodos(r.Context(), sc.TaskID, r.Form["todo"])
		}
		if err != nil {
			fail(w, err, "task")
			return
		}
		if wantsJSON(r) {
			writeJSON(w, map[string]any{"api_version": apiVersion, "result": res})
			return
		}
		var b strings.Builder
		for _, d := range res.Done {
			fmt.Fprintf(&b, "ok\t%s\t%s\n", d.Handle, d.Note)
		}
		for _, f := range res.Failed {
			fmt.Fprintf(&b, "refused\t%s\t%s\n", f.Handle, f.Reason)
		}
		writeText(w, http.StatusOK, b.String())
	}
}

// docScope reads a document address: within a project, tasks/<task>/<path>
// is that task's own document.
func (s *Server) docScope(w http.ResponseWriter, r *http.Request) (Scope, string, bool) {
	sc, _, _, ok := s.requireScope(w, r)
	if !ok {
		return sc, "", false
	}
	p, ok := CleanDocPath(r.FormValue("path"))
	if !ok {
		writeText(w, http.StatusBadRequest, "path must be relative and must not contain '..'")
		return sc, "", false
	}
	if rest, found := strings.CutPrefix(p, "tasks/"); found && sc.ProjectID != "" && r.FormValue("task") == "" {
		name, rel, ok := strings.Cut(rest, "/")
		if ok && ValidName(name) {
			t, err := s.store.TaskInProject(r.Context(), sc.ProjectID, name)
			switch {
			case err == nil:
				sc.TaskID, p = t.ID, rel
			case !errors.Is(err, ErrNotFound):
				fail(w, err, "task")
				return sc, "", false
			}
		}
	}
	return sc, p, true
}

func (s *Server) listDocs(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("scope") == "everything" {
		s.listAllDocs(w, r)
		return
	}
	sc, _, _, ok := s.requireScope(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	f := DocFilter{ProjectID: sc.ProjectID, Prefix: q.Get("prefix"), Kind: q.Get("kind")}
	switch {
	case q.Get("scope") == "task" || sc.ProjectID == "":
		f.TaskID = sc.TaskID
	case q.Get("scope") == "all":
		f.WithTasks = true
	}
	ds, err := s.store.Docs(r.Context(), f)
	if err != nil {
		fail(w, err, "documents")
		return
	}
	if wantsJSON(r) {
		writeJSON(w, map[string]any{"api_version": apiVersion, "documents": ds})
		return
	}
	var b strings.Builder
	for _, d := range ds {
		fmt.Fprintf(&b, "%s\t%s\t%d\t%s\n", d.FullPath(), d.Kind, d.Size, d.UpdatedAt)
	}
	writeText(w, http.StatusOK, b.String())
}

// listAllDocs is every document of every project and task, newest update
// first: kind=, project=, q= (in the path), agent=1 (last written by an agent
// and not since by the operator), limit= and offset=.
func (s *Server) listAllDocs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := DocListFilter{Kind: q.Get("kind"), Text: q.Get("q"), AgentOnly: q.Get("agent") == "1"}
	f.Limit, _ = strconv.Atoi(q.Get("limit"))
	f.Offset, _ = strconv.Atoi(q.Get("offset"))
	if f.Kind != "" && !validKind(f.Kind) {
		writeText(w, http.StatusBadRequest, "invalid kind "+f.Kind)
		return
	}
	if ref := q.Get("project"); ref != "" {
		p, err := s.store.ResolveProject(r.Context(), ref)
		if err != nil {
			fail(w, err, "project")
			return
		}
		f.ProjectID = p.ID
	}
	es, err := s.store.DocList(r.Context(), f)
	if err != nil {
		fail(w, err, "documents")
		return
	}
	if wantsJSON(r) {
		writeJSON(w, map[string]any{"api_version": apiVersion, "documents": es})
		return
	}
	var b strings.Builder
	for _, e := range es {
		who := "you-or-imported"
		if e.ByAgent() {
			who = e.ByRole + ":" + e.By
		}
		fmt.Fprintf(&b, "%s\t%s\t%s\t%s\t%s\t%s\t%d\n", e.UpdatedAt, e.Kind, e.ProjectName, e.TaskName, e.Path, who, e.Size)
	}
	writeText(w, http.StatusOK, b.String())
}

func (s *Server) getDoc(w http.ResponseWriter, r *http.Request) {
	sc, p, ok := s.docScope(w, r)
	if !ok {
		return
	}
	if sc.TaskID == "" && sc.ProjectID != "" && isView(p) {
		body, err := s.store.View(r.Context(), sc.ProjectID, p)
		if err != nil {
			fail(w, err, "'"+p+"'")
			return
		}
		writeText(w, http.StatusOK, body)
		return
	}
	d, err := s.store.Doc(r.Context(), sc, p)
	if err != nil {
		fail(w, err, "'"+p+"'")
		return
	}
	w.Header().Set("Content-Type", d.Mime)
	// A stored page is someone's HTML: render it in a sandbox with no access to
	// this origin, so it cannot read the token cookie or call the API.
	w.Header().Set("Content-Security-Policy", "sandbox allow-scripts")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(d.Body)
}

func (s *Server) putDoc(w http.ResponseWriter, r *http.Request) {
	// The body is the document. A form body would be read as fields by the
	// FormValue calls below, and the document saved empty.
	if ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); ct == "application/x-www-form-urlencoded" || ct == "multipart/form-data" {
		writeText(w, http.StatusUnsupportedMediaType, "send the document as the request body (Content-Type: application/octet-stream), with path and kind in the query")
		return
	}
	sc, p, ok := s.docScope(w, r)
	if !ok {
		return
	}
	if isView(p) && sc.TaskID == "" {
		writeText(w, http.StatusConflict, p+" is assembled from the project's entries; record with iwork log / todo / decided")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxDocumentBytes+1))
	if err != nil {
		fail(w, err, "body")
		return
	}
	d, err := s.store.PutDoc(r.Context(), sc, p, r.URL.Query().Get("kind"), body)
	if err != nil {
		fail(w, err, "'"+p+"'")
		return
	}
	writeText(w, http.StatusOK, d.FullPath())
}

func (s *Server) deleteDoc(w http.ResponseWriter, r *http.Request) {
	sc, p, ok := s.docScope(w, r)
	if !ok {
		return
	}
	if err := s.store.DeleteDoc(r.Context(), sc, p); err != nil {
		fail(w, err, "'"+p+"'")
		return
	}
	writeText(w, http.StatusOK, "deleted "+p)
}

func (s *Server) getContext(w http.ResponseWriter, r *http.Request) {
	sc, _, task, ok := s.requireScope(w, r)
	if !ok {
		return
	}
	n, _ := strconv.Atoi(r.URL.Query().Get("n"))
	var text string
	var err error
	if task != nil {
		text, err = s.store.TaskContext(r.Context(), task.ID, n)
	} else {
		text, err = s.store.ProjectContext(r.Context(), sc.ProjectID, "", n)
	}
	if err != nil {
		fail(w, err, "context")
		return
	}
	writeText(w, http.StatusOK, text)
}

func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := SearchFilter{Source: q.Get("source")}
	f.Limit, _ = strconv.Atoi(q.Get("limit"))
	if q.Get("all") != "1" {
		sc, _, _, ok := s.scope(w, r)
		if !ok {
			return
		}
		f.ProjectID = sc.ProjectID
		if q.Get("only_task") == "1" || sc.ProjectID == "" {
			f.TaskID = sc.TaskID
		}
	}
	started := time.Now()
	hits, err := s.store.Search(r.Context(), q.Get("q"), f)
	if err != nil {
		fail(w, err, "search")
		return
	}
	rec := s.searchRecord(r, "cli", strings.TrimSpace(q.Get("q")))
	rec.Only, rec.ResultCount, rec.Top = f.Source, len(hits), logHits(hits)
	switch {
	case f.TaskID != "":
		rec.Scope, rec.ScopeTaskID, rec.ScopeProjectID = "task", f.TaskID, f.ProjectID
	case f.ProjectID != "":
		rec.Scope, rec.ScopeProjectID = "project", f.ProjectID
	}
	s.logSearch(rec, time.Since(started))
	if wantsJSON(r) {
		writeJSON(w, map[string]any{"api_version": apiVersion, "hits": hits})
		return
	}
	writeText(w, http.StatusOK, hitLines(hits))
}

// hitLines is the text 'iwork search' prints.
func hitLines(hits []SearchHit) string {
	var b strings.Builder
	for _, h := range hits {
		where := h.ProjectName
		if h.TaskName != "" {
			where = strings.TrimPrefix(where+"/"+h.TaskName, "/")
		}
		fmt.Fprintf(&b, "[%s %s] %s: %s\n", h.Source, h.Title, where, h.Snippet)
	}
	return b.String()
}

func (s *Server) listSessions(w http.ResponseWriter, r *http.Request) {
	sc, _, _, ok := s.scope(w, r)
	if !ok {
		return
	}
	f := SessionFilter{ProjectID: sc.ProjectID, Assistant: sc.ProjectID == "" && sc.TaskID == ""}
	if sc.ProjectID == "" {
		f.TaskID = sc.TaskID
	}
	ss, err := s.store.LiveSessions(r.Context(), f)
	if err != nil {
		fail(w, err, "sessions")
		return
	}
	s.effective(r.Context(), ss)
	if ss == nil {
		ss = []Session{}
	}
	if wantsJSON(r) {
		writeJSON(w, agentsJSON(sc, ss))
		return
	}
	var b strings.Builder
	for _, x := range ss {
		age := ""
		if t, err := time.Parse(time.RFC3339, x.StateAt); err == nil {
			age = strconv.Itoa(int(time.Since(t).Seconds()))
		}
		pid := ""
		if x.PID > 0 {
			pid = strconv.Itoa(x.PID)
		}
		fmt.Fprintf(&b, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%t\n", x.TaskName, x.Role, x.ID, pid, x.Pane, x.Transcript, age, x.ServerName, x.State, x.Unknown)
	}
	writeText(w, http.StatusOK, b.String())
}

// agentsJSON is 'iwork project agents --json': the shape masters join on, with
// null rather than "" for what is absent, so a consumer testing for a pane
// does not have to know that an empty string means there is none.
func agentsJSON(sc Scope, ss []Session) map[string]any {
	agents := []map[string]any{}
	project := ""
	for _, x := range ss {
		project = x.ProjectName
		var pid any
		if x.PID > 0 {
			pid = x.PID
		}
		var age any
		if t, err := time.Parse(time.RFC3339, x.StateAt); err == nil {
			age = int(time.Since(t).Seconds())
		}
		agents = append(agents, map[string]any{
			"task": nullable(x.TaskName), "task_id": nullable(x.TaskID), "role": x.Role, "session": x.ID, "pid": pid,
			"pane": nullable(x.Pane), "transcript": nullable(x.Transcript), "last_active_seconds": age,
			"server": x.ServerName, "state": x.State, "unknown": x.Unknown, "effective_state": x.Effective, "background": nullable(x.Background), "attention": x.Attn,
		})
	}
	return map[string]any{"api_version": apiVersion, "project": nullable(project), "project_id": nullable(sc.ProjectID), "agents": agents}
}

func (s *Server) startSession(w http.ResponseWriter, r *http.Request) {
	var sc Scope
	ok := true
	if r.FormValue("role") == "assistant" {
		sc, _, _, ok = s.scope(w, r)
	} else {
		sc, _, _, ok = s.requireScope(w, r)
	}
	if !ok {
		return
	}
	pid, _ := strconv.Atoi(r.FormValue("pid"))
	n := NewSession{ID: r.FormValue("id"), Agent: r.FormValue("agent"), Role: r.FormValue("role"), TaskID: sc.TaskID,
		ProjectID: sc.ProjectID, PID: pid, Pane: r.FormValue("pane"), Transcript: r.FormValue("transcript"), PlanID: sc.PlanID}
	role, note, err := s.store.RegisterSession(r.Context(), n)
	if err != nil {
		fail(w, err, "session")
		return
	}
	writeText(w, http.StatusCreated, n.ID+"\t"+role+"\t"+note)
}

func (s *Server) sessionAction(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var err error
	switch r.PathValue("action") {
	case "end":
		// Claude ending under a holder that runs on is a pause: the next
		// message starts it again on the same conversation.
		if ts, _ := s.store.deliveryTargets(r.Context(), id); ts[id].Pane == heldPane && s.heldAlive(id) {
			break
		}
		err = s.store.EndSession(r.Context(), id, r.FormValue("reason"))
	case "state":
		state := r.FormValue("state")
		if err = s.store.SetSessionState(r.Context(), id, state); err == nil {
			s.sessionStateChanged(r.Context(), id, state)
		}
	default:
		writeText(w, http.StatusNotFound, "no such session action")
		return
	}
	if err != nil {
		fail(w, err, "session '"+id+"'")
		return
	}
	writeText(w, http.StatusOK, "")
}

func (s *Server) templateProject(w http.ResponseWriter, r *http.Request) (string, bool) {
	ref := r.URL.Query().Get("project")
	if ref == "" {
		return "", true
	}
	p, err := s.store.ResolveProject(r.Context(), ref)
	if err != nil {
		fail(w, err, "project '"+ref+"'")
		return "", false
	}
	return p.ID, true
}

func (s *Server) listTemplates(w http.ResponseWriter, r *http.Request) {
	projectID, ok := s.templateProject(w, r)
	if !ok {
		return
	}
	var b strings.Builder
	for _, n := range TemplateNames {
		_, source, err := s.store.Template(r.Context(), n, projectID)
		if err != nil {
			fail(w, err, "template")
			return
		}
		fmt.Fprintf(&b, "%s\t%s\n", n, source)
	}
	writeText(w, http.StatusOK, b.String())
}

func (s *Server) getTemplate(w http.ResponseWriter, r *http.Request) {
	projectID, ok := s.templateProject(w, r)
	if !ok {
		return
	}
	body, source, err := s.store.Template(r.Context(), r.PathValue("name"), projectID)
	if err != nil {
		fail(w, err, "template")
		return
	}
	w.Header().Set("X-Iwork-Template-Source", source)
	writeText(w, http.StatusOK, body)
}

func (s *Server) putTemplate(w http.ResponseWriter, r *http.Request) {
	projectID, ok := s.templateProject(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxTemplateBytes+1))
	if err != nil {
		fail(w, err, "body")
		return
	}
	sc, _, _, ok := s.scope(w, r)
	if !ok {
		return
	}
	if err := s.store.SetTemplate(r.Context(), r.PathValue("name"), projectID, string(body), sc.SessionID); err != nil {
		fail(w, err, "template")
		return
	}
	writeText(w, http.StatusOK, "")
}

func (s *Server) resetTemplate(w http.ResponseWriter, r *http.Request) {
	projectID, ok := s.templateProject(w, r)
	if !ok {
		return
	}
	if err := s.store.ResetTemplate(r.Context(), r.PathValue("name"), projectID); err != nil {
		fail(w, err, "template")
		return
	}
	writeText(w, http.StatusOK, "")
}

// render fills a template for a task or project: what goes into a CLAUDE.md,
// or what a session hook prints.
func (s *Server) renderTemplate(w http.ResponseWriter, r *http.Request) {
	sc, proj, task, ok := s.requireScope(w, r)
	if !ok {
		return
	}
	var text string
	var err error
	if name := r.PathValue("name"); name == "plan-session" {
		if sc.PlanID == 0 {
			writeText(w, http.StatusBadRequest, "name the plan")
			return
		}
		text, err = s.store.RenderPlanSession(r.Context(), sc.PlanID)
	} else {
		text, err = s.store.Render(r.Context(), name, task, proj)
	}
	if err != nil {
		fail(w, err, "template")
		return
	}
	writeText(w, http.StatusOK, text)
}

func (s *Server) listRepoGroups(w http.ResponseWriter, r *http.Request) {
	gs, err := s.store.RepoGroups(r.Context())
	if err != nil {
		fail(w, err, "repo groups")
		return
	}
	var b strings.Builder
	for _, g := range gs {
		fmt.Fprintf(&b, "%s\t%s\n", g.Name, g.Repos)
	}
	writeText(w, http.StatusOK, b.String())
}

func (s *Server) putRepoGroup(w http.ResponseWriter, r *http.Request) {
	if err := s.store.SetRepoGroup(r.Context(), r.PathValue("name"), r.FormValue("repos")); err != nil {
		fail(w, err, "repo group")
		return
	}
	writeText(w, http.StatusOK, "")
}

func (s *Server) deleteRepoGroup(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DeleteRepoGroup(r.Context(), r.PathValue("name")); err != nil {
		fail(w, err, "repo group '"+r.PathValue("name")+"'")
		return
	}
	writeText(w, http.StatusOK, "")
}

// eventStream is Server-Sent Events: one 'change' per row of the changes
// table, whichever server wrote it, and a comment every 20s so proxies and
// the browser keep the connection open.
func (s *Server) eventStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	ch := s.store.events.Subscribe()
	defer s.store.events.Unsubscribe(ch)
	fmt.Fprint(w, "retry: 3000\n\n")
	flusher.Flush()
	tick := time.NewTicker(20 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.streams.Done():
			return
		case e := <-ch:
			b, _ := json.Marshal(e)
			name := "change"
			if e.Kind == "lines" {
				name = "lines"
			}
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, b)
			flusher.Flush()
		case <-tick.C:
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		}
	}
}
