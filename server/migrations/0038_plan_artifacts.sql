-- compatible-with: 37
-- A design the plan's lead made as a Claude artifact is a plan part of its own
-- kind: a link with the stories and flows it shows. The kind check lists the
-- kinds, so the table is rebuilt with one more; an older server reads the new
-- rows as a kind it does not know and leaves them out.
CREATE TABLE plan_parts_new (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	plan_id    INTEGER NOT NULL REFERENCES plans(id) ON DELETE CASCADE,
	kind       TEXT NOT NULL CHECK (kind IN ('model', 'flow', 'behaviour', 'repo', 'claim', 'artifact')),
	name       TEXT NOT NULL DEFAULT '',
	body       TEXT NOT NULL,
	position   INTEGER NOT NULL,
	updated_at TEXT NOT NULL
);
INSERT INTO plan_parts_new SELECT id, plan_id, kind, name, body, position, updated_at FROM plan_parts;
DROP TABLE plan_parts;
ALTER TABLE plan_parts_new RENAME TO plan_parts;
CREATE INDEX plan_parts_plan ON plan_parts(plan_id, kind, position);
CREATE UNIQUE INDEX plan_parts_name ON plan_parts(plan_id, kind, name) WHERE name <> '';
