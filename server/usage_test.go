package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUsageLimitsAreReadWhereTheyShowUp(t *testing.T) {
	observeClaudeLine([]byte(`{"type":"assistant","message":{}}`))
	observeClaudeLine([]byte(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning","isUsingOverage":false,"unifiedWindows":{"five_hour":{"utilization":0.84,"resetsAt":1796688000,"status":"allowed"},"seven_day":{"utilization":0.13,"resetsAt":1797256800,"status":"allowed"}}}}`))
	c := claudeUsage()
	if c.FiveHour == nil || c.FiveHour.Label() != "84%" || c.FiveHour.Level() != "near" || c.Week.Label() != "13%" || c.Status != "allowed_warning" || time.Since(c.Seen) > time.Minute {
		t.Errorf("claude: %+v %+v", c, c.FiveHour)
	}

	dir := t.TempDir()
	day := filepath.Join(dir, "2026", "12", "08")
	writeFiles(t, day, map[string]string{"rollout-2026-12-08T10-00-00-x.jsonl": `{"timestamp":"2026-12-08T10:00:00Z","type":"event_msg","payload":{"type":"token_count","rate_limits":{"primary":{"used_percent":20.0,"window_minutes":300,"resets_at":1796734961},"secondary":{"used_percent":5.0,"window_minutes":10080,"resets_at":1797282962}}}}
{"timestamp":"2026-12-08T10:05:00Z","type":"event_msg","payload":{"type":"token_count","rate_limits":{"primary":{"used_percent":26.0,"window_minutes":300,"resets_at":1796734961},"secondary":{"used_percent":5.0,"window_minutes":10080,"resets_at":1797282962}}}}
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
	observeClaudeLine([]byte(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","unifiedWindows":{"five_hour":{"utilization":0.3,"resetsAt":4102444800},"seven_day":{"utilization":0.92,"resetsAt":4102444800}}}}`))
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
	for _, c := range []struct{ line, want string }{
		{`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","overageStatus":"allowed","overageResetsAt":1798761600,"isUsingOverage":true,"unifiedWindows":{"five_hour":{"utilization":1,"resetsAt":1796742600}}}}`, "on, in use now · monthly limit resets "},
		{`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","overageStatus":"rejected","overageDisabledReason":"org_level_disabled","unifiedWindows":{"five_hour":{"utilization":1,"resetsAt":1796742600}}}}`, "off: org level disabled"},
		{`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","unifiedWindows":{"five_hour":{"utilization":0.2,"resetsAt":1796742600}}}}`, ""},
	} {
		observeClaudeLine([]byte(c.line))
		if got := claudeUsage().Extra(); !strings.HasPrefix(got, c.want) || (c.want == "" && got != "") {
			t.Errorf("%s: %q", c.line, got)
		}
	}
}
