package main

import (
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// reviewMemberRow is one agent of the review template form; NewRow is the
// blank one the page clones.
type reviewMemberRow struct {
	ReviewMember
	Position int
	Types    []opt
}

func (r reviewMemberRow) ReposText() string { return strings.Join(r.Repos, ", ") }
func (r reviewMemberRow) PathsText() string { return strings.Join(r.Paths, ", ") }

func (s *Server) uiReviewTemplate(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	t := ReviewTemplate{Lead: reviewMasterSlug, LeadTask: leadTaskDefault}
	if slug != newSlug {
		var err error
		if t, err = s.store.ReviewTemplate(r.Context(), slug); err != nil {
			s.uiError(w, r, 404, "No review template '"+slug+"'.")
			return
		}
	} else if from := r.URL.Query().Get("from"); from != "" {
		if base, err := s.store.ReviewTemplate(r.Context(), from); err == nil {
			t = base
			t.Slug, t.Name, t.Builtin, t.Edited = "", "Copy of "+base.Name, false, false
		}
	}
	s.renderReviewTemplate(w, r, http.StatusOK, t, slug == newSlug, "")
}

func (s *Server) renderReviewTemplate(w http.ResponseWriter, r *http.Request, status int, t ReviewTemplate, isNew bool, problem string) {
	ctx := r.Context()
	types, _ := s.store.AgentTypes(ctx)
	var rows []reviewMemberRow
	for i, m := range t.Members {
		rows = append(rows, reviewMemberRow{m, i + 1, typeOpts(types, m.AgentType)})
	}
	title := t.Name
	if isNew {
		title = "New review template"
	}
	var stats []AgentStat
	decided := 0
	if !isNew && problem == "" {
		stats, decided, _ = s.store.ReviewStats(ctx, t.Slug)
	}
	s.renderStatus(w, r, status, "review_template", pageData{"Title": title, "T": t, "New": isNew, "Error": problem, "Stats": stats, "Decided": decided, "StatsDays": reviewStatsDays,
		"LeadOpts": typeOpts(types, t.Lead), "Members": rows, "NewRow": reviewMemberRow{ReviewMember{SkipSmall: false}, len(rows) + 1, typeOpts(types, reviewFinderSlug)},
		"Active": !isNew && s.store.ActiveReviewTemplate(ctx).Slug == t.Slug, "Live": false})
}

// formReviewMembers reads the agent rows in the order of their positions; a
// row without an agent type is dropped.
func formReviewMembers(r *http.Request) []ReviewMember {
	_ = r.ParseForm()
	f := r.PostForm
	at := func(k string, i int) string {
		if v := f[k]; i < len(v) {
			return v[i]
		}
		return ""
	}
	type line struct {
		m   ReviewMember
		pos int
	}
	var lines []line
	for i, slug := range f["member_type"] {
		if slug = strings.TrimSpace(slug); slug == "" {
			continue
		}
		l := line{m: ReviewMember{Key: at("member_key", i), AgentType: slug, Lens: at("member_lens", i),
			Repos: splitList(at("member_repos", i)), Paths: splitList(at("member_paths", i)), SkipSmall: at("member_when", i) == "not-small"}, pos: i + 1}
		if n, err := strconv.Atoi(strings.TrimSpace(at("member_pos", i))); err == nil {
			l.pos = n
		}
		lines = append(lines, l)
	}
	sort.SliceStable(lines, func(a, b int) bool { return lines[a].pos < lines[b].pos })
	out := make([]ReviewMember, 0, len(lines))
	for _, l := range lines {
		out = append(out, l.m)
	}
	return out
}

func (s *Server) uiSaveReviewTemplate(w http.ResponseWriter, r *http.Request) {
	if fromAgent(r) {
		http.Error(w, "Only the operator changes review templates, from the panel.", http.StatusForbidden)
		return
	}
	isNew := r.PathValue("slug") == newSlug
	t := ReviewTemplate{Slug: r.PathValue("slug"), Name: r.FormValue("name"), Description: r.FormValue("description"),
		Lead: r.FormValue("lead"), LeadTask: strings.ReplaceAll(r.FormValue("lead_task"), "\r\n", "\n"), Members: formReviewMembers(r)}
	for i := range t.Members {
		t.Members[i].Lens = strings.ReplaceAll(t.Members[i].Lens, "\r\n", "\n")
	}
	if isNew {
		t.Slug = strings.TrimSpace(r.FormValue("slug"))
	}
	got, err := s.store.SaveReviewTemplate(r.Context(), t, isNew, "operator")
	if err != nil {
		if background(r) && !navigating(r) {
			http.Error(w, storeMessage(err), http.StatusBadRequest)
			return
		}
		t.Builtin = t.Slug == defaultReviewTemplate
		s.renderReviewTemplate(w, r, http.StatusBadRequest, t, isNew, storeMessage(err))
		return
	}
	saved(w, r, "Saved "+got.Name+". New reviews read with it once it is the one they use; reviews already read keep theirs.", "/agents/reviews/"+url.PathEscape(got.Slug))
}

func (s *Server) uiReviewTemplateAction(w http.ResponseWriter, r *http.Request) {
	if fromAgent(r) {
		http.Error(w, "Only the operator changes review templates, from the panel.", http.StatusForbidden)
		return
	}
	slug := r.PathValue("slug")
	var err error
	to, msg := "/agents/reviews/"+url.PathEscape(slug), ""
	switch r.PathValue("action") {
	case "use":
		err = s.store.UseReviewTemplate(r.Context(), slug)
		msg = "New reviews use it."
	case "reset":
		if slug != defaultReviewTemplate {
			s.uiError(w, r, 404, "Only the built-in template can be reset.")
			return
		}
		err = s.store.ResetReviewTemplate(r.Context())
		msg = "Back to iwork's default."
	case "delete":
		err = s.store.DeleteReviewTemplate(r.Context(), slug)
		to, msg = "/agents#reviews", "Deleted."
	default:
		s.uiError(w, r, 404, "No such action.")
		return
	}
	if err != nil {
		refuse(w, r, http.StatusBadRequest, storeMessage(err), to)
		return
	}
	flash(w, r, msg)
	if background(r) {
		w.Header().Set("HX-Location", to)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}
