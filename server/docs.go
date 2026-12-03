package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"mime"
	"net/http"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

type Document struct {
	ID          string `json:"id"`
	ProjectID   string `json:"project_id"`
	ProjectName string `json:"project"`
	TaskID      string `json:"task_id"`
	TaskName    string `json:"task"`
	Path        string `json:"path"`
	Kind        string `json:"kind"`
	Mime        string `json:"mime"`
	Size        int64  `json:"size"`
	SHA         string `json:"sha256"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
	UpdatedBy   string `json:"updated_by"`
	ServerName  string `json:"server"`
	Body        []byte `json:"-"`
}

// FullPath is how a document is addressed within its project: a task's own
// documents sit under tasks/<task>/.
func (d Document) FullPath() string {
	if d.TaskID == "" || d.ProjectID == "" {
		return d.Path
	}
	return "tasks/" + d.TaskName + "/" + d.Path
}

const maxDocumentBytes = 32 << 20

// CleanDocPath: relative, no '..' or empty component, no backslash or
// control character.
func CleanDocPath(p string) (string, bool) {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.ContainsFunc(p, unicode.IsControl) {
		return "", false
	}
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." {
			return "", false
		}
	}
	return p, true
}

func guessMime(p string, body []byte) string {
	switch strings.ToLower(path.Ext(p)) {
	case ".md", ".markdown":
		return "text/markdown; charset=utf-8"
	case ".txt", ".sql", ".tsv", ".csv", ".log", ".sh", ".py", ".go", ".ts", ".js", ".yaml", ".yml", ".toml", ".tmpl", ".diff", ".patch", "":
		if utf8.Valid(body) {
			return "text/plain; charset=utf-8"
		}
	case ".json":
		return "text/plain; charset=utf-8"
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	}
	if t := mime.TypeByExtension(path.Ext(p)); t != "" {
		return t
	}
	if utf8.Valid(body) && !strings.ContainsRune(string(body), 0) {
		return "text/plain; charset=utf-8"
	}
	return http.DetectContentType(body)
}

func IsText(mimeType string) bool { return strings.HasPrefix(mimeType, "text/") }

// docKind is what a path is, unless the writer says: briefs, reports and
// handoffs are found by kind, so their names carry it.
func docKind(sc Scope, p string) string {
	base := strings.ToLower(path.Base(p))
	switch {
	case sc.TaskID == "" && p == "PROJECT.md":
		return "project"
	case sc.TaskID != "" && base == "brief.md":
		return "brief"
	case sc.TaskID != "" && base == "report.md":
		return "report"
	case strings.Contains(base, "handoff"):
		return "handoff"
	}
	return "note"
}

func validKind(k string) bool {
	switch k {
	case "project", "brief", "report", "handoff", "note", "archive":
		return true
	}
	return false
}

func (s *Store) PutDoc(ctx context.Context, sc Scope, p, kind string, body []byte) (Document, error) {
	return s.putDoc(ctx, sc, p, kind, body, "")
}

// PutDocOver writes a document only if it is still at the version the writer
// started from (its sha256), so an edit cannot silently replace a newer one.
func (s *Store) PutDocOver(ctx context.Context, sc Scope, p, kind string, body []byte, baseSHA string) (Document, error) {
	if baseSHA == "" {
		return Document{}, invalidf("the version being replaced is missing")
	}
	return s.putDoc(ctx, sc, p, kind, body, baseSHA)
}

func (s *Store) putDoc(ctx context.Context, sc Scope, p, kind string, body []byte, baseSHA string) (Document, error) {
	if err := sc.valid(); err != nil {
		return Document{}, err
	}
	clean, ok := CleanDocPath(p)
	if !ok {
		return Document{}, invalidf("path must be relative and must not contain '..': %q", p)
	}
	if len(body) > maxDocumentBytes {
		return Document{}, invalidf("a document may be at most 32 MiB")
	}
	if kind == "" {
		kind = docKind(sc, clean)
	}
	if !validKind(kind) {
		return Document{}, invalidf("invalid kind %q", kind)
	}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if baseSHA != "" {
			scope, args := docScopeWhere(sc)
			var cur string
			_ = tx.QueryRowContext(ctx, `SELECT d.sha256 FROM documents d WHERE d.deleted_at IS NULL AND d.path = ? AND `+scope,
				append([]any{clean}, args...)...).Scan(&cur)
			if cur != baseSHA {
				return conflictf("%s was changed after you opened it", clean)
			}
		}
		if other, err := docPathClash(ctx, tx, sc, clean); err != nil {
			return err
		} else if other != "" {
			return conflictf("%s and %s cannot both exist: one would be a folder holding the other", clean, other)
		}
		if err := s.putDocTx(ctx, tx, sc, clean, kind, body); err != nil {
			return err
		}
		return s.change(ctx, tx, "doc", sc.ProjectID, sc.TaskID)
	})
	if err != nil {
		return Document{}, err
	}
	return s.Doc(ctx, sc, clean)
}

// docPathClash names a live document whose path p would have to be a folder
// of, or that would have to be a folder of p: no file tree, and so no export,
// can hold both.
func docPathClash(ctx context.Context, q execQuerier, sc Scope, p string) (string, error) {
	scope, args := docScopeWhere(sc)
	var other string
	err := q.QueryRowContext(ctx, `SELECT d.path FROM documents d WHERE d.deleted_at IS NULL AND `+scope+`
		AND (substr(?, 1, length(d.path) + 1) = d.path || '/' OR substr(d.path, 1, length(?) + 1) = ? || '/') LIMIT 1`,
		append(args, p, p, p)...).Scan(&other)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return other, err
}

func docScopeWhere(sc Scope) (string, []any) {
	if sc.TaskID != "" {
		return "d.task_id = ?", []any{sc.TaskID}
	}
	return "d.project_id = ? AND d.task_id IS NULL", []any{sc.ProjectID}
}

// putDocTx writes a document, keeping the version it replaces as a revision.
func (s *Store) putDocTx(ctx context.Context, tx *sql.Tx, sc Scope, p, kind string, body []byte) error {
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])
	now := s.at()
	scope, args := docScopeWhere(sc)
	var id, oldSHA string
	var oldBody []byte
	var oldSize int64
	err := tx.QueryRowContext(ctx, `SELECT d.id, d.sha256, d.body, d.size FROM documents d WHERE d.deleted_at IS NULL AND d.path = ? AND `+scope,
		append([]any{p}, args...)...).Scan(&id, &oldSHA, &oldBody, &oldSize)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = tx.ExecContext(ctx, `INSERT INTO documents(id, project_id, task_id, path, kind, mime, body, size, sha256, created_at, created_by_session, updated_at, updated_by_session, server_id)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, newID(), nullable(sc.ProjectID), nullable(sc.TaskID), p, kind, guessMime(p, body), body, len(body), sha,
			now, nullable(sc.SessionID), now, nullable(sc.SessionID), nullable(s.Self))
		return err
	case err != nil:
		return err
	case oldSHA == sha:
		return nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO document_revisions(document_id, body, size, sha256, session_id, server_id, replaced_at) VALUES(?,?,?,?,?,?,?)`,
		id, oldBody, oldSize, oldSHA, nullable(sc.SessionID), nullable(s.Self), now); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE documents SET body = ?, size = ?, sha256 = ?, mime = ?, kind = ?, updated_at = ?, updated_by_session = ?, server_id = ? WHERE id = ?`,
		body, len(body), sha, guessMime(p, body), kind, now, nullable(sc.SessionID), nullable(s.Self), id)
	return err
}

const docCols = `d.id, coalesce(d.project_id, ''), coalesce(p.name, ''), coalesce(d.task_id, ''), coalesce(t.name, ''), d.path, d.kind, d.mime,
	d.size, d.sha256, d.created_at, d.updated_at, coalesce(d.updated_by_session, ''), coalesce(sv.name, '')`
const docFrom = ` FROM documents d LEFT JOIN projects p ON p.id = d.project_id LEFT JOIN tasks t ON t.id = d.task_id
	LEFT JOIN servers sv ON sv.id = d.server_id `

func scanDoc(row interface{ Scan(...any) error }, withBody bool) (Document, error) {
	var d Document
	dest := []any{&d.ID, &d.ProjectID, &d.ProjectName, &d.TaskID, &d.TaskName, &d.Path, &d.Kind, &d.Mime, &d.Size, &d.SHA, &d.CreatedAt, &d.UpdatedAt, &d.UpdatedBy, &d.ServerName}
	if withBody {
		dest = append(dest, &d.Body)
	}
	return d, row.Scan(dest...)
}

func (s *Store) Doc(ctx context.Context, sc Scope, p string) (Document, error) {
	scope, args := docScopeWhere(sc)
	d, err := scanDoc(s.db.QueryRowContext(ctx, `SELECT `+docCols+`, d.body`+docFrom+`WHERE d.deleted_at IS NULL AND d.path = ? AND `+scope,
		append([]any{p}, args...)...), true)
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrNotFound
	}
	return d, err
}

func (s *Store) DocByID(ctx context.Context, id string) (Document, error) {
	d, err := scanDoc(s.db.QueryRowContext(ctx, `SELECT `+docCols+`, d.body`+docFrom+`WHERE d.id = ? AND d.deleted_at IS NULL`, id), true)
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrNotFound
	}
	return d, err
}

type DocFilter struct {
	ProjectID string
	TaskID    string
	// WithTasks: a project's own documents and every task's in it.
	WithTasks bool
	Prefix    string
	Kind      string
	// Archives, the imported originals, are left out unless asked for.
	WithArchive bool
}

func (s *Store) Docs(ctx context.Context, f DocFilter) ([]Document, error) {
	where := []string{"d.deleted_at IS NULL"}
	var args []any
	switch {
	case f.TaskID != "":
		where = append(where, "d.task_id = ?")
		args = append(args, f.TaskID)
	case f.WithTasks:
		where = append(where, "d.project_id = ?")
		args = append(args, f.ProjectID)
	default:
		where = append(where, "d.project_id = ? AND d.task_id IS NULL")
		args = append(args, f.ProjectID)
	}
	if f.Kind != "" {
		where = append(where, "d.kind = ?")
		args = append(args, f.Kind)
	} else if !f.WithArchive {
		where = append(where, "d.kind != 'archive'")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+docCols+docFrom+`WHERE `+strings.Join(where, " AND ")+` ORDER BY t.name, d.path`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Document
	for rows.Next() {
		d, err := scanDoc(rows, false)
		if err != nil {
			return nil, err
		}
		if f.Prefix != "" && !strings.HasPrefix(d.FullPath(), f.Prefix) {
			continue
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// DocEntry is a document in the global list: who wrote its current version,
// by the session that did. An empty By is the operator (the panel or a
// terminal), whose writes carry no session.
type DocEntry struct {
	Document
	By     string `json:"by"`
	ByRole string `json:"by_role"`
	ByURL  string `json:"-"`
}

// ByAgent: the current version was written by an agent session.
func (e DocEntry) ByAgent() bool { return e.By != "" }

type DocListFilter struct {
	Kind      string
	ProjectID string
	// Text is matched against the document's path, ignoring case.
	Text string
	// AgentOnly keeps documents whose current version an agent wrote: the
	// operator's own edit replaces it, so an edit by you clears the document.
	AgentOnly bool
	Limit     int
	Offset    int
}

// DocList is every live document, newest update first. Archives, the imported
// originals, are left out unless the kind asks for them.
func (s *Store) DocList(ctx context.Context, f DocListFilter) ([]DocEntry, error) {
	where := []string{"d.deleted_at IS NULL"}
	var args []any
	if f.Kind != "" {
		where = append(where, "d.kind = ?")
		args = append(args, f.Kind)
	} else {
		where = append(where, "d.kind != 'archive'")
	}
	if f.ProjectID != "" {
		where = append(where, "d.project_id = ?")
		args = append(args, f.ProjectID)
	}
	if f.Text != "" {
		where = append(where, "instr(lower(d.path), lower(?)) > 0")
		args = append(args, f.Text)
	}
	if f.AgentOnly {
		where = append(where, "ss.id IS NOT NULL")
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	args = append(args, limit, f.Offset)
	rows, err := s.db.QueryContext(ctx, `SELECT `+docCols+`, coalesce(ss.role, ''), coalesce(ss.task_id, ''), coalesce(st.name, ''), coalesce(ss.project_id, ''), coalesce(sp.name, '')`+docFrom+`
		LEFT JOIN sessions ss ON ss.id = d.updated_by_session LEFT JOIN tasks st ON st.id = ss.task_id LEFT JOIN projects sp ON sp.id = ss.project_id
		WHERE `+strings.Join(where, " AND ")+` ORDER BY d.updated_at DESC, d.id LIMIT ? OFFSET ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DocEntry
	for rows.Next() {
		var e DocEntry
		var taskID, taskName, projectID, projectName string
		if err := rows.Scan(&e.ID, &e.ProjectID, &e.ProjectName, &e.TaskID, &e.TaskName, &e.Path, &e.Kind, &e.Mime, &e.Size, &e.SHA,
			&e.CreatedAt, &e.UpdatedAt, &e.UpdatedBy, &e.ServerName, &e.ByRole, &taskID, &taskName, &projectID, &projectName); err != nil {
			return nil, err
		}
		switch {
		case taskID != "":
			e.By, e.ByURL = taskName, "/t/"+taskID
		case projectID != "":
			e.By, e.ByURL = projectName, "/p/"+projectID
		case e.ByRole != "":
			e.By = e.ByRole
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// AgentDocCount is how many live documents an agent wrote last, the ones
// DocListFilter.AgentOnly lists.
func (s *Store) AgentDocCount(ctx context.Context) int {
	var n int
	_ = s.db.QueryRowContext(ctx, `SELECT count(*) FROM documents d JOIN sessions ss ON ss.id = d.updated_by_session
		WHERE d.deleted_at IS NULL AND d.kind != 'archive'`).Scan(&n)
	return n
}

// DeleteDoc hides a document and keeps its last body as a revision.
func (s *Store) DeleteDoc(ctx context.Context, sc Scope, p string) error {
	d, err := s.Doc(ctx, sc, p)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		now := s.at()
		if _, err := tx.ExecContext(ctx, `INSERT INTO document_revisions(document_id, body, size, sha256, session_id, server_id, replaced_at) VALUES(?,?,?,?,?,?,?)`,
			d.ID, d.Body, d.Size, d.SHA, nullable(sc.SessionID), nullable(s.Self), now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE documents SET deleted_at = ? WHERE id = ?`, now, d.ID); err != nil {
			return err
		}
		return s.change(ctx, tx, "doc", d.ProjectID, d.TaskID)
	})
}

type Revision struct {
	ID         int64  `json:"id"`
	Size       int64  `json:"size"`
	SHA        string `json:"sha256"`
	ServerName string `json:"server"`
	ReplacedAt string `json:"replaced_at"`
}

func (s *Store) Revisions(ctx context.Context, docID string) ([]Revision, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT r.id, r.size, r.sha256, coalesce(sv.name, ''), r.replaced_at FROM document_revisions r
		LEFT JOIN servers sv ON sv.id = r.server_id WHERE r.document_id = ? ORDER BY r.id DESC`, docID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Revision
	for rows.Next() {
		var r Revision
		if err := rows.Scan(&r.ID, &r.Size, &r.SHA, &r.ServerName, &r.ReplacedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
