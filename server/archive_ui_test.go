package main

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCleanUpOffersWhatLooksFinishedAndArchivesTheTicked(t *testing.T) {
	dir := t.TempDir()
	record := filepath.Join(dir, "args")
	stub := filepath.Join(dir, "iwork")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" >> "+record+"\necho done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s, c := newTestServer(t, ServeConfig{AllowSpawn: true, IworkBin: stub})
	ctx := context.Background()
	mk := func(name string) Task {
		tk, err := s.CreateTask(ctx, NewTask{Name: name, Branch: name})
		if err != nil {
			t.Fatal(err)
		}
		return tk
	}
	merged, noPR, openPR := mk("merged-one"), mk("no-pr"), mk("open-pr")
	if _, err := s.UpsertPRs(ctx, []PullRequest{
		{Repo: "acme/api", Number: 1, State: "merged", Checks: "success", Review: "approved", HeadRef: "merged-one", CreatedAt: s.at(), UpdatedAt: s.at()},
		{Repo: "acme/api", Number: 2, State: "open", Checks: "success", Review: "none", HeadRef: "open-pr", CreatedAt: s.at(), UpdatedAt: s.at()},
	}); err != nil {
		t.Fatal(err)
	}
	_, _ = s.LinkPR(ctx, merged.ID, PRRef{Repo: "acme/api", Number: 1}, "agent")
	_, _ = s.LinkPR(ctx, openPR.ID, PRRef{Repo: "acme/api", Number: 2}, "agent")

	_, page := c.do("GET", "/cleanup", nil, nil)
	if strings.Contains(page, "<strong>merged-one</strong>") || strings.Contains(page, "<strong>no-pr</strong>") {
		t.Fatal("nothing is offered before it has been quiet a while")
	}
	later := time.Now().Add(4 * 24 * time.Hour)
	s.now = func() time.Time { return later }
	_, page = c.do("GET", "/cleanup", nil, nil)
	for name, want := range map[string]bool{"merged-one": true, "no-pr": true, "open-pr": false} {
		if strings.Contains(page, "<strong>"+name+"</strong>") != want {
			t.Errorf("%s offered: want %v", name, want)
		}
	}
	if code, _ := c.do("POST", "/cleanup", url.Values{"task": {merged.ID, noPR.ID}}, nil); code != 200 && code != 303 {
		t.Fatalf("archive ticked: %d", code)
	}
	args, _ := os.ReadFile(record)
	if got := strings.TrimSpace(string(args)); got != "archive\nmerged-one\nno-pr" {
		t.Fatalf("one iwork archive for the ticked: %q", got)
	}

	if err := s.ArchiveTask(ctx, merged.ID, "", "", "operator"); err != nil {
		t.Fatal(err)
	}
	_, page = c.do("GET", "/archived", nil, nil)
	if !strings.Contains(page, "<strong>merged-one</strong>") || !strings.Contains(page, "Restore") {
		t.Fatal("the Archived page lists it, with Restore")
	}
	if code, _ := c.do("POST", "/t/"+merged.ID+"/restore", nil, map[string]string{"X-Iwork-Session": "s-1"}); code != 403 && code != 200 {
		t.Fatalf("restore by an agent: %d", code)
	}
}
