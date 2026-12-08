-- compatible-with: 31
-- Review templates: the agent that leads a code review and the others that read
-- the change beside it, each with what it looks at and when it runs (body is
-- JSON). The built-in default lives in the server; a row for it is the
-- operator's edit of it. A review keeps a copy of the template it was read
-- with, empty for reviews from before templates. Runs and findings now come
-- from any agent a template names, not only the master and the bug finder, so
-- their two tables are rebuilt without that check.
CREATE TABLE review_templates (
	slug        TEXT PRIMARY KEY,
	name        TEXT NOT NULL,
	description TEXT NOT NULL DEFAULT '',
	body        TEXT NOT NULL,
	created_at  TEXT NOT NULL,
	updated_at  TEXT NOT NULL,
	updated_by  TEXT NOT NULL DEFAULT ''
);

ALTER TABLE code_reviews ADD COLUMN template TEXT NOT NULL DEFAULT '';

CREATE TABLE code_review_runs_new (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	review_id   INTEGER NOT NULL REFERENCES code_reviews(id) ON DELETE CASCADE,
	role        TEXT NOT NULL CHECK (role <> ''),
	step        TEXT NOT NULL CHECK (step IN ('read','check','chat','update')),
	agent       TEXT NOT NULL DEFAULT '',
	model       TEXT NOT NULL DEFAULT '',
	effort      TEXT NOT NULL DEFAULT '',
	session     TEXT NOT NULL DEFAULT '',
	state       TEXT NOT NULL CHECK (state IN ('running','done','failed','stopped')),
	note        TEXT NOT NULL DEFAULT '',
	cost_usd    REAL NOT NULL DEFAULT 0,
	started_at  TEXT NOT NULL,
	finished_at TEXT
);
INSERT INTO code_review_runs_new SELECT id, review_id, role, step, agent, model, effort, session, state, note, cost_usd, started_at, finished_at FROM code_review_runs;
DROP TABLE code_review_runs;
ALTER TABLE code_review_runs_new RENAME TO code_review_runs;
CREATE INDEX code_review_runs_review ON code_review_runs(review_id, id);

CREATE TABLE code_review_findings_new (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	review_id   INTEGER NOT NULL REFERENCES code_reviews(id) ON DELETE CASCADE,
	num         INTEGER NOT NULL,
	source      TEXT NOT NULL CHECK (source <> ''),
	area        TEXT NOT NULL DEFAULT '',
	severity    TEXT NOT NULL DEFAULT '',
	tags        TEXT NOT NULL DEFAULT '[]',
	title       TEXT NOT NULL,
	why         TEXT NOT NULL DEFAULT '',
	if_merged   TEXT NOT NULL DEFAULT '',
	relation    TEXT NOT NULL DEFAULT '',
	evidence    TEXT NOT NULL DEFAULT '[]',
	repo        TEXT NOT NULL DEFAULT '',
	number      INTEGER NOT NULL DEFAULT 0,
	path        TEXT NOT NULL DEFAULT '',
	line        INTEGER NOT NULL DEFAULT 0,
	old_side    INTEGER NOT NULL DEFAULT 0,
	comment     TEXT NOT NULL DEFAULT '',
	edited      INTEGER NOT NULL DEFAULT 0,
	state       TEXT NOT NULL DEFAULT 'open' CHECK (state IN ('open','picked','dismissed','withdrawn')),
	stale       TEXT NOT NULL DEFAULT '',
	posted_at   TEXT,
	created_at  TEXT NOT NULL,
	updated_at  TEXT NOT NULL,
	round       INTEGER NOT NULL DEFAULT 0,
	evidence_at TEXT NOT NULL DEFAULT '',
	outcome     TEXT NOT NULL DEFAULT '' CHECK (outcome IN ('', 'fixed', 'partly', 'not_fixed', 'disputed')),
	checked     TEXT NOT NULL DEFAULT ''
);
INSERT INTO code_review_findings_new SELECT id, review_id, num, source, area, severity, tags, title, why, if_merged, relation, evidence, repo, number, path, line, old_side, comment, edited, state, stale, posted_at, created_at, updated_at, round, evidence_at, outcome, checked FROM code_review_findings;
DROP TABLE code_review_findings;
ALTER TABLE code_review_findings_new RENAME TO code_review_findings;
CREATE UNIQUE INDEX code_review_findings_num ON code_review_findings(review_id, source = 'operator', num);
