package main

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"path"
	"slices"
	"strings"
)

// A review template is the agent that leads a code review and the others that
// read the change beside it, each with what it looks at and when it runs. The
// built-in default is in code; a row for it is the operator's edit of it. A
// review keeps a copy of the template it was read with, so an edit changes
// reviews started after it only.

const (
	defaultReviewTemplate     = "default"
	settingCodeReviewTemplate = "code_review_template"
	maxReviewMembers          = 8
)

// whyLabels say why a finding was set aside, as the review page offers it.
var whyLabels = map[string]string{"wrong": "Wrong", "intentional": "The author meant it", "low-value": "Not worth a comment", "duplicate": "Said elsewhere"}

// reservedRoles are the names a review's turns and findings already use.
var reservedRoles = []string{"master", "operator", "iwork", "chat"}

type ReviewMember struct {
	Key       string   `json:"key"`
	AgentType string   `json:"agent_type"`
	Lens      string   `json:"lens"`
	Repos     []string `json:"repos,omitempty"`
	Paths     []string `json:"paths,omitempty"`
	SkipSmall bool     `json:"skip_small,omitempty"`
}

type ReviewTemplate struct {
	Slug        string         `json:"slug"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Lead        string         `json:"lead"`
	LeadName    string         `json:"lead_name,omitempty"`
	LeadTask    string         `json:"lead_task"`
	Members     []ReviewMember `json:"members"`
	Builtin     bool           `json:"-"`
	Edited      bool           `json:"-"`
	UpdatedAt   string         `json:"-"`
}

const leadTaskDefault = `You lead this review. The operator's first question is whether the change stands on the right foundation, so that is yours to answer.

1. Read the change below, then the code it touches and the code it might have reused.
2. When the change alters something other code calls (an endpoint, a field, an event, a job's input, a shared model), find every client of it: search the repositories beside you, and open_repo the frontends, apps and services that may call it. Read how each one calls it. That is how you learn what the change does to the people who use them, and whether it breaks one.
3. Record your findings with add_finding as you reach them, foundation and intent first.
4. Write the page's overview with set_overview: the summary, the four answers, the claims the pull requests make and whether each holds, what they do not mention, the data model, the flow, the stories with their paths through the code, and what the change does to the repositories that use these. The stories are how the operator understands the change before reading it: cover every actor the change touches, the clients you found included. Leave out tables or flow only when the change has none.
5. Finish with one or two sentences to the operator: what you would look at first, and why. That message opens the conversation beside the review.

Aim for the few findings that would change what the operator says to the author. Five that matter are better than fifteen that might.`

const finderLensDefault = `Look for what is wrong in the change: bugs, regressions, cases that are not handled and promises the code does not keep. Aim for findings that matter to users, data or other services. Five real ones are better than fifteen that might be.`

// builtinReviewTemplate is today's review: the master leads and the bug finder
// reads beside it unless the change is small. lead and finder are the agent
// types the old Code reviews settings named, when they were changed.
func builtinReviewTemplate(lead, finder string) ReviewTemplate {
	return ReviewTemplate{Slug: defaultReviewTemplate, Name: "iwork default", Builtin: true,
		Description: "The master judges the foundation, writes the overview and stories, and checks what the bug finder found.",
		Lead:        cmp.Or(lead, reviewMasterSlug), LeadTask: leadTaskDefault,
		Members: []ReviewMember{{Key: "finder", AgentType: cmp.Or(finder, reviewFinderSlug), Lens: finderLensDefault, SkipSmall: true}}}
}

func (s *Store) builtinReviewTemplate(ctx context.Context) ReviewTemplate {
	stored := s.settingValues(ctx)
	return builtinReviewTemplate(stored[settingCodeReviewMaster], stored[settingCodeReviewFinder])
}

func (s *Store) ReviewTemplates(ctx context.Context) ([]ReviewTemplate, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT slug, name, description, body, updated_at FROM review_templates ORDER BY slug != ?, name`, defaultReviewTemplate)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReviewTemplate
	for rows.Next() {
		var t ReviewTemplate
		var body string
		if err := rows.Scan(&t.Slug, &t.Name, &t.Description, &body, &t.UpdatedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(body), &t); err != nil {
			return nil, err
		}
		t.Builtin = t.Slug == defaultReviewTemplate
		t.Edited = t.Builtin
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(out, func(t ReviewTemplate) bool { return t.Builtin }) {
		out = append([]ReviewTemplate{s.builtinReviewTemplate(ctx)}, out...)
	}
	for i := range out {
		s.nameReviewTemplate(ctx, &out[i])
	}
	return out, nil
}

// nameReviewTemplate fills in the agent types' names as they are now.
func (s *Store) nameReviewTemplate(ctx context.Context, t *ReviewTemplate) {
	if at, err := s.AgentType(ctx, t.Lead); err == nil {
		t.LeadName = at.Name
	}
}

func (s *Store) ReviewTemplate(ctx context.Context, slug string) (ReviewTemplate, error) {
	ts, err := s.ReviewTemplates(ctx)
	if err != nil {
		return ReviewTemplate{}, err
	}
	for _, t := range ts {
		if t.Slug == slug {
			return t, nil
		}
	}
	return ReviewTemplate{}, ErrNotFound
}

// ActiveReviewTemplate is the one new reviews are read with.
func (s *Store) ActiveReviewTemplate(ctx context.Context) ReviewTemplate {
	if slug := s.settingValues(ctx)[settingCodeReviewTemplate]; slug != "" {
		if t, err := s.ReviewTemplate(ctx, slug); err == nil {
			return t
		}
	}
	t, err := s.ReviewTemplate(ctx, defaultReviewTemplate)
	if err != nil {
		return s.builtinReviewTemplate(ctx)
	}
	return t
}

func (s *Store) UseReviewTemplate(ctx context.Context, slug string) error {
	if _, err := s.ReviewTemplate(ctx, slug); err != nil {
		return invalidf("no review template '%s'", slug)
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		var err error
		if slug == defaultReviewTemplate {
			_, err = tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, settingCodeReviewTemplate)
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO settings(key, value, updated_at, updated_on) VALUES(?,?,?,?)
				ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at, updated_on = excluded.updated_on`,
				settingCodeReviewTemplate, slug, s.at(), nullable(s.Self))
		}
		if err != nil {
			return err
		}
		return s.change(ctx, tx, "agents", "", "")
	})
}

func splitList(s string) []string {
	var out []string
	for _, x := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == '\n' }) {
		if x = strings.TrimSpace(x); x != "" && !slices.Contains(out, x) {
			out = append(out, x)
		}
	}
	return out
}

// SaveReviewTemplate creates a template or replaces one. Saving the built-in
// one keeps the operator's edit of it.
func (s *Store) SaveReviewTemplate(ctx context.Context, t ReviewTemplate, create bool, by string) (ReviewTemplate, error) {
	t.Slug, t.Name, t.Description, t.Lead, t.LeadTask = strings.TrimSpace(t.Slug), oneline(t.Name), strings.TrimSpace(t.Description), strings.TrimSpace(t.Lead), strings.TrimSpace(t.LeadTask)
	switch {
	case !slugRe.MatchString(t.Slug) || t.Slug == newSlug:
		return t, invalidf("'%s' is not a slug: lower-case letters, digits and dashes, at most 40", t.Slug)
	case create && t.Slug == defaultReviewTemplate:
		return t, conflictf("'%s' is the built-in template; edit it instead", t.Slug)
	case t.Name == "" || len(t.Name) > 80:
		return t, invalidf("a template needs a name of at most 80 characters")
	case len(t.Description) > 600:
		return t, invalidf("the description is longer than 600 characters")
	case t.LeadTask == "" || len(t.LeadTask) > maxInstructionBytes:
		return t, invalidf("the leader needs its task, at most 64 KiB")
	case len(t.Members) > maxReviewMembers:
		return t, invalidf("at most %d agents beside the leader", maxReviewMembers)
	}
	if _, err := s.AgentType(ctx, t.Lead); err != nil {
		return t, invalidf("no agent type '%s' to lead", t.Lead)
	}
	seen := map[string]bool{}
	for i := range t.Members {
		m := &t.Members[i]
		m.Key, m.AgentType, m.Lens = strings.TrimSpace(m.Key), strings.TrimSpace(m.AgentType), strings.TrimSpace(m.Lens)
		m.Key = cmp.Or(m.Key, m.AgentType)
		switch {
		case !slugRe.MatchString(m.Key):
			return t, invalidf("'%s' is not a name for an agent in the review: lower-case letters, digits and dashes", m.Key)
		case slices.Contains(reservedRoles, m.Key):
			return t, invalidf("'%s' is taken by iwork; give that agent another name", m.Key)
		case seen[m.Key]:
			return t, invalidf("'%s' is in the template twice; give one of them another name", m.Key)
		case m.Lens == "" || len(m.Lens) > 8<<10:
			return t, invalidf("say what %s looks at, in at most 8 KiB", m.Key)
		}
		if _, err := s.AgentType(ctx, m.AgentType); err != nil {
			return t, invalidf("no agent type '%s'", m.AgentType)
		}
		for _, p := range m.Paths {
			if _, err := path.Match(p, ""); err != nil {
				return t, invalidf("%s: '%s' is not a path pattern", m.Key, p)
			}
		}
		seen[m.Key] = true
	}
	body, err := json.Marshal(struct {
		Lead     string         `json:"lead"`
		LeadTask string         `json:"lead_task"`
		Members  []ReviewMember `json:"members"`
	}{t.Lead, t.LeadTask, t.Members})
	if err != nil {
		return t, err
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		now := s.at()
		var res sql.Result
		var err error
		switch {
		case create:
			res, err = tx.ExecContext(ctx, `INSERT INTO review_templates(slug, name, description, body, created_at, updated_at, updated_by) VALUES(?,?,?,?,?,?,?)
				ON CONFLICT(slug) DO NOTHING`, t.Slug, t.Name, t.Description, string(body), now, now, by)
		case t.Slug == defaultReviewTemplate:
			res, err = tx.ExecContext(ctx, `INSERT INTO review_templates(slug, name, description, body, created_at, updated_at, updated_by) VALUES(?,?,?,?,?,?,?)
				ON CONFLICT(slug) DO UPDATE SET name = excluded.name, description = excluded.description, body = excluded.body, updated_at = excluded.updated_at, updated_by = excluded.updated_by`,
				t.Slug, t.Name, t.Description, string(body), now, now, by)
		default:
			res, err = tx.ExecContext(ctx, `UPDATE review_templates SET name = ?, description = ?, body = ?, updated_at = ?, updated_by = ? WHERE slug = ?`,
				t.Name, t.Description, string(body), now, by, t.Slug)
		}
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			if create {
				return conflictf("a review template '%s' already exists", t.Slug)
			}
			return ErrNotFound
		}
		return s.change(ctx, tx, "agents", "", "")
	})
	if err != nil {
		return t, err
	}
	return s.ReviewTemplate(ctx, t.Slug)
}

func (s *Store) ResetReviewTemplate(ctx context.Context) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM review_templates WHERE slug = ?`, defaultReviewTemplate); err != nil {
			return err
		}
		return s.change(ctx, tx, "agents", "", "")
	})
}

func (s *Store) DeleteReviewTemplate(ctx context.Context, slug string) error {
	if slug == defaultReviewTemplate {
		return conflictf("the built-in template can be edited or reset, not deleted")
	}
	if s.ActiveReviewTemplate(ctx).Slug == slug {
		return conflictf("new reviews use it; choose another one for them first")
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM review_templates WHERE slug = ?`, slug)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return s.change(ctx, tx, "agents", "", "")
	})
}

// reviewTemplateUsing names a review template that has the agent type in it.
func (s *Store) reviewTemplateUsing(ctx context.Context, slug string) string {
	ts, _ := s.ReviewTemplates(ctx)
	for _, t := range ts {
		if t.Lead == slug || slices.ContainsFunc(t.Members, func(m ReviewMember) bool { return m.AgentType == slug }) {
			return t.Name
		}
	}
	return ""
}

func (s *Store) setReviewTemplate(ctx context.Context, id int64, t ReviewTemplate) error {
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE code_reviews SET template = ? WHERE id = ? AND template = ''`, string(b), id)
	return err
}

// reviewTemplate is the template the review was read with; one from before
// templates was read by the master and the bug finder, as the old settings
// named them.
func (s *Store) reviewTemplate(ctx context.Context, c CodeReview) ReviewTemplate {
	if c.Template.Slug != "" {
		return c.Template
	}
	return s.builtinReviewTemplate(ctx)
}

func (t ReviewTemplate) member(role string) (ReviewMember, bool) {
	i := slices.IndexFunc(t.Members, func(m ReviewMember) bool { return m.Key == role })
	if i < 0 {
		return ReviewMember{}, false
	}
	return t.Members[i], true
}

func (m ReviewMember) Label() string { return roleName(m.Key) }

func countFunc[T any](xs []T, f func(T) bool) int {
	n := 0
	for _, x := range xs {
		if f(x) {
			n++
		}
	}
	return n
}

func roleName(role string) string {
	switch role {
	case "master":
		return "Master"
	case "finder":
		return "Bug finder"
	case "":
		return ""
	}
	return strings.ToUpper(role[:1]) + strings.ReplaceAll(role[1:], "-", " ")
}

// applies says whether a member reads this change: a small change in one
// repository is left to the leader when it says so, and repos and paths, when
// it has them, must each match something the change touches.
func (m ReviewMember) applies(prs []ReviewPR, changed map[string][]string, small bool) bool {
	if m.SkipSmall && small {
		return false
	}
	var in []ReviewPR
	for _, p := range prs {
		if len(m.Repos) == 0 || slices.ContainsFunc(m.Repos, func(r string) bool {
			return strings.EqualFold(r, p.Name()) || strings.EqualFold(r, p.Repo)
		}) {
			in = append(in, p)
		}
	}
	if len(in) == 0 {
		return false
	}
	if len(m.Paths) == 0 {
		return true
	}
	for _, p := range in {
		for _, f := range changed[p.Ref().String()] {
			if slices.ContainsFunc(m.Paths, func(pat string) bool { return matchPath(pat, f) }) {
				return true
			}
		}
	}
	return false
}

// matchPath matches a changed file against a pattern: a glob against the whole
// path or its file name, and a pattern ending in / against any folder of that
// name.
func matchPath(pat, file string) bool {
	// ** is taken as *: path.Match has no way to cross folders, and silently
	// matching nothing would leave the agent out of every review.
	pat = strings.ReplaceAll(pat, "**/", "")
	pat = strings.ReplaceAll(pat, "**", "*")
	if dir, ok := strings.CutSuffix(pat, "/"); ok {
		return strings.HasPrefix(file, dir+"/") || strings.Contains(file, "/"+dir+"/")
	}
	if ok, _ := path.Match(pat, file); ok {
		return true
	}
	ok, _ := path.Match(pat, path.Base(file))
	return ok
}
