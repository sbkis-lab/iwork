package main

import (
	"context"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Context is what an agent reads first, assembled in one place so a task
// agent, a master, and the panel all see the same thing, on any machine.
// Every section is bounded: this lands in a context window on every session
// start, and an unbounded log would follow the project around forever.

const (
	contextLogLines      = 12
	contextTodoLines     = 40
	contextDocLines      = 40
	contextBriefBytes    = 12000
	checkpointNudgeAfter = 40
	revisedWithin        = 7 * 24 * time.Hour
)

func localStamp(rfc string) string {
	t, err := time.Parse(time.RFC3339, rfc)
	if err != nil {
		return rfc
	}
	return t.Local().Format("2006-01-02 15:04")
}

func taskLabel(name string) string {
	if name == "" {
		return "project"
	}
	return name
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return runePrefix(s, n) + "\n[… cut at " + fmt.Sprint(n) + " bytes; iwork brief prints all of it]"
}

// runePrefix is at most n bytes of s, ending on a whole character.
func runePrefix(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// writeOpenQuestions tells an agent which of its questions the operator has
// not answered, so it can close them when they do.
func writeOpenQuestions(b *strings.Builder, qs []QuestionItem) {
	b.WriteString("\nQuestions you asked the operator that are still open:\n")
	for _, q := range qs {
		fmt.Fprintf(b, "  (%s) %s\n", q.Ref(), q.Text)
	}
	b.WriteString("  When the operator answers one, run 'iwork answered <id>' (add --note \"...\" to say how).\n")
}

func (s *Store) TaskContext(ctx context.Context, taskID string, logLines int) (string, error) {
	t, err := s.Task(ctx, taskID)
	if err != nil {
		return "", err
	}
	if logLines <= 0 {
		logLines = contextLogLines
	}
	var b strings.Builder
	where := ""
	if t.Location != nil {
		where = " on " + t.Location.ServerName
	}
	fmt.Fprintf(&b, "Task: %s  (id %s)%s\n", t.Name, t.ID, where)
	fmt.Fprintf(&b, "  branch %s", t.Branch)
	if base := t.Base(); base != "" {
		fmt.Fprintf(&b, ", stacked on %s", base)
	}
	b.WriteString("\n  repos")
	for _, r := range t.Repos {
		fmt.Fprintf(&b, " %s", r.Repo)
	}
	b.WriteString("\n")
	if t.Status != "active" {
		fmt.Fprintf(&b, "  closed %s (%s)\n", localStamp(t.ClosedAt), t.CloseReason)
	}
	tmpl, role := s.roleOf(ctx, "task-context", &t, nil)
	if tmpl != nil {
		fmt.Fprintf(&b, "  template %s", tmpl.Name)
		if role != nil {
			fmt.Fprintf(&b, "; you are its %s", role.Name)
		}
		b.WriteString("\n")
	}
	if role != nil && role.Instructions != "" {
		fmt.Fprintf(&b, "\nYour role (%s):\n", role.Name)
		b.WriteString(indent(role.Instructions))
	}
	writeCompanions(&b, s.Companions(ctx, t))

	sc := Scope{ProjectID: t.ProjectID, TaskID: t.ID}
	b.WriteString("\nBrief:\n")
	if brief, err := s.Doc(ctx, sc, "BRIEF.md"); err == nil {
		b.WriteString(indent(clip(string(brief.Body), contextBriefBytes)))
	} else {
		b.WriteString("  (none)\n")
	}

	assigned, err := s.Todos(ctx, TodoFilter{AssignedTaskID: t.ID, Status: "open", Asc: true})
	if err != nil {
		return "", err
	}
	if len(assigned) > 0 {
		b.WriteString("\nTodos assigned to this task:\n")
		for _, d := range assigned {
			fmt.Fprintf(&b, "  (%s) %s — from %s\n", d.Handle, d.Text, todoOrigin(d))
		}
		b.WriteString("  Close each with 'iwork done <id>' when it is finished, or 'iwork drop <id>' if it is not wanted;\n")
		b.WriteString("  'iwork todo release <id>' puts one you stop working on back in the queue.\n")
	}

	if qs, _ := s.OpenQuestions(ctx, QuestionFilter{TaskID: t.ID}); len(qs) > 0 {
		writeOpenQuestions(&b, qs)
	}

	prs, err := s.TaskPRs(ctx, t.ID)
	if err != nil {
		return "", err
	}
	if len(prs) > 0 {
		b.WriteString("\nPull requests:\n")
		for _, p := range prs {
			fmt.Fprintf(&b, "  %s\n", prContextLine(p, false))
		}
	}

	own, err := s.Log(ctx, LogFilter{TaskID: t.ID, Limit: 30})
	if err != nil {
		return "", err
	}
	b.WriteString("\nRecorded by this task:\n")
	writeLog(&b, own, false)
	todos, err := s.Todos(ctx, TodoFilter{TaskID: t.ID, Status: "open", Asc: true})
	if err != nil {
		return "", err
	}
	b.WriteString("\nTodos this task raised, still open:\n")
	writeTodos(&b, todos, false, contextTodoLines)
	docs, err := s.Docs(ctx, DocFilter{ProjectID: t.ProjectID, TaskID: t.ID})
	if err != nil {
		return "", err
	}
	b.WriteString("\nThis task's documents:\n")
	writeDocs(&b, docs, contextDocLines)
	if h := latestHandoff(docs); h != "" {
		fmt.Fprintf(&b, "\nLatest handoff for this task: %s  (iwork doc cat --task %s)\n", h, h)
	}
	if t.ProjectID == "" {
		revised, err := s.queryLog(ctx, `WHERE e.task_id = ? AND e.project_id IS NULL AND e.status != 'active' AND e.status_at >= ?
			ORDER BY e.status_at DESC, e.id DESC LIMIT ?`, t.ID, s.revisedSince(), logLines)
		if err != nil {
			return "", err
		}
		writeRevised(&b, revised)
	}

	s.writeRepos(ctx, &b, append([]TaskRepo{}, t.Repos...))

	if t.ProjectID != "" {
		b.WriteString("\n")
		pc, err := s.ProjectContext(ctx, t.ProjectID, t.ID, logLines)
		if err != nil {
			return "", err
		}
		b.WriteString(pc)
	}
	return b.String(), nil
}

// latestHandoff is the path of the newest handoff among docs: their names
// sort by time.
func latestHandoff(docs []Document) string {
	latest := ""
	for _, d := range docs {
		if d.Kind == "handoff" && (latest == "" || path.Base(d.Path) > path.Base(latest)) {
			latest = d.Path
		}
	}
	return latest
}

// ProjectContext is the project's part. except is the task asking, which is
// left out of the sibling list.
func (s *Store) ProjectContext(ctx context.Context, projectID, except string, logLines int) (string, error) {
	p, err := s.Project(ctx, projectID)
	if err != nil {
		return "", err
	}
	if logLines <= 0 {
		logLines = contextLogLines
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Project: %s  (id %s)\n", p.Name, p.ID)
	if goal := s.ProjectGoal(ctx, p.ID); goal != "" {
		fmt.Fprintf(&b, "  %s\n", goal)
	}
	ready, err := s.ReadyFollowUps(ctx, p.ID, "")
	if err != nil {
		return "", err
	}
	if len(ready) > 0 {
		b.WriteString("\nReady follow-ups (what they waited on has happened):\n")
		for i, d := range ready {
			if i == contextTodoLines {
				fmt.Fprintf(&b, "  … and %d more (the panel)\n", len(ready)-i)
				break
			}
			fmt.Fprintf(&b, "  (%s) %s%s — %s; from %s%s\n", d.Handle, kindLabel(d), d.Text, d.Gate.Opened(), taskLabel(d.TaskName), todoState(d))
		}
	}

	if qs, _ := s.OpenQuestions(ctx, QuestionFilter{ProjectID: p.ID, NoTask: true}); len(qs) > 0 {
		writeOpenQuestions(&b, qs)
	}

	sessions, err := s.LiveSessions(ctx, SessionFilter{ProjectID: p.ID})
	if err != nil {
		return "", err
	}
	b.WriteString("\nMaster: ")
	master := false
	for _, x := range sessions {
		if x.Role == "master" {
			fmt.Fprintf(&b, "live on %s%s, session %s\n", x.ServerName, unknownMark(x), x.ID)
			master = true
			break
		}
	}
	if !master {
		b.WriteString("not running\n")
	}
	if err := s.writePlans(ctx, &b, p.ID, sessions); err != nil {
		return "", err
	}

	tasks, err := s.Tasks(ctx, TaskFilter{ProjectID: p.ID, Status: "active"})
	if err != nil {
		return "", err
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].Name < tasks[j].Name })
	if except == "" {
		s.writeRepos(ctx, &b, nil)
	}
	label := "Tasks (live):"
	if except != "" {
		label = "Other tasks (live):"
	}
	b.WriteString("\n" + label + "\n")
	shown := 0
	for _, t := range tasks {
		if t.ID == except {
			continue
		}
		shown++
		var mine []Session
		for _, x := range sessions {
			if x.TaskID == t.ID {
				mine = append(mine, x)
			}
		}
		detail := []string{}
		if st := combineState(mine); st != "" {
			detail = append(detail, st)
		}
		if n := len(mine); n == 1 {
			detail = append(detail, "1 agent")
		} else if n > 1 {
			detail = append(detail, fmt.Sprintf("%d agents", n))
		}
		if t.Location != nil {
			detail = append(detail, "on "+t.Location.ServerName)
		}
		if base := t.Base(); base != "" {
			detail = append(detail, "stacked on "+base)
		}
		fmt.Fprintf(&b, "  %s  %s\n", t.Name, strings.Join(detail, ", "))
	}
	if shown == 0 {
		b.WriteString("  (none)\n")
	}
	if err := s.writeProjectPRs(ctx, &b, p.ID); err != nil {
		return "", err
	}

	all, err := s.Todos(ctx, TodoFilter{ProjectID: p.ID, Status: "open", Asc: true})
	if err != nil {
		return "", err
	}
	var todos []Todo
	for _, d := range all {
		if d.Gate == nil {
			todos = append(todos, d)
		}
	}
	unsorted := 0
	for _, d := range todos {
		if d.Kind == "" {
			unsorted++
		}
	}
	if unsorted > 0 {
		fmt.Fprintf(&b, "\nOpen todos (%d; %d unsorted, which 'iwork todo kind <id> <kind>' sorts):\n", len(todos), unsorted)
	} else {
		fmt.Fprintf(&b, "\nOpen todos (%d):\n", len(todos))
	}
	writeTodos(&b, todos, true, contextTodoLines)
	waiting, err := s.WaitingOn(ctx, p.ID, "")
	if err != nil {
		return "", err
	}
	writeWaiting(&b, waiting, contextTodoLines)

	var total int
	_ = s.db.QueryRowContext(ctx, `SELECT count(*) FROM log_entries WHERE project_id = ? AND status = 'active'`, p.ID).Scan(&total)
	recent, err := s.Log(ctx, LogFilter{ProjectID: p.ID, Limit: logLines})
	if err != nil {
		return "", err
	}
	for i, j := 0, len(recent)-1; i < j; i, j = i+1, j-1 {
		recent[i], recent[j] = recent[j], recent[i]
	}
	if total > len(recent) {
		fmt.Fprintf(&b, "\nLog (last %d of %d; iwork search to find older):\n", len(recent), total)
	} else {
		b.WriteString("\nLog:\n")
	}
	writeLog(&b, recent, true)
	// A long project quietly pushes its early decisions out of the window this
	// prints; a checkpoint entry is how they get condensed back into view.
	var since int
	_ = s.db.QueryRowContext(ctx, `SELECT count(*) FROM log_entries WHERE project_id = ? AND id > coalesce(
		(SELECT max(id) FROM log_entries WHERE project_id = ? AND kind = 'checkpoint'), 0)`, p.ID, p.ID).Scan(&since)
	if since > checkpointNudgeAfter {
		fmt.Fprintf(&b, "  Note: %d log entries since the last checkpoint. Condense the older ones into\n", since)
		b.WriteString("  PROJECT.md (iwork doc put PROJECT.md -f <file>), then iwork log --checkpoint \"...\".\n")
	}
	revised, err := s.queryLog(ctx, `WHERE e.project_id = ? AND e.status != 'active' AND e.status_at >= ?
		ORDER BY e.status_at DESC, e.id DESC LIMIT ?`, p.ID, s.revisedSince(), logLines)
	if err != nil {
		return "", err
	}
	writeRevised(&b, revised)

	handoffs, err := s.Docs(ctx, DocFilter{ProjectID: p.ID, Kind: "handoff"})
	if err != nil {
		return "", err
	}
	if h := latestHandoff(handoffs); h != "" {
		fmt.Fprintf(&b, "\nLatest handoff: %s  (iwork doc cat %s)\n", h, h)
	}
	docs, err := s.Docs(ctx, DocFilter{ProjectID: p.ID})
	if err != nil {
		return "", err
	}
	b.WriteString("\nProject documents (iwork doc cat <path>):\n")
	writeDocs(&b, docs, contextDocLines)

	closed, err := s.Tasks(ctx, TaskFilter{ProjectID: p.ID, Status: "closed"})
	if err != nil {
		return "", err
	}
	if len(closed) > 0 {
		b.WriteString("\nPast tasks (newest first; iwork report <task> for what one found):\n")
		for i, t := range closed {
			if i == logLines {
				fmt.Fprintf(&b, "  … and %d more\n", len(closed)-i)
				break
			}
			fmt.Fprintf(&b, "  %s  %s %s\n", t.Name, t.CloseReason, localStamp(t.ClosedAt))
		}
	}
	return b.String(), nil
}

// writePlans lists the project's open plans. Each is its lead's to work on,
// in a session of its own, so a master that took one up would be a second
// author of it.
func (s *Store) writePlans(ctx context.Context, b *strings.Builder, projectID string, live []Session) error {
	plans, err := s.Plans(ctx, PlanFilter{ProjectID: projectID, Open: true})
	if err != nil || len(plans) == 0 {
		return err
	}
	panel := ""
	if me, err := s.Server(ctx, s.Self); err == nil {
		panel = strings.TrimRight(me.PanelURL, "/")
	}
	b.WriteString("\nPlans (each has its own lead; do not take one over. iwork plan show <id> reads one):\n")
	for _, pl := range plans {
		lead := "lead not running"
		if slices.ContainsFunc(live, func(x Session) bool { return x.PlanID == pl.ID }) {
			lead = "lead live"
		}
		fmt.Fprintf(b, "  %s  %s  (%s, %s)", pl.Ref(), pl.Title, pl.State, lead)
		if panel != "" {
			fmt.Fprintf(b, "  %s/plans/%d", panel, pl.ID)
		}
		b.WriteString("\n")
	}
	return nil
}

func unknownMark(x Session) string {
	if x.Unknown {
		return " (that machine has stopped reporting)"
	}
	return ""
}

func indent(s string) string {
	var b strings.Builder
	for _, l := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		b.WriteString("  " + l + "\n")
	}
	return b.String()
}

// logLabel names a decision by its id, which is what 'iwork revoke' and
// 'iwork decided --replaces' take.
func logLabel(e LogEntry) string {
	label := e.Kind
	if e.Kind == "decision" {
		label = e.Ref() + " " + label
	}
	if e.Replaces > 0 {
		label += fmt.Sprintf(" (replaces d%d)", e.Replaces)
	}
	return label
}

func writeLog(b *strings.Builder, es []LogEntry, withTask bool) {
	if len(es) == 0 {
		b.WriteString("  (nothing yet)\n")
		return
	}
	for _, e := range es {
		if withTask {
			fmt.Fprintf(b, "  %s  %s  %s: %s\n", localStamp(e.At), taskLabel(e.TaskName), logLabel(e), e.Text)
		} else {
			fmt.Fprintf(b, "  %s  %s: %s\n", localStamp(e.At), logLabel(e), e.Text)
		}
	}
}

func (s *Store) revisedSince() string {
	return s.now().Add(-revisedWithin).UTC().Format(time.RFC3339)
}

// writeRevised lists what stopped being in force lately, so an agent that
// read an entry before sees that the ground has shifted.
func writeRevised(b *strings.Builder, es []LogEntry) {
	if len(es) == 0 {
		return
	}
	b.WriteString("\nRevised in the last 7 days:\n")
	for _, e := range es {
		if e.Status == "superseded" {
			fmt.Fprintf(b, "  %s %s, replaced by d%d on %s: %s\n    now: %s\n", e.Ref(), e.Kind, e.ReplacedBy, localStamp(e.StatusAt), e.Text, e.Replacement)
			continue
		}
		by := " by an agent"
		if e.StatusBy == "operator" {
			by = " by the operator"
		}
		if e.StatusReason != "" {
			by += " (" + e.StatusReason + ")"
		}
		fmt.Fprintf(b, "  %s %s, revoked on %s%s: %s\n", e.Ref(), e.Kind, localStamp(e.StatusAt), by, e.Text)
	}
}

func todoOrigin(d Todo) string {
	if d.ProjectName != "" {
		return d.ProjectName + ", " + taskLabel(d.TaskName)
	}
	return taskLabel(d.TaskName)
}

// todoState is where a todo stands in the work queue, if anywhere.
func todoState(d Todo) string {
	switch {
	case d.AssignedTaskName != "":
		return " — in progress (task " + d.AssignedTaskName + ")"
	case d.QueuedAt != "" && d.ReturnedFromTaskName != "":
		return " — queued, back from task " + d.ReturnedFromTaskName
	case d.QueuedAt != "":
		return " — queued"
	}
	return ""
}

// kindLabel is how a todo's kind leads its line.
func kindLabel(d Todo) string {
	if d.Kind == "" {
		return ""
	}
	return "[" + d.Kind + "] "
}

// gateState is where a todo's gate stands, if it has one.
func gateState(d Todo) string {
	switch {
	case d.Gate == nil || d.Status != "open":
		return ""
	case d.Gate.OpenedAt != "":
		return " — ready: " + d.Gate.Opened()
	}
	return " — waiting on " + d.Gate.Until()
}

func writeTodos(b *strings.Builder, ts []Todo, withTask bool, max int) {
	if len(ts) == 0 {
		b.WriteString("  (none)\n")
		return
	}
	for i, d := range ts {
		if i == max {
			fmt.Fprintf(b, "  … and %d more (the panel, or iwork search)\n", len(ts)-i)
			return
		}
		if withTask {
			fmt.Fprintf(b, "  (%s) %s%s — from %s, %s%s%s\n", d.Handle, kindLabel(d), d.Text, taskLabel(d.TaskName), localStamp(d.CreatedAt), todoState(d), gateState(d))
		} else {
			fmt.Fprintf(b, "  (%s) %s%s%s%s\n", d.Handle, kindLabel(d), d.Text, todoState(d), gateState(d))
		}
	}
}

// writeWaiting lists the todos held back by a gate, under what they wait on.
func writeWaiting(b *strings.Builder, gs []GateGroup, max int) {
	if len(gs) == 0 {
		return
	}
	b.WriteString("\nWaiting on (these cannot be queued until then):\n")
	shown := 0
	for _, g := range gs {
		if shown >= max {
			rest := 0
			for _, x := range gs {
				rest += len(x.Todos)
			}
			fmt.Fprintf(b, "  … and %d more (the panel)\n", rest-shown)
			return
		}
		head := g.Gate.Until()
		if g.PR != nil {
			head += "  (now " + g.PR.Summary() + ")"
		} else if g.Gate.Repo != "" {
			head += "  (not synced yet)"
		}
		fmt.Fprintf(b, "  %s\n", head)
		for _, d := range g.Todos {
			fmt.Fprintf(b, "    (%s) %s%s — from %s, %s\n", d.Handle, kindLabel(d), d.Text, taskLabel(d.TaskName), localStamp(d.CreatedAt))
			shown++
		}
	}
}

func prContextLine(p PullRequest, withTask bool) string {
	line := p.Ref().String() + "  " + p.Summary()
	if p.Title != "" {
		line += "  " + p.Title
	}
	if withTask && p.TaskName != "" {
		line += "  (task " + p.TaskName + ")"
	}
	return line
}

const contextPRLines = 20

// writeProjectPRs summarises the PRs the project's tasks link: the open ones,
// and those merged in the last week.
func (s *Store) writeProjectPRs(ctx context.Context, b *strings.Builder, projectID string) error {
	prs, err := s.ProjectPRs(ctx, projectID)
	if err != nil {
		return err
	}
	cutoff := s.revisedSince()
	var shown []PullRequest
	open, merged := 0, 0
	for _, p := range prs {
		switch {
		case p.State == "open" || p.SyncedAt == "":
			open++
		case p.State == "merged" && p.MergedAt >= cutoff:
			merged++
		default:
			continue
		}
		shown = append(shown, p)
	}
	if len(shown) == 0 {
		return nil
	}
	fmt.Fprintf(b, "\nPull requests (%d open, %d merged in the last 7 days):\n", open, merged)
	for i, p := range shown {
		if i == contextPRLines {
			fmt.Fprintf(b, "  … and %d more (iwork pr -p, or the panel)\n", len(shown)-i)
			break
		}
		fmt.Fprintf(b, "  %s\n", prContextLine(p, true))
	}
	return nil
}

func writeDocs(b *strings.Builder, ds []Document, max int) {
	if len(ds) == 0 {
		b.WriteString("  (none)\n")
		return
	}
	for i, d := range ds {
		if i == max {
			fmt.Fprintf(b, "  … and %d more (iwork doc ls)\n", len(ds)-i)
			return
		}
		fmt.Fprintf(b, "  %s  %s, %s\n", d.FullPath(), d.Kind, humanBytes(d.Size))
	}
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f kB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
