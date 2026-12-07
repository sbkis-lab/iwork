-- compatible-with: 23
-- A code review goes on after it is sent. code_review_rounds is each sending of
-- a PR's review: the verdict, the commit it was about, and the comments as they
-- went out; last_finding is the newest finding there was then, so later ones are
-- known to be new. Later the review's master checks what became of them: a sent
-- finding gets an outcome, and checked (JSON) says what it found, what shows it
-- and what is left to say. evidence_at (JSON, PR to base and head) are the
-- commits a finding's own evidence points into once it was sent, so the page
-- keeps showing the code it was about; empty means the review's commits now.
-- round is the sending a finding last went out with. news (JSON) is what was
-- pushed to a PR since the commits its review is at.
CREATE TABLE code_review_rounds (
	id        INTEGER PRIMARY KEY AUTOINCREMENT,
	review_id INTEGER NOT NULL REFERENCES code_reviews(id) ON DELETE CASCADE,
	repo      TEXT NOT NULL,
	number    INTEGER NOT NULL,
	verdict   TEXT NOT NULL,
	summary   TEXT NOT NULL DEFAULT '',
	url       TEXT NOT NULL DEFAULT '',
	head_oid  TEXT NOT NULL,
	findings  TEXT NOT NULL DEFAULT '[]',
	sent_at   TEXT NOT NULL,
	last_finding INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX code_review_rounds_review ON code_review_rounds(review_id, id);
ALTER TABLE code_review_prs ADD COLUMN news TEXT NOT NULL DEFAULT '';
ALTER TABLE code_review_findings ADD COLUMN round INTEGER NOT NULL DEFAULT 0;
ALTER TABLE code_review_findings ADD COLUMN evidence_at TEXT NOT NULL DEFAULT '';
ALTER TABLE code_review_findings ADD COLUMN outcome TEXT NOT NULL DEFAULT '' CHECK (outcome IN ('', 'fixed', 'partly', 'not_fixed', 'disputed'));
ALTER TABLE code_review_findings ADD COLUMN checked TEXT NOT NULL DEFAULT '';

-- Reviews sent before this are their first round. Which commits one was sent at
-- was not kept: if it was updated after that, its round names the later ones.
INSERT INTO code_review_rounds(review_id, repo, number, verdict, summary, url, head_oid, findings, sent_at, last_finding)
	SELECT p.review_id, p.repo, p.number, p.verdict, p.summary, p.post_url, p.head_oid,
		(SELECT json_group_array(json_object('ref', CASE WHEN f.source = 'operator' THEN 'Y' ELSE 'F' END || f.num, 'title', f.title, 'comment', f.comment, 'path', f.path, 'line', f.line))
			FROM code_review_findings f WHERE f.review_id = p.review_id AND f.repo = p.repo AND f.number = p.number AND f.posted_at IS NOT NULL), p.posted_at,
		coalesce((SELECT max(f.id) FROM code_review_findings f WHERE f.review_id = p.review_id AND f.created_at <= p.posted_at), 0)
	FROM code_review_prs p WHERE p.post_state = 'posted' AND p.posted_at IS NOT NULL;
UPDATE code_review_findings SET round = 1, evidence_at = (SELECT json_group_object(p.repo || '#' || p.number, json_array(p.base_oid, p.head_oid)) FROM code_review_prs p WHERE p.review_id = code_review_findings.review_id)
	WHERE posted_at IS NOT NULL;
