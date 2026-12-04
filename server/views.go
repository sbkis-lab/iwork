package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

// The four files a project used to keep, rendered from the database as
// read-only views. They are how 'iwork project cat LOG.md' and 'iwork export'
// show memory in a form a person (or grep) can read; nothing parses them back.

var ViewNames = []string{"LOG.md", "TODO.md", "history.tsv", "agents.tsv"}

func isView(name string) bool {
	for _, v := range ViewNames {
		if v == name {
			return true
		}
	}
	return false
}

func tsvStamp(rfc string) string {
	t, err := time.Parse(time.RFC3339, rfc)
	if err != nil {
		return rfc
	}
	return t.Local().Format("2006-01-02T15:04:05-0700")
}

func todoMark(status string) string {
	switch status {
	case "done":
		return "x"
	case "dropped":
		return "-"
	}
	return " "
}

func (s *Store) View(ctx context.Context, projectID, name string) (string, error) {
	p, err := s.Project(ctx, projectID)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	switch name {
	case "LOG.md":
		fmt.Fprintf(&b, "# Log — %s\n\n", p.Name)
		// Every entry, so an export keeps what was revoked or replaced too,
		// struck through as the panel shows it.
		es, err := s.Log(ctx, LogFilter{ProjectID: p.ID, Asc: true, Status: "all"})
		if err != nil {
			return "", err
		}
		for _, e := range es {
			text := e.Text
			switch e.Status {
			case "revoked":
				text = fmt.Sprintf("~~%s~~ (%s revoked %s%s)", text, e.Ref(), localStamp(e.StatusAt), prefixed(": ", e.StatusReason))
			case "superseded":
				text = fmt.Sprintf("~~%s~~ (%s replaced by d%d %s)", text, e.Ref(), e.ReplacedBy, localStamp(e.StatusAt))
			}
			fmt.Fprintf(&b, "- %s  %s  %s: %s\n", localStamp(e.At), unknownTask(e.TaskName), e.Kind, text)
		}
	case "TODO.md":
		fmt.Fprintf(&b, "# Todo — %s\n\n", p.Name)
		ts, err := s.Todos(ctx, TodoFilter{ProjectID: p.ID, Asc: true})
		if err != nil {
			return "", err
		}
		for _, d := range ts {
			fmt.Fprintf(&b, "- [%s] (%s) %s — from %s, %s\n", todoMark(d.Status), d.Handle, d.Text, unknownTask(d.TaskName), localStamp(d.CreatedAt))
		}
	case "history.tsv":
		b.WriteString("# timestamp\tevent\ttask\trepos\tref\tnote\tserver\n")
		es, err := s.TaskEvents(ctx, "", p.ID)
		if err != nil {
			return "", err
		}
		for _, e := range es {
			repos := ""
			if rs, ok := e.Detail["repos"].([]any); ok {
				var names []string
				for _, r := range rs {
					names = append(names, fmt.Sprint(r))
				}
				sort.Strings(names)
				repos = strings.Join(names, ",")
			}
			ref, _ := e.Detail["branch"].(string)
			note := ""
			if base, _ := e.Detail["base"].(string); base != "" {
				note = "from=" + base
			}
			if reason, _ := e.Detail["reason"].(string); reason != "" {
				note = reason
			}
			event := e.Event
			if event == "created" || event == "attached" {
				event = "opened"
			}
			fmt.Fprintf(&b, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", tsvStamp(e.At), event, e.TaskName, repos, ref, note, e.ServerName)
		}
	case "agents.tsv":
		b.WriteString("# timestamp\tevent\ttask\tsession\tpid\tpane\ttranscript\trole\treason\tserver\n")
		rows, err := s.db.QueryContext(ctx, `SELECT e.at, e.event, coalesce(t.name, ''), x.id, coalesce(e.pid, 0), coalesce(e.pane, ''),
			coalesce(x.transcript, ''), x.role, coalesce(e.reason, ''), coalesce(sv.name, '')
			FROM session_events e JOIN sessions x ON x.id = e.session_id LEFT JOIN tasks t ON t.id = x.task_id
			LEFT JOIN servers sv ON sv.id = e.server_id WHERE x.project_id = ? ORDER BY e.id`, p.ID)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		for rows.Next() {
			var at, event, task, session, pane, transcript, role, reason, server string
			var pid int
			if err := rows.Scan(&at, &event, &task, &session, &pid, &pane, &transcript, &role, &reason, &server); err != nil {
				return "", err
			}
			if event == "started" || event == "resumed" {
				event = "registered"
			}
			pidText := ""
			if pid > 0 {
				pidText = fmt.Sprint(pid)
			}
			fmt.Fprintf(&b, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", tsvStamp(at), event, task, session, pidText, pane, transcript, role, reason, server)
		}
	default:
		return "", ErrNotFound
	}
	return b.String(), nil
}

func prefixed(prefix, s string) string {
	if s == "" {
		return ""
	}
	return prefix + s
}

func unknownTask(name string) string {
	if name == "" {
		return "unknown"
	}
	return name
}
