-- compatible-with: 19
-- The failing checks last told to a PR's agent, with their own verdict lines:
-- a check that fails again the same way, with a verdict of its own (a review
-- bot that wants a human), is not told again on every push.
ALTER TABLE pr_watch ADD COLUMN ci_sig TEXT NOT NULL DEFAULT '';
