package main

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSettingsDefaultsAndValidation(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if set := s.PRSettings(ctx); set.WindowDays != 7 || set.StaleReviewDays != 2 || len(set.Bots) != 0 {
		t.Fatalf("defaults: %+v", set)
	}
	for _, c := range []struct{ key, value, says string }{
		{settingPRWindow, "-1", "between 0 and 365"},
		{settingPRWindow, "366", "between 0 and 365"},
		{settingPRWindow, "a week", "whole number"},
		{settingPRStaleReview, "0", "between 1 and 365"},
		{settingBotLogins, "good, not a login!", "not a GitHub login"},
		{"no_such_setting", "1", "no setting"},
	} {
		if err := s.SetSettings(ctx, map[string]string{c.key: c.value}); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s=%q: %v, want it to say %q", c.key, c.value, err, c.says)
		}
	}
	if err := s.SetSettings(ctx, map[string]string{settingPRWindow: "0"}); err != nil || s.PRSettings(ctx).WindowDays != 0 {
		t.Fatalf("0 is no limit: %v", err)
	}

	// One bad value changes nothing, and a good one is stored as it is read back.
	err := s.SetSettings(ctx, map[string]string{settingPRWindow: "30", settingPRStaleReview: "x"})
	if err == nil || s.PRSettings(ctx).WindowDays != 0 {
		t.Fatalf("all or nothing: %v %+v", err, s.PRSettings(ctx))
	}
	if err := s.SetSettings(ctx, map[string]string{settingPRWindow: " 14 ", settingPRStaleReview: "3", settingBotLogins: "Helper-App, other, helper-app"}); err != nil {
		t.Fatal(err)
	}
	set := s.PRSettings(ctx)
	if set.WindowDays != 14 || set.StaleReviewDays != 3 || strings.Join(set.Bots, ",") != "helper-app,other" {
		t.Fatalf("stored: %+v", set)
	}

	// A value back at its default is no row, and an unchanged save announces nothing.
	changes := changesOf(t, s, "settings")
	if err := s.SetSettings(ctx, map[string]string{settingPRWindow: "14"}); err != nil || changesOf(t, s, "settings") != changes {
		t.Fatalf("an unchanged value announces nothing: %v", err)
	}
	if err := s.SetSettings(ctx, map[string]string{settingPRWindow: "7"}); err != nil {
		t.Fatal(err)
	}
	var rows int
	_ = s.db.QueryRow(`SELECT count(*) FROM settings WHERE key = ?`, settingPRWindow).Scan(&rows)
	if rows != 0 || changesOf(t, s, "settings") != changes+1 {
		t.Fatalf("the default is no row: %d rows", rows)
	}
	for _, sv := range s.Settings(ctx) {
		if sv.Key == settingPRWindow && !sv.IsDefault {
			t.Fatal("the window is at its default again")
		}
	}
}

func TestSettingsPageSavesInTheBackground(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	code, page := c.do("GET", "/settings", nil, nil)
	if code != 200 || !strings.Contains(page, ">Pull requests</h2>") || !strings.Contains(page, `name="pr_window_days"`) || !strings.Contains(page, `<option value="iwork"`) ||
		!strings.Contains(page, `hx-post="/settings"`) {
		t.Fatalf("the page: %d %s", code, page)
	}
	if _, nav := c.do("GET", "/nav?path=/", nil, nil); !strings.Contains(nav, `href="/settings"`) {
		t.Fatal("the sidebar links it")
	}
	r := hxDo(t, c, "POST", "/settings", url.Values{settingPRWindow: {"21"}, settingPRStaleReview: {"4"}, settingBotLogins: {"some-app"}}, hx)
	if r.code != 204 || s.PRSettings(ctx).WindowDays != 21 || s.PRSettings(ctx).StaleReviewDays != 4 || len(s.PRSettings(ctx).Bots) != 1 {
		t.Fatalf("saved in the background: %d %q %+v", r.code, r.body, s.PRSettings(ctx))
	}
	if _, ok := events(t, r)["iwork:notice"]; !ok {
		t.Fatalf("it says so: %v", r.h)
	}
	r = hxDo(t, c, "POST", "/settings", url.Values{settingPRWindow: {"1000"}}, hx)
	if r.code != 400 || !strings.Contains(r.body, "between 0 and 365") || s.PRSettings(ctx).WindowDays != 21 {
		t.Fatalf("a bad number is told beside the form and changes nothing: %d %s", r.code, r.body)
	}
	if _, page = c.do("GET", "/settings", nil, nil); !strings.Contains(page, `value="21"`) {
		t.Fatal("the page shows what is saved")
	}
	agent := c
	agent.session = "sess-1"
	if code, _ := agent.do("POST", "/settings", url.Values{settingPRWindow: {"5"}}, nil); code != 403 || s.PRSettings(ctx).WindowDays != 21 {
		t.Fatalf("an agent does not change settings: %d", code)
	}
}

func TestModelAndAgentTypeSettingsArePicked(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	_, page := c.do("GET", "/settings", nil, nil)
	if !strings.Contains(page, `name="`+settingClassifyModel+`" class="model-pick"`) || !strings.Contains(page, `name="`+settingClassifyModel+`_other"`) ||
		!strings.Contains(page, `<select id="set-`+settingReviewType+`"`) {
		t.Fatalf("a model and an agent type are picked from a list:\n%s", page)
	}
	value := func(key string) string {
		for _, st := range s.Settings(ctx) {
			if st.Key == key {
				return st.Value
			}
		}
		return ""
	}
	hxDo(t, c, "POST", "/settings", url.Values{settingClassifyModel: {otherModel}, settingClassifyModel + "_other": {"claude-typed-1"}}, hx)
	if got := value(settingClassifyModel); got != "claude-typed-1" {
		t.Fatalf("Other saves what was typed: %q", got)
	}
	if _, page = c.do("GET", "/settings", nil, nil); !strings.Contains(page, `<option value="claude-typed-1" selected>`) {
		t.Fatal("a typed id shows as chosen")
	}
	hxDo(t, c, "POST", "/settings", url.Values{settingClassifyModel: {""}}, hx)
	if got := value(settingClassifyModel); got != defaultClassifierModel {
		t.Fatalf("the blank choice is the default: %q", got)
	}
}

// The window leaves older PRs out of the page, the badge, Now's counter and
// its inbox, each with a line that shows them; the setting moves it.
func TestThePRWindowIsAppliedEverywhere(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{})
	now := time.Now().UTC()
	clockAt(s, now)
	ts := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
	day := 24 * time.Hour
	pr := func(n int, age time.Duration, checks string) PullRequest {
		return PullRequest{Repo: "acme/api", Number: n, Title: "PR number " + strconv.Itoa(n), URL: "https://github.com/acme/api/pull/" + strconv.Itoa(n), Author: "me",
			State: "open", Checks: checks, Review: "none", CreatedAt: ts(age), UpdatedAt: ts(age), SyncedAt: ts(age)}
	}
	review := func(p PullRequest) PullRequest {
		p.Author = "someone"
		p.Checks = "success"
		p.Reviewers = []PRReviewer{{Login: "me", Requested: true, RequestedAt: ts(time.Hour)}}
		return p
	}
	if _, err := s.UpsertPRs(ctx, []PullRequest{pr(1, 2*day, "failure"), pr(2, 10*day, "failure"), pr(3, 20*day, "failure"), review(pr(4, 3*day, "none")), review(pr(5, 15*day, "none"))}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetToolAccount(ctx, "gh", "me"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSettings(ctx, map[string]string{settingPRWindow: "5"}); err != nil {
		t.Fatal(err)
	}

	_, nav := c.do("GET", "/nav?path=/", nil, nil)
	if !strings.Contains(nav, `title="2 pull requests opened or active in the last 5 days need attention; 3 older not counted"`) || !strings.Contains(nav, `<span class="nb" title="2 pull`) {
		t.Errorf("the badge counts the window and says what it leaves out:\n%s", nav)
	}
	_, now1 := c.do("GET", "/", nil, nil)
	inbox := now1[strings.Index(now1, `id="inbox"`):strings.Index(now1, `id="active"`)]
	if !strings.Contains(now1, "<b>2</b> PRs need attention") || !strings.Contains(now1, "+3 older") {
		t.Errorf("the counter counts the window")
	}
	if strings.Count(inbox, `class="ib-row k-pr`) != 2 || !strings.Contains(inbox, "3 older · show") || !inOrder(inbox, "k-older", "api#2", "api#5", "api#3") {
		t.Errorf("the inbox rows are the window's, and older ones are behind a line that shows them in place:\n%s", inbox)
	}
	// An old PR that starts moving again counts as recent.
	moving := pr(6, 20*day, "failure")
	moving.UpdatedAt = ts(day)
	if _, err := s.UpsertPRs(ctx, []PullRequest{moving}); err != nil {
		t.Fatal(err)
	}
	if _, nav6 := c.do("GET", "/nav?path=/", nil, nil); !strings.Contains(nav6, "3 pull requests opened or active in the last 5 days need attention") {
		t.Errorf("an old PR that moved within the window is counted:\n%s", nav6)
	}
	moving.State = "closed"
	if _, err := s.UpsertPRs(ctx, []PullRequest{moving}); err != nil {
		t.Fatal(err)
	}
	_, page := c.do("GET", "/prs", nil, nil)
	if !inOrder(page, "id=\"reviews\"", "api#4", "1 older · show", "api#5", "id=\"open\"", "api#1", "2 older · show", "api#2", "api#3") ||
		!strings.Contains(page, "opened or active in the last 5 days") {
		t.Errorf("the PRs page: a line under each list:\n%s", page)
	}

	if err := s.SetSettings(ctx, map[string]string{settingPRWindow: "0"}); err != nil {
		t.Fatal(err)
	}
	_, nav = c.do("GET", "/nav?path=/", nil, nil)
	_, now2 := c.do("GET", "/", nil, nil)
	if !strings.Contains(nav, "5 pull requests opened or active in any time need attention") || strings.Contains(nav, "older not counted") || strings.Contains(now2, "older ·") {
		t.Errorf("no limit leaves nothing out:\n%s", nav)
	}
	if err := s.SetSettings(ctx, map[string]string{settingPRWindow: "30"}); err != nil {
		t.Fatal(err)
	}
	if _, nav = c.do("GET", "/nav?path=/", nil, nil); !strings.Contains(nav, "5 pull requests opened or active in the last 30 days need attention") {
		t.Errorf("a wider window counts them all:\n%s", nav)
	}
}
