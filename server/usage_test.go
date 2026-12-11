package main

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// loggedInAs starts the limits iwork has seen afresh, with Claude logged in to
// account since an hour ago.
func loggedInAs(account string) {
	limitsSeen.Lock()
	defer limitsSeen.Unlock()
	clear(limitsSeen.usage)
	clear(limitsSeen.dirty)
	clear(limitsSeen.before)
	clear(limitsSeen.last)
	clear(limitsSeen.checked)
	limitsSeen.logins = map[string]agentLogin{"claude": {Agent: "claude", Account: account, Email: account, Since: time.Now().Add(-time.Hour)}}
}

func claudeNow() AgentUsage {
	limitsSeen.Lock()
	defer limitsSeen.Unlock()
	if u := limitsSeen.usage[usageKey("claude", limitsSeen.logins["claude"].Account)]; u != nil {
		return *u
	}
	return AgentUsage{}
}

func TestUsageLimitsAreReadWhereTheyShowUp(t *testing.T) {
	loggedInAs("a@x")
	observeClaudeLine(time.Now(), []byte(`{"type":"assistant","message":{}}`))
	observeClaudeLine(time.Now(), []byte(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning","isUsingOverage":false,"unifiedWindows":{"five_hour":{"utilization":0.84,"resetsAt":4102444800,"status":"allowed"},"seven_day":{"utilization":0.13,"resetsAt":4102444800,"status":"allowed"}}}}`))
	c := claudeNow()
	if c.FiveHour == nil || c.FiveHour.Label() != "84%" || c.FiveHour.Level() != "near" || c.Week.Label() != "13%" || c.Status != "allowed_warning" || time.Since(c.Seen) > time.Minute {
		t.Errorf("claude: %+v %+v", c, c.FiveHour)
	}

	dir := t.TempDir()
	day := filepath.Join(dir, "2026", "12", "08")
	writeFiles(t, day, map[string]string{"rollout-2026-12-08T10-00-00-x.jsonl": `{"timestamp":"2026-12-08T10:00:00Z","type":"event_msg","payload":{"type":"token_count","rate_limits":{"primary":{"used_percent":20.0,"window_minutes":300,"resets_at":4102444800},"secondary":{"used_percent":5.0,"window_minutes":10080,"resets_at":4102444800}}}}
{"timestamp":"2026-12-08T10:05:00Z","type":"event_msg","payload":{"type":"token_count","rate_limits":{"primary":{"used_percent":26.0,"window_minutes":300,"resets_at":4102444800},"secondary":{"used_percent":5.0,"window_minutes":10080,"resets_at":4102444800}}}}
`})
	x := readCodexUsage(dir)
	if x.FiveHour == nil || x.FiveHour.Label() != "26%" || x.Week.Minutes != 10080 || x.Seen.Format(time.RFC3339) != "2026-12-08T10:05:00Z" {
		t.Errorf("codex: %+v %+v", x, x.FiveHour)
	}
	if empty := readCodexUsage(filepath.Join(dir, "none")); empty.FiveHour != nil {
		t.Error("no session files, nothing known")
	}
	_ = os.RemoveAll(dir)
}

func TestTheToolsPageShowsLimitsAndTools(t *testing.T) {
	loggedInAs("a@x")
	observeClaudeLine(time.Now(), []byte(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","unifiedWindows":{"five_hour":{"utilization":0.3,"resetsAt":4102444800},"seven_day":{"utilization":0.92,"resetsAt":4102444800}}}}`))
	_, c := newTestServer(t, ServeConfig{})
	code, page := c.do("GET", "/tools", nil, nil)
	for _, want := range []string{"Usage limits", "<strong>Claude</strong>", "30%", "92%", "lc-bar", "On this machine", "tool-card", "git", "failures only"} {
		if !strings.Contains(page, want) {
			t.Errorf("no %q on the page (%d)", want, code)
		}
	}
	if !strings.Contains(page, `class="limit l-near"`) {
		t.Error("the top bar shows the limits, near when a window is")
	}
	if _, f := c.do("GET", "/tools?failed=1", nil, nil); !strings.Contains(f, "No failures") && !strings.Contains(f, `class="failed"`) {
		t.Error("failures only")
	}
}

// Codex 0.17x writes what was said as item_completed events.
func TestCodexMessagesFromItems(t *testing.T) {
	user := []byte(`{"timestamp":"2026-12-08T10:43:30Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"u1","content":[{"type":"text","text":"Fix the tier screen","text_elements":[]}]}}}`)
	agent := []byte(`{"timestamp":"2026-12-08T10:43:40Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"m1","content":[{"type":"Text","text":"I'll load the context first."}],"phase":"commentary"}}}`)
	cmd := []byte(`{"timestamp":"2026-12-08T10:43:50Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","command":"ls"}}}`)
	if it := parseCodexLine(user); len(it) != 1 || it[0].Kind != "user" || it[0].Text != "Fix the tier screen" {
		t.Errorf("user: %+v", it)
	}
	if it := parseCodexLine(agent); len(it) != 1 || it[0].Kind != "assistant" || it[0].Text != "I'll load the context first." {
		t.Errorf("agent: %+v", it)
	}
	if it := parseCodexLine(cmd); len(it) != 0 {
		t.Errorf("a command is shown by its tool call, not twice: %+v", it)
	}
	if got := codexExecInput("exec", `text(await tools.exec_command({cmd:"pnpm install --frozen-lockfile",workdir:"/x"}))`); got != "pnpm install --frozen-lockfile" {
		t.Errorf("exec: %q", got)
	}
	var tf TurnFacts
	tf.applyCodex(user)
	tf.applyCodex(agent)
	if tf.Prompt != "Fix the tier screen" || tf.Assistant == "" {
		t.Errorf("the turn: %+v", tf)
	}
}

func TestExtraUsageIsShown(t *testing.T) {
	loggedInAs("a@x")
	for _, c := range []struct{ line, want string }{
		{`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","overageStatus":"allowed","overageResetsAt":1798761600,"isUsingOverage":true,"unifiedWindows":{"five_hour":{"utilization":1,"resetsAt":4102444800}}}}`, "on, in use now · monthly limit resets "},
		{`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","overageStatus":"rejected","overageDisabledReason":"org_level_disabled","unifiedWindows":{"five_hour":{"utilization":1,"resetsAt":4102444800}}}}`, "off: org level disabled"},
		{`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","unifiedWindows":{"five_hour":{"utilization":0.2,"resetsAt":4102444800}}}}`, ""},
	} {
		observeClaudeLine(time.Now(), []byte(c.line))
		if got := claudeNow().Extra(); !strings.HasPrefix(got, c.want) || (c.want == "" && got != "") {
			t.Errorf("%s: %q", c.line, got)
		}
	}
}

func TestLimitsAreKeptForEachAccount(t *testing.T) {
	loggedInAs("a@x")
	line := func(used string) []byte {
		return []byte(`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","unifiedWindows":{"five_hour":{"utilization":` + used + `,"resetsAt":4102444800},"seven_day":{"utilization":0.5,"resetsAt":4102444800}}}}`)
	}
	started := time.Now()
	observeClaudeLine(started, line("1"))

	st := newStore(t)
	s := NewServer(st, ServeConfig{})
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	c := client{t: t, base: srv.URL}
	ctx := context.Background()
	s.saveLimits(ctx)
	limitsSeen.Lock()
	limitsSeen.logins["claude"] = agentLogin{Agent: "claude", Account: "a@x", Email: "a@x", Since: time.Now().Add(-time.Hour)}
	limitsSeen.Unlock()
	s.loggedIn(ctx, agentLogin{Agent: "claude", Account: "b@x", Email: "b@x", Org: "Igloo", Plan: "team"}, nil)

	// A run that began before the switch cannot say whose limits it saw.
	observeClaudeLine(started, line("0.2"))
	if u := claudeNow(); u.FiveHour != nil {
		t.Errorf("a run from before the switch was put on the new account: %+v", u)
	}
	observeClaudeLine(time.Now(), line("0.2"))
	ls := s.Limits()
	if len(ls) != 2 || ls[0].Email != "b@x" || !ls[0].LoggedIn || ls[0].FiveHour.Label() != "20%" || ls[1].Email != "a@x" || ls[1].LoggedIn || !ls[1].AtLimit() {
		t.Fatalf("both accounts, the one logged in first: %+v", ls)
	}
	if ls[0].Who() != "b@x · Igloo · team" {
		t.Errorf("who: %q", ls[0].Who())
	}
	if chips := s.LimitChips(); len(chips) != 1 || chips[0].Email != "b@x" {
		t.Errorf("the top bar shows the account logged in: %+v", chips)
	}
	_, page := c.do("GET", "/tools", nil, nil)
	if n := strings.Count(page, `<a class="limit `); n != 1 {
		t.Errorf("%d accounts in the page's top bar", n)
	}
	for _, want := range []string{"(b@x)", "Igloo · team", "logged in", "(a@x)", "not logged in"} {
		if !strings.Contains(page, want) {
			t.Errorf("no %q on the page", want)
		}
	}

	// What the database holds outlives the server.
	loggedInAs("b@x")
	s.saveLimits(ctx)
	us, _ := s.store.AgentAccounts(ctx)
	if len(us) != 2 {
		t.Fatalf("saved: %+v", us)
	}
	for _, u := range us {
		if u.Email == "a@x" && (u.FiveHour == nil || u.FiveHour.Label() != "100%") {
			t.Errorf("a@x's limits were not kept: %+v", u)
		}
	}
	logins, _ := s.store.AgentLogins(ctx)
	if len(logins) != 1 || logins[0].Account != "b@x" {
		t.Errorf("logins: %+v", logins)
	}
}

func TestAWindowThatHasResetReadsAsUnused(t *testing.T) {
	w := &Window{Used: 100, Resets: time.Now().Add(-time.Minute)}
	if w.Label() != "0%" || w.Level() != "fine" || !strings.HasPrefix(w.ResetsIn(), "since ") {
		t.Errorf("%s %s %s", w.Label(), w.Level(), w.ResetsIn())
	}
	u := AgentUsage{Status: "rejected", FiveHour: w}
	if u.AtLimit() {
		t.Error("the refusal ended with the window")
	}
}

func TestAnAgentStoppedAtTheLimitIsFound(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	stopped := write("a.jsonl", `{"type":"user","message":{"content":"go"}}
{"type":"assistant","message":{"content":[{"type":"text","text":"You've hit your limit"}]},"error":"rate_limit","isApiErrorMessage":true}
{"type":"system","subtype":"informational","content":"Usage limit reached"}
`)
	answered := write("b.jsonl", `{"type":"assistant","message":{},"error":"rate_limit"}
{"type":"user","message":{"content":"continue"}}
`)
	fine := write("c.jsonl", `{"type":"assistant","message":{"content":[{"type":"text","text":"done"}]}}
`)
	codex := write("d.jsonl", `{"type":"event_msg","payload":{"type":"user_message","message":"go"}}
{"type":"event_msg","payload":{"type":"error","message":"You've hit your usage limit. Try again later."}}
{"type":"event_msg","payload":{"type":"task_complete"}}
`)
	for path, want := range map[string]bool{stopped: true, answered: false, fine: false} {
		if stoppedAtLimit("claude", path) != want {
			t.Errorf("%s: want %v", filepath.Base(path), want)
		}
	}
	if !stoppedAtLimit("codex", codex) || stoppedAtLimit("codex", fine) {
		t.Error("codex")
	}
}

func TestCodexSaysWhoIsLoggedIn(t *testing.T) {
	out := `{"id":1,"result":{"codexHome":"/h/.codex"}}
{"method":"account/updated","params":{}}
{"id":2,"result":{"account":{"type":"chatgpt","email":"a@x","planType":"team","workspaceName":"Igloo AI"},"workspaceRouting":{"chatgptAccountId":"ws1"}}}
{"id":3,"result":{"rateLimits":{"primary":{"usedPercent":25,"windowDurationMins":300,"resetsAt":4102444800},"secondary":{"usedPercent":12,"windowDurationMins":10080,"resetsAt":4102444800},"rateLimitReachedType":null}}}
`
	l, u, err := readCodexLogin(strings.NewReader(out))
	if err != nil || l.Account != "a@x@ws1" || l.Home != "/h/.codex" || l.Org != "Igloo AI" || l.Plan != "team" {
		t.Fatalf("%+v %v", l, err)
	}
	if u == nil || u.FiveHour.Label() != "25%" || u.Week.Minutes != 10080 || u.Status != "" {
		t.Errorf("limits: %+v", u)
	}
	if _, _, err := readCodexLogin(strings.NewReader(`{"id":1,"result":{}}`)); err == nil {
		t.Error("no answer is an error")
	}
}
