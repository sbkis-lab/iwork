-- compatible-with: 29
-- The accounts a session has run under, one row for each stretch: the account
-- the CLI on its machine was logged in to when a turn started. The newest row
-- is the session's account; a login change adds a row at its next turn.
CREATE TABLE session_accounts (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id   TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	server_id    TEXT NOT NULL,
	home         TEXT NOT NULL DEFAULT '',
	account      TEXT NOT NULL,
	since        TEXT NOT NULL,
	last_turn_at TEXT NOT NULL
);
CREATE INDEX session_accounts_session ON session_accounts(session_id, id);
