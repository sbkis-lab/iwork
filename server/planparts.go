package main

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// A plan's design parts take the vocabulary of a code review's overview
// (TableColumn, FlowStep, BehaviourChange, RepoEffect, Claim): the page draws
// them with the review's components, and a review of the plan's pull requests
// can set what was built beside what was planned.

var planPartKinds = []string{"model", "flow", "behaviour", "repo", "claim", "artifact"}

var (
	entityStatuses = []string{"new", "changed", "removed", "existing"}
	fieldChanges   = []string{"added", "changed", "renamed", "removed", "same"}
	flowStatuses   = []string{"new", "changed", "existing", "removed"}
	flowGates      = []string{"", "flag", "none", "upstream", "unknown"}
	repoEffects    = []string{"breaks", "works", "unaffected"}
	claimHolds     = []string{"yes", "some", "no"}
)

const (
	maxPartsOfAKind = 24
	maxArtifactURL  = 2000
)

// PlanField is a field of an entity in the review's column words, with the
// values it may take and the entity it points at; what a review finds in the
// code (found_in, findings) has no place in a plan.
type PlanField struct {
	Name       string   `json:"name"`
	Type       string   `json:"type,omitempty"`
	Change     string   `json:"change"`
	Detail     string   `json:"detail,omitempty"`
	Existing   string   `json:"existing_rows,omitempty"`
	Choices    []string `json:"choices,omitempty"`
	References string   `json:"references,omitempty"`
}

type PlanEntity struct {
	ID     int64       `json:"id,omitempty"`
	Name   string      `json:"name"`
	Repo   string      `json:"repo,omitempty"`
	Status string      `json:"status"`
	Note   string      `json:"note,omitempty"`
	Fields []PlanField `json:"fields"`
}

type PlanFlowStep struct {
	Repo   string `json:"repo,omitempty"`
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
	Status string `json:"status"`
	Gate   string `json:"gate,omitempty"`
}

type PlanFlow struct {
	ID    int64          `json:"id,omitempty"`
	Name  string         `json:"name"`
	Steps []PlanFlowStep `json:"steps"`
}

type PlanBehaviour struct {
	ID     int64  `json:"id,omitempty"`
	Before string `json:"before,omitempty"`
	After  string `json:"after"`
	Note   string `json:"note,omitempty"`
}

type PlanRepo struct {
	ID     int64  `json:"id,omitempty"`
	Repo   string `json:"repo"`
	Effect string `json:"effect"`
	Text   string `json:"text"`
}

// PlanClaim is a claim of the plan checked against the code, usually by the
// plan analyzer: Source says who checked it.
type PlanClaim struct {
	ID     int64  `json:"id,omitempty"`
	Text   string `json:"text"`
	Holds  string `json:"holds"`
	Actual string `json:"actual,omitempty"`
	Source string `json:"source,omitempty"`
}

// PlanArtifact is a design made as a Claude artifact: a link, with the
// stories (by number) and the flows (by name) it shows. The title is its name.
type PlanArtifact struct {
	ID     int64    `json:"id,omitempty"`
	Title  string   `json:"title"`
	URL    string   `json:"url"`
	Covers []int64  `json:"covers,omitempty"`
	Flows  []string `json:"flows,omitempty"`
	Note   string   `json:"note,omitempty"`
}

type PlanDesign struct {
	Model     []PlanEntity    `json:"model"`
	Flows     []PlanFlow      `json:"flows"`
	Behaviour []PlanBehaviour `json:"behaviour"`
	Repos     []PlanRepo      `json:"repos"`
	Claims    []PlanClaim     `json:"claims"`
	Artifacts []PlanArtifact  `json:"artifacts"`
}

// withoutGone leaves out what an artifact names that is no longer in the plan.
func (d *PlanDesign) withoutGone(stories []PlanStory) {
	for i, a := range d.Artifacts {
		var covers []int64
		for _, n := range a.Covers {
			if slices.ContainsFunc(stories, func(st PlanStory) bool { return st.ID == n }) {
				covers = append(covers, n)
			}
		}
		var flows []string
		for _, f := range a.Flows {
			if at := slices.IndexFunc(d.Flows, func(fl PlanFlow) bool { return strings.EqualFold(fl.Name, f) }); at >= 0 {
				flows = append(flows, d.Flows[at].Name)
			}
		}
		d.Artifacts[i].Covers, d.Artifacts[i].Flows = covers, flows
	}
}

func (d PlanDesign) Empty() bool { return d.Count() == 0 }

func (d PlanDesign) Count() int {
	return len(d.Model) + len(d.Flows) + len(d.Behaviour) + len(d.Repos) + len(d.Claims) + len(d.Artifacts)
}

// partBody is a part as stored; check tidies it and says what is wrong.
type partBody interface {
	partName() string
	setID(int64)
	check() error
}

func newPartBody(kind string) (partBody, error) {
	switch kind {
	case "model":
		return &PlanEntity{}, nil
	case "flow":
		return &PlanFlow{}, nil
	case "behaviour":
		return &PlanBehaviour{}, nil
	case "repo":
		return &PlanRepo{}, nil
	case "claim":
		return &PlanClaim{}, nil
	case "artifact":
		return &PlanArtifact{}, nil
	}
	return nil, invalidf("a plan's parts are %s, not '%s'", strings.Join(planPartKinds, ", "), kind)
}

func (e *PlanEntity) partName() string   { return e.Name }
func (f *PlanFlow) partName() string     { return f.Name }
func (*PlanBehaviour) partName() string  { return "" }
func (*PlanRepo) partName() string       { return "" }
func (*PlanClaim) partName() string      { return "" }
func (e *PlanEntity) setID(id int64)     { e.ID = id }
func (f *PlanFlow) setID(id int64)       { f.ID = id }
func (b *PlanBehaviour) setID(id int64)  { b.ID = id }
func (r *PlanRepo) setID(id int64)       { r.ID = id }
func (c *PlanClaim) setID(id int64)      { c.ID = id }
func (a *PlanArtifact) partName() string { return a.Title }
func (a *PlanArtifact) setID(id int64)   { a.ID = id }
func named(kind string) bool             { return kind == "model" || kind == "flow" || kind == "artifact" }
func lower(s string) string              { return strings.ToLower(strings.TrimSpace(s)) }

// fit tidies a text and refuses it, rather than cut it, when it is longer
// than max; the first refusal is kept in *err.
func fit(err *error, what string, s *string, max int) {
	*s = tidy(*s, math.MaxInt)
	if n := utf8.RuneCountInString(*s); n > max && *err == nil {
		*err = invalidf("%s is %d characters long; at most %d", what, n, max)
	}
}

// partName is how a name is kept and how one is looked up, so the two match.
func partName(s string) string { return tidy(s, math.MaxInt) }

func checkRepo(r string) error {
	if r != "" && !repoRe.MatchString(r) {
		return invalidf("'%s' is not a repository", r)
	}
	return nil
}

func (e *PlanEntity) check() error {
	var err error
	fit(&err, "an entity's name", &e.Name, 60)
	fit(&err, e.Name+"'s note", &e.Note, 300)
	e.Repo, e.Status = strings.TrimSpace(e.Repo), cmp.Or(lower(e.Status), "new")
	switch {
	case err != nil:
		return err
	case e.Name == "":
		return invalidf("an entity needs a name")
	case !slices.Contains(entityStatuses, e.Status):
		return invalidf("%s: an entity's status is new, changed, removed or existing, not '%s'", e.Name, e.Status)
	case len(e.Fields) > 40:
		return invalidf("%s: at most 40 fields; for a wide existing table, give the ones that matter", e.Name)
	}
	if err := checkRepo(e.Repo); err != nil {
		return err
	}
	seen := map[string]bool{}
	for i := range e.Fields {
		f := &e.Fields[i]
		fit(&err, e.Name+": a field's name", &f.Name, 60)
		fit(&err, e.Name+"."+f.Name+"'s type", &f.Type, 120)
		fit(&err, e.Name+"."+f.Name+"'s detail", &f.Detail, 240)
		fit(&err, e.Name+"."+f.Name+"'s existing rows", &f.Existing, 240)
		fit(&err, e.Name+"."+f.Name+"'s references", &f.References, 60)
		f.Change = lower(f.Change)
		if f.Change == "" {
			f.Change = map[string]string{"new": "added", "existing": "same", "removed": "removed"}[e.Status]
		}
		var choices []string
		for _, c := range f.Choices {
			if fit(&err, e.Name+"."+f.Name+": an allowed value", &c, 40); c != "" && !slices.Contains(choices, c) {
				choices = append(choices, c)
			}
		}
		f.Choices = choices
		switch {
		case err != nil:
			return err
		case f.Name == "":
			return invalidf("%s: field %d needs a name", e.Name, i+1)
		case seen[lower(f.Name)]:
			return invalidf("%s has two fields named %s", e.Name, f.Name)
		case f.Change == "":
			return invalidf("%s.%s: say whether it is added, changed, renamed, removed or the same", e.Name, f.Name)
		case !slices.Contains(fieldChanges, f.Change):
			return invalidf("%s.%s: a field's change is added, changed, renamed, removed or same, not '%s'", e.Name, f.Name, f.Change)
		case len(f.Choices) > 20:
			return invalidf("%s.%s: at most 20 allowed values", e.Name, f.Name)
		}
		seen[lower(f.Name)] = true
	}
	return nil
}

func (f *PlanFlow) check() error {
	var err error
	fit(&err, "a flow's name", &f.Name, 80)
	switch {
	case err != nil:
		return err
	case f.Name == "":
		return invalidf("a flow needs a name")
	case len(f.Steps) > 12:
		return invalidf("%s: at most 12 steps; split it into two flows", f.Name)
	}
	seen := map[string]bool{}
	for i := range f.Steps {
		st := &f.Steps[i]
		fit(&err, f.Name+": a step's title", &st.Title, 60)
		fit(&err, f.Name+", "+st.Title+": its detail", &st.Detail, 200)
		st.Repo, st.Status, st.Gate = strings.TrimSpace(st.Repo), cmp.Or(lower(st.Status), "new"), lower(st.Gate)
		switch {
		case err != nil:
			return err
		case st.Title == "":
			return invalidf("%s: step %d needs a title", f.Name, i+1)
		case seen[lower(st.Title)]:
			return invalidf("%s has two steps titled %s", f.Name, st.Title)
		case !slices.Contains(flowStatuses, st.Status):
			return invalidf("%s, %s: a step's status is new, changed, existing or removed, not '%s'", f.Name, st.Title, st.Status)
		case !slices.Contains(flowGates, st.Gate):
			return invalidf("%s, %s: a step's gate is flag, none or upstream, not '%s'", f.Name, st.Title, st.Gate)
		}
		if err := checkRepo(st.Repo); err != nil {
			return err
		}
		seen[lower(st.Title)] = true
	}
	return nil
}

func (b *PlanBehaviour) check() error {
	var err error
	fit(&err, "a behaviour's before", &b.Before, 300)
	fit(&err, "a behaviour's after", &b.After, 300)
	fit(&err, "a behaviour's note", &b.Note, 200)
	if err != nil {
		return err
	}
	if b.After == "" {
		return invalidf("a behaviour needs what happens after the change (after); before is what happens today, empty when nothing does")
	}
	return nil
}

func (r *PlanRepo) check() error {
	var err error
	fit(&err, "a repository's text", &r.Text, 300)
	r.Repo, r.Effect = strings.TrimSpace(r.Repo), lower(r.Effect)
	switch {
	case err != nil:
		return err
	case r.Repo == "":
		return invalidf("say which repository")
	case !slices.Contains(repoEffects, r.Effect):
		return invalidf("%s: its effect is breaks, works or unaffected, not '%s'", r.Repo, r.Effect)
	case r.Text == "":
		return invalidf("%s: say what it uses of the change and what happens to it", r.Repo)
	}
	return checkRepo(r.Repo)
}

func (c *PlanClaim) check() error {
	var err error
	fit(&err, "a claim's text", &c.Text, 400)
	fit(&err, "a claim's actual", &c.Actual, 400)
	fit(&err, "a claim's source", &c.Source, 40)
	c.Holds = lower(c.Holds)
	switch {
	case err != nil:
		return err
	case c.Text == "":
		return invalidf("a claim needs its text: what the plan says")
	case !slices.Contains(claimHolds, c.Holds):
		return invalidf("a claim holds yes, some or no, not '%s'", c.Holds)
	case c.Holds != "yes" && c.Actual == "":
		return invalidf("the claim does not hold everywhere: say in actual what the code does")
	}
	return nil
}

func (a *PlanArtifact) check() error {
	var err error
	fit(&err, "an artifact's title", &a.Title, 80)
	fit(&err, "an artifact's URL", &a.URL, maxArtifactURL)
	fit(&err, a.Title+"'s note", &a.Note, 300)
	slices.Sort(a.Covers)
	a.Covers = slices.Compact(a.Covers)
	var flows []string
	for _, f := range a.Flows {
		if f = partName(f); f != "" && !slices.ContainsFunc(flows, func(o string) bool { return strings.EqualFold(o, f) }) {
			flows = append(flows, f)
		}
	}
	a.Flows = flows
	switch {
	case err != nil:
		return err
	case a.Title == "":
		return invalidf("an artifact needs a title: it names the design")
	case a.URL == "":
		return invalidf("%s: an artifact needs its URL", a.Title)
	case len(a.Covers) > 20:
		return invalidf("%s: at most 20 stories; a design that shows more is a design of the feature", a.Title)
	case len(a.Flows) > 12:
		return invalidf("%s: at most 12 flows", a.Title)
	case slices.ContainsFunc(a.Covers, func(n int64) bool { return n < 1 }):
		return invalidf("%s: a story is a number from 1", a.Title)
	}
	return checkArtifactURL(a.Title, a.URL)
}

// checkArtifactURL refuses what would not open as a page: the link is shown
// to the operator as one, so a javascript: or data: URL must not get that far.
func checkArtifactURL(title, raw string) error {
	u, err := url.Parse(raw)
	switch {
	case strings.ContainsAny(raw, " \t"):
		return invalidf("%s: a URL has no spaces", title)
	case err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "":
		return invalidf("%s: an artifact's URL is an http or https link, not '%s'", title, tidy(raw, 40))
	case u.User != nil:
		return invalidf("%s: leave the user and password out of the URL", title)
	}
	return nil
}

// column reads one column of a query, for a transaction that must not hold a
// cursor open while it goes on.
func column[T any](ctx context.Context, tx *sql.Tx, query string, args ...any) ([]T, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var v T
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// checkArtifactRefs needs the plan: the stories an artifact covers and the
// flows it shows must be in it, and are kept as the flow is written. What the
// stored artifact already named and has since gone (an older server can remove
// a story or rename a flow) is dropped rather than refused, so its note can
// still be edited.
func checkArtifactRefs(ctx context.Context, tx *sql.Tx, planID, id int64, a *PlanArtifact) error {
	var was PlanArtifact
	if id != 0 {
		var raw string
		if err := tx.QueryRowContext(ctx, "SELECT body FROM plan_parts WHERE id = ?", id).Scan(&raw); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(raw), &was); err != nil {
			return err
		}
	}
	stories, err := column[int64](ctx, tx, "SELECT id FROM plan_stories WHERE plan_id = ?", planID)
	if err != nil {
		return err
	}
	names, err := column[string](ctx, tx, "SELECT name FROM plan_parts WHERE plan_id = ? AND kind = 'flow'", planID)
	if err != nil {
		return err
	}
	var covers []int64
	for _, n := range a.Covers {
		switch {
		case slices.Contains(stories, n):
			covers = append(covers, n)
		case !slices.Contains(was.Covers, n):
			return invalidf("%s covers story %d, but plan p%d has no story %d ('iwork plan show' lists the stories)", a.Title, n, planID, n)
		}
	}
	var flows []string
	for _, f := range a.Flows {
		if at := slices.IndexFunc(names, func(n string) bool { return strings.EqualFold(n, f) }); at >= 0 {
			flows = append(flows, names[at])
		} else if !slices.ContainsFunc(was.Flows, func(w string) bool { return strings.EqualFold(w, f) }) {
			return invalidf("%s shows the flow '%s', but plan p%d has no such flow: add it first, with 'iwork plan flow step' or 'iwork plan flow add'", a.Title, f, planID)
		}
	}
	a.Covers, a.Flows = covers, flows
	return nil
}

// rewriteParts stores the plan's parts of a kind, but the one except, that
// change touches. The rows are read before any is written: the store has one
// connection.
func rewriteParts[T any](ctx context.Context, tx *sql.Tx, planID int64, kind string, except int64, change func(*T) bool) error {
	rows, err := tx.QueryContext(ctx, "SELECT id, body FROM plan_parts WHERE plan_id = ? AND kind = ? AND id != ?", planID, kind, except)
	if err != nil {
		return err
	}
	raws := map[int64]string{}
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return err
		}
		raws[id] = raw
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for id, raw := range raws {
		var p T
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return err
		}
		if !change(&p) {
			continue
		}
		body, err := json.Marshal(p)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE plan_parts SET body = ? WHERE id = ?", string(body), id); err != nil {
			return err
		}
	}
	return nil
}

// followInArtifacts stores the plan's artifacts that change touches, so a
// story or a flow that goes or is renamed leaves nothing pointing at it.
func followInArtifacts(ctx context.Context, tx *sql.Tx, planID int64, change func(*PlanArtifact) bool) error {
	return rewriteParts(ctx, tx, planID, "artifact", 0, change)
}

func withoutStory(n int64) func(*PlanArtifact) bool {
	return func(a *PlanArtifact) bool {
		was := len(a.Covers)
		a.Covers = slices.DeleteFunc(a.Covers, func(c int64) bool { return c == n })
		return len(a.Covers) != was
	}
}

// followFlow renames a flow in the artifacts that show it, or takes it out
// when to is empty.
func followFlow(from, to string) func(*PlanArtifact) bool {
	return func(a *PlanArtifact) bool {
		var out []string
		hit := false
		for _, f := range a.Flows {
			switch {
			case !strings.EqualFold(f, from):
				out = append(out, f)
			case to != "":
				out, hit = append(out, to), true
			default:
				hit = true
			}
		}
		a.Flows = out
		return hit
	}
}

// PartEdit carries the fields a write sets on a part; nil leaves one as it
// is. Which apply depends on the kind: an entity takes name, status, repo and
// note; a flow, name; a behaviour, before, after and note; a repository,
// repo, effect and text; a claim, text, holds, actual and source; an
// artifact, title, url, note, covers and flows.
type PartEdit struct {
	Name, Status, Repo, Note, Before, After, Effect, Text, Holds, Actual, Source, Title, URL *string
	Covers                                                                                   *[]int64
	Flows                                                                                    *[]string
	Position                                                                                 *int
}

func applyPartEdit(kind string, b partBody, e PartEdit) error {
	set := func(dst *string, v *string) {
		if v != nil {
			*dst = *v
		}
	}
	var takes map[string]bool
	switch x := b.(type) {
	case *PlanEntity:
		set(&x.Name, e.Name)
		set(&x.Status, e.Status)
		set(&x.Repo, e.Repo)
		set(&x.Note, e.Note)
		takes = map[string]bool{"name": true, "status": true, "repo": true, "note": true}
	case *PlanFlow:
		set(&x.Name, e.Name)
		takes = map[string]bool{"name": true}
	case *PlanBehaviour:
		set(&x.Before, e.Before)
		set(&x.After, e.After)
		set(&x.Note, e.Note)
		takes = map[string]bool{"before": true, "after": true, "note": true}
	case *PlanRepo:
		set(&x.Repo, e.Repo)
		set(&x.Effect, e.Effect)
		set(&x.Text, e.Text)
		takes = map[string]bool{"repo": true, "effect": true, "text": true}
	case *PlanClaim:
		set(&x.Text, e.Text)
		set(&x.Holds, e.Holds)
		set(&x.Actual, e.Actual)
		set(&x.Source, e.Source)
		takes = map[string]bool{"text": true, "holds": true, "actual": true, "source": true}
	case *PlanArtifact:
		set(&x.Title, e.Title)
		set(&x.URL, e.URL)
		set(&x.Note, e.Note)
		if e.Covers != nil {
			x.Covers = *e.Covers
		}
		if e.Flows != nil {
			x.Flows = *e.Flows
		}
		takes = map[string]bool{"title": true, "url": true, "note": true, "covers": true, "flows": true}
	}
	given := map[string]bool{"covers": e.Covers != nil, "flows": e.Flows != nil}
	for k, v := range map[string]*string{"name": e.Name, "status": e.Status, "repo": e.Repo, "note": e.Note, "before": e.Before, "after": e.After,
		"effect": e.Effect, "text": e.Text, "holds": e.Holds, "actual": e.Actual, "source": e.Source, "title": e.Title, "url": e.URL} {
		given[k] = v != nil
	}
	for k, ok := range given {
		if ok && !takes[k] {
			return invalidf("a %s part has no %s", kind, k)
		}
	}
	return nil
}

var partItems = planItems{"plan_parts", "part", "kind"}

// An entity, a flow or an artifact is found by its name first and by its number only when
// no name matches, so an entity may be called 2024.
func planPart(ctx context.Context, tx *sql.Tx, planID int64, kind, ref string) (int64, partBody, error) {
	b, err := newPartBody(kind)
	if err != nil {
		return 0, nil, err
	}
	ref = partName(ref)
	_, numErr := strconv.ParseInt(ref, 10, 64)
	if numErr != nil && !named(kind) {
		return 0, nil, invalidf("'%s' is not a %s number", ref, kind)
	}
	var id int64
	var raw string
	err = sql.ErrNoRows
	if named(kind) {
		err = tx.QueryRowContext(ctx, "SELECT id, body FROM plan_parts WHERE plan_id = ? AND kind = ? AND name = ? COLLATE NOCASE", planID, kind, ref).Scan(&id, &raw)
	}
	if errors.Is(err, sql.ErrNoRows) && numErr == nil {
		err = tx.QueryRowContext(ctx, "SELECT id, body FROM plan_parts WHERE plan_id = ? AND kind = ? AND id = ?", planID, kind, ref).Scan(&id, &raw)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, notFoundf("plan p%d has no %s %s", planID, kind, ref)
	}
	if err != nil {
		return 0, nil, err
	}
	if err := json.Unmarshal([]byte(raw), b); err != nil {
		return 0, nil, err
	}
	b.setID(id)
	return id, b, nil
}

// savePart checks a part and writes it: a new row when id is 0. Names are
// unique among the plan's parts of a kind, whatever their case.
func (s *Store) savePart(ctx context.Context, tx *sql.Tx, planID int64, kind string, id int64, b partBody, pos *int) (int64, error) {
	if err := b.check(); err != nil {
		return 0, err
	}
	name := b.partName()
	if name != "" {
		var other int64
		err := tx.QueryRowContext(ctx, "SELECT id FROM plan_parts WHERE plan_id = ? AND kind = ? AND name = ? COLLATE NOCASE AND id != ?", planID, kind, name, id).Scan(&other)
		if err == nil {
			return 0, conflictf("plan p%d already has the %s %s (%s %d)", planID, kind, name, kind, other)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
	}
	if e, ok := b.(*PlanEntity); ok && id != 0 {
		if err := renameReferences(ctx, tx, planID, id, e); err != nil {
			return 0, err
		}
	}
	if a, ok := b.(*PlanArtifact); ok {
		if err := checkArtifactRefs(ctx, tx, planID, id, a); err != nil {
			return 0, err
		}
	}
	if f, ok := b.(*PlanFlow); ok && id != 0 {
		var old string
		if err := tx.QueryRowContext(ctx, "SELECT name FROM plan_parts WHERE id = ?", id).Scan(&old); err != nil {
			return 0, err
		}
		if old != f.Name {
			if err := followInArtifacts(ctx, tx, planID, followFlow(old, f.Name)); err != nil {
				return 0, err
			}
		}
	}
	b.setID(0)
	body, err := json.Marshal(b)
	if err != nil {
		return 0, err
	}
	if id == 0 {
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM plan_parts WHERE plan_id = ? AND kind = ?", planID, kind).Scan(&n); err != nil {
			return 0, err
		}
		if n >= maxPartsOfAKind {
			return 0, invalidf("plan p%d has %d %s parts already, more than anyone reads; merge or remove some", planID, n, kind)
		}
		at, err := partItems.next(ctx, tx, planID, kind)
		if err != nil {
			return 0, err
		}
		res, err := tx.ExecContext(ctx, "INSERT INTO plan_parts(plan_id, kind, name, body, position, updated_at) VALUES(?,?,?,?,?,?)", planID, kind, name, string(body), at, s.at())
		if err != nil {
			return 0, err
		}
		id, _ = res.LastInsertId()
	} else if _, err := tx.ExecContext(ctx, "UPDATE plan_parts SET name = ?, body = ?, updated_at = ? WHERE id = ?", name, string(body), s.at(), id); err != nil {
		return 0, err
	}
	b.setID(id)
	if pos != nil {
		return id, partItems.place(ctx, tx, planID, kind, id, *pos)
	}
	return id, nil
}

func (s *Store) AddPlanPart(ctx context.Context, planID int64, kind string, e PartEdit) (int64, error) {
	b, err := newPartBody(kind)
	if err != nil {
		return 0, err
	}
	if err := applyPartEdit(kind, b, e); err != nil {
		return 0, err
	}
	var id int64
	err = s.planWrite(ctx, planID, func(tx *sql.Tx, _ Plan) error {
		id, err = s.savePart(ctx, tx, planID, kind, 0, b, e.Position)
		return err
	})
	return id, err
}

// PutPlanPart writes a whole part from JSON in its kind's shape. An entity, a
// flow or an artifact replaces the one of its name; another kind replaces
// part n, or is added when n is 0.
func (s *Store) PutPlanPart(ctx context.Context, planID int64, kind string, raw []byte, n int64) (int64, error) {
	b, err := newPartBody(kind)
	if err != nil {
		return 0, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(b); err != nil {
		return 0, invalidf("that is not a %s part as JSON: %v ('iwork plan -h' shows the shape)", kind, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return 0, invalidf("one %s part at a time: there is more after the JSON value", kind)
	}
	if err := b.check(); err != nil {
		return 0, err
	}
	var id int64
	err = s.planWrite(ctx, planID, func(tx *sql.Tx, _ Plan) error {
		ref := strconv.FormatInt(n, 10)
		if named(kind) && n == 0 {
			ref = b.partName()
		}
		if n != 0 || named(kind) && ref != "" {
			old, _, err := planPart(ctx, tx, planID, kind, ref)
			switch {
			case err == nil:
				id = old
			case !errors.Is(err, ErrNotFound) || n != 0:
				return err
			}
		}
		id, err = s.savePart(ctx, tx, planID, kind, id, b, nil)
		return err
	})
	return id, err
}

func (s *Store) EditPlanPart(ctx context.Context, planID int64, kind, ref string, e PartEdit) error {
	return s.planWrite(ctx, planID, func(tx *sql.Tx, _ Plan) error {
		id, b, err := planPart(ctx, tx, planID, kind, ref)
		if err != nil {
			return err
		}
		if err := applyPartEdit(kind, b, e); err != nil {
			return err
		}
		_, err = s.savePart(ctx, tx, planID, kind, id, b, e.Position)
		return err
	})
}

func (s *Store) RemovePlanPart(ctx context.Context, planID int64, kind, ref string) error {
	return s.planWrite(ctx, planID, func(tx *sql.Tx, _ Plan) error {
		id, b, err := planPart(ctx, tx, planID, kind, ref)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM plan_parts WHERE id = ?", id); err != nil {
			return err
		}
		if kind == "flow" {
			if err := followInArtifacts(ctx, tx, planID, followFlow(b.partName(), "")); err != nil {
				return err
			}
		}
		return partItems.renumber(ctx, tx, planID, kind)
	})
}

// FieldEdit sets what it carries on one field of an entity; Remove takes the
// field out. Choices are separated by |.
type FieldEdit struct {
	Change, Type, Choices, Detail, Existing, References *string
	// Status and Repo are the entity's, when this field makes it.
	Status, Repo *string
	Position     *int
	Remove       bool
}

// SetPlanField adds a field to an entity, or changes the one of that name;
// an entity not in the plan yet is made, as new unless the edit says.
func (s *Store) SetPlanField(ctx context.Context, planID int64, entity, field string, e FieldEdit) (int64, error) {
	field = partName(field)
	if field == "" {
		return 0, invalidf("name the field")
	}
	var id int64
	err := s.planWrite(ctx, planID, func(tx *sql.Tx, _ Plan) error {
		var b partBody
		var err error
		id, b, err = planPart(ctx, tx, planID, "model", entity)
		switch {
		case errors.Is(err, ErrNotFound) && !e.Remove:
			id, b = 0, &PlanEntity{Name: entity, Status: "new"}
		case err != nil:
			return err
		}
		en := b.(*PlanEntity)
		if e.Status != nil {
			en.Status = *e.Status
		}
		if e.Repo != nil {
			en.Repo = *e.Repo
		}
		at := slices.IndexFunc(en.Fields, func(f PlanField) bool { return strings.EqualFold(f.Name, field) })
		if e.Remove {
			if at < 0 {
				return notFoundf("%s has no field %s", en.Name, field)
			}
			en.Fields = slices.Delete(en.Fields, at, at+1)
		} else {
			if at < 0 {
				en.Fields, at = append(en.Fields, PlanField{Name: field}), len(en.Fields)
			}
			f := &en.Fields[at]
			for dst, v := range map[*string]*string{&f.Change: e.Change, &f.Type: e.Type, &f.Detail: e.Detail, &f.Existing: e.Existing, &f.References: e.References} {
				if v != nil {
					*dst = *v
				}
			}
			if e.Choices != nil {
				f.Choices = strings.Split(*e.Choices, "|")
			}
			if e.Position != nil {
				moved := en.Fields[at]
				en.Fields = slices.Delete(en.Fields, at, at+1)
				to := min(max(*e.Position, 1), len(en.Fields)+1) - 1
				en.Fields = slices.Insert(en.Fields, to, moved)
			}
		}
		id, err = s.savePart(ctx, tx, planID, "model", id, en, nil)
		return err
	})
	return id, err
}

type FlowStepEdit struct {
	Repo, Detail, Status, Gate *string
	Position                   *int
	Remove                     bool
}

// SetFlowStep adds a step to a flow, or changes the one of that title; a
// flow not in the plan yet is made.
func (s *Store) SetFlowStep(ctx context.Context, planID int64, flow, title string, e FlowStepEdit) (int64, error) {
	title = partName(title)
	if title == "" {
		return 0, invalidf("give the step's title")
	}
	var id int64
	err := s.planWrite(ctx, planID, func(tx *sql.Tx, _ Plan) error {
		var b partBody
		var err error
		id, b, err = planPart(ctx, tx, planID, "flow", flow)
		switch {
		case errors.Is(err, ErrNotFound) && !e.Remove:
			id, b = 0, &PlanFlow{Name: flow}
		case err != nil:
			return err
		}
		fl := b.(*PlanFlow)
		at := slices.IndexFunc(fl.Steps, func(st PlanFlowStep) bool { return strings.EqualFold(st.Title, title) })
		if e.Remove {
			if at < 0 {
				return notFoundf("%s has no step %s", fl.Name, title)
			}
			fl.Steps = slices.Delete(fl.Steps, at, at+1)
		} else {
			if at < 0 {
				fl.Steps, at = append(fl.Steps, PlanFlowStep{Title: title}), len(fl.Steps)
			}
			st := &fl.Steps[at]
			for dst, v := range map[*string]*string{&st.Repo: e.Repo, &st.Detail: e.Detail, &st.Status: e.Status, &st.Gate: e.Gate} {
				if v != nil {
					*dst = *v
				}
			}
			if e.Position != nil {
				moved := fl.Steps[at]
				fl.Steps = slices.Delete(fl.Steps, at, at+1)
				to := min(max(*e.Position, 1), len(fl.Steps)+1) - 1
				fl.Steps = slices.Insert(fl.Steps, to, moved)
			}
		}
		id, err = s.savePart(ctx, tx, planID, "flow", id, fl, nil)
		return err
	})
	return id, err
}

func (s *Store) planDesign(ctx context.Context, planID int64) (PlanDesign, error) {
	d := PlanDesign{}
	rows, err := s.db.QueryContext(ctx, "SELECT id, kind, body FROM plan_parts WHERE plan_id = ? ORDER BY position, id", planID)
	if err != nil {
		return d, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var kind, raw string
		if err := rows.Scan(&id, &kind, &raw); err != nil {
			return d, err
		}
		b, err := newPartBody(kind)
		if err != nil {
			continue
		}
		if err := json.Unmarshal([]byte(raw), b); err != nil {
			return d, fmt.Errorf("plan part %d: %w", id, err)
		}
		b.setID(id)
		switch x := b.(type) {
		case *PlanEntity:
			d.Model = append(d.Model, *x)
		case *PlanFlow:
			d.Flows = append(d.Flows, *x)
		case *PlanBehaviour:
			d.Behaviour = append(d.Behaviour, *x)
		case *PlanRepo:
			d.Repos = append(d.Repos, *x)
		case *PlanClaim:
			d.Claims = append(d.Claims, *x)
		case *PlanArtifact:
			d.Artifacts = append(d.Artifacts, *x)
		}
	}
	return d, rows.Err()
}

// Column is the field as the review's data model draws it: its allowed values
// in its type, where the diagram shows them.
func (f PlanField) Column() TableColumn {
	c := TableColumn{Name: f.Name, Type: f.Type, Change: f.Change, Detail: f.Detail, Existing: f.Existing}
	if len(f.Choices) > 0 {
		c.Type = strings.TrimPrefix(c.Type+", one of "+strings.Join(f.Choices, " | "), ", ")
	}
	return c
}

// Overview is the design as a review's overview, for the components that
// draw one and, later, to compare a plan with the review of what it built.
func (d PlanDesign) Overview() ReviewOverview {
	var o ReviewOverview
	names := map[string]string{}
	for _, e := range d.Model {
		names[lower(e.Name)] = e.Name
	}
	for _, e := range d.Model {
		t := TableChange{Name: e.Name, PR: e.Repo, Status: e.Status}
		for _, f := range e.Fields {
			t.Columns = append(t.Columns, f.Column())
			if to, ok := names[lower(f.References)]; ok && to != e.Name {
				o.Links = append(o.Links, TableLink{From: e.Name, To: to, Kind: "relation"})
			}
		}
		o.Tables = append(o.Tables, t)
	}
	for _, b := range d.Behaviour {
		o.Behaviour = append(o.Behaviour, BehaviourChange{Before: b.Before, After: b.After, Note: b.Note})
	}
	for _, r := range d.Repos {
		o.Others = append(o.Others, RepoEffect{Repo: r.Repo, Effect: r.Effect, Text: r.Text})
	}
	for _, c := range d.Claims {
		o.Claims = append(o.Claims, Claim{Text: c.Text, PR: c.Source, Holds: c.Holds, Actual: c.Actual})
	}
	return o
}

func (st PlanFlowStep) FlowStep() FlowStep {
	return FlowStep{PR: st.Repo, Title: st.Title, Detail: st.Detail, Status: st.Status, Gate: st.Gate}
}

func writeDesign(b *strings.Builder, d PlanDesign) {
	if len(d.Artifacts) > 0 {
		b.WriteString("\nDesigns, made as Claude artifacts (iwork plan artifact ...):\n")
		for _, a := range d.Artifacts {
			fmt.Fprintf(b, "  artifact %d  %s  %s\n", a.ID, a.Title, a.URL)
			var shows []string
			for _, n := range a.Covers {
				shows = append(shows, "story "+strconv.FormatInt(n, 10))
			}
			for _, f := range a.Flows {
				shows = append(shows, "flow "+f)
			}
			if len(shows) > 0 {
				fmt.Fprintf(b, "      shows: %s\n", strings.Join(shows, "; "))
			}
			if a.Note != "" {
				fmt.Fprintf(b, "      %s\n", a.Note)
			}
		}
	}
	if len(d.Model) > 0 {
		b.WriteString("\nData model (iwork plan model ...):\n")
		for _, e := range d.Model {
			meta := []string{e.Status}
			if e.Repo != "" {
				meta = append(meta, e.Repo)
			}
			fmt.Fprintf(b, "  model %d  %s  (%s)\n", e.ID, e.Name, strings.Join(meta, ", "))
			if e.Note != "" {
				fmt.Fprintf(b, "      %s\n", e.Note)
			}
			for _, f := range e.Fields {
				sign := map[string]string{"added": "+", "changed": "~", "renamed": "~", "removed": "-"}[f.Change]
				line := fmt.Sprintf("    %s %s", cmp.Or(sign, " "), f.Name)
				if t := f.Column().Type; t != "" {
					line += "  " + t
				}
				if f.References != "" {
					line += "  -> " + f.References
				}
				if f.Detail != "" {
					line += "  (" + f.Detail + ")"
				}
				if f.Existing != "" {
					line += "  existing rows: " + f.Existing
				}
				b.WriteString(line + "\n")
			}
		}
	}
	if len(d.Flows) > 0 {
		b.WriteString("\nFlows (iwork plan flow ...):\n")
		for _, f := range d.Flows {
			fmt.Fprintf(b, "  flow %d  %s\n", f.ID, f.Name)
			for i, st := range f.Steps {
				tags := []string{st.Status}
				if st.Gate != "" {
					tags = append(tags, map[string]string{"flag": "behind a flag", "none": "no flag", "upstream": "runs when called", "unknown": "flag unknown"}[st.Gate])
				}
				fmt.Fprintf(b, "    %d. %s%s  [%s]", i+1, map[bool]string{true: st.Repo + ": "}[st.Repo != ""], st.Title, strings.Join(tags, ", "))
				if st.Detail != "" {
					fmt.Fprintf(b, "  %s", st.Detail)
				}
				b.WriteString("\n")
			}
		}
	}
	if len(d.Behaviour) > 0 {
		b.WriteString("\nBehaviour (iwork plan behaviour ...):\n")
		for _, x := range d.Behaviour {
			fmt.Fprintf(b, "  behaviour %d  today: %s\n      after: %s\n", x.ID, cmp.Or(x.Before, "(nothing)"), x.After)
			if x.Note != "" {
				fmt.Fprintf(b, "      note: %s\n", x.Note)
			}
		}
	}
	if len(d.Repos) > 0 {
		b.WriteString("\nOther repositories (iwork plan repo ...):\n")
		for _, x := range d.Repos {
			fmt.Fprintf(b, "  repo %d  %s  %s: %s\n", x.ID, x.Repo, x.Effect, x.Text)
		}
	}
	if len(d.Claims) > 0 {
		b.WriteString("\nClaims checked against the code (iwork plan claim ...):\n")
		for _, x := range d.Claims {
			fmt.Fprintf(b, "  claim %d  holds %s: %s", x.ID, x.Holds, x.Text)
			if x.Source != "" {
				fmt.Fprintf(b, "  (%s)", x.Source)
			}
			b.WriteString("\n")
			if x.Actual != "" {
				fmt.Fprintf(b, "      actual: %s\n", x.Actual)
			}
		}
	}
}

// renameReferences follows an entity's rename into the fields that point at
// it, its own included.
func renameReferences(ctx context.Context, tx *sql.Tx, planID, id int64, e *PlanEntity) error {
	var old string
	if err := tx.QueryRowContext(ctx, "SELECT name FROM plan_parts WHERE id = ?", id).Scan(&old); err != nil || old == e.Name {
		return err
	}
	retarget := func(fs []PlanField) bool {
		hit := false
		for i := range fs {
			if strings.EqualFold(fs[i].References, old) {
				fs[i].References, hit = e.Name, true
			}
		}
		return hit
	}
	retarget(e.Fields)
	return rewriteParts(ctx, tx, planID, "model", id, func(other *PlanEntity) bool { return retarget(other.Fields) })
}
