package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// A review can take another pull request after it started: one its comments
// caused, or one the operator sees belongs with it. It joins the others, its
// code checked out beside theirs, and the master reads it.

// addReviewPR records a pull request in a review: after its others, checked
// against every other open review, as a new one is.
func (s *Store) addReviewPR(ctx context.Context, id int64, ref PRRef) error {
	pr, err := s.PR(ctx, ref)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	account := s.ghAccounts(ctx)
	return s.reviewWrite(ctx, id, func(tx *sql.Tx) error {
		if e := otherReview(ctx, tx, id, ref); e != nil {
			return e
		}
		_, e := tx.ExecContext(ctx, `INSERT INTO code_review_prs(review_id, position, repo, number, title, author, own, base_ref)
			SELECT ?, coalesce(max(position), -1) + 1, ?, ?, ?, ?, ?, ? FROM code_review_prs WHERE review_id = ?`,
			id, ref.Repo, ref.Number, pr.Title, pr.Author, account[strings.ToLower(pr.Author)], pr.BaseRef, id)
		return e
	})
}

func otherReview(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id int64, ref PRRef) error {
	var other int64
	e := q.QueryRowContext(ctx, `SELECT c.id FROM code_reviews c JOIN code_review_prs p ON p.review_id = c.id
		WHERE p.repo = ? COLLATE NOCASE AND p.number = ? AND c.id != ? AND c.state NOT IN ('submitted', 'closed') LIMIT 1`, ref.Repo, ref.Number, id).Scan(&other)
	switch {
	case e == nil:
		return conflictf("%s is in review %d already; close that one first", ref, other)
	case errors.Is(e, sql.ErrNoRows):
		return nil
	}
	return e
}

// inOtherReview refuses a PR another open review has, before any work starts.
func (s *Store) inOtherReview(ctx context.Context, id int64, ref PRRef) error {
	return otherReview(ctx, s.db, id, ref)
}

func (s *Store) dropReviewPR(ctx context.Context, id int64, ref PRRef) {
	_ = s.reviewWrite(ctx, id, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM code_review_prs WHERE review_id = ? AND repo = ? AND number = ?`, id, ref.Repo, ref.Number)
		return err
	})
}

// markReadPR says the master has read a PR at its review's commits.
func (s *Store) markReadPR(ctx context.Context, id int64, ref PRRef) error {
	_, err := s.db.ExecContext(ctx, `UPDATE code_review_prs SET read_base = base_oid, read_head = head_oid WHERE review_id = ? AND repo = ? AND number = ?`, id, ref.Repo, ref.Number)
	return err
}

// canTakePR refuses what cannot join the review now.
func canTakePR(c CodeReview, ref PRRef) error {
	if c.State == "closed" {
		return invalidf("this review is closed")
	}
	if _, in := c.pr(ref.String()); in {
		return invalidf("%s is in this review already", ref)
	}
	if len(c.PRs) >= 12 {
		return invalidf("a review covers at most 12 pull requests")
	}
	return nil
}

// joinReview fetches a PR just added to a review and checks it out beside the
// others; on failure it leaves the review as it was.
func (s *Server) joinReview(ctx context.Context, id int64, ref PRRef) (ReviewPR, error) {
	p := ReviewPR{Repo: ref.Repo, Number: ref.Number}
	fail := func(err error) (ReviewPR, error) {
		s.store.dropReviewPR(context.WithoutCancel(ctx), id, ref)
		return p, err
	}
	v, err := s.viewPR(ctx, p)
	if err != nil {
		return fail(err)
	}
	dir, err := s.reviewRepo(ctx, ref.Repo)
	if err != nil {
		return fail(err)
	}
	if err := s.fetchPR(ctx, dir, id, &p, v); err != nil {
		return fail(err)
	}
	p.Title, p.Body, p.Author, p.BaseRef = v.Title, strings.ReplaceAll(v.Body, "\r\n", "\n"), v.Author.Login, v.BaseRefName
	p.Own = s.store.ghAccounts(ctx)[strings.ToLower(p.Author)]
	before, err := s.store.CodeReview(ctx, id)
	if err != nil {
		return fail(err)
	}
	if err := s.store.moveReview(ctx, id, []ReviewPR{p}, nil, nil); err != nil {
		return fail(err)
	}
	// From here it is in the review; what follows only puts its code on disk,
	// which a later read does again.
	c, err := s.store.CodeReview(ctx, id)
	if err != nil {
		return p, nil
	}
	s.dropMovedWorktrees(ctx, before, c)
	// Read beside the change until now, it is part of it from here.
	for _, r := range c.Repos {
		if r.PR == ref.Number && strings.EqualFold(r.Repo, ref.Repo) {
			_ = s.store.reviewWrite(ctx, id, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `DELETE FROM code_review_repos WHERE review_id = ? AND name = ? AND pr = ?`, id, r.Name, r.PR)
				return err
			})
		}
	}
	if c, err = s.store.CodeReview(ctx, id); err == nil {
		_ = s.reviewWorktrees(ctx, c)
	}
	return p, nil
}

// dropMovedWorktrees removes the checkouts of PRs whose folder another PR of
// their repository renamed, api/ becoming api-7/, so none is left behind.
func (s *Server) dropMovedWorktrees(ctx context.Context, before, after CodeReview) {
	for _, p := range before.PRs {
		was := before.folder(p)
		if was == after.folder(p) {
			continue
		}
		at := filepath.Join(s.reviewDir(before.ID), was)
		if !isDir(at) {
			continue
		}
		if dir, err := s.sourceDir(ctx, p); err == nil {
			_ = s.gitWrite(ctx, dir, "worktree", "remove", "--force", at)
		}
	}
}

// folders says where each PR's code is, for an agent whose folders changed.
func (c CodeReview) folders() string {
	var parts []string
	for _, p := range c.PRs {
		parts = append(parts, c.folder(p)+"/ is "+p.Short())
	}
	return strings.Join(parts, ", ")
}

// prRefIn reads a pull request as the operator or the master names it:
// owner/repo#12, its URL, or repo#12 for a repository iwork knows.
func (s *Server) prRefIn(ctx context.Context, c CodeReview, in string) (PRRef, error) {
	in = strings.TrimSpace(in)
	if m := prURLRe.FindStringSubmatch(in); m != nil {
		n, _ := strconv.Atoi(m[2])
		return PRRef{m[1], n}, nil
	}
	if m := fullPRRe.FindStringSubmatch(in); m != nil {
		n, _ := strconv.Atoi(m[2])
		return PRRef{m[1], n}, nil
	}
	name, num, ok := strings.Cut(in, "#")
	n, err := strconv.Atoi(num)
	if !ok || err != nil || n <= 0 || name == "" {
		return PRRef{}, invalidf("name the pull request as repo#number, owner/repo#number or its URL")
	}
	var found []string
	for _, p := range c.sources() {
		if strings.EqualFold(p.Name(), name) && p.Repo != "" && !slices.Contains(found, p.Repo) {
			found = append(found, p.Repo)
		}
	}
	switch len(found) {
	case 1:
		return PRRef{found[0], n}, nil
	case 0:
	default:
		return PRRef{}, invalidf("%s is %s; say which, as owner/repo#number", name, strings.Join(found, " or "))
	}
	if dir, _, err := s.cloneOf(name); err == nil {
		if _, slug := originOf(ctx, dir); slug != "" {
			return PRRef{slug, n}, nil
		}
	}
	return PRRef{}, invalidf("%s is not one of your repositories here; give it as owner/repo#number", name)
}

// reviewAddPR is the master's add_pr: the pull request joins at once, so it
// can be read in the same turn.
func reviewAddPR(s *Server, r *http.Request, raw json.RawMessage) (string, error) {
	var in struct{ PR string }
	if err := decodeArgs(raw, &in); err != nil {
		return "", err
	}
	t, c, err := s.turnReview(r)
	if err != nil {
		return "", err
	}
	ctx := context.WithoutCancel(r.Context())
	ref, err := s.prRefIn(ctx, c, in.PR)
	if err == nil {
		err = canTakePR(c, ref)
	}
	if err == nil {
		err = s.store.addReviewPR(ctx, t.reviewID, ref)
	}
	if err != nil {
		return "", err
	}
	p, err := s.joinReview(ctx, t.reviewID, ref)
	if err != nil {
		return "", invalidf("could not add %s: %v", ref, err)
	}
	// Read in this turn; one sent review has a new pull request to settle.
	_ = s.store.markReadPR(ctx, t.reviewID, ref)
	_, _ = s.store.moveCodeReview(ctx, t.reviewID, []string{"submitted"}, "ready", "")
	c, _ = s.store.CodeReview(ctx, t.reviewID)
	out := fmt.Sprintf("%s (%q by %s) is in this review now, checked out as %s/ at %s. Read it now as you read the others: its diff with read_diff, record its findings, and update the overview (set_overview) where it changes what the page says. The folders: %s.", p.Short(), p.Title, p.Author, c.folder(p), shortOID(p.HeadOID), c.folders())
	if tree, err := s.reviewTree(ctx, p); err == nil {
		out += fmt.Sprintf("\nIt changes %d files:\n", len(tree.Files))
		for i, f := range tree.Files {
			if i == 60 {
				out += fmt.Sprintf("  and %d more\n", len(tree.Files)-i)
				break
			}
			out += "  " + f.Path() + "\n"
		}
	}
	return out, nil
}

// uiReviewAddPR adds a pull request from the review's page; the master then
// reads it, as an update would.
func (s *Server) uiReviewAddPR(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	ctx := r.Context()
	c, err := s.store.CodeReview(ctx, id)
	if err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	page := fmt.Sprintf("/review/%d", id)
	ref, err := s.prRefIn(ctx, c, r.FormValue("pr"))
	if err == nil {
		err = canTakePR(c, ref)
	}
	if err == nil && (s.reviewDoing(id) != nil || !slices.Contains([]string{"ready", "submitted"}, c.State)) {
		err = invalidf("its agents are at work, or it has not been read yet; add it when they are done")
	}
	if err == nil {
		err = s.store.inOtherReview(ctx, id, ref)
	}
	if err != nil {
		refuse(w, r, http.StatusConflict, sentence(err.Error()), page)
		return
	}
	// Recorded inside the review's job, so no other job finds it half added.
	started := s.workReview(id, func(ctx context.Context) {
		bg := context.WithoutCancel(ctx)
		err := s.store.addReviewPR(ctx, id, ref)
		if err == nil {
			_, err = s.joinReview(ctx, id, ref)
		}
		if err != nil {
			_, _ = s.store.moveCodeReview(bg, id, []string{c.State}, c.State, sentence("Could not add "+ref.String()+": "+err.Error()))
			return
		}
		s.doUpdate(ctx, id, []PRRef{ref})
	})
	if !started {
		refuse(w, r, http.StatusConflict, "Its agents are at work; add it when they are done.", page)
		return
	}
	flash(w, r, "Adding "+ref.String()+": the master reads it next.")
	back(w, r, page)
}
