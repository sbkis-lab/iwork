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
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" >> "+record+"\nwhile [ ! -f "+dir+"/go ]; do sleep 0.05; done\necho Warning: could not remove it\necho done\n"), 0o755); err != nil {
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
	has := func(want string) {
		t.Helper()
		for range 400 {
			if _, page = c.do("GET", "/cleanup", nil, nil); strings.Contains(page, want) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("the page never said %q", want)
	}
	has("Archiving 1 of 2: <strong>merged-one</strong>")
	if strings.Contains(page, "Archive ticked") {
		t.Error("nothing more is ticked meanwhile")
	}
	if code, body := c.do("POST", "/cleanup", url.Values{"task": {noPR.ID}}, map[string]string{"X-Iwork-Fetch": "1"}); code != 409 {
		t.Errorf("a second press: %d %s", code, body)
	}
	if err := s.ArchiveTask(ctx, merged.ID, "", "", "operator"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	has("Archived 1 of 2 tasks")
	if !strings.Contains(page, "no-pr: could not remove it") || !strings.Contains(page, "<strong>no-pr</strong>") {
		t.Error("one that is still there is named, and offered again")
	}
	args, _ := os.ReadFile(record)
	if got := strings.TrimSpace(string(args)); got != "archive\nmerged-one\narchive\nno-pr" {
		t.Fatalf("each gets its own iwork archive, so its own time: %q", got)
	}

	_, page = c.do("GET", "/archived", nil, nil)
	if !strings.Contains(page, "<strong>merged-one</strong>") || !strings.Contains(page, "Restore") {
		t.Fatal("the Archived page lists it, with Restore")
	}
	if code, _ := c.do("POST", "/t/"+merged.ID+"/restore", nil, map[string]string{"X-Iwork-Session": "s-1"}); code != 403 && code != 200 {
		t.Fatalf("restore by an agent: %d", code)
	}
}
