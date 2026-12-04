-- compatible-with: 6
-- The agent session that took a todo for its task ('iwork todo take'). Only
-- shown, never relied on: a v6 server that assigns a todo leaves it as it was.
ALTER TABLE todos ADD COLUMN assigned_session TEXT REFERENCES sessions(id) ON DELETE SET NULL;
