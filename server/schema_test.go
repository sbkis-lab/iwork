package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// Every schema version that has shipped keeps a fixture: a database written at
// that version (testdata/db/vN.db), what it exported then (vN-export/), and
// every row of every table (vN-tables.txt). TestUpgradeFromEverySchemaVersion
// opens a copy of each with today's binary, which migrates it, and requires the
// export to be the same and every value that existed to be unchanged.
//
// Adding migration N: run
//
//	go test -run TestWriteSchemaFixture -write-schema-fixture
//
// to add vN.db, vN-export/ and vN-tables.txt, and commit them with the migration.
var writeSchemaFixture = flag.Bool("write-schema-fixture", false, "write testdata/db/v<latest> from the current schema")

func latestVersion(t *testing.T) int {
	t.Helper()
	ms, err := loadMigrations(migrationFS)
	if err != nil {
		t.Fatal(err)
	}
	return ms[len(ms)-1].version
}

func mig(body string, compat int) *fstest.MapFile {
	return &fstest.MapFile{Data: []byte(fmt.Sprintf("-- compatible-with: %d\n%s", compat, body))}
}

func TestMigrationsAreNumberedAndDeclareCompatibility(t *testing.T) {
	latestVersion(t)
	for name, fsys := range map[string]fstest.MapFS{
		"a gap":            {"migrations/0001_a.sql": mig("CREATE TABLE a(x);", 1), "migrations/0003_c.sql": mig("CREATE TABLE c(x);", 2)},
		"a misnamed file":  {"migrations/1_a.sql": mig("x", 1)},
		"no compatibility": {"migrations/0001_a.sql": {Data: []byte("CREATE TABLE a(x);")}},
		"compat too high":  {"migrations/0001_a.sql": mig("CREATE TABLE a(x);", 2)},
	} {
		if _, err := loadMigrations(fsys); err == nil {
			t.Errorf("%s must be refused", name)
		}
	}
}

func openRaw(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

func TestMigrateUpgradesAndKeepsABackup(t *testing.T) {
	ctx := context.Background()
	v1 := fstest.MapFS{"migrations/0001_init.sql": mig("CREATE TABLE notes(id INTEGER PRIMARY KEY, body TEXT);", 1)}
	v2 := fstest.MapFS{
		"migrations/0001_init.sql":   v1["migrations/0001_init.sql"],
		"migrations/0002_author.sql": mig("ALTER TABLE notes ADD COLUMN author TEXT NOT NULL DEFAULT '';", 1),
	}
	path := filepath.Join(t.TempDir(), "x.db")
	db := openRaw(t, path)
	ms1, _ := loadMigrations(v1)
	if r, err := migrateDB(ctx, db, path, ms1, time.Now()); err != nil || r.From != 0 || r.To != 1 || r.Backup != "" {
		t.Fatalf("fresh database: %+v %v", r, err)
	}
	if _, err := db.Exec(`INSERT INTO notes(body) VALUES('kept')`); err != nil {
		t.Fatal(err)
	}
	ms2, _ := loadMigrations(v2)
	r, err := migrateDB(ctx, db, path, ms2, time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC))
	if err != nil || r.From != 1 || r.To != 2 || !strings.HasSuffix(r.Backup, "x.db.bak-v1-20270102T030405Z") {
		t.Fatalf("upgrade: %+v %v", r, err)
	}
	if v, _ := schemaVersion(ctx, openRaw(t, r.Backup)); v != 1 {
		t.Fatalf("the backup is the database as it was: v%d", v)
	}
	var author string
	if err := db.QueryRow(`SELECT author FROM notes WHERE body = 'kept'`).Scan(&author); err != nil {
		t.Fatalf("data survives and gains the column: %v", err)
	}
	if r, err := migrateDB(ctx, db, path, ms2, time.Now()); err != nil || r.From != 2 || r.Backup != "" {
		t.Fatalf("an up-to-date database is left alone: %+v %v", r, err)
	}

	// An older machine on the same database: v2 only added a column and said
	// v1 servers may keep running, so a v1 binary carries on.
	r, err = migrateDB(ctx, db, path, ms1, time.Now())
	if err != nil || !r.Newer {
		t.Fatalf("a compatible newer database is used: %+v %v", r, err)
	}
	v3 := fstest.MapFS{
		"migrations/0001_init.sql":   v2["migrations/0001_init.sql"],
		"migrations/0002_author.sql": v2["migrations/0002_author.sql"],
		"migrations/0003_drop.sql":   mig("ALTER TABLE notes DROP COLUMN body;", 3),
	}
	ms3, _ := loadMigrations(v3)
	if _, err := migrateDB(ctx, db, path, ms3, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := migrateDB(ctx, db, path, ms2, time.Now()); !errors.Is(err, ErrSchemaTooNew) || !strings.Contains(err.Error(), "at least v3") {
		t.Fatalf("a migration that breaks older readers stops them: %v", err)
	}
}

// 0003 repairs data, not schema: sessions whose state_at fell behind their
// latest start or resume get it back; the rest are left alone.
func TestSessionStateAtRepairMigration(t *testing.T) {
	ctx := context.Background()
	all, err := loadMigrations(migrationFS)
	if err != nil || len(all) < 3 || all[2].compatibleWith != 2 {
		t.Fatalf("0003 must exist and be compatible with v2: %v", err)
	}
	s := newStore(t)
	p, err := s.CreateProject(ctx, "p", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO sessions(id, role, project_id, started_at, state, state_at, ended_at) VALUES
			('stale', 'master', '` + p.ID + `', '2026-01-01T00:00:00Z', 'idle', '2026-01-01T00:00:00Z', NULL),
			('fresh', 'master', '` + p.ID + `', '2026-01-01T00:00:00Z', 'working', '2026-03-01T00:00:00Z', NULL),
			('ended', 'master', '` + p.ID + `', '2026-01-01T00:00:00Z', 'idle', '2026-01-01T00:00:00Z', '2026-02-01T00:00:00Z'),
			('quiet', 'master', '` + p.ID + `', '2026-01-01T00:00:00Z', 'idle', '2026-01-01T00:00:00Z', NULL)`,
		`INSERT INTO session_events(session_id, event, at) VALUES
			('stale', 'started', '2026-01-01T00:00:00Z'), ('stale', 'resumed', '2026-02-01T00:00:00Z'), ('stale', 'ended', '2026-04-01T00:00:00Z'),
			('fresh', 'started', '2026-01-01T00:00:00Z'), ('fresh', 'resumed', '2026-02-01T00:00:00Z'),
			('ended', 'resumed', '2026-02-01T00:00:00Z')`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	state := func() map[string]string {
		rows, err := s.db.Query(`SELECT id, state_at FROM sessions`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]string{}
		for rows.Next() {
			var id, at string
			if err := rows.Scan(&id, &at); err != nil {
				t.Fatal(err)
			}
			out[id] = at
		}
		return out
	}
	if _, err := s.db.Exec(all[2].sql); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"stale": "2026-02-01T00:00:00Z",
		"fresh": "2026-03-01T00:00:00Z",
		"ended": "2026-01-01T00:00:00Z",
		"quiet": "2026-01-01T00:00:00Z",
	}
	got := state()
	for id, at := range want {
		if got[id] != at {
			t.Errorf("session %s: state_at %s, want %s", id, got[id], at)
		}
	}
	if _, err := s.db.Exec(all[2].sql); err != nil {
		t.Fatal(err)
	}
	if again := state(); fmt.Sprint(again) != fmt.Sprint(got) {
		t.Errorf("running it twice changed something: %v then %v", got, again)
	}
}

func TestFailedMigrationChangesNothing(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "x.db")
	db := openRaw(t, path)
	ms1, _ := loadMigrations(fstest.MapFS{"migrations/0001_init.sql": mig("CREATE TABLE a(x);", 1)})
	if _, err := migrateDB(ctx, db, path, ms1, time.Now()); err != nil {
		t.Fatal(err)
	}
	broken, _ := loadMigrations(fstest.MapFS{
		"migrations/0001_init.sql": mig("CREATE TABLE a(x);", 1),
		"migrations/0002_ok.sql":   mig("CREATE TABLE b(x);", 1),
		"migrations/0003_bad.sql":  mig("ALTER TABLE nowhere ADD COLUMN y;", 1),
	})
	_, err := migrateDB(ctx, db, path, broken, time.Now())
	if err == nil || !strings.Contains(err.Error(), "0003_bad.sql") || !strings.Contains(err.Error(), ".bak-v1-") {
		t.Fatalf("the error names the migration and the backup: %v", err)
	}
	if v, _ := schemaVersion(ctx, db); v != 1 {
		t.Fatalf("all or nothing: still v1, got v%d", v)
	}
}

func TestOpenRefusesAForeignDatabase(t *testing.T) {
	for _, table := range []string{"projects", "widgets"} {
		path := filepath.Join(t.TempDir(), "other.db")
		db := openRaw(t, path)
		if _, err := db.Exec(`CREATE TABLE ` + table + `(x)`); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenStore(path, nil); err == nil || !strings.Contains(err.Error(), "not iwork's") {
			t.Fatalf("a database with a table %q must be refused: %v", table, err)
		}
		var n int
		_ = db.QueryRow(`SELECT count(*) FROM sqlite_master`).Scan(&n)
		if n != 1 {
			t.Fatalf("and nothing written into it: %d objects", n)
		}
	}
}

// The rebuild a later migration would do to change a column: with foreign
// keys on, the DROP would cascade and empty every table that references it.
func TestATableRebuildKeepsTheRowsThatReferenceIt(t *testing.T) {
	ctx := context.Background()
	projects, tasks := writeFixture(t)
	s := newStore(t)
	if _, err := Import(ctx, s, ImportOptions{ProjectsDir: projects, TasksDir: tasks}); err != nil {
		t.Fatal(err)
	}
	var before int
	_ = s.db.QueryRow(`SELECT count(*) FROM log_entries`).Scan(&before)
	shipped := fstest.MapFS{}
	entries, _ := fs.ReadDir(migrationFS, "migrations")
	for _, e := range entries {
		body, _ := fs.ReadFile(migrationFS, "migrations/"+e.Name())
		shipped["migrations/"+e.Name()] = &fstest.MapFile{Data: body}
	}
	next := fmt.Sprintf("migrations/%04d_rebuild.sql", len(entries)+1)
	shipped[next] = mig(`
CREATE TABLE projects_new(id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE COLLATE NOCASE, created_on TEXT NOT NULL REFERENCES servers(id),
	created_at TEXT NOT NULL, created_by TEXT REFERENCES sessions(id) ON DELETE SET NULL, archived_at TEXT, colour TEXT);
INSERT INTO projects_new(id, name, created_on, created_at, created_by, archived_at)
	SELECT id, name, created_on, created_at, created_by, archived_at FROM projects;
DROP TABLE projects;
ALTER TABLE projects_new RENAME TO projects;`, 1)
	withRebuild, err := loadMigrations(shipped)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := migrateDB(ctx, s.db, s.Path, withRebuild, time.Now()); err != nil || r.To != len(entries)+1 {
		t.Fatalf("the rebuild ran: %+v %v", r, err)
	}
	var after, fk int
	_ = s.db.QueryRow(`SELECT count(*) FROM log_entries`).Scan(&after)
	_ = s.db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk)
	if after != before || before == 0 || fk != 1 {
		t.Fatalf("log entries before %d, after the rebuild %d; foreign keys %d", before, after, fk)
	}
}

func TestBackupsNeverOverwriteEachOther(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	first, _ := backupPath(filepath.Join(dir, "x.db"), 1, now)
	_ = os.WriteFile(first, []byte("taken"), 0o600)
	if second, _ := backupPath(filepath.Join(dir, "x.db"), 1, now); first == second {
		t.Fatalf("the second backup reuses %s", first)
	}
}

func fixtureVersions(t *testing.T) []int {
	var out []int
	for v := 1; v <= latestVersion(t); v++ {
		out = append(out, v)
	}
	return out
}

func TestEverySchemaVersionHasAFixture(t *testing.T) {
	for _, v := range fixtureVersions(t) {
		for _, p := range []string{fmt.Sprintf("testdata/db/v%d.db", v), fmt.Sprintf("testdata/db/v%d-export", v), fmt.Sprintf("testdata/db/v%d-tables.txt", v)} {
			if _, err := os.Stat(p); err != nil {
				t.Errorf("schema v%d has no %s; run: go test -run TestWriteSchemaFixture -write-schema-fixture", v, p)
			}
		}
	}
}

func TestUpgradeFromEverySchemaVersion(t *testing.T) {
	defer inUTC()()
	ctx := context.Background()
	for _, v := range fixtureVersions(t) {
		t.Run(fmt.Sprintf("v%d", v), func(t *testing.T) {
			body, err := os.ReadFile(fmt.Sprintf("testdata/db/v%d.db", v))
			if err != nil {
				t.Skip("no fixture; TestEverySchemaVersionHasAFixture reports it")
			}
			path := filepath.Join(t.TempDir(), "iwork.db")
			if err := os.WriteFile(path, body, 0o600); err != nil {
				t.Fatal(err)
			}
			s, err := OpenStore(path, nil)
			if err != nil {
				t.Fatalf("opening a v%d database: %v", v, err)
			}
			defer s.Close()
			if got := s.SchemaVersion(ctx); got != latestVersion(t) {
				t.Fatalf("migrated to v%d, want v%d", got, latestVersion(t))
			}
			out := filepath.Join(t.TempDir(), "export")
			if _, err := Export(ctx, s, out, nil); err != nil {
				t.Fatal(err)
			}
			compareTrees(t, fmt.Sprintf("testdata/db/v%d-export", v), out)
			want, err := os.ReadFile(fmt.Sprintf("testdata/db/v%d-tables.txt", v))
			if err != nil {
				t.Fatal(err)
			}
			withoutSeeds(t, s, v)
			got, wantRows := withoutReaderFloor(dumpTables(t, s.db, dumpColumns(string(want)))), withoutReaderFloor(string(want))
			if got != wantRows {
				t.Errorf("rows a v%d database held changed in the upgrade:\n%s", v, firstDiff(wantRows, got))
			}
		})
	}
}

// seeded are the rows a migration adds to a table older than itself: new
// built-in agent types. They are not data an older database held.
var seeded = map[int][]string{22: {reviewMasterSlug, reviewFinderSlug}, 36: {planLeadSlug, planAnalyzerSlug}}

func withoutSeeds(t *testing.T, s *Store, from int) {
	t.Helper()
	for v, slugs := range seeded {
		for _, slug := range slugs {
			if from >= v {
				continue
			}
			if res, err := s.db.Exec("DELETE FROM agent_types WHERE slug = ? AND builtin = 1", slug); err != nil {
				t.Fatal(err)
			} else if n, _ := res.RowsAffected(); n != 1 {
				t.Errorf("the upgrade from v%d did not add the agent type %s", from, slug)
			}
		}
	}
}

// A migration that declares a higher compatible-with raises min_reader_schema
// by design; it is derived from the migrations, not data an upgrade must keep.
func withoutReaderFloor(dump string) string {
	var keep []string
	for _, line := range strings.Split(dump, "\n") {
		if !strings.HasPrefix(line, "min_reader_schema | ") {
			keep = append(keep, line)
		}
	}
	return strings.Join(keep, "\n")
}

func TestAV1DatabaseComesUpWithEverythingActive(t *testing.T) {
	body, err := os.ReadFile("testdata/db/v1.db")
	if err != nil {
		t.Skip("no v1 fixture")
	}
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "iwork.db")
	_ = os.WriteFile(path, body, 0o600)
	s, err := OpenStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var total, active, queued int
	_ = s.db.QueryRow(`SELECT count(*), count(*) FILTER (WHERE status = 'active') FROM log_entries`).Scan(&total, &active)
	_ = s.db.QueryRow(`SELECT count(*) FROM todos WHERE queued_at IS NOT NULL OR assigned_task_id IS NOT NULL`).Scan(&queued)
	if total == 0 || active != total || queued != 0 {
		t.Fatalf("after the upgrade: %d entries, %d active; %d todos in the queue", total, active, queued)
	}
	p, _ := s.ResolveProject(ctx, "billing")
	if es, _ := s.Log(ctx, LogFilter{ProjectID: p.ID}); len(es) == 0 || es[0].Status != "active" {
		t.Fatalf("agents still see the log: %+v", es)
	}
}

// The guard on the guard: losing rows the export never shows must fail.
func TestTableDumpCatchesRowsTheExportDoesNotShow(t *testing.T) {
	want, err := os.ReadFile("testdata/db/v1-tables.txt")
	if err != nil {
		t.Skip("no v1 fixture")
	}
	body, _ := os.ReadFile("testdata/db/v1.db")
	path := filepath.Join(t.TempDir(), "iwork.db")
	_ = os.WriteFile(path, body, 0o600)
	s, err := OpenStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.db.Exec(`DELETE FROM document_revisions`); err != nil {
		t.Fatal(err)
	}
	if dumpTables(t, s.db, dumpColumns(string(want))) == string(want) {
		t.Fatal("losing every revision went unnoticed")
	}
}

func firstDiff(want, got string) string {
	w, g := strings.Split(want, "\n"), strings.Split(got, "\n")
	for i := 0; i < len(w) || i < len(g); i++ {
		var a, b string
		if i < len(w) {
			a = w[i]
		}
		if i < len(g) {
			b = g[i]
		}
		if a != b {
			return fmt.Sprintf("line %d\n  was: %s\n  now: %s", i+1, a, b)
		}
	}
	return ""
}

func compareTrees(t *testing.T, want, got string) {
	t.Helper()
	seen := map[string]bool{}
	_ = filepath.WalkDir(want, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(want, p)
		seen[rel] = true
		a, _ := os.ReadFile(p)
		b, err := os.ReadFile(filepath.Join(got, rel))
		if err != nil || !bytes.Equal(a, b) {
			t.Errorf("%s differs after the upgrade (%v)", rel, err)
		}
		return nil
	})
	_ = filepath.WalkDir(got, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(got, p)
		if !seen[rel] {
			t.Errorf("%s appeared after the upgrade", rel)
		}
		return nil
	})
}

// Not a test unless asked: writes the newest schema's fixture from the import
// fixture plus rows written the way the API writes them. Views print local
// time, so it runs in UTC to be the same on every machine.
func TestWriteSchemaFixture(t *testing.T) {
	if !*writeSchemaFixture {
		t.Skip("run with -write-schema-fixture to (re)write the newest version's fixture")
	}
	defer inUTC()()
	ctx := context.Background()
	projects, tasks := writeFixture(t)
	s := newStore(t)
	// The fixture is committed: it must not carry the identity of the machine
	// that wrote it.
	if _, err := s.db.Exec(`UPDATE servers SET name = 'fixture-machine', hostname = 'fixture-host',
		fingerprint = NULL, os_user = 'fixture', platform = 'test/test', panel_url = NULL WHERE id = ?`, s.Self); err != nil {
		t.Fatal(err)
	}
	if _, err := Import(ctx, s, ImportOptions{ProjectsDir: projects, TasksDir: tasks}); err != nil {
		t.Fatal(err)
	}
	fixedClock(s)
	p := mustProject(t, s, "billing")
	two, _ := s.ResolveTask(ctx, "feat-two")
	if err := s.StartSession(ctx, NewSession{ID: "sess-9", Role: "task", TaskID: two.ID, Pane: "%9"}); err != nil {
		t.Fatal(err)
	}
	sc := Scope{ProjectID: p.ID, TaskID: two.ID, SessionID: "sess-9"}
	if _, err := s.AppendLog(ctx, sc, "decision", "written through the API"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddTodo(ctx, sc, "a todo from the API"); err != nil {
		t.Fatal(err)
	}
	writeQueueAndRevisions(t, s, sc)
	writePRsAndGates(t, s, sc)
	writeTools(t, s)
	writeBranches(t, s, tasks)
	writeTaken(t, s, sc)
	writeAssistant(t, s)
	writeReviews(t, s)
	writeProposalModels(t, s)
	writePRState(t, s)
	writeAttention(t, s)
	writeMessages(t, s)
	writeSearchLog(t, s)
	writePendingBriefs(t, s)
	writeAgentTypes(t, s)
	writeAccounts(t, s)
	writePlans(t, s, p)
	if err := s.tx(ctx, func(tx *sql.Tx) error {
		return s.addNotices(ctx, tx, []Notice{{Kind: "approved", Login: "fixture", Key: "approved example/api#12", Title: "someone approved api#12", Body: "Cursor pagination", URL: "https://github.com/example/api/pull/12"}})
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSessionState(ctx, "sess-9", "waiting"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutDoc(ctx, Scope{ProjectID: p.ID}, "notes/plan.md", "", []byte("# Plan\n\nRevised.\n")); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTemplate(ctx, "task-session", "", "custom {{.Task.Name}}\n", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRepoGroup(ctx, "stack", "api web"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRepo(ctx, "web", "The web app.", []RepoUse{{Uses: "api", What: "pagination"}}, "operator"); err != nil {
		t.Fatal(err)
	}
	v := latestVersion(t)
	db := fmt.Sprintf("testdata/db/v%d.db", v)
	out := fmt.Sprintf("testdata/db/v%d-export", v)
	_ = os.MkdirAll("testdata/db", 0o755)
	_ = os.Remove(db)
	_ = os.RemoveAll(out)
	if _, err := s.db.Exec(`VACUUM INTO ?`, db); err != nil {
		t.Fatal(err)
	}
	if _, err := Export(ctx, s, out, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fmt.Sprintf("testdata/db/v%d-tables.txt", v), []byte(dumpTables(t, s.db, nil)), 0o644); err != nil {
		t.Fatal(err)
	}
}

// writePlans leaves a plan with every kind of row, a lead's session, and a
// decision and a question made for it.
func writePlans(t *testing.T, s *Store, p Project) {
	t.Helper()
	ctx := context.Background()
	pl, err := s.CreatePlan(ctx, Scope{ProjectID: p.ID}, "Paid plans", "")
	if err != nil {
		t.Fatal(err)
	}
	st, err := s.AddStory(ctx, pl.ID, StoryEdit{Actor: ptr("Tenant"), Title: ptr("pays by card"), Change: ptr("new"), Today: ptr("by transfer")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddCriterion(ctx, pl.ID, CriterionEdit{Story: &st.ID, Text: ptr("Given a card, then it is charged")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddCriterion(ctx, pl.ID, CriterionEdit{Text: ptr("Docs updated")}); err != nil {
		t.Fatal(err)
	}
	step, err := s.AddStep(ctx, pl.ID, StepEdit{Title: ptr("schema"), Brief: ptr("Add the tables."), DoD: ptr("migrated"), Repos: ptr("api"), Size: ptr("small")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutPlanSection(ctx, Scope{ProjectID: p.ID}, pl.ID, "why", []byte("# Why\n\nMoney.\n")); err != nil {
		t.Fatal(err)
	}
	if err := s.StartSession(ctx, NewSession{ID: "sess-lead", Agent: "claude", Role: "project", ProjectID: p.ID, PlanID: pl.ID}); err != nil {
		t.Fatal(err)
	}
	lead := Scope{ProjectID: p.ID, SessionID: "sess-lead", PlanID: pl.ID}
	if _, err := s.AppendLog(ctx, lead, "decision", "cards first"); err != nil {
		t.Fatal(err)
	}
	q, err := s.CreateTodo(ctx, lead, NewTodo{Text: "Stripe or Adyen?", Kind: "decide"})
	if err != nil {
		t.Fatal(err)
	}
	ref := fmt.Sprintf("step:%d", step.ID)
	for _, l := range [][2]string{{"covers", fmt.Sprintf("story:%d", st.ID)}, {"depends_on", "todo:" + q.Handle}, {"builds_on", "section:why"}} {
		if _, err := s.AddLink(ctx, pl.ID, ref, l[0], l[1], "sess-lead"); err != nil {
			t.Fatal(err)
		}
	}
	writePlanTemplates(t, s, p)
	writePlanParts(t, s, pl)
	writePlanArtifact(t, s, pl, st.ID)
}

// writePlanArtifact fills what schema v38 added: a design of kind artifact,
// which shows a story and the flow writePlanParts made.
func writePlanArtifact(t *testing.T, s *Store, pl Plan, story int64) {
	t.Helper()
	if _, err := s.AddPlanPart(context.Background(), pl.ID, "artifact", PartEdit{Title: ptr("Pay by card"), URL: ptr("https://claude.ai/artifacts/example"),
		Covers: &[]int64{story}, Flows: &[]string{"Pay"}, Note: ptr("the card form")}); err != nil {
		t.Fatal(err)
	}
}

// writePlanParts fills what schema v37 added: a plan's summary and one design
// part of each kind.
func writePlanParts(t *testing.T, s *Store, pl Plan) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.EditPlan(ctx, pl.ID, PlanEdit{Summary: ptr("Tenants pay by card.")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetPlanField(ctx, pl.ID, "Invoice", "state", FieldEdit{Type: ptr("text"), Choices: ptr("draft|paid"), References: ptr("Customer"), Repo: ptr("api")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetFlowStep(ctx, pl.ID, "Pay", "Tenant pays", FlowStepEdit{Repo: ptr("web"), Gate: ptr("flag")}); err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		kind string
		e    PartEdit
	}{
		{"behaviour", PartEdit{Before: ptr("by transfer"), After: ptr("by card")}},
		{"repo", PartEdit{Repo: ptr("web"), Effect: ptr("works"), Text: ptr("reads the state")}},
		{"claim", PartEdit{Text: ptr("No card payments today"), Holds: ptr("yes"), Source: ptr("plan analyzer")}},
	} {
		if _, err := s.AddPlanPart(ctx, pl.ID, x.kind, x.e); err != nil {
			t.Fatal(err)
		}
	}
}

// writePlanTemplates fills what schema v36 added: an edit of the built-in
// plan template, one of the operator's, a plan made with it, and a consult
// its lead asked.
func writePlanTemplates(t *testing.T, s *Store, p Project) {
	t.Helper()
	ctx := context.Background()
	def := builtinPlanTemplate()
	def.ReadyNeeds = planAnalyzerSlug
	if _, err := s.SavePlanTemplate(ctx, def, false, "operator"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SavePlanTemplate(ctx, PlanTemplate{Slug: "with-sparring", Name: "With sparring", Lead: planLeadSlug, LeadInstructions: "Keep it small.",
		Companions: []PlanCompanion{{AgentType: planAnalyzerSlug}, {AgentType: "sparring-partner", Max: 3}}}, true, "operator"); err != nil {
		t.Fatal(err)
	}
	pl, err := s.CreatePlan(ctx, Scope{ProjectID: p.ID}, "Refunds", "with-sparring")
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.startConsult(ctx, Consult{PlanID: pl.ID, ProjectID: p.ID, Template: "with-sparring", AgentType: planAnalyzerSlug, Question: "Does today hold?",
		Agent: "claude", Model: "claude-opus-5-5", Effort: "high"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.finishConsult(ctx, id, "Holds: the refund table exists.", 0.4, 90*time.Second, nil); err != nil {
		t.Fatal(err)
	}
}

// writeAccounts fills what schemas v29 and v30 added: two accounts, the
// machine's login, and a session that ran under both.
func writeAccounts(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	for _, a := range []string{"a@example.com", "b@example.com"} {
		if err := s.PutAgentAccount(ctx, AgentUsage{Agent: "claude", Account: a, Email: a, Org: "Example", Plan: "team"}); err != nil {
			t.Fatal(err)
		}
		if err := s.PutAgentLogin(ctx, s.Self, agentLogin{Agent: "claude", Home: "/home/fixture/.claude", Account: a, Since: s.now()}); err != nil {
			t.Fatal(err)
		}
		if err := s.noteTurn(ctx, "sess-9"); err != nil {
			t.Fatal(err)
		}
	}
}

// writeQueueAndRevisions fills what schema v2 added: a revoked and a
// superseded entry, a queued todo, one assigned to a live task, and one back
// in the queue from a task that closed.
func writeQueueAndRevisions(t *testing.T, s *Store, sc Scope) {
	t.Helper()
	ctx := context.Background()
	old, err := s.AppendLog(ctx, sc, "decision", "offset pagination")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReviseLog(ctx, old.ID, "cursor pagination", sc.SessionID, sc); err != nil {
		t.Fatal(err)
	}
	wrong, err := s.AppendLog(ctx, sc, "decision", "no retries")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RevokeLog(ctx, wrong.ID, "the gateway 502s on cold start", "operator"); err != nil {
		t.Fatal(err)
	}
	var todos []Todo
	for _, text := range []string{"queued", "assigned to a live task", "back from a closed task"} {
		d, err := s.AddTodo(ctx, sc, text)
		if err != nil {
			t.Fatal(err)
		}
		todos = append(todos, d)
	}
	if _, err := s.SetTodoQueued(ctx, todos[0].ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AssignTodos(ctx, sc.TaskID, []int64{todos[1].ID}); err != nil {
		t.Fatal(err)
	}
	gone, err := s.CreateTask(ctx, NewTask{Name: "feat-gone", ProjectID: sc.ProjectID, Branch: "feat/gone"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AssignTodos(ctx, gone.ID, []int64{todos[2].ID}); err != nil {
		t.Fatal(err)
	}
	if err := s.CloseTask(ctx, gone.ID, "removed", ""); err != nil {
		t.Fatal(err)
	}
}

// writePRsAndGates fills what schema v4 added: synced PRs linked by branch, by
// an agent and unlinked, and todos of each kind with each kind of gate, open
// and waiting.
func writePRsAndGates(t *testing.T, s *Store, sc Scope) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.UpsertPRs(ctx, []PullRequest{
		{Repo: "example/api", Number: 12, Title: "Cursor pagination", URL: "https://github.com/example/api/pull/12", Author: "fixture",
			State: "open", Draft: true, HeadRef: "feat-two", BaseRef: "main", Checks: "pending", Review: "review_required",
			CreatedAt: "2026-12-01T09:00:00Z", UpdatedAt: "2026-12-01T10:00:00Z"},
		{Repo: "example/web", Number: 7, Title: "Staff org page", URL: "https://github.com/example/web/pull/7", Author: "fixture",
			State: "merged", HeadRef: "feat/web", BaseRef: "main", Checks: "success", Review: "approved",
			CreatedAt: "2026-11-28T09:00:00Z", UpdatedAt: "2026-11-30T10:00:00Z", MergedAt: "2026-11-30T10:00:00Z", MergeCommit: "0123abcd"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LinkPRsByBranch(ctx); err != nil {
		t.Fatal(err)
	}
	for _, r := range []PRRef{{"example/web", 7}, {"example/api", 99}} {
		if _, err := s.LinkPR(ctx, sc.TaskID, r, "agent"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.UnlinkPR(ctx, sc.TaskID, PRRef{"example/api", 99}); err != nil {
		t.Fatal(err)
	}
	for _, n := range []NewTodo{
		{Text: "a fix", Kind: "fix"},
		{Text: "after the pagination merges, drop offsets", Kind: "improve", After: "api#12 merges", GateRepo: "example/api"},
		{Text: "look at the staff page", Kind: "check", After: "example/web#7 deploys"},
		{Text: "which plan names", Kind: "decide", After: "2026-11-30"},
		{Text: "once legal signs off", Kind: "check", After: "legal signs off"},
	} {
		d, err := s.CreateTodo(ctx, sc, n)
		if err != nil {
			t.Fatal(err)
		}
		if d.Gate != nil && d.Gate.Kind == "manual" {
			if _, err := s.OpenGate(ctx, sc, d.Handle, 0, "operator"); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// writeTools fills what schema v5 added: gh with an account, a success and a
// failure, and the iwork CLI turned off.
func writeTools(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	if err := s.RegisterTool(ctx, ghTool(PRSyncConfig{On: true, Interval: 90 * time.Second, Days: 10, GH: "gh"})); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterTool(ctx, iworkTool(ServeConfig{})); err != nil {
		t.Fatal(err)
	}
	for _, r := range []ToolRun{
		{Tool: "gh", Op: "search PRs"},
		{Tool: "gh", Op: "check release v1.2.0 for web#7", Err: errors.New("gh exited 1: HTTP 502")},
		{Tool: "iwork", Op: "list repos"},
	} {
		if err := s.RecordToolRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetToolAccount(ctx, "gh", "fixture"); err != nil {
		t.Fatal(err)
	}
}

// writeBranches fills what schema v6 added: a branch only the scan saw, in a
// second worktree of a repo, and the PR a shipped entry names linked to its task.
func writeBranches(t *testing.T, s *Store, tasks string) {
	t.Helper()
	ctx := context.Background()
	linkedWorktree(t, filepath.Join(filepath.Dir(tasks), "repos", "api"), filepath.Join(tasks, "feat-two", "api-2"), "feat-two-extra", true)
	if _, err := s.ScanWorktrees(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LinkLoggedPRs(ctx); err != nil {
		t.Fatal(err)
	}
}

// writeTaken fills what schema v7 added: a todo an agent's session took for
// its task.
func writeTaken(t *testing.T, s *Store, sc Scope) {
	t.Helper()
	ctx := context.Background()
	d, err := s.AddTodo(ctx, sc, "taken by its agent")
	if err != nil {
		t.Fatal(err)
	}
	if res, err := s.TakeTodos(ctx, sc.TaskID, sc.SessionID, []string{d.Handle}, false); err != nil || res.Applied != 1 {
		t.Fatalf("take: %+v %v", res, err)
	}
}

// writeAssistant fills what schema v8 added: a conversation, its session in
// the assistant role, a pending proposal and a discarded one.
func writeAssistant(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	th, err := s.CreateThread(ctx, "why does the export fail?")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StartSession(ctx, NewSession{ID: "sess-a", Role: "assistant", Transcript: "/tmp/a.jsonl"}); err != nil {
		t.Fatal(err)
	}
	if err := s.TouchThread(ctx, th.ID, "sess-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddAction(ctx, th.ID, AssistantAction{Kind: "task", Task: &ProposedTask{Branch: "investigate/export", Repos: []string{"api"},
		Message: "Why does the export fail?"}}); err != nil {
		t.Fatal(err)
	}
	p, err := s.AddAction(ctx, th.ID, AssistantAction{Kind: "project", Project: &ProposedProject{Name: "exports", Goal: "Exports that work"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DecideAction(ctx, p.ID, "discarded", ""); err != nil {
		t.Fatal(err)
	}
}

// writeReviews fills what schema v9 added: a PR that asks the fixture's gh
// account and another login for review, one the account reviewed, and one
// merged after it approved.
func writeReviews(t *testing.T, s *Store) {
	t.Helper()
	if _, err := s.UpsertPRs(context.Background(), []PullRequest{
		{Repo: "example/api", Number: 31, Title: "Rate limit the export", URL: "https://github.com/example/api/pull/31", Author: "someone",
			State: "open", HeadRef: "someone/rate-limit", BaseRef: "main", Checks: "success", Review: "review_required",
			CreatedAt: "2026-12-02T09:00:00Z", UpdatedAt: "2026-12-02T11:00:00Z", Reviewers: []PRReviewer{
				{Login: "fixture", Requested: true, RequestedAt: "2026-12-02T09:30:00Z"},
				{Login: "other", Requested: true, RequestedAt: "2026-12-02T09:30:00Z", State: "commented", ReviewedAt: "2026-12-02T10:00:00Z"}}},
		{Repo: "example/web", Number: 8, Title: "Staff page copy", URL: "https://github.com/example/web/pull/8", Author: "someone",
			State: "open", HeadRef: "someone/copy", BaseRef: "main", Checks: "pending", Review: "changes_requested",
			CreatedAt: "2026-12-01T12:00:00Z", UpdatedAt: "2026-12-02T08:00:00Z", Reviewers: []PRReviewer{
				{Login: "fixture", State: "changes_requested", ReviewedAt: "2026-12-02T08:00:00Z"}}},
		{Repo: "example/web", Number: 6, Title: "Footer links", URL: "https://github.com/example/web/pull/6", Author: "someone",
			State: "merged", HeadRef: "someone/footer", BaseRef: "main", Checks: "success", Review: "approved",
			CreatedAt: "2026-11-27T12:00:00Z", UpdatedAt: "2026-11-29T08:00:00Z", MergedAt: "2026-11-29T08:00:00Z", MergeCommit: "4567beef", Reviewers: []PRReviewer{
				{Login: "fixture", State: "approved", ReviewedAt: "2026-11-28T08:00:00Z"}}},
	}); err != nil {
		t.Fatal(err)
	}
}

// writeProposalModels fills what schema v10 added: a proposed task that names
// its agent, model and effort, and why.
func writeProposalModels(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	ths, err := s.Threads(ctx, 1)
	if err != nil || len(ths) != 1 {
		t.Fatalf("the fixture's conversation: %v %v", ths, err)
	}
	if _, err := s.AddAction(ctx, ths[0].ID, AssistantAction{Kind: "task", Task: &ProposedTask{Branch: "fix/export-timeout", Repos: []string{"api"},
		Message: "The export times out for large accounts.", Agent: "claude", Model: "claude-opus-5-5", Effort: "high",
		Why: "money: invoices are exported"}}); err != nil {
		t.Fatal(err)
	}
}

// writePRState fills what schema v11 added: settings, a PR with its merge
// state, failing checks, assignees and a bot reviewer, a repo's merge methods,
// and the release holding a merged PR.
func writePRState(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	if err := s.SetSettings(ctx, map[string]string{settingPRWindow: "14", settingBotLogins: "Review-Helper, other-app"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertPRs(ctx, []PullRequest{{Repo: "example/api", Number: 40, Title: "Queue the export", URL: "https://github.com/example/api/pull/40", Author: "fixture",
		State: "open", HeadRef: "fixture/export-queue", BaseRef: "main", Checks: "failure", Review: "review_required", CreatedAt: "2026-12-02T08:00:00Z", UpdatedAt: "2026-12-02T09:00:00Z",
		Mergeable: "mergeable", MergeState: "blocked", AutoMerge: "squash", AutoMergeBy: "fixture", AutoMergeAt: "2026-12-02T09:30:00Z", InQueue: true, QueuePosition: 2, QueueState: "queued",
		QueueAt: "2026-12-02T09:40:00Z", QueueRequired: true, HeadOID: "89abcdef", Assignees: []string{"someone"},
		FailingChecks: []PRCheck{{Name: "lint", State: "failure", URL: "https://github.com/example/api/actions/runs/123/job/456"}, {Name: "tests", State: "pending"}},
		Reviewers: []PRReviewer{{Login: "someone", Requested: true, RequestedAt: "2026-12-02T08:30:00Z"},
			{Login: "igloo-code-reviewer", Bot: true, State: "commented", ReviewedAt: "2026-12-02T08:45:00Z"}}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertPRRepos(ctx, []PRRepo{{Repo: "example/api", Squash: true, Merge: false, Rebase: true, AutoMerge: true}}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetReleasedIn(ctx, PRRef{"example/web", 6}, "v1.2.0"); err != nil {
		t.Fatal(err)
	}
}

// writeAttention fills what schema v12 added: questions an agent asked (one
// open, one answered in the session), what a finished turn was found to be, an
// explicit wait on a pull request, the classifier's settings and its template.
func writeAttention(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	if _, _, err := s.AddQuestion(ctx, "sess-9", "Which plan should the export use?", "plan A", "agent", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddQuestion(ctx, "sess-9", "Keep the legacy columns?", "", "classifier", "2026-12-02T09:00:00Z#abc"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CloseQuestions(ctx, QuestionFilter{SessionID: "sess-9"}, []int64{2}, questionAnswered, byInSession, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.PutAttention(ctx, attentionRow{SessionID: "sess-9", Layer: layerTurn, Kind: kindReport, Source: srcClassifier, Actions: []string{"iwork rm -f feat-two"},
		Summary: "pushed the fix", TurnKey: "2026-12-02T09:00:00Z#abc"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WaitOnSomething(ctx, "sess-9", "CI on the export PR", &PRRef{"example/api", 40}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSettings(ctx, map[string]string{settingClassifyTurns: "off", settingClassifyModel: "claude-haiku-5-6"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTemplate(ctx, "turn-classifier", "", "classify {{.Message}}\n", ""); err != nil {
		t.Fatal(err)
	}
}

// writeMessages fills what schema v13 added: one message in each state.
func writeMessages(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	add := func(text string, ids ...int64) OutMessage {
		m, err := s.AddMessage(ctx, "sess-9", text, ids)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	if err := s.MessageFailed(ctx, add("> Which plan should the export use?\nplan A", 1).ID, "the agent is not running in its window"); err != nil {
		t.Fatal(err)
	}
	if err := s.MessageDelivered(ctx, add("> Keep the legacy columns?\nNo.", 2)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DismissMessage(ctx, add("> Which plan should the export use?\nplan B", 1).ID); err != nil {
		t.Fatal(err)
	}
	add("> Which plan should the export use?\nAgreed: plan A", 1)
}

// writeAgentTypes fills what schema v16 added: a type and a template of the
// operator's own, an edited builtin, the scope defaults and a project's own
// default, a task started from a template, a proposal naming one, and a master
// with a second session refused the role in the same project.
func writeAgentTypes(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.SaveAgentType(ctx, AgentType{Slug: "security-reviewer", Name: "Security reviewer", Description: "Checks auth and secrets.",
		Instructions: "Look for auth bypasses.", Agent: "claude", Model: "claude-opus-5-5", Effort: "high", Access: "read-only", AnswerFormat: "verdict",
		Knowledge: Knowledge{Docs: []string{"notes/plan.md"}, Repos: []string{"api"}}, Limits: Limits{MaxConsults: 5, TimeoutSeconds: 120}}, true, "operator"); err != nil {
		t.Fatal(err)
	}
	sp, _ := builtinType("sparring-partner")
	sp.Agent = "claude"
	if _, err := s.SaveAgentType(ctx, sp, false, "operator"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveTaskTemplate(ctx, TaskTemplate{Slug: "security-work", Name: "Security work", Executor: executorTypeSlug,
		Members: []TemplateMember{{AgentType: "security-reviewer", Role: "sign-off"}, {AgentType: "sparring-partner", Role: "consult"}}}, true, "operator"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetScopeDefaults(ctx, ScopeDefaults{MasterType: masterTypeSlug, InProject: "sparring", Standalone: defaultTemplateSlug}); err != nil {
		t.Fatal(err)
	}
	p, err := s.ResolveProject(ctx, "billing")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetProjectTemplate(ctx, p.ID, "accounting-work"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTask(ctx, NewTask{Name: "feat-ledger", ProjectID: p.ID, Branch: "feat/ledger", Template: "accounting-work",
		Repos: []TaskRepo{{Repo: "accounting-api", Branch: "feat/ledger", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.StartSession(ctx, NewSession{ID: "sess-m1", Role: "master", ProjectID: p.ID, Pane: "%3"}); err != nil {
		t.Fatal(err)
	}
	if role, _, err := s.RegisterSession(ctx, NewSession{ID: "sess-m2", Role: "master", ProjectID: p.ID, Pane: "%4"}); err != nil || role != "project" {
		t.Fatalf("a second master: %s %v", role, err)
	}
	ths, err := s.Threads(ctx, 1)
	if err != nil || len(ths) != 1 {
		t.Fatalf("the fixture's conversation: %v %v", ths, err)
	}
	if _, err := s.AddAction(ctx, ths[0].ID, AssistantAction{Kind: "task", Task: &ProposedTask{Branch: "fix/ledger-rounding", Repos: []string{"accounting-api"},
		Project: "billing", Message: "Invoices round each line.", Template: "accounting-work", Why: "money: the ledger"}}); err != nil {
		t.Fatal(err)
	}
}

// writePendingBriefs fills what schema v15 added: a brief waiting for its task
// to start and one already stored as a task's, whose text is gone. Fixed ids,
// so the fixture does not change from one run to the next.
func writePendingBriefs(t *testing.T, s *Store) {
	t.Helper()
	for _, row := range [][]any{
		{"brief-waiting", "# Waiting\n\nFor its task to start.\n", "2026-12-02T09:00:00Z", nil, "assistant"},
		{"brief-used", "", "2026-12-02T08:00:00Z", "2026-12-02T08:00:05Z", "panel"},
	} {
		if _, err := s.db.Exec(`INSERT INTO pending_briefs(id, text, created_at, consumed_at, created_by) VALUES(?,?,?,?,?)`, row...); err != nil {
			t.Fatal(err)
		}
	}
}

// writeSearchLog fills what schema v14 added: a search by an agent that found
// something and one the same session refined, and the retention setting.
func writeSearchLog(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	two, err := s.ResolveTask(ctx, "feat-two")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []SearchRecord{
		{Source: "cli", Actor: "agent", SessionID: "sess-9", TaskID: two.ID, ProjectID: two.ProjectID, Role: "task", Query: "export plan", Scope: "project", ScopeProjectID: two.ProjectID},
		{Source: "cli", Actor: "agent", SessionID: "sess-9", TaskID: two.ID, ProjectID: two.ProjectID, Role: "task", Query: "plan", Scope: "task", ScopeTaskID: two.ID, ScopeProjectID: two.ProjectID, Only: "doc",
			ResultCount: 1, Top: []LogHit{{Kind: "doc", Ref: "notes/plan.md", Title: "notes/plan.md", URL: "/doc?id=notes%2Fplan.md"}}, DurationMS: 4},
		{Source: "switch", Actor: "operator", Query: "billing", Scope: "all", ResultCount: 1, Top: []LogHit{{Kind: "project", Ref: "/p/x", Title: "billing", URL: "/p/x"}}},
	} {
		if _, err := s.RecordSearch(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetSettings(ctx, map[string]string{settingSearchLogDays: "30"}); err != nil {
		t.Fatal(err)
	}
}

// 0015 adds the briefs the server holds for tasks about to start: a v14
// database opens with none, and keeps one until it is used.
// 0036 seeds plan-lead and plan-analyzer; a type the operator already made
// under one of those names stays theirs, as their edit of the built-in.
func TestAV35OperatorsPlanLeadBecomesTheBuiltinsEdit(t *testing.T) {
	body, err := os.ReadFile("testdata/db/v35.db")
	if err != nil {
		t.Skip("no v35 fixture")
	}
	path := filepath.Join(t.TempDir(), "iwork.db")
	_ = os.WriteFile(path, body, 0o600)
	raw := openRaw(t, path)
	if _, err := raw.Exec(`INSERT INTO agent_types(slug, name, description, instructions, agent, model, effort, access, knowledge, answer_format, limits, builtin, created_at, updated_at)
		VALUES('plan-lead', 'Our lead', 'Ours', 'Plan in our way.', 'codex', '', '', 'can-edit', '{}', 'free', '{}', 0, '2026-11-01T00:00:00Z', '2026-11-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	s, err := OpenStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	at, err := s.AgentType(ctx, planLeadSlug)
	if err != nil || !at.Builtin || at.Name != "Our lead" || at.Instructions != "Plan in our way." || at.Agent != "codex" {
		t.Fatalf("%v %+v", err, at)
	}
	if err := s.DeleteAgentType(ctx, planLeadSlug); !errors.Is(err, ErrConflict) {
		t.Fatalf("a built-in is not deleted: %v", err)
	}
	if at, err := s.ResetAgentType(ctx, planLeadSlug, "operator"); err != nil || at.Name != "Plan lead" {
		t.Fatalf("reset gives the shipped one: %v %+v", err, at)
	}
}

func TestAV14DatabaseGainsPendingBriefs(t *testing.T) {
	body, err := os.ReadFile("testdata/db/v14.db")
	if err != nil {
		t.Skip("no v14 fixture")
	}
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "iwork.db")
	_ = os.WriteFile(path, body, 0o600)
	s, err := OpenStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM pending_briefs`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d rows, %v", n, err)
	}
	id, err := s.CreateBrief(ctx, "# Brief\n", "panel")
	if err != nil {
		t.Fatal(err)
	}
	if text, err := s.PendingBrief(ctx, id); err != nil || text != "# Brief\n" {
		t.Fatalf("%q %v", text, err)
	}
	if err := s.ConsumeBrief(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PendingBrief(ctx, id); !errors.Is(err, ErrConflict) {
		t.Fatalf("used: %v", err)
	}
}

// 0014 adds the search log: a v13 database opens with an empty one, the
// default retention, and records the first search.
func TestAV13DatabaseGainsTheSearchLog(t *testing.T) {
	body, err := os.ReadFile("testdata/db/v13.db")
	if err != nil {
		t.Skip("no v13 fixture")
	}
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "iwork.db")
	_ = os.WriteFile(path, body, 0o600)
	s, err := OpenStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM search_log`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d rows, %v", n, err)
	}
	if d := s.SearchLogDays(ctx); d != 90 {
		t.Fatalf("retention %d", d)
	}
	if id, err := s.RecordSearch(ctx, SearchRecord{Source: "panel", Actor: "operator", Query: "x", Scope: "all"}); err != nil || id == 0 {
		t.Fatal(id, err)
	}
}

// 0012 adds the questions and the attention of finished turns, and a template
// for the classifier: a v11 database opens with none of either and every
// template it had, and takes them.
func TestAV11DatabaseGainsQuestionsAndTheClassifierTemplate(t *testing.T) {
	body, err := os.ReadFile("testdata/db/v11.db")
	if err != nil {
		t.Skip("no v11 fixture")
	}
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "iwork.db")
	_ = os.WriteFile(path, body, 0o600)
	s, err := OpenStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var questions, attention, templates int
	_ = s.db.QueryRow(`SELECT count(*) FROM session_questions`).Scan(&questions)
	_ = s.db.QueryRow(`SELECT count(*) FROM session_attention`).Scan(&attention)
	_ = s.db.QueryRow(`SELECT count(*) FROM templates`).Scan(&templates)
	if questions != 0 || attention != 0 || templates == 0 {
		t.Fatalf("%d questions, %d attention rows, %d templates", questions, attention, templates)
	}
	if got, _, _ := s.Template(ctx, "task-session", ""); !strings.HasPrefix(got, "custom ") {
		t.Fatalf("a template it had is kept: %q", got)
	}
	if _, source, err := s.Template(ctx, "turn-classifier", ""); err != nil || source != "default" {
		t.Fatal(source, err)
	}
	if err := s.SetTemplate(ctx, "turn-classifier", "", "mine {{.Message}}\n", ""); err != nil {
		t.Fatalf("the widened check takes it: %v", err)
	}
	if got, source, _ := s.Template(ctx, "turn-classifier", ""); got != "mine {{.Message}}\n" || source != "server" {
		t.Fatalf("%q %s", got, source)
	}
	if c := s.ClassifySettings(ctx); !c.Enabled || c.Model != defaultClassifierModel {
		t.Fatalf("%+v", c)
	}
	sessions, _ := s.LiveSessions(ctx, SessionFilter{})
	if len(sessions) == 0 {
		t.Skip("the fixture has no live session to ask in")
	}
	if _, _, err := s.AddQuestion(ctx, sessions[0].ID, "Which one?", "", "agent", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.PutAttention(ctx, attentionRow{SessionID: sessions[0].ID, Layer: layerTurn, Kind: kindFinished, Source: srcClassifier}); err != nil {
		t.Fatal(err)
	}
}

// 0011 adds the settings table and the PR merge state: a v10 database opens
// with the PRs it held showing none of it, the settings at their defaults,
// and takes the new state.
func TestAV10DatabaseGainsSettingsAndPRState(t *testing.T) {
	body, err := os.ReadFile("testdata/db/v10.db")
	if err != nil {
		t.Skip("no v10 fixture")
	}
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "iwork.db")
	_ = os.WriteFile(path, body, 0o600)
	s, err := OpenStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var held, stated, reviewers, bots, settings int
	_ = s.db.QueryRow(`SELECT count(*) FROM pull_requests`).Scan(&held)
	_ = s.db.QueryRow(`SELECT count(*) FROM pull_requests WHERE mergeable <> '' OR merge_state <> '' OR auto_merge <> '' OR queue_state <> '' OR failing_checks <> '[]'
		OR assignees <> '[]' OR released_in IS NOT NULL`).Scan(&stated)
	_ = s.db.QueryRow(`SELECT count(*), coalesce(sum(bot), 0) FROM pr_reviewers`).Scan(&reviewers, &bots)
	_ = s.db.QueryRow(`SELECT count(*) FROM settings`).Scan(&settings)
	if held == 0 || stated != 0 || reviewers == 0 || bots != 0 || settings != 0 {
		t.Fatalf("%d PRs held, %d with the new state, %d reviewers, %d bots, %d settings", held, stated, reviewers, bots, settings)
	}
	if set := s.PRSettings(ctx); set.WindowDays != 7 || set.StaleReviewDays != 2 || len(set.Bots) != 0 {
		t.Fatalf("the defaults: %+v", set)
	}
	prs, err := s.PRs(ctx, PRFilter{})
	if err != nil || len(prs) != held {
		t.Fatalf("the PRs it held: %d %v", len(prs), err)
	}
	for _, p := range prs {
		if p.Mergeable != "" || p.InQueue || p.AutoMerge != "" || p.FailingChecks != nil || p.ReleaseKnown {
			t.Fatalf("a PR no sync has asked about: %+v", p)
		}
	}
	p := prs[0]
	p.MergeState, p.AutoMerge, p.Assignees = "clean", "merge", []string{"someone"}
	if n, err := s.UpsertPRs(ctx, []PullRequest{p}); err != nil || n != 1 {
		t.Fatalf("recording merge state: %d %v", n, err)
	}
	if got, err := s.PR(ctx, p.Ref()); err != nil || got.MergeState != "clean" || got.AutoMerge != "merge" || len(got.Assignees) != 1 {
		t.Fatalf("read back: %+v %v", got, err)
	}
	if err := s.SetSettings(ctx, map[string]string{settingPRWindow: "30"}); err != nil || s.PRSettings(ctx).WindowDays != 30 {
		t.Fatalf("a setting: %v", err)
	}
}

// 0010 only adds columns to the proposals: a v9 database opens with its
// proposals as they were, naming no model, and can take one that does.
func TestAV9DatabaseGainsProposalModels(t *testing.T) {
	body, err := os.ReadFile("testdata/db/v9.db")
	if err != nil {
		t.Skip("no v9 fixture")
	}
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "iwork.db")
	_ = os.WriteFile(path, body, 0o600)
	s, err := OpenStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var held, named int
	_ = s.db.QueryRow(`SELECT count(*) FROM assistant_actions`).Scan(&held)
	_ = s.db.QueryRow(`SELECT count(*) FROM assistant_actions WHERE agent <> '' OR model <> '' OR effort <> '' OR why <> ''`).Scan(&named)
	if held == 0 || named != 0 {
		t.Fatalf("%d proposals held, %d naming a model", held, named)
	}
	var thread string
	if err := s.db.QueryRow(`SELECT thread_id FROM assistant_actions ORDER BY id LIMIT 1`).Scan(&thread); err != nil {
		t.Fatal(err)
	}
	acts, err := s.Actions(ctx, thread)
	if err != nil || len(acts) != held || acts[0].Task == nil || acts[0].Task.Model != "" || acts[0].Task.Branch != "investigate/export" {
		t.Fatalf("a proposal as it was: %+v %v", acts, err)
	}
	a, err := s.AddAction(ctx, thread, AssistantAction{Kind: "task", Task: &ProposedTask{Branch: "fix/x", Repos: []string{"api"},
		Agent: "claude", Model: "claude-haiku-5-5", Effort: "low", Why: "a docs fix"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := mustAction(t, s, a.ID); got.Task.Model != "claude-haiku-5-5" || got.Task.Effort != "low" || got.Task.Why != "a docs fix" || got.Task.Agent != "claude" {
		t.Fatalf("read back: %+v", got.Task)
	}
}

// 0009 only adds a table: a v8 database opens with it empty, and the PRs it
// held read as asking no one.
func TestAV8DatabaseGainsPRReviewers(t *testing.T) {
	body, err := os.ReadFile("testdata/db/v8.db")
	if err != nil {
		t.Skip("no v8 fixture")
	}
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "iwork.db")
	_ = os.WriteFile(path, body, 0o600)
	s, err := OpenStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var held, reviewers int
	_ = s.db.QueryRow(`SELECT count(*) FROM pull_requests`).Scan(&held)
	_ = s.db.QueryRow(`SELECT count(*) FROM pr_reviewers`).Scan(&reviewers)
	if held == 0 || reviewers != 0 {
		t.Fatalf("%d PRs held, %d reviewers", held, reviewers)
	}
	prs, err := s.PRs(ctx, PRFilter{})
	if err != nil || len(prs) != held {
		t.Fatalf("the PRs it held: %d %v", len(prs), err)
	}
	for _, p := range prs {
		if len(p.Reviewers) != 0 || p.WaitingForYou {
			t.Fatalf("a PR no sync has asked reviewers of: %+v", p)
		}
	}
	p := prs[0]
	p.Reviewers = []PRReviewer{{Login: "fixture", Requested: true, RequestedAt: "2026-12-03T09:00:00Z"}}
	if n, err := s.UpsertPRs(ctx, []PullRequest{p}); err != nil || n != 1 {
		t.Fatalf("recording reviewers: %d %v", n, err)
	}
	if got, err := s.PR(ctx, p.Ref()); err != nil || len(got.Reviewers) != 1 || !got.Reviewers[0].Requested {
		t.Fatalf("read back: %+v %v", got, err)
	}
}

// 0009 widens the templates table's names, so the assistant's can be saved,
// and keeps the templates a database held.
func TestAV8DatabaseCanSaveTheAssistantTemplate(t *testing.T) {
	body, err := os.ReadFile("testdata/db/v8.db")
	if err != nil {
		t.Skip("no v8 fixture")
	}
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "iwork.db")
	_ = os.WriteFile(path, body, 0o600)
	s, err := OpenStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var held int
	_ = s.db.QueryRow(`SELECT count(*) FROM templates WHERE name = 'task-session'`).Scan(&held)
	if held != 1 {
		t.Fatalf("the fixture's own template: %d", held)
	}
	if err := s.SetTemplate(ctx, "assistant", "", "custom assistant\n", ""); err != nil {
		t.Fatalf("saving the assistant's template: %v", err)
	}
	var got string
	if err := s.db.QueryRow(`SELECT body FROM templates WHERE name = 'assistant'`).Scan(&got); err != nil || got != "custom assistant\n" {
		t.Fatalf("read back: %q %v", got, err)
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM templates WHERE name = 'task-session'`).Scan(&held); err != nil || held != 1 {
		t.Fatalf("the others are kept: %d %v", held, err)
	}
	if _, err := s.db.Exec(`INSERT INTO templates(name, body, updated_at) VALUES('task-session', 'x', 'now')`); err == nil {
		t.Fatal("the unique scope index is kept")
	}
}

// 0006 records every repo a task has as a branch it has, checked out while the
// repo is and the task is live; the first sync links what shipped entries name.
func TestAV5DatabaseGetsItsBranchesAndShippedPRs(t *testing.T) {
	body, err := os.ReadFile("testdata/db/v5.db")
	if err != nil {
		t.Skip("no v5 fixture")
	}
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "iwork.db")
	_ = os.WriteFile(path, body, 0o600)
	s, err := OpenStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var repos, branches, mismatched int
	_ = s.db.QueryRow(`SELECT count(*) FROM task_repos`).Scan(&repos)
	_ = s.db.QueryRow(`SELECT count(*) FROM task_branches`).Scan(&branches)
	_ = s.db.QueryRow(`SELECT count(*) FROM task_repos tr JOIN tasks t ON t.id = tr.task_id
		LEFT JOIN task_branches b ON b.task_id = tr.task_id AND b.repo = lower(tr.repo) AND b.branch = tr.branch
			AND b.source = 'cli' AND b.first_seen = tr.added_at AND b.current = (tr.removed_at IS NULL AND t.status = 'active')
		WHERE b.task_id IS NULL`).Scan(&mismatched)
	if repos == 0 || branches != repos || mismatched != 0 {
		t.Fatalf("%d task repos, %d branches, %d without their row", repos, branches, mismatched)
	}
	two, _ := s.ResolveTask(ctx, "feat-two")
	if n, err := s.LinkLoggedPRs(ctx); err != nil || n != 1 {
		t.Fatalf("linked %d: %v", n, err)
	}
	if got := linksOf(t, s, PRRef{"example/repo", 1}); got[two.Name] != "agent" {
		t.Fatalf("the shipped entry's PR: %v", got)
	}
}

// inUTC pins local time while a test renders views, which print it.
func inUTC() func() {
	saved := time.Local
	time.Local = time.UTC
	return func() { time.Local = saved }
}
