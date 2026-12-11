-- compatible-with: 25
-- A new install runs its agents itself, with no terminal: most people who are
-- new to iwork do not use tmux. A database that has been used, with a task, a
-- project or a session, keeps the tmux it has.
INSERT INTO settings(key, value, updated_at, updated_on)
SELECT 'run_agents', 'iwork', strftime('%Y-%m-%dT%H:%M:%SZ', 'now'), NULL
WHERE NOT EXISTS (SELECT 1 FROM tasks) AND NOT EXISTS (SELECT 1 FROM projects) AND NOT EXISTS (SELECT 1 FROM sessions)
AND NOT EXISTS (SELECT 1 FROM settings WHERE key = 'run_agents');
