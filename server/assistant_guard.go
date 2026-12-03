package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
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
			Command  string `json:"command"`
			FilePath string `json:"file_path"`
			Path     string `json:"path"`
			Pattern  string `json:"pattern"`
			Glob     string `json:"glob"`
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
	ti := input.ToolInput
	cwd, _ := os.Getwd()
	if input.ToolName == "Write" {
		if why := guardWrite(ti.FilePath, cwd, os.Getenv("IWORK_ASSISTANT_DRAFTS")); why != "" {
			fmt.Fprintln(stderr, why)
			return 2
		}
		return 0
	}
	if why := guardPaths(input.ToolName, ti.FilePath, ti.Path, ti.Pattern, ti.Glob, cwd, nonEmptyLines(os.Getenv("IWORK_ASSISTANT_ROOTS"))); why != "" {
		fmt.Fprintln(stderr, why)
		return 2
	}
	return 0
}

// guardPaths keeps Read, Grep and Glob inside the folders iworkd named (the
// assistant's own, the task and project folders, the repositories) and away
// from files that usually hold secrets, wherever they are.
func guardPaths(tool, filePath, path, pattern, glob, cwd string, roots []string) string {
	var target, nameGlob string
	switch tool {
	case "Read":
		target = filePath
	case "Grep":
		target, nameGlob = path, glob
	case "Glob":
		target, nameGlob = path, pattern
		if filepath.IsAbs(pattern) {
			target, nameGlob = globDir(pattern), filepath.Base(pattern)
		}
	default:
		return ""
	}
	if target == "" {
		target = cwd
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(cwd, target)
	}
	target = realPath(target)
	if secretName(filepath.Base(target)) || secretGlob(nameGlob) {
		return "The iwork assistant does not read files that usually hold secrets (.env, keys, certificates, credentials)."
	}
	for _, r := range roots {
		if within(realPath(r), target) {
			return ""
		}
	}
	return target + " is outside the folders the iwork assistant may read: its own, the task and project folders, and the repositories."
}

// realPath resolves symlinks in the longest part of p that exists, so a link
// inside a root cannot point the assistant outside it.
func realPath(p string) string {
	p = filepath.Clean(p)
	rest := ""
	for dir := p; ; dir = filepath.Dir(dir) {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(real, rest)
		}
		if dir == filepath.Dir(dir) {
			return p
		}
		rest = filepath.Join(filepath.Base(dir), rest)
	}
}

func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// globDir is the fixed directory an absolute glob starts from.
func globDir(pattern string) string {
	dir := filepath.Dir(pattern)
	for strings.ContainsAny(dir, "*?[{") {
		dir = filepath.Dir(dir)
	}
	return dir
}

var secretPatterns = []string{".env", ".env.*", ".envrc", "*.pem", "*.key", "*.p12", "*.pfx", "id_rsa*", "id_ed25519*", "id_ecdsa*", "id_dsa*",
	".netrc", ".npmrc", ".pypirc", "credentials", "credentials.*", "*.keystore", "*.jks", ".git-credentials"}

func secretName(name string) bool {
	name = strings.ToLower(name)
	for _, p := range secretPatterns {
		if ok, _ := filepath.Match(p, name); ok {
			return true
		}
	}
	return false
}

// secretGlob is a name glob aimed at secret files, such as ".env*" or "**/*.pem".
func secretGlob(g string) bool {
	if g == "" {
		return false
	}
	g = strings.ToLower(filepath.Base(g))
	if open, close := strings.IndexByte(g, '{'), strings.IndexByte(g, '}'); open >= 0 && close > open {
		for _, alt := range strings.Split(g[open+1:close], ",") {
			if secretGlob(g[:open] + alt + g[close+1:]) {
				return true
			}
		}
		return false
	}
	for _, probe := range []string{".env", ".env.local", "x.pem", "x.key", "x.p12", "id_rsa", "id_ed25519", "credentials", ".netrc", ".git-credentials"} {
		if ok, _ := filepath.Match(g, probe); ok && g != "*" && g != "*.*" && g != "**" {
			return true
		}
	}
	return false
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
// With no allowlist at all everything is refused. A Bash command is judged by
// the words bash would pass, so quoting cannot hide a flag from a pattern.
func guardDecision(tool, command string, allow, deny []string) string {
	if tool == "Bash" {
		words, ok := shellWords(strings.TrimSpace(command))
		if !ok {
			return "The iwork assistant runs one plain command per call, on one line: no ; & | < > ` $ ( ) { } * ? [ ] outside quotes (quote them to pass them as text), and no line breaks at all. Text of several lines, like a brief, goes in a file: write it to your drafts folder and pass --brief-file."
		}
		command = strings.Join(words, " ")
		if why := iworkArgsRefused(words); why != "" {
			return why
		}
		for _, p := range deny {
			if matchesBash(p, words) {
				return "'" + command + "' is the operator's to run, not the assistant's."
			}
		}
		for _, p := range allow {
			if matchesBash(p, words) {
				return ""
			}
		}
		return "The iwork assistant may run only iwork's read commands, iwork propose, iwork todo, iwork decided and gh's read commands; not '" + command + "'."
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

// guardWrite keeps the assistant's writing to its drafts folder, where the
// briefs it proposes go, and away from anything that looks like a secret.
func guardWrite(filePath, cwd, drafts string) string {
	if drafts == "" || filePath == "" {
		return "The iwork assistant has no drafts folder to write in."
	}
	if !filepath.IsAbs(filePath) {
		filePath = filepath.Join(cwd, filePath)
	}
	target := realPath(filePath)
	if secretName(filepath.Base(target)) || !within(realPath(drafts), target) || target == realPath(drafts) {
		return "The iwork assistant writes only brief files in " + drafts + " (for iwork propose --brief-file)."
	}
	return ""
}

// briefFileOK is whether a --brief-file the assistant passes is one it wrote
// in its drafts folder; any other file could carry what it must not read.
func briefFileOK(path string) bool {
	drafts := os.Getenv("IWORK_ASSISTANT_DRAFTS")
	if drafts == "" || path == "" {
		return false
	}
	if !filepath.IsAbs(path) {
		cwd, _ := os.Getwd()
		path = filepath.Join(cwd, path)
	}
	target := realPath(path)
	return within(realPath(drafts), target) && target != realPath(drafts) && !secretName(filepath.Base(target))
}

// iworkArgsRefused covers what no prefix pattern can: iwork reads "iwork <verb>
// -r ..." as a new task named <verb>, and -f, --brief-file and --detach read
// files or start work whatever the verb.
func iworkArgsRefused(words []string) string {
	if words[0] != "iwork" {
		return ""
	}
	if len(words) > 2 && (words[2] == "-r" || words[2] == "--repos") {
		return "iwork reads '" + strings.Join(words[:3], " ") + "' as starting a task; the assistant proposes tasks with iwork propose task."
	}
	for i, w := range words[1:] {
		flag, val, hasVal := strings.Cut(w, "=")
		if flag == "--brief-file" && words[1] == "propose" {
			if !hasVal && i+2 < len(words) {
				val = words[i+2]
			}
			if briefFileOK(val) {
				continue
			}
			return "iwork propose --brief-file takes only a brief you wrote in your drafts folder."
		}
		switch flag {
		case "-f", "--file", "--brief-file", "--brief", "--detach":
			return "The iwork assistant may not pass " + flag + " to iwork."
		}
	}
	return ""
}

// matchesBash reads a Bash(...) pattern as Claude Code does: "cmd:*" is cmd
// alone or followed by arguments, matched word by word; "*" elsewhere matches
// anything in the words joined by single spaces.
func matchesBash(pattern string, words []string) bool {
	inner, ok := strings.CutPrefix(pattern, "Bash(")
	if !ok || !strings.HasSuffix(inner, ")") {
		return pattern == "Bash"
	}
	inner = strings.TrimSuffix(inner, ")")
	if prefix, ok := strings.CutSuffix(inner, ":*"); ok {
		want := strings.Fields(prefix)
		if len(words) < len(want) {
			return false
		}
		for i, w := range want {
			if words[i] != w {
				return false
			}
		}
		return true
	}
	if !strings.Contains(inner, "*") {
		return slices.Equal(strings.Fields(inner), words)
	}
	return globMatch(inner, strings.Join(words, " "))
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

// shellWords splits a command into the words bash would pass, for the plain
// forms the assistant needs: quotes and backslashes, nothing bash would
// expand, chain, redirect or substitute.
func shellWords(c string) ([]string, bool) {
	var words []string
	var w strings.Builder
	in := false
	for i := 0; i < len(c); i++ {
		ch := c[i]
		switch {
		case ch == ' ' || ch == '\t':
			if in {
				words = append(words, w.String())
				w.Reset()
				in = false
			}
		case ch == '\'':
			j := strings.IndexByte(c[i+1:], '\'')
			if j < 0 {
				return nil, false
			}
			w.WriteString(c[i+1 : i+1+j])
			i += j + 1
			in = true
		case ch == '"':
			for i++; i < len(c) && c[i] != '"'; i++ {
				switch c[i] {
				case '$', '`', '\n', '\r':
					return nil, false
				case '\\':
					if i+1 < len(c) && strings.IndexByte("\"\\", c[i+1]) >= 0 {
						i++
					}
				}
				w.WriteByte(c[i])
			}
			if i >= len(c) {
				return nil, false
			}
			in = true
		case ch == '\\':
			if i+1 >= len(c) || c[i+1] == '\n' || c[i+1] == '\r' {
				return nil, false
			}
			i++
			w.WriteByte(c[i])
			in = true
		case strings.IndexByte("$`;&|<>(){}*?[]!\n\r", ch) >= 0:
			return nil, false
		case (ch == '~' || ch == '#') && !in:
			return nil, false
		default:
			w.WriteByte(ch)
			in = true
		}
	}
	if in {
		words = append(words, w.String())
	}
	return words, len(words) > 0
}
