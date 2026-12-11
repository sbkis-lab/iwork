package main

import (
	"context"
	"sort"
	"strings"
	"time"
)

// inboxItem is one row of Now's inbox: an agent waiting, questions left by a
// session that ended, a PR needing attention, a ready follow-up, a tool that needs the operator, a proposal of
// the assistant, or the one line that holds every open decide todo.
type inboxItem struct {
	Kind string // agent, asked, held, master, pr, ready, tool, proposal or decide
	Chip string
	Tone string // wait, bad, ready or decide
	// Since is when it started waiting; the inbox puts the newest first.
	Since   string
	Summary string
	Agent   agentRow
	// Answer is the form that answers the agent's open questions, if it has any.
	Answer *QForm
	Asked  askedRow
	PR     prAttention
	// Row is the PR as a row of the inbox.
	Row    prRow
	Todo   Todo
	Tool   ToolStatus
	Prop   proposalRow
	Master masterless
	Held   heldRow
	// Spawn says the master's Start button works on this server.
	Spawn    bool
	Decide   []Todo
	Oldest   string
	Today    int
	pinned   bool
	question bool
}

// askedRow is the open questions a session that is no longer running left.
type askedRow struct {
	SessionID, TaskID, TaskName, ProjectID, ProjectName string
	Questions                                           []QuestionItem
}

// heldRow is an agent that asks something in its terminal, with the messages
// that wait for it to be answered.
type heldRow struct {
	SessionID, Name string
	Messages        []OutMessage
}

func (s *Server) heldRows(ctx context.Context) []heldRow {
	msgs, _ := s.store.Messages(ctx, MessageFilter{States: []string{msgQueued}})
	var ids []string
	by := map[string][]OutMessage{}
	for _, m := range msgs {
		if m.Error == "" {
			continue
		}
		if by[m.SessionID] == nil {
			ids = append(ids, m.SessionID)
		}
		by[m.SessionID] = append(by[m.SessionID], m)
	}
	ts, _ := s.store.deliveryTargets(ctx, ids...)
	var out []heldRow
	for _, id := range ids {
		out = append(out, heldRow{SessionID: id, Name: targetName(ts[id]), Messages: by[id]})
	}
	return out
}

// endedQuestions are the open questions of sessions not among the live ones: the
// session ended, or its machine's process died. They stay open so the operator
// can still close them.
func (s *Server) endedQuestions(ctx context.Context, live []Session) []QuestionItem {
	open, _ := s.store.OpenQuestions(ctx, QuestionFilter{})
	running := map[string]bool{}
	for _, x := range live {
		running[x.ID] = true
	}
	var out []QuestionItem
	for _, q := range open {
		if !running[q.SessionID] {
			q.Ended = true
			out = append(out, q)
		}
	}
	return out
}

func (b *board) askedRows() []askedRow {
	var out []askedRow
	at := map[string]int{}
	for _, q := range b.Asked {
		i, ok := at[q.SessionID]
		if !ok {
			i = len(out)
			at[q.SessionID] = i
			out = append(out, askedRow{SessionID: q.SessionID, TaskID: q.TaskID, TaskName: q.TaskName, ProjectID: q.ProjectID, ProjectName: q.ProjectName})
		}
		out[i].Questions = append(out[i].Questions, q)
	}
	return out
}

// agentForms are the forms that answer the questions of the agents in the
// inbox, by session.
func (s *Server) agentForms(ctx context.Context, agents []agentRow) map[string]*QForm {
	var qs []QuestionItem
	var ids []string
	for _, a := range agents {
		if a.Attn != nil && len(a.Attn.Questions) > 0 {
			qs = append(qs, a.Attn.Questions...)
			ids = append(ids, a.ID)
		}
	}
	out := map[string]*QForm{}
	if len(qs) == 0 {
		return out
	}
	msgs, _ := s.store.Messages(ctx, MessageFilter{SessionIDs: ids, States: []string{msgQueued, msgFailed}})
	forms := s.answerForms(ctx, qs, msgs, true)
	for i := range forms {
		out[forms[i].SessionID] = &forms[i]
	}
	return out
}

// proposalRow is a proposal of the assistant waiting for Start or Discard.
type proposalRow struct {
	ID       int64
	ThreadID string
	Kind     string // task or project
	Title    string // the branch, or the project's name
	Summary  string // what it would do, in a line
}

// proposals are this machine's pending proposals, the oldest first, as the
// operator's inbox keeps them.
func (s *Server) proposals(ctx context.Context) []AssistantAction {
	acts, _ := s.store.PendingActions(ctx)
	return acts
}

func proposalOf(a AssistantAction) proposalRow {
	p := proposalRow{ID: a.ID, ThreadID: a.ThreadID, Kind: a.Kind}
	switch {
	case a.Task != nil:
		p.Title, p.Summary = a.Task.Branch, oneLine(strings.TrimSpace(a.Task.Message), 240)
	case a.Project != nil:
		p.Title, p.Summary = a.Project.Name, oneLine(a.Project.Goal, 240)
	}
	return p
}

// inbox merges what waits on the operator into one list, the newest first: what
// has waited for days was left for a reason, while something new may be quick to
// answer. Above it all are tools that need fixing and failing checks above everything,
// since they hold up the rest.
func (s *Server) inbox(ctx context.Context, b *board, waiting []agentRow) []inboxItem {
	var out []inboxItem
	for _, t := range b.NeedTools {
		out = append(out, inboxItem{Kind: "tool", Chip: "tool", Tone: "bad", Since: t.FailingSince, Tool: t, pinned: true})
	}
	for _, h := range b.Held {
		out = append(out, inboxItem{Kind: "held", Chip: "terminal", Tone: "bad", Since: h.Messages[0].CreatedAt, Held: h, pinned: true})
	}
	for _, p := range b.Attention {
		it := inboxItem{Kind: "pr", PR: p, Row: b.Rows.row(p.PullRequest, "inbox"), Since: p.Since}
		switch p.Level {
		case "fail":
			it.Chip, it.Tone, it.pinned = "checks failing", "bad", true
		case "changes":
			it.Chip, it.Tone = "changes requested", "bad"
		case "approved":
			it.Chip, it.Tone = "approved", "ready"
		case "comment":
			it.Chip, it.Tone = "commented", "wait"
		case "waiting":
			it.Chip, it.Tone = "waiting", "wait"
		default:
			it.Chip, it.Tone = "no reviewer", "wait"
		}
		out = append(out, it)
	}
	for _, p := range b.Reviews {
		out = append(out, inboxItem{Kind: "pr", Chip: "review requested", Tone: "wait", Since: p.Since, PR: p, Row: b.Rows.row(p.PullRequest, "inbox")})
	}
	for _, a := range b.Proposals {
		out = append(out, inboxItem{Kind: "proposal", Chip: "proposal", Tone: "decide", Since: a.CreatedAt, Prop: proposalOf(a)})
	}
	forms := s.agentForms(ctx, waiting)
	for _, a := range waiting {
		sum := s.lastSaid(ctx, a.ID)
		if sum == "" {
			sum = a.Last.Text
		}
		it := inboxItem{Kind: "agent", Chip: "waiting", Tone: "wait", Since: waitsSince(a.Session), Agent: a, Summary: sum, Answer: forms[a.ID]}
		if a.Attn != nil && len(a.Attn.Questions) > 0 {
			it.Chip, it.Tone, it.question = "question", "decide", true
		}
		out = append(out, it)
	}
	for _, m := range b.NoMaster {
		out = append(out, inboxItem{Kind: "master", Chip: "no master", Tone: "wait", Since: m.Since, Master: m, Spawn: s.spawnOn()})
	}
	for _, g := range b.askedRows() {
		out = append(out, inboxItem{Kind: "asked", Chip: "session ended", Tone: "wait", Since: newestQuestion(g.Questions), Asked: g, question: true})
	}
	for _, t := range b.Ready {
		since := t.CreatedAt
		if t.Gate != nil && t.Gate.OpenedAt != "" {
			since = t.Gate.OpenedAt
		}
		out = append(out, inboxItem{Kind: "ready", Chip: "ready", Tone: "ready", Since: since, Todo: t})
	}
	if len(b.Decide) > 0 {
		// The line sits where its newest decision would: the operator opens it
		// when there is time for them, and older ones never push agents down.
		it := inboxItem{Kind: "decide", Chip: "decide", Tone: "decide", Decide: b.Decide, Oldest: b.Decide[0].CreatedAt}
		y, m, d := b.now.Local().Date()
		today := time.Date(y, m, d, 0, 0, 0, 0, time.Local).UTC().Format(time.RFC3339)
		for _, t := range b.Decide {
			it.Since = max(it.Since, t.CreatedAt)
			it.Oldest = min(it.Oldest, t.CreatedAt)
			if t.CreatedAt >= today {
				it.Today++
			}
		}
		out = append(out, it)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].pinned != out[j].pinned {
			return out[i].pinned
		}
		// An agent's question is what the operator can act on soonest.
		if out[i].question != out[j].question {
			return out[i].question
		}
		return out[i].Since > out[j].Since
	})
	return out
}

func newestQuestion(qs []QuestionItem) string {
	at := ""
	for _, q := range qs {
		at = max(at, q.CreatedAt)
	}
	return at
}

// waitsSince is when a session last asked the operator something. A turn that
// ends with the same questions open, after a failing check say, asks nothing new.
func waitsSince(x Session) string {
	if x.Attn != nil && len(x.Attn.Questions) > 0 {
		return newestQuestion(x.Attn.Questions)
	}
	return x.StateAt
}

// inboxGroup is one labelled part of the inbox, its rows in the inbox's order.
type inboxGroup struct {
	Key   string // the kind its rows share, or "question" for agents and ended sessions
	Label string
	Count int
	Rows  []inboxItem
}

var inboxGroupOrder = []struct{ key, label string }{
	{"tool", "Tools"}, {"held", "Asking in their terminal"}, {"question", "Questions"}, {"master", "Masters"}, {"pr", "Pull requests"},
	{"proposal", "Proposals"}, {"ready", "Follow-ups"}, {"decide", "Decisions"},
}

// inboxGroups splits the inbox by kind; olderPRs keeps the PR group when the
// window leaves only older PRs, so the line that shows them has a place.
func inboxGroups(items []inboxItem, olderPRs bool) []inboxGroup {
	by := map[string]*inboxGroup{}
	for _, it := range items {
		key := it.Kind
		if key == "agent" || key == "asked" {
			key = "question"
		}
		g := by[key]
		if g == nil {
			g = &inboxGroup{Key: key}
			by[key] = g
		}
		g.Rows = append(g.Rows, it)
		g.Count++
		if key == "decide" {
			g.Count = len(it.Decide)
		}
	}
	if olderPRs && by["pr"] == nil {
		by["pr"] = &inboxGroup{Key: "pr"}
	}
	var out []inboxGroup
	for _, o := range inboxGroupOrder {
		if g := by[o.key]; g != nil {
			g.Label = o.label
			out = append(out, *g)
		}
	}
	return out
}

// olderPRRows are the PRs of the inbox that the window leaves out, as rows
// for the line that shows them.
func (b *board) olderPRRows() []prRow {
	var out []prRow
	for _, as := range [][]prAttention{b.AttentionOlder, b.ReviewsOlder} {
		for _, a := range as {
			out = append(out, b.Rows.row(a.PullRequest, "inbox"))
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out
}

// lastSaid is the last line of the session's newest message: for an agent
// waiting on the operator, usually its question.
func (s *Server) lastSaid(ctx context.Context, id string) string {
	agent, path, err := s.store.sessionFile(ctx, id)
	if err != nil {
		return ""
	}
	items, _ := s.harness(agent).Tail(path)
	for i := len(items) - 1; i >= 0; i-- {
		if items[i].Kind != "assistant" {
			continue
		}
		lines := strings.Split(strings.TrimSpace(items[i].Text), "\n")
		for j := len(lines) - 1; j >= 0; j-- {
			l := strings.TrimRight(strings.TrimLeft(strings.TrimSpace(lines[j]), "#*->` "), "*_` ")
			if l != "" {
				return oneLine(l, 240)
			}
		}
	}
	return ""
}

// unitCard is a project or task in Now's Active work.
type unitCard struct {
	unit
	Last    LogEntry
	PRs     []PullRequest
	MorePRs int
}

const (
	activeSpan     = 48 * time.Hour
	activeMax      = 8
	activeFallback = 6
	cardPRs        = 4
)

// activeWork is the projects and tasks outside projects with anything done in
// the last two days, waiting first; or, after a quiet spell, the latest few.
func (s *Server) activeWork(ctx context.Context, b *board) (cards []unitCard, span string, more int) {
	all := append(append([]unit(nil), b.Projects...), b.Loose...)
	sortUnits(all)
	cutoff := b.now.Add(-activeSpan).UTC().Format(time.RFC3339)
	var picked []unit
	for _, u := range all {
		if u.LastAt >= cutoff {
			picked = append(picked, u)
		}
	}
	span = "last 48 hours"
	if len(picked) == 0 {
		sort.SliceStable(all, func(i, j int) bool { return all[i].LastAt > all[j].LastAt })
		picked, span = all[:min(activeFallback, len(all))], "most recent"
	}
	if len(picked) > activeMax {
		more, picked = len(picked)-activeMax, picked[:activeMax]
	}
	var projects, tasks []string
	for _, u := range picked {
		if u.Kind == "project" {
			projects = append(projects, u.ID)
		} else {
			tasks = append(tasks, u.ID)
		}
	}
	last, _ := s.store.NewestEntries(ctx, projects, tasks)
	for _, u := range picked {
		c := unitCard{unit: u}
		var prs []PullRequest
		if u.Kind == "project" {
			c.Last = last["p:"+u.ID]
			prs, _ = s.store.ProjectPRs(ctx, u.ID)
		} else {
			c.Last = last[u.ID]
			prs, _ = s.store.TaskPRs(ctx, u.ID)
		}
		recent, _ := recentPRs(prs, len(prs))
		c.PRs, c.MorePRs = recent[:min(cardPRs, len(recent))], max(len(recent)-cardPRs, 0)
		cards = append(cards, c)
	}
	return cards, span, more
}

// revisedEntries are the entries revoked or replaced most recently.
func (s *Server) revisedEntries(ctx context.Context, n int) []LogEntry {
	var out []LogEntry
	for _, status := range []string{"revoked", "superseded"} {
		es, _ := s.store.Log(ctx, LogFilter{Status: status, Limit: n})
		out = append(out, es...)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].StatusAt > out[j].StatusAt })
	return out[:min(n, len(out))]
}

// nextFrom is the "next waiting" stop after the page here, or nil.
func nextFrom(b *board, here string) *waitingThing {
	if b == nil {
		return nil
	}
	w, ok := b.next(here)
	if !ok {
		return nil
	}
	return &w
}

const siblingsShown = 10

// siblingStrip is at most n of a project's tasks for the strip on a task's
// page, always including the current one; and how many are left out.
func siblingStrip(us []unit, n int) ([]unit, int) {
	if len(us) <= n {
		return us, 0
	}
	out := append([]unit(nil), us[:n]...)
	for _, u := range us[n:] {
		if u.Current {
			out[n-1] = u
		}
	}
	return out, len(us) - n
}
