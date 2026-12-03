package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

var (
	branchRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
	repoRe   = regexp.MustCompile(`^@?[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

type SpawnRequest struct {
	Project string
	Branch  string
	Repos   []string
	From    string
	Message string
	// Brief becomes the new task's BRIEF.md (iwork --brief).
	Brief string
}

// Spawn runs the CLI exactly as a master would from its project directory:
// detached, so the new window never moves anyone's tmux client.
func (s *Server) Spawn(ctx context.Context, req SpawnRequest) (string, error) {
	if !s.config.AllowSpawn || s.config.IworkBin == "" {
		return "", errors.New("starting tasks is off on this server (iworkd serve --allow-spawn --iwork <path>)")
	}
	if err := req.validate(); err != nil {
		return "", err
	}
	args := []string{"--detach"}
	if req.Message != "" {
		args = append(args, "-m", req.Message)
	}
	if strings.TrimSpace(req.Brief) != "" {
		f, err := os.CreateTemp("", "iwork-brief-*.md")
		if err != nil {
			return "", err
		}
		defer os.Remove(f.Name())
		_, err = f.WriteString(req.Brief)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return "", err
		}
		args = append(args, "--brief", f.Name())
	}
	args = append(args, req.Branch)
	if req.From != "" {
		args = append(args, "--from", req.From)
	}
	args = append(args, "-r")
	args = append(args, req.Repos...)
	if req.Project != "" {
		args = append(args, "-p", req.Project)
	}
	// Not the request's context: closing the tab must not kill iwork halfway
	// through creating worktrees.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.config.IworkBin, args...)
	cmd.Env = append(os.Environ(), "IWORK_ASSUME_YES=1")
	cmd.Stdin = nil
	// Anything iwork leaves running (a tmux server it starts) may hold the
	// output pipe open; without a limit, reading it would wait for that to exit.
	cmd.WaitDelay = 5 * time.Second
	start := time.Now()
	out, err := cmd.CombinedOutput()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	run := ToolRun{Tool: "iwork", Op: "start task " + req.Branch, Started: start}
	if err != nil {
		run.Err = fmt.Errorf("%v: %s", err, lastLine(string(out)))
	}
	_ = s.store.RecordToolRun(ctx, run)
	return string(out), err
}

func (r SpawnRequest) validate() error {
	if !branchRe.MatchString(r.Branch) || strings.Contains(r.Branch, "..") {
		return errors.New("invalid branch name")
	}
	if len(r.Repos) == 0 {
		return errors.New("name at least one repo")
	}
	for _, repo := range r.Repos {
		if !repoRe.MatchString(repo) {
			return errors.New("invalid repo name: " + repo)
		}
	}
	if r.From != "" && (!branchRe.MatchString(r.From) || strings.Contains(r.From, "..")) {
		return errors.New("invalid base")
	}
	if r.Project != "" && !ValidName(r.Project) {
		return errors.New("invalid project")
	}
	return nil
}

// command is the iwork command line that starts the task by hand, for a
// server that may not start it itself.
func (r SpawnRequest) command() string {
	parts := []string{"iwork", "--detach"}
	if r.Message != "" {
		parts = append(parts, "-m", shellQuote(r.Message))
	}
	if strings.TrimSpace(r.Brief) != "" {
		parts = append(parts, "--brief", "<brief-file>")
	}
	parts = append(parts, r.Branch)
	if r.From != "" {
		parts = append(parts, "--from", r.From)
	}
	parts = append(parts, "-r")
	parts = append(parts, r.Repos...)
	if r.Project != "" {
		parts = append(parts, "-p", r.Project)
	}
	return strings.Join(parts, " ")
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// iworkTool is how the iwork CLI shows among the server's tools.
func iworkTool(cfg ServeConfig) ToolSpec {
	sp := ToolSpec{Name: "iwork", About: "the iwork CLI: starts tasks from the panel and lists the repos it can use",
		Schedule: "when a task is started from the panel"}
	if !cfg.AllowSpawn {
		sp.Off = "starting tasks from the panel is off (iworkd serve --allow-spawn)"
	}
	return sp
}
