-- compatible-with: 28
-- The accounts the agent CLIs have been logged in to, known by an identifier
-- only (email and organisation, never a token), with the limits last seen for
-- each; and which account each machine's CLI home is logged in to now. A home
-- is the CLI's config folder, so one machine can hold several logins at once.
CREATE TABLE agent_accounts (
	agent     TEXT NOT NULL,
	account   TEXT NOT NULL,
	email     TEXT NOT NULL DEFAULT '',
	org       TEXT NOT NULL DEFAULT '',
	plan      TEXT NOT NULL DEFAULT '',
	limits    TEXT NOT NULL DEFAULT '',
	seen_at   TEXT NOT NULL,
	PRIMARY KEY (agent, account)
);

CREATE TABLE agent_logins (
	server_id  TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
	agent      TEXT NOT NULL,
	home       TEXT NOT NULL,
	account    TEXT NOT NULL DEFAULT '',
	since      TEXT NOT NULL,
	checked_at TEXT NOT NULL,
	PRIMARY KEY (server_id, agent, home)
);
