package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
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
	// Brief becomes the new task's BRIEF.md: kept by the server, which the
	// CLI fetches it from (iwork --brief-from).
	Brief string
	// By is who asked for it, for the brief's record: panel or assistant.
	By string
	// Agent, Model and Effort are what the task's agent starts on (iwork
	// --agent, --model, --effort); empty leaves it to iwork's own config.
	Agent  string
	Model  string
	Effort string
	// Template is the task template it starts with (iwork --template); empty
	// leaves it to the default for where it starts.
	Template string
}

var (
	taskAgents  = []string{"claude", "codex"}
	taskEfforts = []string{"low", "medium", "high", "xhigh", "max"}
	modelRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*(\[[0-9a-z]+\])?$`)
)

func offeredModel(id string) bool {
	for _, m := range assistantModels {
		if m.ID == id {
			return true
		}
	}
	return false
}

// agentFlags are the leading flags that give the task its template, and its
// agent its CLI, model and effort for this run.
func (r SpawnRequest) agentFlags() []string {
	var out []string
	for _, f := range [][2]string{{"--template", r.Template}, {"--agent", r.Agent}, {"--model", r.Model}, {"--effort", r.Effort}} {
		if f[1] != "" {
			out = append(out, f[0], f[1])
		}
	}
	return out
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
	if req.Template != "" {
		if _, err := s.store.TaskTemplate(ctx, req.Template); err != nil {
			return "", errors.New("no template " + req.Template)
		}
	}
	req = req.briefed()
	briefID := ""
	args := append([]string{"--detach"}, req.agentFlags()...)
	if req.Message != "" {
		args = append(args, "-m", req.Message)
	}
	if strings.TrimSpace(req.Brief) != "" {
		id, err := s.store.CreateBrief(ctx, req.Brief, req.By)
		if err != nil {
			return "", err
		}
		briefID = id
		args = append(args, "--brief-from", id)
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
	out, err := s.runIwork(ctx, "start task "+req.Branch, args)
	if err != nil && briefID != "" {
		s.store.DeleteBrief(ctx, briefID)
	}
	return out, err
}

// StartMaster starts a project's master on this machine with 'iwork master',
// which focuses (here: reports) a master already running instead.
func (s *Server) StartMaster(ctx context.Context, project string) (string, error) {
	if !s.spawnOn() {
		return "", errMasterOff
	}
	if !ValidName(project) {
		return "", errors.New("invalid project")
	}
	return s.runIwork(ctx, "start master "+project, []string{"--detach", "master", project})
}

// runIwork runs the CLI detached, so a new window never moves anyone's tmux
// client, and records the call among the server's tools.
func (s *Server) runIwork(ctx context.Context, op string, args []string) (string, error) {
	// Not the request's context: closing the tab must not kill iwork halfway
	// through creating worktrees.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.config.IworkBin, args...)
	cmd.Env = append(os.Environ(), "IWORK_ASSUME_YES=1")
	// The CLI fetches the brief from this server, wherever it listens.
	if url := s.assistant.cfg.ServerURL; url != "" {
		cmd.Env = append(cmd.Env, "IWORK_SERVER_URL="+url)
		if s.config.Token != "" {
			cmd.Env = append(cmd.Env, "IWORK_SERVER_TOKEN="+s.config.Token)
		}
	}
	cmd.Stdin = nil
	// Anything iwork leaves running (a tmux server it starts) may hold the
	// output pipe open; without a limit, reading it would wait for that to exit.
	cmd.WaitDelay = 5 * time.Second
	start := time.Now()
	out, err := cmd.CombinedOutput()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	run := ToolRun{Tool: "iwork", Op: op, Started: start}
	if err != nil {
		run.Err = fmt.Errorf("%v: %s", err, lastLine(string(out)))
	}
	_ = s.store.RecordToolRun(ctx, run)
	return string(out), err
}

// briefMessageMax is the longest first prompt typed to the agent as it is; a
// longer one is the task's brief, which iwork keeps and shows the agent.
const briefMessageMax = 280

// briefed moves a long first prompt into the task's brief, so the details
// live with the task (iwork brief, the panel). With no prompt left, iwork
// starts the agent on its own pointer to the brief.
func (r SpawnRequest) briefed() SpawnRequest {
	msg := strings.TrimSpace(r.Message)
	if len([]rune(msg)) <= briefMessageMax {
		return r
	}
	brief := msg
	if extra := strings.TrimSpace(r.Brief); extra != "" {
		brief += "\n\n" + extra
	}
	r.Brief, r.Message = brief+"\n", ""
	return r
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
	if r.Agent != "" && !slices.Contains(taskAgents, r.Agent) {
		return errors.New("unknown agent " + r.Agent + "; use claude or codex")
	}
	if r.Template != "" && !slugRe.MatchString(r.Template) {
		return errors.New("invalid template " + r.Template)
	}
	if r.Effort != "" && !slices.Contains(taskEfforts, r.Effort) {
		return errors.New("unknown effort " + r.Effort + "; use " + strings.Join(taskEfforts, ", "))
	}
	// codex has models of its own, which the panel does not list.
	if r.Model != "" && (!modelRe.MatchString(r.Model) || (r.Agent != "codex" && !offeredModel(r.Model))) {
		return errors.New("unknown model " + r.Model + "; use " + strings.Join(modelIDs(), ", "))
	}
	return nil
}

func modelIDs() []string {
	ids := make([]string, 0, len(assistantModels))
	for _, m := range assistantModels {
		ids = append(ids, m.ID)
	}
	return ids
}

// command is the iwork command line that starts the task by hand, for a
// server that may not start it itself.
func (r SpawnRequest) command() string {
	parts := append([]string{"iwork", "--detach"}, r.agentFlags()...)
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
