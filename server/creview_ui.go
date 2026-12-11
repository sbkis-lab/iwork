package main

import (
	"cmp"
	"context"
	"fmt"
	"hash/fnv"
	"html/template"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

func (s *Server) codeReviewRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /review", s.uiCodeReviews)
	m.HandleFunc("POST /review", s.uiStartReview)
	m.HandleFunc("GET /review/{id}", s.uiCodeReview)
	m.HandleFunc("GET /review/{id}/live", s.uiReviewLive)
	m.HandleFunc("GET /review/{id}/file", s.uiReviewFile)
	m.HandleFunc("POST /review/{id}/finding/{fid}/{action}", s.operatorDoes(s.uiFinding))
	m.HandleFunc("POST /review/{id}/add-pr", s.operatorDoes(s.uiReviewAddPR))
	m.HandleFunc("POST /review/{id}/{action}", s.operatorDoes(s.uiReviewDo))
}

// operatorDoes keeps agents from deciding in the operator's name.
func (s *Server) operatorDoes(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if actor(Scope{SessionID: strings.TrimSpace(r.Header.Get("X-Iwork-Session"))}) == "agent" {
			http.Error(w, "Only the operator does this, from the panel.", http.StatusForbidden)
			return
		}
		h(w, r)
	}
}

// codeView is an excerpt as the page draws it.
type codeView struct {
	PR, Repo, Path, Label, Chip string
	Old, Commentable            bool
	Lines                       []CodeLine
	Err                         string
	ReviewID                    int64
	// Head is the commit shown, and OldPath the file's name before it, if that
	// was another: a comment says which code it was written on.
	Head, OldPath string
	// At is set when that commit is older than the review's.
	At string
}

// codeView draws a pointer. What cannot be read says so in its place: a page
// must never show other code than the one it names.
func (s *Server) codeView(ctx context.Context, c CodeReview, ref *CodeRef, label string) *codeView {
	if ref == nil {
		return nil
	}
	v := &codeView{PR: ref.PR, Path: ref.Path, Label: label, Old: ref.Old, ReviewID: c.ID}
	p, ok := c.source(ref.PR)
	if !ok {
		v.Err = "This code is not in the review."
		return v
	}
	v.Repo = p.place()
	tree, err := s.reviewTree(ctx, *p)
	if err != nil {
		v.Err = sentence(err.Error())
		return v
	}
	key := map[int]bool{}
	for _, k := range ref.Key {
		key[k] = true
	}
	if v.Lines, err = tree.excerpt(ctx, ref.Path, ref.Old, ref.Start, ref.End, key); err != nil {
		v.Err = sentence(err.Error())
		return v
	}
	f := tree.byNew[ref.Path]
	if ref.Old {
		f = tree.byOld[ref.Path]
	}
	switch {
	case f == nil:
		v.Chip = "not changed"
	case f.Status == "A":
		v.Chip = "new file"
	case f.Status == "D":
		v.Chip = "deleted"
	case ref.Old:
		v.Chip = "before"
	}
	v.Commentable = f != nil && p.Clone == "" && !ref.Old && c.State == "ready" && p.PostState != "posted" && !p.Past
	v.Head = p.HeadOID
	if p.Past {
		v.At = shortOID(p.HeadOID)
	}
	if f != nil && f.Old != f.New {
		v.OldPath = f.Old
	}
	return v
}

type evidenceView struct {
	Evidence
	View *codeView
	// Pair is set on the first of two excerpts narrow enough to sit side by side.
	Pair *evidenceView
}

type findingView struct {
	Finding
	Show     []evidenceView
	Own      bool
	Sent     bool
	Editable bool
	// New is a finding made after the review was sent.
	New bool
	// Now is what shows its outcome; Said and SaidAt what its author was told.
	Now          []evidenceView
	Said, SaidAt string
}

func (v findingView) OutcomeLabel() string {
	if v.Own && v.Outcome == "disputed" {
		return "its agent disagrees"
	}
	return v.Finding.OutcomeLabel()
}

// findingGroup is findings under a heading, which a review that was sent and
// checked again has.
type findingGroup struct {
	Label    string
	Findings []findingView
}

func groupFindings(fs []findingView) []findingGroup {
	checked := slices.ContainsFunc(fs, func(v findingView) bool { return v.Outcome != "" || v.New })
	if !checked {
		return []findingGroup{{Findings: fs}}
	}
	gs := []findingGroup{{Label: "Not settled"}, {Label: "New since you sent it"}, {Label: "Sent, not checked yet"}, {Label: "Not sent"}, {Label: "Fixed"}}
	for _, v := range fs {
		i := 3
		switch {
		case v.Outcome == "fixed":
			i = 4
		case v.Outcome != "":
			i = 0
		case v.Round > 0:
			i = 2
		case v.New:
			i = 1
		}
		gs[i].Findings = append(gs[i].Findings, v)
	}
	return slices.DeleteFunc(gs, func(g findingGroup) bool { return len(g.Findings) == 0 })
}

// lineWidth is an excerpt's widest line, counting a tab as four.
func (v *codeView) lineWidth() int {
	w := 0
	for _, l := range v.Lines {
		text := htmlTagRe.ReplaceAllString(string(l.HTML), "")
		w = max(w, len([]rune(text))+3*strings.Count(text, "\t"))
	}
	return w
}

var htmlTagRe = regexp.MustCompile(`<[^>]*>`)

func (s *Server) findingView(ctx context.Context, c CodeReview, f Finding) findingView {
	p, _ := c.pr(f.PR().String())
	v := findingView{Finding: f, Sent: f.PostedAt != ""}
	if p != nil {
		v.Own = p.Own
		v.Editable = f.PostedAt == "" && p.PostState != "posted" && p.PostState != "posting"
		v.New = p.isNew(f)
		if f.Round > 0 && f.Round <= len(p.Rounds) {
			r := p.Rounds[f.Round-1]
			v.SaidAt = r.SentAt
			for _, x := range r.Findings {
				if x.Ref == f.Ref() {
					v.Said = x.Comment
				}
			}
		}
	}
	was := c
	if len(f.EvidenceAt) > 0 {
		was = c.at(f.EvidenceAt)
	}
	v.Show = s.evidenceViews(ctx, was, f.Evidence, f)
	if f.Checked.When != "" {
		v.Now = s.evidenceViews(ctx, c.at(f.Checked.At), f.Checked.Evidence, Finding{})
	}
	return v
}

// evidenceViews draws evidence at c's commits, and the line an operator's own
// comment is on.
func (s *Server) evidenceViews(ctx context.Context, c CodeReview, es []Evidence, f Finding) []evidenceView {
	var all, out []evidenceView
	for _, e := range es {
		v := evidenceView{Evidence: e}
		if e.Gone && e.Code != nil {
			v.View = &codeView{PR: e.Code.PR, Path: e.Code.Path, Label: e.Label, Err: "A push since then changed this code."}
			if p, ok := c.source(e.Code.PR); ok {
				v.View.Repo = p.place()
			}
		} else {
			v.View = s.codeView(ctx, c, e.Code, e.Label)
		}
		all = append(all, v)
	}
	if f.Source == "operator" && f.Path != "" {
		all = append(all, evidenceView{Evidence: Evidence{Kind: "code"}, View: s.codeView(ctx, c, &CodeRef{PR: f.PR().String(), Path: f.Path, Old: f.OldSide, Start: max(f.Line-3, 1), End: f.Line + 3, Key: []int{f.Line}}, "")})
	}
	const narrow = 74
	for i := 0; i < len(all); i++ {
		e := all[i]
		if i+1 < len(all) && e.View != nil && all[i+1].View != nil && e.View.lineWidth() <= narrow && all[i+1].View.lineWidth() <= narrow {
			e.Pair = &all[i+1]
			i++
		}
		out = append(out, e)
	}
	return out
}

var (
	codeSpanRe = regexp.MustCompile("`[^`\n]+`")
	mdSplitRe  = regexp.MustCompile(`<[^>]+>|[^<]+`)
)

func linkFindings(escaped string) string {
	return regexp.MustCompile(`\b[FY]\d{1,2}\b`).ReplaceAllString(escaped, `<a class="cr-ref" href="#$0" data-go="$0">$0</a>`)
}

// reviewText is an agent's sentence: names in backticks as code, findings as links.
func reviewText(s string) template.HTML {
	var b strings.Builder
	at := 0
	for _, m := range codeSpanRe.FindAllStringIndex(s, -1) {
		b.WriteString(linkFindings(template.HTMLEscapeString(s[at:m[0]])))
		b.WriteString("<code>" + template.HTMLEscapeString(s[m[0]+1:m[1]-1]) + "</code>")
		at = m[1]
	}
	b.WriteString(linkFindings(template.HTMLEscapeString(s[at:])))
	return template.HTML(b.String())
}

// quoteText is words from a pull request: its code as code, its other markdown
// marks gone.
func quoteText(s string) template.HTML {
	return reviewText(strings.NewReplacer("**", "", "__", "").Replace(s))
}

// reviewMD is a message of the master's: markdown, with findings as links.
func reviewMD(s string) template.HTML {
	inCode := 0
	return template.HTML(mdSplitRe.ReplaceAllStringFunc(string(renderMarkdown(s)), func(part string) string {
		switch {
		case strings.HasPrefix(part, "<code"):
			inCode++
		case strings.HasPrefix(part, "<a "):
			inCode++
			return `<a target="_blank" rel="noopener noreferrer"` + strings.TrimPrefix(part, "<a")
		case strings.HasPrefix(part, "</code"), strings.HasPrefix(part, "</a"):
			inCode--
		case !strings.HasPrefix(part, "<") && inCode == 0:
			return linkFindings(part)
		}
		return part
	}))
}

type restFile struct {
	PR, Head, Path, Kind, Note string
	Lines                      int
	Finding                    string
}

// fileRow is a changed file in the list, whose diff is fetched when opened.
type fileRow struct {
	Review int64
	F      restFile
}

func (r fileRow) DomID() string {
	h := fnv.New32a()
	// With the commit in it, a diff fetched before an update is not kept after.
	_, _ = h.Write([]byte(r.F.PR + " " + r.F.Head + " " + r.F.Path))
	return fmt.Sprintf("crf-%x", h.Sum32())
}

func (r fileRow) URL() string {
	return fmt.Sprintf("/review/%d/file?%s", r.Review, url.Values{"pr": {r.F.PR}, "path": {r.F.Path}, "at": {shortOID(r.F.Head)}}.Encode())
}

type sizeBar struct {
	Label string
	Lines int
	Class string
}

type prView struct {
	ReviewPR
	Adds, Dels int
	Verdicts   []verdictView
	Picks      []Finding
	Event      string
	// Moved is set when the PR has commits the review has not read; Fresh when
	// iwork has counted them.
	Moved  bool
	Fresh  bool
	Counts []outcomeCount
	Now    string
	// PR is the pull request as GitHub last told iwork; zero when none has.
	PR PullRequest
}

// Warn says what already happened to the PR that the verdict being chosen
// should take into account; empty when nothing did, or the review is sent.
func (p prView) Warn() string {
	if p.PostState == "posted" || p.Own || p.PR.SyncedAt == "" || p.Verdict == "skip" || p.Verdict == "agent" {
		return ""
	}
	switch p.PR.State {
	case "merged":
		return "Already merged: comments now go on a merged PR."
	case "closed":
		return "Already closed: comments now go on a closed PR."
	}
	const late = ": it may merge before the author reads this."
	approved := p.PR.Review == "approved"
	switch {
	case p.PR.InQueue:
		where := "in the merge queue"
		if p.PR.QueuePosition > 0 {
			where += fmt.Sprintf(" (#%d)", p.PR.QueuePosition)
		}
		if approved {
			return "Approved and " + where + late
		}
		return "In " + strings.TrimPrefix(where, "in ") + late
	case p.PR.AutoMerge != "":
		if approved {
			return "Approved, and auto-merge is on" + late
		}
		return "Auto-merge is on" + late
	case approved:
		return "Already approved on GitHub: your verdict comes on top of that."
	}
	return ""
}

// NewsURL is GitHub's page of just the new commits; after a force-push it can
// only compare the two.
func (p prView) NewsURL() string {
	span := p.readAt() + ".." + p.Now
	if p.News.Rewritten {
		return "https://github.com/" + p.Repo + "/compare/" + span
	}
	return p.URL() + "/files/" + span
}

type outcomeCount struct {
	N           int
	Label, Tone string
}

// outcomes counts what became of the findings sent on a PR.
func outcomes(c CodeReview, p ReviewPR) []outcomeCount {
	var out []outcomeCount
	for _, o := range findingOutcomes {
		n := 0
		for _, f := range c.Findings {
			n += b2i(f.Round > 0 && f.PR() == p.Ref() && f.Outcome == o)
		}
		if n > 0 {
			f := Finding{Outcome: o}
			label := findingView{Finding: f, Own: p.Own}.OutcomeLabel()
			out = append(out, outcomeCount{n, label, f.OutcomeTone()})
		}
	}
	return out
}

// news is whether a PR moved on from what its review read, and whether iwork has
// counted by how much.
func (p ReviewPR) news(pr PullRequest) (moved, counted bool) {
	moved = pr.HeadOID != "" && p.readAt() != "" && pr.HeadOID != p.readAt() && pr.State == "open"
	return moved, moved && p.News.From == p.readAt() && p.News.Head == pr.HeadOID
}

type verdictView struct {
	Key, Label string
	On         bool
}

var verdictLabels = map[string]string{"approve": "Approve", "comment": "Comment", "changes": "Changes", "agent": "To agent", "skip": "Leave out"}

func (p prView) VerdictLabel() string {
	return map[string]string{"": "no verdict yet", "approve": "approve", "comment": "comment", "changes": "request changes", "agent": "hand to its agent", "skip": "left out"}[p.Verdict]
}

func (s *Server) reviewPage(ctx context.Context, c CodeReview) pageData {
	d := pageData{"Title": c.Title, "Review": c, "Here": "/review/" + strconv.FormatInt(c.ID, 10), "Live": true}
	var prs []prView
	var rest, folded []restFile
	kinds := map[string]int{}
	touched := map[string]string{}
	mark := func(ref *CodeRef, f string) {
		if ref != nil {
			k := strings.ToLower(ref.PR) + " " + ref.Path
			touched[k] = cmp.Or(touched[k], f)
		}
	}
	for _, f := range c.Findings {
		for _, e := range f.Evidence {
			mark(e.Code, f.Ref())
		}
	}
	clock := newPageClock()
	defer clock.report(d["Here"].(string))
	trees := make([]*reviewTree, len(c.PRs))
	var wg sync.WaitGroup
	for i, p := range c.PRs {
		wg.Go(func() { trees[i], _ = s.reviewTree(ctx, p) })
	}
	wg.Wait()
	clock.mark("diffs")
	if !s.sizeSoon(trees...) {
		d["Sizing"] = true
	}
	clock.mark(fmt.Sprintf("sizes (%d trees held)", s.treesHeld()))
	moved := false
	for i, p := range c.PRs {
		v := prView{ReviewPR: p, Picks: c.picks(p), Counts: outcomes(c, p)}
		for _, k := range verdictsFor(p.Own) {
			v.Verdicts = append(v.Verdicts, verdictView{k, verdictLabels[k], p.Verdict == k})
		}
		if pr, err := s.store.PR(ctx, p.Ref()); err == nil {
			v.Now, v.PR = pr.HeadOID, pr
			v.Moved, v.Fresh = p.news(pr)
			moved = moved || v.Moved
		}
		if tree := trees[i]; tree != nil && tree.sized.Load() {
			size := tree.size
			for k, n := range size.Kinds {
				kinds[k] += n
			}
			for _, f := range size.Files {
				v.Adds, v.Dels = v.Adds+f.File.Adds, v.Dels+f.File.Dels
				row := restFile{PR: p.Short(), Head: p.HeadOID, Path: f.File.Path(), Kind: f.Kind, Lines: f.File.Adds + f.File.Dels, Finding: touched[strings.ToLower(p.Short())+" "+f.File.Path()]}
				switch f.File.Status {
				case "A":
					row.Note = "new"
				case "D":
					row.Note = "deleted"
				case "R":
					row.Note = "was " + f.File.Old
				}
				if f.Kind == kindCode {
					rest = append(rest, row)
				} else {
					folded = append(folded, row)
				}
			}
		}
		prs = append(prs, v)
	}
	var bar []sizeBar
	total := 0
	for _, k := range []string{kindCode, kindTest, kindDocs, kindComments, kindGenerated} {
		if n := kinds[k]; n > 0 {
			bar = append(bar, sizeBar{map[string]string{kindCode: "code to read"}[k] + map[string]string{kindTest: "tests", kindDocs: "docs", kindComments: "comments", kindGenerated: "generated"}[k], n, k})
			total += n
		}
	}
	// Files a finding already showed come last.
	slices.SortStableFunc(rest, func(a, b restFile) int { return cmp.Compare(b2i(a.Finding != ""), b2i(b.Finding != "")) })
	// Each finding can read its code at the push it was made on, so they are
	// drawn side by side.
	findings := make([]findingView, len(c.Findings))
	busy := make(chan struct{}, 8)
	for i, f := range c.Findings {
		wg.Go(func() {
			busy <- struct{}{}
			findings[i] = s.findingView(ctx, c, f)
			<-busy
		})
	}
	wg.Wait()
	clock.mark(fmt.Sprintf("findings (%d trees held)", s.treesHeld()))
	picked := 0
	for _, f := range c.Findings {
		if f.Picked() && (f.PostedAt == "" || c.allSent()) {
			picked++
		}
	}
	o := c.Overview
	var out outlineView
	for _, x := range o.Claims {
		out.Claims = append(out.Claims, claimView{x, s.codeView(ctx, c, x.Code, "")})
	}
	for _, x := range o.Behaviour {
		out.Behaviour = append(out.Behaviour, behaviourView{x, s.codeView(ctx, c, x.Code, "")})
	}
	if len(o.Flow) > 0 {
		out.Flows = append(out.Flows, flowView{Steps: o.Flow})
		if len(o.AlsoRuns) > 0 {
			out.Flows = append(out.Flows, flowView{Name: "Also runs", Also: true, Steps: o.AlsoRuns})
		}
	}
	type stepView struct {
		PathStep
		View *codeView
	}
	type storyView struct {
		Story
		Seq          *seqDiagram
		Steps        []stepView
		View         *codeView
		Breaks, Open bool
	}
	type actorGroup struct {
		Actor   string
		Stories []storyView
	}
	var stories []actorGroup
	for i, x := range o.Stories {
		v := storyView{Story: x, Seq: storyDiagram(x, i), View: s.codeView(ctx, c, x.Code, ""), Open: i == 0}
		for _, st := range x.Path {
			v.Steps = append(v.Steps, stepView{st, s.codeView(ctx, c, st.Code, "")})
			v.Breaks = v.Breaks || st.Status == "breaks"
		}
		k := slices.IndexFunc(stories, func(g actorGroup) bool { return g.Actor == x.Actor })
		if k < 0 {
			stories, k = append(stories, actorGroup{Actor: x.Actor}), len(stories)
		}
		stories[k].Stories = append(stories[k].Stories, v)
	}
	for _, x := range o.Others {
		out.Others = append(out.Others, otherView{x, s.codeView(ctx, c, x.Code, "")})
	}
	clock.mark("excerpts")
	// The diagram draws the columns typeColumns reads from the code.
	s.typeColumns(ctx, c, o.Tables)
	clock.mark("model columns")
	out.Diagram = tableDiagram(o)
	for _, t := range o.Tables {
		if t.Status == "changed" || t.Status == "removed" {
			out.Tables = append(out.Tables, tableView{TableChange: t, View: s.codeView(ctx, c, t.Code, "")})
		}
	}
	ready, sending, again, open, sentN := 0, false, false, false, 0
	due := len(s.toCheck(ctx, c))
	clock.mark("checks")
	for _, p := range prs {
		again = again || len(p.Rounds) > 0
		open = open || p.PostState != "posted"
		sentN += b2i(p.PostState == "posted")
		sending = sending || p.PostState == "posting"
		if p.Verdict != "" && p.Verdict != "skip" && p.PostState != "posted" {
			ready++
		}
	}
	for k, v := range map[string]any{"PRs": prs, "Findings": findings, "Picked": picked, "Bar": bar, "Total": total, "Rest": rest, "Folded": folded, "O": o, "Outline": out, "Stories": stories,
		"Moved": moved, "Groups": groupFindings(findings), "Due": due, "Again": again, "AllSent": c.allSent(), "Settling": c.State == "ready" && open, "SentN": sentN, "OpenN": len(c.PRs) - sentN, "ReadyPRs": ready, "Sending": sending, "Chat": s.reviewChat(ctx, c)} {
		d[k] = v
	}
	clock.mark("chat")
	if c.Overview.Title != "" {
		d["Title"] = c.Overview.Title
	}
	return d
}

// pageClock times the parts of a page that can read a lot of code, and names
// them in the server's log when the whole is slow.
type pageClock struct {
	start, last time.Time
	parts       []string
}

func newPageClock() *pageClock {
	n := time.Now()
	return &pageClock{start: n, last: n}
}

func (c *pageClock) mark(part string) {
	n := time.Now()
	c.parts = append(c.parts, fmt.Sprintf("%s %dms", part, n.Sub(c.last).Milliseconds()))
	c.last = n
}

func (c *pageClock) report(page string) {
	if d := time.Since(c.start); d > 2*time.Second {
		fmt.Fprintf(os.Stderr, "iworkd: %s took %s: %s\n", page, d.Round(time.Millisecond), strings.Join(c.parts, ", "))
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

type chatView struct {
	Review  CodeReview
	Notes   []ReviewNote
	Working bool
	Steps   []chatStep
}

type chatStep struct{ Who, Ran, Doing, State string }

// reviewChat is the part of the page that moves while agents work.
func (s *Server) reviewChat(ctx context.Context, c CodeReview) chatView {
	notes, _ := s.store.ReviewNotes(ctx, c.ID)
	doing := s.reviewDoing(c.ID)
	v := chatView{Review: c, Notes: notes, Working: doing != nil}
	if doing == nil {
		return v
	}
	seen := map[string]bool{}
	for i := len(c.Runs) - 1; i >= 0; i-- {
		r := c.Runs[i]
		if seen[r.Role] || (r.State != "running" && !c.Busy()) {
			continue
		}
		seen[r.Role] = true
		st := chatStep{Who: roleName(r.Role), Ran: r.Ran(), State: r.State, Doing: cmp.Or(doing[r.Role], "thinking")}
		if r.State == "done" {
			st.Doing = "done"
		} else if r.State != "running" {
			st.Doing = cmp.Or(r.Note, r.State)
		}
		v.Steps = append(v.Steps, st)
	}
	slices.Reverse(v.Steps)
	if len(v.Steps) == 0 {
		v.Steps = []chatStep{{Who: "iwork", Doing: c.StateLabel(), State: "running"}}
	}
	return v
}

func (s *Server) codeReviewOf(w http.ResponseWriter, r *http.Request) (CodeReview, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		s.uiError(w, r, 404, "Not found.")
		return CodeReview{}, false
	}
	c, err := s.store.CodeReview(r.Context(), id)
	if err != nil {
		s.uiStoreError(w, r, err)
		return c, false
	}
	return c, true
}

func (s *Server) uiCodeReview(w http.ResponseWriter, r *http.Request) {
	if c, ok := s.codeReviewOf(w, r); ok {
		s.render(w, r, "review", s.reviewPage(r.Context(), c))
	}
}

func (s *Server) uiReviewLive(w http.ResponseWriter, r *http.Request) {
	if c, ok := s.codeReviewOf(w, r); ok {
		s.reviewFragment(w, "crchat", s.reviewChat(r.Context(), c))
	}
}

func (s *Server) reviewFragment(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := pages["review"].ExecuteTemplate(w, name, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// uiReviewFile is one changed file's whole diff, read when it is opened.
func (s *Server) uiReviewFile(w http.ResponseWriter, r *http.Request) {
	c, ok := s.codeReviewOf(w, r)
	if !ok {
		return
	}
	p, ok := c.pr(r.URL.Query().Get("pr"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	tree, err := s.reviewTree(r.Context(), *p)
	if err != nil {
		s.reviewFragment(w, "crfile", pageData{"Err": sentence(err.Error())})
		return
	}
	path := r.URL.Query().Get("path")
	f := tree.byNew[path]
	if f == nil {
		f = tree.byOld[path]
	}
	if f == nil {
		http.NotFound(w, r)
		return
	}
	if f.Opaque || len(f.Hunks) == 0 {
		msg := "Git has no text to show for this file."
		if f.Status == "R" {
			msg = "Moved from " + f.Old + " with no other change."
		}
		s.reviewFragment(w, "crfile", pageData{"Err": msg})
		return
	}
	old, new, err := tree.sides(r.Context(), f)
	if err != nil {
		s.reviewFragment(w, "crfile", pageData{"Err": sentence(err.Error())})
		return
	}
	const most = 3000
	var hunks []*codeView
	n := 0
	for _, h := range f.Hunks {
		if n += len(h.Lines); n > most {
			break
		}
		hunks = append(hunks, &codeView{PR: p.Short(), Repo: p.Name(), Path: f.Path(), Lines: hunkLines(h, old, new), ReviewID: c.ID, Commentable: c.State == "ready" && p.PostState != "posted",
			Head: p.HeadOID, OldPath: f.Old})
	}
	s.reviewFragment(w, "crfile", pageData{"Hunks": hunks, "More": len(f.Hunks) - len(hunks), "URL": p.URL() + "/files"})
}

// reviewRow is a review in the list, with what was pushed since it was read.
type reviewRow struct {
	CodeReview
	Moved   bool
	Commits int
	// Status is each of the review's pull requests as last synced, in its order.
	Status []PullRequest
}

func (s *Server) uiCodeReviews(w http.ResponseWriter, r *http.Request) {
	cs, err := s.store.CodeReviews(r.Context(), "")
	if err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	var open, past []reviewRow
	for _, x := range cs {
		c := reviewRow{CodeReview: x}
		c.Runs, _ = s.store.reviewRuns(r.Context(), c.ID)
		for _, p := range c.PRs {
			pr, err := s.store.PR(r.Context(), p.Ref())
			c.Status = append(c.Status, pr)
			if err == nil && c.State != "closed" {
				moved, counted := p.news(pr)
				c.Moved = c.Moved || moved
				if counted {
					c.Commits += p.News.Commits
				}
			}
		}
		if c.past() {
			past = append(past, c)
		} else {
			open = append(open, c)
		}
	}
	s.render(w, r, "code_reviews", pageData{"Title": "Code reviews", "Open": open, "Past": past, "Set": s.store.CodeReviewSettings(r.Context()), "Live": true, "Here": "/review"})
}

var fullPRRe = regexp.MustCompile(`^([A-Za-z0-9][\w.-]*/[\w.-]+)#([1-9]\d{0,8})$`)

func (s *Server) uiStartReview(w http.ResponseWriter, r *http.Request) {
	s.operatorDoes(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		var refs []PRRef
		var prs []PullRequest
		for _, v := range r.PostForm["pr"] {
			for _, x := range strings.Fields(strings.ReplaceAll(v, ",", " ")) {
				m := fullPRRe.FindStringSubmatch(x)
				if m == nil {
					refuse(w, r, http.StatusBadRequest, "Not a pull request: "+x, "/prs")
					return
				}
				n, _ := strconv.Atoi(m[2])
				ref := PRRef{m[1], n}
				if slices.Contains(refs, ref) {
					continue
				}
				refs = append(refs, ref)
				if p, err := s.store.PR(r.Context(), ref); err == nil {
					prs = append(prs, p)
				}
			}
		}
		if s.config.ReviewDir == "" || cmp.Or(s.config.Assistant.Claude, s.config.Classifier.Claude) == "" {
			refuse(w, r, http.StatusServiceUnavailable, "Reviews need Claude Code on this machine.", "/prs")
			return
		}
		id, _, err := s.store.CreateCodeReview(r.Context(), refs, reviewTitle(prs), "operator")
		if err != nil {
			refuse(w, r, http.StatusConflict, storeMessage(err), "/prs")
			return
		}
		if c, err := s.store.CodeReview(r.Context(), id); err == nil && c.State == "queued" {
			s.startCodeReview(id)
		}
		to := fmt.Sprintf("/review/%d", id)
		if background(r) {
			trigger(w, map[string]any{"iwork:go": map[string]string{"url": to}})
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.Redirect(w, r, to, http.StatusSeeOther)
	})(w, r)
}

func (s *Server) uiFinding(w http.ResponseWriter, r *http.Request) {
	c, ok := s.codeReviewOf(w, r)
	if !ok {
		return
	}
	here := fmt.Sprintf("/review/%d", c.ID)
	fid, _ := strconv.ParseInt(r.PathValue("fid"), 10, 64)
	i := slices.IndexFunc(c.Findings, func(f Finding) bool { return f.ID == fid })
	if i < 0 {
		refuse(w, r, http.StatusNotFound, "That finding is gone.", here)
		return
	}
	var err error
	switch r.PathValue("action") {
	case "pick":
		state := "open"
		if r.FormValue("pick") != "" {
			state = "picked"
		}
		err = s.store.settleFinding(r.Context(), c.ID, fid, state)
	case "dismiss":
		err = s.store.settleFindingWhy(r.Context(), c.ID, fid, "dismissed", r.FormValue("why"))
	case "reopen":
		err = s.store.settleFinding(r.Context(), c.ID, fid, "open")
	case "remove":
		if c.Findings[i].Source != "operator" {
			refuse(w, r, http.StatusBadRequest, "Only your own comments are removed; an agent's finding is marked not relevant.", here)
			return
		}
		err = s.store.settleFinding(r.Context(), c.ID, fid, "withdrawn")
	case "comment":
		if err = s.store.EditComment(r.Context(), c.ID, fid, draft(r.FormValue("text"))); err == nil && background(r) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		refuse(w, r, http.StatusConflict, storeMessage(err), here)
		return
	}
	back(w, r, here)
}

const maxComment = 20000

func draft(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	if len(s) > maxComment {
		s = strings.ToValidUTF8(s[:maxComment], "")
	}
	return s
}

// saveDrafts keeps what the page's boxes hold at the moment of submitting, so
// what is sent is what is on screen even if a save was still on its way.
func (s *Server) saveDrafts(r *http.Request, c CodeReview) error {
	for _, f := range c.Findings {
		if v, ok := r.PostForm["c"+strconv.FormatInt(f.ID, 10)]; ok && f.PostedAt == "" && draft(v[0]) != f.Comment {
			if err := s.store.EditComment(r.Context(), c.ID, f.ID, draft(v[0])); err != nil {
				return err
			}
		}
	}
	for _, p := range c.PRs {
		if v, ok := r.PostForm["s"+p.Ref().String()]; ok && p.PostState != "posted" && draft(v[0]) != p.Summary {
			if err := s.store.setReviewSummary(r.Context(), c.ID, p.Ref(), draft(v[0])); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Server) uiReviewDo(w http.ResponseWriter, r *http.Request) {
	c, ok := s.codeReviewOf(w, r)
	if !ok {
		return
	}
	_ = r.ParseForm()
	ctx, here := r.Context(), fmt.Sprintf("/review/%d", c.ID)
	var err error
	refOf := func() PRRef {
		if p, ok := c.pr(r.FormValue("pr")); ok {
			return p.Ref()
		}
		return PRRef{}
	}
	switch r.PathValue("action") {
	case "ask":
		if err = s.askReview(ctx, c.ID, r.FormValue("text")); err == nil && background(r) {
			if c, err = s.store.CodeReview(ctx, c.ID); err == nil {
				s.reviewFragment(w, "crchat", s.reviewChat(ctx, c))
				return
			}
		}
	case "verdict":
		err = s.store.setVerdict(ctx, c.ID, refOf(), r.FormValue("verdict"))
	case "summary":
		if err = s.store.setReviewSummary(ctx, c.ID, refOf(), draft(r.FormValue("text"))); err == nil && background(r) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	case "comment":
		err = s.addOwnComment(ctx, c, r)
	case "approve":
		for _, p := range c.PRs {
			if !p.Own && p.PostState != "posted" && p.PostState != "posting" && err == nil {
				err = s.store.setVerdict(ctx, c.ID, p.Ref(), "approve")
			}
		}
	case "submit":
		var said string
		if err = s.saveDrafts(r, c); err == nil {
			if said, err = s.submitReview(ctx, c.ID, nil); err == nil {
				flash(w, r, said)
			}
		}
	case "update":
		if c.State != "ready" && c.State != "submitted" {
			err = conflictf("the review is not ready: %s", c.StateLabel())
		} else if !s.updateReview(c.ID) {
			err = conflictf("the master is working; wait for it to finish")
		}
	case "stop":
		s.stopReview(c.ID)
	case "retry":
		if c.State != "failed" {
			err = conflictf("the review has not stopped")
		} else if !s.startCodeReview(c.ID) {
			err = conflictf("it is still stopping; try again in a moment")
		}
	case "close":
		s.stopReview(c.ID)
		if _, err = s.store.moveCodeReview(ctx, c.ID, []string{"queued", "preparing", "reading", "checking", "ready", "failed", "submitted"}, "closed", ""); err == nil {
			s.workReview(c.ID, func(ctx context.Context) { s.dropWorktrees(ctx, c) })
			flash(w, r, "Closed. Its findings stay readable.")
		}
	case "reopen":
		to := c.restState()
		if c.ReadyAt == "" {
			to = "failed"
		}
		_, err = s.store.moveCodeReview(ctx, c.ID, []string{"closed"}, to, "")
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		refuse(w, r, http.StatusConflict, storeMessage(err), here)
		return
	}
	back(w, r, here)
}

// addOwnComment records what the operator wrote on a line, or about a PR as a
// whole. It is theirs, so it goes with the review without being ticked.
func (s *Server) addOwnComment(ctx context.Context, c CodeReview, r *http.Request) error {
	p, ok := c.pr(r.FormValue("pr"))
	if !ok {
		return invalidf("choose a pull request")
	}
	if c.State != "ready" || p.PostState == "posted" || p.PostState == "posting" {
		return conflictf("the review of %s takes no more comments", p.Short())
	}
	if head := r.FormValue("head"); head != "" && head != p.HeadOID {
		return conflictf("the review has moved to newer commits since this code was shown; reload the page and comment on it there")
	}
	text := strings.TrimSpace(draft(r.FormValue("text")))
	if text == "" {
		return invalidf("write the comment first")
	}
	line, _ := strconv.Atoi(r.FormValue("line"))
	f := Finding{ReviewID: c.ID, Source: "operator", Title: tidy(oneline(text), 90), Comment: text, Repo: p.Repo, Number: p.Number, Path: r.FormValue("path"), Line: line, OldSide: r.FormValue("old") != "", State: "picked"}
	if err := s.checkAnchor(ctx, *p, f.Path, f.Line, f.OldSide); err != nil {
		return err
	}
	_, err := s.store.PutFinding(ctx, f, true)
	return err
}

type diagramBox struct {
	X, Y, W, H         int
	Name, Full, Status string
	Rows               []diagramRow
}

func (b *diagramBox) Right() int { return b.X + b.W }

type diagramRow struct {
	Y                       int
	Text, Type, Full, Class string
}

type diagramLine struct {
	Path, Class, Label string
	LX, LY             int
}

type diagram struct {
	W, H  int
	Boxes []*diagramBox
	Lines []diagramLine
	// Overlap says some tables do the same job, which the legend explains.
	Overlap string
}

// tableDiagram draws the overview's tables in three columns: those that change,
// those that are new, and existing ones worth comparing. A table that overlaps
// another sits level with it.
func tableDiagram(o ReviewOverview) *diagram {
	if len(o.Tables) == 0 {
		return nil
	}
	const gapX, gapY, rowH, top, charW = 64, 30, 18, 34, 7
	boxW := 208
	for _, t := range o.Tables {
		for _, k := range t.Columns {
			boxW = max(boxW, 24+charW*(2+len([]rune(cutRunes(k.Name, 24)))+2+len([]rune(shortType(k.Type)))))
		}
	}
	cols := [3][]TableChange{}
	for _, t := range o.Tables {
		switch t.Status {
		case "new":
			cols[1] = append(cols[1], t)
		case "existing":
			cols[2] = append(cols[2], t)
		default:
			cols[0] = append(cols[0], t)
		}
	}
	d := &diagram{}
	boxes := map[string]*diagramBox{}
	colOf := map[string]int{}
	x, col := 8, 0
	for _, ts := range cols {
		if len(ts) == 0 {
			continue
		}
		y := 8
		for _, t := range ts {
			b := &diagramBox{X: x, W: boxW, Name: cutRunes(t.Name, 26), Full: t.Name, Status: t.Status}
			for _, l := range o.Links {
				other := l.From
				if other == t.Name {
					other = l.To
				}
				if p := boxes[other]; p != nil && (l.From == t.Name || l.To == t.Name) && colOf[other] != col {
					y = max(y, p.Y)
					break
				}
			}
			b.Y = y
			row := func(text, typ, full, class string) {
				b.Rows = append(b.Rows, diagramRow{Y: b.Y + top + 12 + rowH*len(b.Rows), Text: text, Type: typ, Full: full, Class: class})
			}
			more := t.More
			for i, k := range t.Columns {
				// A table the change adds or alters is drawn whole; one only
				// there to compare with, by its first columns.
				if i >= 9 && t.Status == "existing" {
					more += len(t.Columns) - i
					break
				}
				sign := map[string]string{"added": "+ ", "changed": "~ ", "renamed": "~ ", "removed": "− "}[k.Change]
				if t.Status == "new" {
					sign = ""
				}
				row(sign+cutRunes(k.Name, 24), shortType(k.Type), k.Type, cmp.Or(k.Change, "same"))
			}
			if more > 0 {
				row(strconv.Itoa(more)+" more", "", "", "same")
			}
			b.H = top + rowH*len(b.Rows) + 6
			y += b.H + gapY
			boxes[t.Name], colOf[t.Name] = b, col
			d.Boxes = append(d.Boxes, b)
			d.H = max(d.H, b.Y+b.H+8)
		}
		d.W = x + boxW + 8
		x += boxW + gapX
		col++
	}
	for _, l := range o.Links {
		a, b := boxes[l.From], boxes[l.To]
		if a == nil || b == nil || a == b {
			continue
		}
		if a.X > b.X || (a.X == b.X && a.Y > b.Y) {
			a, b = b, a
		}
		line := diagramLine{Class: l.Kind}
		switch {
		case a.X == b.X:
			m := a.X + 24
			if b.Y-(a.Y+a.H) > gapY {
				// Past the boxes between them, along the side.
				line.Path = fmt.Sprintf("M%d %dh-6V%dh6", a.X, a.Y+16, b.Y+16)
			} else {
				line.Path = fmt.Sprintf("M%d %dV%d", m, a.Y+a.H, b.Y)
			}
		default:
			mid := b.X - gapX/2
			line.Path = fmt.Sprintf("M%d %dH%dV%dH%d", a.X+a.W, a.Y+16, mid, b.Y+16, b.X)
		}
		if l.Kind == "overlap" {
			d.Overlap = cmp.Or(d.Overlap, l.Label, "same job")
		}
		d.Lines = append(d.Lines, line)
	}
	return d
}

type seqLane struct {
	X, W, CX         int
	Repo, Name, Full string
	Actor            bool
}

type seqStep struct {
	Path, Status, Anchor string
	LX, LY               int
	Label, Full, Refs    string
}

type seqDiagram struct {
	ID, W, H, Top int
	Lanes         []seqLane
	Steps         []seqStep
}

func (d *seqDiagram) Bottom() int { return d.H - 8 }

func (d *seqDiagram) Kinds() []string { return []string{"new", "changed", "same", "removed", "breaks"} }

// storyDiagram draws a story's path as a sequence diagram: a lane for each
// participant in the order it first appears, and an arrow for each step. Lanes
// next to each other move apart until the labels between them fit.
func storyDiagram(s Story, id int) *seqDiagram {
	if len(s.Path) == 0 {
		return nil
	}
	const charW, pad, headH, stepH, minGap, maxLabel = 6.6, 8, 46, 40, 24, 44
	d := &seqDiagram{ID: id, Top: pad + headH}
	idx := map[string]int{}
	lane := func(name string) int {
		if i, ok := idx[name]; ok {
			return i
		}
		repo, part, found := strings.Cut(name, ": ")
		if !found {
			repo, part = "", name
		}
		l := seqLane{Repo: cutRunes(repo, 26), Name: cutRunes(part, 24), Full: name, Actor: len(d.Lanes) == 0}
		l.W = min(max(96, 20+int(charW*float64(max(len([]rune(l.Name)), len([]rune(l.Repo)))))), 180)
		idx[name] = len(d.Lanes)
		d.Lanes = append(d.Lanes, l)
		return idx[name]
	}
	for _, st := range s.Path {
		lane(st.From)
		lane(st.To)
	}
	labels := make([]string, len(s.Path))
	gaps := make([]int, len(d.Lanes))
	for i := range gaps {
		gaps[i] = minGap
	}
	for i, st := range s.Path {
		a, b := idx[st.From], idx[st.To]
		labels[i] = cutRunes(fmt.Sprintf("%d. %s", i+1, st.Action), maxLabel)
		width := int(charW * float64(len([]rune(labels[i]))+len(strings.Join(st.Findings, " "))+1))
		if a > b {
			a, b = b, a
		}
		switch {
		case a == b && a+1 < len(d.Lanes):
			// Drawn to the right of its own lifeline, before the next one.
			gaps[a] = max(gaps[a], 38+width+8-(d.Lanes[a].W+d.Lanes[a+1].W)/2)
		case b == a+1:
			gaps[a] = max(gaps[a], width+16-(d.Lanes[a].W+d.Lanes[b].W)/2)
		}
	}
	x := pad
	for i := range d.Lanes {
		d.Lanes[i].X, d.Lanes[i].CX = x, x+d.Lanes[i].W/2
		x += d.Lanes[i].W + gaps[i]
	}
	d.W = x - gaps[len(d.Lanes)-1] + pad
	y := d.Top + 34
	for i, st := range s.Path {
		a, b := d.Lanes[idx[st.From]], d.Lanes[idx[st.To]]
		step := seqStep{Status: st.Status, Label: labels[i], Full: st.Action, Refs: strings.Join(st.Findings, " ")}
		if a.CX == b.CX {
			step.Path = fmt.Sprintf("M%d %dh30v16h-26", a.CX, y-8)
			step.LX, step.LY, step.Anchor = a.CX+38, y+4, "start"
			d.W = max(d.W, step.LX+int(charW*float64(len([]rune(step.Label))+len(step.Refs)+1))+pad)
			y += 14
		} else {
			end := b.CX - 4
			if b.CX < a.CX {
				end = b.CX + 4
			}
			step.Path = fmt.Sprintf("M%d %dH%d", a.CX, y, end)
			step.LX, step.LY, step.Anchor = (a.CX+b.CX)/2, y-7, "middle"
		}
		d.Steps = append(d.Steps, step)
		y += stepH
	}
	d.H = y
	return d
}

func cutRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// reviewsOnPRs is what the PR page says about reviews: the review each PR is in,
// open before sent, and the groups worth reviewing together.
type reviewsOnPRs struct {
	Open   []CodeReview
	In     map[string]CodeReview
	Groups []reviewGroupOffer
}

type reviewGroupOffer struct {
	PRs  []PullRequest
	Why  string
	Refs string
}

func (s *Server) reviewsOnPRs(ctx context.Context, lists ...[]PullRequest) reviewsOnPRs {
	out := reviewsOnPRs{In: map[string]CodeReview{}}
	out.Open, _ = s.store.CodeReviews(ctx, ` AND state NOT IN ('submitted', 'closed')`)
	for _, c := range out.Open {
		for _, p := range c.PRs {
			out.In[strings.ToLower(p.Ref().String())] = c
		}
	}
	sent, _ := s.store.CodeReviews(ctx, ` AND state = 'submitted'`)
	for _, c := range sent {
		for _, p := range c.PRs {
			if k := strings.ToLower(p.Ref().String()); out.In[k].ID == 0 {
				out.In[k] = c
			}
		}
	}
	for _, prs := range lists {
		var free []PullRequest
		for _, p := range prs {
			if _, in := out.In[strings.ToLower(p.Ref().String())]; !in {
				free = append(free, p)
			}
		}
		for _, g := range reviewTogether(free) {
			o := reviewGroupOffer{PRs: g, Why: "same branch"}
			var refs []string
			for _, p := range g {
				refs = append(refs, p.Ref().String())
				if p.HeadRef != g[0].HeadRef {
					o.Why = "same ticket"
				}
			}
			o.Refs = strings.Join(refs, " ")
			out.Groups = append(out.Groups, o)
		}
	}
	return out
}
