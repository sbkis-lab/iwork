-- compatible-with: 10
-- Settings the panel keeps in the database, so every machine on it shares
-- them: one row per key, the value as text, validated by the server that
-- writes it. A key with no row has its default. A v10 server never reads or
-- writes the table.
CREATE TABLE settings (
	key        TEXT PRIMARY KEY,
	value      TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	updated_on TEXT REFERENCES servers(id)
);

-- What the sync learned about each pull request beyond 0004 and 0009: whether
-- it can merge, the auto-merge and merge-queue state, who merged it, the head
-- commit, the checks that fail or still run (a JSON list of name, state and
-- details URL, newest sync's), and the release that holds a merged PR (NULL
-- until a sync has looked, empty once it has and found none). A v10 server
-- writes rows without them and they keep their defaults.
ALTER TABLE pull_requests ADD COLUMN mergeable         TEXT NOT NULL DEFAULT '' CHECK (mergeable IN ('', 'mergeable', 'conflicting', 'unknown'));
ALTER TABLE pull_requests ADD COLUMN merge_state       TEXT NOT NULL DEFAULT '' CHECK (merge_state IN
	('', 'clean', 'blocked', 'behind', 'dirty', 'unstable', 'has_hooks', 'draft', 'unknown'));
ALTER TABLE pull_requests ADD COLUMN auto_merge        TEXT NOT NULL DEFAULT '' CHECK (auto_merge IN ('', 'squash', 'merge', 'rebase'));
ALTER TABLE pull_requests ADD COLUMN auto_merge_by     TEXT NOT NULL DEFAULT '';
ALTER TABLE pull_requests ADD COLUMN auto_merge_at     TEXT;
ALTER TABLE pull_requests ADD COLUMN queue_state       TEXT NOT NULL DEFAULT '';
ALTER TABLE pull_requests ADD COLUMN queue_position    INTEGER NOT NULL DEFAULT 0;
ALTER TABLE pull_requests ADD COLUMN queue_enqueued_at TEXT;
ALTER TABLE pull_requests ADD COLUMN queue_required    INTEGER NOT NULL DEFAULT 0;
ALTER TABLE pull_requests ADD COLUMN merged_by         TEXT NOT NULL DEFAULT '';
ALTER TABLE pull_requests ADD COLUMN head_oid          TEXT NOT NULL DEFAULT '';
ALTER TABLE pull_requests ADD COLUMN failing_checks    TEXT NOT NULL DEFAULT '[]';
ALTER TABLE pull_requests ADD COLUMN released_in       TEXT;
-- The logins assigned to a pull request (a JSON list), and whether a reviewer
-- is a bot, as GitHub types its account.
ALTER TABLE pull_requests ADD COLUMN assignees         TEXT NOT NULL DEFAULT '[]';
ALTER TABLE pr_reviewers  ADD COLUMN bot               INTEGER NOT NULL DEFAULT 0;

-- The merge methods a repository allows, from the last sync that saw one of
-- its pull requests: a row per repo, written whole.
CREATE TABLE pr_repos (
	repo               TEXT PRIMARY KEY COLLATE NOCASE,
	squash_allowed     INTEGER NOT NULL DEFAULT 0,
	merge_allowed      INTEGER NOT NULL DEFAULT 0,
	rebase_allowed     INTEGER NOT NULL DEFAULT 0,
	auto_merge_allowed INTEGER NOT NULL DEFAULT 0,
	synced_at          TEXT NOT NULL
);
