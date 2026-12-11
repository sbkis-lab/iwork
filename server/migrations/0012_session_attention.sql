-- compatible-with: 11
-- What a session's finished turn needs from the operator, so "waiting" means an
-- agent needs them and not merely that its turn ended.
--
-- session_questions holds each question an agent has for the operator as an item
-- of its own, from iwork ask or from classifying a finished turn. It stays open
-- across turns until it is closed: answered or settled in the session (the
-- classifier saw the operator's message or what the agent did), by the agent
-- (iwork answered), from the panel, assumed answered when a new prompt arrives
-- with classification off, or dismissed when its task is closed. turn_key names
-- the turn it was asked in.
CREATE TABLE session_questions (
	id             INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id     TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	task_id        TEXT REFERENCES tasks(id) ON DELETE SET NULL,
	project_id     TEXT REFERENCES projects(id) ON DELETE SET NULL,
	text           TEXT NOT NULL,
	recommendation TEXT NOT NULL DEFAULT '',
	source         TEXT NOT NULL CHECK (source IN ('agent', 'classifier')),
	state          TEXT NOT NULL DEFAULT 'open' CHECK (state IN ('open', 'answered', 'dismissed')),
	resolution     TEXT NOT NULL DEFAULT '' CHECK (resolution IN ('', 'in_session', 'panel', 'agent', 'assumed', 'task_closed')),
	note           TEXT NOT NULL DEFAULT '',
	turn_key       TEXT NOT NULL DEFAULT '',
	created_at     TEXT NOT NULL,
	resolved_at    TEXT
);
CREATE INDEX session_questions_open ON session_questions(session_id) WHERE state = 'open';
CREATE INDEX session_questions_task ON session_questions(task_id, state);

-- session_attention is what else a turn that ended was found to be, up to two
-- rows a session, cleared when its next turn starts: the 'explicit' layer is
-- what the agent said with iwork waiting (what it waits on and the pull request
-- that ends the wait); the 'turn' layer is what was worked out from the turn's
-- last message (the operator's own input, Haiku's classification, or
-- unclassified), keyed by the turn it describes so a turn is classified once.
-- Whether a pull request also makes the session wait on CI or review is worked
-- out when read, from the pull requests. A v11 server never reads or writes
-- either table, and shows every session whose turn ended as waiting, as before.
CREATE TABLE session_attention (
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	layer      TEXT NOT NULL CHECK (layer IN ('explicit', 'turn')),
	kind       TEXT NOT NULL CHECK (kind IN ('asks_you', 'report', 'finished', 'external', 'idle_operator', 'unclassified')),
	source     TEXT NOT NULL CHECK (source IN ('explicit', 'operator_input', 'classifier', 'pr', 'none')),
	actions    TEXT NOT NULL DEFAULT '[]',
	external   TEXT NOT NULL DEFAULT '',
	pr         TEXT NOT NULL DEFAULT '',
	pr_seen    TEXT NOT NULL DEFAULT '',
	summary    TEXT NOT NULL DEFAULT '',
	turn_key   TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL,
	PRIMARY KEY (session_id, layer)
);

-- The templates table is rebuilt, as 0009 did, only to widen its name CHECK
-- with 'turn-classifier', the prompt that classifies a finished turn; every
-- column, index and row is kept, in their order. A v11 server never writes one.
CREATE TABLE templates_new (
	name       TEXT NOT NULL CHECK (name IN ('task-context', 'project-context',
	                                         'task-session', 'master-session', 'agent-guide', 'assistant', 'turn-classifier')),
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
