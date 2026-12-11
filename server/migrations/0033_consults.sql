-- compatible-with: 32
-- Consults: an agent working on a task asks one of its template's companions
-- (a sparring partner, a validator) and iworkd runs that companion headless.
-- Each is kept, for the caller's next consult to the same companion (its
-- earlier questions and answers) and for the Consult log page. The task is
-- kept as an id only, so the record outlives the task.
CREATE TABLE consults (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	task_id     TEXT NOT NULL,
	project_id  TEXT NOT NULL DEFAULT '',
	session_id  TEXT NOT NULL DEFAULT '',
	-- the machine that runs it, which alone may call it lost after a restart
	server_id   TEXT NOT NULL DEFAULT '',
	template    TEXT NOT NULL DEFAULT '',
	agent_type  TEXT NOT NULL,
	role        TEXT NOT NULL DEFAULT 'consult',
	question    TEXT NOT NULL,
	attach      TEXT NOT NULL DEFAULT '{}',
	answer      TEXT NOT NULL DEFAULT '',
	state       TEXT NOT NULL CHECK (state IN ('running','done','failed')),
	error       TEXT NOT NULL DEFAULT '',
	agent       TEXT NOT NULL DEFAULT '',
	model       TEXT NOT NULL DEFAULT '',
	effort      TEXT NOT NULL DEFAULT '',
	cost_usd    REAL NOT NULL DEFAULT 0,
	duration_ms INTEGER NOT NULL DEFAULT 0,
	started_at  TEXT NOT NULL,
	finished_at TEXT
);
CREATE INDEX consults_task ON consults(task_id, agent_type, id);
CREATE INDEX consults_started ON consults(started_at);
