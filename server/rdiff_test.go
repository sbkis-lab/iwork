package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// rebuild applies a file's hunks to one side and returns the other.
func rebuild(from []byte, f *FileDiff, reverse bool) (string, error) {
	lines := strings.SplitAfter(string(from), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	var out strings.Builder
	at := 1
	copyTo := func(n int) error {
		for ; at < n; at++ {
			if at > len(lines) {
				return fmt.Errorf("line %d is past the end", at)
			}
			out.WriteString(lines[at-1])
		}
		return nil
	}
	gone, added := byte('-'), byte('+')
	if reverse {
		gone, added = added, gone
	}
	for _, h := range f.Hunks {
		start, n := h.OldStart, h.OldLines
		if reverse {
			start, n = h.NewStart, h.NewLines
		}
		if n == 0 {
			start++
		}
		if err := copyTo(start); err != nil {
			return "", err
		}
		for _, l := range h.Lines {
			text := l.Text
			if !l.NoEOL {
				text += "\n"
			}
			if l.Kind != added {
				num := l.Old
				if reverse {
					num = l.New
				}
				if num != at || at > len(lines) || lines[at-1] != text {
					return "", fmt.Errorf("line %d does not match its hunk's line %d", at, num)
				}
				at++
			}
			if l.Kind != gone {
				out.WriteString(text)
			}
		}
	}
	err := copyTo(len(lines) + 1)
	return out.String(), err
}

// checkDiff rebuilds every file of a diff both ways and compares it with git.
func checkDiff(t *testing.T, dir, base, head string) (files, opaque int) {
	t.Helper()
	ctx := context.Background()
	ds, err := gitDiff(ctx, dir, base, head)
	if err != nil {
		t.Errorf("%s..%s: %v", base, head, err)
		return
	}
	for _, f := range ds {
		files++
		if f.Opaque {
			opaque++
			continue
		}
		var old, new []byte
		if f.Old != "" {
			old, err = gitBlob(ctx, dir, base, f.Old)
		}
		if err == nil && f.New != "" {
			new, err = gitBlob(ctx, dir, head, f.New)
		}
		if err != nil {
			t.Errorf("%s: %v", f.Path(), err)
			continue
		}
		if got, err := rebuild(old, f, false); err != nil || got != string(new) {
			t.Errorf("%s..%s %s: the new file does not rebuild (%v)", base, head, f.Path(), err)
		}
		if got, err := rebuild(new, f, true); err != nil || got != string(old) {
			t.Errorf("%s..%s %s: the old file does not rebuild (%v)", base, head, f.Path(), err)
		}
	}
	return files, opaque
}

type testRepo struct {
	t   *testing.T
	dir string
}

func newTestRepo(t *testing.T) testRepo {
	t.Helper()
	r := testRepo{t, t.TempDir()}
	r.git("init", "-q", "-b", "main")
	return r
}

func (r testRepo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", r.dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "core.autocrlf=false"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit writes the files (an empty body with a "!" name deletes) and commits.
func (r testRepo) commit(files map[string]string) string {
	r.t.Helper()
	for name, body := range files {
		if gone, ok := strings.CutPrefix(name, "!"); ok {
			if err := os.Remove(filepath.Join(r.dir, gone)); err != nil {
				r.t.Fatal(err)
			}
			continue
		}
		writeFiles(r.t, r.dir, map[string]string{name: body})
	}
	r.git("add", "-A")
	r.git("commit", "-q", "--allow-empty", "-m", "change")
	return r.git("rev-parse", "HEAD")
}

func TestDiffRebuildsBothSides(t *testing.T) {
	r := newTestRepo(t)
	long := strings.Repeat("line\n", 40)
	base := r.commit(map[string]string{
		"plain.go": "a\nb\nc\nd\ne\nf\ng\nh\ni\nj\nk\nl\n", "crlf.txt": "one\r\ntwo\r\nthree\r\n", "noeol.txt": "x\ny", "gain.txt": "x\ny\n",
		"gone.txt": "bye\n", "old name.txt": long + "end\n", "empty.txt": "", "fill.txt": "", "bin.dat": "a\x00b", "dashes.sql": "-- a\n-- b\n++ c\n",
		"blank.txt": "\n\n\n", "þýðing.md": "halló\n", "lone\tcr.txt": "a\rb\n", "quote\"d.txt": "q\n", "diff.txt": "diff --git a/x b/x\n@@ -1 +1 @@\n", "link": "target\n",
	})
	if err := os.Remove(filepath.Join(r.dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("plain.go", filepath.Join(r.dir, "link")); err != nil {
		t.Fatal(err)
	}
	head := r.commit(map[string]string{
		"plain.go": "a\nB\nc\nd\ne\nf\ng\nh\ni\nj\nK\nl\nm\n", "crlf.txt": "one\r\n2\r\nthree\n", "noeol.txt": "x\ny\n", "gain.txt": "x\ny",
		"!gone.txt": "", "!old name.txt": "", "new name.txt": long + "END", "fill.txt": "now\n", "!empty.txt": "", "bin.dat": "a\x00c", "dashes.sql": "-- b\n--- c\n++ c\n+++ d\n",
		"blank.txt": "\n\nx\n\n", "þýðing.md": "halló heimur\n", "lone\tcr.txt": "a\rc\n", "quote\"d.txt": "Q\n", "added.txt": "n\n", "diff.txt": "@@ -1 +1 @@\ndiff --git a/y b/y\n", "nothing.txt": "",
	})
	// None of the operator's diff settings may reach the parser.
	for k, v := range map[string]string{"diff.noprefix": "true", "diff.external": "false", "diff.mnemonicPrefix": "true", "color.ui": "always", "diff.context": "0", "diff.suppressBlankEmpty": "true", "diff.interHunkContext": "9"} {
		r.git("config", k, v)
	}
	files, opaque := checkDiff(t, r.dir, base, head)
	if files != 17 || opaque != 2 {
		t.Errorf("%d files, %d opaque", files, opaque)
	}
	ds, err := gitDiff(context.Background(), r.dir, base, head)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range ds {
		switch f.Path() {
		case "new name.txt":
			if f.Status != "R" || f.Old != "old name.txt" {
				t.Errorf("rename: %+v", f)
			}
		case "plain.go":
			if len(f.Hunks) != 2 || !f.anchor(2, false) || !f.anchor(2, true) || f.anchor(6, false) || f.anchor(0, true) || f.hunkRanges() != "1-5, 8-13" {
				t.Errorf("plain.go: %d hunks, %s", len(f.Hunks), f.hunkRanges())
			}
		}
	}
}

// TestDiffHistory runs the same check over a real repository's history: set
// IWORK_DIFF_REPO to one, and IWORK_DIFF_COMMITS to how many (200).
func TestDiffHistory(t *testing.T) {
	dir, n := os.Getenv("IWORK_DIFF_REPO"), envOr("IWORK_DIFF_COMMITS", "200")
	if dir == "" {
		t.Skip("IWORK_DIFF_REPO is not set")
	}
	out, err := gitRead(context.Background(), dir, nil, "log", "--first-parent", "--min-parents=1", "--format=%H %P", "-n", n, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	files, opaque, commits := 0, 0, 0
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		ids := strings.Fields(l)
		a, b := checkDiff(t, dir, ids[1], ids[0])
		files, opaque, commits = files+a, opaque+b, commits+1
	}
	t.Logf("%d commits, %d files, %d with no text diff", commits, files, opaque)
}
