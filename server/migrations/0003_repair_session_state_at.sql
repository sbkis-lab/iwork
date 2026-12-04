-- compatible-with: 2
-- Data repair, no schema change: a session whose state_at is older than its
-- latest start or resume (it has not ended) gets that moment as state_at, as
-- a registration sets it. Safe to run twice; later changes of state keep their
-- own, later, time.

UPDATE sessions
SET state_at = (SELECT max(e.at) FROM session_events e WHERE e.session_id = sessions.id AND e.event IN ('started', 'resumed'))
WHERE ended_at IS NULL
	AND (SELECT max(e.at) FROM session_events e WHERE e.session_id = sessions.id AND e.event IN ('started', 'resumed')) > state_at;
