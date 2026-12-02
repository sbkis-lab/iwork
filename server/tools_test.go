package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"time"
)

func toolOf(t *testing.T, s *Store, name string) ToolStatus {
	t.Helper()
	ts, err := s.ToolStatuses(context.Background(), s.Self)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range ts {
		if x.Tool == name {
			return x
		}
	}
	t.Fatalf("no tool %s in %+v", name, ts)
	return ToolStatus{}
}

func TestAToolGoesFromOKToRetryingToFailingAndBack(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	if err := s.RegisterTool(ctx, ghTool(PRSyncConfig{On: true, Interval: time.Minute, Days: 3, GH: "gh"})); err != nil {
		t.Fatal(err)
	}
	run := func(err error) ToolStatus {
		t.Helper()
		if e := s.RecordToolRun(ctx, ToolRun{Tool: "gh", Op: "search PRs", Started: time.Now(), Err: err}); e != nil {
			t.Fatal(e)
		}
		return toolOf(t, s, "gh")
	}
	if st := run(nil); st.State != "ok" || st.LastOK == "" || st.Schedule != "every 1m0s, PRs of the last 3 days" {
		t.Fatalf("after a success: %+v", st)
	}
	before := changesOf(t, s, "tool")
	run(nil)
	if changesOf(t, s, "tool") != before {
		t.Fatal("a success that changes nothing the panel shows records a change")
	}

	bad := &ghError{code: 1, stderr: "HTTP 502: Bad Gateway"}
	if st := run(bad); st.State != "retrying" || st.Failures != 1 || st.Needs() || !strings.Contains(st.LastError, "502") {
		t.Fatalf("one failure: %+v", st)
	}
	if changesOf(t, s, "tool") != before+1 {
		t.Fatal("going from ok to retrying records a change")
	}
	now = now.Add(time.Minute)
	if st := run(bad); st.State != "retrying" {
		t.Fatalf("two failures a minute apart: %+v", st)
	}
	if st := run(bad); st.State != "failing" || !st.Needs() || !strings.Contains(st.Tip(), "HTTP 502") {
		t.Fatalf("three in a row: %+v", st)
	}
	if st := run(nil); st.State != "ok" || st.Failures != 0 || st.FailingSince != "" {
		t.Fatalf("back after a success: %+v", st)
	}

	run(bad)
	now = now.Add(4 * time.Minute)
	if st := run(bad); st.State != "failing" {
		t.Fatalf("failures that have lasted past %s: %+v", toolFailingAfter, st)
	}

	if st := run(&ghError{code: 4, stderr: "To get started with GitHub CLI, please run:  gh auth login"}); st.State != "off" || st.Fix != "run gh auth login" || !st.Needs() {
		t.Fatalf("logged out: %+v", st)
	}
	if st := run(errGHMissing); st.State != "off" || !strings.Contains(st.Reason, "not installed") {
		t.Fatalf("no gh: %+v", st)
	}
	if st := run(nil); st.State != "ok" || st.Reason != "" || st.Fix != "" {
		t.Fatalf("set up again: %+v", st)
	}
}

func TestAToolTurnedOffStaysOffAndAsksNothing(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if err := s.RegisterTool(ctx, iworkTool(ServeConfig{})); err != nil {
		t.Fatal(err)
	}
	_ = s.RunTool(ctx, "iwork", "list repos", func() error { return nil })
	_ = s.RunTool(ctx, "iwork", "list repos", func() error { return errors.New("exit status 1") })
	st := toolOf(t, s, "iwork")
	if st.State != "off" || !strings.Contains(st.Reason, "--allow-spawn") || st.Needs() || st.LastOK == "" {
		t.Fatalf("turned off: %+v", st)
	}
	if err := s.RegisterTool(ctx, iworkTool(ServeConfig{AllowSpawn: true})); err != nil {
		t.Fatal(err)
	}
	if st := toolOf(t, s, "iwork"); st.State != "ok" || st.Reason != "" {
		t.Fatalf("turned on: %+v", st)
	}
}

func TestToolCallsArePruned(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	for i := 0; i < toolCallsKept+5; i++ {
		_ = s.RecordToolRun(ctx, ToolRun{Tool: "gh", Op: "call " + strings.Repeat("x", i%3)})
	}
	_ = s.RecordToolRun(ctx, ToolRun{Tool: "iwork", Op: "start task feat/x"})
	var n int
	_ = s.db.QueryRow(`SELECT count(*) FROM tool_calls WHERE tool = 'gh'`).Scan(&n)
	if n != toolCallsKept {
		t.Fatalf("%d gh calls kept, want %d", n, toolCallsKept)
	}
	calls, _ := s.ToolCalls(ctx, ToolCallFilter{Limit: 3})
	if len(calls) != 3 || calls[0].Tool != "iwork" {
		t.Fatalf("newest first: %+v", calls)
	}
	if st := toolOf(t, s, "gh"); st.CallsHour != toolCallsKept {
		t.Fatalf("calls in the last hour: %d", st.CallsHour)
	}
}

func TestThePRSyncRecordsItsCalls(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	f := &fakeGH{login: "octo", search: [][]map[string]any{{ghNode("acme/api", 1, "OPEN", "b", nil)}}}
	sy := newSyncer(s, f)
	if err := sy.round(ctx); err != nil {
		t.Fatal(err)
	}
	st := toolOf(t, s, "gh")
	if st.State != "ok" || st.Account != "octo" || st.CallsHour == 0 {
		t.Fatalf("after a round: %+v", st)
	}
	calls, _ := s.ToolCalls(ctx, ToolCallFilter{Tool: "gh"})
	if len(calls) == 0 || calls[len(calls)-1].Op != "search PRs" || !calls[0].OK {
		t.Fatalf("calls: %+v", calls)
	}
	f.err = &ghError{code: 1, stderr: "HTTP 401: Bad credentials\nTry authenticating with:  gh auth login"}
	_ = sy.round(ctx)
	if st := toolOf(t, s, "gh"); st.State != "off" || st.Fix != "run gh auth login" {
		t.Fatalf("bad credentials: %+v", st)
	}
}

func TestToolsOverTheAPIAndInThePanel(t *testing.T) {
	ctx := context.Background()
	s, c := newTestServer(t, ServeConfig{IworkBin: "/nonexistent/iwork"})
	_ = s.RegisterTool(ctx, ghTool(PRSyncConfig{On: true, Interval: time.Minute, Days: 3, GH: "gh"}))
	for i := 0; i < toolFailingCount; i++ {
		_ = s.RecordToolRun(ctx, ToolRun{Tool: "gh", Op: "search PRs", Err: &ghError{code: 1, stderr: "HTTP 502: Bad Gateway"}})
	}

	code, out := c.do("GET", "/api/tools?format=json", nil, nil)
	if code != 200 || !strings.Contains(out, `"tool": "gh"`) || !strings.Contains(out, `"state": "failing"`) || !strings.Contains(out, `"op": "search PRs"`) {
		t.Fatalf("/api/tools: %d %s", code, out)
	}
	if _, out := c.do("GET", "/api/tools", nil, nil); !strings.Contains(out, "\tgh\tfailing\t") || !strings.Contains(out, "\tiwork\toff\t") {
		t.Fatalf("/api/tools as text: %s", out)
	}
	if _, out := c.do("GET", "/api/health", nil, nil); !strings.Contains(out, `"tools"`) || !strings.Contains(out, `"state": "failing"`) {
		t.Fatalf("health: %s", out)
	}
	if _, out := c.do("GET", "/tools/chips", nil, nil); !strings.Contains(out, `class="tool t-failing t-needs"`) || !strings.Contains(out, "iwork") {
		t.Fatalf("chips: %s", out)
	}
	_, page := c.do("GET", "/tools", nil, nil)
	if !strings.Contains(page, "Recent calls") || !strings.Contains(page, "HTTP 502: Bad Gateway") || !strings.Contains(page, "--allow-spawn") {
		t.Fatalf("/tools: %s", page)
	}
	_, now := c.do("GET", "/", nil, nil)
	if !strings.Contains(now, `class="ib-row k-tool"`) || !strings.Contains(now, "failing for") {
		t.Fatal("a failing tool is not in Needs you")
	}
	_ = s.RecordToolRun(ctx, ToolRun{Tool: "gh", Op: "search PRs"})
	if _, now := c.do("GET", "/", nil, nil); strings.Contains(now, `class="ib-row k-tool"`) {
		t.Fatal("a tool that works again still needs you")
	}
}

// panelBrowser follows redirects with cookies, as a browser does with the
// panel's forms, and sends the page it came from.
type panelBrowser struct {
	t    *testing.T
	base string
	http *http.Client
}

func newPanelBrowser(t *testing.T, c client) panelBrowser {
	jar, _ := cookiejar.New(nil)
	return panelBrowser{t: t, base: c.base, http: &http.Client{Jar: jar}}
}

func (b panelBrowser) post(path, from string, form url.Values) (int, string) {
	b.t.Helper()
	req, _ := http.NewRequest("POST", b.base+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", b.base+from)
	res, err := b.http.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(body)
}
