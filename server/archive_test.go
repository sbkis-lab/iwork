package main

import (
	"context"
	"testing"
)

func TestAnArchivedTaskLeavesTheActiveOnesAndComesBack(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	tk, err := s.CreateTask(ctx, NewTask{Name: "fix-x", Branch: "fix-x"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ArchiveTask(ctx, tk.ID, "", "kept api: 2 uncommitted files", "operator"); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Task(ctx, tk.ID)
	if got.Status != "closed" || got.CloseReason != "archived" || got.CloseNote != "kept api: 2 uncommitted files" || got.ClosedBy != "operator" {
		t.Fatalf("archived: %+v", got)
	}
	if live, _ := s.Tasks(ctx, TaskFilter{Status: "active"}); len(live) != 0 {
		t.Fatalf("not among the active: %+v", live)
	}
	if _, err := s.CreateTask(ctx, NewTask{Name: "fix-x", Branch: "fix-x-2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RestoreTask(ctx, tk.ID, ""); err == nil {
		t.Fatal("a restore refuses while another active task has its name")
	}
	other, _ := s.ResolveTask(ctx, "fix-x")
	if err := s.CloseTask(ctx, other.ID, "removed", ""); err != nil {
		t.Fatal(err)
	}
	back, err := s.RestoreTask(ctx, tk.ID, "")
	if err != nil || back.Status != "active" || back.CloseReason != "" || back.CloseNote != "" {
		t.Fatalf("restored: %v %+v", err, back)
	}
}
