-- compatible-with: 13
-- Every search the server answers, so how agents and the operator use search
-- can be studied: one row each, from `iwork search` (cli, or assistant when it
-- ran for the assistant on Now), the panel's Search page (panel) and the
-- switcher (switch). actor is who asked; session_id, task_id, project_id and
-- role are the asking session's, empty for the operator. scope says where the
-- search looked and scope_project_id / scope_task_id which one; only is the
-- kind it was limited to (log, todo, doc), if any. top_hits is a JSON list of
-- up to five {kind, ref, title, url}. Rows are pruned by the Settings page's
-- retention, and none are written when it is 0. A v12 server never reads or
-- writes the table.
CREATE TABLE search_log (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	at               TEXT NOT NULL,
	source           TEXT NOT NULL CHECK (source IN ('cli', 'panel', 'switch', 'assistant')),
	actor            TEXT NOT NULL CHECK (actor IN ('agent', 'operator', 'assistant')),
	session_id       TEXT REFERENCES sessions(id) ON DELETE SET NULL,
	task_id          TEXT REFERENCES tasks(id) ON DELETE SET NULL,
	project_id       TEXT REFERENCES projects(id) ON DELETE SET NULL,
	role             TEXT NOT NULL DEFAULT '' CHECK (role IN ('', 'task', 'master', 'assistant')),
	query            TEXT NOT NULL,
	scope            TEXT NOT NULL CHECK (scope IN ('all', 'project', 'task')),
	scope_project_id TEXT REFERENCES projects(id) ON DELETE SET NULL,
	scope_task_id    TEXT REFERENCES tasks(id) ON DELETE SET NULL,
	only             TEXT NOT NULL DEFAULT '',
	result_count     INTEGER NOT NULL DEFAULT 0,
	top_hits         TEXT NOT NULL DEFAULT '[]',
	duration_ms      INTEGER NOT NULL DEFAULT 0,
	server_id        TEXT REFERENCES servers(id)
);
CREATE INDEX search_log_at ON search_log(at);
CREATE INDEX search_log_session ON search_log(session_id, id);
