-- compatible-with: 3
-- Pull requests synced from GitHub and linked to tasks, and todos with a kind
-- and an optional gate. Only additions: a v3 server keeps working, and what it
-- writes is an unsorted, ungated todo.

-- repo is GitHub's owner/name; it compares without case, as GitHub's does.
CREATE TABLE pull_requests (
	repo         TEXT NOT NULL COLLATE NOCASE,
	number       INTEGER NOT NULL,
	title        TEXT NOT NULL DEFAULT '',
	url          TEXT NOT NULL DEFAULT '',
	author       TEXT NOT NULL DEFAULT '',
	state        TEXT NOT NULL CHECK (state IN ('open', 'closed', 'merged')),
	draft        INTEGER NOT NULL DEFAULT 0,
	head_ref     TEXT NOT NULL DEFAULT '',
	base_ref     TEXT NOT NULL DEFAULT '',
	checks       TEXT NOT NULL DEFAULT 'none' CHECK (checks IN ('success', 'failure', 'pending', 'none')),
	review       TEXT NOT NULL DEFAULT 'none' CHECK (review IN ('approved', 'changes_requested', 'review_required', 'none')),
	created_at   TEXT,
	updated_at   TEXT,
	merged_at    TEXT,
	merge_commit TEXT,
	synced_at    TEXT NOT NULL,
	PRIMARY KEY (repo, number)
);
CREATE INDEX pull_requests_head ON pull_requests(head_ref);

-- A link may name a PR no sync has seen yet; the next one fills it in.
-- unlinked_at keeps a link someone removed from coming back by branch.
CREATE TABLE task_prs (
	task_id     TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	repo        TEXT NOT NULL COLLATE NOCASE,
	number      INTEGER NOT NULL,
	linked_by   TEXT NOT NULL CHECK (linked_by IN ('agent', 'branch', 'operator')),
	linked_at   TEXT NOT NULL,
	unlinked_at TEXT,
	PRIMARY KEY (task_id, repo, number)
);
CREATE INDEX task_prs_pr ON task_prs(repo, number);

-- NULL is an unsorted todo, a state older clients keep creating.
ALTER TABLE todos ADD COLUMN kind TEXT CHECK (kind IN ('fix', 'improve', 'check', 'decide'));
ALTER TABLE todos ADD COLUMN gate_kind TEXT CHECK (gate_kind IN ('merge', 'deploy', 'date', 'manual'));
ALTER TABLE todos ADD COLUMN gate_repo TEXT COLLATE NOCASE;
ALTER TABLE todos ADD COLUMN gate_number INTEGER;
ALTER TABLE todos ADD COLUMN gate_date TEXT;
ALTER TABLE todos ADD COLUMN gate_text TEXT;
ALTER TABLE todos ADD COLUMN gate_opened_at TEXT;
ALTER TABLE todos ADD COLUMN gate_opened_by TEXT CHECK (gate_opened_by IN ('sync', 'operator', 'agent'));
CREATE INDEX todos_waiting ON todos(gate_kind, gate_repo, gate_number) WHERE gate_kind IS NOT NULL AND gate_opened_at IS NULL;
