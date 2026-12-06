package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// A review's agents also read the repositories around the change: those that
// use what it touches, from the first read, and any other they ask for. Each is
// kept at the commit it was opened at, so evidence that points into it holds.

const (
	maxNeighbours  = 6
	maxReviewRepos = 16
)

// openReviewRepo puts a repository in a review's folder at its newest main, or
// where it was when the review opened it before.
func (s *Server) openReviewRepo(ctx context.Context, id int64, name string) (ReviewPR, string, error) {
	dir, exact, err := s.cloneOf(name)
	if err != nil {
		return ReviewPR{}, "", err
	}
	defer s.looks.lock(fmt.Sprintf("review %d %s", id, exact))()
	c, err := s.store.CodeReview(ctx, id)
	if err != nil {
		return ReviewPR{}, "", err
	}
	for _, p := range c.PRs {
		if strings.EqualFold(p.Name(), exact) {
			return p, "", invalidf("%s is already here: %s is checked out in %s/", exact, p.Short(), c.folder(p))
		}
	}
	p, ok := c.source(exact)
	note := ""
	if !ok {
		if len(c.Repos) >= maxReviewRepos {
			return ReviewPR{}, "", invalidf("this review has %d other repositories open, which is the most it takes", len(c.Repos))
		}
		_, slug := originOf(ctx, dir)
		p = &ReviewPR{Clone: exact, Repo: slug}
		if p.HeadOID, note, err = s.newestMain(ctx, dir, reviewRef(id, *p, "head")); err != nil {
			return ReviewPR{}, "", err
		}
		p.BaseOID = p.HeadOID
	}
	if err := s.checkoutAt(ctx, dir, filepath.Join(s.reviewDir(id), c.folder(*p)), p.HeadOID); err != nil {
		return ReviewPR{}, "", err
	}
	if !ok {
		err = s.store.addReviewRepo(ctx, id, ReviewRepo{exact, p.Repo, p.HeadOID})
	}
	return *p, note, err
}

// neighbours are the repositories to open with a review: first those that use
// the ones it changes, then those these use.
func (m repoMap) neighbours(c CodeReview) []string {
	var users, used []string
	for _, p := range c.PRs {
		r, _ := m.get(p.Name())
		for _, u := range r.UsedBy {
			users = append(users, u.Repo)
		}
		for _, u := range r.Uses {
			used = append(used, u.Uses)
		}
	}
	var out []string
	for _, n := range append(users, used...) {
		r, _ := m.get(n)
		if _, in := c.source(n); r.Here && !in && !slices.Contains(out, r.Name) && !slices.ContainsFunc(c.PRs, func(p ReviewPR) bool { return strings.EqualFold(p.Name(), n) }) {
			out = append(out, r.Name)
		}
	}
	return out[:min(len(out), maxNeighbours)]
}

// openNeighbours is for a first read. One that cannot be opened is left out:
// the agents see which are here.
func (s *Server) openNeighbours(ctx context.Context, c CodeReview) {
	m, err := s.store.RepoMap(ctx)
	if err != nil {
		return
	}
	var wg sync.WaitGroup
	for _, n := range m.neighbours(c) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = s.openReviewRepo(ctx, c.ID, n)
		}()
	}
	wg.Wait()
}

// aroundPrompt tells an agent what it can read besides the change.
func (s *Server) aroundPrompt(ctx context.Context, c CodeReview) string {
	m, err := s.store.RepoMap(ctx)
	if err != nil || len(m) == 0 {
		return ""
	}
	var b strings.Builder
	changed := func(name string) bool {
		return slices.ContainsFunc(c.PRs, func(q ReviewPR) bool { return strings.EqualFold(q.Name(), name) })
	}
	var here strings.Builder
	for _, p := range c.sources()[len(c.PRs):] {
		if !isDir(filepath.Join(s.reviewDir(c.ID), c.folder(p))) {
			continue
		}
		// Only what it has to do with the change.
		r, _ := m.get(p.Name())
		r.Name = c.folder(p) + "/"
		r.Uses = slices.DeleteFunc(slices.Clone(r.Uses), func(u RepoUse) bool { return !changed(u.Uses) })
		r.UsedBy = slices.DeleteFunc(slices.Clone(r.UsedBy), func(u RepoUse) bool { return !changed(u.Repo) })
		here.WriteString(r.lines("  "))
	}
	if here.Len() > 0 {
		b.WriteString("\nAlso in your working directory, at their main branch and not part of the change:\n" + here.String() +
			"When the change alters something they can see (an endpoint, a field, an event, a setting, a package), search them for it. Their code can be evidence: give the repository's name as pr.\n")
	}
	rest := m.names(func(n string) bool { _, in := c.source(n); return in })
	if len(rest) > 0 {
		b.WriteString("\nopen_repo brings any other repository into your working directory, when the change or a question reaches into it: " + strings.Join(rest, ", ") + ".\n")
	}
	return b.String()
}

func reviewOpenRepo(s *Server, r *http.Request, raw json.RawMessage) (string, error) {
	var in struct{ Repo string }
	if err := decodeArgs(raw, &in); err != nil {
		return "", err
	}
	t, c, err := s.turnReview(r)
	if err != nil {
		return "", err
	}
	// The checkout is finished even if the agent stops waiting for it.
	ctx := context.WithoutCancel(r.Context())
	p, note, err := s.openReviewRepo(ctx, t.reviewID, in.Repo)
	if err != nil {
		return "", err
	}
	out := fmt.Sprintf("%s is in your working directory as %s/, at %s of its main branch. It is not part of the change; to point at its code, give %s as pr.", p.Name(), c.folder(p), shortOID(p.HeadOID), p.Name())
	if note != "" {
		out += " iwork " + note + "."
	}
	if m, err := s.store.RepoMap(ctx); err == nil {
		if info, ok := m.get(p.Name()); ok {
			out += "\n" + info.lines("")
		}
	}
	return out, nil
}

// missingOthers are the repositories that use what the change touches and that
// the overview says nothing about.
func (s *Server) missingOthers(ctx context.Context, c CodeReview) []string {
	m, err := s.store.RepoMap(ctx)
	if err != nil {
		return nil
	}
	var out []string
	for _, p := range c.sources()[len(c.PRs):] {
		if slices.ContainsFunc(c.Overview.Others, func(o RepoEffect) bool { return strings.EqualFold(o.Repo, p.Name()) }) {
			continue
		}
		r, _ := m.get(p.Name())
		for _, u := range r.Uses {
			if slices.ContainsFunc(c.PRs, func(q ReviewPR) bool { return strings.EqualFold(q.Name(), u.Uses) }) {
				out = append(out, p.Name()+", which uses "+u.Uses)
				break
			}
		}
	}
	return out
}
