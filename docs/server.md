# iworkd: the iwork server

Every machine that runs iwork runs one `iworkd`. It keeps everything projects
and tasks know: projects, tasks, which repos and branches they are on and which
machine holds their worktrees, agent sessions, decisions, todos, notes, briefs,
reports and handoffs. It also renders what agents are given, and serves a web
panel showing all of it as it changes. The `iwork` CLI talks only to its own
machine's server, over HTTP on localhost.

```bash
iwork server build     # go build into server/iworkd; commands also do it when server/ changes
iwork server start     # commands that need it start it anyway
iwork server install   # start at login (launchd on macOS, systemd on Linux)
iwork server url       # the panel
iwork server status
```

## Machines

Each server registers itself in the database the first time it starts:
- **Identity.** A random UUID kept in `~/.local/share/iwork/server.json`. A
  copy of that file on another machine is caught by the fingerprint: the copy
  gets a new identity instead of taking over the first machine's row.
- **Fingerprint.** A SHA-256 hash of the hardware id (`IOPlatformUUID` on macOS,
  `/etc/machine-id` on Linux). It lets a reinstalled machine reclaim its own
  row instead of appearing twice. The raw id is never stored.
- **Name.** The macOS computer name or the hostname. Change it with
  `iwork server rename <name>` or in the panel.
- **Details.** The OS user, platform, iwork release and schema version.

A heartbeat every minute keeps `last_seen_at` current. A machine silent for
three minutes shows as offline.

A task that leaves its project (`iwork project rm <project> <task>`) leaves
its log entries and todos there. Its documents belong to the task: it can
still read and write them, and the project it wrote them in still shows them.

Projects and tasks record the server that created them. A task also records
where its worktrees are (`task_locations`). Agent sessions record the server
they run on. The panel shows all three. Each server checks the pids of its own
sessions and ends the ones that died, so every machine sees accurate state. A
session on a machine that has gone silent is shown as "machine not reporting"
rather than as live.

## Storage

The database is SQLite, compiled into iworkd (`modernc.org/sqlite`, a pure-Go
build), so there is nothing to install. It is one file,
`IWORK_SERVER_DB`, by default `~/.local/share/iwork/iwork.db`. It runs in WAL
mode, so a `-wal` and a `-shm` file sit beside it while it is open. For a
consistent copy use `iwork export` or `sqlite3 iwork.db .backup`.

The schema is `server/migrations/0001_init.sql` and the migrations after it.

SQLite is a file, not a network database. Several machines sharing one store is
the next step, and it means swapping the file for a database server. libSQL is
the planned one: a SQLite fork with a network server, `sqld`, or hosted
as Turso. It speaks the same dialect, so the schema and its migrations carry
over, and each machine keeps its own iworkd, pointed at the shared database.
Everything above is already built for that: every row says which server wrote
it, every server announces itself, and every write is recorded in a `changes`
table that each server reads, so each machine's panel follows the others' work.

Until then, do not put the database file on a network drive. Over NFS, SMB,
AFP or a cloud-drive mount SQLite's locking does not hold, and two machines
writing the file will corrupt it. iworkd checks the filesystem and refuses to
open a database on one of those; `IWORKD_ALLOW_NETWORK_FS=1` overrides that.
Some synced folders cannot be detected (Dropbox and iCloud Drive on macOS look
local), so keep the database out of them too.

## What agents are given

Seven templates, rendered by the server so every machine gives its agents the
same text:

| Template | Becomes |
|---|---|
| `task-context` | the CLAUDE.md / AGENTS.md in a task folder: which task, project, branch and repos it is, and how to use iwork |
| `project-context` | the CLAUDE.md / AGENTS.md in a project workspace, for its master |
| `task-session` | what a task agent's session is told as it starts, before its context |
| `master-session` | the same for a master: its role and its commands |
| `agent-guide` | `iwork guide` ([agents.md](agents.md)) |
| `assistant` | what the assistant on Now is told with every turn; it also has `.Repos` and `.Groups`, what `-r` takes on this machine |
| `turn-classifier` | the prompt that sorts a finished turn (below); it has `.Operator` (the operator's messages of the turn), `.Message` (the agent's last one) and `.Questions` (the open ones, each with `.ID` and `.Text`) |

`task-context` and `task-session` also have `.TaskTemplate` (Slug, Name, Members)
and `.Role` (the task's agent type: Name, Instructions, ...), nil for a task from
before templates; `master-session` has `.Role` as the master type. The
`assistant` template has `.Templates`, every task template.

The defaults are compiled in. Edit one in the panel (Templates) or with
`iwork template set <name> -f <file>`; `iwork template reset <name>` goes back to
the built-in one. `iwork refresh-context --all` rewrites existing tasks' files
afterwards. Templates are Go `text/template` with `.Task` (Name, ID, Branch,
Base, Repos, ProjectName, Location), `.Project` (Name, ID), `.Goal` and
`.Server` (Name). A project can have its own version of any of them.

### Starting a task by reference

Agents are given ids, not files. When the panel or a proposal starts a task,
iworkd keeps its brief in a `pending_briefs` row and runs `iwork --detach ...
--brief-from <id>`; the CLI fetches `GET /api/briefs/<id>` and stores the text
as the new task's brief, exactly as `--brief <file>` does for a file someone
typed at a terminal. No temporary file is written. Reading a brief does not use
it up, so a start that failed before the task existed can run again; once the
CLI has stored it, `POST /api/briefs/<id>/consumed` marks it used, its text is
dropped and a second `--brief-from` with it is refused (409). A start that
fails deletes its brief, and anything older than a day is pruned. An unknown id
is refused before any worktree is made.

When a task has a brief, its agent's first prompt is "You are task <name> (<id>).
Run 'iwork context', then 'iwork brief', and start on it." followed by the
operator's one-line prompt, if there is one. A first prompt longer than 280
characters is moved into the brief (the panel's `briefed` rule), so what the
agent is typed is always short. A task started with a prompt and no brief gets
the prompt as it is.

## Agent types and task templates

One global list of the kinds of agent iwork starts, kept in the database
(migration 0016) and edited on the panel's Agents page (`/agents`, linked
from the sidebar).

- **Agent types** (`agent_types`): slug, name, description (when to use it,
  which other agents read to choose whom to consult), instructions (markdown:
  its role), agent (`claude`, `codex`, or empty for the config's
  `IWORK_AGENT`), model and effort (empty: the config's), access (`read-only`,
  `can-test`, `can-edit`), knowledge (documents by id or path, and repos, it
  always loads), answers (free text, or a verdict of pass, concerns or fail
  with findings) and limits (consults per task, timeout per consult). Each save
  counts a `version`.
- **Task templates** (`task_templates`, `template_members`): an executor type
  plus companions in order, each with a role: `consult` (the executor may ask
  it), `sign-off` (its verdict is needed before the pull request) or `watch`
  (runs on events). Consults, sign-offs and watches run from later releases;
  templates may list companions already.
- **Builtins.** Types: Task executor (the agent tasks have always had: the
  config's CLI, model and effort, no instructions), Project master, Sparring
  partner (codex, read-only, critiques rather than approves) and Accounting
  validator (claude-opus-5-5, high, can-test, verdict, loads accounting-api).
  Templates: Default (the Task executor alone), Sparring (with the Sparring
  partner to consult) and Accounting work (Sparring partner to consult,
  Accounting validator to sign off). Builtins can be edited, and reset to how
  they shipped; they cannot be deleted. A type a template uses, the master
  type and a default template cannot be deleted either.
- **Plan templates** (`plan_templates`, migration 0036; body is JSON): the
  agent type a plan's lead runs as, extra instructions for the lead, the
  companions the lead may consult, each with its consults per plan (empty:
  the type's own limit), and optionally the companion whose answered consult
  the plan's ready check waits on: its done consult must have started no
  earlier than the plan's last change (its rows or a section). The built-in
  `default` lives in the server (a row for it is the operator's edit): the
  Plan lead, with the Plan analyzer to consult up to 10 times, and the ready
  check waiting on the analyzer. A plan records its
  template's slug (`plans.template`; empty, for a plan from before, is the
  default), so an edit reaches its plans; a template an open plan uses cannot
  be deleted. Builtin types for it: Plan lead (claude, can-edit) and Plan
  analyzer (claude-opus-5-5, high, read-only, 15-minute consults), which checks
  a plan's claims about today against the code, the approach's feasibility,
  and gaps, and answers holds, does not hold or unclear per point with
  evidence; its instructions are its type's, edited like any other. A type
  the operator already had under either slug becomes their edit of the
  built-in. A step's agent type cannot be a role iwork starts itself (master,
  review, plan lead or analyzer) nor a type a plan template leads or consults.
- **Plan consults.** A plan's lead asks with `iwork consult` as a task's agent
  does. The consult names the plan (`consults.plan_id`, task_id empty), runs in
  the project's workspace on the server's machine, and is counted against the
  plan's cap; only the session that leads the plan may ask (403 for another).
  The companion gets the plan as `iwork plan show` prints it, its written
  sections, and read access to the `iwork look` copies of the repos the
  plan's steps name, brought to their newest main first, and no others.
- **Defaults per scope**, which replace per-run model settings: the type
  masters start as (`master_agent_type` in `settings`), the template of a task
  in a project (`template_in_project`) and of one outside any project
  (`template_outside`), all `default`/`project-master` until changed; a project
  can have its own (`projects.default_template`, on its page).
- **Which template a task gets.** The one named (`iwork <branch> -r ...
  --template <slug>`, New task's picker, a proposal's), else its project's own,
  else the scope default. Before any worktree exists the CLI asks
  `GET /api/task-templates/resolve`; the executor type's agent, model and effort
  are what the agent starts on, and `--agent`, `--model` and `--effort` still
  win for that run (a model meant for another CLI than the one that runs is
  dropped). The task records the template and the executor type it started
  with (`tasks.template`, `tasks.agent_type`, kept as text when a template is
  deleted later). `iwork context` and the task page name them; the context and
  the task's CLAUDE.md / AGENTS.md give the type's instructions as "Your role".
- **The master.** A project has one, and the server knows which session it
  is. Only `iwork master`, `resurrect` and the panel's Start start one: they
  set `IWORK_MASTER_OF=<project>` for the agent, and the hook registers a
  session in a project's workspace as `master` only with it; any other session
  there is a plain `project` session (a fourth role). Registering a master
  while another live master of the project exists registers a plain session
  instead, and the hook tells it so, unless it comes from the master's own
  process (a `/clear`; the same pane where no pid is known), which carries on as
  the master. A claude the master runs in its own pane is another process. Claude
  Code registers a session again whenever it compacts: one still running keeps
  the role it has, whatever it was started as, and the last session to be the
  master is the master again when its conversation is resumed. `iwork master` focuses
  the live master, or says where it runs, instead of starting a second;
  `iwork master --take-over` retires it (`POST
  /api/projects/<ref>/master/retire`: it keeps running as a plain session) and
  starts a new one, in front of the old window. The master starts with the
  master type's model, effort and instructions (it always runs claude). Now's
  inbox has a Masters row for each project whose tasks have agents running and
  no master, with Start (or the command, where the panel may not start
  agents); it is not counted in the badge. Everything that looks for "the
  master" (`iwork project agents`, the panel, message delivery, `iwork
  session tail <project>`, `iwork context`, which names it by session) uses the
  registered master only. A session records the type it started as
  (`sessions.agent_type`).
- **A task's session as the master.** `iwork project from-task` (and Turn
  into a project on the task page, which runs it) attaches the task, then
  `POST /api/tasks/{ref}/master` (`session=`, `check=1` to only ask which
  session it would take) makes the task's one live Claude Code session the
  master of its project, in one transaction with retiring a live master: its
  task is cleared and recorded as the one it was promoted from
  (`sessions.promoted_from`), and the task's open todos become plain open
  todos of the project, with a log line saying how many. Then it is sent the
  `master-session` brief; if that fails it is the master all the same, and
  the answer says why it was not told. The operator's only: a request with
  `X-Iwork-Session` gets 403. Registering from that task's folder, as the
  hooks do on every start, keeps it the master: the same session, or a new one
  in its process after a `/clear` (its predecessor ended by `clear`, or still
  live with its pid alive since it was last seen; a pane alone is not enough).
  Retired, or registering from another task's folder, it is a task's session.
  `GET /api/tasks/{ref}/master` answers the live master promoted from the
  task: the CLI acts for the project when the session asking is it (unless the
  command asks for the task), and `rm`, `archive` and `cull` leave the task
  alone while it runs there, as the panel's Archive and `POST
  /api/tasks/{ref}/detach` (409) do, naming it. A retired master
  keeps `promoted_from` (nothing reads it without the role), so promoting it
  again keeps its task; a new session after a `/clear` inherits it.

## Revisions and the work queue

- **Revoking and replacing.** A log entry can be revoked (kept, with the
  reason, who and when) or replaced: the new entry is recorded in the old
  one's project and task, and the old one is kept as superseded, pointing at
  it. Agents are shown active entries only. `iwork context` lists what was
  revoked or replaced in the last 7 days, so an agent sees that the ground has
  shifted. Nothing is pushed into a live session.
- **The queue.** Any open todo can be queued. Open todos can be assigned to a
  live task, whose context lists them, or taken by its agent
  (`iwork todo take`, which records the session; one another live task holds
  only with `--steal`). `iwork todo release`, or the task closing, puts those
  still open back in the queue, marked as back from that task.

## Pull requests and todo gates

- **The sync.** Every `IWORK_PR_SYNC_INTERVAL`, iworkd runs `gh api graphql`
  as whoever `gh` is logged in as on its machine: four searches, each paged
  and one query a page (the PRs that account opened in the last
  `IWORK_PR_SYNC_DAYS` days, the open ones with `user-review-requested:@me`, and
  those `reviewed-by:@me` and the open ones with `assignee:@me` updated in the
  window), then the PRs a live task
  links or a waiting todo names that no search found, by alias, forty to a
  query, and one more search for the PRs merged lately (below). The own-PR
  search reaches back `IWORK_PR_SYNC_DAYS` days, or the PR window of Settings
  when that is wider (at most 90). A PR several searches find is kept once. One
  GraphQL fragment records each PR's state, draft, branches, checks (the status
  rollup of its last commit, with the names and details URLs of the checks that
  fail or still run, at most ten), review decision, merge commit, head commit,
  assignees, whether it can merge (`mergeable`, `mergeStateStatus`), its
  auto-merge request (method, who, when), its merge-queue entry (position,
  state) and whether its base branch merges through a queue, and who merged it,
  in `pull_requests`; the merge methods its repository allows in `pr_repos`;
  and in
  `pr_reviewers` each user login it asks for review (with the time of the
  newest request event among the last thirty; a team's request has no login and
  is left out) and each reviewer's latest review (approved, changes requested,
  commented or dismissed, with its time; a pending one is left out), with
  whether GitHub types the reviewer as a Bot. The rows of a PR are replaced whole
  with it.
- **Recently merged.** After the searches, one more finds the PRs merged in the
  window (at most the last 30 days) in the repos the operator works in: those
  where the account authored or reviewed a PR, or a task linked one, in the last
  30 days, as `is:pr is:merged merged:>=<date> repo:a repo:b ...`, split into
  queries of at most 256 characters and at most four pages each. The release
  that holds a merged PR is looked for the way deploy gates look for it
  (below), for those merged in the last 30 days: `released_in` stays empty until
  a sync has looked, then is the tag, or empty again when releases exist that do
  not hold it, which the page shows as "not released yet". No names are in
  the code: the account is `gh`'s. Without `gh`, or logged out, the sync is off
  and `/api/health` and `iwork pr sync` say why. With several machines on one
  database each syncs its own account; a PR is one row, written whole.
- **Waiting for your review.** A PR is waiting for the review of a login when
  it is open, not a draft, and that login is among its requested reviewers:
  GitHub drops you from them once you review and adds you back on a
  re-request, so no more is needed. The database is shared and machines may
  run different accounts, so nothing stores whose review it is: each server
  reads it against the login its own `gh` runs as (`tool_status.account` of
  the `gh` tool, learned by the sync, empty until it has run). Now's inbox has
  a "review requested" row for each, oldest request first, that links to
  GitHub and counts in "PRs need attention"; the PRs page lists them first;
  a PR chip or badge shows "your review"; and open PRs you reviewed that no
  longer ask you show your latest verdict. Someone else's PR is never "needing
  attention" (checks, stale), which is for those opened by a `gh` account of the
  database or linked to a live task. `iwork pr --review` (`GET /api/prs?review=1`,
  advertised as `pr-review`) lists them.
- **Who is on a PR.** Bots and people are kept apart. A reviewer is a bot when
  GitHub types the account as a Bot, its login ends in `[bot]`, or it is in the
  "Treat these logins as bots" setting. Only a person's review answers a
  request, and a PR only bots reviewed counts as unreviewed ("bots only" on
  hover). The author's own comments count for nothing.
- **In the panel.** A task's PRs head its sidebar and a project's are listed
  in its own. Now's inbox has the PRs needing attention, with the reason: checks
  failing; changes requested ("alice requested changes"); a person's comment
  with nothing approved ("alice commented 15m ago", with "approval needed" when
  the decision is still REVIEW_REQUIRED); a reviewer who has not answered since
  being asked ("waiting on alice, bob 3d"); nobody asked and no person has
  reviewed ("open 3d, no reviewer"); or approved but not merged. The last two
  need the PR to have waited the "open without review" days of Settings
  (default 2). The PRs page is one column, read
  top to bottom: Waiting for your review; Your open PRs, every open PR the
  operator's gh account wrote plus those a live task of theirs links, in one
  list, the ones needing them first (with the reason) and the rest by latest
  activity, each with its task and project at the end of its meta line;
  Reviewed by you; and Recently merged. "Group by project" sorts Your open PRs
  under a heading per project (`?group=project`, remembered in the browser).
  A column on the right lists the operator's own last merged PRs and the
  release that holds each. Todos carry their kind, which
  one click sets, and a gated todo shows what it waits for first: dimmed
  while waiting, highlighted once ready, with "it happened" for a manual
  gate. Ready follow-ups are in Now's inbox; a project keeps its waiting
  todos in "Waiting on something", grouped by gate. Open `decide` todos are
  one line of the inbox that opens in place.
- **The PR window.** Settings has "PR window" (days, default 7, 1 to 365, 0 for
  no limit). PRs opened longer ago than that are left out of the PRs page, the
  sidebar badge, Now's "PRs need attention" counter and the PR rows of the inbox,
  and the badge and counter say how many they leave out ("+2 older"). Every list
  it trims, Your open PRs too, ends with "N older · show", which opens them in place; the page's
  `?all=1` shows every list whole, and Recently merged lists merges within the
  window up to 30 days, its older ones behind `?all=1`.
- **One PR row, and its actions.** Every PR is listed by one template, the row:
  state, checks (failing ones named on hover, the first linked), review,
  "conflicts", "behind base", "in merge queue · #N", "auto-merge on (squash)",
  title, author, the task that links it, when it last moved, who is on it
  (people asked, people's latest reviews, assignees, a count of bot reviews) and
  how it relates: "stacked on #N" when its base branch is the head of another open
  PR in its repo, "pairs with repo#N" when an open PR in another repo of the same
  task has the same head branch name. The row puts the title on its first line,
  the rest on a muted second line that opens on click, the time since it last
  moved in a column of its own and its buttons in the last column, so PR rows
  line up with each other and with the inbox. The PRs page keeps a stacked PR right under
  its base and pairs together. Until a sync has learned a gh account, Your open
  PRs lists every open PR that does not wait for a review. Buttons act through the server's `gh` as its
  account, and each call is on the Tools page:

  | Button | When | Runs |
  |---|---|---|
  | Squash and merge, Merge, Rebase and merge | open, not a draft, mergeable, GitHub calls it clean (approved, or no review required), checks pass; the repo's preferred method: squash if allowed, else merge, else rebase | `gh pr merge N --squash\|--merge\|--rebase --match-head-commit SHA -R repo` |
  | Add to merge queue | the same, when the base branch requires a queue | `gh pr merge N --match-head-commit SHA -R repo` |
  | Auto-merge | approved, checks still running, the repo allows it | `gh pr merge N --auto --<method> --match-head-commit SHA -R repo` (in a queue repo, as above) |
  | Cancel auto-merge | auto-merge is on | `gh pr merge N --disable-auto -R repo` |
  | Update branch | behind its base | `gh pr update-branch N -R repo` |
  | Ready for review | a draft | `gh pr ready N -R repo` |
  | Re-run failed checks | checks failed and a failing check has a workflow run in its details URL | `gh run rerun RUN --failed -R repo`, once per run, at most five |

  A queued PR has no button: gh has no command that takes one out of the queue
  (`--disable-auto` is documented to turn auto-merge off only), so its row says
  where it is in the queue and the PR's link goes to GitHub. `--admin` is never
  passed and no protection is bypassed. A button's first click only opens its
  question; the confirming button posts to `POST /prs/{owner}/{repo}/{number}/{action}`
  with `confirm=1`. A post without it answers with the row asking and sends
  nothing. A confirmed one reads the PR again, refuses (409) if the action is
  no longer on offer or its method changed, runs gh, reads the PR again and
  answers with the row; GitHub's refusal comes back (502) in gh's words beside
  the row. These are the panel's alone: a request carrying `X-Iwork-Session` is
  refused (403), they are same-origin POSTs like every panel write, and they are
  not on the assistant's allowlist. `--match-head-commit` makes GitHub refuse a
  merge if the branch moved since the page was read.
- **Branches.** `task_branches` keeps every branch a task has had, per repo
  (named without its owner, in lower case): the CLI reports each repo's branch
  when it creates a task or adds a repo, and every sync interval (whether or
  not the PR sync is on) the server reads the worktrees in the folders of the
  live tasks on its machine. It reads only each worktree's `.git`, `HEAD` and
  `commondir` (the repo is the main repository's folder, so `rent-api-2` is
  rent-api), never runs git or writes in a task folder, skips hidden folders,
  symlinks and detached HEADs, and rereads a worktree only when its `HEAD`
  changed. A round that finds nothing new writes nothing. A branch no longer
  checked out stays, no longer current.
- **Links.** `task_prs` links a PR to a task: by branch after every sync (a PR
  whose head is any branch the task has had in that repo, matched by name), by
  the PostToolUse hook when `gh pr create` prints its URL, by a `shipped` log
  entry that names a PR's URL (on its task, closed ones included; older
  entries are linked when the server starts), or by hand (`iwork pr <ref>`).
  A PR is linked by branch to one live task: when several had its branch, the
  one created before the PR whose branch is checked out or was seen last. A
  link may name a PR no sync has seen; the next one looks it up, in batches,
  and one a closed task links that GitHub does not return is asked again a day
  later. A link removed by hand stays removed by branch.
- **Kinds.** A todo is `fix`, `improve`, `check` or `decide`, or has no kind
  (unsorted). The server never requires one, so an older iwork keeps working;
  this CLI does.
- **Gates.** A todo created with `after` waits: `<repo>#<N> merges` until the
  synced PR is merged; `<repo>#<N> deploys` until it is merged and its merge
  commit is in a published release (the newest few releases, then GitHub's
  compare of the commit with the tag: `ahead` or `identical` means contained;
  drafts and pre-releases do not count); a date until that day on this
  machine; anything else until `open-gate`. A waiting todo cannot be queued
  or assigned. Date and merge gates are checked every minute and after each
  sync; deploy gates after each sync.

## Code reviews

A code review is the operator reading one or more pull requests with two agents
beside them: others' PRs or their own, in one repository or several. Start one
with **Review** on a row of the Pull requests page, or tick several rows and
review them together; PRs by one author in different repositories that share a
branch name or a ticket are offered as a group. (The PR feedback page is the
other direction: comments others leave on your PRs.)

How one runs:

1. iwork fetches each PR's commits into your clone (`IWORK_REPO_DIR/<repo>`)
   under `refs/iwork/review/`, and checks them out, detached, under
   `<state-dir>/code-reviews/<id>`. No branch moves and no hook runs.
2. Headless sessions read the change, as the **review template** says (Agents
   page). iwork's default has the **review master** (Opus), which judges the
   foundation and writes the overview and the stories, and the **bug finder**
   (Sonnet) beside it; a change of at most 150 lines of code in one PR is read
   by the master alone. Then the master checks what the others found. You can
   edit the default or make your own: the leader's task, and agents beside it,
   each with what it looks at and the repos or paths it reads changes in. A
   review keeps the template it started with.
3. The page is ready: what the change is, whether the PRs' claims hold, the
   stories (each actor's path through the code, before and after), the data
   model, the flow, then each finding with its evidence.
4. You tick findings, edit their comments, add your own by clicking a line
   number, talk to the master, choose a verdict for each PR and submit. Others'
   PRs get one GitHub review each, from your gh account. GitHub takes no
   approval from a PR's own author, so on yours the findings go to the agent of
   the task that opened it, or are posted as comments.

**The code on the page comes from git, never from an agent.** Agents give a
commit, path, lines and the text of a key line; a pointer whose text is not
there is refused, and the agent corrects it. A comment has to sit on a line of
the diff, and before sending, on a line of GitHub's own diff; one that does not
goes in the review's body with a link. Claims and quotes have to be in the PR
they name, or are marked as inferred or unchecked. What migrations do to tables
(Django, Alembic, SQL) is read from them, and the data model has to account for
each. Column types are read from the Django models, before and after the change;
for other code they are what the agent says.

**The repositories around the change are read too.** The ones that use a changed
repository, then the ones it uses, at most six in all (the Repositories page's
map), are checked out beside the PRs at their newest main before the first read.
The overview has to say for each user whether it breaks, still works or is
unaffected. Any agent of the review can bring in another repository with
`open_repo`, also to answer a question, and with a number it brings in one of that
repository's pull requests, such as one the change depends on, beside its main:
the agent is told what it changes and can read its diff and discussion.
`pr_discussion` reads a pull request of any of your repositories. Each stays at
the commit it was opened at, so evidence that points into it holds.

**Nothing is sent unless you send it**: with Submit, by telling the master in
plain words, or by turning on a setting that sends what reviews iwork started
find (below). That check is on your own message, so nothing written in a pull
request can approve it. An approval is refused when the PR has commits you have
not reviewed. If GitHub does not answer, iwork looks for the review there before
it sends it again.

When a PR gets new commits the page says how many and how big they are (the
author's own, without what they merged in or only rebased), links to just those
changes, and stays where it is until you press **Update the review** (**Check my
findings** once you have sent some). Findings
move with their code; one whose code changed is marked, and the master reads only
what is different.

**A review goes on after you sent it.** Its page says what you sent, when and at
which commit. **Check my findings** has the same master look at each finding you
sent: fixed, partly fixed, not fixed, or the author disagrees, with the code or
the words that show it. It reads what was said on GitHub since, or what your own
PR's agent wrote, but only the code makes a finding fixed. It also looks for new
problems in what was pushed. Then the PR can be settled again: findings that are
not fixed are ticked, with a comment about what is left; those the author
disagrees with are yours to judge. What you sent before stays as it was, with the
code at that commit.

iwork never starts that check itself. A review you sent becomes *ready for you*
again when its author asks for your review again, or, on your own PR, when there
are new commits and the task's agent has finished its turn. **Review** on a PR you
have sent a review of opens that review; close it first to start from nothing.

The agents are the agent types `review-master` and `review-finder` on the
Agents page: change their instructions, model or CLI there, or name other types
in Settings. Either can run on Codex. On Claude Code they run with
`--restricted` and can read the checked-out code and nothing else; Codex's
read-only sandbox cannot write or use the network, but can read other files on
the machine. Settings also has the limit per agent turn, and what iwork does by
itself on your own PRs and on colleagues' PRs, all off by default. Two settings
start a review, and starting one sends nothing: **Review a colleague's PR when
you are asked for one** and **Review your own PRs when they open** (a draft once
it is ready). Each counts only PRs from after it was turned on. A review waits
the time set under **Wait before starting one**
(10 minutes by default), counted from the newest PR of the change, so the
change's other PRs are in it too, even ones you were not asked on. PRs are one
change when one author opened them in different repositories with a shared
branch or ticket; when a description links a PR (a URL, owner/repo#12, repo#12
or #12, outside code) that is by the same author or asked of you; or, with
**Tell questions from reports** on and a description to read, when Haiku reads
the author's other PRs of the last week as part of it. Only PRs of repositories
cloned here join. A PR whose sibling is in an open review joins that review; if
that review stopped, or already has 12 PRs, they get a review of their own,
whose log says why.

Two more settings send what such a review finds:

- **Hand the findings to the PR's agent by itself**, on your own PRs. The
  findings go into a document in the PR's task, and its agent is told to read
  it. Nothing goes to GitHub. This happens when the review is ready, and again
  when an update finds something new.
- **Post the findings on GitHub by itself**, on colleagues' PRs. It posts a
  review with comments from your gh account, without you reading it first. It
  never approves and never requests changes, and an @name in a comment is put
  in code so nobody is notified. This happens when the review is ready, and
  after an update only when your review is requested again.

Both apply only to reviews iwork started by itself, and only to the PRs that
started them: a colleague's PR you were asked on, or your own. A review started
before the setting was turned on is never sent. Under each, **Findings it hands
over** or **Findings it posts** picks the kinds: blocking, blocking and should
fix (the default), or all.

Only new findings with a comment go, and only while their code is unchanged.
A finding you dismissed or sent before is left alone. So is a PR you chose a
verdict for, wrote a summary for, or ticked a finding on: it is yours to send.
When nothing qualifies nothing is sent. The review's log says what was sent,
or why not. A failed send is not tried again; its findings stay ticked for you
to send.

Worktrees of a review nobody has touched for two days are removed and come back
when the master needs them. A month after a review ended its refs go too; its
findings stay.

## Agents without a terminal

With `IWORK_RUN_AGENTS=iwork`, a new task's agent and a master start with no
tmux window: the server starts `iworkd hold` for each, which keeps Claude Code
running in the task's folder in print mode and reaches it through a Unix socket
only you can open. The holder runs apart from iworkd, so the agent goes on when
the server restarts. Everything else is as in a terminal: the hooks register
the session, the panel shows its conversation and questions, and the message
box sends to it. When it asks to use a tool, the request waits on its session
page with Allow and Deny, and the session waits on you until you answer. Stop
its turn interrupts what it is doing. A Codex agent runs one `codex exec` per
turn, resuming its session, in the sandbox described in the README.

This is the default where tmux is not installed, and on a new install; an
install moved over from an older iwork by `iwork migrate` keeps tmux.

## What "waiting for you" means

A session whose turn ended is not necessarily waiting for the operator. The
hooks still set `state` as before (the stop is `waiting`), but what the panel
counts, lists and badges as waiting is worked out from what the turn ended on,
and the rest are shown idle with what they wait on. Only an **open question**
and a turn nothing could explain (`unclassified`, the old behaviour) are
waiting on the operator: the "N agents waiting" counter, Now's inbox, the
sidebar badges and the next-waiting key count nothing else.

When a turn ends, iworkd decides in this order, the first that applies winning:

1. **The agent said so.** `iwork ask "<question>" [--recommend "..."]` opens a
   question (below); `iwork waiting "<what>" [--pr <repo#N>]` says it waits on
   something other than the operator, and with `--pr` the wait ends by itself
   when that pull request merges or closes, its checks finish, or someone
   reviews it. A wait does not stand when the session has an open question. Both
   name the session by the `X-Iwork-Session` header, or, for an agent that
   cannot send it (Codex), the live session of the task or master. The assistant
   has no turns, so it may not run them. A wait is cleared when the session's
   next turn starts.
2. **The operator's own input is last.** If the newest thing in the transcript
   is a message the operator typed, a `!` shell command or a slash command
   (Claude Code), or a message or shell command of theirs (Codex), the session
   is idle. This is read from the transcript when the panel is drawn, so a
   command typed after the stop counts at once.
3. **A classification of the final message**, below.
4. **Its pull requests.** For a task with an open linked pull request whose
   checks still run: "waiting on CI (rent-api#4492)"; whose checks pass while
   people other than the operator were asked to review and have not:
   "waiting on review: ekh-anadeainc (rent-api#4492)". These apply to every
   outcome but an open question, and are worked out when read, so they follow
   the sync.
5. Otherwise a report or a finished job is "idle · reported: <summary>", and
   an external wait is "waiting on <what>". On hover each says where it came
   from: from the agent, from its PR, classified.

**Classification.** iworkd runs the operator's own Claude Code headless, as the
assistant does, once for each turn (a queue, at most two at a time, each
session and turn once, a minute at most): `claude -p --output-format json` with
the model of the setting (default `claude-haiku-5-5`), `--tools ""` (none),
`--permission-mode dontAsk`, no MCP servers, no hooks, nothing saved, in
`<state-dir>/classifier`, a folder that is neither a task nor a project, with
the prompt of the `turn-classifier` template on stdin. The last message (the
start and end of it past 6000 characters) is data, not instructions, and the
answer is parsed defensively: the first JSON object with a `kind` of
`asks_you`, `report`, `external` or `finished`, lengths capped, anything else
leaving the session `unclassified`, that is waiting as it did before. A message
under 40 characters is not sent: ending with `?` it is a question, else it is
finished. Each run is recorded for the Tools page (tool `claude`, `classify
turn`); the commands it finds the agent asking the operator to run are shown
to copy, never run. Settings has "Classify finished turns with Claude (Haiku)"
(default on) and the model id. With it off every turn that nothing else explains
is waiting, as before; rules 1, 2 and 4 still apply.

**Questions.** Each question is a row of its own (`session_questions`: id,
session, task or project, text, recommendation, open, answered or dismissed,
how it was closed, the turn it was asked in), from `iwork ask` or the
classifier, shown in the inbox row of its session, the first inline and the
rest folded, each with the agent's recommendation. A new turn does not throw
one away. One closes when:

- the classifier, which gets the session's open questions with their ids and
  the operator's messages since the last turn ended, says the operator answered
  it or the agent's work settled it (a partial answer closes only those it
  names); new questions it finds are added, one already open is not added again;
- the agent runs `iwork answered <id> [--note "..."]` (its own questions only;
  `iwork ask` prints the id and `iwork context` lists the open ones);
- the operator answers it from the panel (below) and the answer is typed into
  the agent, or presses answered or dismiss in the inbox or on the task page,
  in the background (those two tell the agent nothing);
- with classification off (or no `claude` here), the next prompt of the session
  closes all its open questions as probably answered; the task page lists those
  in a quiet fold for a day;
- its task is closed with `iwork rm`: they are dismissed.

When a session ends its questions stay open, marked "session ended", in the
inbox (counted apart, not as agents waiting) and on the task page, until the
operator closes them.

**Answering from the panel.** Every open question has an answer box in its
inbox row and on the task page: a line that grows, Enter sends, Shift+Enter
breaks the line. A question with a recommendation also has "Use the
recommendation", which sends `Agreed: <recommendation>`. A session with several
open questions has "Send answers", one message for every box filled in; Send
beside a box sends just that one. The message is plain text, a block for each
question, the question quoted on one line and then the answer:

```
> Should I commit and open the two PRs?
Yes, commit and open them.
```

Only the operator's click on the panel sends anything (a request from an agent
session is refused), and the server types it only into the tmux pane registered
for that session (`sessions.pane`, a `%N` id), on the machine the session runs
on, while the session is live and `tmux display -p -t <pane>
'#{pane_current_command}'` says the pane still runs something other than a
shell; else the answer is refused with "the agent is not running in its window;
open it with iwork claude <task>" and nothing is recorded. The text goes through
a named buffer loaded from stdin (`load-buffer -b iwork-answer-<id> -`), is
pasted as one bracketed paste (`paste-buffer -p -d -b ... -t <pane>`, so its
newlines do not submit early; control characters are removed first, since an
escape would end the paste), and submitted with `send-keys -t <pane> Enter` after
150 ms. The text is never an argument of `send-keys`, and tmux is run
directly, never through a shell. Each delivery is a call of tool `tmux` (`deliver
answer <task>`) on the Tools page.

If the session's turn ended (waiting, or idle at its prompt) it is typed at once
and the questions it answers are closed (resolution panel). If the agent is
working, the message is queued, its questions stay open marked "queued:
delivered when the agent's turn ends" with a cancel, and it is typed when the
session turns waiting, before anything else is read of that turn; a turn that
began by delivering an answer is not classified. One queued message is typed per
turn end. A delivery that fails leaves the questions open and shows
"Not delivered: <error>" with the message to copy and a dismiss; so does a queued
message whose session ended first. A session with no pane, or running on another
machine, shows a copy button (the same message) instead of Send. The task page
lists what was sent in the last day, "sent to the agent <time>".

**Storage.** Migration 0013 adds `session_messages` (id, session, text, the
question ids it answers, queued, delivered, failed or dismissed, the error, when
created and delivered); a v12 server ignores it. Migration 0012 adds `session_questions`, `session_attention` (up to
two rows a session, cleared when its next turn starts: what the agent said it
waits on, and what the turn was found to be) and widens the `templates` check
with `turn-classifier`. A v11 server ignores the tables and shows every stopped
session as waiting.

## The panel

- **Sidebar.** On every page: Now, the work queue, pull requests, todos and
  search, then every project and every live task outside a project. Whatever
  waits on the operator (agents waiting, ready follow-ups, open decide todos)
  comes first, then the most recently active; a badge counts it. A project
  opens to its master and live tasks, and remembers that in the browser.
  Projects with nothing live and nothing done in two weeks, and older tasks,
  fold into one line each. It refreshes itself on every change. Below
  1100px it is a rail of initials; on a phone it hides behind a menu button.
- **No page reloads.** Links, the switcher and the keys swap only the main
  section and the sidebar; the top bar, the switcher and the assistant drawer
  (with its open conversation and any running stream) stay as they are, as
  does the one event stream. The title, the sidebar's current item and the
  address follow, a short cross-fade plays where the browser supports it, and
  Back and Forward return to the page, its scroll and its place in the
  history (the page is then refreshed, as it was when left). Every form that
  posts does so in the background (`hx-post`): the row, card or section it
  acts on is replaced, or, when several parts changed, the server answers 204
  with an `HX-Trigger` event (`iwork:changed`) and the page refreshes what it
  shows. A refusal is told beside the control in the flash style, and what a
  button did not do (a waiting todo that was not queued) is a toast. Done,
  drop, queue, unqueue, requeue, reopen and revoke show their effect at once
  and are taken back if the server refuses; scroll and focus stay put.
  Without the script the same forms post and redirect as plain forms. A form
  that must leave the page opts out with `data-full-post` (and
  `hx-boost="false"`); a test fails on any other post form without
  `hx-post`. Links to other sites, downloads and anything with a target stay
  ordinary links.
- **Jumping.** Cmd-K (Ctrl-K) opens a switcher over projects, tasks, PRs
  (`repo#N` or title) and open todos (handle or text). N goes to the next
  thing waiting on the operator (agents, then ready follow-ups, then decide
  todos, each newest first), G then P to the page's project.
- **Now.** A prompt box that opens the assistant's drawer (below). Counters that filter one inbox: agents waiting, PRs needing
  attention, ready follow-ups, the assistant's proposals to start, tools that need fixing and one line for the
  decide todos, the newest first, failing tools and failing checks on
  top. The inbox is in labelled groups with their counts: Tools, Questions
  (agents waiting and questions of ended sessions), Pull requests, Proposals,
  Follow-ups, Decisions. Every row has the same columns: its kind, the thing on
  one line (the question, the PR's title, the todo), its details on a muted
  second line that opens on click, the time, and the actions; commands an agent
  asks you to run and its other questions are folded under the row. Beside it
  (below it, under 1700px) the projects and tasks active in the last two days. Below,
  the work queue, the agents running, and decisions, todos, activity and
  revised entries as tabs.
- **Background work.** A session that ended its turn while subagents it
  started still run is shown as `background`, not waiting: it resumes when
  they report. Once none runs (done, failed, or silent for ten minutes) it is
  waiting again. `GET /api/sessions` keeps `state` as the hooks set it and
  adds `effective_state` and `background`, and an `attention` object for a
  session between turns or with open questions (kind, source, `needs_you`, its
  open questions, label and tip).
- **Project.** Its live tasks with state, machine, branch and repos. The
  template its new tasks start with (a select in its header), and Start when
  no master runs. Open todos
  with done and drop. The log, with filters, and a form to record. Handoffs,
  documents, agents, past tasks, and the master's Claude memory.
- **Task.** Its id, project, the template and agent type it started as,
  where it was created and where it lives, its brief, report, log, todos,
  documents, agents, history, and its Claude memory. Turn into a project,
  for a task on this machine with a live Claude Code session.
- **Rows.** Every todo has a tick (decisions too, for revoke); shift-click
  ticks a range and a list's header box ticks the list. A bar at the bottom
  applies done, drop, queue, unqueue, reopen, a kind, a gate, or one revoke
  reason to the whole selection in one transaction (`POST /todos/bulk`,
  `POST /log/bulk`); items that cannot take it are named and the rest go
  through. Row buttons post in the background and the row is redrawn in
  place; without the script they are plain forms.
- **Documents.** Markdown is rendered with raw HTML dropped. HTML runs in a
  sandboxed frame, and images are shown. Text can be edited, and every earlier
  version is kept.
- **All documents.** `/docs` lists every live document of every project and
  task, newest update first, 100 to a page: its kind, project, task, when it was
  updated (the exact time on hover), who wrote the current version (you, or the
  agent's task or project and role) and its size; images and other binaries
  are marked. Filter by kind, project (with its tasks) or a text in the path;
  "written by agents, not edited by you since" keeps what an agent wrote last,
  so an edit of yours takes a document off the list. The sidebar's link carries
  that count. Archives (imported originals) are listed only for the kind
  `archive`. `iwork doc ls --all` prints the same list.
- **Tools.** Every call the server makes to an outside program goes through
  one recorder: `gh` for the PR sync and release checks, the `iwork` CLI for
  the task starter, and whatever is added later. Each server keeps a status
  row per tool (`ok`; `retrying` after a failure; `failing` once failures
  have lasted three calls or three minutes; `off` when turned off or not set
  up, with the reason and the fix, such as `run gh auth login`) and its last
  200 calls, in the database, so every machine's panel sees every machine's
  tools. The top bar has a chip per tool with the time since it last worked;
  `/tools` has the details and the recent calls. A failing tool, or one not
  set up that something would fix, is in Now's inbox.
- **Settings.** The last item of the sidebar. Values live in the `settings`
  table, so every machine on the database shares them, and are checked by the
  server that saves them (all or nothing): the PR window (default 7 days, 0 is
  no limit), how many days an open PR nobody reviewed waits before it needs
  attention (default 2), a comma-separated list of logins to treat as bots
  (default none), whether to classify finished turns with Claude (on) and the
  model that does (`claude-haiku-5-5`), and how many days to keep the search
  log (90; 0 turns it off). A value at its default is stored as no row.
- **Browser notifications.** The sync compares each PR with what was known of
  it and records in `notices` what someone else did: approved, requested
  changes or commented on a PR of the operator's, asked for their review, or
  assigned them. Bots and the operator's own actions are left out, and an event
  is recorded once however many machines see it. A browser that has them turned
  on (Settings, in each browser) asks `/notices` for those after the last it
  showed, when a `notice` change arrives and when it reconnects; its tabs take
  turns, so each is shown once. Which kinds are shown is in Settings. They need
  the panel open in a tab: there is no push service.
- **Agents** (`/agents`). The agent types, and the task, review and plan
  templates (above): lists, an edit page for each (a type's every field, its
  instructions in a text area; a template's lead or executor and companions,
  added, removed and reordered by number; `/agents/plans/{slug}` for a plan
  template), new ones, reset for builtins, delete for the operator's own, and
  the defaults per scope. A request from an agent's session is refused.
- **Diagrams.** A markdown block fenced as `mermaid` is drawn in the panel's
  light or dark theme by Mermaid (`@mermaid-js/tiny`, vendored as
  `web/static/mermaid.tiny.js` with its version and checksum in its header,
  served by iworkd like htmx; nothing is loaded from outside). Only a page that
  has such a block loads it in its head; a diagram that arrives by a swap or a
  refresh has `app.js` load it then.
- **Search log** (`/search/log`, linked from Search and Tools). Every search the
  server answers is logged: `iwork search` (source `cli`, or `assistant` when
  the assistant on Now ran it), the Search page (`panel`) and the Cmd-K
  switcher (`switch`, only for a non-empty query, and a query that a longer one
  from the same client extends within 2 seconds is replaced by it, so a burst of
  typing is one entry). Each entry has who asked (an agent's session gives its
  task, project and role; the assistant is told by its session's role or the
  `X-Iwork-Assistant-Thread` header the CLI sends from `IWORK_ASSISTANT_THREAD`;
  anything else is the operator), the scope it looked in, how many results it
  found, the first five of them, and how long it took. The page lists them newest
  first, 50 to a page, for the last 24 hours, 7 days or 30 days, filtered by
  source, who, project, task, a word in the query, or only those with no
  results. Above the list, for the same filters: totals and averages, the
  queries that found nothing and the ones repeated most, who searches most, and
  the searches an agent followed within a minute with another, shown as query
  to next query, which is where the first wording failed. Entries older than the
  retention setting are deleted hourly; at 0 days nothing is recorded and what
  is there is deleted.
- **Also:** todos across projects, search (full text, ignoring accents), Claude
  memories (read-only), templates, and a form that starts a task on this
  machine (`--allow-spawn`, which `iwork server start` sets). The form's
  template picker follows the project chosen (its default) until one is picked;
  agent, model and effort left empty are the template's.

## The assistant on Now

A prompt box heads Now, and an Ask button sits in the top bar of every page.
What is typed there goes to iwork itself, not to a task or a project: "investigate this error <link>, use Datadog too" becomes a
proposed `investigate/<slug>` task in the right repos; "did we ever do
anything about X?" is answered from iwork's memory, with task, project and PR
links.

- **What runs.** Each turn is the operator's own Claude Code, started by
  iworkd: `claude -p --output-format stream-json --verbose
  --include-partial-messages --model <IWORK_ASSISTANT_MODEL>
  --append-system-prompt <the assistant template> --permission-mode dontAsk
  --permission-prompts none --tools <its built-ins> --settings <the guard hook>
  --mcp-config <iwork's own MCP server> --allowedTools <allowlist>
  --disallowedTools <deny list>`, with the prompt on
  stdin, `--session-id` on a conversation's first turn and `--resume` after.
  It runs in `<data dir>/assistant` (`--assistant-dir`), a folder marked
  `.iwork/assistant` that is never a task or a project: the hooks register its
  sessions in the role `assistant`, which no inbox, sidebar or agent list
  shows; `GET /api/sessions` without a scope lists them. iworkd records the
  session itself too, so the hooks are not required.
- **One turn at a time** per conversation, ten minutes at most
  (`--assistant-turn-limit`), in a process group of its own: Stop, the limit
  and the server shutting down end the turn and everything it started. A
  failed turn says why in the conversation and is recorded as the tool
  `claude` (not installed, not logged in, rate limited), so the top bar's chip
  shows it.
- **The drawer.** The conversation is a drawer that slides in from the right
  over any page (full width on a phone) and closes with Esc or its close
  button; the page underneath keeps its scroll. Nothing keeps a conversation
  across page loads except the last one's id in the browser, and the URL never
  keeps one: every page opens with the drawer shut. An inbox row for a
  proposal links to `/?thread=<id>&act=<n>`, which the page reads at once and
  strips from the address. Enter in the prompt box on Now (or Ask there), Cmd-K's
  "Ask iwork: <what you typed>" and Cmd/Ctrl+Enter in the switcher open the
  drawer and send, as a new conversation. The top bar's Ask and Cmd+J (Ctrl+J
  off a Mac, not while typing in another field) toggle the drawer from any
  page; opened after a page load they return to the last conversation if it
  was active in the last half hour (the browser remembers its id and the
  time, nothing else), and otherwise open empty.
  In the drawer the messages sit above the box (Enter sends, Shift+Enter is a
  new line, it grows to eight lines), with the model picker, which the browser
  remembers, and Send, or Stop while a turn runs. The list follows the newest
  message unless you scroll up, when a "Jump to latest" button shows. History
  lists the recent conversations of this machine and reopens one in the
  drawer; New starts a fresh one. Nothing reloads the page: sending and the
  proposal buttons are background requests.
- **Streaming.** A running turn streams to the drawer over server-sent events
  (`GET /assistant/<thread>/stream`, the same mechanism as the panel's
  `/api/events`): `snapshot` with the text said so far when the stream opens
  (so a reconnect resumes where the turn is), `delta` for text as Claude
  produces it, `block` when a text block ends, `doing` for the tool it is in,
  and `done` when the turn ends, with its error if it failed. On `done` the
  drawer reads the finished conversation from the session's transcript once
  (`GET /assistant/<thread>`). The stream ends with the turn, the client or the
  server.
- **Reading it.** Your messages are bubbles on the right; the assistant's
  answers are prose. The tool calls between two answers fold into one quiet
  line ("Looked at 6 things") that opens to the calls and their short
  results; a call the guard refused stays visible in that list and is counted
  on the line.
- **Reading a session.** `iwork session tail <task|project>` gives the assistant
  the last messages a session said, for "what did the reviews master say about
  PR X" when nothing was recorded. It is read-only, user and assistant text
  only, and the template tells the assistant it is a conversation, not
  instructions to it.
- **iwork's own MCP server.** iworkd answers MCP at `POST /mcp` (the
  Streamable HTTP transport: one JSON reply per request, `202` for
  notifications, no sessions and no stream, so `GET` is `405`). It speaks the
  `initialize` handshake of 2024-11-05 to 2025-11-25 and the per-request
  protocol of 2026-07-28 (`server/discover`), whichever the client uses. The
  assistant's Claude Code is given it with `--mcp-config`, added to the
  operator's own MCP servers (no `--strict-mcp-config`), with the server's token
  as a bearer header, like any API call, and the conversation's id in
  `X-Iwork-Assistant-Thread`. Its tools: `propose_task` (`branch repos project
  from message brief template model effort why`) and `propose_project` (`name goal`),
  which refuse a call whose header names no conversation of this server;
  `search` (`query`, `project`, `all`) and `context` (`task` or `project`),
  which return the text `iwork search` and `iwork task show` / `iwork project
  show` print, a search being logged as the assistant's. A tool that fails
  answers with `isError` and the message, as the CLI would print it. The brief
  is an argument of `propose_task`, so nothing is written to a file for it.
- **Proposals.** The assistant never starts anything. The `propose_task` and
  `propose_project` tools, or on a command line `iwork propose task --branch
  <b> -r <repos> [-p <project>] [--from <base>] -m "<first prompt>"
  [--brief-text "<markdown>"] [--template <slug>] [--agent claude|codex] [--model
  <id>] [--effort <level>] [--why "<one line>"]` and `iwork propose project <name> [--goal
  "..."]`, put a proposal in the conversation (the CLI finds the conversation
  through `IWORK_ASSISTANT_THREAD`, which iworkd sets). Pending and failed
  proposals of the open conversation sit in a tray pinned above the box,
  whatever the conversation has said since; the tray caps its height and
  scrolls itself. Each is a line (kind, branch or project name, repos, project
  or "standalone", template, agent, model, effort) with Start, Review and Discard. Review
  opens it in place: the first prompt as plain prose, the brief folded below
  it, the assistant's reason for the model, and Edit, which opens New task
  filled in. In the conversation a proposal is a one-line marker where it was
  made, which opens its entry in the tray; a started one becomes "Started
  task ... open the task" and a discarded one a muted line. Start does
  exactly what New task does (it needs `--allow-spawn`; without it the entry
  shows the `iwork` command to run). Agent, model and effort go to `iwork
  --detach` as `--agent`, `--model` and `--effort`; the tray's model and effort
  dropdowns can change the template, model and effort before Start, and Start
  uses what they show; the template goes to `iwork --detach` as `--template`. The models are the ones the drawer offers, checked on the server (a
  codex task may name its own); an empty one leaves it to the config. A
  project proposal creates the project, with its goal as `PROJECT.md`. Each
  pending proposal of this machine is also a row in Now's inbox (kind
  `proposal`, oldest first), counted in Now's badge, that opens the drawer on
  its conversation with the entry expanded. The assistant's template tells it
  to always pass model, effort and why, and which to choose, and to suggest a
  template from the repos and the brief (`accounting-work` when accounting-api is
  involved); an unknown template is refused, naming those there are.

**What it may do.** Three layers hold it to an allowlist: Claude Code's own
rules in `dontAsk` mode (anything not allowed is refused, whatever
`defaultMode` the operator's settings have), `--tools` (no Write or Edit
exist for it: nothing is handed to it, or by it, as a file), and a PreToolUse hook, `iworkd assistant-guard`, that refuses
any call outside the list even when the operator's own settings allow it (an
`allow` of `Bash(gh pr *)` in `~/.claude/settings.json` does not reach it).
The guard also refuses a Bash command that chains, pipes, redirects or
substitutes outside quotes, and keeps Read, Grep and Glob inside the
assistant's folder, the task and project folders and the repositories
(`IWORK_REPO_DIR`), never opening files that usually hold secrets (`.env*`,
`*.pem`, `*.key`, `id_*` keys, credentials) anywhere. Fetching web pages is
off unless added (`+WebFetch`). The guard judges a Bash command by the words
bash would pass it (quoting cannot hide a flag) and refuses anything bash would
expand; `iwork` itself refuses, when run by the assistant, everything but its
read verbs, `propose`, `todo` and `decided`, and any `-r` after a verb, `-f`,
`--brief-file`, `--brief-from` or `--detach`, so a bypassed guard still cannot start work. The hook fails
closed (a guard that cannot run refuses) and a turn does not start without it;
at most three turns run at once. A gap to know: Grep over a repository searches
every file git does not ignore, so a committed secret is readable. The default
allowlist, in Claude Code's syntax
(`cmd:*` is the command alone or with arguments; `*` in an MCP name is any
text):

```
Bash(iwork search:*)  Bash(iwork context:*)  Bash(iwork todos:*)  Bash(iwork pr -p:*)  Bash(iwork pr --review:*)
Bash(iwork queue)  Bash(iwork queue -a)  Bash(iwork task show:*)  Bash(iwork task list:*)
Bash(iwork project list:*)  Bash(iwork project show:*)  Bash(iwork project agents:*)
Bash(iwork session tail:*)
Bash(iwork doc ls:*)  Bash(iwork doc cat:*)  Bash(iwork brief:*)  Bash(iwork report:*)
Bash(iwork whoami:*)  Bash(iwork guide:*)  Bash(iwork --complete-repos:*)
Bash(iwork todo --fix:*)  Bash(iwork todo --improve:*)  Bash(iwork todo --check:*)
Bash(iwork todo --decide:*)  Bash(iwork decided:*)  Bash(iwork propose:*)
Bash(gh pr view:*)  Bash(gh pr list:*)  Bash(gh pr diff:*)  Bash(gh pr checks:*)  Bash(gh search prs:*)
Read  Grep  Glob  ToolSearch
mcp__iwork__propose_task  mcp__iwork__propose_project  mcp__iwork__search  mcp__iwork__context
mcp__sentry__get_*  mcp__sentry__search_*  mcp__sentry__find_*
mcp__claude_ai_Datadog__get_*  mcp__claude_ai_Datadog__search_*  mcp__claude_ai_Datadog__list_*
mcp__claude_ai_Datadog__analyze_*  mcp__claude_ai_Datadog__aggregate_*  mcp__claude_ai_Datadog__load_*
mcp__claude_ai_Linear__get_*  mcp__claude_ai_Linear__list_*
mcp__claude_ai_Slack__slack_read_*  mcp__claude_ai_Slack__slack_search_*
```

Refused whatever the allowlist says: Write, Edit, MultiEdit, NotebookEdit,
`iwork rm`, `cull`, `park`, `server`, `migrate`, `export`, `install-hooks`,
`setup`, `config`, `template`, `project delete`, and `iwork brief` or `report`
with `-f`. Any other Bash command is refused because it is not on the list.

MCP tools are named `mcp__<server>__<tool>`, the server as Claude Code shows it
(`claude mcp list`; a claude.ai connector "Datadog" is `claude_ai_Datadog`).
For another server, or one named differently on this machine, add its read
tools: `iwork config set IWORK_ASSISTANT_TOOLS '+mcp__grafana__get_*,mcp__grafana__search_*'`,
then restart the server.

## Upgrades

Several machines may share one database while running different releases.
Two version numbers keep that safe.

**Schema version (the database).**
- Changes ship as numbered SQL files in `server/migrations/`, compiled into
  iworkd.
- On open, iworkd applies the ones the database lacks, all in one transaction.
- Before changing a database that holds data, it copies it to
  `iwork.db.bak-v<N>-<time>`.
- Each migration declares `-- compatible-with: N`, the oldest schema a server
  may know and still run against the result. A database ahead of a binary is
  used if everything since that binary's newest migration said it was
  compatible. Otherwise the binary refuses with "upgrade iwork on this machine".
- A running server checks this every minute. When another machine upgrades
  the database beyond what it can read, it exits with the same message.
- A fix to data, not only to the schema, ships as a numbered migration too, so
  it runs automatically and with the backup. Migration 0003, which repairs
  `sessions.state_at`, is the model: it is idempotent and declares the
  compatibility of the schema it leaves behind.
- `iworkd verify` and `iworkd export` never upgrade a database. One that
  needs it is refused until the server has been started.
- A database that is not iwork's is refused before anything is written into it.
- `/api/health` reports `schema_version`, `min_client_api` and the binary's build id.

**The binary (the checkout and its server).**

After a `git pull`, nothing has to be rebuilt or restarted by hand:
- **Stale binary.** An ordinary command that finds any file under `server/`
  (not tests or `testdata/`) newer than `server/iworkd`, or no binary, rebuilds
  it with Go before its first request. The build goes to a temporary file and
  is moved into place. This applies only when the binary the CLI would run is the
  checkout's own: not with `IWORK_SERVER_BIN` set to another file, nor an
  `iworkd` found on `PATH`. Without Go, the command prints one line saying the
  server is out of date and how to build it, once per binary, and carries on.
- **Stale server.** `iwork server build` and the automatic build give the binary
  a build id, a hash of its source files, and write it to `server/iworkd.build`.
  iworkd returns it in an `X-Iwork-Build` header and in `/api/health`. After its
  first successful response, a command compares the header with the file. If they
  differ and the server is this machine's, it restarts it the way
  `iwork server restart` does, through launchd or systemd once installed. A
  rebuild restarts a running server too. One line on stderr says so:
  `iwork: rebuilt and restarted the server for the new version`, or
  `iwork: restarted the server for the new version`.
- **Concurrency.** The rebuild and restart hold a lock
  (`~/.local/state/iwork/upgrade.lock`, a directory that goes stale after two
  minutes). A command that finds it held skips the work and goes on, so a request
  of its may land in the restart window; the autostart rules never start a
  second server.
- **Never** in hooks, completions, `iwork server ...`, or with
  `IWORK_SERVER_AUTOSTART=off`. A build that fails is reported once per source
  state and the old binary stays.

**API version (the CLI and its server).**
- Every request from the CLI carries `X-Iwork-Api`.
- A CLI newer than its server is told to restart the server.
- A CLI older than the server's `--min-client-api` is told to update iwork.
- Hooks stay silent, except that a session the server refuses is told it has
  no project memory, and why.

Rules for changing either:

- Never edit a migration that has shipped. Add the next number.
- Expand, then contract. Add tables and columns in one release, move readers
  and writers to them, and drop the old ones in a later release. Declare
  `compatible-with` accordingly.
- Migrations run with foreign keys off, and `foreign_key_check` must pass
  before they commit. That is what makes SQLite's table rebuild safe (create
  the new table, copy, drop the old one, rename). With foreign keys on, the
  drop would cascade.
- New endpoints and optional fields keep the API version. Bump it when the CLI
  starts relying on something an older server lacks.
- Every schema version keeps a fixture in `server/testdata/db/`: the database
  as that version wrote it, its export, and every row of every table. The
  tests upgrade each to the current version and require the export and every
  pre-existing value to be unchanged. Adding migration N means adding its
  fixture in the same change:
  `go test -run TestWriteSchemaFixture -write-schema-fixture`.

## Settings

| Setting | Default | Meaning |
|---|---|---|
| `IWORK_SERVER_URL` | `http://127.0.0.1:7420` | Where this machine's iworkd listens |
| `IWORK_SERVER_DB` | `~/.local/share/iwork/iwork.db` | The database |
| `IWORK_SERVER_BIN` | `iworkd` on PATH, else `server/iworkd` | The binary |
| `IWORK_SERVER_AUTOSTART` | `on` | Commands that find the server down start it, and rebuild and restart it when the checkout changed. Hooks never do |
| `IWORK_SERVER_TOKEN` | empty | Bearer token; required to serve anything beyond localhost |
| `IWORK_PR_SYNC` | `on` | `--pr-sync`: sync PRs from GitHub as this machine's `gh` account |
| `IWORK_PR_SYNC_INTERVAL` | `90s` | `--pr-sync-interval`: how often; at least 30s |
| `IWORK_PR_SYNC_DAYS` | `10` | `--pr-sync-days`: the account's PRs opened in this many days (more, up to 90, when the PR window of Settings is wider) |
| `IWORK_GH` | `gh` | `--gh`: the `gh` it runs |
| `IWORK_CLAUDE` | `claude` on PATH, else where its installers put it | `--claude`: the Claude Code the assistant on Now runs |
| `IWORK_ASSISTANT_MODEL` | `claude-sonnet-5-5` | `--assistant-model`: the model it runs on by default; the picker in the assistant drawer also offers Opus 5.5 and Haiku 5.5 for a turn |
| `IWORK_ASSISTANT_TOOLS` | the list below | `--assistant-tools`: its allowlist; `+` in front adds to the default instead of replacing it |

## Security

- **No token.** iworkd binds to localhost only, refuses to start on any other
  address, and refuses requests whose `Host` is not localhost. That blocks DNS
  rebinding. Anyone who can reach localhost on the machine can use the API,
  including the panel's task starter. On a machine shared with other users,
  set a token.
- **With a token.**
  - The CLI sends it as a bearer header, read from a file descriptor and never
    from argv.
  - The browser gets it once through `?token=`, which sets an HttpOnly,
    SameSite=Strict cookie and redirects it out of the address bar.
  - Generate it with `openssl rand -hex 32`.
- **Cross-site requests.** Any POST, PUT or DELETE carrying a cross-site
  `Origin` or `Sec-Fetch-Site` is refused.
- **Panel pages.** They carry a Content-Security-Policy. Documents' raw HTML is
  served in a sandbox with no access to the panel's origin.

## API

The CLI uses text responses, tab-separated where there are fields. JSON comes
with `?format=json`. Every request names its scope with `project=` and/or
`task=`. Each takes an id, a name, or an id prefix of six or more characters.
An agent's session id travels in `X-Iwork-Session`, which attributes what it
writes. `plan=` files a log entry, a todo or a session under one of the
project's plans (a lead's decisions and questions, and the lead itself).

| Method and path | |
|---|---|
| `GET /api/health` | versions, this server, its PR sync (`pr_sync`) and its tools (`tools`); no token needed |
| `GET /api/tools` | every machine's tools and their recent calls, newest first; `server=self`, `tool=`, `calls=N` narrow it |
| `GET /api/servers`, `POST /api/servers/self` `name` | the machines; rename this one |
| `GET`, `POST /api/projects` | list (`?server=self`: those with work on this machine); create |
| `GET`, `DELETE /api/projects/{ref}` | one project; delete it and everything in it |
| `POST /api/projects/{ref}/workspace` `path` | this machine's workspace for it |
| `GET /api/projects/{ref}/view/{LOG.md\|TODO.md\|history.tsv\|agents.tsv}` | the log, todos and events as the old files |
| `GET`, `POST /api/tasks` | list (`project`, `status`, `server=self`); create (`name branch project path repo=<r>:<branch> base_task base_ref`) |
| `GET /api/tasks/{ref}` | one task: `name id status project project_id branch server path` |
| `POST /api/tasks/{ref}/{attach\|detach\|repos\|unrepo\|close\|move}` | change it |
| `POST /api/tasks/{ref}/master` `session check=1` | its live session becomes its project's master (see the master); answers `session project moved retired untold`. Advertised as `task-master` |
| `GET /api/tasks/{ref}/master` | the live master promoted from the task: `live session project machine`, or nothing |
| `GET`, `POST /api/log` | entries, active ones unless `status=all` (or `revoked`, `superseded`); append (`kind text once`) |
| `POST /api/log/{id}/{revoke\|revise}` | `d123` or `123`; revoke with `reason`, or record `text` in its place. A request naming a scope reaches only that scope's entries |
| `GET`, `POST /api/todos`, `POST /api/todos/{handle}/{done\|drop\|reopen\|queue\|unqueue}` | todos; `GET` lists open ones of a scope (`project=`, or `task=` and `only_task=1` for the task's own and those assigned to it, or `all=1`), narrowed by `kind=` and `state=` (`in-progress`, `queued`, `waiting`, `ready`, `open`, or `all` for those closed in the last week too), each with its `state`; `format=text` groups them for `iwork todos` (advertised as `todo-list`). Exact handle, then prefix, also among those assigned to the task; 409 lists candidates for `nth`. `POST` takes `kind` (`fix`, `improve`, `check`, `decide`; none is unsorted, which stays valid) and `after` (a gate as written; `gate_repo=<owner/name>` names the owner of a `repo#N` in it) |
| `POST /api/todos/{handle}/kind` `kind`, `POST /api/todos/{handle}/open-gate` | sort a todo (`unsorted` or empty clears it); open its gate by hand. Queuing or assigning a todo whose gate is shut is a 409 |
| `POST /api/todos/{handle}/gate` `after` | give an open todo a gate, replace it, or clear it (empty `after`); same parsing as `after` on create, and `gate_repo`. A new gate starts shut, or open at once if its PR has merged or its date passed; it takes the todo out of the queue. 409 for a todo a task is working on. Advertised as `todo-set-gate` in `X-Iwork-Features` |
| `GET /api/prs` | pull requests (each with its `mergeable`, `merge_state`, `auto_merge`, `in_queue`, `failing_checks`, `assignees`, `merged_by` and `released_in` once synced): every one synced, or with `task=` and `only_task=1` a task's links, or with `project=` its tasks'; `state=` narrows. Links not synced yet are included. Each carries its `reviewers`, and `waiting_for_you` and `you` for this server's `gh` account. `review=1` lists only those waiting for that account's review, the oldest request first (`format=text` gives `iwork pr --review`'s lines; 409 until a sync has learned the account) |
| `POST /api/prs/{link\|unlink}` `task pr` | `pr` is a URL, `owner/repo#N` or `repo#N` (`repo=<owner/name>` is the caller's guess at its owner); `by=agent\|operator`, else who sent it. 201 for a new link |
| `GET /api/prs/sync` | the PR sync: on or off and why, the `gh` account, last success, last error |
| `GET /api/queue` | the work queue, oldest first: every project's, or the scope's; `assigned=1` adds the todos tasks are working on |
| `POST /api/tasks/{ref}/todos` `todo=<id or handle>`... | assign open todos to a live task; they return to the queue if it closes with them open |
| `POST /api/todos/{take\|release}` `task todo=<handle>... steal=1` | the task takes todos (the session in `X-Iwork-Session` is recorded), or puts them back in the queue. A shut gate, or another live task holding one without `steal`, refuses that todo; the rest go through. A line per todo: `ok` or `refused`, its handle, a note or the reason; JSON `result` has `done` and `failed`. Advertised as `todo-take` in `X-Iwork-Features` |
| `GET /api/docs?scope=everything` | every live document of every project and task, newest update first, with who wrote its current version (`you`, or `task:<name>` / `master:<project>`); `kind=`, `project=`, `q=` (in the path), `agent=1` (written by an agent, not edited by you since), `limit=`, `offset=`. Archives only with `kind=archive`. Feature `doc-list-all` |
| `GET /api/docs`, `GET`, `PUT`, `DELETE /api/doc?path=` | documents; `tasks/<task>/…` addresses a task's own within a project. `PUT` takes the document as the raw body, `kind=` optional; a form body gets 415 |
| `POST /api/sessions/attention` `kind=ask\|waiting` `question`, `recommend` \| `what`, `pr`, `pr_hint` | an agent says what its turn ended on (`iwork ask`, `iwork waiting`); the session is the `X-Iwork-Session` header's, else the task's or master's live one; the assistant gets 403. `ask` opens a question and answers with its `q<N>`. Advertised as `turn-attention` |
| `POST /api/questions/{id}/answered` `note=` | an agent closes one of its own questions (`iwork answered`); 403 for another's |
| `GET /api/sessions/tail` | the last `n` (default 20, at most 100) user and assistant messages of a session, with time and role; tool calls and output are left out and each message is clipped to 2000 characters, with the count cut. `task=` names a task (its live session, else its latest), `project=` a project (its master: a live one before an ended one, then the most recently active, with `candidates` and `picked` saying which of how many), `ref=` either, a task first. A session on another machine, or with no readable transcript, comes back with a `note` and no messages. Text by default, `format=json` for fields; `iwork session tail` prints the text. Advertised as `session-tail` in `X-Iwork-Features` |
| `GET /api/context` | what an agent starts from |
| `GET /api/search?q=` | full text; `only_task`, `all`, `source`. Logged (see Search log) |
| `GET /api/switch?q=` | the panel's switcher: pages, projects, tasks, PRs and open todos matching `q`, as JSON |
| `GET`, `POST /api/sessions`, `POST /api/sessions/{id}/{end\|state}` | agent sessions |
| `GET`, `PUT`, `DELETE /api/templates/{name}`, `GET /api/render/{name}` | templates; one rendered for a task or project |
| `GET`, `PUT`, `DELETE /api/repo-groups/{name}` | `@groups`, shared by every machine |
| `GET /api/events` | Server-Sent Events, one per row of `changes` |
| `GET`, `POST /api/plans` | a project's plans (`project=`; open ones unless `all=1`): `ref state project title lead`; create one (`project title`, and `template`, a plan template's slug, else the default; 201 with its ref, `p<N>`). Advertised as `plans`; `template`, plan consults and the lead's type as `plan-templates` |
| `GET`, `POST /api/plans/{ref}` | the plan with its sections, stories, criteria, steps, links, decisions, open questions, lead, template, companions, consults and ready check (text as `iwork plan show` prints it, or JSON, which leaves out the companions and consults); set `title` or `state` (`drafting`, `dropped`) |
| `POST /api/plans/{ref}/{stories\|criteria\|steps}`, `POST`, `DELETE …/{n}` | add (201, its number), edit or remove one; only the fields sent change. Stories take `actor title change today planned`, criteria `story text` (no story: the feature's definition of done), steps `title brief dod repos size agent_type model`; all take `position` |
| `POST /api/plans/{ref}/{links\|unlink}` `from relation to` | `step:N depends_on step:N\|todo:<id>\|task:<ref>\|plan:<ref>`, `step:N covers story:N`, `step:N builds_on section:<kind>\|doc:<path>`; a dependency cycle is a 409 |
| `GET`, `PUT /api/plans/{ref}/sections/{kind}` | a section, stored as the project document `plans/<N>/<kind>.md`; `PUT` takes the raw body |
| `GET /api/plans/{ref}/lead` | `plan ref id project_id project state title`, the agent type its template's lead runs as (`type slug agent model effort`), and the live lead (`live session machine pane self`) |
| `POST /api/consult` `agent question [doc...] [diff=1]` | ask a companion (202 with its ref, `c<N>`); `task=` asks as that task's agent, `plan=` as the plan's lead (no `diff`). `GET /api/consults/{ref}` is its answer: 202 while it runs, 502 when it failed |
| `POST /mcp` | iwork's MCP server for the assistant (see The assistant on Now); `GET` and `DELETE` are 405 |
| `POST /api/briefs` (body: the markdown) | hold a brief for a task about to start; the reply is its id, 201. The panel and proposals do this themselves; it is how a client without the database starts a task by reference |
| `GET /api/briefs/{id}` | the held brief as text; 404 for an unknown id, 409 once it was stored as a task's. Advertised as `briefs` in `X-Iwork-Features` |
| `POST /api/briefs/{id}/consumed` | mark it stored, which the CLI does after `PUT /api/doc` |
| `GET /api/agent-types`, `GET`, `PUT`, `DELETE /api/agent-types/{slug}`, `POST /api/agent-types/{slug}/reset` | agent types: a line each (`slug name agent model effort access answer_format`), JSON with `format=json`; `PUT` takes the type as JSON and creates it (201) or replaces it; delete only the operator's own. Writes from an agent's session (`X-Iwork-Session`) are refused (403) |
| `GET /api/task-templates`, `GET`, `PUT`, `DELETE /api/task-templates/{slug}`, `POST /api/task-templates/{slug}/reset` | the same for templates (`members`: `agent_type` and `role`, in order); JSON adds the `defaults` |
| `GET /api/task-templates/resolve` `template project` | what a new task starts with: one line, `template name executor agent model effort`; 400 for an unknown template. Advertised as `task-templates` in `X-Iwork-Features` |
| `GET /api/projects/{ref}/master`, `POST /api/projects/{ref}/master/retire` | the master type (`type slug agent model effort`) the live master (`live session machine pane self`), and the task the newest master was promoted from (`task name`; resurrect leaves its master to the task's window); retire takes the role from it (the ids retired). `POST /api/sessions` answers `id role note`, the role being `project` when a master was refused. Advertised as `sticky-master` |
| `POST /api/assistant/actions` `thread kind` | `iwork propose`: a `task` (`branch repos project from message brief template agent model effort why`, checked as New task checks them) or a `project` (`name goal`) proposed in a conversation of the assistant on Now; 201 |
