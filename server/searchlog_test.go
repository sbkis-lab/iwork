package main

import (
	"context"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

type logRig struct {
	s        *Store
	c, agent client
	task     string
	project  string
	now      time.Time
}

// newLogRig is a project with a task and its agent session s1, an assistant
// session, and one log entry the searches find.
func newLogRig(t *testing.T) *logRig {
	t.Helper()
	s, c := newTestServer(t, ServeConfig{})
	r := &logRig{s: s, c: c, now: time.Now().UTC().Add(-time.Hour)}
	s.now = func() time.Time { return r.now }
	_, out := c.do("POST", "/api/projects", url.Values{"name": {"billing"}}, nil)
	r.project = field(out, 0)
	c.do("POST", "/api/projects/"+r.project+"/workspace", url.Values{"path": {"/tmp/billing"}}, nil)
	_, out = c.do("POST", "/api/tasks", url.Values{"name": {"feat-x"}, "branch": {"feat/x"}, "project": {"billing"}, "repo": {"api"}, "path": {"/tmp/feat-x"}}, nil)
	r.task = field(out, 0)
	pid := strconv.Itoa(os.Getpid())
	for _, f := range []url.Values{{"id": {"s1"}, "role": {"task"}, "task": {r.task}, "pid": {pid}}, {"id": {"sa"}, "role": {"assistant"}, "pid": {pid}}} {
		if code, out := c.do("POST", "/api/sessions", f, nil); code != 201 {
			t.Fatal(code, out)
		}
	}
	r.agent = c
	r.agent.session = "s1"
	if code, out := r.agent.do("POST", "/api/log", url.Values{"task": {r.task}, "kind": {"decision"}, "text": {"use cursors for pagination"}}, nil); code != 201 {
		t.Fatal(code, out)
	}
	return r
}

func (r *logRig) rows(t *testing.T) []SearchRecord {
	t.Helper()
	recs, _, err := r.s.SearchLog(context.Background(), SearchLogFilter{Range: "30d"})
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

func TestEverySearchIsLoggedWithWhoAskedAndWhere(t *testing.T) {
	r := newLogRig(t)
	r.c.do("GET", "/api/search?q=cursors&all=1", nil, nil)
	r.agent.do("GET", "/api/search?q=cursors&task=feat-x&only_task=1&source=log", nil, nil)
	r.agent.do("GET", "/api/search?q=nothinghere&task=feat-x", nil, nil)
	r.c.do("GET", "/api/search?q=cursors&all=1", nil, map[string]string{"X-Iwork-Assistant-Thread": "th1"})
	assistant := r.c
	assistant.session = "sa"
	assistant.do("GET", "/api/search?q=cursors&all=1", nil, nil)
	r.c.do("GET", "/search?q=cursors", nil, nil)
	if code, _ := r.c.do("GET", "/api/search?q=%20", nil, nil); code != 400 {
		t.Fatalf("an empty search is refused: %d", code)
	}
	rows := r.rows(t)
	if len(rows) != 6 {
		t.Fatalf("%d rows: %+v", len(rows), rows)
	}
	panel, viaRole, viaThread, empty, scoped, operator := rows[0], rows[1], rows[2], rows[3], rows[4], rows[5]
	if operator.Source != "cli" || operator.Actor != "operator" || operator.SessionID != "" || operator.Scope != "all" || operator.ResultCount != 1 ||
		len(operator.Top) != 1 || operator.Top[0].Kind != "log" || !strings.HasPrefix(operator.Top[0].URL, "/t/") {
		t.Errorf("operator in a terminal: %+v", operator)
	}
	if scoped.Actor != "agent" || scoped.SessionID != "s1" || scoped.Role != "task" || scoped.TaskID != r.task || scoped.ProjectID != r.project ||
		scoped.Scope != "task" || scoped.ScopeTaskID != r.task || scoped.Only != "log" || scoped.TaskName != "feat-x" {
		t.Errorf("agent scoped to its task: %+v", scoped)
	}
	if empty.ResultCount != 0 || empty.Scope != "project" || empty.ScopeProjectID != r.project || len(empty.Top) != 0 {
		t.Errorf("no results, project scope: %+v", empty)
	}
	if viaThread.Source != "assistant" || viaThread.Actor != "assistant" || viaThread.Role != "assistant" {
		t.Errorf("assistant by thread: %+v", viaThread)
	}
	if viaRole.Source != "assistant" || viaRole.Actor != "assistant" || viaRole.SessionID != "sa" {
		t.Errorf("assistant by session role: %+v", viaRole)
	}
	if panel.Source != "panel" || panel.Actor != "operator" || panel.Scope != "all" || panel.ResultCount != 1 {
		t.Errorf("panel: %+v", panel)
	}
}

func TestTheSwitcherLogsOnlyTheEndOfATypingBurst(t *testing.T) {
	r := newLogRig(t)
	get := func(q string) { r.c.do("GET", "/api/switch?q="+url.QueryEscape(q), nil, nil) }
	get("")
	for _, q := range []string{"f", "fe", "feat", "feat-x"} {
		get(q)
		r.now = r.now.Add(300 * time.Millisecond)
	}
	if rows := r.rows(t); len(rows) != 1 || rows[0].Query != "feat-x" || rows[0].Source != "switch" || rows[0].Actor != "operator" || rows[0].ResultCount == 0 {
		t.Fatalf("one entry, the last of the burst: %+v", rows)
	}
	r.now = r.now.Add(3 * time.Second)
	get("feat-x")
	r.now = r.now.Add(3 * time.Second)
	get("bil")
	get("bill")
	if rows := r.rows(t); len(rows) != 3 || rows[0].Query != "bill" || rows[1].Query != "feat-x" {
		t.Fatalf("a pause or an unrelated query starts a new entry: %+v", rows)
	}
}

func TestSearchLogAggregates(t *testing.T) {
	r := newLogRig(t)
	ctx := context.Background()
	rec := func(session, q string, results int, gap time.Duration) {
		r.now = r.now.Add(gap)
		x := SearchRecord{Source: "cli", Actor: "agent", SessionID: session, TaskID: r.task, ProjectID: r.project, Role: "task", Query: q, Scope: "all", ResultCount: results, DurationMS: 10}
		if session == "" {
			x.Actor = "operator"
			x.TaskID, x.ProjectID, x.Role = "", "", ""
		}
		if _, err := r.s.RecordSearch(ctx, x); err != nil {
			t.Fatal(err)
		}
	}
	rec("s1", "export retries", 0, 0)
	rec("s1", "retry export", 3, 20*time.Second)
	rec("s1", "export retries", 0, 5*time.Minute)
	rec("s1", "Export Retries", 0, 2*time.Minute)
	rec("s1", "gateway", 2, 90*time.Second)
	rec("s1", "gateway 502", 1, 30*time.Second)
	rec("", "plans", 4, time.Second)
	st, err := r.s.SearchLogStats(ctx, SearchLogFilter{Range: "24h"})
	if err != nil {
		t.Fatal(err)
	}
	if st.Total != 7 || st.Zero != 3 || st.AvgResults != 10.0/7 || st.AvgMS != 10 {
		t.Errorf("totals: %+v", st)
	}
	if len(st.ZeroQueries) != 1 || st.ZeroQueries[0].Count != 3 || !strings.EqualFold(st.ZeroQueries[0].Query, "export retries") {
		t.Errorf("zero results, case folded: %+v", st.ZeroQueries)
	}
	if len(st.Repeated) != 1 || st.Repeated[0].Count != 3 {
		t.Errorf("repeated: %+v", st.Repeated)
	}
	if len(st.Who) != 2 || st.Who[0].Count != 6 || st.Who[0].Task != "feat-x" || st.Who[0].Zero != 3 || st.Who[1].Actor != "operator" {
		t.Errorf("per asker: %+v", st.Who)
	}
	want := []Refinement{{Query: "export retries", Next: "retry export", Count: 1, FirstResults: 0}, {Query: "gateway", Next: "gateway 502", Count: 1, FirstResults: 2}}
	if len(st.Refined) != 2 || st.Refined[0] != want[0] || st.Refined[1] != want[1] {
		t.Errorf("refined within a minute, not the 5-minute or the repeated wording: %+v", st.Refined)
	}
}

func TestSearchLogRetentionAndOff(t *testing.T) {
	r := newLogRig(t)
	ctx := context.Background()
	rec := SearchRecord{Source: "panel", Actor: "operator", Query: "old", Scope: "all"}
	if d := r.s.SearchLogDays(ctx); d != 90 {
		t.Fatalf("default %d", d)
	}
	r.now = r.now.Add(-100 * 24 * time.Hour)
	r.s.RecordSearch(ctx, rec)
	r.now = r.now.Add(99 * 24 * time.Hour)
	rec.Query = "recent"
	r.s.RecordSearch(ctx, rec)
	r.now = r.now.Add(24 * time.Hour)
	r.s.PruneSearchLog(ctx)
	if rows, _, _ := r.s.SearchLog(ctx, SearchLogFilter{Range: "30d"}); len(rows) != 1 || rows[0].Query != "recent" {
		t.Fatalf("only what is inside the retention stays: %+v", rows)
	}
	if err := r.s.SetSettings(ctx, map[string]string{settingSearchLogDays: "0"}); err != nil {
		t.Fatal(err)
	}
	r.c.do("GET", "/api/search?q=cursors&all=1", nil, nil)
	r.c.do("GET", "/api/switch?q=bill", nil, nil)
	r.s.PruneSearchLog(ctx)
	if rows := r.rows(t); len(rows) != 0 {
		t.Fatalf("off records nothing and keeps nothing: %+v", rows)
	}
	if err := r.s.SetSettings(ctx, map[string]string{settingSearchLogDays: "3651"}); err == nil {
		t.Fatal("more than ten years is refused")
	}
	if err := r.s.SetSettings(ctx, map[string]string{settingSearchLogDays: "90"}); err != nil {
		t.Fatal(err)
	}
	r.c.do("GET", "/api/search?q=cursors&all=1", nil, nil)
	if rows := r.rows(t); len(rows) != 1 {
		t.Fatalf("recording resumes: %+v", rows)
	}
}

func TestSearchLogPage(t *testing.T) {
	r := newLogRig(t)
	r.agent.do("GET", "/api/search?q=cursors&task=feat-x&only_task=1", nil, nil)
	r.agent.do("GET", "/api/search?q=zzzmissing", nil, nil)
	r.c.do("GET", "/api/search?q=cursors&all=1", nil, nil)
	code, page := r.c.do("GET", "/search/log", nil, nil)
	for _, want := range []string{"Search log", "zzzmissing", "cursors", "/t/" + r.task, "<b>3</b> searches", "No results"} {
		if code != 200 || !strings.Contains(page, want) {
			t.Fatalf("page lacks %q (%d)", want, code)
		}
	}
	_, page = r.c.do("GET", "/search/log?zero=1&actor=agent", nil, nil)
	if strings.Contains(page, "/search?q=cursors") || !strings.Contains(page, "/search?q=zzzmissing") {
		t.Errorf("no results only: %s", page)
	}
	_, page = r.c.do("GET", "/search/log?task=feat-x&q=curs&source=cli", nil, nil)
	if !strings.Contains(page, "/search?q=cursors") || strings.Contains(page, "zzzmissing") && strings.Contains(page, "/search?q=zzzmissing") {
		t.Errorf("task and text filter: %s", page)
	}
	if _, page = r.c.do("GET", "/search/log?task=nope", nil, nil); !strings.Contains(page, "No task &#39;nope&#39;") {
		t.Error("an unknown task is said so")
	}
}
