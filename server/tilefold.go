package main

import (
	"regexp"
	"strconv"
	"strings"
)

// tilePart is a message, or a run of tool calls and their results folded into
// one line that opens on a click, as Claude Code folds them in a terminal.
type tilePart struct {
	Item  *TranscriptItem
	Calls []TranscriptItem
	Key   string
	Open  bool
	Last  bool
}

func foldCalls(items []TranscriptItem) []tilePart { return foldTile(items, false) }
func openCalls(items []TranscriptItem) []tilePart { return foldTile(items, true) }

func foldTile(items []TranscriptItem, open bool) []tilePart {
	var out []tilePart
	for i := range items {
		it := items[i]
		if it.Kind != "tool" && it.Kind != "result" {
			out = append(out, tilePart{Item: &items[i]})
			continue
		}
		if n := len(out); n == 0 || out[n-1].Item != nil {
			out = append(out, tilePart{Key: it.At + "|" + oneLine(it.Text, 40), Open: open})
		}
		out[len(out)-1].Calls = append(out[len(out)-1].Calls, it)
	}
	if n := len(out); n > 0 && out[n-1].Item == nil {
		out[n-1].Last = true
	}
	return out
}

// Tally names the calls in a run: the call itself when it is alone, otherwise
// how many of each tool, in the order they were first used.
func (p tilePart) Tally() string {
	var tools []TranscriptItem
	for _, c := range p.Calls {
		if c.Kind == "tool" {
			tools = append(tools, c)
		}
	}
	switch len(tools) {
	case 0:
		return plural(len(p.Calls), "result")
	case 1:
		return tools[0].Text
	}
	count := map[string]int{}
	var order []string
	for _, t := range tools {
		name := callTool(t.Text)
		if count[name] == 0 {
			order = append(order, name)
		}
		count[name]++
	}
	parts := make([]string, len(order))
	for i, name := range order {
		parts[i] = name
		if count[name] > 1 {
			parts[i] += " ×" + strconv.Itoa(count[name])
		}
	}
	s := strconv.Itoa(len(tools)) + " calls: " + strings.Join(parts, ", ")
	if p.Last {
		s += " · last: " + tools[len(tools)-1].Text
	}
	return s
}

// callTool is the tool of a call line ("Bash: ls" is Bash); an MCP tool goes by
// its own name, not its server's.
func callTool(line string) string {
	name, _, _ := strings.Cut(line, ":")
	if strings.HasPrefix(name, "mcp__") {
		if i := strings.LastIndex(name, "__"); i >= 0 {
			name = name[i+2:]
		}
	}
	return name
}

func (p tilePart) Failed() (n int) {
	for _, c := range p.Calls {
		if c.Failure() {
			n++
		}
	}
	return n
}

func (p tilePart) Exited() (n int) {
	for _, c := range p.Calls {
		if c.Err && !c.Failure() {
			n++
		}
	}
	return n
}

var exitCodeRe = regexp.MustCompile(`^Exit code [0-9]+`)

// Failure is a call that did not run or was refused. A command that exits
// non-zero is not one: gh pr checks exits 8 while checks are pending, grep 1
// when nothing matches.
func (it TranscriptItem) Failure() bool {
	return it.Err && !exitCodeRe.MatchString(it.Text)
}

var (
	harnessBlockRe = regexp.MustCompile(`(?s)<system>.*?</system>`)
	harnessTagRe   = regexp.MustCompile(`</?(event|log|result|error)\b[^>]*>`)
	harnessOnlyRe  = regexp.MustCompile(`^(\((dispatched #[0-9]+|no pending events)\)$|\[late output from eval #[0-9]+|\[stderr\] ⚠ [0-9]+ tool call\(s\) still running)`)
)

// withoutHarness drops what Claude Code's own tool plumbing wraps a result in
// (event envelopes, delivery notes, "dispatched #N"), which says nothing about
// the work.
func withoutHarness(s string) string {
	s = harnessTagRe.ReplaceAllString(harnessBlockRe.ReplaceAllString(s, ""), "")
	s = strings.TrimSpace(s)
	if harnessOnlyRe.MatchString(s) {
		return ""
	}
	return s
}
