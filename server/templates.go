package main

import (
	"bytes"
	"context"
	"database/sql"
	"embed"
	"errors"
	"io"
	"slices"
	"text/template"
)

// The text agents are given (the CLAUDE.md / AGENTS.md block, the session
// briefs, the guide) is rendered by the server, so every machine pointed at
// one database gives its agents the same instructions. Defaults are compiled
// in; a row in templates overrides one, server-wide or for one project.

//go:embed templates/*.md
var templateFS embed.FS

var TemplateNames = []string{"task-context", "project-context", "task-session", "master-session", "plan-session", "agent-guide", "assistant", "turn-classifier"}

func validTemplate(name string) bool {
	for _, n := range TemplateNames {
		if n == name {
			return true
		}
	}
	return false
}

type TemplateData struct {
	Task    *Task
	Project *Project
	Goal    string
	Server  ServerInfo
	// Repos and Groups are what '-r' takes on this machine, for the assistant.
	Repos  []string
	Groups []RepoGroup
	// Map is what each repository is and who uses it.
	Map string
	// RepoDir is where those repositories are checked out, which the assistant
	// may search.
	RepoDir string
	// Operator and Message are the operator's message that began a turn and the
	// agent's last message of it, for the turn classifier.
	Operator  string
	Message   string
	Questions []QuestionItem
	// TaskTemplate is the template a task started with, and Role the type its
	// agent is (a master's is the master type); Role's instructions are the
	// "Your role" section. Nil for a task from before templates.
	TaskTemplate *TaskTemplate
	Role         *AgentType
	// Templates are every task template, for the assistant to suggest one.
	Templates []TaskTemplate
	// ReviewWatch: iwork tells task agents about their PRs (review comments,
	// failing checks, conflicts, queue drops), so they need not watch them.
	ReviewWatch bool
	// Plan is the plan a lead works on, with the sections it may have and the
	// agent types its steps may run as.
	Plan       *Plan
	Sections   []PlanSectionKind
	AgentTypes []AgentType
	// PlanTemplate is the template the plan is worked out with, and
	// Companions those its lead may consult.
	PlanTemplate *PlanTemplate
	Companions   []Companion
}

func DefaultTemplate(name string) (string, error) {
	if !validTemplate(name) {
		return "", invalidf("no template %q", name)
	}
	b, err := templateFS.ReadFile("templates/" + name + ".md")
	return string(b), err
}

// Template returns the body in force for a project (its own, else the
// server-wide one, else the default) and where it came from.
func (s *Store) Template(ctx context.Context, name, projectID string) (body, source string, err error) {
	if !validTemplate(name) {
		return "", "", invalidf("no template %q", name)
	}
	if projectID != "" {
		err = s.db.QueryRowContext(ctx, `SELECT body FROM templates WHERE name = ? AND project_id = ?`, name, projectID).Scan(&body)
		if err == nil {
			return body, "project", nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", "", err
		}
	}
	err = s.db.QueryRowContext(ctx, `SELECT body FROM templates WHERE name = ? AND project_id IS NULL`, name).Scan(&body)
	if err == nil {
		return body, "server", nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", "", err
	}
	body, err = DefaultTemplate(name)
	return body, "default", err
}

const maxTemplateBytes = 1 << 20

func (s *Store) SetTemplate(ctx context.Context, name, projectID, body, sessionID string) error {
	if !validTemplate(name) {
		return invalidf("no template %q", name)
	}
	if len(body) > maxTemplateBytes {
		return invalidf("a template may be at most 1 MiB")
	}
	t, err := parseTemplate(name, body)
	if err != nil {
		return invalidf("the template does not parse: %v", err)
	}
	// A reference that parses but cannot be filled (a misspelt field) would
	// otherwise break every render of it, so it is tried on sample data first.
	for _, data := range templateSamples(name) {
		if err := t.Execute(io.Discard, data); err != nil {
			return invalidf("the template does not render: %v", err)
		}
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM templates WHERE name = ? AND coalesce(project_id, '') = ?`, name, projectID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO templates(name, project_id, body, updated_at, updated_by) VALUES(?,?,?,?,?)`,
			name, nullable(projectID), body, s.at(), nullable(sessionID)); err != nil {
			return err
		}
		return s.change(ctx, tx, "template", projectID, "")
	})
}

func parseTemplate(name, body string) (*template.Template, error) {
	return template.New(name).Option("missingkey=zero").Parse(body)
}

// templateSamples are the shapes Render is called with for each template: a
// task's with and without a project, a project's without a task, and the
// guide with either.
func templateSamples(name string) []TemplateData {
	task := &Task{ID: newID(), Name: "sample-task", Branch: "sample-task", BaseRef: "main", Status: "active",
		Repos: []TaskRepo{{Repo: "sample-repo", Branch: "sample-task", Base: "main"}}, Template: "sample", AgentType: "sample-type"}
	project := &Project{ID: newID(), Name: "sample-project"}
	server := ServerInfo{Name: "sample-machine"}
	tmpl := &TaskTemplate{Slug: "sample", Name: "Sample", Executor: "sample-type", ExecutorName: "Sample type",
		Members: []TemplateMember{{AgentType: "sample-peer", Name: "Sample peer", Role: "consult"}}}
	role := &AgentType{Slug: "sample-type", Name: "Sample type", Instructions: "Do the sample.\n", Access: "can-edit", AnswerFormat: "free"}
	forTask := []TemplateData{{Task: task, Project: project, Goal: "A goal.", Server: server, TaskTemplate: tmpl, Role: role}, {Task: task, Server: server}}
	forProject := TemplateData{Project: project, Goal: "A goal.", Server: server, Role: role}
	switch name {
	case "task-context", "task-session":
		return forTask
	case "project-context", "master-session":
		return []TemplateData{forProject}
	case "plan-session":
		return []TemplateData{{Project: project, Server: server, Plan: &Plan{ID: 1, ProjectID: project.ID, ProjectName: project.Name, Title: "A sample plan", State: "drafting"},
			Sections: PlanSections, AgentTypes: []AgentType{*role}, Role: role,
			PlanTemplate: &PlanTemplate{Slug: "sample", Name: "Sample", Lead: "sample-type", LeadInstructions: "Plan the sample.", ReadyNeeds: "sample-peer",
				Companions: []PlanCompanion{{AgentType: "sample-peer", Name: "Sample peer", Max: 3}}},
			Companions: []Companion{{Type: AgentType{Slug: "sample-peer", Name: "Sample peer", Description: "Checks the sample."}, Role: "consult", Max: 3}}}}
	case "turn-classifier":
		return []TemplateData{{Server: server, Operator: "Fix the export.", Message: "Done. Anything else?", Questions: []QuestionItem{{ID: 1, Text: "Which plan?"}}}, {Server: server}}
	case "assistant":
		return []TemplateData{{Server: server, Repos: []string{"sample-repo"}, Map: "sample-repo: a sample\n", Groups: []RepoGroup{{Name: "stack", Repos: "sample-repo other-repo"}},
			Templates: []TaskTemplate{*tmpl}}, {Server: server}}
	}
	return append(forTask, forProject)
}

func (s *Store) ResetTemplate(ctx context.Context, name, projectID string) error {
	if !validTemplate(name) {
		return invalidf("no template %q", name)
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM templates WHERE name = ? AND coalesce(project_id, '') = ?`, name, projectID); err != nil {
			return err
		}
		return s.change(ctx, tx, "template", projectID, "")
	})
}

func (s *Store) Render(ctx context.Context, name string, task *Task, project *Project) (string, error) {
	projectID := ""
	if project != nil {
		projectID = project.ID
	}
	body, _, err := s.Template(ctx, name, projectID)
	if err != nil {
		return "", err
	}
	data := TemplateData{Task: task, Project: project, ReviewWatch: s.ReviewSettings(ctx).On}
	if project != nil {
		data.Goal = s.ProjectGoal(ctx, project.ID)
	}
	data.TaskTemplate, data.Role = s.roleOf(ctx, name, task, project)
	return s.execTemplate(ctx, name, body, data)
}

// roleOf is the template and agent type a template is rendered for: a task's
// own, or for a project's master the master type.
func (s *Store) roleOf(ctx context.Context, name string, task *Task, project *Project) (*TaskTemplate, *AgentType) {
	if task == nil {
		if project != nil && name == "master-session" {
			t := s.MasterType(ctx)
			return nil, &t
		}
		return nil, nil
	}
	var tmpl *TaskTemplate
	if task.Template != "" {
		if t, err := s.TaskTemplate(ctx, task.Template); err == nil {
			tmpl = &t
		} else {
			tmpl = &TaskTemplate{Slug: task.Template, Name: task.Template}
		}
	}
	if task.AgentType == "" {
		return tmpl, nil
	}
	if t, err := s.AgentType(ctx, task.AgentType); err == nil {
		return tmpl, &t
	}
	return tmpl, &AgentType{Slug: task.AgentType, Name: task.AgentType}
}

// RenderPlanSession is what a plan's lead is told when it starts.
func (s *Store) RenderPlanSession(ctx context.Context, planID int64) (string, error) {
	p, err := s.Plan(ctx, planID)
	if err != nil {
		return "", err
	}
	project, err := s.Project(ctx, p.ProjectID)
	if err != nil {
		return "", err
	}
	body, _, err := s.Template(ctx, "plan-session", p.ProjectID)
	if err != nil {
		return "", err
	}
	t := s.planTemplate(ctx, p)
	data := TemplateData{Project: &project, Plan: &p, Sections: PlanSections, PlanTemplate: &t, Companions: s.planCompanions(ctx, p, t)}
	data.AgentTypes, _ = s.stepAgentTypes(ctx)
	if lead, err := s.AgentType(ctx, t.Lead); err == nil {
		data.Role = &lead
	}
	return s.execTemplate(ctx, "plan-session", body, data)
}

// RenderAssistant is the assistant's instructions, with the repos tasks can
// be started in.
func (s *Store) RenderAssistant(ctx context.Context, repos []string, repoDir string) (string, error) {
	body, _, err := s.Template(ctx, "assistant", "")
	if err != nil {
		return "", err
	}
	data := TemplateData{Repos: repos, RepoDir: repoDir}
	data.Groups, _ = s.RepoGroups(ctx)
	if m, err := s.RepoMap(ctx); err == nil && slices.ContainsFunc(m, RepoInfo.Known) {
		data.Map = m.text("")
	}
	data.Templates, _ = s.TaskTemplates(ctx)
	return s.execTemplate(ctx, "assistant", body, data)
}

// RenderTurnClassifier is the prompt that classifies a finished turn.
func (s *Store) RenderTurnClassifier(ctx context.Context, operator, message string, open []QuestionItem) (string, error) {
	body, _, err := s.Template(ctx, "turn-classifier", "")
	if err != nil {
		return "", err
	}
	return s.execTemplate(ctx, "turn-classifier", body, TemplateData{Operator: operator, Message: message, Questions: open})
}

func (s *Store) execTemplate(ctx context.Context, name, body string, data TemplateData) (string, error) {
	t, err := parseTemplate(name, body)
	if err != nil {
		return "", invalidf("template %s does not parse: %v", name, err)
	}
	data.Server, _ = s.Server(ctx, s.Self)
	var b bytes.Buffer
	if err := t.Execute(&b, data); err != nil {
		return "", invalidf("template %s failed: %v", name, err)
	}
	return b.String(), nil
}

type RepoGroup struct {
	Name  string `json:"name"`
	Repos string `json:"repos"`
}

func (s *Store) RepoGroups(ctx context.Context) ([]RepoGroup, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, repos FROM repo_groups ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RepoGroup
	for rows.Next() {
		var g RepoGroup
		if err := rows.Scan(&g.Name, &g.Repos); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *Store) SetRepoGroup(ctx context.Context, name, repos string) error {
	if !ValidName(name) {
		return invalidf("invalid group name %q", name)
	}
	repos = oneline(repos)
	if repos == "" {
		return invalidf("a repo group needs at least one repo")
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO repo_groups(name, repos, updated_at) VALUES(?,?,?)
			ON CONFLICT(name) DO UPDATE SET repos = excluded.repos, updated_at = excluded.updated_at`, name, repos, s.at()); err != nil {
			return err
		}
		return s.change(ctx, tx, "config", "", "")
	})
}

func (s *Store) DeleteRepoGroup(ctx context.Context, name string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM repo_groups WHERE name = ?`, name)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return s.change(ctx, tx, "config", "", "")
	})
}
