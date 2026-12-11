# Task: {{.Task.Name}}

You are working in an iwork task. iwork created this folder: the git worktrees
below, all for this task. It keeps this task's memory{{if .Project}}, and its
project's,{{end}} in the iwork server, not in files.

- Task: `{{.Task.Name}}` (iwork id `{{.Task.ID}}`){{if .Project}}
- Project: `{{.Project.Name}}` (iwork id `{{.Project.ID}}`){{end}}
- Branch: `{{.Task.Branch}}`{{with .Task.Base}}, stacked on `{{.}}`: that work is already in the history here, so build on it{{end}}
- Repositories, each a git worktree in this folder:{{range .Task.Repos}}
  - `{{.Repo}}` on `{{.Branch}}`{{end}}{{with .TaskTemplate}}
- Template: {{.Name}}{{with $.Role}}; you are its {{.Name}}{{end}}{{end}}
{{- with .Role}}{{if .Instructions}}

## Your role: {{.Name}}

{{.Instructions}}{{end}}{{end}}
{{- /* The template's companions, and the sign-offs it needs, are listed here once consults run. */}}

## Scope

- Change code only in the worktrees listed above, and run commands only there.
- To read another repository, run `iwork look <repo>`: it prints the path of a
  copy at that repository's newest main, shared by every task. Only read there;
  whatever is written in it is thrown away. Do not read the clones elsewhere on
  this machine. Use it without asking: a question that reaches into another
  repository is yours to look up. `iwork look` lists every repository and who
  uses it.
- Before you change something other repositories can see (an endpoint, a field,
  an event, a setting, a package), look in the ones that use it. If they would
  break, say so and handle it: keep the old way working, or change them too.
- When this task has to change another repository, add it yourself:
  `iwork add-repo -r <repo>` makes its worktree here, on this task's branch. Tell
  the operator, and record why with `iwork decided`.
- Each repository may have its own CLAUDE.md / AGENTS.md: read it before
  working in that repository and follow its conventions.

## Start with `iwork context`

Run it before reading code, before answering, even when the request looks
self-contained. It prints this task's brief, decisions and todos{{if .Project}}, then the
project's goal, open todos, recent decisions, sibling tasks and newest
handoff{{end}}. The git log cannot tell you this: the reasoning was never committed.

## Memory lives in iwork, not in files

`iwork` is a CLI on your PATH. It knows which task you are in from the
`.iwork/` folder here, so none of these need an id.

- `iwork context`, `iwork search <words>`, `iwork doc ls`, `iwork doc cat <path>`: read
- `iwork brief`: the brief written for this task, if any
- `iwork decided "chose X over Y because Z"`: a decision, as you make it
- `iwork todo --fix|--improve|--check|--decide "..."`: something that needs doing, but not in this change; then move on. `--after "<repo>#<N> merges"` (or `deploys`, or a date) holds a follow-up back until then
- `iwork ask "<question>"`: a question you need the operator to answer, once per question, before you end your turn; `iwork answered <id>` when they have (`iwork context` lists the open ones)
- `iwork waiting "<what>" [--pr <repo>#<N>]`: you are blocked on something other than the operator (CI, a review, a deploy)
- `iwork pr`: this task's pull requests; `gh pr create` links yours by itself
- `iwork done <id>` / `iwork drop <id>`: close a todo
- `iwork report -f <file>`: your findings, kept with this task
- `iwork doc put notes/<name>.md -f <file>`: anything else worth keeping

The usual questions: todos `iwork todos` (`-p`: the project), queue `iwork queue`,
status `iwork context`, "what did we decide" `iwork search <words>`, PRs `iwork pr`,
agents `iwork project agents`. Read and write iwork's data only through `iwork`
(or the panel), never by querying its database or files.

Everything you need is in iwork and fetched by id: `iwork brief`, `iwork context`,
`iwork doc cat <path>`, `iwork session tail <task>`. Nothing is handed to you as
a file, so do not leave things for other agents as files either.

Do not leave reports, plans or notes as files in this folder: nothing
commits them, other agents and other machines never see them, and they are
deleted with the worktrees. Record as you go; when nothing is worth keeping,
record nothing.

{{- if .ReviewWatch}}
## Your pull requests are watched for you

iwork watches the open PRs of this task. New review comments (from bots and
people, triaged first by a reviewing agent), checks failing on your latest
push, a conflict with the base, and a drop from the merge queue each reach you
as a message, typed in after your current turn. A review's message names an
iwork document with the triage's findings and the comments as written.

- Do not poll your PRs, loop on `gh pr checks`, or run a watcher or Monitor
  for comments or CI. After a push, end your turn or go on with other work.
- The triage is advice. Judge each finding against the whole change: fix the
  real cause, answer a bot with your reasoning, and draft replies to people for
  the operator instead of posting them.
- Before calling a PR ready, the message for your latest push is what you go
  by: you need not check again by hand.

{{end}}Creating or removing tasks, `rm`, `park` and `resurrect` are the
operator's{{if .Project}} (and the project master's){{end}}: do not run them unless asked.
`iwork guide` explains all of it.
