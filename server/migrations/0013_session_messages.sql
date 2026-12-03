-- compatible-with: 12
-- What the operator sends an agent from the panel: the answers to its open
-- questions, typed into the agent's tmux pane by the server on the agent's
-- machine. A message waits 'queued' while the agent's turn runs and is typed
-- when it ends; it is 'delivered' once typed, and the questions it answers
-- (question_ids, a JSON array) are closed then. 'failed' keeps the error and
-- leaves the questions open: it is also what a queued message becomes when its
-- session ends first. 'dismissed' is the operator putting one away. A v12
-- server never reads or writes the table.
CREATE TABLE session_messages (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id   TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	text         TEXT NOT NULL,
	question_ids TEXT NOT NULL DEFAULT '[]',
	state        TEXT NOT NULL DEFAULT 'queued' CHECK (state IN ('queued', 'delivered', 'failed', 'dismissed')),
	error        TEXT NOT NULL DEFAULT '',
	created_at   TEXT NOT NULL,
	delivered_at TEXT
);
CREATE INDEX session_messages_session ON session_messages(session_id, state);
