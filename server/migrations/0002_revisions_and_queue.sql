-- compatible-with: 1
-- Log entries can be revoked or superseded, and todos queued and assigned to a
-- task. Only additions: a v1 server keeps working, and what it writes gets an
-- active entry and an unqueued todo.

ALTER TABLE log_entries ADD COLUMN status TEXT NOT NULL DEFAULT 'active'
	CHECK (status IN ('active', 'revoked', 'superseded'));
ALTER TABLE log_entries ADD COLUMN status_at TEXT;
ALTER TABLE log_entries ADD COLUMN status_reason TEXT;
-- A session id, or 'operator' for the panel and a terminal.
ALTER TABLE log_entries ADD COLUMN status_by TEXT;
ALTER TABLE log_entries ADD COLUMN replaced_by INTEGER REFERENCES log_entries(id) ON DELETE SET NULL;
CREATE INDEX log_revised ON log_entries(project_id, status_at) WHERE status != 'active';
CREATE INDEX log_replaced_by ON log_entries(replaced_by) WHERE replaced_by IS NOT NULL;

ALTER TABLE todos ADD COLUMN queued_at TEXT;
ALTER TABLE todos ADD COLUMN assigned_task_id TEXT REFERENCES tasks(id) ON DELETE SET NULL;
ALTER TABLE todos ADD COLUMN assigned_at TEXT;
ALTER TABLE todos ADD COLUMN returned_from_task_id TEXT REFERENCES tasks(id) ON DELETE SET NULL;
CREATE INDEX todos_queue ON todos(queued_at) WHERE queued_at IS NOT NULL AND status = 'open';
CREATE INDEX todos_assigned ON todos(assigned_task_id) WHERE assigned_task_id IS NOT NULL;
