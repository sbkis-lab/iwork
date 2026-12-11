package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The import reads a projects directory (and the task folders) into the
// database. It never deletes or rewrites what it reads: the only files it
// writes are the .iwork/ markers that tie a folder to its row. It can be run
// again: append-only files resume after what was taken, ticked todos are
// re-read in place, documents are compared by checksum, and a folder that
// already has a marker keeps its id.

type ImportOptions struct {
	ProjectsDir  string
	TasksDir     string
	Only         []string
	DryRun       bool
	WriteMarkers bool
	Skip         []string
}

type ImportReport struct {
	Project      string
	Created      bool
	Log          int
	Todos        int
	TodosUpdated int
	Tasks        int
	Sessions     int
	Docs         int
	DocsKept     int
	Unparsed     []string
	Skipped      []string
}

// Secrets, dependency trees and editor litter left in a project or task folder
// would otherwise be copied into the database and shown by the panel.
var defaultSkip = []string{".DS_Store", ".keep", ".lock", ".iwork", "*.iwork.*", "tmux-client-*.log",
	".git", "node_modules", ".venv", ".env", ".env.*", "*.pem", "*.key", "id_rsa*", "id_ed25519*", "*.p12"}

func skipName(name string, patterns []string) bool {
	for _, p := range patterns {
		if ok, _ := path.Match(p, name); ok {
			return true
		}
	}
	return false
}

type legacyTaskDir struct {
	Name    string
	Path    string
	Project string
	Marker  Marker
}

func scanTaskDirs(tasksDir string) ([]legacyTaskDir, error) {
	if tasksDir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(tasksDir)
	if err != nil {
		return nil, err
	}
	var out []legacyTaskDir
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || !ValidName(e.Name()) {
			continue
		}
		dir := filepath.Join(tasksDir, e.Name())
		t := legacyTaskDir{Name: e.Name(), Path: dir}
		if target, err := os.Readlink(filepath.Join(dir, ".project")); err == nil {
			t.Project = filepath.Base(strings.TrimSuffix(target, "/"))
		}
		t.Marker, _ = readMarker(filepath.Join(dir, ".iwork", "task"))
		out = append(out, t)
	}
	return out, nil
}

func Import(ctx context.Context, s *Store, opt ImportOptions) ([]ImportReport, error) {
	if opt.Skip == nil {
		opt.Skip = defaultSkip
	}
	taskDirs, err := scanTaskDirs(opt.TasksDir)
	if err != nil {
		return nil, err
	}
	only := map[string]bool{}
	for _, o := range opt.Only {
		only[o] = true
	}
	var reports []ImportReport
	if opt.ProjectsDir != "" {
		entries, err := os.ReadDir(opt.ProjectsDir)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || (len(only) > 0 && !only[e.Name()]) {
				continue
			}
			if !ValidName(e.Name()) {
				reports = append(reports, ImportReport{Project: e.Name(), Skipped: []string{"not a valid project name"}})
				continue
			}
			var mine []legacyTaskDir
			for _, t := range taskDirs {
				if t.Project == e.Name() {
					mine = append(mine, t)
				}
			}
			r, err := importProject(ctx, s, opt, e.Name(), mine)
			if err != nil {
				return reports, errors.Join(fmt.Errorf("%s: %w", e.Name(), err), keepTmux(ctx, s, opt, reports))
			}
			reports = append(reports, r)
		}
	}
	if len(only) == 0 {
		var loose []legacyTaskDir
		for _, t := range taskDirs {
			if t.Project == "" {
				loose = append(loose, t)
			}
		}
		if len(loose) > 0 {
			r, err := importLooseTasks(ctx, s, opt, loose)
			if err != nil {
				return reports, errors.Join(err, keepTmux(ctx, s, opt, reports))
			}
			reports = append(reports, r)
		}
	}
	return reports, keepTmux(ctx, s, opt, reports)
}

// keepTmux undoes migration 0026 for an install moved over from an older
// iwork's files, which was a tmux install: 0026 has agents in an empty
// database run by iwork, for new installs. updated_on is NULL only where that
// migration, not a person, set it.
func keepTmux(ctx context.Context, s *Store, opt ImportOptions, reports []ImportReport) error {
	if opt.DryRun || !slices.ContainsFunc(reports, func(r ImportReport) bool { return r.Created || r.Tasks > 0 }) {
		return nil
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ? AND value = 'iwork' AND updated_on IS NULL`, settingRunAgents)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		return s.change(ctx, tx, "settings", "", "")
	})
}

// importer holds one project's import transaction and what it has learnt.
type importer struct {
	s       *Store
	ctx     context.Context
	tx      *sql.Tx
	opt     ImportOptions
	r       *ImportReport
	project string
	// current task row per name, as history is replayed
	tasks map[string]string
	now   string
	// ids already in the markers of task folders still on disk: the task a
	// folder holds keeps its id across imports into a fresh database
	markers map[string]string
}

func (im *importer) exec(q string, args ...any) error {
	_, err := im.tx.ExecContext(im.ctx, q, args...)
	return err
}

func readLegacy(dir, name string) (string, bool, error) {
	b, err := os.ReadFile(filepath.Join(dir, name))
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	return string(b), err == nil, err
}

func importProject(ctx context.Context, s *Store, opt ImportOptions, name string, taskDirs []legacyTaskDir) (ImportReport, error) {
	r := ImportReport{Project: name}
	dir := filepath.Join(opt.ProjectsDir, name)
	files := map[string]string{}
	// A file that is gone was moved aside by an earlier migrate: there is
	// nothing new in it, which is different from a file that was rewritten.
	present := map[string]bool{}
	for _, f := range ViewNames {
		text, ok, err := readLegacy(dir, f)
		if err != nil {
			return r, err
		}
		files[f], present[f] = text, ok
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return r, err
	}
	defer tx.Rollback()
	im := &importer{s: s, ctx: ctx, tx: tx, opt: opt, r: &r, tasks: map[string]string{}, now: s.at(), markers: map[string]string{}}
	for _, t := range taskDirs {
		if t.Marker.TaskID != "" {
			im.markers[t.Name] = t.Marker.TaskID
		}
	}

	marker, _ := readMarker(filepath.Join(dir, ".iwork", "project"))
	err = tx.QueryRowContext(ctx, `SELECT id FROM projects WHERE name = ? COLLATE NOCASE`, name).Scan(&im.project)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		im.project = marker.ProjectID
		if im.project == "" {
			im.project = newID()
		}
		created := firstStamp(files)
		if created == "" {
			created = im.now
		}
		if err := im.exec(`INSERT INTO projects(id, name, created_on, created_at) VALUES(?,?,?,?)`, im.project, name, s.Self, created); err != nil {
			return r, err
		}
		r.Created = true
	case err != nil:
		return r, err
	}
	if err := im.loadTasks(); err != nil {
		return r, err
	}

	// The originals are kept whole, so nothing a parser could not read is lost.
	for _, f := range ViewNames {
		if files[f] == "" {
			continue
		}
		if err := im.putDoc(Scope{ProjectID: im.project}, "archive/"+f, "archive", []byte(files[f]), ""); err != nil {
			return r, err
		}
	}

	if present["history.tsv"] {
		if err := im.history(completeLines(files["history.tsv"])); err != nil {
			return r, err
		}
	}
	for _, t := range taskDirs {
		if err := im.liveTask(t); err != nil {
			return r, err
		}
	}
	steps := []struct {
		file string
		run  func(string) error
	}{{"agents.tsv", im.agents}, {"LOG.md", im.log}, {"TODO.md", im.todos}}
	for _, st := range steps {
		if !present[st.file] {
			continue
		}
		if err := st.run(completeLines(files[st.file])); err != nil {
			return r, err
		}
	}
	if err := im.documents(dir, taskDirs); err != nil {
		return r, err
	}
	if err := s.change(ctx, tx, "import", im.project, ""); err != nil {
		return r, err
	}
	if opt.DryRun {
		return r, nil
	}
	if err := tx.Commit(); err != nil {
		return r, err
	}
	if opt.WriteMarkers {
		if err := writeMarker(dir, "project", name, Marker{ProjectID: im.project, ProjectName: name}); err != nil {
			return r, err
		}
		if err := s.RegisterWorkspace(ctx, im.project, dir); err != nil {
			return r, err
		}
		for _, t := range taskDirs {
			if id := im.tasks[t.Name]; id != "" {
				if err := writeMarker(t.Path, "task", t.Name, Marker{TaskID: id, TaskName: t.Name, ProjectID: im.project, ProjectName: name}); err != nil {
					return r, err
				}
			}
		}
	}
	return r, nil
}

func importLooseTasks(ctx context.Context, s *Store, opt ImportOptions, taskDirs []legacyTaskDir) (ImportReport, error) {
	r := ImportReport{Project: "(tasks outside any project)"}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return r, err
	}
	defer tx.Rollback()
	im := &importer{s: s, ctx: ctx, tx: tx, opt: opt, r: &r, tasks: map[string]string{}, now: s.at(), markers: map[string]string{}}
	if err := im.loadTasks(); err != nil {
		return r, err
	}
	for _, t := range taskDirs {
		if err := im.liveTask(t); err != nil {
			return r, err
		}
		if err := im.taskFolderDocs(t); err != nil {
			return r, err
		}
	}
	if opt.DryRun {
		return r, nil
	}
	if err := tx.Commit(); err != nil {
		return r, err
	}
	if opt.WriteMarkers {
		for _, t := range taskDirs {
			if id := im.tasks[t.Name]; id != "" {
				if err := writeMarker(t.Path, "task", t.Name, Marker{TaskID: id, TaskName: t.Name}); err != nil {
					return r, err
				}
			}
		}
	}
	return r, nil
}

func firstStamp(files map[string]string) string {
	for _, row := range tsvRows(files["history.tsv"]) {
		if at := legacyStamp(splitTSV(row, 6)[0]); at != "" {
			return at
		}
	}
	for _, l := range entryLines(files["LOG.md"]) {
		if e, ok := parseLegacyLog(l); ok {
			return e.At
		}
	}
	return ""
}

func (im *importer) loadTasks() error {
	scope := `project_id = ?`
	args := []any{im.project}
	if im.project == "" {
		scope, args = `project_id IS NULL`, nil
	}
	rows, err := im.tx.QueryContext(im.ctx, `SELECT name, id FROM tasks WHERE `+scope+` ORDER BY created_at`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name, id string
		if err := rows.Scan(&name, &id); err != nil {
			return err
		}
		im.tasks[name] = id
	}
	return rows.Err()
}

// progress is how far a file was taken before, checked against a hash of
// that prefix so a file that was rewritten rather than appended to stops
// the import instead of being half-merged.
func (im *importer) progress(source string, lines []string) (int, error) {
	if im.project == "" {
		return 0, nil
	}
	var n int
	var sha string
	err := im.tx.QueryRowContext(im.ctx, `SELECT lines, prefix_sha256 FROM import_progress WHERE project_id = ? AND source = ?`, im.project, source).Scan(&n, &sha)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if n > len(lines) || prefixHash(source, lines[:n]) != sha {
		return 0, fmt.Errorf("%s was rewritten since the last import, not appended to; import into a new database instead", source)
	}
	return n, nil
}

func (im *importer) setProgress(source string, lines []string) error {
	if im.project == "" {
		return nil
	}
	return im.exec(`INSERT INTO import_progress(project_id, source, lines, prefix_sha256, imported_at) VALUES(?,?,?,?,?)
		ON CONFLICT(project_id, source) DO UPDATE SET lines = excluded.lines, prefix_sha256 = excluded.prefix_sha256, imported_at = excluded.imported_at`,
		im.project, source, len(lines), prefixHash(source, lines), im.now)
}

// prefixHash ignores a todo's box: ticking one in place is how TODO.md was
// always meant to change, and the import re-reads it.
func prefixHash(source string, lines []string) string {
	h := sha256.New()
	for _, l := range lines {
		if source == "TODO.md" && strings.HasPrefix(l, "- [") && len(l) > 4 {
			l = "- [ ]" + l[5:]
		}
		h.Write([]byte(l))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// taskFor finds the task a name refers to at this point in the history, and
// creates a closed one for a name history never recorded (a log line from a
// task that predates history.tsv).
func (im *importer) taskFor(name, at string) (string, error) {
	if name == "" {
		return "", nil
	}
	// A name reused after a task closed means a different task: the one that
	// existed when the line was written.
	if at != "" {
		var id string
		err := im.tx.QueryRowContext(im.ctx, `SELECT id FROM tasks WHERE name = ? AND coalesce(project_id, '') = ? AND created_at <= ?
			ORDER BY created_at DESC LIMIT 1`, name, im.project, at).Scan(&id)
		if err == nil {
			return id, nil
		}
	}
	if id, ok := im.tasks[name]; ok {
		return id, nil
	}
	if !ValidName(name) {
		return "", nil
	}
	if at == "" {
		at = im.now
	}
	id := newID()
	if err := im.exec(`INSERT INTO tasks(id, name, project_id, branch, status, close_reason, created_on, created_at, closed_at) VALUES(?,?,?,?, 'closed', 'gone', ?,?,?)`,
		id, name, nullable(im.project), name, im.s.Self, at, at); err != nil {
		return "", err
	}
	im.tasks[name] = id
	im.r.Tasks++
	return id, nil
}

func (im *importer) event(taskID, event, at string, detail map[string]any) error {
	b, _ := json.Marshal(detail)
	if detail == nil {
		b = []byte("{}")
	}
	return im.exec(`INSERT INTO task_events(task_id, project_id, event, detail, server_id, at) VALUES(?,?,?,?,?,?)`,
		taskID, nullable(im.project), event, string(b), im.s.Self, at)
}

func (im *importer) history(text string) error {
	rows := tsvRows(text)
	done, err := im.progress("history.tsv", rows)
	if err != nil {
		return err
	}
	lastOpen := map[string]int{}
	for i, row := range rows {
		if f := splitTSV(row, 6); f[1] == "opened" {
			lastOpen[f[2]] = i
		}
	}
	for i, row := range rows[done:] {
		i += done
		f := splitTSV(row, 6)
		at, event, name, repos, ref, note := legacyStamp(f[0]), f[1], f[2], f[3], f[4], f[5]
		if at == "" || !ValidName(name) {
			im.r.Unparsed = append(im.r.Unparsed, "history.tsv: "+row)
			continue
		}
		id, known := im.tasks[name]
		var status string
		if known {
			_ = im.tx.QueryRowContext(im.ctx, `SELECT status FROM tasks WHERE id = ?`, id).Scan(&status)
		}
		switch event {
		case "opened":
			if known && status == "active" {
				if err := im.event(id, "attached", at, map[string]any{"branch": ref}); err != nil {
					return err
				}
				if err := im.exec(`UPDATE tasks SET project_id = ? WHERE id = ?`, nullable(im.project), id); err != nil {
					return err
				}
				continue
			}
			base := strings.TrimPrefix(note, "from=")
			if base == note {
				base = ""
			}
			id = newID()
			if m := im.markers[name]; m != "" && i == lastOpen[name] && !im.idTaken(m) {
				id = m
			}
			branch := ref
			if branch == "" {
				branch = name
			}
			if err := im.exec(`INSERT INTO tasks(id, name, project_id, branch, base_ref, created_on, created_at) VALUES(?,?,?,?,?,?,?)`,
				id, name, nullable(im.project), branch, base, im.s.Self, at); err != nil {
				return err
			}
			im.tasks[name] = id
			im.r.Tasks++
			var names []string
			for _, repo := range strings.Split(repos, ",") {
				if repo = strings.TrimSpace(repo); ValidName(repo) {
					names = append(names, repo)
					if err := im.exec(`INSERT OR IGNORE INTO task_repos(task_id, repo, branch, base, added_at) VALUES(?,?,?,?,?)`, id, repo, branch, base, at); err != nil {
						return err
					}
					if err := im.s.recordBranch(im.ctx, im.tx, id, repo, branch, repo, "cli", at); err != nil {
						return err
					}
				}
			}
			if err := im.event(id, "created", at, map[string]any{"repos": names, "branch": branch, "base": base}); err != nil {
				return err
			}
		case "detached":
			if !known {
				continue
			}
			if err := im.event(id, "detached", at, nil); err != nil {
				return err
			}
		case "closed":
			if !known || status == "closed" {
				continue
			}
			if err := im.exec(`UPDATE tasks SET status = 'closed', close_reason = 'removed', closed_at = ? WHERE id = ?`, at, id); err != nil {
				return err
			}
			if err := im.exec(`UPDATE task_branches SET current = 0 WHERE task_id = ?`, id); err != nil {
				return err
			}
			if err := im.event(id, "closed", at, map[string]any{"reason": "removed"}); err != nil {
				return err
			}
		default:
			im.r.Unparsed = append(im.r.Unparsed, "history.tsv: "+row)
		}
	}
	// A task history says is open but whose folder is gone was removed by
	// hand; liveTask reopens the ones that still have a folder.
	return im.setProgress("history.tsv", rows)
}

// liveTask makes sure a task folder on disk has an active row with its
// repos and location, and reuses the id in its marker if it has one.
func (im *importer) liveTask(t legacyTaskDir) error {
	id := im.tasks[t.Name]
	if id != "" {
		var status string
		_ = im.tx.QueryRowContext(im.ctx, `SELECT status FROM tasks WHERE id = ?`, id).Scan(&status)
		if status == "closed" {
			id = ""
		}
	}
	if id == "" {
		var live string
		_ = im.tx.QueryRowContext(im.ctx, `SELECT id FROM tasks WHERE name = ? AND status = 'active'`, t.Name).Scan(&live)
		id = live
	}
	repos := map[string]string{}
	heads := map[string]worktreeSeen{}
	entries, _ := os.ReadDir(t.Path)
	for _, e := range entries {
		if !e.IsDir() || !ValidName(e.Name()) {
			continue
		}
		dir := filepath.Join(t.Path, e.Name())
		if branch, ok := worktreeBranch(dir); ok {
			repos[e.Name()] = branch
		}
		if w, ok := readWorktree(dir, worktreeSeen{}, false); ok && w.branch != "" {
			heads[e.Name()] = w
		}
	}
	branch := t.Name
	if names := sortedKeys(repos); len(names) > 0 {
		branch = repos[names[0]]
	}
	if id == "" {
		id = t.Marker.TaskID
		if id == "" {
			id = newID()
		} else {
			var n int
			_ = im.tx.QueryRowContext(im.ctx, `SELECT count(*) FROM tasks WHERE id = ?`, id).Scan(&n)
			if n > 0 {
				id = newID()
			}
		}
		created := im.now
		if info, err := os.Stat(t.Path); err == nil {
			created = info.ModTime().UTC().Format(time.RFC3339)
		}
		if err := im.exec(`INSERT INTO tasks(id, name, project_id, branch, created_on, created_at) VALUES(?,?,?,?,?,?)`,
			id, t.Name, nullable(im.project), branch, im.s.Self, created); err != nil {
			return err
		}
		if err := im.event(id, "created", created, map[string]any{"repos": sortedKeys(repos), "branch": branch, "path": t.Path}); err != nil {
			return err
		}
		im.r.Tasks++
	}
	im.tasks[t.Name] = id
	for repo, b := range repos {
		if err := im.exec(`INSERT INTO task_repos(task_id, repo, branch, added_at) VALUES(?,?,?,?)
			ON CONFLICT(task_id, repo) DO UPDATE SET branch = excluded.branch, removed_at = NULL`, id, repo, b, im.now); err != nil {
			return err
		}
	}
	for folder, w := range heads {
		if err := im.s.recordBranch(im.ctx, im.tx, id, w.repo, w.branch, folder, "cli", im.now); err != nil {
			return err
		}
	}
	var hasLoc int
	_ = im.tx.QueryRowContext(im.ctx, `SELECT count(*) FROM task_locations WHERE task_id = ? AND removed_at IS NULL`, id).Scan(&hasLoc)
	if hasLoc == 0 {
		if err := im.exec(`INSERT INTO task_locations(task_id, server_id, path, created_at) VALUES(?,?,?,?)`, id, im.s.Self, t.Path, im.now); err != nil {
			return err
		}
	}
	return nil
}

func (im *importer) idTaken(id string) bool {
	var n int
	_ = im.tx.QueryRowContext(im.ctx, `SELECT count(*) FROM tasks WHERE id = ?`, id).Scan(&n)
	return n > 0
}

func sortedKeys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (im *importer) agents(text string) error {
	rows := tsvRows(text)
	done, err := im.progress("agents.tsv", rows)
	if err != nil {
		return err
	}
	for _, row := range rows[done:] {
		f := splitTSV(row, 9)
		at, event, name, session, pid, pane, transcript, role, reason := legacyStamp(f[0]), f[1], f[2], f[3], f[4], f[5], f[6], f[7], f[8]
		if at == "" || session == "" {
			im.r.Unparsed = append(im.r.Unparsed, "agents.tsv: "+row)
			continue
		}
		if role == "" {
			role = "task"
		}
		taskID := ""
		if role == "task" {
			if taskID, err = im.taskFor(name, at); err != nil {
				return err
			}
			if taskID == "" {
				im.r.Unparsed = append(im.r.Unparsed, "agents.tsv: "+row)
				continue
			}
		}
		var p any
		if n, _ := strconv.Atoi(pid); n > 0 {
			p = n
		}
		switch event {
		case "registered":
			var exists int
			_ = im.tx.QueryRowContext(im.ctx, `SELECT count(*) FROM sessions WHERE id = ?`, session).Scan(&exists)
			kind := "started"
			if exists > 0 {
				kind = "resumed"
			} else {
				im.r.Sessions++
			}
			if err := im.exec(`INSERT INTO sessions(id, role, task_id, project_id, server_id, pid, pane, transcript, started_at, state_at)
				VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET pid = excluded.pid, pane = excluded.pane,
				transcript = excluded.transcript, state_at = excluded.state_at, ended_at = NULL, end_reason = NULL`,
				session, role, nullable(taskID), nullable(im.project), im.s.Self, p, nullable(pane), nullable(transcript), at, at); err != nil {
				return err
			}
			if err := im.exec(`INSERT INTO session_events(session_id, event, pid, pane, server_id, at) VALUES(?,?,?,?,?,?)`, session, kind, p, nullable(pane), im.s.Self, at); err != nil {
				return err
			}
		case "ended":
			var exists int
			_ = im.tx.QueryRowContext(im.ctx, `SELECT count(*) FROM sessions WHERE id = ?`, session).Scan(&exists)
			if exists == 0 {
				continue
			}
			if err := im.exec(`UPDATE sessions SET ended_at = ?, end_reason = ? WHERE id = ?`, at, nullable(reason), session); err != nil {
				return err
			}
			if err := im.exec(`INSERT INTO session_events(session_id, event, reason, server_id, at) VALUES(?, 'ended', ?, ?, ?)`, session, nullable(reason), im.s.Self, at); err != nil {
				return err
			}
		default:
			im.r.Unparsed = append(im.r.Unparsed, "agents.tsv: "+row)
		}
	}
	return im.setProgress("agents.tsv", rows)
}

func (im *importer) log(text string) error {
	lines := entryLines(text)
	done, err := im.progress("LOG.md", lines)
	if err != nil {
		return err
	}
	for _, l := range lines[done:] {
		e, ok := parseLegacyLog(l)
		if !ok {
			if strings.TrimSpace(l) != "" {
				im.r.Unparsed = append(im.r.Unparsed, "LOG.md: "+l)
			}
			continue
		}
		taskID, err := im.taskFor(e.Task, e.At)
		if err != nil {
			return err
		}
		if err := im.exec(`INSERT INTO log_entries(project_id, task_id, server_id, kind, text, at) VALUES(?,?,?,?,?,?)`,
			nullable(im.project), nullable(taskID), im.s.Self, e.Kind, e.Text, e.At); err != nil {
			return err
		}
		im.r.Log++
	}
	return im.setProgress("LOG.md", lines)
}

func (im *importer) todos(text string) error {
	lines := entryLines(text)
	done, err := im.progress("TODO.md", lines)
	if err != nil {
		return err
	}
	// Lines taken before may have been ticked since: the k-th occurrence of a
	// handle in the file is the k-th row with that handle.
	seen := map[string]int{}
	for i, l := range lines {
		d, ok := parseLegacyTodo(l)
		if !ok {
			if i >= done && strings.TrimSpace(l) != "" {
				im.r.Unparsed = append(im.r.Unparsed, "TODO.md: "+l)
			}
			continue
		}
		nth := seen[d.Handle]
		seen[d.Handle] = nth + 1
		if i < done {
			var id int64
			var status string
			err := im.tx.QueryRowContext(im.ctx, `SELECT id, status FROM todos WHERE project_id = ? AND handle = ? ORDER BY id LIMIT 1 OFFSET ?`,
				im.project, d.Handle, nth).Scan(&id, &status)
			if err != nil || status == d.Status || status != "open" {
				// A todo closed through the server stays closed: the database is
				// the newer word.
				continue
			}
			if err := im.exec(`UPDATE todos SET status = ?, closed_at = ? WHERE id = ?`, d.Status, im.now, id); err != nil {
				return err
			}
			im.r.TodosUpdated++
			continue
		}
		taskID, err := im.taskFor(d.Task, d.At)
		if err != nil {
			return err
		}
		at := d.At
		if at == "" {
			at = im.now
		}
		var closedAt any
		if d.Status != "open" {
			closedAt = at
		}
		if err := im.exec(`INSERT INTO todos(handle, project_id, task_id, server_id, text, status, created_at, closed_at) VALUES(?,?,?,?,?,?,?,?)`,
			d.Handle, nullable(im.project), nullable(taskID), im.s.Self, d.Text, d.Status, at, closedAt); err != nil {
			return err
		}
		im.r.Todos++
	}
	// Supersedes links, now every handle in the file exists.
	if err := im.exec(`UPDATE todos SET supersedes = (
			SELECT o.id FROM todos o WHERE o.project_id = todos.project_id AND o.handle = lower(substr(todos.text, instr(lower(todos.text), 'supersedes t') + 11, 9))
			ORDER BY o.id DESC LIMIT 1)
		WHERE project_id = ? AND supersedes IS NULL AND instr(lower(text), 'supersedes t') > 0`, im.project); err != nil {
		return err
	}
	return im.setProgress("TODO.md", lines)
}

func (im *importer) documents(dir string, taskDirs []legacyTaskDir) error {
	files, skipped, err := projectFolderFiles(dir, im.opt.Skip)
	if err != nil {
		return err
	}
	im.r.Skipped = append(im.r.Skipped, skipped...)
	for _, rel := range files {
		rel = filepath.ToSlash(rel)
		sc := Scope{ProjectID: im.project}
		docPath := rel
		// A project folder written by 'iwork brief' in files mode keeps task
		// documents under tasks/<task>/.
		if parts := strings.SplitN(rel, "/", 3); len(parts) == 3 && parts[0] == "tasks" && ValidName(parts[1]) {
			taskID, err := im.taskFor(parts[1], "")
			if err != nil {
				return err
			}
			sc.TaskID, docPath = taskID, parts[2]
		}
		if err := im.putDocFile(sc, filepath.Join(dir, filepath.FromSlash(rel)), docPath); err != nil {
			return err
		}
	}
	for _, t := range taskDirs {
		if err := im.taskFolderDocs(t); err != nil {
			return err
		}
	}
	return nil
}

// taskFolderDocs takes what an agent left at a task's root (BRIEF.md,
// report.md, notes/) as that task's documents; worktrees and generated
// context are not documents.
func (im *importer) taskFolderDocs(t legacyTaskDir) error {
	id := im.tasks[t.Name]
	if id == "" {
		return nil
	}
	files, skipped, err := taskFolderFiles(t.Path, im.opt.Skip)
	if err != nil {
		return err
	}
	for _, sk := range skipped {
		im.r.Skipped = append(im.r.Skipped, t.Name+"/"+sk)
	}
	for _, rel := range files {
		if err := im.putDocFile(Scope{ProjectID: im.project, TaskID: id}, filepath.Join(t.Path, rel), filepath.ToSlash(rel)); err != nil {
			return err
		}
	}
	return nil
}

func taskFolderFiles(dir string, skip []string) ([]string, []string, error) {
	return collectFiles(dir, skip, func(rel string, isDir bool) bool {
		if isDir {
			if rel == ".claude" {
				return true
			}
			_, err := os.Lstat(filepath.Join(dir, rel, ".git"))
			return err == nil
		}
		return rel == "CLAUDE.md" || rel == "AGENTS.md" || rel == ".project" || generatedContext(filepath.Join(dir, rel))
	})
}

func projectFolderFiles(dir string, skip []string) ([]string, []string, error) {
	return collectFiles(dir, skip, func(rel string, isDir bool) bool {
		return !isDir && (isView(rel) || generatedContext(filepath.Join(dir, rel)))
	})
}

// generatedContext is a CLAUDE.md or AGENTS.md iwork rendered: it is made
// from the server's templates, so it is not memory to import.
func generatedContext(file string) bool {
	base := filepath.Base(file)
	if base != "CLAUDE.md" && base != "AGENTS.md" {
		return false
	}
	b, err := os.ReadFile(file)
	return err == nil && strings.Contains(string(b), "<!-- iwork:context -->")
}

func (im *importer) putDocFile(sc Scope, file, docPath string) error {
	info, err := os.Stat(file)
	if err != nil {
		return err
	}
	if tooLargeToImport(info) {
		im.r.Skipped = append(im.r.Skipped, docPath+" (larger than 32 MiB)")
		return nil
	}
	body, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	return im.putDoc(sc, docPath, "", body, importStamp(info))
}

func tooLargeToImport(info fs.FileInfo) bool { return info.Size() > maxDocumentBytes }

// importStamp is a file's time as an imported document's updated_at holds it.
func importStamp(info fs.FileInfo) string { return info.ModTime().UTC().Format(time.RFC3339) }

// putDoc writes a document unless the database already holds a newer edit of
// it: a later import must not put an older text back over a panel edit.
func (im *importer) putDoc(sc Scope, p, kind string, body []byte, mtime string) error {
	if kind == "" {
		kind = docKind(sc, p)
	}
	scope, args := docScopeWhere(sc)
	var updated, sha string
	err := im.tx.QueryRowContext(im.ctx, `SELECT d.updated_at, d.sha256 FROM documents d WHERE d.deleted_at IS NULL AND d.path = ? AND `+scope,
		append([]any{p}, args...)...).Scan(&updated, &sha)
	sum := sha256.Sum256(body)
	switch {
	case err == nil && sha == hex.EncodeToString(sum[:]):
		return nil
	case err == nil && mtime != "" && updated >= mtime:
		im.r.DocsKept++
		return nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return err
	}
	if other, err := docPathClash(im.ctx, im.tx, sc, p); err != nil {
		return err
	} else if other != "" {
		im.r.Skipped = append(im.r.Skipped, p+" (the database has "+other+"; a file and a folder cannot share a name)")
		return nil
	}
	if err := im.s.putDocTx(im.ctx, im.tx, sc, p, kind, body); err != nil {
		return err
	}
	if mtime != "" {
		if err := im.exec(`UPDATE documents SET created_at = min(created_at, ?), updated_at = ? WHERE deleted_at IS NULL AND path = ? AND `+strings.ReplaceAll(scope, "d.", ""),
			append([]any{mtime, mtime, p}, args...)...); err != nil {
			return err
		}
	}
	im.r.Docs++
	return nil
}

// collectFiles walks root and returns regular files relative to it, sorted.
// Symlinks are never followed, and are reported.
func collectFiles(root string, skip []string, exclude func(rel string, isDir bool) bool) ([]string, []string, error) {
	var files, skipped []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		slash := filepath.ToSlash(rel)
		// A hidden directory is tool state (.claude, .venv, caches), never
		// memory; migrate leaves it in place too.
		if skipName(d.Name(), skip) || d.IsDir() && strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if exclude(slash, d.IsDir()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			skipped = append(skipped, slash+" (symlink)")
			return nil
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		if _, ok := CleanDocPath(slash); !ok {
			skipped = append(skipped, slash+" (path)")
			return nil
		}
		files = append(files, rel)
		return nil
	})
	sort.Strings(files)
	return files, skipped, err
}
