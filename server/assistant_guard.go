package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

// cmdAssistantGuard is the assistant's PreToolUse hook: it reads Claude
// Code's hook input and refuses (exit 2, the reason on stderr) a tool call
// outside the allowlist iworkd gave the turn. It never approves anything
// itself; Claude Code's own rules still apply to what it lets through.
func cmdAssistantGuard(in io.Reader, stderr io.Writer) int {
	var input struct {
		ToolName  string `json:"tool_name"`
		ToolInput struct {
			Command string `json:"command"`
		} `json:"tool_input"`
	}
	if err := json.NewDecoder(in).Decode(&input); err != nil {
		fmt.Fprintln(stderr, "iwork assistant guard: unreadable hook input")
		return 2
	}
	allow := nonEmptyLines(os.Getenv("IWORK_ASSISTANT_ALLOW"))
	deny := nonEmptyLines(os.Getenv("IWORK_ASSISTANT_DENY"))
	if why := guardDecision(input.ToolName, input.ToolInput.Command, allow, deny); why != "" {
		fmt.Fprintln(stderr, why)
		return 2
	}
	return 0
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// guardDecision is why a call is refused, or empty when the allowlist has it.
// With no allowlist at all everything is refused.
func guardDecision(tool, command string, allow, deny []string) string {
	if tool == "Bash" {
		command = strings.TrimSpace(command)
		if !simpleCommand(command) {
			return "The iwork assistant runs one plain command per call: no ; & | < > ` $( or line breaks outside quotes."
		}
		for _, p := range deny {
			if matchesBash(p, command) {
				return "'" + command + "' is the operator's to run, not the assistant's."
			}
		}
		for _, p := range allow {
			if matchesBash(p, command) {
				return ""
			}
		}
		return "The iwork assistant may run only iwork's read commands, iwork propose, iwork todo and iwork decided; not '" + command + "'."
	}
	for _, p := range deny {
		if !strings.HasPrefix(p, "Bash(") && globMatch(toolName(p), tool) {
			return tool + " is never the assistant's."
		}
	}
	for _, p := range allow {
		if !strings.HasPrefix(p, "Bash(") && globMatch(toolName(p), tool) {
			return ""
		}
	}
	return tool + " is not on the assistant's tool list (IWORK_ASSISTANT_TOOLS)."
}

// matchesBash reads a Bash(...) pattern as Claude Code does: "cmd:*" is cmd
// alone or followed by arguments, "*" elsewhere matches anything.
func matchesBash(pattern, command string) bool {
	inner, ok := strings.CutPrefix(pattern, "Bash(")
	if !ok || !strings.HasSuffix(inner, ")") {
		return pattern == "Bash"
	}
	inner = strings.TrimSuffix(inner, ")")
	if prefix, ok := strings.CutSuffix(inner, ":*"); ok {
		return command == prefix || strings.HasPrefix(command, prefix+" ")
	}
	return globMatch(inner, command)
}

func globMatch(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	for _, mid := range parts[1 : len(parts)-1] {
		i := strings.Index(s, mid)
		if i < 0 {
			return false
		}
		s = s[i+len(mid):]
	}
	return strings.HasSuffix(s, parts[len(parts)-1])
}

// simpleCommand is a single command with no shell control outside quotes:
// nothing chained, piped, redirected or substituted.
func simpleCommand(c string) bool {
	if c == "" {
		return false
	}
	var quote byte
	for i := 0; i < len(c); i++ {
		ch := c[i]
		switch {
		case quote == '\'':
			if ch == '\'' {
				quote = 0
			}
		case ch == '\\':
			if i+1 < len(c) && (c[i+1] == '\n' || c[i+1] == '\r') {
				return false
			}
			i++
		case quote == '"':
			if ch == '"' {
				quote = 0
			} else if ch == '`' || (ch == '$' && i+1 < len(c) && c[i+1] == '(') {
				return false
			}
		case ch == '\'' || ch == '"':
			quote = ch
		case strings.IndexByte(";&|<>`\n\r", ch) >= 0:
			return false
		case ch == '$' && i+1 < len(c) && c[i+1] == '(':
			return false
		}
	}
	return quote == 0
}
