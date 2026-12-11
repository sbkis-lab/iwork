package main

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// LatestTodos are the newest open todos across every project and task.
func (s *Store) LatestTodos(ctx context.Context, limit int) ([]Todo, error) {
	return s.queryTodos(ctx, `WHERE d.status = 'open' ORDER BY d.id DESC LIMIT ?`, limit)
}

// LastEntries is the newest log entry of each task, keyed by task id, and of
// each project's own entries (recorded by no task, as a master does), keyed by
// "p:" and the project id.
func (s *Store) LastEntries(ctx context.Context, taskIDs, projectIDs []string) (map[string]LogEntry, error) {
	out := map[string]LogEntry{}
	var parts []string
	var args []any
	if len(taskIDs) > 0 {
		parts = append(parts, `SELECT max(id) FROM log_entries WHERE task_id IN (`+placeholders(len(taskIDs))+`) GROUP BY task_id`)
		for _, id := range taskIDs {
			args = append(args, id)
		}
	}
	if len(projectIDs) > 0 {
		parts = append(parts, `SELECT max(id) FROM log_entries WHERE task_id IS NULL AND project_id IN (`+placeholders(len(projectIDs))+`) GROUP BY project_id`)
		for _, id := range projectIDs {
			args = append(args, id)
		}
	}
	if len(parts) == 0 {
		return out, nil
	}
	es, err := s.queryLog(ctx, "WHERE e.id IN ("+strings.Join(parts, " UNION ALL ")+")", args...)
	if err != nil {
		return nil, err
	}
	for _, e := range es {
		if e.TaskID != "" {
			out[e.TaskID] = e
		} else {
			out["p:"+e.ProjectID] = e
		}
	}
	return out, nil
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

// LastTaskSession is the task's most recent session, ended or not, so a task
// with no agent running can still show what the last one did.
func (s *Store) LastTaskSession(ctx context.Context, taskID string) (Session, error) {
	var x Session
	var ended string
	err := s.db.QueryRowContext(ctx, `SELECT id, role, coalesce(task_id, ''), coalesce(ended_at, ''), coalesce(ended_at, state_at) FROM sessions
		WHERE task_id = ? AND transcript IS NOT NULL ORDER BY coalesce(ended_at, state_at) DESC LIMIT 1`, taskID).Scan(&x.ID, &x.Role, &x.TaskID, &ended, &x.StateAt)
	if errors.Is(err, sql.ErrNoRows) {
		return x, ErrNotFound
	}
	x.State = "idle"
	if ended != "" {
		x.State = "ended"
	}
	return x, err
}

// SessionHead is a session, live or ended, with the names of its task and
// project, for the page of its whole conversation.
func (s *Store) SessionHead(ctx context.Context, id string) (Session, error) {
	var x Session
	var ended string
	err := s.db.QueryRowContext(ctx, `SELECT x.id, x.agent, x.role, coalesce(x.task_id, ''), coalesce(t.name, ''), coalesce(x.project_id, ''),
		coalesce(p.name, ''), coalesce(x.transcript, ''), x.state, x.state_at, coalesce(x.ended_at, ''), coalesce(x.pane, ''), coalesce(x.plan_id, 0)
		FROM sessions x LEFT JOIN tasks t ON t.id = x.task_id LEFT JOIN projects p ON p.id = x.project_id WHERE x.id = ?`, id).
		Scan(&x.ID, &x.Agent, &x.Role, &x.TaskID, &x.TaskName, &x.ProjectID, &x.ProjectName, &x.Transcript, &x.State, &x.StateAt, &ended, &x.Pane, &x.PlanID)
	if errors.Is(err, sql.ErrNoRows) {
		return x, ErrNotFound
	}
	if ended != "" {
		x.State = "ended"
	}
	return x, err
}
