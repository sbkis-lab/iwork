-- compatible-with: 36
-- A plan's design in the shapes a code review's overview uses, so a plan and
-- the review of what was built from it can be compared: entities of the data
-- model with their fields, flows with their steps, behaviour before and after,
-- what happens to other repositories, and the plan analyzer's verdicts on the
-- plan's claims. Each part is one row with its kind and a JSON body, as a
-- review keeps its overview, so the shapes can follow the review's without a
-- migration; rows rather than one document give each part an id and an order
-- the lead edits one at a time. name is an entity's or a flow's, and empty for
-- the other kinds. summary is the plan's outcome in one line.
ALTER TABLE plans ADD COLUMN summary TEXT NOT NULL DEFAULT '';

CREATE TABLE plan_parts (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	plan_id    INTEGER NOT NULL REFERENCES plans(id) ON DELETE CASCADE,
	kind       TEXT NOT NULL CHECK (kind IN ('model', 'flow', 'behaviour', 'repo', 'claim')),
	name       TEXT NOT NULL DEFAULT '',
	body       TEXT NOT NULL,
	position   INTEGER NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX plan_parts_plan ON plan_parts(plan_id, kind, position);
CREATE UNIQUE INDEX plan_parts_name ON plan_parts(plan_id, kind, name) WHERE name <> '';
