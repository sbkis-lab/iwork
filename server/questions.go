package main

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"
)

// A question an agent has for the operator is an item of its own, so it stays
// until it is answered: a new turn does not throw it away, and nothing shown to
// the operator is something the agent already got an answer to. It is closed
// when the classifier sees the operator's message or the agent's own work
// settle it, when the agent says so (iwork answered), from the panel, when a new
// prompt arrives with classification off (assumed), or when its task closes.

const (
	questionOpen      = "open"
	questionAnswered  = "answered"
	questionDismissed = "dismissed"

	byInSession = "in_session"
	byPanel     = "panel"
	byAgent     = "agent"
	byAssumed   = "assumed"
	byTaskClose = "task_closed"

	maxOpenQuestions = 20
	// assumedShown is how long a question assumed answered stays on its task's page.
	assumedShown = 24 * time.Hour
)

type QuestionItem struct {
	ID             int64  `json:"id"`
	SessionID      string `json:"session"`
	TaskID         string `json:"task_id,omitempty"`
	TaskName       string `json:"task,omitempty"`
	ProjectID      string `json:"project_id,omitempty"`
	ProjectName    string `json:"project,omitempty"`
	Text           string `json:"text"`
	Recommendation string `json:"recommendation,omitempty"`
	// Source is agent (iwork ask) or classifier.
	Source     string `json:"source"`
	State      string `json:"state"`
	Resolution string `json:"resolution,omitempty"`
	Note       string `json:"note,omitempty"`
	TurnKey    string `json:"turn,omitempty"`
	CreatedAt  string `json:"created_at"`
	ResolvedAt string `json:"resolved_at,omitempty"`
	// Ended is whether the session it was asked in is no longer running.
	Ended bool `json:"session_ended,omitempty"`
}

// Ref is how the agent names it: q12.
func (q QuestionItem) Ref() string { return "q" + strconv.FormatInt(q.ID, 10) }

func (q QuestionItem) attentionSource() string {
	if q.Source == "classifier" {
		return srcClassifier
	}
	return srcExplicit
}

// ResolvedLabel says how it was closed, for the page.
func (q QuestionItem) ResolvedLabel() string {
	switch q.Resolution {
	case byInSession:
		return "answered in the session"
	case byPanel:
		if q.State == questionDismissed {
			return "dismissed"
		}
		return "marked answered"
	case byAgent:
		return "marked answered by the agent"
	case byAssumed:
		return "probably answered by your next prompt"
	case byTaskClose:
		return "dismissed when its task closed"
	}
	return q.State
}

func parseQuestionRef(s string) (int64, bool) {
	n, err := strconv.ParseInt(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), "q"), 10, 64)
	return n, err == nil && n > 0
}

type QuestionFilter struct {
	SessionID  string
	SessionIDs []string
	TaskID     string
	// ProjectID with NoTask is a project's own: the master's, not its tasks'.
	ProjectID string
	NoTask    bool
	// Resolved selects the questions assumed answered since AssumedSince
	// instead of the open ones.
	Resolved     bool
	AssumedSince string
	ID           int64
}

const questionCols = `q.id, q.session_id, coalesce(q.task_id, ''), coalesce(t.name, ''), coalesce(q.project_id, ''), coalesce(p.name, ''), q.text, q.recommendation,
	q.source, q.state, q.resolution, q.note, q.turn_key, q.created_at, coalesce(q.resolved_at, ''), (x.ended_at IS NOT NULL)`

const questionFrom = ` FROM session_questions q JOIN sessions x ON x.id = q.session_id LEFT JOIN tasks t ON t.id = q.task_id LEFT JOIN projects p ON p.id = q.project_id`

func scanQuestion(rows interface{ Scan(...any) error }) (QuestionItem, error) {
	var q QuestionItem
	err := rows.Scan(&q.ID, &q.SessionID, &q.TaskID, &q.TaskName, &q.ProjectID, &q.ProjectName, &q.Text, &q.Recommendation, &q.Source, &q.State,
		&q.Resolution, &q.Note, &q.TurnKey, &q.CreatedAt, &q.ResolvedAt, &q.Ended)
	return q, err
}

// OpenQuestions are the open questions the filter selects, oldest first.
func (s *Store) OpenQuestions(ctx context.Context, f QuestionFilter) ([]QuestionItem, error) {
	where := []string{"q.state = 'open'"}
	var args []any
	if f.Resolved {
		where = []string{"q.resolution = 'assumed'", "q.resolved_at >= ?"}
		args = append(args, f.AssumedSince)
	}
	if f.ID > 0 {
		where, args = append(where, "q.id = ?"), append(args, f.ID)
	}
	if f.SessionID != "" {
		where, args = append(where, "q.session_id = ?"), append(args, f.SessionID)
	}
	if len(f.SessionIDs) > 0 {
		where = append(where, "q.session_id IN ("+placeholders(len(f.SessionIDs))+")")
		for _, id := range f.SessionIDs {
			args = append(args, id)
		}
	}
	if f.TaskID != "" {
		where, args = append(where, "q.task_id = ?"), append(args, f.TaskID)
	}
	if f.ProjectID != "" {
		where, args = append(where, "q.project_id = ?"), append(args, f.ProjectID)
	}
	if f.NoTask {
		where = append(where, "q.task_id IS NULL")
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+questionCols+questionFrom+" WHERE "+strings.Join(where, " AND ")+" ORDER BY q.id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QuestionItem
	for rows.Next() {
		q, err := scanQuestion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

// Question is one question, open or not.
func (s *Store) Question(ctx context.Context, id int64) (QuestionItem, error) {
	q, err := scanQuestion(s.db.QueryRowContext(ctx, "SELECT "+questionCols+questionFrom+" WHERE q.id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return q, ErrNotFound
	}
	return q, err
}

// AddQuestion opens a question for the operator in a session. Asking what is
// already open in that session again opens nothing new and returns the one
// there.
func (s *Store) AddQuestion(ctx context.Context, sessionID, text, recommendation, source, turnKey string) (QuestionItem, bool, error) {
	text, recommendation = tidy(text, maxQuestionText), tidy(recommendation, maxQuestionText)
	if text == "" {
		return QuestionItem{}, false, invalidf("a question is empty")
	}
	projectID, taskID, err := s.sessionScope(ctx, sessionID)
	if err != nil {
		return QuestionItem{}, false, err
	}
	var id int64
	created := false
	err = s.tx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id, text FROM session_questions WHERE session_id = ? AND state = 'open'`, sessionID)
		if err != nil {
			return err
		}
		n := 0
		for rows.Next() {
			var qid int64
			var t string
			if err := rows.Scan(&qid, &t); err != nil {
				rows.Close()
				return err
			}
			n++
			if sameQuestion(t, text) {
				id = qid
			}
		}
		rows.Close()
		if id != 0 {
			return nil
		}
		if n >= maxOpenQuestions {
			return invalidf("this session already has %d open questions; close some first", n)
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO session_questions(session_id, task_id, project_id, text, recommendation, source, turn_key, created_at)
			VALUES(?,?,?,?,?,?,?,?)`, sessionID, nullable(taskID), nullable(projectID), text, recommendation, source, turnKey, s.at())
		if err != nil {
			return err
		}
		id, _ = res.LastInsertId()
		created = true
		return s.change(ctx, tx, "session", projectID, taskID)
	})
	if err != nil {
		return QuestionItem{}, false, err
	}
	q, err := s.Question(ctx, id)
	return q, created, err
}

func sameQuestion(a, b string) bool {
	norm := func(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }
	return norm(a) == norm(b)
}

// StampQuestionTurn names the turn that ended with the questions the agent asked
// during it.
func (s *Store) StampQuestionTurn(ctx context.Context, sessionID, turnKey string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE session_questions SET turn_key = ? WHERE session_id = ? AND turn_key = '' AND state = 'open'`, turnKey, sessionID)
	return err
}

// CloseQuestions closes the open questions among ids, or every open one of
// sessionID or taskID when ids is empty, and says how many it closed. state is
// answered or dismissed and by says how.
func (s *Store) CloseQuestions(ctx context.Context, f QuestionFilter, ids []int64, state, by, note string) (int, error) {
	where := []string{"state = 'open'"}
	var args []any
	switch {
	case len(ids) > 0:
		where = append(where, "id IN ("+placeholders(len(ids))+")")
		for _, id := range ids {
			args = append(args, id)
		}
		if f.SessionID != "" {
			where, args = append(where, "session_id = ?"), append(args, f.SessionID)
		}
	case f.SessionID != "":
		where, args = append(where, "session_id = ?"), append(args, f.SessionID)
	case f.TaskID != "":
		where, args = append(where, "task_id = ?"), append(args, f.TaskID)
	default:
		return 0, invalidf("close which questions")
	}
	n := 0
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var err error
		if n, err = s.closeQuestions(ctx, tx, strings.Join(where, " AND "), args, state, by, note); err != nil {
			return err
		}
		return nil
	})
	return n, err
}

func (s *Store) closeQuestions(ctx context.Context, tx *sql.Tx, where string, args []any, state, by, note string) (int, error) {
	type scope struct{ p, t string }
	seen := map[scope]bool{}
	rows, err := tx.QueryContext(ctx, `SELECT coalesce(project_id, ''), coalesce(task_id, '') FROM session_questions WHERE `+where, args...)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var sc scope
		if err := rows.Scan(&sc.p, &sc.t); err != nil {
			rows.Close()
			return 0, err
		}
		seen[sc] = true
	}
	rows.Close()
	if len(seen) == 0 {
		return 0, nil
	}
	res, err := tx.ExecContext(ctx, `UPDATE session_questions SET state = ?, resolution = ?, note = ?, resolved_at = ? WHERE `+where,
		append([]any{state, by, tidy(note, maxShortText), s.at()}, args...)...)
	if err != nil {
		return 0, err
	}
	for sc := range seen {
		if err := s.change(ctx, tx, "session", sc.p, sc.t); err != nil {
			return 0, err
		}
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// QuestionsAssumed lists the questions assumed answered since a time, for the
// task's page.
func (s *Store) QuestionsAssumed(ctx context.Context, taskID string) []QuestionItem {
	since := s.now().Add(-assumedShown).UTC().Format(time.RFC3339)
	qs, _ := s.OpenQuestions(ctx, QuestionFilter{TaskID: taskID, Resolved: true, AssumedSince: since})
	return qs
}
