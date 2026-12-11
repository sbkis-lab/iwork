package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

// heldPane is the pane a session registers when iwork runs it without a
// terminal: its messages go to its holder, found by the session's id.
const heldPane = "held"

// heldAgents follows the holders of this machine: what each one waits on the
// operator for.
type heldAgents struct {
	mu      sync.Mutex
	pending map[string][]holdPermission
	watched map[string]bool
}

// heldDir is where holders put their sockets: under the state folder, unless
// that path is too long for a Unix socket with a session id in it, as a
// temporary folder on macOS is.
func heldDir(state string) string {
	dir := filepath.Join(state, "held")
	if len(dir)+len("/00000000-0000-0000-0000-000000000000.sock") <= 100 {
		return dir
	}
	return filepath.Join("/tmp", fmt.Sprintf("iwork-%d-held", os.Getuid()))
}

var heldIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// privateDir makes dir if it is not there and refuses one that is a link, is
// not the operator's, or others can open: under /tmp anyone could make it first
// and plant a socket that would hear the operator's answers.
func privateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() || fi.Mode().Perm()&0o077 != 0 || !ownedByMe(fi) {
		return fmt.Errorf("%s must be a folder only you can open", dir)
	}
	return nil
}

func (s *Server) heldSocket(id string) string {
	return filepath.Join(s.config.HeldDir, id+".sock")
}

// heldStart is an agent to run: where, with which arguments, and its first
// message. Resume is the session to go on with, empty for a new one.
type heldStart struct {
	Dir, Prompt, Resume string
	Args, Env           []string
	// Agent is claude or codex; Task and Project say whose agent it is, for a
	// Codex session, which iwork learns of only after its first turn. Plan is
	// the plan a project's agent leads, when it is not the master.
	Agent, Task, Project string
	Plan                 int64 `json:",omitempty"`
}

// startHeld starts a holder for a new or existing session and returns the
// session's id. The holder runs apart from this server, in a session of its
// own, so an agent outlives a restart of iworkd.
func (s *Server) startHeld(ctx context.Context, st heldStart) (string, error) {
	if s.config.HeldDir == "" {
		return "", errors.New("this server does not run agents itself")
	}
	if fi, err := os.Stat(st.Dir); err != nil || !fi.IsDir() {
		return "", invalidf("no folder %s", st.Dir)
	}
	// Only where iwork puts tasks and projects: this runs an agent there.
	if !(s.config.TasksDir != "" && within(s.config.TasksDir, st.Dir)) && !(s.config.ProjectsDir != "" && within(s.config.ProjectsDir, st.Dir)) {
		return "", invalidf("%s is not a task or project folder", st.Dir)
	}
	if err := privateDir(s.config.HeldDir); err != nil {
		return "", err
	}
	id := st.Resume
	switch {
	case id == "":
		id = newID()
	case !heldIDRe.MatchString(id):
		return "", invalidf("not a session id: %q", id)
	case s.heldAlive(id):
		if st.Prompt != "" {
			return id, s.holdCall(ctx, id, holdIn{Type: "message", Text: st.Prompt})
		}
		return id, nil
	}
	st.Agent = cmp.Or(st.Agent, "claude")
	bin := "codex"
	switch st.Agent {
	case "claude":
		bin = cmp.Or(s.config.Assistant.Claude, "claude")
	case "codex":
	default:
		return "", invalidf("iwork runs claude or codex, not %s", st.Agent)
	}
	args := []string{"hold", "--session", id, "--dir", st.Dir, "--socket", s.heldSocket(id), "--agent", st.Agent, "--bin", bin}
	if st.Resume != "" {
		args = append(args, "--resume")
	}
	if st.Prompt != "" {
		f, err := writePrivate("iwork-held-prompt-*", []byte(st.Prompt))
		if err != nil {
			return "", err
		}
		// The holder removes it once read; until then it is ours to remove.
		defer func() {
			if !s.heldAlive(id) {
				_ = os.Remove(f)
			}
		}()
		args = append(args, "--prompt-file", f)
	}
	args = append(append(args, "--"), st.Args...)
	// What it takes to start it again on the same conversation: after a
	// reboot, or once Claude Code itself has been updated.
	s.writeHeldRecord(id, heldStart{Dir: st.Dir, Args: st.Args, Env: st.Env, Agent: st.Agent, Task: st.Task, Project: st.Project, Plan: st.Plan})
	if s.config.RunHolder != nil {
		s.config.RunHolder(args, st.Env)
	} else {
		self, err := os.Executable()
		if err != nil {
			return "", err
		}
		log, err := os.OpenFile(filepath.Join(s.config.HeldDir, id+".log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return "", err
		}
		cmd := exec.Command(self, args...)
		cmd.Dir = st.Dir
		cmd.Env = append(os.Environ(), st.Env...)
		cmd.Stdout, cmd.Stderr = log, log
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		err = cmd.Start()
		log.Close()
		if err != nil {
			return "", err
		}
		go func() { _ = cmd.Wait() }()
	}
	for i := 0; i < 100 && !s.heldAlive(id); i++ {
		time.Sleep(50 * time.Millisecond)
	}
	if !s.heldAlive(id) {
		return "", fmt.Errorf("the agent's holder did not start; see %s", filepath.Join(s.config.HeldDir, id+".log"))
	}
	s.watchHeld(id)
	return id, nil
}

func (s *Server) heldAlive(id string) bool {
	if s.config.HeldDir == "" || !heldIDRe.MatchString(id) {
		return false
	}
	c, err := net.DialTimeout("unix", s.heldSocket(id), time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// holdCall sends one request to a session's holder and waits for its answer.
func (s *Server) holdCall(ctx context.Context, id string, in holdIn) error {
	if !heldIDRe.MatchString(id) {
		return ErrNotFound
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", s.heldSocket(id))
	if err != nil {
		return &refusal{http.StatusConflict, "the agent is not running; start it again with iwork claude"}
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	if err := json.NewEncoder(c).Encode(in); err != nil {
		return err
	}
	sc := bufio.NewScanner(c)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		var o holdOut
		if json.Unmarshal(sc.Bytes(), &o) != nil {
			continue
		}
		switch o.Type {
		case "ok":
			return nil
		case "error":
			return &refusal{http.StatusConflict, o.Error}
		}
	}
	if in.Type == "stop" {
		return nil
	}
	return fmt.Errorf("the agent's holder did not answer: %v", sc.Err())
}

// watchHeld keeps a line open to a holder for as long as it runs: what it waits
// on the operator for, and when that changes, for the panel.
func (s *Server) watchHeld(id string) {
	s.held.mu.Lock()
	if s.held.watched[id] {
		s.held.mu.Unlock()
		return
	}
	s.held.watched[id] = true
	s.held.mu.Unlock()
	go func() {
		defer func() {
			s.held.mu.Lock()
			delete(s.held.watched, id)
			delete(s.held.pending, id)
			s.held.mu.Unlock()
			s.heldChanged(id)
		}()
		for tries := 0; tries < 5; tries++ {
			if tries > 0 {
				time.Sleep(time.Second)
			}
			if s.streams.Err() != nil {
				return
			}
			c, err := net.Dial("unix", s.heldSocket(id))
			if err != nil {
				continue
			}
			tries = 0
			done := make(chan struct{})
			go func() {
				select {
				case <-s.streams.Done():
				case <-done:
				}
				c.Close()
			}()
			sc := bufio.NewScanner(c)
			sc.Buffer(make([]byte, 64<<10), 4<<20)
			for sc.Scan() {
				var o holdOut
				if json.Unmarshal(sc.Bytes(), &o) != nil {
					continue
				}
				s.heldEvent(id, o)
			}
			close(done)
		}
	}()
}

func (s *Server) heldEvent(id string, o holdOut) {
	if o.Type == "limits" {
		observeClaudeLine(s.store.turnStarted(context.Background(), id), o.Raw)
		return
	}
	s.held.mu.Lock()
	if o.Thread != "" && o.Thread != id {
		s.held.mu.Unlock()
		s.knowCodexThread(id, o.Thread)
		s.held.mu.Lock()
	}
	switch o.Type {
	case "hello":
		s.held.pending[id] = o.Pending
	case "permission":
		if o.Perm != nil {
			s.held.pending[id] = append(s.held.pending[id], *o.Perm)
		}
	case "answered":
		ps := s.held.pending[id]
		for i := range ps {
			if ps[i].ID == o.ID {
				s.held.pending[id] = append(ps[:i:i], ps[i+1:]...)
				break
			}
		}
		if len(s.held.pending[id]) == 0 {
			// Answered, the tool call goes on: the agent is at work again.
			s.held.mu.Unlock()
			_ = s.store.SetSessionState(context.Background(), id, "working")
			s.heldChanged(id)
			return
		}
	case "exited":
		delete(s.held.pending, id)
	default:
		s.held.mu.Unlock()
		return
	}
	waiting := len(s.held.pending[id]) > 0
	s.held.mu.Unlock()
	// A tool call waiting on the operator is the session waiting on them, as a
	// permission prompt in a terminal is.
	if waiting {
		_ = s.store.SetSessionState(context.Background(), id, "waiting")
	}
	s.heldChanged(id)
}

func (s *Server) heldChanged(id string) {
	ts, err := s.store.deliveryTargets(context.Background(), id)
	if err != nil {
		return
	}
	t := ts[id]
	s.store.events.Publish(Event{Kind: "session", Project: t.ProjectID, Task: t.TaskID, At: s.store.at()})
}

// Show is what the operator needs to judge the request: a command for Bash,
// the file for an edit, otherwise the input as given.
func (p holdPermission) Show() string {
	var in struct {
		Command  string `json:"command"`
		FilePath string `json:"file_path"`
		URL      string `json:"url"`
	}
	_ = json.Unmarshal(p.Input, &in)
	if v := cmp.Or(in.Command, in.FilePath, in.URL); v != "" {
		return v
	}
	return string(p.Input)
}

// CanAlways is whether Claude offered a standing permission with the request.
func (p holdPermission) CanAlways() bool {
	return len(p.Suggestions) > 0 && string(p.Suggestions) != "null" && string(p.Suggestions) != "[]"
}

// HeldPermissions is what a session's holder waits on the operator for.
func (s *Server) HeldPermissions(id string) []holdPermission {
	s.held.mu.Lock()
	defer s.held.mu.Unlock()
	return append([]holdPermission(nil), s.held.pending[id]...)
}

// heldLogKeep is how long the log of a holder that is gone stays, for looking
// into why an agent died.
const heldLogKeep = 7 * 24 * time.Hour

// followHeld picks up the holders that ran on while this server was down, and
// removes the logs of those long gone. Startup is the place for the tidying:
// it already lists this folder and a log only goes stale after a week, so the
// periodic loop, which has no view of holders, has nothing to add.
func (s *Server) followHeld() {
	if s.config.HeldDir == "" {
		return
	}
	s.removeStaleHeldLogs(time.Now())
	socks, _ := filepath.Glob(filepath.Join(s.config.HeldDir, "*.sock"))
	for _, f := range socks {
		// A Codex thread's link leads to a holder followed by its own socket.
		if fi, err := os.Lstat(f); err != nil || fi.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if id := strings.TrimSuffix(filepath.Base(f), ".sock"); s.heldAlive(id) {
			s.watchHeld(id)
		}
	}
}

func (s *Server) removeStaleHeldLogs(now time.Time) {
	links, _ := filepath.Glob(filepath.Join(s.config.HeldDir, "*.sock"))
	for _, f := range links {
		if fi, err := os.Lstat(f); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			if _, err := os.Stat(f); err != nil {
				_ = os.Remove(f)
			}
		}
	}
	logs, _ := filepath.Glob(filepath.Join(s.config.HeldDir, "*.log"))
	for _, f := range logs {
		id := strings.TrimSuffix(filepath.Base(f), ".log")
		if !heldIDRe.MatchString(id) || s.heldAlive(id) {
			continue
		}
		if fi, err := os.Lstat(f); err == nil && fi.Mode().IsRegular() && now.Sub(fi.ModTime()) > heldLogKeep {
			_ = os.Remove(f)
		}
	}
}

// heldEnv keeps only what tells an agent its role: anything else would let a
// caller change how Claude Code itself runs.
func heldEnv(env []string) []string {
	var out []string
	for _, e := range env {
		if name, ok := strings.CutPrefix(e, "IWORK_MASTER_OF="); ok && ValidName(name) {
			out = append(out, e)
		}
		if ref, ok := strings.CutPrefix(e, "IWORK_PLAN_OF="); ok {
			if _, err := planID(ref); err == nil {
				out = append(out, e)
			}
		}
	}
	return out
}

// apiHeld starts an agent without a terminal, for the CLI. The agent runs as
// the operator, as one in a tmux window does: the arguments are the
// operator's own agent settings, passed through as the CLI found them.
func (s *Server) apiHeld(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	st := heldStart{Dir: r.FormValue("dir"), Prompt: r.FormValue("prompt"), Resume: r.FormValue("resume"), Args: r.Form["arg"], Env: heldEnv(r.Form["env"]),
		Agent: cmp.Or(r.FormValue("agent"), "claude"), Task: r.FormValue("task")}
	for _, e := range st.Env {
		if name, ok := strings.CutPrefix(e, "IWORK_MASTER_OF="); ok {
			if p, err := s.store.ResolveProject(r.Context(), name); err == nil {
				st.Project = p.ID
			}
		}
		if ref, ok := strings.CutPrefix(e, "IWORK_PLAN_OF="); ok {
			if p, err := s.store.ResolvePlan(r.Context(), ref); err == nil {
				st.Project, st.Plan = p.ProjectID, p.ID
			}
		}
	}
	if task := r.FormValue("task"); task != "" {
		live, _ := s.store.LiveSessions(r.Context(), SessionFilter{TaskID: task})
		for _, x := range live {
			if x.Pane == heldPane && s.heldAlive(x.ID) {
				writeText(w, http.StatusConflict, "an agent iwork runs is already working on this task: session "+x.ID)
				return
			}
		}
	}
	id, err := s.startHeld(r.Context(), st)
	if err != nil {
		fail(w, err, "start the agent")
		return
	}
	// Known before its first hook: the task's agent can be found, messaged and
	// stopped from the start. The hooks register the same id again. A Codex
	// session gets its id from Codex, after its first turn (knowCodexThread).
	if st.Agent == "claude" {
		s.registerHeld(r.Context(), id, st, "")
	}
	fmt.Fprintln(w, id)
}

// apiHeldStop stops the agents iwork runs for a task (task=<id>) or a
// project's master (project=<id>): the task is being removed, archived or
// culled, or the project deleted.
func (s *Server) apiHeldStop(w http.ResponseWriter, r *http.Request) {
	f := SessionFilter{TaskID: r.FormValue("task"), ProjectID: r.FormValue("project")}
	if f.TaskID == "" && f.ProjectID == "" {
		writeText(w, http.StatusBadRequest, "task or project is needed")
		return
	}
	n := s.stopHeld(r.Context(), f)
	fmt.Fprintln(w, n)
}

// stopHeld stops every live held agent the filter takes in and says how many.
func (s *Server) stopHeld(ctx context.Context, f SessionFilter) int {
	ids, _ := s.store.heldSessions(ctx, f)
	// And by the record iwork keeps of what it started: a Codex agent is in
	// the sessions only once its first turn has given it an id.
	recs, _ := filepath.Glob(filepath.Join(s.config.HeldDir, "*.json"))
	for _, rec := range recs {
		id := strings.TrimSuffix(filepath.Base(rec), ".json")
		if st, err := s.readHeldRecord(id); err == nil && heldIDRe.MatchString(id) &&
			(f.TaskID != "" && st.Task == f.TaskID || f.TaskID == "" && st.Task == "" && st.Project == f.ProjectID) {
			ids = append(ids, id)
		}
	}
	n := 0
	seen := map[string]bool{}
	for _, id := range ids {
		// A Codex holder is reachable by its own id and by its thread's.
		if real, err := filepath.EvalSymlinks(s.heldSocket(id)); err == nil {
			if seen[real] {
				continue
			}
			seen[real] = true
		}
		if s.heldAlive(id) && s.holdCall(ctx, id, holdIn{Type: "stop"}) == nil {
			n++
		}
	}
	return n
}

func (s *Server) uiHeldPermission(w http.ResponseWriter, r *http.Request) {
	if actor(Scope{SessionID: strings.TrimSpace(r.Header.Get("X-Iwork-Session"))}) == "agent" {
		http.Error(w, "Only the operator answers an agent's permission requests.", http.StatusForbidden)
		return
	}
	allow := r.FormValue("allow") == "1"
	note := strings.TrimSpace(r.FormValue("note"))
	if !allow && note == "" {
		note = "The operator said no."
	}
	always := r.FormValue("allow") == "always"
	if err := s.holdCall(r.Context(), r.PathValue("id"), holdIn{Type: "permission", ID: r.FormValue("req"), Allow: allow || always, Always: always, Message: note}); err != nil {
		var ref *refusal
		if errors.As(err, &ref) {
			refuse(w, r, ref.Status, ref.Msg, "/s/"+r.PathValue("id"))
			return
		}
		s.uiStoreError(w, r, err)
		return
	}
	back(w, r, "/s/"+r.PathValue("id"))
}

func (s *Server) uiHeldInterrupt(w http.ResponseWriter, r *http.Request) {
	if actor(Scope{SessionID: strings.TrimSpace(r.Header.Get("X-Iwork-Session"))}) == "agent" {
		http.Error(w, "Only the operator stops an agent.", http.StatusForbidden)
		return
	}
	if err := s.holdCall(r.Context(), r.PathValue("id"), holdIn{Type: "interrupt"}); err != nil {
		var ref *refusal
		if errors.As(err, &ref) {
			refuse(w, r, ref.Status, ref.Msg, "/s/"+r.PathValue("id"))
			return
		}
		s.uiStoreError(w, r, err)
		return
	}
	flash(w, r, "Stopped its turn.")
	back(w, r, "/s/"+r.PathValue("id"))
}

// heldSessions are this machine's held sessions of a task, or of a project
// outside its tasks, ended or not: a holder outlives the Claude it ran.
func (s *Store) heldSessions(ctx context.Context, f SessionFilter) ([]string, error) {
	q, arg := `SELECT id FROM sessions WHERE pane = 'held' AND server_id = ? AND task_id = ?`, f.TaskID
	if f.TaskID == "" {
		q, arg = `SELECT id FROM sessions WHERE pane = 'held' AND server_id = ? AND task_id IS NULL AND project_id = ?`, f.ProjectID
	}
	rows, err := s.db.QueryContext(ctx, q, s.Self, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// currentHeld are the held agents this machine should have running: the
// newest held session of each active task, of each project's master, and of
// each open plan's lead.
func (s *Store) currentHeld(ctx context.Context) ([]Session, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT x.id, coalesce(t.name, ''), coalesce(p.name, ''), x.role, x.agent, x.state, coalesce(x.plan_id, 0) FROM sessions x
		LEFT JOIN tasks t ON t.id = x.task_id LEFT JOIN projects p ON p.id = x.project_id LEFT JOIN plans l ON l.id = x.plan_id
		WHERE x.pane = 'held' AND x.server_id = ? AND (x.role IN ('task', 'master') OR (x.role = 'project' AND x.plan_id IS NOT NULL))
		AND (x.task_id IS NULL OR t.status = 'active') AND (x.task_id IS NOT NULL OR p.archived_at IS NULL)
		AND (x.plan_id IS NULL OR l.state NOT IN ('done', 'dropped'))
		AND x.started_at = (SELECT max(y.started_at) FROM sessions y WHERE y.pane = 'held' AND y.server_id = x.server_id AND y.role = x.role
			AND coalesce(y.task_id, '') = coalesce(x.task_id, '') AND coalesce(y.project_id, '') = coalesce(x.project_id, '')
			AND coalesce(y.plan_id, 0) = coalesce(x.plan_id, 0))
		ORDER BY t.name, p.name, x.plan_id`, s.Self)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var x Session
		if err := rows.Scan(&x.ID, &x.TaskName, &x.ProjectName, &x.Role, &x.Agent, &x.State, &x.PlanID); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func heldName(x Session) string {
	if x.Role == "master" {
		return "master of " + x.ProjectName
	}
	if x.PlanID > 0 {
		return fmt.Sprintf("lead of plan p%d", x.PlanID)
	}
	return x.TaskName
}

// resumeHeld starts a stopped held agent again on its conversation.
func (s *Server) resumeHeld(ctx context.Context, id string) error {
	st, err := s.readHeldRecord(id)
	if err != nil {
		return err
	}
	st.Resume, st.Prompt = id, ""
	_, err = s.startHeld(ctx, st)
	return err
}

// apiHeldList is this machine's held agents for the CLI: name, session,
// agent, state, and running or stopped.
func (s *Server) apiHeldList(w http.ResponseWriter, r *http.Request) {
	all, err := s.store.currentHeld(r.Context())
	if err != nil {
		fail(w, err, "held agents")
		return
	}
	var b strings.Builder
	for _, x := range all {
		run := "stopped"
		if s.heldAlive(x.ID) {
			run = "running"
		}
		fmt.Fprintf(&b, "%s\t%s\t%s\t%s\t%s\n", heldName(x), x.ID, x.Agent, x.State, run)
	}
	writeText(w, http.StatusOK, b.String())
}

// apiHeldResume starts again every held agent that should run here and does
// not, as after a reboot ('iwork resurrect'). With dry=1 it only says which.
func (s *Server) apiHeldResume(w http.ResponseWriter, r *http.Request) {
	s.heldEach(w, r, func(ctx context.Context, x Session, alive bool) string {
		if alive {
			return ""
		}
		if r.FormValue("dry") == "1" {
			return "would start it again"
		}
		if err := s.resumeHeld(ctx, x.ID); err != nil {
			return "could not start it again: " + err.Error()
		}
		return "started again"
	})
}

// apiHeldRestart restarts the running held agents on their conversations, so
// they run on an updated Claude Code ('iwork update-agents'). One at work is
// left alone unless busy=1.
func (s *Server) apiHeldRestart(w http.ResponseWriter, r *http.Request) {
	s.heldEach(w, r, func(ctx context.Context, x Session, alive bool) string {
		switch {
		case !alive:
			return ""
		case x.State == "working" && r.FormValue("busy") != "1":
			return "working right now, left alone"
		case r.FormValue("dry") == "1":
			return "would restart"
		}
		if err := s.holdCall(ctx, x.ID, holdIn{Type: "stop"}); err != nil {
			return "could not stop it: " + err.Error()
		}
		for i := 0; i < 100 && s.heldAlive(x.ID); i++ {
			time.Sleep(100 * time.Millisecond)
		}
		if err := s.resumeHeld(ctx, x.ID); err != nil {
			return "stopped, but could not start it again: " + err.Error()
		}
		return "restarted"
	})
}

func (s *Server) heldEach(w http.ResponseWriter, r *http.Request, do func(context.Context, Session, bool) string) {
	all, err := s.store.currentHeld(r.Context())
	if err != nil {
		fail(w, err, "held agents")
		return
	}
	ctx := context.WithoutCancel(r.Context())
	var b strings.Builder
	for _, x := range all {
		if out := do(ctx, x, s.heldAlive(x.ID)); out != "" {
			fmt.Fprintf(&b, "%s\t%s\n", heldName(x), out)
		}
	}
	writeText(w, http.StatusOK, b.String())
}

func (s *Server) writeHeldRecord(id string, st heldStart) {
	if b, err := json.Marshal(st); err == nil {
		_ = os.WriteFile(filepath.Join(s.config.HeldDir, id+".json"), b, 0o600)
	}
}

func (s *Server) readHeldRecord(id string) (heldStart, error) {
	var st heldStart
	b, err := os.ReadFile(filepath.Join(s.config.HeldDir, id+".json"))
	if err != nil {
		return st, fmt.Errorf("iwork has no record of how it started %s", id)
	}
	return st, json.Unmarshal(b, &st)
}

// registerHeld records a held session against its task or its project's
// master, unless it is known already.
func (s *Server) registerHeld(ctx context.Context, id string, st heldStart, transcript string) {
	reg := NewSession{ID: id, Agent: cmp.Or(st.Agent, "claude"), Pane: heldPane, Transcript: transcript}
	switch {
	case st.Task != "":
		reg.Role, reg.TaskID = "task", st.Task
	case st.Plan > 0:
		reg.Role, reg.ProjectID, reg.PlanID = "project", st.Project, st.Plan
	case st.Project != "":
		reg.Role, reg.ProjectID = "master", st.Project
	default:
		return
	}
	if !s.store.SessionExists(ctx, id) {
		_ = s.store.StartSession(ctx, reg)
	}
}

// knowCodexThread learns a Codex agent's session id from its holder: the
// session is registered by it, with its transcript, and resuming goes by it.
func (s *Server) knowCodexThread(holderID, thread string) {
	if !heldIDRe.MatchString(thread) {
		return
	}
	st, err := s.readHeldRecord(holderID)
	if err != nil {
		return
	}
	s.writeHeldRecord(thread, st)
	transcript := ""
	if files, _ := filepath.Glob(filepath.Join(s.config.CodexDir, "*", "*", "*", "rollout-*"+thread+".jsonl")); len(files) > 0 {
		transcript = files[len(files)-1]
	}
	s.registerHeld(context.Background(), thread, st, transcript)
	s.watchHeld(thread)
}
