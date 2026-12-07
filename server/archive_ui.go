package main

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Archiving from the panel runs 'iwork archive' on this machine, as New task
// runs 'iwork': only the machine that holds a task can stop its agents and
// remove its worktrees.

func (s *Server) archiveRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /archived", s.uiArchived)
	m.HandleFunc("GET /cleanup", s.uiCleanup)
	m.HandleFunc("POST /cleanup", s.uiCleanupArchive)
	m.HandleFunc("GET /t/{ref}/archive", s.uiArchivePreview)
	m.HandleFunc("POST /t/{ref}/archive", s.uiArchiveTask)
	m.HandleFunc("POST /t/{ref}/restore", s.uiRestoreTask)
	m.HandleFunc("GET /p/{ref}/archive", s.uiArchiveProjectPreview)
	m.HandleFunc("POST /p/{ref}/archive", s.uiArchiveProject)
	m.HandleFunc("POST /p/{ref}/restore", s.uiRestoreProject)
}

func (s *Server) operatorOnly(w http.ResponseWriter, r *http.Request) bool {
	if actor(Scope{SessionID: strings.TrimSpace(r.Header.Get("X-Iwork-Session"))}) == "agent" {
		http.Error(w, "Only the operator archives and restores, from the panel.", http.StatusForbidden)
		return false
	}
	return true
}

// archivableHere says why a task cannot be archived from this panel, if not.
func (s *Server) archivableHere(t Task) string {
	switch {
	case !s.spawnOn():
		return "archiving from the panel is off on this server (iworkd serve --allow-spawn --iwork <path>)"
	case t.Location != nil && t.Location.ServerID != s.store.Self:
		return "it lives on " + t.Location.ServerName + "; archive it there"
	}
	return ""
}

// archiveOutput keeps what the CLI said that a person reads: each task's
// line and what it kept.
func archiveOutput(out string) string {
	var keep []string
	for _, l := range strings.Split(out, "\n") {
		if t := strings.TrimSpace(l); t != "" && !strings.HasPrefix(t, "iwork:") {
			keep = append(keep, strings.TrimRight(l, " "))
		}
	}
	return strings.Join(keep, "\n")
}

func (s *Server) uiArchivePreview(w http.ResponseWriter, r *http.Request) {
	t, err := s.store.ResolveTask(r.Context(), r.PathValue("ref"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	why := s.archivableHere(t)
	out := ""
	if why == "" {
		o, err := s.runIwork(r.Context(), "archive dry run "+t.Name, []string{"archive", "-n", t.Name})
		out = archiveOutput(o)
		if err != nil {
			why = "the dry run failed: " + lastLine(o)
		}
	}
	s.fragment(w, "archivepreview", map[string]any{"Action": "/t/" + t.ID + "/archive", "Plan": out, "Why": why, "What": "task"})
}

func (s *Server) uiArchiveTask(w http.ResponseWriter, r *http.Request) {
	if !s.operatorOnly(w, r) {
		return
	}
	t, err := s.store.ResolveTask(r.Context(), r.PathValue("ref"))
	if err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	if why := s.archivableHere(t); why != "" {
		refuse(w, r, http.StatusConflict, "Not archived: "+why+".", "/t/"+t.ID)
		return
	}
	end, err := s.doing(t.ID, "Archiving: stopping its agents and removing its worktrees", t.ProjectID, t.ID)
	if err != nil {
		refuse(w, r, http.StatusConflict, storeMessage(err), "/t/"+t.ID)
		return
	}
	defer end()
	out, err := s.runIwork(r.Context(), "archive "+t.Name, []string{"archive", t.Name})
	if err != nil {
		refuse(w, r, http.StatusBadGateway, "Archiving failed: "+lastLine(out), "/t/"+t.ID)
		return
	}
	flash(w, r, "Archived "+t.Name+". "+firstKept(out))
	back(w, r, "/t/"+t.ID)
}

// firstKept is the line saying what archiving kept on disk, if it kept any.
func firstKept(out string) string {
	if strings.Contains(out, "kept on disk") {
		return "Some worktrees hold uncommitted work and were kept; its page says which."
	}
	return "Its agents are stopped and its worktrees removed; the branches stay."
}

func (s *Server) uiRestoreTask(w http.ResponseWriter, r *http.Request) {
	if !s.operatorOnly(w, r) {
		return
	}
	t, err := s.store.ResolveTask(r.Context(), r.PathValue("ref"))
	if err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	end, err := s.doing(t.ID, "Restoring: making its worktrees again", t.ProjectID, t.ID)
	if err != nil {
		refuse(w, r, http.StatusConflict, storeMessage(err), "/t/"+t.ID)
		return
	}
	defer end()
	out, err := s.runIwork(r.Context(), "restore "+t.Name, []string{"restore", t.ID})
	if err != nil {
		refuse(w, r, http.StatusBadGateway, "Restoring failed: "+lastLine(out), "/t/"+t.ID)
		return
	}
	flash(w, r, lastLine(out))
	back(w, r, "/t/"+t.ID)
}

func (s *Server) uiArchiveProjectPreview(w http.ResponseWriter, r *http.Request) {
	p, err := s.store.ResolveProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	why, out := "", ""
	if !s.spawnOn() {
		why = "archiving from the panel is off on this server"
	} else {
		o, err := s.runIwork(r.Context(), "archive dry run "+p.Name, []string{"archive", "-n", "-p", p.Name})
		out = archiveOutput(o)
		if err != nil {
			why = "the dry run failed: " + lastLine(o)
		}
	}
	s.fragment(w, "archivepreview", map[string]any{"Action": "/p/" + p.ID + "/archive", "Plan": out, "Why": why, "What": "project"})
}

func (s *Server) uiArchiveProject(w http.ResponseWriter, r *http.Request) {
	if !s.operatorOnly(w, r) {
		return
	}
	p, err := s.store.ResolveProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	if !s.spawnOn() {
		refuse(w, r, http.StatusConflict, "Archiving from the panel is off on this server.", "/p/"+p.ID)
		return
	}
	end, err := s.doing(p.ID, "Archiving: stopping its agents and removing the worktrees of its tasks", p.ID, "")
	if err != nil {
		refuse(w, r, http.StatusConflict, storeMessage(err), "/p/"+p.ID)
		return
	}
	defer end()
	out, err := s.runIwork(r.Context(), "archive project "+p.Name, []string{"archive", "-p", p.Name})
	if err != nil {
		refuse(w, r, http.StatusBadGateway, "Archiving failed: "+lastLine(out), "/p/"+p.ID)
		return
	}
	flash(w, r, "Archived project "+p.Name+" and its tasks on this machine.")
	back(w, r, "/archived")
}

func (s *Server) uiRestoreProject(w http.ResponseWriter, r *http.Request) {
	if !s.operatorOnly(w, r) {
		return
	}
	p, err := s.store.ResolveProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	if err := s.store.ArchiveProject(r.Context(), p.ID, false); err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	flash(w, r, "Restored project "+p.Name+". Its tasks stay archived until you restore each.")
	back(w, r, "/p/"+p.ID)
}

func (s *Server) uiArchived(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	closed, err := s.store.Tasks(ctx, TaskFilter{Status: "closed"})
	if err != nil {
		fail(w, err, "archived tasks")
		return
	}
	var tasks []Task
	for _, t := range closed {
		if t.CloseReason == "archived" {
			tasks = append(tasks, t)
		}
	}
	sort.SliceStable(tasks, func(i, j int) bool { return tasks[i].ClosedAt > tasks[j].ClosedAt })
	all, _ := s.store.Projects(ctx, true)
	var projects []Project
	for _, p := range all {
		if p.ArchivedAt != "" {
			projects = append(projects, p)
		}
	}
	sort.SliceStable(projects, func(i, j int) bool { return projects[i].ArchivedAt > projects[j].ArchivedAt })
	s.render(w, r, "archived", pageData{"Title": "Archived", "Tasks": tasks, "Projects": projects, "Live": true})
}

// cleanupRow is a task the Clean up page offers to archive, and why.
type cleanupRow struct {
	Task
	LastAt string
	PRs    string
	Why    string
	Here   string
}

// cleanupCandidates are the active tasks that look finished: no open PR, all
// merged or closed (or none), no agent at work or waiting on the operator, no
// open question, and quiet for the days the settings give.
func (s *Server) cleanupCandidates(ctx context.Context) ([]cleanupRow, error) {
	set := s.store.CleanupSettings(ctx)
	tasks, err := s.store.Tasks(ctx, TaskFilter{Status: "active"})
	if err != nil {
		return nil, err
	}
	taskAt, _, _ := s.store.Activity(ctx)
	sessions, _ := s.store.LiveSessions(ctx, SessionFilter{})
	s.effective(ctx, sessions)
	busy := map[string]string{}
	for _, x := range sessions {
		if x.TaskID == "" {
			continue
		}
		switch {
		case x.State == "working":
			busy[x.TaskID] = "an agent is working"
		case x.Attn != nil && x.Attn.Needs:
			busy[x.TaskID] = "its agent waits on you"
		}
	}
	now := s.store.now()
	var out []cleanupRow
	for _, t := range tasks {
		if busy[t.ID] != "" {
			continue
		}
		if qs, _ := s.store.OpenQuestions(ctx, QuestionFilter{TaskID: t.ID}); len(qs) > 0 {
			continue
		}
		prs, _ := s.store.TaskPRs(ctx, t.ID)
		open, done := 0, 0
		for _, p := range prs {
			if p.State == "open" {
				open++
			} else {
				done++
			}
		}
		if open > 0 {
			continue
		}
		days, prText := set.NoPRDays, "no PR"
		if done > 0 {
			days, prText = set.PRDays, plural(done, "PR")+" merged or closed"
		}
		last := cmp.Or(taskAt[t.ID], t.CreatedAt)
		at, err := time.Parse(time.RFC3339, last)
		if err != nil || now.Sub(at) < time.Duration(days)*24*time.Hour {
			continue
		}
		here := ""
		if t.Location != nil && t.Location.ServerID != s.store.Self {
			here = "it lives on " + t.Location.ServerName + "; archive it there"
		}
		out = append(out, cleanupRow{Task: t, LastAt: last, PRs: prText, Why: fmt.Sprintf("quiet for %s", dur(last)), Here: here})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].ProjectName != out[j].ProjectName {
			return out[i].ProjectName < out[j].ProjectName
		}
		return out[i].LastAt < out[j].LastAt
	})
	return out, nil
}

func (s *Server) uiCleanup(w http.ResponseWriter, r *http.Request) {
	rows, err := s.cleanupCandidates(r.Context())
	if err != nil {
		fail(w, err, "clean up")
		return
	}
	s.render(w, r, "cleanup", pageData{"Title": "Clean up", "Rows": rows, "Set": s.store.CleanupSettings(r.Context()), "Off": !s.spawnOn(), "Live": false})
}

// uiCleanupArchive archives the ticked tasks, one 'iwork archive' for all.
func (s *Server) uiCleanupArchive(w http.ResponseWriter, r *http.Request) {
	if !s.operatorOnly(w, r) {
		return
	}
	_ = r.ParseForm()
	var names []string
	for _, ref := range r.Form["task"] {
		t, err := s.store.ResolveTask(r.Context(), ref)
		if err != nil || t.Status != "active" || s.archivableHere(t) != "" {
			continue
		}
		names = append(names, t.Name)
	}
	if len(names) == 0 {
		refuse(w, r, http.StatusBadRequest, "Tick the tasks to archive first.", "/cleanup")
		return
	}
	out, err := s.runIwork(r.Context(), fmt.Sprintf("archive %d tasks", len(names)), append([]string{"archive"}, names...))
	if err != nil {
		refuse(w, r, http.StatusBadGateway, "Archiving stopped: "+lastLine(out), "/cleanup")
		return
	}
	kept := strings.Count(out, "kept on disk")
	msg := fmt.Sprintf("Archived %s.", plural(len(names), "task"))
	if kept > 0 {
		msg += fmt.Sprintf(" %s kept worktrees with uncommitted work; the Archived page says which.", plural(kept, "task"))
	}
	flash(w, r, msg)
	back(w, r, "/cleanup")
}
