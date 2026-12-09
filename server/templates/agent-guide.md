# iwork for agents

You are working inside iwork: a tool that gives each task its own folder of git
worktrees, groups tasks into projects, and keeps everything a task or project
knows in the iwork server. `iwork guide` prints this.

## Where you are

`iwork whoami` names it. A **task agent** works in a task folder: the worktrees of
one change, with a `.iwork/` marker naming the task's id and, if it has one, its
project's. A **master** works in a project's workspace and coordinates that
project's tasks. Every `iwork` command reads the marker, so none of them needs
an id or a project name from you.

A task starts from a **template**: the agent type it runs as (its executor) and
the companions it may consult or needs a sign-off from. `iwork context` names
the template and your role, and gives your role's instructions when it has any;
follow them as you would the brief. When it lists companions, ask one with
`iwork consult <slug> "<question>"` (`--diff` adds your change so far, `--doc
<path>` an iwork document): it reads your worktrees, cannot change them, and
answers in a few minutes. Consult before you commit to an approach you are
unsure of or a change that is hard to undo; the answer is advice, the decision
is yours. A project has one master, started with
`iwork master`; another session in its workspace is a plain project session,
and `iwork context` and `iwork project agents` name the master.

## The rule

**Memory lives in iwork, not in files.** Decisions, todos, notes, briefs, reports
and handoffs go to the server, where every other agent, the operator's panel
and every other machine sees them. A file you leave in the task folder is seen
by no one, is never committed, stops the task from being culled, and is
deleted with the worktrees. The hooks point such files out; put them where they
belong.

Everything you need is in iwork, fetched by id: `iwork brief`, `iwork context`,
`iwork doc cat <path>`, `iwork session tail <task>`. Nothing is handed to you as
a file, and nothing you leave for another agent should be one: store it in
iwork (`iwork doc put`, `iwork report`, `iwork handoff`).

## Start here

```bash
iwork context        # this task's brief, decisions and todos, then the project's
                     # goal, open todos, recent decisions, sibling tasks, newest handoff
```

Then, as you need:

```bash
iwork search <words>        # the log, todos and every document; --task for this
                            # task's own, --all for every project
iwork doc ls                # the project's documents, and each task's
iwork doc cat <path>        # e.g. notes/retry-design.md, tasks/feat-x/report.md
iwork brief [<task>]        # the brief a task was given
iwork report <task>         # what another task found, even after it was culled
iwork task show <task>      # any task's context
iwork project agents --json # who is live in the project, on which machine and pane
```

Search wants words, not regular expressions: every word must appear, the last
may be the start of one, and case and accents are ignored.

## When the operator asks

| The operator asks | You run |
|---|---|
| "What todos do we have?", "What's left?" | `iwork todos`, then `iwork todos -p` for the whole project |
| "What's in the queue?" | `iwork queue`; todos you took are in progress, not queued |
| "Where are we?", "Status?" | `iwork context`, then summarise |
| "What did we decide about X?" | `iwork search X` |
| "What PRs do we have?" | `iwork pr` (`-p` for the project) |
| "Who's working on what?" | `iwork project agents` |
| "Write this down for later" | `iwork todo --<kind> "..."`, plus `iwork queue <id>` if it should be picked up |
| "Pick these up" | `iwork todo take <ids>` |
| "What's waiting on me?" | `iwork todos --kind decide` plus the ready follow-ups in `iwork context`; the panel's Now page shows all of it |

iwork's data is read and written only through the `iwork` command (or the panel),
never by querying its database or files directly.

## Record as you go

| When | Command |
|---|---|
| You chose between approaches | `iwork decided "chose X over Y because Z"` |
| Something needs doing, but not in this change | `iwork todo --fix\|--improve\|--check\|--decide "..."`, then move on |
| A follow-up that waits on a PR or a date | `iwork todo --check --after "<repo>#<N> deploys" "..."` |
| You opened a PR some other way than `gh pr create` here | `iwork pr <url>` |
| You start working on a todo | `iwork todo take <id>`, so no other agent starts on it; `iwork todo release <id>` if you stop. `iwork done <id>` closes it |
| A todo is done, or no longer wanted | `iwork done <id>` / `iwork drop <id>` |
| A decision no longer holds | `iwork decided --replaces d12 "..."`, or `iwork revoke d12 "why"` |
| You shipped something a PR URL does not explain | `iwork log --shipped "..."` |
| You found something out | `iwork report -f findings.md` |
| Anything else worth keeping | `iwork doc put notes/<name>.md -f file.md` (`-f -` reads stdin) |

Each is one entry, safe while sibling tasks record too. Entries are single
lines of at most 800 characters. A PR URL is logged for you when `gh pr create`
runs. When nothing is worth keeping, record nothing: a padded log is worse
than a short one.

## Your pull requests are watched for you

While PR review triage is on (the panel's Settings, or the switch on its PR
reviews page), iwork watches the open PRs of every task and tells the task's
agent, after its current turn, about new review comments (triaged first by a
reviewing agent, whose findings are an iwork document), checks failing on the
latest push, a conflict with the base, and a drop from the merge queue. Do not
poll PRs or run watchers for them. The PR feedback page lists every hand-off.
Your session's first message says whether the watch is on.

## Ending a turn

The operator's panel lists the agents waiting for them, and a turn that ends is
not by itself a reason to wait. Say which kind of stop this is:

```bash
iwork ask "which plan should the export use, A or B?" --recommend "A, it keeps the old columns"
iwork waiting "CI on rent-api#2328" --pr rent-api#2328
iwork answered q12 --note "they chose A"
```

- `iwork ask` is a question you need the operator to answer before you can go
  on, once per question. It prints its id (`q12`), stays open across turns and
  shows in the panel's inbox until it is closed. When the operator answers it
  in the session, mark it with `iwork answered <id>`; `iwork context` lists
  your open questions. An answer the operator gave in your session is also
  noticed when the turn ends, but only you know it settled the question.
- `iwork waiting` says you are blocked on something that is not the operator:
  CI, a review, a deploy, a person. With `--pr` it ends by itself when that
  pull request merges, its checks finish or it is reviewed. Do not use it
  when you also have a question for the operator.
- Both are cleared when your next turn starts (an open question is not).

Every todo has a kind, and `iwork todo` needs one:

| Kind | When |
|---|---|
| `--fix` | something is broken or wrong and needs correcting |
| `--improve` | it works, but should be better: a refactor, speed, polish |
| `--check` | look at or verify something later, often once a PR merges or ships |
| `--decide` | a question for the operator to settle; you cannot settle it yourself |

A follow-up that only makes sense once something has happened takes
`--after`, and waits until then: it cannot be queued, and `iwork context`
lists it under "Waiting on", then under "Ready follow-ups" once it opens.

```bash
iwork todo --check --after "rent-frontend-v2#2389 deploys" "Look at the staff org page with real data"
iwork todo --improve --after "rent-api#812 merges" "drop the offset fallback"
iwork todo --decide "keep the legacy export, or drop it with the v2 API?"
iwork todo --check --after 2026-12-24 "renew the trial plans?"
```

`<repo>#<N> merges` opens when that PR merges; `deploys` (or `is released`,
`ships`) when its merge is in a published release; a date on that day; any
other words only when someone runs `iwork gate open <id>`. A todo whose text
starts with "after", "once" or "when" usually wants `--after`.
`iwork todo gate <id> "<condition>"` gives an existing todo a gate or changes it; `--clear` removes it.

Your task's PRs are in `iwork context` with their state, checks and review,
and `iwork pr` lists them. A PR opened from the task's branch is linked by
itself, as is one `gh pr create` opens here.

Decisions carry an id in `iwork context` (`d12`). Replacing or revoking one
keeps it, struck through, and stops agents being shown it; the context lists
what was revised in the last week. Todos under **Todos assigned to this task**
are the ones this task holds, from the work queue or taken: close each with `iwork done <id>` when it
is finished, `iwork drop <id>`, or `iwork todo release <id>` if you stop working
on it. Any that are still open when the task closes go back to the queue.

A document is replaced whole and the server keeps the earlier version, so do
not use one for something several agents add to; that is what the log is for.
`PROJECT.md` is the operator's: say what is stale rather than rewriting it.

## Other repositories

Every repository is yours to read, without asking:

```bash
iwork look                   # every repository: what it is and who uses it
iwork look <repo>...         # the path of a copy of each, at its newest main
iwork add-repo -r <repo>     # this task has to change it too: a worktree here,
                             # on the task's branch
iwork look --set <repo> --about "..." --uses "<repo>: what for" --not-uses <repo>
                             # correct the map when the code shows it is wrong
```

Only read in a copy: it is shared by every task, and whatever is written in it is
thrown away. Before you change something other repositories can see (an endpoint,
a field, an event, a setting, a package), look in the ones that use it. After an
`add-repo`, tell the operator and record why with `iwork decided`.

## For a master

You coordinate; you do not write the code. On top of the above:

```bash
iwork <branch> -r <repos> [--from <task|branch>] --brief brief.md
                             # a task in this project, its brief stored before its
                             # agent starts; the agent reads it with 'iwork brief'
iwork list                   # every task here, with its agent's state
iwork queue [<todo-id>...]   # the work queue, or add open todos to it;
                             # the operator assigns them to tasks
iwork handoff -f handoff.md  # hand over to the next master session
iwork cull <task>...         # tear down tasks git can give back
```

`iwork context` names the newest handoff. Handoffs are checkpoints: decisions
logged after one win over it. Write down the stacking you choose as you choose
it, because nothing else knows the chain exists: `iwork decided "B stacks on A;
its PR targets A"`.

To talk to a live task agent, use your harness's own session messaging: pair
`ListAgents` with `iwork project agents --json` on the tmux pane, then
`SendMessage`, then check it flipped to working. For a task with no live
session, start one: `iwork --detach -m "<what to do>" claude <task>`.

## For a plan's lead

A plan works out a feature before any task starts. Its lead is a session of its
own in the project's workspace, started with `iwork plan lead` or from the
panel; it is not the master, and the master is busy and must not be asked to
take part. In a lead every `iwork plan` verb acts on its plan, and `iwork
decided` and `iwork todo --decide` are recorded as the plan's:

```bash
iwork plan show                              # the plan, and what it still lacks
iwork plan summary "Tenants pay by card"     # the outcome, in one line
iwork plan section put why -f -              # a section, markdown, from stdin
iwork plan story add --actor Tenant --change new "pays by card"
iwork plan criterion add --story 1 "Given a card, when paying, then it is charged"
iwork plan step add "schema" --brief-file brief.md --dod "migrated" --repos "api" --size small
iwork plan link step:2 depends_on step:1     # also covers story:N, builds_on section:<kind>
iwork plan model field Invoice state --type text --choices "draft|paid"
iwork plan flow step "Pay an invoice" "Tenant pays" --repo web --gate flag
iwork plan behaviour add --before "by transfer" --after "by card"
iwork plan repo add web --effect works "reads the state"
iwork plan claim add --holds yes --source "plan analyzer" "Invoices have no state today"
iwork plan artifact add "<url>" --title "Pay an invoice" --covers 2,3 --flow "Pay an invoice"
```

The data model, flows, behaviour, other repositories and checked claims are
structured, in the shapes a code review uses, and the plan's page draws them as
one; prose sections are for why, today, risk, prior art and the definition of
done, and notes the design cannot hold. Put your recommendation in a `--decide`
question after "Recommend:", so the page shows it apart.

A design is made as a Claude artifact, from what the plan knows and the
project's design system. Once it is published, record it with `iwork plan
artifact add`, naming the stories (`--covers`) and flows (`--flow`) it shows;
the page links it from those rows. An artifact is private to the operator until
they share it, so tell them where it is and leave sharing to them.

A plan is made from a plan template, which names the companions its lead may
consult (the plan analyzer, by default). Ask one with `iwork consult <slug>
"<question>"` (`--doc <path>` adds an iwork document) exactly as a task's
agent does: it gets the plan and its sections, reads the code, changes nothing,
and answers in a few minutes. Ask the plan analyzer whether the plan's claims
about today hold and its steps add up before you call the plan ready.

Ready to execute means every story has acceptance criteria, no open question
or todo blocks a step, and every step has a brief, a definition of done and
its dependencies; a template can also require an answer from one companion.
Approving the plan is the operator's. A master sees the project's open plans in
`iwork context` and leaves them to their leads.

## Not yours

Creating tasks (unless you are a master), `rm`, `park`, `resurrect`,
`install-hooks`, `project delete`, `server`, `migrate`, `export` and `template`
are the operator's. They change or destroy worktrees, restart every agent, or
change what every agent is told. Do not run them unless you were asked to.

## When iwork says no

- "cannot reach the iwork server": the server on this machine is down. Tell the
  operator; do not write files instead.
- "update iwork" or "restart the server": the CLI and the server are on
  different releases, which only the operator can fix.
- "not registered with the iwork server": the folder predates the server and
  'iwork migrate' has not run. Tell the operator.
