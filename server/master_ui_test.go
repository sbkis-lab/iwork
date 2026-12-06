package main

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func TestASessionMadeMasterFromThePanelIsToldAndKeepsTheRole(t *testing.T) {
	r := newAnswerRig(t)
	ctx := context.Background()
	p, err := r.store.CreateProject(ctx, "billing", "")
	if err != nil {
		t.Fatal(err)
	}
	start := func(id, role string, pid int, pane string) {
		t.Helper()
		if _, _, err := r.store.RegisterSession(ctx, NewSession{ID: id, Agent: "claude", Role: role, ProjectID: p.ID, PID: pid, Pane: pane}); err != nil {
			t.Fatal(err)
		}
		if err := r.store.SetSessionState(ctx, id, "waiting"); err != nil {
			t.Fatal(err)
		}
	}
	start("old", "master", os.Getpid(), "%1")
	start("plain", "project", os.Getppid(), "%2")

	_, page := r.c.do("GET", "/p/billing", nil, nil)
	if !strings.Contains(page, "Make master") || !strings.Contains(page, "hx-confirm=\"Make this session the master?") {
		t.Fatal("a project session offers to become the master, asking first when there is one")
	}
	if code, _ := r.c.do("POST", "/p/billing/master/make", url.Values{"session": {"plain"}}, map[string]string{"X-Iwork-Session": "plain"}); code != 403 {
		t.Fatalf("an agent cannot make itself the master: %d", code)
	}
	if code, body := r.c.do("POST", "/p/billing/master/make", url.Values{"session": {"plain"}}, nil); code != 200 && code != 303 || strings.Contains(body, "could not be told") {
		t.Fatalf("make master: %d %s", code, body[max(0, strings.Index(body, "could not")-20):min(len(body), strings.Index(body, "could not")+300)])
	}
	m, ok := r.store.LiveMaster(ctx, p.ID, "")
	if !ok || m.ID != "plain" {
		t.Fatalf("the master is now the session made so: %+v", m)
	}
	if ms := r.messages("plain"); len(ms) != 1 || !strings.Contains(ms[0].Text, "made this session the master of project 'billing'") || ms[0].State != msgDelivered {
		t.Fatalf("it is told, with the master's brief: %+v", ms)
	}

	// Compacting registers the same session again, which claims nothing.
	register := func(id, role string, pid int) string {
		t.Helper()
		got, _, err := r.store.RegisterSession(ctx, NewSession{ID: id, Agent: "claude", Role: role, ProjectID: p.ID, PID: pid})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := register("plain", "project", os.Getppid()); got != "master" {
		t.Fatalf("a master that compacts is still the master: %q", got)
	}
	if got := register("old", "master", os.Getpid()); got != "project" {
		t.Fatalf("the one it replaced is not: %q", got)
	}

	// A /clear starts a new session in the same process, which claims nothing.
	if err := r.store.EndSession(ctx, "plain", "clear"); err != nil {
		t.Fatal(err)
	}
	role, _, err := r.store.RegisterSession(ctx, NewSession{ID: "plain-2", Agent: "claude", Role: "project", ProjectID: p.ID, PID: os.Getppid()})
	if err != nil || role != "master" {
		t.Fatalf("the same process carries on as the master: %q %v", role, err)
	}
	role, _, _ = r.store.RegisterSession(ctx, NewSession{ID: "other", Agent: "claude", Role: "project", ProjectID: p.ID, PID: 999999})
	if role != "project" {
		t.Fatalf("another process stays a plain session: %q", role)
	}

	if code, _ := r.c.do("POST", "/p/billing/master/retire", nil, nil); code != 200 && code != 303 {
		t.Fatalf("retire: %d", code)
	}
	if _, ok := r.store.LiveMaster(ctx, p.ID, ""); ok {
		t.Fatal("retired, the project has no master")
	}
	if got := register("old", "master", os.Getpid()); got != "project" {
		t.Fatalf("a retired master that compacts stays retired, whatever it was started as: %q", got)
	}
}

func TestAResumedMasterIsTheMasterAgainUnlessAnotherFollowedIt(t *testing.T) {
	r := newAnswerRig(t)
	ctx := context.Background()
	p, err := r.store.CreateProject(ctx, "billing", "")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	r.store.now = func() time.Time { return now }
	register := func(id, role string, pid int) string {
		t.Helper()
		got, _, err := r.store.RegisterSession(ctx, NewSession{ID: id, Agent: "claude", Role: role, ProjectID: p.ID, PID: pid})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	end := func(id string) {
		t.Helper()
		if err := r.store.EndSession(ctx, id, "other"); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Hour)
	}
	register("first", "master", os.Getpid())
	end("first")
	if got := register("first", "project", os.Getppid()); got != "master" {
		t.Fatalf("resumed by hand, in a new process: %q", got)
	}
	end("first")
	register("second", "master", os.Getpid())
	if got := register("first", "project", os.Getppid()); got != "project" {
		t.Fatalf("resumed while another is the master: %q", got)
	}
	end("first")
	end("second")
	if got := register("first", "project", os.Getppid()); got != "project" {
		t.Fatalf("resumed after another was the master: %q", got)
	}
	if got := register("second", "project", os.Getpid()); got != "master" {
		t.Fatalf("the last one to be the master: %q", got)
	}
}
