package main

import (
	"context"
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
