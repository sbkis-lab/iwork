package main

import (
	"database/sql"
	"testing"
)

// Search is built on FTS5; this fails loudly if a dependency upgrade ever
// ships a SQLite without it.
func TestSQLiteHasFTS5(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE VIRTUAL TABLE t USING fts5(body, tokenize = 'unicode61 remove_diacritics 2');
		INSERT INTO t(body) VALUES ('Hvítibjörn trial lapsed'), ('cursor pagination')`); err != nil {
		t.Fatalf("FTS5 unavailable: %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM t WHERE t MATCH 'hvitibjorn'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("accent-insensitive match: %d %v", n, err)
	}
	var v string
	_ = db.QueryRow(`SELECT sqlite_version()`).Scan(&v)
	t.Logf("SQLite %s with FTS5", v)
}
