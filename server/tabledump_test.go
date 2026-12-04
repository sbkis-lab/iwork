package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"testing"
)

// dumpTables writes every row of every iwork table, by rowid, in a form a diff
// can read. With want set, only those tables and columns are dumped, so a
// later schema may add columns and tables without failing an older fixture,
// while every value that existed before has to survive untouched.
func dumpTables(t *testing.T, db *sql.DB, want map[string][]string) string {
	t.Helper()
	tables := map[string][]string{}
	if want != nil {
		tables = want
	} else {
		rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND name NOT LIKE 'search%' AND name NOT IN ('schema_migrations', 'changes')`)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for rows.Next() {
			var n string
			_ = rows.Scan(&n)
			names = append(names, n)
		}
		rows.Close()
		for _, n := range names {
			cols, err := db.Query(`SELECT name FROM pragma_table_info(?)`, n)
			if err != nil {
				t.Fatal(err)
			}
			for cols.Next() {
				var c string
				_ = cols.Scan(&c)
				tables[n] = append(tables[n], c)
			}
			cols.Close()
			sort.Strings(tables[n])
		}
	}
	var names []string
	for n := range tables {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		cols := tables[n]
		fmt.Fprintf(&b, "## %s: %s\n", n, strings.Join(cols, ","))
		rows, err := db.Query(`SELECT ` + strings.Join(cols, ", ") + ` FROM ` + n + ` ORDER BY rowid`)
		if err != nil {
			t.Fatalf("table %s: %v (a column a released schema had is gone)", n, err)
		}
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		for rows.Next() {
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			parts := make([]string, len(cols))
			for i, v := range vals {
				switch x := v.(type) {
				case nil:
					parts[i] = "NULL"
				case []byte:
					sum := sha256.Sum256(x)
					parts[i] = "blob:" + hex.EncodeToString(sum[:8])
				default:
					parts[i] = strings.ReplaceAll(fmt.Sprintf("%v", x), "\n", "\\n")
				}
			}
			b.WriteString(strings.Join(parts, " | ") + "\n")
		}
		rows.Close()
	}
	return b.String()
}

func dumpColumns(dump string) map[string][]string {
	out := map[string][]string{}
	for _, line := range strings.Split(dump, "\n") {
		if !strings.HasPrefix(line, "## ") {
			continue
		}
		name, cols, _ := strings.Cut(strings.TrimPrefix(line, "## "), ": ")
		out[name] = strings.Split(cols, ",")
	}
	return out
}
