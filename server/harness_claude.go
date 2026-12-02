package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

type claudeHarness struct {
	dir     string
	windows ContextWindows
}

func (h claudeHarness) Tail(path string) ([]TranscriptItem, error) {
	real, ok := insideDir(h.dir, path)
	if !ok {
		return nil, ErrNotFound
	}
	return tailItems(real, conversationLine, parseTranscriptLine)
}

func (h claudeHarness) Page(path string, before int64, n int) ([]TranscriptItem, int64, error) {
	real, ok := insideDir(h.dir, path)
	if !ok {
		return nil, 0, ErrNotFound
	}
	return pageItems(real, before, n, conversationLine, parseTranscriptLine)
}

func (h claudeHarness) Info(path string, subagents bool) SessionInfo {
	real, ok := insideDir(h.dir, path)
	if !ok {
		return SessionInfo{}
	}
	f, err := mainFacts(real)
	if err != nil {
		return SessionInfo{}
	}
	info := SessionInfo{
		Product: "Claude Code", Model: modelName(f.Model), Effort: f.Effort, Version: f.Version,
		Permission: f.Permission, ContextTokens: f.Context,
		ContextWindow: h.windows.Claude(f.Model, f.Requested, f.Context),
	}
	if subagents {
		info.Subagents = h.subagents(real, f.Notices, time.Now())
	}
	return info
}

// sessionFacts is what a transcript says about the session's current state,
// the latest of each thing in it. Notices are the completions of background
// agents, which the parent transcript records.
type sessionFacts struct {
	Model, Requested, Effort, Version, Permission string
	Context                                       int
	Window                                        int // codex says its own
	Started, Last                                 time.Time
	Notices                                       map[string]notice
}

type notice struct {
	Status string
	At     time.Time
}

var noticeRe = regexp.MustCompile(`(?s)<task-notification>(?:\\n|\s)*<task-id>([^<]+)</task-id>.{0,900}?<status>([A-Za-z_-]+)</status>`)

type factLine struct {
	Type           string          `json:"type"`
	Timestamp      string          `json:"timestamp"`
	IsSidechain    bool            `json:"isSidechain"`
	Effort         string          `json:"effort"`
	PerTurnEffort  string          `json:"perTurnEffort"`
	Version        string          `json:"version"`
	PermissionMode string          `json:"permissionMode"`
	RequestedModel string          `json:"requestedModel"`
	Message        json.RawMessage `json:"message"`
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

// factsLine skips the lines that hold none of it: request copies and the like.
func factsLine(prefix []byte, n int64) bool {
	if n > maxLineBytes {
		return false
	}
	if t, ok := lineType(prefix); ok {
		return t == "user" || t == "assistant" || t == "permission-mode" || t == "queue-operation"
	}
	return true
}

func cloneNotices(m map[string]notice) map[string]notice {
	out := make(map[string]notice, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	return out
}

// apply folds one more line, newer than any before it, into the facts. A
// subagent's own lines are all sidechain ones, which are the main session's
// own business to skip.
func (s *sessionFacts) apply(line []byte, sidechain bool) {
	if bytes.Contains(line, []byte("<task-notification>")) {
		at := time.Time{}
		var l factLine
		if json.Unmarshal(line, &l) == nil {
			at = parseTime(l.Timestamp)
		}
		for _, m := range noticeRe.FindAllSubmatch(line, -1) {
			s.Notices[string(m[1])] = notice{string(m[2]), at}
		}
	}
	var l factLine
	if json.Unmarshal(line, &l) != nil {
		return
	}
	if t := parseTime(l.Timestamp); t.After(s.Last) {
		s.Last = t
	}
	if l.Type == "permission-mode" && l.PermissionMode != "" {
		s.Permission = l.PermissionMode
	}
	if l.Version != "" {
		s.Version = l.Version
	}
	if e := l.PerTurnEffort; e != "" {
		s.Effort = e
	} else if l.Effort != "" {
		s.Effort = l.Effort
	}
	if l.Type != "assistant" || (l.IsSidechain && !sidechain) {
		return
	}
	var raw struct {
		Model string `json:"model"`
		Usage struct {
			In      int `json:"input_tokens"`
			Created int `json:"cache_creation_input_tokens"`
			Read    int `json:"cache_read_input_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(l.Message, &raw) != nil || raw.Model == "" || raw.Model == "<synthetic>" {
		return
	}
	if used := raw.Usage.In + raw.Usage.Created + raw.Usage.Read; used > 0 {
		s.Model, s.Context, s.Requested = raw.Model, used, l.RequestedModel
	}
}

func (s sessionFacts) extend(data []byte, sidechain bool) sessionFacts {
	s.Notices = cloneNotices(s.Notices)
	eachLine(data, factsLine, func(line []byte) { s.apply(line, sidechain) })
	return s
}

var usageMark = []byte(`"cache_read_input_tokens"`)

// rebuildFacts reads back from the end until it has seen an assistant
// message and a fair stretch of what came before, which is where the
// notices of agents that finished a little while ago are.
func rebuildFacts(f *os.File, size int64, sidechain bool) (sessionFacts, error) {
	var lines [][]byte
	seen := false
	_, err := scanBack(f, size, scanBudget, factsLine, func(start int64, line []byte) bool {
		lines = append(lines, append([]byte(nil), line...))
		seen = seen || bytes.Contains(line, usageMark)
		return !(seen && size-start >= 1<<20)
	})
	s := sessionFacts{Notices: map[string]notice{}}
	for i := len(lines) - 1; i >= 0; i-- {
		s.apply(lines[i], sidechain)
	}
	return s, err
}

var mainFactsCache tailCache[sessionFacts]

func mainFacts(path string) (sessionFacts, error) {
	return mainFactsCache.get(path,
		func(f *os.File, size int64) (sessionFacts, error) { return rebuildFacts(f, size, false) },
		func(s sessionFacts, data []byte) sessionFacts { return s.extend(data, false) })
}

var subFactsCache tailCache[sessionFacts]

func subFacts(path string) (sessionFacts, error) {
	return subFactsCache.get(path, func(f *os.File, size int64) (sessionFacts, error) {
		s, err := rebuildFacts(f, size, true)
		s.Started = firstTimestamp(f)
		return s, err
	}, func(s sessionFacts, data []byte) sessionFacts { return s.extend(data, true) })
}

// firstTimestamp is when the file's first line was written; that line holds
// the agent's whole prompt, so it can be long.
func firstTimestamp(f *os.File) time.Time {
	buf := make([]byte, 1<<20)
	n, _ := f.ReadAt(buf, 0)
	buf = buf[:n]
	i := bytes.IndexByte(buf, '\n')
	if i < 0 {
		return time.Time{}
	}
	var l factLine
	if json.Unmarshal(buf[:i], &l) != nil {
		return time.Time{}
	}
	return parseTime(l.Timestamp)
}

const (
	subagentRecent = 15 * time.Minute
	subagentLive   = 10 * time.Minute
)

var subagentFileRe = regexp.MustCompile(`^agent-([A-Za-z0-9_-]+)\.jsonl$`)

type subagentMeta struct {
	Type        string `json:"agentType"`
	Description string `json:"description"`
	Model       string `json:"model"`
	Effort      string `json:"effort"`
	Finished    bool   `json:"finished"`
}

func readSubagentMeta(path string) subagentMeta {
	var m subagentMeta
	if st, err := os.Lstat(path); err != nil || !st.Mode().IsRegular() {
		return m
	}
	f, err := os.Open(path)
	if err != nil {
		return m
	}
	defer f.Close()
	b, _ := io.ReadAll(io.LimitReader(f, 64<<10))
	_ = json.Unmarshal(b, &m)
	return m
}

// subagents lists the session's subagents that were active in the last
// quarter of an hour, running ones first. They live beside the transcript, in
// <transcript>/subagents; that directory and every file in it must resolve to
// somewhere under the harness's directory, as the transcript itself must.
func (h claudeHarness) subagents(transcript string, notices map[string]notice, now time.Time) []Subagent {
	dir, ok := insideDir(h.dir, strings.TrimSuffix(transcript, ".jsonl")+"/subagents")
	if !ok {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []Subagent
	for _, e := range entries {
		m := subagentFileRe.FindStringSubmatch(e.Name())
		if m == nil || !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil || now.Sub(info.ModTime()) > subagentRecent {
			continue
		}
		facts, err := subFacts(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		meta := readSubagentMeta(filepath.Join(dir, "agent-"+m[1]+".meta.json"))
		out = append(out, classifySubagent(m[1], meta, facts, info.ModTime(), notices, now))
	}
	sort.SliceStable(out, func(i, j int) bool {
		if (out[i].State == "running") != (out[j].State == "running") {
			return out[i].State == "running"
		}
		return out[i].Started.After(out[j].Started)
	})
	return out
}

// classifySubagent decides whether an agent is running. A background agent's
// completion is a notice in its parent's transcript; one that wrote again
// after its notice was resumed. Without a notice, an agent that wrote in the
// last ten minutes is running and one that did not is stale: it may have
// finished, or be waiting on something long.
func classifySubagent(id string, meta subagentMeta, f sessionFacts, mod time.Time, notices map[string]notice, now time.Time) Subagent {
	last := f.Last
	if last.IsZero() {
		last = mod
	}
	started := f.Started
	if started.IsZero() {
		started = last
	}
	a := Subagent{ID: id, Description: meta.Description, Type: meta.Type, Model: meta.Model, Effort: meta.Effort,
		Started: started, ContextTokens: f.Context}
	if a.Model == "" {
		a.Model = modelName(f.Model)
	}
	if a.Description == "" {
		a.Description = "agent " + id
	}
	n, noticed := notices[id]
	resumed := noticed && !n.At.IsZero() && mod.After(n.At.Add(5*time.Second))
	switch {
	case noticed && !resumed:
		a.State = "done"
		if n.Status != "completed" {
			a.State = "failed"
		}
	case meta.Finished && !resumed:
		a.State = "done"
	case now.Sub(mod) <= subagentLive:
		a.State = "running"
	default:
		a.State = "stale"
	}
	if a.State == "running" {
		a.Elapsed = now.Sub(started)
	} else {
		a.Elapsed = last.Sub(started)
	}
	return a
}
