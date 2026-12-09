package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

func TestPlanPartsAreStoredInTheReviewsShapeAndChecked(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	proj, _ := s.CreateProject(ctx, "billing", "")
	p, _ := s.CreatePlan(ctx, Scope{ProjectID: proj.ID}, "Paid plans", "")
	design := func() PlanDesign {
		t.Helper()
		d, err := s.planDesign(ctx, p.ID)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}

	id, err := s.SetPlanField(ctx, p.ID, "Invoice", "state", FieldEdit{Type: ptr("text"), Choices: ptr("draft| sent |draft|paid"), Detail: ptr("where it is")})
	if err != nil {
		t.Fatal(err)
	}
	if again, err := s.SetPlanField(ctx, p.ID, "invoice", "customer", FieldEdit{Type: ptr("link"), References: ptr("Customer")}); err != nil || again != id {
		t.Fatalf("a field of the same entity, by any case: %d %v", again, err)
	}
	if _, err := s.SetPlanField(ctx, p.ID, "Customer", "id", FieldEdit{Status: ptr("existing"), Repo: ptr("rent-api")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetPlanField(ctx, p.ID, "Customer", "plan", FieldEdit{Status: ptr("changed")}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a field of a changed entity says what happens to it: %v", err)
	}
	if _, err := s.SetPlanField(ctx, p.ID, "Customer", "plan", FieldEdit{Status: ptr("changed"), Change: ptr("added"), Existing: ptr("set to free")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetPlanField(ctx, p.ID, "Invoice", "state", FieldEdit{Change: ptr("moved")}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a field's change is one of the review's: %v", err)
	}
	if _, err := s.SetPlanField(ctx, p.ID, "Invoice", "customer", FieldEdit{Position: ptr(1)}); err != nil {
		t.Fatal(err)
	}
	d := design()
	if len(d.Model) != 2 || d.Model[0].Name != "Invoice" || d.Model[0].Status != "new" || d.Model[1].Status != "changed" {
		t.Fatalf("model: %+v", d.Model)
	}
	inv := d.Model[0]
	if inv.Fields[0].Name != "customer" || inv.Fields[1].Change != "added" || strings.Join(inv.Fields[1].Choices, ",") != "draft,sent,paid" {
		t.Fatalf("fields: %+v", inv.Fields)
	}
	o := d.Overview()
	if o.Tables[0].Columns[1].Type != "text, one of draft | sent | paid" || shortType(o.Tables[0].Columns[1].Type) != "draft | sent | paid" {
		t.Fatalf("the allowed values are the review's type: %q", o.Tables[0].Columns[1].Type)
	}
	if len(o.Links) != 1 || o.Links[0] != (TableLink{From: "Invoice", To: "Customer", Kind: "relation"}) {
		t.Fatalf("references are the review's links: %+v", o.Links)
	}

	if _, err := s.SetFlowStep(ctx, p.ID, "Pay an invoice", "Tenant pays", FlowStepEdit{Repo: ptr("web"), Gate: ptr("flag")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetFlowStep(ctx, p.ID, "Pay an invoice", "Charge the card", FlowStepEdit{Repo: ptr("rent-api"), Status: ptr("changed"), Detail: ptr("via Stripe")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetFlowStep(ctx, p.ID, "Pay an invoice", "tenant pays", FlowStepEdit{Detail: ptr("from the invoice page"), Position: ptr(5)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetFlowStep(ctx, p.ID, "Pay an invoice", "x", FlowStepEdit{Gate: ptr("maybe")}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a gate is flag, none or upstream: %v", err)
	}
	if _, err := s.SetFlowStep(ctx, p.ID, "Refund", "x", FlowStepEdit{Remove: true}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removing from a flow that is not there: %v", err)
	}
	fl := design().Flows[0]
	if len(fl.Steps) != 2 || fl.Steps[1].Title != "Tenant pays" || fl.Steps[1].Detail != "from the invoice page" || fl.Steps[1].Gate != "flag" || fl.Steps[0].FlowStep().PR != "rent-api" {
		t.Fatalf("flow: %+v", fl)
	}

	if _, err := s.AddPlanPart(ctx, p.ID, "behaviour", PartEdit{Before: ptr("by transfer")}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a behaviour needs its after: %v", err)
	}
	if _, err := s.AddPlanPart(ctx, p.ID, "behaviour", PartEdit{Before: ptr("by transfer"), After: ptr("by card"), Note: ptr("faster")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddPlanPart(ctx, p.ID, "repo", PartEdit{Repo: ptr("web"), Effect: ptr("dies"), Text: ptr("x")}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an effect is the review's: %v", err)
	}
	repo, err := s.AddPlanPart(ctx, p.ID, "repo", PartEdit{Repo: ptr("web"), Effect: ptr("works"), Text: ptr("reads the invoice")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddPlanPart(ctx, p.ID, "repo", PartEdit{Repo: ptr("web"), Effect: ptr("works"), Text: ptr("x"), Holds: ptr("yes")}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a repository has no holds: %v", err)
	}
	if _, err := s.AddPlanPart(ctx, p.ID, "claim", PartEdit{Text: ptr("Invoices have no state today"), Holds: ptr("no")}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a claim that does not hold says what does: %v", err)
	}
	if _, err := s.AddPlanPart(ctx, p.ID, "claim", PartEdit{Text: ptr("Invoices have no state today"), Holds: ptr("some"), Actual: ptr("old ones do"), Source: ptr("plan analyzer")}); err != nil {
		t.Fatal(err)
	}
	if err := s.EditPlanPart(ctx, p.ID, "repo", "web", PartEdit{Effect: ptr("breaks")}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a repository part is named by its number: %v", err)
	}
	if err := s.EditPlanPart(ctx, p.ID, "repo", itoa(repo), PartEdit{Effect: ptr("breaks")}); err != nil {
		t.Fatal(err)
	}
	if err := s.EditPlanPart(ctx, p.ID, "model", "customer", PartEdit{Name: ptr("invoice")}); !errors.Is(err, ErrConflict) {
		t.Fatalf("two entities of one name: %v", err)
	}
	if err := s.EditPlanPart(ctx, p.ID, "model", "customer", PartEdit{Position: ptr(1), Note: ptr("the payer")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutPlanPart(ctx, p.ID, "model", []byte(`{"name":"Invoice","status":"new","fields":[{"name":"total","type":"decimal"}]}`), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutPlanPart(ctx, p.ID, "model", []byte(`{"name":"Invoice","colour":"red"}`), 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a field the shape does not have is refused: %v", err)
	}
	if _, err := s.PutPlanPart(ctx, p.ID, "claim", []byte(`{"text":"x","holds":"yes"}`), 999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("replacing a part that is not there: %v", err)
	}
	d = design()
	if d.Model[0].Name != "Customer" || d.Model[0].Note != "the payer" || len(d.Model[1].Fields) != 1 || d.Repos[0].Effect != "breaks" || len(d.Behaviour) != 1 || d.Claims[0].Holds != "some" {
		t.Fatalf("design: %+v", d)
	}
	if err := s.RemovePlanPart(ctx, p.ID, "model", "Customer"); err != nil {
		t.Fatal(err)
	}
	if d = design(); len(d.Model) != 1 || d.Count() != 5 {
		t.Fatalf("after removing an entity: %+v", d)
	}
	v, err := s.PlanView(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	text := v.Text()
	for _, want := range []string{"Data model (iwork plan model ...):", "Invoice  (new)", "+ total  decimal", "1. rent-api: Charge the card  [changed]", "behind a flag", "today: by transfer", "web  breaks: reads the invoice", "holds some: Invoices have no state today  (plan analyzer)"} {
		if !strings.Contains(text, want) {
			t.Errorf("show lacks %q:\n%s", want, text)
		}
	}
	if _, err := s.EditPlan(ctx, p.ID, PlanEdit{State: ptr("dropped")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddPlanPart(ctx, p.ID, "behaviour", PartEdit{After: ptr("x")}); !errors.Is(err, ErrConflict) {
		t.Fatalf("a dropped plan takes no parts: %v", err)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestPlanTextParts(t *testing.T) {
	for _, c := range []struct{ in, ask, rec string }{
		{"Stripe or Adyen? Recommend: Stripe, we have a contract", "Stripe or Adyen?", "Stripe, we have a contract"},
		{"Keep the old column (lead recommends: drop it)", "Keep the old column", "drop it"},
		{"Recommendation: none here", "Recommendation: none here", ""},
		{"Which one?", "Which one?", ""},
		{"Use the recommended-practice layout?", "Use the recommended-practice layout?", ""},
		{"Keep it - recommends - drop it", "Keep it", "drop it"},
	} {
		if ask, rec := splitRecommendation(c.in); ask != c.ask || rec != c.rec {
			t.Errorf("%q: %q / %q", c.in, ask, rec)
		}
	}
	heads, shown := sectionOutline("# Why\n\nMoney.\n\n## Outcome\n\nPaid.\n\n```\n## not a heading\n```\n### Non-goals\n")
	if strings.Join(heads, "|") != "Outcome|Non-goals" || strings.HasPrefix(shown, "# Why") {
		t.Errorf("outline %q, shown %q", heads, shown)
	}
	if got := firstParagraph("## The problem\nTenants pay by card.\n\nMore."); got != "Tenants pay by card." {
		t.Errorf("a heading glued to its paragraph: %q", got)
	}
	if got := firstParagraph("# Why\n\nTenants **pay** by card.\n\nMore."); got != "Tenants pay by card." {
		t.Errorf("outcome: %q", got)
	}
	if got := firstSentence("Cards first. Transfers stay for old tenants."); got != "Cards first." {
		t.Errorf("first sentence: %q", got)
	}
}

func TestThePlanPageShowsWhatNeedsTheOperatorAndDrawsItsDesignLikeAReview(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	proj, _ := s.CreateProject(ctx, "billing", "")
	post := func(path string, form url.Values, want int) string {
		t.Helper()
		code, body := c.do("POST", path, form, nil)
		if code != want {
			t.Fatalf("POST %s: %d %s", path, code, body)
		}
		return strings.TrimSpace(body)
	}
	post("/api/plans", url.Values{"project": {"billing"}, "title": {"Paid plans"}}, 201)
	post("/api/plans/p1", url.Values{"summary": {"Tenants pay by card, and finance sees it the same day."}}, 200)
	post("/api/plans/p1/parts/model/Invoice/fields", url.Values{"field": {"state"}, "type": {"text"}, "choices": {"draft|paid"}, "repo": {"rent-api"}}, 200)
	post("/api/plans/p1/parts/model/Invoice/fields", url.Values{"field": {"customer"}, "references": {"Customer"}, "type": {"link"}}, 200)
	post("/api/plans/p1/parts/model/Customer/fields", url.Values{"field": {"card"}, "status": {"changed"}, "change": {"added"}, "detail": {"the saved card"}}, 200)
	post("/api/plans/p1/parts/flow/Pay%20an%20invoice/steps", url.Values{"title": {"Tenant pays"}, "repo": {"web"}, "gate": {"flag"}}, 200)
	post("/api/plans/p1/parts/flow/Pay%20an%20invoice/steps", url.Values{"title": {"Charge the card"}, "status": {"changed"}}, 200)
	post("/api/plans/p1/parts/behaviour", url.Values{"before": {"pays by transfer"}, "after": {"pays by card"}, "note": {"cards settle at once"}}, 201)
	post("/api/plans/p1/parts/repo", url.Values{"repo": {"finance-frontend"}, "effect": {"works"}, "text": {"reads the invoice state"}}, 201)
	claim := post("/api/plans/p1/parts/claim", url.Values{"text": {"Invoices have no state today"}, "holds": {"some"}, "actual": {"old ones do"}, "source": {"plan analyzer"}}, 201)
	post("/api/plans/p1/parts/claim/"+claim, url.Values{"actual": {"invoices before 2024 do"}}, 200)
	post("/api/plans/p1/parts/claim", url.Values{"text": {"x"}, "holds": {"maybe"}}, 400)
	post("/api/plans/p1/parts/widget", url.Values{"text": {"x"}}, 400)
	if code, body := c.doBody("PUT", "/api/plans/p1/parts/flow", `{"name":"Refund","steps":[{"title":"Finance refunds","status":"new","gate":"none"}]}`, nil); code != 200 {
		t.Fatalf("put a flow: %d %s", code, body)
	}
	if code, body := c.do("DELETE", "/api/plans/p1/parts/flow/Refund", nil, nil); code != 200 {
		t.Fatalf("remove a flow by name: %d %s", code, body)
	}

	story := post("/api/plans/p1/stories", url.Values{"actor": {"Tenant"}, "title": {"pays by card"}, "change": {"new"}, "today": {"by transfer"}}, 201)
	post("/api/plans/p1/criteria", url.Values{"story": {story}, "text": {"Given a card, when paying, then it is charged"}}, 201)
	one := post("/api/plans/p1/steps", url.Values{"title": {"schema"}, "brief": {"Add the tables."}, "dod": {"migrated"}, "repos": {"rent-api"}, "size": {"small"}}, 201)
	two := post("/api/plans/p1/steps", url.Values{"title": {"card form"}, "brief": {"Add the form."}, "dod": {"a card can be saved"}, "agent_type": {""}}, 201)
	q, err := s.CreateTodo(ctx, Scope{ProjectID: proj.ID, PlanID: 1}, NewTodo{Text: "Stripe or Adyen? Recommend: Stripe, we have a contract", Kind: "decide"})
	if err != nil {
		t.Fatal(err)
	}
	post("/api/plans/p1/links", url.Values{"from": {"step:" + two}, "relation": {"depends_on"}, "to": {"step:" + one}}, 200)
	post("/api/plans/p1/links", url.Values{"from": {"step:" + two}, "relation": {"depends_on"}, "to": {"todo:" + q.Handle}}, 200)
	post("/api/log", url.Values{"project": {"billing"}, "plan": {"p1"}, "kind": {"decision"}, "text": {"Cards first. Transfers stay for the tenants who have them."}}, 201)
	if code, body := c.doBody("PUT", "/api/plans/p1/sections/why?project=billing", "# Why\n\nMoney.\n\n## Outcome\n\nPaid on time.\n", nil); code != 200 {
		t.Fatalf("section: %d %s", code, body)
	}

	_, js := c.do("GET", "/api/plans/p1?format=json", nil, nil)
	var got struct{ Plan PlanView }
	if err := json.Unmarshal([]byte(js), &got); err != nil {
		t.Fatal(err)
	}
	if d := got.Plan.Design; got.Plan.Summary == "" || len(d.Model) != 2 || len(d.Flows) != 1 || len(d.Flows[0].Steps) != 2 || d.Claims[0].Actual != "invoices before 2024 do" || d.Model[0].Fields[0].Choices[1] != "paid" {
		t.Fatalf("json: %s", js)
	}

	code, page := c.do("GET", "/plans/1", nil, nil)
	if code != 200 {
		t.Fatalf("page: %d", code)
	}
	for _, want := range []string{
		// at a glance
		"Tenants pay by card, and finance sees it the same day.", "<b>1</b> story", "<b>1</b> criterion", "<b>2</b> steps", "<b>1</b> open question",
		`<span class="cr-chip t-warn">not ready</span>`, "blocks step " + two,
		// needs your decision, with the lead's recommendation apart
		`id="q-` + itoa(q.ID) + `"`, "Stripe or Adyen?</p>", "The lead recommends</span> Stripe, we have a contract", `action="/todos/` + itoa(q.ID) + `/done"`,
		// tabs
		`id="plan-tabs"`, `id="pane-overview"`, `id="pane-design"`, `id="pane-stories"`, `id="pane-steps"`, `id="pane-decisions"`, `id="pane-sections"`, `id="pane-consults"`,
		// steps as rows, their dependencies as chips
		`id="step-` + two + `"`, "after step " + one, "blocked by " + q.Handle,
		// the review's components, drawing plan data
		`class="cr-er"`, ">Invoice</text>", "draft | paid", "New table: Invoice", "Changes to an existing table: Customer", "the saved card",
		`<ol class="cr-flow">`, "Pay an invoice", "Tenant pays", "behind a flag",
		"After this change", "pays by card", "cards settle at once",
		"finance-frontend", "still works",
		"The plan says", "in some cases", "invoices before 2024 do", "plan analyzer",
		// stories compact, decisions one line, sections as an outline
		`id="story-` + story + `"`, "1 criterion", "Cards first.", `id="sec-why"`, `<span class="plan-outline">Outcome</span>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the plan page lacks %q", want)
		}
	}
	if strings.Contains(page, "<h1>Why</h1>") || strings.Contains(page, "Does a PR say so?") || strings.Contains(page, "Found in") {
		t.Errorf("the page repeats a section's title, or words only a review has")
	}
	if _, err := s.setTodoStatus(ctx, q, "done", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, page := c.do("GET", "/plans/1", nil, nil); strings.Contains(page, `id="q-`+itoa(q.ID)+`"`) || !strings.Contains(page, "after "+q.Handle) || strings.Contains(page, `href="#decide"`) {
		t.Errorf("a decided question leaves the box, the step waits on it no longer, and nothing links to an empty box")
	}
}

func TestPlanPartNamesAndLimits(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	proj, _ := s.CreateProject(ctx, "billing", "")
	p, _ := s.CreatePlan(ctx, Scope{ProjectID: proj.ID}, "Paid plans", "")
	year, err := s.SetPlanField(ctx, p.ID, "2024", "total", FieldEdit{Type: ptr("decimal")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetPlanField(ctx, p.ID, "Invoice  line", "year", FieldEdit{References: ptr("2024")}); err != nil {
		t.Fatal(err)
	}
	if again, err := s.SetPlanField(ctx, p.ID, "invoice line ", "qty", FieldEdit{}); err != nil || again == year {
		t.Fatalf("a name is matched as it is kept, spaces folded: %d %v", again, err)
	}
	if err := s.EditPlanPart(ctx, p.ID, "model", "2024", PartEdit{Name: ptr("Year")}); err != nil {
		t.Fatalf("an entity called 2024 is found by its name: %v", err)
	}
	if err := s.EditPlanPart(ctx, p.ID, "model", itoa(year), PartEdit{Note: ptr("by number, when no name matches")}); err != nil {
		t.Fatal(err)
	}
	d, _ := s.planDesign(ctx, p.ID)
	if len(d.Model) != 2 || d.Model[1].Name != "Invoice line" || len(d.Model[1].Fields) != 2 || d.Model[1].Fields[0].References != "Year" || d.Model[0].Note == "" {
		t.Fatalf("a rename follows into the references: %+v", d.Model)
	}
	long := strings.Repeat("x", 301)
	if _, err := s.AddPlanPart(ctx, p.ID, "behaviour", PartEdit{After: &long}); err == nil || !strings.Contains(err.Error(), "a behaviour's after is 301 characters long; at most 300") {
		t.Fatalf("too long is refused, not cut: %v", err)
	}
	for body, want := range map[string]string{
		`{"name":"Fee","fields":[{"name":"x","change":"added","found_in":"a.py"}]}`: "found_in",
		`{"name":"Fee"} {"name":"Other"}`:                                           "more after the JSON value",
	} {
		if _, err := s.PutPlanPart(ctx, p.ID, "model", []byte(body), 0); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", body, err)
		}
	}
}

func TestADependencyChipLinksWhereItCan(t *testing.T) {
	open := LinkEnd{Kind: "todo", ID: "4", Ref: "todo:t4", Label: "(t4) Ship it?", Open: true}
	if c := dependencyChip(open, "p 1", map[string]bool{"4": true}); c.Href != "#q-4" {
		t.Errorf("a question in the box: %s", c.Href)
	}
	if c := dependencyChip(open, "p 1", nil); c.Href != "/todos?project=p+1&q=Ship+it%3F" || c.Label != "blocked by t4" {
		t.Errorf("another todo: %+v", c)
	}
}

func TestPlanArtifactsAreCheckedAndFollowTheStoriesAndFlowsTheyShow(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	proj, _ := s.CreateProject(ctx, "billing", "")
	p, _ := s.CreatePlan(ctx, Scope{ProjectID: proj.ID}, "Paid plans", "")
	one, err := s.AddStory(ctx, p.ID, StoryEdit{Actor: ptr("Tenant"), Title: ptr("pays by card"), Change: ptr("new")})
	if err != nil {
		t.Fatal(err)
	}
	two, err := s.AddStory(ctx, p.ID, StoryEdit{Actor: ptr("Staff"), Title: ptr("sees payments"), Change: ptr("new")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetFlowStep(ctx, p.ID, "Pay an invoice", "Tenant pays", FlowStepEdit{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetFlowStep(ctx, p.ID, "Refund", "Staff refunds", FlowStepEdit{}); err != nil {
		t.Fatal(err)
	}
	add := func(e PartEdit) (int64, error) { return s.AddPlanPart(ctx, p.ID, "artifact", e) }
	for url, why := range map[string]string{
		"javascript:alert(1)":           "a script",
		"data:text/html,<b>x</b>":       "data",
		"ftp://claude.ai/a":             "another scheme",
		"//claude.ai/a":                 "no scheme",
		"claude.ai/a":                   "no scheme at all",
		"https://":                      "no host",
		"https://me:secret@claude.ai/a": "a password",
		"https://claude.ai/a b":         "a space",
		"https://claude.ai/" + strings.Repeat("a", maxArtifactURL): "too long",
	} {
		if _, err := add(PartEdit{Title: ptr("Mobile"), URL: ptr(url)}); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s (%s) must be refused: %v", url, why, err)
		}
	}
	if _, err := add(PartEdit{URL: ptr("https://claude.ai/a")}); err == nil || !strings.Contains(err.Error(), "needs a title") {
		t.Fatalf("a title is how it is named: %v", err)
	}
	if _, err := add(PartEdit{Title: ptr("Mobile")}); err == nil || !strings.Contains(err.Error(), "needs its URL") {
		t.Fatalf("a link is the point: %v", err)
	}
	if _, err := add(PartEdit{Title: ptr("Mobile"), URL: ptr("https://claude.ai/a"), Covers: &[]int64{two.ID + 40}}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "has no story") {
		t.Fatalf("a story that is not in the plan: %v", err)
	}
	if _, err := add(PartEdit{Title: ptr("Mobile"), URL: ptr("https://claude.ai/a"), Flows: &[]string{"Checkout"}}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "has no such flow") {
		t.Fatalf("a flow that is not in the plan: %v", err)
	}
	if _, err := add(PartEdit{Title: ptr("Mobile"), URL: ptr("https://claude.ai/a"), Name: ptr("x")}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an artifact is named by its title: %v", err)
	}
	if _, err := s.AddPlanPart(ctx, p.ID, "claim", PartEdit{Text: ptr("x"), Holds: ptr("yes"), URL: ptr("https://claude.ai/a")}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("another kind has no url: %v", err)
	}

	id, err := add(PartEdit{Title: ptr("Pay, mobile"), URL: ptr("https://claude.ai/artifacts/abc?v=1"), Note: ptr("the card form"),
		Covers: &[]int64{two.ID, one.ID, two.ID}, Flows: &[]string{" pay an  invoice ", "", "PAY AN INVOICE"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := add(PartEdit{Title: ptr("pay, MOBILE"), URL: ptr("https://claude.ai/a")}); !errors.Is(err, ErrConflict) {
		t.Fatalf("two designs of one title: %v", err)
	}
	d, _ := s.planDesign(ctx, p.ID)
	a := d.Artifacts[0]
	if len(d.Artifacts) != 1 || a.ID != id || fmt.Sprint(a.Covers) != fmt.Sprint([]int64{one.ID, two.ID}) || strings.Join(a.Flows, "|") != "Pay an invoice" || d.Count() != 3 {
		t.Fatalf("an artifact keeps its stories in order and its flows as written: %+v", d)
	}

	if _, err := s.PutPlanPart(ctx, p.ID, "artifact", []byte(`{"title":"Pay, mobile","url":"https://claude.ai/artifacts/abc?v=2","covers":[1],"flows":["refund"],"note":"v2"}`), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutPlanPart(ctx, p.ID, "artifact", []byte(`{"title":"Pay, mobile","url":"javascript:alert(1)"}`), 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("JSON gets no way round the scheme: %v", err)
	}
	if _, err := s.PutPlanPart(ctx, p.ID, "artifact", []byte(`{"title":"Pay, mobile","url":"https://claude.ai/a","colour":"red"}`), 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a field the shape does not have: %v", err)
	}
	if d, _ = s.planDesign(ctx, p.ID); len(d.Artifacts) != 1 || d.Artifacts[0].ID != id || d.Artifacts[0].URL != "https://claude.ai/artifacts/abc?v=2" || strings.Join(d.Artifacts[0].Flows, "|") != "Refund" {
		t.Fatalf("a put replaces the design of its title: %+v", d.Artifacts)
	}

	if err := s.EditPlanPart(ctx, p.ID, "artifact", "pay, mobile", PartEdit{Covers: &[]int64{one.ID, two.ID}, Flows: &[]string{"Pay an invoice", "Refund"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.EditPlanPart(ctx, p.ID, "flow", "Refund", PartEdit{Name: ptr("Refunds")}); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveStory(ctx, p.ID, one.ID); err != nil {
		t.Fatal(err)
	}
	if d, _ = s.planDesign(ctx, p.ID); fmt.Sprint(d.Artifacts[0].Covers) != fmt.Sprint([]int64{two.ID}) || strings.Join(d.Artifacts[0].Flows, "|") != "Pay an invoice|Refunds" {
		t.Fatalf("a renamed flow and a removed story are followed: %+v", d.Artifacts[0])
	}
	if err := s.RemovePlanPart(ctx, p.ID, "flow", "Pay an invoice"); err != nil {
		t.Fatal(err)
	}
	if d, _ = s.planDesign(ctx, p.ID); strings.Join(d.Artifacts[0].Flows, "|") != "Refunds" {
		t.Fatalf("a removed flow is taken out: %+v", d.Artifacts[0])
	}
	v, err := s.PlanView(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Designs, made as Claude artifacts", fmt.Sprintf("artifact %d  Pay, mobile  https://claude.ai/artifacts/abc?v=2", id), "shows: story 2; flow Refunds", "v2"} {
		if !strings.Contains(v.Text(), want) {
			t.Errorf("show lacks %q:\n%s", want, v.Text())
		}
	}
	if err := s.RemovePlanPart(ctx, p.ID, "artifact", "Pay, mobile"); err != nil {
		t.Fatal(err)
	}
	if d, _ = s.planDesign(ctx, p.ID); len(d.Artifacts) != 0 {
		t.Fatalf("removed by its title: %+v", d.Artifacts)
	}
}

func TestThePlanPageLinksItsDesignsFromWhatTheyShow(t *testing.T) {
	s, c := newTestServer(t, ServeConfig{})
	if _, err := s.CreateProject(context.Background(), "billing", ""); err != nil {
		t.Fatal(err)
	}
	post := func(path string, form url.Values, want int) string {
		t.Helper()
		code, body := c.do("POST", path, form, nil)
		if code != want {
			t.Fatalf("POST %s: %d %s", path, code, body)
		}
		return strings.TrimSpace(body)
	}
	post("/api/plans", url.Values{"project": {"billing"}, "title": {"Paid plans"}}, 201)
	_, page := c.do("GET", "/plans/1", nil, nil)
	if !strings.Contains(page, "iwork plan artifact add") || strings.Contains(page, `id="designs"`) {
		t.Errorf("an empty Design tab says how to add a design")
	}
	story := post("/api/plans/p1/stories", url.Values{"actor": {"Tenant"}, "title": {"pays by card"}, "change": {"new"}}, 201)
	post("/api/plans/p1/stories", url.Values{"actor": {"Staff"}, "title": {"sees payments"}, "change": {"new"}}, 201)
	flow := post("/api/plans/p1/parts/flow/Pay%20an%20invoice/steps", url.Values{"title": {"Tenant pays"}}, 200)
	post("/api/plans/p1/parts/artifact", url.Values{"title": {"Pay, mobile"}, "url": {"javascript:alert(1)"}}, 400)
	post("/api/plans/p1/parts/artifact", url.Values{"title": {"Pay, mobile"}, "url": {"https://claude.ai/artifacts/abc?v=1"}, "covers": {"9"}}, 400)
	post("/api/plans/p1/parts/artifact", url.Values{"title": {"Pay, mobile"}, "url": {"https://claude.ai/artifacts/abc?v=1"}, "covers": {"x"}}, 400)
	post("/api/plans/p1/parts/artifact", url.Values{"title": {"Pay, mobile"}, "url": {"https://claude.ai/artifacts/abc?v=1"}, "flow": {"Checkout"}}, 400)
	art := post("/api/plans/p1/parts/artifact", url.Values{"title": {"Pay, mobile"}, "url": {"https://claude.ai/artifacts/abc?v=1"}, "covers": {story}, "flow": {"pay an invoice"}, "note": {"the card form, with its error states"}}, 201)
	post("/api/plans/p1/parts/artifact/"+art, url.Values{"note": {"the card form and its errors"}, "covers": {story + ",2"}}, 200)

	_, js := c.do("GET", "/api/plans/p1?format=json", nil, nil)
	var got struct{ Plan PlanView }
	if err := json.Unmarshal([]byte(js), &got); err != nil {
		t.Fatal(err)
	}
	if a := got.Plan.Design.Artifacts; len(a) != 1 || a[0].Title != "Pay, mobile" || len(a[0].Covers) != 2 || a[0].Flows[0] != "Pay an invoice" || a[0].Note != "the card form and its errors" {
		t.Fatalf("json: %s", js)
	}

	_, page = c.do("GET", "/plans/1", nil, nil)
	link := `href="https://claude.ai/artifacts/abc?v=1" target="_blank" rel="noopener noreferrer"`
	for _, want := range []string{
		`id="designs"`, "<h2>Designs</h2>", `id="design-` + art + `"`, link + ">Pay, mobile</a>", "the card form and its errors",
		`href="#story-` + story + `"`, `href="#story-2"`, `href="#flow-` + flow + `"`, `<h3 id="flow-` + flow + `">Pay an invoice`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the plan page lacks %q", want)
		}
	}
	chip := `<a class="cr-chip t-area" ` + link
	if n := strings.Count(page, chip); n != 3 {
		t.Errorf("a design chip on each of two stories and one flow: %d", n)
	}
	if !strings.Contains(page, `id="tab-design"`) || !strings.Contains(page, `>Design <span class="count">2</span>`) {
		t.Errorf("the Design tab counts the artifact with the flow")
	}
	if strings.Contains(page, "No design yet") {
		t.Errorf("a design is a design")
	}
}

func TestAnArtifactWhoseStoryOrFlowWentIsShownWithoutThemAndStillEdited(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	proj, _ := s.CreateProject(ctx, "billing", "")
	p, _ := s.CreatePlan(ctx, Scope{ProjectID: proj.ID}, "Paid plans", "")
	one, _ := s.AddStory(ctx, p.ID, StoryEdit{Actor: ptr("Tenant"), Title: ptr("pays by card"), Change: ptr("new")})
	two, _ := s.AddStory(ctx, p.ID, StoryEdit{Actor: ptr("Staff"), Title: ptr("sees payments"), Change: ptr("new")})
	flow, err := s.SetFlowStep(ctx, p.ID, "Pay an invoice", "Tenant pays", FlowStepEdit{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetFlowStep(ctx, p.ID, "Refund", "Staff refunds", FlowStepEdit{}); err != nil {
		t.Fatal(err)
	}
	id, err := s.AddPlanPart(ctx, p.ID, "artifact", PartEdit{Title: ptr("Pay, mobile"), URL: ptr("https://claude.ai/artifacts/abc"),
		Covers: &[]int64{one.ID, two.ID}, Flows: &[]string{"Pay an invoice", "Refund"}})
	if err != nil {
		t.Fatal(err)
	}
	// What a server from before artifacts does: it knows nothing of them.
	if _, err := s.db.Exec("DELETE FROM plan_stories WHERE id = ?", one.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE plan_parts SET name = 'Pay', body = json_set(body, '$.name', 'Pay') WHERE id = ?", flow); err != nil {
		t.Fatal(err)
	}

	v, err := s.PlanView(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if a := v.Design.Artifacts[0]; fmt.Sprint(a.Covers) != fmt.Sprint([]int64{two.ID}) || strings.Join(a.Flows, "|") != "Refund" {
		t.Fatalf("what is gone is left out: %+v", a)
	}
	_, page := c.do("GET", "/plans/1", nil, nil)
	if strings.Contains(page, "#flow-0") || strings.Contains(page, `href="#story-`+itoa(one.ID)+`"`) || !strings.Contains(page, `href="#story-`+itoa(two.ID)+`"`) || !strings.Contains(page, ">Pay, mobile</a>") {
		t.Errorf("the page links only what is there")
	}

	if err := s.EditPlanPart(ctx, p.ID, "artifact", "Pay, mobile", PartEdit{Note: ptr("v2")}); err != nil {
		t.Fatalf("a note is edited whatever else is gone: %v", err)
	}
	var raw string
	if err := s.db.QueryRow("SELECT body FROM plan_parts WHERE id = ?", id).Scan(&raw); err != nil || strings.Contains(raw, "Pay an invoice") || strings.Contains(raw, "["+itoa(one.ID)+",") {
		t.Errorf("the save drops what is gone: %s %v", raw, err)
	}
	if err := s.EditPlanPart(ctx, p.ID, "artifact", "Pay, mobile", PartEdit{Covers: &[]int64{one.ID}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a story set now must be there: %v", err)
	}
}
