package main

import (
	"os"
	"sync"
)

// jobs are the slow things the panel has this server do to a task or project:
// archiving stops agents and removes worktrees, which takes a while. Pages say
// so meanwhile, in every tab, and the same thing is not started twice.
type jobs struct {
	mu sync.Mutex
	by map[string]string
}

// doing starts a job on a task or project; end it with the function returned.
// project and task say whose pages to refresh.
func (s *Server) doing(id, what, project, task string) (end func(), err error) {
	tell := func() { s.store.events.Publish(Event{Kind: "job", Project: project, Task: task, At: s.store.at()}) }
	s.jobs.mu.Lock()
	if now := s.jobs.by[id]; now != "" {
		s.jobs.mu.Unlock()
		return nil, conflictf("wait until this is done: %s", now)
	}
	if s.jobs.by == nil {
		s.jobs.by = map[string]string{}
	}
	s.jobs.by[id] = what
	s.jobs.mu.Unlock()
	tell()
	return func() {
		s.jobs.mu.Lock()
		delete(s.jobs.by, id)
		s.jobs.mu.Unlock()
		tell()
	}, nil
}

func (s *Server) doingNow(id string) string {
	s.jobs.mu.Lock()
	defer s.jobs.mu.Unlock()
	return s.jobs.by[id]
}

// forgetCaller drops what says which agent or tmux pane this process was
// started from. A server an agent restarted is not that agent: what the panel
// has it run would be recorded as the agent's, and reach its session.
func forgetCaller() {
	for _, k := range []string{"CLAUDECODE", "CLAUDE_PID", "CLAUDE_EFFORT", "CLAUDE_CODE_SESSION_ID", "CLAUDE_CODE_CHILD_SESSION", "CLAUDE_CODE_CHILD_NOTES_DIR", "CLAUDE_CODE_SESSION_ATTENDED",
		"CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_EXECPATH", "CLAUDE_CODE_EXPERIMENTAL_CODE_MODE", "CLAUDE_CODE_MESSAGING_SOCKET", "CLAUDE_CODE_MESSAGING_TOKEN",
		"CODEX_SANDBOX", "CODEX_SANDBOX_NETWORK_DISABLED", "IWORK_MASTER_OF", "IWORK_PLAN_OF", "IWORK_ASSISTANT_THREAD", "IWORK_PROJECT", "TMUX_PANE"} {
		_ = os.Unsetenv(k)
	}
}
