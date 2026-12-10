package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// A plan is a feature worked out before it is built: why, the stories it
// changes with their acceptance criteria, and the steps that become tasks,
// with what each depends on. Stories, criteria and steps are rows so that
// whether a plan is ready can be computed; its prose sections are documents of
// the project under plans/<id>/. Its lead is a session of its own in the
// project's workspace, apart from the master.

type Plan struct {
	ID          int64  `json:"id"`
	ProjectID   string `json:"project_id"`
	ProjectName string `json:"project"`
	TaskID      string `json:"task_id,omitempty"`
	TaskName    string `json:"task,omitempty"`
	Title       string `json:"title"`
	Summary     string `json:"summary,omitempty"`
	State       string `json:"state"`
	Template    string `json:"template"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
	ApprovedAt  string `json:"approved_at,omitempty"`
	ApprovedBy  string `json:"approved_by,omitempty"`
	// ReviewCountedAt is when the operator counted a consult as covering the
	// plan as it was then; the ready check takes it for a review at that time.
	ReviewCountedAt      string `json:"review_counted_at,omitempty"`
	ReviewCountedConsult int64  `json:"review_counted_consult,omitempty"`
}

// Ref is how a plan is named: p12.
func (p Plan) Ref() string { return fmt.Sprintf("p%d", p.ID) }

func (p Plan) Open() bool { return p.State != "done" && p.State != "dropped" }

type PlanStory struct {
	ID       int64           `json:"id"`
	Actor    string          `json:"actor"`
	Title    string          `json:"title"`
	Change   string          `json:"change"`
	Today    string          `json:"today"`
	Planned  string          `json:"planned"`
	Position int             `json:"position"`
	Criteria []PlanCriterion `json:"criteria"`
}

type PlanCriterion struct {
	ID        int64  `json:"id"`
	StoryID   int64  `json:"story_id,omitempty"`
	Text      string `json:"text"`
	State     string `json:"state"`
	MetBy     string `json:"met_by,omitempty"`
	CheckedAt string `json:"checked_at,omitempty"`
	Position  int    `json:"position"`
}

type PlanStep struct {
	ID        int64     `json:"id"`
	Title     string    `json:"title"`
	Brief     string    `json:"brief"`
	Repos     []string  `json:"repos"`
	DoD       string    `json:"dod"`
	Size      string    `json:"size"`
	AgentType string    `json:"agent_type"`
	Model     string    `json:"model"`
	State     string    `json:"state"`
	TaskID    string    `json:"task_id,omitempty"`
	TaskName  string    `json:"task,omitempty"`
	Position  int       `json:"position"`
	DependsOn []LinkEnd `json:"depends_on"`
	Covers    []LinkEnd `json:"covers"`
	BuildsOn  []LinkEnd `json:"builds_on"`
}

// LinkEnd is the far end of a link as a plan shows it. Gone: what it named
// has been removed since. Open: a todo, task or plan not finished yet.
type LinkEnd struct {
	Kind  string `json:"kind"`
	ID    string `json:"id"`
	Label string `json:"label"`
	Ref   string `json:"ref"`
	Gone  bool   `json:"gone,omitempty"`
	Open  bool   `json:"open,omitempty"`
}

type Link struct {
	FromKind string `json:"from_kind"`
	FromID   string `json:"from_id"`
	Relation string `json:"relation"`
	ToKind   string `json:"to_kind"`
	ToID     string `json:"to_id"`
}

var (
	planStates   = []string{"drafting", "approved", "executing", "done", "dropped"}
	storyChanges = []string{"new", "changed", "removed", "affected"}
	stepSizes    = []string{"small", "medium", "large"}
)

// linkRules are which kinds each relation joins.
var linkRules = map[string]struct{ from, to []string }{
	"depends_on": {[]string{"step", "todo"}, []string{"step", "todo", "task", "plan"}},
	"covers":     {[]string{"step"}, []string{"story"}},
	"builds_on":  {[]string{"step"}, []string{"doc"}},
}

type PlanSectionKind struct {
	Kind  string `json:"kind"`
	Title string `json:"title"`
	About string `json:"about"`
}

// PlanSections are the prose a plan may have, in the order its page shows
// them. A plan has the ones its feature needs, not every one.
var PlanSections = []PlanSectionKind{
	{"why", "Why", "the problem, who has it, the outcome, how we will know it worked, and the non-goals"},
	{"today", "Today", "how it works now, with evidence: code paths, screens, data"},
	{"data-model", "Data model", "notes beyond the model parts: constraints and indexes, migrations and backfills on production data"},
	{"behaviour", "Behaviour", "notes beyond the behaviour parts: state machines, retries, failures, idempotency, where a record is in its lifecycle"},
	{"contracts", "Contracts", "API endpoints, events, webhooks and contracts between repos, and how old clients keep working"},
	{"flows", "Flows", "notes beyond the flow parts: screens, with their empty, loading, error and permission states"},
	{"risk", "Risk", "permissions and tenancy, money, security, performance, observability, rollout and rollback"},
	{"prior-art", "Prior art", "what already exists in our repos to reuse, and how others solve it"},
	{"dod", "Definition of done", "required tests, the reviews and sign-offs that must pass, docs, the deploy and how it is verified"},
}

func planSection(kind string) (PlanSectionKind, bool) {
	i := slices.IndexFunc(PlanSections, func(k PlanSectionKind) bool { return k.Kind == kind })
	if i < 0 {
		return PlanSectionKind{}, false
	}
	return PlanSections[i], true
}

func sectionPath(planID int64, kind string) string {
	return fmt.Sprintf("plans/%d/%s.md", planID, kind)
}

// planID reads p12 or 12.
func planID(ref string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(ref)), "p"), 10, 64)
	if err != nil || id <= 0 {
		return 0, invalidf("'%s' is not a plan id (expected something like p12)", ref)
	}
	return id, nil
}

const planCols = `l.id, l.project_id, coalesce(p.name, ''), coalesce(l.task_id, ''), coalesce(t.name, ''), l.title, l.summary, l.state, l.template,
	l.created_at, l.updated_at, coalesce(l.approved_at, ''), l.approved_by,
	coalesce(l.review_counted_at, ''), coalesce(l.review_counted_consult, 0)`

const planFrom = ` FROM plans l LEFT JOIN projects p ON p.id = l.project_id LEFT JOIN tasks t ON t.id = l.task_id `

func scanPlan(row interface{ Scan(...any) error }) (Plan, error) {
	var p Plan
	err := row.Scan(&p.ID, &p.ProjectID, &p.ProjectName, &p.TaskID, &p.TaskName, &p.Title, &p.Summary, &p.State, &p.Template, &p.CreatedAt, &p.UpdatedAt, &p.ApprovedAt, &p.ApprovedBy, &p.ReviewCountedAt, &p.ReviewCountedConsult)
	return p, err
}

func (s *Store) Plan(ctx context.Context, id int64) (Plan, error) {
	p, err := scanPlan(s.db.QueryRowContext(ctx, "SELECT "+planCols+planFrom+"WHERE l.id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

func (s *Store) ResolvePlan(ctx context.Context, ref string) (Plan, error) {
	id, err := planID(ref)
	if err != nil {
		return Plan{}, err
	}
	return s.Plan(ctx, id)
}

type PlanFilter struct {
	ProjectID string
	// Open leaves out the plans that are done or dropped.
	Open bool
}

func (s *Store) Plans(ctx context.Context, f PlanFilter) ([]Plan, error) {
	where, args := []string{"1 = 1"}, []any{}
	if f.ProjectID != "" {
		where, args = append(where, "l.project_id = ?"), append(args, f.ProjectID)
	}
	if f.Open {
		where = append(where, "l.state NOT IN ('done', 'dropped')")
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+planCols+planFrom+"WHERE "+strings.Join(where, " AND ")+" ORDER BY l.id DESC", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Plan
	for rows.Next() {
		p, err := scanPlan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// CreatePlan starts a plan on the scope's project, worked out with the plan
// template named (empty is the default); a task in the scope is the task a
// small plan lives on.
func (s *Store) CreatePlan(ctx context.Context, sc Scope, title, template string) (Plan, error) {
	title = oneline(title)
	switch {
	case sc.ProjectID == "":
		return Plan{}, invalidf("a plan belongs to a project")
	case title == "":
		return Plan{}, invalidf("a plan needs a title")
	}
	template, err := s.knownPlanTemplate(ctx, template)
	if err != nil {
		return Plan{}, err
	}
	var id int64
	err = s.tx(ctx, func(tx *sql.Tx) error {
		now := s.at()
		res, err := tx.ExecContext(ctx, `INSERT INTO plans(project_id, task_id, title, template, created_at, created_by, updated_at) VALUES(?,?,?,?,?,?,?)`,
			sc.ProjectID, nullable(sc.TaskID), title, template, now, nullable(sc.SessionID), now)
		if err != nil {
			return err
		}
		id, _ = res.LastInsertId()
		return s.change(ctx, tx, "plan", sc.ProjectID, sc.TaskID)
	})
	if err != nil {
		return Plan{}, err
	}
	return s.Plan(ctx, id)
}

type PlanEdit struct {
	Title   *string
	Summary *string
	State   *string
}

// EditPlan renames a plan, sets its summary, or moves it between drafting and
// dropped; the other states come with approving and executing it.
func (s *Store) EditPlan(ctx context.Context, id int64, e PlanEdit) (Plan, error) {
	var to string
	if e.State != nil {
		switch to = strings.TrimSpace(*e.State); {
		case to == "drafting" || to == "dropped":
		case slices.Contains(planStates, to):
			return Plan{}, invalidf("a plan is drafting or dropped for now; approving one comes with its ready check")
		default:
			return Plan{}, invalidf("a plan's state is drafting or dropped, not '%s'", to)
		}
	}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		p, err := scanPlan(tx.QueryRowContext(ctx, "SELECT "+planCols+planFrom+"WHERE l.id = ?", id))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if e.Title != nil {
			if p.Title = oneline(*e.Title); p.Title == "" {
				return invalidf("a plan needs a title")
			}
		}
		if e.Summary != nil {
			p.Summary = tidy(oneline(*e.Summary), 240)
		}
		if to != "" && to != p.State {
			if p.State != "drafting" && p.State != "dropped" {
				return conflictf("plan %s is %s; only a drafting or dropped plan changes state by hand", p.Ref(), p.State)
			}
			p.State = to
		}
		if _, err := tx.ExecContext(ctx, `UPDATE plans SET title = ?, summary = ?, state = ?, updated_at = ? WHERE id = ?`, p.Title, p.Summary, p.State, s.at(), id); err != nil {
			return err
		}
		return s.change(ctx, tx, "plan", p.ProjectID, p.TaskID)
	})
	if err != nil {
		return Plan{}, err
	}
	return s.Plan(ctx, id)
}

// planWrite runs fn on an open plan and marks the plan changed.
func (s *Store) planWrite(ctx context.Context, planID int64, fn func(tx *sql.Tx, p Plan) error) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		p, err := scanPlan(tx.QueryRowContext(ctx, "SELECT "+planCols+planFrom+"WHERE l.id = ?", planID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if !p.Open() {
			return conflictf("plan %s is %s", p.Ref(), p.State)
		}
		if err := fn(tx, p); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE plans SET updated_at = ? WHERE id = ?`, s.at(), planID); err != nil {
			return err
		}
		return s.change(ctx, tx, "plan", p.ProjectID, p.TaskID)
	})
}

// A plan's stories, criteria, steps and parts are each kept in an order of
// their own: a criterion among those of its story, or of the feature; a part
// among those of its kind.
type planItems struct {
	table string
	what  string
	// groupCol is the column an item is ordered within; empty when the plan
	// has one order of them.
	groupCol string
}

var (
	storyItems     = planItems{"plan_stories", "story", ""}
	criterionItems = planItems{"plan_criteria", "criterion", "story_id"}
	stepItems      = planItems{"plan_steps", "step", ""}
)

// groupWhere reads a group of 0 as none: a criterion of the feature.
func (k planItems) groupWhere(group any) (string, []any) {
	if k.groupCol == "" {
		return "", nil
	}
	if group == int64(0) || group == 0 {
		return " AND " + k.groupCol + " IS NULL", nil
	}
	return " AND " + k.groupCol + " = ?", []any{group}
}

func (k planItems) next(ctx context.Context, tx *sql.Tx, planID int64, group any) (int, error) {
	where, args := k.groupWhere(group)
	var n int
	err := tx.QueryRowContext(ctx, "SELECT coalesce(max(position), 0) + 1 FROM "+k.table+" WHERE plan_id = ?"+where, append([]any{planID}, args...)...).Scan(&n)
	return n, err
}

// group is the story a criterion belongs to; ErrNotFound when the item is not
// the plan's.
func (k planItems) group(ctx context.Context, tx *sql.Tx, planID, id int64) (int64, error) {
	col := "0"
	if k.groupCol != "" {
		col = "coalesce(" + k.groupCol + ", 0)"
	}
	var g int64
	err := tx.QueryRowContext(ctx, "SELECT "+col+" FROM "+k.table+" WHERE plan_id = ? AND id = ?", planID, id).Scan(&g)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, notFoundf("plan p%d has no %s %d", planID, k.what, id)
	}
	return g, err
}

// place puts an item at a position (1-based; past the end is the end) among
// its group, and numbers the group from 1 again.
func (k planItems) place(ctx context.Context, tx *sql.Tx, planID int64, group any, id int64, at int) error {
	where, args := k.groupWhere(group)
	rows, err := tx.QueryContext(ctx, "SELECT id FROM "+k.table+" WHERE plan_id = ? AND id != ?"+where+" ORDER BY position, id", append([]any{planID, id}, args...)...)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var x int64
		if err := rows.Scan(&x); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	at = min(max(at, 1), len(ids)+1)
	ids = slices.Insert(ids, at-1, id)
	for i, x := range ids {
		if _, err := tx.ExecContext(ctx, "UPDATE "+k.table+" SET position = ? WHERE id = ?", i+1, x); err != nil {
			return err
		}
	}
	return nil
}

// renumber closes the gap an item left in its group.
func (k planItems) renumber(ctx context.Context, tx *sql.Tx, planID int64, group any) error {
	where, args := k.groupWhere(group)
	rows, err := tx.QueryContext(ctx, "SELECT id FROM "+k.table+" WHERE plan_id = ?"+where+" ORDER BY position, id", append([]any{planID}, args...)...)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var x int64
		if err := rows.Scan(&x); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, x)
	}
	rows.Close()
	for i, x := range ids {
		if _, err := tx.ExecContext(ctx, "UPDATE "+k.table+" SET position = ? WHERE id = ?", i+1, x); err != nil {
			return err
		}
	}
	return rows.Err()
}

func notFoundf(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrNotFound}, args...)...)
}

// StoryEdit, CriterionEdit and StepEdit carry the fields a write sets; nil
// leaves one as it is. Position moves the item within its order.
type StoryEdit struct {
	Actor, Title, Change, Today, Planned *string
	Position                             *int
}

func (e StoryEdit) apply(st *PlanStory) error {
	set := func(dst *string, v *string, multiline bool) {
		if v != nil {
			if multiline {
				*dst = strings.TrimSpace(*v)
			} else {
				*dst = oneline(*v)
			}
		}
	}
	set(&st.Actor, e.Actor, false)
	set(&st.Title, e.Title, false)
	set(&st.Change, e.Change, false)
	set(&st.Today, e.Today, true)
	set(&st.Planned, e.Planned, true)
	switch {
	case st.Actor == "":
		return invalidf("a story needs an actor: who it is for (operator, tenant, landlord, staff, another system)")
	case st.Title == "":
		return invalidf("a story needs a title")
	case !slices.Contains(storyChanges, st.Change):
		return invalidf("a story's change is new, changed, removed or affected, not '%s'", st.Change)
	}
	return nil
}

func (s *Store) AddStory(ctx context.Context, planID int64, e StoryEdit) (PlanStory, error) {
	var st PlanStory
	if err := e.apply(&st); err != nil {
		return st, err
	}
	err := s.planWrite(ctx, planID, func(tx *sql.Tx, _ Plan) error {
		pos, err := storyItems.next(ctx, tx, planID, 0)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO plan_stories(plan_id, actor, title, change, today, planned, position) VALUES(?,?,?,?,?,?,?)`,
			planID, st.Actor, st.Title, st.Change, st.Today, st.Planned, pos)
		if err != nil {
			return err
		}
		st.ID, _ = res.LastInsertId()
		if e.Position != nil {
			return storyItems.place(ctx, tx, planID, 0, st.ID, *e.Position)
		}
		return nil
	})
	return st, err
}

func (s *Store) EditStory(ctx context.Context, planID, id int64, e StoryEdit) error {
	return s.planWrite(ctx, planID, func(tx *sql.Tx, _ Plan) error {
		var st PlanStory
		err := tx.QueryRowContext(ctx, `SELECT actor, title, change, today, planned FROM plan_stories WHERE plan_id = ? AND id = ?`, planID, id).
			Scan(&st.Actor, &st.Title, &st.Change, &st.Today, &st.Planned)
		if errors.Is(err, sql.ErrNoRows) {
			return notFoundf("plan p%d has no story %d", planID, id)
		}
		if err != nil {
			return err
		}
		if err := e.apply(&st); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE plan_stories SET actor = ?, title = ?, change = ?, today = ?, planned = ? WHERE id = ?`,
			st.Actor, st.Title, st.Change, st.Today, st.Planned, id); err != nil {
			return err
		}
		if e.Position != nil {
			return storyItems.place(ctx, tx, planID, 0, id, *e.Position)
		}
		return nil
	})
}

// RemoveStory removes a story with its criteria and the links that name it.
func (s *Store) RemoveStory(ctx context.Context, planID, id int64) error {
	return s.planWrite(ctx, planID, func(tx *sql.Tx, _ Plan) error {
		if _, err := storyItems.group(ctx, tx, planID, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM plan_stories WHERE id = ?`, id); err != nil {
			return err
		}
		if err := dropLinks(ctx, tx, "story", strconv.FormatInt(id, 10)); err != nil {
			return err
		}
		if err := followInArtifacts(ctx, tx, planID, withoutStory(id)); err != nil {
			return err
		}
		return storyItems.renumber(ctx, tx, planID, 0)
	})
}

type CriterionEdit struct {
	// Story is the story it is for; 0 makes it an item of the feature's
	// definition of done.
	Story    *int64
	Text     *string
	Position *int
}

func (s *Store) AddCriterion(ctx context.Context, planID int64, e CriterionEdit) (PlanCriterion, error) {
	var c PlanCriterion
	if e.Text == nil || strings.TrimSpace(*e.Text) == "" {
		return c, invalidf("a criterion needs its text: given, when, then")
	}
	c.Text = strings.TrimSpace(*e.Text)
	if e.Story != nil {
		c.StoryID = *e.Story
	}
	err := s.planWrite(ctx, planID, func(tx *sql.Tx, _ Plan) error {
		if c.StoryID != 0 {
			if _, err := storyItems.group(ctx, tx, planID, c.StoryID); err != nil {
				return err
			}
		}
		pos, err := criterionItems.next(ctx, tx, planID, c.StoryID)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO plan_criteria(plan_id, story_id, text, position) VALUES(?,?,?,?)`, planID, nullablePositive(c.StoryID), c.Text, pos)
		if err != nil {
			return err
		}
		c.ID, _ = res.LastInsertId()
		c.State = "open"
		if e.Position != nil {
			return criterionItems.place(ctx, tx, planID, c.StoryID, c.ID, *e.Position)
		}
		return nil
	})
	return c, err
}

func (s *Store) EditCriterion(ctx context.Context, planID, id int64, e CriterionEdit) error {
	return s.planWrite(ctx, planID, func(tx *sql.Tx, _ Plan) error {
		was, err := criterionItems.group(ctx, tx, planID, id)
		if err != nil {
			return err
		}
		if e.Text != nil {
			text := strings.TrimSpace(*e.Text)
			if text == "" {
				return invalidf("a criterion needs its text: given, when, then")
			}
			if _, err := tx.ExecContext(ctx, `UPDATE plan_criteria SET text = ? WHERE id = ?`, text, id); err != nil {
				return err
			}
		}
		now := was
		if e.Story != nil && *e.Story != was {
			now = *e.Story
			if now != 0 {
				if _, err := storyItems.group(ctx, tx, planID, now); err != nil {
					return err
				}
			}
			pos, err := criterionItems.next(ctx, tx, planID, now)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE plan_criteria SET story_id = ?, position = ? WHERE id = ?`, nullablePositive(now), pos, id); err != nil {
				return err
			}
			if err := criterionItems.renumber(ctx, tx, planID, was); err != nil {
				return err
			}
		}
		if e.Position != nil {
			return criterionItems.place(ctx, tx, planID, now, id, *e.Position)
		}
		return nil
	})
}

func (s *Store) RemoveCriterion(ctx context.Context, planID, id int64) error {
	return s.planWrite(ctx, planID, func(tx *sql.Tx, _ Plan) error {
		g, err := criterionItems.group(ctx, tx, planID, id)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM plan_criteria WHERE id = ?`, id); err != nil {
			return err
		}
		return criterionItems.renumber(ctx, tx, planID, g)
	})
}

type StepEdit struct {
	Title, Brief, Repos, DoD, Size, AgentType, Model *string
	Position                                         *int
}

// checkAgentType is applyStep's one lookup, made before a write's transaction
// because the store has a single connection.
func (s *Store) checkAgentType(ctx context.Context, e StepEdit) error {
	if e.AgentType == nil {
		return nil
	}
	if slug := strings.TrimSpace(*e.AgentType); slug != "" {
		if _, err := s.AgentType(ctx, slug); err != nil {
			return invalidf("no agent type '%s' (the panel's Agents page lists them)", slug)
		}
		if s.notForSteps(ctx)[slug] {
			return invalidf("'%s' leads or checks projects, reviews or plans; a step takes a type a task runs as, such as task-executor", slug)
		}
	}
	return nil
}

// stepAgentTypes are the types a step's task can run as: not the roles iwork
// starts itself, nor any type a plan template leads or consults with.
func (s *Store) stepAgentTypes(ctx context.Context) ([]AgentType, error) {
	ats, err := s.AgentTypes(ctx)
	if err != nil {
		return nil, err
	}
	not := s.notForSteps(ctx)
	return slices.DeleteFunc(ats, func(at AgentType) bool { return not[at.Slug] }), nil
}

func (s *Store) notForSteps(ctx context.Context) map[string]bool {
	not := map[string]bool{masterTypeSlug: true, reviewMasterSlug: true, reviewFinderSlug: true, planLeadSlug: true, planAnalyzerSlug: true}
	pts, _ := s.PlanTemplates(ctx)
	for _, t := range pts {
		not[t.Lead] = true
		for _, c := range t.Companions {
			not[c.AgentType] = true
		}
	}
	return not
}

func applyStep(st *PlanStep, e StepEdit) error {
	if e.Title != nil {
		st.Title = oneline(*e.Title)
	}
	if e.Brief != nil {
		st.Brief = strings.TrimSpace(*e.Brief)
	}
	if e.DoD != nil {
		st.DoD = strings.TrimSpace(*e.DoD)
	}
	if e.Repos != nil {
		st.Repos = strings.Fields(strings.ReplaceAll(*e.Repos, ",", " "))
		for _, r := range st.Repos {
			if !repoRe.MatchString(r) {
				return invalidf("'%s' is not a repository or @group", r)
			}
		}
	}
	if e.Size != nil {
		st.Size = strings.ToLower(strings.TrimSpace(*e.Size))
		if st.Size != "" && !slices.Contains(stepSizes, st.Size) {
			return invalidf("a step's size is small, medium or large, not '%s'", st.Size)
		}
	}
	if e.AgentType != nil {
		st.AgentType = strings.TrimSpace(*e.AgentType)
	}
	if e.Model != nil {
		st.Model = strings.TrimSpace(*e.Model)
		if st.Model != "" && !modelRe.MatchString(st.Model) {
			return invalidf("'%s' is not a model id", st.Model)
		}
	}
	if st.Title == "" {
		return invalidf("a step needs a title")
	}
	return nil
}

func (s *Store) AddStep(ctx context.Context, planID int64, e StepEdit) (PlanStep, error) {
	var st PlanStep
	if err := s.checkAgentType(ctx, e); err != nil {
		return st, err
	}
	if err := applyStep(&st, e); err != nil {
		return st, err
	}
	err := s.planWrite(ctx, planID, func(tx *sql.Tx, _ Plan) error {
		pos, err := stepItems.next(ctx, tx, planID, 0)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO plan_steps(plan_id, title, brief, repos, dod, size, agent_type, model, position) VALUES(?,?,?,?,?,?,?,?,?)`,
			planID, st.Title, st.Brief, strings.Join(st.Repos, " "), st.DoD, st.Size, st.AgentType, st.Model, pos)
		if err != nil {
			return err
		}
		st.ID, _ = res.LastInsertId()
		st.State = "planned"
		if e.Position != nil {
			return stepItems.place(ctx, tx, planID, 0, st.ID, *e.Position)
		}
		return nil
	})
	return st, err
}

func (s *Store) EditStep(ctx context.Context, planID, id int64, e StepEdit) error {
	if err := s.checkAgentType(ctx, e); err != nil {
		return err
	}
	return s.planWrite(ctx, planID, func(tx *sql.Tx, _ Plan) error {
		var st PlanStep
		var repos string
		err := tx.QueryRowContext(ctx, `SELECT title, brief, repos, dod, size, agent_type, model FROM plan_steps WHERE plan_id = ? AND id = ?`, planID, id).
			Scan(&st.Title, &st.Brief, &repos, &st.DoD, &st.Size, &st.AgentType, &st.Model)
		if errors.Is(err, sql.ErrNoRows) {
			return notFoundf("plan p%d has no step %d", planID, id)
		}
		if err != nil {
			return err
		}
		st.Repos = strings.Fields(repos)
		if err := applyStep(&st, e); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE plan_steps SET title = ?, brief = ?, repos = ?, dod = ?, size = ?, agent_type = ?, model = ? WHERE plan_id = ? AND id = ?`,
			st.Title, st.Brief, strings.Join(st.Repos, " "), st.DoD, st.Size, st.AgentType, st.Model, planID, id); err != nil {
			return err
		}
		if e.Position != nil {
			return stepItems.place(ctx, tx, planID, 0, id, *e.Position)
		}
		return nil
	})
}

// RemoveStep removes a step and every link from or to it.
func (s *Store) RemoveStep(ctx context.Context, planID, id int64) error {
	return s.planWrite(ctx, planID, func(tx *sql.Tx, _ Plan) error {
		if _, err := stepItems.group(ctx, tx, planID, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM plan_steps WHERE id = ?`, id); err != nil {
			return err
		}
		if err := dropLinks(ctx, tx, "step", strconv.FormatInt(id, 10)); err != nil {
			return err
		}
		return stepItems.renumber(ctx, tx, planID, 0)
	})
}

func dropLinks(ctx context.Context, tx *sql.Tx, kind, id string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM links WHERE (from_kind = ? AND from_id = ?) OR (to_kind = ? AND to_id = ?)`, kind, id, kind, id)
	return err
}

// planEnd resolves one end of a link as the plan's lead writes it: step:3,
// story:2, todo:t1a2b3c4, task:<name>, plan:p4, section:<kind> or
// doc:<path>. A section is a document of the plan's.
func (s *Store) planEnd(ctx context.Context, p Plan, ref string) (kind, id string, err error) {
	kind, val, ok := strings.Cut(strings.TrimSpace(ref), ":")
	val = strings.TrimSpace(val)
	if !ok || val == "" {
		return "", "", invalidf("'%s' names no kind: write step:3, story:2, todo:<id>, task:<name>, plan:p4, section:<kind> or doc:<path>", ref)
	}
	kind = strings.ToLower(kind)
	switch kind {
	case "step", "story":
		n, err := strconv.ParseInt(val, 10, 64)
		if err != nil {
			return "", "", invalidf("'%s' is not a %s number", val, kind)
		}
		items := map[string]planItems{"step": stepItems, "story": storyItems}[kind]
		err = s.db.QueryRowContext(ctx, "SELECT id FROM "+items.table+" WHERE plan_id = ? AND id = ?", p.ID, n).Scan(&n)
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", notFoundf("plan %s has no %s %s", p.Ref(), kind, val)
		}
		return kind, strconv.FormatInt(n, 10), err
	case "todo":
		t, err := s.ResolveTodo(ctx, Scope{ProjectID: p.ProjectID}, val, 0)
		if errors.Is(err, ErrNotFound) {
			return "", "", notFoundf("project %s has no todo %s", p.ProjectName, val)
		}
		return kind, strconv.FormatInt(t.ID, 10), err
	case "task":
		t, err := s.ResolveTask(ctx, val)
		if errors.Is(err, ErrNotFound) {
			return "", "", notFoundf("no task %s", val)
		}
		return kind, t.ID, err
	case "plan":
		o, err := s.ResolvePlan(ctx, val)
		if errors.Is(err, ErrNotFound) {
			return "", "", notFoundf("no plan %s", val)
		}
		return kind, strconv.FormatInt(o.ID, 10), err
	case "section", "doc":
		path := val
		if kind == "section" {
			if _, ok := planSection(val); !ok {
				return "", "", invalidf("no section '%s'; a plan's sections are %s", val, sectionKinds())
			}
			path = sectionPath(p.ID, val)
		}
		d, err := s.Doc(ctx, Scope{ProjectID: p.ProjectID}, path)
		if errors.Is(err, ErrNotFound) {
			return "", "", notFoundf("project %s has no document %s", p.ProjectName, path)
		}
		return "doc", d.ID, err
	}
	return "", "", invalidf("'%s' is not a kind a link joins: step, story, todo, task, plan, section or doc", kind)
}

func sectionKinds() string {
	var ks []string
	for _, k := range PlanSections {
		ks = append(ks, k.Kind)
	}
	return strings.Join(ks, ", ")
}

// AddLink records that from relates to to, both as the plan's lead names
// them. A step's dependencies stay within what can finish: none on itself,
// and none that would go round in a circle.
func (s *Store) AddLink(ctx context.Context, planID int64, from, relation, to, by string) (Link, error) {
	p, err := s.Plan(ctx, planID)
	if err != nil {
		return Link{}, err
	}
	relation = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(relation)), "-", "_")
	rule, ok := linkRules[relation]
	if !ok {
		return Link{}, invalidf("a link is depends_on, covers or builds_on, not '%s'", relation)
	}
	var l Link
	l.Relation = relation
	if l.FromKind, l.FromID, err = s.planEnd(ctx, p, from); err != nil {
		return l, err
	}
	if l.ToKind, l.ToID, err = s.planEnd(ctx, p, to); err != nil {
		return l, err
	}
	if !slices.Contains(rule.from, l.FromKind) || !slices.Contains(rule.to, l.ToKind) {
		return l, invalidf("%s links %s to %s, not %s to %s", relation, strings.Join(rule.from, " or "), strings.Join(rule.to, " or "), l.FromKind, l.ToKind)
	}
	if l.FromKind == l.ToKind && l.FromID == l.ToID {
		return l, invalidf("%s:%s cannot depend on itself", l.FromKind, l.FromID)
	}
	err = s.planWrite(ctx, planID, func(tx *sql.Tx, _ Plan) error {
		if relation == "depends_on" {
			if circle, err := dependsOn(ctx, tx, linkNode{l.ToKind, l.ToID}, linkNode{l.FromKind, l.FromID}); err != nil {
				return err
			} else if circle {
				return conflictf("%s:%s already depends on %s:%s, directly or through others", l.ToKind, l.ToID, l.FromKind, l.FromID)
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO links(from_kind, from_id, relation, to_kind, to_id, created_at, created_by) VALUES(?,?,?,?,?,?,?)
			ON CONFLICT DO NOTHING`, l.FromKind, l.FromID, relation, l.ToKind, l.ToID, s.at(), by)
		return err
	})
	return l, err
}

type linkNode struct{ kind, id string }

// dependsOn is whether a depends on b through any chain of depends_on links,
// through todos as much as steps.
func dependsOn(ctx context.Context, q execQuerier, a, b linkNode) (bool, error) {
	seen := map[linkNode]bool{}
	next := []linkNode{a}
	for len(next) > 0 {
		cur := next[0]
		next = next[1:]
		if cur == b {
			return true, nil
		}
		if seen[cur] {
			continue
		}
		seen[cur] = true
		rows, err := q.QueryContext(ctx, `SELECT to_kind, to_id FROM links WHERE from_kind = ? AND from_id = ? AND relation = 'depends_on'`, cur.kind, cur.id)
		if err != nil {
			return false, err
		}
		for rows.Next() {
			var n linkNode
			if err := rows.Scan(&n.kind, &n.id); err != nil {
				rows.Close()
				return false, err
			}
			next = append(next, n)
		}
		rows.Close()
	}
	return false, nil
}

func (s *Store) RemoveLink(ctx context.Context, planID int64, from, relation, to string) error {
	p, err := s.Plan(ctx, planID)
	if err != nil {
		return err
	}
	relation = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(relation)), "-", "_")
	var l Link
	if l.FromKind, l.FromID, err = s.planEnd(ctx, p, from); err != nil {
		return err
	}
	if l.ToKind, l.ToID, err = s.planEnd(ctx, p, to); err != nil {
		return err
	}
	return s.planWrite(ctx, planID, func(tx *sql.Tx, _ Plan) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM links WHERE from_kind = ? AND from_id = ? AND relation = ? AND to_kind = ? AND to_id = ?`,
			l.FromKind, l.FromID, relation, l.ToKind, l.ToID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return notFoundf("plan %s has no link %s %s %s", p.Ref(), from, relation, to)
		}
		return nil
	})
}

// PutPlanSection stores a section as the project's document under
// plans/<id>/, where it keeps its history and is found by search like any
// other.
func (s *Store) PutPlanSection(ctx context.Context, sc Scope, planID int64, kind string, body []byte) (Document, error) {
	p, err := s.Plan(ctx, planID)
	if err != nil {
		return Document{}, err
	}
	if _, ok := planSection(kind); !ok {
		return Document{}, invalidf("no section '%s'; a plan's sections are %s", kind, sectionKinds())
	}
	if !p.Open() {
		return Document{}, conflictf("plan %s is %s", p.Ref(), p.State)
	}
	if strings.TrimSpace(string(body)) == "" {
		return Document{}, invalidf("the section is empty")
	}
	return s.PutDoc(ctx, Scope{ProjectID: p.ProjectID, SessionID: sc.SessionID}, sectionPath(planID, kind), "note", body)
}

func (s *Store) PlanSection(ctx context.Context, planID int64, kind string) (Document, error) {
	p, err := s.Plan(ctx, planID)
	if err != nil {
		return Document{}, err
	}
	if _, ok := planSection(kind); !ok {
		return Document{}, invalidf("no section '%s'; a plan's sections are %s", kind, sectionKinds())
	}
	return s.Doc(ctx, Scope{ProjectID: p.ProjectID}, sectionPath(planID, kind))
}

type PlanSectionView struct {
	PlanSectionKind
	Path      string `json:"path"`
	Written   bool   `json:"written"`
	Size      int64  `json:"size,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
	DocID     string `json:"doc_id,omitempty"`
	Body      string `json:"-"`
}

// PlanQuestion is an open question of the plan (a --decide todo made for
// it), with the steps that wait on its answer.
type PlanQuestion struct {
	Todo
	Blocks []LinkEnd `json:"blocks"`
}

// ReadyItem is one condition of being ready to execute, and what fails it.
type ReadyItem struct {
	Check   string   `json:"check"`
	OK      bool     `json:"ok"`
	Missing []string `json:"missing,omitempty"`
	// Countable is the done consult the operator may count as this check's
	// review, and CountableAt when it started; both are set only while the
	// check fails.
	Countable   int64  `json:"countable_consult,omitempty"`
	CountableAt string `json:"countable_at,omitempty"`
}

// PlanView is a plan with everything it holds, as its page and 'iwork plan
// show' present it.
type PlanView struct {
	Plan
	Sections  []PlanSectionView `json:"sections"`
	Stories   []PlanStory       `json:"stories"`
	DoD       []PlanCriterion   `json:"dod"`
	Steps     []PlanStep        `json:"steps"`
	Decisions []LogEntry        `json:"decisions"`
	Questions []PlanQuestion    `json:"questions"`
	Design    PlanDesign        `json:"design"`
	Lead      *Session          `json:"lead,omitempty"`
	Ready     []ReadyItem       `json:"ready"`
	PanelURL  string            `json:"url,omitempty"`
	Template  PlanTemplate      `json:"plan_template"`
	// ChangedAt is when its rows or a section last changed.
	ChangedAt string `json:"changed_at"`
	// Companions are those the lead may consult, and Consults what it asked
	// them, the newest first.
	Companions []Companion `json:"-"`
	Consults   []Consult   `json:"-"`
}

// lastReview is the newest done consult of the companion the ready check waits on.
func (v PlanView) lastReview() (Consult, bool) {
	i := slices.IndexFunc(v.Consults, func(c Consult) bool { return c.AgentType == v.Template.ReadyNeeds && c.State == "done" })
	if i < 0 {
		return Consult{}, false
	}
	return v.Consults[i], true
}

func (v PlanView) companion(slug string) (Companion, bool) {
	i := slices.IndexFunc(v.Companions, func(c Companion) bool { return c.Type.Slug == slug })
	if i < 0 {
		return Companion{}, false
	}
	return v.Companions[i], true
}

// CountReview accepts the newest done consult of the ready check's companion as
// covering the plan as it is now, and records that as a decision of the plan.
// It leaves updated_at alone: that is when the plan changed, which the mark is
// compared with.
func (s *Store) CountReview(ctx context.Context, planID, consultID int64, sawChangedAt string) (Consult, error) {
	v, err := s.PlanView(ctx, planID)
	if err != nil {
		return Consult{}, err
	}
	if !v.Open() {
		return Consult{}, conflictf("plan %s is %s", v.Ref(), v.State)
	}
	if v.Template.ReadyNeeds == "" {
		return Consult{}, conflictf("plan %s's template needs no review", v.Ref())
	}
	last, ok := v.lastReview()
	if !ok {
		return Consult{}, conflictf("%s has not answered a consult for plan %s yet", v.Template.ReadyNeedsName(), v.Ref())
	}
	// The operator vouches for the plan and the answer they saw; a newer answer
	// or edit since the page was drawn needs a fresh look.
	if last.ID != consultID || v.ChangedAt != sawChangedAt {
		return Consult{}, conflictf("plan %s or its review changed since the page was drawn; look again", v.Ref())
	}
	if !slices.ContainsFunc(v.Ready, func(r ReadyItem) bool { return r.Countable == consultID }) {
		return Consult{}, conflictf("plan %s does not need its review counted", v.Ref())
	}
	text := fmt.Sprintf("Counted %s's review %s as covering the plan as it was at %s, without a new consult.", v.Template.ReadyNeedsName(), last.Ref(), localStamp(v.ChangedAt))
	return last, s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE plans SET review_counted_at = ?, review_counted_consult = ? WHERE id = ?`, s.at(), last.ID, planID); err != nil {
			return err
		}
		if _, err := s.insertLog(ctx, tx, Scope{ProjectID: v.ProjectID, TaskID: v.TaskID, PlanID: planID}, "decision", text); err != nil {
			return err
		}
		return s.change(ctx, tx, "plan", v.ProjectID, v.TaskID)
	})
}

func (v PlanView) IsReady() bool {
	for _, r := range v.Ready {
		if !r.OK {
			return false
		}
	}
	return true
}

// Actors are the stories grouped by who they are for, in the order each
// actor first appears.
func (v PlanView) Actors() [][]PlanStory {
	var out [][]PlanStory
	at := map[string]int{}
	for _, st := range v.Stories {
		i, ok := at[strings.ToLower(st.Actor)]
		if !ok {
			i = len(out)
			at[strings.ToLower(st.Actor)] = i
			out = append(out, nil)
		}
		out[i] = append(out[i], st)
	}
	return out
}

// LivePlanLead is the plan's lead that is running, if one is.
func (s *Store) LivePlanLead(ctx context.Context, p Plan) (Session, bool) {
	return s.liveLead(ctx, p, "")
}

func (s *Store) liveLead(ctx context.Context, p Plan, except string) (Session, bool) {
	ss, err := s.LiveSessions(ctx, SessionFilter{ProjectID: p.ProjectID})
	if err != nil {
		return Session{}, false
	}
	for _, x := range ss {
		if x.PlanID == p.ID && x.ID != except {
			return x, true
		}
	}
	return Session{}, false
}

// claimLead decides whether session n leads its plan. A plan has one lead: a
// second session is a plain project session, and note tells it why. The same
// process registering again (after a /clear) takes over from its old session.
func (s *Store) claimLead(ctx context.Context, n *NewSession) (note string, err error) {
	p, err := s.Plan(ctx, n.PlanID)
	if err != nil {
		return "", err
	}
	if p.ProjectID != n.ProjectID {
		return "", invalidf("plan %s's lead is a session of project %s", p.Ref(), p.ProjectName)
	}
	x, ok := s.liveLead(ctx, p, n.ID)
	if !ok {
		return "", nil
	}
	if !sameAgent(x, *n, s.Self) {
		n.PlanID = 0
		return fmt.Sprintf("Plan %s already has a lead: session %s on %s. This session is a plain project session, not the plan's lead; "+
			"leave the plan to that one.", p.Ref(), x.ID, x.ServerName), nil
	}
	return "", s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET plan_id = NULL WHERE id = ?`, x.ID); err != nil {
			return err
		}
		return s.change(ctx, tx, "session", p.ProjectID, "")
	})
}

func (s *Store) PlanView(ctx context.Context, id int64) (PlanView, error) {
	return s.planView(ctx, id, true)
}

// planView is the plan, its consults with their answers or, for a reader
// that needs only the ready check, without them.
func (s *Store) planView(ctx context.Context, id int64, answers bool) (PlanView, error) {
	p, err := s.Plan(ctx, id)
	if err != nil {
		return PlanView{}, err
	}
	v := PlanView{Plan: p}
	if me, err := s.Server(ctx, s.Self); err == nil && me.PanelURL != "" {
		v.PanelURL = strings.TrimRight(me.PanelURL, "/") + fmt.Sprintf("/plans/%d", p.ID)
	}
	if x, ok := s.LivePlanLead(ctx, p); ok {
		v.Lead = &x
	}
	sc := Scope{ProjectID: p.ProjectID}
	for _, k := range PlanSections {
		sv := PlanSectionView{PlanSectionKind: k, Path: sectionPath(p.ID, k.Kind)}
		if d, err := s.Doc(ctx, sc, sv.Path); err == nil {
			sv.Written, sv.Size, sv.UpdatedAt, sv.DocID, sv.Body = true, d.Size, d.UpdatedAt, d.ID, string(d.Body)
		} else if !errors.Is(err, ErrNotFound) {
			return v, err
		}
		v.Sections = append(v.Sections, sv)
	}
	if v.Stories, err = s.planStories(ctx, p.ID); err != nil {
		return v, err
	}
	criteria, err := s.planCriteria(ctx, p.ID)
	if err != nil {
		return v, err
	}
	byStory := map[int64]int{}
	for i, st := range v.Stories {
		byStory[st.ID] = i
	}
	for _, c := range criteria {
		if i, ok := byStory[c.StoryID]; ok {
			v.Stories[i].Criteria = append(v.Stories[i].Criteria, c)
		} else {
			v.DoD = append(v.DoD, c)
		}
	}
	if v.Steps, err = s.planSteps(ctx, p, v.Stories); err != nil {
		return v, err
	}
	if v.Design, err = s.planDesign(ctx, p.ID); err != nil {
		return v, err
	}
	v.Design.withoutGone(v.Stories)
	if v.Decisions, err = s.Log(ctx, LogFilter{PlanID: p.ID, Kind: "decision", Asc: true}); err != nil {
		return v, err
	}
	questions, err := s.Todos(ctx, TodoFilter{PlanID: p.ID, Kind: "decide", Asc: true})
	if err != nil {
		return v, err
	}
	for _, q := range questions {
		pq := PlanQuestion{Todo: q}
		for _, st := range v.Steps {
			for _, d := range st.DependsOn {
				if d.Kind == "todo" && d.ID == strconv.FormatInt(q.ID, 10) {
					pq.Blocks = append(pq.Blocks, stepEnd(st))
				}
			}
		}
		v.Questions = append(v.Questions, pq)
	}
	v.Template = s.planTemplate(ctx, p)
	v.Companions = s.planCompanions(ctx, p, v.Template)
	v.ChangedAt = v.UpdatedAt
	for _, sv := range v.Sections {
		v.ChangedAt = max(v.ChangedAt, sv.UpdatedAt)
	}
	if v.Consults, err = s.Consults(ctx, ConsultFilter{PlanID: p.ID, NoAnswers: !answers}); err != nil {
		return v, err
	}
	v.Ready = planReady(v)
	return v, nil
}

func (s *Store) planStories(ctx context.Context, planID int64) ([]PlanStory, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, actor, title, change, today, planned, position FROM plan_stories WHERE plan_id = ? ORDER BY position, id`, planID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PlanStory
	for rows.Next() {
		var st PlanStory
		if err := rows.Scan(&st.ID, &st.Actor, &st.Title, &st.Change, &st.Today, &st.Planned, &st.Position); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

func (s *Store) planCriteria(ctx context.Context, planID int64) ([]PlanCriterion, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, coalesce(story_id, 0), text, state, met_by, coalesce(checked_at, ''), position FROM plan_criteria
		WHERE plan_id = ? ORDER BY position, id`, planID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PlanCriterion
	for rows.Next() {
		var c PlanCriterion
		if err := rows.Scan(&c.ID, &c.StoryID, &c.Text, &c.State, &c.MetBy, &c.CheckedAt, &c.Position); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) planSteps(ctx context.Context, p Plan, stories []PlanStory) ([]PlanStep, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT x.id, x.title, x.brief, x.repos, x.dod, x.size, x.agent_type, x.model, x.state, coalesce(x.task_id, ''),
		coalesce(t.name, ''), x.position FROM plan_steps x LEFT JOIN tasks t ON t.id = x.task_id WHERE x.plan_id = ? ORDER BY x.position, x.id`, p.ID)
	if err != nil {
		return nil, err
	}
	var out []PlanStep
	for rows.Next() {
		var st PlanStep
		var repos string
		if err := rows.Scan(&st.ID, &st.Title, &st.Brief, &repos, &st.DoD, &st.Size, &st.AgentType, &st.Model, &st.State, &st.TaskID, &st.TaskName, &st.Position); err != nil {
			rows.Close()
			return nil, err
		}
		st.Repos = strings.Fields(repos)
		out = append(out, st)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	links, err := s.db.QueryContext(ctx, `SELECT from_id, relation, to_kind, to_id FROM links
		WHERE from_kind = 'step' AND from_id IN (SELECT CAST(id AS TEXT) FROM plan_steps WHERE plan_id = ?) ORDER BY id`, p.ID)
	if err != nil {
		return nil, err
	}
	var ls []Link
	for links.Next() {
		l := Link{FromKind: "step"}
		if err := links.Scan(&l.FromID, &l.Relation, &l.ToKind, &l.ToID); err != nil {
			links.Close()
			return nil, err
		}
		ls = append(ls, l)
	}
	links.Close()
	if err := links.Err(); err != nil {
		return nil, err
	}
	at := map[string]int{}
	for i, st := range out {
		at[strconv.FormatInt(st.ID, 10)] = i
	}
	for _, l := range ls {
		i, ok := at[l.FromID]
		if !ok {
			continue
		}
		e := s.linkEnd(ctx, l.ToKind, l.ToID, out, stories)
		switch l.Relation {
		case "depends_on":
			out[i].DependsOn = append(out[i].DependsOn, e)
		case "covers":
			out[i].Covers = append(out[i].Covers, e)
		case "builds_on":
			out[i].BuildsOn = append(out[i].BuildsOn, e)
		}
	}
	return out, nil
}

func stepEnd(st PlanStep) LinkEnd {
	id := strconv.FormatInt(st.ID, 10)
	return LinkEnd{Kind: "step", ID: id, Ref: "step:" + id, Label: "step " + id + ": " + st.Title, Open: st.State != "done"}
}

// linkEnd names what a link points at, as it is now.
func (s *Store) linkEnd(ctx context.Context, kind, id string, steps []PlanStep, stories []PlanStory) LinkEnd {
	e := LinkEnd{Kind: kind, ID: id, Ref: kind + ":" + id, Label: kind + " " + id, Gone: true}
	n, _ := strconv.ParseInt(id, 10, 64)
	switch kind {
	case "step":
		if i := slices.IndexFunc(steps, func(st PlanStep) bool { return st.ID == n }); i >= 0 {
			return stepEnd(steps[i])
		}
	case "story":
		if i := slices.IndexFunc(stories, func(st PlanStory) bool { return st.ID == n }); i >= 0 {
			e.Label, e.Gone = "story "+id+": "+stories[i].Title, false
		}
	case "todo":
		if t, err := s.TodoByID(ctx, n); err == nil {
			e.Ref, e.Label, e.Gone, e.Open = "todo:"+t.Handle, "("+t.Handle+") "+t.Text, false, t.Status == "open"
		}
	case "task":
		if t, err := s.Task(ctx, id); err == nil {
			e.Ref, e.Label, e.Gone, e.Open = "task:"+t.Name, "task "+t.Name, false, t.Status == "active"
		}
	case "plan":
		if p, err := s.Plan(ctx, n); err == nil {
			e.Ref, e.Label, e.Gone, e.Open = "plan:"+p.Ref(), "plan "+p.Ref()+": "+p.Title, false, p.Open()
		}
	case "doc":
		if d, err := s.DocByID(ctx, id); err == nil {
			e.Ref, e.Label, e.Gone = "doc:"+d.Path, d.Path, false
			if rest, ok := strings.CutPrefix(d.Path, "plans/"); ok {
				if _, kind, ok := strings.Cut(strings.TrimSuffix(rest, ".md"), "/"); ok {
					if k, ok := planSection(kind); ok {
						e.Ref, e.Label = "section:"+kind, k.Title
					}
				}
			}
		}
	}
	return e
}

// planReady is the check a plan passes before it can be approved.
func planReady(v PlanView) []ReadyItem {
	stories := ReadyItem{Check: "Every story has acceptance criteria"}
	if len(v.Stories) == 0 {
		stories.Missing = append(stories.Missing, "no stories yet")
	}
	for _, st := range v.Stories {
		if len(st.Criteria) == 0 {
			stories.Missing = append(stories.Missing, fmt.Sprintf("story %d (%s) has none", st.ID, st.Title))
		}
	}
	// Any open todo a step depends on holds it back, whoever recorded it.
	questions := ReadyItem{Check: "No open question or todo blocks a step"}
	for _, st := range v.Steps {
		for _, d := range st.DependsOn {
			if d.Kind == "todo" && d.Open {
				questions.Missing = append(questions.Missing, fmt.Sprintf("%s blocks step %d", d.Label, st.ID))
			}
		}
	}
	steps := ReadyItem{Check: "Every step has a brief, a definition of done and its dependencies"}
	if len(v.Steps) == 0 {
		steps.Missing = append(steps.Missing, "no steps yet")
	}
	for _, st := range v.Steps {
		var lacks []string
		if st.Brief == "" {
			lacks = append(lacks, "no brief")
		}
		if st.DoD == "" {
			lacks = append(lacks, "no definition of done")
		}
		for _, d := range st.DependsOn {
			if d.Gone {
				lacks = append(lacks, "a dependency that was removed ("+d.Ref+")")
			}
		}
		if len(lacks) > 0 {
			steps.Missing = append(steps.Missing, fmt.Sprintf("step %d (%s): %s", st.ID, st.Title, strings.Join(lacks, ", ")))
		}
	}
	out := []ReadyItem{stories, questions, steps}
	if need := v.Template.ReadyNeeds; need != "" {
		name := v.Template.ReadyNeedsName()
		asked := ReadyItem{Check: name + " has reviewed the plan as it is now"}
		// A consult started in the same second as the last change is taken to
		// have read it: timestamps are to the second.
		counted := v.ReviewCountedConsult > 0 && v.ReviewCountedAt >= v.ChangedAt
		if !counted && !slices.ContainsFunc(v.Consults, func(c Consult) bool { return c.AgentType == need && c.State == "done" && c.StartedAt >= v.ChangedAt }) {
			last, hasLast := v.lastReview()
			switch comp, used := v.companion(need); {
			case used && comp.Used >= comp.Max:
				asked.Missing = append(asked.Missing, fmt.Sprintf("All %d of %s's consults for this plan are used: the operator can raise its limit in the plan template, or count its last review.", comp.Max, name))
			default:
				asked.Missing = append(asked.Missing, fmt.Sprintf("no answer from %s since the plan last changed: iwork consult %s \"<what to check>\"", name, need))
			}
			if hasLast {
				asked.Countable, asked.CountableAt = last.ID, last.StartedAt
			}
		}
		out = append(out, asked)
	}
	for i := range out {
		out[i].OK = len(out[i].Missing) == 0
	}
	return out
}

// Text is the plan as 'iwork plan show' prints it, and as its lead is given
// it when it starts.
func (v PlanView) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Plan %s: %s  (%s; project %s", v.Ref(), v.Title, v.State, v.ProjectName)
	if v.TaskName != "" {
		fmt.Fprintf(&b, ", task %s", v.TaskName)
	}
	b.WriteString(")\n")
	if v.Summary != "" {
		fmt.Fprintf(&b, "Summary: %s\n", v.Summary)
	}
	if v.Lead != nil {
		fmt.Fprintf(&b, "Lead: live on %s%s, session %s\n", v.Lead.ServerName, unknownMark(*v.Lead), v.Lead.ID)
	} else {
		fmt.Fprintf(&b, "Lead: not running ('iwork plan lead %s' starts it)\n", v.Ref())
	}
	if v.PanelURL != "" {
		fmt.Fprintf(&b, "Page: %s\n", v.PanelURL)
	}
	fmt.Fprintf(&b, "Template: %s (%s)\n", v.Template.Name, v.Template.Slug)
	b.WriteString("\nSections (iwork plan section cat <kind>):\n")
	for _, sv := range v.Sections {
		if sv.Written {
			fmt.Fprintf(&b, "  %-11s %s, %s\n", sv.Kind, humanBytes(sv.Size), localStamp(sv.UpdatedAt))
		}
	}
	var unwritten []string
	for _, sv := range v.Sections {
		if !sv.Written {
			unwritten = append(unwritten, sv.Kind)
		}
	}
	if len(unwritten) > 0 {
		fmt.Fprintf(&b, "  not written: %s\n", strings.Join(unwritten, ", "))
	}
	b.WriteString("\nStories:\n")
	if len(v.Stories) == 0 {
		b.WriteString("  (none)\n")
	}
	for _, st := range v.Stories {
		fmt.Fprintf(&b, "  story %d  %s: %s  (%s)\n", st.ID, st.Actor, st.Title, st.Change)
		if st.Today != "" {
			fmt.Fprintf(&b, "    Today: %s\n", indentRest(st.Today, "      "))
		}
		if st.Planned != "" {
			fmt.Fprintf(&b, "    Planned: %s\n", indentRest(st.Planned, "      "))
		}
		writeCriteria(&b, st.Criteria, "    ")
	}
	if len(v.DoD) > 0 {
		b.WriteString("\nDefinition of done (the feature's):\n")
		writeCriteria(&b, v.DoD, "  ")
	}
	b.WriteString("\nSteps:\n")
	if len(v.Steps) == 0 {
		b.WriteString("  (none)\n")
	}
	for _, st := range v.Steps {
		var meta []string
		if st.Size != "" {
			meta = append(meta, st.Size)
		}
		if len(st.Repos) > 0 {
			meta = append(meta, "repos "+strings.Join(st.Repos, " "))
		}
		if st.AgentType != "" || st.Model != "" {
			meta = append(meta, strings.TrimSpace("runs as "+st.AgentType+" "+st.Model))
		}
		if st.State != "planned" {
			meta = append(meta, st.State)
		}
		fmt.Fprintf(&b, "  step %d  %s", st.ID, st.Title)
		if len(meta) > 0 {
			fmt.Fprintf(&b, "  (%s)", strings.Join(meta, "; "))
		}
		b.WriteString("\n")
		if st.Brief != "" {
			fmt.Fprintf(&b, "    Brief: %s\n", indentRest(st.Brief, "      "))
		}
		if st.DoD != "" {
			fmt.Fprintf(&b, "    Done when: %s\n", indentRest(st.DoD, "      "))
		}
		for _, l := range []struct {
			label string
			ends  []LinkEnd
		}{{"Depends on", st.DependsOn}, {"Covers", st.Covers}, {"Builds on", st.BuildsOn}} {
			if len(l.ends) == 0 {
				continue
			}
			var names []string
			for _, e := range l.ends {
				n := e.Label
				if e.Gone {
					n += " (removed)"
				}
				names = append(names, n)
			}
			fmt.Fprintf(&b, "    %s: %s\n", l.label, strings.Join(names, "; "))
		}
	}
	writeDesign(&b, v.Design)
	if len(v.Decisions) > 0 {
		b.WriteString("\nDecisions:\n")
		for _, e := range v.Decisions {
			fmt.Fprintf(&b, "  %s  %s\n", e.Ref(), e.Text)
		}
	}
	var open []PlanQuestion
	for _, q := range v.Questions {
		if q.Status == "open" {
			open = append(open, q)
		}
	}
	if len(open) > 0 {
		b.WriteString("\nOpen questions:\n")
		for _, q := range open {
			fmt.Fprintf(&b, "  (%s) %s", q.Handle, q.Text)
			if len(q.Blocks) > 0 {
				var on []string
				for _, e := range q.Blocks {
					on = append(on, "step "+e.ID)
				}
				fmt.Fprintf(&b, "  (blocks %s)", strings.Join(on, ", "))
			}
			b.WriteString("\n")
		}
	}
	if len(v.Companions) > 0 {
		b.WriteString("\nCompanions (iwork consult <slug> \"<question>\"):\n")
		for _, c := range v.Companions {
			fmt.Fprintf(&b, "  %s  %s; %d of %d used\n", c.Type.Slug, c.Type.Name, c.Used, c.Max)
		}
	}
	if len(v.Consults) > 0 {
		b.WriteString("\nConsults (iwork consult show <id> prints an answer):\n")
		for _, c := range v.Consults[:min(len(v.Consults), 10)] {
			fmt.Fprintf(&b, "  %s  %s, %s, %s: %s\n", c.Ref(), c.TypeName, c.State, localStamp(c.StartedAt), runePrefix(oneline(c.Question), 100))
		}
	}
	if v.IsReady() {
		b.WriteString("\nReady to execute: yes\n")
	} else {
		b.WriteString("\nReady to execute: not yet\n")
	}
	for _, r := range v.Ready {
		mark := "[x]"
		if !r.OK {
			mark = "[ ]"
		}
		fmt.Fprintf(&b, "  %s %s\n", mark, r.Check)
		for _, m := range r.Missing {
			fmt.Fprintf(&b, "      %s\n", m)
		}
	}
	return b.String()
}

func writeCriteria(b *strings.Builder, cs []PlanCriterion, pad string) {
	for _, c := range cs {
		fmt.Fprintf(b, "%scriterion %d  %s", pad, c.ID, indentRest(c.Text, pad+"  "))
		if c.State != "open" {
			fmt.Fprintf(b, "  [%s%s]", c.State, map[bool]string{true: " by " + c.MetBy}[c.MetBy != ""])
		}
		b.WriteString("\n")
	}
}

// indentRest keeps the lines after the first of a multi-line field under it.
func indentRest(s, pad string) string {
	return strings.ReplaceAll(strings.TrimSpace(s), "\n", "\n"+pad)
}
