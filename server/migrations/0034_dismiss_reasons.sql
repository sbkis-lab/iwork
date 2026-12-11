-- compatible-with: 33
-- Why the operator set an agent's finding aside: it was wrong, the author
-- meant it, it was not worth a comment, or another finding said it. A finding
-- the author meant is not a wrong one, and the review stats tell them apart.
ALTER TABLE code_review_findings ADD COLUMN dismiss_reason TEXT NOT NULL DEFAULT ''
	CHECK (dismiss_reason IN ('', 'wrong', 'intentional', 'low-value', 'duplicate'));
