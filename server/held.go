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
	claude := cmp.Or(s.config.Assistant.Claude, "claude")
	args := []string{"hold", "--session", id, "--dir", st.Dir, "--socket", s.heldSocket(id), "--claude", claude}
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
	s.held.mu.Lock()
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

// HeldPermissions is what a session's holder waits on the operator for.
func (s *Server) HeldPermissions(id string) []holdPermission {
	s.held.mu.Lock()
	defer s.held.mu.Unlock()
	return append([]holdPermission(nil), s.held.pending[id]...)
}

// followHeld picks up the holders that ran on while this server was down.
func (s *Server) followHeld() {
	if s.config.HeldDir == "" {
		return
	}
	socks, _ := filepath.Glob(filepath.Join(s.config.HeldDir, "*.sock"))
	for _, f := range socks {
		if id := strings.TrimSuffix(filepath.Base(f), ".sock"); s.heldAlive(id) {
			s.watchHeld(id)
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
	st := heldStart{Dir: r.FormValue("dir"), Prompt: r.FormValue("prompt"), Resume: r.FormValue("resume"), Args: r.Form["arg"], Env: heldEnv(r.Form["env"])}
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
	fmt.Fprintln(w, id)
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
	if err := s.holdCall(r.Context(), r.PathValue("id"), holdIn{Type: "permission", ID: r.FormValue("req"), Allow: allow, Message: note}); err != nil {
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
