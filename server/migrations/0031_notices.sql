-- compatible-with: 30
-- What others did on GitHub that the operator may want a browser notification
-- for. event_key names the event itself, so machines that sync the same PR
-- record it once.
CREATE TABLE notices (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	event_key  TEXT NOT NULL UNIQUE,
	kind       TEXT NOT NULL,
	login      TEXT NOT NULL,
	title      TEXT NOT NULL,
	body       TEXT NOT NULL DEFAULT '',
	url        TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);
