-- compatible-with: 26
-- The commit a reviewer's latest review was given on: an approval at the PR's
-- newest commit still stands, one on an older commit is of code since changed.
ALTER TABLE pr_reviewers ADD COLUMN commit_oid TEXT NOT NULL DEFAULT '';
