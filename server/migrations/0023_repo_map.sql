-- compatible-with: 22
-- What each repository is and which others it uses, so an agent that changes
-- one knows who depends on it. Names are the folders of the clones, as '-r'
-- takes them; repo uses uses, for what. updated_by says whose word an entry is:
-- a draft by an agent never replaces the operator's.
CREATE TABLE repo_map (
	name       TEXT PRIMARY KEY COLLATE NOCASE,
	about      TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL,
	updated_by TEXT NOT NULL CHECK (updated_by IN ('operator', 'agent'))
);
CREATE TABLE repo_uses (
	repo TEXT NOT NULL COLLATE NOCASE REFERENCES repo_map(name) ON DELETE CASCADE ON UPDATE CASCADE,
	uses TEXT NOT NULL COLLATE NOCASE,
	what TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (repo, uses),
	CHECK (repo != uses)
);
CREATE INDEX repo_uses_uses ON repo_uses(uses);

-- Repositories a code review's agents read beside its pull requests, at the
-- commit they were opened at: evidence points into them. name is the clone's
-- folder, and repo its owner/name on GitHub, when it has one there.
CREATE TABLE code_review_repos (
	review_id INTEGER NOT NULL REFERENCES code_reviews(id) ON DELETE CASCADE,
	name      TEXT NOT NULL COLLATE NOCASE,
	repo      TEXT NOT NULL DEFAULT '',
	oid       TEXT NOT NULL,
	opened_at TEXT NOT NULL,
	PRIMARY KEY (review_id, name)
);
