-- compatible-with: 34
-- Plans: a feature worked out before it is built, on a project (a small one
-- may name a task too). Stories, their acceptance criteria and the steps that
-- become tasks are rows, so whether a plan is ready can be computed; its prose
-- sections are documents of the project under plans/<id>/. Decisions and open
-- questions stay log entries and --decide todos, which name the plan they
-- were made for, as does the session of the plan's lead.
CREATE TABLE plans (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	project_id  TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
	task_id     TEXT REFERENCES tasks(id) ON DELETE SET NULL,
	title       TEXT NOT NULL CHECK (title <> ''),
	state       TEXT NOT NULL DEFAULT 'drafting' CHECK (state IN ('drafting', 'approved', 'executing', 'done', 'dropped')),
	created_at  TEXT NOT NULL,
	created_by  TEXT REFERENCES sessions(id) ON DELETE SET NULL,
	updated_at  TEXT NOT NULL,
	approved_at TEXT,
	approved_by TEXT NOT NULL DEFAULT ''
);
CREATE INDEX plans_project ON plans(project_id, state);

CREATE TABLE plan_stories (
	id       INTEGER PRIMARY KEY AUTOINCREMENT,
	plan_id  INTEGER NOT NULL REFERENCES plans(id) ON DELETE CASCADE,
	actor    TEXT NOT NULL CHECK (actor <> ''),
	title    TEXT NOT NULL CHECK (title <> ''),
	change   TEXT NOT NULL CHECK (change IN ('new', 'changed', 'removed', 'affected')),
	today    TEXT NOT NULL DEFAULT '',
	planned  TEXT NOT NULL DEFAULT '',
	position INTEGER NOT NULL
);
CREATE INDEX plan_stories_plan ON plan_stories(plan_id, position);

-- A criterion without a story is an item of the feature's definition of done.
CREATE TABLE plan_criteria (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	plan_id    INTEGER NOT NULL REFERENCES plans(id) ON DELETE CASCADE,
	story_id   INTEGER REFERENCES plan_stories(id) ON DELETE CASCADE,
	text       TEXT NOT NULL CHECK (text <> ''),
	state      TEXT NOT NULL DEFAULT 'open' CHECK (state IN ('open', 'met', 'failed')),
	met_by     TEXT NOT NULL DEFAULT '',
	checked_at TEXT,
	position   INTEGER NOT NULL
);
CREATE INDEX plan_criteria_plan ON plan_criteria(plan_id, story_id, position);

CREATE TABLE plan_steps (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	plan_id    INTEGER NOT NULL REFERENCES plans(id) ON DELETE CASCADE,
	title      TEXT NOT NULL CHECK (title <> ''),
	brief      TEXT NOT NULL DEFAULT '',
	repos      TEXT NOT NULL DEFAULT '',
	dod        TEXT NOT NULL DEFAULT '',
	size       TEXT NOT NULL DEFAULT '' CHECK (size IN ('', 'small', 'medium', 'large')),
	agent_type TEXT NOT NULL DEFAULT '',
	model      TEXT NOT NULL DEFAULT '',
	state      TEXT NOT NULL DEFAULT 'planned' CHECK (state IN ('planned', 'ready', 'started', 'done')),
	task_id    TEXT REFERENCES tasks(id) ON DELETE SET NULL,
	position   INTEGER NOT NULL
);
CREATE INDEX plan_steps_plan ON plan_steps(plan_id, position);

-- What one thing has to do with another, for plans and beyond them: a step or
-- a todo that depends on a step, a todo, a task or a plan; a step that covers
-- a story, or builds on a document. Each id is kept in its kind's own form (a
-- row id as text, a task's or a document's uuid), so no foreign key holds it:
-- whoever removes a row removes its links.
CREATE TABLE links (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	from_kind  TEXT NOT NULL CHECK (from_kind IN ('step', 'todo')),
	from_id    TEXT NOT NULL,
	relation   TEXT NOT NULL CHECK (relation IN ('depends_on', 'covers', 'builds_on')),
	to_kind    TEXT NOT NULL CHECK (to_kind IN ('step', 'story', 'todo', 'task', 'plan', 'doc')),
	to_id      TEXT NOT NULL,
	created_at TEXT NOT NULL,
	created_by TEXT NOT NULL DEFAULT '',
	UNIQUE (from_kind, from_id, relation, to_kind, to_id)
);
CREATE INDEX links_to ON links(to_kind, to_id);

ALTER TABLE log_entries ADD COLUMN plan_id INTEGER REFERENCES plans(id) ON DELETE SET NULL;
ALTER TABLE todos ADD COLUMN plan_id INTEGER REFERENCES plans(id) ON DELETE SET NULL;
ALTER TABLE sessions ADD COLUMN plan_id INTEGER REFERENCES plans(id) ON DELETE SET NULL;
CREATE INDEX log_plan ON log_entries(plan_id) WHERE plan_id IS NOT NULL;
CREATE INDEX todos_plan ON todos(plan_id) WHERE plan_id IS NOT NULL;
CREATE INDEX sessions_plan ON sessions(plan_id) WHERE plan_id IS NOT NULL AND ended_at IS NULL;

-- The templates table is rebuilt, as 0012 did, only to widen its name CHECK
-- with 'plan-session', what a plan's lead is told when it starts; every
-- column, index and row is kept, in their order. A v34 server never writes one.
CREATE TABLE templates_new (
	name       TEXT NOT NULL CHECK (name IN ('task-context', 'project-context',
	                                         'task-session', 'master-session', 'agent-guide', 'assistant', 'turn-classifier',
	                                         'plan-session')),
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
