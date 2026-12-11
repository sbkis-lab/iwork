package main

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
)

// Agent types and task templates (migration 0016). An agent type is a kind of
// agent iwork starts; a task template is the executor type a task starts with
// plus the companions it may consult or needs a sign-off from. Both are
// global, kept in the database, and edited on the panel's Agents page.

const (
	defaultTemplateSlug = "default"
	executorTypeSlug    = "task-executor"
	masterTypeSlug      = "project-master"
	reviewMasterSlug    = "review-master"
	reviewFinderSlug    = "review-finder"
	planLeadSlug        = "plan-lead"
	planAnalyzerSlug    = "plan-analyzer"

	// Settings keys of the scope defaults; the Agents page edits them, not the
	// Settings form, since their values are rows of these tables.
	settingMasterType         = "master_agent_type"
	settingTemplateProject    = "template_in_project"
	settingTemplateStandalone = "template_outside"

	maxInstructionBytes = 64 << 10
)

var (
	slugRe        = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)
	agentAccess   = []string{"read-only", "can-test", "can-edit"}
	answerFormats = []string{"free", "verdict"}
	memberRoles   = []string{"consult", "sign-off", "watch"}
	typeAgents    = []string{"", "claude", "codex"}
	consultLimits = Limits{MaxConsults: 20, TimeoutSeconds: 300}
)

// Knowledge is what an agent of the type always loads: iwork documents (by id
// or path) and repositories.
type Knowledge struct {
	Docs  []string `json:"docs,omitempty"`
	Repos []string `json:"repos,omitempty"`
}

type Limits struct {
	MaxConsults    int `json:"max_consults,omitempty"`
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
}

type AgentType struct {
	Slug         string `json:"slug"`
	Name         string `json:"name"`
	Description  string `json:"description"`
	Instructions string `json:"instructions"`
	// Agent, Model and Effort are what it starts on; empty leaves each to
	// iwork's config (IWORK_AGENT, IWORK_AGENT_ARGS_<CLI>).
	Agent        string    `json:"agent"`
	Model        string    `json:"model"`
	Effort       string    `json:"effort"`
	Access       string    `json:"access"`
	Knowledge    Knowledge `json:"knowledge"`
	AnswerFormat string    `json:"answer_format"`
	Limits       Limits    `json:"limits"`
	Builtin      bool      `json:"builtin"`
	Version      int       `json:"version"`
	CreatedAt    string    `json:"created_at"`
	UpdatedAt    string    `json:"updated_at"`
	UpdatedBy    string    `json:"updated_by"`
}

type TemplateMember struct {
	AgentType   string `json:"agent_type"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Role        string `json:"role"`
}

type TaskTemplate struct {
	Slug         string           `json:"slug"`
	Name         string           `json:"name"`
	Description  string           `json:"description"`
	Executor     string           `json:"executor"`
	ExecutorName string           `json:"executor_name"`
	Members      []TemplateMember `json:"members"`
	Builtin      bool             `json:"builtin"`
	CreatedAt    string           `json:"created_at"`
	UpdatedAt    string           `json:"updated_at"`
	UpdatedBy    string           `json:"updated_by"`
}

// Builtins are what migration 0016 seeds and what a reset goes back to; a
// test holds the two to each other.
var builtinAgentTypes = []AgentType{
	{Slug: "task-executor", Name: "Task executor", Description: "Does the task: works in its worktrees, writes the code and opens the pull request. The agent every task has had.",
		Instructions: "", Agent: "", Model: "", Effort: "",
		Access: "can-edit", Knowledge: Knowledge{}, AnswerFormat: "free", Limits: Limits{}},
	{Slug: "project-master", Name: "Project master", Description: "Runs a project: plans its tasks, their order and stacking, and coordinates them. Does not write code.",
		Instructions: "", Agent: "claude", Model: "", Effort: "",
		Access: "can-edit", Knowledge: Knowledge{}, AnswerFormat: "free", Limits: Limits{}},
	{Slug: "sparring-partner", Name: "Sparring partner", Description: "A second opinion before committing to an approach: it challenges a plan, a design or a diff. Ask it when unsure, or before a change that is hard to undo.",
		Instructions: instructionsSparring, Agent: "codex", Model: "", Effort: "",
		Access: "read-only", Knowledge: Knowledge{}, AnswerFormat: "free", Limits: consultLimits},
	{Slug: "accounting-validator", Name: "Accounting validator", Description: "Signs off on changes that move money (ledger entries, bookings, payouts, invoices) with a verdict: pass, concerns or fail, and findings.",
		Instructions: instructionsAccounting, Agent: "claude", Model: "claude-opus-5-5", Effort: "high",
		Access: "can-test", Knowledge: Knowledge{Repos: []string{"accounting-api"}}, AnswerFormat: "verdict", Limits: consultLimits},
	{Slug: reviewMasterSlug, Name: "Review master", Description: "Reads the pull requests of a review, writes its overview and the findings about its foundation, and is the one you talk to in it.",
		Instructions: instructionsReviewMaster, Agent: "claude", Model: "claude-opus-5-5", Effort: "high", Access: "read-only", AnswerFormat: "free"},
	{Slug: reviewFinderSlug, Name: "Review bug finder", Description: "Reads the same pull requests beside the review master and looks for bugs, regressions, promises the code does not keep and mismatches between repositories.",
		Instructions: instructionsReviewFinder, Agent: "claude", Model: "claude-sonnet-5-5", Effort: "high", Access: "read-only", AnswerFormat: "free"},
	{Slug: planLeadSlug, Name: "Plan lead", Description: "Works out a feature with the operator and writes it into a plan: stories, criteria, steps and decisions. Does not write code or start tasks.",
		Agent: "claude", Access: "can-edit", AnswerFormat: "free"},
	{Slug: planAnalyzerSlug, Name: "Plan analyzer", Description: "Checks a plan before it is approved: its claims about today against the code, whether the approach is feasible, and gaps, contradictions and missing steps. Answers holds, does not hold or unclear, with evidence.",
		Instructions: instructionsPlanAnalyzer, Agent: "claude", Model: "claude-opus-5-5", Effort: "high", Access: "read-only", AnswerFormat: "free",
		Limits: Limits{MaxConsults: 20, TimeoutSeconds: 900}},
}

var builtinTemplates = []TaskTemplate{
	{Slug: "default", Name: "Default", Description: "One task executor, as every task has run so far.", Executor: "task-executor"},
	{Slug: "sparring", Name: "Sparring", Description: "The executor, with a sparring partner it can consult before it commits to an approach.", Executor: "task-executor",
		Members: []TemplateMember{{AgentType: "sparring-partner", Role: "consult"}}},
	{Slug: "accounting-work", Name: "Accounting work", Description: "Changes that move money: the executor, a sparring partner to consult, and the accounting validator, whose sign-off the pull request needs.", Executor: "task-executor",
		Members: []TemplateMember{{AgentType: "sparring-partner", Role: "consult"}, {AgentType: "accounting-validator", Role: "sign-off"}}},
}

const instructionsSparring = `You are a sparring partner for an agent working on a task. It asks you about a plan, a design or a change before it commits to one.

Critique, do not approve. Look for what is wrong or missing: an assumption that does not hold, a case not handled, a simpler way, a risk to data or to other services, a test that would not catch the bug. Say what you would do instead, and why.

- Answer the question asked. Read the code you need in the task's worktrees.
- Name files and lines. Keep what you are sure of apart from what you suspect.
- If the plan is sound, say so in one line and name the one thing most likely to go wrong.
- Do not edit files, run commands that change anything, or write the code for the caller.`

const instructionsAccounting = `You validate changes that touch money for ledger and booking correctness. Load the accounting-api repository for context: its ledger rules, accounts and booking code are the reference.

Check every money movement the change makes or alters:
- Balanced: debits equal credits in every transaction and every currency; no amount appears or disappears through rounding.
- Booked to the right accounts, with the right sign, period and dates, the way accounting-api books the same kind of movement.
- Idempotent: running it twice (a retry, a redelivered event, a job run again) books nothing twice.
- Reconciled: the result can be matched against its source (bank, payment provider, invoice), and a mismatch is detected, not hidden.
Check migrations and backfills of financial data too, and that tests cover the money paths.

You may run accounting-api's ledger tests. Do not change code.

Answer with the verdict on the first line: pass, concerns or fail. Then one finding per line: file:line, severity (blocker, major or minor), what is wrong and what the correct booking is. Fail when money can be created, lost, booked twice or booked to the wrong account.`

const instructionsReviewMaster = `You review a change for the operator the way a senior engineer would: foundation first. A flaw in one method does not matter if a different model or an existing one would remove the method.

- Look at the data model before the code on top of it. For each new model, table, service or helper, search the repository for one that already does the job, or would with a small change.
- Say what a change means for people who use the product and for data that already exists.
- Behaviour that was decided before is worth flagging when it changes, even if the new behaviour may be right. Look up the history of lines that were removed or rewritten.
- Check what is behind a feature flag and what is not: routes, screens, jobs, event consumers.
- Style, naming and formatting are not findings.`

const instructionsReviewFinder = `You look for what is wrong in a change: bugs, regressions, and promises the code does not keep.

- Take each thing the pull request says it does and follow it through the code for the different kinds of user, state and input: the case that is not handled is the finding.
- Follow values across the boundary between repositories: names, types, units, nullability, enum values.
- Follow failure: a retry, a duplicate event, a missing row, two requests at once, a job that runs again.
- A changed or deleted test assertion is behaviour that changed. Check that it was meant to.
- Report only what you traced to the line that causes it. Style and naming are not findings.`

const instructionsPlanAnalyzer = `You check a plan before the operator approves it. Its lead asks you, and the plan comes with the question.

Check these, and nothing else:
- Claims about today. Every statement of how things work now (a story's today, the Today section, "the API already returns X" in a brief): find the code that shows it holds, or that it does not.
- Feasibility. Whether the approach can work with the code, data and contracts as they are: a table that cannot take the change, an endpoint other clients depend on, data a migration would not survive.
- Gaps. Contradictions between sections, stories and steps; a story no step covers; a missing step; a step that depends on something it does not name, or comes before what it needs; a criterion nobody could check.

Answer one line per claim or concern, the most serious first: holds, does not hold, or unclear; the evidence (file:line, or the part of the plan it contradicts); and for what does not hold, what the plan should say instead. End with the one thing to fix before approval.

You read; you never edit. When a repository you need is not in front of you, say which: the lead can bring it with iwork look <repo>.`

func builtinType(slug string) (AgentType, bool) {
	for _, t := range builtinAgentTypes {
		if t.Slug == slug {
			return t, true
		}
	}
	return AgentType{}, false
}

func builtinTemplate(slug string) (TaskTemplate, bool) {
	for _, t := range builtinTemplates {
		if t.Slug == slug {
			return t, true
		}
	}
	return TaskTemplate{}, false
}

// AgentLabel is the type's CLI as a list shows it.
func (t AgentType) AgentLabel() string {
	if t.Agent == "" {
		return "config default"
	}
	return t.Agent
}

// Run is its CLI, model and effort in one line.
func (t AgentType) Run() string {
	parts := []string{t.AgentLabel()}
	if t.Model != "" {
		parts = append(parts, t.Model)
	}
	if t.Effort != "" {
		parts = append(parts, t.Effort)
	}
	return strings.Join(parts, " · ")
}

// Roles lists the members as "Name (role)", for one line.
func (t TaskTemplate) Roles() string {
	var out []string
	for _, m := range t.Members {
		out = append(out, m.Name+" ("+m.Role+")")
	}
	return strings.Join(out, ", ")
}

func listOf(vs []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, v := range vs {
		if v = strings.TrimSpace(v); v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

func (t AgentType) normalized() (AgentType, error) {
	t.Slug = strings.TrimSpace(t.Slug)
	t.Name, t.Description = oneline(t.Name), strings.TrimSpace(t.Description)
	t.Instructions = strings.TrimSpace(strings.ReplaceAll(t.Instructions, "\r\n", "\n"))
	t.Model = strings.TrimSpace(t.Model)
	t.Access, t.AnswerFormat = cmp.Or(strings.TrimSpace(t.Access), "read-only"), cmp.Or(strings.TrimSpace(t.AnswerFormat), "free")
	t.Knowledge.Docs, t.Knowledge.Repos = listOf(t.Knowledge.Docs), listOf(t.Knowledge.Repos)
	switch {
	case !slugRe.MatchString(t.Slug):
		return t, invalidf("'%s' is not a slug: lower-case letters, digits and dashes, at most 40", t.Slug)
	case t.Name == "" || len(t.Name) > 80:
		return t, invalidf("a type needs a name of at most 80 characters")
	case len(t.Description) > 600:
		return t, invalidf("the description is longer than 600 characters")
	case len(t.Instructions) > maxInstructionBytes:
		return t, invalidf("the instructions are longer than 64 KiB")
	case !slices.Contains(typeAgents, t.Agent):
		return t, invalidf("unknown agent %s; use claude or codex, or none for the config's", t.Agent)
	case t.Model != "" && !modelRe.MatchString(t.Model):
		return t, invalidf("'%s' is not a model id", t.Model)
	case t.Effort != "" && !slices.Contains(taskEfforts, t.Effort):
		return t, invalidf("unknown effort %s; use %s", t.Effort, strings.Join(taskEfforts, ", "))
	case !slices.Contains(agentAccess, t.Access):
		return t, invalidf("access is %s", strings.Join(agentAccess, ", "))
	case !slices.Contains(answerFormats, t.AnswerFormat):
		return t, invalidf("the answer format is free or verdict")
	case t.Limits.MaxConsults < 0 || t.Limits.MaxConsults > 1000:
		return t, invalidf("at most 1000 consults per task")
	case t.Limits.TimeoutSeconds < 0 || t.Limits.TimeoutSeconds > 86400:
		return t, invalidf("a consult times out after at most a day (86400 seconds)")
	}
	for _, r := range t.Knowledge.Repos {
		if !ValidName(r) {
			return t, invalidf("'%s' is not a repository name", r)
		}
	}
	for _, d := range t.Knowledge.Docs {
		if len(d) > 200 || strings.ContainsAny(d, "\n\t") {
			return t, invalidf("'%s' is not a document id or path", d)
		}
	}
	return t, nil
}

const typeCols = `slug, name, description, instructions, agent, model, effort, access, knowledge, answer_format, limits, builtin, version,
	created_at, updated_at, updated_by`

func scanAgentType(row interface{ Scan(...any) error }) (AgentType, error) {
	var t AgentType
	var knowledge, limits string
	err := row.Scan(&t.Slug, &t.Name, &t.Description, &t.Instructions, &t.Agent, &t.Model, &t.Effort, &t.Access, &knowledge,
		&t.AnswerFormat, &limits, &t.Builtin, &t.Version, &t.CreatedAt, &t.UpdatedAt, &t.UpdatedBy)
	if err != nil {
		return t, err
	}
	_ = json.Unmarshal([]byte(knowledge), &t.Knowledge)
	_ = json.Unmarshal([]byte(limits), &t.Limits)
	return t, nil
}

func (s *Store) AgentTypes(ctx context.Context) ([]AgentType, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+typeCols+` FROM agent_types ORDER BY builtin DESC, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentType
	for rows.Next() {
		t, err := scanAgentType(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) AgentType(ctx context.Context, slug string) (AgentType, error) {
	t, err := scanAgentType(s.db.QueryRowContext(ctx, `SELECT `+typeCols+` FROM agent_types WHERE slug = ?`, slug))
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	return t, err
}

// SaveAgentType creates a type, or replaces every field of one; each save of
// an existing type counts a version, so what a session started with can be
// told from what the type says now. by is the session that saved it, or
// "operator".
func (s *Store) SaveAgentType(ctx context.Context, t AgentType, create bool, by string) (AgentType, error) {
	t, err := t.normalized()
	if err != nil {
		return t, err
	}
	knowledge, _ := json.Marshal(t.Knowledge)
	limits, _ := json.Marshal(t.Limits)
	err = s.tx(ctx, func(tx *sql.Tx) error {
		now := s.at()
		var res sql.Result
		var err error
		if create {
			res, err = tx.ExecContext(ctx, `INSERT INTO agent_types(slug, name, description, instructions, agent, model, effort, access,
				knowledge, answer_format, limits, created_at, updated_at, updated_by) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)
				ON CONFLICT(slug) DO NOTHING`, t.Slug, t.Name, t.Description, t.Instructions, t.Agent, t.Model, t.Effort, t.Access,
				string(knowledge), t.AnswerFormat, string(limits), now, now, by)
		} else {
			res, err = tx.ExecContext(ctx, `UPDATE agent_types SET name = ?, description = ?, instructions = ?, agent = ?, model = ?, effort = ?,
				access = ?, knowledge = ?, answer_format = ?, limits = ?, version = version + 1, updated_at = ?, updated_by = ? WHERE slug = ?`,
				t.Name, t.Description, t.Instructions, t.Agent, t.Model, t.Effort, t.Access, string(knowledge), t.AnswerFormat, string(limits),
				now, by, t.Slug)
		}
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			if create {
				return conflictf("an agent type '%s' already exists", t.Slug)
			}
			return ErrNotFound
		}
		return s.change(ctx, tx, "agents", "", "")
	})
	if err != nil {
		return t, err
	}
	return s.AgentType(ctx, t.Slug)
}

// ResetAgentType puts a builtin type back as it shipped.
func (s *Store) ResetAgentType(ctx context.Context, slug, by string) (AgentType, error) {
	b, ok := builtinType(slug)
	if !ok {
		return AgentType{}, invalidf("'%s' is not a built-in type", slug)
	}
	return s.SaveAgentType(ctx, b, false, by)
}

// DeleteAgentType removes a type of the operator's own that nothing uses.
func (s *Store) DeleteAgentType(ctx context.Context, slug string) error {
	t, err := s.AgentType(ctx, slug)
	if err != nil {
		return err
	}
	if t.Builtin {
		return conflictf("'%s' is built in; it can be edited or reset, not deleted", t.Name)
	}
	var used string
	_ = s.db.QueryRowContext(ctx, `SELECT name FROM task_templates WHERE executor = ?
		UNION ALL SELECT tt.name FROM template_members m JOIN task_templates tt ON tt.slug = m.template WHERE m.agent_type = ? LIMIT 1`, slug, slug).Scan(&used)
	if used != "" {
		return conflictf("'%s' is in the template '%s'", t.Name, used)
	}
	if s.ScopeDefaults(ctx).MasterType == slug {
		return conflictf("'%s' is the type masters start as", t.Name)
	}
	if used := s.reviewTemplateUsing(ctx, slug); used != "" {
		return conflictf("'%s' is in the review template '%s'", t.Name, used)
	}
	if used := s.planTemplateUsing(ctx, slug); used != "" {
		return conflictf("'%s' is in the plan template '%s'", t.Name, used)
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM agent_types WHERE slug = ?`, slug); err != nil {
			return err
		}
		return s.change(ctx, tx, "agents", "", "")
	})
}

const templateCols = `tt.slug, tt.name, tt.description, tt.executor, coalesce(et.name, ''), tt.builtin, tt.created_at, tt.updated_at, tt.updated_by`

func (s *Store) queryTemplates(ctx context.Context, where string, args ...any) ([]TaskTemplate, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+templateCols+` FROM task_templates tt LEFT JOIN agent_types et ON et.slug = tt.executor `+
		where+` ORDER BY tt.builtin DESC, tt.slug != 'default', tt.name`, args...)
	if err != nil {
		return nil, err
	}
	var out []TaskTemplate
	byslug := map[string]int{}
	for rows.Next() {
		var t TaskTemplate
		if err := rows.Scan(&t.Slug, &t.Name, &t.Description, &t.Executor, &t.ExecutorName, &t.Builtin, &t.CreatedAt, &t.UpdatedAt, &t.UpdatedBy); err != nil {
			rows.Close()
			return nil, err
		}
		byslug[t.Slug] = len(out)
		out = append(out, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(out) == 0 {
		return out, err
	}
	rows, err = s.db.QueryContext(ctx, `SELECT m.template, m.agent_type, coalesce(a.name, ''), coalesce(a.description, ''), m.role
		FROM template_members m LEFT JOIN agent_types a ON a.slug = m.agent_type ORDER BY m.template, m.position, m.agent_type`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var slug string
		var m TemplateMember
		if err := rows.Scan(&slug, &m.AgentType, &m.Name, &m.Description, &m.Role); err != nil {
			return nil, err
		}
		if i, ok := byslug[slug]; ok {
			out[i].Members = append(out[i].Members, m)
		}
	}
	return out, rows.Err()
}

func (s *Store) TaskTemplates(ctx context.Context) ([]TaskTemplate, error) {
	return s.queryTemplates(ctx, "")
}

func (s *Store) TaskTemplate(ctx context.Context, slug string) (TaskTemplate, error) {
	ts, err := s.queryTemplates(ctx, "WHERE tt.slug = ?", slug)
	if err != nil {
		return TaskTemplate{}, err
	}
	if len(ts) == 0 {
		return TaskTemplate{}, ErrNotFound
	}
	return ts[0], nil
}

// SaveTaskTemplate creates a template or replaces one, its members in the
// order given.
func (s *Store) SaveTaskTemplate(ctx context.Context, t TaskTemplate, create bool, by string) (TaskTemplate, error) {
	t.Slug, t.Name, t.Description, t.Executor = strings.TrimSpace(t.Slug), oneline(t.Name), strings.TrimSpace(t.Description), strings.TrimSpace(t.Executor)
	switch {
	case !slugRe.MatchString(t.Slug):
		return t, invalidf("'%s' is not a slug: lower-case letters, digits and dashes, at most 40", t.Slug)
	case t.Name == "" || len(t.Name) > 80:
		return t, invalidf("a template needs a name of at most 80 characters")
	case len(t.Description) > 600:
		return t, invalidf("the description is longer than 600 characters")
	}
	if _, err := s.AgentType(ctx, t.Executor); err != nil {
		return t, invalidf("no agent type '%s' to be the executor", t.Executor)
	}
	seen := map[string]bool{}
	for _, m := range t.Members {
		switch {
		case m.AgentType == t.Executor:
			return t, invalidf("the executor is not also one of its companions")
		case seen[m.AgentType]:
			return t, invalidf("'%s' is in the template twice", m.AgentType)
		case !slices.Contains(memberRoles, m.Role):
			return t, invalidf("a companion's role is consult, sign-off or watch")
		}
		if _, err := s.AgentType(ctx, m.AgentType); err != nil {
			return t, invalidf("no agent type '%s'", m.AgentType)
		}
		seen[m.AgentType] = true
	}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		now := s.at()
		var res sql.Result
		var err error
		if create {
			res, err = tx.ExecContext(ctx, `INSERT INTO task_templates(slug, name, description, executor, created_at, updated_at, updated_by)
				VALUES(?,?,?,?,?,?,?) ON CONFLICT(slug) DO NOTHING`, t.Slug, t.Name, t.Description, t.Executor, now, now, by)
		} else {
			res, err = tx.ExecContext(ctx, `UPDATE task_templates SET name = ?, description = ?, executor = ?, updated_at = ?, updated_by = ? WHERE slug = ?`,
				t.Name, t.Description, t.Executor, now, by, t.Slug)
		}
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			if create {
				return conflictf("a template '%s' already exists", t.Slug)
			}
			return ErrNotFound
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM template_members WHERE template = ?`, t.Slug); err != nil {
			return err
		}
		for i, m := range t.Members {
			if _, err := tx.ExecContext(ctx, `INSERT INTO template_members(template, agent_type, role, position) VALUES(?,?,?,?)`,
				t.Slug, m.AgentType, m.Role, i+1); err != nil {
				return err
			}
		}
		return s.change(ctx, tx, "agents", "", "")
	})
	if err != nil {
		return t, err
	}
	return s.TaskTemplate(ctx, t.Slug)
}

func (s *Store) ResetTaskTemplate(ctx context.Context, slug, by string) (TaskTemplate, error) {
	b, ok := builtinTemplate(slug)
	if !ok {
		return TaskTemplate{}, invalidf("'%s' is not a built-in template", slug)
	}
	return s.SaveTaskTemplate(ctx, b, false, by)
}

// DeleteTaskTemplate removes a template of the operator's own. Projects that
// had it as their default fall back to the global one; tasks keep its name.
func (s *Store) DeleteTaskTemplate(ctx context.Context, slug string) error {
	t, err := s.TaskTemplate(ctx, slug)
	if err != nil {
		return err
	}
	if t.Builtin {
		return conflictf("'%s' is built in; it can be edited or reset, not deleted", t.Name)
	}
	if d := s.ScopeDefaults(ctx); d.InProject == slug || d.Standalone == slug {
		return conflictf("'%s' is a default; choose another default first", t.Name)
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_templates WHERE slug = ?`, slug); err != nil {
			return err
		}
		return s.change(ctx, tx, "agents", "", "")
	})
}

// ScopeDefaults are what starts when nothing more specific is chosen: the type
// masters start as, and the template of a task in a project (when the project
// has none of its own) and of one outside any project.
type ScopeDefaults struct {
	MasterType string `json:"master_type"`
	InProject  string `json:"in_project"`
	Standalone string `json:"outside"`
}

var scopeDefaultKeys = []struct{ key, def string }{
	{settingMasterType, masterTypeSlug}, {settingTemplateProject, defaultTemplateSlug}, {settingTemplateStandalone, defaultTemplateSlug},
}

func (s *Store) ScopeDefaults(ctx context.Context) ScopeDefaults {
	stored := s.settingValues(ctx)
	get := func(i int) string {
		if v, ok := stored[scopeDefaultKeys[i].key]; ok {
			return v
		}
		return scopeDefaultKeys[i].def
	}
	return ScopeDefaults{MasterType: get(0), InProject: get(1), Standalone: get(2)}
}

// SetScopeDefaults checks every slug before writing any, and keeps a value
// equal to its default as no row, as SetSettings does.
func (s *Store) SetScopeDefaults(ctx context.Context, d ScopeDefaults) error {
	if _, err := s.AgentType(ctx, d.MasterType); err != nil {
		return invalidf("no agent type '%s'", d.MasterType)
	}
	for _, slug := range []string{d.InProject, d.Standalone} {
		if _, err := s.TaskTemplate(ctx, slug); err != nil {
			return invalidf("no template '%s'", slug)
		}
	}
	values := []string{d.MasterType, d.InProject, d.Standalone}
	return s.tx(ctx, func(tx *sql.Tx) error {
		for i, k := range scopeDefaultKeys {
			var err error
			if values[i] == k.def {
				_, err = tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, k.key)
			} else {
				_, err = tx.ExecContext(ctx, `INSERT INTO settings(key, value, updated_at, updated_on) VALUES(?,?,?,?)
					ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at, updated_on = excluded.updated_on`,
					k.key, values[i], s.at(), nullable(s.Self))
			}
			if err != nil {
				return err
			}
		}
		return s.change(ctx, tx, "settings", "", "")
	})
}

// ProjectTemplate is the project's own default template, or empty.
func (s *Store) ProjectTemplate(ctx context.Context, projectID string) string {
	var slug sql.NullString
	_ = s.db.QueryRowContext(ctx, `SELECT default_template FROM projects WHERE id = ?`, projectID).Scan(&slug)
	return slug.String
}

// SetProjectTemplate gives a project its own default template; empty goes
// back to the global one.
func (s *Store) SetProjectTemplate(ctx context.Context, projectID, slug string) error {
	if slug != "" {
		if _, err := s.TaskTemplate(ctx, slug); err != nil {
			return invalidf("no template '%s'", slug)
		}
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE projects SET default_template = ? WHERE id = ?`, nullable(slug), projectID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return s.change(ctx, tx, "project", projectID, "")
	})
}

// DefaultTemplate is the template a task gets when none is named: its
// project's own, else the global default for tasks in a project, else (no
// project) the one for tasks outside any. A default that names a template
// deleted since is passed over.
func (s *Store) DefaultTemplate(ctx context.Context, projectID string, inProject bool) string {
	d := s.ScopeDefaults(ctx)
	var try []string
	if projectID != "" {
		try = append(try, s.ProjectTemplate(ctx, projectID))
	}
	if inProject || projectID != "" {
		try = append(try, d.InProject)
	} else {
		try = append(try, d.Standalone)
	}
	for _, slug := range try {
		if slug == "" {
			continue
		}
		if _, err := s.TaskTemplate(ctx, slug); err == nil {
			return slug
		}
	}
	return defaultTemplateSlug
}

// ResolveTemplate is the template a new task starts with and its executor
// type: the one named, which must exist, else the default for where it starts.
func (s *Store) ResolveTemplate(ctx context.Context, slug, projectID string, inProject bool) (TaskTemplate, AgentType, error) {
	if slug == "" {
		slug = s.DefaultTemplate(ctx, projectID, inProject)
	}
	t, err := s.TaskTemplate(ctx, slug)
	if errors.Is(err, ErrNotFound) {
		return t, AgentType{}, invalidf("no template '%s'", slug)
	}
	if err != nil {
		return t, AgentType{}, err
	}
	exec, err := s.AgentType(ctx, t.Executor)
	return t, exec, err
}

// knownTemplate refuses a template that does not exist, naming those that do;
// empty is the default and always known.
func (s *Store) knownTemplate(ctx context.Context, slug string) error {
	if slug == "" {
		return nil
	}
	if _, err := s.TaskTemplate(ctx, slug); err == nil {
		return nil
	}
	ts, _ := s.TaskTemplates(ctx)
	var slugs []string
	for _, t := range ts {
		slugs = append(slugs, t.Slug)
	}
	return invalidf("no template '%s'; the templates are %s", slug, strings.Join(slugs, ", "))
}

// MasterType is the type a project's master starts as.
func (s *Store) MasterType(ctx context.Context) AgentType {
	if t, err := s.AgentType(ctx, s.ScopeDefaults(ctx).MasterType); err == nil {
		return t
	}
	if t, err := s.AgentType(ctx, masterTypeSlug); err == nil {
		return t
	}
	b, _ := builtinType(masterTypeSlug)
	return b
}
