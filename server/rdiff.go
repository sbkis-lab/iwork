package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// The code a review shows is read from git, never from an agent: a diff of two
// commits parsed line by line, and the files on either side of it. Splitting is
// on "\n" alone, so a line keeps its "\r" and the two files can be rebuilt byte
// for byte from the diff (TestDiffRebuildsBothSides).

// DiffLine is one line of a hunk: Kind is ' ', '+' or '-', Old and New its
// number on the side it exists on, 0 on the other.
type DiffLine struct {
	Kind     byte
	Old, New int
	Text     string
	// NoEOL is a file's last line with no newline after it.
	NoEOL bool
}

type DiffHunk struct {
	OldStart, OldLines, NewStart, NewLines int
	Lines                                  []DiffLine
}

// FileDiff is one file's change. Status is git's letter: A, D, M, R, C or T.
// Opaque files have no hunks: binary, a submodule, or marked so by the
// repository's .gitattributes.
type FileDiff struct {
	Status         string
	Old, New       string
	OldOID, NewOID string
	Opaque         bool
	Adds, Dels     int
	Hunks          []DiffHunk
}

// Path is the file's name now, or the name it had when it is gone.
func (f *FileDiff) Path() string {
	if f.New != "" {
		return f.New
	}
	return f.Old
}

const (
	gitReadTimeout = 2 * time.Minute
	maxGitOutput   = 200 << 20
)

// gitRead runs a read-only git command in dir, deaf to the operator's own git
// config: an external diff tool, a renamed prefix or a pager changes nothing.
func gitRead(ctx context.Context, dir string, stdin []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, gitReadTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir, "--no-pager", "-c", "core.quotePath=false", "-c", "diff.suppressBlankEmpty=false"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var errb bytes.Buffer
	buf := &capWriter{max: maxGitOutput + 1}
	cmd.Stdout, cmd.Stderr = buf, &errb
	err := cmd.Run()
	out := buf.buf.Bytes()
	if len(out) > maxGitOutput {
		return nil, fmt.Errorf("git %s: more than %d MB, too much to show", args[0], maxGitOutput>>20)
	}
	if err != nil {
		if msg := strings.TrimSpace(errb.String()); msg != "" {
			return out, fmt.Errorf("git %s: %s", args[0], lastLine(msg))
		}
		return out, fmt.Errorf("git %s: %w", args[0], err)
	}
	return out, nil
}

var diffFlags = []string{"-M", "--no-color", "--no-ext-diff", "--no-textconv", "--no-relative", "--src-prefix=a/", "--dst-prefix=b/",
	"--full-index", "--submodule=short", "--ignore-submodules=none", "--diff-algorithm=myers", "--indent-heuristic", "-O/dev/null"}

// gitDiff is what changed between two commits. Names come from the NUL-separated
// list and hunks from the patch, which git writes in the same order, so no name
// is ever parsed out of a patch header.
func gitDiff(ctx context.Context, dir, base, head string) ([]*FileDiff, error) {
	raw, err := gitRead(ctx, dir, nil, append(append([]string{"diff", "--raw", "-z"}, diffFlags...), base, head, "--")...)
	if err != nil {
		return nil, err
	}
	files, err := parseRawDiff(raw)
	if err != nil {
		return nil, err
	}
	patch, err := gitRead(ctx, dir, nil, append(append([]string{"diff", "-p", "-U3", "--inter-hunk-context=0"}, diffFlags...), base, head, "--")...)
	if err != nil {
		return nil, err
	}
	return files, parsePatch(patch, files)
}

func parseRawDiff(raw []byte) ([]*FileDiff, error) {
	var out []*FileDiff
	fields := strings.Split(string(raw), "\x00")
	for i := 0; i < len(fields) && fields[i] != ""; {
		// ":100644 100644 <oid> <oid> M", then one name, or two for R and C.
		meta := strings.Fields(strings.TrimPrefix(fields[i], ":"))
		if len(meta) != 5 || i+1 >= len(fields) {
			return nil, fmt.Errorf("git listed a change iwork cannot read: %q", fields[i])
		}
		f := &FileDiff{Status: meta[4][:1], OldOID: meta[2], NewOID: meta[3]}
		i++
		switch f.Status {
		case "A":
			f.New = fields[i]
		case "D":
			f.Old = fields[i]
		case "R", "C":
			if i+1 >= len(fields) {
				return nil, errors.New("git listed a rename with one name")
			}
			f.Old, f.New = fields[i], fields[i+1]
			i++
		default:
			f.Old, f.New = fields[i], fields[i]
		}
		i++
		out = append(out, f)
	}
	return out, nil
}

// parsePatch reads the patch's hunks into files. Every line of a hunk starts
// with a space, a sign or a backslash, so a section can only begin where
// "diff --git" does. A type change (a file become a link) is two sections.
func parsePatch(patch []byte, files []*FileDiff) error {
	lines := strings.Split(string(patch), "\n")
	at, second := -1, false
	var f *FileDiff
	for i := 0; i < len(lines); i++ {
		l := lines[i]
		switch {
		case strings.HasPrefix(l, "diff --git "):
			if f != nil && f.Status == "T" && !second {
				second, f.Opaque = true, true
				continue
			}
			second = false
			if at++; at >= len(files) {
				return errors.New("git's patch has more files than its list")
			}
			f = files[at]
		case f == nil || second || (f.Status == "T" && strings.HasPrefix(l, "@@ ")):
			continue
		case strings.HasPrefix(l, "Binary files ") || strings.HasPrefix(l, "GIT binary patch"):
			f.Opaque = true
		case strings.HasPrefix(l, "@@ "):
			h, err := parseHunkHeader(l)
			if err != nil {
				return err
			}
			old, new := h.OldStart, h.NewStart
			for oldLeft, newLeft := h.OldLines, h.NewLines; oldLeft > 0 || newLeft > 0; {
				if i++; i >= len(lines) {
					return fmt.Errorf("%s: a hunk ends early", f.Path())
				}
				if lines[i] == "" {
					return fmt.Errorf("%s: a hunk has a line with no sign", f.Path())
				}
				d := DiffLine{Kind: lines[i][0], Text: lines[i][1:]}
				switch d.Kind {
				case ' ':
					d.Old, d.New = old, new
					old, new, oldLeft, newLeft = old+1, new+1, oldLeft-1, newLeft-1
				case '-':
					d.Old = old
					old, oldLeft = old+1, oldLeft-1
					f.Dels++
				case '+':
					d.New = new
					new, newLeft = new+1, newLeft-1
					f.Adds++
				case '\\':
					// "No newline at end of file", about the line before it.
					if n := len(h.Lines); n > 0 {
						h.Lines[n-1].NoEOL = true
					}
					continue
				default:
					return fmt.Errorf("%s: a hunk has a line starting %q", f.Path(), d.Kind)
				}
				h.Lines = append(h.Lines, d)
			}
			if i+1 < len(lines) && strings.HasPrefix(lines[i+1], "\\ ") {
				h.Lines[len(h.Lines)-1].NoEOL = true
				i++
			}
			f.Hunks = append(f.Hunks, h)
		}
	}
	if at != len(files)-1 {
		return fmt.Errorf("git listed %d changed files and its patch has %d", len(files), at+1)
	}
	return nil
}

func parseHunkHeader(l string) (DiffHunk, error) {
	var h DiffHunk
	parts := strings.Fields(l)
	if len(parts) < 4 || parts[0] != "@@" || parts[3] != "@@" {
		return h, fmt.Errorf("not a hunk header: %q", l)
	}
	side := func(s, sign string) (int, int, error) {
		rest, ok := strings.CutPrefix(s, sign)
		if !ok {
			return 0, 0, fmt.Errorf("not a hunk header: %q", l)
		}
		a, b, two := strings.Cut(rest, ",")
		start, err := strconv.Atoi(a)
		n := 1
		if err == nil && two {
			n, err = strconv.Atoi(b)
		}
		return start, n, err
	}
	var err error
	if h.OldStart, h.OldLines, err = side(parts[1], "-"); err != nil {
		return h, err
	}
	h.NewStart, h.NewLines, err = side(parts[2], "+")
	return h, err
}

// fileLines splits a file the way a diff counts its lines; a file that ends in
// a newline has no empty line after it.
func fileLines(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// gitBlob is a file at a commit.
func gitBlob(ctx context.Context, dir, commit, path string) ([]byte, error) {
	return gitRead(ctx, dir, nil, "cat-file", "blob", commit+":"+path)
}

// gitBlobs reads many blobs by id in one git process: starting one per file is
// most of what reading a large change costs. A missing id is left out.
func gitBlobs(ctx context.Context, dir string, oids []string) (map[string][]byte, error) {
	out, err := gitRead(ctx, dir, []byte(strings.Join(oids, "\n")+"\n"), "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	got := map[string][]byte{}
	for len(out) > 0 {
		nl := bytes.IndexByte(out, '\n')
		if nl < 0 {
			break
		}
		head := strings.Fields(string(out[:nl]))
		out = out[nl+1:]
		if len(head) != 3 {
			continue
		}
		n, err := strconv.Atoi(head[2])
		if err != nil || n > len(out) {
			return got, fmt.Errorf("git cat-file cut %s short", head[0])
		}
		if head[1] == "blob" {
			got[head[0]] = out[:n:n]
		}
		out = bytes.TrimPrefix(out[n:], []byte("\n"))
	}
	return got, nil
}

// anchor is whether GitHub takes a comment on a line: it must be inside one of
// the diff's hunks, on the side it is counted on.
func (f *FileDiff) anchor(line int, old bool) bool {
	for _, h := range f.Hunks {
		for _, l := range h.Lines {
			if (old && l.Old == line) || (!old && l.New == line) {
				return line > 0
			}
		}
	}
	return false
}

// hunkRanges names the lines a comment can go on, for an agent that missed.
func (f *FileDiff) hunkRanges() string {
	var out []string
	for _, h := range f.Hunks {
		if h.NewLines > 0 {
			out = append(out, fmt.Sprintf("%d-%d", h.NewStart, h.NewStart+h.NewLines-1))
		}
	}
	return strings.Join(out, ", ")
}
