# iwork

A small Bash CLI for **task-oriented git worktrees** across multiple repositories,
with optional [tmux](https://github.com/tmux/tmux) and [Claude Code](https://claude.com/claude-code) / Codex integration.

Your tmux is usually organized per-repo, but agent work is task-shaped: one branch
spanning several repositories. `iwork` groups the worktrees for a task into a single
folder, maps that folder to one tmux window, and seeds it with context files so an
agent knows the scope.

What tasks and projects know — decisions, todos, notes, briefs, which agents are
live — is not kept in files. A small local server, `iworkd`, keeps it in SQLite and
serves a web panel over it; the `iwork` CLI is how you and your agents read and
write it. Upgrading from an iwork that kept this in files? See
[Start here](#start-here) first.

## Start here

### New to iwork

You need `git`, Go 1.26 or newer (`brew install go`) to build the server, and
Claude Code or Codex for the agents. For pull requests and code reviews, also
`gh`, logged in (`gh auth login`). tmux is optional.

```bash
git clone https://github.com/sbkis-lab/iwork.git ~/dev/iwork
ln -s ~/dev/iwork/iwork ~/.local/bin/iwork   # any directory on your PATH
iwork setup                                  # config, server, hooks; asks before each change
open "$(iwork server url)"                   # the panel
```

`iwork setup` asks for the folder your repositories are cloned in
(`IWORK_REPO_DIR`). Then add the [shell integration](#4-enable-shell-integration-recommended)
for `iwork cd` and tab completion, and start a first task from one of those
repositories: `iwork feat/first-try -r <repo>`. [Setup](#setup) has each step
in detail.

### Already using iwork from before the server

If your project memory is in files under your projects folder (`LOG.md`,
`TODO.md`, `history.tsv`), this version moves it into the iwork server, and
memory commands (creating a task, `todo`, `context` and so on) stop until it
is moved. Do it in one go, at a moment when no agent is in the middle of a turn:

```bash
go version                     # 1.26 or newer; otherwise: brew install go
git -C /path/to/iwork pull
iwork setup                    # builds and starts the server, replaces the hooks,
                               # and offers the migration: a dry run first, then it asks
```

If you only ever used tasks, never projects, `setup` finds nothing to move in:
run `iwork migrate` once yourself, which registers your task folders.

Running agents keep running; their next `iwork` command uses the server.
Nothing is deleted: the old files are moved to `.before-server-<time>-<pid>/`
in your projects folder. The same steps by hand, and what works until you have
migrated: [From an iwork that kept project memory in files](#from-an-iwork-that-kept-project-memory-in-files).
What is imported, and how to go back: [docs/migrate.md](docs/migrate.md).

### After setup, either way

- **The panel** (`open "$(iwork server url)"`) shows projects, tasks, agents,
  pull requests, plans and code reviews. **Settings**, the last item of its
  sidebar, are shared by every machine on the database.
- **One thing runs by itself from the start:** when an agent's turn ends, Haiku
  reads its last message to tell a question for you from a report, one call per
  turn through your Claude Code. Settings > Agents turns it off.
- **Code reviews** start when you press Review on a pull request. Starting them
  by themselves, and sending their findings, stay off until you turn them on
  under Settings > Code reviews. A review reads the PR's repository from your
  repositories under `IWORK_REPO_DIR`, in worktrees of its own, and usually
  costs a few dollars of model use. See [docs/server.md](docs/server.md#code-reviews).
- **Agents** are told how to use iwork in each task's `CLAUDE.md`/`AGENTS.md`;
  `iwork guide` prints their manual ([docs/agents.md](docs/agents.md)).

## Layout it manages

`iwork` assumes your project repositories live as direct children of a single
directory (`IWORK_REPO_DIR`). Task folders are collected in a tasks directory
(`IWORK_TASKS_DIR`, default `$IWORK_REPO_DIR/tasks`):

```
~/dev/projects/                  # IWORK_REPO_DIR (you choose this)
├── backend-api/                 # your repos (real git repos, direct children)
├── frontend/
├── projects/                    # IWORK_PROJECTS_DIR — one workspace folder per project
└── tasks/                       # IWORK_TASKS_DIR — task folders live here
    └── feat-login/              # one task folder
        ├── backend-api/         # a git worktree, named after its repo
        ├── frontend/            # another worktree, same branch
        ├── .iwork/task          # marker: this task's id (and its project's)
        ├── CLAUDE.md            # task context, rendered by the server (scopes the agent)
        └── AGENTS.md            # identical content, for Codex
```

What tasks and projects know — decisions, todos, notes, briefs, which agents are
live — is not in this tree. It is in one SQLite database,
`~/.local/share/iwork/iwork.db`, kept by the iwork server (see
[The iwork server](#the-iwork-server-one-store-and-a-control-panel)).
A task folder holds the worktrees, a
`.iwork/task` marker with the ids the server knows the task by, and the generated
`CLAUDE.md` / `AGENTS.md`. A project's workspace under `projects/` is the folder its
master runs in: a `.iwork/project` marker and the same generated context, nothing
else.

Each worktree subdirectory carries the same name as the repo it came from, so a
path inside a task reads like a path inside the repo itself.

Older versions named these `repo--branch-slug`. Existing folders keep working —
`iwork rm -r <repo>` still finds them — and you can rename them by hand if you
want the layouts consistent:

```bash
git -C ~/dev/projects/backend-api worktree move \
  ~/dev/projects/tasks/feat-login/backend-api--feat-login \
  ~/dev/projects/tasks/feat-login/backend-api
```

The tool itself can live anywhere — it does **not** need to be under `IWORK_REPO_DIR`.

## Requirements

- `bash` and `git` (any version with `git worktree` — i.e. anything modern)
- `curl` — the CLI talks to the server with it
- Go 1.26 or newer (`brew install go`) — to build the iwork server once
  (`iwork server build`); the first build downloads its modules. SQLite is
  compiled in; there is nothing else to install.
- `tmux` — optional. Without it iwork runs the agents itself and you follow
  and answer them in the panel (see [Without tmux](#without-tmux)).
- `python3` — needed to install the hooks (`iwork setup`, `iwork install-hooks`), and
  for the hooks that log PRs and point out stray files. Everything else works
  without it.
- `claude` / `codex` on your `PATH` — only for those subcommands.
- `gh`, logged in (`gh auth login`) — for the pull request sync, the Pull
  requests page and code reviews. Without it those are off and say so;
  everything else works.

## Setup

### 1. Clone

```bash
git clone https://github.com/sbkis-lab/iwork.git
```

Clone it wherever you like.

### 2. Put `iwork` on your PATH

Symlink the script into a directory already on your `PATH`:

```bash
mkdir -p ~/.local/bin
ln -s /path/to/iwork/iwork ~/.local/bin/iwork
```

A new Mac has no `~/.local/bin` and does not have it on its `PATH`: add
`export PATH="$HOME/.local/bin:$PATH"` to `~/.zshrc` and open a new shell.

### 3. Run `iwork setup`

```bash
iwork setup
```

One command gets the machine ready. Each step shows what it will change and asks
once; `--yes` (or `IWORK_ASSUME_YES=1`) goes ahead without asking. It is safe to
run again: on a machine that is already set up it only reports what is in place.

### 4. Enable shell integration (recommended)

`iwork cd` needs to change your shell's directory, and `park`/`claude`/`codex` are
nicer when the shell can `cd` for you — so `iwork` ships a wrapper function plus tab
completion. Source it from your shell rc.

**zsh** (`~/.zshrc`) — make sure completion is initialized first:

```zsh
autoload -Uz compinit && compinit
command -v iwork >/dev/null && source <(iwork --completion zsh)
```

**bash** (`~/.bashrc`):

```bash
command -v iwork >/dev/null && source <(iwork --completion bash)
```

Open a new shell (or `source` your rc) to pick it up. The wrapper resolves the
`iwork` binary itself when it has to, so it also works in a non-interactive
shell — an agent's `Bash` tool inherits these functions from a shell snapshot
that carries the function but not the variable that used to point at the
binary. Without this step the tool
still works, except `iwork cd` — which requires the wrapper — will tell you to set
it up.

### 5. Recommended tmux config (optional)

iwork keeps its windows in sessions of its own — `tasks` for loose tasks, one
`projects-<project>` per project, one `tasks-<task>` per `--big` task (see
[Which session holds what](#which-session-holds-what)). These `~/.tmux.conf`
additions make it easy to move between your regular sessions and iwork's, and
surface how many agents are waiting:

```tmux
setw -g automatic-rename off        # let iwork own the task window names

bind Tab switch-client -l           # prefix+Tab: toggle last session

bind T switch-client -t tasks       # prefix+T: jump to the tasks session
bind R switch-client -t repos       # prefix+R: jump to the repos session

# Keep the repos session whole: a new clone gets its window on the next switch
set-hook -g client-session-changed 'run-shell -b "iwork --sync-repos"'

# Waiting-agent counter in the status bar. -a covers every session, so it also
# counts agents inside per-task `tasks-*` sessions (see Big tasks below).
set -g status-right '!#(tmux list-windows -a -F "#W" 2>/dev/null | grep -c "^!")  %Y-%m-%d %H:%M:%S'
```

Only `iwork` marks names with `!`, so counting across all sessions is safe. Count
**windows**, not sessions.

Then add the tmux-side integration, which `iwork` will write for you:

```bash
iwork --tmux-config
```

It prints three things: a status line and a session picker that show each
session's agent state, and a `session-created` hook that repairs a split session.
All three read `@iwork_state` rather than the session's name — see
[Session state without renaming](#session-state-without-renaming) for why that
matters.

## What `iwork setup` does, and the manual steps

| Step | What it does | By hand |
|---|---|---|
| config | With no config file, asks for your repo directory (and optionally a tasks directory) and writes `~/.config/iwork/config`. With `--yes` it takes `IWORK_REPO_DIR` and `IWORK_TASKS_DIR` from the environment | `iwork init`, or write the file yourself |
| server | Builds **iworkd** if it is not built (needs Go; it says so if Go is missing), starts it, and offers to start it at login (launchd on macOS, systemd on Linux) | `iwork server build`, `iwork server start`, `iwork server install` |
| hooks | Finds the agent CLIs on this machine and offers each one's hooks: Claude Code (`~/.claude/settings.json`) and Codex (`~/.codex/hooks.json`) | `iwork install-hooks`, `iwork install-hooks --agent codex` |
| migrate | When an older iwork's project files are still around, shows a dry run and offers to move them in | `iwork migrate --dry-run`, then `iwork migrate` |

It ends with a summary: the config path, the server's address and panel link, which
agent CLIs are hooked, and where the migration stands. `--skip <step>` leaves one out
(`config`, `server`, `login`, `claude`, `codex`, `migrate`).

Project and task memory lives in **iworkd**, a small Go server with SQLite compiled
in, so the one thing to install is a Go toolchain. Any command that needs the server
starts it when it is down, so starting it at login is a convenience. After a
`git pull` the next command rebuilds and restarts it by itself (see
[Updating](#every-other-update)). Without a build and without Go, commands that need
the server stop and say so. Already using an older iwork that kept project memory in
files? See [Moving over from an older iwork](#moving-over-from-an-older-iwork).

### Hooks: Claude Code and Codex

The hooks keep the tmux window name in sync with the agent state
(`*task` = busy, `!task` = waiting for you) and publish a session's state derived
from the windows inside it. They also connect each agent session to the server: it is
registered, given its task's context as it starts, and its PRs are logged. A
project's master needs them. Installing is idempotent, shows the change and asks
before writing, keeps a copy of the file as it was before the first change
(`<file>.iwork-backup`), and only touches iwork's own entries: another tool's hooks,
and every other setting in the file, stay as they are. iwork's entries from an older
version, or from the same iwork reached by another path (its symlink and its
clone), are replaced rather than added to, so no event runs iwork twice.

```bash
iwork install-hooks                          # Claude Code: ~/.claude/settings.json
iwork install-hooks --agent codex            # Codex: ~/.codex/hooks.json
iwork install-hooks path/to/settings.json    # or a specific file
```

Codex has fewer events than Claude Code, so it gets `SessionStart`, `UserPromptSubmit`,
`Stop`, `PermissionRequest` and `PostToolUse` (for `Bash`). Its sessions are registered
with agent `codex` and their rollout file as the transcript, get their context at
start, show as working or waiting, and have their PRs logged. There is no
session-end or pre-compaction event, so a Codex session leaves the list when its
process does, and the compaction reminder is Claude only. Codex runs hooks only with
`hooks = true` under `[features]` in `~/.codex/config.toml`; iwork does not edit that
file, and setup says when the line is missing. Codex also runs a newly added hook
only once you trust it: after installing the hooks, trust iwork's in Codex (its
warnings, or `/hooks`), or its sessions never reach the panel.

Codex agents iwork starts run in Codex's `workspace-write` sandbox, with the
repositories, task and project folders, caches and temporary folders writable and
the network on, and never stop to ask: what the sandbox blocks fails and the agent
works around it. `-a`, `--ask-for-approval` or `--full-auto` in
`IWORK_AGENT_ARGS_CODEX` brings the asking back; `IWORK_CODEX_SANDBOX=full` drops
the sandbox, and `=codex` leaves Codex's own config alone.

## Without tmux

tmux is not needed. Where it is not installed, iwork runs each new agent itself,
with no terminal (`IWORK_RUN_AGENTS=iwork`; [docs/server.md](docs/server.md#agents-without-a-terminal)):
you follow it, send it messages and answer its questions and permission requests on
its page in the panel (`open "$(iwork server url)"`). Claude and Codex both run
this way. `iwork claude <task>` then tells you where to follow the agent instead
of opening a second one, and `iwork resurrect` brings these agents back after a
restart. What needs tmux says so: `iwork repos`, and the window and session
features described below.

## Quick start

```bash
# Create a task: worktrees for two repos on a new branch, in one folder
iwork feat/login-bug -r backend-api frontend

# Create a task and give the agent its first prompt, so it starts without you
iwork fix/login-500 -r backend-api -m 'Look at Sentry AUTH-42 and say what breaks'

# Add another repo to that task later
iwork add-repo feat-login-bug -r shared-lib

# Remove one repo's worktree, or the whole task
iwork rm feat-login-bug -r shared-lib
iwork rm feat-login-bug

# Jump back into the task (tmux window if present, else cd)
iwork cd feat-login-bug

# Open the project master: one agent whose job is the project, not a task in it
# (--take-over replaces a live one)
iwork master auth-rewrite

# Run an agent in the task window
iwork claude feat-login-bug
iwork codex feat-login-bug

# Move the branch you're currently on into a task folder (stashes/restores WIP)
iwork park task-billing-followup

# See your tasks (with live agent status inside tmux)
iwork list

# After a tmux server died: restart every agent where it belongs
iwork resurrect -n
iwork resurrect

# A session with a window per repo, kept whole as repos come and go
iwork repos

# Relink every task's .claude/skills from its worktrees
iwork skills

# Upgrade the agent CLIs and restart every agent onto them
iwork update-agents

# Make the task part of a longer-horizon project (created on first use)
iwork feat/token-api -r auth-service -p auth-rewrite

# From inside a task: orient, capture, record — no flags needed
iwork context
iwork todo --fix "auth-service retries need backoff"
iwork decided "cursor pagination, not offset — offset was O(n) at 100k rows"

# The control panel: every project, task and agent, live
open "$(iwork server url)"

# Coming from an older iwork that kept project memory in files (once)
iwork migrate --dry-run
iwork migrate
```

## Projects: memory across many tasks

Some work is bigger than one task. A migration spans weeks, a dozen branches and
several repos, and each new `iwork` invocation used to start an agent that knew
none of it — so you re-explained the effort every time, and anything that surfaced
mid-session but didn't belong in the current PR lived only in your head until you
remembered to act on it.

A **project** is a record in the iwork server that outlives any one task:

```bash
iwork feat/token-api -r auth-service -p auth-rewrite
```

The project is created on first use (after confirming), and the task folder gets a
`.iwork/task` marker naming the task and its project. To create one before any task
exists, say to start its [master](#the-master-one-agent-whose-job-is-the-project)
first, use `iwork project new auth-rewrite`: the command is the confirmation, so it
never prompts, and it works from a session with no terminal. It refuses a name that
is already a task.

```
~/.local/share/iwork/iwork.db          # everything the project knows
~/dev/projects/
├── projects/                          # IWORK_PROJECTS_DIR
│   └── auth-rewrite/                  # the project's workspace: where its master runs
│       ├── .iwork/project             # marker: the project's id
│       ├── CLAUDE.md                  # rendered by the server
│       └── AGENTS.md
└── tasks/
    └── feat-token-api/
        ├── auth-service/
        ├── .iwork/task                # marker: the task's id, and the project's
        ├── CLAUDE.md                  # rendered by the server: carries the project too
        └── AGENTS.md
```

What a project knows is in the database: its brief (`PROJECT.md`), the log of
decisions, todos, documents and notes, handoffs, every task's brief and report,
and which tasks and agents it had. The workspace holds only the marker and the
generated context. It must not be inside the tasks directory, since anything there
is treated as a task.

Project memory is never touched by `iwork rm`, the same guarantee branches already
get: removing a task closes it in the server and what it recorded stays. The
`.iwork/` marker is how every `iwork` command knows where it is — which is what
makes `iwork todo` work with no arguments from any depth inside the task — and
because the agent asks the CLI rather than opening files, there is no path to reach
that could conflict with its "stay in this directory" scope.

`PROJECT.md` is yours. It is a document like the others; edit it in the panel or
with `iwork doc put PROJECT.md --force -f <file>`. The agent is told to report
staleness rather than fix it, so the curated brief stays curated.

### Reads and writes go through the CLI

The generated `CLAUDE.md` / `AGENTS.md` name the task and project and tell the agent
to start with `iwork context`. The read commands:

```bash
iwork context [-n N]          # this task's brief, decisions and todos; then the project's goal,
                              # open todos, recent decisions, sibling tasks, newest handoff
iwork search <words>          # the log, todos and every document; --task, --all
                              # (every search is logged: panel > Search > search log)
iwork session tail <task|project> [-n N]
                              # what a live session last said (user and assistant text only);
                              # a project means its master
iwork ask "<question>" [--recommend "..."]
                              # a question you need the operator to answer; prints its id (q12),
                              # stays open across turns until it is answered
iwork answered <q-id> [--note "..."]
                              # the operator answered it: close it ('iwork context' lists the open ones)
iwork waiting "<what>" [--pr <repo#N>]
                              # you are blocked on CI, a review or a deploy, not on the operator;
                              # with --pr it ends when that PR merges, its checks finish or it is reviewed
iwork doc ls                  # the project's documents, and each task's
iwork doc ls --all            # every document of every project and task, newest first, and who
                              # wrote it last; -p <project>, --kind, --agent, or a text in the path
iwork doc cat notes/x.md      # read one
iwork project show [-n N]     # the project alone, without a task's view
```

For **reads** the commands are a recommendation with a real reason: `context` is
assembled and bounded, whereas the log grows without limit and mostly concerns
other tasks. It also means what an agent learns at startup can be improved
centrally (edit a template, then `iwork refresh-context --all`) without touching
every task's `CLAUDE.md` by hand.

For **writes** it is a hard rule, and this one is about correctness rather than
taste: memory lives in iwork, not in files. Tasks run in parallel, so several agents
record at once. `iwork log` / `todo` / `decided` / `done` / `drop` each add or change
one entry in one transaction; an agent using an editing tool on a shared file does
read-modify-write and silently drops whatever a sibling wrote in between. Longer
writing goes through `iwork report`, `doc put` and `handoff`. A document is replaced
whole, with the earlier version kept, so it is for one writer; for something several
agents add to, use the log. A file left in a task folder is seen by no one, is never
committed, stops the task from being culled, and is deleted with the worktrees.

None of this is enforced — an agent can still write a file — but the hooks point
such a file out, and every rule has a reason the agent can check, which is the
most a prompt can buy.

### How the agent discovers the rest

The context names `iwork` as a CLI on the agent's PATH and points at `iwork guide`,
the agent's manual ([docs/agents.md](docs/agents.md)), so the verbs listed in a
months-old `CLAUDE.md` are not the only source of truth as the tool grows.
`iwork project -h` lists just the project commands, in three groups — Reading,
Recording, and Managing — where the third is labelled as the operator's.

It deliberately does **not** point at `iwork -h`. That is a long page of mostly
operator material, and it advertises `iwork rm -f`, which deletes worktrees
*including ones with uncommitted work* — not something to hand an agent that is
casting around for what it can do. The context says instead that creating tasks,
`rm` and `park` are not the agent's to run uninvited.

Other repositories are the agent's to read. `iwork look` prints what each one is
and who uses it, `iwork look <repo>` the path of a read-only copy at its newest
main, shared by every task. A task that has to change another repository adds it
with `iwork add-repo -r <repo>`, and its agent tells you and records why. The
panel's Repositories page holds the map: draft it from the code with one button,
then correct it.

Because the context sits in a marker-delimited block, one code path serves a new
task, a retrofit and a refresh, and your own edits to the rest of the file survive
untouched.

### Capturing without derailing the session

From inside a task — or any directory under it — no flags are needed; the project
is read from the `.iwork/task` marker:

```bash
iwork decided "cursor pagination, not offset — offset was O(n) at 100k rows"
iwork todo --fix "auth-service retries need backoff, hit this while wiring the client"
iwork log --shipped "auth-service#412 opened"
```

That is the answer to "something came up that doesn't belong in this PR": one
command, no context switch, and it is waiting for whichever task picks it up.

Every todo has a kind, and `iwork todo` asks for one: `--fix` (something is
broken), `--improve` (it works but could be better), `--check` (look at or
verify something later) or `--decide` (a question for the operator). Todos an
older iwork captured have none; `iwork todo kind <id> <kind>` sorts them.

A follow-up that only makes sense once something has happened takes a gate:

```bash
iwork todo --check --after "rent-frontend-v2#2389 deploys" "Look at the staff org page with real data"
iwork todo --improve --after "auth-service#412 merges" "drop the offset fallback"
iwork todo --decide --after 2026-12-24 "renew the trial plans or let them lapse?"
```

`<repo>#<N> merges` waits for that PR to merge; `deploys` (or `is released`,
`ships`) for its merge commit to be in a published GitHub release of the repo;
a date for that day; anything else until someone runs `iwork gate open <id>`.
A waiting todo cannot be queued, and `iwork context` lists it under "Waiting
on" and, once its gate opens, under "Ready follow-ups".

### Pull requests

The server syncs the pull requests that whoever `gh` is logged in as on its
machine opened in the last `IWORK_PR_SYNC_DAYS` days, every
`IWORK_PR_SYNC_INTERVAL`, with their state, checks and review, and links each to
the live task whose branch it was opened from. `gh pr create` in a task links
its PR at once, and `iwork pr <url|owner/repo#N|repo#N>` links any other.
`iwork pr` lists a task's, `iwork pr -p <project>` a project's, `iwork pr sync`
says whether the sync runs and as whom. Without `gh`, or logged out, the sync is
off and says so; nothing else depends on it.

The sync also fetches the open PRs that ask that account for a review and those
it reviewed in the same window. A PR that asks you, is open and is not a draft
is waiting for your review: Now's inbox has a row for it (the oldest request
first) that counts with the PRs needing attention, the Pull requests page
lists them first, and wherever a PR is shown it carries a "your review" badge.
Open PRs you reviewed that no longer ask you show your latest verdict.
`iwork pr --review` lists the waiting ones: repo#N, title, author, since when
it asked, checks and URL. Whose review is waiting is worked out against the `gh`
account of the machine you ask on, so machines on different accounts each see
their own.

The panel lists every PR with one row wherever it appears: the PRs page, Now's
inbox, a task's and a project's page. A row shows the state (draft, open,
merged, closed), the checks (the failing ones by name on hover, the first
linked), the review, "conflicts", "behind base", "in merge queue", "auto-merge
on (squash)", the author, the task that links it and when it last moved. It
says who is on it: the people asked to review, what people last said, the
assignees, and a count of bot reviews with the list on hover: the title on one
line, everything else on a muted line under it that opens on click, the time
and the buttons in columns that line up from row to row. A PR whose base
branch is the head of another open PR in its repo is "stacked on" it and sits
under it; PRs in different repos of one task with the same branch name "pair"
and sit together. The PRs page reads top to bottom: your reviews, then Your open PRs (every
open PR you wrote or a live task of yours links, in one list, those needing you
first, with a "Group by project" switch), those you reviewed, and Recently
merged: what merged in the repos you work in, with who merged it and the
release that holds it once the sync knows. Your own last merged PRs are in a
column beside them.

Its buttons act as the `gh` account of the machine: merge (squash if the repo
allows it, else a merge commit, else rebase), add to the merge queue,
auto-merge on or off, update the branch, ready for review, re-run failed
checks. Each asks first ("Squash and merge rent-api#4508?") and nothing is
sent before the second click; only a PR GitHub calls clean is offered a merge,
and `--admin` is never used. They are the operator's alone: the panel's, not an
agent's. **Settings** (the last item of the sidebar) holds what every machine on
the database shares: the PR window (PRs opened longer ago than this are left
out of the PRs page, the sidebar badge, Now's counter and inbox, each behind an
"older - show" line), how long an unreviewed PR waits before it needs attention,
and which logins to treat as bots, whether Claude (Haiku) classifies finished turns, and
the code reviews: whether they start by themselves for your own PRs and for
colleagues', whether their findings are sent, and how long they wait first (see
[docs/server.md](docs/server.md#code-reviews)).

**What "waiting for you" means.** A turn that ended is not by itself a reason to
interrupt you. Now's "agents waiting" counter, its inbox, the sidebar badges and
the next-waiting key count only the sessions with an open question for you, and
those nothing could explain. The others are shown idle with what they wait on
("waiting on CI (rent-api#4492)", "waiting on review: ekh-anadeainc", "idle ·
reported: ..."); hover says whether that came from the agent, from its PR or was
classified. When a turn ends, in this order: what the agent said (`iwork ask`,
`iwork waiting`); your own input being last (a message or a `!` command); a
classification of the final message by Claude Code running headless with no tools
(Haiku, one call a turn, at most two at once, recorded on the Tools page; the
message is treated as data, and a failure leaves the session waiting as it was);
the task's PRs waiting on CI or review. A question is a row of its own with the
agent's recommendation, listed in the inbox (the first inline, the rest folded)
with any commands it asks you to run, to copy, never run. It stays until it is
answered: the classifier closes the ones your messages answered or the agent's
work settled (two of three, if that is what you answered), the agent runs
`iwork answered`, or you press answered or dismiss. Every open question also has an
answer box in the inbox and on the task page (Enter sends, Shift+Enter breaks the
line; "Use the recommendation" sends "Agreed: ..."): the panel types the answer
into the agent's tmux window as your next message and closes the question once it
is typed, or waits for the end of the agent's turn if it is working. A session
with no tmux window gets a copy button instead. With classification off, your
next prompt closes them as probably answered, listed on the task page for a day.
A session that ended leaves them open, marked, until you close them; `iwork rm`
dismisses them. [docs/server.md](docs/server.md) has the details.

```bash
iwork done t7dc4      # close a captured todo
iwork drop t7dc4      # abandon one
```

Ids are 32-bit, so a collision is not something you should meet. If one ever
happens, `done`/`drop` list the candidates and take `--nth <n>` rather than
refusing.

Decisions carry an id (`d12`) wherever agents see them. One that no longer
holds is changed or withdrawn, never deleted:

```bash
iwork decided --replaces d12 "keyset pagination; cursors broke on deletes"
iwork revoke d12 "the gateway retries for us"
```

The old entry is kept, struck through in the panel and in `LOG.md`, with who
did it, when and why, and agents are no longer shown it. `iwork context` lists
what was revoked or replaced in the last seven days, so an agent that read the
old decision sees that the ground has shifted.

`iwork todos` lists the open todos and where each stands, grouped as in progress
(a task has taken it), queued, waiting (on a gate), ready (its gate opened) and
open: the task's own by default, `-p` the project's, `-a` every project's;
`--kind` and `--state` narrow it.

Todos also feed one work queue, across projects:

```bash
iwork queue                # this project's queue, and what tasks are working on
iwork queue t7dc4 t91ab    # add open todos to it, an agent's or your own
iwork unqueue t7dc4
iwork queue -a             # every project's
```

Queued todos are assigned to a task from the panel (`POST /api/tasks/<task>/todos`).
Its context lists them under "Todos assigned to this task", and those still open
when the task closes go back to the queue, marked as back from it.

### What happens without you asking

Instructions in `CLAUDE.md` only fire if the agent decides to act on them, and
`iwork decided` has no natural moment to fire on — decisions feel like part of the
work, not an event. So most of the paths are hooks instead (installed by
`iwork install-hooks`, which is safe to re-run and only adds what is missing):

| Hook | What it does | Judgement needed |
|---|---|---|
| `SessionStart` | Registers the session with the server, then prints the session template (`task-session` or `master-session`) and `iwork context` as the agent's context | none — the agent cannot start without it |
| `SessionEnd` | Records that the session left, so it stops being listed as live | none — an event, not a judgement |
| `PostToolUse` (Bash) | Logs the PR URL when the command really is `gh pr create` | none — a URL is a fact |
| `PostToolUse` (Write, Edit) | Points out a file written outside every worktree, and where it belongs instead | none — the agent decides what to keep |
| `PreCompact` | Prompts a flush right before the reasoning is discarded | the agent's, but at the right moment |
| `Stop` / `UserPromptSubmit` / `Notification` | tmux window markers, plus the session marker derived from them; the working / waiting state also goes to the server | n/a |

Deliberately absent: anything that *forces* a log entry. A hook that demands one
every session produces filler, and filler degrades the exact log every future
session reads. `PreCompact` says as much to the agent — record nothing if there is
nothing worth keeping.

Outside an iwork task or project workspace every one of these prints nothing and
exits 0, so installing them globally is safe. They exit 0 on failure too: a server
that is down costs a couple of seconds at most and never breaks the session, and
hooks never start it. The one thing they do say is that a session the server
refuses (a CLI and server too far apart, say) has no project memory, and why.

Entries are capped at 800 characters (`IWORK_ENTRY_MAX_CHARS`) and collapsed to
one line. `iwork context` prints them back and the `SessionStart` hook injects them
into every session in the project, so an unbounded entry would follow the project
around for good.

Each entry is one transaction in the server, so agents working in parallel tasks
cannot clobber each other, and capture needs no lock file.

#### What the markers mean

A **window** speaks for one agent, and keeps its marker until that agent moves:
`*feat-x` while it works, `!feat-x` once it wants you.

A **session** speaks for all the agents in it, so its state is not stored — it is
derived from its windows on every hook, and `!` outranks `*`. It is published as
the `@iwork_state` option on the session rather than written into its name:

| `@iwork_state` | Meaning |
|---|---|
| `!` | at least one agent in there is waiting for you |
| `*` | one is working, none is waiting |
| empty | neither — nothing in there wants anything |

That holds for every session iwork owns: the shared `tasks`, each
`projects-<project>` (its master and its tasks counted together), and a `--big`
task's own `tasks-<task>`. Repo windows under `--big` hold an editor rather than
an agent, so they never count. Being derived is what lets it *clear* — a window's marker can
only be replaced by the next event from that same agent, while a session recomputes
from what is actually there. `iwork rm` re-derives it too, so closing the last
waiting task drops the `!` immediately rather than leaving the name lying.

Reading it from an option rather than the name is what keeps session names stable
for everything else — see
[Session state without renaming](#session-state-without-renaming). Everything
inside `iwork` (`list`, `cd`, `claude`, `codex`, `add-repo`, `rm`) matches a
session name with any marker ignored regardless, so a tree marked by an older
version, or by `IWORK_SESSION_MARKERS=on`, keeps working.

### What is stored, and what is read live

The server stores what cannot be derived once a task folder is gone: a task's
branch, its repos, what it was stacked on, which machine its worktrees are on, when
it opened and closed, and every agent session. What is derived stays derived:
`iwork list` and the tmux markers read the filesystem and tmux on every call, as
they always did, so deleting a task folder by hand cannot leave a stale entry in
them.

A session is the server's to judge: each server checks the pids of its own sessions
and ends the ones that died, and a session on a machine that has gone silent is
shown as "machine not reporting" rather than as live.

### Who is working on what

A project that spans a dozen tasks spans a dozen agents, and nothing recorded
which of them was where. `SessionStart` registers the session with the server
before it prints the brief, `SessionEnd` records it leaving, and the other hooks
keep its working / waiting state current:

```bash
iwork project agents
```
```
Agents (live) in project 'auth-rewrite':
  (master)
    session 4b2f6a90-…  pid 42150  tmux pane %120  on studio
    working, last active 1m ago
  feat-refresh-flow
    session 9e8d8f11-…  pid 42164  tmux pane %121  on studio
    idle, last active 12m ago
  feat-token-api
    session c1d195bf-…  pid 42164  tmux pane %153  on studio
    waiting, last active 4m ago
    session 1e0c8e77-…  pid 42164  tmux pane %136  on studio
    working, last active 1m ago
```

Sessions from every machine with work in the project are listed, and each line says
which. A task can hold several agents, so this is task → *many*. The project
[master](#the-master-one-agent-whose-job-is-the-project) is listed as `(master)`
rather than under a task, because it has none — and for the same reason it is not
counted against one.

Everything in a session's record comes from the environment the hook already runs
in (`CLAUDE_CODE_SESSION_ID`, `CLAUDE_PID`, `TMUX_PANE`), plus `transcript_path`
from the payload — pulled out with the same `sed` that reads the event name, so
the hook still needs no JSON parser.

**The session id is not an address.** A session is reached by the name its own
harness gives it, and that name does not derive from the session id — which is
why the tmux pane is recorded too. That is the field a coordinating agent can
match against its list of live sessions to turn a row into something it can
message. Storing the session id alone would produce a registry naming agents
that nothing could reach.

To read what one of them has been saying, `iwork session tail <task|project>`
prints the last 20 messages (`-n` up to 100) of a task's current or latest
session, or of a project's master: user and assistant text only, each clipped to
2000 characters, never tool calls or their output. The header names the session
and its machine, and says which master it picked when a project has several; a
session on another machine is named, not read.

### Joining the listing to something you can message

```bash
iwork project agents --json    # one object per live session
iwork project agents --tsv     # the same fields for awk, cut and fzf
```

Reading the listing tells you who is live. Acting on it means turning a row into
a name your harness will accept, and that is a join: match a row against your own
list of live sessions — on the session id if your harness exposes one, otherwise
on the tmux pane — and message the name that comes back.

The session id is a join key, not an address. `--json` exists so the
[master](#the-master-one-agent-whose-job-is-the-project) can do that join
mechanically instead of by eye; each object has `session`, `task`, `role`, `pid`,
`pane`, `transcript`, `server` (the machine), `state` and `unknown`, which is true
when that machine has stopped reporting and the session may not be live at all.

There is deliberately no `iwork say <task> "..."`. Typing into another agent's
pane is not safe, and iwork already knows it: `open_task_window` refuses to
deliver `-m` into a window that is already open, because the pane may be sitting
at a shell rather than at an agent. The server's session list is better evidence
than that path has — a registered session, a pid the server confirms, a state the
hooks report — but none of it says the pane is at a prompt rather than
mid-tool-call, and a stray Enter into a permission dialog answers it. The join
above goes through the harness, which knows.

**Liveness is checked, never assumed.** A session is a row that said it started;
the server drops the ones that said they were leaving, and ends the ones that never
got the chance by checking the pid. So a killed pane, a crash or a `kill -9` costs
nothing: the row stops being an answer. Pids are reused, so a row can in principle
outlive its session until something inherits its number — the pane exists precisely
so the authoritative live-session list gets the final say.

Reading from the project's workspace itself works without naming the project, which
is where a session coordinating the others would be run:

```bash
cd ~/dev/projects/projects/auth-rewrite
iwork project agents          # the project is read from where you are standing
iwork project show
```

Standing in the project beats `IWORK_PROJECT` for the same reason a task's
marker does: an env var exported once in a shell profile must not quietly redirect
the thing in front of you.

### Culling: how a master tears down its own tasks

`rm` is the operator's, and for a reason worth stating: it destroys worktrees
that may hold uncommitted work in a window nobody is watching, and the
confirmation that would normally catch that is no help against an agent —
`confirm()` reads `/dev/tty`, which a pane running an agent has, so the agent
answers its own prompt.

`iwork cull` is the part a master can be trusted with, and it is trusted for what
it **refuses** rather than for anything it asks:

```bash
iwork cull -n                    # every task, with what would stop each
iwork cull feat-a feat-b         # these two
iwork cull --all                 # every one that is eligible
```

A task goes only when git can give all of it back. It is kept, and the reason
named, when:

- a worktree has **uncommitted changes** (untracked files included)
- the task folder holds a file that **was never committed** — a note written at
  the task root rather than inside a repo
- a directory is **orphaned**, so git cannot say what is in it
- **an agent is working in it** (`*`), since culling takes the window and
  whatever is running in it

Branches survive, exactly as they do under `rm`, so a culled task comes back:

```bash
iwork feat/login-bug --from feat/login-bug -r backend-api
```

A culled task is closed in the server, like a removed one: its log entries, report and
documents stay, and `iwork report <task>` still reads what it found.

**Committed-but-unpushed work is deliberately not a blocker.** The branch still
has those commits once the worktree is gone. An earlier version refused on it,
which sounded careful and was merely wrong — it kept most of a real project's
tasks to protect against a risk that does not exist.

Naming the tasks is the normal way in. A master's tasks are mostly tasks it is
still using, so taking the lot has to be spelled out with `--all`.

### And `rm` itself, from a project directory

`rm` now runs there too — only `-f` is refused:

```bash
iwork rm feat-login-bug       # works; stops dead on anything dirty
iwork rm -f feat-login-bug    # refused from a project directory
```

`-f` is the flag that turns `rm` into something it must never be for an agent: it
drops uncommitted work and skips the confirmation. Refusing it is what actually
protects, since the confirmation never could.

### The master: one agent whose job is the project

```bash
iwork master auth-rewrite            # or bare `iwork master` from inside the project
tmux attach -t projects-auth-rewrite # from a second terminal, or a second client
```

Every other session iwork starts is scoped to one task, one branch, one set of
worktrees, and is told to stay inside them. That is right for the work and wrong
for the shape of the work: what the tasks should be, what order they stack in,
when one is far enough along that the next can branch off it, whether two of them
are converging on the same file. The master is the session for that.

It gets the **first window of the session its project owns** — `projects-claims`
for project `claims` — named after the project, with the tasks it spawns in the
windows behind it. A session per project because a project is the unit you attend
to: attach to it from another terminal or another client and leave it there, move
between the master and its tasks with `prefix + n`, and read one row in the
session list to know whether anything in that project wants you. Started from
outside tmux it builds the session in the background and tells you how to reach
it. `project delete` takes the session with it.

Its cwd is the project's workspace, which is what makes it cheap: the `.iwork/project`
marker there tells every project verb which project it is, so `iwork context`,
`project agents`, `todo` and `decided` all work there with no arguments.

**Stacked PRs are the case it earns its keep on.** `--from` already builds the
chain; nothing knew the chain existed. The master does, because it chose the
split — that task B branched off A, that B's PR targets A's branch rather than
main, that when A merges the rest need rebasing. What it decides goes into the
log as it goes, so the chain survives the session that planned it. The base a
task was stacked on is recorded with the task in the server too, which is what
lets the stack be reconstructed after the task folders are gone.

Standing in the project directory changes three things, so the master never has
to spell them out:

| From the project directory | Why |
|---|---|
| a new task joins that project without `-p` | naming it on every line is one typo from an orphan task |
| tasks are created detached | otherwise spawning one calls `switch-client` and moves your client off the master's own window |
| `rm` and `project delete` refuse | they destroy worktrees and memory, and that stays yours |

The last one is a guardrail rather than a sandbox — `cd` out and it is gone. It
is there to catch the accident. The reason it cannot rely on the usual
confirmation is that `confirm()` reads `/dev/tty`, which a tmux pane running an
agent has: the prompt would be answered by the agent it was meant to stop.

**The master's instructions come from the `SessionStart` hook.** The workspace
does hold a generated `CLAUDE.md` / `AGENTS.md`, but it only says whose workspace
this is and where the memory lives. What a master is, and which commands are its
own, arrive through the hook, rendered from the `master-session` template (a task
agent gets `task-session` instead), so the role never reaches a task agent: tasks
do not run in the workspace. The cost is that `install-hooks` is not optional here:
without it the master comes up as an ordinary agent in a folder with only a marker
in it, and says so rather than looking fine.

`project agents` lists it as `(master)`, so anyone can see whether a coordinator is
live. It is not counted against any task: its session has no task, by definition.

**One master, by launch.** A project has one master, and the server knows which
session it is. Only `iwork master`, `resurrect` and the panel start one: they
hand the agent `IWORK_MASTER_OF=<project>`, and the hook registers a session as
the master only with it. Any other session in the workspace (a `claude` you
opened there by hand) is a plain project session: listed, told so when it
starts, never treated as the master. A second master while one is live is
refused the same way. `iwork master` is safe to run again: it focuses the live
master, or says which machine it runs on, instead of starting another.
`iwork master --take-over` retires the live one (it keeps running, no longer the
master) and starts a new one. Tasks are told the master by its session, from the
server. Now's inbox asks for a master where a project's tasks run without one,
with a Start button. The master starts as the master type on the panel's Agents
page says: its model, effort and instructions.

### Planning a feature

```bash
iwork plan new "Tenant self-service move-out" -p claims
iwork plan lead p1 -m "Tenants want to give notice without calling us"
```

A feature that spans repos is easier to build once it is written down: why it
exists, how things work today and how they will, the stories of each actor it
touches with acceptance criteria an agent can check, and the steps that will
build it, each with its own brief, definition of done and dependencies. A plan
holds that, in the server, and a plan's **lead** writes it with you.

The lead is a Claude session in the project's workspace, in its own window
(`plan-<id>`) or held by iwork, beside the master but never the master: the
master is busy running tasks, and the lead is told not to involve it. It adds
stories, criteria and steps with `iwork plan`, and records its decisions and
open questions with `iwork decided` and `iwork todo --decide`, which are filed
under the plan. `iwork plan show` prints it all, with a "Ready to execute?"
check: every story has criteria, no open question or todo blocks a step, and
every step has a brief, a definition of done and its dependencies.

The design is structured, in the shapes a code review's overview uses, so the
plan's page draws it with the review's components and a review of what was
built can later be set beside it:

```bash
iwork plan model field Invoice state --type text --choices "draft|paid" --repo rent-api
iwork plan flow step "Pay an invoice" "Tenant pays" --repo web --gate flag
iwork plan behaviour add --before "pays by transfer" --after "pays by card"
iwork plan repo add finance-frontend --effect works "reads the invoice state"
iwork plan claim add --holds some --actual "old invoices have one" --source "plan analyzer" "Invoices have no state"
iwork plan artifact add "<url>" --title "Pay an invoice" --covers 2,3 --flow "Pay an invoice"
```

Each is also written whole as JSON with `put -f -` (`iwork plan -h` shows the
shapes). Prose sections stay for what has no shape: why, today, risk,
prior-art and dod, and data-model, behaviour, contracts and flows as notes on
what the design cannot hold. `iwork plan summary` sets the one line that
opens the page.

A design the lead made as a Claude artifact, from the plan and the project's
design system, is recorded with `iwork plan artifact add`: its link, and the
stories and flows it shows, which must be in the plan. The Design tab opens with
a Designs row of cards, and each story row and flow heading it covers carries a
small "design" chip that opens it in a new tab. An artifact is private to you
until you share it from Claude.

The plan's page puts what needs you first: the summary, counts, the ready
check, and **Needs your decision**, the open questions with the lead's
recommendation and the steps each one blocks, answered from there to the lead.
Tabs hold the rest, compact until opened: the design, stories by actor, steps
with their dependencies as chips, decisions one line each, the sections as an
outline, and the consults. The tab is in the address, so a link or a refresh
keeps it.

A plan is made from a **plan template** (`--template <slug>`; the panel's
Agents page lists, edits and makes them): the agent type the lead runs as,
extra instructions for it, and the companions it may consult, each with a cap
of consults per plan. The default is a lead plus a **plan analyzer**, a
read-only companion on Opus that checks the plan's claims about today against
the code, whether the approach is feasible, and gaps, contradictions and
missing steps, answering holds, does not hold or unclear for each, with
file:line evidence. Its instructions are its agent type's, so you edit them
like any other. The lead asks it with `iwork consult plan-analyzer "<what to
check>"`, as a task's agent asks its companions; each consult starts the
companion afresh with the plan, its sections and the code its steps name, and
is shown on the plan's page and the Consult log. A template can make the ready
check wait until a named companion has reviewed the plan as it is now; the
default waits on the analyzer, so a change after its answer needs another
consult.

Diagrams in a plan's sections or any document, in a block fenced as
`mermaid`, are drawn on the page by a copy of Mermaid that iworkd serves
itself; a page without one does not load it.

In the panel, New offers a task, a project or a plan; a plan takes a title, a
project (an existing one, or a new name), a template and a first message to the
lead, and lands on the plan's page. A project page lists its open plans, and the
master's context names them. One lead per plan: `iwork plan lead` again
focuses the one running. Turning an approved plan into tasks comes later.

### Reaching a master from your phone

```bash
# ~/.config/iwork/config
IWORK_MASTER_REMOTE_CONTROL=on
```

With this on, `iwork master` starts claude with `--remote-control "<project> (master)"`,
so the project's master shows up in the Claude apps under that name and can be
steered from there as well as from tmux. `resurrect` and `update-agents` carry
the flag into the command they restart a master with; without that, the first
restart would quietly drop it off the phone, which is exactly when nobody is at
the terminal to notice.

A restart follows the config as it is now, not how the master was started: a
master started with the setting only in the environment comes back without it,
and turning it on in the config adds it to masters that never had it. A
hand-made project directory whose name starts with `=` or `-`, or holds control
characters, gets no Remote Control (with a warning): those names cannot be typed
into a shell safely.

Only masters get it. A project is the thing you steer from a phone, and its
tasks are reached through its master — a dozen task sessions in the app would
bury the one that matters. Only claude, because the flag is claude's.

### Talking to the tasks

A master that can only watch is a dashboard. Directing a task is done with Claude
Code's own session messaging, not with anything iwork adds — iwork's job is to
tell you *which* session is which:

1. `ListAgents` — every live session, the name it answers to, whether it is idle
   or working, and its tmux pane
2. `iwork project agents --json` — the pane for each task in this project
3. pair on the pane, then `SendMessage` to the name
4. `ListAgents` again — that session should have flipped to working

```
iwork          session 1e0c8e77-…                        tmux pane %136
the harness    feat-project-memory-9c [1e0c8e] · idle ·  tmux tasks:@55.%136
```

Pair on the **pane**: it is recorded on both sides, matches exactly, and is the
only key that separates two agents working in the same task. The short id beside
the name is a prefix of `CLAUDE_CODE_SESSION_ID`, so it confirms a pairing, and
it is what a harness wants when two sessions share a name. Step 4 is not
ceremony — an agent that is idle looks exactly like one that got your message and
ignored it.

Most agents are idle most of the time. One that has finished its turn is sitting
at its prompt waiting to be spoken to, and nothing else will start it again — no
hook fires there until something prompts it.

**For a task with no session running, don't message — start one**, with the
instruction as its first prompt:

```bash
iwork --detach -m "rebase onto feat-zero, the shape changed" claude feat-token-api
```

**For anything that should outlive the conversation, use the log.** `iwork
decided` and `iwork todo` are read by every session on the way in, which is a
guarantee no message queue offers. iwork briefly had one — `say`/`reply`/`inbox`,
delivered by the hooks — and it was cut
before it shipped. Every case it covered was already covered better: a live agent
by `SendMessage`, one that is not running by `claude -m`, and anything durable by
the project log it duplicated.

### Joining work already in flight

```bash
iwork project add auth-rewrite feat-existing-task    # attach a task that exists
iwork project rm  auth-rewrite feat-existing-task    # detach; memory kept
iwork project list
iwork project delete -f  auth-rewrite                # deletes the memory, asks first
iwork project delete -rf auth-rewrite                # and every task still attached
```

#### Turning a task into a project

A task that started as one long session sometimes turns out to be a project's
worth of work. `project from-task` makes its live session the project's master
without ending the conversation, so what it knows stays in its context while it
starts the rest as parallel tasks:

```bash
iwork project from-task feat-big --name big-rewrite   # a new project
iwork project from-task feat-big -p auth-rewrite      # or one that exists
iwork project from-task feat-big                      # a task already in one
```

The task joins the project as with `project add` (markers, workspace). Its one
live Claude Code session becomes the master (`--session <id>` picks one of
several; Codex sessions and plan leads cannot), retiring a live master the way
the panel's Make master does, and is told so, and to write the task a handoff
with `iwork handoff --task -f <file>` before anything else. The task's open
todos become plain open todos of the project, for the master to queue (a line
in the log says how many); its decisions, documents, PRs and log stay with it,
and open questions stay with the session. The session still runs in the task
folder and its tmux window stays where it is: on every compaction, `/clear` or
resume it is registered as the master again, and the iwork commands it runs
there act for the project (`--task`, `brief` and `report` still reach the
task). Any other session there, another project's master included, acts for
the task as before. While the master runs there, `rm`, `archive`, `cull` and
`project rm` leave the task alone and say why: retire the master, or move it
out, first (when the server cannot say, they leave it alone too, unless it is
down). Archiving or deleting the whole project takes the master with it.
Once it has moved out of the task's window, start a fresh agent on the task
the usual way (`iwork claude feat-big`) and point it at the handoff. It is
the operator's: an agent is refused. The task page in the panel has the same,
as Turn into a project.

#### Deleting a project that still has tasks

`delete` refuses while anything is attached, because the memory it destroys is
the one thing in iwork that cannot be rebuilt from git. `-r` takes them with it:

```
This deletes project 'auth-rewrite' from iwork, for every machine:
  its brief, log, todos, notes, handoffs, every task's brief and report,
  and its workspace ~/dev/projects/projects/auth-rewrite

and these tasks, with every worktree in them:
  - feat-token-api
  - feat-session-store  (HOLDS UNCOMMITTED WORK, which -f drops)

Branches are kept, as always, so a task here comes back with
'iwork <branch> --from <branch>'. The project's memory does not.
```

Both halves have to be spelled out — `-r` without `-f` is still refused, and `-f`
without `-r` still stops at the attached tasks. Every task is named one per line
before anything happens, and one holding uncommitted work is called out, since
`-f` is what drops it. The confirmation says so too.

Tasks go first. Their branches survive exactly as under `rm`, so the worktrees are
re-creatable; the memory is not, which is the whole reason this is gated twice.

A task belongs to exactly one project. Attaching it to a second one refuses rather
than silently relinking, which would leave its history stranded in the first.
`iwork park <task> -p <project>` works too.

The task name can be left out. `project add`, `project rm` and `add-repo` act on
the task whose directory you are standing in — the same inference `iwork todo`
uses, so it works from any depth inside a worktree:

```bash
cd ~/dev/projects/tasks/feat-oops/backend-api
iwork project add auth-refactor      # this task joins the project
iwork add-repo -r shared-lib         # this task gains a repo
iwork project rm                     # detaches it again; project read from the task's marker
```

`iwork rm` is deliberately excluded: it destroys worktrees, so it wants
`--current` spelled out rather than treating a bare `iwork rm` as "this one".

One caveat when retrofitting: `project add` needs a task the iwork server knows.
A task folder from an older iwork is registered by `iwork migrate` first.

### When a task's repos are on different branches

A task is meant to be one branch across several repos, and `add-repo` reads that
branch off the worktrees already there. Nothing enforces it, though — an agent
can commit a worktree onto a branch of its own — and once the repos disagree
there is no single branch for a new worktree to follow:

```
Error: task 'feat-claims' has worktrees on more than one branch, so there is no
  single branch to follow:

    accounting-api    feat/claim-case-queue
    rent-api          feat/org-claim-case-queue
    rent-frontend-v2  feat/claims-feedback

  Pick one for the new worktree, or name another:
    iwork add-repo feat-claims -b <branch> -r email-templates
```

`-b` names the branch instead of deriving it:

```bash
iwork add-repo feat-claims -b feat/org-claim-case-queue -r email-templates
iwork add-repo feat-claims -b feat/something-new -r email-templates
```

The branch need not be one the task is already on — `-b` is equally the way to
bring a repo in on a branch of its own, which is how a task ends up mixed in the
first place. It applies to `add-repo` only; when creating a task the branch is
the first argument.

`project add` is not affected: attaching a task does not read its branch.

`add-repo` records the new repos with the server and re-renders the task's
`CLAUDE.md` / `AGENTS.md`, so the repo list there stays right. Only the marked
block is rewritten; anything else you put in those files stays where it was.

`iwork project cat <path>` prints a document, or `LOG.md`, `TODO.md`,
`history.tsv` or `agents.tsv` as views the server renders from the log, todos and
events. They are read-only; `iwork search` is the way to look for something.

## The iwork server: one store, and a control panel

Everything projects and tasks know lives in **iworkd**, a small Go server backed by
SQLite. There is one per machine, and the `iwork` CLI talks only to its own, over
HTTP on localhost (`127.0.0.1:7420`). It also serves a web panel: every project,
live task, agent (working or waiting for you), todo, decision and document,
updating as agents write, and a form that starts a task on this machine. The panel
never reloads a page: links swap only the main section, and every button and form
posts in the background and redraws what it changed.

```bash
iwork server build       # go build into server/iworkd; needs Go, SQLite is compiled in
iwork server install     # start at login (launchd on macOS, systemd on Linux)
iwork server status
open "$(iwork server url)"
```

Any command that needs the server starts it if it is down; the hooks never do
(`IWORK_SERVER_AUTOSTART`). `start`, `stop` and `restart` are there for when you
want to do it yourself; once `install` has set up a service, they go through
launchd or systemd and an autostart asks the service instead of starting a
second iworkd. `rename <name>` sets what this machine is called in the panel.

The data is one SQLite file, `~/.local/share/iwork/iwork.db` (`IWORK_SERVER_DB`),
with `iwork.db-wal` and `iwork.db-shm` beside it while the server runs; they belong
to it. It survives restarts and crashes; a power cut can lose the last second of
writes, not the database. Nothing backs it up for you apart from a copy before each
schema upgrade, so make sure your own backups cover `~/.local/share`. For a copy,
use `iwork export <new-directory>`, which writes plain files anyone can read, or
`sqlite3 iwork.db .backup`.

To move it, stop the server, move all three files together, and point iwork at the
new place, while no agent is running iwork commands (one would start the server
again on the old path). `iwork server install` writes the path into the login
service, so run it again if you installed one; without one, the next command that
needs the server starts it on the new path:

```bash
iwork server stop       # through launchd or systemd, if 'server install' set one up
mv ~/.local/share/iwork/iwork.db* /new/place/
iwork config set IWORK_SERVER_DB /new/place/iwork.db
iwork server install    # only if it starts at login
```

Never put the database on a network drive or a synced folder: SQLite's locking
does not hold there, and iworkd refuses to open a database on a network filesystem
it can detect.

Each server registers itself in the database, and every project, task and agent
session records the machine that made it. The panel shows which machine each task's
worktrees and each agent are on. Several machines sharing one database is the
planned next step and is not built yet: it means swapping the file for libSQL, and
the schema and the change log are already shaped for it. See
[docs/server.md](docs/server.md#storage).

By default iworkd answers only on localhost, and anyone who can reach localhost on
the machine can use it. On a machine shared with other users, set
`IWORK_SERVER_TOKEN`.

### What agents are given

The text in a task's or project's `CLAUDE.md` / `AGENTS.md`, and what a session is
told as it starts, is rendered by the server from six templates, so every
machine gives its agents the same words: `task-context`, `project-context`,
`task-session`, `master-session` and `agent-guide` (what `iwork guide` prints); a
seventh, `turn-classifier`, is the prompt that sorts a finished turn.
The defaults are compiled in. Edit one in the panel or with
`iwork template set <name> -f <file>`, go back with `iwork template reset <name>`,
and rewrite existing folders afterwards with `iwork refresh-context --all`.
Only the marked block in those files is rewritten; anything else in them stays.

Who the agent is comes from the agent types on the panel's Agents page: a task's
template names the type it runs as, whose instructions the templates render as
its role, and the master type does the same for masters. See
[docs/server.md](docs/server.md#agent-types-and-task-templates).

### Longer writing

Agents have somewhere to put longer writing other than loose files in a task
folder. Those files used to block `cull` and vanished with the worktrees.

```bash
iwork doc put notes/design.md -f design.md    # any file, kept with the project
iwork report -f report.md                     # this task's findings
iwork handoff -f handoff.md                   # a master's handoff; 'iwork context' names the newest
iwork feat/x -r api --brief brief.md          # a task whose brief is waiting for its agent
iwork brief                                   # ...which reads it here
iwork feat/x -r api --brief-from <id>         # the same, from a brief the server holds (how the panel starts tasks)
```

A document is replaced whole and the server keeps every earlier version.

### Moving over from an older iwork

Before the server, a project's memory was files in `IWORK_PROJECTS_DIR` (`LOG.md`,
`TODO.md`, `history.tsv`, `agents.tsv`, `PROJECT.md`, `notes/`), and a task was tied
to its project by a `.project` symlink. Until a project is moved in, commands that
touch it say so and name `iwork migrate`.

```bash
iwork server build       # once
iwork migrate --dry-run  # what would be imported; reads only
iwork migrate            # import, register every task, verify, move the old files aside
```

Agents can keep running while it runs. The first `iwork` command each one makes
afterwards uses the server; nothing needs restarting. Re-run `iwork install-hooks`
once to add the hook that points out stray files. Everything is verified against
the files first, and nothing is deleted: the old files go to
`IWORK_PROJECTS_DIR/.before-server-<time>-<pid>/`, along with a copy of every
`CLAUDE.md` / `AGENTS.md` the old iwork wrote before it is replaced. One you wrote
yourself stays where it is and gains the server's marked block. It is safe to run
again, and `-p <project>` limits a run to the projects named. `migrate` runs on
the machine that holds the database. [docs/migrate.md](docs/migrate.md) has the
details.

### Upgrades

Several releases can meet one database. A newer iworkd upgrades the schema when it
opens the database, after copying the file to `iwork.db.bak-v<N>-<time>`. A CLI
and a server too far apart each say which one to update ("update iwork", or
restart the server after a build).

- [docs/server.md](docs/server.md): running iworkd, the panel, security, upgrades, and the API
- [docs/agents.md](docs/agents.md): the guide to hand an agent working in iwork (`iwork guide`)
- [docs/migrate.md](docs/migrate.md): moving an older iwork's projects in, and back out

## Skills from the worktrees

Claude Code loads a project's skills from the directory the session is rooted in.
An iwork task is rooted **above** its worktrees, so a skill defined in one of them
was simply out of scope for the agent iwork starts:

```
tasks/feat-login/          <- the session is rooted here
├── backend-api/
│   └── .claude/skills/    <- never loaded
└── frontend/
    └── .claude/skills/    <- never loaded
```

The failure is quiet and reads like the wrong thing. A repo's `AGENTS.md` saying
*"invoke the translator-skill before calling a task complete"* is not being
ignored — it cannot be followed, and `Skill(translator-skill)` answers
`Unknown skill`, which looks like the skill is broken rather than out of reach.

So a task now gets a `.claude/skills/` of its own, holding a link to every skill
in every worktree:

```
tasks/feat-login/.claude/skills/
├── db-migrations      -> ../../backend-api/.claude/skills/db-migrations
└── translator-skill   -> ../../frontend/.claude/skills/translator-skill
```

It is rebuilt whenever iwork starts an agent for the task, so a repo that gains
or drops a skill is picked up without anything being re-created. Only links iwork
made are replaced — a directory you put there by hand is yours and stays.

### Healing tasks that already exist

Linking happens whenever iwork starts an agent, which only ever fixes the task
you are about to work in. A tree full of tasks made before this existed would
each wait their turn, and one you never reopen would wait forever. `iwork skills`
walks the whole tasks directory instead — the same list `iwork list` prints:

```bash
iwork skills -n     # what it would link, per task
iwork skills        # do it
iwork skills feat-login-bug   # just this one
```

```
feat-claims-milestone-5   35 skill(s)
    'code-review-skill' comes from more than one repo -> <repo>-code-review-skill
feat-guarantee-redesign   35 skill(s)
feat-photo-write-path     7 skill(s)
mobile-listing-real-estate  -
```

It is idempotent, so running it on a healthy tree changes nothing.

### When two repos define the same skill

This is the case worth being careful about. If `backend-api` and `frontend` both
define `code-review-skill`, they are different skills with the same name, and
linking either one under the bare name would hand the agent the wrong repo's
rules **without saying so** — worse than the unknown-skill error it replaces,
because it looks like it worked.

Both are linked with their repo in front instead, and no bare name is invented:

```
backend-api-code-review-skill   -> backend-api/.claude/skills/code-review-skill
frontend-code-review-skill      -> frontend/.claude/skills/code-review-skill
```

iwork says which names this happened to. `code-review-skill` on its own stays
unknown, which is the honest answer: there are two, and only you know which one
the change in front of you needs.

### The limit

This fixes sessions rooted at the task, which is where `iwork` starts them. A
session you start by hand *inside* a worktree is rooted there and sees that
repo's skills only — the same as any ordinary checkout. Run agents from the task
root and everything is in scope.

## Which CLI a task runs

iwork ran `claude`, and only `claude`. `iwork codex <task>` could open a task
that already existed, but nothing could create one — so a codex task was a thing
you could not get to:

```
$ iwork codex review/vignirs-prs -r accounting-api finance-frontend
Error: folder 'review/vignirs-prs' must be a direct child of ~/dev/projects/tasks
```

Two separate problems in one line: `codex <task>` opens an existing task rather
than creating one, and the task argument was being read as a folder name when it
was written as a branch.

### The default, and the exceptions

```sh
IWORK_AGENT=claude              # what a new task starts
IWORK_AGENT_ARGS_CLAUDE=        # handed to it on every start
IWORK_AGENT_ARGS_CODEX=
```

`--agent <cli>` overrides the default for one invocation:

```bash
iwork --agent codex review/vignirs-prs -r accounting-api finance-frontend
```

A flag you always want belongs in the config rather than in your fingers:

```sh
IWORK_AGENT_ARGS_CODEX="--full-auto"
```

`--model <model>` and `--effort <low|medium|high|xhigh|max>` are for the one
agent an invocation starts. They replace any `--model` or `--effort` in
`IWORK_AGENT_ARGS_<CLI>` for that run and change nothing afterwards; the rest
of the params stay:

```bash
iwork --detach --model claude-opus-5-5 --effort high fix/login -r auth-service
iwork --agent codex --model gpt-5-codex --effort high review/x -r api   # -c model_reasoning_effort=high
```

codex takes the effort as `-c model_reasoning_effort=<level>`, and `max` goes to
it as `xhigh`.

iwork knows `claude` and `codex`; anything else is refused by name rather than
failing later with whatever that binary says about arguments it did not expect.

A **first prompt** is shaped for the CLI it goes to — `claude` reads it after a
`--`, `codex` takes it as its argument. That is iwork's job to know, not yours,
so `-m` works the same either way:

```bash
iwork --agent codex fix/login -r auth-service -m 'Sentry AUTH-42: why does login 500?'
```

A project's **master is always claude**, whatever `IWORK_AGENT` says: its brief
arrives through the Claude `SessionStart` hook, and nothing else reads it.

### Task templates

```bash
iwork --template accounting-work fix/ledger -r accounting-api
```

A task starts from a template, edited on the panel's Agents page: the agent
type it runs as (its executor: CLI, model, effort and instructions) and the
companions it may consult or needs a sign-off from. Without `--template` a task
gets its project's own template, else the default for tasks in a project, or
for tasks outside any; the built-in Default is the executor tasks have always
had, on the config's CLI, model and effort. `--agent`, `--model` and `--effort`
still win for one run. The task records its template; `iwork context` names it
and gives the executor's instructions as the agent's role. The New task form and
the assistant's proposals pick a template too.

### Naming a task the way you created it

A task folder is its branch with the slashes flattened — `feat/login-bug`
becomes `feat-login-bug`. That mapping was only ever applied in one direction,
so typing the name you created the task with got you "must be a direct child",
which is true and explains nothing. Both spellings work now:

```bash
iwork codex feat/login-bug      # the branch
iwork codex feat-login-bug      # the folder
```

And when a name really has nowhere to go, the error says what the folder for it
would have been called.

## Branch tracking

A task branch is created from `origin/main` (or whatever `origin/HEAD` points at),
but **without** an upstream. Git's default would make `origin/main` the upstream of
the new branch, so every `git status` and shell prompt would report the branch as
ahead of — and behind — a branch it has nothing to do with, before it has ever been
pushed:

```
## feat/login-bug...origin/main [ahead 1]     # git's default
## feat/login-bug                             # what iwork creates
```

The branch still *starts* from the base branch; only the upstream link is skipped.
Push as usual when you're ready, and that sets a real upstream:

```bash
git push -u origin HEAD        # -> origin/feat/login-bug
```

Worktrees created before this change still carry the old upstream. Clear it from
inside the worktree:

```bash
git branch --unset-upstream
```

## Repo groups: a name for a combination you keep typing

A task usually spans the same few repos. Naming them every time is the part that
gets old:

```bash
iwork feat/claims-x -r rent-api accounting-api contracts-api
iwork feat/claims-y -r rent-api accounting-api contracts-api
```

Give the combination a name:

```bash
iwork config group set claims rent-api accounting-api contracts-api
iwork config group set rent-stack rent-api rent-frontend-v2
```

which writes it to `~/.config/iwork/config`, where you can equally put it by
hand:

```sh
IWORK_REPO_GROUP_CLAIMS="rent-api accounting-api contracts-api"
IWORK_REPO_GROUP_RENT_STACK="rent-api rent-frontend-v2"
```

```bash
iwork feat/claims-x -r @claims                   # the three of them
iwork feat/claims-x -r @claims email-templates   # and one more
iwork add-repo feat-claims-x -r @rent-stack      # into a task that exists
```

One variable per group rather than one list of all of them: it reads as config
rather than as a format, and it is the same shape as `IWORK_AGENT_ARGS_<CLI>`.
A group name with a dash maps the obvious way — `@rent-stack` is
`IWORK_REPO_GROUP_RENT_STACK`.

### Why the `@`

A group and a repo are allowed to share a name. Without the sigil, whichever
happened to exist would quietly decide what you meant — and the day you add a
repo called `claims`, every task you make with `-r claims` silently changes
shape. `@` says which you meant, always.

An unknown group is refused with the variable to set **and the groups you do
have**, which is the thing you actually want when you have mistyped one:

```
Error: no repo group 'claim'. Define it in ~/.config/iwork/config:
  IWORK_REPO_GROUP_CLAIM="repo-one repo-two"
  Groups you have defined: claims rent-stack
```

### Overlap is not an error

Repeats are dropped, so `-r @claims rent-api` is the group plus anything it did
not already include.

`add-repo` now **skips a repo the task already has** and says which, rather than
failing outright:

```
  rent-api: already in this task, left alone
  -> accounting-api (branch: feat/claims-x, from origin/main)
```

Before groups that case was a rare typo. With them it is ordinary — `-r @claims`
into a task already holding one of the three — and dying on it would mean the
shorthand breaks the second time you use it.

Groups complete alongside repos, so `-r @<tab>` offers them.

## Stacking a task on earlier work

By default a task branches from `origin/main`. `--from` starts it from earlier
work instead — another task, or any branch:

```bash
iwork feat/step-two --from feat-step-one -r backend-api frontend
iwork --from feat-step-one feat/step-two -r backend-api      # also fine, leading
iwork add-repo feat-step-two --from feat-step-one -r shared-lib
```

Per repo, iwork uses the first of these that exists and reports which base each
repo got:

1. the branch checked out in that repo's worktree in the named task
2. a local branch of that name
3. `origin/<name>`
4. anything else git resolves there — `origin/x` spelled out, a tag, a SHA

So the base needs **no worktree and no live task**. `rm` keeps branches, so a task
you have already torn down still works as a base, and so does an ordinary branch
you never made a task for:

```bash
iwork feat/next --from feat/step-one -r api     # branch of a deleted task
iwork feat/next --from spike/local -r api       # plain local branch
iwork feat/next --from release/2026 -r web      # remote-only branch
iwork feat/next --from v1.2.3 -r api            # tag
```

A stacked task can be wider than its base. Repos the base doesn't cover fall back
to their own base branch and say so:

```
Warning: shared: nothing named 'feat-step-one' here; using the repo's base branch instead
  -> api (branch: feat/step-two, from feat/step-one)
  -> web (branch: feat/step-two, from feat/step-one)
  -> shared (branch: feat/step-two, from origin/main)
```

If the base task has uncommitted changes, the new branch starts from its last
commit — iwork warns rather than guessing what you meant.

Two things to know:

- **The stack does not track.** Branching is a one-time starting point: if the base
  branch gains commits later, stacked tasks don't follow. Rebase yourself
  (`git rebase feat/step-one`) if you need to catch up.
- **Agents are told.** A stacked task's `CLAUDE.md`/`AGENTS.md` says what it was
  branched from, so the agent knows that work is already in its history and
  shouldn't be built again. The server records the base with the task and the
  default `task-context` template prints it; if you edit that template, keep
  the `.Task.Base` line (see [What agents are given](#what-agents-are-given)).
  Tasks without `--from` say nothing about a base.

## Starting the agent with a prompt

`-m` (`--message`) hands the agent its first prompt, so the task is already
working by the time you look at it — no waiting for the worktrees, the tmux
window and the context files before you can type:

```bash
iwork fix/login-500 -r auth-service -m 'Look at Sentry AUTH-42 and assess what is going wrong'
```

The message is passed to `claude` (or `codex`) as its initial prompt, so the
agent reads the generated `CLAUDE.md` and goes straight to work. It applies
wherever iwork starts an agent itself — creation, `park`, and `claude`/`codex`
on a task whose window is not already open:

```bash
iwork -m 'write up what changed here' park task-billing-followup
iwork -m 'continue the refactor' claude feat-login-bug   # if the window is closed
```

`-m` never types into an agent that is already running: that pane may have been
left at a shell, where free text would run as a command. When there is nothing
to start — the window or session is already open, `--no-tmux` is in play, or the
subcommand starts no agent at all — iwork says the message was not delivered
rather than dropping it silently:

```
Warning: -m was not delivered: an agent is already open in tmux window 'feat-login-bug'
```

Pair it with `--detach` (or its short form `-d`) to fire a task off and carry on
with what you were doing:

```bash
iwork fix/login-500 -r auth-service -m 'Look at Sentry AUTH-42' -d
```

Flags read in any position on a create or `add-repo` line — before the branch
name, or after the repo list — so the message can go wherever it reads best:

```bash
iwork -d -m 'triage this' fix/login-500 -r auth-service   # same thing
```

## Detached mode

`--detach` spins a task up without dragging you to it. The window is still
created and the agent still starts in it — your client just stays where it is:

```bash
iwork --detach feat/login-bug -r backend-api frontend   # create, stay put
iwork --detach claude feat-login-bug                    # start an agent, stay put
iwork --detach park task-billing-followup               # park, stay put
iwork -d feat/login-bug -r backend-api                  # -d is the short form
```

Useful when you want an agent chewing on something while you keep working, and
for scripting: because nothing needs a client to switch, `--detach` also works
from **outside** tmux, creating whichever session the task belongs in
([which one](#which-session-holds-what)) in the background.

Pick the task up whenever you like with `iwork cd <task>`, or watch it from
`iwork list` — the `*` / `!` markers report whether the agent is busy or waiting
for you. Set `IWORK_DETACH=1` in your config to make this the default.

## Which session holds what

A task's window goes where its **project** says, not where it was created from:

```
session tasks                     tasks that belong to no project
|- window "feat-login-bug"        claude | shell
'- window "chore-bump-deps"

session projects-claims           one per project
|- window "claims"                the master, always the first window
|- window "feat-response"         a task of that project
'- window "feat-askilnadur"       another

session tasks-feat-big-thing      a --big task owns a whole session
|- window "feat-big-thing"        the agent
'- window "backend-api"           one per repo: nvim | shell
```

Before this, every task went into `tasks` — so a master spawning five of them
buried the two you were working on yourself. Now the shared session means one
thing: **tasks that belong to no project.**

The rule is a function of the task, which is what keeps it predictable:

- `iwork feat/x -r backend -p claims` lands in `projects-claims` whether you
  typed it or its master did. Who created it is not part of the address.
- `iwork project add claims feat-x` on a task that is already running **moves its
  window** into the project's session, and `project rm` moves it back out. The
  session is created if it is not there yet, and destroyed by tmux when its last
  window leaves.
- `cd`, `claude`, `codex`, `list` and `rm` look for a task's window in its own
  session, then its project's, then the shared one — and then across every
  session iwork owns, so a window that has drifted is still found rather than
  duplicated.
- `--big` still wins: a task with its own session keeps it, project or no
  project.

### Moving an existing setup over

Nothing in the server or on disk changes: the projects, the tasks and their
folders are untouched by this. The only thing that
drifts is live tmux windows, and one command per project settles it:

```bash
iwork master claims     # the project's own session, assembled
```

That does two things, and says so line by line:

- **Adopts a master left in the old shared `projects` session.** That window is
  the real master — an agent already holding the project's brief — so it is moved
  into `projects-claims` as the first window rather than left behind for a second
  master to duplicate. The old `projects` session disappears once its last window
  leaves, which is tmux's rule, not iwork's.
- **Gathers the project's tasks** out of the shared session into
  `projects-claims`. Tasks belonging to no project are left alone.

Neither is migration-only: gathering repairs any later drift the same way, and
both are no-ops once every window is where it belongs — so re-running `iwork
master` is always safe. To move a single task's window instead, re-run `iwork
project add <project> <task>` on a task that is already attached.

Two things it deliberately does not do. It never moves **the window you are
looking at** — that would make your client jump to whatever was left behind — and
it never touches a `--big` task, which owns its session by design. Nothing needs
doing for the windows it skips: every lookup searches the project's session, the
shared one, and then everywhere else iwork owns, so a window that stays put is
still found rather than duplicated.

## Big tasks: a session per task

One window is thin for a task spanning four repos. `--big` gives the task a whole
tmux session instead, named `<tmux-session>-<task>` — `tasks-feat-x` by default,
so all of them sort and grep together:

```bash
iwork --big feat/big-thing -r backend-api frontend shared-lib admin
```

```
session tasks-feat-big-thing
├── window "feat-big-thing"   claude | shell          — at the task root
├── window "admin"            nvim . | shell          — inside tasks/…/admin
├── window "backend-api"      nvim . | shell
├── window "frontend"         nvim . | shell
└── window "shared-lib"       nvim . | shell
```

The editor is `IWORK_EDITOR` (default `nvim`), run as a command line with the
worktree appended — so `IWORK_EDITOR="code -n"` or `IWORK_EDITOR=hx` both work.
You land on the agent window; the repo windows are built behind it.

How it fits with everything else:

- **The agent window keeps the task name**, so the Claude Code status hooks still
  rename it `*task` / `!task`, and `iwork list` reports it — tagged `(session)` so
  you can see which tasks own one.
- **The session's state is published too**, as `@iwork_state` on the session —
  the session list (`prefix + s`) shows names and nothing else, so a task that
  owns a session would otherwise be the one place the state did not reach. See
  [Session state without renaming](#session-state-without-renaming). Everything
  that looks a session up by name (`cd`, `claude`, `codex`, `add-repo`, `rm`,
  `list`) tolerates a marker regardless, so an older marked tree keeps working.
- **`cd`, `claude`, `codex`** find a task wherever its window is — its own
  session, its project's, or the shared one — whether or not you pass `--big`
  again.
- **`add-repo`** adds a window for the new repo to a live session.
- **`rm`** kills the whole session, and says so before it does — anything unsaved
  in those editors goes with it.
- **`--big --detach`** builds the session without moving you into it, and works
  from outside tmux entirely.

If a task is already open as a plain window somewhere — the shared session or its
project's — `--big` will not start a second agent for it in a new session; close
that window first.

Set `IWORK_BIG=1` in your config to make every task work this way.

## The repos session: a window per repo

Tasks are one way into the code; the repos themselves are the other. `iwork
repos` keeps a session (`repos` by default) with **at least one window per repo**
in `IWORK_REPO_DIR`, named after the repo and split into two shells:

```
session repos
|- window "backend-api"           shell | shell
|- window "frontend"              shell | shell
'- window "scratch"               yours: iwork never touches it
```

```bash
iwork repos        # create what is missing, then switch to it
iwork repos -d     # create what is missing, stay where you are
iwork repos -n     # say what it would open
```

The rule is "at least one", and iwork only ever adds:

- **Your windows are yours.** Anything you open in the session stays. Nothing
  in it is closed, renamed or reordered by iwork.
- **No twins.** A window iwork made is tagged with the `@iwork_repo` option, so
  renaming it, or an agent's `*`/`!` marker on its name, does not get it a
  second window. A window you made yourself that carries a repo's name counts
  for that repo too.
- **Gone repos are reported, not closed.** When a repo leaves the repo
  directory, `iwork repos` names its window and leaves it for you to close.

A new clone gets its window the next time the session is synced, with no need to
run anything by hand:

- `iwork repos` and `iwork resurrect` (which also creates the session);
- any other iwork command, as long as the session exists;
- every session switch, with the `client-session-changed` hook from
  `iwork --tmux-config`.

Only `iwork repos` and `resurrect` create the session. The rest keep one you have
already made up to date.


## Updating the agents across every task

A running agent keeps the binary it started with, so upgrading its CLI changes
nothing for the sessions that are already up — and in a tree iwork is driving,
that is all of them. You would have to visit every window, quit, and start it
again on the right conversation.

```bash
iwork update-agents -n     # versions, upgrade commands, and who would restart
iwork update-agents        # do it
```

It is named for what it updates. `iwork update` would sooner or later have to
mean updating iwork itself, and one of the two would have had to move.

### Agent-agnostic

iwork starts `claude` or `codex`, so `update-agents` handles both, and restarts
each agent **with the tool it was already running** — restarting a codex task
under claude would not be a restart, it would be a swap. Which tool a pane runs
is read from the process in front of its shell, because that is the only place
the answer exists.

| Agent | Resumes with | Scope |
|---|---|---|
| `claude` | `claude --continue` | the last conversation in that directory |
| `codex` | `codex resume --last` | the last session in that directory |

Both were read off the tools' own `--help`. Codex filters resume candidates by
working directory unless `--all` is passed, which is what makes restarting a
whole tree of them safe rather than handing every task the same conversation.

Only tools that actually moved cause a restart: a tree of claude tasks has no
business running codex's updater, and nothing is bounced onto a binary that did
not change.

### How each upgrade is worked out

Guessing wrong here is worse than not guessing: running a tool's own installer
beside a package-managed copy leaves two of them and a `PATH` that decides which
you get. So the command is read off **where the binary actually lives**, after
following symlinks:

| The binary resolves to | Command |
|---|---|
| `…/Caskroom/<cask>/…` | `brew upgrade --cask <cask>` |
| `…/Cellar/<formula>/…` | `brew upgrade <formula>` |
| `…/node_modules/<pkg>/…` | `npm install -g <pkg>@latest` |
| `…/Something.app/…` | nothing — an app bundle updates itself, and iwork says so rather than running something wrong |
| anything else | the tool's own updater (`claude install stable`, `codex update`) |

The cask, formula and package names come out of the path, so nothing is
hardcoded to one tool. If none of it fits, iwork stops and tells you which
setting to write:

```sh
IWORK_UPDATE_CLAUDE="npm install -g @anthropic-ai/claude-code@latest"
IWORK_RESUME_CODEX="codex resume --last"
```

### What it will not do

- **Interrupt an agent mid-answer.** A window marked `*` is working, and gets
  reported rather than restarted. `--busy` includes them.
- **Churn for nothing.** If no tool moved, nothing is restarted and it says so.
  `--restart` does it anyway.
- **Restart after a failed upgrade.** If an upgrade command fails, the run stops
  there.

## Recovering from a dead tmux server

When the tmux server dies it takes every agent with it and nothing else. The
worktrees are still on disk, and Claude keeps its transcripts per directory, so
the conversations are not lost either — only the processes that were having
them. If you run a session restorer (tmux-resurrect, continuum) you get the
window layout back, but every pane comes up as a bare shell.

```bash
iwork resurrect -n     # what it would do
iwork resurrect        # do it
```

It reads the tasks directory as the truth and makes tmux match it again:

- **Closes windows whose task is gone.** A restorer replays whatever snapshot it
  has, so it brings back windows for tasks you tore down since — pointing at
  directories that no longer exist.
- **Restarts the agent in every task window that came back empty**, in place, so
  the window keeps its number and its neighbours.
- **Opens a window for every task that has none**, where that task belongs — the
  shared session, or its project's.
- **Puts each project back together**: adopts a master left in the old shared
  `projects` session and gathers the project's task windows into its session,
  the same repair `iwork master` does, for every project at once.
- **Rebuilds the [repos session](#the-repos-session-a-window-per-repo)**, one
  window per repo, the same as `iwork repos -d`.

Agents come back with `claude --continue`, which resumes the last conversation in
that directory. Pass `--fresh` to start them cold instead. A task whose directory
has no conversation yet simply reports that and leaves you at a prompt.

### What it will not touch

Nothing with a process in it. A pane already running an agent is left alone, a
pane running an editor is reported rather than typed into, and a window is never
closed while anything is running in it. That makes `resurrect` safe to re-run,
and safe to run when only part of the tree is broken.

`-n` prints the whole plan and changes nothing. It is worth running first: it is
the only way to see which windows it considers leftovers before they close.

### Big tasks have to be named

Which tasks were `--big` is recorded in the session layout and nowhere on disk.
A dedicated session that survived is believed, but one that died cannot be
guessed at, so name it:

```bash
iwork resurrect --big feat-big-thing
```

Everything else comes back as an ordinary window.

### Masters come back; new ones are never made

A master is a standing agent holding its project's brief, so starting a batch of
them for projects that never had one is not a restore. `resurrect` restarts the
masters whose window is there, and reopens the window of one a dead tmux server
took with it: a project that has had a master (the iwork server has a master
session recorded for it, and it did not end with `/exit` or a logout) and still has
tasks gets its first window back running `claude --continue` in the project
directory. A project that never had a master, or whose tasks are all gone, is
only named, so you can start one yourself with `iwork master <project>`.

Before this, a dead tmux server meant no master came back at all: there was no
window left to restart, which is the one case `resurrect` exists for.

### Session state without renaming

Earlier versions wrote a session's agent state into its **name** — `!projects-x`
when something in there wanted you, `*projects-x` when something was working.
It read well in `prefix + s`, and it was the wrong place to put it.

A session's name is its identity to every other tool. Renaming it constantly
means anything that looks a session up by the name it last saw will miss it:
keybindings, scripts, session restorers, and session switchers. Switchers are
the worst case, because several of them *create* whatever they cannot find.
[tmux-sessionx](https://github.com/omerxx/tmux-sessionx) does exactly this:

```bash
if ! tmux has-session -t="$target" 2>/dev/null; then
    ...
    tmux new-session -ds "$target" -c "$z_target" -n "$z_target"
```

Render the list, pick a session, and if an agent changes state in between, the
name you picked no longer exists — so you get a brand-new empty session under
the stale name, sitting next to the real one. That is where duplicate sessions
come from, and nothing inside iwork can prevent it, because the instability *is*
the feature.

So the state lives in a tmux option instead. `@iwork_state` is set on every
iwork session — `!`, `*`, or empty — and the name never moves:

```tmux
# in the status line, for the session you are looking at
set -g status-right '#{?#{==:#{@iwork_state},!},[needs you] ,}#{session_name}'

# in the session picker, which is where you actually go looking
bind-key S choose-tree -Zs -O name \
  -F '#{?session_format,#{@iwork_state}#{session_name}: #{session_windows} windows,#{window_name}}'
```

`iwork --tmux-config` prints both, ready to paste.

**Window** names still carry their marker. Those are iwork's own — it creates the
windows and nothing else looks them up by name — so the counter above still
works, and `iwork list` still reports per-task state.

#### Putting the marker back (unstable)

```sh
IWORK_SESSION_MARKERS=on
```

in `~/.config/iwork/config` restores the old behaviour. It is off by default and
labelled unstable for the reason above: with it on, session names move under
other tools and duplicates become possible again. If you want it anyway, take
the `session-created` hook from `iwork --tmux-config` as well — it folds a split
back together the moment a switcher creates one:

```tmux
set-hook -g session-created 'run-shell -b "iwork --fold-sessions"'
```

Turning the setting back off is enough to undo it: the next time iwork touches a
marked session, the name converges back to the plain one.

### Duplicate sessions

A marked session does not reserve its plain name: to tmux, `!tasks` and `tasks`
are two different sessions. That matters because tmux refusing a duplicate name
is what normally makes two racing `iwork` invocations safe — the loser is told
the name is taken and uses the session that is already there. The marker removes
that protection, so an invocation that checked for a session just before a marker
landed on it can go on to build a second one for the same thing. From then on the
two drift: half a project's windows in one, half in the other.

There is no way to make check-then-create atomic in tmux, so the split is
repaired rather than prevented. Any command that is about to use one of iwork's
sessions folds a split it finds first — every window into whichever session has
been there longest, then the drained one goes with its last window, and the
marker is re-derived. Nothing that was open is lost, and `resurrect` does the
same sweep across every session at once:

```bash
iwork resurrect -n    # names any split it finds, changes nothing
iwork resurrect
```

### Stale status markers

The `*` / `!` markers on window and session names are written by the Claude Code
hooks, so a name freezes at whatever the agent's state was when the server died
— `iwork list` will report `!waiting` for an agent that is not running at all.
Restarting the agent does not clear the marker by itself; the next hook event
does, which is the first time that agent changes state.


## Cleaning up

```bash
iwork rm feat-login-bug                  # every worktree, plus the task folder
iwork rm feat-login-bug -r shared-lib    # just that repo's worktree
iwork rm -f feat-login-bug               # don't ask, and drop uncommitted work
```

`rm` removes git worktrees (via `git worktree remove`, then a prune in the parent
repo) and, when no `-r` is given, the generated agent context (`CLAUDE.md`,
`AGENTS.md`, `.claude/`), anything else left in the task folder, the folder
itself, and the task's tmux window or session. It shows what it is about to do —
every one of those, by name — and asks for confirmation first. In the server the
task is closed, not deleted: its log entries, report and documents stay.

Things it will not do:

- **Delete branches.** The branch survives every removal; only the working copy
  goes away.
- **Throw away uncommitted work.** If any target worktree is dirty, `rm` names it
  and stops. Pass `-f` to remove it anyway (which also skips the prompt).
- **Delete anything without listing it first.** Files in the task folder that
  iwork did not create — a note an agent left at the task root, a downloaded
  file, a scratch script — are named in the plan above the confirmation, marked
  `(not a worktree; iwork did not put it here)`, and removed with the task.
  Previously they were never deleted, which sounded safer than it was: `rmdir`
  failed at the very end, `rm` reported success, and the folder stayed behind
  half-emptied for you to finish by hand. Removing one repo with `-r` never
  touches them, because the task survives.

### Removing the task you are standing in

`rm` works from inside the task's own tmux window, or from inside the session a
`--big` task owns. It used to refuse that case — killing the window would have
killed the `iwork` process running in it, so the task folder never got removed —
and told you to close the window yourself, which left a window pointing at a
directory that was half gone.

It now finishes the job and closes the window last:

1. Everything else in the window (or every other window in the session) is killed
   at the usual moment, so no editor or agent is left alive to write the task
   folder back up while it is being deleted.
2. The worktrees, the context files and the folder go.
3. Your client is moved somewhere that will outlive the kill — another window in
   the same session if there is one, otherwise another session — and only then
   does the window or session you were in go with it.

`rm` says where it put you. If nothing else is open in tmux at all, there is
nowhere to go and the client detaches, which is the same thing that would happen
if you closed the last window by hand.

`project delete` behaves the same way when you run it from inside the project's
own session.

### Orphaned worktrees

If a worktree directory is renamed with plain `mv` instead of `git worktree move`,
git eventually prunes the registration it can no longer find, leaving a directory
with a dangling `.git`. git can tell you nothing about such a directory — not even
whether it holds uncommitted work — so `rm` reports it as orphaned and refuses
without `-f`:

```
  - accounting-api  (orphaned: registration gone, deleted as a plain directory)
Error: orphaned directories cannot be checked for uncommitted work; re-run with -f to delete them
```

With `-f` it is deleted as a plain directory. To rename a worktree without
creating one of these, use `git worktree move` (see the migration snippet above).

Removing the task you are currently in is fine — with the shell integration
sourced, your shell is moved up to the tasks directory afterwards. If the tmux
window being removed is the one you are sitting in, `iwork` leaves it to you to
close.

Run `iwork -h` for the full command reference.

## Configuration

Configuration is read from `~/.config/iwork/config` (respects `$XDG_CONFIG_HOME`;
override the file location with `IWORK_CONFIG_FILE`). The file is plain shell,
sourced by `iwork`. Every setting can also be set as an environment variable, and
**environment variables override the config file** — handy for per-invocation
overrides.

| Variable | Default | Purpose |
|---|---|---|
| `IWORK_REPO_DIR` | — (required) | Directory whose direct children are your git repos |
| `IWORK_TASKS_DIR` | `$IWORK_REPO_DIR/tasks` | Where task folders are created |
| `IWORK_PROJECTS_DIR` | `$IWORK_REPO_DIR/projects` | Where each project's workspace folder is: the folder its master runs in. The memory itself is in the server (see [Projects](#projects-memory-across-many-tasks)). Must not be inside `IWORK_TASKS_DIR` |
| `IWORK_TMUX_SESSION` | `tasks` | tmux session for tasks that belong to no project, and the prefix for a `--big` task's own session (`tasks-<task>`) |
| `IWORK_PROJECTS_TMUX_SESSION` | `projects` | prefix for the session each project owns (`projects-<project>`), holding its master and its tasks (see [The master](#the-master-one-agent-whose-job-is-the-project)) |
| `IWORK_REPOS_TMUX_SESSION` | `repos` | tmux session with a window per repo (see [The repos session](#the-repos-session-a-window-per-repo)); may not be or start with the task or project session prefixes |
| `IWORK_PROJECT` | unset | Fallback project for `todo`/`log`/`decided`/`done`/`drop`/`context`/`search` when you are in neither a task nor a project workspace. `-p` wins over everything, then the folder you are standing in |
| `IWORK_ENTRY_MAX_CHARS` | `800` | Longest `todo`/`log`/`decided` entry. Anything longer is truncated with a marker, since `iwork context` prints entries back and the `SessionStart` hook injects them into every session |
| `IWORK_REPO_GROUP_<NAME>` | none | A repo combination usable as `-r @<name>`, e.g. `IWORK_REPO_GROUP_CLAIMS="rent-api accounting-api"` |
| `IWORK_AGENT` | `claude` | The CLI a new task starts. `claude` or `codex`; `--agent <cli>` overrides it per invocation |
| `IWORK_AGENT_ARGS_CLAUDE`, `IWORK_AGENT_ARGS_CODEX` | empty | Params handed to that CLI every time iwork starts it; `--model` and `--effort` on the command line replace the ones in it for that run |
| `IWORK_UPDATE_CLAUDE`, `IWORK_UPDATE_CODEX` | detected | The command `iwork update-agents` runs to upgrade that agent. Empty means work it out from where its binary lives |
| `IWORK_RESUME_CLAUDE`, `IWORK_RESUME_CODEX` | per agent | How that agent is told to resume. Defaults to `claude --continue` and `codex resume --last` |
| `IWORK_MASTER_REMOTE_CONTROL` | `off` | `on` starts a claude master with Remote Control, named `<project> (master)` — see [Reaching a master from your phone](#reaching-a-master-from-your-phone) |
| `IWORK_SESSION_MARKERS` | `off` | **Unstable.** `on` writes the agent marker into session *names* as well as window names. Makes session names unstable for every other tool — see [Session state without renaming](#session-state-without-renaming) |
| `IWORK_EDITOR` | `nvim` | Editor started in each repo window under `--big`; run as a command line with the worktree appended |
| `IWORK_NO_TMUX` | unset | Set to skip all tmux handling (same as the `--no-tmux` flag) |
| `IWORK_RUN_AGENTS` | `tmux`; `iwork` on a new install and where tmux is not installed | `iwork` starts new agents with no terminal, run by the iwork server and answered from the panel ([Without tmux](#without-tmux)) |
| `IWORK_NO_CONTEXT` | unset | Set to skip writing task context files (same as `--no-context`) |
| `IWORK_DETACH` | unset | Set to never switch to the task window (same as `--detach`) |
| `IWORK_BIG` | unset | Set to give every task its own session (same as `--big`) |
| `IWORK_ASSUME_YES` | unset | Set to `1` to skip confirmation prompts (`setup`, `install-hooks`, `rm`, creating a project) |
| `IWORK_SERVER_URL` | `http://127.0.0.1:7420` | Where this machine's iwork server listens. It must name this machine for `server start` and `migrate` |
| `IWORK_SERVER_DB` | `~/.local/share/iwork/iwork.db` | The SQLite database. Never on a network drive or a synced folder |
| `IWORK_SERVER_BIN` | `iworkd` on `PATH`, else `server/iworkd` | The server binary (see [The iwork server](#the-iwork-server-one-store-and-a-control-panel)) |
| `IWORK_SERVER_AUTOSTART` | `on` | Commands that find the server down start it. Hooks never do |
| `IWORK_SERVER_TOKEN` | empty | Bearer token for the server; needed to serve anything beyond localhost. Not carried into the service `iwork server install` writes |
| `IWORK_PR_SYNC` | `on` | The server syncs PRs from GitHub as whoever `gh` is logged in as on its machine (see [Pull requests](#pull-requests)). `off` stops it |
| `IWORK_PR_SYNC_INTERVAL` | `90s` | How often it syncs: seconds, or a duration such as `5m`. At least 30s |
| `IWORK_PR_SYNC_DAYS` | `10` | It syncs the PRs that account opened in this many recent days (more, up to 90, when the PR window in Settings is wider), plus every PR a live task links or a waiting todo names |
| `IWORK_GH` | `gh` | The `gh` the server runs. These four reach the server when `iwork server start` starts it; one that runs as a service gets them from `iwork server install` |
| `IWORK_CLAUDE` | `claude` on `PATH` | The Claude Code the assistant on the panel's Now page runs |
| `IWORK_ASSISTANT_MODEL` | `claude-sonnet-5-5` | The model the assistant runs on by default (the picker in the assistant drawer chooses per turn) |
| `IWORK_ASSISTANT_TOOLS` | iwork's own MCP tools (`propose_task`, `propose_project`, `search`, `context`), iwork's read commands, `propose`, `todo`, `decided`, the file readers (repositories, task and project folders only), read-only `gh pr` / `gh search prs`, and read-only Sentry, Datadog, Linear and Slack tools | The assistant's allowlist, in Claude Code's permission syntax; `+` in front adds to the default (see docs/server.md, The assistant on Now) |

Leading flags `--no-tmux`, `--no-context`, `--detach` and `--big` apply
per-invocation, e.g. `iwork --no-tmux claude feat-login-bug`.

The text of the generated `CLAUDE.md` / `AGENTS.md` is not configured here: it is
rendered by the server from templates you edit with `iwork template` (see
[What agents are given](#what-agents-are-given)).

## `iwork config`: the settings, without opening the file

The config file is plain shell and always has been, which is fine until you want
to change one thing in it. You open it, hope you remember what the setting is
called, and find out whether you got it right the next time something breaks.

```bash
iwork config                      # every setting, its value, and where it came from
iwork config get agent
iwork config set agent codex
iwork config unset agent
iwork config path                 # the file itself
iwork config edit                 # open it in $EDITOR anyway
```

```
~/.config/iwork/config

IWORK_REPO_DIR               /Users/me/repos                 config
IWORK_TASKS_DIR              /Users/me/repos/tasks           default
IWORK_TMUX_SESSION           tasks                           default
IWORK_AGENT                  codex                           environment
...
```

Three things it does that editing the file does not:

- **It shows what you are actually getting.** `IWORK_TASKS_DIR` is usually
  nothing in the file and `$IWORK_REPO_DIR/tasks` in practice; printing the
  variable would report it unset, which is the opposite of the point.
- **It says where each value came from** — the file, the environment, or a
  default. Writing a setting your environment overrides looks like it worked and
  then does nothing, so `set` warns when that is what you just did.
- **It checks the value before writing it.** `iwork config set agent emacs` is
  refused with the agents that exist, rather than failing the next time you make
  a task.

Names are taken in any case and with or without the prefix, so `agent`, `AGENT`
and `IWORK_AGENT` are the same setting.

### It leaves the rest of the file alone

Writing a setting rewrites one line. Everything else — your comments, your
ordering — stays where it was. A **commented example is replaced in place**
rather than appended past, so a file written by `iwork init` keeps its shape
instead of growing a second copy of every setting at the bottom:

```sh
# IWORK_AGENT=claude          # the CLI a new task starts
```

becomes

```sh
IWORK_AGENT="codex"   # the CLI a new task starts
```

The sentence beside a commented example is usually the only documentation of
what the setting does, so it is kept.

### Repo groups

```bash
iwork config group                              # list them
iwork config group set claims rent-api accounting-api
iwork config group rm claims
```

Which is the same as writing `IWORK_REPO_GROUP_CLAIMS="rent-api accounting-api"`
by hand, with the name mapping done for you and the repos checked — a repo that
is not there is named, though still written, since naming one you are about to
clone is reasonable.

What a group is *for* is
[Repo groups](#repo-groups-a-name-for-a-combination-you-keep-typing): using it
as `-r @claims` when you make a task.

## Tests

```bash
tests/run.sh            # everything
tests/run.sh todo       # only tests whose name matches 'todo'
KEEP=1 tests/run.sh     # leave the sandbox behind to poke at
```

Every test builds a throwaway tree under `$TMPDIR`: fake repos with local
`origin` remotes, a fake tasks dir, a fake projects dir, a fake `HOME`, a real
`iworkd` with its database in the sandbox, and — for the tmux tests — a tmux server
on its own socket via `TMUX_TMPDIR`. Nothing can reach your real `IWORK_REPO_DIR`,
your real `~/.config`, your real iwork server and database, or a live tmux session,
and the harness refuses to start unless every sandbox path is under `$TMPDIR`.

No test framework: it is the same bash the tool is written in. It does need Go,
because the harness builds iworkd from `server/` once per run and starts one per
sandbox on a port of its own. The server's own tests are
`cd server && go test ./...`.
About 280 tests, a few minutes. A watchdog turns a hang into a named
failure (`SUITE_TIMEOUT` to tune it), which matters because `confirm()` reads
`/dev/tty` — a test that forgets `-f` or `IWORK_ASSUME_YES` would otherwise block
your terminal with no clue which one did it.

## Updating

### From an iwork that kept project memory in files

This is not opt-in. Once you pull a version with the iwork server, every command
that touches memory needs it, including creating a task. Pick a moment when no
agent is in the middle of a turn, and do these together, right after the pull,
without creating a task in between:

```bash
git -C /path/to/iwork pull
iwork server build       # needs Go 1.26+; SQLite is compiled in
iwork migrate --dry-run  # what would be imported, tried on a copy of the database
iwork migrate            # import, verify, move the old files aside
iwork install-hooks      # replaces the old hooks; Codex: also --agent codex
iwork server install     # optional: start the server at login
```

New tasks keep opening tmux windows as before. Custom context templates are not
imported; [docs/migrate.md](docs/migrate.md#custom-context-templates) says how to
re-apply them, and [how to go back](docs/migrate.md#going-back-to-the-older-iwork)
if you need to.

Until you have:

- **Still works:** tmux windows and sessions, `list`, `cd`, `repos`, `resurrect`,
  `skills` and `update-agents`. `rm` removes the task and warns that it could not
  tell the server. Running agents keep running.
- **Stops, before changing anything:** creating a task, `add-repo`, `park`,
  `project`, `todo`, `decided`, `log`, `context`, `search` and `doc`. Each says
  what to run: `iwork server build`, or `iwork migrate` for a project still in
  files.
- **Agents in tasks not yet migrated** get no memory at session start, and their
  memory commands fail with the same message. After `migrate`, their next command
  works without a restart.

Nothing is deleted: the old files are kept in a hidden folder inside your projects
folder, `IWORK_PROJECTS_DIR/.before-server-<time>-<pid>/` (by default
`$IWORK_REPO_DIR/projects/.before-server-…`), one subfolder per project and
`_tasks/<task>/` for files that were left in task folders. Delete it once you are
satisfied. If you never used projects, `migrate`
still registers your task folders. A new install has nothing to migrate: see
[Setup](#setup). [docs/migrate.md](docs/migrate.md) has the details.

### Every other update

```bash
git -C /path/to/iwork pull
```

The symlink points at the script in the repo, so a pull updates the CLI. The server
is a binary built from the same checkout, and it keeps up by itself: after the pull,
the next `iwork` command rebuilds it if `server/` changed (needs Go) and restarts
the running server, with one line saying so. `iwork server build` does the
rebuild by hand, `iwork server restart` the restart. Hooks, completions and
`IWORK_SERVER_AUTOSTART=off` never trigger it. A newer iworkd upgrades the database's schema itself the first time it
opens it, after copying the file to `iwork.db.bak-v<N>-<time>`; a CLI and a server
too far apart each say which one to update. If the completion output changed, open
a new shell (or re-`source` your rc) to reload the wrapper.
