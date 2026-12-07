package main

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// 'iworkd hold' runs one agent without a terminal: Claude Code in print mode,
// taking its messages on stdin and asking its host for every permission. The
// holder is that host. It lives apart from the server, so an agent outlives a
// restart of iworkd, and it is reached on a Unix socket only the operator can
// open. One JSON object a line both ways; see holdIn and holdOut.

// holdIn is what the server sends a holder.
type holdIn struct {
	Type  string `json:"type"` // message, interrupt, permission, stop
	Text  string `json:"text,omitempty"`
	ID    string `json:"id,omitempty"`
	Allow bool   `json:"allow,omitempty"`
	// Always takes Claude's own suggestion with the yes, such as accepting
	// edits for the rest of the session.
	Always  bool   `json:"always,omitempty"`
	Message string `json:"message,omitempty"`
}

// holdOut is what a holder tells the server.
type holdOut struct {
	Type string `json:"type"` // hello, thread, permission, answered, working, idle, exited
	// Thread is a Codex agent's own session id, once Codex has given it.
	Thread  string           `json:"thread,omitempty"`
	Session string           `json:"session,omitempty"`
	Running bool             `json:"running,omitempty"`
	Working bool             `json:"working,omitempty"`
	Pending []holdPermission `json:"pending,omitempty"`
	Perm    *holdPermission  `json:"permission,omitempty"`
	ID      string           `json:"id,omitempty"`
	Error   string           `json:"error,omitempty"`
}

// holdPermission is a tool call Claude waits on the operator for.
type holdPermission struct {
	ID          string          `json:"id"`
	Tool        string          `json:"tool"`
	Description string          `json:"description,omitempty"`
	Input       json.RawMessage `json:"input"`
	At          string          `json:"at"`
	// Suggestions are the permission updates Claude offers with the request.
	Suggestions json.RawMessage `json:"suggestions,omitempty"`
}

type holder struct {
	// agent is claude or codex; bin is its command.
	session, dir, socket, agent, bin string
	args                             []string
	// thread is Codex's id for the conversation, known after its first turn;
	// queue holds the messages that came while a Codex turn ran.
	thread string
	queue  []string
	// turning is a Codex turn running or about to; stopping is the holder on
	// its way out, which starts no more.
	turning, stopping bool
	// idle is how long Claude may sit with nothing to do before it is ended;
	// the next message starts it again. Zero keeps it.
	idle   time.Duration
	active time.Time

	mu sync.Mutex
	// startMu keeps two messages that find Claude gone from starting two.
	startMu sync.Mutex
	// wmu orders writes to Claude's input apart from mu, so a full pipe never
	// holds up the reader that would empty Claude's output.
	wmu      sync.Mutex
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	started  bool
	working  bool
	pending  []holdPermission
	clients  map[net.Conn]*json.Encoder
	sequence int
}

func cmdHold(args []string) error {
	h, prompt, err := holdFromArgs(args)
	if err != nil {
		return err
	}
	// A session of its own: closing the terminal or stopping iworkd must not
	// take the agent with it.
	_, _ = syscall.Setsid()
	return h.run(prompt)
}

func holdFromArgs(args []string) (*holder, string, error) {
	fs := flag.NewFlagSet("hold", flag.ContinueOnError)
	session := fs.String("session", "", "the Claude session id")
	dir := fs.String("dir", "", "the folder the agent works in")
	socket := fs.String("socket", "", "the Unix socket to listen on")
	agent := fs.String("agent", "claude", "claude or codex")
	bin := fs.String("bin", "", "the agent's command; its name by default")
	resume := fs.Bool("resume", false, "the session exists: go on with it")
	idle := fs.Duration("idle", 30*time.Minute, "end Claude after this long with nothing to do; 0 never")
	promptFile := fs.String("prompt-file", "", "the first message, from a file that is removed once read")
	if err := fs.Parse(args); err != nil {
		return nil, "", err
	}
	if *session == "" || *dir == "" || *socket == "" {
		return nil, "", errors.New("hold needs --session, --dir and --socket")
	}
	prompt := ""
	if *promptFile != "" {
		b, err := os.ReadFile(*promptFile)
		_ = os.Remove(*promptFile)
		if err != nil {
			return nil, "", err
		}
		prompt = string(b)
	}
	if *agent != "claude" && *agent != "codex" {
		return nil, "", fmt.Errorf("hold runs claude or codex, not %s", *agent)
	}
	h := newHolder(*session, *dir, *socket, *agent, cmp.Or(*bin, *agent), fs.Args(), *resume)
	h.idle = *idle
	return h, prompt, nil
}

func newHolder(session, dir, socket, agent, bin string, args []string, resume bool) *holder {
	h := &holder{session: session, dir: dir, socket: socket, agent: agent, bin: bin, args: args, started: resume, clients: map[net.Conn]*json.Encoder{}}
	if agent == "codex" && resume {
		h.thread = session
	}
	return h
}

// run serves the socket until the holder is told to stop.
func (h *holder) run(prompt string) error {
	ln, err := h.listen()
	if err != nil {
		return err
	}
	defer os.Remove(h.socket)
	if err := h.start(); err != nil {
		return err
	}
	if prompt != "" {
		if err := h.send(prompt); err != nil {
			h.stop()
			return err
		}
	}
	tick := time.NewTicker(time.Minute)
	done := make(chan struct{})
	defer func() { tick.Stop(); close(done) }()
	go func() {
		for {
			select {
			case now := <-tick.C:
				h.idleCheck(now)
			case <-done:
				return
			}
		}
	}()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sig
		h.stop()
		ln.Close()
	}()
	for {
		c, err := ln.Accept()
		if err != nil {
			return nil
		}
		go h.serve(c, ln)
	}
}

func ownedByMe(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}

func (h *holder) listen() (net.Listener, error) {
	if len(h.socket) > 100 {
		return nil, fmt.Errorf("the socket path is too long for a Unix socket: %s", h.socket)
	}
	if err := os.MkdirAll(filepath.Dir(h.socket), 0o700); err != nil {
		return nil, err
	}
	// The folder may be under /tmp, where anyone could have made it first.
	if fi, err := os.Stat(filepath.Dir(h.socket)); err != nil || fi.Mode().Perm()&0o077 != 0 || !ownedByMe(fi) {
		return nil, fmt.Errorf("%s must be a folder only you can open", filepath.Dir(h.socket))
	}
	// A socket left by a holder that died is in the way; one that answers is a
	// holder still running, which this one must not take over.
	if c, err := net.Dial("unix", h.socket); err == nil {
		c.Close()
		return nil, fmt.Errorf("a holder already runs for session %s", h.session)
	}
	_ = os.Remove(h.socket)
	old := syscall.Umask(0o077)
	ln, err := net.Listen("unix", h.socket)
	syscall.Umask(old)
	return ln, err
}

// start runs Claude: a new session the first time, the same one after. Codex
// runs one process a turn, started by send.
func (h *holder) start() error {
	if h.agent == "codex" {
		return nil
	}
	args := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--permission-prompt-tool", "stdio"}
	args = append(args, h.args...)
	if h.started {
		args = append(args, "--resume", h.session)
	} else {
		args = append(args, "--session-id", h.session)
	}
	cmd := exec.Command(h.bin, args...)
	cmd.Dir = h.dir
	// The session's own id, so the hooks register this one as held and not
	// another Claude its tools start.
	cmd.Env = append(os.Environ(), "IWORK_HELD="+h.session)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	h.mu.Lock()
	h.cmd, h.stdin, h.started, h.active = cmd, in, true, time.Now()
	h.mu.Unlock()
	go h.read(cmd, out)
	return h.write(map[string]any{"type": "control_request", "request_id": h.nextID(), "request": map[string]any{"subtype": "initialize"}})
}

func (h *holder) nextID() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sequence++
	return fmt.Sprintf("iwork-%d", h.sequence)
}

func (h *holder) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	h.mu.Lock()
	in := h.stdin
	h.mu.Unlock()
	if in == nil {
		return errors.New("the agent is not running")
	}
	h.wmu.Lock()
	defer h.wmu.Unlock()
	_, err = in.Write(append(b, '\n'))
	return err
}

func (h *holder) send(text string) error {
	if h.agent == "codex" {
		return h.sendCodex(text)
	}
	// startMu also keeps the idle stop from ending Claude under this message.
	h.startMu.Lock()
	defer h.startMu.Unlock()
	h.mu.Lock()
	running := h.cmd != nil
	h.mu.Unlock()
	if !running {
		if err := h.start(); err != nil {
			return err
		}
	}
	h.mu.Lock()
	h.active = time.Now()
	h.mu.Unlock()
	err := h.write(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": text}, "parent_tool_use_id": nil, "session_id": h.session})
	if err == nil {
		h.mu.Lock()
		h.working = true
		h.mu.Unlock()
		h.tell(holdOut{Type: "working"})
	}
	return err
}

// read follows Claude's output for what the server needs: permission
// requests and the end of each turn. The transcript itself is in Claude's own
// session file, which iwork already reads.
func (h *holder) read(cmd *exec.Cmd, out io.Reader) {
	r := bufio.NewReaderSize(out, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			h.line(line)
		}
		if err != nil {
			break
		}
	}
	err := cmd.Wait()
	h.mu.Lock()
	if h.cmd == cmd {
		h.cmd, h.stdin, h.working, h.pending = nil, nil, false, nil
	}
	h.mu.Unlock()
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	h.tell(holdOut{Type: "exited", Error: msg})
}

// idleCheck ends a Claude that has sat with nothing to do for too long: no
// turn, no question waiting. It costs memory while it waits; its conversation
// is not lost.
func (h *holder) idleCheck(now time.Time) {
	h.startMu.Lock()
	defer h.startMu.Unlock()
	h.mu.Lock()
	quiet := h.idle > 0 && h.cmd != nil && h.stdin != nil && !h.working && len(h.pending) == 0 && now.Sub(h.active) > h.idle
	h.mu.Unlock()
	if quiet {
		h.stop()
	}
}

func (h *holder) line(b []byte) {
	h.mu.Lock()
	h.active = time.Now()
	h.mu.Unlock()
	var m struct {
		Type      string `json:"type"`
		RequestID string `json:"request_id"`
		Request   struct {
			Subtype     string          `json:"subtype"`
			ToolName    string          `json:"tool_name"`
			Description string          `json:"description"`
			Input       json.RawMessage `json:"input"`
			Suggestions json.RawMessage `json:"permission_suggestions"`
		} `json:"request"`
	}
	if json.Unmarshal(b, &m) != nil {
		return
	}
	switch {
	case m.Type == "control_request" && m.Request.Subtype == "can_use_tool":
		p := holdPermission{ID: m.RequestID, Tool: m.Request.ToolName, Description: m.Request.Description, Input: m.Request.Input, Suggestions: m.Request.Suggestions, At: time.Now().UTC().Format(time.RFC3339)}
		h.mu.Lock()
		h.pending = append(h.pending, p)
		h.mu.Unlock()
		h.tell(holdOut{Type: "permission", Perm: &p})
	case m.Type == "control_cancel_request":
		// Claude no longer waits for it, after an interrupt for one.
		if h.drop(m.RequestID) {
			h.tell(holdOut{Type: "answered", ID: m.RequestID})
		}
	case m.Type == "control_request":
		// Nothing else is offered to Claude, so nothing else is answered yes.
		_ = h.write(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "error", "request_id": m.RequestID, "error": "iwork does not handle " + m.Request.Subtype}})
	case m.Type == "result":
		h.mu.Lock()
		h.working = false
		void := h.pending
		h.pending = nil
		h.mu.Unlock()
		for _, p := range void {
			h.tell(holdOut{Type: "answered", ID: p.ID})
		}
		h.tell(holdOut{Type: "idle"})
	}
}

// drop takes a request off the waiting list and says whether it was there.
func (h *holder) drop(id string) bool {
	_, ok := h.take(id)
	return ok
}

func (h *holder) take(id string) (holdPermission, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i, p := range h.pending {
		if p.ID == id {
			h.pending = append(h.pending[:i:i], h.pending[i+1:]...)
			return p, true
		}
	}
	return holdPermission{}, false
}

// answer settles a permission request; the input goes back unchanged. It is
// taken off the list first, so a second answer to it finds nothing to answer.
func (h *holder) answer(id string, allow, always bool, message string) error {
	p, ok := h.take(id)
	if !ok {
		return fmt.Errorf("no permission request %s is waiting", id)
	}
	input := p.Input
	if len(input) == 0 || string(input) == "null" {
		input = json.RawMessage("{}")
	}
	resp := map[string]any{"behavior": "deny", "message": message}
	if allow {
		resp = map[string]any{"behavior": "allow", "updatedInput": input}
		if always && len(p.Suggestions) > 0 && string(p.Suggestions) != "null" {
			resp["updatedPermissions"] = p.Suggestions
		}
	}
	if err := h.write(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": id, "response": resp}}); err != nil {
		h.mu.Lock()
		h.pending = append(h.pending, p)
		h.mu.Unlock()
		return err
	}
	h.tell(holdOut{Type: "answered", ID: id})
	return nil
}

func (h *holder) interrupt() error {
	if h.agent == "codex" {
		h.mu.Lock()
		cmd := h.cmd
		h.queue = nil
		h.mu.Unlock()
		if cmd == nil {
			return errors.New("it is not in the middle of a turn")
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGINT)
	}
	return h.write(map[string]any{"type": "control_request", "request_id": h.nextID(), "request": map[string]any{"subtype": "interrupt"}})
}

// stop ends Claude: its input closes, and it is killed if it does not go. A
// Codex turn is interrupted.
func (h *holder) stop() {
	h.mu.Lock()
	cmd, in, thread := h.cmd, h.stdin, h.thread
	h.queue = nil
	if h.agent == "codex" {
		h.stopping = true
	}
	h.mu.Unlock()
	if thread != "" && thread != h.session {
		link := filepath.Join(filepath.Dir(h.socket), thread+".sock")
		if t, err := os.Readlink(link); err == nil && t == filepath.Base(h.socket) {
			_ = os.Remove(link)
		}
	}
	if cmd == nil {
		return
	}
	if in == nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGINT)
		time.Sleep(2 * time.Second)
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		return
	}
	in.Close()
	done := make(chan struct{})
	go func() {
		for {
			h.mu.Lock()
			gone := h.cmd != cmd
			h.mu.Unlock()
			if gone {
				close(done)
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
	}
}

func (h *holder) tell(o holdOut) {
	o.Session = h.session
	h.mu.Lock()
	defer h.mu.Unlock()
	for c, enc := range h.clients {
		if writeLine(c, enc, o) != nil {
			c.Close()
			delete(h.clients, c)
		}
	}
}

// writeLine sends one line to a client, which gets two seconds to take it: one
// that stops reading must not hold up Claude's output.
func writeLine(c net.Conn, enc *json.Encoder, v any) error {
	_ = c.SetWriteDeadline(time.Now().Add(2 * time.Second))
	return enc.Encode(v)
}

func (h *holder) serve(c net.Conn, ln net.Listener) {
	enc := json.NewEncoder(c)
	h.mu.Lock()
	hello := holdOut{Type: "hello", Session: h.session, Thread: h.thread, Running: h.cmd != nil, Working: h.working, Pending: append([]holdPermission(nil), h.pending...)}
	err := writeLine(c, enc, hello)
	if err == nil {
		h.clients[c] = enc
	}
	h.mu.Unlock()
	if err != nil {
		c.Close()
		return
	}
	defer func() {
		h.mu.Lock()
		delete(h.clients, c)
		h.mu.Unlock()
		c.Close()
	}()
	sc := bufio.NewScanner(c)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		var in holdIn
		if json.Unmarshal(sc.Bytes(), &in) != nil {
			continue
		}
		var err error
		switch in.Type {
		case "message":
			err = h.send(in.Text)
		case "interrupt":
			err = h.interrupt()
		case "permission":
			err = h.answer(in.ID, in.Allow, in.Always, in.Message)
		case "stop":
			h.stop()
			ln.Close()
			return
		default:
			err = fmt.Errorf("unknown request %q", in.Type)
		}
		reply := holdOut{Type: "ok", ID: in.ID}
		if err != nil {
			reply = holdOut{Type: "error", ID: in.ID, Error: err.Error()}
		}
		h.mu.Lock()
		e := writeLine(c, enc, reply)
		h.mu.Unlock()
		if e != nil {
			return
		}
	}
}

// sendCodex runs a Codex turn for the message, or queues it behind the one
// that runs: 'codex exec' takes nothing more once a turn has started.
func (h *holder) sendCodex(text string) error {
	h.mu.Lock()
	if h.stopping {
		h.mu.Unlock()
		return errors.New("the agent is stopping")
	}
	if h.turning {
		h.queue = append(h.queue, text)
		h.mu.Unlock()
		return nil
	}
	h.turning = true
	h.mu.Unlock()
	if err := h.turnCodex(text); err != nil {
		h.mu.Lock()
		h.turning = false
		h.mu.Unlock()
		return err
	}
	return nil
}

// turnCodex runs one turn; turning is set. Nothing is asked of the operator:
// Codex runs in the sandbox iwork gives it and never stops for an approval,
// as it cannot show one here.
func (h *holder) turnCodex(text string) error {
	args := append([]string{"exec", "--json", "--skip-git-repo-check", "-c", `approval_policy="never"`}, h.args...)
	h.mu.Lock()
	thread := h.thread
	h.mu.Unlock()
	if thread != "" {
		args = append(args, "resume", thread)
	}
	cmd := exec.Command(h.bin, append(args, "-")...)
	cmd.Dir = h.dir
	cmd.Env = append(os.Environ(), "IWORK_HELD="+h.session, "IWORK_HELD_AGENT=codex")
	cmd.Stdin = strings.NewReader(text)
	cmd.Stderr = os.Stderr
	// A group of its own, so an interrupt reaches the commands it runs too.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	h.mu.Lock()
	h.cmd, h.working = cmd, true
	h.mu.Unlock()
	h.tell(holdOut{Type: "working"})
	go func() {
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 64<<10), 16<<20)
		for sc.Scan() {
			var e struct {
				Type     string `json:"type"`
				ThreadID string `json:"thread_id"`
			}
			if json.Unmarshal(sc.Bytes(), &e) == nil && e.Type == "thread.started" && e.ThreadID != "" {
				h.knowThread(e.ThreadID)
			}
		}
		// A line past the scanner's limit must not leave Codex blocked on a full pipe.
		_, _ = io.Copy(io.Discard, out)
		werr := cmd.Wait()
		for {
			h.mu.Lock()
			h.cmd = nil
			if h.stopping || len(h.queue) == 0 {
				h.turning, h.working, h.queue = false, false, nil
				h.mu.Unlock()
				break
			}
			next := h.queue[0]
			h.queue = h.queue[1:]
			h.mu.Unlock()
			if werr = h.turnCodex(next); werr == nil {
				return
			}
		}
		msg := ""
		if werr != nil {
			msg = werr.Error()
		}
		h.tell(holdOut{Type: "idle", Error: msg})
	}()
	return nil
}

// knowThread records Codex's id for the conversation, and makes the holder
// reachable by it too: that is the id Codex's hooks register the session by.
func (h *holder) knowThread(id string) {
	h.mu.Lock()
	known := h.thread == id
	h.thread = id
	h.mu.Unlock()
	if known || id == h.session || strings.ContainsAny(id, "/.") {
		return
	}
	link := filepath.Join(filepath.Dir(h.socket), id+".sock")
	_ = os.Remove(link)
	_ = os.Symlink(filepath.Base(h.socket), link)
	h.tell(holdOut{Type: "thread", Thread: id})
}
