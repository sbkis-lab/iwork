package main

import (
	"fmt"
	"slices"
	"strings"
)

// todoStates are where an open todo can stand, in the order they are listed.
var todoStates = []string{"in-progress", "queued", "waiting", "ready", "open"}

var todoGroupTitles = map[string]string{"in-progress": "In progress", "queued": "Queued", "waiting": "Waiting", "ready": "Ready",
	"open": "Open", "done": "Done", "dropped": "Dropped"}

// todoView is a todo with the state the list groups it under.
type todoView struct {
	Todo
	State string `json:"state"`
}

// todoStateName is the first of todoStates that fits an open todo (a gate
// that is still shut holds it back whatever else it was), else its status.
func todoStateName(d Todo) string {
	switch {
	case d.Status != "open":
		return d.Status
	case d.AssignedTaskID != "":
		return "in-progress"
	case d.Gate != nil && d.Gate.OpenedAt == "":
		return "waiting"
	case d.QueuedAt != "":
		return "queued"
	case d.Gate != nil:
		return "ready"
	}
	return "open"
}

// listOrigin is what a listing says of where each todo came from: the project
// and task across projects, the task in a project, and in one task only what
// it took from elsewhere.
func listOrigin(every bool, f TodoFilter) func(Todo) string {
	switch {
	case every:
		return todoOrigin
	case f.TaskID != "":
		return func(d Todo) string {
			if d.TaskID == f.TaskID {
				return ""
			}
			return taskLabel(d.TaskName)
		}
	}
	return func(d Todo) string { return taskLabel(d.TaskName) }
}

func todoStateDetail(v todoView) string {
	switch v.State {
	case "in-progress":
		return "in progress (" + v.AssignedTaskName + ", taken " + dur(v.AssignedAt) + " ago)"
	case "queued":
		if v.ReturnedFromTaskName != "" {
			return "queued, back from " + v.ReturnedFromTaskName
		}
	case "waiting":
		return "waiting on " + v.Gate.Until()
	case "ready":
		return "ready (" + v.Gate.Opened() + ")"
	case "done", "dropped":
		return v.State + " " + dur(v.ClosedAt) + " ago"
	}
	return v.State
}

// todoListText groups todos by state. Each line is its columns, a tab, then
// the todo's text, so a terminal can cut the text to fit.
func todoListText(vs []todoView, origin func(Todo) string) string {
	var b strings.Builder
	for _, state := range slices.Concat(todoStates, []string{"done", "dropped"}) {
		var rows []string
		for _, v := range vs {
			if v.State != state {
				continue
			}
			kind := v.Kind
			if kind == "" {
				kind = "unsorted"
			}
			row := fmt.Sprintf("  %s  %-8s  %s", v.Handle, kind, todoStateDetail(v))
			if o := origin(v.Todo); o != "" {
				row += " [" + o + "]"
			}
			rows = append(rows, row+"\t"+v.Text)
		}
		if len(rows) == 0 {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "%s (%d)\n%s\n", todoGroupTitles[state], len(rows), strings.Join(rows, "\n"))
	}
	return b.String()
}
