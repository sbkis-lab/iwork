-- compatible-with: 17
-- An edited PR comment is news: reviewers rewrite their summary comment in
-- place. Each edit is kept as a row of its own (id@edited_at), so the version
-- a review triaged stays as it was.
ALTER TABLE pr_comments ADD COLUMN edited_at TEXT NOT NULL DEFAULT '';
