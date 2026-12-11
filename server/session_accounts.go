package main

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Which account a session runs under is observed, never chosen: a turn counts
// for whoever its machine's CLI is logged in to when it starts. Nothing is
// decided from it, so logging out and in moves a session by itself.

// SessionAccount is one stretch of a session's turns under one account.
type SessionAccount struct {
	Account, Email, Org, ServerName, Since string
}

// noteTurn records the account a turn that starts now runs under.
func (s *Store) noteTurn(ctx context.Context, id string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		var agent string
		err := tx.QueryRowContext(ctx, `SELECT agent FROM sessions WHERE id = ? AND server_id = ?`, id, s.Self).Scan(&agent)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var account, home string
		err = tx.QueryRowContext(ctx, `SELECT account, home FROM agent_logins WHERE server_id = ? AND agent = ? ORDER BY checked_at DESC LIMIT 1`, s.Self, agent).Scan(&account, &home)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		now := s.at()
		// Seen logged out, it is logged in again by now: the turn is noted on the
		// row there is, and moveTurns puts it right at the next check.
		res, err := tx.ExecContext(ctx, `UPDATE session_accounts SET last_turn_at = ?
			WHERE id = (SELECT max(id) FROM session_accounts WHERE session_id = ?) AND (? = '' OR (account = ? AND server_id = ? AND home = ?))`,
			now, id, account, account, s.Self, home)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 || account == "" {
			return nil
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO session_accounts(session_id, server_id, home, account, since, last_turn_at) VALUES (?, ?, ?, ?, ?, ?)`,
			id, s.Self, home, account, now, now)
		return err
	})
}

// moveTurns puts the turns started since the login changed, which were noted
// before iwork saw the change, on the new account.
func (s *Store) moveTurns(ctx context.Context, l agentLogin) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO session_accounts(session_id, server_id, home, account, since, last_turn_at)
		SELECT a.session_id, a.server_id, ?, ?, a.last_turn_at, a.last_turn_at FROM session_accounts a JOIN sessions x ON x.id = a.session_id
		WHERE x.agent = ? AND a.server_id = ? AND a.account <> ? AND a.last_turn_at >= ?
			AND a.id = (SELECT max(id) FROM session_accounts WHERE session_id = a.session_id)`,
		l.Home, l.Account, l.Agent, s.Self, l.Account, l.Since.UTC().Format(time.RFC3339))
	return err
}

// SessionAccounts are the accounts a session has run under, the newest first.
func (s *Store) SessionAccounts(ctx context.Context, id string) ([]SessionAccount, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT a.account, coalesce(nullif(c.email, ''), a.account), coalesce(c.org, ''), coalesce(sv.name, ''), a.since
		FROM session_accounts a JOIN sessions x ON x.id = a.session_id LEFT JOIN agent_accounts c ON c.agent = x.agent AND c.account = a.account
		LEFT JOIN servers sv ON sv.id = a.server_id WHERE a.session_id = ? ORDER BY a.id DESC`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SessionAccount
	for rows.Next() {
		var a SessionAccount
		if err := rows.Scan(&a.Account, &a.Email, &a.Org, &a.ServerName, &a.Since); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// accountAgents counts the live agents by the account of their last turn, and
// lists those behind: no turn since their machine's login changed.
func (s *Store) accountAgents(ctx context.Context) (on map[string]int, behind []Session) {
	ss, _ := s.LiveSessions(ctx, SessionFilter{})
	on = map[string]int{}
	for _, x := range ss {
		switch {
		case x.Behind:
			behind = append(behind, x)
		case x.Account != "":
			on[usageKey(x.Agent, x.Account)]++
		}
	}
	return on, behind
}

// Where names the session by what it works on.
func (x Session) Where() string {
	return targetName(deliveryTarget{Role: x.Role, TaskName: x.TaskName, ProjectName: x.ProjectName})
}
