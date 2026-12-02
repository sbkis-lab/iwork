package main

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"os/exec"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
)

//go:embed web
var webFS embed.FS

var markdown = goldmark.New(goldmark.WithExtensions(extension.GFM))

var pages = map[string]*template.Template{}

func init() {
	for _, page := range []string{"overview", "project", "task", "doc", "edit", "todos", "search", "memories", "memory", "new", "templates", "template", "error"} {
		pages[page] = template.Must(template.New("").Funcs(templateFuncs).ParseFS(webFS, "web/templates/layout.html", "web/templates/"+page+".html"))
	}
}

var templateFuncs = template.FuncMap{
	"ago":   ago,
	"md":    renderMarkdown,
	"short": shortID,
	"query": url.QueryEscape,
	"bytes": humanBytes,
	"base":  path.Base,
	"eq2":   func(a, b string) bool { return a == b },
	"list":  func(items ...string) []string { return items },
	"docURL": func(d Document) string {
		v := url.Values{"path": {d.Path}}
		if d.TaskID != "" {
			v.Set("task", d.TaskID)
		} else {
			v.Set("project", d.ProjectID)
		}
		return "/doc?" + v.Encode()
	},
	"hitURL": func(h SearchHit) string {
		switch h.Source {
		case "doc":
			return "/doc?id=" + url.QueryEscape(h.Ref)
		case "todo":
			if h.ProjectID != "" {
				return "/p/" + h.ProjectID + "#todos"
			}
			return "/t/" + h.TaskID
		}
		if h.TaskID != "" {
			return "/t/" + h.TaskID
		}
		return "/p/" + h.ProjectID
	},
}

func ago(rfc string) string {
	t, err := time.Parse(time.RFC3339, rfc)
	if err != nil || rfc == "" {
		return ""
	}
	d := time.Since(t)
	switch {
	case d < 90*time.Second:
		return "just now"
	case d < 90*time.Minute:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 36*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 60*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
	return t.Local().Format("2 Jan 2006")
}

// Raw HTML in a document is dropped (goldmark's default), so a note cannot
// script the panel it is shown in.
func renderMarkdown(src string) template.HTML {
	var b bytes.Buffer
	if err := markdown.Convert([]byte(src), &b); err != nil {
		return template.HTML("<pre>" + template.HTMLEscapeString(src) + "</pre>")
	}
	return template.HTML(b.String())
}

type pageData map[string]any

func (s *Server) render(w http.ResponseWriter, r *http.Request, page string, data pageData) {
	s.renderStatus(w, r, http.StatusOK, page, data)
}

func (s *Server) renderStatus(w http.ResponseWriter, r *http.Request, status int, page string, data pageData) {
	data["Self"] = r.URL.RequestURI()
	data["Spawn"] = s.config.AllowSpawn && s.config.IworkBin != ""
	data["Memories"] = s.config.ClaudeDir != ""
	if me, err := s.store.Server(r.Context(), s.store.Self); err == nil {
		data["Me"] = me
	}
	if _, ok := data["Live"]; !ok {
		data["Live"] = true
	}
	var b bytes.Buffer
	if err := pages[page].ExecuteTemplate(&b, "layout", data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// htmx adds an inline <style> for its indicators, hence 'unsafe-inline'
	// for styles only.
	w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'")
	w.WriteHeader(status)
	_, _ = b.WriteTo(w)
}

func (s *Server) uiError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	s.renderStatus(w, r, status, "error", pageData{"Title": "Error", "Message": msg, "Live": false})
}

func back(w http.ResponseWriter, r *http.Request, fallback string) {
	to := fallback
	if ref := r.Header.Get("Referer"); ref != "" {
		if u, err := url.Parse(ref); err == nil && u.Path != "" {
			to = u.RequestURI()
		}
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (s *Server) uiRoutes() {
	m := s.mux
	static, _ := fs.Sub(webFS, "web/static")
	m.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(static))))
	m.HandleFunc("GET /{$}", s.uiOverview)
	m.HandleFunc("POST /projects", s.uiCreateProject)
	m.HandleFunc("POST /servers/self", s.uiRenameSelf)
	m.HandleFunc("GET /p/{ref}", s.uiProject)
	m.HandleFunc("POST /p/{ref}/capture", s.uiCapture)
	m.HandleFunc("POST /todos/{id}/{action}", s.uiTodo)
	m.HandleFunc("GET /t/{ref}", s.uiTask)
	m.HandleFunc("GET /doc", s.uiDoc)
	m.HandleFunc("POST /doc", s.uiSaveDoc)
	m.HandleFunc("GET /raw", s.getDoc)
	m.HandleFunc("GET /todos", s.uiTodos)
	m.HandleFunc("GET /search", s.uiSearch)
	m.HandleFunc("GET /memories", s.uiMemories)
	m.HandleFunc("GET /memories/{slug}/{name}", s.uiMemory)
	m.HandleFunc("GET /templates", s.uiTemplates)
	m.HandleFunc("GET /templates/{name}", s.uiTemplate)
	m.HandleFunc("POST /templates/{name}", s.uiSaveTemplate)
	m.HandleFunc("GET /new", s.uiNew)
	m.HandleFunc("POST /new", s.uiSpawn)
}

type ProjectSummary struct {
	Project    Project
	Goal       string
	OpenTodos  int
	LastAt     string
	Live       []Task
	Sessions   []Session
	Master     *Session
	Waiting    int
	Working    int
	Servers    []string
	Workspaces []Workspace
}

func (s *Server) projectSummary(r *http.Request, p Project) (ProjectSummary, error) {
	ctx := r.Context()
	sum := ProjectSummary{Project: p, Goal: s.store.ProjectGoal(ctx, p.ID)}
	var err error
	if sum.OpenTodos, sum.LastAt, err = s.store.ProjectActivity(ctx, p.ID); err != nil {
		return sum, err
	}
	if sum.Live, err = s.store.Tasks(ctx, TaskFilter{ProjectID: p.ID, Status: "active"}); err != nil {
		return sum, err
	}
	if sum.Sessions, err = s.store.LiveSessions(ctx, SessionFilter{ProjectID: p.ID}); err != nil {
		return sum, err
	}
	sum.Workspaces, _ = s.store.Workspaces(ctx, p.ID)
	servers := map[string]bool{}
	for i := range sum.Sessions {
		x := sum.Sessions[i]
		if x.Role == "master" && sum.Master == nil {
			sum.Master = &x
		}
		switch x.State {
		case "waiting":
			sum.Waiting++
		case "working":
			sum.Working++
		}
		servers[x.ServerName] = true
	}
	for _, t := range sum.Live {
		if t.Location != nil {
			servers[t.Location.ServerName] = true
		}
	}
	for n := range servers {
		if n != "" {
			sum.Servers = append(sum.Servers, n)
		}
	}
	sort.Strings(sum.Servers)
	return sum, nil
}

func (s *Server) uiOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	projects, err := s.store.Projects(ctx, false)
	if err != nil {
		s.uiError(w, r, 500, err.Error())
		return
	}
	var sums []ProjectSummary
	for _, p := range projects {
		sum, err := s.projectSummary(r, p)
		if err != nil {
			s.uiError(w, r, 500, err.Error())
			return
		}
		sums = append(sums, sum)
	}
	sort.SliceStable(sums, func(i, j int) bool {
		if (sums[i].Waiting > 0) != (sums[j].Waiting > 0) {
			return sums[i].Waiting > 0
		}
		return sums[i].LastAt > sums[j].LastAt
	})
	sessions, _ := s.store.LiveSessions(ctx, SessionFilter{})
	var waiting, working []Session
	for _, x := range sessions {
		switch x.State {
		case "waiting":
			waiting = append(waiting, x)
		case "working":
			working = append(working, x)
		}
	}
	loose, _ := s.store.Tasks(ctx, TaskFilter{NoProject: true, Status: "active"})
	servers, _ := s.store.Servers(ctx)
	recent, _ := s.store.Log(ctx, LogFilter{Limit: 40})
	s.render(w, r, "overview", pageData{"Title": "Overview", "Projects": sums, "Waiting": waiting, "Working": working,
		"Loose": loose, "Servers": servers, "Recent": recent})
}

func (s *Server) uiCreateProject(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("name"))
	p, err := s.store.CreateProject(r.Context(), name, "")
	if err != nil {
		s.uiError(w, r, 400, "Could not create project '"+name+"': "+err.Error())
		return
	}
	http.Redirect(w, r, "/p/"+p.ID, http.StatusSeeOther)
}

func (s *Server) uiRenameSelf(w http.ResponseWriter, r *http.Request) {
	if err := s.store.RenameServer(r.Context(), s.store.Self, r.FormValue("name")); err != nil {
		s.uiError(w, r, 400, err.Error())
		return
	}
	back(w, r, "/")
}

func (s *Server) uiProject(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, err := s.store.ResolveProject(ctx, r.PathValue("ref"))
	if err != nil {
		s.uiError(w, r, 404, "No project '"+r.PathValue("ref")+"'.")
		return
	}
	q := r.URL.Query()
	sum, err := s.projectSummary(r, p)
	if err != nil {
		s.uiError(w, r, 500, err.Error())
		return
	}
	before, _ := strconv.ParseInt(q.Get("before"), 10, 64)
	f := LogFilter{ProjectID: p.ID, Kind: q.Get("kind"), Query: q.Get("q"), Limit: 60, Before: before}
	if tn := q.Get("task"); tn != "" {
		if t, err := s.store.ResolveTask(ctx, tn); err == nil {
			f.TaskID = t.ID
		}
	}
	entries, err := s.store.Log(ctx, f)
	if err != nil {
		s.uiError(w, r, 500, err.Error())
		return
	}
	var older int64
	if len(entries) == f.Limit {
		older = entries[len(entries)-1].ID
	}
	todos, _ := s.store.Todos(ctx, TodoFilter{ProjectID: p.ID, Status: "open"})
	docs, _ := s.store.Docs(ctx, DocFilter{ProjectID: p.ID})
	var handoffs, notes []Document
	for _, d := range docs {
		switch d.Kind {
		case "handoff":
			handoffs = append(handoffs, d)
		case "project":
		default:
			notes = append(notes, d)
		}
	}
	sort.SliceStable(handoffs, func(i, j int) bool { return path.Base(handoffs[i].Path) > path.Base(handoffs[j].Path) })
	past, _ := s.store.Tasks(ctx, TaskFilter{ProjectID: p.ID, Status: "closed"})
	brief, _ := s.store.Doc(ctx, Scope{ProjectID: p.ID}, "PROJECT.md")
	taskSessions := map[string][]Session{}
	for _, x := range sum.Sessions {
		if x.TaskID != "" {
			taskSessions[x.TaskID] = append(taskSessions[x.TaskID], x)
		}
	}
	type liveRow struct {
		Task     Task
		State    string
		Sessions []Session
	}
	var live []liveRow
	for _, t := range sum.Live {
		live = append(live, liveRow{t, combineState(taskSessions[t.ID]), taskSessions[t.ID]})
	}
	memSlug, memFiles := s.projectMemory(sum.Workspaces)
	s.render(w, r, "project", pageData{
		"Title": p.Name, "Project": p.ID, "P": p, "Summary": sum, "Log": entries, "Older": older, "Filter": f, "TaskFilter": q.Get("task"),
		"Todos": todos, "Handoffs": handoffs, "Notes": notes, "LiveTasks": live, "PastTasks": past, "Brief": brief,
		"MemorySlug": memSlug, "MemoryFiles": memFiles,
	})
}

func (s *Server) uiCapture(w http.ResponseWriter, r *http.Request) {
	p, err := s.store.ResolveProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		s.uiError(w, r, 404, "No such project.")
		return
	}
	sc := Scope{ProjectID: p.ID}
	kind, text := r.FormValue("kind"), r.FormValue("text")
	if kind == "todo" {
		_, err = s.store.AddTodo(r.Context(), sc, text)
	} else {
		_, err = s.store.AppendLog(r.Context(), sc, kind, text)
	}
	if err != nil {
		s.uiError(w, r, 400, err.Error())
		return
	}
	back(w, r, "/p/"+p.ID)
}

func (s *Server) uiTodo(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	ts, err := s.store.queryTodos(r.Context(), `WHERE d.id = ?`, id)
	if err != nil || len(ts) == 0 {
		s.uiError(w, r, 404, "No such todo.")
		return
	}
	status := map[string]string{"done": "done", "drop": "dropped", "reopen": "open"}[r.PathValue("action")]
	if status == "" {
		s.uiError(w, r, 400, "unknown action")
		return
	}
	// By row, not by handle, so an old collision cannot make a click mean
	// another todo; and closed by no task, since the operator closed it.
	if _, err := s.store.setTodoStatus(r.Context(), ts[0], status, "", ""); err != nil {
		s.uiError(w, r, 500, err.Error())
		return
	}
	back(w, r, "/todos")
}

func (s *Server) uiTask(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	t, err := s.store.ResolveTask(ctx, r.PathValue("ref"))
	if err != nil {
		s.uiError(w, r, 404, "No task '"+r.PathValue("ref")+"'.")
		return
	}
	events, _ := s.store.TaskEvents(ctx, t.ID, "")
	entries, _ := s.store.Log(ctx, LogFilter{TaskID: t.ID, Limit: 200})
	todos, _ := s.store.Todos(ctx, TodoFilter{TaskID: t.ID})
	docs, _ := s.store.Docs(ctx, DocFilter{ProjectID: t.ProjectID, TaskID: t.ID})
	sessions, _ := s.store.LiveSessions(ctx, SessionFilter{TaskID: t.ID})
	sc := Scope{ProjectID: t.ProjectID, TaskID: t.ID}
	brief, _ := s.store.Doc(ctx, sc, "BRIEF.md")
	report, _ := s.store.Doc(ctx, sc, "report.md")
	slug, files := "", []MemoryFile(nil)
	if t.Location != nil && t.Location.ServerID == s.store.Self {
		slug = claudeSlug(t.Location.Path)
		files = s.memoryFiles(slug)
	}
	s.render(w, r, "task", pageData{
		"Title": t.Name, "Project": t.ProjectID, "T": t, "Events": events, "Log": entries, "Todos": todos, "Docs": docs,
		"Sessions": sessions, "State": combineState(sessions), "Brief": string(brief.Body), "Report": string(report.Body),
		"MemorySlug": slug, "MemoryFiles": files,
	})
}

func (s *Server) docFromQuery(r *http.Request) (Document, error) {
	ctx := r.Context()
	q := r.URL.Query()
	if id := q.Get("id"); id != "" {
		return s.store.DocByID(ctx, id)
	}
	sc := Scope{}
	if ref := q.Get("task"); ref != "" {
		t, err := s.store.ResolveTask(ctx, ref)
		if err != nil {
			return Document{}, err
		}
		sc.TaskID, sc.ProjectID = t.ID, t.ProjectID
	} else if ref := q.Get("project"); ref != "" {
		p, err := s.store.ResolveProject(ctx, ref)
		if err != nil {
			return Document{}, err
		}
		sc.ProjectID = p.ID
		if isView(q.Get("path")) {
			body, err := s.store.View(ctx, p.ID, q.Get("path"))
			return Document{ProjectID: p.ID, ProjectName: p.Name, Path: q.Get("path"), Kind: "view", Mime: "text/plain; charset=utf-8", Body: []byte(body), Size: int64(len(body))}, err
		}
	}
	return s.store.Doc(ctx, sc, q.Get("path"))
}

func (s *Server) uiDoc(w http.ResponseWriter, r *http.Request) {
	d, err := s.docFromQuery(r)
	if err != nil {
		s.uiError(w, r, 404, "No such document.")
		return
	}
	if r.URL.Query().Get("edit") == "1" && IsText(d.Mime) && d.Kind != "view" && d.Kind != "archive" {
		s.render(w, r, "edit", pageData{"Title": "Edit " + d.Path, "Project": d.ProjectID, "Doc": d, "Body": string(d.Body), "Live": false})
		return
	}
	revs, _ := s.store.Revisions(r.Context(), d.ID)
	kind := "binary"
	switch {
	case strings.HasPrefix(d.Mime, "text/markdown"):
		kind = "markdown"
	case strings.HasPrefix(d.Mime, "text/html"):
		kind = "html"
	case strings.HasPrefix(d.Mime, "image/"):
		kind = "image"
	case IsText(d.Mime):
		kind = "text"
	}
	raw := url.Values{"path": {d.Path}}
	if d.TaskID != "" {
		raw.Set("task", d.TaskID)
	} else {
		raw.Set("project", d.ProjectID)
	}
	s.render(w, r, "doc", pageData{"Title": d.Path, "Project": d.ProjectID, "Doc": d, "Body": string(d.Body), "Kind": kind,
		"Revisions": revs, "Raw": "/raw?" + raw.Encode()})
}

func (s *Server) uiSaveDoc(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxDocumentBytes)
	if err := r.ParseForm(); err != nil {
		s.uiError(w, r, 400, "Could not read the form: "+err.Error())
		return
	}
	if _, ok := r.PostForm["body"]; !ok {
		s.uiError(w, r, 400, "The form had no body field; nothing was saved.")
		return
	}
	d, err := s.store.DocByID(r.Context(), r.PostForm.Get("id"))
	if err != nil {
		s.uiError(w, r, 404, "No such document.")
		return
	}
	// Browsers send a textarea with CRLF line ends; the document keeps its own.
	body := r.PostForm.Get("body")
	if !bytes.Contains(d.Body, []byte("\r\n")) {
		body = strings.ReplaceAll(body, "\r\n", "\n")
	}
	if _, err := s.store.PutDocOver(r.Context(), Scope{ProjectID: d.ProjectID, TaskID: d.TaskID}, d.Path, d.Kind, []byte(body), r.PostForm.Get("sha256")); err != nil {
		if errors.Is(err, ErrConflict) {
			s.uiError(w, r, http.StatusConflict, d.Path+" was changed by someone else after you opened it, so your edit was not saved. "+
				"Go back to copy your text, then open the document again to see the newer version.")
			return
		}
		s.uiError(w, r, 400, err.Error())
		return
	}
	http.Redirect(w, r, "/doc?id="+url.QueryEscape(d.ID), http.StatusSeeOther)
}

func (s *Server) uiTodos(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	f := TodoFilter{Status: q.Get("status"), Query: q.Get("q")}
	if f.Status == "" {
		f.Status = "open"
	}
	if ref := q.Get("project"); ref != "" {
		if p, err := s.store.ResolveProject(ctx, ref); err == nil {
			f.ProjectID = p.ID
		}
	}
	todos, err := s.store.Todos(ctx, f)
	if err != nil {
		s.uiError(w, r, 500, err.Error())
		return
	}
	projects, _ := s.store.Projects(ctx, false)
	type group struct {
		Name, Link string
		Todos      []Todo
	}
	var groups []group
	index := map[string]int{}
	for _, t := range todos {
		key, name, link := t.ProjectID, t.ProjectName, "/p/"+t.ProjectID
		if key == "" {
			key, name, link = "t:"+t.TaskID, t.TaskName+" (task)", "/t/"+t.TaskID
		}
		i, ok := index[key]
		if !ok {
			i = len(groups)
			index[key] = i
			groups = append(groups, group{Name: name, Link: link})
		}
		groups[i].Todos = append(groups[i].Todos, t)
	}
	s.render(w, r, "todos", pageData{"Title": "Todos", "Groups": groups, "Filter": f, "ProjectRef": q.Get("project"), "Projects": projects, "Count": len(todos)})
}

func (s *Server) uiSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	var hits []SearchHit
	var errText string
	if q != "" {
		var err error
		hits, err = s.store.Search(r.Context(), q, SearchFilter{Limit: 200})
		if err != nil {
			errText = err.Error()
		}
	}
	s.render(w, r, "search", pageData{"Title": "Search", "Q": q, "Hits": hits, "Error": errText, "Live": false})
}

func (s *Server) projectMemory(ws []Workspace) (string, []MemoryFile) {
	for _, w := range ws {
		if w.ServerID == s.store.Self {
			slug := claudeSlug(w.Path)
			return slug, s.memoryFiles(slug)
		}
	}
	return "", nil
}

func (s *Server) uiMemories(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "memories", pageData{"Title": "Claude memories", "Sets": s.MemorySets(r.Context()), "Live": false})
}

func (s *Server) uiMemory(w http.ResponseWriter, r *http.Request) {
	slug, name := r.PathValue("slug"), r.PathValue("name")
	body, ok := s.readMemory(r.Context(), slug, name)
	if !ok {
		s.uiError(w, r, 404, "No such memory file.")
		return
	}
	s.render(w, r, "memory", pageData{"Title": name, "Slug": slug, "Name": name, "Body": string(body), "Files": s.memoryFiles(slug), "Live": false})
}

func (s *Server) uiTemplates(w http.ResponseWriter, r *http.Request) {
	type row struct{ Name, Source string }
	var rows []row
	for _, n := range TemplateNames {
		_, src, _ := s.store.Template(r.Context(), n, "")
		rows = append(rows, row{n, src})
	}
	s.render(w, r, "templates", pageData{"Title": "Templates", "Templates": rows, "Live": false})
}

func (s *Server) uiTemplate(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	body, src, err := s.store.Template(r.Context(), name, "")
	if err != nil {
		s.uiError(w, r, 404, err.Error())
		return
	}
	s.render(w, r, "template", pageData{"Title": name, "Name": name, "Body": body, "Source": src, "Live": false})
}

func (s *Server) uiSaveTemplate(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var err error
	if r.FormValue("reset") == "1" {
		err = s.store.ResetTemplate(r.Context(), name, "")
	} else {
		err = s.store.SetTemplate(r.Context(), name, "", strings.ReplaceAll(r.FormValue("body"), "\r\n", "\n"), "")
	}
	if err != nil {
		s.uiError(w, r, 400, err.Error())
		return
	}
	http.Redirect(w, r, "/templates/"+url.PathEscape(name), http.StatusSeeOther)
}

func (s *Server) uiNew(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "new", s.newTaskPage(r.Context(), pageData{"Selected": r.URL.Query().Get("project")}, nil))
}

// newTaskPage fills in what the form offers to pick from, so nothing has to be
// typed from memory.
func (s *Server) newTaskPage(ctx context.Context, data pageData, chosen []string) pageData {
	data["Title"] = "New task"
	data["Live"] = false
	data["Projects"], _ = s.store.Projects(ctx, false)
	data["Groups"], _ = s.store.RepoGroups(ctx)
	data["Repos"] = s.repoChoices(ctx)
	var names []string
	if tasks, err := s.store.Tasks(ctx, TaskFilter{Status: "active"}); err == nil {
		for _, t := range tasks {
			names = append(names, t.Name)
		}
		sort.Strings(names)
	}
	data["Tasks"] = names
	picked := map[string]bool{}
	for _, c := range chosen {
		picked[c] = true
	}
	data["Chosen"] = picked
	return data
}

// repoChoices asks iwork, which is what will create the worktrees, so the list
// is exactly the repos '-r' accepts on this machine.
func (s *Server) repoChoices(ctx context.Context) []string {
	if s.config.IworkBin == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.config.IworkBin, "--complete-repos", "")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var repos []string
	for _, l := range strings.Split(string(out), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "@") && repoRe.MatchString(l) {
			repos = append(repos, l)
		}
	}
	sort.Strings(repos)
	return repos
}

func (s *Server) uiSpawn(w http.ResponseWriter, r *http.Request) {
	var repos []string
	seen := map[string]bool{}
	for _, v := range append(r.Form["repo"], strings.Fields(r.FormValue("repos"))...) {
		if v = strings.TrimSpace(v); v != "" && !seen[v] {
			seen[v] = true
			repos = append(repos, v)
		}
	}
	req := SpawnRequest{Project: r.FormValue("project"), Branch: strings.TrimSpace(r.FormValue("branch")),
		Repos: repos, From: strings.TrimSpace(r.FormValue("from")), Message: strings.TrimSpace(r.FormValue("message"))}
	if req.Project != "" {
		if p, err := s.store.ResolveProject(r.Context(), req.Project); err == nil {
			req.Project = p.Name
		}
	}
	out, err := s.Spawn(r.Context(), req)
	data := s.newTaskPage(r.Context(), pageData{"Selected": req.Project, "Req": req, "Output": out}, req.Repos)
	if err != nil {
		data["Error"] = err.Error()
	} else {
		data["Done"] = true
	}
	s.render(w, r, "new", data)
}
