package main

import (
	"context"
	"database/sql"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type TaskBranch struct {
	Repo      string `json:"repo"`
	Branch    string `json:"branch"`
	Worktree  string `json:"worktree"`
	FirstSeen string `json:"first_seen"`
	LastSeen  string `json:"last_seen"`
	Current   bool   `json:"current"`
	Source    string `json:"source"`
}

// canonRepo is how task_branches names a repo: without its owner, in lower
// case, as GitHub compares names.
func canonRepo(repo string) string {
	return strings.ToLower(repoName(strings.TrimSpace(repo)))
}

func (s *Store) recordBranch(ctx context.Context, q execQuerier, taskID, repo, branch, worktree, source, at string) error {
	repo = canonRepo(repo)
	if repo == "" || branch == "" {
		return nil
	}
	_, err := q.ExecContext(ctx, `INSERT INTO task_branches(task_id, repo, branch, worktree, first_seen, last_seen, current, source)
		VALUES(?,?,?,?,?,?,1,?)
		ON CONFLICT(task_id, repo, branch) DO UPDATE SET current = 1, last_seen = excluded.last_seen,
			worktree = CASE WHEN excluded.worktree <> '' THEN excluded.worktree ELSE task_branches.worktree END`,
		taskID, repo, branch, worktree, at, at, source)
	return err
}

// TaskBranches lists a task's branches, those checked out first.
func (s *Store) TaskBranches(ctx context.Context, taskID string) ([]TaskBranch, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT repo, branch, worktree, first_seen, last_seen, current, source FROM task_branches
		WHERE task_id = ? ORDER BY repo, current DESC, last_seen DESC, branch`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TaskBranch
	for rows.Next() {
		var b TaskBranch
		if err := rows.Scan(&b.Repo, &b.Branch, &b.Worktree, &b.FirstSeen, &b.LastSeen, &b.Current, &b.Source); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// The scan reads at most this much of .git, HEAD and commondir; each is a line.
const maxGitFile = 4096

type fileSig struct{ mod, size int64 }

func sigOf(fi fs.FileInfo) fileSig { return fileSig{fi.ModTime().UnixNano(), fi.Size()} }

// A worktree as the last scan read it. branch is empty for a detached HEAD.
type worktreeSeen struct {
	git, head    fileSig
	headPath     string
	repo, branch string
}

// worktreeScan remembers what each worktree held, so a round that finds the
// .git and HEAD files unchanged reads nothing but their metadata.
type worktreeScan struct {
	mu   sync.Mutex
	seen map[string]worktreeSeen
}

func readSmall(path string) (string, bool) {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxGitFile {
		return "", false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	b := make([]byte, maxGitFile+1)
	n, _ := f.Read(b)
	if n == 0 || n > maxGitFile {
		return "", false
	}
	return strings.TrimSpace(string(b[:n])), true
}

// repoIdentity names the repository a git dir belongs to: a linked worktree's
// commondir points at the main repository's .git, whose folder is the repo;
// without one the git dir is the repository's own.
func repoIdentity(gitdir string) string {
	common := gitdir
	if c, ok := readSmall(filepath.Join(gitdir, "commondir")); ok && c != "" {
		if filepath.IsAbs(c) {
			common = c
		} else {
			common = filepath.Join(gitdir, c)
		}
	}
	common = filepath.Clean(common)
	if base := filepath.Base(common); base != ".git" {
		return strings.TrimSuffix(base, ".git")
	}
	return filepath.Base(filepath.Dir(common))
}

// readWorktree reads which repo and branch dir has checked out, without
// running git: dir/.git is a directory (a clone) or a "gitdir: " file (a
// worktree), and HEAD names the branch. prev is what the last round read.
func readWorktree(dir string, prev worktreeSeen, had bool) (worktreeSeen, bool) {
	gi, err := os.Lstat(filepath.Join(dir, ".git"))
	if err != nil {
		return worktreeSeen{}, false
	}
	cur := worktreeSeen{git: sigOf(gi)}
	same := had && prev.git == cur.git
	switch {
	case gi.IsDir():
		cur.headPath, cur.repo = filepath.Join(dir, ".git", "HEAD"), filepath.Base(dir)
	case !gi.Mode().IsRegular():
		return worktreeSeen{}, false
	case same:
		cur.headPath, cur.repo = prev.headPath, prev.repo
	default:
		line, ok := readSmall(filepath.Join(dir, ".git"))
		gitdir, found := strings.CutPrefix(line, "gitdir:")
		if gitdir = strings.TrimSpace(gitdir); !ok || !found || gitdir == "" {
			return worktreeSeen{}, false
		}
		if !filepath.IsAbs(gitdir) {
			gitdir = filepath.Join(dir, gitdir)
		}
		cur.headPath, cur.repo = filepath.Join(gitdir, "HEAD"), repoIdentity(gitdir)
	}
	cur.repo = strings.ToLower(cur.repo)
	if !ValidName(cur.repo) {
		return worktreeSeen{}, false
	}
	hi, err := os.Lstat(cur.headPath)
	if err != nil || !hi.Mode().IsRegular() {
		return worktreeSeen{}, false
	}
	cur.head = sigOf(hi)
	if same && prev.head == cur.head && prev.headPath == cur.headPath {
		cur.branch = prev.branch
		return cur, true
	}
	head, ok := readSmall(cur.headPath)
	if !ok {
		return worktreeSeen{}, false
	}
	cur.branch, _ = strings.CutPrefix(head, "ref: refs/heads/")
	if cur.branch == head {
		cur.branch = ""
	}
	return cur, true
}

type checkedOut struct{ repo, branch string }

// worktreesIn lists what the worktrees directly in a task folder have checked
// out, by repo and branch, with the folder each is in. ok is false when the
// folder cannot be read, which says nothing about its worktrees.
func (w *worktreeScan) worktreesIn(folder string, next map[string]worktreeSeen) (map[checkedOut]string, bool) {
	entries, err := os.ReadDir(folder)
	if err != nil {
		return nil, false
	}
	out := map[checkedOut]string{}
	for _, e := range entries {
		// A symlink could lead out of the task folder; a hidden folder is not a worktree.
		if strings.HasPrefix(e.Name(), ".") || !e.IsDir() || e.Type()&fs.ModeSymlink != 0 {
			continue
		}
		dir := filepath.Join(folder, e.Name())
		prev, had := w.seen[dir]
		cur, ok := readWorktree(dir, prev, had)
		if !ok {
			continue
		}
		next[dir] = cur
		k := checkedOut{cur.repo, cur.branch}
		if _, dup := out[k]; cur.branch != "" && !dup {
			out[k] = e.Name()
		}
	}
	return out, true
}

// ScanWorktrees records, for each live task whose folder is on this machine,
// the branches its worktrees have checked out: a new one is added, one no
// longer checked out stays with current = 0. A round that finds nothing
// changed writes nothing. It returns how many tasks changed.
func (s *Store) ScanWorktrees(ctx context.Context) (int, error) {
	type local struct{ id, project, path string }
	rows, err := s.db.QueryContext(ctx, `SELECT t.id, coalesce(t.project_id, ''), l.path FROM tasks t
		JOIN task_locations l ON l.task_id = t.id AND l.removed_at IS NULL
		WHERE t.status = 'active' AND l.server_id = ?`, s.Self)
	if err != nil {
		return 0, err
	}
	var tasks []local
	for rows.Next() {
		var t local
		if err := rows.Scan(&t.id, &t.project, &t.path); err != nil {
			rows.Close()
			return 0, err
		}
		tasks = append(tasks, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(tasks) == 0 {
		return 0, err
	}

	recorded := map[string]map[checkedOut]bool{}
	rows, err = s.db.QueryContext(ctx, `SELECT b.task_id, b.repo, b.branch FROM task_branches b
		JOIN task_locations l ON l.task_id = b.task_id AND l.removed_at IS NULL AND l.server_id = ?
		WHERE b.current = 1`, s.Self)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var id string
		var k checkedOut
		if err := rows.Scan(&id, &k.repo, &k.branch); err != nil {
			rows.Close()
			return 0, err
		}
		if recorded[id] == nil {
			recorded[id] = map[checkedOut]bool{}
		}
		recorded[id][k] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	s.scan.mu.Lock()
	defer s.scan.mu.Unlock()
	next := map[string]worktreeSeen{}
	type delta struct {
		task    local
		add     map[checkedOut]string
		dropped []checkedOut
	}
	var deltas []delta
	for _, t := range tasks {
		found, ok := s.scan.worktreesIn(t.path, next)
		if !ok {
			continue
		}
		d := delta{task: t, add: map[checkedOut]string{}}
		for k, wt := range found {
			if !recorded[t.id][k] {
				d.add[k] = wt
			}
		}
		for k := range recorded[t.id] {
			if _, still := found[k]; !still {
				d.dropped = append(d.dropped, k)
			}
		}
		if len(d.add) > 0 || len(d.dropped) > 0 {
			deltas = append(deltas, d)
		}
	}
	if len(deltas) == 0 {
		s.scan.seen = next
		return 0, nil
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		for _, d := range deltas {
			for k, wt := range d.add {
				if err := s.recordBranch(ctx, tx, d.task.id, k.repo, k.branch, wt, "scan", s.at()); err != nil {
					return err
				}
			}
			for _, k := range d.dropped {
				if _, err := tx.ExecContext(ctx, `UPDATE task_branches SET current = 0, last_seen = ? WHERE task_id = ? AND repo = ? AND branch = ?`,
					s.at(), d.task.id, k.repo, k.branch); err != nil {
					return err
				}
			}
			if err := s.change(ctx, tx, "task", d.task.project, d.task.id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	s.scan.seen = next
	return len(deltas), nil
}
