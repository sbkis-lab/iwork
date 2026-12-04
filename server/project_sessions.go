package main

import (
	"net/http"
	"strings"
	"time"
)

// A project page is the master's conversation, with the project's tasks as a
// list beside it: each one's state, a line of what it last said or is doing,
// and its open PRs. A task's session opens in a pane on demand. The grid of
// every session, as it was, is a choice the browser remembers.

const sessionsCookie = "iwork_sessions"

type taskRow struct {
	tile
	Preview string
	PRs     []prRow
}

func (s *Server) projectSessions(w http.ResponseWriter, r *http.Request, sum ProjectSummary, b *board) (master *tile, rows []taskRow, grid bool) {
	switch v := r.URL.Query().Get("sessions"); v {
	case "all", "list":
		http.SetCookie(w, &http.Cookie{Name: sessionsCookie, Value: v, Path: "/", MaxAge: 365 * 24 * 3600, SameSite: http.SameSiteLaxMode})
		grid = v == "all"
	default:
		c, err := r.Cookie(sessionsCookie)
		grid = err == nil && c.Value == "all"
	}
	byTask := map[string][]prRow{}
	if prs, err := s.store.ProjectPRs(r.Context(), sum.Project.ID); err == nil && b != nil {
		var open []PullRequest
		for _, p := range prs {
			if p.State == "open" {
				open = append(open, p)
			}
		}
		for _, row := range b.Rows.rows(open, "project") {
			if row.TaskID != "" {
				byTask[row.TaskID] = append(byTask[row.TaskID], row)
			}
		}
	}
	for _, t := range s.tiles(r.Context(), sum) {
		if t.Role == "master" && master == nil {
			m := t
			master = &m
			continue
		}
		rows = append(rows, taskRow{tile: t, Preview: taskPreview(t.Items, t.State), PRs: byTask[t.TaskID]})
	}
	return master, rows, grid
}

// hasMaster is "1" when there is a master, for templates that take strings.
func hasMaster(m *tile) string {
	if m == nil {
		return ""
	}
	return "1"
}

// taskPreview is a line of where a task's agent is: what it is running while
// it works, else the start of the last thing it said.
func taskPreview(items []TranscriptItem, state string) string {
	for i := len(items) - 1; i >= 0; i-- {
		it := items[i]
		switch {
		case it.Kind == "tool" && state == "working":
			return "running " + oneLine(it.Text, 160)
		case it.Kind == "assistant":
			for _, l := range strings.Split(it.Text, "\n") {
				if l = strings.TrimSpace(strings.Trim(strings.TrimSpace(l), "#*-> ")); l != "" {
					return oneLine(l, 200)
				}
			}
		}
	}
	return ""
}

// uiPeek is one session's tile, for the pane a task opens in beside the
// master. It is addressed by session id only.
func (s *Server) uiPeek(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	x, err := s.store.SessionHead(ctx, r.PathValue("id"))
	if err != nil {
		http.Error(w, "No such session.", http.StatusNotFound)
		return
	}
	if x.StateAt == "" {
		x.StateAt = time.Now().UTC().Format(time.RFC3339)
	}
	s.fragment(w, "tile", s.newTile(ctx, x, ""))
}
