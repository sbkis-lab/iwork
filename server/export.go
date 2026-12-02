package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Export writes everything out as plain files: per project the four views
// (LOG.md, TODO.md, history.tsv, agents.tsv), PROJECT.md and every note, and
// each task's documents under tasks/<task>/; tasks outside any project under
// _tasks/<task>/. A backup anyone can read with nothing but a text editor.
// Where tasks share a name, the live one (else the newest) has the plain
// folder and the others <task>~<id prefix>.
func Export(ctx context.Context, s *Store, out string, only []string) ([]string, error) {
	if entries, err := os.ReadDir(out); err == nil && len(entries) > 0 {
		return nil, fmt.Errorf("%s is not empty; export into a new directory", out)
	}
	projects, err := s.Projects(ctx, true)
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, o := range only {
		want[o] = true
	}
	write := func(p string, body []byte) error {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		return os.WriteFile(p, body, 0o644)
	}
	var written []string
	for _, p := range projects {
		if len(want) > 0 && !want[p.Name] {
			continue
		}
		dir := filepath.Join(out, p.Name)
		for _, v := range ViewNames {
			body, err := s.View(ctx, p.ID, v)
			if err != nil {
				return written, err
			}
			if err := write(filepath.Join(dir, v), []byte(body)); err != nil {
				return written, err
			}
		}
		docs, err := s.Docs(ctx, DocFilter{ProjectID: p.ID, WithTasks: true, WithArchive: true})
		if err != nil {
			return written, err
		}
		var owners []Task
		seen := map[string]bool{}
		for _, d := range docs {
			if d.TaskID == "" || seen[d.TaskID] {
				continue
			}
			seen[d.TaskID] = true
			t, err := s.Task(ctx, d.TaskID)
			if err != nil {
				return written, err
			}
			owners = append(owners, t)
		}
		folders := taskFolders(owners)
		for _, d := range docs {
			full, err := s.DocByID(ctx, d.ID)
			if err != nil {
				return written, err
			}
			rel := d.Path
			if d.TaskID != "" {
				rel = "tasks/" + folders[d.TaskID] + "/" + d.Path
			}
			if err := write(filepath.Join(dir, filepath.FromSlash(rel)), full.Body); err != nil {
				return written, err
			}
		}
		written = append(written, p.Name)
	}
	if len(want) == 0 {
		loose, err := s.Tasks(ctx, TaskFilter{NoProject: true})
		if err != nil {
			return written, err
		}
		folders := taskFolders(loose)
		for _, t := range loose {
			docs, err := s.Docs(ctx, DocFilter{TaskID: t.ID})
			if err != nil {
				return written, err
			}
			for _, d := range docs {
				full, err := s.DocByID(ctx, d.ID)
				if err != nil {
					return written, err
				}
				if err := write(filepath.Join(out, "_tasks", folders[t.ID], filepath.FromSlash(d.Path)), full.Body); err != nil {
					return written, err
				}
			}
		}
	}
	return written, nil
}

// taskFolders names each task's export folder, ordered as TaskInProject
// picks among tasks of one name.
func taskFolders(ts []Task) map[string]string {
	ts = slices.Clone(ts)
	slices.SortFunc(ts, func(a, b Task) int {
		if (a.Status == "active") != (b.Status == "active") {
			if a.Status == "active" {
				return -1
			}
			return 1
		}
		return cmp.Or(strings.Compare(b.CreatedAt, a.CreatedAt), strings.Compare(b.ID, a.ID))
	})
	out := map[string]string{}
	taken := map[string]bool{}
	for _, t := range ts {
		if taken[t.Name] {
			out[t.ID] = t.Name + "~" + shortID(t.ID)
			continue
		}
		taken[t.Name] = true
		out[t.ID] = t.Name
	}
	return out
}

type VerifyIssue struct {
	Project string
	Path    string
	Problem string
}

// Verify checks a projects directory, and the task folders, against what was
// imported from them: every original kept byte for byte, every log line and
// todo present with the same text, kind, status and task, and every file the
// import takes stored. It walks what the import walks, so whatever it passes
// can be moved aside.
func Verify(ctx context.Context, s *Store, projectsDir, tasksDir string, only []string) ([]VerifyIssue, int, error) {
	entries, err := os.ReadDir(projectsDir)
	if err != nil {
		return nil, 0, err
	}
	taskDirs, err := scanTaskDirs(tasksDir)
	if err != nil {
		return nil, 0, err
	}
	want := map[string]bool{}
	for _, o := range only {
		want[o] = true
	}
	var issues []VerifyIssue
	checked := 0
	add := func(p, f, msg string) { issues = append(issues, VerifyIssue{p, f, msg}) }
	file := func(label string, sc Scope, path, rel, docPath string) error {
		ok, problem, err := verifyFile(ctx, s, sc, path, docPath)
		if ok {
			checked++
		}
		if problem != "" {
			add(label, rel, problem)
		}
		return err
	}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || (len(want) > 0 && !want[e.Name()]) || !ValidName(e.Name()) {
			continue
		}
		name := e.Name()
		p, err := s.ResolveProject(ctx, name)
		if err != nil {
			add(name, "", "not in the database")
			continue
		}
		dir := filepath.Join(projectsDir, name)
		sc := Scope{ProjectID: p.ID}
		for _, v := range ViewNames {
			disk, err := os.ReadFile(filepath.Join(dir, v))
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return issues, checked, err
			}
			checked++
			arch, err := s.Doc(ctx, sc, "archive/"+v)
			if err != nil || !bytes.Equal(arch.Body, disk) {
				add(name, v, "changed since the import; run the import again to take what was added")
				continue
			}
		}
		if err := verifyEntries(ctx, s, p, dir, add); err != nil {
			return issues, checked, err
		}
		files, _, err := projectFolderFiles(dir, defaultSkip)
		if err != nil {
			return issues, checked, err
		}
		for _, rel := range files {
			slash := filepath.ToSlash(rel)
			fsc, docPath := sc, slash
			if parts := strings.SplitN(slash, "/", 3); len(parts) == 3 && parts[0] == "tasks" && ValidName(parts[1]) {
				t, err := s.TaskInProject(ctx, p.ID, parts[1])
				if errors.Is(err, ErrNotFound) {
					add(name, slash, "its task is not in the database")
					continue
				}
				if err != nil {
					return issues, checked, err
				}
				fsc.TaskID, docPath = t.ID, parts[2]
			}
			if err := file(name, fsc, filepath.Join(dir, rel), slash, docPath); err != nil {
				return issues, checked, err
			}
		}
		for _, t := range taskDirs {
			if t.Project != name {
				continue
			}
			if err := verifyTaskFolder(ctx, s, t, add, file); err != nil {
				return issues, checked, err
			}
		}
	}
	if len(want) == 0 {
		for _, t := range taskDirs {
			if t.Project != "" {
				continue
			}
			if err := verifyTaskFolder(ctx, s, t, add, file); err != nil {
				return issues, checked, err
			}
		}
	}
	return issues, checked, nil
}

func verifyTaskFolder(ctx context.Context, s *Store, t legacyTaskDir, add func(p, f, msg string), file func(label string, sc Scope, path, rel, docPath string) error) error {
	label := "task " + t.Name
	task, err := s.Task(ctx, t.Marker.TaskID)
	if errors.Is(err, ErrNotFound) {
		ts, err := s.queryTasks(ctx, `WHERE t.name = ? AND t.status = 'active'`, t.Name)
		if err != nil {
			return err
		}
		if len(ts) == 0 {
			add(label, "", "not in the database")
			return nil
		}
		task = ts[0]
	} else if err != nil {
		return err
	}
	files, _, err := taskFolderFiles(t.Path, defaultSkip)
	if err != nil {
		return err
	}
	for _, rel := range files {
		slash := filepath.ToSlash(rel)
		if err := file(label, Scope{ProjectID: task.ProjectID, TaskID: task.ID}, filepath.Join(t.Path, rel), slash, slash); err != nil {
			return err
		}
	}
	return nil
}

// verifyFile compares one file with the document the import made of it. A
// file the import skips for its size is not checked.
func verifyFile(ctx context.Context, s *Store, sc Scope, path, docPath string) (checked bool, problem string, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return false, "", err
	}
	if tooLargeToImport(info) {
		return false, "", nil
	}
	disk, err := os.ReadFile(path)
	if err != nil {
		return false, "", err
	}
	d, err := s.Doc(ctx, sc, docPath)
	if errors.Is(err, ErrNotFound) {
		return true, "missing from the database", nil
	}
	if err != nil {
		return true, "", err
	}
	// A document saved after the file last changed is an edit made through
	// iwork (an agent or the panel), which a later import keeps too.
	sum := sha256.Sum256(disk)
	if d.SHA != hex.EncodeToString(sum[:]) && d.UpdatedAt < importStamp(info) {
		return true, "content differs", nil
	}
	return true, "", nil
}

func verifyEntries(ctx context.Context, s *Store, p Project, dir string, add func(p, f, msg string)) error {
	logText, _, err := readLegacy(dir, "LOG.md")
	if err != nil {
		return err
	}
	entries, err := s.Log(ctx, LogFilter{ProjectID: p.ID, Asc: true, Status: "all"})
	if err != nil {
		return err
	}
	i := 0
	for _, l := range entryLines(completeLines(logText)) {
		want, ok := parseLegacyLog(l)
		if !ok {
			continue
		}
		if i >= len(entries) {
			add(p.Name, "LOG.md", "has entries the database lacks; run the import again")
			break
		}
		got := entries[i]
		i++
		if got.Text != want.Text || got.Kind != want.Kind || got.TaskName != want.Task || got.At != want.At {
			add(p.Name, "LOG.md", fmt.Sprintf("entry %d differs: %q", i, clipText(l)))
			break
		}
	}
	todoText, _, err := readLegacy(dir, "TODO.md")
	if err != nil {
		return err
	}
	todos, err := s.Todos(ctx, TodoFilter{ProjectID: p.ID, Asc: true})
	if err != nil {
		return err
	}
	i = 0
	for _, l := range entryLines(completeLines(todoText)) {
		want, ok := parseLegacyTodo(l)
		if !ok {
			continue
		}
		if i >= len(todos) {
			add(p.Name, "TODO.md", "has todos the database lacks; run the import again")
			break
		}
		got := todos[i]
		i++
		// A todo closed through the server is allowed to be closed here and
		// open in the stale file.
		statusOK := got.Status == want.Status || (want.Status == "open" && got.Status != "open")
		if got.Handle != want.Handle || got.Text != want.Text || got.TaskName != want.Task || !statusOK {
			add(p.Name, "TODO.md", fmt.Sprintf("todo %d differs: %q", i, clipText(l)))
			break
		}
	}
	return nil
}

func clipText(s string) string {
	if len(s) > 80 {
		return runePrefix(s, 80) + "…"
	}
	return s
}
