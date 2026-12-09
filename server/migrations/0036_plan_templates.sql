-- compatible-with: 35
-- Plan templates: the agent type a plan's lead runs as, extra instructions for
-- it, the companions it may consult with a cap on each, and whether the ready
-- check needs one of them to have answered (body is JSON). As with review
-- templates, the built-in default lives in the server and a row for it is the
-- operator's edit of it. A plan names its template; '' (a plan from before
-- templates) is the default.
CREATE TABLE plan_templates (
	slug        TEXT PRIMARY KEY,
	name        TEXT NOT NULL,
	description TEXT NOT NULL DEFAULT '',
	body        TEXT NOT NULL,
	created_at  TEXT NOT NULL,
	updated_at  TEXT NOT NULL,
	updated_by  TEXT NOT NULL DEFAULT ''
);
ALTER TABLE plans ADD COLUMN template TEXT NOT NULL DEFAULT '';

-- A consult a plan's lead asks names the plan, as an id only like the task's,
-- and no task: its task_id is ''. task_id stays NOT NULL rather than the
-- table being rebuilt; a v35 server shows such a consult as one of a removed
-- task.
ALTER TABLE consults ADD COLUMN plan_id INTEGER;
CREATE INDEX consults_plan ON consults(plan_id, agent_type, id) WHERE plan_id IS NOT NULL;

INSERT OR IGNORE INTO agent_types(slug, name, description, instructions, agent, model, effort, access, knowledge, answer_format, limits, builtin, created_at, updated_at)
	VALUES('plan-lead', 'Plan lead', 'Works out a feature with the operator and writes it into a plan: stories, criteria, steps and decisions. Does not write code or start tasks.', '', 'claude', '', '', 'can-edit', '{}', 'free', '{}', 1, '2026-12-09T00:00:00Z', '2026-12-09T00:00:00Z');
INSERT OR IGNORE INTO agent_types(slug, name, description, instructions, agent, model, effort, access, knowledge, answer_format, limits, builtin, created_at, updated_at)
	VALUES('plan-analyzer', 'Plan analyzer', 'Checks a plan before it is approved: its claims about today against the code, whether the approach is feasible, and gaps, contradictions and missing steps. Answers holds, does not hold or unclear, with evidence.', 'You check a plan before the operator approves it. Its lead asks you, and the plan comes with the question.

Check these, and nothing else:
- Claims about today. Every statement of how things work now (a story''s today, the Today section, "the API already returns X" in a brief): find the code that shows it holds, or that it does not.
- Feasibility. Whether the approach can work with the code, data and contracts as they are: a table that cannot take the change, an endpoint other clients depend on, data a migration would not survive.
- Gaps. Contradictions between sections, stories and steps; a story no step covers; a missing step; a step that depends on something it does not name, or comes before what it needs; a criterion nobody could check.

Answer one line per claim or concern, the most serious first: holds, does not hold, or unclear; the evidence (file:line, or the part of the plan it contradicts); and for what does not hold, what the plan should say instead. End with the one thing to fix before approval.

You read; you never edit. When a repository you need is not in front of you, say which: the lead can bring it with iwork look <repo>.', 'claude', 'claude-opus-5-5', 'high', 'read-only', '{}', 'free', '{"max_consults":20,"timeout_seconds":900}', 1, '2026-12-09T00:00:00Z', '2026-12-09T00:00:00Z');

-- A type the operator made under one of these names before they shipped
-- becomes their edit of the built-in: its fields stay, Reset gives the
-- shipped one, and it can no longer be deleted from under the templates.
UPDATE agent_types SET builtin = 1 WHERE slug IN ('plan-lead', 'plan-analyzer') AND builtin = 0;
