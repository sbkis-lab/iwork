package main

import (
	"fmt"
	"net/http"
	"strings"
)

// What this server can do beyond its API version, in X-Iwork-Features: an
// older server ignores form fields it does not know, so the CLI asks before
// sending a todo a kind or a gate it would silently drop.
const serverFeatures = "todo-kinds,todo-gates,prs,todo-set-gate,todo-take,todo-list,session-tail,pr-review,doc-list-all,turn-attention,briefs,task-templates,sticky-master,look,held,consult,plans,plan-templates,plan-parts,plan-artifacts,task-master"

// actor is who a write is attributed to: an agent when a session sent it, else
// the operator (the panel or a terminal).
func actor(sc Scope) string {
	if sc.SessionID != "" {
		return "agent"
	}
	return "operator"
}

func prLine(p PullRequest) string {
	line := fmt.Sprintf("%s  %s", p.Ref(), p.Summary())
	if p.Title != "" {
		line += "  " + p.Title
	}
	var notes []string
	if p.TaskName != "" {
		notes = append(notes, "task "+p.TaskName)
	}
	if p.LinkedBy != "" {
		notes = append(notes, "linked by "+p.LinkedBy)
	}
	if len(notes) > 0 {
		line += "  (" + strings.Join(notes, ", ") + ")"
	}
	return line
}

// reviewLine is a PR waiting for login's review: where, what, by whom, since
// when it asks, how its checks stand, and its address.
func reviewLine(p PullRequest, login string) string {
	checks := "no checks"
	switch p.Checks {
	case "success":
		checks = "checks pass"
	case "failure":
		checks = "checks failing"
	case "pending":
		checks = "checks running"
	}
	return fmt.Sprintf("%s  %s  by %s  requested %s  %s  %s", p.Ref(), p.Title, p.Author, localStamp(p.RequestedAt(login)), checks, prURL(p))
}

// listReviewRequests is the PRs waiting for the review of the GitHub account
// this machine's gh runs as, the one asked longest ago first.
func (s *Server) listReviewRequests(w http.ResponseWriter, r *http.Request) {
	login := s.store.GHAccount(r.Context())
	if login == "" {
		writeText(w, http.StatusConflict, "this server does not know which GitHub account it syncs as yet: the PR sync is off or has not run (see 'iwork pr sync')")
		return
	}
	prs, err := s.store.ReviewRequests(r.Context(), login)
	if err != nil {
		fail(w, err, "pull requests")
		return
	}
	if wantsJSON(r) {
		if prs == nil {
			prs = []PullRequest{}
		}
		writeJSON(w, map[string]any{"api_version": apiVersion, "account": login, "prs": prs})
		return
	}
	var b strings.Builder
	for _, p := range prs {
		b.WriteString(reviewLine(p, login) + "\n")
	}
	writeText(w, http.StatusOK, b.String())
}

// listPRs is every PR the syncs have seen, or with a task or project, the
// ones linked to it; with review=1, those waiting for this machine's account.
func (s *Server) listPRs(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("review") == "1" {
		s.listReviewRequests(w, r)
		return
	}
	sc, _, _, ok := s.scope(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	f := PRFilter{State: q.Get("state")}
	switch {
	case sc.TaskID != "" && (q.Get("only_task") == "1" || sc.ProjectID == ""):
		f.TaskID = sc.TaskID
	case sc.ProjectID != "":
		f.ProjectID = sc.ProjectID
	}
	prs, err := s.store.PRs(r.Context(), f)
	if err != nil {
		fail(w, err, "pull requests")
		return
	}
	if wantsJSON(r) {
		if prs == nil {
			prs = []PullRequest{}
		}
		writeJSON(w, map[string]any{"api_version": apiVersion, "prs": prs, "sync": s.store.PRSyncStatus()})
		return
	}
	var b strings.Builder
	for _, p := range prs {
		b.WriteString(prLine(p) + "\n")
	}
	writeText(w, http.StatusOK, b.String())
}

// prTask is the task a link names: task=, which the CLI always sends.
func (s *Server) prTask(w http.ResponseWriter, r *http.Request) (Scope, *Task, PRRef, bool) {
	sc, _, task, ok := s.scope(w, r)
	if !ok {
		return sc, nil, PRRef{}, false
	}
	if task == nil {
		writeText(w, http.StatusBadRequest, "a pull request is linked to a task; name one with task=")
		return sc, nil, PRRef{}, false
	}
	ref, err := s.store.ResolvePRRef(r.Context(), r.FormValue("pr"), r.FormValue("repo"))
	if err != nil {
		fail(w, err, "pull request")
		return sc, nil, PRRef{}, false
	}
	return sc, task, ref, true
}

func (s *Server) linkPR(w http.ResponseWriter, r *http.Request) {
	sc, task, ref, ok := s.prTask(w, r)
	if !ok {
		return
	}
	by := actor(sc)
	if v := r.FormValue("by"); v == "agent" || v == "operator" {
		by = v
	}
	added, err := s.store.LinkPR(r.Context(), task.ID, ref, by)
	if err != nil {
		fail(w, err, "task")
		return
	}
	status := http.StatusOK
	if added {
		status = http.StatusCreated
	}
	pr, err := s.store.PR(r.Context(), ref)
	if wantsJSON(r) {
		writeJSON(w, map[string]any{"api_version": apiVersion, "pr": pr, "linked": added, "synced": err == nil})
		return
	}
	writeText(w, status, prLine(pr))
}

func (s *Server) unlinkPR(w http.ResponseWriter, r *http.Request) {
	_, task, ref, ok := s.prTask(w, r)
	if !ok {
		return
	}
	if err := s.store.UnlinkPR(r.Context(), task.ID, ref); err != nil {
		fail(w, err, ref.String()+" on task '"+task.Name+"'")
		return
	}
	writeText(w, http.StatusOK, ref.String())
}

func (s *Server) prSyncStatus(w http.ResponseWriter, r *http.Request) {
	st := s.store.PRSyncStatus()
	if wantsJSON(r) {
		writeJSON(w, map[string]any{"api_version": apiVersion, "sync": st})
		return
	}
	writeText(w, http.StatusOK, prSyncText(st))
}

func prSyncText(st PRSyncStatus) string {
	var b strings.Builder
	if st.On {
		fmt.Fprintf(&b, "on, as %s, every %s, PRs of the last %d days\n", unknownIfEmpty(st.Account), st.Interval, st.Days)
	} else {
		fmt.Fprintf(&b, "off: %s\n", st.Reason)
	}
	if st.LastSuccess != "" {
		fmt.Fprintf(&b, "last synced %s\n", localStamp(st.LastSuccess))
	}
	if st.LastError != "" {
		fmt.Fprintf(&b, "last error %s: %s\n", localStamp(st.LastErrorAt), st.LastError)
	}
	return b.String()
}

func unknownIfEmpty(s string) string {
	if s == "" {
		return "(account not known yet)"
	}
	return s
}
