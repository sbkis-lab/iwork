-- compatible-with: 4
-- What each server's external tools (gh, the iwork CLI, and any added later)
-- are doing: a status row per server and tool, and a bounded log of recent
-- calls. Only additions; a v4 server never reads or writes them.

-- state: ok, retrying (the last call failed), failing (failures have lasted),
-- off (turned off or not set up; reason says which, fix what to do).
CREATE TABLE tool_status (
	server_id     TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
	tool          TEXT NOT NULL,
	state         TEXT NOT NULL CHECK (state IN ('ok', 'retrying', 'failing', 'off')),
	reason        TEXT NOT NULL DEFAULT '',
	fix           TEXT NOT NULL DEFAULT '',
	about         TEXT NOT NULL DEFAULT '',
	account       TEXT NOT NULL DEFAULT '',
	schedule      TEXT NOT NULL DEFAULT '',
	last_ok_at    TEXT,
	last_error_at TEXT,
	last_error    TEXT NOT NULL DEFAULT '',
	failures      INTEGER NOT NULL DEFAULT 0,
	failing_since TEXT,
	updated_at    TEXT NOT NULL,
	PRIMARY KEY (server_id, tool)
);

-- Pruned to the newest few hundred per server and tool as calls are recorded.
CREATE TABLE tool_calls (
	id          INTEGER PRIMARY KEY,
	server_id   TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
	tool        TEXT NOT NULL,
	op          TEXT NOT NULL,
	started_at  TEXT NOT NULL,
	duration_ms INTEGER NOT NULL,
	ok          INTEGER NOT NULL,
	error       TEXT NOT NULL DEFAULT ''
);
CREATE INDEX tool_calls_recent ON tool_calls(server_id, tool, id);
