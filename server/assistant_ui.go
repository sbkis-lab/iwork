package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// convBlock is a run of the conversation, or one proposal card where it was
// made in the conversation.
type convBlock struct {
	Parts  []convPart
	Action *actionView
}

// convPart is one message, or the tool calls between two messages folded
// into one line.
type convPart struct {
	Item    *TranscriptItem
	Calls   []TranscriptItem
	Looked  int
	Refused int
}

type actionView struct {
	AssistantAction
	Title    string
	Repos    string
	Command  string
	CanStart bool
	TaskURL  string
	// The tray's dropdowns, and what they read when nothing was chosen.
	ModelOpts    []opt
	EffortOpts   []opt
	TemplateOpts []opt
	ModelName    string
	EffortName   string
	TemplateName string
}

// opt is one choice of a select.
type opt struct {
	Value, Label string
	On           bool
}

// modelOpts are the models a task's agent can be given, plus what is chosen
// now if it is none of them (a codex model), and a first choice that leaves it
// to iwork's config.
func modelOpts(current, blank string) []opt {
	out := []opt{{"", blank, current == ""}}
	known := current == ""
	for _, m := range assistantModels {
		out = append(out, opt{m.ID, m.Label, m.ID == current})
		known = known || m.ID == current
	}
	if !known {
		out = append(out, opt{current, current, true})
	}
	return out
}

func agentOpts(current, blank string) []opt {
	out := []opt{{"", blank, current == ""}}
	for _, a := range taskAgents {
		out = append(out, opt{a, a, a == current})
	}
	return out
}

func effortOpts(current, blank string) []opt {
	out := []opt{{"", blank, current == ""}}
	for _, e := range taskEfforts {
		out = append(out, opt{e, e, e == current})
	}
	return out
}

func modelLabel(id, blank string) string {
	return optLabel(modelOpts(id, blank), blank)
}

func optLabel(opts []opt, blank string) string {
	for _, o := range opts {
		if o.On {
			return o.Label
		}
	}
	return blank
}

// templateOpts are the task templates to choose from, with a first choice
// that leaves it to the default when blank is not empty; one chosen that no
// longer exists is kept, so nothing is changed behind the operator's back.
func templateOpts(ts []TaskTemplate, current, blank string) []opt {
	var out []opt
	if blank != "" {
		out = append(out, opt{"", blank, current == ""})
	}
	known := current == ""
	for _, t := range ts {
		out = append(out, opt{t.Slug, t.Name, t.Slug == current})
		known = known || t.Slug == current
	}
	if !known {
		out = append(out, opt{current, current, true})
	}
	return out
}

// assistantView is one conversation as the drawer shows it.
type assistantView struct {
	Thread *AssistantThread
	Blocks []convBlock
	// Tray is the proposals still to be decided, which sit above the box
	// whatever the conversation has said since.
	Tray  []*actionView
	Turn  TurnView
	Error string
}

const assistantItems = 160

func (s *Server) spawnOn() bool { return s.config.AllowSpawn && s.config.IworkBin != "" }

func (s *Server) assistantView(ctx context.Context, threadID string) assistantView {
	a := s.assistant
	var v assistantView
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
	templates, _ := s.store.TaskTemplates(ctx)
	views := make([]*actionView, 0, len(acts))
	for _, act := range acts {
		av := s.actionView(act, s.spawnOn(), templates)
		views = append(views, av)
		if act.State == "pending" || act.State == "failed" {
			v.Tray = append(v.Tray, av)
		}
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

// interleave puts each proposal's marker after the last item said before it
// was made.
func interleave(items []TranscriptItem, acts []*actionView) []convBlock {
	var out []convBlock
	var run []TranscriptItem
	flush := func() {
		if len(run) > 0 {
			out = append(out, convBlock{Parts: fold(run)})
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

// fold turns the tool calls and results between two messages into one part,
// so the answer is what the eye lands on.
func fold(items []TranscriptItem) []convPart {
	var out []convPart
	var calls *convPart
	flush := func() {
		if calls == nil {
			return
		}
		if calls.Looked == 0 {
			calls.Looked = len(calls.Calls)
		}
		out = append(out, *calls)
		calls = nil
	}
	for i := range items {
		it := items[i]
		if it.Kind != "tool" && it.Kind != "result" {
			flush()
			out = append(out, convPart{Item: &items[i]})
			continue
		}
		if calls == nil {
			calls = &convPart{}
		}
		calls.Calls = append(calls.Calls, it)
		switch {
		case it.Kind == "tool":
			calls.Looked++
		case it.Err && strings.HasPrefix(it.Text, "Refused:"):
			calls.Refused++
		}
	}
	flush()
	return out
}

// Summary is the line a folded run of calls shows.
func (p convPart) Summary() string {
	return "Looked at " + plural(p.Looked, "thing")
}

func (s *Server) actionView(a AssistantAction, spawn bool, templates []TaskTemplate) *actionView {
	v := &actionView{AssistantAction: a}
	open := a.State == "pending" || a.State == "failed"
	switch {
	case a.Task != nil:
		v.Title = a.Task.Branch
		v.Repos = strings.Join(a.Task.Repos, " ")
		v.Command = a.Task.request().command()
		v.CanStart = open && spawn
		v.ModelOpts, v.EffortOpts = modelOpts(a.Task.Model, "default"), effortOpts(a.Task.Effort, "default")
		v.ModelName, v.EffortName = modelLabel(a.Task.Model, "default model"), cmp.Or(a.Task.Effort, "default effort")
		v.TemplateOpts = templateOpts(templates, a.Task.Template, "default template")
		v.TemplateName = optLabel(v.TemplateOpts, "default template")
		if a.State == "started" {
			v.TaskURL = "/t/" + strings.ReplaceAll(a.Task.Branch, "/", "-")
		}
	case a.Project != nil:
		v.Title = a.Project.Name
		v.CanStart = open
	}
	return v
}

// uiAssistantSend starts a turn. The drawer fetches it and gets the
// conversation's id back; a plain form post lands on Now with nothing open,
// since no conversation is kept in the URL.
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
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) renderAssistant(w http.ResponseWriter, name string, data any) {
	var b bytes.Buffer
	if err := pages["overview"].ExecuteTemplate(&b, name, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = b.WriteTo(w)
}

// uiAssistantConv is one conversation as the drawer shows it, read from the
// session's transcript.
func (s *Server) uiAssistantConv(w http.ResponseWriter, r *http.Request) {
	v := s.assistantView(r.Context(), r.PathValue("id"))
	if v.Thread == nil {
		http.Error(w, "no such conversation", http.StatusNotFound)
		return
	}
	s.renderAssistant(w, "assistantconv", v)
}

const assistantThreadsShown = 20

// uiAssistantThreads is the drawer's History: this machine's recent
// conversations.
func (s *Server) uiAssistantThreads(w http.ResponseWriter, r *http.Request) {
	ths, _ := s.store.Threads(r.Context(), assistantThreadsShown)
	s.renderAssistant(w, "assistantthreads", ths)
}

type streamState struct {
	Live   string `json:"live"`
	Doing  string `json:"doing"`
	Blocks int    `json:"blocks"`
}

type streamDone struct {
	Error string `json:"error,omitempty"`
}

func sseEvent(w http.ResponseWriter, f http.Flusher, name string, v any) {
	b, _ := json.Marshal(v)
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, b)
	f.Flush()
}

// uiAssistantStream follows a running turn: a snapshot of what it has said
// so far, then the text as it arrives (delta), the end of a text block
// (block), the tool it is in (doing), and done when it ends, after which
// the finished conversation is read from the transcript. A client that
// reconnects gets a new snapshot, so it resumes where the turn is. A turn
// that is not running answers done at once.
func (s *Server) uiAssistantStream(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.Thread(r.Context(), id); err != nil {
		http.Error(w, "no such conversation", http.StatusNotFound)
		return
	}
	f, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	fmt.Fprint(w, "retry: 3000\n\n")
	f.Flush()
	t := s.assistant.current(id)
	if t == nil {
		sseEvent(w, f, "done", streamDone{Error: s.assistant.lastError(id)})
		return
	}
	tick := time.NewTicker(20 * time.Second)
	defer tick.Stop()
	var sent *streamState
	// emit tells what changed since the last call; deltas coalesce, and a
	// block that ended between two calls only costs the text it held, which
	// the transcript has.
	emit := func() <-chan struct{} {
		v, wake := t.state()
		cur := streamState{Live: v.Live, Doing: v.Doing, Blocks: v.Blocks}
		switch {
		case sent == nil:
			sseEvent(w, f, "snapshot", cur)
		default:
			live := 0
			if cur.Blocks != sent.Blocks {
				sseEvent(w, f, "block", map[string]int{"blocks": cur.Blocks})
			} else {
				live = len(sent.Live)
			}
			if len(cur.Live) > live {
				sseEvent(w, f, "delta", map[string]string{"text": cur.Live[live:]})
			}
			if cur.Doing != sent.Doing {
				sseEvent(w, f, "doing", map[string]string{"text": cur.Doing})
			}
		}
		sent = &cur
		return wake
	}
	for {
		wake := emit()
		select {
		case <-r.Context().Done():
			return
		case <-s.streams.Done():
			return
		case <-t.done:
			emit()
			sseEvent(w, f, "done", streamDone{Error: s.assistant.lastError(id)})
			return
		case <-wake:
		case <-tick.C:
			fmt.Fprint(w, ": keepalive\n\n")
			f.Flush()
		}
	}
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
	http.Redirect(w, r, "/", http.StatusSeeOther)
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
		if err = s.chooseModel(ctx, a, r); err == nil {
			err = s.startAction(ctx, a)
		}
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
		// The drawer reads the conversation again, which has the proposal as it is now.
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// chooseModel records the template, model and effort the tray's dropdowns
// showed when Start was pressed, checked as a spawn is, so Start runs exactly
// what was on screen.
func (s *Server) chooseModel(ctx context.Context, a AssistantAction, r *http.Request) error {
	_ = r.ParseForm()
	if a.Task == nil || !(r.Form.Has("model") || r.Form.Has("effort") || r.Form.Has("template")) {
		return nil
	}
	t := *a.Task
	if r.Form.Has("model") {
		t.Model = r.FormValue("model")
	}
	if r.Form.Has("effort") {
		t.Effort = r.FormValue("effort")
	}
	if r.Form.Has("template") {
		t.Template = r.FormValue("template")
	}
	if err := t.request().validate(); err != nil {
		return invalidf("%v", err)
	}
	if t.Model == a.Task.Model && t.Effort == a.Task.Effort && t.Template == a.Task.Template {
		return nil
	}
	return s.store.SetActionChoice(ctx, a.ID, t.Template, t.Model, t.Effort)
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
		req.By = "assistant"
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
			From: strings.TrimSpace(r.FormValue("from")), Message: r.FormValue("message"), Brief: strings.ReplaceAll(r.FormValue("brief"), "\r\n", "\n"),
			Agent: strings.TrimSpace(r.FormValue("agent")), Model: strings.TrimSpace(r.FormValue("model")), Effort: strings.TrimSpace(r.FormValue("effort")),
			Why: r.FormValue("why"), Template: strings.TrimSpace(r.FormValue("template"))}
	case "project":
		a.Project = &ProposedProject{Name: strings.TrimSpace(r.FormValue("name")), Goal: r.FormValue("goal")}
	}
	a, err := s.propose(ctx, thread, a)
	if err != nil {
		fail(w, err, "proposal")
		return
	}
	if wantsJSON(r) {
		writeJSON(w, a)
		return
	}
	writeText(w, http.StatusCreated, a.confirmation())
}

// propose stores the assistant's proposal for the operator to start or
// discard; a project is named as it is spelled on this server.
func (s *Server) propose(ctx context.Context, thread string, a AssistantAction) (AssistantAction, error) {
	if a.Task != nil && a.Task.Project != "" {
		if p, err := s.store.ResolveProject(ctx, a.Task.Project); err == nil {
			a.Task.Project = p.Name
		}
	}
	return s.store.AddAction(ctx, thread, a)
}

func (a AssistantAction) confirmation() string {
	what := "task " + a.Task.title()
	if a.Project != nil {
		what = "project " + a.Project.Name
	}
	return fmt.Sprintf("Proposed %s (#%d). It is in the tray above the box on the panel; nothing starts until the operator presses Start.", what, a.ID)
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
