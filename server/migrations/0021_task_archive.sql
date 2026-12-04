-- compatible-with: 20
-- A task can be archived: its agents stopped, its worktrees removed where git
-- keeps everything, out of sight and out of resurrect, its memory kept and
-- restorable. close_note says what archiving left behind (worktrees with
-- uncommitted work, kept on disk) and closed_by who closed it. The table is
-- rebuilt only to widen close_reason's CHECK.
CREATE TABLE tasks_new (
	id           TEXT PRIMARY KEY,
	name         TEXT NOT NULL,
	project_id   TEXT REFERENCES projects(id) ON DELETE CASCADE,
	branch       TEXT NOT NULL,
	base_task_id TEXT REFERENCES tasks(id) ON DELETE SET NULL,
	base_ref     TEXT NOT NULL DEFAULT '',
	status       TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'closed')),
	close_reason TEXT CHECK (close_reason IN ('removed', 'culled', 'project_deleted', 'gone', 'archived')),
	created_on   TEXT NOT NULL REFERENCES servers(id),
	created_at   TEXT NOT NULL,
	created_by   TEXT REFERENCES sessions(id) ON DELETE SET NULL,
	closed_at    TEXT,
	template     TEXT NOT NULL DEFAULT '',
	agent_type   TEXT NOT NULL DEFAULT '',
	close_note   TEXT NOT NULL DEFAULT '',
	closed_by    TEXT NOT NULL DEFAULT '',
	CHECK ((status = 'active') = (closed_at IS NULL))
);
INSERT INTO tasks_new(id, name, project_id, branch, base_task_id, base_ref, status, close_reason, created_on, created_at, created_by, closed_at, template, agent_type)
	SELECT id, name, project_id, branch, base_task_id, base_ref, status, close_reason, created_on, created_at, created_by, closed_at, template, agent_type FROM tasks;
DROP TABLE tasks;
ALTER TABLE tasks_new RENAME TO tasks;
CREATE UNIQUE INDEX tasks_live_name ON tasks(name) WHERE status = 'active';
CREATE INDEX tasks_project ON tasks(project_id, status);
CREATE INDEX tasks_name ON tasks(name);
