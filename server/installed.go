package main

import (
	"bytes"
	"cmp"
	"context"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// installedTool is a command iwork can use on this machine: whether it is
// there, its version, and what is lost without it.
type installedTool struct {
	Name, Version, Lost, Use string
	Missing                  bool
}

// knownTools are the commands iwork uses, in the order the Tools page shows
// them. Claude Code or Codex is needed, not both.
var knownTools = []struct{ name, use, lost string }{
	{"claude", "Claude Code: agents, the assistant, code reviews, telling questions from reports", "No Claude agents, assistant, code reviews or turn classification. Codex can run agents instead."},
	{"codex", "Codex: agents", "No Codex agents; Claude Code runs them instead."},
	{"gh", "GitHub CLI: pull requests, review requests, PR feedback, reviews you send, deploy gates", "No pull requests in iwork: no sync, review requests, PR feedback, sent reviews or deploy gates."},
	{"git", "git: worktrees and branches for every task", "iwork cannot make or remove a task."},
	{"tmux", "tmux: a window per agent", "Agents run without a terminal, by iwork (Settings, Run new agents)."},
}

var installedCache struct {
	sync.Mutex
	at    time.Time
	tools []installedTool
}

// installedTools checks the known commands on this machine, at most every
// six hours: a version is asked of each, which takes a moment.
func (s *Server) installedTools(ctx context.Context) []installedTool {
	installedCache.Lock()
	defer installedCache.Unlock()
	if installedCache.tools != nil && time.Since(installedCache.at) < 6*time.Hour {
		return installedCache.tools
	}
	bins := map[string]string{"claude": cmp.Or(s.config.Assistant.Claude, "claude"), "tmux": cmp.Or(s.config.Tmux, "tmux"), "gh": "gh"}
	if s.store.prSync != nil {
		bins["gh"] = cmp.Or(s.store.prSync.cfg.GH, "gh")
	}
	var out []installedTool
	for _, k := range knownTools {
		t := installedTool{Name: k.name, Use: k.use, Lost: k.lost}
		path, err := exec.LookPath(cmp.Or(bins[k.name], k.name))
		if err != nil {
			t.Missing = true
		} else {
			t.Version = toolVersion(ctx, path, k.name)
		}
		out = append(out, t)
	}
	installedCache.tools, installedCache.at = out, time.Now()
	return out
}

func toolVersion(ctx context.Context, path, name string) string {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	flag := "--version"
	if name == "tmux" {
		flag = "-V"
	}
	out, err := exec.CommandContext(ctx, path, flag).Output()
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(string(bytes.TrimSpace(out)), "\n")
	// "git version 2.47.1", "gh version 2.70.0 (2025-05-01)", "2.1.337 (Claude Code)": the number.
	for _, f := range strings.Fields(line) {
		if len(f) > 0 && f[0] >= '0' && f[0] <= '9' {
			return f
		}
	}
	return line
}

// toolCard is one tool as the Tools page shows it: what is installed here
// and how its calls went.
type toolCard struct {
	installedTool
	Status *ToolStatus
}

func (s *Server) toolCards(ctx context.Context, statuses []ToolStatus) []toolCard {
	var out []toolCard
	seen := map[string]bool{}
	for _, it := range s.installedTools(ctx) {
		c := toolCard{installedTool: it}
		for i := range statuses {
			if statuses[i].Self && statuses[i].Tool == it.Name {
				c.Status = &statuses[i]
			}
		}
		seen[it.Name] = true
		out = append(out, c)
	}
	// What iwork runs that is no command of its own, such as the iwork CLI.
	for i := range statuses {
		if statuses[i].Self && !seen[statuses[i].Tool] {
			out = append(out, toolCard{installedTool: installedTool{Name: statuses[i].Tool, Use: statuses[i].About}, Status: &statuses[i]})
		}
	}
	return out
}
