package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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

// AgentUsage is what is known of one account's limits, and when it was seen.
type AgentUsage struct {
	Agent        string
	Account      string
	Email        string
	Org          string
	Plan         string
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
	// LoggedIn: this machine's CLI is logged in to it; Elsewhere names the
	// other machines that are.
	LoggedIn  bool
	Elsewhere string
}

// limitsSeen is this machine's view: what each CLI is logged in to, what it
// was before the server started, and every account's newest limits, with the
// ones not yet saved.
var limitsSeen = struct {
	sync.Mutex
	logins  map[string]agentLogin
	before  map[string]agentLogin
	last    map[string]string    // the last account each CLI was logged in to
	checked map[string]time.Time // the last time each CLI said who it was
	usage   map[string]*AgentUsage
	dirty   map[string]bool
}{logins: map[string]agentLogin{}, before: map[string]agentLogin{}, last: map[string]string{}, checked: map[string]time.Time{}, usage: map[string]*AgentUsage{}, dirty: map[string]bool{}}

func usageKey(agent, account string) string { return agent + "\x00" + account }

// seeLimits records an account's limits; an empty account is whatever the CLI
// is logged in to now.
func seeLimits(agent, account string, u AgentUsage) {
	limitsSeen.Lock()
	defer limitsSeen.Unlock()
	seeLimitsLocked(agent, account, u)
}

func seeLimitsLocked(agent, account string, u AgentUsage) {
	if account == "" {
		account = limitsSeen.logins[agent].Account
	}
	if account == "" {
		return
	}
	k := usageKey(agent, account)
	old := limitsSeen.usage[k]
	u.Agent, u.Account = agent, account
	if old != nil {
		u.Email, u.Org, u.Plan = old.Email, old.Org, old.Plan
	}
	if l := limitsSeen.logins[agent]; l.Account == account && u.Email == "" {
		u.Email, u.Org, u.Plan = l.Email, l.Org, l.Plan
	}
	limitsSeen.usage[k] = &u
	limitsSeen.dirty[k] = true
}

// observeClaudeLine takes a rate_limit_event from a line of Claude Code's
// stream-json output, from a run that started at started; any other line is
// ignored. The limits are the account logged in now, unless the login changed
// after the run started: then whose they are cannot be told.
func observeClaudeLine(started time.Time, line []byte) {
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
		return &Window{Used: w.Utilization * 100, Resets: unixTime(w.ResetsAt), Minutes: minutes}
	}
	limitsSeen.Lock()
	defer limitsSeen.Unlock()
	l, ok := limitsSeen.logins["claude"]
	if !ok || l.Account == "" || l.Since.After(started) {
		return
	}
	u := AgentUsage{}
	if old := limitsSeen.usage[usageKey("claude", l.Account)]; old != nil {
		u = *old
	}
	if w := win("five_hour", 300); w != nil {
		u.FiveHour = w
	}
	if w := win("seven_day", 7*24*60); w != nil {
		u.Week = w
	}
	u.Status, u.OverageInUse, u.Seen = e.Info.Status, e.Info.IsUsingOverage, time.Now()
	u.Overage, u.OverageOffWhy, u.OverageResets = e.Info.Overage, e.Info.OverageOffWhy, unixTime(e.Info.OverageResets)
	seeLimitsLocked("claude", l.Account, u)
}

// unixTime is a time given in seconds, none for none.
func unixTime(sec int64) time.Time {
	if sec <= 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0)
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
	case w.used() >= 100:
		return "out"
	case w.used() >= 80:
		return "near"
	}
	return "fine"
}

// Limits are the accounts whose limits iwork has seen, and the ones logged in
// now: Claude before Codex, logged in first, then the most recently seen.
func (s *Server) Limits() []AgentUsage {
	stored, _ := s.store.AgentAccounts(context.Background())
	logins, _ := s.store.AgentLogins(context.Background())
	limitsSeen.Lock()
	here := map[string]bool{}
	for _, l := range limitsSeen.logins {
		here[usageKey(l.Agent, l.Account)] = true
	}
	byKey := map[string]AgentUsage{}
	for _, u := range stored {
		byKey[usageKey(u.Agent, u.Account)] = u
	}
	for k, u := range limitsSeen.usage {
		old, ok := byKey[k]
		if ok && old.Seen.After(u.Seen) {
			// Another machine saw this account since.
			continue
		}
		v := *u
		if ok {
			v.Email, v.Org, v.Plan = cmp.Or(v.Email, old.Email), cmp.Or(v.Org, old.Org), cmp.Or(v.Plan, old.Plan)
		}
		byKey[k] = v
	}
	limitsSeen.Unlock()
	var out []AgentUsage
	for k, u := range byKey {
		u.LoggedIn = here[k]
		var on []string
		for _, l := range logins {
			// A machine that stopped saying so is not counted.
			if l.ServerID != s.store.Self && usageKey(l.Agent, l.Account) == k && time.Since(l.Checked) < 10*time.Minute {
				on = append(on, cmp.Or(l.ServerName, l.ServerID))
			}
		}
		u.Elsewhere = strings.Join(on, ", ")
		if u.LoggedIn || u.FiveHour != nil || u.Week != nil {
			out = append(out, u)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		switch {
		case a.Agent != b.Agent:
			return a.Agent == "claude"
		case a.LoggedIn != b.LoggedIn:
			return a.LoggedIn
		case !a.Seen.Equal(b.Seen):
			return a.Seen.After(b.Seen)
		}
		return a.Account < b.Account
	})
	return out
}

// LimitChips are the top bar's: one account for each CLI, the one logged in,
// or the one seen last when iwork cannot tell.
func (s *Server) LimitChips() []AgentUsage {
	var out []AgentUsage
	for _, u := range s.Limits() {
		if len(out) == 0 || out[len(out)-1].Agent != u.Agent {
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
	return fmt.Sprintf("%.0f%%", w.used())
}

// used is the share used now: none once the window has started again, which
// an account not logged in, or not used since, has not been told.
func (w *Window) used() float64 {
	if !w.Resets.IsZero() && time.Now().After(w.Resets) {
		return 0
	}
	return w.Used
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
		return "since " + w.Resets.Local().Format("15:04")
	case d < time.Hour:
		return fmt.Sprintf("in %dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("in %dh %dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return "in " + fmt.Sprint(int(d.Hours()/24)) + " days"
}

// Width is the bar's share, capped at 100.
func (w *Window) Width() float64 { return min(max(w.used(), 0), 100) }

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
	// Refused until a window starts again, not after.
	if u.Status == "rejected" && (u.FiveHour == nil && u.Week == nil || l == "out") {
		l = "out"
	}
	return l
}

// SeenAt is when it was read, for the page's "ago".
func (u AgentUsage) SeenAt() string { return u.Seen.UTC().Format(time.RFC3339) }

// Stale is a reading more than six hours old: a guide, not the state.
func (u AgentUsage) Stale() bool { return time.Since(u.Seen) > 6*time.Hour }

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

// Who is the account in words: its email, organisation and plan.
func (u AgentUsage) Who() string {
	var parts []string
	for _, p := range []string{cmp.Or(u.Email, u.Account), u.Org, u.Plan} {
		if p != "" && !slices.Contains(parts, p) {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, " · ")
}

// Login is the account's email, or what else names it.
func (u AgentUsage) Login() string { return cmp.Or(u.Email, u.Account) }

// Key is the account as accountAgents counts it.
func (u AgentUsage) Key() string { return usageKey(u.Agent, u.Account) }

// Where is the organisation and plan the account belongs to.
func (u AgentUsage) Where() string {
	var parts []string
	for _, p := range []string{u.Org, u.Plan} {
		if p != "" && !slices.Contains(parts, p) {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, " · ")
}

// AtLimit is whether its last word was a refusal that still holds.
func (u AgentUsage) AtLimit() bool { return u.Status == "rejected" && u.Level() == "out" }

// Tip is the chip's title: the account, both windows with their resets, and
// when seen.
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
	name := u.Name()
	if w := u.Who(); w != "" {
		name += " (" + w + ")"
	}
	return name + ": " + strings.Join(parts, "; ") + ". Seen " + u.Seen.Format("15:04") + "."
}
