package main

import (
	"context"
	"strings"
)

type SearchHit struct {
	Source      string `json:"source"`
	Ref         string `json:"ref"`
	Title       string `json:"title"`
	Snippet     string `json:"snippet"`
	ProjectID   string `json:"project_id"`
	ProjectName string `json:"project"`
	TaskID      string `json:"task_id"`
	TaskName    string `json:"task"`
}

type SearchFilter struct {
	ProjectID string
	TaskID    string
	Source    string
	Limit     int
	// Words of context around the match (FTS5 allows up to 64); 0 means 16.
	Context int
	// Marks keeps the match markers as markStart/markEnd for the panel to
	// highlight; otherwise matches are shown as «match», as the CLI prints them.
	Marks bool
}

// Private-use characters: they cannot come from anything typed into iwork in
// practice, so the panel can turn them into <mark> after escaping the text.
const (
	markStart = "\uE000"
	markEnd   = "\uE001"
)

// ftsQuery turns what someone typed into an FTS5 query: every word must
// appear, each quoted so punctuation is a word and not syntax, and the last
// one matched as a prefix, so a half-typed word still finds things.
func ftsQuery(q string) string {
	words := strings.Fields(q)
	for i, w := range words {
		words[i] = `"` + strings.ReplaceAll(w, `"`, `""`) + `"`
		if i == len(words)-1 {
			words[i] += "*"
		}
	}
	return strings.Join(words, " ")
}

func (s *Store) Search(ctx context.Context, q string, f SearchFilter) ([]SearchHit, error) {
	match := ftsQuery(q)
	if match == "" {
		return nil, invalidf("nothing to search for")
	}
	where := []string{"search MATCH ?"}
	args := []any{match}
	if f.ProjectID != "" {
		where = append(where, "x.project_id = ?")
		args = append(args, f.ProjectID)
	}
	if f.TaskID != "" {
		where = append(where, "x.task_id = ?")
		args = append(args, f.TaskID)
	}
	if f.Source != "" {
		where = append(where, "x.source = ?")
		args = append(args, f.Source)
	}
	if f.Limit <= 0 {
		f.Limit = 50
	}
	if f.Context <= 0 {
		f.Context = 16
	}
	f.Context = min(f.Context, 64)
	args = append([]any{markStart, markEnd, f.Context}, args...)
	args = append(args, f.Limit)
	// A revoked or replaced entry stays findable, labelled so it is not taken
	// for a standing decision.
	rows, err := s.db.QueryContext(ctx, `SELECT x.source, x.ref,
		x.title || CASE WHEN le.kind = 'decision' OR le.status != 'active' THEN ' d' || le.id ELSE '' END
			|| CASE WHEN le.status != 'active' THEN ', ' || le.status ELSE '' END,
		snippet(search, 1, ?, ?, '…', ?),
		coalesce(x.project_id, ''), coalesce(p.name, ''), coalesce(x.task_id, ''), coalesce(t.name, '')
		FROM search x LEFT JOIN projects p ON p.id = x.project_id LEFT JOIN tasks t ON t.id = x.task_id
		LEFT JOIN log_entries le ON x.source = 'log' AND le.id = CAST(x.ref AS INTEGER)
		WHERE `+strings.Join(where, " AND ")+` ORDER BY bm25(search) LIMIT ?`, args...)
	if err != nil {
		return nil, invalidf("search failed: %v", err)
	}
	defer rows.Close()
	var out []SearchHit
	for rows.Next() {
		var h SearchHit
		if err := rows.Scan(&h.Source, &h.Ref, &h.Title, &h.Snippet, &h.ProjectID, &h.ProjectName, &h.TaskID, &h.TaskName); err != nil {
			return nil, err
		}
		h.Snippet = oneline(h.Snippet)
		if !f.Marks {
			h.Snippet = strings.NewReplacer(markStart, "«", markEnd, "»").Replace(h.Snippet)
		}
		out = append(out, h)
	}
	return out, rows.Err()
}
