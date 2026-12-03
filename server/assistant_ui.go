package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// convBlock is a run of transcript items, or one proposal card where it was
// made in the conversation.
type convBlock struct {
	Items  []TranscriptItem
	Action *actionView
}

type actionView struct {
	AssistantAction
	Title    string
	Repos    string
	Command  string
	CanStart bool
	TaskURL  string
}

type assistantView struct {
	On      bool
	Models  []modelChoice
	Threads []AssistantThread
	Thread  *AssistantThread
	Blocks  []convBlock
	Turn    TurnView
	Error   string
	Spawn   bool
}

const assistantItems = 160

func (s *Server) assistantView(ctx context.Context, threadID string) assistantView {
	a := s.assistant
	v := assistantView{On: a.on(), Models: a.cfg.models(), Spawn: s.config.AllowSpawn && s.config.IworkBin != ""}
	v.Threads, _ = s.store.Threads(ctx, 12)
	if threadID == "" {
		return v
	}
	th, err := s.store.Thread(ctx, threadID)
	if err != nil {
		return v
	}
	v.Thread = &th
	v.Turn, v.Error = a.view(th.ID)
	var items []TranscriptItem
	if th.ClaudeSessionID != "" {
		items, _, _ = s.harness("claude").Page(a.transcriptPath(ctx, th.ClaudeSessionID), 0, assistantItems)
	}
	if v.Turn.Running && v.Turn.Prompt != "" && !endsWithPrompt(items, v.Turn.Prompt) {
		items = append(items, TranscriptItem{Kind: "user", Text: v.Turn.Prompt, At: v.Turn.Started})
	}
	acts, _ := s.store.Actions(ctx, th.ID)
	views := make([]*actionView, 0, len(acts))
	for _, act := range acts {
		views = append(views, s.actionView(act, v.Spawn))
	}
	v.Blocks = interleave(items, views)
	return v
}

// endsWithPrompt is whether the transcript already shows the prompt the
// running turn was given.
func endsWithPrompt(items []TranscriptItem, prompt string) bool {
	for i := len(items) - 1; i >= 0; i-- {
		if items[i].Kind == "user" {
			return strings.TrimSpace(items[i].Text) == strings.TrimSpace(prompt)
		}
	}
	return false
}

func parseAt(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// interleave puts each card after the last item said before it was made.
func interleave(items []TranscriptItem, acts []*actionView) []convBlock {
	var out []convBlock
	var run []TranscriptItem
	flush := func() {
		if len(run) > 0 {
			out = append(out, convBlock{Items: run})
			run = nil
		}
	}
	next := 0
	for _, it := range items {
		at := parseAt(it.At)
		for next < len(acts) && !at.IsZero() && parseAt(acts[next].CreatedAt).Before(at) {
			flush()
			out = append(out, convBlock{Action: acts[next]})
			next++
		}
		run = append(run, it)
	}
	flush()
	for ; next < len(acts); next++ {
		out = append(out, convBlock{Action: acts[next]})
	}
	return out
}

func (s *Server) actionView(a AssistantAction, spawn bool) *actionView {
	v := &actionView{AssistantAction: a}
	open := a.State == "pending" || a.State == "failed"
	switch {
	case a.Task != nil:
		v.Title = a.Task.Branch
		v.Repos = strings.Join(a.Task.Repos, " ")
		v.Command = a.Task.request().command()
		v.CanStart = open && spawn
		if a.State == "started" {
			v.TaskURL = "/t/" + strings.ReplaceAll(a.Task.Branch, "/", "-")
		}
	case a.Project != nil:
		v.Title = a.Project.Name
		v.CanStart = open
	}
	return v
}

func (s *Server) uiAssistantSend(w http.ResponseWriter, r *http.Request) {
	th, err := s.assistant.Send(r.Context(), r.FormValue("thread"), r.FormValue("prompt"), r.FormValue("model"))
	if err != nil {
		flash(w, r, storeMessage(err))
	}
	if fetched(r) {
		if err != nil && th.ID == "" {
			http.Error(w, storeMessage(err), http.StatusBadRequest)
			return
		}
		writeText(w, http.StatusOK, th.ID)
		return
	}
	to := "/#assistant"
	if th.ID != "" {
		to = "/?a=" + th.ID + "#assistant"
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// uiAssistantConv is the conversation alone, which the page polls while a
// turn runs.
func (s *Server) uiAssistantConv(w http.ResponseWriter, r *http.Request) {
	v := s.assistantView(r.Context(), r.PathValue("id"))
	if v.Thread == nil {
		http.Error(w, "no such conversation", http.StatusNotFound)
		return
	}
	var b bytes.Buffer
	if err := pages["overview"].ExecuteTemplate(&b, "assistantpoll", v); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = b.WriteTo(w)
}

func (s *Server) uiAssistantStop(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.assistant.Stop(id) {
		flash(w, r, "Nothing was running in that conversation.")
	}
	if fetched(r) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, "/?a="+id+"#assistant", http.StatusSeeOther)
}

func (s *Server) uiAssistantAction(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		s.uiError(w, r, 404, "No such proposal.")
		return
	}
	a, err := s.store.Action(ctx, id)
	if err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	switch r.PathValue("action") {
	case "start":
		err = s.startAction(ctx, a)
	case "discard":
		err = s.store.DecideAction(ctx, id, "discarded", "")
	default:
		s.uiError(w, r, 404, "No such action.")
		return
	}
	if err != nil {
		flash(w, r, storeMessage(err))
	}
	if fetched(r) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/?a=%s#act-%d", a.ThreadID, a.ID), http.StatusSeeOther)
}

const actionResultMax = 4000

func clipResult(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > actionResultMax {
		return "…" + s[len(s)-actionResultMax:]
	}
	return s
}

// startAction does what the proposal says, exactly as the panel's own forms
// would: New task for a task, a new project for a project.
func (s *Server) startAction(ctx context.Context, a AssistantAction) error {
	as := s.assistant
	as.mu.Lock()
	if as.starting[a.ID] {
		as.mu.Unlock()
		return conflictf("it is being started already")
	}
	as.starting[a.ID] = true
	as.mu.Unlock()
	defer func() {
		as.mu.Lock()
		delete(as.starting, a.ID)
		as.mu.Unlock()
	}()
	// Read again: another Start may have finished since the caller loaded it.
	if cur, err := s.store.Action(ctx, a.ID); err == nil {
		a = cur
	}
	if a.State != "pending" && a.State != "failed" {
		return conflictf("this proposal was already %s", a.State)
	}
	switch {
	case a.Task != nil:
		if !s.config.AllowSpawn || s.config.IworkBin == "" {
			return invalidf("starting tasks is off on this server; run the command on the card")
		}
		req := a.Task.request()
		if req.Project != "" {
			if p, err := s.store.ResolveProject(ctx, req.Project); err == nil {
				req.Project = p.Name
			}
		}
		out, err := s.Spawn(ctx, req)
		if err != nil {
			_ = s.store.DecideAction(ctx, a.ID, "failed", clipResult(err.Error()+"\n"+out))
			return err
		}
		return s.store.DecideAction(ctx, a.ID, "started", clipResult(out))
	case a.Project != nil:
		p, err := s.store.CreateProject(ctx, a.Project.Name, "")
		if err != nil {
			_ = s.store.DecideAction(ctx, a.ID, "failed", err.Error())
			return err
		}
		if a.Project.Goal != "" {
			if _, err := s.store.PutDoc(ctx, Scope{ProjectID: p.ID}, "PROJECT.md", "", []byte("# "+p.Name+"\n\n"+a.Project.Goal+"\n")); err != nil {
				return err
			}
		}
		return s.store.DecideAction(ctx, a.ID, "started", "Created project "+p.Name+".")
	}
	return invalidf("this proposal cannot be started")
}

// proposeAction is 'iwork propose': the assistant's proposal, stored for the
// operator to start or discard.
func (s *Server) proposeAction(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	thread := strings.TrimSpace(r.FormValue("thread"))
	if thread == "" {
		writeText(w, http.StatusBadRequest, "only the assistant on the panel's Now page proposes work; to start a task yourself, run 'iwork <branch> -r <repos>'")
		return
	}
	a := AssistantAction{Kind: r.FormValue("kind")}
	switch a.Kind {
	case "task":
		repos := append(strings.Fields(r.FormValue("repos")), r.Form["repo"]...)
		a.Task = &ProposedTask{Branch: strings.TrimSpace(r.FormValue("branch")), Repos: repos, Project: strings.TrimSpace(r.FormValue("project")),
			From: strings.TrimSpace(r.FormValue("from")), Message: r.FormValue("message"), Brief: strings.ReplaceAll(r.FormValue("brief"), "\r\n", "\n")}
		if a.Task.Project != "" {
			if p, err := s.store.ResolveProject(ctx, a.Task.Project); err == nil {
				a.Task.Project = p.Name
			}
		}
	case "project":
		a.Project = &ProposedProject{Name: strings.TrimSpace(r.FormValue("name")), Goal: r.FormValue("goal")}
	}
	a, err := s.store.AddAction(ctx, thread, a)
	if err != nil {
		fail(w, err, "proposal")
		return
	}
	if wantsJSON(r) {
		writeJSON(w, a)
		return
	}
	what := "task " + a.Task.title()
	if a.Project != nil {
		what = "project " + a.Project.Name
	}
	writeText(w, http.StatusCreated, fmt.Sprintf("Proposed %s (#%d). It is a card under your answer on the panel; nothing starts until the operator presses Start.", what, a.ID))
}

func (p *ProposedTask) title() string {
	if p == nil {
		return ""
	}
	s := p.Branch + " in " + strings.Join(p.Repos, " ")
	if p.Project != "" {
		s += " (project " + p.Project + ")"
	}
	return s
}
