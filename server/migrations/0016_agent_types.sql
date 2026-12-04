-- compatible-with: 15
-- Agent types and task templates. An agent type is a kind of agent iwork
-- starts (the task executor, the project master, a sparring partner): its
-- instructions, CLI, model and effort, what it may touch (access), what it
-- always loads (knowledge: JSON {docs, repos}), how it answers (free, or a
-- verdict) and its limits (JSON {max_consults, timeout_seconds}). version
-- counts its saves. A task template is an executor type plus companions, each
-- with a role: consult, sign-off or watch. Builtins are seeded here and can be
-- edited; the server keeps their originals to reset them to.
CREATE TABLE agent_types (
	slug          TEXT PRIMARY KEY,
	name          TEXT NOT NULL,
	description   TEXT NOT NULL DEFAULT '',
	instructions  TEXT NOT NULL DEFAULT '',
	agent         TEXT NOT NULL DEFAULT '' CHECK (agent IN ('', 'claude', 'codex')),
	model         TEXT NOT NULL DEFAULT '',
	effort        TEXT NOT NULL DEFAULT '' CHECK (effort IN ('', 'low', 'medium', 'high', 'xhigh', 'max')),
	access        TEXT NOT NULL DEFAULT 'read-only' CHECK (access IN ('read-only', 'can-test', 'can-edit')),
	knowledge     TEXT NOT NULL DEFAULT '{}',
	answer_format TEXT NOT NULL DEFAULT 'free' CHECK (answer_format IN ('free', 'verdict')),
	limits        TEXT NOT NULL DEFAULT '{}',
	builtin       INTEGER NOT NULL DEFAULT 0,
	version       INTEGER NOT NULL DEFAULT 1,
	created_at    TEXT NOT NULL,
	updated_at    TEXT NOT NULL,
	updated_by    TEXT NOT NULL DEFAULT ''
);

CREATE TABLE task_templates (
	slug        TEXT PRIMARY KEY,
	name        TEXT NOT NULL,
	description TEXT NOT NULL DEFAULT '',
	executor    TEXT NOT NULL REFERENCES agent_types(slug),
	builtin     INTEGER NOT NULL DEFAULT 0,
	created_at  TEXT NOT NULL,
	updated_at  TEXT NOT NULL,
	updated_by  TEXT NOT NULL DEFAULT ''
);

CREATE TABLE template_members (
	template   TEXT NOT NULL REFERENCES task_templates(slug) ON DELETE CASCADE,
	agent_type TEXT NOT NULL REFERENCES agent_types(slug),
	role       TEXT NOT NULL CHECK (role IN ('consult', 'sign-off', 'watch')),
	position   INTEGER NOT NULL,
	PRIMARY KEY (template, agent_type)
);
CREATE INDEX template_members_type ON template_members(agent_type);

-- A project's own default template; the global ones are settings. A task
-- keeps the template and executor type it started with as text, so the record
-- outlives a template deleted later. Empty for tasks from before them. A
-- proposal carries the template the assistant suggested, which the operator
-- may change before Start.
ALTER TABLE projects ADD COLUMN default_template TEXT REFERENCES task_templates(slug) ON DELETE SET NULL;
ALTER TABLE tasks ADD COLUMN template TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN agent_type TEXT NOT NULL DEFAULT '';
ALTER TABLE assistant_actions ADD COLUMN template TEXT NOT NULL DEFAULT '';

-- A fourth session role, 'project': a session in a project's workspace that
-- was not started as its master, or was refused because the project had a
-- live one. agent_type is the type the session started as, where one applies.
-- Both tables are rebuilt only to widen their CHECKs; a v15 server lists a
-- live 'project' session as a session of no task.
CREATE TABLE sessions_new (
	id         TEXT PRIMARY KEY,
	agent      TEXT NOT NULL DEFAULT 'claude',
	role       TEXT NOT NULL CHECK (role IN ('task', 'master', 'assistant', 'project')),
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
	agent_type TEXT NOT NULL DEFAULT '',
	CHECK ((role = 'task' AND task_id IS NOT NULL) OR (role IN ('master', 'project') AND project_id IS NOT NULL)
		OR (role = 'assistant' AND task_id IS NULL AND project_id IS NULL))
);
INSERT INTO sessions_new(id, agent, role, task_id, project_id, server_id, pid, pane, transcript, started_at, ended_at, end_reason, state, state_at)
	SELECT id, agent, role, task_id, project_id, server_id, pid, pane, transcript, started_at, ended_at, end_reason, state, state_at FROM sessions;
DROP TABLE sessions;
ALTER TABLE sessions_new RENAME TO sessions;
CREATE INDEX sessions_live ON sessions(project_id, task_id) WHERE ended_at IS NULL;
CREATE INDEX sessions_server ON sessions(server_id) WHERE ended_at IS NULL;

CREATE TABLE search_log_new (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	at               TEXT NOT NULL,
	source           TEXT NOT NULL CHECK (source IN ('cli', 'panel', 'switch', 'assistant')),
	actor            TEXT NOT NULL CHECK (actor IN ('agent', 'operator', 'assistant')),
	session_id       TEXT REFERENCES sessions(id) ON DELETE SET NULL,
	task_id          TEXT REFERENCES tasks(id) ON DELETE SET NULL,
	project_id       TEXT REFERENCES projects(id) ON DELETE SET NULL,
	role             TEXT NOT NULL DEFAULT '' CHECK (role IN ('', 'task', 'master', 'assistant', 'project')),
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
INSERT INTO search_log_new SELECT id, at, source, actor, session_id, task_id, project_id, role, query, scope, scope_project_id,
	scope_task_id, only, result_count, top_hits, duration_ms, server_id FROM search_log ORDER BY id;
DROP TABLE search_log;
ALTER TABLE search_log_new RENAME TO search_log;
CREATE INDEX search_log_at ON search_log(at);
CREATE INDEX search_log_session ON search_log(session_id, id);

INSERT INTO agent_types(slug, name, description, instructions, agent, model, effort, access, knowledge, answer_format, limits, builtin, created_at, updated_at)
	VALUES('task-executor', 'Task executor', 'Does the task: works in its worktrees, writes the code and opens the pull request. The agent every task has had.', '', '', '', '', 'can-edit', '{}', 'free', '{}', 1, '2026-12-03T00:00:00Z', '2026-12-03T00:00:00Z');
INSERT INTO agent_types(slug, name, description, instructions, agent, model, effort, access, knowledge, answer_format, limits, builtin, created_at, updated_at)
	VALUES('project-master', 'Project master', 'Runs a project: plans its tasks, their order and stacking, and coordinates them. Does not write code.', '', 'claude', '', '', 'can-edit', '{}', 'free', '{}', 1, '2026-12-03T00:00:00Z', '2026-12-03T00:00:00Z');
INSERT INTO agent_types(slug, name, description, instructions, agent, model, effort, access, knowledge, answer_format, limits, builtin, created_at, updated_at)
	VALUES('sparring-partner', 'Sparring partner', 'A second opinion before committing to an approach: it challenges a plan, a design or a diff. Ask it when unsure, or before a change that is hard to undo.', 'You are a sparring partner for an agent working on a task. It asks you about a plan, a design or a change before it commits to one.

Critique, do not approve. Look for what is wrong or missing: an assumption that does not hold, a case not handled, a simpler way, a risk to data or to other services, a test that would not catch the bug. Say what you would do instead, and why.

- Answer the question asked. Read the code you need in the task''s worktrees.
- Name files and lines. Keep what you are sure of apart from what you suspect.
- If the plan is sound, say so in one line and name the one thing most likely to go wrong.
- Do not edit files, run commands that change anything, or write the code for the caller.', 'codex', '', '', 'read-only', '{}', 'free', '{"max_consults":20,"timeout_seconds":300}', 1, '2026-12-03T00:00:00Z', '2026-12-03T00:00:00Z');
INSERT INTO agent_types(slug, name, description, instructions, agent, model, effort, access, knowledge, answer_format, limits, builtin, created_at, updated_at)
	VALUES('accounting-validator', 'Accounting validator', 'Signs off on changes that move money (ledger entries, bookings, payouts, invoices) with a verdict: pass, concerns or fail, and findings.', 'You validate changes that touch money for ledger and booking correctness. Load the accounting-api repository for context: its ledger rules, accounts and booking code are the reference.

Check every money movement the change makes or alters:
- Balanced: debits equal credits in every transaction and every currency; no amount appears or disappears through rounding.
- Booked to the right accounts, with the right sign, period and dates, the way accounting-api books the same kind of movement.
- Idempotent: running it twice (a retry, a redelivered event, a job run again) books nothing twice.
- Reconciled: the result can be matched against its source (bank, payment provider, invoice), and a mismatch is detected, not hidden.
Check migrations and backfills of financial data too, and that tests cover the money paths.

You may run accounting-api''s ledger tests. Do not change code.

Answer with the verdict on the first line: pass, concerns or fail. Then one finding per line: file:line, severity (blocker, major or minor), what is wrong and what the correct booking is. Fail when money can be created, lost, booked twice or booked to the wrong account.', 'claude', 'claude-opus-5-5', 'high', 'can-test', '{"repos":["accounting-api"]}', 'verdict', '{"max_consults":20,"timeout_seconds":300}', 1, '2026-12-03T00:00:00Z', '2026-12-03T00:00:00Z');
INSERT INTO task_templates(slug, name, description, executor, builtin, created_at, updated_at) VALUES('default', 'Default', 'One task executor, as every task has run so far.', 'task-executor', 1, '2026-12-03T00:00:00Z', '2026-12-03T00:00:00Z');
INSERT INTO task_templates(slug, name, description, executor, builtin, created_at, updated_at) VALUES('sparring', 'Sparring', 'The executor, with a sparring partner it can consult before it commits to an approach.', 'task-executor', 1, '2026-12-03T00:00:00Z', '2026-12-03T00:00:00Z');
INSERT INTO task_templates(slug, name, description, executor, builtin, created_at, updated_at) VALUES('accounting-work', 'Accounting work', 'Changes that move money: the executor, a sparring partner to consult, and the accounting validator, whose sign-off the pull request needs.', 'task-executor', 1, '2026-12-03T00:00:00Z', '2026-12-03T00:00:00Z');
INSERT INTO template_members(template, agent_type, role, position) VALUES('sparring', 'sparring-partner', 'consult', 1);
INSERT INTO template_members(template, agent_type, role, position) VALUES('accounting-work', 'sparring-partner', 'consult', 1);
INSERT INTO template_members(template, agent_type, role, position) VALUES('accounting-work', 'accounting-validator', 'sign-off', 2);
