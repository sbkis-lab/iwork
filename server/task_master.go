package main

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// TaskMaster is a task turned into a project: the task joins it, as 'iwork
// project add' does, and its live session becomes the project's master,
// keeping its conversation. That session still runs in the task folder, whose
// marker says task: RegisterSession and the CLI's resolve_scope keep it the
// master all the same, and the folder and its window are not removed while it
// runs there.
type TaskMaster struct {
	Session   string
	ProjectID string
	Retired   []string
	// Moved is how many of the task's open todos became the project's.
	Moved int64
}

// masterCandidates are those of the task's live sessions that could become
// its project's master.
func masterCandidates(live []Session, taskID string) (ok []Session) {
	for _, x := range live {
		if masterable(x, taskID) == nil {
			ok = append(ok, x)
		}
	}
	return ok
}

// TaskMasterCandidate is the session of the task that would become its
// project's master: the one named, else the task's one live Claude Code session.
func (s *Store) TaskMasterCandidate(ctx context.Context, taskID, sessionID string) (Task, Session, error) {
	t, err := s.openTask(ctx, taskID)
	if err != nil {
		return t, Session{}, err
	}
	live, err := s.LiveSessions(ctx, SessionFilter{TaskID: t.ID})
	if err != nil {
		return t, Session{}, err
	}
	ok := masterCandidates(live, t.ID)
	if sessionID != "" {
		for _, x := range live {
			if x.ID == sessionID {
				return t, x, masterable(x, t.ID)
			}
		}
		return t, Session{}, invalidf("session %s is not running in task %q", sessionID, t.Name)
	}
	switch {
	case len(ok) == 1:
		return t, ok[0], nil
	case len(ok) > 1:
		var ids []string
		for _, x := range ok {
			ids = append(ids, x.ID)
		}
		return t, Session{}, invalidf("task %q has %d live Claude Code sessions; name the one to make the master (%s)", t.Name, len(ok), strings.Join(ids, ", "))
	case len(live) > 0:
		return t, Session{}, invalidf("task %q has no live Claude Code session; only one can be a project's master", t.Name)
	}
	return t, Session{}, invalidf("task %q has no live session to make the master", t.Name)
}

// TaskToMaster makes the task's session (see TaskMasterCandidate) the master
// of the project the task is in, retiring a live one. The task's open todos
// become the project's, for the master to queue as tasks; everything else it
// recorded stays the task's.
func (s *Store) TaskToMaster(ctx context.Context, taskID, sessionID string) (TaskMaster, error) {
	t, x, err := s.TaskMasterCandidate(ctx, taskID, sessionID)
	if err != nil {
		return TaskMaster{}, err
	}
	if t.ProjectID == "" {
		return TaskMaster{}, invalidf("task %q is in no project; attach it to one first", t.Name)
	}
	retired, moved, err := s.promoteMaster(ctx, t.ProjectID, x.ID, t.ID)
	return TaskMaster{Session: x.ID, ProjectID: t.ProjectID, Retired: retired, Moved: moved}, err
}

// PromotedMaster is the live master that was promoted from the task, which
// runs in the task's folder and tmux window.
func (s *Store) PromotedMaster(ctx context.Context, t Task) (Session, bool) {
	if t.ProjectID == "" {
		return Session{}, false
	}
	m, ok := s.LiveMaster(ctx, t.ProjectID, "")
	return m, ok && m.PromotedFrom == t.ID
}

// MasterTask is the task the project's newest master was promoted from, if it
// was: that master belongs in the task's window, crashed or not.
func (s *Store) MasterTask(ctx context.Context, projectID string) string {
	var name string
	// The newest master decides: a master started in the workspace after a
	// promoted one is the one resurrect has to bring back.
	_ = s.db.QueryRowContext(ctx, `SELECT coalesce(t.name, '') FROM sessions x LEFT JOIN tasks t ON t.id = x.promoted_from
		WHERE x.project_id = ? AND x.role = 'master' AND x.task_id IS NULL ORDER BY x.started_at DESC LIMIT 1`, projectID).Scan(&name)
	return name
}

// apiTaskToMaster is the server's part of 'iwork project from-task', which
// attaches the task first. check=1 only says which session it would take,
// so the CLI is refused before it changes anything. It answers the session,
// the project, the todos moved, the sessions retired, and why the session
// could not be told, tab-separated.
func (s *Server) apiTaskToMaster(w http.ResponseWriter, r *http.Request) {
	if actor(Scope{SessionID: strings.TrimSpace(r.Header.Get("X-Iwork-Session"))}) == "agent" {
		writeText(w, http.StatusForbidden, "only the operator turns a task into a project")
		return
	}
	t, ok := s.taskRef(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if r.FormValue("check") == "1" {
		_, x, err := s.store.TaskMasterCandidate(ctx, t.ID, strings.TrimSpace(r.FormValue("session")))
		if err != nil {
			fail(w, err, "task '"+t.Name+"'")
			return
		}
		writeText(w, http.StatusOK, x.ID+"\n")
		return
	}
	m, err := s.store.TaskToMaster(ctx, t.ID, strings.TrimSpace(r.FormValue("session")))
	if err != nil {
		fail(w, err, "task '"+t.Name+"'")
		return
	}
	p, err := s.store.Project(ctx, m.ProjectID)
	untold := ""
	if err != nil {
		untold = err.Error()
	} else {
		untold = s.tellMaster(ctx, p, m.Session, fmt.Sprintf("The operator has turned task '%s' into project '%s'. This session was the task's agent and is now the project's master; what follows replaces what it was told as the task's agent. "+
			"The task's open todos are now the project's, for you to queue as tasks. Before you start other work, write a handoff for the task with 'iwork handoff --task -f <file>' (where its branch stands, what is left, what its next agent needs to know) so a fresh agent can take the branch over. "+
			"From the task folder, iwork now acts for the project; 'iwork context' shows it as it stands.", t.Name, p.Name))
	}
	writeText(w, http.StatusOK, strings.Join([]string{m.Session, p.Name, strconv.FormatInt(m.Moved, 10), strings.Join(m.Retired, ","), oneline(untold)}, "\t")+"\n")
}

// apiTaskMaster answers the live master promoted from the task, if there is
// one: "live", its session, its project, its machine.
func (s *Server) apiTaskMaster(w http.ResponseWriter, r *http.Request) {
	t, ok := s.taskRef(w, r)
	if !ok {
		return
	}
	text := ""
	if m, ok := s.store.PromotedMaster(r.Context(), t); ok {
		text = strings.Join([]string{"live", m.ID, m.ProjectName, m.ServerName}, "\t") + "\n"
	}
	writeText(w, http.StatusOK, text)
}

// uiTaskToProject is the task page's "Turn into a project": it runs
// 'iwork project from-task' on this machine, which holds the task's folder.
func (s *Server) uiTaskToProject(w http.ResponseWriter, r *http.Request) {
	if actor(Scope{SessionID: strings.TrimSpace(r.Header.Get("X-Iwork-Session"))}) == "agent" {
		http.Error(w, "Only the operator turns a task into a project.", http.StatusForbidden)
		return
	}
	ctx := r.Context()
	t, err := s.store.ResolveTask(ctx, r.PathValue("ref"))
	if err != nil {
		refuse(w, r, http.StatusNotFound, "No such task.", "/")
		return
	}
	here := "/t/" + t.ID
	switch {
	case !s.spawnOn():
		refuse(w, r, http.StatusConflict, "Changing tasks from the panel is off on this server (iworkd serve --allow-spawn --iwork <path>).", here)
		return
	case !s.store.TaskHere(ctx, t.ID):
		refuse(w, r, http.StatusConflict, "The task's folder is on another machine; run iwork project from-task "+t.Name+" there.", here)
		return
	}
	args := []string{"project", "from-task", t.Name}
	project, name := strings.TrimSpace(r.FormValue("project")), strings.TrimSpace(r.FormValue("name"))
	switch {
	case t.ProjectID != "":
	case name != "" && project != "":
		refuse(w, r, http.StatusBadRequest, "Pick a project or name a new one, not both.", here)
		return
	case name != "" && ValidName(name):
		args = append(args, "--name", name)
	case project != "" && ValidName(project):
		args = append(args, "-p", project)
	case name != "" || project != "":
		refuse(w, r, http.StatusBadRequest, "Not a project name.", here)
		return
	default:
		refuse(w, r, http.StatusBadRequest, "The task is in no project: pick one, or name a new one.", here)
		return
	}
	if id := strings.TrimSpace(r.FormValue("session")); id != "" {
		args = append(args, "--session", id)
	}
	end, err := s.doing(t.ID, "Turning it into a project", t.ProjectID, t.ID)
	if err != nil {
		refuse(w, r, http.StatusConflict, storeMessage(err), here)
		return
	}
	out, err := s.runIwork(ctx, "turn "+t.Name+" into a project", args)
	end()
	if err != nil {
		refuse(w, r, http.StatusConflict, "Not turned into a project: "+lastLine(out), here)
		return
	}
	flash(w, r, lastLine(out))
	if t, err = s.store.Task(ctx, t.ID); err == nil && t.ProjectID != "" {
		here = "/p/" + t.ProjectID
	}
	back(w, r, here)
}
