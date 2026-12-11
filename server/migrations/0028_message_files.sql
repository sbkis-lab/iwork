-- compatible-with: 27
-- Files the operator attached to a message for an agent, such as screenshots:
-- paths under the server's uploads folder, as a JSON list.
ALTER TABLE session_messages ADD COLUMN files TEXT NOT NULL DEFAULT '[]';
