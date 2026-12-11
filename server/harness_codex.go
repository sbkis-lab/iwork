package main

import (
	"bytes"
	"encoding/json"
	"os"
	"regexp"
	"strings"
)

// codexHarness reads Codex's rollout files: one JSON object a line, each
// {"timestamp", "type", "payload"}, the payload naming its own kind.
type codexHarness struct {
	dir     string
	windows ContextWindows
}

func (h codexHarness) Tail(path string) ([]TranscriptItem, error) {
	real, ok := insideDir(h.dir, path)
	if !ok {
		return nil, ErrNotFound
	}
	return tailItems(real, anyLine, parseCodexLine)
}

func (h codexHarness) Page(path string, before int64, n int) ([]TranscriptItem, int64, error) {
	real, ok := insideDir(h.dir, path)
	if !ok {
		return nil, 0, ErrNotFound
	}
	return pageItems(real, before, n, anyLine, parseCodexLine)
}

func (h codexHarness) Info(path string, _ bool) SessionInfo {
	real, ok := insideDir(h.dir, path)
	if !ok {
		return SessionInfo{}
	}
	f, err := codexFactsCache.get(real, rebuildCodexFacts, func(s sessionFacts, data []byte) sessionFacts {
		eachLine(data, anyLine, func(line []byte) { s.applyCodex(line) })
		return s
	})
	if err != nil {
		return SessionInfo{}
	}
	window := f.Window
	if o := h.windows.override(f.Model); o > 0 && window == 0 {
		window = o
	}
	return SessionInfo{Product: "Codex", Model: f.Model, Effort: f.Effort, Version: f.Version,
		ContextTokens: f.Context, ContextWindow: window}
}

type codexLine struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

type codexPayload struct {
	Type      string          `json:"type"`
	Item      json.RawMessage `json:"item"`
	Message   string          `json:"message"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Input     string          `json:"input"`
	Output    json.RawMessage `json:"output"`
}

var codexExitRe = regexp.MustCompile(`exited with code (-?\d+)`)

// parseCodexLine shows what a person would read: what was said, which tools
// ran and what they printed. The response_item copies of the messages (and the
// instructions Codex injects as messages) and the reasoning are left out.
func parseCodexLine(line []byte) []TranscriptItem {
	var l codexLine
	if len(bytes.TrimSpace(line)) == 0 || json.Unmarshal(line, &l) != nil {
		return nil
	}
	var p codexPayload
	if json.Unmarshal(l.Payload, &p) != nil {
		return nil
	}
	var it TranscriptItem
	if who, text, ok := codexItemMessage(l.Type, p); ok {
		x, ok := promptItem(who, text, l.Timestamp, false)
		if !ok {
			return nil
		}
		return []TranscriptItem{x}
	}
	switch {
	case l.Type == "event_msg" && p.Type == "user_message":
		x, ok := promptItem("user", p.Message, l.Timestamp, false)
		if !ok {
			return nil
		}
		it = x
	case l.Type == "event_msg" && p.Type == "agent_message":
		x, ok := promptItem("assistant", p.Message, l.Timestamp, false)
		if !ok {
			return nil
		}
		it = x
	case l.Type == "response_item" && p.Type == "function_call":
		it = TranscriptItem{Kind: "tool", Text: toolLine(p.Name, json.RawMessage(p.Arguments)), At: l.Timestamp}
	case l.Type == "response_item" && p.Type == "custom_tool_call":
		it = TranscriptItem{Kind: "tool", Text: p.Name + ": " + oneLine(codexExecInput(p.Name, p.Input), 140), At: l.Timestamp}
	case l.Type == "response_item" && (p.Type == "function_call_output" || p.Type == "custom_tool_call_output"):
		text := codexOutput(p.Output)
		it = TranscriptItem{Kind: "result", Text: oneLine(codexResult(text), 160), At: l.Timestamp}
		if m := codexExitRe.FindStringSubmatch(text); m != nil && m[1] != "0" {
			it.Err = true
		}
	default:
		return nil
	}
	return []TranscriptItem{it}
}

var codexCmdRe = regexp.MustCompile(`cmd:\s*"((?:[^"\\]|\\.)*)"`)

// codexExecInput is what an exec call ran: Codex 0.17x wraps each command in
// a short script, of which only the commands say anything.
func codexExecInput(name, input string) string {
	if name != "exec" {
		return input
	}
	var cmds []string
	for _, m := range codexCmdRe.FindAllStringSubmatch(input, 4) {
		var s string
		if json.Unmarshal([]byte(`"`+m[1]+`"`), &s) != nil {
			s = m[1]
		}
		cmds = append(cmds, s)
	}
	if len(cmds) == 0 {
		return input
	}
	return strings.Join(cmds, " ; ")
}

// codexItemMessage is a message as Codex writes it since 0.17x: an
// item_completed event holding a UserMessage or an AgentMessage, where it
// wrote user_message and agent_message events before.
func codexItemMessage(lineType string, p codexPayload) (who, text string, ok bool) {
	if lineType != "event_msg" || p.Type != "item_completed" || len(p.Item) == 0 {
		return "", "", false
	}
	var item struct {
		Type    string `json:"type"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(p.Item, &item) != nil {
		return "", "", false
	}
	switch item.Type {
	case "UserMessage":
		who = "user"
	case "AgentMessage":
		who = "assistant"
	default:
		return "", "", false
	}
	var parts []string
	for _, c := range item.Content {
		if t := strings.TrimSpace(c.Text); t != "" {
			parts = append(parts, t)
		}
	}
	return who, strings.Join(parts, "\n\n"), len(parts) > 0
}

// codexOutput is a tool's output text: a string, or an object holding one,
// or a string holding such an object.
func codexOutput(raw json.RawMessage) string {
	var o struct {
		Output string `json:"output"`
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		_ = json.Unmarshal(raw, &o)
		return o.Output
	}
	if strings.HasPrefix(s, "{") && json.Unmarshal([]byte(s), &o) == nil && o.Output != "" {
		return o.Output
	}
	return s
}

// codexResult is what a command printed: its output goes after a header of
// chunk id, timings and exit code, which is all there is when it printed nothing.
func codexResult(s string) string {
	i := strings.Index(s, "Output:\n")
	if i < 0 || i > 400 {
		return s
	}
	if out := s[i+len("Output:\n"):]; strings.TrimSpace(out) != "" {
		return out
	}
	return strings.TrimSpace(s[:i])
}

var codexFactsCache tailCache[sessionFacts]

var codexMarks = [][]byte{[]byte(`"turn_context"`), []byte(`"task_started"`), []byte(`"token_count"`), []byte(`"session_meta"`)}

// applyCodex folds a line, newer than the ones before, into the facts: the
// model and effort of the latest turn, the window it announced, and what the
// latest request used of it.
func (s *sessionFacts) applyCodex(line []byte) {
	marked := false
	for _, m := range codexMarks {
		marked = marked || bytes.Contains(line, m)
	}
	if !marked {
		return
	}
	var l codexLine
	if json.Unmarshal(line, &l) != nil {
		return
	}
	switch l.Type {
	case "session_meta":
		var p struct {
			Version string `json:"cli_version"`
		}
		if json.Unmarshal(l.Payload, &p) == nil && p.Version != "" {
			s.Version = p.Version
		}
	case "turn_context":
		var p struct {
			Model  string `json:"model"`
			Effort string `json:"effort"`
			Mode   struct {
				Settings struct {
					Effort string `json:"reasoning_effort"`
				} `json:"settings"`
			} `json:"collaboration_mode"`
		}
		if json.Unmarshal(l.Payload, &p) != nil {
			return
		}
		if p.Model != "" {
			s.Model = p.Model
		}
		if e := p.Effort; e != "" {
			s.Effort = e
		} else if e := p.Mode.Settings.Effort; e != "" {
			s.Effort = e
		}
	case "event_msg":
		var p struct {
			Type   string `json:"type"`
			Window int    `json:"model_context_window"`
			Info   *struct {
				Last struct {
					Total int `json:"total_tokens"`
				} `json:"last_token_usage"`
				Window int `json:"model_context_window"`
			} `json:"info"`
		}
		if json.Unmarshal(l.Payload, &p) != nil {
			return
		}
		switch {
		case p.Type == "task_started" && p.Window > 0:
			s.Window = p.Window
		case p.Type == "token_count" && p.Info != nil:
			if p.Info.Last.Total > 0 {
				s.Context = p.Info.Last.Total
			}
			if p.Info.Window > 0 {
				s.Window = p.Info.Window
			}
		}
	}
}

// rebuildCodexFacts takes the version from the file's first line and the rest
// from the end, back to a turn's context and a token count.
func rebuildCodexFacts(f *os.File, size int64) (sessionFacts, error) {
	var s sessionFacts
	if head, err := readFirstLine(f, 1<<20); err == nil {
		s.applyCodex(head)
	}
	var lines [][]byte
	var ctx, tokens bool
	_, err := scanBack(f, size, scanBudget, anyLine, func(_ int64, line []byte) bool {
		if !bytes.Contains(line, codexMarks[0]) && !bytes.Contains(line, codexMarks[1]) && !bytes.Contains(line, codexMarks[2]) {
			return true
		}
		lines = append(lines, append([]byte(nil), line...))
		ctx = ctx || bytes.Contains(line, codexMarks[0])
		tokens = tokens || bytes.Contains(line, []byte(`"last_token_usage"`))
		return !(ctx && tokens)
	})
	for i := len(lines) - 1; i >= 0; i-- {
		s.applyCodex(lines[i])
	}
	return s, err
}

func readFirstLine(f *os.File, max int) ([]byte, error) {
	buf := make([]byte, max)
	n, _ := f.ReadAt(buf, 0)
	i := bytes.IndexByte(buf[:n], '\n')
	if i < 0 {
		return nil, os.ErrNotExist
	}
	return buf[:i], nil
}
