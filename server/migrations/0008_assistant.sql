-- compatible-with: 7
-- The assistant on Now: the operator's own Claude Code answering questions
-- about iwork and proposing tasks and projects for the operator to start.
-- Its sessions take a third role, 'assistant', with no task or project; the
-- table is rebuilt only to widen its CHECKs. A v7 server never writes one, and
-- would list a live one as a session of no task or project.
CREATE TABLE sessions_new (
	id         TEXT PRIMARY KEY,
	agent      TEXT NOT NULL DEFAULT 'claude',
	role       TEXT NOT NULL CHECK (role IN ('task', 'master', 'assistant')),
	task_id    TEXT REFERENCES tasks(id) ON DELETE CASCADE,
	project_id TEXT REFERENCES projects(id) ON DELETE CASCADE,
	server_id  TEXT REFERENCES servers(id),
	pid        INTEGER,
	pane       TEXT,
	transcript TEXT,
	started_at TEXT NOT NULL,
	ended_at   TEXT,
	end_reason TEXT,
	state      TEXT NOT NULL DEFAULT 'idle' CHECK (state IN ('idle', 'working', 'waiting')),
	state_at   TEXT NOT NULL,
	CHECK ((role = 'task' AND task_id IS NOT NULL) OR (role = 'master' AND project_id IS NOT NULL)
		OR (role = 'assistant' AND task_id IS NULL AND project_id IS NULL))
);
INSERT INTO sessions_new(id, agent, role, task_id, project_id, server_id, pid, pane, transcript, started_at, ended_at, end_reason, state, state_at)
	SELECT id, agent, role, task_id, project_id, server_id, pid, pane, transcript, started_at, ended_at, end_reason, state, state_at FROM sessions;
DROP TABLE sessions;
ALTER TABLE sessions_new RENAME TO sessions;
CREATE INDEX sessions_live ON sessions(project_id, task_id) WHERE ended_at IS NULL;
CREATE INDEX sessions_server ON sessions(server_id) WHERE ended_at IS NULL;

-- One conversation; claude_session_id is set once its first turn has started
-- a Claude Code session, which every later turn resumes. A thread lives on the
-- server whose machine holds that session.
CREATE TABLE assistant_threads (
	id                TEXT PRIMARY KEY,
	claude_session_id TEXT,
	title             TEXT NOT NULL,
	created_at        TEXT NOT NULL,
	updated_at        TEXT NOT NULL,
	server_id         TEXT REFERENCES servers(id)
);
CREATE INDEX assistant_threads_recent ON assistant_threads(server_id, updated_at);

-- What the assistant proposed ('iwork propose'), as JSON for its kind (task,
-- project), until the operator starts or discards it. result is what starting
-- it printed, or why it failed.
CREATE TABLE assistant_actions (
	id         INTEGER PRIMARY KEY,
	thread_id  TEXT NOT NULL REFERENCES assistant_threads(id) ON DELETE CASCADE,
	kind       TEXT NOT NULL,
	payload    TEXT NOT NULL,
	state      TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'started', 'discarded', 'failed')),
	result     TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	decided_at TEXT
);
CREATE INDEX assistant_actions_thread ON assistant_actions(thread_id, id);
