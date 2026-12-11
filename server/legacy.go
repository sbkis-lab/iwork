package main

import (
	"regexp"
	"strings"
	"time"
)

// Parsers for the files a project kept before the server: LOG.md, TODO.md,
// history.tsv and agents.tsv. Used only by the import.

var (
	legacyLogRe  = regexp.MustCompile(`^- (\d{4}-\d{2}-\d{2}(?: \d{2}:\d{2})?)  (\S+)  ([A-Za-z][A-Za-z0-9_-]*): (.*)$`)
	legacyTodoRe = regexp.MustCompile(`^- \[(.)\] \((t[0-9a-f]+)\) (.*)$`)
	legacyTailRe = regexp.MustCompile(`^(.*) — from (\S+), (\d{4}-\d{2}-\d{2}(?: \d{2}:\d{2})?)$`)
)

type legacyLog struct {
	At, Task, Kind, Text string
}

type legacyTodo struct {
	Status, Handle, Text, Task, At string
}

// legacyStamp reads a stamp written by `date` on the machine that wrote it, so
// local time is the only reading available.
func legacyStamp(stamp string) string {
	for _, layout := range []string{"2006-01-02 15:04", "2006-01-02", "2006-01-02T15:04:05-0700"} {
		var t time.Time
		var err error
		if strings.Contains(layout, "T") {
			t, err = time.Parse(layout, stamp)
		} else {
			t, err = time.ParseInLocation(layout, stamp, time.Local)
		}
		if err == nil {
			return t.UTC().Format(time.RFC3339)
		}
	}
	return ""
}

func legacyTaskName(name string) string {
	if name == "unknown" {
		return ""
	}
	return name
}

func parseLegacyLog(line string) (legacyLog, bool) {
	m := legacyLogRe.FindStringSubmatch(line)
	if m == nil {
		return legacyLog{}, false
	}
	at := legacyStamp(m[1])
	return legacyLog{At: at, Task: legacyTaskName(m[2]), Kind: strings.ToLower(m[3]), Text: m[4]}, at != "" && strings.TrimSpace(m[4]) != ""
}

func parseLegacyTodo(line string) (legacyTodo, bool) {
	m := legacyTodoRe.FindStringSubmatch(line)
	if m == nil {
		return legacyTodo{}, false
	}
	d := legacyTodo{Handle: m[2], Text: m[3]}
	switch m[1] {
	case " ":
		d.Status = "open"
	case "x", "X":
		d.Status = "done"
	case "-":
		d.Status = "dropped"
	default:
		return d, false
	}
	if tail := legacyTailRe.FindStringSubmatch(m[3]); tail != nil {
		d.Text, d.Task, d.At = tail[1], legacyTaskName(tail[2]), legacyStamp(tail[3])
	}
	return d, strings.TrimSpace(d.Text) != ""
}

// entryLines are the lines of a LOG.md or TODO.md after its header.
func entryLines(text string) []string {
	var out []string
	started := false
	for _, l := range splitLines(text) {
		if strings.HasPrefix(l, "- ") {
			started = true
		}
		if started {
			out = append(out, l)
		}
	}
	return out
}

func tsvRows(text string) []string {
	var out []string
	for _, l := range splitLines(text) {
		if strings.HasPrefix(l, "#") || strings.TrimSpace(l) == "" {
			continue
		}
		out = append(out, l)
	}
	return out
}

func splitLines(text string) []string {
	text = strings.TrimSuffix(text, "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func splitTSV(line string, n int) []string {
	f := strings.Split(line, "\t")
	for len(f) < n {
		f = append(f, "")
	}
	return f
}

// completeLines drops a last line with no newline yet: it may still be
// being written, and the next import takes it whole.
func completeLines(text string) string {
	if i := strings.LastIndexByte(text, '\n'); i >= 0 {
		return text[:i+1]
	}
	return ""
}
