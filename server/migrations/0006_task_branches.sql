-- compatible-with: 5
-- Every branch a task has had checked out, per repo: reported by the CLI when
-- it creates a task or adds a repo, and seen by the server's scan of the task
-- folders on its machine. Only an addition; a v5 server never reads it.

-- repo is the repo's name without its owner, in lower case, so one branch is
-- one row however its name was written. current: checked out in the task's
-- folder when last looked at. last_seen moves when the row is written, not on
-- every scan that finds it unchanged.
CREATE TABLE task_branches (
	task_id    TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	repo       TEXT NOT NULL CHECK (repo = lower(repo)),
	branch     TEXT NOT NULL,
	worktree   TEXT NOT NULL DEFAULT '',
	first_seen TEXT NOT NULL,
	last_seen  TEXT NOT NULL,
	current    INTEGER NOT NULL DEFAULT 1 CHECK (current IN (0, 1)),
	source     TEXT NOT NULL CHECK (source IN ('cli', 'scan')),
	PRIMARY KEY (task_id, repo, branch)
);

INSERT INTO task_branches(task_id, repo, branch, worktree, first_seen, last_seen, current, source)
	SELECT tr.task_id, lower(tr.repo), tr.branch, tr.repo, tr.added_at, coalesce(tr.removed_at, tr.added_at),
		tr.removed_at IS NULL AND t.status = 'active', 'cli'
	FROM task_repos tr JOIN tasks t ON t.id = tr.task_id WHERE tr.branch <> ''
	ORDER BY tr.removed_at IS NULL DESC
	ON CONFLICT(task_id, repo, branch) DO NOTHING;
