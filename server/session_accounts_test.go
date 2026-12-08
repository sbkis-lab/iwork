package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestASessionMovesToTheNewAccountAtItsNextTurn(t *testing.T) {
	ctx := context.Background()
	r := newAnswerRig(t)
	loggedInAs("")
	limitsSeen.Lock()
	clear(limitsSeen.logins)
	limitsSeen.Unlock()
	now := time.Now()
	r.store.now = func() time.Time { return now }
	login := func(account string) {
		t.Helper()
		// The last check was half a minute ago.
		limitsSeen.Lock()
		if _, ok := limitsSeen.logins["claude"]; ok {
			limitsSeen.checked["claude"] = now.Add(-30 * time.Second)
		}
		limitsSeen.Unlock()
		r.s.loggedIn(ctx, agentLogin{Agent: "claude", Home: "/h", Account: account, Email: account}, nil)
	}
	turn := func(id string) {
		t.Helper()
		for _, st := range []string{"working", "waiting"} {
			if err := r.store.SetSessionState(ctx, id, st); err != nil {
				t.Fatal(err)
			}
			if st == "working" {
				r.s.sessionStateChanged(ctx, id, st)
			}
		}
	}
	accounts := func(id string) string {
		t.Helper()
		as, err := r.store.SessionAccounts(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, a := range as {
			out = append(out, a.Email)
		}
		return strings.Join(out, " ")
	}
	for i, id := range []string{"s-1", "s-2", "s-3"} {
		r.agent("feat-"+id, id, "%"+string(rune('1'+i)), "waiting")
	}

	login("a@x")
	for _, id := range []string{"s-1", "s-2", "s-3"} {
		turn(id)
		turn(id)
		eq(t, accounts(id), "a@x")
	}

	// s-3's turn starts after the switch and before iwork sees it, while the
	// last check said logged out.
	now = now.Add(10 * time.Minute)
	login("")
	now = now.Add(20 * time.Second)
	turn("s-3")
	eq(t, accounts("s-3"), "a@x")
	now = now.Add(10 * time.Second)
	login("b@x")
	eq(t, accounts("s-3"), "b@x a@x")

	turn("s-1")
	eq(t, accounts("s-1"), "b@x a@x")
	eq(t, accounts("s-2"), "a@x")
	on, behind := r.store.accountAgents(ctx)
	if len(behind) != 1 || behind[0].ID != "s-2" || behind[0].AccountName != "a@x" || on[usageKey("claude", "b@x")] != 2 || on[usageKey("claude", "a@x")] != 0 {
		t.Fatalf("only s-2 has had no turn since: %v %+v", on, behind)
	}
	// No limits were ever seen for a@x, so it has no card of its own.
	if _, page := r.c.do("GET", "/tools", nil, nil); !strings.Contains(page, "1 running agent with no turn since") || !strings.Contains(page, "feat-s-2</a>") || !strings.Contains(page, "2 running agents had their") {
		t.Error("the Tools page lists it")
	}

	// And back: nothing ties a session to an account.
	now = now.Add(10 * time.Minute)
	login("a@x")
	turn("s-1")
	eq(t, accounts("s-1"), "a@x b@x a@x")
	if on, behind := r.store.accountAgents(ctx); on[usageKey("claude", "a@x")] != 2 || len(behind) != 1 || behind[0].ID != "s-3" {
		t.Fatalf("s-2 is on it without having moved: %v %+v", on, behind)
	}
	if _, page := r.c.do("GET", "/s/s-1", nil, nil); strings.Count(page, "before that") != 2 {
		t.Error("the session's page shows its accounts")
	}

	// A switch while the server was down, and a turn before its first check.
	if err := r.store.PutAgentLogin(ctx, r.store.Self, agentLogin{Agent: "claude", Home: "/h", Account: "a@x", Since: now}); err != nil {
		t.Fatal(err)
	}
	loggedInAs("")
	limitsSeen.Lock()
	clear(limitsSeen.logins)
	limitsSeen.Unlock()
	now = now.Add(10 * time.Minute)
	r.s.loadAccounts(ctx)
	turn("s-2")
	r.s.loggedIn(ctx, agentLogin{Agent: "claude", Home: "/h", Account: "b@x", Email: "b@x"}, nil)
	eq(t, accounts("s-2"), "b@x a@x")
}
