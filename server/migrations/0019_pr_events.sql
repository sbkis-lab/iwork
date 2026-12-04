-- compatible-with: 18
-- Besides comments, a task's agent is told what happens to its PR that no
-- comment says: checks failing on its head, a conflict with its base, a drop
-- from the merge queue. Each is a pr_reviews row of its kind, handed on with no
-- triage. pr_watch keeps what was last told: the head whose failure was told
-- (ci_oid), whether a conflict was, whether it was queued and since when it is
-- not (left_queue_at); seen is set once the PR's state at first sight was
-- recorded, which is never told.
ALTER TABLE pr_reviews ADD COLUMN kind TEXT NOT NULL DEFAULT 'comments';
ALTER TABLE pr_watch ADD COLUMN seen INTEGER NOT NULL DEFAULT 0;
ALTER TABLE pr_watch ADD COLUMN ci_oid TEXT NOT NULL DEFAULT '';
ALTER TABLE pr_watch ADD COLUMN conflict INTEGER NOT NULL DEFAULT 0;
ALTER TABLE pr_watch ADD COLUMN queued INTEGER NOT NULL DEFAULT 0;
ALTER TABLE pr_watch ADD COLUMN left_queue_at TEXT;
