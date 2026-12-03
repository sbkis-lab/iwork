package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Harness reads the session files of one agent program (Claude Code, Codex)
// and returns them in the shape the panel shows, whatever they look like on
// disk. A reader only opens files under its own directory, addressed by the
// path recorded for the session, and returns nothing for anything else. A new
// program needs a Harness, a case in Server.harness, and a directory setting.
type Harness interface {
	// Tail is the newest items of the conversation, kept current cheaply.
	Tail(path string) ([]TranscriptItem, error)
	// Page is about n items ending before byte offset before (0 for the end of
	// the file), and the offset to pass for the page before it (0 for none).
	Page(path string, before int64, n int) ([]TranscriptItem, int64, error)
	// Info is what the session is running on; subagents costs a directory read.
	Info(path string, subagents bool) SessionInfo
	// Turn is how the session's latest turn ended: who spoke last and the
	// agent's final message.
	Turn(path string) TurnFacts
}

func (s *Server) harness(agent string) Harness {
	w := parseContextWindows(s.config.ContextWindows)
	if agent == "codex" {
		return codexHarness{dir: s.config.CodexDir, windows: w}
	}
	return claudeHarness{dir: s.config.ClaudeDir, windows: w}
}

type SessionInfo struct {
	Product       string // "Claude Code", "Codex"
	Model         string // as shown
	Effort        string
	Version       string
	Permission    string
	ContextTokens int
	// ContextWindow is 0 when it is not known; no percentage is shown then.
	ContextWindow int
	Subagents     []Subagent
}

func (i SessionInfo) Context() string {
	if i.ContextTokens <= 0 {
		return ""
	}
	if i.ContextWindow > 0 {
		return fmt.Sprintf("%s / %s ctx (%d%%)", tokenLabel(i.ContextTokens), tokenLabel(i.ContextWindow), min(100, i.ContextTokens*100/i.ContextWindow))
	}
	return tokenLabel(i.ContextTokens) + " ctx"
}

// Line is the compact "Opus 5.5 · high · 610k / 1M ctx (61%)".
func (i SessionInfo) Line() string {
	return strings.Join(nonEmpty(i.Model, i.Effort, i.Context()), " · ")
}

// Short is the model and effort alone, for rows that have no room for more.
func (i SessionInfo) Short() string {
	return strings.Join(nonEmpty(i.Model, i.Effort), " · ")
}

func nonEmpty(ss ...string) []string {
	var out []string
	for _, s := range ss {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func (i SessionInfo) Running() int {
	n := 0
	for _, a := range i.Subagents {
		if a.State == "running" {
			n++
		}
	}
	return n
}

func tokenLabel(n int) string {
	switch {
	case n >= 1_000_000:
		return strings.TrimSuffix(strconv.FormatFloat(float64(n)/1e6, 'f', 1, 64), ".0") + "M"
	case n >= 100_000 || n%1000 == 0 && n > 0:
		return strconv.Itoa((n+500)/1000) + "k"
	case n >= 1000:
		return strconv.FormatFloat(float64(n)/1000, 'f', 1, 64) + "k"
	}
	return strconv.Itoa(n)
}

var claudeModelRe = regexp.MustCompile(`^claude-(opus|sonnet|haiku|fable)-(\d+)(?:-(\d{1,2}))?(?:-\d{8})?(?:\[\w+\])?$`)

// modelName turns "claude-opus-5-5" into "Opus 5.5"; ids it does not know
// are shown as they are.
func modelName(id string) string {
	m := claudeModelRe.FindStringSubmatch(id)
	if m == nil {
		return id
	}
	name := strings.ToUpper(m[1][:1]) + m[1][1:] + " " + m[2]
	if m[3] != "" {
		name += "." + m[3]
	}
	return name
}

type Subagent struct {
	ID            string
	Description   string
	Type          string
	Model         string // as the agent was started with, "opus"
	Effort        string
	State         string // running, done, failed, stale
	Started       time.Time
	Elapsed       time.Duration
	ContextTokens int
}

func (a Subagent) Label() string {
	switch {
	case a.Model != "" && a.Effort != "":
		return a.Model + "/" + a.Effort
	case a.Model != "":
		return a.Model
	}
	return a.Effort
}

func (a Subagent) StateLabel() string {
	switch a.State {
	case "running":
		return "running " + elapsedLabel(a.Elapsed)
	case "done":
		return "done in " + elapsedLabel(a.Elapsed)
	case "failed":
		return "failed after " + elapsedLabel(a.Elapsed)
	}
	return "stale"
}

func (a Subagent) Tip() string {
	tip := a.Description
	if a.Type != "" {
		tip += " (" + a.Type + ")"
	}
	tip += ", " + a.StateLabel()
	if a.ContextTokens > 0 {
		tip += ", " + tokenLabel(a.ContextTokens) + " ctx"
	}
	return tip
}

func elapsedLabel(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(max(d, 0).Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
}

// Context windows are not in the session files for Claude Code, so they come
// from a table of what the models have, which IWORK_CONTEXT_WINDOWS
// ("model=tokens,model=tokens") can override. A model id matches a key
// exactly or by its longest prefix.
type ContextWindows map[string]int

const (
	defaultClaudeWindow = 200_000
	largeClaudeWindow   = 1_000_000
)

func parseContextWindows(spec string) ContextWindows {
	w := ContextWindows{}
	for _, pair := range strings.Split(spec, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(pair), "=")
		v = strings.ToLower(strings.TrimSpace(v))
		mult := 1
		switch {
		case strings.HasSuffix(v, "k"):
			mult, v = 1000, strings.TrimSuffix(v, "k")
		case strings.HasSuffix(v, "m"):
			mult, v = 1_000_000, strings.TrimSuffix(v, "m")
		}
		n, err := strconv.Atoi(v)
		if k = strings.TrimSpace(k); ok && k != "" && err == nil && n > 0 {
			w[k] = n * mult
		}
	}
	return w
}

func (w ContextWindows) override(model string) int {
	best, n := -1, 0
	for k, v := range w {
		if strings.HasPrefix(model, k) && len(k) > best {
			best, n = len(k), v
		}
	}
	return n
}

// Claude is the window of a Claude model whose session has used used tokens
// of it. requested is the model id the session asked for, which carries the
// "[1m]" of the million-token variants. A session that has used more than the
// window it was given must have a bigger one, so the next known size is taken.
func (w ContextWindows) Claude(model, requested string, used int) int {
	n := w.override(model)
	if n == 0 {
		n = w.override(requested)
	}
	if n == 0 {
		switch {
		case strings.Contains(model, "[1m]") || strings.Contains(requested, "[1m]"):
			n = largeClaudeWindow
		case strings.HasPrefix(model, "claude-") || strings.HasPrefix(requested, "claude-"):
			n = defaultClaudeWindow
		}
	}
	if n > 0 && used > n {
		for _, k := range []int{defaultClaudeWindow, largeClaudeWindow} {
			if k > n {
				n = k
				break
			}
		}
	}
	return n
}
