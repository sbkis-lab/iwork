package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Which account each agent CLI is logged in to, and the limits of every
// account seen. iwork keeps an identifier for an account (its email, and the
// organisation or workspace it belongs to), never a token: Claude Code says who
// is logged in through 'claude auth status', Codex through its app-server.
// There is one login for each CLI home, a CLI's config folder: the default home
// today, and a home for each account once several run side by side.

type agentLogin struct {
	Agent, Home, Account, Email, Org, Plan string
	Since                                  time.Time
}

// accountID is an account as iwork keys it: the same email in two
// organisations is two accounts, with limits of their own.
func accountID(org, email string) string {
	if org == "" || email == "" {
		return org + email
	}
	return email + "@" + org
}

// claudeLogin asks Claude Code who is logged in; it reads its own config and
// spends nothing.
func claudeLogin(ctx context.Context, bin string) (agentLogin, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "auth", "status").Output()
	var st struct {
		LoggedIn bool   `json:"loggedIn"`
		Email    string `json:"email"`
		OrgID    string `json:"orgId"`
		OrgName  string `json:"orgName"`
		Plan     string `json:"subscriptionType"`
		Home     string `json:"configDirectory"`
		Method   string `json:"authMethod"`
	}
	// Logged out exits non-zero and still says so.
	if json.Unmarshal(out, &st) != nil {
		if err == nil {
			err = errors.New("claude auth status: no answer")
		}
		return agentLogin{}, err
	}
	l := agentLogin{Agent: "claude", Home: st.Home}
	if st.LoggedIn {
		l.Account, l.Email, l.Org, l.Plan = accountID(st.OrgID, st.Email), st.Email, st.OrgName, st.Plan
		if l.Account == "" {
			l.Account = cmp.Or(st.Method, "logged in")
		}
	}
	return l, nil
}

// codexLogin asks Codex's app-server who is logged in and what is left of
// that account's limits: a short-lived server of iwork's own, spoken to over
// its standard input.
func codexLogin(ctx context.Context, bin string) (agentLogin, *AgentUsage, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "app-server")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	in, err := cmd.StdinPipe()
	if err != nil {
		return agentLogin{}, nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return agentLogin{}, nil, err
	}
	if err := cmd.Start(); err != nil {
		return agentLogin{}, nil, err
	}
	defer func() {
		cancel()
		_ = cmd.Wait()
	}()
	for _, m := range []string{
		`{"id":1,"method":"initialize","params":{"clientInfo":{"name":"iwork","version":"1"}}}`,
		`{"method":"initialized"}`,
		`{"id":2,"method":"account/read","params":{}}`,
		`{"id":3,"method":"account/rateLimits/read","params":{}}`,
	} {
		if _, err := io.WriteString(in, m+"\n"); err != nil {
			return agentLogin{}, nil, err
		}
	}
	return readCodexLogin(out)
}

func readCodexLogin(r io.Reader) (agentLogin, *AgentUsage, error) {
	type win struct {
		Used    float64 `json:"usedPercent"`
		Minutes int     `json:"windowDurationMins"`
		Resets  int64   `json:"resetsAt"`
	}
	var reply struct {
		ID     int             `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	l := agentLogin{Agent: "codex"}
	var u *AgentUsage
	got := 0
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for got < 3 && sc.Scan() {
		reply.ID, reply.Result, reply.Error = 0, nil, nil
		if json.Unmarshal(sc.Bytes(), &reply) != nil || reply.ID == 0 {
			continue
		}
		got++
		if reply.Error != nil {
			// Limits are refused to some logins (an API key); who is logged in
			// still counts.
			if reply.ID != 3 {
				return l, nil, errors.New("codex app-server: " + reply.Error.Message)
			}
			continue
		}
		switch reply.ID {
		case 1:
			var r struct {
				Home string `json:"codexHome"`
			}
			_ = json.Unmarshal(reply.Result, &r)
			l.Home = r.Home
		case 2:
			var r struct {
				Account *struct {
					Type      string `json:"type"`
					Email     string `json:"email"`
					Plan      string `json:"planType"`
					Workspace string `json:"workspaceName"`
				} `json:"account"`
				Routing struct {
					AccountID string `json:"chatgptAccountId"`
				} `json:"workspaceRouting"`
			}
			_ = json.Unmarshal(reply.Result, &r)
			if a := r.Account; a != nil {
				l.Account, l.Email, l.Org, l.Plan = accountID(r.Routing.AccountID, a.Email), a.Email, a.Workspace, a.Plan
				if l.Account == "" {
					l.Account = cmp.Or(a.Type, "logged in")
				}
			}
		case 3:
			var r struct {
				Limits *struct {
					Primary   *win    `json:"primary"`
					Secondary *win    `json:"secondary"`
					Reached   *string `json:"rateLimitReachedType"`
				} `json:"rateLimits"`
			}
			if json.Unmarshal(reply.Result, &r) == nil && r.Limits != nil {
				conv := func(w *win) *Window {
					if w == nil {
						return nil
					}
					return &Window{Used: w.Used, Minutes: w.Minutes, Resets: unixTime(w.Resets)}
				}
				u = &AgentUsage{Agent: "codex", FiveHour: conv(r.Limits.Primary), Week: conv(r.Limits.Secondary), Seen: time.Now()}
				if r.Limits.Reached != nil && *r.Limits.Reached != "" {
					u.Status = "rejected"
				}
			}
		}
	}
	if got < 3 {
		return l, nil, errors.New("codex app-server: no answer")
	}
	return l, u, nil
}

// limitsJSON is what agent_accounts.limits keeps of an account's usage.
type limitsJSON struct {
	FiveHour      *Window   `json:"five_hour,omitempty"`
	Week          *Window   `json:"week,omitempty"`
	Status        string    `json:"status,omitempty"`
	OverageInUse  bool      `json:"overage_in_use,omitempty"`
	Overage       string    `json:"overage,omitempty"`
	OverageOffWhy string    `json:"overage_off_why,omitempty"`
	OverageResets time.Time `json:"overage_resets,omitzero"`
	Seen          time.Time `json:"seen,omitzero"`
}

func (s *Store) PutAgentAccount(ctx context.Context, u AgentUsage) error {
	lj := ""
	if u.FiveHour != nil || u.Week != nil {
		b, _ := json.Marshal(limitsJSON{u.FiveHour, u.Week, u.Status, u.OverageInUse, u.Overage, u.OverageOffWhy, u.OverageResets, u.Seen})
		lj = string(b)
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO agent_accounts(agent, account, email, org, plan, limits, seen_at) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(agent, account) DO UPDATE SET
			email = CASE WHEN excluded.email = '' THEN email ELSE excluded.email END,
			org = CASE WHEN excluded.org = '' THEN org ELSE excluded.org END,
			plan = CASE WHEN excluded.plan = '' THEN plan ELSE excluded.plan END,
			limits = CASE WHEN excluded.limits = '' THEN limits ELSE excluded.limits END,
			seen_at = excluded.seen_at`,
		u.Agent, u.Account, u.Email, u.Org, u.Plan, lj, s.at())
	return err
}

func (s *Store) AgentAccounts(ctx context.Context) ([]AgentUsage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT agent, account, email, org, plan, limits FROM agent_accounts ORDER BY seen_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentUsage
	for rows.Next() {
		var u AgentUsage
		var lj string
		if err := rows.Scan(&u.Agent, &u.Account, &u.Email, &u.Org, &u.Plan, &lj); err != nil {
			return nil, err
		}
		var l limitsJSON
		if json.Unmarshal([]byte(lj), &l) == nil {
			u.FiveHour, u.Week, u.Status, u.OverageInUse, u.Overage, u.OverageOffWhy, u.OverageResets, u.Seen = l.FiveHour, l.Week, l.Status, l.OverageInUse, l.Overage, l.OverageOffWhy, l.OverageResets, l.Seen
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

type machineLogin struct {
	ServerID, ServerName string
	Checked              time.Time
	agentLogin
}

// PutAgentLogin records what a machine's CLI home is logged in to now, and
// that it was asked.
func (s *Store) PutAgentLogin(ctx context.Context, serverID string, l agentLogin) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO agent_logins(server_id, agent, home, account, since, checked_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(server_id, agent, home) DO UPDATE SET account = excluded.account, since = excluded.since, checked_at = excluded.checked_at`,
		serverID, l.Agent, l.Home, l.Account, l.Since.UTC().Format(time.RFC3339Nano), s.at())
	return err
}

func (s *Store) AgentLogins(ctx context.Context) ([]machineLogin, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT l.server_id, coalesce(sv.name, ''), l.agent, l.home, l.account, l.since, l.checked_at FROM agent_logins l LEFT JOIN servers sv ON sv.id = l.server_id ORDER BY l.checked_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []machineLogin
	for rows.Next() {
		var m machineLogin
		var since, checked string
		if err := rows.Scan(&m.ServerID, &m.ServerName, &m.Agent, &m.Home, &m.Account, &since, &checked); err != nil {
			return nil, err
		}
		m.Since, _ = time.Parse(time.RFC3339Nano, since)
		m.Checked, _ = time.Parse(time.RFC3339Nano, checked)
		out = append(out, m)
	}
	return out, rows.Err()
}

// watchAccounts checks every minute which accounts the CLIs on this machine
// are logged in to (Codex every other minute: it means starting its
// app-server), and saves the limits seen since.
func (s *Server) watchAccounts() {
	ctx := s.streams
	s.loadAccounts(ctx)
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for n := 0; ; n++ {
			if bin := cmp.Or(s.config.Assistant.Claude, "claude"); installed(bin) {
				if l, err := claudeLogin(ctx, bin); err == nil {
					s.loggedIn(ctx, l, nil)
				}
			}
			if n%2 == 0 && installed("codex") {
				if l, u, err := codexLogin(ctx, "codex"); err == nil {
					s.loggedIn(ctx, l, u)
				} else if u := readCodexUsage(s.config.CodexDir); u.Seen.After(time.Now().Add(-10 * time.Minute)) {
					// An older Codex without the app-server's account calls: its
					// newest session file, under whoever was last seen logged in.
					seeLimits("codex", "", u)
				}
			}
			s.saveLimits(ctx)
			select {
			case <-t.C:
			case <-ctx.Done():
				return
			}
		}
	}()
}

func installed(bin string) bool {
	_, err := exec.LookPath(bin)
	return err == nil
}

// loadAccounts starts from what the database holds: every account's last
// limits, and what this machine was logged in to, so a switch made while the
// server was down is still seen as one.
func (s *Server) loadAccounts(ctx context.Context) {
	us, _ := s.store.AgentAccounts(ctx)
	ls, _ := s.store.AgentLogins(ctx)
	limitsSeen.Lock()
	defer limitsSeen.Unlock()
	for _, u := range us {
		if _, ok := limitsSeen.usage[usageKey(u.Agent, u.Account)]; !ok {
			u := u
			limitsSeen.usage[usageKey(u.Agent, u.Account)] = &u
		}
	}
	for _, l := range ls {
		if l.ServerID == s.store.Self {
			limitsSeen.before[l.Agent] = l.agentLogin
			limitsSeen.checked[l.Agent] = l.Checked
			if l.Account != "" {
				limitsSeen.last[l.Agent] = l.Account
			}
		}
	}
}

// loggedIn takes what a CLI says it is logged in to now, with the limits it
// gave for that account if any. A change of account is recorded, and agents
// that stopped at the old account's limit are told to carry on.
func (s *Server) loggedIn(ctx context.Context, l agentLogin, u *AgentUsage) {
	limitsSeen.Lock()
	prev, known := limitsSeen.logins[l.Agent]
	if !known {
		prev, known = limitsSeen.before[l.Agent]
	}
	changed := !known || prev.Account != l.Account || prev.Home != l.Home
	switch {
	case !changed:
		l.Since = prev.Since
	case !limitsSeen.checked[l.Agent].IsZero():
		// The switch came some time after the last check said otherwise; a
		// run started since may be either account's, so none of them count.
		l.Since = limitsSeen.checked[l.Agent]
	default:
		l.Since = time.Now()
	}
	limitsSeen.logins[l.Agent] = l
	limitsSeen.checked[l.Agent] = time.Now()
	last := limitsSeen.last[l.Agent]
	if l.Account != "" {
		limitsSeen.last[l.Agent] = l.Account
	}
	if u != nil {
		seeLimitsLocked(l.Agent, l.Account, *u)
	}
	fresh := u == nil || !u.AtLimit()
	limitsSeen.Unlock()
	if l.Account != "" {
		_ = s.store.PutAgentAccount(ctx, AgentUsage{Agent: l.Agent, Account: l.Account, Email: l.Email, Org: l.Org, Plan: l.Plan})
	}
	_ = s.store.PutAgentLogin(ctx, s.store.Self, l)
	if changed && l.Account != "" {
		_ = s.store.moveTurns(ctx, l)
	}
	// Logging out and in again is the usual way to switch, so it is the last
	// account logged in to that counts, not the moment between.
	if changed && last != "" && l.Account != "" && last != l.Account && fresh {
		go s.nudgeAtLimit(context.WithoutCancel(ctx), l.Agent)
	}
}

// saveLimits writes the limits seen since the last time to the database.
func (s *Server) saveLimits(ctx context.Context) {
	limitsSeen.Lock()
	var us []AgentUsage
	for k := range limitsSeen.dirty {
		if u := limitsSeen.usage[k]; u != nil {
			us = append(us, *u)
		}
	}
	clear(limitsSeen.dirty)
	limitsSeen.Unlock()
	for _, u := range us {
		_ = s.store.PutAgentAccount(ctx, u)
	}
}

// nudgeAtLimit tells this machine's agents of one CLI whose last turn ended at
// a usage limit to carry on: the login moved to another account, whose limits
// are its own.
func (s *Server) nudgeAtLimit(ctx context.Context, agent string) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	rows, err := s.store.db.QueryContext(ctx, `SELECT id, coalesce(transcript, '') FROM sessions WHERE ended_at IS NULL AND agent = ? AND server_id = ?`, agent, s.store.Self)
	if err != nil {
		return
	}
	var ids []string
	for rows.Next() {
		var id, path string
		if rows.Scan(&id, &path) == nil && path != "" && stoppedAtLimit(agent, path) {
			ids = append(ids, id)
		}
	}
	rows.Close()
	name := map[string]string{"claude": "Claude", "codex": "Codex"}[agent]
	for _, id := range ids {
		_, _ = s.sendMessage(ctx, id, "The "+name+" login on this machine is now another account, so the usage limit that stopped you no longer applies. Carry on where you left off.", false)
	}
}

// stoppedAtLimit is whether a transcript's last turn ended at a usage limit,
// with nothing said to the agent since.
func stoppedAtLimit(agent, path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	start := max(fi.Size()-512<<10, 0)
	b := make([]byte, fi.Size()-start)
	if _, err := f.ReadAt(b, start); err != nil && !errors.Is(err, io.EOF) {
		return false
	}
	lines := bytes.Split(b, []byte("\n"))
	slices.Reverse(lines)
	for _, line := range lines {
		if agent == "codex" {
			var l struct {
				Type    string `json:"type"`
				Payload struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"payload"`
			}
			if json.Unmarshal(line, &l) != nil || l.Type != "event_msg" {
				continue
			}
			switch l.Payload.Type {
			case "token_count", "task_complete", "turn_complete":
				continue
			case "error":
				m := strings.ToLower(l.Payload.Message)
				return strings.Contains(m, "usage limit") || strings.Contains(m, "rate limit")
			}
			return false
		}
		var l struct {
			Type  string `json:"type"`
			Error string `json:"error"`
		}
		if json.Unmarshal(line, &l) != nil {
			continue
		}
		switch l.Type {
		case "assistant":
			return l.Error == "rate_limit"
		case "user":
			return false
		}
	}
	return false
}

// turnStarted is when a session last started working: the start of the turn a
// held agent's limits come from. Nothing known reads as long ago.
func (s *Store) turnStarted(ctx context.Context, id string) time.Time {
	var at string
	_ = s.db.QueryRowContext(ctx, `SELECT state_at FROM sessions WHERE id = ? AND state = 'working'`, id).Scan(&at)
	t, _ := time.Parse(time.RFC3339Nano, at)
	return t
}
