-- compatible-with: 21
-- Reviews the operator does with iwork: one or more pull requests, in one or
-- more repositories, read together at fixed commits. code_review_prs holds each
-- PR at the commits its findings point into (head_oid, and base_oid, where it
-- left its base), those the master last finished reading (read_head, read_base),
-- and how the operator settled it. Findings point at code by commit, path and line; the code
-- itself is always read from git. overview is the page's first half, as JSON.
-- code_review_runs is each agent turn; code_review_notes the conversation with
-- the review's master. (pr_reviews is something else: the triage of comments
-- others leave on the operator's PRs.)
CREATE TABLE code_reviews (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	title        TEXT NOT NULL,
	state        TEXT NOT NULL CHECK (state IN ('queued','preparing','reading','checking','ready','failed','submitted','closed')),
	note         TEXT NOT NULL DEFAULT '',
	overview     TEXT NOT NULL DEFAULT '{}',
	started_by   TEXT NOT NULL DEFAULT 'operator',
	server_id    TEXT NOT NULL REFERENCES servers(id),
	created_at   TEXT NOT NULL,
	updated_at   TEXT NOT NULL,
	ready_at     TEXT,
	submitted_at TEXT,
	closed_at    TEXT
);
CREATE INDEX code_reviews_open ON code_reviews(state, created_at);

CREATE TABLE code_review_prs (
	review_id  INTEGER NOT NULL REFERENCES code_reviews(id) ON DELETE CASCADE,
	position   INTEGER NOT NULL,
	repo       TEXT NOT NULL,
	number     INTEGER NOT NULL,
	title      TEXT NOT NULL DEFAULT '',
	body       TEXT NOT NULL DEFAULT '',
	author     TEXT NOT NULL DEFAULT '',
	own        INTEGER NOT NULL DEFAULT 0,
	base_ref   TEXT NOT NULL DEFAULT '',
	base_oid   TEXT NOT NULL DEFAULT '',
	head_oid   TEXT NOT NULL DEFAULT '',
	read_base  TEXT NOT NULL DEFAULT '',
	read_head  TEXT NOT NULL DEFAULT '',
	verdict    TEXT NOT NULL DEFAULT '' CHECK (verdict IN ('', 'approve', 'comment', 'changes', 'agent', 'skip')),
	summary    TEXT NOT NULL DEFAULT '',
	post_state TEXT NOT NULL DEFAULT '' CHECK (post_state IN ('', 'posting', 'posted', 'unsure')),
	post_note  TEXT NOT NULL DEFAULT '',
	post_url   TEXT NOT NULL DEFAULT '',
	tried_at   TEXT NOT NULL DEFAULT '',
	posted_at  TEXT,
	PRIMARY KEY (review_id, repo, number)
);
CREATE INDEX code_review_prs_pr ON code_review_prs(repo, number);

CREATE TABLE code_review_findings (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	review_id  INTEGER NOT NULL REFERENCES code_reviews(id) ON DELETE CASCADE,
	num        INTEGER NOT NULL,
	source     TEXT NOT NULL CHECK (source IN ('master','finder','operator')),
	area       TEXT NOT NULL DEFAULT '',
	severity   TEXT NOT NULL DEFAULT '',
	tags       TEXT NOT NULL DEFAULT '[]',
	title      TEXT NOT NULL,
	why        TEXT NOT NULL DEFAULT '',
	if_merged  TEXT NOT NULL DEFAULT '',
	relation   TEXT NOT NULL DEFAULT '',
	evidence   TEXT NOT NULL DEFAULT '[]',
	repo       TEXT NOT NULL DEFAULT '',
	number     INTEGER NOT NULL DEFAULT 0,
	path       TEXT NOT NULL DEFAULT '',
	line       INTEGER NOT NULL DEFAULT 0,
	old_side   INTEGER NOT NULL DEFAULT 0,
	comment    TEXT NOT NULL DEFAULT '',
	edited     INTEGER NOT NULL DEFAULT 0,
	state      TEXT NOT NULL DEFAULT 'open' CHECK (state IN ('open','picked','dismissed','withdrawn')),
	stale      TEXT NOT NULL DEFAULT '',
	posted_at  TEXT,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE UNIQUE INDEX code_review_findings_num ON code_review_findings(review_id, source = 'operator', num);

CREATE TABLE code_review_notes (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	review_id  INTEGER NOT NULL REFERENCES code_reviews(id) ON DELETE CASCADE,
	role       TEXT NOT NULL CHECK (role IN ('operator','master','iwork')),
	text       TEXT NOT NULL,
	state      TEXT NOT NULL DEFAULT '' CHECK (state IN ('', 'waiting')),
	created_at TEXT NOT NULL
);
CREATE INDEX code_review_notes_review ON code_review_notes(review_id, id);

CREATE TABLE code_review_runs (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	review_id   INTEGER NOT NULL REFERENCES code_reviews(id) ON DELETE CASCADE,
	role        TEXT NOT NULL CHECK (role IN ('master','finder')),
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
CREATE INDEX code_review_runs_review ON code_review_runs(review_id, id);

INSERT OR IGNORE INTO agent_types(slug, name, description, instructions, agent, model, effort, access, knowledge, answer_format, limits, builtin, created_at, updated_at)
	VALUES('review-master', 'Review master', 'Reads the pull requests of a review, writes its overview and the findings about its foundation, and is the one you talk to in it.', 'You review a change for the operator the way a senior engineer would: foundation first. A flaw in one method does not matter if a different model or an existing one would remove the method.

- Look at the data model before the code on top of it. For each new model, table, service or helper, search the repository for one that already does the job, or would with a small change.
- Say what a change means for people who use the product and for data that already exists.
- Behaviour that was decided before is worth flagging when it changes, even if the new behaviour may be right. Look up the history of lines that were removed or rewritten.
- Check what is behind a feature flag and what is not: routes, screens, jobs, event consumers.
- Style, naming and formatting are not findings.', 'claude', 'claude-opus-5-5', 'high', 'read-only', '{}', 'free', '{}', 1, '2026-12-06T00:00:00Z', '2026-12-06T00:00:00Z');
INSERT OR IGNORE INTO agent_types(slug, name, description, instructions, agent, model, effort, access, knowledge, answer_format, limits, builtin, created_at, updated_at)
	VALUES('review-finder', 'Review bug finder', 'Reads the same pull requests beside the review master and looks for bugs, regressions, promises the code does not keep and mismatches between repositories.', 'You look for what is wrong in a change: bugs, regressions, and promises the code does not keep.

- Take each thing the pull request says it does and follow it through the code for the different kinds of user, state and input: the case that is not handled is the finding.
- Follow values across the boundary between repositories: names, types, units, nullability, enum values.
- Follow failure: a retry, a duplicate event, a missing row, two requests at once, a job that runs again.
- A changed or deleted test assertion is behaviour that changed. Check that it was meant to.
- Report only what you traced to the line that causes it. Style and naming are not findings.', 'claude', 'claude-sonnet-5-5', 'high', 'read-only', '{}', 'free', '{}', 1, '2026-12-06T00:00:00Z', '2026-12-06T00:00:00Z');
