package main

import (
	"context"
	"database/sql"
	"regexp"
	"strings"
	"time"
)

// TodoKinds are what a todo can be. A todo may also have none: older clients
// create unsorted ones, and that stays a valid state.
var TodoKinds = []struct{ Name, Meaning string }{
	{"fix", "something is broken or wrong and needs correcting"},
	{"improve", "it works, but should be better: a refactor, speed, polish"},
	{"check", "look at or verify something later, often once a PR merges or ships"},
	{"decide", "a question for the operator to settle"},
}

func todoKind(k string) (string, error) {
	k = strings.ToLower(strings.TrimSpace(k))
	if k == "" || k == "unsorted" {
		return "", nil
	}
	for _, x := range TodoKinds {
		if x.Name == k {
			return k, nil
		}
	}
	return "", invalidf("a todo's kind is fix, improve, check, decide or unsorted, not '%s'", k)
}

// A gate holds an open todo back until something happens: a PR merges
// (merge), is in a published release (deploy), a date comes (date), or
// someone says so (manual).
type TodoGate struct {
	Kind     string `json:"kind"`
	Repo     string `json:"repo,omitempty"`
	Number   int    `json:"number,omitempty"`
	Date     string `json:"date,omitempty"`
	Text     string `json:"text"`
	OpenedAt string `json:"opened_at,omitempty"`
	OpenedBy string `json:"opened_by,omitempty"`
}

func (g TodoGate) PR() PRRef { return PRRef{g.Repo, g.Number} }

// number is the PR number as the column holds it: NULL when the gate has none.
func (g TodoGate) number() any {
	if g.Number > 0 {
		return g.Number
	}
	return nil
}

// Until is what the gate waits for, in words.
func (g TodoGate) Until() string {
	switch g.Kind {
	case "merge":
		return g.PR().String() + " to merge"
	case "deploy":
		return g.PR().String() + " to be released"
	case "date":
		return g.Date
	}
	return "\"" + g.Text + "\""
}

// Opened says what happened, once it has.
func (g TodoGate) Opened() string {
	what := ""
	switch g.Kind {
	case "merge":
		what = g.PR().String() + " merged"
	case "deploy":
		what = g.PR().String() + " was released"
	case "date":
		what = g.Date + " came"
	default:
		what = "\"" + g.Text + "\""
	}
	if g.OpenedBy == "operator" || g.OpenedBy == "agent" {
		what += ", opened by the " + g.OpenedBy
	}
	return what
}

// key groups the todos waiting on the same thing.
func (g TodoGate) key() string {
	switch g.Kind {
	case "merge", "deploy":
		return g.Kind + " " + strings.ToLower(g.PR().String())
	case "date":
		return "date " + g.Date
	}
	return "manual " + strings.ToLower(g.Text)
}

// Waiting is an open todo whose gate has not opened: it cannot be queued.
func (d Todo) Waiting() bool { return d.Status == "open" && d.Gate != nil && d.Gate.OpenedAt == "" }

// Ready is an open todo whose gate has opened: a follow-up that can be done now.
func (d Todo) Ready() bool { return d.Status == "open" && d.Gate != nil && d.Gate.OpenedAt != "" }

func waitingError(d Todo, verb string) error {
	return conflictf("%s is waiting on %s; it can be %s once that happens ('iwork gate open %s' opens it by hand)", d.Handle, d.Gate.Until(), verb, d.Handle)
}

var (
	gateDateRe = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
	gateMerge  = []string{"merges", "is merged", "gets merged", "merged"}
	gateDeploy = []string{"deploys", "is deployed", "gets deployed", "is released", "gets released", "ships", "is shipped"}
	gateLeadRe = regexp.MustCompile(`(?i)^(after|once|when)\s+`)
)

func startsWithPhrase(s string, phrases []string) bool {
	for _, p := range phrases {
		if s == p || strings.HasPrefix(s, p+" ") {
			return true
		}
	}
	return false
}

// parseGate reads --after as written: "<repo>#<N> merges" (or "is merged") is a
// merge gate, "<repo>#<N> deploys" (is deployed, is released, ships) a deploy
// gate, a YYYY-MM-DD a date gate, and anything else a manual one. The repo
// may still lack its owner.
func parseGate(text string) (TodoGate, error) {
	text = oneline(text)
	g := TodoGate{Kind: "manual", Text: text}
	if text == "" {
		return g, invalidf("--after needs a condition")
	}
	bare := strings.TrimSuffix(gateLeadRe.ReplaceAllString(text, ""), ".")
	if gateDateRe.MatchString(bare) {
		if _, err := time.Parse("2006-01-02", bare); err != nil {
			return g, invalidf("'%s' is not a date", bare)
		}
		g.Kind, g.Date = "date", bare
		return g, nil
	}
	first, rest, _ := strings.Cut(bare, " ")
	ref, ok := parsePRRef(first)
	if !ok {
		return g, nil
	}
	rest = strings.Join(strings.Fields(strings.ToLower(rest)), " ")
	switch {
	case startsWithPhrase(rest, gateMerge):
		g.Kind = "merge"
	case startsWithPhrase(rest, gateDeploy):
		g.Kind = "deploy"
	default:
		return g, nil
	}
	g.Repo, g.Number = ref.Repo, ref.Number
	return g, nil
}

// gateFor is the gate --after describes, its repo resolved to owner/name.
func (s *Store) gateFor(ctx context.Context, after, hint string) (TodoGate, error) {
	g, err := parseGate(after)
	if err != nil || g.Repo == "" {
		return g, err
	}
	if g.Repo, err = s.resolveRepo(ctx, g.Repo, hint); err != nil {
		return g, err
	}
	return g, nil
}

type NewTodo struct {
	Text string
	Kind string
	// After is the gate as written. GateRepo, when the caller knows it, is
	// the owner/name a repo#N in it means.
	After    string
	GateRepo string
}

// SetTodoKind sorts a todo, or with "" or "unsorted" unsorts it.
func (s *Store) SetTodoKind(ctx context.Context, sc Scope, handle, kind string, nth int) (Todo, error) {
	k, err := todoKind(kind)
	if err != nil {
		return Todo{}, err
	}
	t, err := s.ResolveTodo(ctx, sc, handle, nth)
	if err != nil {
		return Todo{}, err
	}
	return s.setTodoKind(ctx, t, k)
}

func (s *Store) setTodoKind(ctx context.Context, t Todo, k string) (Todo, error) {
	if err := s.tx(ctx, func(tx *sql.Tx) error { return s.setKindTx(ctx, tx, t, k) }); err != nil {
		return Todo{}, err
	}
	return s.TodoByID(ctx, t.ID)
}

func (s *Store) setKindTx(ctx context.Context, tx *sql.Tx, t Todo, k string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE todos SET kind = ? WHERE id = ?`, nullable(k), t.ID); err != nil {
		return err
	}
	return s.change(ctx, tx, "todo", t.ProjectID, t.TaskID)
}

// SetTodoGate gives an open todo a gate, replaces its gate, or with an empty
// after removes it. The new gate starts closed, and opens at once when what it
// waits for has happened already, as at creation. A todo that was queued is
// taken out of the queue: a waiting todo cannot be in it.
func (s *Store) SetTodoGate(ctx context.Context, sc Scope, handle, after, gateRepo string, nth int) (Todo, error) {
	t, err := s.ResolveTodo(ctx, sc, handle, nth)
	if err != nil {
		return Todo{}, err
	}
	return s.setTodoGate(ctx, t, after, gateRepo)
}

func (s *Store) setTodoGate(ctx context.Context, t Todo, after, gateRepo string) (Todo, error) {
	var g TodoGate
	if after = oneline(after); after != "" {
		var err error
		if g, err = s.gateFor(ctx, after, gateRepo); err != nil {
			return Todo{}, err
		}
	}
	if err := gateCheck(t, g); err != nil {
		return Todo{}, err
	}
	if err := s.tx(ctx, func(tx *sql.Tx) error { return s.setGateTx(ctx, tx, t, g) }); err != nil {
		return Todo{}, err
	}
	if g.Kind != "" {
		if _, err := s.OpenDueGates(ctx); err != nil {
			return Todo{}, err
		}
	}
	return s.TodoByID(ctx, t.ID)
}

// gateCheck says whether t may take g, which is the zero gate to clear it.
func gateCheck(t Todo, g TodoGate) error {
	switch {
	case t.Status != "open":
		return invalidf("%s is %s", t.Handle, t.Status)
	case g.Kind != "" && t.AssignedTaskID != "":
		return conflictf("%s is in progress in task %s; a gate holds back a todo that has not started", t.Handle, t.AssignedTaskName)
	}
	return nil
}

func (s *Store) setGateTx(ctx context.Context, tx *sql.Tx, t Todo, g TodoGate) error {
	if _, err := tx.ExecContext(ctx, `UPDATE todos SET gate_kind = ?, gate_repo = ?, gate_number = ?, gate_date = ?, gate_text = ?,
		gate_opened_at = NULL, gate_opened_by = NULL, queued_at = CASE WHEN ? THEN NULL ELSE queued_at END WHERE id = ?`,
		nullable(g.Kind), nullable(g.Repo), g.number(), nullable(g.Date), nullable(g.Text), g.Kind != "", t.ID); err != nil {
		return err
	}
	return s.change(ctx, tx, "todo", t.ProjectID, t.TaskID)
}

// OpenGate opens a todo's gate by hand, whatever its kind: the operator may
// know a deploy happened before any release says so. by is operator or agent.
func (s *Store) OpenGate(ctx context.Context, sc Scope, handle string, nth int, by string) (Todo, error) {
	t, err := s.ResolveTodo(ctx, sc, handle, nth)
	if err != nil {
		return Todo{}, err
	}
	return s.openGate(ctx, t, by)
}

func (s *Store) openGate(ctx context.Context, t Todo, by string) (Todo, error) {
	switch {
	case t.Gate == nil:
		return Todo{}, invalidf("%s has no gate", t.Handle)
	case t.Status != "open":
		return Todo{}, invalidf("%s is %s", t.Handle, t.Status)
	case t.Gate.OpenedAt != "":
		return Todo{}, conflictf("%s's gate opened on %s", t.Handle, localStamp(t.Gate.OpenedAt))
	}
	if err := s.openGates(ctx, []int64{t.ID}, by); err != nil {
		return Todo{}, err
	}
	return s.TodoByID(ctx, t.ID)
}

func (s *Store) openGates(ctx context.Context, ids []int64, by string) error {
	if len(ids) == 0 {
		return nil
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		now := s.at()
		for _, id := range ids {
			var project, task string
			err := tx.QueryRowContext(ctx, `UPDATE todos SET gate_opened_at = ?, gate_opened_by = ?
				WHERE id = ? AND gate_kind IS NOT NULL AND gate_opened_at IS NULL
				RETURNING coalesce(project_id, ''), coalesce(task_id, '')`, now, by, id).Scan(&project, &task)
			if err == sql.ErrNoRows {
				continue
			}
			if err != nil {
				return err
			}
			if err := s.change(ctx, tx, "todo", project, task); err != nil {
				return err
			}
		}
		return nil
	})
}

// OpenDueGates opens what the database can decide on its own: merge gates on
// a PR the sync has seen merged, and date gates whose day has come here. A
// deploy gate needs GitHub's releases (prsync.go).
func (s *Store) OpenDueGates(ctx context.Context) (int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT d.id FROM todos d
		WHERE d.status = 'open' AND d.gate_kind IS NOT NULL AND d.gate_opened_at IS NULL AND (
			(d.gate_kind = 'merge' AND EXISTS (SELECT 1 FROM pull_requests pr WHERE pr.repo = d.gate_repo AND pr.number = d.gate_number AND pr.state = 'merged'))
			OR (d.gate_kind = 'date' AND d.gate_date <= ?))`, s.now().Local().Format("2006-01-02"))
	if err != nil {
		return 0, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	return len(ids), s.openGates(ctx, ids, "sync")
}

// deployWaits are the merged PRs that open deploy gates wait on, with the
// commit their merge made.
func (s *Store) deployWaits(ctx context.Context) ([]PullRequest, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT `+prCols+` FROM todos d
		JOIN pull_requests pr ON pr.repo = d.gate_repo AND pr.number = d.gate_number
		WHERE d.status = 'open' AND d.gate_kind = 'deploy' AND d.gate_opened_at IS NULL AND pr.state = 'merged' AND pr.merge_commit IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PullRequest
	for rows.Next() {
		p, err := scanPR(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// releaseWaits are the merged PRs whose release is looked for: those deploy
// gates wait on, and those merged since the given time that no release is
// known to hold.
func (s *Store) releaseWaits(ctx context.Context, since time.Time) ([]PullRequest, error) {
	out, err := s.deployWaits(ctx)
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	for _, p := range out {
		have[strings.ToLower(p.Ref().String())] = true
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+prCols+` FROM pull_requests pr WHERE pr.state = 'merged' AND pr.merge_commit IS NOT NULL
		AND pr.merged_at >= ? AND (pr.released_in IS NULL OR pr.released_in = '') ORDER BY pr.merged_at DESC LIMIT 60`, since.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		p, err := scanPR(rows)
		if err != nil {
			return nil, err
		}
		if !have[strings.ToLower(p.Ref().String())] {
			out = append(out, p)
		}
	}
	return out, rows.Err()
}

// openDeployGates opens the deploy gates waiting on a PR that has been released.
func (s *Store) openDeployGates(ctx context.Context, r PRRef) (int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM todos WHERE status = 'open' AND gate_kind = 'deploy' AND gate_opened_at IS NULL
		AND gate_repo = ? AND gate_number = ?`, r.Repo, r.Number)
	if err != nil {
		return 0, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	return len(ids), s.openGates(ctx, ids, "sync")
}

// GateGroup is the open todos waiting on one thing, with the PR it names
// when the gate is a PR's and a sync has seen it.
type GateGroup struct {
	Gate  TodoGate     `json:"gate"`
	PR    *PullRequest `json:"pr,omitempty"`
	Todos []Todo       `json:"todos"`
}

// gatedWhere scopes a gate query to a project, a lone task, or with neither
// to everything.
func gatedWhere(projectID, taskID string) (string, []any) {
	if projectID == "" && taskID == "" {
		return "1 = 1", nil
	}
	if projectID != "" {
		return "d.project_id = ?", []any{projectID}
	}
	return "d.task_id = ? AND d.project_id IS NULL", []any{taskID}
}

// WaitingOn is a project's (or a lone task's) waiting todos, grouped by what
// they wait on, in the order the first of each was captured.
func (s *Store) WaitingOn(ctx context.Context, projectID, taskID string) ([]GateGroup, error) {
	where, args := gatedWhere(projectID, taskID)
	ts, err := s.queryTodos(ctx, `WHERE `+where+` AND d.status = 'open' AND d.gate_kind IS NOT NULL AND d.gate_opened_at IS NULL ORDER BY d.id`, args...)
	if err != nil {
		return nil, err
	}
	var out []GateGroup
	at := map[string]int{}
	for _, d := range ts {
		k := d.Gate.key()
		i, seen := at[k]
		if !seen {
			g := GateGroup{Gate: *d.Gate}
			if d.Gate.Repo != "" {
				if pr, err := s.PR(ctx, d.Gate.PR()); err == nil {
					g.PR = &pr
				}
			}
			i = len(out)
			at[k] = i
			out = append(out, g)
		}
		out[i].Todos = append(out[i].Todos, d)
	}
	return out, nil
}

// ReadyFollowUps are a project's (or a lone task's) open todos whose gate has
// opened, the most recently opened first.
func (s *Store) ReadyFollowUps(ctx context.Context, projectID, taskID string) ([]Todo, error) {
	where, args := gatedWhere(projectID, taskID)
	return s.queryTodos(ctx, `WHERE `+where+` AND d.status = 'open' AND d.gate_opened_at IS NOT NULL ORDER BY d.gate_opened_at DESC, d.id`, args...)
}
