package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	s, err := OpenStore(filepath.Join(dir, "iwork.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if _, err := s.Register(context.Background(), filepath.Join(dir, "state"), ""); err != nil {
		t.Fatal(err)
	}
	return s
}

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		full := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// fakeWorktree makes dir look like a git worktree on branch, the way
// worktreeBranch reads one: a .git file pointing at a gitdir with a HEAD.
func fakeWorktree(t *testing.T, dir, branch string) {
	t.Helper()
	gitdir := filepath.Join(filepath.Dir(dir), ".gitdirs", filepath.Base(dir))
	writeFiles(t, gitdir, map[string]string{"HEAD": "ref: refs/heads/" + branch + "\n"})
	writeFiles(t, dir, map[string]string{".git": "gitdir: " + gitdir + "\n", "main.go": "package main\n"})
}

// writeFixture is a projects and tasks tree shaped like real ones.
func writeFixture(t *testing.T) (projects, tasks string) {
	t.Helper()
	root := t.TempDir()
	projects = filepath.Join(root, "projects")
	tasks = filepath.Join(root, "tasks")
	p := filepath.Join(projects, "billing")
	writeFiles(t, p, map[string]string{
		"PROJECT.md": "# billing\n\nRoll out paid plans.\n\n## Where we are\n\nEarly.\n",
		"LOG.md": "# Log — billing\n\nAppend-only, one line per entry.\n" +
			"- 2026-08-25  feat-old  decision: date-only entries predate minute stamps\n" +
			"- 2026-09-22 14:59  unknown  decision: spec converted to markdown\n" +
			"- 2026-09-22 15:11  feat-two  shipped: https://github.com/example/repo/pull/1\n" +
			"- 2026-09-22 15:12  feat-two  note: Hvítibjörn trial lapsed before approval\n" +
			"this line is not an entry at all\n" +
			"- 2026-09-23 09:00  feat-one  checkpoint: condensed\n",
		"TODO.md": "# Todo — billing\n\n" +
			"- [ ] (t0000aaaa) open one — from feat-one, 2026-09-22 16:06\n" +
			"- [x] (t0000bbbb) closed one — from unknown, 2026-09-22 16:07\n" +
			"- [-] (t0000cccc) Supersedes t0000aaaa: dropped one — from feat-two, 2026-09-23 10:00\n" +
			"- [ ] (t0000dddd) written by hand without a source\n" +
			"- [ ] (t1234abcd) prefix twin one — from feat-one, 2026-09-24 10:00\n" +
			"- [ ] (t1234abce) prefix twin two — from feat-one, 2026-09-24 10:01\n",
		"history.tsv": "# timestamp\tevent\ttask\trepos\tref\tnote\n" +
			"2026-09-22T14:52:29+0000\topened\tfeat-one\tapi,web\tfeat/one\t\n" +
			"2026-09-23T10:00:00+0000\topened\tfeat-two\tapi\tfeat-two\tfrom=feat/one\n" +
			"2026-09-24T10:00:00+0000\tclosed\tfeat-one\t\t\t\n" +
			"2026-09-25T10:00:00+0000\topened\tfeat-one\tapi\tfeat/one-again\t\n",
		"agents.tsv": "# timestamp\tevent\ttask\tsession\tpid\tpane\ttranscript\n" +
			"2026-09-22T14:52:31+0000\tregistered\tfeat-one\tsess-1\t1\t%1\t/tmp/t1.jsonl\n" +
			"# timestamp\tevent\ttask\tsession\tpid\tpane\ttranscript\trole\treason\n" +
			"2026-09-22T14:54:42+0000\tregistered\t\tsess-m\t\t%2\t/tmp/m.jsonl\tmaster\t\n" +
			"2026-09-22T15:54:42+0000\tended\tfeat-one\tsess-1\t1\t%1\t/tmp/t1.jsonl\ttask\tother\n",
		"inbox.tsv":     "# timestamp\tevent\tid\n2026-08-27T09:11:08+0000\tsent\tm1\n",
		"AGENTS.md":     "# a master's own instructions, written by hand\n",
		"notes/plan.md": "# Plan\n\nSteps.\n",
		"notes/master-handoff-2026-10-01-1200.md": "# Handoff\n\nWhere things stand.\n",
		"notes/billing_rules/spec.md":             "spec\n",
		"notes/diagram.png":                       "\x89PNG\r\n\x1a\n\x00\x00binary",
		"notes/.keep":                             "",
		".DS_Store":                               "junk",
		".lock/pid":                               "123",
		".env":                                    "SECRET=1",
		"tmux-client-1.log":                       "noise",
	})
	if err := os.Symlink("/etc", filepath.Join(p, "notes", "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projects, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}

	two := filepath.Join(tasks, "feat-two")
	fakeWorktree(t, filepath.Join(two, "api"), "feat-two")
	writeFiles(t, two, map[string]string{
		"BRIEF.md":    "# Brief\n\nDo the thing.\n",
		"report.md":   "found it\n",
		"CLAUDE.md":   "generated before the server\n",
		"notes/q.sql": "select 1;\n",
	})
	if err := os.Symlink(p, filepath.Join(two, ".project")); err != nil {
		t.Fatal(err)
	}
	one := filepath.Join(tasks, "feat-one")
	fakeWorktree(t, filepath.Join(one, "api"), "feat/one-again")
	if err := os.Symlink(p, filepath.Join(one, ".project")); err != nil {
		t.Fatal(err)
	}
	loose := filepath.Join(tasks, "fix-alone")
	fakeWorktree(t, filepath.Join(loose, "web"), "fix/alone")
	writeFiles(t, loose, map[string]string{"plan.md": "loose plan\n"})
	return projects, tasks
}

func fixedClock(s *Store) {
	s.now = func() time.Time { return time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC) }
}
