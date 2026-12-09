package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
)

// A plan template is how a plan is worked out: the agent type its lead runs
// as, extra instructions for the lead, the companions it may consult with a
// cap on each, and whether the ready check needs one of them to have
// answered. As with review templates, the built-in default is in code and a
// row for it is the operator's edit of it. A plan names its template rather
// than keeping a copy, so an edit reaches the plans being worked out with it.

const (
	defaultPlanTemplate = "default"
	maxPlanCompanions   = 8
)

type PlanCompanion struct {
	AgentType string `json:"agent_type"`
	// Max is how many consults one plan may ask of it; 0 is its type's limit.
	Max  int    `json:"max,omitempty"`
	Name string `json:"-"`
}

type PlanTemplate struct {
	Slug             string          `json:"slug"`
	Name             string          `json:"name"`
	Description      string          `json:"description,omitempty"`
	Lead             string          `json:"lead"`
	LeadName         string          `json:"lead_name,omitempty"`
	LeadInstructions string          `json:"lead_instructions,omitempty"`
	Companions       []PlanCompanion `json:"companions"`
	// ReadyNeeds is the companion whose answered consult the ready check
	// requires; empty requires none.
	ReadyNeeds string `json:"ready_needs,omitempty"`
	Builtin    bool   `json:"-"`
	Edited     bool   `json:"-"`
	UpdatedAt  string `json:"-"`
}

func builtinPlanTemplate() PlanTemplate {
	return PlanTemplate{Slug: defaultPlanTemplate, Name: "iwork default", Builtin: true,
		Description: "A lead that works out the plan with you, and a plan analyzer it consults before it calls the plan ready.",
		Lead:        planLeadSlug, Companions: []PlanCompanion{{AgentType: planAnalyzerSlug, Max: 10}}, ReadyNeeds: planAnalyzerSlug}
}

// ReadyNeedsName is the name of the companion the ready check waits on.
func (t PlanTemplate) ReadyNeedsName() string {
	for _, c := range t.Companions {
		if c.AgentType == t.ReadyNeeds && c.Name != "" {
			return c.Name
		}
	}
	return t.ReadyNeeds
}

func (s *Store) PlanTemplates(ctx context.Context) ([]PlanTemplate, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT slug, name, description, body, updated_at FROM plan_templates ORDER BY slug != ?, name`, defaultPlanTemplate)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PlanTemplate
	for rows.Next() {
		var t PlanTemplate
		var body string
		if err := rows.Scan(&t.Slug, &t.Name, &t.Description, &body, &t.UpdatedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(body), &t); err != nil {
			return nil, err
		}
		t.Builtin = t.Slug == defaultPlanTemplate
		t.Edited = t.Builtin
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if !slices.ContainsFunc(out, func(t PlanTemplate) bool { return t.Builtin }) {
		out = append([]PlanTemplate{builtinPlanTemplate()}, out...)
	}
	for i := range out {
		s.namePlanTemplate(ctx, &out[i])
	}
	return out, nil
}

// namePlanTemplate fills in the agent types' names as they are now.
func (s *Store) namePlanTemplate(ctx context.Context, t *PlanTemplate) {
	if at, err := s.AgentType(ctx, t.Lead); err == nil {
		t.LeadName = at.Name
	}
	for i := range t.Companions {
		if at, err := s.AgentType(ctx, t.Companions[i].AgentType); err == nil {
			t.Companions[i].Name = at.Name
		}
	}
}

func (s *Store) PlanTemplate(ctx context.Context, slug string) (PlanTemplate, error) {
	ts, err := s.PlanTemplates(ctx)
	if err != nil {
		return PlanTemplate{}, err
	}
	for _, t := range ts {
		if t.Slug == slug {
			return t, nil
		}
	}
	return PlanTemplate{}, ErrNotFound
}

// planTemplate is the template a plan is worked out with: its own, or the
// default for a plan from before templates.
func (s *Store) planTemplate(ctx context.Context, p Plan) PlanTemplate {
	if t, err := s.PlanTemplate(ctx, p.Template); err == nil {
		return t
	}
	if t, err := s.PlanTemplate(ctx, defaultPlanTemplate); err == nil {
		return t
	}
	t := builtinPlanTemplate()
	s.namePlanTemplate(ctx, &t)
	return t
}

// knownPlanTemplate is the slug a new plan records: the one named, which must
// exist, else the default.
func (s *Store) knownPlanTemplate(ctx context.Context, slug string) (string, error) {
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return defaultPlanTemplate, nil
	}
	if _, err := s.PlanTemplate(ctx, slug); err == nil {
		return slug, nil
	}
	ts, _ := s.PlanTemplates(ctx)
	var slugs []string
	for _, t := range ts {
		slugs = append(slugs, t.Slug)
	}
	return "", invalidf("no plan template '%s'; they are %s", slug, strings.Join(slugs, ", "))
}

// SavePlanTemplate creates a template or replaces one. Saving the built-in
// one keeps the operator's edit of it.
func (s *Store) SavePlanTemplate(ctx context.Context, t PlanTemplate, create bool, by string) (PlanTemplate, error) {
	t.Slug, t.Name, t.Description, t.Lead = strings.TrimSpace(t.Slug), oneline(t.Name), strings.TrimSpace(t.Description), strings.TrimSpace(t.Lead)
	t.LeadInstructions = strings.TrimSpace(strings.ReplaceAll(t.LeadInstructions, "\r\n", "\n"))
	t.ReadyNeeds = strings.TrimSpace(t.ReadyNeeds)
	switch {
	case !slugRe.MatchString(t.Slug) || t.Slug == newSlug:
		return t, invalidf("'%s' is not a slug: lower-case letters, digits and dashes, at most 40", t.Slug)
	case create && t.Slug == defaultPlanTemplate:
		return t, conflictf("'%s' is the built-in template; edit it instead", t.Slug)
	case t.Name == "" || len(t.Name) > 80:
		return t, invalidf("a template needs a name of at most 80 characters")
	case len(t.Description) > 600:
		return t, invalidf("the description is longer than 600 characters")
	case len(t.LeadInstructions) > maxInstructionBytes:
		return t, invalidf("the lead's instructions are longer than 64 KiB")
	case len(t.Companions) > maxPlanCompanions:
		return t, invalidf("at most %d companions", maxPlanCompanions)
	}
	if _, err := s.AgentType(ctx, t.Lead); err != nil {
		return t, invalidf("no agent type '%s' to lead", t.Lead)
	}
	seen := map[string]bool{}
	for i := range t.Companions {
		c := &t.Companions[i]
		c.AgentType = strings.TrimSpace(c.AgentType)
		switch {
		case c.AgentType == t.Lead:
			return t, invalidf("the lead is not also one of its companions")
		case seen[c.AgentType]:
			return t, invalidf("'%s' is in the template twice", c.AgentType)
		case c.Max < 0 || c.Max > 1000:
			return t, invalidf("at most 1000 consults per plan")
		}
		if _, err := s.AgentType(ctx, c.AgentType); err != nil {
			return t, invalidf("no agent type '%s'", c.AgentType)
		}
		seen[c.AgentType] = true
	}
	if t.ReadyNeeds != "" && !seen[t.ReadyNeeds] {
		return t, invalidf("the ready check can only wait on one of the template's companions, and '%s' is not one", t.ReadyNeeds)
	}
	body, err := json.Marshal(struct {
		Lead             string          `json:"lead"`
		LeadInstructions string          `json:"lead_instructions,omitempty"`
		Companions       []PlanCompanion `json:"companions"`
		ReadyNeeds       string          `json:"ready_needs,omitempty"`
	}{t.Lead, t.LeadInstructions, t.Companions, t.ReadyNeeds})
	if err != nil {
		return t, err
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		now := s.at()
		var res sql.Result
		var err error
		switch {
		case create:
			res, err = tx.ExecContext(ctx, `INSERT INTO plan_templates(slug, name, description, body, created_at, updated_at, updated_by) VALUES(?,?,?,?,?,?,?)
				ON CONFLICT(slug) DO NOTHING`, t.Slug, t.Name, t.Description, string(body), now, now, by)
		case t.Slug == defaultPlanTemplate:
			res, err = tx.ExecContext(ctx, `INSERT INTO plan_templates(slug, name, description, body, created_at, updated_at, updated_by) VALUES(?,?,?,?,?,?,?)
				ON CONFLICT(slug) DO UPDATE SET name = excluded.name, description = excluded.description, body = excluded.body, updated_at = excluded.updated_at, updated_by = excluded.updated_by`,
				t.Slug, t.Name, t.Description, string(body), now, now, by)
		default:
			res, err = tx.ExecContext(ctx, `UPDATE plan_templates SET name = ?, description = ?, body = ?, updated_at = ?, updated_by = ? WHERE slug = ?`,
				t.Name, t.Description, string(body), now, by, t.Slug)
		}
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			if create {
				return conflictf("a plan template '%s' already exists", t.Slug)
			}
			return ErrNotFound
		}
		return s.change(ctx, tx, "agents", "", "")
	})
	if err != nil {
		return t, err
	}
	return s.PlanTemplate(ctx, t.Slug)
}

func (s *Store) ResetPlanTemplate(ctx context.Context) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM plan_templates WHERE slug = ?`, defaultPlanTemplate); err != nil {
			return err
		}
		return s.change(ctx, tx, "agents", "", "")
	})
}

// DeletePlanTemplate removes a template of the operator's own that no open
// plan is worked out with.
func (s *Store) DeletePlanTemplate(ctx context.Context, slug string) error {
	if slug == defaultPlanTemplate {
		return conflictf("the built-in template can be edited or reset, not deleted")
	}
	var used int64
	_ = s.db.QueryRowContext(ctx, `SELECT id FROM plans WHERE template = ? AND state NOT IN ('done', 'dropped') LIMIT 1`, slug).Scan(&used)
	if used > 0 {
		return conflictf("plan p%d is worked out with it", used)
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM plan_templates WHERE slug = ?`, slug)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return s.change(ctx, tx, "agents", "", "")
	})
}

// planTemplateUsing names a plan template that has the agent type in it.
func (s *Store) planTemplateUsing(ctx context.Context, slug string) string {
	ts, _ := s.PlanTemplates(ctx)
	for _, t := range ts {
		if t.Lead == slug || slices.ContainsFunc(t.Companions, func(c PlanCompanion) bool { return c.AgentType == slug }) {
			return t.Name
		}
	}
	return ""
}
