package main

import (
	"context"
	"errors"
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
	if !branchRe.MatchString(req.Branch) || strings.Contains(req.Branch, "..") {
		return "", errors.New("invalid branch name")
	}
	if len(req.Repos) == 0 {
		return "", errors.New("name at least one repo")
	}
	for _, r := range req.Repos {
		if !repoRe.MatchString(r) {
			return "", errors.New("invalid repo name: " + r)
		}
	}
	if req.From != "" && (!branchRe.MatchString(req.From) || strings.Contains(req.From, "..")) {
		return "", errors.New("invalid base")
	}
	if req.Project != "" && !ValidName(req.Project) {
		return "", errors.New("invalid project")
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
	out, err := cmd.CombinedOutput()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	return string(out), err
}
