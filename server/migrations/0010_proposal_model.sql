-- compatible-with: 9
-- What a proposed task's agent starts on, as the assistant chose it and the
-- operator may change it before Start: the CLI, its model and effort (empty
-- means iwork's own default), and the assistant's one-line reason for the
-- model. A v9 server leaves the columns as they are and reads proposals
-- without them.
ALTER TABLE assistant_actions ADD COLUMN agent  TEXT NOT NULL DEFAULT '';
ALTER TABLE assistant_actions ADD COLUMN model  TEXT NOT NULL DEFAULT '';
ALTER TABLE assistant_actions ADD COLUMN effort TEXT NOT NULL DEFAULT '';
ALTER TABLE assistant_actions ADD COLUMN why    TEXT NOT NULL DEFAULT '';
