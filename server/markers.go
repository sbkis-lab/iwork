package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// A task folder and a project workspace each hold .iwork/: the ids the CLI
// resolves everything from, wherever the folder lives. The CLI writes them too;
// the format is KEY=value lines so bash reads it without a JSON parser.

// Names are kept next to the ids so tmux placement and other hot paths can
// read them without asking the server; the ids are what count.
type Marker struct {
	TaskID      string
	TaskName    string
	ProjectID   string
	ProjectName string
}

func readMarker(path string) (Marker, bool) {
	f, err := os.Open(path)
	if err != nil {
		return Marker{}, false
	}
	defer f.Close()
	var m Marker
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok {
			continue
		}
		switch k {
		case "IWORK_TASK_ID":
			m.TaskID = v
		case "IWORK_PROJECT_ID":
			m.ProjectID = v
		case "IWORK_TASK":
			m.TaskName = v
		case "IWORK_PROJECT":
			m.ProjectName = v
		}
	}
	return m, true
}

func writeMarker(dir, kind, name string, m Marker) error {
	if err := os.MkdirAll(filepath.Join(dir, ".iwork"), 0o755); err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# iwork: this folder is %s %s. Written by iwork; do not edit.\n", kind, name)
	if m.TaskID != "" {
		fmt.Fprintf(&b, "IWORK_TASK_ID=%s\nIWORK_TASK=%s\n", m.TaskID, m.TaskName)
	}
	if m.ProjectID != "" {
		fmt.Fprintf(&b, "IWORK_PROJECT_ID=%s\nIWORK_PROJECT=%s\n", m.ProjectID, m.ProjectName)
	}
	tmp := filepath.Join(dir, ".iwork", kind+".tmp")
	if err := os.WriteFile(tmp, []byte(b.String()), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, ".iwork", kind))
}

// worktreeBranch reads the branch a git worktree has checked out, from its
// .git file and the HEAD it points at, without running git.
func worktreeBranch(dir string) (string, bool) {
	b, err := os.ReadFile(filepath.Join(dir, ".git"))
	if err != nil {
		return "", false
	}
	gitdir := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(b)), "gitdir:"))
	if gitdir == "" {
		return "", false
	}
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(dir, gitdir)
	}
	head, err := os.ReadFile(filepath.Join(gitdir, "HEAD"))
	if err != nil {
		return "", true
	}
	ref := strings.TrimSpace(string(head))
	if r, ok := strings.CutPrefix(ref, "ref: refs/heads/"); ok {
		return r, true
	}
	return ref, true
}
