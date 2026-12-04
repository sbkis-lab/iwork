package main

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A brief is read by the CLI starting the task and used up once it is stored:
// reading alone does not, so a start that failed before the task existed can
// be run again.
func TestBriefIsUsedUpOnlyWhenTheCLIHasStoredIt(t *testing.T) {
	s, c := newTestServer(t, ServeConfig{})
	ctx := context.Background()
	id, err := s.CreateBrief(ctx, "# Boom\n\nSee Sentry.\n", "assistant")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if code, body := c.do("GET", "/api/briefs/"+id, nil, nil); code != 200 || body != "# Boom\n\nSee Sentry.\n" {
			t.Fatalf("read %d: %d %q", i, code, body)
		}
	}
	if code, _ := c.do("POST", "/api/briefs/"+id+"/consumed", url.Values{}, nil); code != 200 {
		t.Fatalf("consumed: %d", code)
	}
	if code, body := c.do("GET", "/api/briefs/"+id, nil, nil); code != 409 || !strings.Contains(body, "already stored") {
		t.Errorf("a used brief is not handed out again: %d %q", code, body)
	}
	if code, _ := c.do("POST", "/api/briefs/"+id+"/consumed", url.Values{}, nil); code != 409 {
		t.Errorf("nor used twice: %d", code)
	}
	var text, by string
	if err := s.db.QueryRow(`SELECT text, created_by FROM pending_briefs WHERE id = ?`, id).Scan(&text, &by); err != nil || text != "" || by != "assistant" {
		t.Errorf("the text is dropped once it lives in the task: %q %q %v", text, by, err)
	}
	for _, path := range []string{"/api/briefs/no-such-brief", "/api/briefs/no-such-brief/consumed"} {
		method := "GET"
		if strings.HasSuffix(path, "consumed") {
			method = "POST"
		}
		if code, body := c.do(method, path, url.Values{}, nil); code != 404 || !strings.Contains(body, "brief not found") {
			t.Errorf("%s %s: %d %q", method, path, code, body)
		}
	}
}

func TestABriefCanBeHeldThroughTheAPI(t *testing.T) {
	s, c := newTestServer(t, ServeConfig{})
	req, _ := http.NewRequest("POST", c.base+"/api/briefs", strings.NewReader("# Held\n"))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 201 {
		t.Fatalf("%d %s", res.StatusCode, id)
	}
	if text, err := s.PendingBrief(context.Background(), strings.TrimSpace(string(id))); err != nil || text != "# Held\n" {
		t.Errorf("%q %v", text, err)
	}
	if code, _ := c.do("POST", "/api/briefs", url.Values{}, nil); code != 400 {
		t.Errorf("an empty brief is refused: %d", code)
	}
}

func TestBriefsNeedTheToken(t *testing.T) {
	s, c := newTestServer(t, ServeConfig{Token: "s3cret"})
	id, _ := s.CreateBrief(context.Background(), "private", "panel")
	anon := client{t: t, base: c.base}
	if code, _ := anon.do("GET", "/api/briefs/"+id, nil, nil); code != 401 {
		t.Errorf("without the token: %d", code)
	}
	if code, body := c.do("GET", "/api/briefs/"+id, nil, nil); code != 200 || body != "private\n" {
		t.Errorf("with it: %d %q", code, body)
	}
}

func TestOldBriefsArePruned(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	fresh, _ := s.CreateBrief(ctx, "fresh", "panel")
	old, _ := s.CreateBrief(ctx, "old", "panel")
	if _, err := s.db.Exec(`UPDATE pending_briefs SET created_at = ? WHERE id = ?`, s.now().Add(-briefTTL-time.Minute).UTC().Format(time.RFC3339), old); err != nil {
		t.Fatal(err)
	}
	s.PruneBriefs(ctx)
	if _, err := s.PendingBrief(ctx, old); err != ErrNotFound {
		t.Errorf("a day-old brief was abandoned: %v", err)
	}
	if text, err := s.PendingBrief(ctx, fresh); err != nil || text != "fresh" {
		t.Errorf("a fresh one stays: %q %v", text, err)
	}
}

// The server starts iwork with the brief's id and the address it fetches it
// from, writes no file, and does not leave a brief for a task that never began.
func TestSpawnPassesABriefReferenceNotAFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	record := filepath.Join(dir, "run")
	stub := filepath.Join(dir, "iwork")
	script := "#!/bin/sh\n[ \"$1\" = --complete-repos ] && exit 0\nprintf '%s\\n' \"$IWORK_SERVER_URL\" \"$IWORK_SERVER_TOKEN\" \"$@\" > " + record + "\n[ -f " + filepath.Join(dir, "fail") + " ] && { echo boom; exit 1; }\nexit 0\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	store := newStore(t)
	s := NewServer(store, ServeConfig{IworkBin: stub, AllowSpawn: true, Token: "s3cret", Assistant: AssistantConfig{ServerURL: "http://127.0.0.1:7420"}})
	ctx := context.Background()
	req := SpawnRequest{Branch: "fix/x", Repos: []string{"api"}, Brief: "# Brief\n", By: "panel", Message: "Start"}
	if _, err := s.Spawn(ctx, req); err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSpace(readFile(t, record)), "\n")
	if len(got) < 6 || got[0] != "http://127.0.0.1:7420" || got[1] != "s3cret" || got[2] != "--detach" || got[3] != "-m" || got[4] != "Start" || got[5] != "--brief-from" {
		t.Fatalf("iwork was run with %q", got)
	}
	var by string
	if err := store.db.QueryRow(`SELECT created_by FROM pending_briefs WHERE id = ?`, got[6]).Scan(&by); err != nil || by != "panel" {
		t.Errorf("the brief is the server's: %q %v", by, err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "iwork-brief-*")); len(left) != 0 {
		t.Errorf("no file: %v", left)
	}

	if err := os.WriteFile(filepath.Join(dir, "fail"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	var before int
	_ = store.db.QueryRow(`SELECT count(*) FROM pending_briefs`).Scan(&before)
	if _, err := s.Spawn(ctx, req); err == nil {
		t.Fatal("the stub fails")
	}
	var after int
	_ = store.db.QueryRow(`SELECT count(*) FROM pending_briefs`).Scan(&after)
	if after != before {
		t.Errorf("a failed start leaves no brief behind: %d -> %d", before, after)
	}

	req.Brief, req.Message = "", "Just this"
	_ = os.Remove(filepath.Join(dir, "fail"))
	if _, err := s.Spawn(ctx, req); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, record); strings.Contains(got, "--brief-from") {
		t.Errorf("no brief, no reference: %s", got)
	}
}
