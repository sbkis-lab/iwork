package main

import (
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// planCompanionRow is one companion of the plan template form; NewRow is the
// blank one the page clones.
type planCompanionRow struct {
	PlanCompanion
	Position int
	Types    []opt
}

func (s *Server) uiPlanTemplate(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	t := PlanTemplate{Lead: planLeadSlug}
	if slug != newSlug {
		var err error
		if t, err = s.store.PlanTemplate(r.Context(), slug); err != nil {
			s.uiError(w, r, 404, "No plan template '"+slug+"'.")
			return
		}
	} else if from := r.URL.Query().Get("from"); from != "" {
		if base, err := s.store.PlanTemplate(r.Context(), from); err == nil {
			t = base
			t.Slug, t.Name, t.Builtin, t.Edited = "", "Copy of "+base.Name, false, false
		}
	}
	s.renderPlanTemplate(w, r, http.StatusOK, t, slug == newSlug, "")
}

func (s *Server) renderPlanTemplate(w http.ResponseWriter, r *http.Request, status int, t PlanTemplate, isNew bool, problem string) {
	types, _ := s.store.AgentTypes(r.Context())
	var rows []planCompanionRow
	for i, c := range t.Companions {
		rows = append(rows, planCompanionRow{c, i + 1, typeOpts(types, c.AgentType)})
	}
	title := t.Name
	if isNew {
		title = "New plan template"
	}
	ready := []opt{{"", "nobody", t.ReadyNeeds == ""}}
	ready = append(ready, typeOpts(types, t.ReadyNeeds)...)
	s.renderStatus(w, r, status, "plan_template", pageData{"Title": title, "T": t, "New": isNew, "Error": problem, "LeadOpts": typeOpts(types, t.Lead),
		"Members": rows, "NewRow": planCompanionRow{PlanCompanion{}, len(rows) + 1, typeOpts(types, planAnalyzerSlug)}, "ReadyOpts": ready, "Live": false})
}

// formPlanCompanions reads the companion rows in the order of their
// positions; a row without an agent type is dropped.
func formPlanCompanions(r *http.Request) ([]PlanCompanion, error) {
	_ = r.ParseForm()
	f := r.PostForm
	at := func(k string, i int) string {
		if v := f[k]; i < len(v) {
			return strings.TrimSpace(v[i])
		}
		return ""
	}
	type line struct {
		c   PlanCompanion
		pos int
	}
	var lines []line
	for i, slug := range f["member_type"] {
		if slug = strings.TrimSpace(slug); slug == "" {
			continue
		}
		l := line{c: PlanCompanion{AgentType: slug}, pos: i + 1}
		if v := at("member_max", i); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				return nil, invalidf("'%s' is not a number of consults", v)
			}
			l.c.Max = n
		}
		if n, err := strconv.Atoi(at("member_pos", i)); err == nil {
			l.pos = n
		}
		lines = append(lines, l)
	}
	sort.SliceStable(lines, func(a, b int) bool { return lines[a].pos < lines[b].pos })
	out := make([]PlanCompanion, 0, len(lines))
	for _, l := range lines {
		out = append(out, l.c)
	}
	return out, nil
}

func (s *Server) uiSavePlanTemplate(w http.ResponseWriter, r *http.Request) {
	if fromAgent(r) {
		http.Error(w, "Only the operator changes plan templates, from the panel.", http.StatusForbidden)
		return
	}
	isNew := r.PathValue("slug") == newSlug
	t := PlanTemplate{Slug: r.PathValue("slug"), Name: r.FormValue("name"), Description: r.FormValue("description"),
		Lead: r.FormValue("lead"), LeadInstructions: r.FormValue("lead_instructions"), ReadyNeeds: r.FormValue("ready_needs")}
	if isNew {
		t.Slug = strings.TrimSpace(r.FormValue("slug"))
	}
	var err error
	var got PlanTemplate
	if t.Companions, err = formPlanCompanions(r); err == nil {
		got, err = s.store.SavePlanTemplate(r.Context(), t, isNew, "operator")
	}
	if err != nil {
		if background(r) && !navigating(r) {
			http.Error(w, storeMessage(err), http.StatusBadRequest)
			return
		}
		t.Builtin = t.Slug == defaultPlanTemplate
		s.renderPlanTemplate(w, r, http.StatusBadRequest, t, isNew, storeMessage(err))
		return
	}
	saved(w, r, "Saved "+got.Name+". Plans worked out with it follow it from their next consult; a lead that is running reads its instructions when it starts.", "/agents/plans/"+url.PathEscape(got.Slug))
}

func (s *Server) uiPlanTemplateAction(w http.ResponseWriter, r *http.Request) {
	if fromAgent(r) {
		http.Error(w, "Only the operator changes plan templates, from the panel.", http.StatusForbidden)
		return
	}
	slug := r.PathValue("slug")
	var err error
	to, msg := "/agents/plans/"+url.PathEscape(slug), ""
	switch r.PathValue("action") {
	case "reset":
		if slug != defaultPlanTemplate {
			s.uiError(w, r, 404, "Only the built-in template can be reset.")
			return
		}
		err = s.store.ResetPlanTemplate(r.Context())
		msg = "Back to iwork's default."
	case "delete":
		err = s.store.DeletePlanTemplate(r.Context(), slug)
		to, msg = "/agents#plans", "Deleted."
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
