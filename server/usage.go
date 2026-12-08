package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Usage limits are read where they show up for free: Claude Code reports them
// in the event stream of every headless run iwork makes (classification,
// triage, the assistant, reviews, agents it runs itself), and Codex writes
// them into its session files. Nothing is asked of either just to know.

// Window is one rate-limit window of an account.
type Window struct {
	Used    float64 // 0 to 100
	Resets  time.Time
	Minutes int
}

// AgentUsage is what is known of one agent CLI's limits, and when it was seen.
type AgentUsage struct {
	Agent        string
	FiveHour     *Window
	Week         *Window
	Status       string // Claude: allowed, allowed_warning, rejected
	OverageInUse bool
	// Extra usage as Claude reports it: allowed, allowed_warning or rejected;
	// why it is off; when its monthly limit starts again.
	Overage       string
	OverageOffWhy string
	OverageResets time.Time
	Seen          time.Time
}

var usageSeen = struct {
	sync.Mutex
	claude AgentUsage
}{claude: AgentUsage{Agent: "claude"}}

// observeClaudeLine takes a rate_limit_event from a line of Claude Code's
// stream-json output; any other line is ignored.
func observeClaudeLine(line []byte) {
	if !bytes.Contains(line, []byte(`"rate_limit_event"`)) {
		return
	}
	var e struct {
		Type string `json:"type"`
		Info struct {
			Status         string `json:"status"`
			IsUsingOverage bool   `json:"isUsingOverage"`
			Overage        string `json:"overageStatus"`
			OverageOffWhy  string `json:"overageDisabledReason"`
			OverageResets  int64  `json:"overageResetsAt"`
			Windows        map[string]struct {
				Utilization float64 `json:"utilization"`
				ResetsAt    int64   `json:"resetsAt"`
			} `json:"unifiedWindows"`
		} `json:"rate_limit_info"`
	}
	if json.Unmarshal(line, &e) != nil || e.Type != "rate_limit_event" {
		return
	}
	win := func(key string, minutes int) *Window {
		w, ok := e.Info.Windows[key]
		if !ok {
			return nil
		}
		return &Window{Used: w.Utilization * 100, Resets: time.Unix(w.ResetsAt, 0), Minutes: minutes}
	}
	usageSeen.Lock()
	defer usageSeen.Unlock()
	u := &usageSeen.claude
	if w := win("five_hour", 300); w != nil {
		u.FiveHour = w
	}
	if w := win("seven_day", 7*24*60); w != nil {
		u.Week = w
	}
	u.Status, u.OverageInUse, u.Seen = e.Info.Status, e.Info.IsUsingOverage, time.Now()
	u.Overage, u.OverageOffWhy, u.OverageResets = e.Info.Overage, e.Info.OverageOffWhy, time.Time{}
	if e.Info.OverageResets > 0 {
		u.OverageResets = time.Unix(e.Info.OverageResets, 0)
	}
}

func claudeUsage() AgentUsage {
	usageSeen.Lock()
	defer usageSeen.Unlock()
	return usageSeen.claude
}

var codexUsageCache struct {
	sync.Mutex
	at time.Time
	u  AgentUsage
}

// codexUsage is the newest rate_limits Codex wrote into any of its session
// files, read at most once a minute.
func codexUsage(dir string) AgentUsage {
	codexUsageCache.Lock()
	defer codexUsageCache.Unlock()
	if time.Since(codexUsageCache.at) < time.Minute {
		return codexUsageCache.u
	}
	codexUsageCache.at = time.Now()
	codexUsageCache.u = readCodexUsage(dir)
	return codexUsageCache.u
}

func readCodexUsage(dir string) AgentUsage {
	u := AgentUsage{Agent: "codex"}
	if dir == "" {
		return u
	}
	// Session files sit in YYYY/MM/DD folders; the newest few days are enough.
	var files []string
	days, _ := filepath.Glob(filepath.Join(dir, "*", "*", "*"))
	sort.Strings(days)
	for i := len(days) - 1; i >= 0 && i >= len(days)-3; i-- {
		fs, _ := filepath.Glob(filepath.Join(days[i], "rollout-*.jsonl"))
		files = append(files, fs...)
	}
	sort.Slice(files, func(i, j int) bool { return modTime(files[i]).After(modTime(files[j])) })
	for _, f := range files[:min(len(files), 5)] {
		if w5, wk, at, ok := lastCodexLimits(f); ok {
			u.FiveHour, u.Week, u.Seen = w5, wk, at
			return u
		}
	}
	return u
}

func modTime(f string) time.Time {
	fi, err := os.Stat(f)
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}

// lastCodexLimits is the last rate_limits in a session file's final 2 MB.
func lastCodexLimits(path string) (w5, wk *Window, at time.Time, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() > 2<<20 {
		_, _ = f.Seek(fi.Size()-2<<20, 0)
	}
	type win struct {
		Used    float64 `json:"used_percent"`
		Minutes int     `json:"window_minutes"`
		Resets  int64   `json:"resets_at"`
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		if !bytes.Contains(sc.Bytes(), []byte(`"rate_limits"`)) {
			continue
		}
		var l struct {
			Timestamp string `json:"timestamp"`
			Payload   struct {
				Limits *struct {
					Primary   *win `json:"primary"`
					Secondary *win `json:"secondary"`
				} `json:"rate_limits"`
			} `json:"payload"`
		}
		if json.Unmarshal(sc.Bytes(), &l) != nil || l.Payload.Limits == nil {
			continue
		}
		conv := func(w *win) *Window {
			if w == nil {
				return nil
			}
			return &Window{Used: w.Used, Minutes: w.Minutes, Resets: time.Unix(w.Resets, 0)}
		}
		w5, wk, ok = conv(l.Payload.Limits.Primary), conv(l.Payload.Limits.Secondary), true
		at, _ = time.Parse(time.RFC3339, l.Timestamp)
		if at.IsZero() {
			at = modTime(path)
		}
	}
	return
}

// usageLevel is how a share of a window reads: fine, near (80% or more), or
// out (100%).
func usageLevel(w *Window) string {
	switch {
	case w == nil:
		return ""
	case w.Used >= 100:
		return "out"
	case w.Used >= 80:
		return "near"
	}
	return "fine"
}

// Limits are the agents whose limits iwork has seen, for the page.
func (s *Server) Limits() []AgentUsage {
	var out []AgentUsage
	for _, u := range []AgentUsage{claudeUsage(), codexUsage(s.config.CodexDir)} {
		if u.FiveHour != nil || u.Week != nil {
			out = append(out, u)
		}
	}
	return out
}

// Label is a window's share for a chip: "26%".
func (w *Window) Label() string {
	if w == nil {
		return "?"
	}
	return fmt.Sprintf("%.0f%%", w.Used)
}

func (w *Window) Level() string { return usageLevel(w) }

// Resets is when the window starts again, in words: "in 3h 12m".
func (w *Window) ResetsIn() string {
	if w == nil || w.Resets.IsZero() {
		return ""
	}
	d := time.Until(w.Resets).Round(time.Minute)
	switch {
	case d <= 0:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("in %dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("in %dh %dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return "in " + fmt.Sprint(int(d.Hours()/24)) + " days"
}

// Width is the bar's share, capped at 100.
func (w *Window) Width() float64 { return min(max(w.Used, 0), 100) }

func (u AgentUsage) Name() string {
	if u.Agent == "codex" {
		return "Codex"
	}
	return "Claude"
}

// Level is the worse of its two windows.
func (u AgentUsage) Level() string {
	order := map[string]int{"": 0, "fine": 1, "near": 2, "out": 3}
	l := usageLevel(u.FiveHour)
	if w := usageLevel(u.Week); order[w] > order[l] {
		l = w
	}
	if u.Status == "rejected" {
		l = "out"
	}
	return l
}

// SeenAt is when it was read, for the page's "ago".
func (u AgentUsage) SeenAt() string { return u.Seen.UTC().Format(time.RFC3339) }

// Stale is a reading more than six hours old: a guide, not the state.
func (u AgentUsage) Stale() bool { return time.Since(u.Seen) > 6*time.Hour }

// Tip is the chip's title: both windows with their resets, and when seen.
// Extra is extra usage in words, or nothing when Claude has not said.
func (u AgentUsage) Extra() string {
	var s string
	switch u.Overage {
	case "":
		return ""
	case "rejected":
		s = "off"
		if u.OverageOffWhy != "" {
			s += ": " + strings.ReplaceAll(u.OverageOffWhy, "_", " ")
		}
	default:
		s = "on"
		if u.OverageInUse {
			s += ", in use now"
		}
		if u.Overage == "allowed_warning" {
			s += ", near its monthly limit"
		}
	}
	if !u.OverageResets.IsZero() {
		s += " · monthly limit resets " + u.OverageResets.Local().Format("Jan 2")
	}
	return s
}

func (u AgentUsage) Tip() string {
	var parts []string
	if w := u.FiveHour; w != nil {
		parts = append(parts, fmt.Sprintf("%s of the 5-hour limit used, resets %s", w.Label(), w.ResetsIn()))
	}
	if w := u.Week; w != nil {
		parts = append(parts, fmt.Sprintf("%s of the week, resets %s", w.Label(), w.ResetsIn()))
	}
	if u.OverageInUse {
		parts = append(parts, "using extra usage")
	}
	return u.Name() + ": " + strings.Join(parts, "; ") + ". Seen " + u.Seen.Format("15:04") + "."
}
