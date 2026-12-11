package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// 'iwork look' gives an agent any repository to read: one detached worktree per
// repository, at its newest main, shared by every task of this machine. It is
// never a place to work in: the next look throws away whatever was written.

const (
	lookRef   = "refs/iwork/look/head"
	lookFresh = 2 * time.Minute
)

// repoLocks keeps one job at a time on a repository's shared copy or a
// review's folder of it.
type repoLocks struct {
	mu sync.Mutex
	by map[string]*sync.Mutex
}

func (l *repoLocks) lock(key string) func() {
	l.mu.Lock()
	if l.by == nil {
		l.by = map[string]*sync.Mutex{}
	}
	m := l.by[key]
	if m == nil {
		m = &sync.Mutex{}
		l.by[key] = m
	}
	l.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// cloneOf is this machine's clone of a repository named as '-r' names it.
func (s *Server) cloneOf(name string) (dir, exact string, err error) {
	root := s.config.Assistant.RepoDir
	if root == "" {
		return "", "", invalidf("this server does not know where the repositories are (IWORK_REPO_DIR)")
	}
	names := cloneNames(root)
	for _, n := range names {
		if strings.EqualFold(n, repoName(strings.TrimSpace(name))) {
			return filepath.Join(root, n), n, nil
		}
	}
	return "", "", invalidf("there is no repository %q; they are %s", name, strings.Join(names, ", "))
}

var githubURLRe = regexp.MustCompile(`(?i)^(?:https?://(?:[^@/]+@)?github\.com/|ssh://git@github\.com/|git@github\.com:)([\w.-]+/[\w.-]+?)(?:\.git)?/?$`)

// originOf is where a clone came from, and its owner/name when that is GitHub.
func originOf(ctx context.Context, dir string) (url, slug string) {
	out, err := gitRead(ctx, dir, nil, "config", "--get", "remote.origin.url")
	if err != nil {
		return "", ""
	}
	url = strings.TrimSpace(string(out))
	if m := githubURLRe.FindStringSubmatch(url); m != nil {
		slug = m[1]
	}
	return url, slug
}

func (s *Server) githubRemote(slug string) string {
	if s.config.ReviewRemote != nil {
		return s.config.ReviewRemote(slug)
	}
	return "https://github.com/" + slug + ".git"
}

// newestMain fetches a repository's default branch into ref and returns its
// commit. Without its remote it is the newest the clone has, and note says so.
func (s *Server) newestMain(ctx context.Context, dir, ref string) (oid, note string, err error) {
	url, slug := originOf(ctx, dir)
	if slug != "" {
		url = s.githubRemote(slug)
	}
	err = errors.New("it has no remote")
	if url != "" {
		err = s.gitWrite(ctx, dir, "fetch", "--quiet", "--no-tags", "--no-recurse-submodules", "--no-write-fetch-head", url, "+HEAD:"+ref)
	}
	if err == nil {
		out, err := gitRead(ctx, dir, nil, "rev-parse", "--verify", ref+"^{commit}")
		return strings.TrimSpace(string(out)), "", err
	}
	if ctx.Err() != nil {
		return "", "", ctx.Err()
	}
	for _, r := range []string{"refs/remotes/origin/HEAD", "refs/remotes/origin/main", "refs/remotes/origin/master", "refs/heads/main", "refs/heads/master", "HEAD"} {
		if out, e := gitRead(ctx, dir, nil, "rev-parse", "--verify", "--quiet", r+"^{commit}"); e == nil {
			oid = strings.TrimSpace(string(out))
			return oid, "could not fetch it (" + err.Error() + "), so this is the newest this machine has", s.gitWrite(ctx, dir, "update-ref", ref, oid)
		}
	}
	return "", "", err
}

// checkoutAt makes at, a folder of this server's own, a detached worktree of
// dir on oid, exactly as git has it. What was there before is replaced, also
// when a checkout was cut short or the clone it belonged to is gone.
func (s *Server) checkoutAt(ctx context.Context, dir, at, oid string) error {
	if !ownFolder(s.config.LookDir, at) && !ownFolder(s.config.ReviewDir, at) {
		return fmt.Errorf("%s is not a folder iwork keeps copies in", at)
	}
	defer s.looks.lock("git " + dir)()
	if fi, err := os.Lstat(at); err == nil {
		if !fi.IsDir() {
			return fmt.Errorf("%s is in the way of a copy iwork keeps; remove it", at)
		}
		if worktreeOf(ctx, dir, at) && s.gitWrite(ctx, at, "checkout", "--quiet", "--force", "--detach", oid) == nil {
			return s.gitWrite(ctx, at, "clean", "-ffdxq")
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := os.RemoveAll(at); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
		return err
	}
	// --force twice: git may still have a worktree registered at this path.
	return s.gitWrite(ctx, dir, "worktree", "add", "--quiet", "--force", "--force", "--detach", at, oid)
}

// ownFolder is whether at is inside root, with no link on the way there that
// leads somewhere else.
func ownFolder(root, at string) bool {
	rel, err := filepath.Rel(root, at)
	if root == "" || err != nil || rel == "." || !filepath.IsLocal(rel) {
		return false
	}
	for p := filepath.Dir(at); len(p) > len(filepath.Clean(root)); p = filepath.Dir(p) {
		if fi, err := os.Lstat(p); err == nil && !fi.IsDir() {
			return false
		}
	}
	return true
}

// worktreeOf is whether at is the top of a linked worktree of the clone dir.
func worktreeOf(ctx context.Context, dir, at string) bool {
	if fi, err := os.Lstat(filepath.Join(at, ".git")); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	path := func(dir, what string) string {
		out, _ := gitRead(ctx, dir, nil, "rev-parse", "--path-format=absolute", what)
		return strings.TrimSpace(string(out))
	}
	return sameDir(path(at, "--show-toplevel"), at) && sameDir(path(at, "--git-common-dir"), path(dir, "--git-common-dir"))
}

func sameDir(a, b string) bool {
	x, err := os.Stat(a)
	y, err2 := os.Stat(b)
	return err == nil && err2 == nil && os.SameFile(x, y)
}

type lookedAt struct {
	Name, Path, OID, Date, Note string
}

// lookRepo brings a repository's shared copy to its newest main.
func (s *Server) lookRepo(ctx context.Context, name string) (lookedAt, error) {
	if s.config.LookDir == "" {
		return lookedAt{}, invalidf("this server keeps no copies to read")
	}
	dir, exact, err := s.cloneOf(name)
	if err != nil {
		return lookedAt{}, err
	}
	defer s.looks.lock(exact)()
	l := lookedAt{Name: exact, Path: filepath.Join(s.config.LookDir, exact)}
	s.lookMu.Lock()
	last := s.looked[exact]
	s.lookMu.Unlock()
	if time.Since(last.at) < lookFresh && isDir(l.Path) {
		l.OID, l.Note = last.oid, last.note
	} else if l.OID, l.Note, err = s.newestMain(ctx, dir, lookRef); err != nil {
		return l, err
	}
	if err := s.checkoutAt(ctx, dir, l.Path, l.OID); err != nil {
		return l, err
	}
	s.lookMu.Lock()
	if s.looked == nil {
		s.looked = map[string]lookSeen{}
	}
	if l.OID != last.oid || time.Since(last.at) >= lookFresh {
		s.looked[exact] = lookSeen{time.Now(), l.OID, l.Note}
	}
	s.lookMu.Unlock()
	l.Date = commitDate(ctx, dir, l.OID)
	return l, nil
}

type lookSeen struct {
	at        time.Time
	oid, note string
}

func commitDate(ctx context.Context, dir, oid string) string {
	out, _ := gitRead(ctx, dir, nil, "show", "-s", "--date=short", "--format=%cd", oid, "--")
	return strings.TrimSpace(string(out))
}

func (l lookedAt) String() string {
	s := fmt.Sprintf("%s\n  %s, main at %s of %s", l.Path, l.Name, shortOID(l.OID), cmp.Or(l.Date, "an unknown date"))
	if l.Note != "" {
		s += "; " + l.Note
	}
	return s + "\n"
}
