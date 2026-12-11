package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

// RepoUse is one repository depending on another: Repo uses Uses, for What.
type RepoUse struct{ Repo, Uses, What string }

// RepoInfo is a repository as the map has it (migration 0023).
type RepoInfo struct {
	Name, About  string
	By, At       string
	Uses, UsedBy []RepoUse
	// Here is whether this machine has a clone of it.
	Here bool
}

func (r RepoInfo) Known() bool { return r.About != "" || len(r.Uses) > 0 }

// UsesText is what it uses as the panel's form and 'iwork look --uses' take it.
func (r RepoInfo) UsesText() string {
	var out []string
	for _, u := range r.Uses {
		out = append(out, strings.TrimSuffix(u.Uses+": "+u.What, ": "))
	}
	return strings.Join(out, "\n")
}

type repoMap []RepoInfo

func (m repoMap) get(name string) (RepoInfo, bool) {
	for _, r := range m {
		if strings.EqualFold(r.Name, name) {
			return r, true
		}
	}
	return RepoInfo{}, false
}

// cloneNames are the repositories in a folder of clones. A worktree, whose
// .git is a file, is not one.
func cloneNames(dir string) []string {
	if dir == "" {
		return nil
	}
	entries, _ := os.ReadDir(dir)
	var out []string
	for _, e := range entries {
		if repoRe.MatchString(e.Name()) && !strings.HasPrefix(e.Name(), "@") && isDir(filepath.Join(dir, e.Name(), ".git")) {
			out = append(out, e.Name())
		}
	}
	return out
}

// RepoMap is every repository the map names or this machine has.
func (s *Store) RepoMap(ctx context.Context) (repoMap, error) {
	by := map[string]*RepoInfo{}
	at := func(name string) *RepoInfo {
		k := strings.ToLower(name)
		if by[k] == nil {
			by[k] = &RepoInfo{Name: name}
		}
		return by[k]
	}
	for _, n := range cloneNames(s.repoDir) {
		at(n).Here = true
	}
	rows, err := s.db.QueryContext(ctx, `SELECT name, about, updated_by, updated_at FROM repo_map`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var name, about, who, when string
		if err := rows.Scan(&name, &about, &who, &when); err != nil {
			rows.Close()
			return nil, err
		}
		r := at(name)
		r.About, r.By, r.At = about, who, when
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if rows, err = s.db.QueryContext(ctx, `SELECT repo, uses, what FROM repo_uses ORDER BY repo, uses`); err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var u RepoUse
		if err := rows.Scan(&u.Repo, &u.Uses, &u.What); err != nil {
			return nil, err
		}
		a, b := at(u.Repo), at(u.Uses)
		u.Repo, u.Uses = a.Name, b.Name
		a.Uses, b.UsedBy = append(a.Uses, u), append(b.UsedBy, u)
	}
	var out repoMap
	for _, r := range by {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, rows.Err()
}

// parseUse reads "accounting-api: products and VAT steps".
func parseUse(s string) (RepoUse, error) {
	name, what, _ := strings.Cut(strings.TrimSpace(s), ":")
	u := RepoUse{Uses: strings.TrimSpace(name), What: tidy(oneline(what), 160)}
	if !repoRe.MatchString(u.Uses) || strings.HasPrefix(u.Uses, "@") {
		return u, invalidf("%q names no repository; write it as accounting-api: what it uses it for", strings.TrimSpace(s))
	}
	return u, nil
}

// SetRepo replaces what the map says about a repository.
func (s *Store) SetRepo(ctx context.Context, name, about string, uses []RepoUse, by string) error {
	name = strings.TrimSpace(name)
	if !repoRe.MatchString(name) || strings.HasPrefix(name, "@") {
		return invalidf("%q is not a repository's name", name)
	}
	if len(uses) > 40 {
		return invalidf("a repository can use at most 40 others")
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO repo_map(name, about, updated_at, updated_by) VALUES(?,?,?,?)
			ON CONFLICT(name) DO UPDATE SET about = excluded.about, updated_at = excluded.updated_at, updated_by = excluded.updated_by`, name, tidy(oneline(about), 200), s.at(), by); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM repo_uses WHERE repo = ?`, name); err != nil {
			return err
		}
		for _, u := range uses {
			if strings.EqualFold(u.Uses, name) {
				return invalidf("%s cannot use itself", name)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO repo_uses(repo, uses, what) VALUES(?,?,?) ON CONFLICT(repo, uses) DO UPDATE SET what = excluded.what`, name, u.Uses, u.What); err != nil {
				return err
			}
		}
		return s.change(ctx, tx, "repos", "", "")
	})
}

// EditRepo changes parts of an entry: what it is, uses to add or reword, and
// uses to take away.
func (s *Store) EditRepo(ctx context.Context, name string, about *string, add []RepoUse, drop []string, by string) error {
	// Two edits at once must not each write back what they read.
	s.repoEdit.Lock()
	defer s.repoEdit.Unlock()
	m, err := s.RepoMap(ctx)
	if err != nil {
		return err
	}
	r, ok := m.get(strings.TrimSpace(name))
	if !ok {
		return invalidf("there is no repository %q; 'iwork look' lists them", name)
	}
	for _, d := range drop {
		if !slices.ContainsFunc(r.Uses, func(u RepoUse) bool { return strings.EqualFold(u.Uses, strings.TrimSpace(d)) }) {
			return invalidf("the map does not say that %s uses %s", r.Name, d)
		}
	}
	gone := func(u RepoUse) bool {
		return slices.ContainsFunc(drop, func(d string) bool { return strings.EqualFold(u.Uses, strings.TrimSpace(d)) }) ||
			slices.ContainsFunc(add, func(a RepoUse) bool { return strings.EqualFold(a.Uses, u.Uses) })
	}
	uses := append(slices.DeleteFunc(slices.Clone(r.Uses), gone), add...)
	for _, u := range add {
		if _, ok := m.get(u.Uses); !ok {
			return invalidf("there is no repository %q; 'iwork look' lists them", u.Uses)
		}
	}
	if about == nil {
		about = &r.About
	}
	// An agent's correction leaves the entry the operator's, safe from a draft.
	if r.By == "operator" {
		by = r.By
	}
	return s.SetRepo(ctx, r.Name, *about, uses, by)
}

func useList(us []RepoUse, name func(RepoUse) string) string {
	var out []string
	for _, u := range us {
		s := name(u)
		if u.What != "" {
			s += " (" + u.What + ")"
		}
		out = append(out, s)
	}
	return strings.Join(out, "; ")
}

// lines is a repository with what surrounds it, for an agent.
func (r RepoInfo) lines(indent string) string {
	var b strings.Builder
	b.WriteString(indent + r.Name)
	if r.About != "" {
		b.WriteString(": " + r.About)
	}
	b.WriteString("\n")
	if len(r.UsedBy) > 0 {
		b.WriteString(indent + "  used by " + useList(r.UsedBy, func(u RepoUse) string { return u.Repo }) + "\n")
	}
	if len(r.Uses) > 0 {
		b.WriteString(indent + "  uses " + useList(r.Uses, func(u RepoUse) string { return u.Uses }) + "\n")
	}
	return b.String()
}

// text is the whole map. Each dependency is written once, at the repository
// that is used: that is where one looks before changing it.
func (m repoMap) text(indent string) string {
	var b strings.Builder
	for _, r := range m {
		r.Uses = nil
		b.WriteString(r.lines(indent))
	}
	return b.String()
}

func (m repoMap) names(except func(string) bool) []string {
	var out []string
	for _, r := range m {
		if r.Here && !except(r.Name) {
			out = append(out, r.Name)
		}
	}
	return out
}

// writeRepos tells an agent which repositories there are: those around its
// task's, or for a project the whole map.
func (s *Store) writeRepos(ctx context.Context, b *strings.Builder, of []TaskRepo) {
	m, err := s.RepoMap(ctx)
	if err != nil || len(m) == 0 {
		return
	}
	if of == nil {
		b.WriteString("\nRepositories, and who uses them:\n" + m.text("  "))
	} else {
		mine := func(name string) bool {
			return slices.ContainsFunc(of, func(r TaskRepo) bool { return strings.EqualFold(r.Repo, name) })
		}
		b.WriteString("\nRepositories around this task's:\n")
		for _, r := range m {
			if mine(r.Name) {
				b.WriteString(r.lines("  "))
			}
		}
		if rest := m.names(mine); len(rest) > 0 {
			fmt.Fprintf(b, "  others: %s\n", strings.Join(rest, ", "))
		}
	}
	b.WriteString("  'iwork look <repo>' gives you any of them to read, at its newest main.\n")
}
