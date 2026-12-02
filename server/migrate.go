package main

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"time"
)

// Schema changes ship as numbered SQL files in migrations/, compiled into the
// binary and applied in order when a database is opened. Rules, because one
// database may be shared by several machines on different releases:
//
//   - never edit a migration that has shipped; add the next number
//   - expand before contract: add columns and tables in one release, stop
//     using old ones, and drop them only in a later one
//   - each migration says, in a '-- compatible-with: N' line, the oldest
//     schema a server may know and still run against the result; one that
//     only adds things names the version before it
//   - every version needs a fixture in testdata/db (see schema_test.go)
//
// A database ahead of the binary is used only if every migration since the
// binary's newest declared it compatible.

//go:embed migrations/*.sql
var migrationFS embed.FS

var (
	migrationNameRe = regexp.MustCompile(`^(\d{4})_([a-z0-9_]+)\.sql$`)
	compatibleRe    = regexp.MustCompile(`(?m)^-- compatible-with: (\d+)[ \t]*$`)
)

var ErrSchemaTooNew = errors.New("database schema is newer than this iworkd")

type migration struct {
	version        int
	name           string
	sql            string
	compatibleWith int
}

type MigrationResult struct {
	From   int
	To     int
	Backup string
	// Newer: the database is ahead of this binary but declares it compatible.
	Newer bool
}

func loadMigrations(fsys fs.FS) ([]migration, error) {
	entries, err := fs.ReadDir(fsys, "migrations")
	if err != nil {
		return nil, err
	}
	var out []migration
	for _, e := range entries {
		m := migrationNameRe.FindStringSubmatch(e.Name())
		if m == nil {
			return nil, fmt.Errorf("migration file %q is not named NNNN_name.sql", e.Name())
		}
		body, err := fs.ReadFile(fsys, path.Join("migrations", e.Name()))
		if err != nil {
			return nil, err
		}
		v, _ := strconv.Atoi(m[1])
		c := compatibleRe.FindStringSubmatch(string(body))
		if c == nil {
			return nil, fmt.Errorf("migration %s has no '-- compatible-with: N' line", e.Name())
		}
		compat, _ := strconv.Atoi(c[1])
		if compat < 1 || compat > v {
			return nil, fmt.Errorf("migration %s: compatible-with %d must be between 1 and %d", e.Name(), compat, v)
		}
		out = append(out, migration{version: v, name: e.Name(), sql: string(body), compatibleWith: compat})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	for i, m := range out {
		if m.version != i+1 {
			return nil, fmt.Errorf("migrations must be numbered 1, 2, 3… without gaps; found %s at position %d", m.name, i+1)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no migrations")
	}
	return out, nil
}

func schemaVersion(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (int, error) {
	var v int
	err := q.QueryRowContext(ctx, `SELECT coalesce(max(version), 0) FROM schema_migrations`).Scan(&v)
	return v, err
}

func minReaderSchema(ctx context.Context, db *sql.DB) (int, error) {
	var v string
	if err := db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'min_reader_schema'`).Scan(&v); err != nil {
		return 0, fmt.Errorf("reading the schema's compatibility: %w", err)
	}
	return strconv.Atoi(v)
}

// migrateDB brings the database up to the newest migration.
//
//   - A database that already holds data is first copied to
//     <db>.bak-v<N>-<time>, outside any transaction (VACUUM INTO cannot run in
//     one), so a migration gone wrong can always be undone by hand.
//   - The migrations run under BEGIN IMMEDIATE, which a second process opening
//     the same file waits on, and the version is re-read once the lock is held;
//     if another process migrated in between, the backup just taken is of the
//     wrong version and is removed.
//   - Foreign keys are off while they run: SQLite cannot change that inside a
//     transaction, and with them on, the drop of a rebuilt table cascades and
//     empties every table that references it. foreign_key_check runs before
//     the commit instead.
//   - A database with tables of its own and no schema_migrations is somebody
//     else's, and is refused before anything is written to it.
func migrateDB(ctx context.Context, db *sql.DB, dbPath string, ms []migration, now time.Time) (MigrationResult, error) {
	latest := ms[len(ms)-1].version
	res, err := checkSchema(ctx, db, latest)
	if err != nil || res.From >= latest {
		return res, err
	}
	cur := res.From
	if cur > 0 && dbPath != "" {
		if res.Backup, err = backupPath(dbPath, cur, now); err != nil {
			return res, err
		}
		if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, res.Backup); err != nil {
			return res, fmt.Errorf("backing up before the schema upgrade: %w", err)
		}
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		return res, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
		return res, err
	}
	defer conn.ExecContext(context.Background(), `PRAGMA foreign_keys = ON`)
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return res, err
	}
	rollback := func(err error) (MigrationResult, error) {
		_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		if res.Backup != "" {
			err = fmt.Errorf("%w (nothing was changed; a copy taken before trying is at %s)", err, res.Backup)
		}
		return res, err
	}
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations(
		version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at TEXT NOT NULL);
		CREATE TABLE IF NOT EXISTS meta(key TEXT PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		return rollback(err)
	}
	locked, err := schemaVersion(ctx, conn)
	if err != nil {
		return rollback(err)
	}
	if locked != cur {
		if res.Backup != "" {
			_ = os.Remove(res.Backup)
			res.Backup = ""
		}
		res.From, cur = locked, locked
	}
	for _, m := range ms {
		if m.version <= cur {
			continue
		}
		if _, err := conn.ExecContext(ctx, m.sql); err != nil {
			return rollback(fmt.Errorf("schema migration %s failed: %w", m.name, err))
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO schema_migrations(version, name, applied_at) VALUES(?, ?, ?)`,
			m.version, m.name, now.UTC().Format(time.RFC3339)); err != nil {
			return rollback(err)
		}
	}
	need := 1
	for _, m := range ms {
		need = max(need, m.compatibleWith)
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO meta(key, value) VALUES('min_reader_schema', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, strconv.Itoa(need)); err != nil {
		return rollback(err)
	}
	if bad, err := foreignKeyViolations(ctx, conn); err != nil {
		return rollback(err)
	} else if bad != "" {
		return rollback(fmt.Errorf("schema migrations left rows pointing at nothing (%s); not committed", bad))
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return rollback(err)
	}
	res.To = latest
	return res, nil
}

// checkSchema says where the database stands against a binary that knows up
// to schema latest, without writing to it.
func checkSchema(ctx context.Context, db *sql.DB, latest int) (MigrationResult, error) {
	tracked, foreign, err := inspectDB(ctx, db)
	if err != nil {
		return MigrationResult{}, err
	}
	if !tracked && foreign != "" {
		return MigrationResult{}, fmt.Errorf("this database is not iwork's (it has a table %q and no schema_migrations); point --db at a new file", foreign)
	}
	cur := 0
	if tracked {
		if cur, err = schemaVersion(ctx, db); err != nil {
			return MigrationResult{}, err
		}
	}
	res := MigrationResult{From: cur, To: cur}
	if cur > latest {
		need, err := minReaderSchema(ctx, db)
		if err != nil {
			return res, err
		}
		if latest < need {
			return res, fmt.Errorf("%w: the database is at schema v%d and needs iwork that knows at least v%d; this one knows up to v%d. Upgrade iwork on this machine", ErrSchemaTooNew, cur, need, latest)
		}
		res.Newer = true
	}
	return res, nil
}

// inspectDB says whether the database tracks iwork migrations, and names a
// table of its own if it has one.
func inspectDB(ctx context.Context, db *sql.DB) (tracked bool, foreign string, err error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return false, "", err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, "", err
		}
		switch {
		case name == "schema_migrations":
			tracked = true
		case name != "meta" && foreign == "":
			foreign = name
		}
	}
	return tracked, foreign, rows.Err()
}

func foreignKeyViolations(ctx context.Context, conn *sql.Conn) (string, error) {
	rows, err := conn.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	if rows.Next() {
		var table, parent string
		var rowid sql.NullInt64
		var fkid int
		if err := rows.Scan(&table, &rowid, &parent, &fkid); err != nil {
			return "", err
		}
		return fmt.Sprintf("%s row %d references a missing %s", table, rowid.Int64, parent), nil
	}
	return "", rows.Err()
}

// backupPath never reuses a name: two upgrades in one second must not leave
// one backup where there should be two.
func backupPath(dbPath string, version int, now time.Time) (string, error) {
	base := fmt.Sprintf("%s.bak-v%d-%s", dbPath, version, now.UTC().Format("20060102T150405Z"))
	for i := 0; i < 100; i++ {
		p := base
		if i > 0 {
			p = fmt.Sprintf("%s.%d", base, i)
		}
		if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
			return p, nil
		}
	}
	return "", fmt.Errorf("could not find a free backup name beside %s", dbPath)
}

// SchemaVersion is the version the open database is at.
func (s *Store) SchemaVersion(ctx context.Context) int {
	v, _ := schemaVersion(ctx, s.db)
	return v
}
