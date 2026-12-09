package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// The CLI API this server speaks; iwork sends the one it speaks with every
// request (see compatible in api.go).
const apiVersion = 2

var (
	ErrNotFound = errors.New("not found")
	ErrExists   = errors.New("already exists")
	ErrInvalid  = errors.New("invalid")
	ErrConflict = errors.New("conflict")

	nameRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	logKindRe = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
	handleRe  = regexp.MustCompile(`^t[0-9a-f]{1,8}$`)
)

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInvalid}, args...)...)
}

func conflictf(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrConflict}, args...)...)
}

// ValidName is the shape of project, task and repo-group names: they become
// directory names, tmux window names and parts of URLs.
func ValidName(name string) bool { return nameRe.MatchString(name) && name != "." && name != ".." }

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func shortID(id string) string {
	if len(id) >= 8 {
		return id[:8]
	}
	return id
}

// oneline keeps every entry on one line: the views render one entry per line,
// and a newline arriving over HTTP must not split one into two.
func oneline(s string) string {
	return strings.TrimSpace(strings.NewReplacer("\r", " ", "\n", " ", "\t", " ").Replace(s))
}

type Store struct {
	db     *sql.DB
	events *Broker
	now    func() time.Time
	// The server this process is; every row it writes is attributed to it.
	Self      string
	Migration MigrationResult
	Path      string
	// The newest schema version this binary knows.
	known  int
	prSync *prSyncer
	// heldAlive says whether a held agent's holder answers; set by the server.
	heldAlive func(id string) bool
	tools     toolSpecs
	scan      worktreeScan
	// repoDir holds this machine's clones.
	repoDir  string
	repoEdit sync.Mutex
}

func OpenStore(dbPath string, events *Broker) (*Store, error) {
	return openStore(dbPath, events, true)
}

// OpenStoreAsIs opens a database without upgrading it, for a one-off reader
// that should not change the schema under a running server.
func OpenStoreAsIs(dbPath string) (*Store, error) {
	return openStore(dbPath, nil, false)
}

func openStore(dbPath string, events *Broker, migrate bool) (*Store, error) {
	// '?', '#' and '%' in a path would otherwise be read as part of the URI.
	escaped := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(dbPath)
	dsn := "file:" + escaped + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One connection per process: writes from this process are serialised
	// here, and other processes (an import, another server on a shared
	// database) wait on SQLite's own lock with the busy timeout. _txlock takes
	// that lock at BEGIN: a deferred transaction that reads before it writes
	// fails with "database is locked" instead of waiting.
	db.SetMaxOpenConns(1)
	migrations, err := loadMigrations(migrationFS)
	if err != nil {
		db.Close()
		return nil, err
	}
	latest := migrations[len(migrations)-1].version
	var result MigrationResult
	if migrate {
		result, err = migrateDB(context.Background(), db, dbPath, migrations, time.Now())
	} else if result, err = checkSchema(context.Background(), db, latest); err == nil && result.From < latest {
		err = fmt.Errorf("%s is at schema v%d and this iworkd reads v%d; start the server first ('iwork server start'), which upgrades it", dbPath, result.From, latest)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	if events == nil {
		events = NewBroker()
	}
	return &Store{db: db, events: events, now: time.Now, Migration: result, Path: dbPath, known: latest}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) at() string { return s.now().UTC().Format(time.RFC3339) }

type execQuerier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// tx runs fn in one transaction. Every write also records what changed, in
// the same transaction, so each server's panel can follow writes made by
// every other server on a shared database.
func (s *Store) tx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) change(ctx context.Context, q execQuerier, kind, projectID, taskID string) error {
	_, err := q.ExecContext(ctx, `INSERT INTO changes(server_id, kind, project_id, task_id, at) VALUES(?,?,?,?,?)`,
		nullable(s.Self), kind, nullable(projectID), nullable(taskID), s.at())
	return err
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// Scope names what a piece of memory belongs to: a project, a task, or a task
// within a project. Most writes take one, resolved from the caller's marker.
type Scope struct {
	ProjectID string
	TaskID    string
	SessionID string
	// PlanID is the plan a decision or a question is made for, by its lead.
	PlanID int64
}

func (sc Scope) valid() error {
	if sc.ProjectID == "" && sc.TaskID == "" {
		return invalidf("this needs a project or a task")
	}
	return nil
}
