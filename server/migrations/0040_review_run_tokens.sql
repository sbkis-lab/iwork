-- compatible-with: 39
-- What each review agent turn used, the same for both agents: uncached input,
-- cache reads, cache writes and output (reasoning included). Turns from before
-- this have none recorded.
ALTER TABLE code_review_runs ADD COLUMN input_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE code_review_runs ADD COLUMN cached_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE code_review_runs ADD COLUMN cache_write_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE code_review_runs ADD COLUMN output_tokens INTEGER NOT NULL DEFAULT 0;
