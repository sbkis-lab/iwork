package main

import (
	"bytes"
	"context"
	"database/sql"
	"embed"
	"errors"
	"io"
	"text/template"
)

// The text agents are given (the CLAUDE.md / AGENTS.md block, the session
// briefs, the guide) is rendered by the server, so every machine pointed at
// one database gives its agents the same instructions. Defaults are compiled
// in; a row in templates overrides one, server-wide or for one project.

//go:embed templates/*.md
var templateFS embed.FS

var TemplateNames = []string{"task-context", "project-context", "task-session", "master-session", "agent-guide", "assistant", "turn-classifier"}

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
	// RepoDir is where those repositories are checked out, which the assistant
	// may search, and Drafts the folder its brief files go in.
	RepoDir string
	Drafts  string
	// Operator and Message are the operator's message that began a turn and the
	// agent's last message of it, for the turn classifier.
	Operator  string
	Message   string
	Questions []QuestionItem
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
		Repos: []TaskRepo{{Repo: "sample-repo", Branch: "sample-task", Base: "main"}}}
	project := &Project{ID: newID(), Name: "sample-project"}
	server := ServerInfo{Name: "sample-machine"}
	forTask := []TemplateData{{Task: task, Project: project, Goal: "A goal.", Server: server}, {Task: task, Server: server}}
	forProject := TemplateData{Project: project, Goal: "A goal.", Server: server}
	switch name {
	case "task-context", "task-session":
		return forTask
	case "project-context", "master-session":
		return []TemplateData{forProject}
	case "turn-classifier":
		return []TemplateData{{Server: server, Operator: "Fix the export.", Message: "Done. Anything else?", Questions: []QuestionItem{{ID: 1, Text: "Which plan?"}}}, {Server: server}}
	case "assistant":
		return []TemplateData{{Server: server, Repos: []string{"sample-repo"}, Groups: []RepoGroup{{Name: "stack", Repos: "sample-repo other-repo"}}}, {Server: server}}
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
	data := TemplateData{Task: task, Project: project}
	if project != nil {
		data.Goal = s.ProjectGoal(ctx, project.ID)
	}
	return s.execTemplate(ctx, name, body, data)
}

// RenderAssistant is the assistant's instructions, with the repos tasks can
// be started in.
func (s *Store) RenderAssistant(ctx context.Context, repos []string, repoDir, drafts string) (string, error) {
	body, _, err := s.Template(ctx, "assistant", "")
	if err != nil {
		return "", err
	}
	data := TemplateData{Repos: repos, RepoDir: repoDir, Drafts: drafts}
	data.Groups, _ = s.RepoGroups(ctx)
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
