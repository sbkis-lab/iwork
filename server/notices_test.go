package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestTheSyncTellsWhatOthersDidOnPRs(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	by := func(login string) map[string]any { return map[string]any{"login": login} }
	nodes := func(n ...any) map[string]any { return map[string]any{"nodes": n} }
	with := func(m map[string]any, kv ...any) map[string]any {
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	assigned := func(whom, who, at string) []any {
		return []any{"assignees", nodes(by(whom)), "assignedItems", nodes(map[string]any{"createdAt": at, "actor": by(who), "assignee": by(whom)})}
	}
	mine := ghNode("acme/api", 1, "OPEN", "x", with(ghReviewFields(nil, [][3]string{{"old", "APPROVED", "2026-12-08T11:00:00Z"}}), "author", by("me")))
	f := &fakeGH{login: "Me", search: [][]map[string]any{{mine}}}
	sy := newSyncer(s, f)
	round := func() []string {
		t.Helper()
		_, before, _ := s.NoticesAfter(ctx, 0)
		if err := sy.round(ctx); err != nil {
			t.Fatal(err)
		}
		ns, _, err := s.NoticesAfter(ctx, before)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, n := range ns {
			out = append(out, n.Title)
		}
		return out
	}
	if got := round(); len(got) != 0 {
		t.Fatalf("the first sync of a new install is history, not news: %v", got)
	}

	with(mine, "latestReviews", ghReviewFields(nil, [][3]string{{"old", "APPROVED", "2026-12-08T11:00:00Z"}, {"ann", "APPROVED", "2026-12-08T11:59:00Z"},
		{"bob", "CHANGES_REQUESTED", "2026-12-08T11:59:00Z"}, {"codex[bot]", "APPROVED", "2026-12-08T11:59:00Z"}, {"cat", "COMMENTED", "2026-12-08T11:59:00Z"}})["latestReviews"])
	f.requested = [][]map[string]any{{
		ghNode("acme/web", 2, "OPEN", "y", with(ghReviewFields([][2]string{{"me", "2026-12-08T11:58:00Z"}}, nil),
			"timelineItems", nodes(map[string]any{"createdAt": "2026-12-08T11:58:00Z", "actor": by("ann"), "requestedReviewer": by("me")}))),
		ghNode("acme/web", 3, "OPEN", "z", ghReviewFields([][2]string{{"me", "2026-12-01T11:58:00Z"}}, nil)),
	}}
	self := ghNode("acme/web", 5, "OPEN", "w", with(map[string]any{}, assigned("me", "me", "2026-12-08T11:58:00Z")...))
	f.assigned = [][]map[string]any{{ghNode("acme/web", 4, "OPEN", "v", with(map[string]any{}, assigned("me", "bob", "2026-12-08T11:58:00Z")...)), self}}
	eq(t, round(), []string{"ann approved api#1", "bob requested changes on api#1", "ann wants your review of web#2", "bob assigned you to web#4"})
	if got := round(); len(got) != 0 {
		t.Fatalf("each is told once: %v", got)
	}

	// The same reviewer again, and a draft that asked long ago and is ready now.
	draft := ghNode("acme/web", 6, "OPEN", "u", with(ghReviewFields([][2]string{{"me", "2026-11-20T09:00:00Z"}}, nil), "isDraft", true))
	f.requested = [][]map[string]any{{draft}}
	if got := round(); len(got) != 0 {
		t.Fatalf("a draft asks nothing yet: %v", got)
	}
	with(draft, "isDraft", false, "updatedAt", "2026-12-08T12:40:00Z")
	now = now.Add(time.Hour)
	with(mine, "latestReviews", ghReviewFields(nil, [][3]string{{"bob", "APPROVED", "2026-12-08T12:30:00Z"}})["latestReviews"])
	eq(t, round(), []string{"bob approved api#1", "Your review is wanted on web#6"})
}

func TestABrowserAsksForTheNoticesItHasNotShown(t *testing.T) {
	ctx := context.Background()
	r := newAttnRig(t, false)
	if err := r.store.SetToolAccount(ctx, "gh", "me"); err != nil {
		t.Fatal(err)
	}
	pr := PullRequest{Repo: "acme/api", Number: 1, Title: "Cursor pagination", URL: "https://github.com/acme/api/pull/1", Author: "me", State: "open", Checks: "none", Review: "none"}
	review := func(login, state string) {
		t.Helper()
		pr.Reviewers = append(pr.Reviewers, PRReviewer{Login: login, State: state, ReviewedAt: r.store.at()})
		if _, err := r.store.UpsertPRs(ctx, []PullRequest{pr}); err != nil {
			t.Fatal(err)
		}
	}
	get := func(q string) (out struct {
		Last    int64
		Stay    bool
		Notices []Notice
	}) {
		t.Helper()
		code, body := r.c.do("GET", "/notices"+q, nil, nil)
		if err := json.Unmarshal([]byte(body), &out); code != 200 || err != nil || out.Notices == nil {
			t.Fatalf("%d %s %v", code, body, err)
		}
		return out
	}
	review("ann", "approved")
	if a := get(""); a.Last != 1 || len(a.Notices) != 0 {
		t.Fatalf("a browser just turned on starts from now: %+v", a)
	}
	review("bob", "commented")
	review("cat", "changes_requested")
	if a := get("?after=1"); a.Last != 3 || a.Stay || len(a.Notices) != 1 || a.Notices[0].Title != "cat requested changes on api#1" || a.Notices[0].Body != pr.Title || a.Notices[0].URL != pr.URL {
		t.Fatalf("comments are off unless chosen: %+v", a)
	}
	if err := r.store.SetSettings(ctx, map[string]string{settingNotifyComments: "on", settingNotifyChanges: "off", settingNotifyStay: "on"}); err != nil {
		t.Fatal(err)
	}
	if a := get("?after=1"); !a.Stay || len(a.Notices) != 1 || a.Notices[0].Kind != "commented" {
		t.Fatalf("as chosen: %+v", a)
	}
	if _, page := r.c.do("GET", "/settings", nil, nil); !strings.Contains(page, `id="notify-here"`) || !strings.Contains(page, `name="notify_assigned"`) {
		t.Error("the settings page has them")
	}
	for kind, key := range noticeSettings {
		if _, ok := settingDef(key); !ok {
			t.Errorf("%s has no setting", kind)
		}
	}
}
