-- compatible-with: 1
-- The first schema. Never edit a migration that has shipped: add the next one.
-- Identifiers are random UUIDs as text; times are UTC ISO 8601 text.

CREATE TABLE servers (
	id             TEXT PRIMARY KEY,
	name           TEXT NOT NULL,
	hostname       TEXT NOT NULL,
	fingerprint    TEXT UNIQUE,
	os_user        TEXT NOT NULL,
	platform       TEXT NOT NULL,
	version        TEXT NOT NULL,
	schema_version INTEGER NOT NULL,
	panel_url      TEXT,
	created_at     TEXT NOT NULL,
	last_seen_at   TEXT NOT NULL
);

CREATE TABLE projects (
	id          TEXT PRIMARY KEY,
	name        TEXT NOT NULL UNIQUE COLLATE NOCASE,
	created_on  TEXT NOT NULL REFERENCES servers(id),
	created_at  TEXT NOT NULL,
	created_by  TEXT REFERENCES sessions(id) ON DELETE SET NULL,
	archived_at TEXT
);

CREATE TABLE tasks (
	id           TEXT PRIMARY KEY,
	name         TEXT NOT NULL,
	project_id   TEXT REFERENCES projects(id) ON DELETE CASCADE,
	branch       TEXT NOT NULL,
	base_task_id TEXT REFERENCES tasks(id) ON DELETE SET NULL,
	base_ref     TEXT NOT NULL DEFAULT '',
	status       TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'closed')),
	close_reason TEXT CHECK (close_reason IN ('removed', 'culled', 'project_deleted', 'gone')),
	created_on   TEXT NOT NULL REFERENCES servers(id),
	created_at   TEXT NOT NULL,
	created_by   TEXT REFERENCES sessions(id) ON DELETE SET NULL,
	closed_at    TEXT,
	CHECK ((status = 'active') = (closed_at IS NULL))
);
CREATE UNIQUE INDEX tasks_live_name ON tasks(name) WHERE status = 'active';
CREATE INDEX tasks_project ON tasks(project_id, status);
CREATE INDEX tasks_name ON tasks(name);

CREATE TABLE task_repos (
	task_id    TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	repo       TEXT NOT NULL,
	branch     TEXT NOT NULL,
	base       TEXT NOT NULL DEFAULT '',
	added_at   TEXT NOT NULL,
	removed_at TEXT,
	PRIMARY KEY (task_id, repo)
);

CREATE TABLE task_locations (
	id         INTEGER PRIMARY KEY,
	task_id    TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	server_id  TEXT NOT NULL REFERENCES servers(id),
	path       TEXT NOT NULL,
	created_at TEXT NOT NULL,
	removed_at TEXT
);
CREATE UNIQUE INDEX task_locations_current ON task_locations(task_id) WHERE removed_at IS NULL;

CREATE TABLE project_workspaces (
	project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
	server_id  TEXT NOT NULL REFERENCES servers(id),
	path       TEXT NOT NULL,
	created_at TEXT NOT NULL,
	PRIMARY KEY (project_id, server_id)
);

CREATE TABLE sessions (
	id         TEXT PRIMARY KEY,
	agent      TEXT NOT NULL DEFAULT 'claude',
	role       TEXT NOT NULL CHECK (role IN ('task', 'master')),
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
	CHECK ((role = 'task' AND task_id IS NOT NULL) OR (role = 'master' AND project_id IS NOT NULL))
);
CREATE INDEX sessions_live ON sessions(project_id, task_id) WHERE ended_at IS NULL;
CREATE INDEX sessions_server ON sessions(server_id) WHERE ended_at IS NULL;

CREATE TABLE session_events (
	id         INTEGER PRIMARY KEY,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	event      TEXT NOT NULL CHECK (event IN ('started', 'resumed', 'ended')),
	reason     TEXT,
	pid        INTEGER,
	pane       TEXT,
	server_id  TEXT REFERENCES servers(id),
	at         TEXT NOT NULL
);
CREATE INDEX session_events_session ON session_events(session_id, id);

CREATE TABLE task_events (
	id         INTEGER PRIMARY KEY,
	task_id    TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	project_id TEXT REFERENCES projects(id) ON DELETE CASCADE,
	event      TEXT NOT NULL CHECK (event IN ('created', 'attached', 'detached', 'repo_added',
	                                          'repo_removed', 'moved', 'closed', 'reopened')),
	detail     TEXT NOT NULL DEFAULT '{}',
	session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
	server_id  TEXT REFERENCES servers(id),
	at         TEXT NOT NULL
);
CREATE INDEX task_events_task ON task_events(task_id, id);
CREATE INDEX task_events_project ON task_events(project_id, id);

CREATE TABLE log_entries (
	id         INTEGER PRIMARY KEY,
	project_id TEXT REFERENCES projects(id) ON DELETE CASCADE,
	task_id    TEXT REFERENCES tasks(id),
	session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
	server_id  TEXT REFERENCES servers(id),
	kind       TEXT NOT NULL CHECK (kind GLOB '[a-z]*'),
	text       TEXT NOT NULL,
	at         TEXT NOT NULL,
	CHECK (project_id IS NOT NULL OR task_id IS NOT NULL)
);
CREATE INDEX log_project ON log_entries(project_id, id);
CREATE INDEX log_task ON log_entries(task_id, id);

CREATE TABLE todos (
	id                INTEGER PRIMARY KEY,
	handle            TEXT NOT NULL,
	project_id        TEXT REFERENCES projects(id) ON DELETE CASCADE,
	task_id           TEXT REFERENCES tasks(id),
	session_id        TEXT REFERENCES sessions(id) ON DELETE SET NULL,
	server_id         TEXT REFERENCES servers(id),
	text              TEXT NOT NULL,
	status            TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'done', 'dropped')),
	supersedes        INTEGER REFERENCES todos(id) ON DELETE SET NULL,
	created_at        TEXT NOT NULL,
	closed_at         TEXT,
	closed_by_session TEXT REFERENCES sessions(id) ON DELETE SET NULL,
	closed_by_task    TEXT REFERENCES tasks(id),
	CHECK (project_id IS NOT NULL OR task_id IS NOT NULL),
	CHECK ((status = 'open') = (closed_at IS NULL))
);
CREATE INDEX todos_handle ON todos(handle);
CREATE INDEX todos_project ON todos(project_id, status);
CREATE INDEX todos_task ON todos(task_id);

CREATE TABLE documents (
	id                 TEXT PRIMARY KEY,
	project_id         TEXT REFERENCES projects(id) ON DELETE CASCADE,
	task_id            TEXT REFERENCES tasks(id),
	path               TEXT NOT NULL,
	kind               TEXT NOT NULL CHECK (kind IN ('project', 'brief', 'report', 'handoff', 'note', 'archive')),
	mime               TEXT NOT NULL,
	body               BLOB NOT NULL,
	size               INTEGER NOT NULL,
	sha256             TEXT NOT NULL,
	created_at         TEXT NOT NULL,
	created_by_session TEXT REFERENCES sessions(id) ON DELETE SET NULL,
	updated_at         TEXT NOT NULL,
	updated_by_session TEXT REFERENCES sessions(id) ON DELETE SET NULL,
	server_id          TEXT REFERENCES servers(id),
	deleted_at         TEXT,
	CHECK (project_id IS NOT NULL OR task_id IS NOT NULL)
);
CREATE UNIQUE INDEX documents_path
	ON documents(coalesce(project_id, ''), coalesce(task_id, ''), path) WHERE deleted_at IS NULL;
CREATE INDEX documents_project ON documents(project_id) WHERE deleted_at IS NULL;
CREATE INDEX documents_task ON documents(task_id) WHERE deleted_at IS NULL;

CREATE TABLE document_revisions (
	id          INTEGER PRIMARY KEY,
	document_id TEXT NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
	body        BLOB NOT NULL,
	size        INTEGER NOT NULL,
	sha256      TEXT NOT NULL,
	session_id  TEXT REFERENCES sessions(id) ON DELETE SET NULL,
	server_id   TEXT REFERENCES servers(id),
	replaced_at TEXT NOT NULL
);
CREATE INDEX document_revisions_document ON document_revisions(document_id, id);

CREATE VIRTUAL TABLE search USING fts5(
	title,
	body,
	source UNINDEXED,
	ref UNINDEXED,
	project_id UNINDEXED,
	task_id UNINDEXED,
	tokenize = 'unicode61 remove_diacritics 2'
);

-- Maps each indexed row to its search rowid. An UNINDEXED column cannot be
-- looked up, so deleting by source and ref would scan the whole index per row.
-- Integer ids are compared as text so the lookup can use the unique index.
CREATE TABLE search_keys (
	id     INTEGER PRIMARY KEY,
	source TEXT NOT NULL,
	ref    TEXT NOT NULL,
	UNIQUE (source, ref)
);

CREATE TRIGGER log_search_insert AFTER INSERT ON log_entries BEGIN
	INSERT INTO search_keys(source, ref) VALUES ('log', new.id);
	INSERT INTO search(rowid, title, body, source, ref, project_id, task_id)
	VALUES (last_insert_rowid(), new.kind, new.text, 'log', new.id, new.project_id, new.task_id);
END;
CREATE TRIGGER log_search_delete AFTER DELETE ON log_entries BEGIN
	DELETE FROM search WHERE rowid = (SELECT id FROM search_keys WHERE source = 'log' AND ref = CAST(old.id AS TEXT));
	DELETE FROM search_keys WHERE source = 'log' AND ref = CAST(old.id AS TEXT);
END;
CREATE TRIGGER log_search_update AFTER UPDATE OF text, kind, project_id, task_id ON log_entries BEGIN
	DELETE FROM search WHERE rowid = (SELECT id FROM search_keys WHERE source = 'log' AND ref = CAST(old.id AS TEXT));
	DELETE FROM search_keys WHERE source = 'log' AND ref = CAST(old.id AS TEXT);
	INSERT INTO search_keys(source, ref) VALUES ('log', new.id);
	INSERT INTO search(rowid, title, body, source, ref, project_id, task_id)
	VALUES (last_insert_rowid(), new.kind, new.text, 'log', new.id, new.project_id, new.task_id);
END;

CREATE TRIGGER todo_search_insert AFTER INSERT ON todos BEGIN
	INSERT INTO search_keys(source, ref) VALUES ('todo', new.id);
	INSERT INTO search(rowid, title, body, source, ref, project_id, task_id)
	VALUES (last_insert_rowid(), new.handle, new.text, 'todo', new.id, new.project_id, new.task_id);
END;
CREATE TRIGGER todo_search_delete AFTER DELETE ON todos BEGIN
	DELETE FROM search WHERE rowid = (SELECT id FROM search_keys WHERE source = 'todo' AND ref = CAST(old.id AS TEXT));
	DELETE FROM search_keys WHERE source = 'todo' AND ref = CAST(old.id AS TEXT);
END;
CREATE TRIGGER todo_search_update AFTER UPDATE OF text, handle, project_id, task_id ON todos BEGIN
	DELETE FROM search WHERE rowid = (SELECT id FROM search_keys WHERE source = 'todo' AND ref = CAST(old.id AS TEXT));
	DELETE FROM search_keys WHERE source = 'todo' AND ref = CAST(old.id AS TEXT);
	INSERT INTO search_keys(source, ref) VALUES ('todo', new.id);
	INSERT INTO search(rowid, title, body, source, ref, project_id, task_id)
	VALUES (last_insert_rowid(), new.handle, new.text, 'todo', new.id, new.project_id, new.task_id);
END;

-- Only live text documents are searchable. Archives are left out: they are
-- the imported originals of the log and todos, which are indexed line by line.
CREATE TRIGGER doc_search_insert AFTER INSERT ON documents
WHEN new.deleted_at IS NULL AND new.mime LIKE 'text/%' AND new.kind != 'archive' BEGIN
	INSERT INTO search_keys(source, ref) VALUES ('doc', new.id);
	INSERT INTO search(rowid, title, body, source, ref, project_id, task_id)
	VALUES (last_insert_rowid(), new.path, CAST(new.body AS TEXT), 'doc', new.id, new.project_id, new.task_id);
END;
CREATE TRIGGER doc_search_delete AFTER DELETE ON documents BEGIN
	DELETE FROM search WHERE rowid = (SELECT id FROM search_keys WHERE source = 'doc' AND ref = old.id);
	DELETE FROM search_keys WHERE source = 'doc' AND ref = old.id;
END;
CREATE TRIGGER doc_search_update AFTER UPDATE ON documents BEGIN
	DELETE FROM search WHERE rowid = (SELECT id FROM search_keys WHERE source = 'doc' AND ref = old.id);
	DELETE FROM search_keys WHERE source = 'doc' AND ref = old.id;
	INSERT INTO search_keys(source, ref)
	SELECT 'doc', new.id WHERE new.deleted_at IS NULL AND new.mime LIKE 'text/%' AND new.kind != 'archive';
	INSERT INTO search(rowid, title, body, source, ref, project_id, task_id)
	SELECT last_insert_rowid(), new.path, CAST(new.body AS TEXT), 'doc', new.id, new.project_id, new.task_id
	WHERE new.deleted_at IS NULL AND new.mime LIKE 'text/%' AND new.kind != 'archive';
END;

CREATE TABLE templates (
	name       TEXT NOT NULL CHECK (name IN ('task-context', 'project-context',
	                                         'task-session', 'master-session', 'agent-guide')),
	project_id TEXT REFERENCES projects(id) ON DELETE CASCADE,
	body       TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	updated_by TEXT REFERENCES sessions(id) ON DELETE SET NULL
);
CREATE UNIQUE INDEX templates_scope ON templates(name, coalesce(project_id, ''));

CREATE TABLE repo_groups (
	name       TEXT PRIMARY KEY,
	repos      TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE changes (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	server_id  TEXT REFERENCES servers(id),
	kind       TEXT NOT NULL,
	project_id TEXT,
	task_id    TEXT,
	at         TEXT NOT NULL
);

CREATE TABLE import_progress (
	project_id    TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
	source        TEXT NOT NULL,
	lines         INTEGER NOT NULL,
	prefix_sha256 TEXT NOT NULL,
	imported_at   TEXT NOT NULL,
	PRIMARY KEY (project_id, source)
);
