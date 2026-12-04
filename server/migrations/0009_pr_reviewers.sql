-- compatible-with: 8
-- Who a pull request asks for review and what each reviewer last did on it,
-- as the sync saw them: one row per reviewer login, written whole with the PR.
-- "Waiting for review" is worked out per reader, against the gh login of the
-- machine reading, so nothing here says whose review it is. A v8 server leaves
-- the new table as it was.
--
-- The templates table is rebuilt, as 0008 rebuilt sessions, only to widen its
-- name CHECK with 'assistant', the template of the assistant on Now; every
-- column, index and row is kept, in their order. A v8 server never writes one.
CREATE TABLE pr_reviewers (
	repo         TEXT NOT NULL COLLATE NOCASE,
	number       INTEGER NOT NULL,
	login        TEXT NOT NULL COLLATE NOCASE,
	requested    INTEGER NOT NULL DEFAULT 0,
	requested_at TEXT,
	state        TEXT CHECK (state IN ('approved', 'changes_requested', 'commented', 'dismissed')),
	reviewed_at  TEXT,
	PRIMARY KEY (repo, number, login),
	FOREIGN KEY (repo, number) REFERENCES pull_requests(repo, number) ON DELETE CASCADE
);
CREATE INDEX pr_reviewers_asked ON pr_reviewers(login) WHERE requested = 1;

CREATE TABLE templates_new (
	name       TEXT NOT NULL CHECK (name IN ('task-context', 'project-context',
	                                         'task-session', 'master-session', 'agent-guide', 'assistant')),
	project_id TEXT REFERENCES projects(id) ON DELETE CASCADE,
	body       TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	updated_by TEXT REFERENCES sessions(id) ON DELETE SET NULL
);
INSERT INTO templates_new(name, project_id, body, updated_at, updated_by)
	SELECT name, project_id, body, updated_at, updated_by FROM templates ORDER BY rowid;
DROP TABLE templates;
ALTER TABLE templates_new RENAME TO templates;
CREATE UNIQUE INDEX templates_scope ON templates(name, coalesce(project_id, ''));
