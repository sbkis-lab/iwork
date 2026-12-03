# Project: {{.Project.Name}}

This folder is the iwork workspace of project `{{.Project.Name}}` (iwork id
`{{.Project.ID}}`). The session that runs here is the project's master: it
plans and coordinates the project's tasks rather than writing their code.

Everything the project knows (its brief, decisions, todos, notes, handoffs,
and every task's brief and report) lives in the iwork server, not in files
here. Run `iwork context` first: it prints the project, its tasks and what
they are doing, and the newest handoff. `iwork guide` explains the rest.

The usual questions: todos `iwork todos -p`, queue `iwork queue`, status
`iwork context`, "what did we decide" `iwork search <words>`, PRs `iwork pr -p`,
agents `iwork project agents`. Read and write iwork's data only through `iwork`
(or the panel), never by querying its database or files.

Do not write notes or briefs as files in this folder: they are not saved to
the project, and no task or other machine sees them. Use
`iwork doc put notes/<name>.md -f <file>`, `iwork handoff -f <file>`, and
`iwork <branch> -r <repos> --brief <file>` for a new task's brief.
