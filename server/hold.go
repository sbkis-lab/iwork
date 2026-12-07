package main

import (
	"bufio"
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
	Type    string `json:"type"` // message, interrupt, permission, stop
	Text    string `json:"text,omitempty"`
	ID      string `json:"id,omitempty"`
	Allow   bool   `json:"allow,omitempty"`
	Message string `json:"message,omitempty"`
}

// holdOut is what a holder tells the server.
type holdOut struct {
	Type    string           `json:"type"` // hello, permission, answered, working, idle, exited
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
}

type holder struct {
	session, dir, socket, claude string
	args                         []string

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
	claude := fs.String("claude", "claude", "Claude Code")
	resume := fs.Bool("resume", false, "the session exists: go on with it")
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
	return newHolder(*session, *dir, *socket, *claude, fs.Args(), *resume), prompt, nil
}

func newHolder(session, dir, socket, claude string, args []string, resume bool) *holder {
	return &holder{session: session, dir: dir, socket: socket, claude: claude, args: args, started: resume, clients: map[net.Conn]*json.Encoder{}}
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

// start runs Claude: a new session the first time, the same one after.
func (h *holder) start() error {
	args := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--permission-prompt-tool", "stdio"}
	args = append(args, h.args...)
	if h.started {
		args = append(args, "--resume", h.session)
	} else {
		args = append(args, "--session-id", h.session)
	}
	cmd := exec.Command(h.claude, args...)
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
	h.cmd, h.stdin, h.started = cmd, in, true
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
	h.startMu.Lock()
	h.mu.Lock()
	running := h.cmd != nil
	h.mu.Unlock()
	if !running {
		if err := h.start(); err != nil {
			h.startMu.Unlock()
			return err
		}
	}
	h.startMu.Unlock()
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

func (h *holder) line(b []byte) {
	var m struct {
		Type      string `json:"type"`
		RequestID string `json:"request_id"`
		Request   struct {
			Subtype     string          `json:"subtype"`
			ToolName    string          `json:"tool_name"`
			Description string          `json:"description"`
			Input       json.RawMessage `json:"input"`
		} `json:"request"`
	}
	if json.Unmarshal(b, &m) != nil {
		return
	}
	switch {
	case m.Type == "control_request" && m.Request.Subtype == "can_use_tool":
		p := holdPermission{ID: m.RequestID, Tool: m.Request.ToolName, Description: m.Request.Description, Input: m.Request.Input, At: time.Now().UTC().Format(time.RFC3339)}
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
func (h *holder) answer(id string, allow bool, message string) error {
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
	return h.write(map[string]any{"type": "control_request", "request_id": h.nextID(), "request": map[string]any{"subtype": "interrupt"}})
}

// stop ends Claude: its input closes, and it is killed if it does not go.
func (h *holder) stop() {
	h.mu.Lock()
	cmd, in := h.cmd, h.stdin
	h.mu.Unlock()
	if cmd == nil {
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
	hello := holdOut{Type: "hello", Session: h.session, Running: h.cmd != nil, Working: h.working, Pending: append([]holdPermission(nil), h.pending...)}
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
			err = h.answer(in.ID, in.Allow, in.Message)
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
