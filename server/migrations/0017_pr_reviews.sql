-- compatible-with: 16
-- PR review triage. pr_watch is when this database started watching a PR's
-- comments: those older are history, not news. pr_comments holds every
-- comment, review and inline note seen, by GitHub's id; skipped says why one is
-- not triaged (history, the operator's own, an approval with nothing to say).
-- pr_reviews is one batch: the comments that landed together, collected until
-- they go quiet, triaged by a headless agent into a document, then handed to
-- the task's executor as a message.
CREATE TABLE pr_watch (
	repo       TEXT NOT NULL,
	number     INTEGER NOT NULL,
	since      TEXT NOT NULL,
	polled_at  TEXT,
	PRIMARY KEY (repo, number)
);

CREATE TABLE pr_reviews (
	id           INTEGER PRIMARY KEY,
	task_id      TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	repo         TEXT NOT NULL,
	number       INTEGER NOT NULL,
	head_oid     TEXT NOT NULL DEFAULT '',
	state        TEXT NOT NULL CHECK (state IN ('collecting','triaging','ready','delivering','delivered','held','failed','dropped')),
	agent_type   TEXT NOT NULL DEFAULT '',
	model        TEXT NOT NULL DEFAULT '',
	effort       TEXT NOT NULL DEFAULT '',
	doc_path     TEXT NOT NULL DEFAULT '',
	summary      TEXT NOT NULL DEFAULT '',
	fix          INTEGER NOT NULL DEFAULT 0,
	decline      INTEGER NOT NULL DEFAULT 0,
	escalate     INTEGER NOT NULL DEFAULT 0,
	escalations  TEXT NOT NULL DEFAULT '[]',
	note         TEXT NOT NULL DEFAULT '',
	attempts     INTEGER NOT NULL DEFAULT 0,
	cost_usd     REAL,
	duration_ms  INTEGER,
	session_id   TEXT REFERENCES sessions(id) ON DELETE SET NULL,
	message_id   INTEGER REFERENCES session_messages(id) ON DELETE SET NULL,
	created_at   TEXT NOT NULL,
	last_comment TEXT NOT NULL,
	started_at   TEXT,
	finished_at  TEXT,
	delivered_at TEXT,
	updated_at   TEXT NOT NULL
);
CREATE INDEX pr_reviews_task ON pr_reviews(task_id, created_at);
CREATE INDEX pr_reviews_open ON pr_reviews(state) WHERE state IN ('collecting','triaging','ready','delivering','held');

CREATE TABLE pr_comments (
	id         TEXT PRIMARY KEY,
	repo       TEXT NOT NULL,
	number     INTEGER NOT NULL,
	kind       TEXT NOT NULL CHECK (kind IN ('review','inline','comment')),
	author     TEXT NOT NULL,
	bot        INTEGER NOT NULL DEFAULT 0,
	body       TEXT NOT NULL,
	url        TEXT NOT NULL DEFAULT '',
	path       TEXT NOT NULL DEFAULT '',
	line       INTEGER,
	commit_oid TEXT NOT NULL DEFAULT '',
	state      TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	seen_at    TEXT NOT NULL,
	skipped    TEXT NOT NULL DEFAULT '',
	review_id  INTEGER REFERENCES pr_reviews(id) ON DELETE SET NULL
);
CREATE INDEX pr_comments_pr ON pr_comments(repo, number, created_at);
CREATE INDEX pr_comments_review ON pr_comments(review_id);
