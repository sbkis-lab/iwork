package main

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// The Agents page: agent types, task templates and the scope defaults, all
// the operator's, like Settings.

func (s *Server) agentsUIRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /agents", s.uiAgents)
	m.HandleFunc("POST /agents/defaults", s.uiSaveScopeDefaults)
	m.HandleFunc("GET /agents/types/{slug}", s.uiAgentType)
	m.HandleFunc("POST /agents/types/{slug}", s.uiSaveAgentType)
	m.HandleFunc("POST /agents/types/{slug}/{action}", s.uiAgentTypeAction)
	m.HandleFunc("GET /agents/templates/{slug}", s.uiTaskTemplate)
	m.HandleFunc("POST /agents/templates/{slug}", s.uiSaveTaskTemplate)
	m.HandleFunc("POST /agents/templates/{slug}/{action}", s.uiTaskTemplateAction)
	m.HandleFunc("GET /agents/consults", s.uiConsults)
	m.HandleFunc("GET /agents/reviews/{slug}", s.uiReviewTemplate)
	m.HandleFunc("POST /agents/reviews/{slug}", s.uiSaveReviewTemplate)
	m.HandleFunc("POST /agents/reviews/{slug}/{action}", s.uiReviewTemplateAction)
	m.HandleFunc("GET /agents/plans/{slug}", s.uiPlanTemplate)
	m.HandleFunc("POST /agents/plans/{slug}", s.uiSavePlanTemplate)
	m.HandleFunc("POST /agents/plans/{slug}/{action}", s.uiPlanTemplateAction)
	m.HandleFunc("POST /p/{ref}/template", s.uiSetProjectTemplate)
	m.HandleFunc("POST /p/{ref}/master", s.uiStartMaster)
}

// newSlug is the path segment of the form that creates one.
const newSlug = "new"

func fromAgent(r *http.Request) bool { return strings.TrimSpace(r.Header.Get("X-Iwork-Session")) != "" }

// typeRow is a type as the lists show it: Edited is a builtin changed from
// what shipped.
type typeRow struct {
	AgentType
	Edited bool
}

func typeEdited(t AgentType) bool {
	b, ok := builtinType(t.Slug)
	if !ok {
		return false
	}
	t.Builtin, t.Version, t.CreatedAt, t.UpdatedAt, t.UpdatedBy = b.Builtin, b.Version, b.CreatedAt, b.UpdatedAt, b.UpdatedBy
	return !reflect.DeepEqual(t, b)
}

type templateRow struct {
	TaskTemplate
	Edited bool
}

func templateEdited(t TaskTemplate) bool {
	b, ok := builtinTemplate(t.Slug)
	if !ok {
		return false
	}
	if t.Name != b.Name || t.Description != b.Description || t.Executor != b.Executor || len(t.Members) != len(b.Members) {
		return true
	}
	for i, m := range t.Members {
		if m.AgentType != b.Members[i].AgentType || m.Role != b.Members[i].Role {
			return true
		}
	}
	return false
}

func (s *Server) uiAgents(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	types, _ := s.store.AgentTypes(ctx)
	templates, _ := s.store.TaskTemplates(ctx)
	var trows []typeRow
	for _, t := range types {
		trows = append(trows, typeRow{t, typeEdited(t)})
	}
	var tmrows []templateRow
	for _, t := range templates {
		tmrows = append(tmrows, templateRow{t, templateEdited(t)})
	}
	d := s.store.ScopeDefaults(ctx)
	reviews, _ := s.store.ReviewTemplates(ctx)
	plans, _ := s.store.PlanTemplates(ctx)
	s.render(w, r, "agents", pageData{"Title": "Agents", "Types": trows, "Templates": tmrows, "Defaults": d, "Reviews": reviews, "Plans": plans, "ActiveReview": s.store.ActiveReviewTemplate(ctx).Slug,
		"MasterOpts": typeOpts(types, d.MasterType), "InProjectOpts": templateOpts(templates, d.InProject, ""),
		"OutsideOpts": templateOpts(templates, d.Standalone, ""), "Live": false})
}

func typeOpts(ts []AgentType, current string) []opt {
	var out []opt
	for _, t := range ts {
		out = append(out, opt{t.Slug, t.Name, t.Slug == current})
	}
	return out
}

// saved answers a form that saved: a background post is told, a plain one
// lands on to.
func saved(w http.ResponseWriter, r *http.Request, msg, to string) {
	flash(w, r, msg)
	if background(r) && !navigating(r) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (s *Server) uiSaveScopeDefaults(w http.ResponseWriter, r *http.Request) {
	if fromAgent(r) {
		http.Error(w, "Only the operator changes the defaults, from the panel.", http.StatusForbidden)
		return
	}
	d := ScopeDefaults{MasterType: r.FormValue("master_type"), InProject: r.FormValue("in_project"), Standalone: r.FormValue("outside")}
	if err := s.store.SetScopeDefaults(r.Context(), d); err != nil {
		refuse(w, r, http.StatusBadRequest, storeMessage(err), "/agents")
		return
	}
	saved(w, r, "Defaults saved.", "/agents")
}

func (s *Server) uiAgentType(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	t := AgentType{Access: "read-only", AnswerFormat: "free"}
	if slug != newSlug {
		var err error
		if t, err = s.store.AgentType(r.Context(), slug); err != nil {
			s.uiError(w, r, 404, "No agent type '"+slug+"'.")
			return
		}
	}
	s.renderAgentType(w, r, http.StatusOK, t, slug == newSlug, "")
}

func (s *Server) renderAgentType(w http.ResponseWriter, r *http.Request, status int, t AgentType, isNew bool, problem string) {
	title := t.Name
	if isNew {
		title = "New agent type"
	}
	var used []string
	if !isNew {
		ts, _ := s.store.TaskTemplates(r.Context())
		for _, tt := range ts {
			if tt.Executor == t.Slug || slices.ContainsFunc(tt.Members, func(m TemplateMember) bool { return m.AgentType == t.Slug }) {
				used = append(used, tt.Name)
			}
		}
	}
	s.renderStatus(w, r, status, "agent_type", pageData{"Title": title, "T": t, "New": isNew, "Edited": typeEdited(t), "Error": problem, "UsedBy": used,
		"AgentOpts": agentOpts(t.Agent, "config default"), "ModelOpts": s.modelOpts(t.Agent, t.Model, "config default"), "ModelsJSON": s.modelsJSON(), "EffortOpts": effortOpts(t.Effort, "config default"),
		"Access": agentAccess, "Formats": answerFormats, "Live": false})
}

func formInt(r *http.Request, key string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(r.FormValue(key)))
	return n
}

func formList(v string) []string {
	return strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\r' })
}

func (s *Server) uiSaveAgentType(w http.ResponseWriter, r *http.Request) {
	if fromAgent(r) {
		http.Error(w, "Only the operator changes agent types, from the panel.", http.StatusForbidden)
		return
	}
	isNew := r.PathValue("slug") == newSlug
	t := AgentType{Slug: r.PathValue("slug"), Name: r.FormValue("name"), Description: r.FormValue("description"),
		Instructions: r.FormValue("instructions"), Agent: r.FormValue("agent"), Model: formModel(r.FormValue), Effort: r.FormValue("effort"),
		Access: r.FormValue("access"), AnswerFormat: r.FormValue("answer_format"),
		Knowledge: Knowledge{Docs: formList(r.FormValue("docs")), Repos: formList(r.FormValue("repos"))},
		Limits:    Limits{MaxConsults: formInt(r, "max_consults"), TimeoutSeconds: formInt(r, "timeout_seconds")}}
	if isNew {
		t.Slug = strings.TrimSpace(r.FormValue("slug"))
	}
	got, err := s.store.SaveAgentType(r.Context(), t, isNew, "operator")
	if err != nil {
		if background(r) && !navigating(r) {
			http.Error(w, storeMessage(err), http.StatusBadRequest)
			return
		}
		s.renderAgentType(w, r, http.StatusBadRequest, t, isNew, storeMessage(err))
		return
	}
	saved(w, r, "Saved "+got.Name+".", "/agents/types/"+url.PathEscape(got.Slug))
}

func (s *Server) uiAgentTypeAction(w http.ResponseWriter, r *http.Request) {
	if fromAgent(r) {
		http.Error(w, "Only the operator changes agent types, from the panel.", http.StatusForbidden)
		return
	}
	slug := r.PathValue("slug")
	var err error
	to, msg := "/agents/types/"+url.PathEscape(slug), ""
	switch r.PathValue("action") {
	case "reset":
		_, err = s.store.ResetAgentType(r.Context(), slug, "operator")
		msg = "Back to the built-in type."
	case "delete":
		err = s.store.DeleteAgentType(r.Context(), slug)
		to, msg = "/agents", "Deleted."
	default:
		s.uiError(w, r, 404, "No such action.")
		return
	}
	if err != nil {
		refuse(w, r, http.StatusBadRequest, storeMessage(err), to)
		return
	}
	flash(w, r, msg)
	if background(r) {
		w.Header().Set("HX-Location", to)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (s *Server) uiTaskTemplate(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	t := TaskTemplate{Executor: executorTypeSlug}
	if slug != newSlug {
		var err error
		if t, err = s.store.TaskTemplate(r.Context(), slug); err != nil {
			s.uiError(w, r, 404, "No template '"+slug+"'.")
			return
		}
	}
	s.renderTaskTemplate(w, r, http.StatusOK, t, slug == newSlug, "")
}

// memberRow is one line of the template form: a companion. The blank row the
// page clones to add one is NewRow.
type memberRow struct {
	TemplateMember
	Position int
	Types    []opt
	RoleOpts []string
}

func (s *Server) renderTaskTemplate(w http.ResponseWriter, r *http.Request, status int, t TaskTemplate, isNew bool, problem string) {
	ctx := r.Context()
	types, _ := s.store.AgentTypes(ctx)
	var rows []memberRow
	for i, m := range t.Members {
		rows = append(rows, memberRow{m, i + 1, typeOpts(types, m.AgentType), memberRoles})
	}
	newRow := memberRow{TemplateMember{Role: "consult"}, len(rows) + 1, typeOpts(types, ""), memberRoles}
	title := t.Name
	if isNew {
		title = "New template"
	}
	var projects []string
	if !isNew {
		ps, _ := s.store.Projects(ctx, false)
		for _, p := range ps {
			if s.store.ProjectTemplate(ctx, p.ID) == t.Slug {
				projects = append(projects, p.Name)
			}
		}
	}
	d := s.store.ScopeDefaults(ctx)
	s.renderStatus(w, r, status, "task_template", pageData{"Title": title, "T": t, "New": isNew, "Edited": templateEdited(t), "Error": problem,
		"ExecutorOpts": typeOpts(types, t.Executor), "Members": rows, "NewRow": newRow, "Roles": memberRoles, "Projects": projects,
		"DefaultIn": d.InProject == t.Slug, "DefaultOutside": d.Standalone == t.Slug, "Live": false})
}

// formMembers reads the member lines: a type, a role and a position each,
// lines with no type dropped, in the order of their positions.
func formMembers(r *http.Request) []TemplateMember {
	_ = r.ParseForm()
	types, roles, pos := r.PostForm["member_type"], r.PostForm["member_role"], r.PostForm["member_pos"]
	type line struct {
		m   TemplateMember
		pos int
		i   int
	}
	var lines []line
	for i, slug := range types {
		if slug = strings.TrimSpace(slug); slug == "" {
			continue
		}
		l := line{m: TemplateMember{AgentType: slug}, pos: i + 1, i: i}
		if i < len(roles) {
			l.m.Role = roles[i]
		}
		if i < len(pos) {
			if n, err := strconv.Atoi(strings.TrimSpace(pos[i])); err == nil {
				l.pos = n
			}
		}
		lines = append(lines, l)
	}
	sort.SliceStable(lines, func(a, b int) bool { return lines[a].pos < lines[b].pos })
	out := make([]TemplateMember, 0, len(lines))
	for _, l := range lines {
		out = append(out, l.m)
	}
	return out
}

func (s *Server) uiSaveTaskTemplate(w http.ResponseWriter, r *http.Request) {
	if fromAgent(r) {
		http.Error(w, "Only the operator changes templates, from the panel.", http.StatusForbidden)
		return
	}
	isNew := r.PathValue("slug") == newSlug
	t := TaskTemplate{Slug: r.PathValue("slug"), Name: r.FormValue("name"), Description: r.FormValue("description"),
		Executor: r.FormValue("executor"), Members: formMembers(r)}
	if isNew {
		t.Slug = strings.TrimSpace(r.FormValue("slug"))
	}
	got, err := s.store.SaveTaskTemplate(r.Context(), t, isNew, "operator")
	if err != nil {
		if background(r) && !navigating(r) {
			http.Error(w, storeMessage(err), http.StatusBadRequest)
			return
		}
		s.renderTaskTemplate(w, r, http.StatusBadRequest, t, isNew, storeMessage(err))
		return
	}
	saved(w, r, "Saved "+got.Name+".", "/agents/templates/"+url.PathEscape(got.Slug))
}

func (s *Server) uiTaskTemplateAction(w http.ResponseWriter, r *http.Request) {
	if fromAgent(r) {
		http.Error(w, "Only the operator changes templates, from the panel.", http.StatusForbidden)
		return
	}
	slug := r.PathValue("slug")
	var err error
	to, msg := "/agents/templates/"+url.PathEscape(slug), ""
	switch r.PathValue("action") {
	case "reset":
		_, err = s.store.ResetTaskTemplate(r.Context(), slug, "operator")
		msg = "Back to the built-in template."
	case "delete":
		err = s.store.DeleteTaskTemplate(r.Context(), slug)
		to, msg = "/agents", "Deleted."
	default:
		s.uiError(w, r, 404, "No such action.")
		return
	}
	if err != nil {
		refuse(w, r, http.StatusBadRequest, storeMessage(err), to)
		return
	}
	flash(w, r, msg)
	if background(r) {
		w.Header().Set("HX-Location", to)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (s *Server) uiSetProjectTemplate(w http.ResponseWriter, r *http.Request) {
	if fromAgent(r) {
		http.Error(w, "Only the operator sets a project's template, from the panel.", http.StatusForbidden)
		return
	}
	p, err := s.store.ResolveProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	if err := s.store.SetProjectTemplate(r.Context(), p.ID, strings.TrimSpace(r.FormValue("template"))); err != nil {
		refuse(w, r, http.StatusBadRequest, storeMessage(err), "/p/"+p.ID)
		return
	}
	saved(w, r, "New tasks in "+p.Name+" start with that template.", "/p/"+p.ID)
}

// uiStartMaster starts the project's master on this machine, as 'iwork
// master' would; one already running is left as it is (the CLI says so).
func (s *Server) uiStartMaster(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, err := s.store.ResolveProject(ctx, r.PathValue("ref"))
	if err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	end, err := s.doing(p.ID, "Starting the master", p.ID, "")
	if err != nil {
		refuse(w, r, http.StatusConflict, storeMessage(err), "/p/"+p.ID)
		return
	}
	defer end()
	out, err := s.StartMaster(ctx, p.Name)
	if err != nil {
		refuse(w, r, http.StatusConflict, err.Error(), "/p/"+p.ID)
		return
	}
	flash(w, r, cmp.Or(lastLine(out), "Started the master of "+p.Name+"."))
	back(w, r, "/p/"+p.ID)
}

// newTaskTemplates is the New task form's picker: every template, the one a
// task in the chosen project gets by default, and each project's, so the
// choice follows the project until the operator picks one.
func (s *Server) newTaskTemplates(ctx context.Context, data pageData, chosen string, projects []Project) {
	ts, _ := s.store.TaskTemplates(ctx)
	byProject := map[string]string{}
	for _, p := range projects {
		byProject[p.Name] = s.store.DefaultTemplate(ctx, p.ID, true)
	}
	outside := s.store.DefaultTemplate(ctx, "", false)
	if chosen == "" {
		chosen = outside
		if sel, _ := data["Selected"].(string); sel != "" {
			for _, p := range projects {
				if strings.EqualFold(p.Name, sel) {
					chosen = byProject[p.Name]
				}
			}
		}
	}
	var opts []opt
	for _, t := range ts {
		label := t.Name + ": " + cmp.Or(t.ExecutorName, t.Executor)
		if roles := t.Roles(); roles != "" {
			label += "; " + roles
		}
		opts = append(opts, opt{t.Slug, label, t.Slug == chosen})
	}
	data["TemplateOpts"], data["ProjectTemplates"], data["OutsideTemplate"] = opts, byProject, outside
}

var errMasterOff = errors.New("starting a master from the panel is off on this server (iworkd serve --allow-spawn --iwork <path>)")
