-- compatible-with: 38
-- The operator may count the plan analyzer's last answer as covering the plan
-- as it is now, when the plan's consults are used up or the lead's later edits
-- were small. The mark is kept apart from updated_at: counting a review is not
-- a change to the plan, and the ready check compares the two.
ALTER TABLE plans ADD COLUMN review_counted_at TEXT;
ALTER TABLE plans ADD COLUMN review_counted_consult INTEGER;
