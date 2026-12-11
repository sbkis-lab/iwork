package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

// The agent types, task templates and a project's master, for the CLI and
// for scripts. Changing them is the operator's: a request from an agent's
// session is refused.

func (s *Server) agentRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/agent-types", s.listAgentTypes)
	m.HandleFunc("GET /api/agent-types/{slug}", s.getAgentType)
	m.HandleFunc("PUT /api/agent-types/{slug}", s.putAgentType)
	m.HandleFunc("DELETE /api/agent-types/{slug}", s.deleteAgentType)
	m.HandleFunc("POST /api/agent-types/{slug}/reset", s.resetAgentType)
	m.HandleFunc("GET /api/task-templates", s.listTaskTemplates)
	m.HandleFunc("GET /api/task-templates/resolve", s.resolveTaskTemplate)
	m.HandleFunc("GET /api/task-templates/{slug}", s.getTaskTemplate)
	m.HandleFunc("PUT /api/task-templates/{slug}", s.putTaskTemplate)
	m.HandleFunc("DELETE /api/task-templates/{slug}", s.deleteTaskTemplate)
	m.HandleFunc("POST /api/task-templates/{slug}/reset", s.resetTaskTemplate)
	m.HandleFunc("GET /api/projects/{ref}/master", s.getProjectMaster)
	m.HandleFunc("POST /api/projects/{ref}/master/retire", s.retireProjectMaster)
	m.HandleFunc("POST /api/projects/{ref}/archive", s.archiveProject)
}

func operatorOnly(w http.ResponseWriter, r *http.Request) bool {
	if strings.TrimSpace(r.Header.Get("X-Iwork-Session")) != "" {
		writeText(w, http.StatusForbidden, "agent types and templates are the operator's to change, from the panel")
		return false
	}
	return true
}

func (s *Server) listAgentTypes(w http.ResponseWriter, r *http.Request) {
	ts, err := s.store.AgentTypes(r.Context())
	if err != nil {
		fail(w, err, "agent types")
		return
	}
	if wantsJSON(r) {
		writeJSON(w, map[string]any{"api_version": apiVersion, "agent_types": ts})
		return
	}
	var b strings.Builder
	for _, t := range ts {
		b.WriteString(strings.Join([]string{t.Slug, t.Name, t.Agent, t.Model, t.Effort, t.Access, t.AnswerFormat}, "\t") + "\n")
	}
	writeText(w, http.StatusOK, b.String())
}

func (s *Server) getAgentType(w http.ResponseWriter, r *http.Request) {
	t, err := s.store.AgentType(r.Context(), r.PathValue("slug"))
	if err != nil {
		fail(w, err, "agent type '"+r.PathValue("slug")+"'")
		return
	}
	writeJSON(w, t)
}

// readJSON decodes a request body of at most 1 MiB into v.
func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v); err != nil {
		writeText(w, http.StatusBadRequest, "the body is not the JSON expected: "+err.Error())
		return false
	}
	return true
}

// putAgentType creates the type or replaces it whole.
func (s *Server) putAgentType(w http.ResponseWriter, r *http.Request) {
	if !operatorOnly(w, r) {
		return
	}
	var t AgentType
	if !readJSON(w, r, &t) {
		return
	}
	t.Slug = r.PathValue("slug")
	_, err := s.store.AgentType(r.Context(), t.Slug)
	create := errors.Is(err, ErrNotFound)
	saved, err := s.store.SaveAgentType(r.Context(), t, create, "operator")
	if err != nil {
		fail(w, err, "agent type '"+t.Slug+"'")
		return
	}
	if create {
		w.WriteHeader(http.StatusCreated)
	}
	writeJSON(w, saved)
}

func (s *Server) deleteAgentType(w http.ResponseWriter, r *http.Request) {
	if !operatorOnly(w, r) {
		return
	}
	if err := s.store.DeleteAgentType(r.Context(), r.PathValue("slug")); err != nil {
		fail(w, err, "agent type '"+r.PathValue("slug")+"'")
		return
	}
	writeText(w, http.StatusOK, "")
}

func (s *Server) resetAgentType(w http.ResponseWriter, r *http.Request) {
	if !operatorOnly(w, r) {
		return
	}
	t, err := s.store.ResetAgentType(r.Context(), r.PathValue("slug"), "operator")
	if err != nil {
		fail(w, err, "agent type '"+r.PathValue("slug")+"'")
		return
	}
	writeJSON(w, t)
}

func (s *Server) listTaskTemplates(w http.ResponseWriter, r *http.Request) {
	ts, err := s.store.TaskTemplates(r.Context())
	if err != nil {
		fail(w, err, "templates")
		return
	}
	if wantsJSON(r) {
		writeJSON(w, map[string]any{"api_version": apiVersion, "templates": ts, "defaults": s.store.ScopeDefaults(r.Context())})
		return
	}
	var b strings.Builder
	for _, t := range ts {
		b.WriteString(strings.Join([]string{t.Slug, t.Name, t.Executor, t.Roles()}, "\t") + "\n")
	}
	writeText(w, http.StatusOK, b.String())
}

func (s *Server) getTaskTemplate(w http.ResponseWriter, r *http.Request) {
	t, err := s.store.TaskTemplate(r.Context(), r.PathValue("slug"))
	if err != nil {
		fail(w, err, "template '"+r.PathValue("slug")+"'")
		return
	}
	writeJSON(w, t)
}

func (s *Server) putTaskTemplate(w http.ResponseWriter, r *http.Request) {
	if !operatorOnly(w, r) {
		return
	}
	var t TaskTemplate
	if !readJSON(w, r, &t) {
		return
	}
	t.Slug = r.PathValue("slug")
	_, err := s.store.TaskTemplate(r.Context(), t.Slug)
	create := errors.Is(err, ErrNotFound)
	saved, err := s.store.SaveTaskTemplate(r.Context(), t, create, "operator")
	if err != nil {
		fail(w, err, "template '"+t.Slug+"'")
		return
	}
	if create {
		w.WriteHeader(http.StatusCreated)
	}
	writeJSON(w, saved)
}

func (s *Server) deleteTaskTemplate(w http.ResponseWriter, r *http.Request) {
	if !operatorOnly(w, r) {
		return
	}
	if err := s.store.DeleteTaskTemplate(r.Context(), r.PathValue("slug")); err != nil {
		fail(w, err, "template '"+r.PathValue("slug")+"'")
		return
	}
	writeText(w, http.StatusOK, "")
}

func (s *Server) resetTaskTemplate(w http.ResponseWriter, r *http.Request) {
	if !operatorOnly(w, r) {
		return
	}
	t, err := s.store.ResetTaskTemplate(r.Context(), r.PathValue("slug"), "operator")
	if err != nil {
		fail(w, err, "template '"+r.PathValue("slug")+"'")
		return
	}
	writeJSON(w, t)
}

// resolveTaskTemplate is what a new task starts with, as the CLI asks before
// it makes any worktree: the template named (template=), else the default for
// project= (a project that does not exist yet counts as being in one). One
// line: template, its name, the executor type, and its agent, model and effort.
func (s *Server) resolveTaskTemplate(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	projectID := ""
	ref := strings.TrimSpace(q.Get("project"))
	if ref != "" {
		if p, err := s.store.ResolveProject(r.Context(), ref); err == nil {
			projectID = p.ID
		}
	}
	t, exec, err := s.store.ResolveTemplate(r.Context(), strings.TrimSpace(q.Get("template")), projectID, ref != "")
	if err != nil {
		fail(w, err, "template")
		return
	}
	if wantsJSON(r) {
		writeJSON(w, map[string]any{"template": t, "executor": exec})
		return
	}
	writeText(w, http.StatusOK, strings.Join([]string{t.Slug, t.Name, exec.Slug, exec.Agent, exec.Model, exec.Effort}, "\t"))
}

// getProjectMaster is what 'iwork master' needs: the type a master starts as
// ("type" slug agent model effort), and the live master if there is one
// ("live" session machine pane self), self being 1 when it runs on this
// machine.
func (s *Server) getProjectMaster(w http.ResponseWriter, r *http.Request) {
	p, ok := s.projectRef(w, r)
	if !ok {
		return
	}
	t := s.store.MasterType(r.Context())
	m, live := s.store.LiveMaster(r.Context(), p.ID, "")
	if wantsJSON(r) {
		out := map[string]any{"project": p.Name, "type": t}
		if live {
			out["master"] = m
		}
		writeJSON(w, out)
		return
	}
	text := strings.Join([]string{"type", t.Slug, t.Agent, t.Model, t.Effort}, "\t") + "\n"
	if live {
		self := "0"
		if m.ServerID == s.store.Self {
			self = "1"
		}
		text += strings.Join([]string{"live", m.ID, m.ServerName, m.Pane, self}, "\t") + "\n"
	}
	if task := s.store.MasterTask(r.Context(), p.ID); task != "" {
		text += "task\t" + task + "\n"
	}
	writeText(w, http.StatusOK, text)
}

// retireProjectMaster is 'iwork master --take-over': the live master stops
// being the master, keeps running, and the next one to register takes the role.
// archiveProject takes a project out of sight (archived=0 brings it back); its
// master is retired with it. Its tasks are archived one by one by the CLI on
// the machine that holds them.
func (s *Server) archiveProject(w http.ResponseWriter, r *http.Request) {
	p, ok := s.projectRef(w, r)
	if !ok {
		return
	}
	on := r.FormValue("archived") != "0"
	if on {
		if _, err := s.store.RetireMaster(r.Context(), p.ID); err != nil {
			fail(w, err, "master of '"+p.Name+"'")
			return
		}
	}
	if err := s.store.ArchiveProject(r.Context(), p.ID, on); err != nil {
		fail(w, err, "project '"+p.Name+"'")
		return
	}
	writeText(w, http.StatusOK, "")
}

func (s *Server) retireProjectMaster(w http.ResponseWriter, r *http.Request) {
	p, ok := s.projectRef(w, r)
	if !ok {
		return
	}
	ids, err := s.store.RetireMaster(r.Context(), p.ID)
	if err != nil {
		fail(w, err, "master of '"+p.Name+"'")
		return
	}
	writeText(w, http.StatusOK, strings.Join(ids, "\n"))
}
