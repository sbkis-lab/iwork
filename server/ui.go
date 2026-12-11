package main

import (
	"bytes"
	"cmp"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"os/exec"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
)

//go:embed web
var webFS embed.FS

var markdown = goldmark.New(goldmark.WithExtensions(extension.GFM))

var pages = map[string]*template.Template{}

func init() {
	for _, page := range []string{"overview", "project", "task", "doc", "edit", "todos", "search", "memories", "memory", "new", "templates", "template", "session", "error", "tools", "prs", "docs", "settings", "search_log", "agents", "agent_type", "task_template", "review_template", "consults", "reviews", "archived", "cleanup", "review", "code_reviews", "repos", "plan", "plan_template"} {
		pages[page] = template.Must(template.New("").Funcs(templateFuncs).ParseFS(webFS, "web/templates/layout.html", "web/templates/nav.html", "web/templates/assistant.html", "web/templates/outline.html", "web/templates/"+page+".html"))
	}
}

// One process serves one database, so whether it holds several machines is
// the same for every page; with one, naming it on every row is noise.
var severalMachines atomic.Bool

// assetVersion names the stylesheet and script a page loads, so a browser
// never keeps an older build's: the build id, or this process's start time
// for a build that has none.
var assetVersion = cmp.Or(buildID, strconv.FormatInt(time.Now().Unix(), 36))

var templateFuncs = template.FuncMap{
	"asset":     func() string { return assetVersion },
	"ago":       ago,
	"inc":       func(n int) int { return n + 1 },
	"dur":       dur,
	"multi":     severalMachines.Load,
	"repos":     func(rs []TaskRepo) string { return strings.Join(repoNames(rs), ", ") },
	"branch":    shownBranch,
	"md":        renderMarkdown,
	"foldCalls": foldCalls,
	"short7":    shortOID,
	"rt":        reviewText,
	"qt":        quoteText,
	"list2": func(a string, b *Answer) struct {
		A string
		B *Answer
	} {
		return struct {
			A string
			B *Answer
		}{a, b}
	},
	"file":       func(id int64, f restFile) fileRow { return fileRow{id, f} },
	"rmd":        reviewMD,
	"modelLabel": modelLabel,
	"openCalls":  openCalls,
	"short":      shortID,
	"query":      url.QueryEscape,
	"bytes":      humanBytes,
	"isText":     IsText,
	"base":       path.Base,
	"eq2":        func(a, b string) bool { return a == b },
	"whyLabel":   func(why string) string { return whyLabels[why] },
	"whyReasons": func() []string { return dismissReasons },
	"hasPrefix":  strings.HasPrefix,
	// hl escapes a search snippet, then turns its match markers into <mark>.
	"hl": func(s string) template.HTML {
		e := template.HTMLEscapeString(s)
		return template.HTML(strings.NewReplacer(markStart, "<mark>", markEnd, "</mark>").Replace(e))
	},
	"list": func(items ...string) []string { return items },
	"kinds": func() []string {
		var out []string
		for _, k := range TodoKinds {
			out = append(out, k.Name)
		}
		return out
	},
	"gateLabel": gateLabel,
	"gateDone":  gateDone,
	"repoShort": repoName,
	"prURL":     prURL,
	"failTip":   failTip,
	"firstFail": firstFail,
	"join":      strings.Join,
	"prChecks": func(c string) string {
		return map[string]string{"success": "checks pass", "failure": "checks fail", "pending": "checks running"}[c]
	},
	"prVerdict": func(r string) string {
		return map[string]string{"approved": "approved", "changes_requested": "changes requested", "commented": "commented", "dismissed": "dismissed"}[r]
	},
	"prReview": func(r string) string {
		return map[string]string{"approved": "approved", "changes_requested": "changes requested", "review_required": "review required"}[r]
	},
	"since":  since,
	"plural": plural,
	"title": func(s string) string {
		if s == "" {
			return s
		}
		return strings.ToUpper(s[:1]) + s[1:]
	},
	"initials": initials,
	"prTone":   prTone,
	"toolAge":  toolAge,
	"millis":   millis,
	"docURL": func(d Document) string {
		v := url.Values{"path": {d.Path}}
		if d.TaskID != "" {
			v.Set("task", d.TaskID)
		} else {
			v.Set("project", d.ProjectID)
		}
		return "/doc?" + v.Encode()
	},
	"hitURL": hitPath,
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

// since is how long ago rfc was in the fewest characters, for the tool chips.
func since(rfc string) string {
	t, err := time.Parse(time.RFC3339, rfc)
	if err != nil {
		return ""
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", max(int(d.Seconds()), 0))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// toolAge is what a chip says after the tool's name: how long since it last
// worked, or why it is not working.
func toolAge(t ToolStatus) string {
	switch t.State {
	case "off", "failing":
		return t.State
	}
	if t.LastOK == "" {
		return "not run yet"
	}
	return since(t.LastOK)
}

func millis(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	return fmt.Sprintf("%.1fs", float64(ms)/1000)
}

// gateLabel is what a waiting todo waits for, as its row starts:
// "after api#12 merges".
func gateLabel(g *TodoGate) string {
	switch g.Kind {
	case "merge":
		return "after " + repoName(g.Repo) + "#" + strconv.Itoa(g.Number) + " merges"
	case "deploy":
		return "after " + repoName(g.Repo) + "#" + strconv.Itoa(g.Number) + " is released"
	case "date":
		return "after " + g.Date
	}
	if gateLeadRe.MatchString(g.Text) {
		return g.Text
	}
	return "after " + g.Text
}

// gateDone is the same once the gate has opened: "api#12 merged".
func gateDone(g *TodoGate) string {
	switch g.Kind {
	case "merge":
		return repoName(g.Repo) + "#" + strconv.Itoa(g.Number) + " merged"
	case "deploy":
		return repoName(g.Repo) + "#" + strconv.Itoa(g.Number) + " released"
	case "date":
		return g.Date + " came"
	}
	return gateLeadRe.ReplaceAllString(g.Text, "") + ": done"
}

// initials are a name's first letters, at most two, for the sidebar's narrow
// rail: "entitlements-billing" is "EB".
func initials(name string) string {
	var out []rune
	for _, w := range strings.FieldsFunc(name, func(r rune) bool { return r == '-' || r == '_' || r == '.' || r == ' ' || r == '/' }) {
		out = append(out, []rune(strings.ToUpper(w))[0])
		if len(out) == 2 {
			break
		}
	}
	return string(out)
}

// prTone is the colour of a PR's chip: failing, ready, waiting, merged or closed.
func prTone(p PullRequest) string {
	switch {
	case p.State == "merged":
		return "merged"
	case p.State == "closed":
		return "closed"
	case p.SyncedAt == "":
		return "unknown"
	case p.Checks == "failure" || p.Review == "changes_requested":
		return "bad"
	case p.Draft:
		return "draft"
	case p.Review == "approved" || p.Checks == "success":
		return "ok"
	}
	return "wait"
}

// failTip names the checks that fail and those still running, for the hover
// of the checks chip.
func failTip(p PullRequest) string {
	var fail, run []string
	for _, c := range p.FailingChecks {
		if c.State == "failure" {
			fail = append(fail, c.Name)
		} else {
			run = append(run, c.Name)
		}
	}
	var parts []string
	if len(fail) > 0 {
		parts = append(parts, "failing: "+strings.Join(fail, ", "))
	}
	if len(run) > 0 {
		parts = append(parts, "running: "+strings.Join(run, ", "))
	}
	label := map[string]string{"success": "checks pass", "failure": "checks fail", "pending": "checks running"}[p.Checks]
	if len(parts) == 0 {
		return label
	}
	return label + " (" + strings.Join(parts, "; ") + ")"
}

// firstFail is the first check that fails, which the row links.
func firstFail(p PullRequest) *PRCheck {
	if p.Checks != "failure" {
		return nil
	}
	for i := range p.FailingChecks {
		if p.FailingChecks[i].State == "failure" {
			return &p.FailingChecks[i]
		}
	}
	return nil
}

func prURL(p PullRequest) string {
	if p.URL != "" {
		return p.URL
	}
	return "https://github.com/" + p.Repo + "/pull/" + strconv.Itoa(p.Number)
}

type branchLine struct {
	Name    string
	Current bool
	PRs     []prRow
}

type repoCard struct {
	Repo     string
	Branches []branchLine
	// PRs from a branch the task never recorded.
	PRs []prRow
}

// repoCards puts each PR under the branch and repo it was opened from. A PR
// from a branch the task never recorded goes under its repo; one in a repo the
// task does not have (linked by hand) is listed apart.
func repoCards(t Task, branches []TaskBranch, prs []prRow) ([]repoCard, []prRow) {
	var cards []repoCard
	at := map[string]int{}
	card := func(name string) int {
		key := canonRepo(name)
		i, ok := at[key]
		if !ok {
			i = len(cards)
			at[key] = i
			cards = append(cards, repoCard{Repo: name})
		}
		return i
	}
	for _, r := range t.Repos {
		card(r.Repo)
	}
	for _, b := range branches {
		i := card(b.Repo)
		cards[i].Branches = append(cards[i].Branches, branchLine{Name: b.Branch, Current: b.Current})
	}
	var other []prRow
	for _, p := range prs {
		i, ok := at[canonRepo(p.Repo)]
		if !ok {
			other = append(other, p)
			continue
		}
		placed := false
		for j := range cards[i].Branches {
			if b := &cards[i].Branches[j]; b.Name == p.HeadRef {
				b.PRs, placed = append(b.PRs, p), true
				break
			}
		}
		if !placed {
			cards[i].PRs = append(cards[i].PRs, p)
		}
	}
	return cards, other
}

// shownBranch is the task's branch when its name does not already say it, as
// iwork names a task after its branch with '/' made '-'.
func shownBranch(t Task) string {
	if strings.ReplaceAll(t.Branch, "/", "-") == t.Name {
		return ""
	}
	return t.Branch
}

// dur is how long ago rfc was, without the "ago", for "waiting 3h".
func dur(rfc string) string {
	t, err := time.Parse(time.RFC3339, rfc)
	if err != nil {
		return ""
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "<1m"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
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

func hxRequest(r *http.Request) bool { return r.Header.Get("HX-Request") == "true" }

// navigating is a request that moves to another page in place: a boosted link
// or form, or a form that goes to the page its post redirects to. It gets the
// whole page back, and htmx is told to take only what changed from it.
func navigating(r *http.Request) bool {
	return r.Header.Get("HX-Boosted") == "true" || r.Header.Get("X-Iwork-Nav") != ""
}

// background is a request the page made without leaving: it wants the outcome
// of the action, not a page to land on. A form that navigates is one too until
// its post is answered, so a refusal reaches it as a message.
func background(r *http.Request) bool {
	return fetched(r) || (hxRequest(r) && r.Header.Get("HX-Boosted") != "true")
}

// mainOnly is the live refresh of a page's main section, which needs no sidebar.
func mainOnly(r *http.Request) bool {
	return hxRequest(r) && r.Header.Get("HX-Target") == "main" && !navigating(r)
}

// trigger adds events to the response's HX-Trigger header, which htmx fires on
// the element that made the request. The header is read as Latin-1, so what
// is not ASCII is escaped.
func trigger(w http.ResponseWriter, events map[string]any) {
	all := map[string]any{}
	if h := w.Header().Get("HX-Trigger"); h != "" {
		_ = json.Unmarshal([]byte(h), &all)
	}
	for k, v := range events {
		all[k] = v
	}
	b, _ := json.Marshal(all)
	var out strings.Builder
	for _, c := range string(b) {
		switch {
		case c < 0x80:
			out.WriteRune(c)
		case c > 0xFFFF:
			c -= 0x10000
			fmt.Fprintf(&out, "\\u%04x\\u%04x", 0xD800+(c>>10), 0xDC00+(c&0x3FF))
		default:
			fmt.Fprintf(&out, "\\u%04x", c)
		}
	}
	w.Header().Set("HX-Trigger", out.String())
}

// changed answers a background post that touched more than one part of the
// page: nothing to swap, and the page refreshes what it shows.
func changed(w http.ResponseWriter) {
	trigger(w, map[string]any{"iwork:changed": map[string]any{}})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) renderStatus(w http.ResponseWriter, r *http.Request, status int, page string, data pageData) {
	data["Self"] = r.URL.RequestURI()
	if navigating(r) {
		// Only the main section is swapped; the sidebar comes along out of band,
		// so the current item and the counts follow the page.
		data["Boosted"] = true
		w.Header().Set("HX-Retarget", "#main")
		w.Header().Set("HX-Reselect", "#main")
		w.Header().Set("HX-Reswap", "outerHTML transition:true")
	}
	w.Header().Add("Vary", "HX-Request, HX-Boosted, HX-Target")
	if !mainOnly(r) {
		b, _ := data["board"].(*board)
		if b == nil {
			b, _ = s.board(r.Context())
		}
		if b != nil {
			project, _ := data["Project"].(string)
			task := ""
			if t, ok := data["T"].(Task); ok {
				task = t.ID
			}
			data["Nav"] = s.navFor(b, r.URL.Path, project, task)
		}
	}
	data["Spawn"] = s.spawnOn()
	data["AssistantOn"] = s.assistant.on()
	data["AssistantModels"] = s.assistant.cfg.models()
	data["Memories"] = s.config.ClaudeDir != ""
	if me, err := s.store.Server(r.Context(), s.store.Self); err == nil {
		data["Me"] = me
	}
	if servers, err := s.store.Servers(r.Context()); err == nil {
		severalMachines.Store(len(servers) > 1)
		data["Servers"] = servers
	}
	if _, ok := data["Live"]; !ok {
		data["Live"] = true
	}
	if _, ok := data["AllTools"]; !ok {
		data["AllTools"], _ = s.store.ToolStatuses(r.Context(), "")
	}
	data["Tools"] = toolChips(data["AllTools"].([]ToolStatus))
	data["Limits"], data["LimitChips"] = s.Limits(), s.LimitChips()
	if c, err := r.Cookie(flashCookie); err == nil {
		data["Flash"], _ = url.QueryUnescape(c.Value)
		http.SetCookie(w, &http.Cookie{Name: flashCookie, Path: "/", MaxAge: -1})
	}
	var b bytes.Buffer
	if err := pages[page].ExecuteTemplate(&b, "layout", data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := b.Bytes()
	// Mermaid is 3 MB, so only a page that has a diagram loads it with the
	// page; one that arrives later by a swap has app.js load it.
	if bytes.Contains(out, mermaidBlock) {
		out = bytes.Replace(out, []byte("</head>"), []byte(`<script src="/static/mermaid.tiny.js?v=`+assetVersion+`" defer data-mermaid></script>`+"\n</head>"), 1)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// htmx adds an inline <style> for its indicators, hence 'unsafe-inline'
	// for styles only.
	w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'")
	w.WriteHeader(status)
	_, _ = w.Write(out)
}

// mermaidBlock is how markdown renders a block fenced as mermaid.
var mermaidBlock = []byte(`<code class="language-mermaid">`)

func (s *Server) uiError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	if background(r) {
		http.Error(w, msg, status)
		return
	}
	s.renderStatus(w, r, status, "error", pageData{"Title": "Error", "Message": msg, "Live": false})
}

// uiStoreError shows a store error the way the CLI does, without the
// sentinel's prefix.
func (s *Server) uiStoreError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		s.uiError(w, r, 404, "Not found.")
	case errors.Is(err, ErrConflict):
		s.uiError(w, r, 409, storeMessage(err))
	case errors.Is(err, ErrInvalid):
		s.uiError(w, r, 400, storeMessage(err))
	default:
		s.uiError(w, r, 500, err.Error())
	}
}

const flashCookie = "iwork_flash"

// flash carries a message to the page a form goes back to, shown once: what
// the panel says when it could not do what a button asked, without an error
// page. A background request gets it as an event the page shows as a toast.
func flash(w http.ResponseWriter, r *http.Request, msg string) {
	switch {
	case fetched(r):
		w.Header().Set("X-Iwork-Notice", url.QueryEscape(msg))
		return
	case background(r):
		trigger(w, map[string]any{"iwork:notice": map[string]any{"message": msg}})
		return
	}
	setFlashCookie(w, msg)
}

func setFlashCookie(w http.ResponseWriter, msg string) {
	http.SetCookie(w, &http.Cookie{Name: flashCookie, Value: url.QueryEscape(msg), Path: "/", MaxAge: 60, HttpOnly: true, SameSite: http.SameSiteStrictMode})
}

// fetched is a request the assistant drawer made itself with fetch.
func fetched(r *http.Request) bool { return r.Header.Get("X-Iwork-Fetch") == "1" }

// refuse answers a request the store or a rule turned down. A background one
// gets the message with the status, which the page shows beside the control;
// a form post lands back on its page with the message as a flash.
func refuse(w http.ResponseWriter, r *http.Request, status int, msg, fallback string) {
	if background(r) {
		http.Error(w, msg, status)
		return
	}
	flash(w, r, msg)
	back(w, r, fallback)
}

// land takes a form's post to another page, saying msg there. A form that
// navigates follows the redirect itself, so its message rides in the cookie
// the page it lands on reads; any other htmx post is told where to go.
func land(w http.ResponseWriter, r *http.Request, to, msg string) {
	switch {
	case navigating(r):
		setFlashCookie(w, msg)
	case background(r):
		flash(w, r, msg)
		w.Header().Set("HX-Location", to)
		w.WriteHeader(http.StatusNoContent)
		return
	default:
		flash(w, r, msg)
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func back(w http.ResponseWriter, r *http.Request, fallback string) {
	if background(r) {
		changed(w)
		return
	}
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
	m.HandleFunc("POST /todos/bulk", s.uiTodosBulk)
	m.HandleFunc("POST /todos/{id}/{action}", s.uiTodo)
	m.HandleFunc("POST /questions/{id}/{action}", s.uiQuestion)
	m.HandleFunc("POST /s/{id}/answers", s.uiAnswers)
	m.HandleFunc("POST /s/{id}/message", s.uiSessionMessage)
	m.HandleFunc("POST /s/{id}/permission", s.uiHeldPermission)
	m.HandleFunc("POST /s/{id}/upload", s.uiUpload)
	m.HandleFunc("GET /uploads/{id}/{name}", s.uiUploaded)
	m.HandleFunc("GET /seen/{name}", s.uiSeenImage)
	m.HandleFunc("POST /s/{id}/interrupt", s.uiHeldInterrupt)
	m.HandleFunc("POST /messages/{id}/dismiss", s.uiMessageDismiss)
	m.HandleFunc("POST /log/bulk", s.uiLogBulk)
	m.HandleFunc("POST /log/{id}/{action}", s.uiLogAction)
	m.HandleFunc("POST /queue", s.uiQueueAdd)
	m.HandleFunc("GET /t/{ref}", s.uiTask)
	m.HandleFunc("GET /t/{ref}/repos/add", s.uiAddReposForm)
	m.HandleFunc("POST /t/{ref}/repos", s.uiAddRepos)
	m.HandleFunc("GET /s/{id}/tail", s.uiTile)
	m.HandleFunc("GET /s/{id}/peek", s.uiPeek)
	m.HandleFunc("GET /s/{id}", s.uiSession)
	m.HandleFunc("GET /doc", s.uiDoc)
	m.HandleFunc("POST /doc", s.uiSaveDoc)
	m.HandleFunc("GET /docs", s.uiDocs)
	m.HandleFunc("GET /raw", s.getDoc)
	m.HandleFunc("GET /todos", s.uiTodos)
	m.HandleFunc("GET /search", s.uiSearch)
	m.HandleFunc("GET /memories", s.uiMemories)
	m.HandleFunc("GET /memories/{slug}/{name}", s.uiMemory)
	m.HandleFunc("GET /templates", s.uiTemplates)
	m.HandleFunc("GET /templates/{name}", s.uiTemplate)
	m.HandleFunc("POST /templates/{name}", s.uiSaveTemplate)
	m.HandleFunc("GET /new", s.uiNew)
	s.planUIRoutes(m)
	m.HandleFunc("POST /new", s.uiSpawn)
	m.HandleFunc("GET /tools", s.uiTools)
	m.HandleFunc("GET /tools/chips", s.uiToolChips)
	m.HandleFunc("GET /limits/chips", s.uiLimitChips)
	m.HandleFunc("GET /nav", s.uiNav)
	m.HandleFunc("GET /next", s.uiNext)
	m.HandleFunc("GET /prs", s.uiPRs)
	m.HandleFunc("POST /prs/{owner}/{repo}/{number}/{action}", s.uiPRAction)
	m.HandleFunc("GET /settings", s.uiSettings)
	m.HandleFunc("GET /notices", s.uiNotices)
	s.agentsUIRoutes(m)
	m.HandleFunc("POST /settings", s.uiSaveSettings)
	m.HandleFunc("GET /api/switch", s.apiSwitch)
	m.HandleFunc("GET /search/log", s.uiSearchLog)
	s.reviewRoutes(m)
	s.codeReviewRoutes(m)
	s.masterRoutes(m)
	s.archiveRoutes(m)
	m.HandleFunc("POST /assistant", s.uiAssistantSend)
	m.HandleFunc("GET /assistant/threads", s.uiAssistantThreads)
	m.HandleFunc("GET /assistant/{id}", s.uiAssistantConv)
	m.HandleFunc("GET /assistant/{id}/stream", s.uiAssistantStream)
	m.HandleFunc("POST /assistant/{id}/stop", s.uiAssistantStop)
	m.HandleFunc("POST /assistant/actions/{id}/{action}", s.uiAssistantAction)
}

func (s *Server) uiSettings(w http.ResponseWriter, r *http.Request) {
	all := s.store.Settings(r.Context())
	types, _ := s.store.AgentTypes(r.Context())
	for i := range all {
		switch st := &all[i]; st.Kind {
		case "model":
			st.Opts = s.modelOpts("claude", st.Value, "default: "+modelLabel(st.Default, st.Default))
		case "agenttype":
			for _, t := range types {
				label := t.Slug
				if t.Name != "" && t.Name != t.Slug {
					label = t.Name + " (" + t.Slug + ")"
				}
				st.Opts = append(st.Opts, opt{t.Slug, label, t.Slug == st.Value})
			}
			if !slices.ContainsFunc(st.Opts, func(o opt) bool { return o.On }) {
				st.Opts = append(st.Opts, opt{st.Value, st.Value + " (no such agent type)", true})
			}
		}
	}
	s.render(w, r, "settings", pageData{"Title": "Settings", "Groups": settingSections(all), "Live": false})
}

// uiSaveSettings checks every value before saving any; they are shared by
// every machine on the database, so it is the operator's, from the panel.
func (s *Server) uiSaveSettings(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(r.Header.Get("X-Iwork-Session")) != "" {
		http.Error(w, "Only the operator changes settings, from the panel.", http.StatusForbidden)
		return
	}
	_ = r.ParseForm()
	values := map[string]string{}
	for _, d := range settingDefs {
		if _, ok := r.PostForm[d.Key]; ok {
			values[d.Key] = r.PostFormValue(d.Key)
			if d.Kind == "model" && values[d.Key] == otherModel {
				if values[d.Key] = strings.TrimSpace(r.PostFormValue(d.Key + "_other")); values[d.Key] == "" {
					refuse(w, r, http.StatusBadRequest, d.Label+": type the model id Other stands for.", "/settings")
					return
				}
			}
		}
	}
	if err := s.store.SetSettings(r.Context(), values); err != nil {
		refuse(w, r, http.StatusBadRequest, storeMessage(err), "/settings")
		return
	}
	flash(w, r, "Settings saved.")
	if background(r) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, "/settings", http.StatusSeeOther)
}

func (s *Server) uiTools(w http.ResponseWriter, r *http.Request) {
	ts, _ := s.store.ToolStatuses(r.Context(), "")
	q := r.URL.Query()
	failed := q.Get("failed") == "1"
	calls, _ := s.store.ToolCalls(r.Context(), ToolCallFilter{Tool: q.Get("tool"), Failed: failed, Limit: 100})
	var others []ToolStatus
	names := map[string]bool{}
	for _, t := range ts {
		names[t.Tool] = true
		if !t.Self {
			others = append(others, t)
		}
	}
	var filters []string
	for _, k := range knownTools {
		if names[k.name] {
			filters = append(filters, k.name)
		}
	}
	for n := range names {
		if !slices.Contains(filters, n) {
			filters = append(filters, n)
		}
	}
	on, behind := s.store.accountAgents(r.Context())
	s.render(w, r, "tools", pageData{"Title": "Tools", "AllTools": ts, "Cards": s.toolCards(r.Context(), ts), "Others": others, "Calls": calls, "OnAccount": on, "Behind": behind,
		"Tool": q.Get("tool"), "Failed": failed, "Filters": filters, "Poll": "30s"})
}

// uiLimitChips is the top bar's usage limits, refreshed every minute.
func (s *Server) uiLimitChips(w http.ResponseWriter, r *http.Request) {
	var b bytes.Buffer
	if err := pages["tools"].ExecuteTemplate(&b, "limitchips", s.LimitChips()); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = b.WriteTo(w)
}

// uiToolChips is the top bar's tools, refreshed on changes and every few
// seconds for the ages.
func (s *Server) uiToolChips(w http.ResponseWriter, r *http.Request) {
	ts, _ := s.store.ToolStatuses(r.Context(), "")
	var b bytes.Buffer
	if err := pages["tools"].ExecuteTemplate(&b, "toolchips", toolChips(ts)); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = b.WriteTo(w)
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
	sessions, err := s.liveSessions(r.Context(), SessionFilter{ProjectID: p.ID})
	if err != nil {
		return ProjectSummary{Project: p}, err
	}
	return s.summarize(r.Context(), p, sessions)
}

// summarize takes the project's live sessions from the caller, so the overview
// pid-checks every session once rather than once per project.
func (s *Server) summarize(ctx context.Context, p Project, sessions []Session) (ProjectSummary, error) {
	sum := ProjectSummary{Project: p, Goal: s.store.ProjectGoal(ctx, p.ID), Sessions: sessions}
	var err error
	if sum.OpenTodos, sum.LastAt, err = s.store.ProjectActivity(ctx, p.ID); err != nil {
		return sum, err
	}
	if sum.Live, err = s.store.Tasks(ctx, TaskFilter{ProjectID: p.ID, Status: "active"}); err != nil {
		return sum, err
	}
	sum.Workspaces, _ = s.store.Workspaces(ctx, p.ID)
	servers := map[string]bool{}
	for i := range sum.Sessions {
		x := sum.Sessions[i]
		if x.Role == "master" && sum.Master == nil {
			sum.Master = &x
		}
		switch {
		case x.Needs():
			sum.Waiting++
		case x.State == "working":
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

type agentRow struct {
	Session
	Last LogEntry
	Info SessionInfo
}

// agentRows pairs each session with what its task, or for a master its
// project, last recorded: the quickest answer to "what is it doing".
func (s *Server) agentRows(ctx context.Context, ss []Session) []agentRow {
	var tasks, projects []string
	for _, x := range ss {
		if x.TaskID != "" {
			tasks = append(tasks, x.TaskID)
		} else if x.ProjectID != "" {
			projects = append(projects, x.ProjectID)
		}
	}
	last, _ := s.store.LastEntries(ctx, tasks, projects)
	rows := make([]agentRow, 0, len(ss))
	for _, x := range ss {
		key := x.TaskID
		if key == "" {
			key = "p:" + x.ProjectID
		}
		rows = append(rows, agentRow{x, last[key], s.harness(x.Agent).Info(x.Transcript, false)})
	}
	return rows
}

// waitingAndWorking are the sessions that need the operator and the ones
// busy, each most recently changed first, and how many are idle.
func (s *Server) waitingAndWorking(ctx context.Context, ss []Session) (waiting, working []agentRow, idle int) {
	var w, k []Session
	for _, x := range ss {
		switch {
		case x.Needs():
			w = append(w, x)
		case x.State == "working" || x.State == "background":
			k = append(k, x)
		default:
			idle++
		}
	}
	for _, xs := range [][]Session{w, k} {
		sort.SliceStable(xs, func(i, j int) bool { return xs[i].StateAt > xs[j].StateAt })
	}
	rows := s.agentRows(ctx, append(append([]Session{}, w...), k...))
	return rows[:len(w)], rows[len(w):], idle
}

func (s *Server) uiOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	b, err := s.board(ctx)
	if err != nil {
		s.uiError(w, r, 500, err.Error())
		return
	}
	waiting, working, idle := s.waitingAndWorking(ctx, b.Sessions)
	cards, span, more := s.activeWork(ctx, b)
	decisions, _ := s.store.Log(ctx, LogFilter{Kind: "decision", Limit: 12})
	todos, _ := s.store.LatestTodos(ctx, 12)
	activity, _ := s.store.Log(ctx, LogFilter{Limit: 15})
	tab := r.URL.Query().Get("tab")
	if r.URL.Query().Get("revised") == "1" {
		tab = "revised"
	}
	switch tab {
	case "todos", "activity", "revised":
	default:
		tab = "decisions"
	}
	inbox, older := s.inbox(ctx, b, waiting), b.olderPRRows()
	s.render(w, r, "overview", pageData{"Title": "Now", "board": b, "Inbox": inbox, "InboxGroups": inboxGroups(inbox, len(older) > 0), "Waiting": waiting, "Working": working, "Idle": idle, "AskedCount": len(b.askedRows()),
		"Active": cards, "ActiveSpan": span, "ActiveMore": more, "Decisions": decisions, "Todos": todos, "Activity": activity,
		"Revised": s.revisedEntries(ctx, 12), "Tab": tab, "Decide": b.Decide, "Ready": b.Ready, "Attention": b.Attention, "Proposals": b.Proposals, "PRNeeds": b.PRCount(), "PROlder": b.PROlder(),
		"PRTip": b.prCountTip(), "InboxOlder": prList{Key: "inbox", Older: older},
		"AllTools": b.Tools, "NeedTools": b.NeedTools, "Queue": queueGroups(b.Queue), "QueueCount": len(b.Queue), "QueueProjects": b.All, "Poll": "60s"})
}

// decideTodos are the open decide todos, a project's or every one, that are
// not waiting on a gate: questions only the operator can settle.
func (s *Server) decideTodos(ctx context.Context, projectID string) []Todo {
	ts, _ := s.store.Todos(ctx, TodoFilter{ProjectID: projectID, Status: "open", Kind: "decide"})
	var out []Todo
	for _, t := range ts {
		if !t.Waiting() {
			out = append(out, t)
		}
	}
	return out
}

type prAttention struct {
	PullRequest
	Why string
	// Note is what the reason says on hover.
	Note string
	// Level is fail, changes, approved, comment, waiting or stale, the order of
	// the band; or review, for a PR waiting for the operator's review.
	Level string
	// Since is when it started needing the operator.
	Since    string
	severity int
	// Row is the PR as the PRs page draws it.
	Row prRow
}

// attentionOf says whether an open PR needs the operator and why: checks
// failing, changes requested, approved but not merged, a person's comment
// with nothing approved, a reviewer who has not answered, or nobody asked.
// Bots are kept apart from people: only a person's review answers a request,
// and a PR only bots reviewed counts as unreviewed.
func attentionOf(p PullRequest, now time.Time, set PRSettings) (prAttention, bool) {
	a := prAttention{PullRequest: p, Since: p.UpdatedAt}
	people := reviewPeople(p, set.botSet())
	var changes, comment *PRReviewer
	for i := range people.Said {
		switch x := &people.Said[i]; x.State {
		case "changes_requested":
			if changes == nil {
				changes = x
			}
		case "commented":
			if comment == nil {
				comment = x
			}
		}
	}
	stale := time.Duration(set.StaleReviewDays) * 24 * time.Hour
	created, _ := time.Parse(time.RFC3339, p.CreatedAt)
	switch {
	case p.Checks == "failure":
		a.Why, a.Level, a.severity = "checks failing", "fail", 0
	case p.Review == "changes_requested" || (changes != nil && p.Review != "approved"):
		a.Why, a.Level, a.severity = "changes requested", "changes", 1
		if changes != nil {
			a.Why = changes.Login + " requested changes"
		}
	case p.Review == "approved" && !p.Draft:
		// Queued or set to merge by itself, there is nothing left for the operator.
		if p.InQueue || p.AutoMerge != "" {
			return a, false
		}
		a.Why, a.Level, a.severity = "approved, not merged", "approved", 2
	case p.Draft:
		return a, false
	case comment != nil && p.Review != "approved":
		a.Why, a.Level, a.severity, a.Since = comment.Login+" commented "+dur(comment.ReviewedAt)+" ago", "comment", 3, comment.ReviewedAt
		if p.Review == "review_required" {
			a.Why += " · approval needed"
		}
	default:
		if p.Review == "approved" {
			return a, false
		}
		waiting := people.waitingOn(p)
		if len(waiting) > 0 {
			since := ""
			var names []string
			for _, w := range waiting {
				names = append(names, w.Login)
				at := w.RequestedAt
				if at == "" {
					at = p.CreatedAt
				}
				if since == "" || at < since {
					since = at
				}
			}
			sort.Strings(names)
			if t, err := time.Parse(time.RFC3339, since); err == nil && now.Sub(t) > stale {
				a.Why, a.Level, a.severity, a.Since = "waiting on "+strings.Join(names, ", ")+" "+dur(since), "waiting", 4, since
				return a, true
			}
			return a, false
		}
		if len(people.Said) == 0 && !created.IsZero() && now.Sub(created) > stale {
			a.Why, a.Level, a.severity, a.Since = "open "+dur(p.CreatedAt)+", no reviewer", "stale", 5, p.CreatedAt
			if n := len(people.Bots); n > 0 {
				a.Note = "bots only: " + plural(n, "bot review") + ", no person has reviewed"
			}
			return a, true
		}
		return a, false
	}
	return a, true
}

// prsNeedingAttention are the open PRs the operator should look at, with the
// live task that links each, when one does. Someone else's PR is not here to
// be nagged about: it is for review.
func (s *Server) prsNeedingAttention(ctx context.Context, open []PullRequest, rc *prRowCtx, set PRSettings) []prAttention {
	accounts := s.store.ghAccounts(ctx)
	var out []prAttention
	now := time.Now()
	for _, p := range open {
		key := strings.ToLower(p.Ref().String())
		linked := false
		for _, t := range rc.tasks[key] {
			linked = linked || t.Active
		}
		if p.WaitingForYou || (len(accounts) > 0 && !linked && !accounts[strings.ToLower(p.Author)]) {
			continue
		}
		a, ok := attentionOf(p, now, set)
		if !ok {
			continue
		}
		for _, t := range rc.tasks[key] {
			if t.Active {
				a.TaskID, a.TaskName = t.ID, t.Name
				break
			}
		}
		a.Row = rc.row(a.PullRequest, "attn")
		a.Row.Why, a.Row.Level, a.Row.Note = a.Why, a.Level, a.Note
		out = append(out, a)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].severity < out[j].severity })
	return out
}

// reviewsWaiting are the open PRs waiting for login's review, the one asked
// longest ago first, with the live task that links each, when one does.
func (s *Server) reviewsWaiting(ctx context.Context, login string, rc *prRowCtx) []prAttention {
	prs, err := s.store.ReviewRequests(ctx, login)
	if err != nil {
		return nil
	}
	var out []prAttention
	for _, p := range prs {
		since := p.RequestedAt(login)
		a := prAttention{PullRequest: p, Level: "review", Since: since, Why: "requested " + dur(since) + " ago"}
		for _, t := range rc.tasks[strings.ToLower(p.Ref().String())] {
			if t.Active {
				a.TaskID, a.TaskName = t.ID, t.Name
				break
			}
		}
		a.Row = rc.row(a.PullRequest, "review")
		a.Row.Why, a.Row.Level = a.Why, a.Level
		out = append(out, a)
	}
	return out
}

// logStatus is the filter for a list that hides revised entries unless asked.
func logStatus(revised bool) string {
	if revised {
		return "all"
	}
	return ""
}

type queueGroup struct {
	Name, Link string
	Todos      []Todo
}

// queueGroups keeps the queue's order (oldest first) within each project.
func queueGroups(ts []Todo) []queueGroup {
	var groups []queueGroup
	index := map[string]int{}
	for _, t := range ts {
		key, name, link := t.ProjectID, t.ProjectName, "/p/"+t.ProjectID
		if key == "" {
			key, name, link = "t:"+t.TaskID, t.TaskName, "/t/"+t.TaskID
		}
		i, ok := index[key]
		if !ok {
			i = len(groups)
			index[key] = i
			groups = append(groups, queueGroup{Name: name, Link: link})
		}
		groups[i].Todos = append(groups[i].Todos, t)
	}
	return groups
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
	if me, err := s.store.Server(r.Context(), s.store.Self); err == nil && background(r) {
		// The name is also in the top bar, outside what the page refreshes.
		trigger(w, map[string]any{"iwork:changed": map[string]any{}})
		fmt.Fprintf(w, `<span id="machine" class="machine" title="This panel's machine" hx-swap-oob="true">%s</span>`, template.HTMLEscapeString(me.Name))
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
	f := LogFilter{ProjectID: p.ID, Kind: q.Get("kind"), Query: q.Get("q"), Limit: 60, Before: before, Status: "all"}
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
	revised := q.Get("revised") == "1"
	decisions, _ := s.store.Log(ctx, LogFilter{ProjectID: p.ID, Kind: "decision", Limit: 12, Status: logStatus(revised)})
	tkind := q.Get("tkind")
	all, _ := s.store.Todos(ctx, TodoFilter{ProjectID: p.ID, Status: "open", Kind: tkind})
	var todos []Todo
	for _, t := range all {
		if !t.Waiting() {
			todos = append(todos, t)
		}
	}
	waitingOn, _ := s.store.WaitingOn(ctx, p.ID, "")
	waitingCount := 0
	for _, g := range waitingOn {
		waitingCount += len(g.Todos)
	}
	ready, _ := s.store.ReadyFollowUps(ctx, p.ID, "")
	prs, prsMore := projectPRRows(s.store, ctx, p.ID)
	queue, _ := s.store.Queue(ctx, QueueFilter{ProjectID: p.ID})
	queued := len(queue)
	unqueued := q.Get("unqueued") == "1"
	if unqueued {
		open := todos
		if tkind != "" {
			open, _ = s.store.Todos(ctx, TodoFilter{ProjectID: p.ID, Status: "open"})
		}
		for _, t := range open {
			if t.Waiting() {
				continue
			}
			if t.QueuedAt == "" && t.AssignedTaskID == "" {
				queue = append(queue, t)
			}
		}
	}
	topTodos := todos
	if len(topTodos) > 12 {
		topTodos = topTodos[:12]
	}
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
	taskSessions := map[string][]Session{}
	for _, x := range sum.Sessions {
		if x.TaskID != "" {
			taskSessions[x.TaskID] = append(taskSessions[x.TaskID], x)
		}
	}
	var liveIDs []string
	for _, t := range sum.Live {
		liveIDs = append(liveIDs, t.ID)
	}
	last, _ := s.store.LastEntries(ctx, liveIDs, nil)
	type liveRow struct {
		Task     Task
		State    string
		Sessions []Session
		Last     LogEntry
		Quiet    []quietLine
	}
	var live []liveRow
	for _, t := range sum.Live {
		quiet, _ := quietOf(taskSessions[t.ID])
		live = append(live, liveRow{t, combineState(taskSessions[t.ID]), taskSessions[t.ID], last[t.ID], quiet})
	}
	waiting, working, _ := s.waitingAndWorking(ctx, sum.Sessions)
	decide := s.decideTodos(ctx, p.ID)
	var handoff string
	if len(handoffs) > 0 {
		if d, err := s.store.DocByID(ctx, handoffs[0].ID); err == nil {
			handoff = excerpt(string(d.Body), 8)
		}
	}
	memSlug, memFiles := s.projectMemory(sum.Workspaces)
	b, _ := s.board(ctx)
	templates, _ := s.store.TaskTemplates(ctx)
	global := s.store.DefaultTemplate(ctx, "", true)
	for _, t := range templates {
		if t.Slug == global {
			global = t.Name
		}
	}
	master, tasks, grid := s.projectSessions(w, r, sum, b)
	plans, _ := s.store.Plans(ctx, PlanFilter{ProjectID: p.ID, Open: true})
	leads := map[int64]bool{}
	for _, x := range sum.Sessions {
		leads[x.PlanID] = x.PlanID > 0
	}
	s.render(w, r, "project", pageData{
		"Plans": plans, "PlanLeads": leads,
		"Doing":  s.doingNow(p.ID),
		"Master": master, "TaskRows": tasks, "Grid": grid, "HasMaster": hasMaster(master),
		"TemplateOpts": templateOpts(templates, s.store.ProjectTemplate(ctx, p.ID), "the default ("+global+")"),
		"Title":        p.Name, "Project": p.ID, "P": p, "Here": "/p/" + p.ID, "board": b, "Next": nextFrom(b, "/p/"+p.ID), "Summary": sum, "Log": entries, "Older": older, "Filter": f, "TaskFilter": q.Get("task"),
		"Decisions": decisions, "Revised": revised, "Queue": queue, "QueueCount": queued, "Unqueued": unqueued, "Todos": topTodos, "TodoCount": len(todos), "Waiting": waiting, "Working": working,
		"Handoffs": handoffs, "Handoff": handoff, "DocGroups": groupDocs(notes), "LiveTasks": live, "PastTasks": past,
		"LogOpen":    f.Kind != "" || f.Query != "" || f.TaskID != "" || before > 0,
		"MemorySlug": memSlug, "MemoryFiles": memFiles,
		"TKind": tkind, "WaitingOn": waitingOn, "WaitingCount": waitingCount, "Ready": ready, "Decide": decide,
		"PRs": b.Rows.rows(prs, "project"), "PRsMore": prsMore, "NeedsCount": len(waiting) + len(decide),
	})
}

const projectPRsShown = 10

// projectPRRows are a project's PRs for its sidebar: the open ones, then
// those merged or closed in the last few days, newest first; and how many
// older ones are left out.
func projectPRRows(st *Store, ctx context.Context, projectID string) ([]PullRequest, int) {
	prs, err := st.ProjectPRs(ctx, projectID)
	if err != nil {
		return nil, 0
	}
	return recentPRs(prs, projectPRsShown)
}

// recentPRs are the open PRs, then those merged or closed in the last few
// days, newest first, at most limit; and how many are left out.
func recentPRs(prs []PullRequest, limit int) ([]PullRequest, int) {
	recent := time.Now().Add(-72 * time.Hour).UTC().Format(time.RFC3339)
	var open, done []PullRequest
	seen := map[string]bool{}
	for _, p := range prs {
		key := strings.ToLower(p.Ref().String())
		if seen[key] {
			continue
		}
		seen[key] = true
		switch {
		case p.State == "open" || p.SyncedAt == "":
			open = append(open, p)
		case p.UpdatedAt >= recent:
			done = append(done, p)
		}
	}
	rows := append(open, done...)
	more := len(seen) - len(rows)
	if len(rows) > limit {
		more += len(rows) - limit
		rows = rows[:limit]
	}
	return rows, more
}

type tile struct {
	Session
	Branch string
	Items  []TranscriptItem
	Info   SessionInfo
}

type sessionView struct {
	Items []TranscriptItem
	Info  SessionInfo
}

// sessionView is what a tile shows of a session. The transcript is found by
// session id in the database, and read only if it lies under the harness's
// directory.
func (s *Server) sessionView(ctx context.Context, id string) sessionView {
	agent, path, err := s.store.sessionFile(ctx, id)
	if err != nil {
		return sessionView{}
	}
	h := s.harness(agent)
	items, _ := h.Tail(path)
	return sessionView{items, h.Info(path, true)}
}

func (s *Server) newTile(ctx context.Context, x Session, branch string) tile {
	v := s.sessionView(ctx, x.ID)
	return tile{x, branch, v.Items, v.Info}
}

// tiles are the project's live sessions as the project page shows them: the
// master first, then the ones waiting, working and idle, each with the tail of
// its transcript.
func (s *Server) tiles(ctx context.Context, sum ProjectSummary) []tile {
	branches := map[string]string{}
	for _, t := range sum.Live {
		branches[t.ID] = shownBranch(t)
	}
	rank := map[string]int{"waiting": 0, "working": 1}
	ss := append([]Session{}, sum.Sessions...)
	sort.SliceStable(ss, func(i, j int) bool {
		if (ss[i].Role == "master") != (ss[j].Role == "master") {
			return ss[i].Role == "master"
		}
		ri, ok := rank[ss[i].State]
		if !ok {
			ri = 2
		}
		rj, ok := rank[ss[j].State]
		if !ok {
			rj = 2
		}
		if ri != rj {
			return ri < rj
		}
		return ss[i].StateAt > ss[j].StateAt
	})
	out := make([]tile, 0, len(ss))
	for _, x := range ss {
		out = append(out, s.newTile(ctx, x, branches[x.TaskID]))
	}
	return out
}

// uiTile is one tile's transcript and the header and subagent strip that
// go with it, polled by the page. It is addressed by session id only: the path
// comes from the database, never the request.
func (s *Server) uiTile(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	v := s.sessionView(r.Context(), id)
	s.fragment(w, "tilepoll", tile{Session: Session{ID: id}, Items: v.Items, Info: v.Info})
}

func (s *Server) fragment(w http.ResponseWriter, name string, data any) {
	var b bytes.Buffer
	if err := pages["project"].ExecuteTemplate(&b, name, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = b.WriteTo(w)
}

const sessionPageItems = 80

// uiSession is a session's whole conversation, newest at the bottom, in pages
// read back from the end of its transcript. With before it is only the page
// before that byte offset, for the "Load earlier" button.
func (s *Server) uiSession(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	head, err := s.store.SessionHead(ctx, id)
	if err != nil {
		s.uiError(w, r, 404, "No session '"+id+"'.")
		return
	}
	h := s.harness(head.Agent)
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	items, earlier, _ := h.Page(head.Transcript, before, sessionPageItems)
	if r.URL.Query().Has("before") {
		s.fragment(w, "pagefrag", map[string]any{"ID": id, "Items": items, "Before": earlier})
		return
	}
	hasMaster := ""
	if head.ProjectID != "" {
		if _, ok := s.store.LiveMaster(ctx, head.ProjectID, id); ok {
			hasMaster = "1"
		}
	}
	accounts, _ := s.store.SessionAccounts(ctx, id)
	s.render(w, r, "session", pageData{
		"Title": "Session", "Project": head.ProjectID, "S": head, "Accounts": accounts, "Info": h.Info(head.Transcript, true),
		"ID": id, "Items": items, "Before": earlier, "Live": false, "HasMaster": hasMaster,
		"Held": head.Pane == heldPane && s.heldAlive(id), "Perms": s.HeldPermissions(id),
	})
}

// excerpt is the first lines of a document that say something, for a preview.
func excerpt(body string, lines int) string {
	var out []string
	for _, l := range strings.Split(body, "\n") {
		if l = strings.TrimSpace(l); l == "" || l == "---" {
			continue
		}
		out = append(out, l)
		if len(out) == lines {
			break
		}
	}
	return strings.Join(out, "\n")
}

type docGroup struct {
	Dir  string
	Docs []Document
}

// groupDocs puts documents under their folder, top-level ones first, so a
// project with many notes shows a handful of folders rather than a long list.
func groupDocs(ds []Document) []docGroup {
	var groups []docGroup
	index := map[string]int{}
	for _, d := range ds {
		dir := path.Dir(d.Path)
		i, ok := index[dir]
		if !ok {
			i = len(groups)
			index[dir] = i
			groups = append(groups, docGroup{Dir: dir})
		}
		groups[i].Docs = append(groups[i].Docs, d)
	}
	sort.SliceStable(groups, func(i, j int) bool {
		if (groups[i].Dir == ".") != (groups[j].Dir == ".") {
			return groups[i].Dir == "."
		}
		return groups[i].Dir < groups[j].Dir
	})
	return groups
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
		_, err = s.store.CreateTodo(r.Context(), sc, NewTodo{Text: text, Kind: r.FormValue("todo_kind"), After: r.FormValue("after")})
	} else {
		_, err = s.store.AppendLog(r.Context(), sc, kind, text)
	}
	if err != nil {
		s.uiError(w, r, 400, err.Error())
		return
	}
	back(w, r, "/p/"+p.ID)
}

// uiQuestion closes a question an agent asked: the operator answered it
// themselves, or does not want to. Only the operator does, from the panel.
func (s *Server) uiQuestion(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(r.Header.Get("X-Iwork-Session")) != "" {
		http.Error(w, "Only the operator closes a question from the panel.", http.StatusForbidden)
		return
	}
	id, ok := parseQuestionRef(r.PathValue("id"))
	state := map[string]string{"answered": questionAnswered, "dismiss": questionDismissed}[r.PathValue("action")]
	if !ok || state == "" {
		s.uiError(w, r, 400, "No such question action.")
		return
	}
	if _, err := s.store.Question(r.Context(), id); err != nil {
		s.uiError(w, r, 404, "No such question.")
		return
	}
	if _, err := s.store.CloseQuestions(r.Context(), QuestionFilter{}, []int64{id}, state, byPanel, ""); err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	if background(r) {
		changed(w)
		return
	}
	back(w, r, "/")
}

func (s *Server) uiTodo(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	t, err := s.store.TodoByID(r.Context(), id)
	if err != nil {
		s.uiError(w, r, 404, "No such todo.")
		return
	}
	// By row, not by handle, so an old collision cannot make a click mean
	// another todo; and closed by no task, since the operator closed it.
	action := r.PathValue("action")
	switch action {
	case "queue", "unqueue":
		_, err = s.store.SetTodoQueued(r.Context(), t.ID, action == "queue")
	case "kind":
		var k string
		if k, err = todoKind(r.FormValue("kind")); err == nil {
			_, err = s.store.setTodoKind(r.Context(), t, k)
		}
	case "open-gate":
		_, err = s.store.openGate(r.Context(), t, "operator")
	case "gate":
		_, err = s.store.setTodoGate(r.Context(), t, r.FormValue("after"), "")
	default:
		status := map[string]string{"done": "done", "drop": "dropped", "reopen": "open"}[action]
		if status == "" {
			s.uiError(w, r, 400, "unknown action")
			return
		}
		_, err = s.store.setTodoStatus(r.Context(), t, status, "", "")
	}
	switch {
	case err == nil:
	case action == "queue" && t.Waiting():
		refuse(w, r, http.StatusConflict, "Not queued: "+t.Handle+" waits "+gateLabel(t.Gate)+". It can be queued once that happens.", "/todos")
		return
	case errors.Is(err, ErrConflict):
		refuse(w, r, http.StatusConflict, storeMessage(err), "/todos")
		return
	case errors.Is(err, ErrInvalid):
		refuse(w, r, http.StatusBadRequest, storeMessage(err), "/todos")
		return
	default:
		s.uiStoreError(w, r, err)
		return
	}
	if background(r) {
		s.row(w, todoRows, r.FormValue("row"), func() (any, error) { return s.store.TodoByID(r.Context(), id) })
		return
	}
	back(w, r, "/todos")
}

// todoRows and entryRows are the rows a background action can ask to get
// back, by the name its row carries (data-row), each as it is drawn there.
var (
	todoRows  = map[string]bool{"todo": true, "todo-here": true, "queuerow": true, "todorow": true}
	entryRows = map[string]bool{"entry": true, "entry-here": true, "logline": true}
)

// row answers a background action with the row it acted on, drawn as the page
// draws it, for htmx to put in its place. A row this does not know how to draw
// (it sits in a card of its own, say) is left to the page's refresh instead.
func (s *Server) row(w http.ResponseWriter, known map[string]bool, name string, load func() (any, error)) {
	if !known[name] {
		changed(w)
		return
	}
	v, err := load()
	if err != nil {
		changed(w)
		return
	}
	s.fragment(w, name, v)
}

// storeMessage is a store error as the operator reads it, without the
// sentinel's prefix.
func storeMessage(err error) string {
	for _, e := range []error{ErrConflict, ErrInvalid, ErrNotFound} {
		if errors.Is(err, e) {
			return strings.TrimPrefix(err.Error(), e.Error()+": ")
		}
	}
	return err.Error()
}

// uiLogAction revokes an entry (a reason is required) or records new text in
// its place, as the operator.
func (s *Server) uiLogAction(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var err error
	switch r.PathValue("action") {
	case "revoke":
		reason := strings.TrimSpace(r.FormValue("reason"))
		if reason == "" {
			s.uiError(w, r, 400, "Say why it is revoked; the reason is what agents and you will see later.")
			return
		}
		_, err = s.store.RevokeLog(r.Context(), id, reason, "operator")
	case "revise":
		_, err = s.store.ReviseLog(r.Context(), id, r.FormValue("text"), "operator", Scope{})
	default:
		s.uiError(w, r, 400, "unknown action")
		return
	}
	if err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	if background(r) {
		// A change adds an entry elsewhere in the page, so it refreshes as well.
		if r.PathValue("action") == "revise" {
			trigger(w, map[string]any{"iwork:changed": map[string]any{}})
		}
		s.row(w, entryRows, r.FormValue("row"), func() (any, error) { return s.store.LogEntryByID(r.Context(), id) })
		return
	}
	back(w, r, "/")
}

// bulkIDs reads the selected ids a bulk request carries under name.
func bulkIDs(r *http.Request, name string) ([]int64, error) {
	_ = r.ParseForm()
	var ids []int64
	for _, v := range r.Form[name] {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return nil, invalidf("'%s' is not an id", v)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// bulkDone answers a bulk request. The panel's selection bar is told the
// summary and which items did not go through, and the page refreshes; a plain
// form post gets the summary as a flash on the page it came from.
func (s *Server) bulkDone(w http.ResponseWriter, r *http.Request, res BulkResult, err error) {
	switch {
	case err != nil && background(r):
		s.uiStoreError(w, r, err)
	case err != nil:
		flash(w, r, storeMessage(err))
		back(w, r, "/")
	case background(r):
		failed := []int64{}
		for _, f := range res.Failed {
			failed = append(failed, f.ID)
		}
		trigger(w, map[string]any{"iwork:bulk": map[string]any{"summary": res.Summary, "failed": failed}})
		changed(w)
	default:
		flash(w, r, res.Summary)
		back(w, r, "/")
	}
}

// uiTodosBulk applies one action to the todos a selection names (todo=<id>,
// repeated; action; and kind or after for those two), as the operator.
func (s *Server) uiTodosBulk(w http.ResponseWriter, r *http.Request) {
	ids, err := bulkIDs(r, "todo")
	var res BulkResult
	if err == nil {
		action := r.FormValue("action")
		arg := map[string]string{"kind": r.FormValue("kind"), "gate": r.FormValue("after")}[action]
		res, err = s.store.BulkTodos(r.Context(), ids, action, arg)
	}
	s.bulkDone(w, r, res, err)
}

// uiLogBulk revokes the entries a selection names (entry=<id>, repeated) for
// one reason.
func (s *Server) uiLogBulk(w http.ResponseWriter, r *http.Request) {
	ids, err := bulkIDs(r, "entry")
	var res BulkResult
	if err == nil {
		res, err = s.store.BulkRevoke(r.Context(), ids, r.FormValue("reason"), "operator")
	}
	s.bulkDone(w, r, res, err)
}

// uiQueueAdd records a todo and queues it in one step.
func (s *Server) uiQueueAdd(w http.ResponseWriter, r *http.Request) {
	p, err := s.store.ResolveProject(r.Context(), r.FormValue("project"))
	if err != nil {
		s.uiError(w, r, 400, "Choose a project for the todo.")
		return
	}
	t, err := s.store.CreateTodo(r.Context(), Scope{ProjectID: p.ID}, NewTodo{Text: r.FormValue("text"), Kind: r.FormValue("kind"), After: r.FormValue("after")})
	if err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	// A todo that waits is recorded but cannot be queued until its gate opens.
	if t.Waiting() {
		flash(w, r, "Recorded "+t.Handle+", not queued: it waits "+gateLabel(t.Gate)+". Queue it once that happens.")
	} else if _, err := s.store.SetTodoQueued(r.Context(), t.ID, true); err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	back(w, r, "/p/"+p.ID)
}

func (s *Server) uiTask(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	t, err := s.store.ResolveTask(ctx, r.PathValue("ref"))
	if err != nil {
		s.uiError(w, r, 404, "No task '"+r.PathValue("ref")+"'.")
		return
	}
	events, _ := s.store.TaskEvents(ctx, t.ID, "")
	entries, _ := s.store.Log(ctx, LogFilter{TaskID: t.ID, Limit: 200, Status: "all"})
	inProgress, _ := s.store.Todos(ctx, TodoFilter{AssignedTaskID: t.ID, Status: "open", Asc: true})
	var todos []Todo
	if raised, err := s.store.Todos(ctx, TodoFilter{TaskID: t.ID}); err == nil {
		for _, d := range raised {
			if d.Status != "open" || d.AssignedTaskID != t.ID {
				todos = append(todos, d)
			}
		}
	}
	docs, _ := s.store.Docs(ctx, DocFilter{ProjectID: t.ProjectID, TaskID: t.ID})
	sessions, _ := s.liveSessions(ctx, SessionFilter{TaskID: t.ID})
	var tiles []tile
	for _, x := range sessions {
		tiles = append(tiles, s.newTile(ctx, x, shownBranch(t)))
	}
	agents := tiles
	if len(tiles) == 0 {
		if x, err := s.store.LastTaskSession(ctx, t.ID); err == nil {
			x.TaskName = t.Name
			// An ended session's subagents are not running whatever their files say.
			tl := s.newTile(ctx, x, shownBranch(t))
			tl.Info.Subagents = nil
			tiles = append(tiles, tl)
		}
	}
	sc := Scope{ProjectID: t.ProjectID, TaskID: t.ID}
	brief, _ := s.store.Doc(ctx, sc, "BRIEF.md")
	report, _ := s.store.Doc(ctx, sc, "report.md")
	reviews, _ := s.store.PRReviews(ctx, PRReviewFilter{TaskID: t.ID, Limit: 10})
	slug, files := "", []MemoryFile(nil)
	if t.Location != nil && t.Location.ServerID == s.store.Self {
		slug = claudeSlug(t.Location.Path)
		files = s.memoryFiles(slug)
	}
	prs, _ := s.store.TaskPRs(ctx, t.ID)
	asked, _ := s.store.OpenQuestions(ctx, QuestionFilter{TaskID: t.ID})
	waiting, _ := s.store.Messages(ctx, MessageFilter{TaskID: t.ID, States: []string{msgQueued, msgFailed}})
	sent, _ := s.store.Messages(ctx, MessageFilter{TaskID: t.ID, States: []string{msgDelivered}, DeliveredSince: s.store.now().Add(-sentShown).UTC().Format(time.RFC3339)})
	branches, _ := s.store.TaskBranches(ctx, t.ID)
	b, _ := s.board(ctx)
	repos, otherPRs := repoCards(t, branches, b.Rows.rows(prs, "task"))
	var siblings []unit
	if p, ok := b.project(t.ProjectID); ok {
		for _, k := range p.Tasks {
			k.Current = k.Kind == "task" && k.ID == t.ID
			siblings = append(siblings, k)
		}
	}
	strip, more := siblingStrip(siblings, siblingsShown)
	tmplName, roleName := t.Template, t.AgentType
	if tmpl, role := s.store.roleOf(ctx, "task-context", &t, nil); tmpl != nil {
		tmplName = tmpl.Name
		if role != nil {
			roleName = role.Name
		}
	}
	var projects []Project
	var claude []Session
	toProject := t.Status == "active" && s.spawnOn() && s.store.TaskHere(ctx, t.ID)
	if toProject {
		claude = masterCandidates(sessions, t.ID)
		if t.ProjectID == "" && len(claude) > 0 {
			projects, _ = s.store.Projects(ctx, false)
		}
	}
	s.render(w, r, "task", pageData{
		"Doing":        s.doingNow(t.ID),
		"TemplateName": tmplName, "RoleName": roleName,
		"Title": t.Name, "Project": t.ProjectID, "T": t, "Here": "/t/" + t.ID, "board": b, "Next": nextFrom(b, "/t/"+t.ID),
		"CanAddRepos": s.config.AllowSpawn && s.config.IworkBin != "" && s.store.TaskHere(ctx, t.ID),
		"Siblings":    strip, "SibMore": more, "AllSiblings": siblings, "Events": events, "Repos": repos, "OtherPRs": otherPRs, "Log": entries, "Todos": todos, "InProgress": inProgress, "TodoCount": len(todos) + len(inProgress), "Docs": docs,
		"Sessions": sessions, "Tiles": tiles, "Agents": agents, "State": combineState(sessions), "Brief": string(brief.Body), "Report": string(report.Body), "Reviews": reviews, "ReviewGroups": s.withPRs(ctx, groupReviews(reviews)),
		"MemorySlug": slug, "MemoryFiles": files, "Asked": asked, "AskedForms": s.answerForms(ctx, asked, waiting, false), "Sent": sent, "Assumed": s.store.QuestionsAssumed(ctx, t.ID),
		"ToProject": toProject && len(claude) > 0, "JoinProjects": projects, "MasterCandidates": claude,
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

const docsPageSize = 100

// uiDocs lists every document, newest update first, for reviewing what agents
// wrote; the filters are in the query so a view can be shared.
func (s *Server) uiDocs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	f := DocListFilter{Kind: q.Get("kind"), Text: strings.TrimSpace(q.Get("q")), AgentOnly: q.Get("agent") == "1", Limit: docsPageSize + 1}
	if !validKind(f.Kind) {
		f.Kind = ""
	}
	if n, _ := strconv.Atoi(q.Get("offset")); n > 0 {
		f.Offset = n
	}
	projectRef := q.Get("project")
	if projectRef != "" {
		p, err := s.store.ResolveProject(ctx, projectRef)
		if err != nil {
			s.uiError(w, r, 404, "No such project.")
			return
		}
		f.ProjectID, projectRef = p.ID, p.ID
	}
	entries, err := s.store.DocList(ctx, f)
	if err != nil {
		s.uiError(w, r, 500, err.Error())
		return
	}
	page := func(offset int) string {
		v := url.Values{}
		for _, k := range []string{"kind", "project", "q", "agent"} {
			if x := q.Get(k); x != "" {
				v.Set(k, x)
			}
		}
		if offset > 0 {
			v.Set("offset", strconv.Itoa(offset))
		}
		return "/docs?" + v.Encode()
	}
	data := pageData{"Title": "Documents", "Filter": f, "ProjectRef": projectRef, "Kinds": []string{"project", "brief", "report", "handoff", "note", "archive"}, "Live": false}
	if len(entries) > docsPageSize {
		entries = entries[:docsPageSize]
		data["Older"] = page(f.Offset + docsPageSize)
	}
	if f.Offset > 0 {
		data["Newer"] = page(max(f.Offset-docsPageSize, 0))
	}
	data["Entries"] = entries
	data["Projects"], _ = s.store.Projects(ctx, false)
	s.render(w, r, "docs", data)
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
				"Copy your text, then open the document again to see the newer version.")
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
	f := TodoFilter{Status: q.Get("status"), Query: q.Get("q"), Kind: q.Get("kind")}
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
	s.render(w, r, "todos", pageData{"Title": "Todos", "Todos": todos, "Filter": f, "ProjectRef": q.Get("project"), "Projects": projects})
}

func (s *Server) uiSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	var hits []SearchHit
	var errText string
	if q != "" {
		var err error
		started := time.Now()
		hits, err = s.store.Search(r.Context(), q, SearchFilter{Limit: 200, Context: 48, Marks: true})
		if err != nil {
			errText = err.Error()
		} else {
			rec := s.searchRecord(r, "panel", q)
			rec.ResultCount, rec.Top = len(hits), logHits(hits)
			s.logSearch(rec, time.Since(started))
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
	ctx := r.Context()
	data := pageData{"Selected": r.URL.Query().Get("project"), "Kind": r.URL.Query().Get("kind"), "PlanProject": r.URL.Query().Get("project")}
	var chosen []string
	if id, err := strconv.ParseInt(r.URL.Query().Get("action"), 10, 64); err == nil {
		if a, err := s.store.Action(ctx, id); err == nil && a.Task != nil {
			data["Req"], data["Selected"], data["Action"] = a.Task.request(), a.Task.Project, a
			chosen = a.Task.Repos
		}
	}
	if todos := s.chosenTodos(ctx, r.URL.Query()["todo"]); len(todos) > 0 {
		data["Todos"] = todos
		data["Req"] = SpawnRequest{Brief: todoBrief(todos)}
		shared := todos[0].ProjectName
		for _, t := range todos {
			if t.ProjectName != shared {
				shared = ""
			}
		}
		if shared != "" {
			data["Selected"] = shared
		}
	}
	s.render(w, r, "new", s.newTaskPage(ctx, data, chosen))
}

// chosenTodos are the open todos picked in a queue, by row id.
func (s *Server) chosenTodos(ctx context.Context, ids []string) []Todo {
	var out []Todo
	seen := map[int64]bool{}
	for _, v := range ids {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil || seen[id] {
			continue
		}
		seen[id] = true
		if t, err := s.store.TodoByID(ctx, id); err == nil && t.Status == "open" {
			out = append(out, t)
		}
	}
	return out
}

// todoBrief is the starting brief for a task made from queued todos; the
// operator edits it before starting.
func todoBrief(todos []Todo) string {
	var b strings.Builder
	b.WriteString("# Todos from the work queue\n\nThis task takes over these todos:\n\n")
	for _, t := range todos {
		fmt.Fprintf(&b, "- (%s) %s — from %s\n", t.Handle, t.Text, unknownTask(t.TaskName))
	}
	b.WriteString("\nWhen one is finished, close it with `iwork done <id>`; if it turns out not to be wanted, `iwork drop <id>`.\n")
	return b.String()
}

// newTaskPage fills in what the form offers to pick from, so nothing has to be
// typed from memory.
func (s *Server) newTaskPage(ctx context.Context, data pageData, chosen []string) pageData {
	data["Title"] = "New"
	data["Live"] = false
	switch data["Kind"] {
	case "project", "plan":
	default:
		data["Kind"] = "task"
	}
	req, _ := data["Req"].(SpawnRequest)
	data["ModelOpts"], data["EffortOpts"] = s.modelOpts(req.Agent, req.Model, "the template's"), effortOpts(req.Effort, "the template's")
	data["ModelsJSON"] = s.modelsJSON()
	data["AgentOpts"] = agentOpts(req.Agent, "the template's")
	projects, _ := s.store.Projects(ctx, false)
	data["Projects"] = projects
	s.newTaskTemplates(ctx, data, req.Template, projects)
	if data["Kind"] == "plan" {
		planTemplate, _ := data["PlanTemplate"].(string)
		pts, _ := s.store.PlanTemplates(ctx)
		var opts []opt
		for _, t := range pts {
			opts = append(opts, opt{t.Slug, t.Name, t.Slug == cmp.Or(planTemplate, defaultPlanTemplate)})
		}
		data["PlanTemplateOpts"] = opts
	}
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
	// What the choices do not list (a proposal's repos, a typed one) goes in
	// the free-text field, so nothing chosen is lost.
	offered := map[string]bool{}
	for _, r := range data["Repos"].([]string) {
		offered[r] = true
	}
	if gs, ok := data["Groups"].([]RepoGroup); ok {
		for _, g := range gs {
			offered["@"+g.Name] = true
		}
	}
	var extra []string
	for _, c := range chosen {
		if !offered[c] {
			extra = append(extra, c)
		}
	}
	data["ExtraRepos"] = strings.Join(extra, " ")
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
	var out []byte
	err := s.store.RunTool(ctx, "iwork", "list repos", func() (err error) {
		out, err = cmd.Output()
		return err
	})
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
	if err := r.ParseForm(); err != nil {
		s.uiError(w, r, 400, "Could not read the form: "+err.Error())
		return
	}
	ctx := r.Context()
	var repos []string
	seen := map[string]bool{}
	for _, v := range append(r.Form["repo"], strings.Fields(r.FormValue("repos"))...) {
		if v = strings.TrimSpace(v); v != "" && !seen[v] {
			seen[v] = true
			repos = append(repos, v)
		}
	}
	req := SpawnRequest{Project: r.FormValue("project"), Branch: strings.TrimSpace(r.FormValue("branch")),
		Repos: repos, From: strings.TrimSpace(r.FormValue("from")), Message: strings.TrimSpace(r.FormValue("message")),
		Brief: strings.ReplaceAll(r.FormValue("brief"), "\r\n", "\n"),
		Agent: r.FormValue("agent"), Model: formModel(r.FormValue), Effort: r.FormValue("effort"), By: "panel",
		Template: strings.TrimSpace(r.FormValue("template"))}
	if req.Project != "" {
		if p, err := s.store.ResolveProject(ctx, req.Project); err == nil {
			req.Project = p.Name
		}
	}
	todos := s.chosenTodos(ctx, r.Form["todo"])
	var action *AssistantAction
	if id, err := strconv.ParseInt(r.FormValue("action"), 10, 64); err == nil {
		if a, err := s.store.Action(ctx, id); err == nil {
			action = &a
		}
	}
	out, err := s.Spawn(ctx, req)
	data := pageData{"Selected": req.Project, "Req": req, "Output": out, "Todos": todos}
	if action != nil {
		data["Action"] = *action
	}
	if err != nil {
		data["Error"] = err.Error()
	} else {
		data["Done"] = true
		if action != nil {
			_ = s.store.DecideAction(ctx, action.ID, "started", clipResult(out))
		}
		if len(todos) > 0 {
			data["Assigned"], data["AssignError"] = s.assignToSpawned(ctx, req.Branch, todos)
		}
	}
	s.render(w, r, "new", s.newTaskPage(ctx, data, req.Repos))
}

// assignToSpawned hands the todos to the task iwork just made: the newest live
// task on the requested branch.
func (s *Server) assignToSpawned(ctx context.Context, branch string, todos []Todo) (*Task, string) {
	tasks, err := s.store.Tasks(ctx, TaskFilter{Status: "active"})
	if err != nil {
		return nil, err.Error()
	}
	for _, t := range tasks {
		if t.Branch != branch {
			continue
		}
		ids := make([]int64, 0, len(todos))
		for _, d := range todos {
			ids = append(ids, d.ID)
		}
		if _, err := s.store.AssignTodos(ctx, t.ID, ids); err != nil {
			return &t, err.Error()
		}
		return &t, ""
	}
	return nil, "no live task on branch " + branch + " was found, so the todos stay where they were"
}
