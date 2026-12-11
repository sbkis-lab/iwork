-- compatible-with: 25
-- A review's agents can also read another pull request beside the change, such
-- as one it depends on. pr is its number, 0 for a repository at its main, and
-- base_oid where it left its base, so what it changes can be read.
CREATE TABLE code_review_repos_new (
	review_id INTEGER NOT NULL REFERENCES code_reviews(id) ON DELETE CASCADE,
	name      TEXT NOT NULL COLLATE NOCASE,
	pr        INTEGER NOT NULL DEFAULT 0,
	repo      TEXT NOT NULL DEFAULT '',
	oid       TEXT NOT NULL,
	base_oid  TEXT NOT NULL DEFAULT '',
	opened_at TEXT NOT NULL,
	PRIMARY KEY (review_id, name, pr)
);
INSERT INTO code_review_repos_new(review_id, name, repo, oid, opened_at) SELECT review_id, name, repo, oid, opened_at FROM code_review_repos;
DROP TABLE code_review_repos;
ALTER TABLE code_review_repos_new RENAME TO code_review_repos;
