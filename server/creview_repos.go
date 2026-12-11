package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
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

// openReviewRepo puts a repository in a review's folder at its newest main or,
// with number, at that pull request's newest commit; or where it was when the
// review opened it before.
func (s *Server) openReviewRepo(ctx context.Context, id int64, name string, number int) (ReviewPR, string, error) {
	dir, exact, err := s.cloneOf(name)
	if err != nil {
		return ReviewPR{}, "", err
	}
	defer s.looks.lock(fmt.Sprintf("review %d %s", id, exact))()
	c, err := s.store.CodeReview(ctx, id)
	if err != nil {
		return ReviewPR{}, "", err
	}
	_, slug := originOf(ctx, dir)
	for _, p := range c.PRs {
		same := strings.EqualFold(p.Name(), exact) || slug != "" && strings.EqualFold(p.Repo, slug)
		if same && (number == 0 || p.Number == number) {
			return p, "", invalidf("%s is already here: %s is checked out in %s/", exact, p.Short(), c.folder(p))
		}
	}
	ref := exact
	if number != 0 {
		ref += "#" + strconv.Itoa(number)
	}
	p, ok := c.source(ref)
	note := ""
	if !ok {
		if len(c.Repos) >= maxReviewRepos {
			return ReviewPR{}, "", invalidf("this review has %d other repositories open, which is the most it takes", len(c.Repos))
		}
		p = &ReviewPR{Clone: exact, Repo: slug, Number: number}
		if number == 0 {
			if p.HeadOID, note, err = s.newestMain(ctx, dir, reviewRef(id, *p, "head")); err != nil {
				return ReviewPR{}, "", err
			}
			p.BaseOID = p.HeadOID
		} else {
			if slug == "" {
				return ReviewPR{}, "", invalidf("%s is not on GitHub, so iwork cannot read its pull requests", exact)
			}
			v, err := s.viewPR(ctx, *p)
			if err != nil {
				return ReviewPR{}, "", invalidf("%s", err.Error())
			}
			if err := s.fetchPR(ctx, dir, id, p, v); err != nil {
				return ReviewPR{}, "", err
			}
			p.Title, p.Author, p.BaseRef = v.Title, v.Author.Login, v.BaseRefName
			note = strings.ToLower(v.State)
		}
	}
	if err := s.checkoutAt(ctx, dir, filepath.Join(s.reviewDir(id), c.folder(*p)), p.HeadOID); err != nil {
		return ReviewPR{}, "", err
	}
	if !ok {
		r := ReviewRepo{Name: exact, Repo: p.Repo, OID: p.HeadOID, PR: number}
		if number != 0 {
			r.Base = p.BaseOID
		}
		err = s.store.addReviewRepo(ctx, id, r)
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
			_, _, _ = s.openReviewRepo(ctx, c.ID, n, 0)
		}()
	}
	wg.Wait()
}

// aroundPrompt tells an agent what it can read besides the change.
func (s *Server) aroundPrompt(ctx context.Context, c CodeReview) string {
	var b strings.Builder
	var prs []string
	for _, p := range c.sources()[len(c.PRs):] {
		if p.beside() && isDir(filepath.Join(s.reviewDir(c.ID), c.folder(p))) {
			prs = append(prs, c.folder(p)+"/ is "+p.Short())
		}
	}
	if len(prs) > 0 {
		b.WriteString("\nOther pull requests opened to read, at the commit they were opened at and not part of the change: " + strings.Join(prs, "; ") +
			". read_diff shows what they change; to point at their code, give the pull request as pr.\n")
	}
	changed := func(name string) bool {
		return slices.ContainsFunc(c.PRs, func(q ReviewPR) bool { return strings.EqualFold(q.Name(), name) })
	}
	m, err := s.store.RepoMap(ctx)
	if err != nil || len(m) == 0 {
		return b.String()
	}
	var here strings.Builder
	for _, p := range c.sources()[len(c.PRs):] {
		if p.beside() || !isDir(filepath.Join(s.reviewDir(c.ID), c.folder(p))) {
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
	var in struct {
		Repo string
		PR   int
	}
	if err := decodeArgs(raw, &in); err != nil {
		return "", err
	}
	if name, num, ok := strings.Cut(in.Repo, "#"); ok && in.PR == 0 {
		n, err := strconv.Atoi(num)
		if err != nil || n <= 0 {
			return "", invalidf("give the pull request's number as pr")
		}
		in.Repo, in.PR = name, n
	}
	if in.PR < 0 {
		return "", invalidf("give the pull request's number as pr")
	}
	t, c, err := s.turnReview(r)
	if err != nil {
		return "", err
	}
	// The checkout is finished even if the agent stops waiting for it.
	ctx := context.WithoutCancel(r.Context())
	p, note, err := s.openReviewRepo(ctx, t.reviewID, in.Repo, in.PR)
	if err != nil {
		return "", err
	}
	if p.beside() {
		return s.openedPR(ctx, c, p, note), nil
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

// openedPR tells the agent what a pull request it opened beside the change is
// and what it changes.
func (s *Server) openedPR(ctx context.Context, c CodeReview, p ReviewPR, state string) string {
	out := p.Short()
	if p.Title != "" {
		out += fmt.Sprintf(" (%q by %s, %s)", p.Title, p.Author, state)
	}
	out += fmt.Sprintf(" is in your working directory as %s/, at %s, its newest commit when it was opened. It is not part of the change; to point at its code, give %s as pr. read_diff shows what it changes in a file, and pr_discussion what was said on it.",
		c.folder(p), shortOID(p.HeadOID), p.Short())
	dir, err := s.sourceDir(ctx, p)
	if err != nil {
		return out
	}
	stat, err := gitRead(ctx, dir, nil, "diff", "--numstat", "-M", p.BaseOID, p.HeadOID)
	lines := strings.Split(strings.TrimSpace(string(stat)), "\n")
	if err != nil || lines[0] == "" {
		return out
	}
	out += fmt.Sprintf("\nIt changes %d files:\n", len(lines))
	for i, l := range lines {
		if i == maxKeys*4 {
			out += fmt.Sprintf("  and %d more\n", len(lines)-i)
			break
		}
		add, rest, _ := strings.Cut(l, "\t")
		del, path, _ := strings.Cut(rest, "\t")
		if add == "-" {
			out += "  " + path + " (binary)\n"
		} else {
			out += fmt.Sprintf("  %s +%s -%s\n", path, add, del)
		}
	}
	return out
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
		if p.beside() || slices.ContainsFunc(c.Overview.Others, func(o RepoEffect) bool { return strings.EqualFold(o.Repo, p.Name()) }) {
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
