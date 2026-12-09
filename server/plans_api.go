package main

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

func (s *Server) planRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/plans", s.apiPlans)
	m.HandleFunc("POST /api/plans", s.apiNewPlan)
	m.HandleFunc("GET /api/plans/{id}", s.apiPlan)
	m.HandleFunc("POST /api/plans/{id}", s.apiEditPlan)
	m.HandleFunc("GET /api/plans/{id}/lead", s.apiPlanLead)
	m.HandleFunc("POST /api/plans/{id}/links", s.apiPlanLink(true))
	m.HandleFunc("POST /api/plans/{id}/unlink", s.apiPlanLink(false))
	m.HandleFunc("GET /api/plans/{id}/sections/{kind}", s.apiPlanSection)
	m.HandleFunc("PUT /api/plans/{id}/sections/{kind}", s.apiPutPlanSection)
	m.HandleFunc("PUT /api/plans/{id}/parts/{kind}", s.apiPutPlanPart)
	m.HandleFunc("POST /api/plans/{id}/parts/{kind}", s.apiAddPlanPart)
	m.HandleFunc("POST /api/plans/{id}/parts/{kind}/{ref}", s.apiEditPlanPart)
	m.HandleFunc("DELETE /api/plans/{id}/parts/{kind}/{ref}", s.apiRemovePlanPart)
	m.HandleFunc("POST /api/plans/{id}/parts/model/{ref}/fields", s.apiPlanField)
	m.HandleFunc("POST /api/plans/{id}/parts/flow/{ref}/steps", s.apiFlowStep)
	m.HandleFunc("POST /api/plans/{id}/{items}", s.apiAddPlanItem)
	m.HandleFunc("POST /api/plans/{id}/{items}/{n}", s.apiEditPlanItem)
	m.HandleFunc("DELETE /api/plans/{id}/{items}/{n}", s.apiRemovePlanItem)
}

// planRef is the plan a request names. One that also names a project must
// name the plan's, so a mistyped id cannot change another project's plan.
func (s *Server) planRef(w http.ResponseWriter, r *http.Request) (Plan, Scope, bool) {
	sc, _, _, ok := s.scope(w, r)
	if !ok {
		return Plan{}, sc, false
	}
	p, err := s.store.ResolvePlan(r.Context(), r.PathValue("id"))
	if err != nil {
		fail(w, err, "plan "+r.PathValue("id"))
		return p, sc, false
	}
	if sc.ProjectID != "" && sc.ProjectID != p.ProjectID {
		writeText(w, http.StatusConflict, fmt.Sprintf("plan %s belongs to project %s", p.Ref(), p.ProjectName))
		return p, sc, false
	}
	return p, sc, true
}

func planLine(p Plan, lead bool) string {
	state := "lead not running"
	if lead {
		state = "lead live"
	}
	return strings.Join([]string{p.Ref(), p.State, p.ProjectName, p.Title, state}, "\t")
}

// apiPlans lists a project's plans, the open ones unless all=1; with no
// project, every project's.
func (s *Server) apiPlans(w http.ResponseWriter, r *http.Request) {
	sc, _, _, ok := s.scope(w, r)
	if !ok {
		return
	}
	ps, err := s.store.Plans(r.Context(), PlanFilter{ProjectID: sc.ProjectID, Open: r.FormValue("all") != "1"})
	if err != nil {
		fail(w, err, "plans")
		return
	}
	if wantsJSON(r) {
		writeJSON(w, map[string]any{"api_version": apiVersion, "plans": ps})
		return
	}
	var lines []string
	for _, p := range ps {
		_, lead := s.store.LivePlanLead(r.Context(), p)
		lines = append(lines, planLine(p, lead))
	}
	writeText(w, http.StatusOK, strings.Join(lines, "\n"))
}

func (s *Server) apiNewPlan(w http.ResponseWriter, r *http.Request) {
	sc, _, _, ok := s.requireScope(w, r)
	if !ok {
		return
	}
	if r.FormValue("on_task") != "1" {
		sc.TaskID = ""
	}
	p, err := s.store.CreatePlan(r.Context(), sc, r.FormValue("title"), r.FormValue("template"))
	if err != nil {
		fail(w, err, "plan")
		return
	}
	if wantsJSON(r) {
		writeJSON(w, map[string]any{"api_version": apiVersion, "plan": p})
		return
	}
	writeText(w, http.StatusCreated, p.Ref())
}

func (s *Server) apiPlan(w http.ResponseWriter, r *http.Request) {
	p, _, ok := s.planRef(w, r)
	if !ok {
		return
	}
	v, err := s.store.PlanView(r.Context(), p.ID)
	if err != nil {
		fail(w, err, "plan")
		return
	}
	if wantsJSON(r) {
		writeJSON(w, map[string]any{"api_version": apiVersion, "plan": v})
		return
	}
	writeText(w, http.StatusOK, v.Text())
}

// formField is a field the request carries, empty or not; nil when it does
// not, which leaves what it sets as it is.
func formField(r *http.Request, key string) *string {
	_ = r.ParseForm()
	if _, ok := r.PostForm[key]; !ok {
		return nil
	}
	v := r.PostForm.Get(key)
	return &v
}

func formPosition(r *http.Request) (*int, error) {
	v := formField(r, "position")
	if v == nil || strings.TrimSpace(*v) == "" {
		return nil, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(*v))
	if err != nil || n < 1 {
		return nil, invalidf("a position is a number from 1")
	}
	return &n, nil
}

func (s *Server) apiEditPlan(w http.ResponseWriter, r *http.Request) {
	p, _, ok := s.planRef(w, r)
	if !ok {
		return
	}
	p, err := s.store.EditPlan(r.Context(), p.ID, PlanEdit{Title: formField(r, "title"), Summary: formField(r, "summary"), State: formField(r, "state")})
	if err != nil {
		fail(w, err, "plan")
		return
	}
	writeText(w, http.StatusOK, p.Ref()+"\t"+p.State+"\t"+p.Title)
}

// apiPlanLead is what 'iwork plan lead' needs: the plan and its project; the
// agent type its template's lead runs as: type, slug, agent, model, effort;
// and the lead that runs, if one does: live, session, machine, pane, and 1
// when it runs on this machine.
func (s *Server) apiPlanLead(w http.ResponseWriter, r *http.Request) {
	p, _, ok := s.planRef(w, r)
	if !ok {
		return
	}
	out := strings.Join([]string{"plan", p.Ref(), strconv.FormatInt(p.ID, 10), p.ProjectID, p.ProjectName, p.State, p.Title}, "\t")
	if at, err := s.store.AgentType(r.Context(), s.store.planTemplate(r.Context(), p).Lead); err == nil {
		out += "\n" + strings.Join([]string{"type", at.Slug, at.Agent, at.Model, at.Effort}, "\t")
	}
	if x, ok := s.store.LivePlanLead(r.Context(), p); ok {
		self := ""
		if x.ServerID == s.store.Self {
			self = "1"
		}
		out += "\n" + strings.Join([]string{"live", x.ID, x.ServerName, x.Pane, self}, "\t")
	}
	writeText(w, http.StatusOK, out)
}

func (s *Server) apiPlanLink(add bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, sc, ok := s.planRef(w, r)
		if !ok {
			return
		}
		from, relation, to := r.FormValue("from"), r.FormValue("relation"), r.FormValue("to")
		var err error
		if add {
			_, err = s.store.AddLink(r.Context(), p.ID, from, relation, to, actorID(sc))
		} else {
			err = s.store.RemoveLink(r.Context(), p.ID, from, relation, to)
		}
		if err != nil {
			fail(w, err, "link")
			return
		}
		writeText(w, http.StatusOK, from+" "+relation+" "+to)
	}
}

// actorID is the session a write came from, or "operator".
func actorID(sc Scope) string {
	if sc.SessionID != "" {
		return sc.SessionID
	}
	return "operator"
}

func (s *Server) apiPlanSection(w http.ResponseWriter, r *http.Request) {
	p, _, ok := s.planRef(w, r)
	if !ok {
		return
	}
	d, err := s.store.PlanSection(r.Context(), p.ID, r.PathValue("kind"))
	if err != nil {
		fail(w, err, "section "+r.PathValue("kind")+" of plan "+p.Ref())
		return
	}
	w.Header().Set("Content-Type", d.Mime)
	_, _ = w.Write(d.Body)
}

func (s *Server) apiPutPlanSection(w http.ResponseWriter, r *http.Request) {
	p, sc, ok := s.planRef(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxDocumentBytes+1))
	if err != nil {
		writeText(w, http.StatusBadRequest, "could not read the section")
		return
	}
	d, err := s.store.PutPlanSection(r.Context(), sc, p.ID, r.PathValue("kind"), body)
	if err != nil {
		fail(w, err, "section")
		return
	}
	writeText(w, http.StatusOK, d.Path)
}

func (s *Server) apiAddPlanItem(w http.ResponseWriter, r *http.Request) {
	p, _, ok := s.planRef(w, r)
	if !ok {
		return
	}
	pos, err := formPosition(r)
	if err != nil {
		fail(w, err, "position")
		return
	}
	ctx := r.Context()
	var id int64
	switch r.PathValue("items") {
	case "stories":
		var st PlanStory
		st, err = s.store.AddStory(ctx, p.ID, storyEdit(r, pos))
		id = st.ID
	case "criteria":
		var e CriterionEdit
		if e, err = criterionEdit(r, pos); err == nil {
			var c PlanCriterion
			c, err = s.store.AddCriterion(ctx, p.ID, e)
			id = c.ID
		}
	case "steps":
		var st PlanStep
		st, err = s.store.AddStep(ctx, p.ID, stepEdit(r, pos))
		id = st.ID
	default:
		writeText(w, http.StatusNotFound, "a plan holds stories, criteria and steps")
		return
	}
	if err != nil {
		fail(w, err, "plan "+p.Ref())
		return
	}
	writeText(w, http.StatusCreated, strconv.FormatInt(id, 10))
}

func (s *Server) apiEditPlanItem(w http.ResponseWriter, r *http.Request) {
	p, _, ok := s.planRef(w, r)
	if !ok {
		return
	}
	n, err := strconv.ParseInt(r.PathValue("n"), 10, 64)
	if err != nil {
		writeText(w, http.StatusBadRequest, "'"+r.PathValue("n")+"' is not a number")
		return
	}
	pos, err := formPosition(r)
	if err != nil {
		fail(w, err, "position")
		return
	}
	ctx := r.Context()
	switch r.PathValue("items") {
	case "stories":
		err = s.store.EditStory(ctx, p.ID, n, storyEdit(r, pos))
	case "criteria":
		var e CriterionEdit
		if e, err = criterionEdit(r, pos); err == nil {
			err = s.store.EditCriterion(ctx, p.ID, n, e)
		}
	case "steps":
		err = s.store.EditStep(ctx, p.ID, n, stepEdit(r, pos))
	default:
		writeText(w, http.StatusNotFound, "a plan holds stories, criteria and steps")
		return
	}
	if err != nil {
		fail(w, err, "plan "+p.Ref())
		return
	}
	writeText(w, http.StatusOK, strconv.FormatInt(n, 10))
}

func (s *Server) apiRemovePlanItem(w http.ResponseWriter, r *http.Request) {
	p, _, ok := s.planRef(w, r)
	if !ok {
		return
	}
	n, err := strconv.ParseInt(r.PathValue("n"), 10, 64)
	if err != nil {
		writeText(w, http.StatusBadRequest, "'"+r.PathValue("n")+"' is not a number")
		return
	}
	ctx := r.Context()
	switch r.PathValue("items") {
	case "stories":
		err = s.store.RemoveStory(ctx, p.ID, n)
	case "criteria":
		err = s.store.RemoveCriterion(ctx, p.ID, n)
	case "steps":
		err = s.store.RemoveStep(ctx, p.ID, n)
	default:
		writeText(w, http.StatusNotFound, "a plan holds stories, criteria and steps")
		return
	}
	if err != nil {
		fail(w, err, "plan "+p.Ref())
		return
	}
	writeText(w, http.StatusOK, "removed")
}

func storyEdit(r *http.Request, pos *int) StoryEdit {
	return StoryEdit{Actor: formField(r, "actor"), Title: formField(r, "title"), Change: formField(r, "change"),
		Today: formField(r, "today"), Planned: formField(r, "planned"), Position: pos}
}

// criterionEdit reads story: a story's number, or empty (or "feature") for
// the feature's definition of done.
func criterionEdit(r *http.Request, pos *int) (CriterionEdit, error) {
	e := CriterionEdit{Text: formField(r, "text"), Position: pos}
	if v := formField(r, "story"); v != nil {
		var n int64
		if ref := strings.TrimSpace(*v); ref != "" && ref != "feature" {
			var err error
			if n, err = strconv.ParseInt(ref, 10, 64); err != nil || n < 1 {
				return e, invalidf("'%s' is not a story number", ref)
			}
		}
		e.Story = &n
	}
	return e, nil
}

func stepEdit(r *http.Request, pos *int) StepEdit {
	return StepEdit{Title: formField(r, "title"), Brief: formField(r, "brief"), Repos: formField(r, "repos"), DoD: formField(r, "dod"),
		Size: formField(r, "size"), AgentType: formField(r, "agent_type"), Model: formField(r, "model"), Position: pos}
}

func (s *Server) apiPutPlanPart(w http.ResponseWriter, r *http.Request) {
	p, _, ok := s.planRef(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 256<<10))
	if err != nil {
		writeText(w, http.StatusBadRequest, "could not read the part")
		return
	}
	var n int64
	if v := r.URL.Query().Get("n"); v != "" {
		if n, err = strconv.ParseInt(v, 10, 64); err != nil || n < 1 {
			writeText(w, http.StatusBadRequest, "'"+v+"' is not a part number")
			return
		}
	}
	id, err := s.store.PutPlanPart(r.Context(), p.ID, r.PathValue("kind"), body, n)
	if err != nil {
		fail(w, err, "plan "+p.Ref())
		return
	}
	writeText(w, http.StatusOK, strconv.FormatInt(id, 10))
}

func partEdit(r *http.Request, pos *int) (PartEdit, error) {
	e := PartEdit{Name: formField(r, "name"), Status: formField(r, "status"), Repo: formField(r, "repo"), Note: formField(r, "note"),
		Before: formField(r, "before"), After: formField(r, "after"), Effect: formField(r, "effect"), Text: formField(r, "text"),
		Holds: formField(r, "holds"), Actual: formField(r, "actual"), Source: formField(r, "source"), Title: formField(r, "title"), URL: formField(r, "url"),
		Position: pos}
	if v := formField(r, "covers"); v != nil {
		var covers []int64
		for _, f := range strings.FieldsFunc(*v, func(c rune) bool { return c == ',' || c == ' ' }) {
			n, err := strconv.ParseInt(f, 10, 64)
			if err != nil || n < 1 {
				return e, invalidf("'%s' is not a story number", f)
			}
			covers = append(covers, n)
		}
		e.Covers = &covers
	}
	if flows, ok := r.PostForm["flow"]; ok {
		e.Flows = &flows
	}
	return e, nil
}

func (s *Server) apiAddPlanPart(w http.ResponseWriter, r *http.Request) {
	p, _, ok := s.planRef(w, r)
	if !ok {
		return
	}
	pos, err := formPosition(r)
	if err != nil {
		fail(w, err, "position")
		return
	}
	e, err := partEdit(r, pos)
	if err != nil {
		fail(w, err, "plan "+p.Ref())
		return
	}
	id, err := s.store.AddPlanPart(r.Context(), p.ID, r.PathValue("kind"), e)
	if err != nil {
		fail(w, err, "plan "+p.Ref())
		return
	}
	writeText(w, http.StatusCreated, strconv.FormatInt(id, 10))
}

func (s *Server) apiEditPlanPart(w http.ResponseWriter, r *http.Request) {
	p, _, ok := s.planRef(w, r)
	if !ok {
		return
	}
	pos, err := formPosition(r)
	if err != nil {
		fail(w, err, "position")
		return
	}
	e, err := partEdit(r, pos)
	if err == nil {
		err = s.store.EditPlanPart(r.Context(), p.ID, r.PathValue("kind"), r.PathValue("ref"), e)
	}
	if err != nil {
		fail(w, err, "plan "+p.Ref())
		return
	}
	writeText(w, http.StatusOK, r.PathValue("ref"))
}

func (s *Server) apiRemovePlanPart(w http.ResponseWriter, r *http.Request) {
	p, _, ok := s.planRef(w, r)
	if !ok {
		return
	}
	if err := s.store.RemovePlanPart(r.Context(), p.ID, r.PathValue("kind"), r.PathValue("ref")); err != nil {
		fail(w, err, "plan "+p.Ref())
		return
	}
	writeText(w, http.StatusOK, "removed")
}

func (s *Server) apiPlanField(w http.ResponseWriter, r *http.Request) {
	p, _, ok := s.planRef(w, r)
	if !ok {
		return
	}
	pos, err := formPosition(r)
	if err != nil {
		fail(w, err, "position")
		return
	}
	e := FieldEdit{Change: formField(r, "change"), Type: formField(r, "type"), Choices: formField(r, "choices"), Detail: formField(r, "detail"),
		Existing: formField(r, "existing_rows"), References: formField(r, "references"), Status: formField(r, "status"), Repo: formField(r, "repo"),
		Position: pos, Remove: r.FormValue("rm") == "1"}
	id, err := s.store.SetPlanField(r.Context(), p.ID, r.PathValue("ref"), r.FormValue("field"), e)
	if err != nil {
		fail(w, err, "plan "+p.Ref())
		return
	}
	writeText(w, http.StatusOK, strconv.FormatInt(id, 10))
}

func (s *Server) apiFlowStep(w http.ResponseWriter, r *http.Request) {
	p, _, ok := s.planRef(w, r)
	if !ok {
		return
	}
	pos, err := formPosition(r)
	if err != nil {
		fail(w, err, "position")
		return
	}
	e := FlowStepEdit{Repo: formField(r, "repo"), Detail: formField(r, "detail"), Status: formField(r, "status"), Gate: formField(r, "gate"),
		Position: pos, Remove: r.FormValue("rm") == "1"}
	id, err := s.store.SetFlowStep(r.Context(), p.ID, r.PathValue("ref"), r.FormValue("title"), e)
	if err != nil {
		fail(w, err, "plan "+p.Ref())
		return
	}
	writeText(w, http.StatusOK, strconv.FormatInt(id, 10))
}
