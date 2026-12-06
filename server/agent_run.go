package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// agentJob is one prompt answered by an agent CLI with no window: a triage,
// later a consult. The caller says what is to be done; each CLI is driven its
// own way here, so switching an agent type between CLIs needs nothing else.
// A new CLI is a case in runAgent.
type agentJob struct {
	Agent  string // claude (when empty) or codex
	Model  string
	Effort string
	// Dir is where it runs; ReadDirs are what else it may read.
	Dir      string
	ReadDirs []string
	Prompt   string
	Timeout  time.Duration
	// What names the job in errors: "triage".
	What string
	// Deny are files Claude Code may not read, as permission rules.
	Deny []string
}

// runAgent runs the job read-only and returns the agent's final message and,
// when the CLI reports it, what the run cost.
func (s *Server) runAgent(ctx context.Context, j agentJob) (string, float64, error) {
	switch cmp.Or(j.Agent, "claude") {
	case "claude":
		bin := cmp.Or(s.config.Classifier.Claude, s.config.Assistant.Claude)
		if bin == "" {
			return "", 0, errors.New("Claude Code is not set up on this server")
		}
		args := headlessArgs(j.Model, "Read,Grep,Glob")
		for _, d := range j.ReadDirs {
			args = append(args, "--add-dir", d)
		}
		if j.Effort != "" {
			args = append(args, "--effort", j.Effort)
		}
		if len(j.Deny) > 0 {
			args = append(append(args, "--disallowedTools"), j.Deny...)
		}
		return runHeadless(ctx, bin, j.Dir, args, j.Prompt, j.Timeout, j.What)
	case "codex":
		text, err := runCodex(ctx, j)
		return text, 0, err
	}
	return "", 0, fmt.Errorf("iwork cannot run %s headless", j.Agent)
}

// runCodex is codex exec: the prompt on stdin, read-only, its hooks off (it
// is no session of a task), its last message written to a file.
func runCodex(ctx context.Context, j agentJob) (string, error) {
	bin, err := exec.LookPath("codex")
	if err != nil {
		return "", errors.New("codex is not installed on this machine")
	}
	tmp, err := os.MkdirTemp("", "iwork-codex-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	out := filepath.Join(tmp, "last-message.md")
	args := []string{"exec", "--sandbox", "read-only", "--skip-git-repo-check", "--ephemeral", "--disable", "hooks",
		"--color", "never", "-C", j.Dir, "-o", out}
	for _, d := range j.ReadDirs {
		args = append(args, "--add-dir", d)
	}
	if j.Model != "" {
		args = append(args, "--model", j.Model)
	}
	if j.Effort != "" {
		args = append(args, "-c", "model_reasoning_effort="+strings.ReplaceAll(j.Effort, "max", "xhigh"))
	}
	ctx, cancel := context.WithTimeout(ctx, j.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = j.Dir
	cmd.Env = headlessEnv(func(k string) bool { return strings.HasPrefix(k, "IWORK_ASSISTANT_") })
	cmd.Stdin = strings.NewReader(j.Prompt)
	inOwnGroup(cmd)
	errb := &tailBuffer{max: 4 << 10}
	cmd.Stdout, cmd.Stderr = errb, errb
	runErr := cmd.Run()
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "", fmt.Errorf("the %s ran past %s and was stopped", j.What, j.Timeout)
	case errors.Is(ctx.Err(), context.Canceled):
		return "", fmt.Errorf("the server stopped during the %s", j.What)
	}
	b, _ := os.ReadFile(out)
	if text := strings.TrimSpace(string(b)); text != "" {
		return text, nil
	}
	msg := cmp.Or(strings.TrimSpace(errb.String()), fmt.Sprint(runErr))
	return "", fmt.Errorf("codex exited without an answer: %s", lastLine(msg))
}
