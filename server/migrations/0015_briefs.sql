-- compatible-with: 14
-- Briefs waiting to become a new task's BRIEF.md. The server keeps the text
-- and starts the task with 'iwork --brief-from <id>', which fetches it, so no
-- file is handed to the CLI. created_by is who wrote it (panel, assistant);
-- consumed_at is set, and the text emptied, once the CLI has stored it as the
-- task's brief. Rows older than a day are deleted. A v14 server never reads
-- or writes the table.
CREATE TABLE pending_briefs (
	id          TEXT PRIMARY KEY,
	text        TEXT NOT NULL,
	created_at  TEXT NOT NULL,
	consumed_at TEXT,
	created_by  TEXT NOT NULL DEFAULT ''
);
CREATE INDEX pending_briefs_created ON pending_briefs(created_at);
