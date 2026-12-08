package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestImportKeepsTmuxForAnOlderInstall(t *testing.T) {
	ctx := context.Background()
	runAgents := func(s *Store) string {
		var v string
		_ = s.db.QueryRow(`SELECT value FROM settings WHERE key = ?`, settingRunAgents).Scan(&v)
		return v
	}
	s := newStore(t)
	if got := runAgents(s); got != "iwork" {
		t.Fatalf("a new database runs agents with %q", got)
	}
	projects, tasks := writeFixture(t)
	if _, err := Import(ctx, s, ImportOptions{ProjectsDir: projects, TasksDir: tasks, DryRun: true}); err != nil {
		t.Fatal(err)
	}
	if got := runAgents(s); got != "iwork" {
		t.Fatalf("a dry run changed the setting to %q", got)
	}
	if _, err := Import(ctx, s, ImportOptions{ProjectsDir: projects, TasksDir: tasks}); err != nil {
		t.Fatal(err)
	}
	if got := runAgents(s); got != "" {
		t.Fatalf("an imported install runs agents with %q, not the default tmux", got)
	}

	chosen := newStore(t)
	if _, err := chosen.Register(ctx, t.TempDir(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := chosen.db.Exec(`UPDATE settings SET updated_on = ? WHERE key = ?`, chosen.Self, settingRunAgents); err != nil {
		t.Fatal(err)
	}
	if _, err := Import(ctx, chosen, ImportOptions{ProjectsDir: projects, TasksDir: tasks}); err != nil {
		t.Fatal(err)
	}
	if got := runAgents(chosen); got != "iwork" {
		t.Fatalf("an operator's own choice was undone: %q", got)
	}
}

func TestImportDryRunWritesNoDatabase(t *testing.T) {
	projects, tasks := writeFixture(t)
	db := filepath.Join(t.TempDir(), "iwork.db")
	args := []string{"--db", db, "--projects-dir", projects, "--tasks-dir", tasks, "--state-dir", t.TempDir(), "--dry-run"}
	if err := cmdImport(args); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Fatalf("a dry run made %s: %v", db, err)
	}
	if err := cmdImport(args[:len(args)-1]); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(db)
	if err := cmdImport(args); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(db); string(after) != string(before) {
		t.Fatal("a dry run changed the existing database")
	}
}

func TestSidebarNeverFoldsAWorkingTask(t *testing.T) {
	var us []unit
	for i := 0; i < navTasksShown+1; i++ {
		us = append(us, unit{Name: "asks", Needs: 1, State: "waiting", LastAt: "2026-12-08T10:00:00Z"})
	}
	us = append(us, unit{Name: "idle", State: "idle", LastAt: "2026-12-08T12:00:00Z"}, unit{Name: "busy", State: "working", LastAt: "2026-12-08T09:00:00Z"})
	sortUnits(us)
	n := shown(us, navTasksShown)
	if us[n-1].Name != "busy" || n != navTasksShown+2 {
		t.Fatalf("shown %d, last %q", n, us[n-1].Name)
	}
}
