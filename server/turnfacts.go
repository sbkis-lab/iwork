package main

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
)

// TurnFacts is what a transcript says about the turn that just ended: who
// spoke last and what the agent's final message was. Whether a session needs
// the operator is worked out from it.
type TurnFacts struct {
	// Last is the newest thing in the transcript: assistant (the agent's own
	// text), operator (a message they typed), bash (a '!' shell command or a
	// slash command they ran), tool (a tool call or its result), or empty when
	// the transcript says nothing.
	Last string
	// Assistant is the agent's last message since the operator's, and Prompt
	// the operator message that started the turn.
	Assistant string
	Prompt    string
	// Prompts are the operator's messages before the turn's end, the newest
	// last, with when each was written.
	Prompts []promptAt
	// At is when the agent's message was written; with Assistant it names the turn.
	At string
}

type promptAt struct{ Text, At string }

// PromptsSince are the operator's messages written after at, or only the last
// when at is empty: the ones a turn that ended answers.
func (t TurnFacts) PromptsSince(at string) []string {
	var out []string
	for _, p := range t.Prompts {
		if at == "" || p.At > at {
			out = append(out, p.Text)
		}
	}
	if at == "" && len(out) > 1 {
		out = out[len(out)-1:]
	}
	return out
}

// Key identifies the turn a classification belongs to.
func (t TurnFacts) Key() string {
	if t.Assistant == "" {
		return ""
	}
	return t.At + "#" + shortHash(t.Assistant)
}

// operatorLast is whether the turn's last item is the operator's own input,
// which the agent has not answered.
func (t TurnFacts) operatorLast() bool { return t.Last == "operator" || t.Last == "bash" }

// Claude Code records what the operator types in bash mode ('! cmd') and its
// slash commands as user lines wrapped in these tags, not as prompts.
var operatorCommandTags = []string{"<bash-input>", "<bash-stdout>", "<bash-stderr>", "<local-command-", "<command-name>", "<command-message>"}

func (t *TurnFacts) applyClaude(line []byte) {
	var l transcriptLine
	if len(bytes.TrimSpace(line)) == 0 || json.Unmarshal(line, &l) != nil || l.IsSidechain || len(l.Message) == 0 {
		return
	}
	var m struct {
		Role    string          `json:"role"`
		Model   string          `json:"model"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(l.Message, &m) != nil {
		return
	}
	var blocks []transcriptBlock
	var text string
	if json.Unmarshal(m.Content, &text) == nil {
		blocks = []transcriptBlock{{Type: "text", Text: text}}
	} else if json.Unmarshal(m.Content, &blocks) != nil {
		return
	}
	switch l.Type {
	case "assistant":
		if m.Model == "<synthetic>" {
			return
		}
		for _, b := range blocks {
			switch b.Type {
			case "text":
				if txt := strings.TrimSpace(b.Text); txt != "" {
					t.said(txt, l.Timestamp)
				}
			case "tool_use":
				t.Last = "tool"
			}
		}
	case "user":
		if l.IsMeta {
			return
		}
		for _, b := range blocks {
			switch b.Type {
			case "tool_result":
				t.Last = "tool"
			case "text":
				t.typed(reminderRe.ReplaceAllString(b.Text, ""), l.IsSummary, l.Timestamp)
			}
		}
	}
}

// said is the agent's text; consecutive pieces of one message are joined, a
// message after a tool call replaces the one before it.
func (t *TurnFacts) said(txt, at string) {
	if t.Last == "assistant" {
		t.Assistant += "\n\n" + txt
	} else {
		t.Assistant = txt
	}
	t.Last, t.At = "assistant", at
}

// typed is a user line: the operator's message or command, or something Claude
// Code injected that is nobody's input.
func (t *TurnFacts) typed(text string, summary bool, at string) {
	text = strings.TrimSpace(text)
	if text == "" || summary || strings.HasPrefix(text, compactStart) || strings.HasPrefix(text, "Caveat:") || strings.HasPrefix(text, "<task-notification>") {
		return
	}
	for _, tag := range operatorCommandTags {
		if strings.HasPrefix(text, tag) {
			t.Last = "bash"
			return
		}
	}
	t.beganBy(text, at)
}

const (
	promptsKept    = 8
	promptsScanned = 3
)

func (t *TurnFacts) beganBy(prompt, at string) {
	t.Last, t.Prompt, t.Assistant, t.At = "operator", prompt, "", ""
	ps := append(append([]promptAt(nil), t.Prompts...), promptAt{prompt, at})
	t.Prompts = ps[max(len(ps)-promptsKept, 0):]
}

func (t *TurnFacts) applyCodex(line []byte) {
	var l codexLine
	if len(bytes.TrimSpace(line)) == 0 || json.Unmarshal(line, &l) != nil {
		return
	}
	var p struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Source  string `json:"source"`
		Role    string `json:"role"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		Item json.RawMessage `json:"item"`
	}
	if json.Unmarshal(l.Payload, &p) != nil {
		return
	}
	if who, text, ok := codexItemMessage(l.Type, codexPayload{Type: p.Type, Item: p.Item}); ok {
		if who == "user" && !strings.HasPrefix(text, "<") {
			t.beganBy(text, l.Timestamp)
		} else if who == "assistant" {
			t.said(text, l.Timestamp)
		}
		return
	}
	switch {
	case l.Type == "event_msg" && p.Type == "user_message":
		if txt := strings.TrimSpace(p.Message); txt != "" && !strings.HasPrefix(txt, "<") {
			t.beganBy(txt, l.Timestamp)
		}
	case l.Type == "event_msg" && p.Type == "agent_message":
		if txt := strings.TrimSpace(p.Message); txt != "" {
			t.said(txt, l.Timestamp)
		}
	case l.Type == "event_msg" && strings.HasPrefix(p.Type, "exec_command_") && p.Source == "user_shell":
		t.Last = "bash"
	case l.Type == "response_item" && p.Type == "message" && p.Role == "user":
		for _, c := range p.Content {
			if strings.HasPrefix(strings.TrimSpace(c.Text), "<user_shell_command>") {
				t.Last = "bash"
			}
		}
	case l.Type == "response_item" && (p.Type == "function_call" || p.Type == "custom_tool_call" || p.Type == "function_call_output" || p.Type == "custom_tool_call_output"):
		t.Last = "tool"
	}
}

const turnBudget = 8 << 20

var (
	claudeTurnCache tailCache[TurnFacts]
	codexTurnCache  tailCache[TurnFacts]
)

// turnFacts reads the turn at the end of a transcript: back to the operator's
// message that began it, then forward; and, as the file grows, only what was
// appended.
func turnFacts(cache *tailCache[TurnFacts], path string, want func([]byte, int64) bool, apply func(*TurnFacts, []byte)) TurnFacts {
	t, err := cache.get(path, func(f *os.File, size int64) (TurnFacts, error) {
		var lines [][]byte
		prompts := 0
		_, err := scanBack(f, size, turnBudget, want, func(_ int64, line []byte) bool {
			lines = append(lines, append([]byte(nil), line...))
			var probe TurnFacts
			apply(&probe, line)
			if probe.Last == "operator" {
				prompts++
			}
			return prompts < promptsScanned && len(lines) < 4000
		})
		var t TurnFacts
		for i := len(lines) - 1; i >= 0; i-- {
			apply(&t, lines[i])
		}
		return t, err
	}, func(t TurnFacts, added []byte) TurnFacts {
		eachLine(added, want, func(line []byte) { apply(&t, line) })
		return t
	})
	if err != nil {
		return TurnFacts{}
	}
	return t
}

func (h claudeHarness) Turn(path string) TurnFacts {
	real, ok := insideDir(h.dir, path)
	if !ok {
		return TurnFacts{}
	}
	return turnFacts(&claudeTurnCache, real, conversationLine, (*TurnFacts).applyClaude)
}

func (h codexHarness) Turn(path string) TurnFacts {
	real, ok := insideDir(h.dir, path)
	if !ok {
		return TurnFacts{}
	}
	return turnFacts(&codexTurnCache, real, anyLine, (*TurnFacts).applyCodex)
}
