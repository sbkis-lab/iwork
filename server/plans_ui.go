package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

func (s *Server) planUIRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /plans/{id}", s.uiPlan)
	m.HandleFunc("POST /plans", s.uiNewPlan)
	m.HandleFunc("POST /plans/{id}/lead", s.uiStartPlanLead)
}

func (s *Server) uiPlan(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, err := s.store.ResolvePlan(ctx, r.PathValue("id"))
	if err != nil {
		s.uiError(w, r, 404, "No plan '"+r.PathValue("id")+"'.")
		return
	}
	v, err := s.store.PlanView(ctx, p.ID)
	if err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	data := pageData{"Title": v.Title, "Project": v.ProjectID, "Here": fmt.Sprintf("/plans/%d", v.ID),
		"V": v, "Actors": v.Actors(), "Doing": s.doingNow(planJob(v.Plan))}
	if v.Lead != nil {
		data["LeadTile"] = s.newTile(ctx, *v.Lead, "")
	}
	s.render(w, r, "plan", data)
}

func planJob(p Plan) string { return "plan-" + p.Ref() }

// uiNewPlan makes a plan in a project, or in a new one when the name is not a
// project yet, and starts its lead with the operator's first message.
func (s *Server) uiNewPlan(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	name := strings.TrimSpace(r.FormValue("project"))
	title := oneline(r.FormValue("title"))
	again := func(msg string) {
		s.render(w, r, "new", s.newTaskPage(ctx, pageData{"Kind": "plan", "Error": msg, "PlanTitle": title, "PlanProject": name, "PlanMessage": r.FormValue("message"),
			"PlanTemplate": r.FormValue("template")}, nil))
	}
	if title == "" || name == "" {
		again("A plan needs a title and a project.")
		return
	}
	project, err := s.store.ResolveProject(ctx, name)
	if errors.Is(err, ErrNotFound) {
		project, err = s.store.CreateProject(ctx, name, "")
		// Another post made it first: a double submit, or two operators.
		if errors.Is(err, ErrExists) {
			project, err = s.store.ResolveProject(ctx, name)
		}
	}
	if err != nil {
		again("Could not use project '" + name + "': " + storeMessage(err))
		return
	}
	p, err := s.store.CreatePlan(ctx, Scope{ProjectID: project.ID}, title, r.FormValue("template"))
	if err != nil {
		again(storeMessage(err))
		return
	}
	to := fmt.Sprintf("/plans/%d", p.ID)
	if !s.spawnOn() {
		land(w, r, to, "Plan made. Starting agents from the panel is off here: run 'iwork plan lead "+p.Ref()+"' in a terminal.")
		return
	}
	if out, err := s.startLead(ctx, p, r.FormValue("message")); err != nil {
		land(w, r, to, "Plan made, but its lead did not start: "+err.Error())
	} else {
		land(w, r, to, cmp.Or(lastLine(out), "Started the lead of "+p.Ref()+"."))
	}
}

func (s *Server) startLead(ctx context.Context, p Plan, msg string) (string, error) {
	end, err := s.doing(planJob(p), "Starting the lead", p.ProjectID, "")
	if err != nil {
		return "", err
	}
	defer end()
	return s.StartPlanLead(ctx, p, msg)
}

func (s *Server) uiStartPlanLead(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, err := s.store.ResolvePlan(ctx, r.PathValue("id"))
	if err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	to := fmt.Sprintf("/plans/%d", p.ID)
	if _, live := s.store.LivePlanLead(ctx, p); live {
		refuse(w, r, http.StatusConflict, "Its lead is already running.", to)
		return
	}
	out, err := s.startLead(ctx, p, r.FormValue("message"))
	if err != nil {
		refuse(w, r, http.StatusConflict, storeMessage(err), to)
		return
	}
	flash(w, r, cmp.Or(lastLine(out), "Started the lead of "+p.Ref()+"."))
	back(w, r, to)
}
