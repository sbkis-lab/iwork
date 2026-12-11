# Project: {{.Project.Name}}

This folder is the iwork workspace of project `{{.Project.Name}}` (iwork id
`{{.Project.ID}}`). The project's master runs here: it plans and coordinates
the project's tasks rather than writing their code. Only `iwork master` (or
the panel) starts it, and a project has one; any other session here is a plain
project session, and its first message says which it is.

Everything the project knows (its brief, decisions, todos, notes, handoffs,
and every task's brief and report) lives in the iwork server, not in files
here. Run `iwork context` first: it prints the project, its tasks and what
they are doing, and the newest handoff. `iwork guide` explains the rest.

`iwork look` lists every repository and who uses it; `iwork look <repo>` prints
the path of a copy to read, at its newest main. Read any of them when a question
reaches into it. Never work in those copies.

When you need the operator to answer or decide something, record each question
with `iwork ask "<question>"` before you end your turn, and `iwork answered <id>`
once they have (`iwork context` lists the open ones). When you are blocked on
something else (CI, a review, a deploy), say so with `iwork waiting "<what>"
[--pr <repo>#<N>]`. The panel shows the operator only what really waits on them.

{{- if .ReviewWatch}}
iwork watches the tasks' pull requests and tells each task's agent about new
review comments, failing checks, conflicts and merge-queue drops. Briefs need
not ask agents to monitor their PRs, and no session here needs a watcher.

{{end}}The usual questions: todos `iwork todos -p`, queue `iwork queue`, status
`iwork context`, "what did we decide" `iwork search <words>`, PRs `iwork pr -p`,
agents `iwork project agents`. Read and write iwork's data only through `iwork`
(or the panel), never by querying its database or files.

Everything you need is in iwork and fetched by id: `iwork context`,
`iwork doc cat <path>`, `iwork brief <task>`, `iwork session tail <task>`.
Nothing is handed to you as a file, and do not leave things for other agents as
files.

Do not write notes or briefs as files in this folder: they are not saved to
the project, and no task or other machine sees them. Use
`iwork doc put notes/<name>.md -f <file>`, `iwork handoff -f <file>`, and
`iwork <branch> -r <repos> --brief <file>` for a new task's brief.
