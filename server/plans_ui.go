package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

func (s *Server) planUIRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /plans/{id}", s.uiPlan)
	m.HandleFunc("POST /plans", s.uiNewPlan)
	m.HandleFunc("POST /plans/{id}/lead", s.uiStartPlanLead)
	m.HandleFunc("POST /plans/{id}/count-review", s.uiCountPlanReview)
}

func (s *Server) uiPlan(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, err := s.store.ResolvePlan(ctx, r.PathValue("id"))
	if err != nil {
		s.uiError(w, r, 404, "No plan '"+r.PathValue("id")+"'.")
		return
	}
	v, err := s.store.PlanView(ctx, p.ID)
	if err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	g := planGlance(v)
	data := pageData{"Title": v.Title, "Project": v.ProjectID, "Here": fmt.Sprintf("/plans/%d", v.ID),
		"V": v, "G": g, "Actors": g.Actors, "Doing": s.doingNow(planJob(v.Plan))}
	if v.Lead != nil {
		data["LeadTile"] = s.newTile(ctx, *v.Lead, "")
		data["LeadID"] = v.Lead.ID
	}
	s.render(w, r, "plan", data)
}

func planJob(p Plan) string { return "plan-" + p.Ref() }

// uiNewPlan makes a plan in a project, or in a new one when the name is not a
// project yet, and starts its lead with the operator's first message.
func (s *Server) uiNewPlan(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	name := strings.TrimSpace(r.FormValue("project"))
	title := oneline(r.FormValue("title"))
	again := func(msg string) {
		s.render(w, r, "new", s.newTaskPage(ctx, pageData{"Kind": "plan", "Error": msg, "PlanTitle": title, "PlanProject": name, "PlanMessage": r.FormValue("message"),
			"PlanTemplate": r.FormValue("template")}, nil))
	}
	if title == "" || name == "" {
		again("A plan needs a title and a project.")
		return
	}
	project, err := s.store.ResolveProject(ctx, name)
	if errors.Is(err, ErrNotFound) {
		project, err = s.store.CreateProject(ctx, name, "")
		// Another post made it first: a double submit, or two operators.
		if errors.Is(err, ErrExists) {
			project, err = s.store.ResolveProject(ctx, name)
		}
	}
	if err != nil {
		again("Could not use project '" + name + "': " + storeMessage(err))
		return
	}
	p, err := s.store.CreatePlan(ctx, Scope{ProjectID: project.ID}, title, r.FormValue("template"))
	if err != nil {
		again(storeMessage(err))
		return
	}
	to := fmt.Sprintf("/plans/%d", p.ID)
	if !s.spawnOn() {
		land(w, r, to, "Plan made. Starting agents from the panel is off here: run 'iwork plan lead "+p.Ref()+"' in a terminal.")
		return
	}
	if out, err := s.startLead(ctx, p, r.FormValue("message")); err != nil {
		land(w, r, to, "Plan made, but its lead did not start: "+err.Error())
	} else {
		land(w, r, to, cmp.Or(lastLine(out), "Started the lead of "+p.Ref()+"."))
	}
}

func (s *Server) startLead(ctx context.Context, p Plan, msg string) (string, error) {
	end, err := s.doing(planJob(p), "Starting the lead", p.ProjectID, "")
	if err != nil {
		return "", err
	}
	defer end()
	return s.StartPlanLead(ctx, p, msg)
}

func (s *Server) uiStartPlanLead(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, err := s.store.ResolvePlan(ctx, r.PathValue("id"))
	if err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	to := fmt.Sprintf("/plans/%d", p.ID)
	if _, live := s.store.LivePlanLead(ctx, p); live {
		refuse(w, r, http.StatusConflict, "Its lead is already running.", to)
		return
	}
	out, err := s.startLead(ctx, p, r.FormValue("message"))
	if err != nil {
		refuse(w, r, http.StatusConflict, storeMessage(err), to)
		return
	}
	flash(w, r, cmp.Or(lastLine(out), "Started the lead of "+p.Ref()+"."))
	back(w, r, to)
}

func (s *Server) uiCountPlanReview(w http.ResponseWriter, r *http.Request) {
	p, err := s.store.ResolvePlan(r.Context(), r.PathValue("id"))
	if err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	to := fmt.Sprintf("/plans/%d", p.ID)
	consult, _ := strconv.ParseInt(r.FormValue("consult"), 10, 64)
	c, err := s.store.CountReview(r.Context(), p.ID, consult, r.FormValue("changed_at"))
	if err != nil {
		refuse(w, r, http.StatusConflict, storeMessage(err), to)
		return
	}
	flash(w, r, "Counted review "+c.Ref()+" as covering the plan as it is now.")
	back(w, r, to)
}

// planPage is the plan as its page reads: what needs the operator first, and
// each part compact, opening to its detail.
type planPage struct {
	Outcome   string
	Criteria  int
	Met       int
	Asks      []planAsk
	Failing   []ReadyItem
	Steps     []planStepRow
	Shape     planShape
	Sections  []planSectionRow
	Unwritten []PlanSectionView
	Notes     []PlanSectionView
	Decisions []planDecision
	Design    outlineView
	Designs   []designCard
	Actors    [][]planStoryRow
	Tabs      []planTab
}

// designRef is a design as a chip on what it shows links to it.
type designRef struct{ Title, URL string }

// designCard is an artifact of the plan, with chips that go to the stories
// and flows it shows.
type designCard struct {
	PlanArtifact
	Stories, Flows []planChip
}

type planStoryRow struct {
	PlanStory
	Designs []designRef
}

type planTab struct {
	Key, Label string
	N          int
}

// planAsk is an open question of the plan, with the lead's recommendation
// taken out of its text when the text gives one.
type planAsk struct {
	PlanQuestion
	Ask, Rec string
}

type planChip struct {
	Label, Tip, Href, Tone string
}

type planStepRow struct {
	PlanStep
	After, Covers, Builds, Stories []planChip
	Name, ModelName                string
	ShowType                       bool
}

type planSectionRow struct {
	PlanSectionView
	Headings []string
	Shown    string
}

type planDecision struct {
	LogEntry
	Head string
	More bool
}

var (
	recommendRe = regexp.MustCompile(`(?i)[\s(—–;,.-]*\b(?:(?:the )?lead )?(?:recommend(?:s|ed|ation)?|lean(?:s|ing)?(?: towards?)?)(?:\s*:|\s+[—–-]\s)\s*`)
	headingRe   = regexp.MustCompile(`^(#{1,6})\s+(.+?)\s*#*\s*$`)
	sentenceRe  = regexp.MustCompile(`[.!?;](\s|$)`)
)

func splitRecommendation(text string) (ask, rec string) {
	loc := recommendRe.FindStringIndex(text)
	if loc == nil || loc[0] == 0 {
		return text, ""
	}
	return strings.TrimSpace(text[:loc[0]]), strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(text[loc[1]:]), ")"))
}

// sectionOutline drops a section's opening heading, which only repeats its
// title, and lists the headings under it.
func sectionOutline(body string) (headings []string, shown string) {
	lines := strings.Split(strings.TrimSpace(body), "\n")
	if len(lines) > 0 && headingRe.MatchString(lines[0]) {
		lines = lines[1:]
	}
	fence := false
	for _, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "```") {
			fence = !fence
			continue
		}
		if m := headingRe.FindStringSubmatch(l); m != nil && !fence && len(m[1]) <= 3 {
			headings = append(headings, m[2])
		}
	}
	return headings, strings.TrimSpace(strings.Join(lines, "\n"))
}

// firstParagraph is the first prose of a section, as one line.
func firstParagraph(body string) string {
	_, shown := sectionOutline(body)
	for _, p := range strings.Split(shown, "\n\n") {
		lines := strings.Split(strings.TrimSpace(p), "\n")
		for len(lines) > 0 && headingRe.MatchString(lines[0]) {
			lines = lines[1:]
		}
		p = strings.TrimSpace(strings.Join(lines, "\n"))
		if p != "" && !strings.HasPrefix(p, "```") {
			return tidy(strings.NewReplacer("**", "", "__", "", "`", "").Replace(p), 280)
		}
	}
	return ""
}

func firstSentence(s string) string {
	s = oneline(s)
	if loc := sentenceRe.FindStringIndex(s); loc != nil && loc[0] >= 8 {
		s = s[:loc[0]+1]
	}
	return tidy(s, 160)
}

// asked holds the open questions the page has an anchor for (#q-ID); another
// todo is linked to its project's todos.
func dependencyChip(e LinkEnd, projectID string, asked map[string]bool) planChip {
	c := planChip{Tip: e.Label, Tone: "plain"}
	switch {
	case e.Gone:
		c.Label, c.Tone = e.Ref+" removed", "bad"
	case e.Kind == "step":
		c.Label, c.Href = "after step "+e.ID, "#step-"+e.ID
	case e.Kind == "todo":
		handle := strings.TrimPrefix(e.Ref, "todo:")
		_, text, _ := strings.Cut(e.Label, ") ")
		c.Label, c.Href = "after "+handle, "/todos?project="+url.QueryEscape(projectID)+"&status=closed&q="+url.QueryEscape(text)
		if e.Open {
			c.Label, c.Href, c.Tone = "blocked by "+handle, "/todos?project="+url.QueryEscape(projectID)+"&q="+url.QueryEscape(text), "bad"
			if asked[e.ID] {
				c.Href = "#q-" + e.ID
			}
		}
	case e.Kind == "task":
		c.Label, c.Href = "after "+e.Label, "/t/"+e.ID
		if e.Open {
			c.Tone = "warn"
		}
	case e.Kind == "plan":
		c.Label, c.Href = "after "+strings.TrimPrefix(e.Ref, "plan:"), "/plans/"+e.ID
		if e.Open {
			c.Tone = "warn"
		}
	default:
		c.Label = e.Label
	}
	return c
}

func designCards(v PlanView) ([]designCard, [][]planStoryRow) {
	titles := map[int64]string{}
	for _, st := range v.Stories {
		titles[st.ID] = st.Title
	}
	shown := map[int64][]designRef{}
	var cards []designCard
	for _, a := range v.Design.Artifacts {
		c := designCard{PlanArtifact: a}
		for _, n := range a.Covers {
			id := strconv.FormatInt(n, 10)
			c.Stories = append(c.Stories, planChip{Label: "story " + id, Tip: titles[n], Href: "#story-" + id, Tone: "plain"})
			shown[n] = append(shown[n], designRef{a.Title, a.URL})
		}
		for _, f := range a.Flows {
			if at := slices.IndexFunc(v.Design.Flows, func(fl PlanFlow) bool { return strings.EqualFold(fl.Name, f) }); at >= 0 {
				c.Flows = append(c.Flows, planChip{Label: f, Tip: "Flow", Href: "#flow-" + strconv.FormatInt(v.Design.Flows[at].ID, 10), Tone: "plain"})
			}
		}
		cards = append(cards, c)
	}
	var actors [][]planStoryRow
	for _, group := range v.Actors() {
		var rows []planStoryRow
		for _, st := range group {
			rows = append(rows, planStoryRow{PlanStory: st, Designs: shown[st.ID]})
		}
		actors = append(actors, rows)
	}
	return cards, actors
}

func planGlance(v PlanView) planPage {
	g := planPage{Outcome: v.Summary, Design: planOutline(v.Design)}
	for _, sv := range v.Sections {
		if !sv.Written {
			g.Unwritten = append(g.Unwritten, sv)
			continue
		}
		row := planSectionRow{PlanSectionView: sv}
		row.Headings, row.Shown = sectionOutline(sv.Body)
		g.Sections = append(g.Sections, row)
		switch sv.Kind {
		case "why":
			if g.Outcome == "" {
				g.Outcome = firstParagraph(sv.Body)
			}
		case "data-model", "behaviour", "contracts", "flows":
			g.Notes = append(g.Notes, sv)
		}
	}
	for _, st := range v.Stories {
		for _, c := range st.Criteria {
			g.Criteria++
			g.Met += b2i(c.State == "met")
		}
	}
	for _, c := range v.DoD {
		g.Criteria++
		g.Met += b2i(c.State == "met")
	}
	for _, q := range v.Questions {
		if q.Status == "open" {
			a := planAsk{PlanQuestion: q}
			a.Ask, a.Rec = splitRecommendation(q.Text)
			g.Asks = append(g.Asks, a)
		}
	}
	// What holds steps back comes first.
	slices.SortStableFunc(g.Asks, func(a, b planAsk) int { return b2i(len(b.Blocks) > 0) - b2i(len(a.Blocks) > 0) })
	asked := map[string]bool{}
	for _, a := range g.Asks {
		asked[strconv.FormatInt(a.ID, 10)] = true
	}
	for _, r := range v.Ready {
		if !r.OK {
			g.Failing = append(g.Failing, r)
		}
	}
	g.Designs, g.Actors = designCards(v)
	usual := usualAgentType(v.Steps)
	for _, st := range v.Steps {
		row := planStepRow{PlanStep: st, Name: stepTitle(st), ModelName: modelName(st.Model), ShowType: st.AgentType != "" && st.AgentType != usual}
		for _, e := range st.Covers {
			row.Stories = append(row.Stories, planChip{Label: "S" + e.ID, Tip: e.Label, Href: "#story-" + e.ID, Tone: map[bool]string{true: "bad", false: "plain"}[e.Gone]})
		}
		for _, e := range st.DependsOn {
			row.After = append(row.After, dependencyChip(e, v.ProjectID, asked))
		}
		for _, e := range st.Covers {
			row.Covers = append(row.Covers, planChip{Label: "story " + e.ID, Tip: e.Label, Href: "#story-" + e.ID, Tone: map[bool]string{true: "bad", false: "plain"}[e.Gone]})
		}
		for _, e := range st.BuildsOn {
			c := planChip{Label: e.Label, Tip: e.Ref, Tone: "plain"}
			if kind, ok := strings.CutPrefix(e.Ref, "section:"); ok {
				c.Href = "#sec-" + kind
			} else if path, ok := strings.CutPrefix(e.Ref, "doc:"); ok {
				c.Href = "/doc?project=" + url.QueryEscape(v.ProjectID) + "&path=" + url.QueryEscape(path)
			}
			row.Builds = append(row.Builds, c)
		}
		g.Steps = append(g.Steps, row)
	}
	g.Shape = shapeOf(g.Steps, func(r planStepRow) string { return tidy(r.Name, 48) })
	for _, d := range v.Decisions {
		head := firstSentence(d.Text)
		g.Decisions = append(g.Decisions, planDecision{LogEntry: d, Head: head, More: head != oneline(d.Text)})
	}
	g.Tabs = []planTab{{"overview", "Overview", 0}, {"design", "Design", v.Design.Count()}, {"stories", "Stories", len(v.Stories)}, {"steps", "Steps", len(v.Steps)},
		{"decisions", "Decisions", len(v.Decisions)}, {"sections", "Sections", len(g.Sections)}, {"consults", "Consults", len(v.Consults)}}
	return g
}
