# Moving an older iwork's projects into the server

Before the server, iwork kept a project's memory as files in
`IWORK_PROJECTS_DIR/<project>/` (`LOG.md`, `TODO.md`, `history.tsv`, `agents.tsv`,
`PROJECT.md`, `notes/`), and tasks were tied to projects by a `.project`
symlink. This iwork keeps all of it in the iwork server. Until a project is moved
in, commands that touch it say so: "still kept as files from before the iwork
server; move it in with: iwork migrate".

```bash
iwork server build       # needs Go; SQLite is compiled in, nothing else to install
iwork migrate --dry-run  # what would be imported; reads only
iwork migrate            # import, register every task, verify, move the old files aside
```

Agents can keep running while it runs. The first `iwork` command each one makes
afterwards uses the server; nothing needs restarting. Hooks installed by
`iwork install-hooks` need no change. Re-run it once to add the Write/Edit hook
that points out stray files.

## What it does

1. **Imports every project** from `IWORK_PROJECTS_DIR`:
   - **Tasks from `history.tsv`.** Each becomes a task with its repos and
     branch, and what it was stacked on (`from=`). A name reused after its task
     closed becomes a second task, as it was. A task only the log mentions
     becomes a closed task with that name.
   - **The log, linked to tasks.** Each log line is linked to the task that
     existed when it was written.
   - **Todos**, with their status. "Supersedes tXXXX" becomes a link.
   - **Sessions** from `agents.tsv`.
   - **Documents.** `PROJECT.md`, `notes/**` and every other file (any type)
     become documents. Handoffs, briefs and reports are recognised by name.
   - **The originals.** The four files are also stored whole, as `archive/LOG.md`
     and so on, so nothing a parser could not read is lost.
2. **Registers every task folder** in `IWORK_TASKS_DIR`:
   - its repos and branches, read from its worktrees
   - its project
   - this machine as its location
   - files an agent left at its root (`BRIEF.md`, `report.md`, `plan.md`,
     `*.sql`, `notes/`), as that task's own documents
   - tasks outside any project too
3. **Writes the markers**: `.iwork/task` in every task folder and `.iwork/project`
   in every project folder. A folder that already has one keeps its id, so
   importing into a new database never orphans a marker.
4. **Verifies**:
   - every original is stored byte for byte
   - every log line and todo is present with the same text, kind, status and
     task
   - every note is stored

   If anything differs, it stops here and moves nothing.
5. **Moves repo groups** from the config file into the server, where every
   machine shares them, and takes them out of the config file.
6. **Moves the old files aside** into
   `IWORK_PROJECTS_DIR/.before-server-<time>-<pid>/`: everything in a project
   folder except `.iwork/`, `CLAUDE.md` and `AGENTS.md` goes into
   `<project>/` there, and every loose file at a task root into
   `_tasks/<task>/`. Dot-directories iwork did not make, such as the master's
   `.claude/`, stay where they are. Tasks' `.project` symlinks are removed.
   Nothing is deleted. Delete that folder once you are satisfied.
7. **Writes the new context.** Each task folder and project workspace gets a
   CLAUDE.md / AGENTS.md rendered from the server's templates, in the same way:
   - a file the old iwork wrote (it has an `<!-- iwork:repos -->` block) is
     replaced whole, after a copy of it, with anything you added to it by hand,
     goes into the same `<project>/` or `_tasks/<task>/` folder as above
   - a file you wrote yourself stays, and gains the server's
     `<!-- iwork:context -->` block at the end
   - a missing one is created

Skipped on import, and listed: `.DS_Store`, `.keep`, `.lock/`, tmux logs,
`.git`, `node_modules`, `.env*`, key files (`*.pem`, `*.key`, `id_rsa*`), files over
32 MiB, and symlinks (never followed).

## Running it again

It is safe to run again, and it takes only what is new:
- `LOG.md`, `history.tsv` and `agents.tsv` resume after what was taken.
- A box ticked in `TODO.md` is re-read in place.
- Documents are compared by checksum.
- An edit made in the panel since is never overwritten by an older file.
- A todo closed in the server is never reopened by a stale file.
- A half-written last line waits for the next run.
- A file that was rewritten rather than appended to stops the import rather
  than being half-merged.

`-p <project>` limits a run to the projects named; the loose files of a task
outside any project are moved aside only by a run without it.

## Custom context templates

The old `task-context.md.tmpl` and `project-context.md.tmpl` (in
`~/.config/iwork/`, or wherever `IWORK_CONTEXT_TEMPLATE` and
`IWORK_PROJECT_TEMPLATE` pointed) are not imported: the server renders the
context from its own templates, with different placeholders. Migrate names the
old files it finds. If you changed one, carry the change over:

```bash
iwork template show task-context > task-context.md   # the server's version
iwork template set task-context -f task-context.md   # after editing it
iwork refresh-context --all                          # rewrite existing tasks
```

## Upgrading iwork afterwards

There is no migration step of its own. A newer iworkd upgrades the database's
schema the first time it opens it, after copying the file to
`iwork.db.bak-v<N>-<time>`. See [server.md](server.md#upgrades).

## Getting the files back out

```bash
iwork export ~/iwork-export
```

The export has, per project:
- the log, todos and events as `LOG.md`, `TODO.md`, `history.tsv` and
  `agents.tsv`
- `PROJECT.md`, every note, and the archived originals
- each task's documents under `tasks/<task>/`

Tasks outside any project go under `_tasks/<task>/`. It is a backup anyone can
read with a text editor. Nothing reads it back; the database is the store.

## Going back to the older iwork

The older iwork reads the files the export writes, so going back is the export
copied into place. With the new iwork, first:

```bash
iwork export ~/iwork-export
iwork server stop
```

Then check out the older commit and, per project, copy `LOG.md`, `TODO.md`,
`history.tsv`, `agents.tsv`, `PROJECT.md` and `notes/` from
`~/iwork-export/<project>/` into `$IWORK_PROJECTS_DIR/<project>/`. Attach each
task again with the older `iwork project add <project> <task>`, and put back the
`CLAUDE.md` the older iwork wrote, which `migrate` replaced, from
`$IWORK_PROJECTS_DIR/.before-server-*/_tasks/<task>/`. The older installer only
adds hooks, so delete iwork's entries from `~/.claude/settings.json` first, then
run `iwork install-hooks` from the older checkout. What was written after the migration
is in the export; closed tasks come back without their repos.
