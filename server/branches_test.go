package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// linkedWorktree lays out dir as git does for 'git worktree add': a .git file
// naming the main repository's .git/worktrees/<name>, which holds HEAD and a
// commondir pointing back at that .git. rel writes the gitdir relative to dir.
func linkedWorktree(t *testing.T, main, dir, branch string, rel bool) {
	t.Helper()
	gitdir := filepath.Join(main, ".git", "worktrees", filepath.Base(dir))
	writeFiles(t, gitdir, map[string]string{"HEAD": "ref: refs/heads/" + branch + "\n", "commondir": "../..\n"})
	ref := gitdir
	if rel {
		var err error
		if ref, err = filepath.Rel(dir, gitdir); err != nil {
			t.Fatal(err)
		}
	}
	writeFiles(t, dir, map[string]string{".git": "gitdir: " + ref + "\n"})
}

func branchRows(t *testing.T, s *Store, taskID string) map[string]TaskBranch {
	t.Helper()
	bs, err := s.TaskBranches(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]TaskBranch{}
	for _, b := range bs {
		out[b.Repo+" "+b.Branch] = b
	}
	return out
}

func totalChanges(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT total_changes()`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestScanFindsEachWorktreesRepoAndBranch(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	root := t.TempDir()
	main := filepath.Join(root, "repos", "rent-api")
	folder := filepath.Join(root, "tasks", "feat-x")
	linkedWorktree(t, main, filepath.Join(folder, "rent-api"), "feat/x", false)
	linkedWorktree(t, main, filepath.Join(folder, "rent-api-2"), "feat/other", true)
	writeFiles(t, folder, map[string]string{
		"Web/.git/HEAD":     "ref: refs/heads/feat/x\n",
		"loose/notes.md":    "not a worktree\n",
		"broken/.git":       "nonsense\n",
		"missing/.git":      "gitdir: " + filepath.Join(root, "nowhere") + "\n",
		"huge/.git":         "gitdir: " + strings.Repeat("x", 5000) + "\n",
		".hidden/.git/HEAD": "ref: refs/heads/hidden\n",
	})
	linkedWorktree(t, main, filepath.Join(folder, "detached"), "x", false)
	writeFiles(t, filepath.Join(main, ".git", "worktrees", "detached"), map[string]string{"HEAD": "0123456789abcdef0123456789abcdef01234567\n"})
	outside := filepath.Join(root, "elsewhere", "api")
	linkedWorktree(t, main, outside, "feat/outside", false)
	if err := os.Symlink(outside, filepath.Join(folder, "escape")); err != nil {
		t.Fatal(err)
	}
	task, err := s.CreateTask(ctx, NewTask{Name: "feat-x", Branch: "feat/x", Path: folder, Repos: []TaskRepo{{Repo: "rent-api", Branch: "feat/x"}}})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := s.ScanWorktrees(ctx); err != nil || n != 1 {
		t.Fatalf("scan: %d %v", n, err)
	}
	got := branchRows(t, s, task.ID)
	want := map[string]string{"rent-api feat/x": "cli rent-api", "rent-api feat/other": "scan rent-api-2", "web feat/x": "scan Web"}
	if len(got) != len(want) {
		t.Fatalf("rows: %+v", got)
	}
	for k, v := range want {
		if b, ok := got[k]; !ok || !b.Current || b.Source+" "+b.Worktree != v {
			t.Errorf("%s: %+v, want current, %s", k, b, v)
		}
	}

	before, changes := totalChanges(t, s), changesOf(t, s, "task")
	if n, err := s.ScanWorktrees(ctx); err != nil || n != 0 {
		t.Fatalf("a second scan: %d %v", n, err)
	}
	if totalChanges(t, s) != before || changesOf(t, s, "task") != changes || len(branchRows(t, s, task.ID)) != 3 {
		t.Fatal("a scan that finds nothing new writes nothing")
	}

	writeFiles(t, filepath.Join(main, ".git", "worktrees", "rent-api-2"), map[string]string{"HEAD": "ref: refs/heads/feat/third\n"})
	if err := os.RemoveAll(filepath.Join(folder, "Web")); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ScanWorktrees(ctx); err != nil || n != 1 {
		t.Fatalf("after a checkout: %d %v", n, err)
	}
	got = branchRows(t, s, task.ID)
	if len(got) != 4 || got["rent-api feat/other"].Current || !got["rent-api feat/third"].Current || got["web feat/x"].Current || !got["rent-api feat/x"].Current {
		t.Fatalf("a branch no longer checked out stays, not current: %+v", got)
	}
}

func TestScanSkipsAWorktreeWhoseHeadIsUnchanged(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	root := t.TempDir()
	folder := filepath.Join(root, "feat-y")
	head := filepath.Join(folder, "api", ".git", "HEAD")
	writeFiles(t, folder, map[string]string{"api/.git/HEAD": "ref: refs/heads/feat/aaaa\n"})
	task, err := s.CreateTask(ctx, NewTask{Name: "feat-y", Branch: "feat/aaaa", Path: folder})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ScanWorktrees(ctx); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(head)
	writeFiles(t, folder, map[string]string{"api/.git/HEAD": "ref: refs/heads/feat/bbbb\n"})
	if err := os.Chtimes(head, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.ScanWorktrees(ctx); n != 0 {
		t.Fatal("a HEAD with the same time and size was read again")
	}
	if err := os.Chtimes(head, fi.ModTime().Add(time.Second), fi.ModTime().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.ScanWorktrees(ctx); n != 1 || !branchRows(t, s, task.ID)["api feat/bbbb"].Current {
		t.Fatalf("a touched HEAD is read: %+v", branchRows(t, s, task.ID))
	}
}

func TestBranchesAreOneRowWhateverTheCase(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	folder := filepath.Join(t.TempDir(), "feat-z")
	linkedWorktree(t, filepath.Join(filepath.Dir(folder), "repos", "Rent-API"), filepath.Join(folder, "Rent-API"), "feat/z", false)
	task, err := s.CreateTask(ctx, NewTask{Name: "feat-z", Branch: "feat/z", Path: folder, Repos: []TaskRepo{{Repo: "Rent-API", Branch: "feat/z"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddRepos(ctx, task.ID, []TaskRepo{{Repo: "rent-api", Branch: "feat/z"}}, ""); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := s.ScanWorktrees(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := branchRows(t, s, task.ID); len(got) != 1 || got["rent-api feat/z"].Source != "cli" {
		t.Fatalf("one row: %+v", got)
	}
	if _, err := s.db.Exec(`INSERT INTO task_branches(task_id, repo, branch, first_seen, last_seen, source) VALUES(?, 'Rent-API', 'x', '', '', 'cli')`, task.ID); err == nil {
		t.Fatal("the table takes a repo name that is not lower case")
	}
	if err := s.RemoveRepos(ctx, task.ID, []string{"Rent-API"}, ""); err != nil {
		t.Fatal(err)
	}
	if got := branchRows(t, s, task.ID); got["rent-api feat/z"].Current {
		t.Fatalf("a removed repo's branch is not current: %+v", got)
	}
}

func makeScanTasks(t testing.TB, s *Store, tasks, repos int) {
	ctx := context.Background()
	root := t.TempDir()
	for i := 0; i < tasks; i++ {
		name := fmt.Sprintf("feat-%03d", i)
		folder := filepath.Join(root, "tasks", name)
		var rs []TaskRepo
		for j := 0; j < repos; j++ {
			repo := fmt.Sprintf("repo%d", j)
			gitdir := filepath.Join(root, "repos", repo, ".git", "worktrees", name)
			for path, body := range map[string]string{
				filepath.Join(gitdir, "HEAD"):            "ref: refs/heads/feat/" + name + "\n",
				filepath.Join(gitdir, "commondir"):       "../..\n",
				filepath.Join(folder, repo, ".git"):      "gitdir: " + gitdir + "\n",
				filepath.Join(folder, repo, "README.md"): "x\n",
			} {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			rs = append(rs, TaskRepo{Repo: repo, Branch: "feat/" + name})
		}
		if _, err := s.CreateTask(ctx, NewTask{Name: name, Branch: "feat/" + name, Path: folder, Repos: rs}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAQuietScanOfManyTasksWritesNothing(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	makeScanTasks(t, s, 50, 3)
	if n, err := s.ScanWorktrees(ctx); err != nil || n != 0 {
		t.Fatalf("what the CLI reported is what the scan finds: %d %v", n, err)
	}
	before, changes := totalChanges(t, s), changesOf(t, s, "task")
	for i := 0; i < 3; i++ {
		if n, err := s.ScanWorktrees(ctx); err != nil || n != 0 {
			t.Fatal(n, err)
		}
	}
	var rows int
	_ = s.db.QueryRow(`SELECT count(*) FROM task_branches`).Scan(&rows)
	if totalChanges(t, s) != before || changesOf(t, s, "task") != changes || rows != 150 {
		t.Fatalf("quiet rounds wrote: %d rows, %d -> %d changes", rows, before, totalChanges(t, s))
	}
}

func BenchmarkQuietScan50Tasks3Worktrees(b *testing.B) {
	ctx := context.Background()
	dir := b.TempDir()
	s, err := OpenStore(filepath.Join(dir, "iwork.db"), nil)
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Register(ctx, filepath.Join(dir, "state"), ""); err != nil {
		b.Fatal(err)
	}
	makeScanTasks(b, s, 50, 3)
	if _, err := s.ScanWorktrees(ctx); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if n, err := s.ScanWorktrees(ctx); err != nil || n != 0 {
			b.Fatal(n, err)
		}
	}
}

func TestTheTaskPageShowsEachBranchWithItsPRs(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	task, err := s.CreateTask(ctx, NewTask{Name: "feat-x", Branch: "feat/x", Repos: []TaskRepo{{Repo: "api", Branch: "feat/x"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.recordBranch(ctx, s.db, task.ID, "api", "feat/older", "api-2", "scan", s.at()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE task_branches SET current = 0 WHERE branch = 'feat/older'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertPRs(ctx, []PullRequest{{Repo: "acme/api", Number: 8, Title: "Older work", State: "merged", HeadRef: "feat/older",
		Checks: "none", Review: "none", CreatedAt: "2999-01-01T00:00:00Z"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LinkPRsByBranch(ctx); err != nil {
		t.Fatal(err)
	}
	code, page := c.do("GET", "/t/"+task.ID, nil, nil)
	card := page[strings.Index(page, `id="repos"`):]
	card = card[:strings.Index(card, "</section>")]
	cur, past := strings.Index(card, ">feat/x</code>"), strings.Index(card, `class="branch-line past"`)
	if code != 200 || cur < 0 || past < cur || !strings.Contains(card[past:], "Older work") {
		t.Fatalf("%d: %s", code, card)
	}
}

func TestRepoCardsNestPRsUnderTheirBranch(t *testing.T) {
	task := Task{Branch: "feat/x", Repos: []TaskRepo{{Repo: "API", Branch: "feat/x"}, {Repo: "web", Branch: "feat/x"}}}
	branches := []TaskBranch{
		{Repo: "api", Branch: "feat/x", Current: true}, {Repo: "api", Branch: "feat/old"},
		{Repo: "web", Branch: "feat/x", Current: true}, {Repo: "docs", Branch: "feat/docs", Current: true},
	}
	prs := []PullRequest{
		{Repo: "acme/api", Number: 1, HeadRef: "feat/x"}, {Repo: "acme/Api", Number: 2, HeadRef: "feat/old"},
		{Repo: "acme/api", Number: 3, HeadRef: "someone-else"}, {Repo: "acme/other", Number: 4, HeadRef: "feat/x"},
	}
	cards, other := repoCards(task, branches, plainRows(prs))
	if len(cards) != 3 || cards[0].Repo != "API" || cards[2].Repo != "docs" {
		t.Fatalf("cards: %+v", cards)
	}
	api := cards[0]
	if len(api.Branches) != 2 || !api.Branches[0].Current || api.Branches[0].PRs[0].Number != 1 || api.Branches[1].PRs[0].Number != 2 ||
		len(api.PRs) != 1 || api.PRs[0].Number != 3 {
		t.Fatalf("api: %+v", api)
	}
	if len(other) != 1 || other[0].Number != 4 {
		t.Fatalf("other: %+v", other)
	}
}
