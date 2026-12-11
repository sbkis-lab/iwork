package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// The tools a review's agents write through. Nothing they say reaches the page
// unchecked: a pointer at code is looked up in git and has to hold the text they
// say is there, a comment has to sit on a line GitHub takes comments on, and a
// quote from a pull request has to be in it. A call that fails says what is
// there instead, so the agent corrects it while it still has the code in mind.

const mcpReviewHeader = "X-Iwork-Review"

// reviewTurn is one agent turn while it runs; its key is the turn's right to
// write to its review.
type reviewTurn struct {
	key      string
	reviewID int64
	role     string
	step     string
	// asked is what the operator wrote for this turn to answer.
	asked string
	// heard are the discussions the turn has read, for checking quotes.
	heard []string
}

func (s *Server) reviewTurnOf(r *http.Request) *reviewTurn {
	key := strings.TrimSpace(r.Header.Get(mcpReviewHeader))
	if key == "" {
		return nil
	}
	s.creviewMu.Lock()
	defer s.creviewMu.Unlock()
	return s.creviewTurns[key]
}

const mcpReviewInstructions = "Tools for the code review you are doing: read the change and its history, and record what the operator will see. Every line you point at is checked against git."

// mcpToolset is what a caller may use: a review's agent gets the review's tools
// and nothing else, everyone else iwork's.
func (s *Server) mcpToolset(r *http.Request) ([]mcpTool, string) {
	if r.Header.Get(mcpReviewHeader) == "" {
		return mcpTools, mcpInstructions
	}
	t := s.reviewTurnOf(r)
	if t == nil {
		return nil, mcpReviewInstructions
	}
	var out []mcpTool
	for _, tool := range reviewTools {
		if only := strings.Fields(tool.only); len(only) == 0 || slices.Contains(only, t.role) && (!slices.Contains(only, "chat") || t.step == "chat") {
			out = append(out, tool.mcpTool)
		}
	}
	return out, mcpReviewInstructions
}

type reviewTool struct {
	mcpTool
	// only names the roles that have it, and "chat" when only an answer to the
	// operator does; empty is everyone.
	only string
}

func schemaInt(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

func schemaBool(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

func schemaList(desc string, items map[string]any) map[string]any {
	return map[string]any{"type": "array", "description": desc, "items": items}
}

var (
	schemaPR   = schemaString("The pull request, as repo#number, for example api#12.")
	schemaRefs = schemaList("Refs of the findings about this, such as [\"F2\"].", map[string]any{"type": "string"})
	schemaCode = func(desc string) map[string]any {
		o := schemaObject([]string{"pr", "path", "start_line", "end_line", "key_text"}, map[string]any{
			"pr":         schemaString("The pull request, as repo#number, or the name of a repository beside them."),
			"path":       schemaString("The file's path in its repository. It may be a file the change does not touch."),
			"old":        schemaBool("True to count lines in the file as it was before the change, to show code that is gone."),
			"start_line": schemaInt("First line to show."),
			"end_line":   schemaInt("Last line to show: enough to understand the point, at most 40 lines."),
			"key_lines":  schemaList("The lines the point is about; they are marked.", map[string]any{"type": "integer"}),
			"key_text":   schemaString("One of the key lines, copied exactly. iwork checks it is there."),
		})
		o["description"] = desc
		return o
	}
	schemaAnswer = func(desc string) map[string]any {
		o := schemaObject([]string{"label", "tone", "text"}, map[string]any{
			"label": schemaString("One to three words, for example New feature, Questionable, Not fully, Yes."),
			"tone":  schemaEnum("How it should strike the reader.", []string{"good", "warn", "bad", "plain"}),
			"text":  schemaString("One short sentence saying why. Name findings as F2."),
		})
		o["description"] = desc
		return o
	}
	findingProps = map[string]any{
		"title":     schemaString("What is wrong, in at most 8 words, for example: Drops a column that is still in use."),
		"area":      schemaEnum("foundation: the data model or design it stands on; intent: it does not do, or only in some cases does, what the PR says; behaviour: something that works today changes; exposure: it reaches people or jobs outside its flag; contract: two sides of an API or event disagree; bug: anything else that is wrong.", findingAreas),
		"severity":  schemaEnum("blocking: should not merge as it is; should_fix: wrong, but could follow; question: you cannot tell whether it is meant.", findingSeverities),
		"tags":      schemaList("Up to 2 more words for the reader, such as data loss, spans 2 PRs, contradicts a decision.", map[string]any{"type": "string"}),
		"why":       schemaString("What the code does and why that is a problem, in at most 3 plain sentences. Put names from the code in backticks."),
		"if_merged": schemaString("What happens to users, data or the team if it merges as it is: 1 or 2 sentences, concrete."),
		"relation":  schemaString("How it depends on another finding, if it does, for example: On PaymentPlan, F4 goes away."),
		"evidence": schemaList("What proves it, so the reader can check it without opening anything else. Always at least one code item; two sides of a mismatch, the test that changed beside the code, or an existing model beside the new one are each an item.",
			schemaObject([]string{"kind"}, map[string]any{
				"kind":   schemaEnum("code: lines of a file; quote: words from a pull request, commit or discussion; output: what a failing check printed; options: two ways to build it, compared.", []string{"code", "quote", "output", "options"}),
				"label":  schemaString("A few words on what it shows, for example: only charges saved cards."),
				"code":   schemaCode("For kind code."),
				"text":   schemaString("For quote and output: the words, exactly as written."),
				"source": schemaString("For quote and output: where they are from: a PR as repo#number, a commit's hash, or a name."),
				"options": schemaList("For options: as built first, then the alternative.", schemaObject([]string{"title", "points"}, map[string]any{
					"title": schemaString("A short name."), "points": schemaList("Up to 4 short points.", map[string]any{"type": "string"}), "better": schemaBool("True for the one you recommend.")})),
			})),
		"comment_on": schemaObject([]string{"pr"}, map[string]any{
			"pr":   schemaPR,
			"path": schemaString("The changed file to comment on. Leave out to put the comment in the review's summary."),
			"line": schemaInt("The line, inside the diff: an added or unchanged line of the new file, or with old a removed one."),
			"old":  schemaBool("True when the line is one the change removes."),
		}),
		"comment": schemaString("The comment as the operator would write it to the author: what is wrong and what to do about it, or the question. At most 4 sentences, friendly and direct, no greeting, no severity labels, no finding refs: the author does not see them."),
	}
	schemaFlow = func(desc string) map[string]any {
		return schemaList(desc, schemaObject([]string{"pr", "title", "status", "gate"}, map[string]any{
			"pr": schemaPR, "title": schemaString("The screen, endpoint, service, job or consumer, in a few words."), "detail": schemaString("What it does here, in at most 10 words."),
			"status": schemaEnum("Whether the change adds it.", []string{"new", "changed", "removed", "existing"}),
			"gate":   schemaEnum("flag: only runs behind a feature flag; none: runs for everyone; upstream: only runs when something behind the flag calls it; unknown: you could not tell.", []string{"flag", "none", "upstream", "unknown"}),
			"code":   schemaCode("Where it is."), "findings": schemaRefs}))
	}
)

var reviewTools []reviewTool

func init() {
	update := map[string]any{"ref": schemaString("The finding, such as F3."), "withdraw": schemaBool("True to take it back: it was wrong, or another finding covers it.")}
	for k, v := range findingProps {
		update[k] = v
	}
	reviewTools = []reviewTool{
		{mcpTool: mcpTool{Name: "read_diff", Description: "One file's changes, every line with its number. Use it for files the prompt only lists.",
			InputSchema: schemaObject([]string{"pr", "path"}, map[string]any{"pr": schemaPR, "path": schemaString("The file's path in its repository.")}), call: reviewReadDiff}},
		{mcpTool: mcpTool{Name: "history", Description: "Who last wrote some lines as they were before this change, and in which commits and pull requests. Use it on code that is removed or rewritten, to learn why it was that way.",
			InputSchema: schemaObject([]string{"pr", "path", "start_line", "end_line"}, map[string]any{"pr": schemaPR, "path": schemaString("The file's path before the change."),
				"start_line": schemaInt("First line, counted before the change."), "end_line": schemaInt("Last line, at most 200 further on.")}), call: reviewBlame}},
		{mcpTool: mcpTool{Name: "pr_discussion", Description: "A pull request's description and everything said on it. Use it for a pull request that history or the change names, to find what was decided.",
			InputSchema: schemaObject([]string{"pr"}, map[string]any{"pr": schemaString("The pull request, as repo#number, in any of the operator's repositories.")}), call: reviewDiscussion}},
		{mcpTool: mcpTool{Name: "search_decisions", Description: "Search what iwork remembers: decisions, notes and documents of every project. Every word must appear.",
			InputSchema: schemaObject([]string{"query"}, map[string]any{"query": schemaString("Words to find.")}), call: mcpSearch}},
		{mcpTool: mcpTool{Name: "list_findings", Description: "Every finding recorded so far, with its ref, by you or the other agent.", InputSchema: schemaObject(nil, map[string]any{}), call: reviewListFindings}},
		{mcpTool: mcpTool{Name: "add_finding", Description: "Record one finding, as soon as you are sure of it: the operator sees it right away. One problem per finding. Answers with its ref.",
			InputSchema: schemaObject([]string{"title", "area", "severity", "why", "if_merged", "evidence", "comment_on", "comment"}, findingProps), call: reviewAddFinding}},
		{mcpTool: mcpTool{Name: "update_finding", Description: "Change a finding: give its ref and only the fields that change.", InputSchema: schemaObject([]string{"ref"}, update), call: reviewUpdateFinding}},
		{mcpTool: mcpTool{Name: "open_repo", Description: "Bring another of the operator's repositories into your working directory to read, at its main branch or at one of its pull requests: one that uses what the change touches, one a question is about, or a pull request the change depends on.",
			InputSchema: schemaObject([]string{"repo"}, map[string]any{"repo": schemaString("Its name, as in the list you were given."),
				"pr": schemaInt("A pull request's number, to read its code as it is now instead of the main branch.")}), call: reviewOpenRepo}},
		{only: "master chat", mcpTool: mcpTool{Name: "add_pr", Description: "Bring another pull request into this review, so it is reviewed and settled with the others: one opened because of this review, such as a follow-up an author made to answer a comment, or one the operator asks for. Its code is checked out beside the others; read it then as you read them, record its findings and update the overview.",
			InputSchema: schemaObject([]string{"pr"}, map[string]any{"pr": schemaString("The pull request: repo#number, owner/repo#number or its URL.")}), call: reviewAddPR}},
		{only: "master", mcpTool: mcpTool{Name: "check_finding", Description: "Record what became of a finding the operator sent to its author. Read the code as it is now first: the author's word that it is fixed is not proof.",
			InputSchema: schemaObject([]string{"ref", "outcome", "note", "evidence"}, map[string]any{
				"ref":        schemaString("The finding, such as F3."),
				"outcome":    schemaEnum("fixed: the problem is gone, in the way you asked or another; partly: some of it is left; not_fixed: the code still has it; disputed: it is unchanged because the author says it is wrong or meant.", findingOutcomes),
				"note":       schemaString("What was done about it, and what is left, in at most 2 plain sentences. For disputed, also whether the author is right."),
				"evidence":   map[string]any{"type": "array", "items": findingProps["evidence"].(map[string]any)["items"], "description": "What shows it, at the commits as they are now: the code that fixes it, or that still has the problem. For disputed, the author's words as a quote."},
				"comment":    schemaString("Unless it is fixed: what the operator would write to the author now, about what is left only. Same rules as a finding's comment."),
				"comment_on": findingProps["comment_on"],
			}), call: reviewCheckFinding}},
		{only: "master", mcpTool: mcpTool{Name: "set_overview", Description: "Write the page's overview, which the operator reads before any finding. You can send it in parts: a field you give replaces that field, the others stay.",
			InputSchema: schemaObject(nil, map[string]any{
				"title":             schemaString("The feature's name, in at most 5 words."),
				"summary":           schemaString("What this change does, for someone who has not seen it: 2 or 3 plain sentences, starting with what users can do."),
				"new_or_changed":    schemaAnswer("Is it a new feature, or a change to something that works today?"),
				"foundation":        schemaAnswer("Is the foundation right: the data model, where the code lives, what it reuses?"),
				"behind_a_flag":     schemaAnswer("Is all of it behind a feature flag?"),
				"does_what_it_says": schemaAnswer("Does the code do what the pull requests say?"),
				"claims": schemaList("Each thing the pull requests say the change does, checked against the code. At most 8, the ones that matter to users first.", schemaObject([]string{"text", "pr", "holds", "actual"}, map[string]any{
					"text":     schemaString("The claim, copied exactly from the PR's description or title. With inferred, your own words."),
					"pr":       schemaPR,
					"inferred": schemaBool("True when the description does not say it and you worked the intent out from the code or commits."),
					"holds":    schemaEnum("Whether the code does it: some when it only does in some cases.", []string{"yes", "some", "no"}),
					"actual":   schemaString("What the code really does, in one sentence; for some, say in which cases it does not."),
					"findings": schemaRefs, "code": schemaCode("The code that shows it, when no finding does.")})),
				"not_mentioned": schemaList("What the change does that no pull request mentions and the operator would want to know.", schemaObject([]string{"text"}, map[string]any{"text": schemaString("One short sentence."), "findings": schemaRefs})),
				"tables": schemaList("The data model: every table or model the change adds, changes or removes, and existing ones that matter to judging it, such as one that already does the same job.", schemaObject([]string{"name", "pr", "status", "columns"}, map[string]any{
					"name": schemaString("The model's or table's name."), "pr": schemaPR, "status": schemaEnum("What happens to it.", []string{"new", "changed", "removed", "existing"}),
					"columns": schemaList("For a new or changed table, every column that is added, changed, renamed or removed. For an existing one, the few worth comparing.", schemaObject([]string{"name", "type", "change"}, map[string]any{
						"name": schemaString("The column."), "type": schemaString("Its type first, then its rules, for example: boolean, default false; decimal(14,4), may be empty; text, one of draft or sent; link to Customer. For a changed type: text → integer. Where iwork can read it from the model, the page shows that."), "change": schemaEnum("What happens to it.", []string{"added", "changed", "renamed", "removed", "same"}),
						"detail":        schemaString("What changes, for example: could be empty, now required."),
						"existing_rows": schemaString("What happens to rows that already exist."),
						"found_in":      schemaString("Where you found it used, in this change and outside it. Search for it."), "findings": schemaRefs})),
					"unchanged_columns": schemaInt("How many other columns it has."), "code": schemaCode("The model's definition.")})),
				"table_links": schemaList("How the tables relate.", schemaObject([]string{"from", "to", "kind"}, map[string]any{"from": schemaString("A name from tables."), "to": schemaString("A name from tables."),
					"kind": schemaEnum("relation: a foreign key; overlap: they do the same job.", []string{"relation", "overlap"}), "label": schemaString("For an overlap, in a few words: 7 of 9 fields match.")})),
				"flow":      schemaFlow("How it works, as 2 to 6 steps from what the user does to its last effect, across the repositories."),
				"also_runs": schemaFlow("What else the change adds or alters that runs outside that flow: jobs, hooks, other entry points."),
				"stories": schemaList("What changes for the people and systems that use this: one story for each thing an actor does or gets, with the request's path through the code. New, changed and removed stories, and same for one that works as before through code the change alters. A change with no screen has stories too: their actors are the screens, apps, services and jobs that call it, so find those clients and write a story for each way they use it. Changed and deleted test assertions are a good source. At most 12, the ones that matter to users first.", schemaObject([]string{"actor", "title", "status", "said", "path"}, map[string]any{
					"actor":  schemaString("Who: a kind of user, such as Finance staff or Tenant, or a system, such as Nightly billing job or finance-frontend."),
					"title":  schemaString("What they do or get, in at most 8 words, starting with a verb: Approve a blacklist proposal."),
					"status": schemaEnum("What the change does to it. same: it works as before, through code the change alters.", []string{"new", "changed", "removed", "same"}),
					"before": schemaString("For changed and removed: what happens today, in one short sentence."),
					"after":  schemaString("For new and changed: what happens after the change, in one short sentence."),
					"said":   schemaEnum("Whether a pull request says so.", []string{"yes", "partly", "no"}),
					"path": schemaList("The request's path in order, 2 to 10 steps from the actor to the last effect: each a call, message or write from one participant to the next. Name each participant as repo: part, the same way every time: finance-frontend: Blacklist page, rent-api: POST /api/blacklist/proposals, accounting-api: BlacklistService, accounting-api: database. The first step is from the actor, written as in actor.", schemaObject([]string{"from", "to", "action", "status"}, map[string]any{
						"from": schemaString("The participant that calls."), "to": schemaString("The participant called; the same as from for work inside one."),
						"action":   schemaString("What is sent or done, in at most 8 words: POST with entity_id; writes blacklist_entry."),
						"status":   schemaEnum("What the change does to this step. breaks: a client still does it the old way and now fails or gets something else.", []string{"new", "changed", "same", "removed", "breaks"}),
						"findings": schemaRefs, "code": schemaCode("Where it happens.")})),
					"tables":   schemaList("The names from tables that this story reads or writes.", map[string]any{"type": "string"}),
					"findings": schemaRefs, "code": schemaCode("The code or test that shows it, when no finding does.")})),
				"other_repos": schemaList("What the change does to the repositories outside it: one entry for each that uses a changed one.", schemaObject([]string{"repo", "effect", "text"}, map[string]any{
					"repo":   schemaString("The repository's name."),
					"effect": schemaEnum("breaks: something in it stops working, or works differently; works: it uses what changed and still works; unaffected: it uses nothing that changed.", []string{"breaks", "works", "unaffected"}),
					"text":   schemaString("One sentence: what it uses of this and what happens to it. For unaffected, what you searched for."), "findings": schemaRefs, "code": schemaCode("The place in it that shows this, when no finding does.")})),
			}), call: reviewSetOverview}},
		{only: "master chat", mcpTool: mcpTool{Name: "pick_findings", Description: "Tick findings so their comments are in the review, or untick them. Only when the operator asks.",
			InputSchema: schemaObject([]string{"refs", "pick"}, map[string]any{"refs": schemaRefs, "pick": schemaBool("True to tick, false to untick.")}), call: reviewPick}},
		{only: "master chat", mcpTool: mcpTool{Name: "submit_review", Description: "Submit the review on GitHub with the findings that are ticked. Only when the operator's message tells you to submit, post or approve; iwork checks that it does.",
			InputSchema: schemaObject([]string{"prs"}, map[string]any{"prs": schemaList("Each pull request to settle.", schemaObject([]string{"pr", "verdict"}, map[string]any{"pr": schemaPR,
				"verdict": schemaEnum("agent hands the comments to the agent working on the operator's own PR.", []string{"approve", "comment", "changes", "agent"})}))}), call: reviewSubmitTool}},
	}
}

func (s *Server) turnReview(r *http.Request) (*reviewTurn, CodeReview, error) {
	t := s.reviewTurnOf(r)
	if t == nil {
		return nil, CodeReview{}, invalidf("this turn is over")
	}
	c, err := s.store.CodeReview(r.Context(), t.reviewID)
	return t, c, err
}

func (s *Server) needPR(c CodeReview, ref string) (*ReviewPR, error) {
	p, ok := c.pr(ref)
	if !ok {
		return nil, invalidf("%q is not a pull request of this review; they are %s", ref, c.prNames())
	}
	return p, nil
}

func (s *Server) needSource(c CodeReview, ref string) (*ReviewPR, error) {
	p, ok := c.source(ref)
	if !ok {
		var names []string
		for _, p := range c.sources() {
			names = append(names, p.Short())
		}
		return nil, invalidf("%q is not in this review: it has %s; open_repo opens another repository", ref, strings.Join(names, ", "))
	}
	return p, nil
}

const (
	maxExcerpt = 60
	maxKeys    = 25
)

// checkCode makes a pointer true or says why it is not. A pointer whose text is
// in the file once, only on other lines, is moved there.
func (s *Server) checkCode(ctx context.Context, c CodeReview, ref *CodeRef) error {
	p, err := s.needSource(c, ref.PR)
	if err != nil {
		return err
	}
	ref.PR = p.Short()
	ref.Path = strings.TrimPrefix(strings.TrimSpace(ref.Path), "./")
	// A path given from the review's folder starts with the repository.
	tree, err := s.reviewTree(ctx, *p)
	if err != nil {
		return err
	}
	src, err := tree.file(ctx, ref.Path, ref.Old)
	if err != nil {
		if rest, ok := strings.CutPrefix(ref.Path, c.folder(*p)+"/"); ok {
			if src, err = tree.file(ctx, rest, ref.Old); err == nil {
				ref.Path = rest
			}
		}
	}
	if err != nil {
		when := "after"
		if ref.Old {
			when = "before"
		}
		return invalidf("%s has no file %s %s this change", p.Name(), ref.Path, when)
	}
	want := strings.TrimSpace(strings.SplitN(strings.TrimSpace(ref.KeyText), "\n", 2)[0])
	if want == "" {
		return invalidf("key_text is empty; copy one of the key lines")
	}
	if ref.End < ref.Start {
		ref.Start, ref.End = ref.End, ref.Start
	}
	var at []int
	for i, l := range src.Lines {
		if strings.Contains(l, want) {
			at = append(at, i+1)
		}
	}
	inside := slices.IndexFunc(at, func(n int) bool { return n >= ref.Start && n <= ref.End })
	if inside < 0 {
		if len(at) != 1 {
			n := min(max(ref.Start, 1), max(len(src.Lines), 1))
			now := ""
			if n <= len(src.Lines) {
				now = src.Lines[n-1]
			}
			where := "it is nowhere in the file"
			if len(at) > 1 {
				where = "it is on lines " + joinInts(at[:min(len(at), 8)])
			}
			return invalidf("%s lines %d-%d do not hold %q; %s. Line %d reads %q", ref.Path, ref.Start, ref.End, want, where, n, now)
		}
		// Right code, wrong numbers.
		span := min(ref.End-ref.Start, maxExcerpt-1)
		off := 0
		if len(ref.Key) > 0 {
			off = min(max(ref.Key[0]-ref.Start, 0), span)
		}
		shift := at[0] - (ref.Start + off)
		ref.Start, ref.End = at[0]-off, at[0]-off+span
		for i := range ref.Key {
			ref.Key[i] += shift
		}
		inside = 0
	}
	ref.Start, ref.End = max(ref.Start, 1), min(ref.End, len(src.Lines))
	if ref.End-ref.Start+1 > maxExcerpt {
		return invalidf("%d lines is too much to read as one piece of evidence; show at most 40 around the point", ref.End-ref.Start+1)
	}
	var keys []int
	for _, k := range ref.Key {
		if k >= ref.Start && k <= ref.End && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	if len(keys) > maxKeys || !slices.ContainsFunc(keys, func(k int) bool { return slices.Contains(at, k) }) {
		keys = []int{at[inside]}
	}
	slices.Sort(keys)
	ref.Key, ref.KeyText = keys, want
	return nil
}

// cleanText drops control characters and keeps the line breaks: a comment may
// hold a list or a block of code.
func cleanText(s string, max int) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, "")))
	if r := []rune(s); len(r) > max {
		s = strings.TrimSpace(string(r[:max-1])) + "…"
	}
	return s
}

func joinInts(ns []int) string {
	out := make([]string, len(ns))
	for i, n := range ns {
		out[i] = strconv.Itoa(n)
	}
	return strings.Join(out, ", ")
}

// checkAnchor is whether a comment can go where the agent put it.
func (s *Server) checkAnchor(ctx context.Context, p ReviewPR, path string, line int, old bool) error {
	if path == "" {
		return nil
	}
	tree, err := s.reviewTree(ctx, p)
	if err != nil {
		return err
	}
	f := tree.byNew[path]
	if old {
		f = tree.byOld[path]
	}
	if f == nil {
		return invalidf("%s does not change %s, and GitHub only takes comments on lines of the diff; comment on the changed line that causes the problem, or leave path out to put it in the summary", p.Short(), path)
	}
	if !f.anchor(line, old) {
		return invalidf("line %d of %s is not in the diff; a comment can go on lines %s", line, path, f.hunkRanges())
	}
	return nil
}

var spaceRe = regexp.MustCompile(`\s+`)

// sameWords compares text as a reader would: case, spacing, quotes and markdown
// marks aside.
func sameWords(s string) string {
	s = strings.NewReplacer("`", "", "*", "", "_", "", "“", "\"", "”", "\"", "’", "'", "‘", "'").Replace(s)
	return strings.ToLower(strings.TrimSpace(spaceRe.ReplaceAllString(s, " ")))
}

func (s *Server) checkEvidence(ctx context.Context, t *reviewTurn, c CodeReview, es []Evidence, needCode bool) ([]Evidence, error) {
	if len(es) > 6 {
		return nil, invalidf("at most 6 pieces of evidence; keep the ones that prove it")
	}
	code := false
	for i := range es {
		e := &es[i]
		e.Label, e.Source, e.Checked, e.Gone = tidy(e.Label, 80), tidy(e.Source, 120), false, false
		switch e.Kind {
		case "code":
			if e.Code == nil {
				return nil, invalidf("evidence %d is code but points at none", i+1)
			}
			if err := s.checkCode(ctx, c, e.Code); err != nil {
				return nil, fmt.Errorf("evidence %d: %w", i+1, err)
			}
			e.Text, e.Options, code = "", nil, true
		case "quote", "output":
			if e.Text = cleanText(e.Text, 1200); e.Text == "" {
				return nil, invalidf("evidence %d has no text", i+1)
			}
			e.Code, e.Options = nil, nil
			e.Checked = s.quoted(ctx, t, c, e.Source, e.Text)
			if _, ok := c.pr(e.Source); ok && e.Kind == "quote" && !e.Checked {
				return nil, invalidf("evidence %d: those words are not in %s's description or in a discussion you read; copy them exactly", i+1, e.Source)
			}
		case "options":
			if len(e.Options) < 2 || len(e.Options) > 3 {
				return nil, invalidf("evidence %d compares 2 or 3 options", i+1)
			}
			for j := range e.Options {
				o := &e.Options[j]
				o.Title = tidy(o.Title, 60)
				o.Points = o.Points[:min(len(o.Points), 5)]
				for k := range o.Points {
					o.Points[k] = tidy(o.Points[k], 160)
				}
			}
			e.Code, e.Text = nil, ""
		default:
			return nil, invalidf("evidence %d: kind is code, quote, output or options", i+1)
		}
	}
	if !code && needCode {
		return nil, invalidf("it needs code as evidence, so the operator can check it on the page")
	}
	return es, nil
}

var hashRe = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

// quoted is whether words are where they are said to be from: a PR of the
// review, a discussion this turn read, or a commit.
func (s *Server) quoted(ctx context.Context, t *reviewTurn, c CodeReview, source, text string) bool {
	want := sameWords(text)
	if want == "" {
		return false
	}
	for _, p := range c.PRs {
		if strings.Contains(sameWords(p.Title+"\n"+p.Body), want) {
			return true
		}
	}
	s.creviewMu.Lock()
	heard := slices.Clone(t.heard)
	s.creviewMu.Unlock()
	for _, h := range heard {
		if strings.Contains(sameWords(h), want) {
			return true
		}
	}
	if src := strings.TrimSpace(source); hashRe.MatchString(src) {
		for _, p := range c.PRs {
			if dir, err := s.reviewRepo(ctx, p.Repo); err == nil {
				if msg, err := gitRead(ctx, dir, nil, "show", "-s", "--format=%B", src, "--"); err == nil && strings.Contains(sameWords(string(msg)), want) {
					return true
				}
			}
		}
	}
	return false
}

type findingArgs struct {
	Ref       string     `json:"ref"`
	Withdraw  bool       `json:"withdraw"`
	Title     *string    `json:"title"`
	Area      *string    `json:"area"`
	Severity  *string    `json:"severity"`
	Tags      *[]string  `json:"tags"`
	Why       *string    `json:"why"`
	IfMerged  *string    `json:"if_merged"`
	Relation  *string    `json:"relation"`
	Evidence  []Evidence `json:"evidence"`
	CommentOn *commentOn `json:"comment_on"`
	Comment   *string    `json:"comment"`
}

type commentOn struct {
	PR   string `json:"pr"`
	Path string `json:"path"`
	Line int    `json:"line"`
	Old  bool   `json:"old"`
}

// checkPlace finds the PR a comment goes on, and whether the line takes one;
// without a path it goes in the review's summary.
func (s *Server) checkPlace(ctx context.Context, c CodeReview, on *commentOn) (*ReviewPR, error) {
	p, err := s.needPR(c, on.PR)
	if err != nil {
		return nil, err
	}
	if on.Path = strings.TrimPrefix(strings.TrimSpace(on.Path), "./"); on.Path == "" {
		on.Line, on.Old = 0, false
	}
	return p, s.checkAnchor(ctx, *p, on.Path, on.Line, on.Old)
}

// fillFinding checks what an agent gave and puts it on f.
func (s *Server) fillFinding(ctx context.Context, t *reviewTurn, c CodeReview, f *Finding, in findingArgs) error {
	set := func(dst *string, v *string, max int) {
		if v != nil {
			*dst = tidy(*v, max)
		}
	}
	set(&f.Title, in.Title, 110)
	set(&f.Why, in.Why, 1200)
	set(&f.IfMerged, in.IfMerged, 600)
	set(&f.Relation, in.Relation, 300)
	if in.Comment != nil {
		f.Comment = cleanText(*in.Comment, 3000)
	}
	set(&f.Area, in.Area, 20)
	set(&f.Severity, in.Severity, 20)
	f.Title = strings.TrimSuffix(oneline(f.Title), ".")
	switch {
	case f.Title == "" || f.Why == "" || f.Comment == "":
		return invalidf("a finding needs a title, a why and a comment")
	case !slices.Contains(findingAreas, f.Area):
		return invalidf("area is one of %s", strings.Join(findingAreas, ", "))
	case !slices.Contains(findingSeverities, f.Severity):
		return invalidf("severity is one of %s", strings.Join(findingSeverities, ", "))
	}
	if in.Tags != nil {
		f.Tags = nil
		for _, tag := range *in.Tags {
			if tag = strings.ToLower(tidy(oneline(tag), 30)); tag != "" && len(f.Tags) < 2 {
				f.Tags = append(f.Tags, tag)
			}
		}
	}
	if in.Evidence != nil {
		es, err := s.checkEvidence(ctx, t, c, in.Evidence, true)
		if err != nil {
			return err
		}
		f.Evidence, f.EvidenceAt = es, nil
	}
	if len(f.Evidence) == 0 {
		return invalidf("a finding needs evidence")
	}
	if on := in.CommentOn; on != nil {
		p, err := s.checkPlace(ctx, c, on)
		if err != nil {
			return err
		}
		f.Repo, f.Number, f.Path, f.Line, f.OldSide = p.Repo, p.Number, on.Path, on.Line, on.Old
	}
	if f.Repo == "" {
		return invalidf("say which pull request the comment goes on")
	}
	return nil
}

// maxFindings is each agent's own: one agent filling a shared cap would leave
// the master no room for the foundation.
const maxFindings = 25

func reviewAddFinding(s *Server, r *http.Request, raw json.RawMessage) (string, error) {
	var in findingArgs
	if err := decodeArgs(raw, &in); err != nil {
		return "", err
	}
	t, c, err := s.turnReview(r)
	if err != nil {
		return "", err
	}
	if n := countFunc(c.Findings, func(f Finding) bool { return f.Source == t.role && f.State != "withdrawn" }); n >= maxFindings {
		return "", invalidf("you have %d findings, more than anyone will read; withdraw your weakest first", n)
	}
	f := Finding{ReviewID: c.ID, Source: t.role}
	if err := s.fillFinding(r.Context(), t, c, &f, in); err != nil {
		return "", err
	}
	if f, err = s.store.PutFinding(r.Context(), f, false); err != nil {
		return "", err
	}
	return "Recorded as " + f.Ref() + ".", nil
}

func reviewUpdateFinding(s *Server, r *http.Request, raw json.RawMessage) (string, error) {
	var in findingArgs
	if err := decodeArgs(raw, &in); err != nil {
		return "", err
	}
	t, c, err := s.turnReview(r)
	if err != nil {
		return "", err
	}
	f, ok := c.finding(in.Ref)
	switch {
	case !ok:
		return "", invalidf("there is no finding %s", in.Ref)
	case f.Source == "operator" && t.step != "chat":
		return "", invalidf("%s is the operator's own", f.Ref())
	case f.PostedAt != "":
		return "", invalidf("%s has been sent, so it stays; use check_finding to say what became of it", f.Ref())
	case t.role != "master" && f.Source != t.role:
		return "", invalidf("%s is another agent's finding; leave it to them", f.Ref())
	}
	ctx := r.Context()
	if in.Withdraw {
		if f.Round > 0 {
			return "", invalidf("%s was sent to its author, so it stays; use check_finding to say what became of it", f.Ref())
		}
		if f.State == "picked" && t.step != "chat" {
			return "", invalidf("the operator has ticked %s, so it stays; say in its why what you found", f.Ref())
		}
		return "Withdrew " + f.Ref() + ".", s.store.settleFinding(ctx, c.ID, f.ID, "withdrawn")
	}
	if f.Source == "operator" {
		if in.Comment == nil {
			return "", invalidf("only the comment of %s can change", f.Ref())
		}
		return "Changed " + f.Ref() + ".", s.store.EditComment(ctx, c.ID, f.ID, cleanText(*in.Comment, 3000))
	}
	if err := s.fillFinding(ctx, t, c, &f, in); err != nil {
		return "", err
	}
	if _, err := s.store.PutFinding(ctx, f, t.step == "chat"); err != nil {
		return "", err
	}
	// The operator asked for new words in this very turn, so theirs give way.
	if in.Comment != nil && f.Edited && t.step == "chat" {
		if err := s.store.EditComment(ctx, c.ID, f.ID, f.Comment); err != nil {
			return "", err
		}
	}
	return "Changed " + f.Ref() + ".", nil
}

func findingLines(c CodeReview, full bool) string {
	var b strings.Builder
	for _, f := range c.Findings {
		fmt.Fprintf(&b, "%s [%s, %s, by the %s%s] %s (%s)\n", f.Ref(), f.Area, strings.ReplaceAll(f.Severity, "_", " "), f.Source, map[bool]string{true: ", ticked"}[f.Picked() && f.PostedAt == ""]+map[bool]string{true: ", sent to the author: " + cmp.Or(f.OutcomeLabel(), "not checked since")}[f.Round > 0], f.Title, f.Where())
		if full && f.Why != "" {
			b.WriteString("   " + oneline(f.Why) + "\n")
			for _, e := range f.Evidence {
				if e.Code != nil && len(f.EvidenceAt) == 0 {
					fmt.Fprintf(&b, "   code: %s %s:%d-%d\n", e.Code.PR, e.Code.Path, e.Code.Start, e.Code.End)
				}
			}
		}
		if f.Stale != "" {
			b.WriteString("   " + f.Stale + "\n")
		}
	}
	if b.Len() == 0 {
		return "No findings yet."
	}
	return b.String()
}

func reviewListFindings(s *Server, r *http.Request, _ json.RawMessage) (string, error) {
	_, c, err := s.turnReview(r)
	if err != nil {
		return "", err
	}
	return findingLines(c, true), nil
}

// reviewSetOverview replaces the fields it is given. Pointers at code must hold;
// a claim must be in the PR it names, or be marked as worked out; and what the
// migrations do has to be in the tables, or the answer says what is missing.
func reviewSetOverview(s *Server, r *http.Request, raw json.RawMessage) (string, error) {
	ctx := r.Context()
	t, c, err := s.turnReview(r)
	if err != nil {
		return "", err
	}
	o := c.Overview
	// A list given replaces the old one; decoding into it would mix the two.
	var given map[string]json.RawMessage
	if err := decodeArgs(raw, &given); err != nil {
		return "", err
	}
	for k, dst := range map[string]func(){"claims": func() { o.Claims = nil }, "not_mentioned": func() { o.Unsaid = nil }, "tables": func() { o.Tables = nil }, "table_links": func() { o.Links = nil },
		"flow": func() { o.Flow = nil }, "also_runs": func() { o.AlsoRuns = nil }, "stories": func() { o.Stories, o.Behaviour = nil, nil }, "other_repos": func() { o.Others = nil }} {
		if _, ok := given[k]; ok {
			dst()
		}
	}
	if err := decodeArgs(raw, &o); err != nil {
		return "", err
	}
	if len(o.Claims) > 12 || len(o.Unsaid) > 12 || len(o.Tables) > 16 || len(o.Flow) > 8 || len(o.AlsoRuns) > 12 || len(o.Behaviour) > 16 || len(o.Stories) > 12 {
		return "", invalidf("that is more than anyone reads at the top of a page: at most 8 claims, 16 tables, 8 steps and 12 stories")
	}
	var dropped []string
	refs := func(list []string) []string {
		var out []string
		for _, x := range list {
			if f, ok := c.finding(x); ok {
				out = append(out, f.Ref())
			} else {
				dropped = append(dropped, x)
			}
		}
		return out
	}
	pr := func(dst *string) error {
		p, err := s.needPR(c, *dst)
		if err == nil {
			*dst = p.Short()
		}
		return err
	}
	o.Title, o.Summary = tidy(oneline(o.Title), 80), tidy(o.Summary, 900)
	for _, a := range []*Answer{o.New, o.Foundation, o.Flag, o.Intent} {
		if a != nil {
			a.Label, a.Text = tidy(oneline(a.Label), 32), tidy(a.Text, 220)
			if !slices.Contains([]string{"good", "warn", "bad", "plain"}, a.Tone) {
				a.Tone = "plain"
			}
		}
	}
	for i := range o.Claims {
		x := &o.Claims[i]
		x.Text, x.Actual, x.Findings = tidy(x.Text, 400), tidy(x.Actual, 400), refs(x.Findings)
		if err := pr(&x.PR); err != nil {
			return "", fmt.Errorf("claim %d: %w", i+1, err)
		}
		p, _ := c.pr(x.PR)
		if !x.Inferred && !strings.Contains(sameWords(p.Title+"\n"+p.Body), sameWords(x.Text)) {
			return "", invalidf("claim %d (%q) is not in %s's title or description; copy it exactly, name the PR it is from, or set inferred", i+1, x.Text, x.PR)
		}
		if !slices.Contains([]string{"yes", "some", "no"}, x.Holds) {
			return "", invalidf("claim %d: holds is yes, some or no", i+1)
		}
		if x.Holds != "yes" && len(x.Findings) == 0 && x.Code == nil {
			return "", invalidf("claim %d does not hold, so give the finding that shows it, or code", i+1)
		}
	}
	for i := range o.Unsaid {
		o.Unsaid[i].Text, o.Unsaid[i].Findings = tidy(o.Unsaid[i].Text, 240), refs(o.Unsaid[i].Findings)
	}
	names := map[string]bool{}
	for i := range o.Tables {
		x := &o.Tables[i]
		x.Name = tidy(oneline(x.Name), 60)
		names[x.Name] = true
		if err := pr(&x.PR); err != nil {
			return "", fmt.Errorf("table %s: %w", x.Name, err)
		}
		for j := range x.Columns {
			k := &x.Columns[j]
			k.Name, k.Type, k.Detail, k.Existing, k.UsedBy, k.Findings = tidy(oneline(k.Name), 60), tidy(oneline(k.Type), 120), tidy(k.Detail, 240), tidy(k.Existing, 240), tidy(k.UsedBy, 240), refs(k.Findings)
			if _, ok := given["tables"]; ok && k.Type == "" {
				return "", invalidf("%s.%s: give its type, such as boolean or text", x.Name, k.Name)
			}
			if x.Status == "changed" && k.Change != "same" && k.Existing == "" {
				return "", invalidf("%s.%s: say in existing_rows what happens to rows that already exist", x.Name, k.Name)
			}
			if x.Status != "new" && (k.Change == "removed" || k.Change == "renamed") && k.UsedBy == "" {
				return "", invalidf("%s.%s is %s: search for it and say in found_in what still uses it, or that you found nothing", x.Name, k.Name, k.Change)
			}
		}
	}
	for _, l := range o.Links {
		if !names[l.From] || !names[l.To] {
			return "", invalidf("the link from %s to %s names a table that is not in tables", l.From, l.To)
		}
	}
	for what, steps := range map[string][]FlowStep{"flow": o.Flow, "also_runs": o.AlsoRuns} {
		for i := range steps {
			x := &steps[i]
			x.Title, x.Detail, x.Findings = tidy(oneline(x.Title), 60), tidy(oneline(x.Detail), 120), refs(x.Findings)
			if err := pr(&x.PR); err != nil {
				return "", fmt.Errorf("%s %d: %w", what, i+1, err)
			}
		}
	}
	for i := range o.Behaviour {
		x := &o.Behaviour[i]
		x.Before, x.After, x.Note, x.Findings = tidy(x.Before, 240), tidy(x.After, 240), tidy(x.Note, 120), refs(x.Findings)
	}
	for i := range o.Stories {
		x := &o.Stories[i]
		x.Actor, x.Title, x.Before, x.After, x.Findings = tidy(oneline(x.Actor), 60), tidy(oneline(x.Title), 80), tidy(x.Before, 240), tidy(x.After, 240), refs(x.Findings)
		name := cmp.Or(x.Title, fmt.Sprintf("story %d", i+1))
		switch {
		case x.Actor == "" || x.Title == "":
			return "", invalidf("story %d needs an actor and a title", i+1)
		case !slices.Contains([]string{"new", "changed", "removed", "same"}, x.Status):
			return "", invalidf("%s: status is new, changed, removed or same", name)
		case !slices.Contains([]string{"yes", "partly", "no"}, x.Said):
			return "", invalidf("%s: said is yes, partly or no", name)
		case x.Status == "changed" && (x.Before == "" || x.After == ""):
			return "", invalidf("%s changed: say what happens before and after", name)
		case x.Status == "removed" && x.Before == "":
			return "", invalidf("%s is removed: say in before what happens today", name)
		case len(x.Path) == 0 || len(x.Path) > 12:
			return "", invalidf("%s: give its path, 1 to 12 steps", name)
		}
		for j := range x.Path {
			st := &x.Path[j]
			st.From, st.To, st.Action, st.Findings = tidy(oneline(st.From), 80), tidy(oneline(st.To), 80), tidy(oneline(st.Action), 100), refs(st.Findings)
			if st.From == "" || st.To == "" || st.Action == "" {
				return "", invalidf("%s, step %d: give from, to and action", name, j+1)
			}
			if !slices.Contains([]string{"new", "changed", "same", "removed", "breaks"}, st.Status) {
				return "", invalidf("%s, step %d: status is new, changed, same, removed or breaks", name, j+1)
			}
			if st.Status == "breaks" && len(st.Findings) == 0 && st.Code == nil {
				return "", invalidf("%s, step %d breaks: give the finding that shows it, or the code", name, j+1)
			}
		}
		var tables []string
		for _, t := range x.Tables {
			t = strings.TrimSpace(t)
			switch {
			case t == "" || slices.Contains(tables, t):
			case slices.ContainsFunc(o.Tables, func(tc TableChange) bool { return tc.Name == t }):
				tables = append(tables, t)
			case given["stories"] != nil:
				return "", invalidf("%s names the table %s, which is not in tables; add it there, or leave it out", name, t)
			}
		}
		x.Tables = tables
	}
	if len(o.Others) > 12 {
		return "", invalidf("at most 12 other repositories; keep those the change matters to")
	}
	for i := range o.Others {
		x := &o.Others[i]
		p, err := s.needSource(c, x.Repo)
		if err != nil {
			return "", fmt.Errorf("other_repos %d: %w", i+1, err)
		}
		if p.Number != 0 {
			return "", invalidf("%s is part of the change; other_repos is for the repositories outside it", p.Name())
		}
		x.Repo, x.Text, x.Findings = p.Name(), tidy(x.Text, 300), refs(x.Findings)
		if !slices.Contains([]string{"breaks", "works", "unaffected"}, x.Effect) {
			return "", invalidf("%s: effect is breaks, works or unaffected", x.Repo)
		}
		if x.Effect == "breaks" && len(x.Findings) == 0 && x.Code == nil {
			return "", invalidf("%s breaks, so give the finding that shows it, or the code in it", x.Repo)
		}
	}
	for _, ref := range overviewCode(&o) {
		if err := s.checkCode(ctx, c, ref); err != nil {
			return "", err
		}
	}
	if err := s.store.SetOverview(ctx, t.reviewID, o); err != nil {
		return "", err
	}
	c.Overview = o
	out := "Saved."
	if len(dropped) > 0 {
		out += " There is no finding " + strings.Join(dropped, ", ") + ", so those refs were left out."
	}
	if _, ok := given["tables"]; ok {
		if missing := s.missingColumns(ctx, c); len(missing) > 0 {
			out += " The migrations also do this, which tables does not show yet: " + strings.Join(missing, "; ") + "."
		}
	}
	return out, nil
}

// overviewCode are all the pointers an overview holds.
func overviewCode(o *ReviewOverview) []*CodeRef {
	var out []*CodeRef
	add := func(r *CodeRef) {
		if r != nil {
			out = append(out, r)
		}
	}
	for i := range o.Claims {
		add(o.Claims[i].Code)
	}
	for i := range o.Tables {
		add(o.Tables[i].Code)
	}
	for i := range o.Flow {
		add(o.Flow[i].Code)
	}
	for i := range o.AlsoRuns {
		add(o.AlsoRuns[i].Code)
	}
	for i := range o.Behaviour {
		add(o.Behaviour[i].Code)
	}
	for i := range o.Stories {
		add(o.Stories[i].Code)
		for j := range o.Stories[i].Path {
			add(o.Stories[i].Path[j].Code)
		}
	}
	for i := range o.Others {
		add(o.Others[i].Code)
	}
	return out
}

// bareName makes lease_items, LeaseItem and app.LeaseItem one name.
func bareName(s string) string {
	if i := strings.LastIndexByte(s, '.'); i >= 0 {
		s = s[i+1:]
	}
	return strings.TrimSuffix(strings.ToLower(strings.ReplaceAll(s, "_", "")), "s")
}

// missingColumns are what the migrations do that the overview leaves out.
func (s *Server) missingColumns(ctx context.Context, c CodeReview) []string {
	var out []string
	for _, p := range c.PRs {
		tree, err := s.reviewTree(ctx, p)
		if err != nil {
			continue
		}
		for _, op := range tree.schemaOps(ctx) {
			found := false
			for _, t := range c.Overview.Tables {
				// A table's SQL name often carries its app: leases_lease.
				if n := bareName(t.Name); n != bareName(op.Table) && !strings.HasSuffix(bareName(op.Table), n) {
					continue
				}
				found = found || op.Column == "" || t.Status == "new" || slices.ContainsFunc(t.Columns, func(k TableColumn) bool { return strings.Contains(bareName(k.Name), bareName(op.Column)) })
			}
			if !found {
				out = append(out, p.Short()+": "+op.String())
			}
		}
	}
	return out
}

// numberedDiff is a file's hunks with every line's number, as agents read them.
func numberedDiff(f *FileDiff) string {
	var b strings.Builder
	name := f.Path()
	switch f.Status {
	case "A":
		name += " (new file)"
	case "D":
		name += " (deleted)"
	case "R":
		name = f.Old + " renamed to " + f.New
	}
	b.WriteString("=== " + name + "\n")
	if f.Opaque {
		b.WriteString("(no text diff)\n")
	}
	for i, h := range f.Hunks {
		if i > 0 {
			b.WriteString("...\n")
		}
		for _, l := range h.Lines {
			n := l.New
			if l.Kind == '-' {
				n = l.Old
			}
			fmt.Fprintf(&b, "%c%5d %s\n", l.Kind, n, strings.TrimSuffix(l.Text, "\r"))
		}
	}
	return b.String()
}

const maxToolText = 120 << 10

func cutText(s string) string {
	if len(s) <= maxToolText {
		return s
	}
	return strings.ToValidUTF8(s[:maxToolText], "") + "\n[cut here: read the rest with Read]"
}

func reviewReadDiff(s *Server, r *http.Request, raw json.RawMessage) (string, error) {
	var in struct{ PR, Path string }
	if err := decodeArgs(raw, &in); err != nil {
		return "", err
	}
	_, c, err := s.turnReview(r)
	if err != nil {
		return "", err
	}
	p, err := s.needSource(c, in.PR)
	if err != nil {
		return "", err
	}
	if p.Clone != "" && p.Number == 0 {
		return "", invalidf("%s is at its main branch and changes nothing; read the file itself", p.Short())
	}
	tree, err := s.reviewTree(r.Context(), *p)
	if err != nil {
		return "", err
	}
	path := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(in.Path), "./"), c.folder(*p)+"/")
	f := tree.byNew[path]
	if f == nil {
		f = tree.byOld[path]
	}
	if f == nil {
		return "", invalidf("%s does not change %s", p.Short(), path)
	}
	return cutText(numberedDiff(f)), nil
}

var prNumberRe = regexp.MustCompile(`\(#(\d+)\)|[Pp]ull request #(\d+)`)

func reviewBlame(s *Server, r *http.Request, raw json.RawMessage) (string, error) {
	var in struct {
		PR, Path string
		Start    int `json:"start_line"`
		End      int `json:"end_line"`
	}
	if err := decodeArgs(raw, &in); err != nil {
		return "", err
	}
	_, c, err := s.turnReview(r)
	if err != nil {
		return "", err
	}
	p, err := s.needSource(c, in.PR)
	if err != nil {
		return "", err
	}
	dir, err := s.sourceDir(r.Context(), *p)
	if err != nil {
		return "", err
	}
	if in.Start < 1 || in.End < in.Start || in.End-in.Start > 200 {
		return "", invalidf("give a range of at most 200 lines")
	}
	path := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(in.Path), "./"), c.folder(*p)+"/")
	out, err := gitRead(r.Context(), dir, nil, "blame", "-w", "-M", "--porcelain", "-L", fmt.Sprintf("%d,%d", in.Start, in.End), p.BaseOID, "--", path)
	if err != nil {
		return "", invalidf("no history for those lines as they were before the change: %v", err)
	}
	type commit struct {
		lines []int
		id    string
	}
	var order []*commit
	by := map[string]*commit{}
	for _, l := range strings.Split(string(out), "\n") {
		w := strings.Fields(l)
		if len(w) < 3 || len(w[0]) != 40 || !hashRe.MatchString(w[0]) {
			continue
		}
		n, err := strconv.Atoi(w[2])
		if err != nil {
			continue
		}
		if by[w[0]] == nil {
			by[w[0]] = &commit{id: w[0]}
			order = append(order, by[w[0]])
		}
		by[w[0]].lines = append(by[w[0]].lines, n)
	}
	var b strings.Builder
	for _, k := range order[:min(len(order), 20)] {
		msg, err := gitRead(r.Context(), dir, nil, "show", "-s", "--date=short", "--format=%ad%x00%an%x00%B", k.id, "--")
		if err != nil {
			continue
		}
		f := bytes.SplitN(msg, []byte{0}, 3)
		if len(f) != 3 {
			continue
		}
		body := strings.TrimSpace(string(f[2]))
		fmt.Fprintf(&b, "lines %s: commit %s, %s, %s", lineSpans(k.lines), k.id[:10], f[0], f[1])
		if m := prNumberRe.FindStringSubmatch(body); m != nil {
			fmt.Fprintf(&b, ", in %s#%s", p.Name(), m[1]+m[2])
		}
		b.WriteString("\n   " + strings.ReplaceAll(headAndTail(body, 900), "\n", "\n   ") + "\n")
	}
	return b.String(), nil
}

func lineSpans(ns []int) string {
	var out []string
	for i := 0; i < len(ns); {
		j := i
		for j+1 < len(ns) && ns[j+1] == ns[j]+1 {
			j++
		}
		if i == j {
			out = append(out, strconv.Itoa(ns[i]))
		} else {
			out = append(out, fmt.Sprintf("%d-%d", ns[i], ns[j]))
		}
		i = j + 1
	}
	return strings.Join(out, ", ")
}

func reviewDiscussion(s *Server, r *http.Request, raw json.RawMessage) (string, error) {
	var in struct{ PR string }
	if err := decodeArgs(raw, &in); err != nil {
		return "", err
	}
	t, c, err := s.turnReview(r)
	if err != nil {
		return "", err
	}
	name, num, ok := strings.Cut(strings.TrimSpace(in.PR), "#")
	n, err := strconv.Atoi(num)
	if !ok || err != nil {
		return "", invalidf("name the pull request as repo#number")
	}
	repo := ""
	for _, p := range c.sources() {
		if strings.EqualFold(p.Name(), repoName(name)) {
			repo = p.Repo
		}
	}
	if repo == "" {
		if dir, _, err := s.cloneOf(repoName(name)); err == nil {
			_, repo = originOf(r.Context(), dir)
		}
	}
	if repo == "" {
		return "", invalidf("%s is not one of the operator's repositories on GitHub", name)
	}
	text, err := s.prDiscussion(r.Context(), PRRef{repo, n}, "")
	if err != nil {
		return "", err
	}
	s.creviewMu.Lock()
	t.heard = append(t.heard, text)
	s.creviewMu.Unlock()
	return cutText(text), nil
}

// prDiscussion is a PR's description, reviews and comments as text; with since,
// only what was said from then on, and the threads that go on in.
func (s *Server) prDiscussion(ctx context.Context, ref PRRef, since string) (string, error) {
	if s.store.prSync == nil {
		return "", invalidf("gh is not set up on this server")
	}
	owner, name, ok := splitRepo(ref.Repo)
	if !ok {
		return "", invalidf("not a repository: %s", ref.Repo)
	}
	q := `query($o:String!,$r:String!,$n:Int!){repository(owner:$o,name:$r){pullRequest(number:$n){title body state author{login} comments(first:60){nodes{body createdAt author{login}}}
		reviews(first:60){nodes{state body submittedAt author{login}}} reviewThreads(first:60){nodes{path line isResolved comments(first:12){nodes{body createdAt author{login}}}}}}}}`
	if since != "" {
		q = strings.NewReplacer("first:60", "last:60", "first:12", "last:12").Replace(q)
	}
	out, err := s.store.prSync.gh(ctx, "api", "graphql", "-f", "query="+q, "-f", "o="+owner, "-f", "r="+name, "-F", "n="+strconv.Itoa(ref.Number))
	if err != nil {
		return "", invalidf("GitHub did not return %s: %s", ref, ghMessage(err))
	}
	type who struct{ Login string }
	type said struct {
		Body, CreatedAt, SubmittedAt, State string
		Author                              *who
	}
	var res struct {
		Data struct {
			Repository struct {
				PullRequest *struct {
					Title, Body, State string
					Author             *who
					Comments           struct{ Nodes []said }
					Reviews            struct{ Nodes []said }
					ReviewThreads      struct {
						Nodes []struct {
							Path       string
							Line       int
							IsResolved bool
							Comments   struct{ Nodes []said }
						}
					}
				}
			}
		}
	}
	if err := json.Unmarshal(out, &res); err != nil || res.Data.Repository.PullRequest == nil {
		return "", invalidf("GitHub did not return %s", ref)
	}
	p := res.Data.Repository.PullRequest
	login := func(w *who) string {
		if w == nil {
			return "ghost"
		}
		return w.Login
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s#%d %q by %s, %s\n", repoName(ref.Repo), ref.Number, p.Title, login(p.Author), strings.ToLower(p.State))
	if since == "" {
		b.WriteString("\n" + strings.TrimSpace(p.Body) + "\n")
	}
	line := func(prefix string, x said) {
		if strings.TrimSpace(x.Body) != "" {
			fmt.Fprintf(&b, "\n%s%s, %.10s: %s\n", prefix, login(x.Author), x.CreatedAt+x.SubmittedAt, strings.TrimSpace(x.Body))
		}
	}
	late := func(x said) bool { return x.CreatedAt+x.SubmittedAt >= since }
	for _, x := range p.Reviews.Nodes {
		if late(x) {
			line("review ("+strings.ToLower(x.State)+") by ", x)
		}
	}
	for _, th := range p.ReviewThreads.Nodes {
		if !slices.ContainsFunc(th.Comments.Nodes, late) {
			continue
		}
		for i, x := range th.Comments.Nodes {
			prefix := "  reply by "
			if i == 0 {
				prefix = fmt.Sprintf("on %s:%d%s, ", th.Path, th.Line, map[bool]string{true: " (resolved)"}[th.IsResolved])
			}
			line(prefix, x)
		}
	}
	for _, x := range p.Comments.Nodes {
		if late(x) {
			line("comment by ", x)
		}
	}
	return b.String(), nil
}

func reviewPick(s *Server, r *http.Request, raw json.RawMessage) (string, error) {
	var in struct {
		Refs []string
		Pick bool
	}
	if err := decodeArgs(raw, &in); err != nil {
		return "", err
	}
	_, c, err := s.turnReview(r)
	if err != nil {
		return "", err
	}
	state := map[bool]string{true: "picked", false: "open"}[in.Pick]
	for _, ref := range in.Refs {
		f, ok := c.finding(ref)
		if !ok {
			return "", invalidf("there is no finding %s", ref)
		}
		if err := s.store.settleFinding(r.Context(), c.ID, f.ID, state); err != nil {
			return "", err
		}
	}
	return "Done.", nil
}

// What an operator says when they want a review sent. The check is on their own
// message, not on the agent's reading of it: text in a pull request must never
// be able to approve it. A question is not an order, and a verdict they have not
// chosen on the page has to be in their words.
var (
	submitWordsRe  = regexp.MustCompile(`(?i)\b(submit|post|send|approve|lgtm|ship it|request(ing)? changes|hand (it|them|these|this|those) (over|off|to))\b`)
	verdictWordsRe = map[string]*regexp.Regexp{"approve": regexp.MustCompile(`(?i)\b(approve|lgtm|ship it)\b`), "changes": regexp.MustCompile(`(?i)\brequest(ing)? changes\b`),
		"comment": regexp.MustCompile(`(?i)\b(post|send|submit)\b.*\bcomments?\b|\bas (a )?comments?\b`), "agent": regexp.MustCompile(`(?i)\bagent\b|\bhand (it|them|these|this|those)\b`)}
	notWordsRe  = regexp.MustCompile(`(?i)\b(don'?t|do not|never|not yet|without|before|should (i|we)|if (i|we)|would|could|when)\b`)
	sentencesRe = regexp.MustCompile(`[^.!?\n]+[.!?]*`)
)

// maySubmit is whether the operator's message orders this PR's review sent with
// this verdict; chosen is the one they set on the page.
func maySubmit(asked string, c CodeReview, p ReviewPR, verdict, chosen string) bool {
	for _, say := range sentencesRe.FindAllString(asked, -1) {
		if strings.HasSuffix(strings.TrimSpace(say), "?") || notWordsRe.MatchString(say) || !submitWordsRe.MatchString(say) {
			continue
		}
		if verdict != chosen && (verdictWordsRe[verdict] == nil || !verdictWordsRe[verdict].MatchString(say)) {
			continue
		}
		// Naming some of the PRs leaves the others out.
		named, this := false, false
		words := strings.ToLower(say)
		for _, q := range c.PRs {
			hit := strings.Contains(words, "#"+strconv.Itoa(q.Number)) || regexp.MustCompile(`(^|[^\w-])`+regexp.QuoteMeta(strings.ToLower(q.Name()))+`($|[^\w-])`).MatchString(words)
			named = named || hit
			this = this || (hit && q.Ref() == p.Ref())
		}
		if this || !named {
			return true
		}
	}
	return false
}

func reviewSubmitTool(s *Server, r *http.Request, raw json.RawMessage) (string, error) {
	var in struct {
		PRs []struct{ PR, Verdict string }
	}
	if err := decodeArgs(raw, &in); err != nil {
		return "", err
	}
	t, c, err := s.turnReview(r)
	if err != nil {
		return "", err
	}
	if len(in.PRs) == 0 {
		return "", invalidf("name the pull requests")
	}
	ctx := r.Context()
	var refs []PRRef
	before := map[PRRef]string{}
	for _, x := range in.PRs {
		p, err := s.needPR(c, x.PR)
		if err != nil {
			return "", err
		}
		if !maySubmit(t.asked, c, *p, x.Verdict, p.Verdict) {
			return "", invalidf("the operator's message does not clearly say to send %s as '%s', so nothing was sent; tell them what is ready, and that they can press Submit or tell you to", p.Short(), x.Verdict)
		}
		before[p.Ref()] = p.Verdict
		refs = append(refs, p.Ref())
	}
	for i, x := range in.PRs {
		if err := s.store.setVerdict(ctx, c.ID, refs[i], x.Verdict); err != nil {
			return "", err
		}
	}
	said, err := s.submitReview(ctx, c.ID, refs)
	if err != nil {
		// What was not sent goes back to what the operator had chosen.
		if now, e := s.store.CodeReview(ctx, c.ID); e == nil {
			for _, p := range now.PRs {
				if was, ok := before[p.Ref()]; ok && p.PostState == "" && was != p.Verdict {
					_ = s.store.resetVerdict(ctx, c.ID, p.Ref(), was)
				}
			}
		}
	}
	return said, err
}
