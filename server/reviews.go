package main

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// A PR review is one batch of comments on a task's pull request: collected
// until they go quiet, triaged by a headless agent into a document, then handed
// to the task's executor, which makes the final call.

type PRComment struct {
	ID        string `json:"id"`
	Repo      string `json:"repo"`
	Number    int    `json:"number"`
	Kind      string `json:"kind"`
	Author    string `json:"author"`
	Bot       bool   `json:"bot"`
	Body      string `json:"body"`
	URL       string `json:"url"`
	Path      string `json:"path,omitempty"`
	Line      int    `json:"line,omitempty"`
	CommitOID string `json:"commit,omitempty"`
	State     string `json:"state,omitempty"`
	CreatedAt string `json:"created_at"`
	// EditedAt is set on an edited version, which is a comment of its own.
	EditedAt string `json:"edited_at,omitempty"`
}

type Escalation struct {
	ID             string `json:"id"`
	Question       string `json:"question"`
	Recommendation string `json:"recommendation,omitempty"`
}

type PRReview struct {
	ID       int64  `json:"id"`
	TaskID   string `json:"task_id"`
	TaskName string `json:"task"`
	Repo     string `json:"repo"`
	Number   int    `json:"number"`
	Title    string `json:"title"`
	URL      string `json:"url"`
	HeadOID  string `json:"head_oid"`
	State    string `json:"state"`
	// Kind is comments (triaged), or ci, conflict or queue: an event told as is.
	Kind        string       `json:"kind"`
	AgentType   string       `json:"agent_type"`
	Model       string       `json:"model"`
	Effort      string       `json:"effort"`
	DocPath     string       `json:"doc_path"`
	Summary     string       `json:"summary"`
	Fix         int          `json:"fix"`
	Decline     int          `json:"decline"`
	Escalate    int          `json:"escalate"`
	Escalations []Escalation `json:"escalations"`
	Note        string       `json:"note"`
	Attempts    int          `json:"attempts"`
	CostUSD     float64      `json:"cost_usd"`
	DurationMS  int64        `json:"duration_ms"`
	SessionID   string       `json:"session_id"`
	MessageID   int64        `json:"message_id"`
	// MessageState is the hand-off message's: queued until the executor's
	// turn ends, then delivered.
	MessageState string `json:"message_state"`
	CreatedAt    string `json:"created_at"`
	LastComment  string `json:"last_comment"`
	StartedAt    string `json:"started_at"`
	FinishedAt   string `json:"finished_at"`
	DeliveredAt  string `json:"delivered_at"`
	UpdatedAt    string `json:"updated_at"`
	Count        int    `json:"comments"`
	// Round is its place among its PR's reviews on the page, from 1.
	Round    int         `json:"-"`
	Comments []PRComment `json:"-"`
}

const prReviewCols = `r.id, r.task_id, t.name, r.repo, r.number, coalesce(pr.title, ''), coalesce(pr.url, ''), r.head_oid, r.state, r.kind,
	r.agent_type, r.model, r.effort, r.doc_path, r.summary, r.fix, r.decline, r.escalate, r.escalations, r.note, r.attempts,
	coalesce(r.cost_usd, 0), coalesce(r.duration_ms, 0), coalesce(r.session_id, ''), coalesce(r.message_id, 0), coalesce(m.state, ''),
	r.created_at, r.last_comment, coalesce(r.started_at, ''), coalesce(r.finished_at, ''), coalesce(m.delivered_at, r.delivered_at, ''), r.updated_at,
	(SELECT count(*) FROM pr_comments c WHERE c.review_id = r.id)`

const prReviewFrom = ` FROM pr_reviews r JOIN tasks t ON t.id = r.task_id
	LEFT JOIN pull_requests pr ON pr.repo = r.repo COLLATE NOCASE AND pr.number = r.number
	LEFT JOIN session_messages m ON m.id = r.message_id`

func scanPRReview(row interface{ Scan(...any) error }) (PRReview, error) {
	var r PRReview
	var esc string
	err := row.Scan(&r.ID, &r.TaskID, &r.TaskName, &r.Repo, &r.Number, &r.Title, &r.URL, &r.HeadOID, &r.State, &r.Kind,
		&r.AgentType, &r.Model, &r.Effort, &r.DocPath, &r.Summary, &r.Fix, &r.Decline, &r.Escalate, &esc, &r.Note, &r.Attempts,
		&r.CostUSD, &r.DurationMS, &r.SessionID, &r.MessageID, &r.MessageState,
		&r.CreatedAt, &r.LastComment, &r.StartedAt, &r.FinishedAt, &r.DeliveredAt, &r.UpdatedAt, &r.Count)
	_ = json.Unmarshal([]byte(esc), &r.Escalations)
	return r, err
}

type PRReviewFilter struct {
	TaskID string
	Limit  int
}

// PRReviews are the newest reviews first, each with its comments.
func (s *Store) PRReviews(ctx context.Context, f PRReviewFilter) ([]PRReview, error) {
	q := "SELECT " + prReviewCols + prReviewFrom
	var args []any
	if f.TaskID != "" {
		q += " WHERE r.task_id = ?"
		args = append(args, f.TaskID)
	}
	q += " ORDER BY r.created_at DESC, r.id DESC"
	if f.Limit > 0 {
		q += " LIMIT ?"
		args = append(args, f.Limit)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	var out []PRReview
	for rows.Next() {
		r, err := scanPRReview(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}
	ids := make([]any, len(out))
	at := map[int64]int{}
	for i, r := range out {
		ids[i], at[r.ID] = r.ID, i
	}
	cs, err := s.commentsOf(ctx, "review_id IN ("+strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")+")", ids...)
	if err != nil {
		return nil, err
	}
	for _, c := range cs {
		out[at[c.review]].Comments = append(out[at[c.review]].Comments, c.PRComment)
	}
	return out, nil
}

func (s *Store) PRReview(ctx context.Context, id int64) (PRReview, error) {
	r, err := scanPRReview(s.db.QueryRowContext(ctx, "SELECT "+prReviewCols+prReviewFrom+" WHERE r.id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, err
	}
	r.Comments, err = s.reviewComments(ctx, id)
	return r, err
}

func (s *Store) reviewComments(ctx context.Context, id int64) ([]PRComment, error) {
	cs, err := s.commentsOf(ctx, "review_id = ?", id)
	out := make([]PRComment, len(cs))
	for i, c := range cs {
		out[i] = c.PRComment
	}
	return out, err
}

type reviewComment struct {
	PRComment
	review int64
}

func (s *Store) commentsOf(ctx context.Context, where string, args ...any) ([]reviewComment, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, repo, number, kind, author, bot, body, url, path, coalesce(line, 0), commit_oid, state, created_at, edited_at, review_id
		FROM pr_comments WHERE `+where+` ORDER BY created_at, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []reviewComment
	for rows.Next() {
		var c reviewComment
		if err := rows.Scan(&c.ID, &c.Repo, &c.Number, &c.Kind, &c.Author, &c.Bot, &c.Body, &c.URL, &c.Path, &c.Line, &c.CommitOID, &c.State, &c.CreatedAt, &c.EditedAt, &c.review); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ActiveReviews counts the reviews still on their way to an executor, and
// the failed ones, which need the operator.
func (s *Store) ActiveReviews(ctx context.Context) int {
	var n int
	_ = s.db.QueryRowContext(ctx, `SELECT count(*) FROM pr_reviews WHERE state IN ('collecting','triaging','ready','delivering','held','failed')`).Scan(&n)
	return n
}

// watchedPR is an open pull request of an active task, as the comment watch
// sees it.
type watchedPR struct {
	TaskID    string
	ProjectID string
	Repo      string
	Number    int
	HeadOID   string
	UpdatedAt string
	PolledAt  string
	// Collecting: a review of it is gathering comments, so it is polled often.
	Collecting bool
}

func (s *Store) watchedPRs(ctx context.Context) ([]watchedPR, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT tp.task_id, coalesce(t.project_id, ''), pr.repo, pr.number, coalesce(pr.head_oid, ''), pr.updated_at,
			coalesce(w.polled_at, ''),
			EXISTS(SELECT 1 FROM pr_reviews r WHERE r.repo = pr.repo AND r.number = pr.number AND r.state = 'collecting')
		FROM task_prs tp
		JOIN tasks t ON t.id = tp.task_id AND t.status = 'active'
		JOIN task_locations l ON l.task_id = t.id AND l.removed_at IS NULL AND l.server_id = ?
		JOIN pull_requests pr ON pr.repo = tp.repo AND pr.number = tp.number
		LEFT JOIN pr_watch w ON w.repo = pr.repo AND w.number = pr.number
		WHERE tp.unlinked_at IS NULL AND pr.state = 'open'
		ORDER BY pr.updated_at DESC`, s.Self)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []watchedPR
	for rows.Next() {
		var w watchedPR
		if err := rows.Scan(&w.TaskID, &w.ProjectID, &w.Repo, &w.Number, &w.HeadOID, &w.UpdatedAt, &w.PolledAt, &w.Collecting); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// recordPRComments keeps what a poll of one PR saw. Comments from before the
// watch began are history, the operator's own (which is also how the agents'
// replies are posted) and empty reviews are kept but skipped; the rest join
// the PR's collecting review, which starts with the first of them.
func (s *Store) recordPRComments(ctx context.Context, w watchedPR, viewer string, ignore map[string]bool, cs []PRComment) (added int, err error) {
	now := s.now()
	at := now.UTC().Format(time.RFC3339)
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO pr_watch(repo, number, since) VALUES(?,?,?) ON CONFLICT DO NOTHING`,
			w.Repo, w.Number, now.Add(-reviewHistory).UTC().Format(time.RFC3339)); err != nil {
			return err
		}
		var since string
		if err := tx.QueryRowContext(ctx, `SELECT since FROM pr_watch WHERE repo = ? AND number = ?`, w.Repo, w.Number).Scan(&since); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE pr_watch SET polled_at = ? WHERE repo = ? AND number = ?`, at, w.Repo, w.Number); err != nil {
			return err
		}
		var fresh []string
		for _, c := range cs {
			skipped := ""
			switch {
			case strings.TrimSpace(c.Body) == "":
				skipped = "empty"
			case viewer != "" && strings.EqualFold(c.Author, viewer):
				skipped = "own"
			case ignore[strings.ToLower(c.Author)]:
				skipped = "ignored"
			case cmp.Or(c.EditedAt, c.CreatedAt) < since:
				skipped = "history"
			}
			id := c.ID
			if c.EditedAt != "" {
				id += "@" + c.EditedAt
			}
			var line any
			if c.Line > 0 {
				line = c.Line
			}
			res, err := tx.ExecContext(ctx, `INSERT INTO pr_comments(id, repo, number, kind, author, bot, body, url, path, line, commit_oid, state, created_at, edited_at, seen_at, skipped)
				VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING`,
				id, w.Repo, w.Number, c.Kind, c.Author, c.Bot, c.Body, c.URL, c.Path, line, c.CommitOID, c.State, c.CreatedAt, c.EditedAt, at, skipped)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 1 && skipped == "" {
				fresh = append(fresh, id)
			}
		}
		if len(fresh) == 0 {
			return nil
		}
		added = len(fresh)
		var id int64
		err := tx.QueryRowContext(ctx, `SELECT id FROM pr_reviews WHERE task_id = ? AND repo = ? AND number = ? AND state = 'collecting'`,
			w.TaskID, w.Repo, w.Number).Scan(&id)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			res, err := tx.ExecContext(ctx, `INSERT INTO pr_reviews(task_id, repo, number, head_oid, state, created_at, last_comment, updated_at)
				VALUES(?,?,?,?, 'collecting', ?,?,?)`, w.TaskID, w.Repo, w.Number, w.HeadOID, at, at, at)
			if err != nil {
				return err
			}
			id, _ = res.LastInsertId()
		case err != nil:
			return err
		default:
			if _, err := tx.ExecContext(ctx, `UPDATE pr_reviews SET last_comment = ?, updated_at = ?, head_oid = coalesce(nullif(?, ''), head_oid) WHERE id = ?`, at, at, w.HeadOID, id); err != nil {
				return err
			}
		}
		for _, cid := range fresh {
			if _, err := tx.ExecContext(ctx, `UPDATE pr_comments SET review_id = ? WHERE id = ?`, id, cid); err != nil {
				return err
			}
		}
		return s.change(ctx, tx, "review", w.ProjectID, w.TaskID)
	})
	return added, err
}

// prWatch is what was last told about a PR's state.
type prWatch struct {
	Seen, Conflict, Queued bool
	CIOID, LeftQueueAt     string
	// CISig is the failing checks last told, with their verdicts.
	CISig string
}

func (s *Store) prWatchState(ctx context.Context, w watchedPR) (prWatch, error) {
	var st prWatch
	var left sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT seen, ci_oid, ci_sig, conflict, queued, left_queue_at FROM pr_watch WHERE repo = ? AND number = ?`, w.Repo, w.Number).
		Scan(&st.Seen, &st.CIOID, &st.CISig, &st.Conflict, &st.Queued, &left)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	st.LeftQueueAt = left.String
	return st, err
}

func (s *Store) setPRWatchState(ctx context.Context, w watchedPR, st prWatch) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO pr_watch(repo, number, since, seen, ci_oid, ci_sig, conflict, queued, left_queue_at) VALUES(?,?,?,1,?,?,?,?,?)
		ON CONFLICT(repo, number) DO UPDATE SET seen = 1, ci_oid = excluded.ci_oid, ci_sig = excluded.ci_sig, conflict = excluded.conflict, queued = excluded.queued, left_queue_at = excluded.left_queue_at`,
		w.Repo, w.Number, s.now().Add(-reviewHistory).UTC().Format(time.RFC3339), st.CIOID, st.CISig, st.Conflict, st.Queued, nullable(st.LeftQueueAt))
	return err
}

// addPREvent records an event to hand on to the PR's task, ready at once.
func (s *Store) addPREvent(ctx context.Context, w watchedPR, kind, head, summary string) error {
	at := s.at()
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO pr_reviews(task_id, repo, number, head_oid, state, kind, summary, created_at, last_comment, finished_at, updated_at)
			VALUES(?,?,?,?, 'ready', ?,?,?,?,?,?)`, w.TaskID, w.Repo, w.Number, head, kind, summary, at, at, at, at); err != nil {
			return err
		}
		return s.change(ctx, tx, "review", w.ProjectID, w.TaskID)
	})
}

// queuedHandOffs are this machine's hand-offs whose message still waits for
// the agent's turn to end.
func (s *Store) queuedHandOffs(ctx context.Context) ([]int64, error) {
	return s.reviewIDs(ctx, `SELECT id FROM pr_reviews WHERE state = 'delivered'
		AND EXISTS(SELECT 1 FROM session_messages m WHERE m.id = pr_reviews.message_id AND m.state = 'queued')`+reviewHere+` ORDER BY id`, s.Self)
}

// touchReview marks a try that changed nothing, for the retry's backoff.
func (s *Store) touchReview(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE pr_reviews SET updated_at = ? WHERE id = ?`, s.at(), id)
	return err
}

// markPolled notes a poll of a PR whose answer held nothing to keep, so a PR
// GitHub no longer shows is not asked again every round.
func (s *Store) markPolled(ctx context.Context, w watchedPR) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO pr_watch(repo, number, since, polled_at) VALUES(?,?,?,?)
		ON CONFLICT(repo, number) DO UPDATE SET polled_at = excluded.polled_at`,
		w.Repo, w.Number, s.now().Add(-reviewHistory).UTC().Format(time.RFC3339), s.at())
	return err
}

// reviewMove changes a review's state when it is in one of from, and says
// whether it did; set holds the other columns to write with it.
func (s *Store) reviewMove(ctx context.Context, id int64, from []string, to string, set map[string]any) (bool, error) {
	at := s.at()
	cols := []string{"state = ?", "updated_at = ?"}
	args := []any{to, at}
	for k, v := range set {
		cols = append(cols, k+" = ?")
		args = append(args, v)
	}
	q := "UPDATE pr_reviews SET " + strings.Join(cols, ", ") + " WHERE id = ?"
	args = append(args, id)
	if len(from) > 0 {
		q += " AND state IN (" + strings.TrimSuffix(strings.Repeat("?,", len(from)), ",") + ")"
		for _, f := range from {
			args = append(args, f)
		}
	}
	moved := false
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, q, args...)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if moved = n == 1; !moved {
			return nil
		}
		var task, project string
		_ = tx.QueryRowContext(ctx, `SELECT r.task_id, coalesce(t.project_id, '') FROM pr_reviews r JOIN tasks t ON t.id = r.task_id WHERE r.id = ?`, id).Scan(&task, &project)
		return s.change(ctx, tx, "review", project, task)
	})
	return moved, err
}

// reviewHere keeps to the reviews of tasks on this machine: the database may
// be shared, and only the machine with the worktree can triage or hand on.
const reviewHere = ` AND EXISTS(SELECT 1 FROM task_locations l WHERE l.task_id = pr_reviews.task_id AND l.removed_at IS NULL AND l.server_id = ?)`

// dueReviews are the collecting reviews whose last comment came quiet ago.
func (s *Store) dueReviews(ctx context.Context, quiet time.Duration) ([]int64, error) {
	return s.reviewIDs(ctx, `SELECT id FROM pr_reviews WHERE state = 'collecting' AND last_comment <= ?`+reviewHere+` ORDER BY id`,
		s.now().Add(-quiet).UTC().Format(time.RFC3339), s.Self)
}

// handOffs are the reviews to hand on: triaged ones at once, held ones once
// the last try is a while ago.
func (s *Store) handOffs(ctx context.Context, retry time.Duration) ([]int64, error) {
	return s.reviewIDs(ctx, `SELECT id FROM pr_reviews WHERE (state = 'ready' OR (state = 'held' AND updated_at <= ?))`+reviewHere+` ORDER BY id`,
		s.now().Add(-retry).UTC().Format(time.RFC3339), s.Self)
}

func (s *Store) reviewIDs(ctx context.Context, q string, args ...any) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// dropClosedReviews ends the reviews of PRs that are no longer open: nothing
// is left to fix on a merged or closed PR.
func (s *Store) dropClosedReviews(ctx context.Context) error {
	ids, err := s.reviewIDs(ctx, `SELECT r.id FROM pr_reviews r JOIN pull_requests pr ON pr.repo = r.repo COLLATE NOCASE AND pr.number = r.number
		WHERE r.state IN ('collecting','held') AND pr.state <> 'open'`)
	for _, id := range ids {
		if _, err := s.reviewMove(ctx, id, []string{"collecting", "held"}, "dropped", map[string]any{"note": "the pull request is no longer open"}); err != nil {
			return err
		}
	}
	return err
}

// resetTriaging puts back what this server left half done when it stopped.
func (s *Store) resetTriaging(ctx context.Context) error {
	ids, err := s.reviewIDs(ctx, `SELECT id FROM pr_reviews WHERE state = 'triaging'`+reviewHere, s.Self)
	for _, id := range ids {
		if _, err := s.reviewMove(ctx, id, []string{"triaging"}, "collecting", map[string]any{"note": "the server restarted during its triage"}); err != nil {
			return err
		}
	}
	held, err := s.reviewIDs(ctx, `SELECT id FROM pr_reviews WHERE state = 'delivering'`+reviewHere, s.Self)
	for _, id := range held {
		if _, err := s.reviewMove(ctx, id, []string{"delivering"}, "held", map[string]any{"note": "the server restarted while handing it on"}); err != nil {
			return err
		}
	}
	return err
}
