-- compatible-with: 39
-- A task's agent made its project's master ('iwork project from-task') keeps
-- running in the task folder. The task it came from is what lets it keep the
-- role when it registers from there, and what keeps that folder from being
-- removed under it.
ALTER TABLE sessions ADD COLUMN promoted_from TEXT;
