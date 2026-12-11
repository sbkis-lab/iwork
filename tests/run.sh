#!/usr/bin/env bash
# Sandboxed test suite for iwork.
#
# Every test runs against a throwaway tree under $TMPDIR: fake repos, fake
# tasks dir, fake projects dir, fake HOME, and a tmux server on its own socket.
# Nothing here can see or touch the real IWORK_REPO_DIR, the real ~/.config, or
# a live tmux session. The guards in assert_sandboxed enforce that.
#
#   tests/run.sh            run everything
#   tests/run.sh todo       run tests whose name matches 'todo' (a regex)
#   KEEP=1 tests/run.sh     leave the sandbox behind for inspection

set -uo pipefail

TESTS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
IWORK_SRC="$(cd "$TESTS_DIR/.." && pwd)/iwork"
FILTER="${1:-}"

TMP_BASE="${TMPDIR:-/tmp}"
TMP_BASE="${TMP_BASE%/}"
SB=""
PASS=0
FAIL=0
CURRENT=""
FAILED_TESTS=()

[[ -x "$IWORK_SRC" ]] || { echo "fatal: no executable iwork at $IWORK_SRC" >&2; exit 1; }

# Until a sandbox starts its own iworkd, nothing may reach a real one on this
# machine: port 9 (discard) answers nothing, and nothing starts a server.
export IWORK_SERVER_URL="http://127.0.0.1:9" IWORK_SERVER_AUTOSTART=off
unset IWORK_SERVER_TOKEN

# A test server is on loopback, on a port the OS picked; 7420 is the real one's.
assert_test_server_url() {
  case "$1" in
    *:7420|*:7420/*) echo "fatal: '$1' is the port of this machine's real iwork server" >&2; exit 1 ;;
    http://127.0.0.1:[0-9]*) ;;
    *) echo "fatal: server URL '$1' is not on loopback" >&2; exit 1 ;;
  esac
}

# The whole safety story: refuse to run unless every path we are about to write
# to is inside a sandbox under $TMPDIR. A copy-paste accident that pointed these
# at the real tree would otherwise create and delete real worktrees.
assert_sandboxed() {
  case "$SB" in
    "$TMP_BASE"/iwork-test.*) ;;
    *) echo "fatal: sandbox '$SB' is not under $TMP_BASE" >&2; exit 1 ;;
  esac
  local dir=""
  for dir in "$SB_REPOS" "$SB_TASKS" "$SB_PROJECTS" "$SB_HOME" "$SB_SOCK"; do
    case "$dir" in
      "$SB"/*) ;;
      *) echo "fatal: '$dir' escapes the sandbox" >&2; exit 1 ;;
    esac
  done
  assert_test_server_url "$IWORK_SERVER_URL"
  [[ -z "${SB_SERVER_URL:-}" ]] || assert_test_server_url "$SB_SERVER_URL"
}

setup_sandbox() {
  SB="$(mktemp -d "$TMP_BASE/iwork-test.XXXXXX")" || exit 1
  SB_REPOS="$SB/repos"
  SB_TASKS="$SB/tasks"
  SB_PROJECTS="$SB/projects"
  SB_HOME="$SB/home"
  SB_ORIGINS="$SB/origins"
  # The sandbox's tmux socket, named outright. tmux prefers the socket in $TMUX
  # over TMUX_TMPDIR, so a kill-server that relied on TMUX_TMPDIR alone, run
  # from inside tmux, once killed the real server and every agent in it
  # (2026-11-05). The suite's own tmux calls pass -S this and unset $TMUX; iwork
  # under test resolves the same path from TMUX_TMPDIR with $TMUX unset.
  SB_SOCK="$SB/tmux/tmux-$(id -u)/default"
  assert_sandboxed

  mkdir -p "$SB_REPOS" "$SB_TASKS" "$SB_PROJECTS" "$SB_HOME/.config/iwork" \
           "$SB_ORIGINS" "$SB/tmux"

  cat > "$SB/config" <<CONF
IWORK_REPO_DIR="$SB_REPOS"
IWORK_TASKS_DIR="$SB_TASKS"
IWORK_PROJECTS_DIR="$SB_PROJECTS"
CONF

  # iwork send-keys a real 'claude' (and 'nvim' under --big) into the panes it
  # creates. A test suite must not launch an actual agent or editor, and a
  # long-lived one would also hold the suite's stdout open.
  mkdir -p "$SB/bin"
  local stub=""
  for stub in claude codex nvim; do
    printf '#!/bin/sh\nexit 0\n' > "$SB/bin/$stub"
    chmod +x "$SB/bin/$stub"
  done

  # Every task and project lives in iworkd, so every test has one, on a port
  # the OS picks and with its database in the sandbox. Exported too, so a test
  # that runs the script directly still cannot reach anything outside.
  start_iworkd || { echo "fatal: iworkd could not be built or started (needs Go)" >&2; exit 1; }
  export IWORK_SERVER_URL="$SB_SERVER_URL" IWORK_SERVER_AUTOSTART=off IWORK_SERVER_DB="$SB/iwork.db"
  assert_sandboxed

  # Start the tmux server here, with its file descriptors detached. Whichever
  # command first needs a server would otherwise spawn a daemon holding this
  # suite's stdout, so anything reading our output (a pipe to tail, a CI
  # collector) would block until teardown even though the run had finished.
  # After iworkd: every pane inherits this environment, so an iwork run in one
  # reaches the sandbox's server and state, never this machine's.
  if command -v tmux >/dev/null 2>&1; then
    mkdir -p "${SB_SOCK%/*}" && chmod 700 "${SB_SOCK%/*}"
    env -u TMUX TMUX_TMPDIR="$SB/tmux" XDG_STATE_HOME="$SB_HOME/.local/state" XDG_DATA_HOME="$SB_HOME/.local/share" \
      tmux -S "$SB_SOCK" -f /dev/null start-server </dev/null >/dev/null 2>&1 || true
  fi

  cat > "$SB_HOME/.gitconfig" <<CONF
[user]
	name = iwork tests
	email = tests@example.invalid
[init]
	defaultBranch = main
[commit]
	gpgsign = false
CONF
}

teardown_sandbox() {
  # Agents the sandbox's server ran outlive it by design; none may outlive the test.
  [[ -z "$SB" ]] || pkill -f -- "hold --session [0-9a-f-]* --dir $SB/" 2>/dev/null || true
  stop_autostarted_iworkd
  stop_iworkd
  [[ -n "${KEEP:-}" ]] && { echo "sandbox kept: $SB"; return 0; }
  [[ -n "$SB" ]] || return 0
  assert_sandboxed
  tmux_kill_server
  chmod -R u+w "$SB" 2>/dev/null
  rm -rf "$SB"
}

mk_repo() {
  local name="$1"
  local repo="$SB_REPOS/$name"
  local origin="$SB_ORIGINS/$name.git"

  git init -q -b main "$repo"
  echo "# $name" > "$repo/README.md"
  git -C "$repo" add -A
  git -C "$repo" commit -qm "initial"
  git init -q --bare "$origin"
  git -C "$repo" remote add origin "$origin"
  git -C "$repo" push -q -u origin main
}

# Every iwork invocation goes through here, so no test can accidentally reach
# the real config or the real tmux server.
iw() {
  local env_args=()
  local no_tmux="1"
  local url="${WANT_SERVER_URL:-${SB_SERVER_URL:-http://127.0.0.1:9}}"

  assert_test_server_url "$url"

  # WANT_TMUX=1 lets a test drive the real tmux paths against the sandbox's own
  # tmux server. This used to read "${WANT_TMUX:+}${WANT_TMUX:-1}", which
  # evaluates to 1 whether WANT_TMUX is set or not — so the hatch was dead and
  # no test ever exercised window creation.
  [[ -n "${WANT_TMUX:-}" ]] && no_tmux=""

  env_args=(
    PATH="$SB/bin:$PATH"
    IWORK_EDITOR="nvim"
    HOME="$SB_HOME"
    GIT_CONFIG_GLOBAL="$SB_HOME/.gitconfig"
    TMUX_TMPDIR="$SB/tmux"
    IWORK_CONFIG_FILE="$SB/config"
    IWORK_REPO_DIR="$SB_REPOS"
    IWORK_TASKS_DIR="$SB_TASKS"
    IWORK_PROJECTS_DIR="$SB_PROJECTS"
    IWORK_NO_TMUX="$no_tmux"
    # A fresh database runs agents without tmux; a test asks for that itself.
    IWORK_RUN_AGENTS="${WANT_RUN_AGENTS-tmux}"
    IWORK_ASSUME_YES="${ASSUME_YES-1}"
    # Always set, never inherited. A suite run from inside a real Claude session
    # would otherwise register that session into the sandbox's projects, and the
    # agent tests would assert against whoever happened to be running them.
    CLAUDE_CODE_SESSION_ID="${WANT_SESSION_ID:-}"
    CLAUDE_PID="${WANT_CLAUDE_PID:-}"
    CODEX_HOME="$SB_HOME/.codex"
    TMUX_PANE="${WANT_PANE:-}"
    # Never the real server or database: every test talks to the iworkd its
    # sandbox started. Port 9 (discard) is what "no server" looks like.
    IWORK_SERVER_URL="$url"
    IWORK_SERVER_TOKEN="${WANT_SERVER_TOKEN:-}"
    IWORK_SERVER_DB="$SB/iwork.db"
    IWORK_SERVER_BIN="${WANT_SERVER_BIN-${IWORKD_BIN:-$SB/no-iworkd}}"
    IWORK_SERVER_AUTOSTART="${WANT_AUTOSTART:-off}"
    # A server this iwork starts syncs no PRs, and never with the real gh.
    IWORK_PR_SYNC="${WANT_PR_SYNC:-off}"
    IWORK_GH="${WANT_GH:-$SB/no-gh}"
    # A service manager only ever as a stub a test names: the real one would
    # load a service into this machine's login session.
    IWORK_LAUNCHCTL="${WANT_LAUNCHCTL:-$SB/no-launchctl}"
    IWORK_SYSTEMCTL="${WANT_SYSTEMCTL:-$SB/no-systemctl}"
    XDG_STATE_HOME="$SB_HOME/.local/state"
    XDG_DATA_HOME="$SB_HOME/.local/share"
    XDG_CONFIG_HOME="$SB_HOME/.config"
  )

  # Only forwarded when a test sets them, so iwork sees its own defaults
  # otherwise.
  [[ -n "${WANT_ENTRY_MAX:-}" ]] && env_args+=(IWORK_ENTRY_MAX_CHARS="$WANT_ENTRY_MAX")
  [[ -n "${WANT_SHOW_LINES+x}" ]] && env_args+=(IWORK_SHOW_LOG_LINES="$WANT_SHOW_LINES")
  [[ -n "${WANT_PROJECT_ENV:-}" ]] && env_args+=(IWORK_PROJECT="$WANT_PROJECT_ENV")
  [[ -n "${WANT_SESSION_MARKERS:-}" ]] && env_args+=(IWORK_SESSION_MARKERS="$WANT_SESSION_MARKERS")
  [[ -n "${WANT_UPDATE_CLAUDE+x}" ]] && env_args+=(IWORK_UPDATE_CLAUDE="$WANT_UPDATE_CLAUDE")
  [[ -n "${WANT_GROUP_STACK:-}" ]] && env_args+=(IWORK_REPO_GROUP_STACK="$WANT_GROUP_STACK")
  [[ -n "${WANT_GROUP_RENT_STACK:-}" ]] && env_args+=(IWORK_REPO_GROUP_RENT_STACK="$WANT_GROUP_RENT_STACK")
  [[ -n "${WANT_AGENT:-}" ]] && env_args+=(IWORK_AGENT="$WANT_AGENT")
  [[ -n "${WANT_AGENT_ARGS_CLAUDE:-}" ]] && env_args+=(IWORK_AGENT_ARGS_CLAUDE="$WANT_AGENT_ARGS_CLAUDE")
  [[ -n "${WANT_AGENT_ARGS_CODEX:-}" ]] && env_args+=(IWORK_AGENT_ARGS_CODEX="$WANT_AGENT_ARGS_CODEX")
  [[ -n "${WANT_CODEX_SANDBOX:-}" ]] && env_args+=(IWORK_CODEX_SANDBOX="$WANT_CODEX_SANDBOX")
  # What Codex sets in the environment of the commands it sandboxes.
  [[ -n "${WANT_IN_CODEX_SANDBOX:-}" ]] && env_args+=(CODEX_SANDBOX=seatbelt CODEX_SANDBOX_NETWORK_DISABLED=1)
  [[ -n "${WANT_MASTER_RC:-}" ]] && env_args+=(IWORK_MASTER_REMOTE_CONTROL="$WANT_MASTER_RC")
  # What 'iwork master' hands the session it starts, which the hooks register
  # as the master only with this.
  [[ -n "${WANT_MASTER_OF:-}" ]] && env_args+=(IWORK_MASTER_OF="$WANT_MASTER_OF")
  # What 'iwork plan lead' hands the lead it starts.
  [[ -n "${WANT_PLAN_OF:-}" ]] && env_args+=(IWORK_PLAN_OF="$WANT_PLAN_OF")

  env -u TMUX -u CODEX_SANDBOX -u CODEX_SANDBOX_NETWORK_DISABLED "${env_args[@]}" ${IW_GO_ENV[@]+"${IW_GO_ENV[@]}"} "${WANT_IWORK:-$IWORK_SRC}" "$@"
}

# The suite's own calls to a sandbox server skip ~/.curlrc and any proxy, as
# iwork's do.
sbcurl() { curl -q --noproxy '*' "$@"; }

# A project's log, todos and events as the files they used to be, rendered by
# the sandbox's server. Most assertions predate the server and read these.
pf() {
  local project="$1"
  local name="$2"
  local out="$SB/views/$project/$name"

  mkdir -p "${out%/*}"
  sbcurl -s "$SB_SERVER_URL/api/projects/$project/view/$name" > "$out" 2>/dev/null || : > "$out"
  printf '%s\n' "$out"
}

# Same, but from inside a task directory, which is how agents will call it.
iw_in() {
  local dir="$1"
  shift
  ( cd "$dir" && iw "$@" )
}

tmux_t() { env -u TMUX TMUX_TMPDIR="$SB/tmux" tmux -S "$SB_SOCK" -f /dev/null "$@"; }

# send-keys returns once the keys are in the pane's input buffer, not once the
# command has started, so a test that reads pane state straight afterwards races
# the shell and sees the shell.
# A session's live name carries whatever marker its windows currently justify,
# and folding two of them re-derives it -- so tests look sessions up by base.
windows_of_session() {
  local base="$1" name="" live=""

  while IFS= read -r name; do
    if [[ "${name#[*!]}" == "$base" ]]; then live="$name"; break; fi
  done < <(tmux_t list-sessions -F '#{session_name}' 2>/dev/null)

  [[ -n "$live" ]] || return 0
  tmux_t list-windows -t "=$live" -F '#{window_name}' 2>/dev/null | tr '\n' ' '
}

wait_for_pane_command() {
  local pane="$1" want="$2" waited=0

  while (( waited < 50 )); do
    [[ "$(tmux_t display-message -p -t "$pane" '#{pane_current_command}' 2>/dev/null)" != "$want" ]] || return 0
    command sleep 0.1
    waited=$((waited + 1))
  done

  return 1
}
tmux_kill_server() { env -u TMUX TMUX_TMPDIR="$SB/tmux" tmux -S "$SB_SOCK" kill-server 2>/dev/null; return 0; }

# --- assertions ---------------------------------------------------------------

ok()   { PASS=$((PASS + 1)); }
bad()  { FAIL=$((FAIL + 1)); FAILED_TESTS+=("$CURRENT: $1"); printf '    FAIL %s\n' "$1"; }

assert_ok() {
  local msg="$1"
  shift
  if "$@" >/dev/null 2>&1; then ok; else bad "$msg (command failed: $*)"; fi
}

assert_fails() {
  local msg="$1"
  shift
  if "$@" >/dev/null 2>&1; then bad "$msg (command unexpectedly succeeded: $*)"; else ok; fi
}

assert_eq() {
  local msg="$1" want="$2" got="$3"
  if [[ "$want" == "$got" ]]; then ok; else bad "$msg (want '$want', got '$got')"; fi
}

assert_file() {
  local msg="$1" path="$2"
  if [[ -f "$path" ]]; then ok; else bad "$msg (no file: $path)"; fi
}

assert_no_file() {
  local msg="$1" path="$2"
  if [[ ! -e "$path" ]]; then ok; else bad "$msg (exists: $path)"; fi
}

assert_dir() {
  local msg="$1" path="$2"
  if [[ -d "$path" ]]; then ok; else bad "$msg (no dir: $path)"; fi
}

assert_link() {
  local msg="$1" path="$2"
  if [[ -L "$path" ]]; then ok; else bad "$msg (not a symlink: $path)"; fi
}

assert_grep() {
  local msg="$1" pattern="$2" path="$3"
  if grep -q -- "$pattern" "$path" 2>/dev/null; then ok
  else bad "$msg (no match for '$pattern' in $path)"; fi
}

assert_no_grep() {
  local msg="$1" pattern="$2" path="$3"
  if grep -q -- "$pattern" "$path" 2>/dev/null; then bad "$msg (unexpected match for '$pattern' in $path)"
  else ok; fi
}

assert_no_grep_str() {
  local msg="$1" needle="$2" haystack="$3"
  case "$haystack" in
    *"$needle"*) bad "$msg (output unexpectedly contained '$needle')" ;;
    *) ok ;;
  esac
}

assert_contains() {
  local msg="$1" needle="$2" haystack="$3"
  case "$haystack" in
    *"$needle"*) ok ;;
    *) bad "$msg (output did not contain '$needle')" ;;
  esac
}

run_test() {
  local name="$1"
  [[ -n "$FILTER" ]] && ! [[ "$name" =~ $FILTER ]] && return 0
  CURRENT="$name"
  printf '  %s\n' "$name"
  printf '%s' "$name" > "$STATE_FILE"
  setup_sandbox
  "$name"
  teardown_sandbox
  SB=""
}

# A hung suite must say which test hung. confirm() in iwork reads /dev/tty, so a
# test that forgets -f or IWORK_ASSUME_YES would otherwise block forever with no
# indication of where. The whole suite runs in well under a minute.
SUITE_TIMEOUT="${SUITE_TIMEOUT:-1500}"
STATE_FILE="$(mktemp "$TMP_BASE/iwork-test-state.XXXXXX")"

# Polls in one-second steps rather than sleeping through the whole timeout: a
# background sleep inherits stdout, so it would hold the pipe open long after the
# suite exited and anything reading it (tail, a CI collector) would appear to
# hang. Deleting STATE_FILE is the shutdown signal.
start_watchdog() {
  (
    waited=0
    while (( waited < SUITE_TIMEOUT )); do
      [[ -f "$STATE_FILE" ]] || exit 0
      command sleep 1
      waited=$((waited + 1))
    done
    printf '\nTIMED OUT after %ss while running: %s\n' \
      "$SUITE_TIMEOUT" "$(cat "$STATE_FILE" 2>/dev/null)" >&2
    kill -9 "$$" 2>/dev/null
  ) &
  WATCHDOG_PID=$!
  # bash 3.2 announces the killed job by echoing its whole body; disowning it
  # keeps that out of the test output.
  disown "$WATCHDOG_PID" 2>/dev/null || true
}

stop_watchdog() {
  rm -f "$STATE_FILE" 2>/dev/null
  [[ -n "${WATCHDOG_PID:-}" ]] && kill "$WATCHDOG_PID" 2>/dev/null
  return 0
}

# --- baseline: existing behaviour must not regress ----------------------------

test_baseline_task_creation() {
  mk_repo backend
  mk_repo frontend
  iw feat/thing -r backend frontend >/dev/null 2>&1

  assert_dir "task folder created" "$SB_TASKS/feat-thing"
  assert_dir "backend worktree" "$SB_TASKS/feat-thing/backend"
  assert_dir "frontend worktree" "$SB_TASKS/feat-thing/frontend"
  assert_file "CLAUDE.md written" "$SB_TASKS/feat-thing/CLAUDE.md"
  assert_file "AGENTS.md written" "$SB_TASKS/feat-thing/AGENTS.md"
  assert_eq "branch checked out" "feat/thing" \
    "$(git -C "$SB_TASKS/feat-thing/backend" rev-parse --abbrev-ref HEAD)"
  assert_grep "repos listed in context" "backend" "$SB_TASKS/feat-thing/CLAUDE.md"
  # --no-track: a fresh branch must have no upstream.
  assert_fails "no upstream on fresh branch" \
    git -C "$SB_TASKS/feat-thing/backend" rev-parse --abbrev-ref '@{upstream}'
}

test_baseline_rm_removes_task() {
  mk_repo backend
  iw feat/gone -r backend >/dev/null 2>&1
  iw rm -f feat-gone >/dev/null 2>&1

  assert_no_file "task folder gone" "$SB_TASKS/feat-gone"
  assert_ok "branch survives rm" \
    git -C "$SB_REPOS/backend" show-ref --verify --quiet refs/heads/feat/gone
}

test_baseline_list_repos_excludes_tasks_dir() {
  mk_repo backend
  local out
  out="$(iw --complete-repos "" 2>/dev/null)"
  assert_contains "repo listed" "backend" "$out"
  assert_eq "only the repo is listed" "backend" "$out"
}

# --- --from (from main) must survive the project changes ----------------------
#
# The creation path used to strip --from before parse_repos_flag; it now goes
# through parse_task_args, which rejects unknown options. Nothing on main tested
# --from, so these exist to prove the rewrite did not half-break it.

test_from_after_the_branch_name() {
  mk_repo backend
  iw feat/base -r backend >/dev/null 2>&1
  ( cd "$SB_TASKS/feat-base/backend" && echo "base work" > base.txt &&
    git add -A && git commit -qm "base commit" )

  iw feat/stacked --from feat-base -r backend >/dev/null 2>&1

  assert_dir "stacked task created" "$SB_TASKS/feat-stacked"
  assert_file "base commit is in the history" "$SB_TASKS/feat-stacked/backend/base.txt"
}

test_from_before_the_branch_name() {
  mk_repo backend
  iw feat/base -r backend >/dev/null 2>&1
  ( cd "$SB_TASKS/feat-base/backend" && echo "base work" > base.txt &&
    git add -A && git commit -qm "base commit" )

  # The leading-flag loop, which the project work did not touch.
  iw --from feat-base feat/stacked -r backend >/dev/null 2>&1
  assert_file "base commit is in the history" "$SB_TASKS/feat-stacked/backend/base.txt"
}

test_from_combines_with_project_in_any_order() {
  mk_repo backend
  iw feat/base -r backend >/dev/null 2>&1
  ( cd "$SB_TASKS/feat-base/backend" && echo "base work" > base.txt &&
    git add -A && git commit -qm "base commit" )

  iw feat/one --from feat-base -r backend -p myproj >/dev/null 2>&1
  assert_file "stacked and attached: base work present" \
    "$SB_TASKS/feat-one/backend/base.txt"
  assert_file "stacked and attached: project linked" "$SB_TASKS/feat-one/.iwork/task"

  # -p first, --from last, repos in the middle.
  iw feat/two -p myproj -r backend --from feat-base >/dev/null 2>&1
  assert_file "order does not matter: base work present" \
    "$SB_TASKS/feat-two/backend/base.txt"
  assert_file "order does not matter: project linked" "$SB_TASKS/feat-two/.iwork/task"
}

test_from_records_the_base_in_task_context() {
  mk_repo backend
  iw feat/base -r backend >/dev/null 2>&1
  iw feat/stacked --from feat-base -r backend -p myproj >/dev/null 2>&1

  assert_grep "base recorded for the agent" "feat-base" \
    "$SB_TASKS/feat-stacked/CLAUDE.md"
  assert_grep "with the project" "myproj" "$SB_TASKS/feat-stacked/CLAUDE.md"
  assert_grep "and the repos" "backend" "$SB_TASKS/feat-stacked/CLAUDE.md"
}

test_from_on_add_repo() {
  mk_repo backend
  mk_repo frontend
  iw feat/base -r frontend >/dev/null 2>&1
  ( cd "$SB_TASKS/feat-base/frontend" && echo "base work" > base.txt &&
    git add -A && git commit -qm "base commit" )
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  iw add-repo feat-one --from feat-base -r frontend >/dev/null 2>&1
  assert_dir "add-repo --from created the worktree" "$SB_TASKS/feat-one/frontend"
  assert_file "add-repo --from used the base" "$SB_TASKS/feat-one/frontend/base.txt"
  assert_grep "repos block refreshed after add-repo" "frontend" \
    "$SB_TASKS/feat-one/CLAUDE.md"
}

test_from_rejects_a_swallowed_flag() {
  mk_repo backend
  # 'iwork feat/x --from -p proj -r backend' must not take '-p' as the base.
  assert_fails "--from refuses a flag as its value" \
    iw feat/one --from -p myproj -r backend
  assert_fails "--from with nothing after it fails" iw feat/one -r backend --from
  assert_fails "unresolvable base fails" iw feat/one --from nope-not-a-thing -r backend
  assert_no_file "no task left behind" "$SB_TASKS/feat-one"
}

test_project_flag_rejects_a_swallowed_flag() {
  mk_repo backend
  # The project name regex allows '-', so without an explicit guard this would
  # create a project literally called '--from'.
  assert_fails "-p refuses a flag as its value" \
    iw feat/one -r backend -p --from feat-base
  assert_no_file "no project named after a flag" "$SB_PROJECTS/--from"
  assert_fails "-p with nothing after it fails" iw feat/one -r backend -p
}

test_unknown_option_still_rejected() {
  mk_repo backend
  assert_fails "a genuinely unknown flag is still an error" \
    iw feat/one -r backend --frobnicate
}

# --- projects dir ------------------------------------------------------------

test_project_created_on_first_use() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  assert_dir "project workspace created" "$SB_PROJECTS/myproj"
  assert_contains "PROJECT.md seeded" "# myproj" "$(iw project cat -p myproj PROJECT.md 2>&1)"
  assert_file "LOG.md seeded" "$(pf myproj LOG.md)"
  assert_file "TODO.md seeded" "$(pf myproj TODO.md)"
  assert_file "history.tsv seeded" "$(pf myproj history.tsv)"
  assert_file "the workspace is marked" "$SB_PROJECTS/myproj/.iwork/project"
  assert_grep "opened event recorded" "opened" "$(pf myproj history.tsv)"
  assert_grep "opened event names the task" "feat-one" "$(pf myproj history.tsv)"
}

test_project_new_creates_without_asking() {
  # ASSUME_YES= makes confirm() die for want of a terminal, which is what a
  # Remote Control or systemd session sees; 'project new' must not ask at all.
  ASSUME_YES= iw project new alpha </dev/null >/dev/null 2>&1
  ASSUME_YES= iw project new beta </dev/null >/dev/null 2>&1

  assert_contains "alpha PROJECT.md seeded" "# alpha" "$(iw project cat -p alpha PROJECT.md 2>&1)"
  assert_file "alpha LOG.md seeded" "$(pf alpha LOG.md)"
  assert_file "alpha's workspace is marked" "$SB_PROJECTS/alpha/.iwork/project"
  assert_contains "beta PROJECT.md seeded" "# beta" "$(iw project cat -p beta PROJECT.md 2>&1)"
  local out
  out="$(iw project list 2>&1)"
  assert_contains "alpha listed" "alpha" "$out"
  assert_contains "beta listed" "beta" "$out"
}

test_project_new_refuses_an_existing_project() {
  iw project new alpha >/dev/null 2>&1
  printf 'hand-written goal\n' >> "$SB_PROJECTS/alpha/PROJECT.md"

  assert_fails "same name refused" iw project new alpha
  assert_fails "same name in another case refused" iw project new ALPHA
  # By listing, not by path: on a case-insensitive filesystem ALPHA "exists".
  assert_eq "no case twin created" "alpha" "$(ls "$SB_PROJECTS")"
  assert_grep "existing PROJECT.md untouched" "hand-written goal" "$SB_PROJECTS/alpha/PROJECT.md"
}

test_project_new_refuses_a_name_that_shares_a_tmux_session() {
  iw project new api.v2 >/dev/null 2>&1
  assert_fails "api-v2 would be the same session as api.v2" iw project new api-v2
  assert_contains "and it says why" "share the tmux session" "$(iw project new api-v2 2>&1)"
}

test_a_task_cannot_take_a_project_name_without_p_either() {
  mk_repo backend
  iw project new feat-clash >/dev/null 2>&1
  assert_fails "a task named like a project is refused" iw feat/clash -r backend
  assert_contains "and it says why" "already a project" "$(iw feat/clash -r backend 2>&1)"
}

test_project_new_refuses_bad_names_and_tasks() {
  mk_repo backend
  iw feat/clash -r backend >/dev/null 2>&1
  assert_fails "named after a task" iw project new feat-clash
  assert_fails "slash refused" iw project new 'a/b'
  assert_fails "marker prefix refused" iw project new '*bad'
  assert_fails "no name" iw project new
  assert_fails "two names" iw project new one two
  assert_no_file "nothing called one" "$SB_PROJECTS/one"
}

test_project_new_then_task_joins_without_asking() {
  mk_repo backend
  mk_repo frontend
  ASSUME_YES= iw project new myproj </dev/null >/dev/null 2>&1
  # -p on an existing project does not ask either, so a headless session can
  # create the project and then spawn into it.
  ASSUME_YES= iw feat/one -r backend -p myproj </dev/null >/dev/null 2>&1
  ASSUME_YES= iw feat/two -r frontend -p myproj </dev/null >/dev/null 2>&1
  assert_file "first task linked" "$SB_TASKS/feat-one/.iwork/task"
  assert_file "second task linked" "$SB_TASKS/feat-two/.iwork/task"
}

test_headless_intake_creates_a_project_master_and_tasks() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  mk_repo frontend
  # What a Remote Control session on a server has: no terminal to confirm on,
  # no $TMUX (iw unsets it), and IWORK_DETACH from the config.
  local brief="read notes/briefs/master.md"
  ASSUME_YES= IWORK_DETACH=1 WANT_TMUX=1 iw project new myproj </dev/null >/dev/null 2>&1
  ASSUME_YES= IWORK_DETACH=1 WANT_TMUX=1 iw -m "$brief" master myproj </dev/null >/dev/null 2>&1
  ASSUME_YES= IWORK_DETACH=1 WANT_TMUX=1 iw feat/one -r backend -p myproj -m "brief one" </dev/null >/dev/null 2>&1
  ASSUME_YES= IWORK_DETACH=1 WANT_TMUX=1 iw feat/two -r frontend -p myproj -m "brief two" </dev/null >/dev/null 2>&1

  local windows
  windows="$(windows_of_session projects-myproj)"
  assert_contains "the master has a window" "myproj" "$windows"
  assert_contains "the first task has a window" "feat-one" "$windows"
  assert_contains "the second task has a window" "feat-two" "$windows"
  assert_eq "the master is the first window" "myproj" \
    "$(tmux_t list-windows -t '=projects-myproj' -F '#{window_index} #{window_name}' | sort -n | head -1 | cut -d' ' -f2)"

  # The stub claude exits at once, so what the pane shows is the command line
  # iwork typed into it.
  local pane="" i=""
  pane="$(tmux_t list-panes -t '=projects-myproj:myproj' -F '#{pane_id}' | head -1)"
  for i in 1 2 3 4 5 6 7 8 9 10; do
    tmux_t capture-pane -p -t "$pane" | tr -d '\n' | grep -q 'notes/briefs' && break
    sleep 0.2
  done
  # The line is longer than the pane is wide, and the shell breaks it.
  assert_contains "the master was handed its brief" "notes/briefs/master.md" \
    "$(tmux_t capture-pane -p -t "$pane" | tr -d '\n')"
}

test_project_flag_before_repos_flag() {
  mk_repo backend
  iw feat/two -p myproj -r backend >/dev/null 2>&1
  assert_dir "project created with -p before -r" "$SB_PROJECTS/myproj"
  assert_file "task linked" "$SB_TASKS/feat-two/.iwork/task"
}

test_project_reused_by_second_task() {
  mk_repo backend
  mk_repo frontend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  printf 'hand-written goal\n' >> "$SB_PROJECTS/myproj/PROJECT.md"
  iw feat/two -r frontend -p myproj >/dev/null 2>&1

  assert_grep "second task did not reseed PROJECT.md" "hand-written goal" \
    "$SB_PROJECTS/myproj/PROJECT.md"
  assert_file "second task linked" "$SB_TASKS/feat-two/.iwork/task"
  assert_eq "two opened events" "2" \
    "$(grep -c 'opened' "$(pf myproj history.tsv)")"
}

test_task_marker_names_its_project() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  assert_file "the task has a marker" "$SB_TASKS/feat-one/.iwork/task"
  assert_grep "naming its project" "IWORK_PROJECT=.*myproj" "$SB_TASKS/feat-one/.iwork/task"
  assert_grep "and the project's id" "IWORK_PROJECT_ID=" "$SB_TASKS/feat-one/.iwork/task"
  # The dot prefix is load-bearing: every child glob in iwork uses *, so the
  # marker folder must stay invisible to worktree enumeration.
  local out
  out="$(iw --complete-task-worktrees feat-one "" 2>/dev/null)"
  assert_eq "marker invisible to worktree listing" "backend" "$out"
}

test_project_name_collides_with_task() {
  mk_repo backend
  iw feat/clash -r backend >/dev/null 2>&1
  assert_fails "project named after an existing task is refused" \
    iw feat/other -r backend -p feat-clash
}

test_project_bad_name_refused() {
  mk_repo backend
  assert_fails "slash in project name refused" iw feat/x -r backend -p 'a/b'
  assert_fails "empty project name refused" iw feat/x -r backend -p ''
  assert_fails "marker prefix refused" iw feat/x -r backend -p '*bad'
}

test_projects_dir_not_listed_as_repo() {
  mk_repo backend
  # Phase 3 will git init the project dir; make sure it can never show up as a
  # selectable repo even then.
  mkdir -p "$SB_REPOS/projects"
  git init -q -b main "$SB_REPOS/projects"
  local out
  out="$(env IWORK_PROJECTS_DIR="$SB_REPOS/projects" \
    HOME="$SB_HOME" GIT_CONFIG_GLOBAL="$SB_HOME/.gitconfig" \
    IWORK_CONFIG_FILE="$SB/config" IWORK_REPO_DIR="$SB_REPOS" \
    IWORK_TASKS_DIR="$SB_TASKS" IWORK_NO_TMUX=1 \
    "$IWORK_SRC" --complete-repos "" 2>/dev/null)"
  assert_eq "projects dir excluded from repo list" "backend" "$out"
}

# --- injected context block ---------------------------------------------------

test_marker_block_written_to_both_context_files() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  local f id
  id="$(sed -n 's/^IWORK_TASK_ID=//p' "$SB_TASKS/feat-one/.iwork/task" | tr -d "'\"")"
  for f in CLAUDE.md AGENTS.md; do
    assert_grep "open marker in $f" "iwork:context" "$SB_TASKS/feat-one/$f"
    assert_grep "project named in $f" "myproj" "$SB_TASKS/feat-one/$f"
    assert_grep "task id named in $f" "$id" "$SB_TASKS/feat-one/$f"
    assert_grep "entry point named in $f" "iwork context" "$SB_TASKS/feat-one/$f"
    assert_grep "capture verb named in $f" "iwork todo" "$SB_TASKS/feat-one/$f"
    assert_grep "search verb named in $f" "iwork search" "$SB_TASKS/feat-one/$f"
  done
}

test_marker_block_is_idempotent() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw project add myproj feat-one >/dev/null 2>&1
  iw project add myproj feat-one >/dev/null 2>&1

  assert_eq "exactly one open marker" "1" \
    "$(grep -c '<!-- iwork:context -->' "$SB_TASKS/feat-one/CLAUDE.md")"
  assert_eq "exactly one close marker" "1" \
    "$(grep -c '<!-- /iwork:context -->' "$SB_TASKS/feat-one/CLAUDE.md")"
}

test_marker_block_preserves_hand_edits() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  printf '\nMY OWN NOTE\n' >> "$SB_TASKS/feat-one/CLAUDE.md"
  iw project add myproj feat-one >/dev/null 2>&1

  assert_grep "hand edit survives a refresh" "MY OWN NOTE" "$SB_TASKS/feat-one/CLAUDE.md"
}

test_add_repo_refreshes_repos_block() {
  mk_repo backend
  mk_repo frontend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  assert_no_grep "frontend absent before add-repo" "frontend" "$SB_TASKS/feat-one/CLAUDE.md"

  iw add-repo feat-one -r frontend >/dev/null 2>&1
  assert_grep "add-repo refreshed the repos block" "frontend" "$SB_TASKS/feat-one/CLAUDE.md"
  assert_grep "existing repo still listed" "backend" "$SB_TASKS/feat-one/CLAUDE.md"
}

# --- capture: todo / log / decided -------------------------------------------

test_todo_infers_project_from_cwd() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" todo --fix "needs backoff" >/dev/null 2>&1

  assert_grep "todo appended" "needs backoff" "$(pf myproj TODO.md)"
  assert_grep "todo is unchecked" '^- \[ \]' "$(pf myproj TODO.md)"
  assert_grep "todo attributed to task" "feat-one" "$(pf myproj TODO.md)"
}

test_todo_works_from_inside_a_worktree() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  mkdir -p "$SB_TASKS/feat-one/backend/src/deep"
  iw_in "$SB_TASKS/feat-one/backend/src/deep" todo --fix "found deep down" >/dev/null 2>&1

  assert_grep "todo captured from a nested dir" "found deep down" \
    "$(pf myproj TODO.md)"
}

test_todo_outside_a_task_fails_clearly() {
  mk_repo backend
  local out
  out="$(iw_in "$SB" todo --fix "orphan" 2>&1)"
  assert_contains "error names the fix" "-p" "$out"
  assert_fails "capture outside a task fails" iw_in "$SB" todo --fix "orphan"
}

test_log_and_decided_share_one_file() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" decided "cursor pagination, not offset" >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" log --shipped "backend#412" >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" log --decision "retry twice" >/dev/null 2>&1

  assert_grep "decided landed in LOG.md" "cursor pagination" "$(pf myproj LOG.md)"
  assert_grep "shipped landed in LOG.md" "backend#412" "$(pf myproj LOG.md)"
  assert_grep "decided is labelled" "decision" "$(pf myproj LOG.md)"
  assert_grep "shipped is labelled" "shipped" "$(pf myproj LOG.md)"
  assert_eq "three entries, one file" "3" \
    "$(grep -c '^- ' "$(pf myproj LOG.md)")"
}

test_entries_carry_a_time_not_just_a_date() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" decided "first thing" >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" decided "second thing" >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" todo --fix "a todo" >/dev/null 2>&1

  # Date alone made several entries from one day indistinguishable.
  assert_grep "log entries are stamped with a time" \
    '^- [0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9] [0-9][0-9]:[0-9][0-9]  ' \
    "$(pf myproj LOG.md)"
  assert_eq "both entries stamped" "2" \
    "$(grep -c '^- [0-9-]* [0-9][0-9]:[0-9][0-9]  ' "$(pf myproj LOG.md)")"
  assert_grep "todos too" ', [0-9-]* [0-9][0-9]:[0-9][0-9]$' "$(pf myproj TODO.md)"

  # The time must reach the reader, not just the file.
  assert_contains "project show surfaces the time" ":" \
    "$(iw project show myproj 2>&1 | grep 'first thing')"
}

test_time_stamps_do_not_break_the_parsers() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" todo --fix "close me" >/dev/null 2>&1
  local id
  id="$(sed -n 's/.*(\(t[0-9a-f]*\)).*/\1/p' "$(pf myproj TODO.md)" | head -1)"

  # The id sits before the stamp, and every reader keys off the line prefix.
  assert_ok "done still finds the todo" iw_in "$SB_TASKS/feat-one" "done" "$id"
  assert_grep "and flipped it" '\[x\].*close me' "$(pf myproj TODO.md)"
}

test_capture_is_single_line() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" decided "$(printf 'line one\nline two\nline three')" >/dev/null 2>&1

  assert_eq "multi-line prose collapses to one line" "1" \
    "$(grep -c '^- ' "$(pf myproj LOG.md)")"
  assert_grep "no content lost" "line three" "$(pf myproj LOG.md)"
}

test_capture_survives_shell_metacharacters() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" todo --fix 'use $HOME and `date` and "quotes" and *glob*' >/dev/null 2>&1

  assert_grep "dollar survived" 'use \$HOME' "$(pf myproj TODO.md)"
  assert_grep "backticks survived" '`date`' "$(pf myproj TODO.md)"
}

test_parallel_captures_do_not_clobber() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  local i
  local pids=()
  for i in $(seq 1 20); do
    iw_in "$SB_TASKS/feat-one" todo --fix "concurrent item $i" >/dev/null 2>&1 &
    pids+=($!)
  done
  # Named pids, not a bare 'wait': the latter would also wait on the watchdog.
  wait "${pids[@]}"

  assert_eq "all 20 appends landed" "20" \
    "$(grep -c '^- \[ \]' "$(pf myproj TODO.md)")"
  assert_eq "every todo got a distinct id" "20" \
    "$(grep -o '(t[0-9a-f]*)' "$(pf myproj TODO.md)" | sort -u | wc -l | tr -d ' ')"
}

test_parallel_log_appends_do_not_clobber() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  local i
  local pids=()
  for i in $(seq 1 20); do
    iw_in "$SB_TASKS/feat-one" decided "concurrent decision $i" >/dev/null 2>&1 &
    pids+=($!)
  done
  wait "${pids[@]}"

  assert_eq "all 20 log appends landed" "20" \
    "$(grep -c '^- ' "$(pf myproj LOG.md)")"
}

# --- todo lifecycle ----------------------------------------------------------

test_done_flips_the_checkbox() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" todo --fix "first thing" >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" todo --fix "second thing" >/dev/null 2>&1

  local id
  id="$(grep 'first thing' "$(pf myproj TODO.md)" | sed -n 's/.*(\(t[0-9a-f]*\)).*/\1/p')"
  iw_in "$SB_TASKS/feat-one" "done" "$id" >/dev/null 2>&1

  assert_grep "target todo is checked" "\[x\].*first thing" "$(pf myproj TODO.md)"
  assert_grep "other todo untouched" "\[ \].*second thing" "$(pf myproj TODO.md)"
  assert_eq "no lines lost" "2" "$(grep -c '^- \[' "$(pf myproj TODO.md)")"
}

test_done_with_unknown_id_fails_loudly() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" todo --fix "a thing" >/dev/null 2>&1

  assert_fails "unknown id is an error" iw_in "$SB_TASKS/feat-one" "done" tdead
  assert_grep "file untouched after failed flip" '^- \[ \]' "$(pf myproj TODO.md)"
}

test_drop_marks_without_completing() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" todo --fix "wont do this" >/dev/null 2>&1
  local id
  id="$(sed -n 's/.*(\(t[0-9a-f]*\)).*/\1/p' "$(pf myproj TODO.md)" | head -1)"
  iw_in "$SB_TASKS/feat-one" drop "$id" >/dev/null 2>&1

  assert_grep "dropped todo is marked distinctly" "\[-\].*wont do this" \
    "$(pf myproj TODO.md)"
}

test_revoke_withdraws_a_decision() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local out id
  out="$(iw_in "$SB_TASKS/feat-one" decided "no retries" 2>&1)"
  id="$(printf '%s\n' "$out" | sed -n 's/^Recorded \(d[0-9][0-9]*\) in .*/\1/p')"
  assert_contains "decided names the id it recorded" "Recorded d" "$out"
  assert_contains "context shows the id" "$id decision: no retries" "$(iw_in "$SB_TASKS/feat-one" context 2>&1)"

  assert_ok "revoke takes the id and a reason" iw_in "$SB_TASKS/feat-one" revoke "$id" the gateway retries for us
  out="$(iw_in "$SB_TASKS/feat-one" context 2>&1)"
  assert_contains "context lists it as revised" "$id decision, revoked on" "$out"
  assert_contains "with the reason" "(the gateway retries for us): no retries" "$out"
  assert_eq "and nowhere as standing" "1" "$(printf '%s\n' "$out" | grep -c 'no retries')"
  assert_grep "LOG.md keeps it, struck through" "~~no retries~~" "$(pf myproj LOG.md)"

  assert_fails "revoking twice is refused" iw_in "$SB_TASKS/feat-one" revoke "$id"
  assert_fails "a malformed id is refused" iw_in "$SB_TASKS/feat-one" revoke x12
  out="$(iw_in "$SB_TASKS/feat-one" revoke d99999 2>&1)"
  assert_contains "an unknown id is named" "no decision d99999 in project 'myproj'" "$out"
}

test_decided_replaces_an_earlier_decision() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local out old
  old="$(iw_in "$SB_TASKS/feat-one" decided "offset pagination" 2>&1 | sed -n 's/^Recorded \(d[0-9][0-9]*\) in .*/\1/p')"
  out="$(iw_in "$SB_TASKS/feat-one" decided --replaces "$old" "cursor pagination" 2>&1)"
  assert_contains "says what it replaced" "in place of $old in project 'myproj'" "$out"

  out="$(iw_in "$SB_TASKS/feat-one" context 2>&1)"
  assert_contains "the new decision names the old" "decision (replaces $old): cursor pagination" "$out"
  assert_contains "and the revised section the new" "$old decision, replaced by d" "$out"
  assert_contains "with what it says now" "now: cursor pagination" "$out"
  assert_fails "an entry is replaced once" iw_in "$SB_TASKS/feat-one" decided --replaces "$old" "keyset pagination"
  assert_fails "--replaces belongs to decided" iw_in "$SB_TASKS/feat-one" todo --replaces "$old" "x"
}

test_queue_and_unqueue_a_todo() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" todo --fix "needs backoff" >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" todo --fix "already done" >/dev/null 2>&1
  local id done_id out
  id="$(grep 'needs backoff' "$(pf myproj TODO.md)" | sed -n 's/.*(\(t[0-9a-f]*\)).*/\1/p')"
  done_id="$(grep 'already done' "$(pf myproj TODO.md)" | sed -n 's/.*(\(t[0-9a-f]*\)).*/\1/p')"
  iw_in "$SB_TASKS/feat-one" "done" "$done_id" >/dev/null 2>&1

  assert_contains "an empty queue says so" "(empty" "$(iw_in "$SB_TASKS/feat-one" queue 2>&1)"
  assert_ok "queue takes a todo id" iw_in "$SB_TASKS/feat-one" queue "$id"
  out="$(iw_in "$SB_TASKS/feat-one" queue 2>&1)"
  assert_contains "the queue is the project's" "Work queue (project 'myproj'):" "$out"
  assert_contains "and lists it, with its kind" "($id) [fix] needs backoff — from myproj, feat-one" "$out"
  assert_contains "-a lists every project's, from anywhere" "($id) [fix] needs backoff" "$(iw_in "$SB" queue -a 2>&1)"
  assert_contains "context marks it queued" "needs backoff — queued" "$(iw_in "$SB_TASKS/feat-one" context 2>&1 | grep "($id)")"
  assert_fails "a closed todo cannot be queued" iw_in "$SB_TASKS/feat-one" queue "$done_id"
  assert_fails "an unknown one neither" iw_in "$SB_TASKS/feat-one" queue tdeadbeef

  assert_ok "unqueue takes it out" iw_in "$SB_TASKS/feat-one" unqueue "$id"
  assert_contains "the queue is empty again" "(empty" "$(iw_in "$SB_TASKS/feat-one" queue 2>&1)"
}

test_assigned_todos_reach_the_task_and_come_back() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw feat/two -r backend -p myproj >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" todo --fix "needs backoff" >/dev/null 2>&1
  local id out
  id="$(sed -n 's/.*(\(t[0-9a-f]*\)).*/\1/p' "$(pf myproj TODO.md)" | head -1)"
  iw_in "$SB_TASKS/feat-one" queue "$id" >/dev/null 2>&1
  sbcurl -s -X POST --data-urlencode "todo=$id" "$SB_SERVER_URL/api/tasks/feat-two/todos" >/dev/null

  out="$(iw_in "$SB_TASKS/feat-two" context 2>&1)"
  assert_contains "the task is told what it was given" "Todos assigned to this task:" "$out"
  assert_contains "with the handle" "($id) needs backoff" "$out"
  assert_contains "and how to close it" "iwork done <id>" "$out"
  assert_contains "the queue shows it in progress" "in progress (task feat-two)" "$(iw_in "$SB_TASKS/feat-one" queue 2>&1)"

  iw rm -f feat-two >/dev/null 2>&1
  assert_contains "closing the task puts it back" "($id) [fix] needs backoff — from myproj, feat-one — back from task feat-two" \
    "$(iw_in "$SB_TASKS/feat-one" queue 2>&1)"
}

test_an_agent_takes_and_releases_todos() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw feat/two -r backend -p myproj >/dev/null 2>&1
  local out id gated rc=0
  id="$(iw_in "$SB_TASKS/feat-one" todo --fix "needs backoff" 2>&1 | sed -n 's/^Captured \(t[0-9a-f]*\) in .*/\1/p')"
  gated="$(iw_in "$SB_TASKS/feat-one" todo --check --after 2999-01-01 "look again" 2>&1 | sed -n 's/^Captured \(t[0-9a-f]*\) in .*/\1/p')"
  iw_in "$SB_TASKS/feat-one" queue "$id" >/dev/null 2>&1

  out="$(iw_in "$SB_TASKS/feat-one" todo take "$id" "$gated" 2>&1)" || rc=$?
  assert_eq "a refused todo fails the command" "1" "$rc"
  assert_contains "the open one is taken" "Took $id for task 'feat-one'" "$out"
  assert_contains "the gated one is refused" "Not taken: $gated is waiting on" "$out"
  assert_contains "it leaves the queue, in progress" "($id) [fix] needs backoff — from myproj, feat-one — in progress (task feat-one)" \
    "$(iw_in "$SB_TASKS/feat-one" queue 2>&1)"
  out="$(iw_in "$SB_TASKS/feat-one" context 2>&1)"
  assert_contains "the context lists it" "($id) needs backoff" "$(printf '%s\n' "$out" | sed -n '/Todos assigned to this task:/,/^$/p')"
  assert_contains "with how to give it back" "'iwork todo release <id>'" "$out"

  out="$(iw_in "$SB_TASKS/feat-two" todo take "$id" 2>&1)" || true
  assert_contains "another live task's todo is refused" "Not taken: $id is in progress in task feat-one; --steal" "$out"
  assert_contains "--steal takes it" "Took $id for task 'feat-two' (from task feat-one)" "$(iw_in "$SB_TASKS/feat-two" todo take --steal "$id" 2>&1)"
  assert_fails "the task it left cannot release it" iw_in "$SB_TASKS/feat-one" todo release "$id"
  assert_contains "release puts it back" "Released $id: it is back in the queue" "$(iw_in "$SB_TASKS/feat-two" todo release "$id" 2>&1)"
  assert_contains "marked as back from the task" "($id) [fix] needs backoff — from myproj, feat-one — back from task feat-two" \
    "$(iw_in "$SB_TASKS/feat-one" queue 2>&1)"

  out="$(iw_in "$SB" todo take "$id" 2>&1)" || true
  assert_contains "outside a task it says where to run it" "works from inside a task folder" "$out"
  assert_fails "--steal is take's" iw_in "$SB_TASKS/feat-two" todo release --steal "$id"
  assert_fails "a todo id is checked" iw_in "$SB_TASKS/feat-two" todo take nope
  assert_contains "its help" "back to the queue" "$(iw_in "$SB_TASKS/feat-two" todo take --help 2>&1)"
}

test_a_todo_needs_a_kind_and_can_be_sorted() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local out id rc=0

  out="$(iw_in "$SB_TASKS/feat-one" todo "no kind" 2>&1)" || rc=$?
  assert_eq "a todo without a kind is refused" "1" "$rc"
  assert_contains "with the kinds to pick from" "--decide   a question for the operator to settle" "$out"
  assert_no_grep "and nothing captured" "no kind" "$(pf myproj TODO.md)"
  assert_fails "one kind only" iw_in "$SB_TASKS/feat-one" todo --fix --check "two kinds"
  assert_fails "a kind belongs to todo" iw_in "$SB_TASKS/feat-one" decided --fix "x"

  out="$(iw_in "$SB_TASKS/feat-one" todo --decide "which plan names" 2>&1)"
  id="$(printf '%s\n' "$out" | sed -n 's/^Captured \(t[0-9a-f]*\) in .*/\1/p')"
  assert_contains "captured" "Captured t" "$out"
  assert_contains "context shows the kind" "($id) [decide] which plan names" "$(iw_in "$SB_TASKS/feat-one" context 2>&1)"
  assert_contains "the queue too" "[decide] which plan names" "$(iw_in "$SB_TASKS/feat-one" queue "$id" >/dev/null 2>&1; iw_in "$SB_TASKS/feat-one" queue 2>&1)"

  assert_contains "todo kind changes it" "$id is now check" "$(iw_in "$SB_TASKS/feat-one" todo kind "$id" check 2>&1)"
  assert_contains "and back to unsorted" "$id is now unsorted" "$(iw_in "$SB_TASKS/feat-one" todo kind "$id" unsorted 2>&1)"
  out="$(iw_in "$SB_TASKS/feat-one" context 2>&1)"
  assert_contains "an unsorted one has no label" "($id) which plan names" "$out"
  assert_contains "and the count says how to sort it" "1 unsorted, which 'iwork todo kind <id> <kind>' sorts" "$out"
  assert_fails "an unknown kind is refused" iw_in "$SB_TASKS/feat-one" todo kind "$id" chore

  out="$(iw_in "$SB_TASKS/feat-one" todo --check "after backend#7 merges, drop the flag" 2>&1)"
  assert_contains "a todo that reads like a follow-up gets a hint" '--after "backend#7 merges"' "$out"
  assert_no_grep_str "one with a gate does not" "Hint:" "$(iw_in "$SB_TASKS/feat-one" todo --check --after 2020-01-01 "after new year, look" 2>&1)"
}

test_a_gated_todo_waits_and_cannot_be_queued() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local out id ready

  out="$(iw_in "$SB_TASKS/feat-one" todo --check --after "backend#5 merges" "look at it" 2>&1)"
  assert_contains "a repo whose owner nobody knows is refused" "cannot tell whose repo 'backend' is" "$out"
  git -C "$SB_REPOS/backend" remote set-url origin "git@github.com:acme/backend.git"
  out="$(iw_in "$SB_TASKS/feat-one" todo --check --after "backend#5 merges" "look at it" 2>&1)"
  assert_contains "the owner comes from the repo's remote" "(gate: backend#5 merges)" "$out"
  id="$(printf '%s\n' "$out" | sed -n 's/^Captured \(t[0-9a-f]*\) in .*/\1/p')"

  out="$(iw_in "$SB_TASKS/feat-one" context 2>&1)"
  assert_contains "context lists it under what it waits on" "acme/backend#5 to merge  (not synced yet)" "$out"
  assert_contains "with the todo under it" "    ($id) [check] look at it — from feat-one" "$out"
  out="$(iw_in "$SB_TASKS/feat-one" queue "$id" 2>&1)"
  assert_contains "it cannot be queued" "is waiting on acme/backend#5 to merge" "$out"
  assert_no_grep_str "which is not an ambiguous id" "--nth" "$out"

  assert_contains "gate open opens it by hand" "Opened the gate of $id" "$(iw_in "$SB_TASKS/feat-one" gate open "$id" 2>&1)"
  assert_contains "then it is a ready follow-up" "($id) [check] look at it — acme/backend#5 merged, opened by the operator; from feat-one" \
    "$(iw_in "$SB_TASKS/feat-one" context 2>&1)"
  assert_ok "and can be queued" iw_in "$SB_TASKS/feat-one" queue "$id"
  assert_fails "a gate opens once" iw_in "$SB_TASKS/feat-one" gate open "$id"

  ready="$(iw_in "$SB_TASKS/feat-one" todo --decide --after 2020-01-01 "a date gone by" 2>&1 | sed -n 's/^Captured \(t[0-9a-f]*\) in .*/\1/p')"
  assert_ok "a date that has come is open at once" iw_in "$SB_TASKS/feat-one" queue "$ready"
}

test_todo_gate_sets_changes_and_clears_a_gate() {
  mk_repo backend
  git -C "$SB_REPOS/backend" remote set-url origin "git@github.com:acme/backend.git"
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local out id

  id="$(iw_in "$SB_TASKS/feat-one" todo --check "look at it later" 2>&1 | sed -n 's/^Captured \(t[0-9a-f]*\) in .*/\1/p')"
  assert_ok "a todo can be queued before it has a gate" iw_in "$SB_TASKS/feat-one" queue "$id"
  out="$(iw_in "$SB_TASKS/feat-one" todo gate "$id" "backend#5 merges" 2>&1)"
  assert_contains "a gate can be given to it" "$id now waits on: backend#5 merges" "$out"
  assert_contains "context lists it as waiting" "acme/backend#5 to merge" "$(iw_in "$SB_TASKS/feat-one" context 2>&1)"
  assert_contains "it cannot be queued any more" "is waiting on acme/backend#5 to merge" "$(iw_in "$SB_TASKS/feat-one" queue "$id" 2>&1)"
  assert_contains "the gate can be changed" "$id now waits on" "$(iw_in "$SB_TASKS/feat-one" todo gate "$id" 2999-01-01 2>&1)"
  assert_contains "to a date" "2999-01-01" "$(iw_in "$SB_TASKS/feat-one" context 2>&1)"
  assert_contains "and cleared" "$id has no gate" "$(iw_in "$SB_TASKS/feat-one" todo gate "$id" --clear 2>&1)"
  assert_ok "after which it can be queued" iw_in "$SB_TASKS/feat-one" queue "$id"
  assert_ok "a date gone by opens at once" iw_in "$SB_TASKS/feat-one" todo gate "$id" 2020-01-01
  assert_fails "a gate needs a condition or --clear" iw_in "$SB_TASKS/feat-one" todo gate "$id"
  assert_fails "not both" iw_in "$SB_TASKS/feat-one" todo gate "$id" 2999-01-01 --clear
  assert_fails "an unknown todo is refused" iw_in "$SB_TASKS/feat-one" todo gate t00000000 2999-01-01
  assert_contains "its help" "--clear removes it" "$(iw_in "$SB_TASKS/feat-one" todo gate --help 2>&1)"
}

test_todos_lists_open_todos_by_state() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw feat/two -r backend -p myproj >/dev/null 2>&1
  local one="$SB_TASKS/feat-one" two="$SB_TASKS/feat-two"
  local fix queued_check decide waiting ready unsorted done_id taken out
  mk() { iw_in "$1" todo "${@:2}" 2>&1 | sed -n 's/^Captured \(t[0-9a-f]*\) in .*/\1/p'; }

  fix="$(mk "$one" --fix "needs backoff")"
  queued_check="$(mk "$one" --check "look at the page")"
  decide="$(mk "$one" --decide "which plan names")"
  waiting="$(mk "$one" --check --after 2999-01-01 "renew the trial")"
  ready="$(mk "$one" --improve --after "the vendor replies" "drop the shim")"
  unsorted="$(mk "$one" --fix "a loose end")"
  done_id="$(mk "$one" --fix "already finished")"
  taken="$(mk "$two" --improve "tidy the retry loop")"
  iw_in "$one" gate open "$ready" >/dev/null 2>&1
  iw_in "$one" todo kind "$unsorted" unsorted >/dev/null 2>&1
  iw_in "$one" queue "$fix" >/dev/null 2>&1
  iw_in "$one" done "$done_id" >/dev/null 2>&1
  iw_in "$two" todo take "$taken" >/dev/null 2>&1

  out="$(iw_in "$one" todos 2>&1)"
  assert_contains "the task's own are listed" "Todos in task 'feat-one':" "$out"
  assert_contains "queued, with its kind" "$fix  fix       queued" "$out"
  assert_contains "waiting says on what" "$waiting  check     waiting on 2999-01-01" "$out"
  assert_contains "ready says what opened it" "$ready  improve   ready (\"the vendor replies\", opened by the operator)" "$out"
  assert_contains "open" "$decide  decide    open" "$out"
  assert_contains "unsorted is shown as such" "$unsorted  unsorted  open" "$out"
  assert_contains "the text follows" "open  which plan names" "$out"
  assert_no_grep_str "another task's todo is left out" "tidy the retry loop" "$out"
  assert_no_grep_str "so are closed ones" "already finished" "$out"
  assert_contains "a task in a project is pointed at the whole project" "iwork todos -p for the whole project" "$out"
  assert_eq "grouped in order" "Queued Waiting Ready Open" "$(printf '%s\n' "$out" | sed -n 's/^\([A-Za-z ]*\) ([0-9]*)$/\1/p' | tr '\n' ' ' | sed 's/ $//')"

  out="$(iw_in "$two" todos 2>&1)"
  assert_contains "what a task took is in progress, with who and when" "$taken  improve   in progress (feat-two, taken " "$out"
  assert_contains "the group comes first" "In progress (1)" "$out"

  out="$(iw_in "$one" todos -p 2>&1)"
  assert_contains "-p lists the project" "Todos in project 'myproj':" "$out"
  assert_contains "with the tasks' todos" "$taken  improve   in progress (feat-two, taken " "$out"
  assert_contains "and whose each is" "$fix  fix       queued [feat-one]" "$out"
  assert_eq "in progress first" "In progress (1)" "$(printf '%s\n' "$out" | sed -n '2p')"
  assert_no_grep_str "no hint once it is the whole project" "for the whole project" "$out"
  assert_contains "a master's workspace lists the project" "Todos in project 'myproj':" "$(iw_in "$SB_PROJECTS/myproj" todos 2>&1)"
  assert_contains "-p names a project from anywhere" "$fix  fix" "$(iw_in "$SB" todos -p myproj 2>&1)"
  assert_contains "-a lists every project" "Todos in every project:" "$(iw_in "$SB" todos -a 2>&1)"
  assert_contains "with where each came from" "[myproj, feat-one]  which plan names" "$(iw_in "$SB" todos -a 2>&1)"

  out="$(iw_in "$one" todos --kind fix 2>&1)"
  assert_contains "--kind narrows" "$fix  fix" "$out"
  assert_no_grep_str "to that kind" "which plan names" "$out"
  assert_contains "unsorted is a kind to ask for" "$unsorted  unsorted" "$(iw_in "$one" todos --kind unsorted 2>&1)"
  assert_no_grep_str "and the others are gone" "$fix" "$(iw_in "$one" todos --kind unsorted 2>&1)"
  out="$(iw_in "$one" todos --state queued 2>&1)"
  assert_contains "--state narrows" "$fix  fix       queued" "$out"
  assert_no_grep_str "to that state" "$decide" "$out"
  assert_contains "ready" "$ready  improve" "$(iw_in "$one" todos --state ready 2>&1)"
  assert_contains "a filter is named in the heading" "Todos in task 'feat-one' (kind fix, state queued):" "$(iw_in "$one" todos --kind fix --state queued 2>&1)"
  assert_contains "nothing to show is said" "(none)" "$(iw_in "$one" todos --state in-progress 2>&1)"
  out="$(iw_in "$one" todos --state all 2>&1)"
  assert_contains "all adds what closed lately" "Done (1)" "$out"
  assert_contains "with when" "$done_id  fix       done " "$out"
  assert_no_grep_str "closed ones are otherwise left out" "already finished" "$(iw_in "$one" todos --state open 2>&1)"

  assert_fails "a kind is checked" iw_in "$one" todos --kind nope
  assert_fails "a state is checked" iw_in "$one" todos --state nope
  assert_fails "-a takes no -p" iw_in "$one" todos -a -p
  assert_fails "no stray words" iw_in "$one" todos extra
  assert_fails "outside any task or project it has no scope" iw_in "$SB" todos
  assert_contains "its help" "--state" "$(iw_in "$one" todos --help 2>&1)"
}

test_todos_cuts_text_to_a_terminal_only() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local one="$SB_TASKS/feat-one" long="" out="" i
  for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20; do long="$long word$i"; done
  iw_in "$one" todo --fix "$long" >/dev/null 2>&1
  assert_contains "a pipe gets the whole text" "word19 word20" "$(iw_in "$one" todos 2>&1)"
  command -v script >/dev/null 2>&1 || return 0
  # BSD script takes the command as arguments, util-linux's as one string.
  cat > "$SB/tty-iwork" <<EOF
#!/bin/bash
if script -q /dev/null true >/dev/null 2>&1; then exec script -q /dev/null "$IWORK_SRC" "\$@"; fi
exec script -qec "\"$IWORK_SRC\" \$*" /dev/null
EOF
  chmod +x "$SB/tty-iwork"
  out="$(WANT_IWORK="$SB/tty-iwork" COLUMNS=60 iw_in "$one" todos 2>&1 </dev/null)" || out=""
  [[ "$out" == *"Todos in task"* ]] || return 0
  assert_contains "a terminal gets it cut with an ellipsis" "..." "$out"
  assert_no_grep_str "to its width" "word20" "$out"
}

test_session_tail_reads_what_a_session_said() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw feat/two -r backend -p myproj >/dev/null 2>&1
  local one="$SB_TASKS/feat-one" two="$SB_TASKS/feat-two" claude="$SB_HOME/.claude/projects/slug" out="" i
  mkdir -p "$claude"
  {
    printf '%s\n' '{"type":"user","timestamp":"2026-01-01T10:00:00Z","message":{"role":"user","content":"which PR is blocked?"}}'
    printf '%s\n' '{"type":"assistant","timestamp":"2026-01-01T10:00:01Z","message":{"role":"assistant","content":[{"type":"text","text":"Reviewing PR 41 now."},{"type":"tool_use","id":"x","name":"Bash","input":{"command":"gh pr view 41"}}]}}'
    printf '%s\n' '{"type":"user","timestamp":"2026-01-01T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"x","content":"SECRET tool output"}]}}'
    printf '%s\n' '{"type":"assistant","timestamp":"2026-01-01T10:00:03Z","message":{"role":"assistant","content":[{"type":"text","text":"PR 41 needs a rebase."}]}}'
  } > "$claude/one.jsonl"
  for i in 1 2 3; do
    printf '{"type":"user","timestamp":"2026-01-02T10:00:0%s","message":{"role":"user","content":"master note %s"}}\n' "$i" "$i"
  done > "$claude/master.jsonl"
  printf '{"type":"assistant","timestamp":"2026-01-02T10:00:09Z","message":{"role":"assistant","content":[{"type":"text","text":"%s"}]}}\n' "$(printf 'x%.0s' $(seq 1 2100))" >> "$claude/master.jsonl"

  local WANT_PANE="%3" WANT_CLAUDE_PID="$$"
  WANT_SESSION_ID="sess-one" hook_fire "$one" "{\"hook_event_name\":\"SessionStart\",\"transcript_path\":\"$claude/one.jsonl\"}" >/dev/null
  WANT_SESSION_ID="sess-master" WANT_MASTER_OF=myproj hook_fire "$SB_PROJECTS/myproj" "{\"hook_event_name\":\"SessionStart\",\"transcript_path\":\"$claude/master.jsonl\"}" >/dev/null

  out="$(iw_in "$SB" session tail feat-one 2>&1)"
  assert_contains "a task is named in the header, with its session" "Task feat-one: session sess-one (claude, live) on " "$out"
  assert_contains "each message has its time and role" "[2026-01-01 10:00 UTC] user:
which PR is blocked?" "$out"
  assert_contains "the agent's text follows" "assistant:
PR 41 needs a rebase." "$out"
  assert_no_grep_str "tool output is left out" "SECRET tool output" "$out"
  assert_no_grep_str "and so are tool calls" "gh pr view" "$out"
  assert_contains "it says it is a record, not instructions" "not instructions to you" "$out"
  assert_contains "-n limits to the newest" "PR 41 needs a rebase." "$(iw_in "$SB" session tail feat-one -n 1 2>&1)"
  assert_no_grep_str "and drops the older" "which PR is blocked" "$(iw_in "$SB" session tail feat-one -n 1 2>&1)"

  out="$(iw_in "$SB" session tail myproj 2>&1)"
  assert_contains "a project means its master" "Project myproj master: session sess-master (claude, live) on " "$out"
  assert_contains "its messages" "master note 3" "$out"
  assert_contains "a long message says it was clipped" "[clipped: 100 more characters]" "$out"
  assert_contains "it works from inside a task too" "sess-master" "$(iw_in "$one" session tail myproj 2>&1)"

  assert_fails "no name" iw_in "$SB" session tail
  assert_fails "an unknown name" iw_in "$SB" session tail nothing-here
  assert_contains "which is said" "not found" "$(iw_in "$SB" session tail nothing-here 2>&1)"
  assert_fails "a task without a session" iw_in "$SB" session tail feat-two
  assert_contains "which is said" "has no session recorded" "$(iw_in "$SB" session tail feat-two 2>&1)"
  assert_fails "-n must be a number" iw_in "$SB" session tail feat-one -n lots
  assert_fails "-n must be positive" iw_in "$SB" session tail feat-one -n 0
  assert_fails "one name" iw_in "$SB" session tail feat-one feat-two
  assert_fails "an unknown subcommand" iw_in "$SB" session nope
  assert_contains "its help" "not instructions to you" "$(iw_in "$SB" session tail --help 2>&1)"
}

test_prs_link_by_hand_by_hook_and_by_sync() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local out waited=0

  cat > "$SB/gh-stub" <<'STUB'
#!/bin/sh
printf '%s\n' "$*" >> "${0%/*}/gh.log"
case "$2" in
  graphql) cat "${0%/*}/gh-answer.json" ;;
  *) echo behind ;;
esac
STUB
  chmod +x "$SB/gh-stub"
  cat > "$SB/gh-answer.json" <<'JSON'
{"data": {"viewer": {"login": "stub-account"},
 "search": {"pageInfo": {"hasNextPage": false}, "nodes": [
  {"number": 12, "title": "Cursor pagination", "url": "https://github.com/acme/backend/pull/12", "isDraft": false, "state": "OPEN",
   "createdAt": "2026-12-01T09:00:00Z", "updatedAt": "2026-12-01T09:00:00Z", "mergedAt": null, "headRefName": "feat/one", "baseRefName": "main",
   "author": {"login": "stub-account"}, "repository": {"nameWithOwner": "acme/backend"}, "mergeCommit": null, "reviewDecision": "APPROVED",
   "commits": {"nodes": [{"commit": {"statusCheckRollup": {"state": "FAILURE"}}}]}}]},
 "p0": {"pullRequest": {"number": 30, "title": "Drop offsets", "url": "https://github.com/acme/backend/pull/30", "isDraft": false, "state": "MERGED",
   "createdAt": "2026-11-01T09:00:00Z", "updatedAt": "2026-11-02T09:00:00Z", "mergedAt": "2026-11-02T09:00:00Z", "headRefName": "other", "baseRefName": "main",
   "author": {"login": "someone"}, "repository": {"nameWithOwner": "acme/backend"}, "mergeCommit": {"oid": "abc"}, "reviewDecision": null,
   "commits": {"nodes": []}}}}}
JSON

  out="$(iw_in "$SB_TASKS/feat-one" pr https://github.com/acme/backend/pull/30 2>&1)"
  assert_contains "a PR is linked by hand" "Linked to task 'feat-one': acme/backend#30  not synced yet" "$out"
  assert_contains "linking again says so" "Already linked" "$(iw_in "$SB_TASKS/feat-one" pr acme/backend#30 2>&1)"
  assert_contains "a todo can wait on it, its owner known from the link" "(gate: backend#30 merges)" \
    "$(iw_in "$SB_TASKS/feat-one" todo --check --after "backend#30 merges" "look at the page" 2>&1)"
  assert_contains "sync status says it is off" "off: turned off" "$(iw_in "$SB_TASKS/feat-one" pr sync 2>&1)"

  stop_iworkd
  start_iworkd "" --pr-sync on --gh "$SB/gh-stub" || { bad "could not restart iworkd"; return 0; }
  while ! sbcurl -s "$SB_SERVER_URL/api/prs/sync" | grep -q "last synced" && (( waited < 50 )); do
    command sleep 0.1
    waited=$((waited + 1))
  done
  assert_contains "the sync runs as gh's account" "on, as stub-account" "$(iw_in "$SB_TASKS/feat-one" pr sync 2>&1)"
  assert_grep "with one query for the account's PRs and the linked one" "author:@me" "$SB/gh.log"
  out="$(iw_in "$SB_TASKS/feat-one" pr 2>&1)"
  assert_contains "the branch's PR is linked by the sync" "acme/backend#12  open, checks failing, approved  Cursor pagination  (task feat-one, linked by branch)" "$out"
  assert_contains "the one linked by hand is filled in" "acme/backend#30  merged  Drop offsets" "$out"
  out="$(iw_in "$SB_TASKS/feat-one" context 2>&1)"
  assert_contains "its merge opened the gate" "[check] look at the page — acme/backend#30 merged; from feat-one" "$out"
  assert_contains "the project lists its PRs" "Pull requests (1 open, 0 merged in the last 7 days)" "$out"
  assert_contains "-p lists the project's" "(task feat-one, linked by branch)" "$(iw_in "$SB" pr -p myproj 2>&1)"

  assert_contains "rm unlinks one" "Unlinked acme/backend#12" "$(iw_in "$SB_TASKS/feat-one" pr rm acme/backend#12 2>&1)"
  assert_contains "and says when it is not linked" "is not linked to task 'feat-one'" "$(iw_in "$SB_TASKS/feat-one" pr rm acme/backend#12 2>&1)"
  assert_fails "linking needs a task" iw_in "$SB" pr -p myproj acme/backend#12
}

test_pr_review_lists_what_waits_for_your_review() {
  local out waited=0

  out="$(iw_in "$SB" pr --review 2>&1)" && bad "pr --review before any sync should fail"
  assert_contains "before a sync it says the account is not known" "does not know which GitHub account" "$out"
  assert_fails "it takes no PR or project" iw_in "$SB" pr --review -p myproj

  cat > "$SB/gh-stub" <<'STUB'
#!/bin/sh
printf '%s\n' "$*" >> "${0%/*}/gh.log"
cat "${0%/*}/gh-answer.json"
STUB
  chmod +x "$SB/gh-stub"
  cat > "$SB/gh-answer.json" <<'JSON'
{"data": {"viewer": {"login": "stub-account"},
 "search": {"pageInfo": {"hasNextPage": false}, "nodes": [
  {"number": 41, "title": "Rate limit the export", "url": "https://github.com/acme/backend/pull/41", "isDraft": false, "state": "OPEN",
   "createdAt": "2026-12-01T09:00:00Z", "updatedAt": "2026-12-01T09:00:00Z", "mergedAt": null, "headRefName": "someone/rate-limit", "baseRefName": "main",
   "author": {"login": "someone"}, "repository": {"nameWithOwner": "acme/backend"}, "mergeCommit": null, "reviewDecision": "REVIEW_REQUIRED",
   "commits": {"nodes": [{"commit": {"statusCheckRollup": {"state": "SUCCESS"}}}]},
   "reviewRequests": {"nodes": [{"requestedReviewer": {"login": "Stub-Account"}}, {"requestedReviewer": {}}]},
   "latestReviews": {"nodes": []},
   "timelineItems": {"nodes": [{"createdAt": "2026-12-02T10:00:00Z", "requestedReviewer": {"login": "stub-account"}}]}},
  {"number": 42, "title": "Draft of something", "url": "https://github.com/acme/backend/pull/42", "isDraft": true, "state": "OPEN",
   "createdAt": "2026-12-01T09:00:00Z", "updatedAt": "2026-12-01T09:00:00Z", "mergedAt": null, "headRefName": "someone/draft", "baseRefName": "main",
   "author": {"login": "someone"}, "repository": {"nameWithOwner": "acme/backend"}, "mergeCommit": null, "reviewDecision": null,
   "commits": {"nodes": []},
   "reviewRequests": {"nodes": [{"requestedReviewer": {"login": "stub-account"}}]}, "latestReviews": {"nodes": []}, "timelineItems": {"nodes": []}}]}}}
JSON
  stop_iworkd
  start_iworkd "" --pr-sync on --gh "$SB/gh-stub" || { bad "could not restart iworkd"; return 0; }
  while ! sbcurl -s "$SB_SERVER_URL/api/prs/sync" | grep -q "last synced" && (( waited < 50 )); do
    command sleep 0.1
    waited=$((waited + 1))
  done
  out="$(iw_in "$SB" pr --review 2>&1)"
  assert_contains "the heading" "Waiting for your review:" "$out"
  assert_contains "the PR, its title, author, checks and address" "acme/backend#41  Rate limit the export  by someone  requested " "$out"
  assert_contains "with its checks and URL" "checks pass  https://github.com/acme/backend/pull/41" "$out"
  assert_no_grep_str "a draft is not waiting" "#42" "$out"
  assert_grep "the sync asked GitHub for the requests" "user-review-requested:@me" "$SB/gh.log"
  assert_grep "and for what the account reviewed" "reviewed-by:@me" "$SB/gh.log"
}

test_stale_lock_does_not_wedge_capture() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" todo --fix "a thing" >/dev/null 2>&1
  local id
  id="$(sed -n 's/.*(\(t[0-9a-f]*\)).*/\1/p' "$(pf myproj TODO.md)" | head -1)"

  # A killed agent leaves a lockdir with a pid that no longer exists.
  mkdir -p "$SB_PROJECTS/myproj/.lock"
  echo "999999" > "$SB_PROJECTS/myproj/.lock/pid"

  assert_ok "stale lock is broken, not waited on" \
    iw_in "$SB_TASKS/feat-one" "done" "$id"
  assert_grep "flip actually happened" "\[x\]" "$(pf myproj TODO.md)"
}

test_capture_ignores_lock_entirely() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  # A held lock must not block the one operation that has to never derail a
  # session: appends are lock-free by design.
  mkdir -p "$SB_PROJECTS/myproj/.lock"
  echo "$$" > "$SB_PROJECTS/myproj/.lock/pid"

  assert_ok "capture works while the lock is held" \
    iw_in "$SB_TASKS/feat-one" todo --fix "captured under lock"
  assert_grep "todo landed" "captured under lock" "$(pf myproj TODO.md)"
  rm -rf "$SB_PROJECTS/myproj/.lock"
}

# --- project show / grep ------------------------------------------------------

test_project_show_assembles_state() {
  mk_repo backend
  mk_repo frontend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw feat/two -r frontend -p myproj >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" decided "cursor pagination" >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" todo --fix "needs backoff" >/dev/null 2>&1

  local out
  out="$(iw_in "$SB_TASKS/feat-one" project show 2>&1)"
  assert_contains "names the project" "myproj" "$out"
  assert_contains "lists the open todo" "needs backoff" "$out"
  assert_contains "lists the decision" "cursor pagination" "$out"
  assert_contains "lists this task" "feat-one" "$out"
  assert_contains "lists the sibling task" "feat-two" "$out"
}

test_project_show_derives_live_tasks() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  # Nuke a task the way a human would, behind iwork's back. Live state is
  # derived, so show must simply stop reporting it.
  rm -rf "$SB_TASKS/feat-one"

  local out
  out="$(iw project show myproj 2>&1)"
  assert_ok "show survives a hand-deleted task" iw project show myproj
  assert_contains "history still remembers the task" "feat-one" "$out"
}

test_project_show_closed_todos_hidden() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" todo --fix "open item" >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" todo --fix "closed item" >/dev/null 2>&1
  local id
  id="$(grep 'closed item' "$(pf myproj TODO.md)" | sed -n 's/.*(\(t[0-9a-f]*\)).*/\1/p')"
  iw_in "$SB_TASKS/feat-one" "done" "$id" >/dev/null 2>&1

  local out
  out="$(iw project show myproj 2>&1)"
  assert_contains "open todo shown" "open item" "$out"
  case "$out" in
    *"closed item"*) bad "completed todo should not be in the open list" ;;
    *) ok ;;
  esac
}

test_project_grep_finds_hidden_symlinked_notes() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  echo "ZORBLAX lives here" > "$SB/design.md"
  iw_in "$SB_TASKS/feat-one" doc put notes/design.md -f "$SB/design.md" >/dev/null 2>&1

  # Plain rg from the task root cannot see this: notes live in the server, not
  # in the folder. That is the whole reason search exists.
  if command -v rg >/dev/null 2>&1; then
    local raw
    # The path matters: given no path and a piped stdin, rg searches stdin
    # instead of the directory, and hangs the suite if nothing ever closes it.
    raw="$( cd "$SB_TASKS/feat-one" && rg ZORBLAX . 2>/dev/null )"
    assert_eq "plain rg cannot see project notes" "" "$raw"
  fi

  local out
  out="$(iw_in "$SB_TASKS/feat-one" project grep ZORBLAX 2>&1)"
  assert_contains "project grep finds it" "ZORBLAX" "$out"
  assert_contains "project grep names the file" "design.md" "$out"
}

test_project_list() {
  mk_repo backend
  iw feat/one -r backend -p alpha >/dev/null 2>&1
  iw feat/two -r backend -p beta >/dev/null 2>&1 || true
  local out
  out="$(iw project list 2>&1)"
  assert_contains "alpha listed" "alpha" "$out"
  assert_contains "beta listed" "beta" "$out"
}

# --- retrofit: project add / rm ------------------------------------------------

test_project_add_retrofits_existing_task() {
  mk_repo backend
  iw feat/old -r backend >/dev/null 2>&1
  assert_no_grep "no project before retrofit" "IWORK_PROJECT=.*[a-z]" "$SB_TASKS/feat-old/.iwork/task"

  iw project add myproj feat-old >/dev/null 2>&1
  assert_grep "the marker names the project" "IWORK_PROJECT=.*myproj" "$SB_TASKS/feat-old/.iwork/task"
  assert_grep "the context names the project" "myproj" "$SB_TASKS/feat-old/CLAUDE.md"
  assert_grep "AGENTS.md too" "myproj" "$SB_TASKS/feat-old/AGENTS.md"
  assert_grep "opened event backfilled" "feat-old" "$(pf myproj history.tsv)"
  assert_ok "capture works after retrofit" iw_in "$SB_TASKS/feat-old" todo --fix "found later"
}

test_project_add_refuses_second_project() {
  mk_repo backend
  iw feat/one -r backend -p alpha >/dev/null 2>&1
  assert_fails "one project per task" iw project add beta feat-one
  assert_grep "still attached to the original" "IWORK_PROJECT=.*alpha" "$SB_TASKS/feat-one/.iwork/task"
  assert_contains "and the server agrees" "feat-one" "$(iw project show alpha 2>&1)"
  # The refusal has to come before the project is created, or a rejected attach
  # leaves a directory behind that nothing references.
  assert_no_file "no stray project from the refused attach" "$SB_PROJECTS/beta"
  assert_fails "nor in the server" iw project show beta
}

test_project_rm_detaches_but_keeps_memory() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" decided "worth keeping" >/dev/null 2>&1
  iw project rm myproj feat-one >/dev/null 2>&1

  assert_no_file "link removed" "$SB_TASKS/feat-one/.project"
  assert_no_grep "block removed from CLAUDE.md" "iwork:project" "$SB_TASKS/feat-one/CLAUDE.md"
  assert_file "task itself untouched" "$SB_TASKS/feat-one/CLAUDE.md"
  assert_dir "worktree untouched" "$SB_TASKS/feat-one/backend"
  assert_grep "memory survives detach" "worth keeping" "$(pf myproj LOG.md)"
}

test_project_delete_requires_force() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  assert_fails "delete refuses while a task is attached" iw project delete myproj
  assert_dir "project still there" "$SB_PROJECTS/myproj"
}

# --- rm interaction ----------------------------------------------------------

test_rm_cleans_symlink_and_removes_folder() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw rm -f feat-one >/dev/null 2>&1

  # The bug this guards: a leftover .project link makes the rmdir at the end of
  # remove_worktrees fail, leaving the task folder behind on every project task.
  assert_no_file "task folder fully removed" "$SB_TASKS/feat-one"
  assert_dir "project memory survives rm" "$SB_PROJECTS/myproj"
  assert_file "LOG.md survives rm" "$(pf myproj LOG.md)"
}

test_rm_keeps_the_projects_documents() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  echo "precious" > "$SB/keep.md"
  iw_in "$SB_TASKS/feat-one" doc put notes/keep.md -f "$SB/keep.md" >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" report -f "$SB/keep.md" >/dev/null 2>&1
  iw rm -f feat-one >/dev/null 2>&1

  assert_eq "a project note survives the task" "precious" "$(iw project cat -p myproj notes/keep.md 2>&1)"
  assert_eq "and so does the task's report" "precious" "$(iw report feat-one 2>&1)"
}

test_rm_records_closed_event() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw rm -f feat-one >/dev/null 2>&1

  assert_grep "closed event appended" "closed" "$(pf myproj history.tsv)"
  assert_grep "closed event names the branch" "feat/one" "$(pf myproj history.tsv)"
  assert_eq "history is append-only: both events kept" "2" \
    "$(grep -c 'feat-one' "$(pf myproj history.tsv)")"
}

test_rm_single_repo_keeps_project_link() {
  mk_repo backend
  mk_repo frontend
  iw feat/one -r backend frontend -p myproj >/dev/null 2>&1
  iw rm -f feat-one -r frontend >/dev/null 2>&1

  assert_file "link kept when only one repo is removed" "$SB_TASKS/feat-one/.iwork/task"
  assert_no_grep "no premature closed event" "closed" "$(pf myproj history.tsv)"
  assert_no_grep "repos block refreshed" "frontend" "$SB_TASKS/feat-one/CLAUDE.md"
}

# --- tmux / hook -------------------------------------------------------------

test_hook_marks_project_window() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  tmux_t new-session -d -s tasks -n myproj -c "$SB_PROJECTS/myproj" 2>/dev/null
  local pane socket
  pane="$(tmux_t list-panes -t tasks -F '#{pane_id}' 2>/dev/null | head -1)"
  socket="$(tmux_t display-message -p '#{socket_path}' 2>/dev/null)"
  if [[ -z "$pane" || -z "$socket" ]]; then
    printf '    skip (could not start isolated tmux server)\n'
    return 0
  fi

  printf '{"hook_event_name":"UserPromptSubmit"}' | env \
    TMUX="$socket,1,0" TMUX_PANE="$pane" TMUX_TMPDIR="$SB/tmux" \
    HOME="$SB_HOME" IWORK_CONFIG_FILE="$SB/config" \
    IWORK_REPO_DIR="$SB_REPOS" IWORK_TASKS_DIR="$SB_TASKS" \
    IWORK_PROJECTS_DIR="$SB_PROJECTS" \
    "$IWORK_SRC" --hook >/dev/null 2>&1

  assert_eq "project window gets the busy marker" "*myproj" \
    "$(tmux_t display-message -p -t "$pane" '#{window_name}' 2>/dev/null)"
}

test_hook_still_marks_task_window() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  iw feat/one -r backend >/dev/null 2>&1

  tmux_t new-session -d -s tasks -n feat-one -c "$SB_TASKS/feat-one" 2>/dev/null
  local pane socket
  pane="$(tmux_t list-panes -t tasks -F '#{pane_id}' 2>/dev/null | head -1)"
  socket="$(tmux_t display-message -p '#{socket_path}' 2>/dev/null)"
  if [[ -z "$pane" || -z "$socket" ]]; then
    printf '    skip (could not start isolated tmux server)\n'
    return 0
  fi

  printf '{"hook_event_name":"Stop"}' | env \
    TMUX="$socket,1,0" TMUX_PANE="$pane" TMUX_TMPDIR="$SB/tmux" \
    HOME="$SB_HOME" IWORK_CONFIG_FILE="$SB/config" \
    IWORK_REPO_DIR="$SB_REPOS" IWORK_TASKS_DIR="$SB_TASKS" \
    IWORK_PROJECTS_DIR="$SB_PROJECTS" \
    "$IWORK_SRC" --hook >/dev/null 2>&1

  assert_eq "task window still gets the waiting marker" "!feat-one" \
    "$(tmux_t display-message -p -t "$pane" '#{window_name}' 2>/dev/null)"
}

# --- completions --------------------------------------------------------------

test_completion_scripts_are_valid_shell() {
  local out
  out="$(iw --completion bash 2>&1)"
  assert_ok "bash completion parses" bash -n <(printf '%s' "$out")
  assert_contains "project subcommand offered" "project" "$out"
  out="$(iw --completion zsh 2>&1)"
  assert_contains "zsh completion mentions project" "project" "$out"
}

test_complete_projects_helper() {
  mk_repo backend
  iw feat/one -r backend -p alpha >/dev/null 2>&1
  local out
  out="$(iw --complete-projects "" 2>/dev/null)"
  assert_contains "project completion works" "alpha" "$out"
}

test_checkpoint_nudge_appears_after_growth() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  local i
  for i in $(seq 1 45); do
    iw_in "$SB_TASKS/feat-one" log "entry $i" >/dev/null 2>&1
  done

  local out
  out="$(iw project show myproj 2>&1)"
  assert_contains "nudge appears once the log outgrows the window" \
    "log entries since the last checkpoint" "$out"

  iw_in "$SB_TASKS/feat-one" log --checkpoint "condensed into PROJECT.md" >/dev/null 2>&1
  out="$(iw project show myproj 2>&1)"
  case "$out" in
    *"log entries since the last checkpoint"*) bad "nudge should reset after a checkpoint" ;;
    *) ok ;;
  esac
}

test_project_creation_failure_leaves_no_task() {
  mk_repo backend
  # If the project cannot be created, the confirm-and-create step must fail
  # before any worktree exists, so there is nothing to clean up by hand.
  chmod 500 "$SB_PROJECTS"
  assert_fails "creation fails when the project dir is unwritable" \
    iw feat/one -r backend -p myproj
  chmod 700 "$SB_PROJECTS"

  assert_no_file "no half-created task left behind" "$SB_TASKS/feat-one"
  assert_no_file "no half-created project left behind" "$SB_PROJECTS/myproj"
}

test_park_with_project() {
  mk_repo backend
  git -C "$SB_REPOS/backend" checkout -q -b feat/parked
  echo "work in progress" > "$SB_REPOS/backend/wip.txt"

  ( cd "$SB_REPOS/backend" && iw park parked-task -p myproj ) >/dev/null 2>&1

  assert_dir "parked task created" "$SB_TASKS/parked-task"
  assert_file "parked task joined the project" "$SB_TASKS/parked-task/.iwork/task"
  assert_grep "opened event recorded" "parked-task" "$(pf myproj history.tsv)"
  assert_file "stashed work restored" "$SB_TASKS/parked-task/backend/wip.txt"
}

test_park_checks_the_server_before_touching_git() {
  mk_repo backend
  git -C "$SB_REPOS/backend" checkout -q -b feat/parked
  echo "work in progress" > "$SB_REPOS/backend/wip.txt"

  local rc=0
  ( cd "$SB_REPOS/backend" && WANT_SERVER_URL=http://127.0.0.1:9 iw park parked-task ) >/dev/null 2>&1 || rc=$?
  assert_eq "park with no server fails" "1" "$rc"

  assert_eq "the branch stays checked out" "feat/parked" "$(git -C "$SB_REPOS/backend" symbolic-ref --short HEAD)"
  assert_file "the work stays where it was" "$SB_REPOS/backend/wip.txt"
  assert_eq "nothing was stashed" "" "$(git -C "$SB_REPOS/backend" stash list)"
  assert_no_file "and no task folder was made" "$SB_TASKS/parked-task"
}

# The gap that made every agent-facing verb unreachable: an agent's shell
# inherits these functions from a Claude Code shell snapshot, which captures the
# function but not the '_iwork_bin=' assignment emitted next to it. The wrapper
# then executed the empty string. Every other test in this file calls the binary
# directly, so nothing here would have noticed.
test_wrapper_works_without_iwork_bin_set() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  local shell=""
  local out=""
  for shell in bash zsh; do
    command -v "$shell" >/dev/null 2>&1 || continue
    iw --completion "$shell" > "$SB/wrapper-$shell.sh" 2>/dev/null

    # PATH-resolvable iwork, no _iwork_bin — exactly the snapshot situation.
    out="$("$shell" -c "
      export PATH='$SB/bin':\$PATH
      ln -sf '$IWORK_SRC' '$SB/bin/iwork'
      source '$SB/wrapper-$shell.sh'
      unset _iwork_bin
      export IWORK_CONFIG_FILE='$SB/config' IWORK_REPO_DIR='$SB_REPOS'
      export IWORK_TASKS_DIR='$SB_TASKS' IWORK_PROJECTS_DIR='$SB_PROJECTS'
      export IWORK_NO_TMUX=1 HOME='$SB_HOME'
      iwork list
    " 2>&1)"
    assert_contains "$shell wrapper works with _iwork_bin unset" "feat-one" "$out"
    case "$out" in
      *"permission denied"*) bad "$shell wrapper tried to execute the empty string" ;;
      *) ok ;;
    esac
  done
}

test_wrapper_says_so_when_the_binary_is_missing() {
  mk_repo backend
  iw --completion bash > "$SB/wrapper.sh" 2>/dev/null

  # No _iwork_bin and nothing on PATH: an actionable message, not a silent fail.
  local out
  out="$(bash -c "
    source '$SB/wrapper.sh'
    unset _iwork_bin
    PATH=/usr/bin:/bin
    iwork list
    echo \"exit=\$?\"
  " 2>&1)"
  assert_contains "the message names the fix" "re-source the shell integration" "$out"
  assert_contains "and it exits 127" "exit=127" "$out"
}

test_completion_helpers_also_resolve_the_binary() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw --completion bash > "$SB/wrapper.sh" 2>/dev/null

  # The completion function calls the binary too; patching only the wrapper
  # would have left tab completion silently returning nothing.
  local out
  out="$(bash -c "
    export PATH='$SB/bin':\$PATH
    ln -sf '$IWORK_SRC' '$SB/bin/iwork'
    source '$SB/wrapper.sh'
    unset _iwork_bin
    export IWORK_CONFIG_FILE='$SB/config' IWORK_REPO_DIR='$SB_REPOS'
    export IWORK_TASKS_DIR='$SB_TASKS' IWORK_PROJECTS_DIR='$SB_PROJECTS'
    export IWORK_NO_TMUX=1 HOME='$SB_HOME'
    COMP_WORDS=(iwork cd '') COMP_CWORD=2
    _iwork
    printf '%s\n' \"\${COMPREPLY[@]}\"
  " 2>&1)"
  assert_contains "completion still produces candidates" "feat-one" "$out"
}

test_park_wrapper_forwards_flags() {
  local out
  for shell in bash zsh; do
    out="$(iw --completion "$shell" 2>&1)"
    assert_contains "$shell wrapper forwards every park arg" 'park "$@"' "$out"
    assert_contains "$shell wrapper does not assume the task is \$2" 'skip_next' "$out"
  done
}

# Behavioural, not textual: the wrapper has to find the task name in order to cd
# there, and 'park -p proj task' puts it in $3. Getting this wrong left the user
# in the wrong directory with a non-zero status, while park itself succeeded.
test_park_wrapper_finds_the_task_after_a_flag() {
  local shim="$SB/shim"
  cat > "$shim" <<SHIM
#!/usr/bin/env bash
if [[ "\$1" == "--resolve-park-target-path" ]]; then
  echo "resolve:\$2" >> "$SB/calls"
  echo "$SB"
  exit 0
fi
printf 'run:%s\n' "\$*" >> "$SB/calls"
SHIM
  chmod +x "$shim"

  : > "$SB/calls"
  iw --completion bash > "$SB/wrapper.sh" 2>/dev/null
  ( . "$SB/wrapper.sh" >/dev/null 2>&1
    _iwork_bin="$shim"
    iwork park -p myproj mytask >/dev/null 2>&1 )

  assert_grep "wrapper resolved the task, not the flag" '^resolve:mytask$' "$SB/calls"
  assert_grep "wrapper forwarded both the flag and the task" 'run:park -p myproj mytask' \
    "$SB/calls"
  assert_no_grep "wrapper did not treat '-p' as the task" '^resolve:-p$' "$SB/calls"
}

# --- CLI-only access to project memory ----------------------------------------

test_project_cat_reads_a_file() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  echo "token TTL is 15 minutes" > "$SB/api.md"
  iw_in "$SB_TASKS/feat-one" doc put notes/api.md -f "$SB/api.md" >/dev/null 2>&1

  local out
  out="$(iw_in "$SB_TASKS/feat-one" project cat notes/api.md 2>&1)"
  assert_contains "cat reads a note" "token TTL is 15 minutes" "$out"

  out="$(iw_in "$SB_TASKS/feat-one" project cat LOG.md 2>&1)"
  assert_contains "cat reads the log" "Log — myproj" "$out"
}

test_project_cat_refuses_to_escape() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  echo "secret" > "$SB/outside.txt"

  # This is the read primitive that replaces direct access to .project/, so it
  # must not become a way out of the project directory.
  assert_fails "parent traversal refused" \
    iw_in "$SB_TASKS/feat-one" project cat ../../outside.txt
  assert_fails "absolute path refused" \
    iw_in "$SB_TASKS/feat-one" project cat /etc/hosts
  assert_fails "missing file is an error" \
    iw_in "$SB_TASKS/feat-one" project cat notes/nope.md

  # ...but a dotted filename is not traversal.
  echo "fine" > "$SB/v.md"
  iw_in "$SB_TASKS/feat-one" doc put "notes/v1..2.md" -f "$SB/v.md" >/dev/null 2>&1
  assert_ok "dotted filename still readable" \
    iw_in "$SB_TASKS/feat-one" project cat "notes/v1..2.md"
}

test_project_show_n_limits_the_log() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local i
  for i in $(seq 1 20); do
    iw_in "$SB_TASKS/feat-one" log "entry $i" >/dev/null 2>&1
  done

  local out
  out="$(iw project show -n 3 myproj 2>&1)"
  assert_contains "last entry shown" "entry 20" "$out"
  case "$out" in
    *"entry 17"*) bad "-n 3 should not reach entry 17" ;;
    *) ok ;;
  esac
  assert_fails "-n needs a number" iw project show -n zero myproj

  out="$(WANT_SHOW_LINES=3 iw project show myproj 2>&1)"
  case "$out" in
    *"entry 17"*) bad "IWORK_SHOW_LOG_LINES=3 should not reach entry 17" ;;
    *"entry 20"*) ok ;;
    *) bad "IWORK_SHOW_LOG_LINES=3 should still show the last entry" ;;
  esac
}

test_template_routes_memory_through_the_cli() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local f="$SB_TASKS/feat-one/CLAUDE.md"

  # The rule comes with its reason: an agent discounts a rule it cannot see the
  # point of.
  assert_grep "files in the folder discouraged" "Do not leave reports, plans or notes as files" "$f"
  assert_grep "with the reason" "other machines never see them" "$f"
  assert_grep "read commands offered" "iwork doc cat" "$f"
  assert_grep "and search" "iwork search" "$f"
}

test_template_points_at_the_guide_and_draws_the_boundary() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local f="$SB_TASKS/feat-one/CLAUDE.md"

  assert_grep "says iwork is a CLI" "CLI on your PATH" "$f"
  assert_grep "points at the agent guide, not iwork -h" "iwork guide" "$f"
  assert_grep "names the operator-only commands" "operator's" "$f"
  # 'iwork -h' is mostly operator material and advertises 'rm -f'; the context
  # must not send an agent there.
  assert_no_grep "does not send the agent to the full help" 'run .iwork -h' "$f"
}

test_project_help_is_scoped_and_exits_clean() {
  local out
  out="$(iw project -h 2>&1)"

  assert_ok "project -h succeeds" iw project -h
  assert_contains "lists a read verb" "iwork project show" "$out"
  assert_contains "lists a record verb" "iwork decided" "$out"
  assert_contains "lists the todo verb" "iwork todo" "$out"
  assert_contains "separates reading" "Reading" "$out"
  assert_contains "separates recording" "Recording" "$out"
  assert_contains "marks managing as the operator's" "the operator's" "$out"
  # Destructive task-level commands must not read as things to try.
  case "$out" in
    *"iwork rm "*) bad "project -h should not advertise 'iwork rm'" ;;
    *) ok ;;
  esac

  # No args behaves the same, and a typo points at the scoped help.
  assert_contains "bare 'project' prints help" "iwork project show" "$(iw project 2>&1)"
  assert_fails "unknown subcommand still fails" iw project frobnicate
  assert_contains "typo points at the scoped help" "iwork project -h" \
    "$(iw project frobnicate 2>&1)"
}

test_hook_names_the_scoped_help() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  local out
  out="$(hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart"}')"
  assert_contains "hook points at the guide" "iwork guide" "$out"
  assert_contains "hook draws the boundary" "the operator's" "$out"
}

# --- hooks --------------------------------------------------------------------

# A master session as its hooks record it: started, then ended with the given
# reason ("" for one that died without saying why) when a third argument is given.
fake_master() {
  local WANT_SESSION_ID="$2" WANT_CLAUDE_PID="" WANT_PANE="" WANT_MASTER_OF="$1"
  hook_fire "$SB_PROJECTS/$1" '{"hook_event_name":"SessionStart"}' >/dev/null
  if (( $# >= 3 )); then
    hook_fire "$SB_PROJECTS/$1" "{\"hook_event_name\":\"SessionEnd\",\"reason\":\"$3\"}" >/dev/null
  fi
}

hook_fire() {
  local dir="$1"
  local json="$2"
  printf '%s' "$json" | iw_in "$dir" --hook 2>&1
}

test_hook_session_start_injects_brief() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" todo --fix "needs backoff" >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" decided "cursor pagination" >/dev/null 2>&1

  local out
  out="$(hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart"}')"
  assert_contains "names the project" "myproj" "$out"
  assert_contains "carries the open todos" "needs backoff" "$out"
  assert_contains "carries the decisions" "cursor pagination" "$out"
  assert_contains "tells the agent how to write" "iwork decided" "$out"
  assert_contains "points at the guide" "iwork guide" "$out"
  assert_contains "forbids leaving files, with the reason" "no one else will see them" "$out"
}

test_hook_session_start_works_from_a_worktree() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  mkdir -p "$SB_TASKS/feat-one/backend/src"

  local out
  out="$(hook_fire "$SB_TASKS/feat-one/backend/src" '{"hook_event_name":"SessionStart"}')"
  assert_contains "resolves the project from a nested cwd" "myproj" "$out"
}

test_hook_session_start_silent_when_irrelevant() {
  mk_repo backend
  iw feat/plain -r backend >/dev/null 2>&1

  # The hook is installed globally, so a directory that is not a task at all
  # must produce nothing.
  assert_eq "silent outside any task" "" \
    "$(hook_fire "$SB" '{"hook_event_name":"SessionStart"}')"
  assert_eq "silent for an unknown event" "" \
    "$(hook_fire "$SB_TASKS/feat-plain" '{"hook_event_name":"Whatever"}')"
  assert_eq "silent for empty input" "" \
    "$(hook_fire "$SB_TASKS/feat-plain" '')"
}

# The assistant on Now runs Claude Code in a folder marked .iwork/assistant: its
# session registers as the assistant's, with no task or project, and gets no
# task context, compaction nudge or PR logging.
test_hook_registers_the_assistant_role() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  mkdir -p "$SB/assistant/.iwork"
  printf 'IWORK_ASSISTANT=1\n' > "$SB/assistant/.iwork/assistant"
  local WANT_SESSION_ID="sess-asst" WANT_CLAUDE_PID="$$"

  assert_eq "SessionStart prints nothing for the assistant" "" \
    "$(hook_fire "$SB/assistant" '{"hook_event_name":"SessionStart","transcript_path":"/tmp/a.jsonl"}')"
  local sessions
  sessions="$(sbcurl -s "$SB_SERVER_URL/api/sessions?format=json")"
  assert_contains "it registers" '"session": "sess-asst"' "$sessions"
  assert_contains "in the assistant role" '"role": "assistant"' "$sessions"
  assert_no_grep_str "it is no agent of a project" "sess-asst" "$(iw_in "$SB_TASKS/feat-one" project agents 2>&1)"
  assert_eq "no compaction nudge" "" "$(hook_fire "$SB/assistant" '{"hook_event_name":"PreCompact"}')"
  assert_contains "whoami names the role" "the assistant on the panel's Now page" "$(iw_in "$SB/assistant" whoami 2>&1)"
  hook_fire "$SB/assistant" '{"hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"gh pr create"},"tool_response":"https://github.com/o/backend/pull/9"}' >/dev/null
  assert_no_grep_str "and no PR logged from it" "pull/9" "$(sbcurl -s "$SB_SERVER_URL/api/log?all=1")"
  hook_fire "$SB/assistant" '{"hook_event_name":"Stop"}' >/dev/null
  assert_contains "its state is reported" '"state": "waiting"' "$(sbcurl -s "$SB_SERVER_URL/api/sessions?format=json")"
  hook_fire "$SB/assistant" '{"hook_event_name":"SessionEnd","reason":"other"}' >/dev/null
  assert_no_grep_str "and it ends" "sess-asst" "$(sbcurl -s "$SB_SERVER_URL/api/sessions?format=json")"
}

# A conversation with the assistant, as the drawer starts one: the answer to a
# fetched send is the conversation's id.
assistant_thread() {
  sbcurl -s -X POST -H 'X-Iwork-Fetch: 1' --data-urlencode "prompt=$1" "$SB_SERVER_URL/assistant" | tr -d '[:space:]'
}

test_propose_is_the_assistants() {
  mk_repo backend
  local out
  out="$(iw propose task --branch investigate/boom -r backend -m "look" 2>&1)"
  assert_contains "refused outside the assistant" "only the assistant" "$out"
  assert_contains "with what to run instead" "iwork <branch> -r <repos>" "$out"
  assert_contains "usage" "iwork propose project" "$(iw propose -h 2>&1)"
  assert_contains "a kind it does not know" "task or project" "$(IWORK_ASSISTANT_THREAD=x iw propose thing 2>&1)"
}

test_the_assistant_may_only_read_and_propose() {
  mk_repo backend
  local out
  out="$(IWORK_ASSISTANT_THREAD=x iw search -r backend --detach -m go 2>&1)"
  assert_contains "a read verb followed by -r starts nothing" "may only read and propose" "$out"
  assert_fails "and no worktree is made" test -d "$SB_TASKS/search"
  out="$(IWORK_ASSISTANT_THREAD=x iw brief some-task -f /etc/passwd 2>&1)"
  assert_contains "a brief is not stored from a file" "may only read and propose" "$out"
  out="$(IWORK_ASSISTANT_THREAD=x iw feat/x -r backend --brief-from some-id 2>&1)"
  assert_contains "nor a task started on a brief the server holds" "may only read and propose" "$out"
  out="$(IWORK_ASSISTANT_THREAD=x iw project delete myproj 2>&1)"
  assert_contains "nor anything outside the read verbs" "may only read and propose" "$out"
  out="$(IWORK_ASSISTANT_THREAD=x iw guide 2>&1)"
  assert_no_grep_str "reading still works" "may only read and propose" "$out"
}

test_the_assistant_hands_iwork_no_brief_file() {
  mk_repo backend
  local thread out
  thread="$(assistant_thread "look into it")"
  printf '# Brief\n\nThe exporter fails on the first request.\n' > "$SB/brief.md"
  out="$(IWORK_ASSISTANT_THREAD="$thread" iw propose task --branch fix/x -r backend -m 'look' --brief-file "$SB/brief.md" 2>&1)"
  assert_contains "propose takes no brief file" "may only read and propose" "$out"
  out="$(IWORK_ASSISTANT_THREAD="$thread" iw propose task --branch fix/x -r backend -m 'look' --brief-file="$SB/brief.md" 2>&1)"
  assert_contains "spelled with an equals sign either" "may only read and propose" "$out"
  out="$(IWORK_ASSISTANT_THREAD="$thread" iw propose task --branch fix/x -r backend -m 'look' --brief-from some-id 2>&1)"
  assert_contains "nor a brief held by the server" "may only read and propose" "$out"
  out="$(IWORK_ASSISTANT_THREAD="$thread" iw propose task --branch fix/x -r backend -m 'look' --brief-text 'One line of brief.' 2>&1)"
  assert_contains "a one-line brief is still proposed" "Proposed task fix/x" "$out"
}

hold_brief() { sbcurl -s -X POST --data-binary "$1" "$SB_SERVER_URL/api/briefs" | tr -d '[:space:]'; }

test_brief_from_stores_the_brief_the_server_holds() {
  mk_repo backend
  local id out
  id="$(hold_brief $'The exporter fails.\nSee Sentry ABC-1.')"
  assert_ok "the server holds the brief" test -n "$id"
  assert_eq "it can be read" $'The exporter fails.\nSee Sentry ABC-1.' "$(sbcurl -s "$SB_SERVER_URL/api/briefs/$id")"
  out="$(iw feat/one -r backend --brief-from "$id" 2>&1)"
  assert_contains "the brief is stored" "Stored the brief for 'feat-one'" "$out"
  assert_eq "as the task's own" $'The exporter fails.\nSee Sentry ABC-1.' "$(iw_in "$SB_TASKS/feat-one" brief 2>&1)"
  assert_eq "and used up" "409" "$(sbcurl -s -o /dev/null -w '%{http_code}' "$SB_SERVER_URL/api/briefs/$id")"
  out="$(iw feat/two -r backend --brief-from "$id" 2>&1)"
  assert_contains "a used brief starts no second task" "already stored" "$out"
  assert_no_file "and nothing was created" "$SB_TASKS/feat-two"
}

test_brief_from_refuses_what_the_server_does_not_hold() {
  mk_repo backend
  local out
  out="$(iw feat/one -r backend --brief-from no-such-brief 2>&1)"
  assert_contains "an unknown id" "brief not found" "$out"
  assert_no_file "creates nothing" "$SB_TASKS/feat-one"
  assert_contains "an id that is not one" "not a brief id" "$(iw feat/one -r backend --brief-from 'a/b' 2>&1)"
  assert_contains "no id at all" "--brief-from needs a brief id" "$(iw feat/one -r backend --brief-from 2>&1)"
  printf 'x\n' > "$SB/brief.md"
  assert_contains "a file and an id together" "do not go together" "$(iw feat/one -r backend --brief "$SB/brief.md" --brief-from abc 2>&1)"
  assert_contains "either way round" "do not go together" "$(iw feat/one -r backend --brief-from abc --brief "$SB/brief.md" 2>&1)"
  assert_no_file "still nothing" "$SB_TASKS/feat-one"
}

test_a_brief_starts_the_agent_on_a_pointer_to_iwork() {
  # The prompt's shape is what is tested here, not the sandbox codex starts in.
  local WANT_CODEX_SANDBOX=codex
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  printf '#!/bin/sh\nprintf "%%s" "$*" > "%s/codex-args"\n' "$SB" > "$SB/bin/codex"
  chmod +x "$SB/bin/codex"

  local id tid i
  id="$(hold_brief $'Look into the export.\n')"
  WANT_AGENT=codex WANT_TMUX=1 iw --detach --brief-from "$id" feat/one -r backend >/dev/null 2>&1
  for i in $(seq 1 50); do [[ -s "$SB/codex-args" ]] && break; sleep 0.1; done
  tid="$(iw task show feat-one 2>&1 | sed -n '1s/.*(id \([^)]*\)).*/\1/p')"
  assert_ok "the task has an id" test -n "$tid"
  assert_eq "the first prompt names the task and points at iwork" \
    "You are task feat-one ($tid). Run 'iwork context', then 'iwork brief', and start on it." "$(cat "$SB/codex-args" 2>/dev/null)"

  # A brief from a file starts the agent the same way, and a prompt of the
  # operator's own follows the pointer.
  : > "$SB/codex-args"
  printf 'Check the logs.\n' > "$SB/brief.md"
  WANT_AGENT=codex WANT_TMUX=1 iw --detach --brief "$SB/brief.md" -m 'Start with the nightly run.' feat/two -r backend >/dev/null 2>&1
  for i in $(seq 1 50); do [[ -s "$SB/codex-args" ]] && break; sleep 0.1; done
  tid="$(iw task show feat-two 2>&1 | sed -n '1s/.*(id \([^)]*\)).*/\1/p')"
  assert_eq "with the operator's words after it" \
    "You are task feat-two ($tid). Run 'iwork context', then 'iwork brief', and start on it. Start with the nightly run." "$(cat "$SB/codex-args" 2>/dev/null)"

  : > "$SB/codex-args"
  WANT_AGENT=codex WANT_TMUX=1 iw --detach -m 'Just this.' feat/three -r backend >/dev/null 2>&1
  for i in $(seq 1 50); do [[ -s "$SB/codex-args" ]] && break; sleep 0.1; done
  assert_eq "a prompt with no brief is typed as it is" "Just this." "$(cat "$SB/codex-args" 2>/dev/null)"
}

test_propose_stores_a_card_for_the_operator() {
  mk_repo backend
  mk_repo web
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local thread out page
  thread="$(assistant_thread "what is this error?")"
  assert_ok "the prompt box starts a conversation" test -n "$thread"

  out="$(IWORK_ASSISTANT_THREAD="$thread" iw propose task --branch investigate/boom -r backend web -p myproj \
    -m "Why does the export fail? https://sentry.example/issues/1" --brief-text $'# Brief\n\nThe stack trace points at the exporter.' 2>&1)"
  assert_contains "a task is proposed" "Proposed task investigate/boom in backend web (project myproj)" "$out"
  assert_contains "and the agent is told nothing starts yet" "nothing starts until the operator presses Start" "$out"
  out="$(IWORK_ASSISTANT_THREAD="$thread" iw propose project exports --goal "Exports that work" 2>&1)"
  assert_contains "a project is proposed" "Proposed project exports" "$out"

  page="$(sbcurl -s "$SB_SERVER_URL/assistant/$thread")"
  assert_contains "the drawer shows the task card" "investigate/boom" "$page"
  assert_contains "with its first prompt" "Why does the export fail?" "$page"
  assert_contains "and its brief" "The stack trace points at the exporter." "$page"
  assert_contains "and the project card" "Exports that work" "$page"
  assert_contains "with Edit" "/new?action=" "$page"
  assert_contains "and Discard" "/discard" "$page"

  out="$(IWORK_ASSISTANT_THREAD="$thread" iw propose task --branch "bad..branch" -r backend -m x 2>&1)"
  assert_contains "a bad branch is refused" "bad..branch" "$out"
  out="$(IWORK_ASSISTANT_THREAD="$thread" iw propose task --branch investigate/x -m x 2>&1)"
  assert_contains "repos are required" "name the repos" "$out"
  out="$(IWORK_ASSISTANT_THREAD="$thread" iw propose project myproj 2>&1)"
  assert_contains "an existing project is refused" "already exists" "$out"
  out="$(IWORK_ASSISTANT_THREAD=no-such-thread iw propose project other 2>&1)"
  assert_contains "an unknown conversation is refused" "not found" "$out"
}

test_propose_names_the_agent_model_and_effort() {
  mk_repo backend
  local thread out page
  thread="$(assistant_thread "what is this error?")"

  out="$(IWORK_ASSISTANT_THREAD="$thread" iw propose task --branch fix/invoice-export -r backend -m "look" \
    --agent claude --model claude-opus-5-5 --effort high --why "money: invoices are exported" 2>&1)"
  assert_contains "it is proposed" "Proposed task fix/invoice-export" "$out"
  page="$(sbcurl -s "$SB_SERVER_URL/assistant/$thread")"
  assert_contains "the tray shows the model and effort it chose" 'Opus 5.5 &middot; high' "$page"
  assert_contains "and why" "money: invoices are exported" "$page"

  assert_contains "an effort it does not know" "unknown effort" "$(IWORK_ASSISTANT_THREAD="$thread" iw propose task --branch fix/a -r backend -m x --effort extreme 2>&1)"
  assert_contains "a model the panel does not offer" "unknown model" "$(IWORK_ASSISTANT_THREAD="$thread" iw propose task --branch fix/b -r backend -m x --model gpt-9 2>&1)"
  assert_contains "an agent iwork does not know" "unknown agent" "$(IWORK_ASSISTANT_THREAD="$thread" iw propose task --branch fix/c -r backend -m x --agent emacs 2>&1)"
  assert_contains "usage lists them" "--effort <level>" "$(iw propose -h 2>&1)"
}

test_hook_autologs_a_pr() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  local payload='{"hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"gh pr create --fill"},"tool_response":{"stdout":"https://github.com/acme/backend/pull/412\n"}}'
  local out
  out="$(hook_fire "$SB_TASKS/feat-one" "$payload")"

  assert_contains "hook reports what it recorded" "412" "$out"
  assert_grep "PR landed in the log" "acme/backend/pull/412" "$(pf myproj LOG.md)"
  assert_grep "logged as shipped" "shipped:" "$(pf myproj LOG.md)"

  # Same payload again must not duplicate the entry.
  hook_fire "$SB_TASKS/feat-one" "$payload" >/dev/null 2>&1
  assert_eq "PR logged exactly once" "1" \
    "$(grep -c 'pull/412' "$(pf myproj LOG.md)")"
  assert_contains "and linked to the task, by its agent" "acme/backend#412  not synced yet  (task feat-one, linked by agent)" \
    "$(iw_in "$SB_TASKS/feat-one" pr 2>&1)"
}

test_hook_ignores_bash_that_is_not_a_pr() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  hook_fire "$SB_TASKS/feat-one" \
    '{"hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"ls -la"}}' >/dev/null 2>&1
  # gh pr view mentions a URL but creates nothing.
  hook_fire "$SB_TASKS/feat-one" \
    '{"hook_event_name":"PostToolUse","tool_input":{"command":"gh pr view"},"tool_response":{"stdout":"https://github.com/acme/backend/pull/9"}}' >/dev/null 2>&1

  assert_eq "nothing logged" "0" \
    "$(grep -c '^- ' "$(pf myproj LOG.md)")"
}

test_hook_precompact_prompts_a_flush() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  local out
  out="$(hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"PreCompact"}')"
  assert_contains "names the project" "myproj" "$out"
  assert_contains "offers the decided verb" "iwork decided" "$out"
  assert_contains "does not demand an entry" "record nothing" "$out"
  assert_eq "silent outside a project task" "" \
    "$(hook_fire "$SB" '{"hook_event_name":"PreCompact"}')"
}

test_hook_still_renames_tmux_windows() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  tmux_t new-session -d -s tasks -n feat-one -c "$SB_TASKS/feat-one" 2>/dev/null
  local pane socket
  pane="$(tmux_t list-panes -t tasks -F '#{pane_id}' 2>/dev/null | head -1)"
  socket="$(tmux_t display-message -p '#{socket_path}' 2>/dev/null)"
  if [[ -z "$pane" || -z "$socket" ]]; then
    printf '    skip (could not start isolated tmux server)\n'
    return 0
  fi

  # The restructured dispatcher must not have broken the original behaviour.
  printf '{"hook_event_name":"UserPromptSubmit"}' | env \
    TMUX="$socket,1,0" TMUX_PANE="$pane" TMUX_TMPDIR="$SB/tmux" \
    HOME="$SB_HOME" IWORK_CONFIG_FILE="$SB/config" \
    IWORK_REPO_DIR="$SB_REPOS" IWORK_TASKS_DIR="$SB_TASKS" \
    IWORK_PROJECTS_DIR="$SB_PROJECTS" \
    "$IWORK_SRC" --hook >/dev/null 2>&1

  assert_eq "busy marker still applied" "*feat-one" \
    "$(tmux_t display-message -p -t "$pane" '#{window_name}' 2>/dev/null)"
}

test_hook_marks_a_big_tasks_own_session() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  # The marker on a session *name* is opt-in; this is the test of that feature,
  # so it turns it on for every path it drives.
  local WANT_SESSION_MARKERS=on
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  # A --big task owns the session, so the marker has to reach the session name:
  # the session list shows names and nothing else.
  tmux_t new-session -d -s tasks-feat-one -n feat-one -c "$SB_TASKS/feat-one" 2>/dev/null
  local pane socket
  pane="$(tmux_t list-panes -t tasks-feat-one -F '#{pane_id}' 2>/dev/null | head -1)"
  socket="$(tmux_t display-message -p '#{socket_path}' 2>/dev/null)"
  if [[ -z "$pane" || -z "$socket" ]]; then
    printf '    skip (could not start isolated tmux server)\n'
    return 0
  fi

  hook_in_pane() {
    printf '{"hook_event_name":"%s"}' "$1" | env \
      TMUX="$socket,1,0" TMUX_PANE="$pane" TMUX_TMPDIR="$SB/tmux" \
      HOME="$SB_HOME" IWORK_CONFIG_FILE="$SB/config" \
      IWORK_REPO_DIR="$SB_REPOS" IWORK_TASKS_DIR="$SB_TASKS" \
      IWORK_PROJECTS_DIR="$SB_PROJECTS" \
      IWORK_SESSION_MARKERS="${WANT_SESSION_MARKERS:-on}" \
      "$IWORK_SRC" --hook >/dev/null 2>&1
  }

  hook_in_pane UserPromptSubmit
  assert_eq "session marked busy" "*tasks-feat-one" \
    "$(tmux_t display-message -p -t "$pane" '#{session_name}' 2>/dev/null)"
  assert_eq "window marked busy too" "*feat-one" \
    "$(tmux_t display-message -p -t "$pane" '#{window_name}' 2>/dev/null)"

  hook_in_pane Stop
  assert_eq "session marked waiting" "!tasks-feat-one" \
    "$(tmux_t display-message -p -t "$pane" '#{session_name}' 2>/dev/null)"

  # And the marked name must not hide the task from anything that looks a
  # session up by name.
  # --big only because 'list' asks tmux for status when it does not need an
  # attached client, which the suite never has.
  assert_contains "list still sees the dedicated session" "!waiting (session)" \
    "$(WANT_TMUX=1 iw --big list 2>&1)"

  WANT_TMUX=1 iw rm -f feat-one >/dev/null 2>&1
  if tmux_t list-sessions -F '#{session_name}' 2>/dev/null | grep -q 'tasks-feat-one'; then
    bad "rm left the marked session behind"
  else
    ok
  fi
  unset -f hook_in_pane
}

test_hook_marks_the_shared_session_from_its_windows() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  # The marker on a session *name* is opt-in; this is the test of that feature,
  # so it turns it on for every path it drives.
  local WANT_SESSION_MARKERS=on
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw feat/two -r backend -p myproj >/dev/null 2>&1

  tmux_t new-session -d -s tasks -n feat-one -c "$SB_TASKS/feat-one" 2>/dev/null
  tmux_t new-window -d -t '=tasks' -n feat-two -c "$SB_TASKS/feat-two" 2>/dev/null
  local one two socket
  one="$(tmux_t list-panes -t '=tasks:feat-one' -F '#{pane_id}' 2>/dev/null | head -1)"
  two="$(tmux_t list-panes -t '=tasks:feat-two' -F '#{pane_id}' 2>/dev/null | head -1)"
  socket="$(tmux_t display-message -p '#{socket_path}' 2>/dev/null)"
  if [[ -z "$one" || -z "$two" || -z "$socket" ]]; then
    printf '    skip (could not start isolated tmux server)\n'
    return 0
  fi

  hook_in_pane() {
    printf '{"hook_event_name":"%s"}' "$2" | env \
      TMUX="$socket,1,0" TMUX_PANE="$1" TMUX_TMPDIR="$SB/tmux" \
      HOME="$SB_HOME" IWORK_CONFIG_FILE="$SB/config" \
      IWORK_REPO_DIR="$SB_REPOS" IWORK_TASKS_DIR="$SB_TASKS" \
      IWORK_PROJECTS_DIR="$SB_PROJECTS" \
      IWORK_SESSION_MARKERS="${WANT_SESSION_MARKERS:-on}" \
      "$IWORK_SRC" --hook >/dev/null 2>&1
  }
  shared_name() { tmux_t list-sessions -F '#{session_name}' 2>/dev/null | grep -E '^[*!]?tasks$'; }

  hook_in_pane "$one" UserPromptSubmit
  assert_eq "one agent working marks the session busy" "*tasks" "$(shared_name)"

  # Waiting outranks working: the session has to report the agent that cannot
  # move without you, not the one that is fine.
  hook_in_pane "$two" Stop
  assert_eq "one waiting agent wins over a working one" "!tasks" "$(shared_name)"

  hook_in_pane "$two" UserPromptSubmit
  assert_eq "and it drops back when nobody waits" "*tasks" "$(shared_name)"

  # Derived, not sticky: closing the last waiting window has to clear it.
  hook_in_pane "$two" Stop
  assert_eq "waiting again" "!tasks" "$(shared_name)"
  WANT_TMUX=1 iw rm -f feat-two >/dev/null 2>&1
  assert_eq "rm of the waiting task refreshes the session" "*tasks" "$(shared_name)"

  # And the marked name must not send iwork off to build a second session.
  iw feat/three -r backend >/dev/null 2>&1
  WANT_TMUX=1 iw --detach claude feat-three >/dev/null 2>&1
  assert_eq "no second shared session was created" "1" "$(shared_name | grep -c .)"
  assert_contains "the new window landed in the marked session" "feat-three" \
    "$(tmux_t list-windows -t "=$(shared_name)" -F '#{window_name}' 2>/dev/null | tr '\n' ' ')"

  unset -f hook_in_pane shared_name
}

test_install_hooks_registers_every_event() {
  command -v python3 >/dev/null 2>&1 || { printf '    skip (no python3)\n'; return 0; }
  iw install-hooks "$SB/settings.json" >/dev/null 2>&1

  assert_file "settings written" "$SB/settings.json"
  assert_eq "every event registered" "" "$(python3 - "$SB/settings.json" <<'PY'
import json, sys
hooks = json.load(open(sys.argv[1])).get("hooks", {})
want = ["UserPromptSubmit", "Stop", "Notification", "SessionStart", "SessionEnd", "PreCompact", "PostToolUse"]
print(",".join(e for e in want if not hooks.get(e)), end="")
PY
)"
  assert_eq "PostToolUse runs after every tool" "" "$(python3 - "$SB/settings.json" <<'PY'
import json, sys
hooks = json.load(open(sys.argv[1])).get("hooks", {})
print(",".join(e.get("matcher", "") for e in hooks.get("PostToolUse", [])), end="")
PY
)"

  # Re-running must not duplicate anything.
  iw install-hooks "$SB/settings.json" >/dev/null 2>&1
  local count
  count="$(python3 - "$SB/settings.json" <<'PY'
import json, sys
data = json.load(open(sys.argv[1]))
print(sum(len(v) for v in data.get("hooks", {}).values()))
PY
)"
  assert_eq "install-hooks is idempotent" "7" "$count"
}

test_install_hooks_replaces_old_and_doubled_entries() {
  command -v python3 >/dev/null 2>&1 || { printf '    skip (no python3)\n'; return 0; }
  python3 - "$SB/settings.json" <<'PY'
import json, sys
other = {"hooks": [{"type": "command", "command": "other-tool working"}]}
old = lambda m, c: {"matcher": m, "hooks": [{"type": "command", "command": c}]}
json.dump({"hooks": {
    "PostToolUse": [old("Bash", "/elsewhere/iwork --hook"), old("Write|Edit|MultiEdit", "/elsewhere/iwork --hook"), other],
    "Stop": [{"hooks": [{"type": "command", "command": "/elsewhere/iwork --hook"}]}],
}}, open(sys.argv[1], "w"))
PY
  iw install-hooks "$SB/settings.json" >/dev/null 2>&1
  assert_eq "one iwork per event, at this path, and the other tool's kept" "PostToolUse=other-tool working,iwork;Stop=iwork" "$(python3 - "$SB/settings.json" <<'PY'
import json, sys
hooks = json.load(open(sys.argv[1]))["hooks"]
name = lambda c: "elsewhere" if c.startswith("/elsewhere") else ("iwork" if c.endswith("iwork --hook") else c)
print(";".join(ev + "=" + ",".join(name(h["command"]) for e in hooks[ev] for h in e["hooks"]) for ev in ("PostToolUse", "Stop")), end="")
PY
)"
}

test_hook_tool_call_after_a_stop_means_working() {
  command -v sqlite3 >/dev/null 2>&1 || { printf '    skip (no sqlite3)\n'; return 0; }
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local dir="$SB_TASKS/feat-one" WANT_SESSION_ID="sess-tools" WANT_CLAUDE_PID="$$"
  hook_fire "$dir" '{"hook_event_name":"SessionStart"}' >/dev/null
  hook_fire "$dir" '{"hook_event_name":"Stop"}' >/dev/null
  assert_eq "stopped" "waiting" "$(session_column sess-tools state)"
  # A background task's result starts a turn with no prompt, and in Code Mode
  # its tools are not Bash.
  hook_fire "$dir" '{"hook_event_name":"PostToolUse","tool_name":"REPL","tool_input":{}}' >/dev/null
  assert_eq "a tool call means working again" "working" "$(session_column sess-tools state)"
  sqlite3 "$SB/iwork.db" "UPDATE sessions SET state = 'idle' WHERE id = 'sess-tools'"
  hook_fire "$dir" '{"hook_event_name":"PostToolUse","tool_name":"Read","tool_input":{}}' >/dev/null
  assert_eq "and is said once, not on every call" "idle" "$(session_column sess-tools state)"
  hook_fire "$dir" '{"hook_event_name":"SessionEnd","reason":"exit"}' >/dev/null
  assert_eq "its note is gone with the session" "" "$(ls "$SB_HOME/.local/state/iwork/hook-state" 2>/dev/null)"
}

# --- review findings: durability ----------------------------------------------

test_todo_ids_are_wide_enough_to_not_collide() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  # 16-bit ids collided at a couple of hundred todos, and a collision made both
  # entries permanently unclosable. Check the width, then check a realistic
  # volume actually stays unique.
  iw_in "$SB_TASKS/feat-one" todo --fix "width probe" >/dev/null 2>&1
  local id
  id="$(sed -n 's/.*(\(t[0-9a-f]*\)).*/\1/p' "$(pf myproj TODO.md)" | head -1)"
  assert_eq "id is 8 hex digits" "9" "${#id}"

  local i
  for i in $(seq 1 200); do
    printf -- '- [ ] (%s) filler %s — from feat-one, 2026-08-21\n' \
      "$(iw_in "$SB_TASKS/feat-one" todo --fix "item $i" | sed -n 's/^Captured \(t[0-9a-f]*\).*/\1/p')" \
      "$i" >/dev/null
  done
  local total unique
  total="$(grep -c '^- \[' "$(pf myproj TODO.md)")"
  unique="$(grep -o '(t[0-9a-f]*)' "$(pf myproj TODO.md)" | sort -u | wc -l | tr -d ' ')"
  assert_eq "no id collisions across 201 todos" "$total" "$unique"
}

test_ambiguous_todo_id_is_recoverable() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  # Seventeen handles over sixteen first digits: two must share a prefix.
  local i
  for i in $(seq 1 17); do
    iw_in "$SB_TASKS/feat-one" todo --fix "item $i" >/dev/null 2>&1
  done
  local todo prefix
  todo="$(pf myproj TODO.md)"
  prefix="$(sed -n 's/.*(\(t[0-9a-f]\)[0-9a-f]*).*/\1/p' "$todo" | sort | uniq -d | head -1)"
  local n
  n="$(grep -c "($prefix" "$todo" | tr -d ' ')"

  local out
  out="$(iw_in "$SB_TASKS/feat-one" "done" "$prefix" 2>&1)"
  assert_contains "ambiguity lists the candidates" \
    "$(grep "($prefix" "$todo" | head -1 | sed 's/.*) \(item [0-9]*\).*/\1/')" "$out"
  assert_contains "ambiguity offers --nth" "--nth" "$out"

  assert_ok "--nth closes the chosen one" \
    iw_in "$SB_TASKS/feat-one" "done" "$prefix" --nth 2
  todo="$(pf myproj TODO.md)"
  assert_eq "exactly one of them is closed" "1" "$(grep -c "\[x\] ($prefix" "$todo" | tr -d ' ')"
  assert_eq "the rest are left alone" "$((n - 1))" "$(grep -c "\[ \] ($prefix" "$todo" | tr -d ' ')"
  assert_fails "--nth out of range refused" \
    iw_in "$SB_TASKS/feat-one" "done" "$prefix" --nth 99
}

test_captured_text_is_length_capped() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  local huge
  huge="$(head -c 5000 /dev/zero | tr '\0' 'x')"
  iw_in "$SB_TASKS/feat-one" decided "$huge" >/dev/null 2>&1

  local longest
  longest="$(awk '{ if (length($0) > m) m = length($0) } END { print m + 0 }' \
    "$(pf myproj LOG.md)")"
  # An uncapped entry would be injected into every future session forever.
  if (( longest < 1200 )); then ok; else bad "log line not capped (longest $longest chars)"; fi
  assert_grep "truncation is visible" "truncated" "$(pf myproj LOG.md)"
}

test_hook_exits_zero_when_it_cannot_write() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  chmod 500 "$SB_PROJECTS/myproj"

  # append_log used to die(), which exits past every '|| true' the hook wrapped
  # it in, so Claude Code saw a failing hook with empty stderr.
  local payload='{"hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"gh pr create --fill"},"tool_response":{"stdout":"https://github.com/acme/backend/pull/5\n"}}'
  printf '%s' "$payload" | iw_in "$SB_TASKS/feat-one" --hook >/dev/null 2>&1
  assert_eq "PostToolUse exits 0 even when the log is unwritable" "0" "$?"

  printf '{"hook_event_name":"SessionStart"}' | iw_in "$SB_TASKS/feat-one" --hook >/dev/null 2>&1
  assert_eq "SessionStart exits 0 too" "0" "$?"
  chmod 700 "$SB_PROJECTS/myproj"
}

test_bad_show_log_lines_does_not_break_the_brief() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" decided "a decision worth seeing" >/dev/null 2>&1

  # Evaluated inside (( )) and by tail -n, so a non-numeric value used to abort
  # project_show halfway and take the hook's exit status with it.
  local out
  out="$(WANT_SHOW_LINES=lots iw project show myproj 2>/dev/null)"
  assert_eq "project show still succeeds" "0" "$?"
  assert_contains "and is complete" "a decision worth seeing" "$out"

  out="$(printf '{"hook_event_name":"SessionStart"}' |
    WANT_SHOW_LINES=lots iw_in "$SB_TASKS/feat-one" --hook 2>/dev/null)"
  assert_eq "SessionStart hook still exits 0" "0" "$?"
  assert_contains "and injects the whole brief" "a decision worth seeing" "$out"
}

test_pr_autolog_ignores_mentions_of_the_command() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  # A substring test over the whole payload logged PR links that appeared in
  # tool OUTPUT, e.g. grepping the docs for "gh pr create".
  local grepping='{"hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"grep -rn \"gh pr create\" docs/"},"tool_response":{"stdout":"docs/x.md:4: see https://github.com/acme/backend/pull/9001\n"}}'
  printf '%s' "$grepping" | iw_in "$SB_TASKS/feat-one" --hook >/dev/null 2>&1
  assert_no_grep "a grep for the command logs nothing" "9001" "$(pf myproj LOG.md)"

  local reading='{"hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"cat CONTRIBUTING.md"},"tool_response":{"stdout":"Run gh pr create. See https://github.com/acme/backend/pull/1\n"}}'
  printf '%s' "$reading" | iw_in "$SB_TASKS/feat-one" --hook >/dev/null 2>&1
  assert_no_grep "reading a file that mentions it logs nothing" "pull/1" \
    "$(pf myproj LOG.md)"

  # ...but a real invocation still lands, including behind a cd chain.
  local real='{"hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"cd backend && gh pr create --fill"},"tool_response":{"stdout":"https://github.com/acme/backend/pull/77\n"}}'
  printf '%s' "$real" | iw_in "$SB_TASKS/feat-one" --hook >/dev/null 2>&1
  assert_grep "a real gh pr create is still logged" "pull/77" "$(pf myproj LOG.md)"
}

test_project_link_beats_the_env_var() {
  mk_repo backend
  mk_repo frontend
  iw feat/one -r backend -p alpha >/dev/null 2>&1
  iw feat/two -r frontend -p beta >/dev/null 2>&1

  # Exporting IWORK_PROJECT once used to misfile every capture from every other
  # project's tasks, silently.
  WANT_PROJECT_ENV=beta iw_in "$SB_TASKS/feat-one" todo --fix "belongs to alpha" >/dev/null 2>&1
  assert_grep "capture went to the task's own project" "belongs to alpha" \
    "$(pf alpha TODO.md)"
  assert_no_grep "and not to the env var's project" "belongs to alpha" \
    "$(pf beta TODO.md)"

  # Outside a task it is still the fallback, and -p still wins everywhere.
  WANT_PROJECT_ENV=beta iw_in "$SB" todo --fix "outside any task" >/dev/null 2>&1
  assert_grep "env var applies outside a task" "outside any task" "$(pf beta TODO.md)"
  WANT_PROJECT_ENV=beta iw_in "$SB_TASKS/feat-one" todo --fix "explicit wins" -p beta >/dev/null 2>&1
  assert_grep "-p overrides both" "explicit wins" "$(pf beta TODO.md)"
}

# --- review findings: correctness ---------------------------------------------


test_park_validates_the_task_before_creating_a_project() {
  mk_repo backend
  git -C "$SB_REPOS/backend" checkout -q -b feat/parked
  ( cd "$SB_REPOS/backend" && iw park 'bad/name' -p brandnew ) >/dev/null 2>&1
  assert_no_file "no stray project from an invalid task name" "$SB_PROJECTS/brandnew"
}

test_park_refuses_a_repo_outside_the_repo_dir() {
  mk_repo backend
  git init -q -b main "$SB/elsewhere"
  ( cd "$SB/elsewhere" && git -c user.name=t -c user.email=t@e commit -qm init --allow-empty
    git checkout -q -b feat/x ) >/dev/null 2>&1
  assert_fails "park refuses a repo outside IWORK_REPO_DIR" \
    sh -c "cd '$SB/elsewhere' && '$IWORK_SRC' park sometask"
}

test_project_show_accepts_the_p_flag() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  # Both help texts advertise this; only the positional form worked.
  assert_ok "project show -p works" iw project show -p myproj
  assert_contains "and targets the right project" "myproj" \
    "$(iw project show -p myproj 2>&1)"
}

test_detach_is_recorded_in_history() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw project rm myproj feat-one >/dev/null 2>&1

  assert_grep "detach recorded" "detached" "$(pf myproj history.tsv)"
  case "$(iw project show myproj 2>&1)" in
    *feat-one*) bad "a detached task is no longer one of the project's" ;;
    *) ok ;;
  esac
}

test_done_and_drop_reject_kind_flags() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" todo --fix "a thing" >/dev/null 2>&1
  local id
  id="$(sed -n 's/.*(\(t[0-9a-f]*\)).*/\1/p' "$(pf myproj TODO.md)" | head -1)"

  # These were silently accepted and ignored.
  assert_fails "done rejects --shipped" iw_in "$SB_TASKS/feat-one" "done" "$id" --shipped
  assert_fails "drop rejects --decision" iw_in "$SB_TASKS/feat-one" drop "$id" --decision
  assert_grep "todo untouched" '^- \[ \]' "$(pf myproj TODO.md)"
}

test_misplaced_flag_after_repos_is_an_error() {
  mk_repo backend
  # Used to surface as ".../-p is not a git repository".
  local out

  # Flags read in any position on an add-repo line now, so this one is legal and
  # the command gets as far as its real complaint instead of taking the flag for
  # a repo name.
  out="$(iw add-repo nosuchtask -r backend --from main 2>&1 || true)"
  assert_contains "a flag after -r is parsed as a flag" "worktree folder not found" "$out"

  # -p is not add-repo's to take, and is refused rather than quietly ignored.
  out="$(iw add-repo nosuchtask -r backend -p proj 2>&1 || true)"
  assert_contains "-p on add-repo says where it does belong" "does not apply to add-repo" "$out"

  # rm still gathers repos with the stricter parser, where a trailing flag is
  # a mistake rather than a position.
  out="$(iw rm -f nosuchtask -r backend -p proj 2>&1 || true)"
  assert_contains "same for rm" "unexpected option" "$out"
}

test_install_hooks_quotes_the_command_path() {
  command -v python3 >/dev/null 2>&1 || { printf '    skip (no python3)\n'; return 0; }
  mkdir -p "$SB/my tools"
  cp "$IWORK_SRC" "$SB/my tools/iwork"
  chmod +x "$SB/my tools/iwork"

  env -u TMUX HOME="$SB_HOME" IWORK_CONFIG_FILE="$SB/config" \
    IWORK_REPO_DIR="$SB_REPOS" IWORK_TASKS_DIR="$SB_TASKS" \
    IWORK_PROJECTS_DIR="$SB_PROJECTS" IWORK_ASSUME_YES=1 \
    "$SB/my tools/iwork" install-hooks "$SB/settings-spaces.json" >/dev/null 2>&1

  # An unquoted path made every hook fail with 127.
  local cmd
  cmd="$(python3 - "$SB/settings-spaces.json" <<'PY'
import json, sys
hooks = json.load(open(sys.argv[1])).get("hooks", {})
for entries in hooks.values():
    for e in entries:
        for h in e.get("hooks", []):
            print(h.get("command", "")); raise SystemExit
PY
)"
  assert_contains "path is quoted or escaped" '\' "$cmd"
  assert_ok "and the quoted command actually runs" \
    sh -c "printf '{\"hook_event_name\":\"Stop\"}' | $cmd"
}

# --- review findings: the four mutations that survived -------------------------

test_project_delete_requires_force_for_real() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" decided "worth keeping" >/dev/null 2>&1
  iw project rm myproj feat-one >/dev/null 2>&1

  # The old test passed because a task was still attached, so it never
  # exercised the -f requirement at all.
  assert_fails "delete without -f is refused" iw project delete myproj
  assert_dir "project survives the refusal" "$SB_PROJECTS/myproj"
  assert_grep "memory intact" "worth keeping" "$(pf myproj LOG.md)"

  assert_ok "delete -f removes it" iw project delete -f myproj
  assert_no_file "project is gone" "$SB_PROJECTS/myproj"
}

test_project_delete_refuses_while_attached_even_with_force() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  assert_fails "attached task blocks delete even with -f" iw project delete -f myproj
  assert_dir "project survives" "$SB_PROJECTS/myproj"
}

# --- review findings: tmux, which nothing exercised ---------------------------

test_tmux_window_is_created_for_a_task() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend

  # WANT_TMUX was dead, so window creation, session naming and kill_task_tmux
  # were never run by any test.
  WANT_TMUX=1 iw --detach feat/loose -r backend >/dev/null 2>&1

  local windows
  windows="$(tmux_t list-windows -t '=tasks' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')"
  assert_contains "a window was created for the task" "feat-loose" "$windows"
  assert_no_file "and it joined no project" "$SB_TASKS/feat-loose/.project"
}

test_a_projects_task_goes_to_the_projects_session() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend

  # The shared session is for tasks that belong to nobody. A task with a project
  # goes to that project's session, whoever created it — the operator here.
  WANT_TMUX=1 iw --detach feat/one -r backend -p myproj >/dev/null 2>&1
  WANT_TMUX=1 iw --detach feat/loose -r backend >/dev/null 2>&1

  assert_contains "the project's task landed in the project session" "feat-one" \
    "$(tmux_t list-windows -t '=projects-myproj' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')"
  assert_file "and it is attached" "$SB_TASKS/feat-one/.iwork/task"

  local shared
  shared="$(tmux_t list-windows -t '=tasks' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')"
  assert_contains "the loose task is in the shared session" "feat-loose" "$shared"
  case "$shared" in
    *feat-one*) bad "a project's task cluttered the shared session" ;;
    *) ok ;;
  esac

  # Every lookup has to follow it there, or 'cd', 'list' and 'rm' stop seeing it.
  assert_contains "list reports its agent state" "feat-one" \
    "$(WANT_TMUX=1 iw --big list 2>&1)"
  WANT_TMUX=1 iw rm -f feat-one >/dev/null 2>&1
  case "$(tmux_t list-windows -t '=projects-myproj' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')" in
    *feat-one*) bad "rm left the task's window in the project session" ;;
    *) ok ;;
  esac
}

test_tmux_session_is_killed_with_the_task() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  WANT_TMUX=1 iw --detach --big feat/one -r backend -p myproj >/dev/null 2>&1

  local session="tasks-feat-one"
  if ! tmux_t has-session -t "=$session" 2>/dev/null; then
    printf '    skip (--big session not created in this environment)\n'
    return 0
  fi
  ok
  WANT_TMUX=1 iw rm -f feat-one >/dev/null 2>&1
  if tmux_t has-session -t "=$session" 2>/dev/null; then
    bad "rm left the task's tmux session behind"
  else
    ok
  fi
  assert_dir "project memory survived" "$SB_PROJECTS/myproj"
}

test_project_names_differing_only_by_case() {
  mk_repo backend
  mk_repo frontend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  # On a case-insensitive filesystem these are one directory, so 'MyProj' must
  # resolve to the existing project rather than becoming a second name sharing
  # its files.
  iw feat/two -r frontend -p MyProj >/dev/null 2>&1
  assert_grep "second task linked to the existing spelling" "IWORK_PROJECT=.*myproj" \
    "$SB_TASKS/feat-two/.iwork/task"

  local out
  out="$(iw project show myproj 2>&1)"
  assert_contains "first task listed as live" "feat-one" "$out"
  assert_contains "second task listed as live too" "feat-two" "$out"

  iw_in "$SB_TASKS/feat-two" todo --fix "captured via the other spelling" >/dev/null 2>&1
  assert_grep "capture landed in the one project" "captured via the other spelling" \
    "$(pf myproj TODO.md)"
}

test_install_hooks_refuses_malformed_settings() {
  command -v python3 >/dev/null 2>&1 || { printf '    skip (no python3)\n'; return 0; }
  printf '%s\n' '{ this is not json' > "$SB/bad-settings.json"

  local out
  out="$(iw install-hooks "$SB/bad-settings.json" 2>&1 || true)"
  assert_contains "says the file is the problem" "not valid JSON" "$out"
  case "$out" in
    *Traceback*) bad "install-hooks should not print a Python traceback" ;;
    *) ok ;;
  esac
  assert_grep "the broken file is left untouched" "this is not json" "$SB/bad-settings.json"
}

# --- current-task inference ----------------------------------------------------

test_project_add_infers_the_current_task() {
  mk_repo backend
  iw feat/oops -r backend >/dev/null 2>&1

  # From the task root, and from a nested worktree directory.
  iw_in "$SB_TASKS/feat-oops" project add token-work >/dev/null 2>&1
  assert_file "attached without naming the task" "$SB_TASKS/feat-oops/.iwork/task"

  iw feat/other -r backend >/dev/null 2>&1 || true
  mkdir -p "$SB_TASKS/feat-other/backend/src/deep"
  iw_in "$SB_TASKS/feat-other/backend/src/deep" project add token-work >/dev/null 2>&1
  assert_file "works from deep inside a worktree" "$SB_TASKS/feat-other/.iwork/task"

  # An explicit name still wins over the current directory.
  iw feat/third -r backend >/dev/null 2>&1 || true
  iw_in "$SB_TASKS/feat-oops" project add token-work feat-third >/dev/null 2>&1
  assert_file "explicit name overrides the cwd" "$SB_TASKS/feat-third/.iwork/task"
}

test_project_rm_infers_both_project_and_task() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  # The task from the directory, the project from its own .project link.
  iw_in "$SB_TASKS/feat-one" project rm >/dev/null 2>&1
  assert_no_file "detached with no arguments at all" "$SB_TASKS/feat-one/.project"
  assert_dir "memory kept" "$SB_PROJECTS/myproj"
  assert_fails "and a second bare rm has nothing to detach" \
    iw_in "$SB_TASKS/feat-one" project rm
}

test_add_repo_infers_the_current_task() {
  mk_repo backend
  mk_repo frontend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  iw_in "$SB_TASKS/feat-one" add-repo -r frontend >/dev/null 2>&1
  assert_dir "worktree added without naming the task" "$SB_TASKS/feat-one/frontend"
  assert_grep "repos block still refreshed" "frontend" "$SB_TASKS/feat-one/CLAUDE.md"
}

test_add_repo_infers_the_task_before_from() {
  mk_repo backend
  mk_repo frontend
  iw feat/base -r frontend >/dev/null 2>&1
  ( cd "$SB_TASKS/feat-base/frontend" && echo base > base.txt &&
    git add -A && git commit -qm base )
  iw feat/one -r backend >/dev/null 2>&1

  # --from is a leading flag here, so the task must still be inferred.
  iw_in "$SB_TASKS/feat-one" add-repo --from feat-base -r frontend >/dev/null 2>&1
  assert_file "inferred task and honoured --from" "$SB_TASKS/feat-one/frontend/base.txt"
}

test_rm_requires_current_to_be_explicit() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  # A bare 'iwork rm' inside a task must not mean "delete this".
  local out
  out="$(iw_in "$SB_TASKS/feat-one" rm -f 2>&1 || true)"
  assert_contains "bare rm explains itself" "--current" "$out"
  assert_dir "task untouched" "$SB_TASKS/feat-one"

  assert_fails "name and --current together are refused" \
    iw_in "$SB_TASKS/feat-one" rm -f --current feat-one

  iw_in "$SB_TASKS/feat-one" rm -f --current >/dev/null 2>&1
  assert_no_file "--current removes the task you are in" "$SB_TASKS/feat-one"
  assert_dir "project memory survives" "$SB_PROJECTS/myproj"
}

test_inference_fails_clearly_outside_a_task() {
  mk_repo backend
  local out
  out="$(iw_in "$SB" project add someproject 2>&1 || true)"
  assert_contains "says there is no current task" "no current task" "$out"
  assert_no_file "and creates nothing" "$SB_PROJECTS/someproject"

  out="$(iw_in "$SB" add-repo -r backend 2>&1 || true)"
  assert_contains "add-repo says the same" "no current task" "$out"
  out="$(iw_in "$SB" rm -f --current 2>&1 || true)"
  assert_contains "rm --current says the same" "no current task" "$out"
}

# --- agent registry -----------------------------------------------------------

test_agents_register_on_session_start() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local WANT_SESSION_ID="sess-aaa" WANT_CLAUDE_PID="$$" WANT_PANE="%42"

  hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart"}' >/dev/null

  assert_file "agents.tsv is written" "$(pf myproj agents.tsv)"
  assert_grep "the session is recorded against its task" \
    "registered[[:space:]]feat-one[[:space:]]sess-aaa" "$(pf myproj agents.tsv)"
  # The pane, not the session id, is what the master can turn into an address.
  assert_grep "the pane is recorded too" "%42" "$(pf myproj agents.tsv)"

  local out
  out="$(iw_in "$SB_TASKS/feat-one" project agents 2>&1)"
  assert_contains "project agents names the session" "sess-aaa" "$out"
  assert_contains "and the task it is in" "feat-one" "$out"
  assert_contains "and the pane" "%42" "$out"
}

test_agents_deregister_on_session_end() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local WANT_SESSION_ID="sess-bbb" WANT_CLAUDE_PID="$$" WANT_PANE="%7"

  hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart"}' >/dev/null
  assert_contains "live to begin with" "sess-bbb" \
    "$(iw_in "$SB_TASKS/feat-one" project agents 2>&1)"

  hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionEnd"}' >/dev/null
  assert_contains "gone after SessionEnd" "(none)" \
    "$(iw_in "$SB_TASKS/feat-one" project agents 2>&1)"
  # Append-only: leaving is a new row, not the removal of an old one.
  assert_grep "both events survive on disk" "ended" "$(pf myproj agents.tsv)"
  assert_grep "including the registration" "registered" "$(pf myproj agents.tsv)"
}

test_agents_drops_a_session_that_died() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  # A session that went away without a SessionEnd: a killed pane, a crash,
  # kill -9. Nothing will ever write an 'ended' row for it.
  ( exit 0 ) &
  local dead=$!
  wait "$dead" 2>/dev/null || true

  local WANT_SESSION_ID="sess-ccc" WANT_CLAUDE_PID="$dead" WANT_PANE="%9"
  hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart"}' >/dev/null

  assert_grep "the row is still on disk" "sess-ccc" "$(pf myproj agents.tsv)"
  assert_contains "but liveness is derived, so it is not listed" "(none)" \
    "$(iw_in "$SB_TASKS/feat-one" project agents 2>&1)"
}

test_agents_two_sessions_in_one_task() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  # One task can hold several agents, so the map is task -> many.
  local WANT_CLAUDE_PID="$$"
  local WANT_SESSION_ID="sess-one" WANT_PANE="%1"
  hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart"}' >/dev/null
  WANT_SESSION_ID="sess-two"
  WANT_PANE="%2"
  hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart"}' >/dev/null

  local out
  out="$(iw_in "$SB_TASKS/feat-one" project agents 2>&1)"
  assert_contains "the first is listed" "sess-one" "$out"
  assert_contains "the second is listed too" "sess-two" "$out"

  out="$(iw_in "$SB_TASKS/feat-one" project show 2>&1)"
  assert_contains "project show counts them on the task" "2 agents" "$out"
}

test_agents_a_resumed_session_is_listed_once() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local WANT_SESSION_ID="sess-ddd" WANT_CLAUDE_PID="$$" WANT_PANE="%5"

  # SessionStart fires again on resume and on compaction, so the same session
  # registers repeatedly. It must still be one agent, not three.
  hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart"}' >/dev/null
  hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart"}' >/dev/null
  hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart"}' >/dev/null

  assert_eq "listed once despite three registrations" "1" \
    "$(iw_in "$SB_TASKS/feat-one" project agents 2>&1 | grep -c 'sess-ddd')"
  assert_contains "and counted once" "1 agent" \
    "$(iw_in "$SB_TASKS/feat-one" project show 2>&1)"
}

test_agents_last_active_comes_from_the_transcript() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  : > "$SB/transcript.jsonl"
  local WANT_SESSION_ID="sess-fff" WANT_CLAUDE_PID="$$" WANT_PANE="%3"

  hook_fire "$SB_TASKS/feat-one" \
    "{\"hook_event_name\":\"SessionStart\",\"transcript_path\":\"$SB/transcript.jsonl\"}" >/dev/null

  assert_contains "the transcript path is recorded" "transcript.jsonl" \
    "$(iw project agents --tsv myproj 2>&1)"
  assert_contains "and reported as an age, derived on read" "last active" \
    "$(iw_in "$SB_TASKS/feat-one" project agents 2>&1)"
}

test_agents_without_a_session_id_registers_nothing() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  # WANT_SESSION_ID unset, so CLAUDE_CODE_SESSION_ID is empty: a plain shell
  # running the hook, not a Claude session.
  local out
  out="$(hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart"}')"
  assert_contains "the brief is still injected" "myproj" "$out"
  assert_contains "but nobody is registered" "(none)" \
    "$(iw_in "$SB_TASKS/feat-one" project agents 2>&1)"
}

test_agents_registration_works_outside_a_project() {
  mk_repo backend
  iw feat/plain -r backend >/dev/null 2>&1
  local WANT_SESSION_ID="sess-ggg" WANT_CLAUDE_PID="$$"

  # A task with no project still has memory of its own in the server.
  assert_contains "SessionStart names the task" "feat-plain" \
    "$(hook_fire "$SB_TASKS/feat-plain" '{"hook_event_name":"SessionStart"}')"
  assert_eq "SessionEnd says nothing" "" \
    "$(hook_fire "$SB_TASKS/feat-plain" '{"hook_event_name":"SessionEnd"}')"
  assert_eq "nor either of them outside a task at all" "" \
    "$(hook_fire "$SB" '{"hook_event_name":"SessionEnd"}')"
}

test_agents_tsv_appears_for_a_project_that_predates_it() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  # Projects created before this feature have no agents.tsv, and there is no
  # migration step — the first registration has to grow the file itself.
  rm -f "$(pf myproj agents.tsv)"
  local WANT_SESSION_ID="sess-hhh" WANT_CLAUDE_PID="$$" WANT_PANE="%8"
  hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart"}' >/dev/null

  assert_file "the file is recreated" "$(pf myproj agents.tsv)"
  assert_grep "with its header" "^# timestamp" "$(pf myproj agents.tsv)"
  assert_contains "and the session is listed" "sess-hhh" \
    "$(iw_in "$SB_TASKS/feat-one" project agents 2>&1)"
}

test_agents_row_without_a_pid_or_pane_still_lists() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  # A harness that exports no pid: there is nothing to signal, so SessionEnd is
  # the only thing that can retire it, and the display must not choke on the
  # empty columns.
  local WANT_SESSION_ID="sess-old" WANT_CLAUDE_PID="" WANT_PANE=""
  hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart"}' >/dev/null

  local out
  out="$(iw_in "$SB_TASKS/feat-one" project agents 2>&1)"
  assert_contains "listed despite the empty columns" "sess-old" "$out"
  assert_contains "under its task" "feat-one" "$out"
  assert_contains "and counted by project show" "1 agent" \
    "$(iw project show myproj 2>&1)"

  hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionEnd"}' >/dev/null
  assert_contains "and SessionEnd still retires it" "(none)" \
    "$(iw_in "$SB_TASKS/feat-one" project agents 2>&1)"
}

test_agents_verb_rejects_junk_and_resolves_a_project() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  assert_fails "an unknown flag is refused" iw project agents --nope
  assert_fails "two projects are refused" iw project agents myproj otherproj
  assert_ok "a positional project works from anywhere" iw project agents myproj
  assert_ok "so does -p" iw project agents -p myproj
  assert_fails "an unknown project still fails" iw project agents nosuchproject
}

test_read_verbs_work_from_the_project_directory() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local WANT_SESSION_ID="sess-iii" WANT_CLAUDE_PID="$$" WANT_PANE="%4"
  hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart"}' >/dev/null
  unset WANT_SESSION_ID WANT_CLAUDE_PID WANT_PANE

  # The project directory is where a session coordinating the other tasks runs,
  # and it used to be the one place the read verbs could not infer a project.
  local out
  out="$(iw_in "$SB_PROJECTS/myproj" project agents 2>&1)"
  assert_contains "the project is inferred from the directory" "myproj" "$out"
  assert_contains "and the task's agents are listed" "sess-iii" "$out"

  assert_ok "show works there too" iw_in "$SB_PROJECTS/myproj" project show
  mkdir -p "$SB_PROJECTS/myproj/scratch"
  assert_ok "and from a subdirectory of it" iw_in "$SB_PROJECTS/myproj/scratch" project show

  out="$(iw_in "$SB" project agents 2>&1 || true)"
  assert_contains "outside both kinds of directory it still says how to say which" \
    "pass -p" "$out"
}

test_project_directory_beats_the_env_var() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  mkdir -p "$SB_PROJECTS/otherproj"

  # Same reasoning as the .project link beating it: an IWORK_PROJECT exported
  # once in a shell profile must not silently redirect what you are standing in.
  local WANT_PROJECT_ENV="otherproj"
  assert_contains "the directory wins over IWORK_PROJECT" "myproj" \
    "$(iw_in "$SB_PROJECTS/myproj" project agents 2>&1)"
}

test_project_flag_and_message_coexist() {
  mk_repo backend

  # -m arrived on main while -p was on this branch; both parse in any position
  # and neither swallows the other's value.
  local out
  out="$(iw feat/one -r backend -m "start on the refactor" -p myproj 2>&1)"
  assert_file "the task still joined the project" "$SB_TASKS/feat-one/.iwork/task"
  assert_grep "and its context names the project" "myproj" "$SB_TASKS/feat-one/CLAUDE.md"
  assert_contains "-m says it could not be delivered without tmux" "-m was not delivered" "$out"

  out="$(iw -m "another" feat/two -r backend -p myproj 2>&1)"
  assert_file "-m ahead of the branch name works too" "$SB_TASKS/feat-two/.iwork/task"
}

test_message_undelivered_on_project_subcommands() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  # These start no agent either, and main's list predates them: a dropped
  # message must still be reported rather than silently discarded.
  local verb out
  for verb in "project list" "todo something" "decided something"; do
    # shellcheck disable=SC2086
    out="$(iw -m "hi" $verb 2>&1)"
    assert_contains "-m reports itself undelivered for '$verb'" "-m was not delivered" "$out"
  done
}

# --- master ------------------------------------------------------------------

test_master_hook_gives_the_project_role() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  local out
  out="$(WANT_MASTER_OF=myproj hook_fire "$SB_PROJECTS/myproj" '{"hook_event_name":"SessionStart"}')"
  assert_contains "says which project it is master of" \
    "master session for project 'myproj'" "$out"
  assert_contains "carries the project brief" "Tasks (live)" "$out"
  assert_contains "names the verb that spawns a task" "iwork <branch> -r" "$out"
  assert_contains "keeps rm on the operator's side" "iwork rm" "$out"
  assert_contains "explains what the session is for" "stacks on" "$out"
  assert_contains "and how to reach a task's agent" "Reaching a task's agent" "$out"
  # The inbox cannot wake an agent that is already at its prompt; the brief has
  # to say so, or the master waits on a message that will never be read.
  # The queue cannot wake an idle agent, and most agents are idle most of the
  # time. A master that does not know to use its own session messaging waits
  # forever on a message nobody will read.
  assert_contains "names the live channel" "SendMessage" "$out"
  assert_contains "and how to find who to send to" "ListAgents" "$out"
  assert_contains "naming the key it pairs on" "on the tmux pane" "$out"
  assert_contains "and says to verify it landed" "flipped to working" "$out"
  # A task with nothing running is started with its instruction, not messaged.
  assert_contains "and what to do when nothing is running there" "claude <task>" "$out"
  # -m after the subcommand is forwarded to claude, which rejects it; the brief
  # got this wrong once and the failure is silent.
  assert_contains "with the flag where it actually works" '-m "<what to do>" claude' "$out"
  assert_contains "with durable notes going to the log instead" "iwork decided" "$out"

  # The two roles are mutually exclusive: a master told to stay inside one task
  # is a master that will not spawn the next one.
  case "$out" in
    *"this task belongs to project"*) bad "gave the master the task brief" ;;
    *) ok ;;
  esac
}

test_plan_new_story_show_and_a_leads_decisions() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  local out ws="$SB_PROJECTS/myproj"
  out="$(iw_in "$ws" plan new "Paid plans" 2>&1)"
  assert_contains "makes the plan in the workspace's project" "Made plan p1 in project 'myproj'" "$out"
  out="$(WANT_PLAN_OF=p1 iw_in "$ws" plan story add --actor Tenant --change new "pays by card" 2>&1)"
  assert_contains "a lead's plan is implied" "Added story 1 to plan p1" "$out"
  out="$(iw_in "$ws" plan criterion add --plan p1 --story 1 "Given a card, when paying, then it is charged" 2>&1)"
  assert_contains "elsewhere --plan names it" "Added criterion 1 to plan p1" "$out"
  out="$(printf '# Why\n\nMoney.\n' | iw_in "$ws" plan section put why -f - --plan p1 2>&1)"
  assert_contains "a section is stored from stdin" "plans/1/why.md" "$out"
  out="$(iw_in "$ws" plan story add --actor Tenant --change better "x" 2>&1)"
  assert_contains "without a plan it asks which" "which plan?" "$out"

  out="$(WANT_SESSION_ID=lead-1 WANT_CLAUDE_PID=$$ WANT_PLAN_OF=p1 hook_fire "$ws" '{"hook_event_name":"SessionStart"}')"
  assert_contains "the lead is told its plan" "you lead plan p1, 'Paid plans'" "$out"
  assert_contains "and to leave the master alone" "must not be asked to take part" "$out"
  assert_contains "and gets the plan itself" "story 1  Tenant: pays by card  (new)" "$out"
  case "$out" in
    *"but it is not the project's master"*) bad "a lead is told it is a stray project session" ;;
    *) ok ;;
  esac

  out="$(WANT_SESSION_ID=lead-1 WANT_PLAN_OF=p1 iw_in "$ws" decided "cards first, most tenants have one" 2>&1)"
  assert_contains "a lead's decision is the plan's" "for plan p1" "$out"
  out="$(WANT_SESSION_ID=lead-1 WANT_PLAN_OF=p1 iw_in "$ws" todo --decide "Stripe or Adyen?" 2>&1)"
  assert_contains "and so is its question" "for plan p1" "$out"
  iw_in "$ws" decided "a project decision" >/dev/null 2>&1

  out="$(iw_in "$ws" plan show p1 2>&1)"
  assert_contains "show has the story" "story 1  Tenant: pays by card  (new)" "$out"
  assert_contains "its criterion" "Given a card, when paying" "$out"
  assert_contains "the plan's decision" "cards first" "$out"
  assert_contains "its open question" "Stripe or Adyen?" "$out"
  assert_contains "the live lead" "Lead: live" "$out"
  assert_contains "and what it lacks" "Ready to execute: not yet" "$out"
  case "$out" in
    *"a project decision"*) bad "show lists a decision that is not the plan's" ;;
    *) ok ;;
  esac
  assert_contains "show --json" '"stories"' "$(iw_in "$ws" plan show p1 --json 2>&1)"
  assert_contains "list names it" "p1    drafting  Paid plans" "$(iw_in "$ws" plan list 2>&1)"

  out="$(WANT_SESSION_ID=master-1 WANT_CLAUDE_PID=$$ WANT_MASTER_OF=myproj hook_fire "$ws" '{"hook_event_name":"SessionStart"}')"
  assert_contains "the master is told of the plan and its lead" "p1  Paid plans  (drafting, lead live)" "$out"
  assert_contains "and that it is not the master's" "do not take one over" "$out"
}

test_plan_design_parts_a_model_field_and_a_flow_step() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  local out ws="$SB_PROJECTS/myproj"
  iw_in "$ws" plan new "Paid plans" >/dev/null 2>&1
  out="$(iw_in "$ws" plan model field Invoice state --plan p1 --type text --choices "draft|paid" --repo backend 2>&1)"
  assert_contains "a field makes its entity" "Set state in model 1 (Invoice) of plan p1" "$out"
  out="$(iw_in "$ws" plan model field invoice state --plan p1 --detail "where it is" 2>&1)"
  assert_contains "the same field again changes it" "Set state in model 1 (invoice) of plan p1" "$out"
  out="$(iw_in "$ws" plan flow step "Pay an invoice" "Tenant pays" --plan p1 --repo web --gate flag 2>&1)"
  assert_contains "a step makes its flow" "Set Tenant pays in flow 2 (Pay an invoice) of plan p1" "$out"
  out="$(iw_in "$ws" plan flow step "Pay an invoice" "Charge" --plan p1 --gate maybe 2>&1)"
  assert_contains "a gate the review has no word for is refused" "a step's gate is flag, none or upstream" "$out"
  out="$(iw_in "$ws" plan repo add web --effect works "reads the state" --plan p1 2>&1)"
  assert_contains "a repository part" "Added repo 3 to plan p1" "$out"
  out="$(printf '{"text":"Invoices have no state","holds":"yes"}' | iw_in "$ws" plan claim put -f - --plan p1 2>&1)"
  assert_contains "a part as JSON" "Stored claim 4 of plan p1" "$out"
  out="$(iw_in "$ws" plan summary --plan p1 "Tenants pay by card" 2>&1)"
  assert_contains "a summary" "Plan p1 is drafting" "$out"

  out="$(iw_in "$ws" plan show p1 2>&1)"
  assert_contains "show has the summary" "Summary: Tenants pay by card" "$out"
  assert_contains "the field" "+ state  text, one of draft | paid  (where it is)" "$out"
  assert_contains "the step" "1. web: Tenant pays  [new, behind a flag]" "$out"
  assert_contains "json has the design" '"design"' "$(iw_in "$ws" plan show p1 --json 2>&1)"
  out="$(iw_in "$ws" plan model rm Invoice --plan p1 2>&1)"
  assert_contains "an entity goes by its name" "Removed model Invoice from plan p1" "$out"
}

test_plan_artifact_add_show_edit_and_rm() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  local out ws="$SB_PROJECTS/myproj"
  iw_in "$ws" plan new "Paid plans" >/dev/null 2>&1
  iw_in "$ws" plan story add --plan p1 --actor Tenant --change new "pays by card" >/dev/null 2>&1
  iw_in "$ws" plan flow step "Pay an invoice" "Tenant pays" --plan p1 >/dev/null 2>&1
  out="$(iw_in "$ws" plan artifact add --plan p1 "https://claude.ai/artifacts/abc" --title "Pay, mobile" --covers 1 --flow "pay an invoice" --note "the card form" 2>&1)"
  assert_contains "a design is added" "Added artifact 2 to plan p1" "$out"
  out="$(iw_in "$ws" plan artifact add --plan p1 --url "https://claude.ai/artifacts/other" --title "Other" 2>&1)"
  assert_contains "the link may be an option" "Added artifact 3 to plan p1" "$out"
  out="$(iw_in "$ws" plan artifact add --plan p1 --url "https://claude.ai/artifacts/x" "https://claude.ai/artifacts/y" --title "Twice" 2>&1)"
  assert_contains "but not both" "give the URL once" "$out"
  iw_in "$ws" plan artifact rm Other --plan p1 >/dev/null 2>&1
  out="$(iw_in "$ws" plan artifact add --plan p1 "javascript:alert(1)" --title "Bad" 2>&1)"
  assert_contains "only http and https links" "an http or https link" "$out"
  out="$(iw_in "$ws" plan artifact add --plan p1 "https://claude.ai/artifacts/x" --title "Bad" --covers 7 2>&1)"
  assert_contains "a story that is not in the plan" "has no story 7" "$out"
  out="$(iw_in "$ws" plan artifact add --plan p1 "https://claude.ai/artifacts/x" --title "Bad" --flow Checkout 2>&1)"
  assert_contains "a flow that is not in the plan" "has no such flow" "$out"
  out="$(iw_in "$ws" plan artifact add --plan p1 "https://claude.ai/artifacts/x" 2>&1)"
  assert_contains "a title is needed" "needs a title" "$out"

  out="$(iw_in "$ws" plan show p1 2>&1)"
  assert_contains "show lists the design" "artifact 2  Pay, mobile  https://claude.ai/artifacts/abc" "$out"
  assert_contains "with what it shows" "shows: story 1; flow Pay an invoice" "$out"
  assert_contains "json has it" '"url": "https://claude.ai/artifacts/abc"' "$(iw_in "$ws" plan show p1 --json 2>&1)"
  out="$(iw_in "$ws" plan artifact edit "pay, mobile" --plan p1 --url "https://claude.ai/artifacts/def" --note "v2" 2>&1)"
  assert_contains "an edit finds it by its title" "Changed artifact pay, mobile of plan p1" "$out"
  assert_contains "and changes the link" "https://claude.ai/artifacts/def" "$(iw_in "$ws" plan show p1 2>&1)"
  out="$(iw_in "$ws" plan artifact rm "Pay, mobile" --plan p1 2>&1)"
  assert_contains "removed by its title" "Removed artifact Pay, mobile from plan p1" "$out"
}

test_task_session_still_gets_the_task_brief() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  local out
  out="$(hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart"}')"
  assert_contains "a task still gets the task brief" "you are working on task 'feat-one'" "$out"
  case "$out" in
    *"master session for project"*) bad "gave a task the master brief" ;;
    *) ok ;;
  esac
}

test_master_registers_with_its_role() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  local WANT_SESSION_ID="sess-master" WANT_CLAUDE_PID="$$" WANT_MASTER_OF=myproj
  hook_fire "$SB_PROJECTS/myproj" '{"hook_event_name":"SessionStart"}' >/dev/null

  local out
  out="$(iw project agents myproj 2>&1)"
  assert_contains "the master is listed" "sess-master" "$out"
  assert_contains "under its role rather than as an unknown task" "(master)" "$out"

  out="$(iw project show myproj 2>&1)"
  assert_contains "project show says the master is live" "Master: live" "$out"

  # It belongs to the project, not to any task in it.
  case "$out" in
    *"1 agent"*) bad "counted the master against a task" ;;
    *) ok ;;
  esac
}

test_master_deregisters_on_session_end() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  local WANT_SESSION_ID="sess-master" WANT_CLAUDE_PID="$$" WANT_MASTER_OF=myproj
  hook_fire "$SB_PROJECTS/myproj" '{"hook_event_name":"SessionStart"}' >/dev/null
  hook_fire "$SB_PROJECTS/myproj" '{"hook_event_name":"SessionEnd"}' >/dev/null

  assert_contains "the master is gone from the listing" "(none)" \
    "$(iw project agents myproj 2>&1)"
  assert_contains "and project show says so" "Master: not running" \
    "$(iw project show myproj 2>&1)"
}

# Master by launch, not by folder: only a session started with the marker is
# the master, and a project has one.
test_hook_registers_a_master_only_with_the_marker() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local out

  out="$(WANT_SESSION_ID=plain-1 hook_fire "$SB_PROJECTS/myproj" '{"hook_event_name":"SessionStart"}')"
  assert_contains "a session without the marker is told it is not the master" "is not the project's master" "$out"
  assert_no_grep_str "and gets no master brief" "you are the master session" "$out"
  assert_contains "it still gets the project's context" "Project: myproj" "$out"
  out="$(iw project agents myproj 2>&1)"
  assert_contains "it is listed as a plain session" "(project session, not the master)" "$out"
  assert_contains "project show says no master runs" "Master: not running" "$(iw project show myproj 2>&1)"

  out="$(WANT_SESSION_ID=other-1 WANT_MASTER_OF=otherproj hook_fire "$SB_PROJECTS/myproj" '{"hook_event_name":"SessionStart"}')"
  assert_contains "another project's marker does not make a master here" "is not the project's master" "$out"

  out="$(WANT_SESSION_ID=master-1 WANT_PANE=%11 WANT_MASTER_OF=myproj hook_fire "$SB_PROJECTS/myproj" '{"hook_event_name":"SessionStart"}')"
  assert_contains "the marker makes the master" "you are the master session for project 'myproj'" "$out"
  assert_contains "context names it by session" "session master-1" "$(iw project show myproj 2>&1)"
  assert_contains "and a task is told it by session too" "session master-1" "$(iw_in "$SB_TASKS/feat-one" context 2>&1)"
}

test_look_gives_a_repo_to_read_at_its_newest_main() {
  mk_repo backend
  mk_repo frontend
  iw feat/one -r backend >/dev/null 2>&1
  local out path

  out="$(iw_in "$SB_TASKS/feat-one" look 2>&1)"
  assert_contains "it lists the repositories" "frontend" "$out"
  out="$(iw look --set frontend --about "The web app." --uses "backend: orders" 2>&1)"
  assert_contains "the map is corrected" "uses backend (orders)" "$out"
  assert_contains "a task is told who uses its repository" "used by frontend (orders)" "$(iw_in "$SB_TASKS/feat-one" context 2>&1)"

  git clone -q "$SB_ORIGINS/frontend.git" "$SB/elsewhere"
  echo new > "$SB/elsewhere/new.txt"
  git -C "$SB/elsewhere" add -A
  git -C "$SB/elsewhere" commit -qm "pushed by someone else"
  git -C "$SB/elsewhere" push -q
  out="$(iw_in "$SB_TASKS/feat-one" look frontend 2>&1)"
  path="$(printf '%s\n' "$out" | head -n 1)"
  assert_file "the copy has what was pushed since the clone was made" "$path/new.txt"
  assert_contains "it says what it is" "The web app." "$out"
  assert_fails "a repository that is not there" iw look nosuchrepo
  assert_fails "one that is not there among others" iw look nosuchrepo frontend
  assert_contains "the others are still given" "$path" "$(iw look nosuchrepo frontend 2>/dev/null || true)"

  out="$(iw_in "$SB_TASKS/feat-one" add-repo -r frontend 2>&1)"
  assert_dir "a task adds one it has to change" "$SB_TASKS/feat-one/frontend"
}

# Claude Code fires SessionStart again after a compaction, and a master made in
# the panel, or running from before the marker, has none in its environment.
test_a_master_without_the_marker_stays_the_master_when_it_compacts() {
  iw project new myproj >/dev/null 2>&1
  local out

  WANT_SESSION_ID=master-1 WANT_PANE=%11 WANT_MASTER_OF=myproj hook_fire "$SB_PROJECTS/myproj" '{"hook_event_name":"SessionStart"}' >/dev/null
  out="$(WANT_SESSION_ID=master-1 WANT_PANE=%11 hook_fire "$SB_PROJECTS/myproj" '{"hook_event_name":"SessionStart","source":"compact"}')"
  assert_contains "it is given the master's brief again" "you are the master session for project 'myproj'" "$out"
  assert_no_grep_str "and not told it is not the master" "is not the project's master" "$out"
  assert_contains "and is listed as the master" "(master)" "$(iw project agents myproj 2>&1)"
}

test_a_second_master_is_refused() {
  iw project new myproj >/dev/null 2>&1
  local out

  WANT_SESSION_ID=master-1 WANT_PANE=%11 WANT_MASTER_OF=myproj hook_fire "$SB_PROJECTS/myproj" '{"hook_event_name":"SessionStart"}' >/dev/null
  out="$(WANT_SESSION_ID=master-2 WANT_PANE=%12 WANT_MASTER_OF=myproj hook_fire "$SB_PROJECTS/myproj" '{"hook_event_name":"SessionStart"}')"
  assert_contains "the second is told the project has a master" "already has a master: session master-1" "$out"
  assert_contains "and how to replace it" "iwork master --take-over myproj" "$out"
  assert_no_grep_str "it gets no master brief" "you are the master session" "$out"
  out="$(iw project agents myproj 2>&1)"
  assert_contains "the first stays the master" "(master)" "$out"
  assert_contains "the second is a plain session" "(project session, not the master)" "$out"

  out="$(WANT_SESSION_ID=master-3 WANT_PANE=%11 WANT_MASTER_OF=myproj hook_fire "$SB_PROJECTS/myproj" '{"hook_event_name":"SessionStart"}')"
  assert_contains "the master's own pane (a /clear) carries on as the master" "you are the master session for project 'myproj'" "$out"
}

# A long single-session task grows into a project: its session becomes the
# master in place, still running in the task folder.
test_project_from_task_makes_the_tasks_session_the_master() {
  mk_repo backend
  iw feat/one -r backend >/dev/null 2>&1
  local out

  WANT_SESSION_ID=sess-one WANT_PANE=%21 hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart"}' >/dev/null
  iw_in "$SB_TASKS/feat-one" todo --fix "split the importer" >/dev/null 2>&1

  out="$(WANT_SESSION_ID=sess-one iw project from-task feat-one --name bigproj 2>&1 || true)"
  assert_contains "an agent is refused" "only the operator" "$out"
  assert_no_file "and nothing is made" "$SB_PROJECTS/bigproj"
  assert_fails "a project named like a task is refused" iw project from-task feat-one --name feat-one
  assert_fails "an unknown project is refused" iw project from-task feat-one -p nosuch

  out="$(iw project from-task feat-one --name bigproj 2>&1)"
  assert_contains "it says what it did" "Session sess-one is now the master of project 'bigproj'; 1 open todo(s)" "$out"
  assert_grep "the task's marker names the project" "IWORK_PROJECT=bigproj" "$SB_TASKS/feat-one/.iwork/task"
  assert_file "the project has its workspace" "$SB_PROJECTS/bigproj/.iwork/project"
  out="$(iw project agents bigproj 2>&1)"
  assert_contains "it is listed as the project's master" "(master)" "$out"
  assert_contains "by its session" "sess-one" "$out"

  out="$(WANT_SESSION_ID=sess-one WANT_PANE=%21 hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart","source":"compact"}')"
  assert_contains "compacting in the task folder, it is given the master's brief" "you are the master session for project 'bigproj'" "$out"
  assert_contains "it is still the master" "(master)" "$(iw project agents bigproj 2>&1)"

  out="$(WANT_SESSION_ID=sess-one iw_in "$SB_TASKS/feat-one" context 2>&1)"
  assert_contains "its context is the project's" "Project: bigproj" "$out"
  assert_no_grep_str "not the task's" "Task: feat-one" "$out"
  assert_contains "with the task's todo now the project's" "split the importer" "$out"
  assert_contains "the operator in the folder still sees the task" "Task: feat-one" "$(iw_in "$SB_TASKS/feat-one" context 2>&1)"

  printf 'where the branch stands\n' | WANT_SESSION_ID=sess-one iw_in "$SB_TASKS/feat-one" handoff --task -f - >/dev/null 2>&1
  assert_contains "its handoff for the task is the task's" "Latest handoff for this task: notes/handoff-" "$(iw_in "$SB_TASKS/feat-one" context 2>&1)"

  WANT_SESSION_ID=sess-one iw_in "$SB_TASKS/feat-one" feat/two -r backend >/dev/null 2>&1
  assert_grep "a task it starts lands in the project" "IWORK_PROJECT=bigproj" "$SB_TASKS/feat-two/.iwork/task"

  out="$(WANT_SESSION_ID=sess-one hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"PreCompact"}')"
  assert_contains "before compacting, it is reminded as the master" "master of project 'bigproj'" "$out"

  WANT_SESSION_ID=sess-one WANT_PANE=%21 hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionEnd","reason":"clear"}' >/dev/null
  out="$(WANT_SESSION_ID=sess-two WANT_PANE=%21 hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart","source":"clear"}')"
  assert_contains "after a /clear, the new session is the master" "you are the master session for project 'bigproj'" "$out"
  out="$(WANT_SESSION_ID=sess-two WANT_PANE=%21 hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart","source":"compact"}')"
  assert_contains "and stays it when it compacts" "you are the master session for project 'bigproj'" "$out"
  assert_contains "it acts for the project" "Project: bigproj" "$(WANT_SESSION_ID=sess-two iw_in "$SB_TASKS/feat-one" context 2>&1)"

  # Its folder is the master's working directory, and its window the master's.
  out="$(iw rm -f feat-one 2>&1 || true)"
  assert_contains "rm refuses, naming the master" "runs the master of project 'bigproj' (session sess-two)" "$out"
  out="$(iw project rm bigproj feat-one 2>&1 || true)"
  assert_contains "detaching it is refused too" "runs the master of project 'bigproj'" "$out"
  assert_grep "and it stays in the project" "IWORK_PROJECT=bigproj" "$SB_TASKS/feat-one/.iwork/task"
  assert_dir "and the folder stays" "$SB_TASKS/feat-one"
  out="$(iw archive feat-one 2>&1 || true)"
  assert_contains "archive refuses" "runs the master of project 'bigproj'" "$out"
  assert_dir "and the folder stays" "$SB_TASKS/feat-one/backend"
  out="$(iw cull -p bigproj feat-one 2>&1 || true)"
  assert_contains "cull keeps it" "it runs the master of project bigproj (session sess-two)" "$out"
  assert_dir "and the folder stays" "$SB_TASKS/feat-one/backend"
}

# Another project's master, or this one's when it was not promoted from the
# task, acts for the task it stands in, as before.
test_only_the_master_promoted_from_a_task_acts_for_the_project_there() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  WANT_SESSION_ID=master-1 WANT_PANE=%11 WANT_MASTER_OF=myproj hook_fire "$SB_PROJECTS/myproj" '{"hook_event_name":"SessionStart"}' >/dev/null
  assert_contains "a master in a task folder sees the task" "Task: feat-one" "$(WANT_SESSION_ID=master-1 iw_in "$SB_TASKS/feat-one" context 2>&1)"
  assert_ok "and may remove it" iw rm -f feat-one
}

# Attached, then refused: the task stays in the project with nothing else
# changed, and the command can be run again once there is a session.
test_project_from_task_refused_after_attaching_can_be_run_again() {
  mk_repo backend
  iw feat/one -r backend >/dev/null 2>&1
  iw project new bigproj >/dev/null 2>&1
  iw project add bigproj feat-one >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" todo --fix "split the importer" >/dev/null 2>&1
  local out

  out="$(iw project from-task feat-one 2>&1 || true)"
  assert_contains "refused for want of a session" "has no live session" "$out"
  assert_grep "still in the project" "IWORK_PROJECT=bigproj" "$SB_TASKS/feat-one/.iwork/task"
  assert_contains "with no master" "Master: not running" "$(iw project show bigproj 2>&1)"
  assert_contains "and the todo still the task's" "split the importer" "$(iw_in "$SB_TASKS/feat-one" context 2>&1 | sed -n '/Todos this task raised/,/^$/p')"

  WANT_SESSION_ID=sess-one WANT_PANE=%21 hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart"}' >/dev/null
  out="$(iw project from-task feat-one 2>&1)"
  assert_contains "run again, it goes through" "Session sess-one is now the master of project 'bigproj'; 1 open todo(s)" "$out"
}

test_master_focuses_the_live_one_instead_of_starting_another() {
  iw project new myproj >/dev/null 2>&1
  : > "$SB/claude-argv"
  printf '#!/bin/sh\nprintf "%%s\\n" "$*" >> %q\n' "$SB/claude-argv" > "$SB/bin/claude"
  WANT_SESSION_ID=master-1 WANT_MASTER_OF=myproj hook_fire "$SB_PROJECTS/myproj" '{"hook_event_name":"SessionStart"}' >/dev/null

  local out
  out="$(iw master myproj 2>&1)"
  assert_contains "it says the master is running, and where" "the master of project 'myproj' is already running: session master-1" "$out"
  assert_contains "and how to replace it" "iwork master --take-over myproj" "$out"
  assert_eq "no second master was started" "" "$(cat "$SB/claude-argv")"

  out="$(iw master --take-over myproj 2>&1)"
  assert_contains "take-over retires the old one" "Retired the master of project 'myproj' (session master-1)" "$out"
  assert_contains "and starts a new one" "" "$(cat "$SB/claude-argv")"
  [[ -s "$SB/claude-argv" ]] && ok || bad "take-over started no master"
  out="$(iw project agents myproj 2>&1)"
  assert_contains "the old one keeps running, as a plain session" "(project session, not the master)" "$out"
  assert_no_grep_str "and nobody is the master until the new one registers" "(master)" "$out"
}

test_run_agents_iwork_starts_the_agent_without_tmux() {
  mk_repo backend
  # Claude Code in print mode: it takes the first message on stdin.
  cat > "$SB/bin/claude" <<STUB
#!/bin/sh
printf '%s\n' "\$@" > "$SB/held-argv"
read -r init
read -r first
printf '%s\n' "\$first" > "$SB/held-first"
STUB
  chmod +x "$SB/bin/claude"

  local out
  out="$(WANT_RUN_AGENTS=iwork iw feat/one -r backend -m "Fix the login bug" 2>&1)"
  local i=0
  while [[ ! -s "$SB/held-first" ]] && (( i < 100 )); do sleep 0.05; i=$((i + 1)); done

  assert_contains "it says iwork runs it" "run by iwork" "$out"
  assert_grep "Claude asks iwork for permissions" "^stdio$" "$SB/held-argv"
  assert_grep "on a session iwork chose" "^--session-id$" "$SB/held-argv"
  assert_grep "and the brief is its first message" "Fix the login bug" "$SB/held-first"
  assert_fails "the setting is tmux or iwork" iw config set run-agents screen

  # Its agent goes with the task.
  local holders
  out="$(iw archive feat-one 2>&1)" || true
  holders="$(pgrep -f -- "hold --session [0-9a-f-]* --dir $SB_TASKS" || true)"
  assert_eq "archive stops the agent iwork ran" "" "$holders"
}

test_starting_an_agent_without_its_hooks_says_so() {
  mk_repo backend
  local out
  out="$(iw --agent codex feat/one -r backend 2>&1)"
  assert_contains "codex without iwork's hooks is named" "iwork hooks for codex are not installed" "$out"
  assert_contains "with how to fix it" "iwork install-hooks --agent codex" "$out"

  mkdir -p "$SB_HOME/.codex"
  printf '{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"/x/iwork --hook --agent codex"}]}]}}\n' > "$SB_HOME/.codex/hooks.json"
  out="$(iw codex feat-one 2>&1)"
  assert_no_grep_str "and not once they are there" "hooks for codex are not installed" "$out"

  cat > "$SB/bin/codex" <<'STUB'
#!/bin/sh
[ "$1" = app-server ] || exit 0
echo '{"id":1,"result":{}}'
echo '{"id":2,"result":{"data":[{"hooks":[{"eventName":"sessionStart","command":"/x/iwork --hook --agent codex","trustStatus":"untrusted"},{"eventName":"stop","command":"/x/iwork --hook --agent codex","trustStatus":"trusted"},{"eventName":"stop","command":"workmux","trustStatus":"untrusted"}]}]}}'
STUB
  out="$(iw --agent codex feat/two -r backend 2>&1)"
  assert_contains "untrusted iwork hooks are named" "Codex has not trusted iwork's hooks yet (sessionStart)" "$out"
  assert_contains "with how to trust them" "run /hooks" "$out"
  printf '#!/bin/sh\nexit 0\n' > "$SB/bin/codex"
}

test_run_agents_comes_from_the_panel_setting() {
  mk_repo backend
  cat > "$SB/bin/claude" <<STUB
#!/bin/sh
printf '%s\n' "\$@" > "$SB/held-argv"
read -r init
read -r first
STUB
  chmod +x "$SB/bin/claude"
  sbcurl -s -X POST -H 'X-Iwork-Fetch: 1' --data 'run_agents=iwork' "$SB_SERVER_URL/settings" >/dev/null

  local out
  out="$(WANT_RUN_AGENTS= iw feat/one -r backend -m "brief" 2>&1)"
  pkill -f -- "hold --session [0-9a-f-]* --dir $SB_TASKS" 2>/dev/null || true
  assert_contains "the shared setting starts it without tmux" "run by iwork" "$out"
  out="$(WANT_RUN_AGENTS=tmux iw feat/two -r backend -m "brief" 2>&1)"
  assert_no_grep_str "this machine's config wins" "run by iwork" "$out"
}

test_master_starts_as_the_master_type() {
  iw project new myproj >/dev/null 2>&1
  printf '#!/bin/sh\nprintf "%%s\\n" "$*" > %q\nprintf "%%s\\n" "$IWORK_MASTER_OF" > %q\n' "$SB/claude-argv" "$SB/master-of" > "$SB/bin/claude"
  sbcurl -s -X PUT -H 'Content-Type: application/json' "$SB_SERVER_URL/api/agent-types/project-master" \
    --data '{"name":"Project master","agent":"claude","model":"claude-opus-5-5","effort":"high","access":"can-edit"}' >/dev/null

  iw master myproj >/dev/null 2>&1
  assert_eq "the master starts on the type's model and effort" "--model claude-opus-5-5 --effort high" "$(cat "$SB/claude-argv")"
  assert_eq "with the marker the hooks register it by" "myproj" "$(cat "$SB/master-of")"
  iw --model claude-sonnet-5-5 master myproj >/dev/null 2>&1
  assert_eq "--model still wins for one run" "--model claude-sonnet-5-5 --effort high" "$(cat "$SB/claude-argv")"
}

test_template_picks_the_executor_and_is_recorded() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  recording_claude
  sbcurl -s -X PUT -H 'Content-Type: application/json' "$SB_SERVER_URL/api/agent-types/careful-executor" \
    --data '{"name":"Careful executor","instructions":"Write the test first.","agent":"claude","model":"claude-opus-5-5","effort":"high","access":"can-edit"}' >/dev/null
  sbcurl -s -X PUT -H 'Content-Type: application/json' "$SB_SERVER_URL/api/task-templates/careful" \
    --data '{"name":"Careful","executor":"careful-executor","members":[{"agent_type":"sparring-partner","role":"consult"}]}' >/dev/null

  assert_fails "an unknown template is refused" iw feat/nope -r backend --template nosuch
  assert_no_file "before any worktree is made" "$SB_TASKS/feat-nope"
  assert_fails "and so is one that is not a slug" iw feat/nope -r backend --template 'Bad Name'

  WANT_TMUX=1 iw --detach feat/one -r backend --template careful >/dev/null 2>&1
  wait_for_claude_argv 'opus' || true
  assert_eq "the executor starts on the template's model and effort" "--model claude-opus-5-5 --effort high" "$(tail -n 1 "$SB/claude-argv" 2>/dev/null)"
  local out
  out="$(iw_in "$SB_TASKS/feat-one" context 2>&1)"
  assert_contains "context names the template and the role" "template Careful; you are its Careful executor" "$out"
  assert_contains "and gives the role's instructions" "Write the test first." "$out"
  assert_grep "CLAUDE.md has the role" "## Your role: Careful executor" "$SB_TASKS/feat-one/CLAUDE.md"

  WANT_TMUX=1 iw --detach feat/two -r backend --template careful --model claude-sonnet-5-5 >/dev/null 2>&1
  wait_for_claude_argv 'sonnet' || true
  assert_eq "--model wins over the template" "--model claude-sonnet-5-5 --effort high" "$(tail -n 1 "$SB/claude-argv" 2>/dev/null)"

  iw feat/three -r backend >/dev/null 2>&1
  assert_contains "no template is the default, today's agent" "template Default; you are its Task executor" "$(iw_in "$SB_TASKS/feat-three" context 2>&1)"

  iw project new myproj >/dev/null 2>&1
  sbcurl -s -X POST -H 'HX-Request: true' --data 'template=careful' "$SB_SERVER_URL/p/myproj/template" >/dev/null
  iw feat/four -r backend -p myproj >/dev/null 2>&1
  assert_contains "a project's own template is its tasks' default" "template Careful" "$(iw_in "$SB_TASKS/feat-four" context 2>&1)"
}

test_propose_takes_a_template() {
  mk_repo backend
  local thread out
  thread="$(assistant_thread "fix the ledger")"
  out="$(IWORK_ASSISTANT_THREAD="$thread" iw propose task --branch fix/ledger -r backend -m "fix it" --template accounting-work 2>&1)"
  assert_contains "it is proposed" "Proposed task fix/ledger" "$out"
  assert_contains "the tray shows the template" "Accounting work" "$(sbcurl -s "$SB_SERVER_URL/assistant/$thread")"
  out="$(IWORK_ASSISTANT_THREAD="$thread" iw propose task --branch fix/other -r backend -m "fix it" --template nosuch 2>&1)"
  assert_contains "an unknown template is refused" "no template 'nosuch'" "$out"
  assert_contains "usage lists it" "--template <slug>" "$(iw propose -h 2>&1)"
}

test_master_resolves_the_project_from_where_it_stands() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  # --no-tmux is the default in the sandbox, so this cds and execs the claude
  # stub: what is under test is which project it resolved before doing so.
  assert_ok "from inside a task, through its .project link" \
    iw_in "$SB_TASKS/feat-one" master
  assert_ok "from the project directory itself" \
    iw_in "$SB_PROJECTS/myproj" master
  assert_ok "named explicitly from anywhere" iw master myproj
  assert_fails "an unknown project is refused" iw master nosuchproject
  assert_fails "and so is a second positional" iw master myproj otherproj
}

test_master_says_when_the_hooks_are_missing() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  # The role is delivered by the SessionStart hook and by nothing else, so a
  # master started without it comes up as an ordinary agent in a markdown
  # directory. Coming up looking fine is the failure mode worth catching.
  assert_contains "warns that the session will have no role" "install-hooks" \
    "$(iw master myproj 2>&1)"
}

test_master_window_is_created_and_reused() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  WANT_TMUX=1 iw master myproj >/dev/null 2>&1

  local windows
  windows="$(tmux_t list-windows -t '=projects-myproj' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')"
  assert_contains "a master window was created in the project's own session" "myproj" "$windows"

  # Two masters would plan against the same PROJECT.md and spawn overlapping
  # tasks, with neither aware of the other.
  assert_contains "a second master is refused" "already open" \
    "$(WANT_TMUX=1 iw master myproj 2>&1)"

  local count
  count="$(tmux_t list-windows -t '=projects-myproj' -F '#{window_name}' 2>/dev/null | grep -c myproj)"
  assert_eq "and no second window was made" "1" "$(printf '%s' "$count" | tr -d ' ')"

  # The shared session is not where a master lives.
  local task_windows
  task_windows="$(tmux_t list-windows -t '=tasks' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')"
  case "$task_windows" in
    *myproj*) bad "the master landed in the shared tasks session" ;;
    *) ok ;;
  esac
}

test_master_takes_the_first_window_of_its_session() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend

  # The task exists before the master here, which is the case that needs the
  # insert: appending would leave the master last in its own session.
  WANT_TMUX=1 iw --detach feat/one -r backend -p myproj >/dev/null 2>&1
  WANT_TMUX=1 iw master myproj >/dev/null 2>&1

  local first
  first="$(tmux_t list-windows -t '=projects-myproj' -F '#{window_name}' 2>/dev/null | head -1)"
  assert_eq "the master is the first window" "myproj" "$first"
  assert_contains "with the task after it" "feat-one" \
    "$(tmux_t list-windows -t '=projects-myproj' -F '#{window_name}' 2>/dev/null | tail -n +2 | tr '\n' ' ')"
}

test_project_delete_cascade_needs_r_as_well_as_f() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  # -f alone still means "I mean the memory", not "and everything attached".
  assert_fails "still refused with -f alone" iw project delete -f myproj
  assert_contains "and now says how to mean it" "pass -r" \
    "$(iw project delete -f myproj 2>&1)"
  assert_dir "nothing was deleted" "$SB_PROJECTS/myproj"
  assert_dir "and the task is still there" "$SB_TASKS/feat-one"

  # -r without -f is the other half missing.
  assert_fails "refused with -r alone" iw project delete -r myproj
  assert_contains "and asks for -f" "re-run with -f" \
    "$(iw project delete -r myproj 2>&1)"
}

test_project_delete_cascade_takes_the_tasks_with_it() {
  mk_repo backend
  mk_repo frontend
  iw feat/one -r backend frontend -p myproj >/dev/null 2>&1
  iw feat/two -r backend -p myproj >/dev/null 2>&1
  iw feat/elsewhere -r backend -p otherproj >/dev/null 2>&1

  local out
  out="$(iw project delete -rf myproj 2>&1)"

  # Named one per line before anything goes, because the tasks are the
  # expensive half of this.
  assert_contains "the plan names the first task" "- feat-one" "$out"
  assert_contains "and the second" "- feat-two" "$out"

  assert_no_file "the project is gone" "$SB_PROJECTS/myproj"
  assert_no_file "and its first task" "$SB_TASKS/feat-one"
  assert_no_file "and its second" "$SB_TASKS/feat-two"

  assert_dir "another project is untouched" "$SB_PROJECTS/otherproj"
  assert_dir "and so is its task" "$SB_TASKS/feat-elsewhere"

  # The branches are what make this recoverable at all.
  assert_ok "the branch survives" git -C "$SB_REPOS/backend" rev-parse --verify feat/one
  assert_ok "for every repo in it" git -C "$SB_REPOS/frontend" rev-parse --verify feat/one
}

test_project_delete_cascade_says_which_tasks_hold_uncommitted_work() {
  mk_repo backend
  iw feat/clean -r backend -p myproj >/dev/null 2>&1
  iw feat/messy -r backend -p myproj >/dev/null 2>&1
  printf 'half done\n' > "$SB_TASKS/feat-messy/backend/scratch.txt"

  # -rf drops it, so the one thing this owes you is saying so first.
  local out
  out="$(iw project delete -rf myproj 2>&1)"
  assert_contains "the dirty task is flagged" "feat-messy  (HOLDS UNCOMMITTED WORK" "$out"
  case "$out" in
    *"feat-clean  (HOLDS"*) bad "a clean task was flagged as dirty" ;;
    *) ok ;;
  esac
  assert_no_file "and it still goes" "$SB_TASKS/feat-messy"
}

test_project_delete_cascade_accepts_either_spelling() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw project delete -fr myproj >/dev/null 2>&1
  assert_no_file "-fr works like -rf" "$SB_PROJECTS/myproj"
}

test_project_delete_takes_the_session_with_it() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  # delete refuses while a task is attached, so the project has to be emptied
  # first — leaving the master as the only thing in the session.
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw project rm myproj feat-one >/dev/null 2>&1
  WANT_TMUX=1 iw master myproj >/dev/null 2>&1
  tmux_t has-session -t '=projects-myproj' 2>/dev/null || {
    printf '    skip (master session not created in this environment)\n'
    return 0
  }

  # A session named after a project that no longer exists, with a master in it
  # reading memory that is gone, is worse than no session at all.
  local out
  out="$(WANT_TMUX=1 iw project delete -f myproj 2>&1)"
  assert_contains "the confirmation says the session goes too" "projects-myproj" "$out"
  if tmux_t has-session -t '=projects-myproj' 2>/dev/null; then
    bad "delete left the project's session behind"
  else
    ok
  fi
}

test_master_gathers_a_projects_stray_windows() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw feat/two -r backend -p myproj >/dev/null 2>&1
  iw feat/loose -r backend >/dev/null 2>&1

  # The state every project created before the layout change is in: its tasks
  # are windows in the shared session, and nothing moves a window by itself.
  tmux_t new-session -d -s tasks -n feat-one -c "$SB_TASKS/feat-one" 2>/dev/null
  tmux_t new-window -d -t '=tasks' -n feat-two -c "$SB_TASKS/feat-two" 2>/dev/null
  tmux_t new-window -d -t '=tasks' -n feat-loose -c "$SB_TASKS/feat-loose" 2>/dev/null
  tmux_t has-session -t '=tasks' 2>/dev/null || {
    printf '    skip (could not start isolated tmux server)\n'
    return 0
  }

  # Opening the master is the moment the project's session exists, so it is
  # where the strays are collected.
  local out
  out="$(WANT_TMUX=1 iw master myproj 2>&1)"
  assert_contains "says it moved the first one" "moved tmux window 'feat-one'" "$out"
  assert_contains "and the second" "moved tmux window 'feat-two'" "$out"

  local gathered
  gathered="$(tmux_t list-windows -t '=projects-myproj' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')"
  assert_contains "the project's tasks are in its session" "feat-one" "$gathered"
  assert_contains "both of them" "feat-two" "$gathered"

  # A task belonging to no project is none of the project's business.
  local shared
  shared="$(tmux_t list-windows -t '=tasks' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')"
  assert_contains "the loose task was left alone" "feat-loose" "$shared"
  case "$shared" in
    *feat-one*|*feat-two*) bad "a project task was left in the shared session" ;;
    *) ok ;;
  esac

  # Idempotent: nothing left to move, so nothing is said about moving.
  out="$(WANT_TMUX=1 iw master myproj 2>&1)"
  case "$out" in
    *"moved tmux window"*) bad "a second master start moved windows again" ;;
    *) ok ;;
  esac
}

test_master_left_in_the_old_shared_session_is_adopted() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw feat/two -r backend -p other >/dev/null 2>&1

  # The world as it was: every master a window in one shared 'projects' session.
  tmux_t new-session -d -s projects -n myproj -c "$SB_PROJECTS/myproj" 2>/dev/null
  tmux_t new-window -d -t '=projects' -n other -c "$SB_PROJECTS/other" 2>/dev/null
  tmux_t has-session -t '=projects' 2>/dev/null || {
    printf '    skip (could not start isolated tmux server)\n'
    return 0
  }

  local out
  out="$(WANT_TMUX=1 iw --detach master myproj 2>&1)"
  assert_contains "says where the master was" "old shared 'projects' session" "$out"
  assert_contains "and that it moved it" "moved tmux window 'myproj'" "$out"

  # Adopted, not duplicated: the running agent keeps its pane, and no second
  # master is started against the same PROJECT.md.
  assert_contains "the master is not started twice" "already open" "$out"
  assert_eq "it is the first window of the project's session" "myproj" \
    "$(tmux_t list-windows -t '=projects-myproj' -F '#{window_name}' 2>/dev/null | head -1)"

  # Another project's master is nobody else's business.
  assert_contains "the other master was left where it was" "other" \
    "$(tmux_t list-windows -t '=projects' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')"
}

test_attach_and_detach_move_the_tasks_window() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  WANT_TMUX=1 iw master myproj >/dev/null 2>&1
  WANT_TMUX=1 iw --detach feat/two -r backend >/dev/null 2>&1

  # feat-two starts loose, in the shared session.
  assert_contains "starts in the shared session" "feat-two" \
    "$(tmux_t list-windows -t '=tasks' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')"

  local out
  out="$(WANT_TMUX=1 iw project add myproj feat-two 2>&1)"
  assert_contains "attaching says where the window went" "moved tmux window 'feat-two'" "$out"
  assert_contains "and it is in the project session" "feat-two" \
    "$(tmux_t list-windows -t '=projects-myproj' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')"

  out="$(WANT_TMUX=1 iw project rm myproj feat-two 2>&1)"
  assert_contains "detaching moves it back" "moved tmux window 'feat-two'" "$out"
  assert_contains "to the shared session" "feat-two" \
    "$(tmux_t list-windows -t '=tasks' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')"
}

test_task_created_from_the_project_directory_joins_it() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  iw_in "$SB_PROJECTS/myproj" feat/two -r backend >/dev/null 2>&1
  assert_file "the new task was attached without -p" "$SB_TASKS/feat-two/.iwork/task"
  assert_eq "to the project it was created from" "myproj" \
    "$(sed -n 's/^IWORK_PROJECT=//p' "$SB_TASKS/feat-two/.iwork/task")"
}

test_rm_refuses_from_the_project_directory() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  # confirm() reads /dev/tty, which a pane running an agent has, so the prompt
  # that would normally catch this is answered by the agent itself.
  assert_fails "rm refuses from the project directory" \
    iw_in "$SB_PROJECTS/myproj" rm -f feat-one
  assert_dir "and the task is still there" "$SB_TASKS/feat-one"
  assert_contains "saying where it will run instead" "cd' out first" \
    "$(iw_in "$SB_PROJECTS/myproj" rm -f feat-one 2>&1)"

  # From outside the project it is the operator's again.
  assert_ok "but not from outside the project" iw rm -f feat-one
}

test_project_delete_refuses_from_the_project_directory() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  assert_fails "project delete refuses from the project directory" \
    iw_in "$SB_PROJECTS/myproj" project delete -f myproj
  assert_dir "and the memory is still there" "$SB_PROJECTS/myproj"
}

test_from_is_recorded_in_the_project_history() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw feat/two --from feat-one -r backend -p myproj >/dev/null 2>&1

  # Once the task folders are gone this is the only record that the stack
  # existed, which is the point at which the stack matters.
  assert_grep "the base a task was stacked on is recorded" "from=feat-one" \
    "$(pf myproj history.tsv)"
  assert_eq "and only the stacked task records one" "1" \
    "$(grep -c 'from=' "$(pf myproj history.tsv)" | tr -d ' ')"
}

test_agents_row_with_a_pane_but_no_pid_still_lists() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  # Tab is IFS whitespace, so 'read' once collapsed the empty pid into the pane.
  # A harness that exports a pane but no pid was invisible in the listing that
  # exists to find it.
  local WANT_SESSION_ID="sess-pane" WANT_CLAUDE_PID="" WANT_PANE="%3"
  hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart"}' >/dev/null

  local out
  out="$(iw project agents myproj 2>&1)"
  assert_contains "a row with a pane but no pid is still listed" "sess-pane" "$out"
  assert_contains "and its pane is the field that survives" "pane %3" "$out"
}

test_agents_json_is_parseable_and_joinable() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  local WANT_SESSION_ID="sess-task" WANT_CLAUDE_PID="$$" WANT_PANE="%7"
  hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart"}' >/dev/null

  local out
  out="$(iw project agents --json myproj 2>&1)"
  assert_ok "the json parses" python3 -c 'import json,sys; json.load(sys.stdin)' <<<"$out"
  assert_contains "carries a version for consumers to check" '"api_version": 2' "$out"
  assert_contains "names the project" '"project": "myproj"' "$out"
  assert_contains "carries the session id to join on" '"session": "sess-task"' "$out"
  assert_contains "and the pane to fall back to" '"pane": "%7"' "$out"
  assert_contains "with the role" '"role": "task"' "$out"

  # An empty column is null rather than "", so a consumer testing for a pane
  # does not have to know that "" means there is none.
  WANT_SESSION_ID="sess-bare" WANT_PANE=""
  hook_fire "$SB_PROJECTS/myproj" '{"hook_event_name":"SessionStart"}' >/dev/null
  out="$(iw project agents --json myproj 2>&1)"
  assert_ok "still parses with empty columns" python3 -c 'import json,sys; json.load(sys.stdin)' <<<"$out"
  assert_contains "a master has no task" '"task": null' "$out"
  assert_contains "and an absent pane is null" '"pane": null' "$out"
}

test_agents_json_is_empty_but_valid_with_no_agents() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  local out
  out="$(iw project agents --json myproj 2>&1)"
  assert_ok "an empty listing is still valid json" \
    python3 -c 'import json,sys; d=json.load(sys.stdin); sys.exit(0 if d["agents"]==[] else 1)' <<<"$out"
}

test_agents_tsv_keeps_empty_columns_as_columns() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local WANT_SESSION_ID="sess-pane" WANT_CLAUDE_PID="" WANT_PANE="%3"
  hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart"}' >/dev/null

  local out
  out="$(iw project agents --tsv myproj 2>&1)"
  # Columns: task, role, session, pid, pane, transcript, last_active_seconds.
  assert_eq "the pane stays in column 5 despite the empty pid" "%3" \
    "$(printf '%s\n' "$out" | awk -F'\t' '$3 == "sess-pane" { print $5 }')"
  assert_eq "and the role in column 2" "task" \
    "$(printf '%s\n' "$out" | awk -F'\t' '$3 == "sess-pane" { print $2 }')"
}

test_agents_format_flags_are_exclusive() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  assert_fails "--json and --tsv together are refused" \
    iw project agents --json --tsv myproj
  assert_fails "an unknown format flag is still refused" \
    iw project agents --yaml myproj
}


test_message_flag_after_the_subcommand_is_refused() {
  mk_repo backend
  iw feat/one -r backend >/dev/null 2>&1

  # It used to be forwarded to claude, which errors in a pane nobody is
  # watching: the window is left at a shell and the listing says 'open', which
  # is what a task you opened by hand looks like.
  assert_fails "-m after the task name is refused" \
    iw claude feat-one -m "do the thing"
  assert_contains "and says where it goes instead" 'iwork -m "<message>" claude' \
    "$(iw claude feat-one -m "do the thing" 2>&1)"
  assert_fails "same for codex" iw codex feat-one --message "do the thing"
}

# --- resurrect ----------------------------------------------------------------

# The claude stub exits the moment it is sent into a pane, so a task created in
# the sandbox already looks exactly like one whose agent a dead tmux server took
# with it: the window is there, the pane is back at a shell.

test_resurrect_restarts_a_dead_agent_pane() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  WANT_TMUX=1 iw --detach feat/one -r backend >/dev/null 2>&1

  local out
  out="$(WANT_TMUX=1 iw resurrect 2>&1)"
  assert_contains "the dead pane is restarted" "feat-one: restarted" "$out"
  assert_contains "and resumes the conversation it was having" "claude --continue" "$out"

  # The window it already had is the one it keeps: a second one would be a
  # second agent for the same worktrees.
  local count
  count="$(tmux_t list-windows -t '=tasks' -F '#{window_name}' 2>/dev/null | grep -c '^feat-one$')"
  assert_eq "no second window was made" "1" "$(printf '%s' "$count" | tr -d ' ')"
}

test_resurrect_opens_a_window_for_a_task_that_has_none() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  # Created with tmux off, so the task exists on disk with no window anywhere —
  # which is what every task looks like after a server is lost outright.
  iw feat/one -r backend >/dev/null 2>&1

  assert_contains "a window is opened for it" "feat-one: opened a window" \
    "$(WANT_TMUX=1 iw resurrect 2>&1)"
  assert_contains "in the session the task belongs to" "feat-one" \
    "$(tmux_t list-windows -t '=tasks' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')"
}

test_resurrect_restarts_only_what_the_server_says_is_live() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  iw feat/one -r backend >/dev/null 2>&1
  iw feat/two -r backend >/dev/null 2>&1
  printf 'half done\n' > "$SB_TASKS/feat-two/backend/scratch.txt"
  iw archive feat-two >/dev/null 2>&1
  assert_dir "the archived task kept its folder" "$SB_TASKS/feat-two"

  local out
  out="$(WANT_TMUX=1 iw resurrect 2>&1)"
  assert_contains "a live task is brought back" "feat-one: opened a window" "$out"
  assert_contains "an archived one whose folder stayed is not" "feat-two: not a live task in iwork; left alone" "$out"
  assert_no_grep_str "and gets no window" "feat-two" "$(tmux_t list-windows -a -F '#{window_name}' 2>/dev/null | tr '\n' ' ')"

  assert_contains "without the server it restarts nothing" "resurrect needs the iwork server" \
    "$(WANT_SERVER_URL=http://127.0.0.1:9 WANT_TMUX=1 iw resurrect 2>&1)"
}

test_resurrect_closes_a_window_whose_task_is_gone() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  WANT_TMUX=1 iw --detach feat/one -r backend >/dev/null 2>&1

  # Deleted behind iwork's back, which is how a restorer ends up replaying a
  # window for a task that no longer exists.
  rm -rf "$SB_TASKS/feat-one"

  assert_contains "the leftover window is closed" "closed window 'feat-one'" \
    "$(WANT_TMUX=1 iw resurrect 2>&1)"
  case "$(tmux_t list-windows -t '=tasks' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')" in
    *feat-one*) bad "resurrect left the leftover window behind" ;;
    *) ok ;;
  esac
}

test_resurrect_never_closes_a_window_with_something_running() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  WANT_TMUX=1 iw --detach feat/one -r backend >/dev/null 2>&1

  local pane
  pane="$(tmux_t list-panes -t '=tasks:feat-one' -F '#{pane_id}' 2>/dev/null | head -1)"
  # 'cat' with no argument blocks on stdin forever, so the pane reports a live
  # foreground job without the suite having to sleep for one.
  tmux_t send-keys -t "$pane" 'cat' Enter 2>/dev/null
  wait_for_pane_command "$pane" cat || { printf '    skip (pane never ran cat)\n'; return 0; }
  rm -rf "$SB_TASKS/feat-one"

  local out
  out="$(WANT_TMUX=1 iw resurrect 2>&1)"
  assert_contains "it says why the window was spared" "running 'cat'" "$out"
  assert_contains "the window is still there" "feat-one" \
    "$(tmux_t list-windows -t '=tasks' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')"
}

test_resurrect_never_types_into_a_pane_that_is_busy() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  WANT_TMUX=1 iw --detach feat/one -r backend >/dev/null 2>&1

  local pane
  pane="$(tmux_t list-panes -t '=tasks:feat-one' -F '#{pane_id}' 2>/dev/null | head -1)"
  tmux_t send-keys -t "$pane" 'cat' Enter 2>/dev/null
  wait_for_pane_command "$pane" cat || { printf '    skip (pane never ran cat)\n'; return 0; }

  # Typing 'claude --continue' at an editor puts it in a buffer, so a pane that
  # is not an idle shell is reported and left alone.
  local out
  out="$(WANT_TMUX=1 iw resurrect 2>&1)"
  assert_contains "the busy pane is left alone" "left alone" "$out"
  case "$out" in
    *"feat-one: restarted"*) bad "resurrect typed into a busy pane" ;;
    *) ok ;;
  esac
}

test_resurrect_dry_run_changes_nothing() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  WANT_TMUX=1 iw --detach feat/one -r backend >/dev/null 2>&1
  iw feat/two -r backend >/dev/null 2>&1
  rm -rf "$SB_TASKS/feat-one"

  local out
  out="$(WANT_TMUX=1 iw resurrect -n 2>&1)"
  assert_contains "it says it is a dry run" "Dry run" "$out"
  assert_contains "and what it would close" "would close window 'feat-one'" "$out"
  assert_contains "and what it would open" "feat-two: would open" "$out"

  local windows
  windows="$(tmux_t list-windows -t '=tasks' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')"
  assert_contains "the leftover window is untouched" "feat-one" "$windows"
  case "$windows" in
    *feat-two*) bad "a dry run opened a window" ;;
    *) ok ;;
  esac
}

test_resurrect_leaves_a_big_tasks_own_session_alone() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  mk_repo frontend
  WANT_TMUX=1 iw --detach --big feat/one -r backend frontend >/dev/null 2>&1
  tmux_t has-session -t '=tasks-feat-one' 2>/dev/null || {
    printf '    skip (--big session not created in this environment)\n'; return 0; }

  WANT_TMUX=1 iw resurrect >/dev/null 2>&1

  # The repo windows in a --big session are named after repos, not tasks. A
  # sweep that read them as task windows would close every one of them.
  local windows
  windows="$(tmux_t list-windows -t '=tasks-feat-one' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')"
  assert_contains "the agent window survives" "feat-one" "$windows"
  assert_contains "and so does the backend repo window" "backend" "$windows"
  assert_contains "and the frontend one" "frontend" "$windows"
}

test_resurrect_big_restores_a_task_to_its_own_session() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  # Bigness is recorded in the session layout and nowhere on disk, so a task
  # whose session died can only come back big by being named.
  iw feat/one -r backend >/dev/null 2>&1

  WANT_TMUX=1 iw resurrect --big feat-one >/dev/null 2>&1
  if ! tmux_t has-session -t '=tasks-feat-one' 2>/dev/null; then
    printf '    skip (--big session not created in this environment)\n'
    return 0
  fi
  ok

  case "$(tmux_t list-windows -t '=tasks' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')" in
    *feat-one*) bad "the big task also got a window in the shared session" ;;
    *) ok ;;
  esac

  assert_contains "and list says it owns a session" "(session)" \
    "$(WANT_TMUX=1 iw --big list 2>&1 | grep feat-one)"
}

test_resurrect_big_refuses_a_task_that_is_not_there() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  WANT_TMUX=1 assert_fails "--big on a task that does not exist is refused" \
    iw resurrect --big feat-nope
  assert_contains "and says so" "no such task" \
    "$(WANT_TMUX=1 iw resurrect --big feat-nope 2>&1)"
}

test_project_delete_closes_only_its_master_when_other_windows_are_there() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  iw project new myproj >/dev/null 2>&1
  WANT_TMUX=1 iw master myproj >/dev/null 2>&1
  # A task detached from the project whose window was not moved out, say.
  tmux_t new-window -d -t '=projects-myproj' -n feat-left >/dev/null 2>&1

  WANT_TMUX=1 iw project delete -f myproj >/dev/null 2>&1
  local windows
  windows="$(tmux_t list-windows -t '=projects-myproj' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')"
  assert_contains "the other window survives" "feat-left" "$windows"
  assert_no_grep_str "the master is closed" "myproj" "$windows"
}

test_resurrect_keeps_a_master_window() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  WANT_TMUX=1 iw master myproj >/dev/null 2>&1

  # A master window is named after its project, and no task of that name exists.
  # A sweep that did not know the difference would close it.
  WANT_TMUX=1 iw resurrect >/dev/null 2>&1
  assert_contains "the master window survives the sweep" "myproj" \
    "$(tmux_t list-windows -t '=projects-myproj' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')"
}

# The incident this guards against: a kill-server meant for a test server, run
# from inside tmux with only TMUX_TMPDIR set, killed the real one. A decoy
# server stands in for it, named by $TMUX the way a real pane's shell has it.
test_harness_never_reaches_the_server_in_TMUX() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  local decoy="$SB/decoy/sock"
  mkdir -p "$SB/decoy" && chmod 700 "$SB/decoy"
  env -u TMUX tmux -S "$decoy" -f /dev/null new-session -d -s real-work </dev/null >/dev/null 2>&1 || {
    printf '    skip (could not start a decoy server)\n'; return 0; }
  local pid=""
  pid="$(env -u TMUX tmux -S "$decoy" display -p '#{pid}')"
  mk_repo backend

  (
    export TMUX="$decoy,$pid,0"
    # Everything the suite does to tmux: iwork through iw, and its own helpers.
    WANT_TMUX=1 iw --detach feat/one -r backend -p myproj >/dev/null 2>&1
    WANT_TMUX=1 iw resurrect >/dev/null 2>&1
    tmux_t kill-session -t '=projects-myproj' >/dev/null 2>&1
    tmux_t kill-server >/dev/null 2>&1
    tmux_kill_server
  )

  assert_ok "the server in \$TMUX survived the harness" env -u TMUX tmux -S "$decoy" has-session -t '=real-work'

  # And the decoy is a fair stand-in: the unsafe form does reach it.
  ( export TMUX="$decoy,$pid,0" TMUX_TMPDIR="$SB/tmux"; tmux kill-server >/dev/null 2>&1 ) # unsafe on purpose: the decoy
  assert_fails "TMUX_TMPDIR alone would have killed it" env -u TMUX tmux -S "$decoy" has-session -t '=real-work'
  env -u TMUX tmux -S "$decoy" kill-server >/dev/null 2>&1 || true
}

# Static half of the same guard: every kill in this file goes through the
# pinned helpers or names its socket, so a new test can't bring the unsafe form
# back without failing here.
test_every_tmux_kill_in_the_suite_names_its_socket() {
  local offenders=""
  offenders="$(grep -nE '(^|[^_[:alnum:]])tmux[^_]*kill-(server|session)' "$TESTS_DIR/run.sh" |
    grep -v '^[0-9]*:[[:space:]]*#' | grep -vE -- '-S "|-L |# unsafe on purpose: the decoy$' || true)"
  assert_eq "no tmux kill without -S/-L" "" "$offenders"
}

test_resurrect_brings_masters_back_after_the_server_died() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  mk_repo frontend
  # alpha: master died with the server (old row, no reason), has tasks.
  # beta: tasks, never a master. gamma: master died, no tasks left.
  # delta: tasks, master died once, then a later one was closed with /exit.
  # epsilon: tasks, master hung up (reason 'other').
  WANT_TMUX=1 iw --detach feat/one -r backend -p alpha >/dev/null 2>&1
  WANT_TMUX=1 iw --detach feat/two -r frontend -p alpha >/dev/null 2>&1
  WANT_TMUX=1 iw --detach feat/three -r backend -p beta >/dev/null 2>&1
  WANT_TMUX=1 iw --detach feat/four -r backend -p delta >/dev/null 2>&1
  WANT_TMUX=1 iw --detach feat/five -r frontend -p epsilon >/dev/null 2>&1
  iw project new gamma >/dev/null 2>&1
  WANT_TMUX=1 iw --detach master alpha >/dev/null 2>&1
  local p=""
  for p in alpha gamma delta; do
    fake_master "$p" "sess-$p" ""
  done
  fake_master delta sess-d2 prompt_input_exit
  fake_master epsilon sess-epsilon other

  # The server dies and takes every window with it. tmux_t clears $TMUX, so
  # this is the sandbox's server and nobody else's.
  tmux_t kill-server >/dev/null 2>&1
  tmux_t start-server </dev/null >/dev/null 2>&1

  local out
  out="$(WANT_TMUX=1 iw resurrect 2>&1)"

  assert_contains "alpha's master is reported back" "master of 'alpha': opened" "$out"
  assert_eq "alpha's master is the first window again" "alpha" \
    "$(tmux_t list-windows -t '=projects-alpha' -F '#{window_index} #{window_name}' 2>/dev/null | sort -n | head -1 | cut -d' ' -f2)"
  assert_contains "alpha's tasks are back too" "feat-two" "$(windows_of_session projects-alpha)"

  local pane="" i=""
  pane="$(tmux_t list-panes -t '=projects-alpha:alpha' -F '#{pane_id}' 2>/dev/null | head -1)"
  for i in 1 2 3 4 5 6 7 8 9 10; do
    tmux_t capture-pane -p -t "$pane" 2>/dev/null | tr -d ' \n' | grep -q 'claude--continue' && break
    sleep 0.2
  done
  # Squeezed: the shell wraps the line in a narrow pane wherever it likes.
  assert_contains "on its last conversation" "claude--continue" \
    "$(tmux_t capture-pane -p -t "$pane" 2>/dev/null | tr -d ' \n')"

  case "$(windows_of_session projects-beta)" in
    *beta*) bad "a project that never had a master got one" ;;
    *) ok ;;
  esac
  assert_contains "beta is told how to start one" "project 'beta' has no master" "$out"
  assert_eq "a project with no tasks left gets no master" "" "$(windows_of_session projects-gamma)"
  case "$(windows_of_session projects-delta)" in
    *delta*) bad "a master closed with /exit came back" ;;
    *) ok ;;
  esac
  assert_contains "a master that hung up comes back" "master of 'epsilon': opened" "$out"

  out="$(WANT_TMUX=1 iw resurrect 2>&1)"
  assert_eq "a second resurrect makes no second master" "1" \
    "$(tmux_t list-windows -t '=projects-alpha' -F '#{window_name}' 2>/dev/null | grep -cx alpha | tr -d ' ')"
}

# A master promoted from a task comes back with the task, in its window; a
# second one in the workspace would race it for the role.
test_resurrect_leaves_a_promoted_master_to_its_task() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  WANT_TMUX=1 iw --detach feat/one -r backend >/dev/null 2>&1
  WANT_SESSION_ID=sess-one WANT_PANE=%21 hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart"}' >/dev/null
  WANT_TMUX=1 iw project from-task feat-one --name bigproj >/dev/null 2>&1

  tmux_t kill-server >/dev/null 2>&1
  tmux_t start-server </dev/null >/dev/null 2>&1

  local out
  out="$(WANT_TMUX=1 iw resurrect -n 2>&1)"
  assert_contains "a dry run says where the master runs" "master of 'bigproj' runs in task 'feat-one'" "$out"
  assert_no_grep_str "and would open no other" "master of 'bigproj': would open" "$out"
  out="$(WANT_TMUX=1 iw resurrect 2>&1)"
  assert_contains "resurrect says so too" "master of 'bigproj' runs in task 'feat-one'" "$out"
  assert_no_grep_str "and opens no master window" "master of 'bigproj': opened" "$out"
  case "$(windows_of_session projects-bigproj)" in
    *bigproj*) bad "a second master was started in the workspace" ;;
    *) ok ;;
  esac
  assert_contains "the task's window is back" "feat-one" "$(tmux_t list-windows -a -F '#{window_name}' 2>/dev/null)"
}

test_session_end_records_why_it_ended() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local WANT_SESSION_ID="sess-r1" WANT_CLAUDE_PID="$$" WANT_PANE="%7" WANT_MASTER_OF=myproj
  hook_fire "$SB_PROJECTS/myproj" '{"hook_event_name":"SessionStart"}' >/dev/null
  hook_fire "$SB_PROJECTS/myproj" '{"hook_event_name":"SessionEnd","reason":"prompt_input_exit"}' >/dev/null
  WANT_SESSION_ID="sess-r2"
  hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionStart"}' >/dev/null
  hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"SessionEnd","reason":"other"}' >/dev/null
  unset WANT_SESSION_ID WANT_CLAUDE_PID WANT_PANE WANT_MASTER_OF

  local f="$(pf myproj agents.tsv)"
  assert_eq "a master's /exit is recorded" "master prompt_input_exit" \
    "$(awk -F'\t' '$4 == "sess-r1" && $2 == "ended" { print $8, $9 }' "$f")"
  assert_eq "a task's hangup is recorded" "task other" \
    "$(awk -F'\t' '$4 == "sess-r2" && $2 == "ended" { print $8, $9 }' "$f")"
  assert_eq "a registration carries no reason" "" \
    "$(awk -F'\t' '$4 == "sess-r1" && $2 == "registered" { print $9 }' "$f" | head -1)"
  # The extra column must not disturb who is live: both are ended.
  assert_contains "neither is listed as live" "(none)" "$(iw project agents myproj 2>&1)"
}

test_resurrect_dry_run_names_the_master_it_would_reopen() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  mk_repo frontend
  WANT_TMUX=1 iw --detach feat/one -r backend -p alpha >/dev/null 2>&1
  WANT_TMUX=1 iw --detach feat/two -r frontend -p alpha >/dev/null 2>&1
  fake_master alpha sess-a ""
  tmux_t kill-server >/dev/null 2>&1
  tmux_t start-server </dev/null >/dev/null 2>&1

  local out
  out="$(WANT_TMUX=1 iw resurrect -n 2>&1)"
  assert_contains "dry run names it" "master of 'alpha': would open" "$out"
  assert_eq "and opens nothing" "" "$(windows_of_session projects-alpha)"
}

# The default claude stub throws its arguments away, and what these are about is
# exactly the arguments: which sessions get Remote Control and under what name.
recording_claude() {
  cat > "$SB/bin/claude" <<STUB
#!/bin/sh
printf '%s\n' "\$*" >> "$SB/claude-argv"
exit 0
STUB
  chmod +x "$SB/bin/claude"
}

# send-keys returns before the pane's shell has run anything.
wait_for_claude_argv() {
  local waited=0
  while (( waited < 50 )); do
    grep -q "$1" "$SB/claude-argv" 2>/dev/null && return 0
    command sleep 0.1
    waited=$((waited + 1))
  done
  return 1
}

test_master_remote_control_names_the_master() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  recording_claude
  WANT_MASTER_RC=on iw feat/one -r backend -p myproj >/dev/null 2>&1
  WANT_TMUX=1 WANT_MASTER_RC=on iw --detach feat/two -r backend -p myproj >/dev/null 2>&1
  WANT_TMUX=1 WANT_MASTER_RC=on iw master myproj >/dev/null 2>&1

  wait_for_claude_argv 'remote-control' || true
  local argv
  argv="$(cat "$SB/claude-argv" 2>/dev/null)"
  assert_contains "the master is started with Remote Control" \
    "--remote-control myproj (master)" "$argv"
  # Only the master: the task was started first, so its line is the one without.
  assert_eq "and the task is not" "1" "$(grep -c 'remote-control' "$SB/claude-argv" 2>/dev/null | tr -d ' ')"
}

test_master_remote_control_is_off_by_default() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  recording_claude
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  WANT_TMUX=1 iw master myproj >/dev/null 2>&1

  wait_for_claude_argv '' || true
  case "$(cat "$SB/claude-argv" 2>/dev/null)" in
    *remote-control*) bad "a master got Remote Control without asking for it" ;;
    *) ok ;;
  esac
}

test_master_remote_control_passes_the_message_through() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  recording_claude
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  WANT_TMUX=1 WANT_MASTER_RC=on iw -m 'plan the split' master myproj >/dev/null 2>&1

  wait_for_claude_argv 'plan the split' || true
  # The optional name must not swallow the prompt, and the prompt stays last.
  assert_contains "flag, name and prompt all arrive in order" \
    "--remote-control myproj (master) -- plan the split" "$(cat "$SB/claude-argv" 2>/dev/null)"
}

test_resurrect_keeps_remote_control_on_a_master() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  WANT_TMUX=1 iw --detach feat/one -r backend -p myproj >/dev/null 2>&1
  WANT_TMUX=1 WANT_MASTER_RC=on iw master myproj >/dev/null 2>&1

  local out
  out="$(WANT_TMUX=1 WANT_MASTER_RC=on iw resurrect -n 2>&1)"
  assert_contains "the master comes back with Remote Control" \
    "master of 'myproj': would run 'env IWORK_MASTER_OF=myproj claude --continue --remote-control myproj\ \(master\)'" "$out"
  assert_contains "and the task comes back without" "feat-one: would run 'claude --continue'" "$out"
}

test_update_keeps_remote_control_on_a_master() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  fake_claude || { printf '    skip (no cc to build the agent stub)\n'; return 0; }
  WANT_TMUX=1 iw --detach feat/one -r backend -p myproj >/dev/null 2>&1
  WANT_TMUX=1 WANT_MASTER_RC=on iw master myproj >/dev/null 2>&1
  wait_for_agent '=projects-myproj:myproj' || { printf '    skip (agent never started)\n'; return 0; }
  wait_for_agent '=projects-myproj:feat-one' || { printf '    skip (agent never started)\n'; return 0; }

  local out
  out="$(WANT_TMUX=1 WANT_MASTER_RC=on WANT_UPDATE_CLAUDE="$(bump_version_command)" iw update-agents -n 2>&1)"
  assert_contains "the master restarts with Remote Control" \
    "master of 'myproj': would restart with 'env IWORK_MASTER_OF=myproj claude --continue --remote-control myproj\ \(master\)'" "$out"
  assert_contains "and the task without" "feat-one: would restart with 'claude --continue'" "$out"
}

test_master_remote_control_off_means_off() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  recording_claude
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  WANT_TMUX=1 WANT_MASTER_RC=off iw master myproj >/dev/null 2>&1

  wait_for_claude_argv '' || true
  case "$(cat "$SB/claude-argv" 2>/dev/null)" in
    *remote-control*) bad "IWORK_MASTER_REMOTE_CONTROL=off still gave the master Remote Control" ;;
    *) ok ;;
  esac
}

test_master_refuses_a_project_name_with_spaces() {
  recording_claude
  mkdir -p "$SB_PROJECTS/my proj"
  local out
  out="$(WANT_MASTER_RC=on iw master 'my proj' 2>&1 || true)"
  assert_contains "refused before anything starts" "unsupported characters" "$out"
  assert_eq "and no claude ran" "" "$(cat "$SB/claude-argv" 2>/dev/null)"
}

test_config_checks_master_remote_control() {
  local out
  out="$(iw config set master-remote-control maybe 2>&1 || true)"
  assert_contains "a value that is neither on nor off is refused" "is on or off" "$out"
  iw config set master-remote-control on >/dev/null 2>&1
  assert_eq "on is accepted and read back" "on" "$(iw config get master-remote-control 2>&1)"
}

test_master_remote_control_value_is_not_case_sensitive() {
  mk_repo backend
  recording_claude
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  WANT_MASTER_RC=ON iw master myproj >/dev/null 2>&1
  assert_contains "ON is on" "--remote-control myproj (master)" "$(cat "$SB/claude-argv" 2>/dev/null)"
}

# A master reopened after the server died is the one restart nobody watches:
# it must come back on the phone too (IWORK_MASTER_REMOTE_CONTROL).
test_resurrect_reopened_master_keeps_remote_control() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  mk_repo frontend
  recording_claude
  WANT_TMUX=1 iw --detach feat/one -r backend -p alpha >/dev/null 2>&1
  WANT_TMUX=1 iw --detach feat/two -r frontend -p beta >/dev/null 2>&1
  local p=""
  for p in alpha beta; do
    fake_master "$p" "sess-$p" other
  done
  tmux_t kill-server >/dev/null 2>&1
  tmux_t start-server </dev/null >/dev/null 2>&1
  : > "$SB/claude-argv"

  local out
  out="$(WANT_TMUX=1 WANT_MASTER_RC=on iw resurrect 2>&1)"
  assert_contains "the report shows the flag" "master of 'alpha': opened its window running 'env IWORK_MASTER_OF=alpha claude --continue --remote-control alpha\ \(master\)'" "$out"
  local i=""
  for i in $(seq 50); do
    [ "$(grep -c -- '--remote-control' "$SB/claude-argv" 2>/dev/null)" -ge 2 ] && break
    sleep 0.1
  done
  assert_grep "alpha's master is back on Remote Control" "^--continue --remote-control alpha (master)$" "$SB/claude-argv"
  assert_grep "and beta's" "^--continue --remote-control beta (master)$" "$SB/claude-argv"

  # Off: the same reopen without the flag.
  tmux_t kill-server >/dev/null 2>&1
  tmux_t start-server </dev/null >/dev/null 2>&1
  : > "$SB/claude-argv"
  WANT_TMUX=1 iw resurrect >/dev/null 2>&1
  for i in $(seq 50); do
    [ "$(grep -c -- '--continue' "$SB/claude-argv" 2>/dev/null)" -ge 4 ] && break
    sleep 0.1
  done
  assert_no_grep "no flag when it is off" "remote-control" "$SB/claude-argv"
  assert_grep "but still on its last conversation" "^--continue$" "$SB/claude-argv"
}

test_resurrect_gathers_a_projects_task_back_into_its_session() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  WANT_TMUX=1 iw --detach feat/one -r backend -p myproj >/dev/null 2>&1
  tmux_t has-session -t '=projects-myproj' 2>/dev/null || {
    printf '    skip (project session not created in this environment)\n'; return 0; }

  # A restorer rebuilds windows from a snapshot with no idea which session each
  # one belongs in, so drift like this is exactly what it leaves behind.
  tmux_t new-session -d -s tasks 2>/dev/null
  tmux_t move-window -s '=projects-myproj:feat-one' -t '=tasks:' 2>/dev/null

  WANT_TMUX=1 iw resurrect >/dev/null 2>&1

  assert_contains "the task is back in its project's session" "feat-one" \
    "$(tmux_t list-windows -t '=projects-myproj' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')"
  case "$(tmux_t list-windows -t '=tasks' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')" in
    *feat-one*) bad "resurrect left the task in the shared session" ;;
    *) ok ;;
  esac
}

test_resurrect_is_refused_without_tmux() {
  mk_repo backend
  # Its whole job is repairing tmux state, so silently doing nothing would be
  # the wrong answer.
  assert_fails "resurrect refuses with --no-tmux" iw resurrect
  assert_contains "and says why" "repairs tmux" "$(iw resurrect 2>&1)"
}

test_resurrect_rejects_an_unknown_argument() {
  assert_fails "a stray argument is refused" iw resurrect feat-one
  assert_contains "with the usage line" "iwork resurrect" "$(iw resurrect feat-one 2>&1)"
}

# --- the config command -------------------------------------------------------

# The config file is plain shell and always has been, which is fine until you
# want to change one thing: you open it, hope you remember the setting's name,
# and find out whether you got it right the next time something breaks.

test_config_lists_what_you_are_actually_getting() {
  local out
  out="$(iw config 2>&1)"

  assert_contains "it names the file" "$SB/config" "$out"
  assert_contains "a setting from the file is marked as such" "config" "$out"
  # TASKS_DIR is derived from REPO_DIR when unset, so printing the raw variable
  # would report it as unset -- the opposite of what this is for.
  assert_contains "a derived setting shows its effective value" "$SB_TASKS" "$out"
}

test_config_get_takes_any_spelling_of_the_name() {
  assert_eq "the full name" "claude" "$(iw config get IWORK_AGENT)"
  assert_eq "without the prefix" "claude" "$(iw config get agent)"
  assert_eq "and in any case" "claude" "$(iw config get AGENT)"
}

test_config_get_refuses_a_setting_that_does_not_exist() {
  assert_fails "an unknown setting is refused" iw config get nonsense
  assert_contains "and the real ones are listed" "AGENT" \
    "$(iw config get nonsense 2>&1)"
}

test_config_set_writes_the_file_and_keeps_the_rest_of_it() {
  printf '# a comment of my own\n' >> "$SB/config"

  iw config set agent codex >/dev/null 2>&1

  assert_grep "the setting is written" 'IWORK_AGENT="codex"' "$SB/config"
  assert_grep "and what was already there stays" 'a comment of my own' "$SB/config"
  assert_eq "and reading it back agrees" "codex" "$(iw config get agent)"
}

test_config_stays_private_once_it_holds_a_token() {
  iw config set IWORK_SERVER_TOKEN abc123 >/dev/null 2>&1
  assert_eq "a token makes the config private" "-rw-------" "$(ls -l "$SB/config" | cut -c1-10)"
  iw config set IWORK_EDITOR vim >/dev/null 2>&1
  assert_eq "and the next set keeps it so" "-rw-------" "$(ls -l "$SB/config" | cut -c1-10)"
  iw config unset IWORK_EDITOR >/dev/null 2>&1
  assert_eq "and so does unset" "-rw-------" "$(ls -l "$SB/config" | cut -c1-10)"
}

test_config_set_replaces_a_commented_example_in_place() {
  printf '# IWORK_SHOW_LOG_LINES=12      # how many entries project show prints\n' >> "$SB/config"

  iw config set show-log-lines 20 >/dev/null 2>&1

  assert_grep "the example became the setting" '^IWORK_SHOW_LOG_LINES="20"' "$SB/config"
  # The sentence next to a commented example is usually the only documentation
  # of what the setting does.
  assert_grep "and kept the sentence beside it" 'how many entries' "$SB/config"
  assert_eq "it is not written twice" "1" \
    "$(grep -c 'IWORK_SHOW_LOG_LINES' "$SB/config" | tr -d ' ')"
}

test_config_set_off_turns_a_switch_off() {
  iw config set big off >/dev/null 2>&1
  assert_grep "it is written as given" '^IWORK_BIG="off"' "$SB/config"
  assert_eq "and iwork takes it as off" "" "$(iw config get big 2>/dev/null)"
  assert_fails "a switch is on or off" iw config set big sometimes
}

test_config_refuses_a_group_name_the_file_cannot_hold() {
  assert_fails "a space in a group name is refused" iw config set 'repo-group-a b' x
  assert_ok "and every later command still works" iw config get agent
}

test_config_set_replaces_the_assignment_that_counts() {
  printf '# IWORK_SHOW_LOG_LINES=12   # how many\nIWORK_SHOW_LOG_LINES="5"\nIWORK_SHOW_LOG_LINES="7"\n' >> "$SB/config"

  iw config set show-log-lines 20 >/dev/null 2>&1

  assert_eq "the set is what the file says" "20" "$(iw config get show-log-lines)"
  assert_eq "one real assignment is left" "1" "$(grep -c '^IWORK_SHOW_LOG_LINES=' "$SB/config" | tr -d ' ')"
  assert_grep "and the commented example stays" '^# IWORK_SHOW_LOG_LINES=12' "$SB/config"
}

test_config_set_checks_the_value() {
  assert_fails "an agent iwork does not know is refused" iw config set agent emacs
  assert_contains "and says what it knows" "knows claude and codex" \
    "$(iw config set agent emacs 2>&1)"

  assert_fails "a PR sync interval must be a duration" iw config set pr-sync-interval often
  assert_ok "such as 90s" iw config set pr-sync-interval 90s
  assert_fails "PR sync is on or off" iw config set pr-sync sometimes
  assert_fails "a non-numeric line count is refused" iw config set show-log-lines lots
  assert_contains "and says what it wants" "positive integer" \
    "$(iw config set show-log-lines lots 2>&1)"

  # Checking here is the point: the alternative is finding out it was wrong the
  # next time the setting is used.
  assert_no_grep "nothing was written" "emacs" "$SB/config"
}

test_config_unset_removes_it() {
  iw config set agent codex >/dev/null 2>&1
  assert_grep "it is there first" 'IWORK_AGENT="codex"' "$SB/config"

  iw config unset agent >/dev/null 2>&1
  assert_no_grep "and gone after" 'IWORK_AGENT="codex"' "$SB/config"
  assert_fails "unsetting it twice says so" iw config unset agent
}

test_config_warns_when_the_environment_wins() {
  # Writing a setting the environment overrides looks like it worked and then
  # does nothing, which is the worst way to find out.
  assert_contains "it says the environment wins" "wins over the file" \
    "$(WANT_AGENT=codex iw config set agent claude 2>&1)"
}

test_config_group_set_and_rm() {
  mk_repo backend
  mk_repo frontend

  iw config group set claims backend frontend >/dev/null 2>&1

  assert_contains "and listed back" "@claims" "$(iw config group 2>&1)"
  assert_contains "with its repos" "backend frontend" "$(iw config group 2>&1)"

  iw config group rm claims >/dev/null 2>&1
  case "$(iw config group 2>&1)" in
    *"@claims"*) bad "and removed" ;;
    *) ok ;;
  esac
  assert_fails "removing it twice says so" iw config group rm claims
}

test_config_group_rm_tells_a_down_server_from_a_missing_group() {
  local out
  out="$(WANT_SERVER_URL=http://127.0.0.1:9 iw config group rm claims 2>&1)"
  assert_contains "a server that is down says so" "cannot reach the iwork server" "$out"
  assert_no_grep_str "rather than that the group does not exist" "no repo group" "$out"
}

test_config_group_set_warns_about_a_repo_that_is_not_there() {
  mk_repo backend

  # Still written: naming a repo you are about to clone is reasonable, so this
  # is a warning rather than a refusal.
  local out
  out="$(iw config group set claims backend nope 2>&1)"
  assert_contains "the unknown repo is named" "'nope' is not a repo" "$out"
  assert_contains "and the group is still written" "@claims" "$(iw config group 2>&1)"
}

test_config_path_prints_the_file() {
  assert_eq "it prints the config path" "$SB/config" "$(iw config path)"
}

test_config_rejects_a_subcommand_it_does_not_have() {
  assert_fails "an unknown subcommand is refused" iw config frobnicate
  assert_contains "with the usage" "iwork config" "$(iw config frobnicate 2>&1)"
}

# --- repo groups --------------------------------------------------------------

# A combination you keep typing gets a name. The '@' is what keeps it
# unambiguous: a group and a repo are allowed to share a name.

test_a_group_stands_for_its_repos() {
  mk_repo backend
  mk_repo frontend
  mk_repo shared

  WANT_GROUP_STACK="backend frontend" iw feat/one -r @stack >/dev/null 2>&1

  assert_dir "the first member is there" "$SB_TASKS/feat-one/backend"
  assert_dir "and the second" "$SB_TASKS/feat-one/frontend"
  assert_no_file "and nothing else" "$SB_TASKS/feat-one/shared"
}

test_a_group_combines_with_plain_repos_without_repeating() {
  mk_repo backend
  mk_repo frontend
  mk_repo shared

  # '-r @stack backend shared' is the group plus what it did not already
  # include, not a list with backend in it twice.
  WANT_GROUP_STACK="backend frontend" \
    iw feat/one -r @stack backend shared >/dev/null 2>&1

  assert_dir "the group came in" "$SB_TASKS/feat-one/backend"
  assert_dir "with the rest of it" "$SB_TASKS/feat-one/frontend"
  assert_dir "and the extra repo" "$SB_TASKS/feat-one/shared"
}

test_an_unknown_group_says_how_to_define_it() {
  mk_repo backend

  local out
  out="$(WANT_GROUP_STACK="backend" iw feat/one -r @nope 2>&1)"
  assert_contains "it names the group" "no repo group 'nope'" "$out"
  assert_contains "and how to define it" 'iwork config group set nope' "$out"
  # The one thing you want when you have mistyped a name is the list of real
  # ones.
  assert_contains "and the groups that do exist" "stack" "$out"
  assert_no_file "nothing was created" "$SB_TASKS/feat-one"
}

test_a_bare_at_sign_is_refused() {
  mk_repo backend
  assert_fails "'@' alone is refused" iw feat/one -r @
  assert_contains "and says what it wants" "needs a group name" \
    "$(iw feat/one -r @ 2>&1)"
}

test_a_group_name_may_have_a_dash() {
  mk_repo backend
  mk_repo frontend

  # '@rent-stack' reads from IWORK_REPO_GROUP_RENT_STACK: the same name mapping
  # the per-agent settings use.
  WANT_GROUP_RENT_STACK="backend frontend" iw feat/one -r @rent-stack >/dev/null 2>&1
  assert_dir "the dashed name resolved" "$SB_TASKS/feat-one/backend"
  assert_dir "to both repos" "$SB_TASKS/feat-one/frontend"
}

test_add_repo_takes_a_group() {
  mk_repo backend
  mk_repo frontend
  mk_repo shared
  iw feat/one -r shared >/dev/null 2>&1

  WANT_GROUP_STACK="backend frontend" iw add-repo feat-one -r @stack >/dev/null 2>&1
  assert_dir "the group was added" "$SB_TASKS/feat-one/backend"
  assert_dir "all of it" "$SB_TASKS/feat-one/frontend"
  assert_dir "beside what was there" "$SB_TASKS/feat-one/shared"
}

test_add_repo_skips_what_the_task_already_has() {
  mk_repo backend
  mk_repo frontend
  iw feat/one -r backend >/dev/null 2>&1

  # Groups make partial overlap the ordinary case: '-r @stack' on a task that
  # already has one member used to fail outright, so the shorthand broke the
  # second time you used it.
  local out
  out="$(WANT_GROUP_STACK="backend frontend" iw add-repo feat-one -r @stack 2>&1)"
  assert_contains "the one already there is named" "backend: already in this task" "$out"
  assert_dir "and the missing one is added" "$SB_TASKS/feat-one/frontend"
}

test_add_repo_of_only_repos_already_present_does_nothing() {
  mk_repo backend
  iw feat/one -r backend >/dev/null 2>&1

  local out
  out="$(iw add-repo feat-one -r backend 2>&1)"
  assert_contains "it says there is nothing to do" "Nothing to add" "$out"
  assert_dir "and the task is unchanged" "$SB_TASKS/feat-one/backend"
}

test_groups_complete_alongside_repos() {
  mk_repo backend

  local out
  out="$(WANT_GROUP_STACK="backend" iw --complete-repos 2>&1)"
  assert_contains "a real repo is offered" "backend" "$out"
  assert_contains "and the group, with its sigil" "@stack" "$out"
}

# --- rm from inside the thing being killed ------------------------------------

# iw() runs iwork outside tmux, which can never reach the case these cover: the
# window or session being destroyed is the one the caller is standing in. That
# only happens when iwork runs *in* the pane, so it gets a runner of its own,
# carrying the same sandbox environment iw() does.
make_pane_runner() {
  cat > "$SB/bin/iwp" <<RUNNER
#!/bin/bash
export PATH="$SB/bin:\$PATH"
export HOME="$SB_HOME"
export GIT_CONFIG_GLOBAL="$SB_HOME/.gitconfig"
export TMUX_TMPDIR="$SB/tmux"
export IWORK_CONFIG_FILE="$SB/config"
export IWORK_REPO_DIR="$SB_REPOS"
export IWORK_TASKS_DIR="$SB_TASKS"
export IWORK_PROJECTS_DIR="$SB_PROJECTS"
export IWORK_EDITOR="nvim"
export IWORK_ASSUME_YES=1
export CLAUDE_CODE_SESSION_ID=""
export CLAUDE_PID=""
exec "$IWORK_SRC" "\$@"
RUNNER
  chmod +x "$SB/bin/iwp"
}

wait_until_gone() {
  local path="$1" waited=0

  while (( waited < 100 )); do
    [[ -e "$path" ]] || return 0
    command sleep 0.1
    waited=$((waited + 1))
  done

  return 1
}

test_rm_kills_the_window_you_are_standing_in() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  WANT_TMUX=1 iw --detach feat/one -r backend >/dev/null 2>&1
  # A second task, so there is somewhere for the client to be moved to.
  WANT_TMUX=1 iw --detach feat/two -r backend >/dev/null 2>&1
  make_pane_runner

  local pane
  pane="$(tmux_t list-panes -t '=tasks:feat-one' -F '#{pane_id}' 2>/dev/null | head -1)"
  [[ -n "$pane" ]] || { printf '    skip (no pane for the task)\n'; return 0; }

  # This used to warn "close it yourself" and leave both the window and the
  # folder in place.
  tmux_t send-keys -t "$pane" 'iwp rm -f feat-one' Enter 2>/dev/null

  if ! wait_until_gone "$SB_TASKS/feat-one"; then
    bad "rm never removed the task folder from inside its own window"
    return 0
  fi
  ok

  # The deferred kill lands just after the folder goes, so give it a moment.
  local waited=0
  while (( waited < 50 )); do
    case "$(tmux_t list-windows -t '=tasks' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')" in
      *feat-one*) command sleep 0.1; waited=$((waited + 1)) ;;
      *) break ;;
    esac
  done

  local windows
  windows="$(tmux_t list-windows -t '=tasks' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')"
  case "$windows" in
    *feat-one*) bad "rm left the window it was standing in behind" ;;
    *) ok ;;
  esac
  assert_contains "and the other task is untouched" "feat-two" "$windows"
}

test_rm_kills_the_big_session_you_are_standing_in() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  mk_repo frontend
  WANT_TMUX=1 iw --detach --big feat/one -r backend frontend >/dev/null 2>&1
  tmux_t has-session -t '=tasks-feat-one' 2>/dev/null || {
    printf '    skip (--big session not created in this environment)\n'; return 0; }
  # Somewhere to land: without this the client would simply detach.
  WANT_TMUX=1 iw --detach feat/two -r backend >/dev/null 2>&1
  make_pane_runner

  local pane
  pane="$(tmux_t list-panes -t '=tasks-feat-one:feat-one' -F '#{pane_id}' 2>/dev/null | head -1)"
  [[ -n "$pane" ]] || { printf '    skip (no pane for the task)\n'; return 0; }

  tmux_t send-keys -t "$pane" 'iwp rm -f feat-one' Enter 2>/dev/null

  if ! wait_until_gone "$SB_TASKS/feat-one"; then
    bad "rm never removed the task folder from inside its own session"
    return 0
  fi
  ok

  local waited=0
  while (( waited < 50 )); do
    tmux_t has-session -t '=tasks-feat-one' 2>/dev/null || break
    command sleep 0.1
    waited=$((waited + 1))
  done

  if tmux_t has-session -t '=tasks-feat-one' 2>/dev/null; then
    bad "rm left the session it was standing in behind"
  else
    ok
  fi
  assert_dir "and the other task survived" "$SB_TASKS/feat-two"
}

test_rm_from_another_window_still_kills_immediately() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  WANT_TMUX=1 iw --detach feat/one -r backend >/dev/null 2>&1

  # Nothing is deferred when the caller is not standing in the target, so the
  # window is gone by the time rm returns.
  WANT_TMUX=1 iw rm -f feat-one >/dev/null 2>&1

  case "$(tmux_t list-windows -t '=tasks' -F '#{window_name}' 2>/dev/null | tr '\n' ' ')" in
    *feat-one*) bad "rm left the task window behind" ;;
    *) ok ;;
  esac
  assert_no_file "and the task folder is gone" "$SB_TASKS/feat-one"
}

# --- a task whose repos disagree ---------------------------------------------

# remove_worktrees reads the task's branch so it can record it in the project
# history. That read dies when the repos are on different branches -- and the
# die used to take the whole process with it, because 'die' calls exit, which
# terminates a command substitution's subshell rather than returning a status
# that the '|| true' inside it could catch.

test_rm_works_on_a_task_whose_repos_disagree() {
  mk_repo backend
  mk_repo frontend
  iw feat/one -r backend frontend -p myproj >/dev/null 2>&1
  git -C "$SB_TASKS/feat-one/frontend" checkout -q -b feat/went-its-own-way

  # It printed its plan, asked, and exited having removed nothing and said
  # nothing -- 2>/dev/null had eaten the one sentence that explained it.
  assert_ok "rm removes it anyway" iw rm -f feat-one
  assert_no_file "and the task is gone" "$SB_TASKS/feat-one"
  assert_dir "while the project it was in survives" "$SB_PROJECTS/myproj"
}

test_project_delete_cascade_survives_a_mixed_branch_task() {
  mk_repo backend
  mk_repo frontend
  iw feat/one -r backend frontend -p myproj >/dev/null 2>&1
  git -C "$SB_TASKS/feat-one/frontend" checkout -q -b feat/went-its-own-way

  # The same read, reached through the cascade: this is how it was found.
  assert_ok "the cascade completes" iw project delete -rf myproj
  assert_no_file "the task is gone" "$SB_TASKS/feat-one"
  assert_no_file "and so is the project" "$SB_PROJECTS/myproj"
}

test_a_mixed_branch_task_is_still_removable_without_a_project() {
  mk_repo backend
  mk_repo frontend
  iw feat/one -r backend frontend >/dev/null 2>&1
  git -C "$SB_TASKS/feat-one/frontend" checkout -q -b feat/went-its-own-way

  # Unattached tasks never reached the branch read at all, which is why this
  # went unnoticed: it only bit tasks that belonged to a project.
  assert_ok "rm removes it" iw rm -f feat-one
  assert_no_file "and the task is gone" "$SB_TASKS/feat-one"
}

# --- files nobody claimed ----------------------------------------------------

# An agent that writes a note at the task root rather than inside a repo used to
# make the task un-removable: rm took the worktrees, rmdir found the folder
# non-empty, and the run reported success while leaving the folder behind for
# you to finish by hand.

test_rm_lists_and_removes_files_it_did_not_create() {
  mk_repo backend
  iw feat/one -r backend >/dev/null 2>&1
  printf 'notes\n' > "$SB_TASKS/feat-one/HANDOFF.md"
  printf 'x\n' > "$SB_TASKS/feat-one/report.html"

  local out
  out="$(iw rm -f feat-one 2>&1)"

  # Listed before they go, which is the whole safety story now that they do go.
  assert_contains "the stray note is named in the plan" "HANDOFF.md" "$out"
  assert_contains "and so is the other file" "report.html" "$out"
  assert_contains "and said not to be iwork's" "iwork did not put it here" "$out"
  assert_no_file "the task folder is actually gone" "$SB_TASKS/feat-one"
}

test_rm_takes_stray_dotfiles_too() {
  mk_repo backend
  iw feat/one -r backend >/dev/null 2>&1
  # A stray dotfile is exactly the kind of thing that kept a folder alive while
  # being invisible in the listing that explained why.
  printf 'SECRET=1\n' > "$SB_TASKS/feat-one/.env"

  local out
  out="$(iw rm -f feat-one 2>&1)"
  assert_contains "the dotfile is named" ".env" "$out"
  assert_no_file "and the folder is gone" "$SB_TASKS/feat-one"
}

test_rm_does_not_list_its_own_files_as_strays() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  # CLAUDE.md, AGENTS.md, .claude and .project are removed by name further
  # down; listing them here as well would be noise.
  local out
  out="$(iw rm -f feat-one 2>&1)"
  assert_no_grep_str "CLAUDE.md is not called a stray" "CLAUDE.md  (not a worktree" "$out"
  assert_no_grep_str "nor is the project link" ".project  (not a worktree" "$out"
  assert_no_file "and the folder still goes" "$SB_TASKS/feat-one"
}

test_rm_of_one_repo_leaves_stray_files_alone() {
  mk_repo backend
  mk_repo frontend
  iw feat/one -r backend frontend >/dev/null 2>&1
  printf 'notes\n' > "$SB_TASKS/feat-one/HANDOFF.md"

  # The task survives a partial removal, so nothing at its root is in scope.
  local out
  out="$(iw rm -f feat-one -r frontend 2>&1)"
  assert_no_file "the named worktree is gone" "$SB_TASKS/feat-one/frontend"
  assert_file "the stray file is untouched" "$SB_TASKS/feat-one/HANDOFF.md"
  case "$out" in
    *"iwork did not put it here"*) bad "a partial removal listed stray files" ;;
    *) ok ;;
  esac
}

test_rm_does_not_mistake_a_worktree_for_a_stray() {
  mk_repo backend
  iw feat/one -r backend >/dev/null 2>&1

  local out
  out="$(iw rm -f feat-one 2>&1)"
  case "$out" in
    *"backend  (not a worktree"*) bad "a worktree was listed as a stray file" ;;
    *) ok ;;
  esac
  assert_contains "it is listed as the worktree it is" "- backend" "$out"
}

# --- duplicate sessions -------------------------------------------------------

# A marked session does not reserve its plain name, so tmux will happily hold
# '!tasks' and 'tasks' at the same time -- which is how one logical session ends
# up split in two, with every lookup answering from whichever it sees first.
# Building that state by hand is exactly what the race produces.

test_a_marked_session_does_not_reserve_its_plain_name() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  WANT_TMUX=1 iw --detach feat/one -r backend >/dev/null 2>&1
  tmux_t rename-session -t '=tasks' '!tasks' 2>/dev/null

  # The premise of the whole bug: if tmux refused this, no duplicate could ever
  # exist and none of the folding below would be needed.
  assert_ok "tmux allows a second session under the unmarked name" \
    tmux_t new-session -d -s tasks -n stray
  assert_eq "so two sessions now share one base" "2" \
    "$(tmux_t list-sessions -F '#{session_name}' 2>/dev/null | sed 's/^[*!]//' | grep -c '^tasks$' | tr -d ' ')"
}

test_resurrect_folds_a_split_session_back_together() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  WANT_TMUX=1 iw --detach feat/one -r backend >/dev/null 2>&1
  WANT_TMUX=1 iw --detach feat/two -r backend >/dev/null 2>&1
  tmux_t rename-session -t '=tasks' '!tasks' 2>/dev/null

  # feat/three lands in a second, unmarked 'tasks' -- the split the race makes.
  iw feat/three -r backend >/dev/null 2>&1
  tmux_t new-session -d -s tasks -n feat-three 2>/dev/null

  assert_contains "resurrect reports the fold" "folded the duplicate tmux sessions" \
    "$(WANT_TMUX=1 iw resurrect 2>&1)"

  assert_eq "one session is left under that name" "1" \
    "$(tmux_t list-sessions -F '#{session_name}' 2>/dev/null | sed 's/^[*!]//' | grep -c '^tasks$' | tr -d ' ')"

  # The point of folding rather than killing: nothing that was open is lost.
  local windows
  windows="$(windows_of_session tasks)"
  assert_contains "the first task survived" "feat-one" "$windows"
  assert_contains "the second too" "feat-two" "$windows"
  assert_contains "and the one from the duplicate came across" "feat-three" "$windows"
}

test_resurrect_dry_run_reports_duplicates_without_folding() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  WANT_TMUX=1 iw --detach feat/one -r backend >/dev/null 2>&1
  tmux_t rename-session -t '=tasks' '!tasks' 2>/dev/null
  tmux_t new-session -d -s tasks -n stray 2>/dev/null

  assert_contains "the dry run names the split" "would fold the duplicate tmux sessions" \
    "$(WANT_TMUX=1 iw resurrect -n 2>&1)"
  assert_eq "and both sessions are still there" "2" \
    "$(tmux_t list-sessions -F '#{session_name}' 2>/dev/null | sed 's/^[*!]//' | grep -c '^tasks$' | tr -d ' ')"
}

test_creating_a_task_folds_a_twin_it_finds() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  WANT_TMUX=1 iw --detach feat/one -r backend >/dev/null 2>&1
  tmux_t rename-session -t '=tasks' '!tasks' 2>/dev/null
  # The twin, as a losing invocation would have left it.
  tmux_t new-session -d -s tasks -n stray 2>/dev/null

  # Any later task creation resolves the marked one and folds the stray in
  # rather than adding to the split.
  WANT_TMUX=1 iw --detach feat/two -r backend >/dev/null 2>&1

  assert_eq "one session under that name" "1" \
    "$(tmux_t list-sessions -F '#{session_name}' 2>/dev/null | sed 's/^[*!]//' | grep -c '^tasks$' | tr -d ' ')"
  assert_contains "with the stray window folded in" "stray" \
    "$(windows_of_session tasks)"
}

# --- session markers are opt-in ----------------------------------------------

# Renaming a session to carry its agent state is the one thing iwork does that
# makes a session's *name* move under other tools. Every session switcher looks
# a session up by the name it last saw, and the ones that create what they
# cannot find build a second session under the stale name. So the rename is off
# by default and the state is published as a tmux option instead.

marker_hook() {
  local event="$1" pane="$2" socket="$3" markers="${4:-}"

  printf '{"hook_event_name":"%s"}' "$event" | env \
    TMUX="$socket,1,0" TMUX_PANE="$pane" TMUX_TMPDIR="$SB/tmux" \
    HOME="$SB_HOME" IWORK_CONFIG_FILE="$SB/config" \
    IWORK_REPO_DIR="$SB_REPOS" IWORK_TASKS_DIR="$SB_TASKS" \
    IWORK_PROJECTS_DIR="$SB_PROJECTS" \
    IWORK_SESSION_MARKERS="$markers" \
    "$IWORK_SRC" --hook >/dev/null 2>&1
}

marker_fixture() {
  mk_repo backend
  iw feat/one -r backend >/dev/null 2>&1
  tmux_t new-session -d -s tasks -n feat-one -c "$SB_TASKS/feat-one" 2>/dev/null
  MARKER_PANE="$(tmux_t list-panes -t '=tasks:feat-one' -F '#{pane_id}' 2>/dev/null | head -1)"
  MARKER_SOCKET="$(tmux_t display-message -p '#{socket_path}' 2>/dev/null)"
  [[ -n "$MARKER_PANE" && -n "$MARKER_SOCKET" ]]
}

test_session_name_is_left_alone_by_default() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  marker_fixture || { printf '    skip (could not start isolated tmux server)\n'; return 0; }

  marker_hook Stop "$MARKER_PANE" "$MARKER_SOCKET"

  assert_eq "the session keeps its plain name" "tasks" \
    "$(tmux_t display-message -p -t "$MARKER_PANE" '#{session_name}')"
  # The window still carries it: window names are iwork's own, and no switcher
  # keys on them.
  assert_eq "while the window still shows the state" "!feat-one" \
    "$(tmux_t display-message -p -t "$MARKER_PANE" '#{window_name}')"
}

test_session_state_is_published_as_a_tmux_option() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  marker_fixture || { printf '    skip (could not start isolated tmux server)\n'; return 0; }

  # Reading it back through a format is the point -- that is how a status line
  # or a picker gets at it. Writing it with a '=' session target silently did
  # nothing, which only a read-back catches.
  marker_hook Stop "$MARKER_PANE" "$MARKER_SOCKET"
  assert_eq "waiting is published" "!" \
    "$(tmux_t display-message -p -t "$MARKER_PANE" '#{@iwork_state}')"

  marker_hook UserPromptSubmit "$MARKER_PANE" "$MARKER_SOCKET"
  assert_eq "and so is working" "*" \
    "$(tmux_t display-message -p -t "$MARKER_PANE" '#{@iwork_state}')"
}

test_session_markers_can_be_turned_on() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  marker_fixture || { printf '    skip (could not start isolated tmux server)\n'; return 0; }

  marker_hook Stop "$MARKER_PANE" "$MARKER_SOCKET" on
  assert_eq "the name carries the marker when asked for" "!tasks" \
    "$(tmux_t display-message -p -t "$MARKER_PANE" '#{session_name}')"
  assert_eq "and the option is still published" "!" \
    "$(tmux_t display-message -p -t "$MARKER_PANE" '#{@iwork_state}')"
}

test_turning_markers_off_converges_a_marked_session_back() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  marker_fixture || { printf '    skip (could not start isolated tmux server)\n'; return 0; }

  marker_hook Stop "$MARKER_PANE" "$MARKER_SOCKET" on
  assert_eq "marked while the feature was on" "!tasks" \
    "$(tmux_t display-message -p -t "$MARKER_PANE" '#{session_name}')"

  # Otherwise a tree marked before the setting changed would stay marked for as
  # long as those sessions live.
  marker_hook Stop "$MARKER_PANE" "$MARKER_SOCKET"
  assert_eq "and back to the plain name once it is off" "tasks" \
    "$(tmux_t display-message -p -t "$MARKER_PANE" '#{session_name}')"
}

test_fold_sessions_repairs_a_switcher_duplicate() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  WANT_TMUX=1 iw --detach feat/one -r backend >/dev/null 2>&1
  tmux_t rename-session -t '=tasks' '!tasks' 2>/dev/null

  # What a switcher does when it looks up the name it last saw, misses, and
  # creates one: an empty session under the stale name.
  tmux_t new-session -d -s tasks -n '' 2>/dev/null

  WANT_TMUX=1 iw --fold-sessions >/dev/null 2>&1

  assert_eq "one session is left under that name" "1" \
    "$(tmux_t list-sessions -F '#{session_name}' 2>/dev/null | sed 's/^[*!]//' | grep -c '^tasks$' | tr -d ' ')"
  assert_contains "with the real task still in it" "feat-one" "$(windows_of_session tasks)"
}

test_fold_sessions_refreshes_published_state() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  WANT_TMUX=1 iw --detach feat/one -r backend >/dev/null 2>&1

  # A window marked without a hook behind it -- folded in, moved, restored --
  # leaves the session advertising what was true before. That option is the only
  # place the state is published now, so a stale value is the status line lying.
  tmux_t rename-window -t '=tasks:feat-one' '!feat-one' 2>/dev/null

  WANT_TMUX=1 iw --fold-sessions >/dev/null 2>&1

  local pane
  pane="$(tmux_t list-panes -t '=tasks' -F '#{pane_id}' 2>/dev/null | head -1)"
  assert_eq "the session advertises what its windows say" "!" \
    "$(tmux_t display-message -p -t "$pane" '#{@iwork_state}')"

  # Sessions iwork does not own are none of its business.
  tmux_t new-session -d -s mine -n w 2>/dev/null
  WANT_TMUX=1 iw --fold-sessions >/dev/null 2>&1
  assert_eq "and a session iwork does not own is left alone" "mine" \
    "$(tmux_t list-sessions -F '#{session_name}' 2>/dev/null | grep '^mine$')"
}

test_tmux_config_is_printable_and_points_at_this_iwork() {
  local out
  out="$(iw --tmux-config 2>&1)"
  assert_contains "it sets the session-created guard" "set-hook -g session-created" "$out"
  assert_contains "calling this iwork" "--fold-sessions" "$out"
  assert_contains "and shows how to read the state" "@iwork_state" "$out"
}

# --- add-repo on a task whose repos drifted apart -----------------------------

# iwork's model is one branch across a task, but nothing enforces it: an agent
# can commit a worktree onto its own branch, and then there is no single branch
# for add-repo to follow.
drift_a_worktree() {
  local task="$1" repo="$2" branch="$3"
  git -C "$SB_TASKS/$task/$repo" checkout -q -b "$branch"
}

test_add_repo_lists_every_branch_when_they_disagree() {
  mk_repo backend
  mk_repo frontend
  mk_repo shared
  iw feat/one -r backend frontend >/dev/null 2>&1
  drift_a_worktree feat-one frontend feat/went-its-own-way

  local out
  out="$(iw add-repo feat-one -r shared 2>&1)"

  # Naming just the first disagreement left you without the list to choose from.
  assert_contains "the first branch is named" "feat/one" "$out"
  assert_contains "and so is the one that drifted" "feat/went-its-own-way" "$out"
  assert_contains "with the repo each is on" "frontend" "$out"
  assert_contains "and a way out" "-b <branch>" "$out"
  assert_no_file "nothing was added" "$SB_TASKS/feat-one/shared/.git"
}

test_add_repo_takes_the_branch_when_told() {
  mk_repo backend
  mk_repo frontend
  mk_repo shared
  iw feat/one -r backend frontend >/dev/null 2>&1
  drift_a_worktree feat-one frontend feat/went-its-own-way

  assert_ok "-b gets past the ambiguity" \
    iw add-repo feat-one -b feat/one -r shared
  assert_dir "and the worktree is there" "$SB_TASKS/feat-one/shared"
  assert_eq "on the branch that was named" "feat/one" \
    "$(git -C "$SB_TASKS/feat-one/shared" branch --show-current)"
}

test_add_repo_b_can_name_a_new_branch() {
  mk_repo backend
  mk_repo shared
  iw feat/one -r backend >/dev/null 2>&1

  # Not only for disambiguating: -b is also how a new repo joins on a branch of
  # its own, which is the state that made the task mixed in the first place.
  assert_ok "-b accepts a branch nothing is on yet" \
    iw add-repo feat-one -b feat/brand-new -r shared
  assert_eq "and the worktree is on it" "feat/brand-new" \
    "$(git -C "$SB_TASKS/feat-one/shared" branch --show-current)"
}

test_branch_flag_is_refused_when_creating_a_task() {
  mk_repo backend

  # The branch is the first argument there, so -b would be a second answer to
  # the same question.
  assert_fails "-b is refused on task creation" \
    iw feat/one -b feat/other -r backend
  assert_contains "and says where it belongs" "applies only to add-repo" \
    "$(iw feat/one -b feat/other -r backend 2>&1)"
}

# --- skills from the worktrees -----------------------------------------------

# Claude Code loads project skills from the directory the session is rooted in,
# and an iwork task is rooted above its worktrees -- so a skill defined in one
# of them was out of scope for the agent iwork starts, and every "invoke the
# <x>-skill" line in that repo's AGENTS.md silently could not be followed.

add_skill() {
  local repo="$1" name="$2"
  mkdir -p "$SB_REPOS/$repo/.claude/skills/$name"
  cat > "$SB_REPOS/$repo/.claude/skills/$name/SKILL.md" <<SKILL
---
name: $name
description: Test skill $name from $repo.
---
Body.
SKILL
  git -C "$SB_REPOS/$repo" add -A >/dev/null 2>&1
  git -C "$SB_REPOS/$repo" commit -qm "add $name" >/dev/null 2>&1
  # Worktrees branch from origin/main, so a commit that stays local is a commit
  # the task never sees.
  git -C "$SB_REPOS/$repo" push -q origin main >/dev/null 2>&1
}

test_skills_from_every_worktree_reach_the_task_root() {
  mk_repo backend
  mk_repo frontend
  add_skill backend db-migrations
  add_skill frontend translator-skill

  iw feat/one -r backend frontend >/dev/null 2>&1

  local skills="$SB_TASKS/feat-one/.claude/skills"
  assert_link "the backend skill is reachable" "$skills/db-migrations"
  assert_link "and so is the frontend one" "$skills/translator-skill"
  # Following the link has to land on a real skill, not just exist.
  assert_file "the link resolves to the skill itself" "$skills/translator-skill/SKILL.md"
}

test_a_skill_two_repos_both_define_is_qualified() {
  mk_repo backend
  mk_repo frontend
  add_skill backend code-review-skill
  add_skill frontend code-review-skill
  add_skill frontend only-frontend-skill

  iw feat/one -r backend frontend >/dev/null 2>&1

  local skills="$SB_TASKS/feat-one/.claude/skills"
  # Linking one of them under the bare name would hand the agent the other
  # repo's review rules without saying so — worse than the unknown-skill error
  # it replaces, because it looks like it worked.
  assert_no_file "no bare name is invented for an ambiguous skill" "$skills/code-review-skill"
  assert_link "the backend one is named for its repo" "$skills/backend-code-review-skill"
  assert_link "and so is the frontend one" "$skills/frontend-code-review-skill"
  assert_link "while an unambiguous skill keeps its plain name" "$skills/only-frontend-skill"

  assert_contains "and the clash is reported" "defined by more than one repo" \
    "$(iw --no-tmux claude feat-one 2>&1)"
}

test_skill_links_follow_the_repos_as_they_change() {
  mk_repo backend
  add_skill backend db-migrations
  iw feat/one -r backend >/dev/null 2>&1

  local skills="$SB_TASKS/feat-one/.claude/skills"
  assert_link "linked at creation" "$skills/db-migrations"

  # A repo gains and loses skills after the task was made; the task should not
  # keep advertising what is no longer there.
  rm -rf "$SB_TASKS/feat-one/backend/.claude/skills/db-migrations"
  mkdir -p "$SB_TASKS/feat-one/backend/.claude/skills/brand-new"
  printf -- '---\nname: brand-new\ndescription: New.\n---\nBody.\n' \
    > "$SB_TASKS/feat-one/backend/.claude/skills/brand-new/SKILL.md"

  iw --no-tmux claude feat-one >/dev/null 2>&1

  assert_no_file "the dropped skill's link is gone" "$skills/db-migrations"
  assert_link "and the new one is linked" "$skills/brand-new"
}

test_skill_linking_leaves_hand_made_entries_alone() {
  mk_repo backend
  add_skill backend db-migrations
  iw feat/one -r backend >/dev/null 2>&1

  # A real directory in there is somebody's own work, not ours to clear out.
  local skills="$SB_TASKS/feat-one/.claude/skills"
  mkdir -p "$skills/mine"
  printf -- '---\nname: mine\ndescription: Mine.\n---\nBody.\n' > "$skills/mine/SKILL.md"

  iw --no-tmux claude feat-one >/dev/null 2>&1

  assert_file "a hand-made skill survives a refresh" "$skills/mine/SKILL.md"
  assert_link "and the linked ones are still there" "$skills/db-migrations"
}

test_a_task_with_no_skills_gets_no_empty_claude_dir() {
  mk_repo backend
  iw feat/one -r backend >/dev/null 2>&1

  # An empty .claude/ in every task would be noise, and 'rm' would have to
  # explain it.
  assert_no_file "no skills, no directory" "$SB_TASKS/feat-one/.claude"
}

test_skills_command_heals_every_task_at_once() {
  mk_repo backend
  mk_repo frontend
  add_skill backend db-migrations
  add_skill frontend translator-skill

  iw feat/one -r backend >/dev/null 2>&1
  iw feat/two -r backend frontend >/dev/null 2>&1

  # The state a tree made before any of this existed is in: worktrees with
  # skills, and no links anywhere.
  rm -rf "$SB_TASKS/feat-one/.claude" "$SB_TASKS/feat-two/.claude"

  local out
  out="$(iw skills 2>&1)"
  assert_contains "it reports the first task" "feat-one" "$out"
  assert_contains "and the second" "feat-two" "$out"
  assert_link "the first is relinked" "$SB_TASKS/feat-one/.claude/skills/db-migrations"
  assert_link "and so is the second" "$SB_TASKS/feat-two/.claude/skills/translator-skill"
}

test_skills_command_takes_one_task() {
  mk_repo backend
  add_skill backend db-migrations
  iw feat/one -r backend >/dev/null 2>&1
  iw feat/two -r backend >/dev/null 2>&1
  rm -rf "$SB_TASKS/feat-one/.claude" "$SB_TASKS/feat-two/.claude"

  iw skills feat-one >/dev/null 2>&1

  assert_link "the named task is relinked" "$SB_TASKS/feat-one/.claude/skills/db-migrations"
  assert_no_file "and the other is left alone" "$SB_TASKS/feat-two/.claude"
}

test_skills_dry_run_changes_nothing() {
  mk_repo backend
  add_skill backend db-migrations
  iw feat/one -r backend >/dev/null 2>&1
  rm -rf "$SB_TASKS/feat-one/.claude"

  local out
  out="$(iw skills -n 2>&1)"
  assert_contains "it says it is a dry run" "Dry run" "$out"
  assert_contains "and what it would link" "1 skill(s)" "$out"
  assert_no_file "while nothing is written" "$SB_TASKS/feat-one/.claude"
}

test_skills_command_names_the_ambiguous_ones() {
  mk_repo backend
  mk_repo frontend
  add_skill backend code-review-skill
  add_skill frontend code-review-skill
  iw feat/one -r backend frontend >/dev/null 2>&1

  # Which name is ambiguous is the part the operator has to act on.
  assert_contains "the clash is named, not just counted" "'code-review-skill' comes from more than one repo" \
    "$(iw skills 2>&1)"
}

test_skills_command_refuses_an_unknown_task() {
  mk_repo backend
  iw feat/one -r backend >/dev/null 2>&1

  assert_fails "an unknown task is refused" iw skills feat-nope
  assert_contains "and says so" "no such task" "$(iw skills feat-nope 2>&1)"
  assert_fails "as is a second task name" iw skills feat-one feat-two
}

# --- cull --------------------------------------------------------------------

# A master cannot be protected by a prompt it answers itself, so cull is trusted
# for what it refuses: a task goes only when git can give all of it back.

commit_in_task() {
  local task="$1" repo="$2" push="$3"
  printf 'work\n' > "$SB_TASKS/$task/$repo/work.txt"
  git -C "$SB_TASKS/$task/$repo" add -A >/dev/null 2>&1
  git -C "$SB_TASKS/$task/$repo" commit -qm "work" >/dev/null 2>&1
  [[ -z "$push" ]] || git -C "$SB_TASKS/$task/$repo" push -q -u origin HEAD >/dev/null 2>&1
}

test_archive_removes_what_git_gives_back_and_closes_the_task_as_archived() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  commit_in_task feat-one backend push

  local out
  out="$(iw archive feat-one 2>&1)"
  assert_no_file "the folder is gone" "$SB_TASKS/feat-one"
  assert_ok "the branch stays" git -C "$SB_REPOS/backend" rev-parse --verify feat/one
  local js
  js="$(sbcurl -s -H 'Accept: application/json' "$SB_SERVER_URL/api/tasks/feat-one")"
  assert_contains "the task is archived in iwork" '"close_reason": "archived"' "$js"
}

test_archive_keeps_uncommitted_work_on_disk_and_out_of_every_list() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  commit_in_task feat-one backend push
  printf 'half done\n' > "$SB_TASKS/feat-one/backend/scratch.txt"

  local out
  out="$(iw archive feat-one 2>&1)"
  assert_contains "it says what it keeps" "uncommitted changes in backend" "$out"
  assert_dir "the folder stays" "$SB_TASKS/feat-one"
  assert_contains "archived in iwork, saying what was kept" '"close_note": "kept on disk: uncommitted changes in backend' "$(sbcurl -s -H 'Accept: application/json' "$SB_SERVER_URL/api/tasks/feat-one")"

  out="$(iw restore feat-one 2>&1)"
  assert_contains "restore brings it back" "Restored 'feat-one'" "$out"
  assert_contains "and it is active again" "active" "$(sbcurl -s "$SB_SERVER_URL/api/tasks/feat-one")"
}

test_archive_takes_a_project_with_its_tasks_and_restore_brings_it_back() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  commit_in_task feat-one backend push

  local out
  out="$(iw archive -p myproj 2>&1)"
  assert_contains "it archives the project" "Archived project 'myproj'" "$out"
  assert_no_file "its tasks go" "$SB_TASKS/feat-one"
  assert_no_grep_str "it leaves the project list" "myproj" "$(iw project list 2>&1)"

  out="$(iw restore -p myproj 2>&1)"
  assert_contains "restore brings the project back" "Restored project 'myproj'" "$out"
  assert_contains "into the list" "myproj" "$(iw project list 2>&1)"
}

test_archive_takes_a_task_whose_folder_is_gone() {
  local out=""

  mk_repo backend
  iw feat/one -r backend >/dev/null 2>&1
  rm -rf "$SB_TASKS/feat-one"
  assert_contains "the dry run says so" "its folder is gone already" "$(iw archive -n feat-one 2>&1)"
  assert_contains "and changes nothing" '"status": "active"' "$(sbcurl -s -H 'Accept: application/json' "$SB_SERVER_URL/api/tasks/feat-one")"
  out="$(iw archive feat-one 2>&1)"
  assert_contains "it is archived" "archived in iwork" "$out"
  assert_contains "in the server too" '"close_reason": "archived"' "$(sbcurl -s -H 'Accept: application/json' "$SB_SERVER_URL/api/tasks/feat-one")"
  assert_contains "a name iwork does not know is still refused" "no such task folder: feat-none" "$(iw archive feat-none 2>&1)"
}

test_archive_dry_run_changes_nothing() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  commit_in_task feat-one backend push
  assert_contains "it says what it would do" "would stop its agents and remove it" "$(iw archive -n feat-one 2>&1)"
  assert_dir "and does nothing" "$SB_TASKS/feat-one"
}

test_cull_removes_a_task_git_can_give_back() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  commit_in_task feat-one backend push

  local out
  out="$(iw cull --all -p myproj 2>&1)"
  assert_contains "it says what it culled" "Culled 1" "$out"
  assert_no_file "the task is gone" "$SB_TASKS/feat-one"
  # The branch is what makes it re-creatable, so it must survive.
  assert_ok "and the branch is still there" \
    git -C "$SB_REPOS/backend" rev-parse --verify feat/one
}

test_cull_keeps_a_task_with_uncommitted_work() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  commit_in_task feat-one backend push
  printf 'half done\n' > "$SB_TASKS/feat-one/backend/scratch.txt"

  local out
  out="$(iw cull --all -p myproj 2>&1)"
  assert_contains "the reason is named" "uncommitted changes in backend" "$out"
  assert_dir "and the task stays" "$SB_TASKS/feat-one"
}

test_cull_takes_commits_that_never_reached_a_remote() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  commit_in_task feat-one backend ""

  # Unpushed is not unsafe. rm keeps branches, so the commits are still in the
  # repo once the worktree is gone. Blocking on this sounded careful and was
  # merely wrong -- it kept most of a real project's tasks for a risk that does
  # not exist.
  iw cull -p myproj feat-one >/dev/null 2>&1
  assert_no_file "the task is culled" "$SB_TASKS/feat-one"
  assert_ok "and the branch still has the commit" \
    git -C "$SB_REPOS/backend" rev-parse --verify feat/one
  assert_contains "which is where the work went" "work" \
    "$(git -C "$SB_REPOS/backend" show --name-only --format= feat/one 2>&1)"
}

test_cull_keeps_commits_on_no_branch() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  git -C "$SB_TASKS/feat-one/backend" checkout -q --detach
  commit_in_task feat-one backend ""

  local out
  out="$(iw cull --all -p myproj 2>&1)"
  assert_contains "the reason is named" "commits on no branch in backend" "$out"
  assert_dir "and the task stays" "$SB_TASKS/feat-one"
}

test_rm_counts_commits_on_no_branch_as_unsaved() {
  mk_repo backend
  iw feat/one -r backend >/dev/null 2>&1
  git -C "$SB_TASKS/feat-one/backend" checkout -q --detach
  commit_in_task feat-one backend ""

  assert_contains "rm names them" "commits on no branch" "$(ASSUME_YES= iw rm feat-one </dev/null 2>&1)"
  assert_dir "and keeps the task without -f" "$SB_TASKS/feat-one"
}

test_cull_goes_on_past_a_task_it_cannot_remove() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw feat/two -r backend -p myproj >/dev/null 2>&1
  commit_in_task feat-one backend push
  commit_in_task feat-two backend push
  # A locked worktree is one git will not remove even with --force.
  git -C "$SB_REPOS/backend" worktree lock "$SB_TASKS/feat-one/backend"

  local out
  out="$(iw cull --all -p myproj 2>&1)" || true
  assert_contains "the count is still printed" "Culled 1, kept 1" "$out"
  assert_dir "the one it could not remove stays" "$SB_TASKS/feat-one"
  assert_no_file "and the other is gone" "$SB_TASKS/feat-two"
}

test_cull_keeps_a_task_with_files_that_were_never_committed() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  commit_in_task feat-one backend push
  # Written at the task root rather than inside a repo, so git never saw it.
  printf 'handoff\n' > "$SB_TASKS/feat-one/HANDOFF.md"

  local out
  out="$(iw cull --all -p myproj 2>&1)"
  assert_contains "the file is named" "HANDOFF.md was never committed" "$out"
  assert_dir "and the task stays" "$SB_TASKS/feat-one"
  assert_file "with the file intact" "$SB_TASKS/feat-one/HANDOFF.md"
}

test_cull_only_touches_its_own_project() {
  mk_repo backend
  iw feat/mine -r backend -p myproj >/dev/null 2>&1
  iw feat/theirs -r backend -p otherproj >/dev/null 2>&1
  commit_in_task feat-mine backend push
  commit_in_task feat-theirs backend push

  iw cull --all -p myproj >/dev/null 2>&1
  assert_no_file "its own task is culled" "$SB_TASKS/feat-mine"
  assert_dir "another project's task is untouched" "$SB_TASKS/feat-theirs"

  # And naming it explicitly is refused rather than quietly obeyed.
  assert_fails "a task from another project is refused" \
    iw cull -p myproj feat-theirs
  assert_contains "and says why" "not in project" \
    "$(iw cull -p myproj feat-theirs 2>&1)"
}

test_cull_needs_the_tasks_named_or_all() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  commit_in_task feat-one backend push

  # A master's tasks are mostly tasks it is still using, so taking the lot has
  # to be asked for rather than being what a bare command does.
  assert_fails "a bare cull is refused" iw cull -p myproj
  assert_contains "and says how to mean it" "pass --all" "$(iw cull -p myproj 2>&1)"
  assert_dir "nothing was culled" "$SB_TASKS/feat-one"

  iw cull -p myproj feat-one >/dev/null 2>&1
  assert_no_file "naming it works" "$SB_TASKS/feat-one"
}

test_cull_keeps_a_task_whose_agent_is_working() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  WANT_TMUX=1 iw --detach feat/one -r backend -p myproj >/dev/null 2>&1
  commit_in_task feat-one backend push

  # Culling takes the window and whatever is running in it, and a clean worktree
  # says nothing about what an agent is part way through doing to it.
  tmux_t rename-window -t '=projects-myproj:feat-one' '*feat-one' 2>/dev/null ||
    tmux_t rename-window -t '=tasks:feat-one' '*feat-one' 2>/dev/null

  local out
  out="$(WANT_TMUX=1 iw cull -p myproj feat-one 2>&1)"
  assert_contains "the reason is named" "working in it right now" "$out"
  assert_dir "and the task stays" "$SB_TASKS/feat-one"
}

test_cull_dry_run_changes_nothing() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  commit_in_task feat-one backend push

  local out
  out="$(iw cull -n -p myproj 2>&1)"
  assert_contains "it says it is a dry run" "Dry run" "$out"
  assert_contains "and what it would cull" "would be culled" "$out"
  assert_dir "while the task is still there" "$SB_TASKS/feat-one"
}

test_cull_works_from_the_project_directory() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  commit_in_task feat-one backend push

  # Where a master sits, and where 'rm' refuses to run.
  iw_in "$SB_PROJECTS/myproj" cull feat-one >/dev/null 2>&1
  assert_no_file "the task is culled without naming the project" "$SB_TASKS/feat-one"
}

test_rm_still_refuses_from_the_project_directory() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  # cull is the narrow opening; rm itself stays shut.
  assert_fails "rm is still refused there" \
    iw_in "$SB_PROJECTS/myproj" rm -f feat-one
  assert_contains "and points at cull" "iwork cull" \
    "$(iw_in "$SB_PROJECTS/myproj" rm -f feat-one 2>&1)"
}

# --- which CLI a task runs ---------------------------------------------------

# iwork ran claude and only claude. 'iwork codex <task>' could open a task that
# already existed, but nothing could create one, so a codex task was a thing you
# could not get to.

test_a_task_starts_the_configured_agent() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend

  # The stubs exit at once, so what was asked for is read off the pane's
  # scrollback rather than off a live process.
  printf '#!/bin/sh\necho "CODEX RAN: $*"\n' > "$SB/bin/codex"
  chmod +x "$SB/bin/codex"

  WANT_AGENT=codex WANT_TMUX=1 iw --detach feat/one -r backend >/dev/null 2>&1

  assert_contains "the task came up on codex" "CODEX RAN" \
    "$(pane_text_eventually '=tasks:feat-one' 'CODEX RAN')"
}

test_the_agent_flag_beats_the_config() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  printf '#!/bin/sh\necho "CODEX RAN: $*"\n' > "$SB/bin/codex"
  chmod +x "$SB/bin/codex"

  WANT_TMUX=1 iw --agent codex --detach feat/one -r backend >/dev/null 2>&1

  assert_contains "the flag picked the agent" "CODEX RAN" \
    "$(pane_text_eventually '=tasks:feat-one' 'CODEX RAN')"
}

test_an_unknown_agent_is_refused() {
  mk_repo backend
  assert_fails "an agent iwork does not know is refused" \
    iw --agent emacs feat/one -r backend
  assert_contains "and says what it knows" "knows claude and codex" \
    "$(iw --agent emacs feat/one -r backend 2>&1)"
  assert_no_file "and nothing was created" "$SB_TASKS/feat-one"
}

test_per_agent_params_are_passed_on() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  printf '#!/bin/sh\necho "CODEX RAN: $*"\n' > "$SB/bin/codex"
  chmod +x "$SB/bin/codex"

  WANT_AGENT=codex WANT_AGENT_ARGS_CODEX="--full-auto" WANT_TMUX=1 \
    iw --detach feat/one -r backend >/dev/null 2>&1

  assert_contains "the configured params went with it" "CODEX RAN: --full-auto" \
    "$(pane_text_eventually '=tasks:feat-one' 'CODEX RAN')"
}

test_model_and_effort_flags_reach_the_agent() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  recording_claude

  WANT_TMUX=1 iw --detach --model claude-opus-5-5 --effort high -m go feat/one -r backend >/dev/null 2>&1
  wait_for_claude_argv 'effort high' || true
  assert_eq "the run's own model and effort, then the prompt" "--model claude-opus-5-5 --effort high -- go" \
    "$(cat "$SB/claude-argv" 2>/dev/null)"

  # What the config says about them is replaced for this run, and the rest of
  # it is kept; without the flags the config is all there is.
  : > "$SB/claude-argv"
  WANT_AGENT_ARGS_CLAUDE="--model sonnet --effort=low --verbose" WANT_TMUX=1 \
    iw --detach --model claude-opus-5-5 --effort high -m go feat/two -r backend >/dev/null 2>&1
  wait_for_claude_argv 'effort high' || true
  assert_eq "the config's model and effort are dropped" "--verbose --model claude-opus-5-5 --effort high -- go" \
    "$(cat "$SB/claude-argv" 2>/dev/null)"

  : > "$SB/claude-argv"
  WANT_AGENT_ARGS_CLAUDE="--model sonnet --effort=low --verbose" WANT_TMUX=1 \
    iw --detach -m go feat/three -r backend >/dev/null 2>&1
  wait_for_claude_argv 'verbose' || true
  assert_eq "and are what runs without them" "--model sonnet --effort=low --verbose -- go" \
    "$(cat "$SB/claude-argv" 2>/dev/null)"

  : > "$SB/claude-argv"
  WANT_AGENT_ARGS_CLAUDE="--verbose" WANT_TMUX=1 iw --detach --effort max -m go feat/four -r backend >/dev/null 2>&1
  wait_for_claude_argv 'effort max' || true
  assert_eq "one of the two alone" "--verbose --effort max -- go" "$(cat "$SB/claude-argv" 2>/dev/null)"
}

test_model_and_effort_reach_codex_in_its_own_shape() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  printf '#!/bin/sh\nprintf "%%s\\n" "$*" > "%s/codex-argv"\n' "$SB" > "$SB/bin/codex"
  chmod +x "$SB/bin/codex"

  WANT_AGENT_ARGS_CODEX="-m old-model --full-auto" WANT_TMUX=1 \
    iw --detach --agent codex --model gpt-5-codex --effort max feat/one -r backend >/dev/null 2>&1
  local waited=0
  while (( waited < 50 )) && [[ ! -s "$SB/codex-argv" ]]; do command sleep 0.1; waited=$((waited + 1)); done
  assert_contains "codex takes the model as a flag and the effort as config, max as xhigh" \
    "--full-auto --model gpt-5-codex -c model_reasoning_effort=xhigh -c sandbox_workspace_write.network_access=true" "$(cat "$SB/codex-argv" 2>/dev/null)"
}

wait_for_codex_argv() {
  local waited=0
  while (( waited < 50 )) && [[ ! -s "$SB/codex-argv" ]]; do command sleep 0.1; waited=$((waited + 1)); done
}

test_codex_starts_in_a_sandbox_a_task_can_work_in() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  printf '#!/bin/sh\nprintf "%%s\\n" "$*" > "%s/codex-argv"\n' "$SB" > "$SB/bin/codex"
  chmod +x "$SB/bin/codex"

  WANT_TMUX=1 iw --detach --agent codex feat/one -r backend >/dev/null 2>&1
  wait_for_codex_argv
  local argv
  argv="$(cat "$SB/codex-argv" 2>/dev/null)"
  assert_contains "workspace-write, as a task needs it" "--sandbox workspace-write -c sandbox_workspace_write.network_access=true" "$argv"
  assert_contains "the repositories are writable: a worktree commits into its main checkout" "sandbox_workspace_write.writable_roots=[\"$SB_REPOS\",\"$SB_TASKS\"" "$argv"
  assert_contains "and the temporary folder, where every iwork command writes its request" '"/tmp"' "$argv"
  assert_contains "it never stops to ask; the sandbox decides" 'approval_policy="never"' "$argv"

  : > "$SB/codex-argv"
  WANT_CODEX_SANDBOX=full WANT_TMUX=1 iw --detach --agent codex feat/two -r backend >/dev/null 2>&1
  wait_for_codex_argv
  argv="$(cat "$SB/codex-argv" 2>/dev/null)"
  assert_contains "full runs it as claude runs" "--sandbox danger-full-access" "$argv"
  assert_no_grep_str "with nothing else to open" "network_access" "$argv"

  : > "$SB/codex-argv"
  WANT_CODEX_SANDBOX=codex WANT_AGENT_ARGS_CODEX="--full-auto" WANT_TMUX=1 iw --detach --agent codex feat/three -r backend >/dev/null 2>&1
  wait_for_codex_argv
  assert_eq "codex leaves Codex's own config alone" "--full-auto" "$(cat "$SB/codex-argv" 2>/dev/null)"
}

test_inside_codex_sandbox_the_cli_says_why_it_cannot_reach_the_server() {
  local out
  out="$(WANT_SERVER_URL=http://127.0.0.1:9 WANT_IN_CODEX_SANDBOX=1 WANT_AUTOSTART=on iw todos -p anything 2>&1)"
  assert_contains "it names the sandbox" "Codex's sandbox, which has no network" "$out"
  assert_no_grep_str "and starts no server from inside it" "starting this machine's server" "$out"
}

test_a_model_or_effort_it_cannot_take_is_refused() {
  mk_repo backend
  assert_contains "an effort it does not know" "unknown effort 'extreme'" "$(iw --effort extreme feat/one -r backend 2>&1)"
  assert_contains "a model that could be a flag" "not a model name" "$(iw --model --full-auto feat/one -r backend 2>&1)"
  assert_contains "a model with nothing after it" "--model needs a model" "$(iw --model 2>&1)"
  assert_no_file "and nothing was created" "$SB_TASKS/feat-one"
}

test_a_first_prompt_is_shaped_for_the_agent() {
  # The prompt's shape is what is tested here, not the sandbox codex starts in.
  local WANT_CODEX_SANDBOX=codex
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  printf '#!/bin/sh\necho "CODEX RAN: $*"\n' > "$SB/bin/codex"
  chmod +x "$SB/bin/codex"

  # claude reads a first prompt after a '--'; codex takes it as its argument.
  # Handing codex claude's shape would have it look for a file called '--'.
  WANT_AGENT=codex WANT_TMUX=1 \
    iw -m "look at the thing" --detach feat/one -r backend >/dev/null 2>&1

  local out
  out="$(pane_text_eventually '=tasks:feat-one' 'CODEX RAN')"
  assert_contains "the prompt reached codex" "look at the thing" "$out"
  case "$out" in
    *"CODEX RAN: --"*) bad "codex was handed claude's '--' shape" ;;
    *) ok ;;
  esac
}

test_a_long_first_prompt_reaches_the_agent_whole() {
  # The prompt's shape is what is tested here, not the sandbox codex starts in.
  local WANT_CODEX_SANDBOX=codex
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  printf '#!/bin/sh\nprintf "%%s" "$*" > "%s/codex-args"\n' "$SB" > "$SB/bin/codex"
  chmod +x "$SB/bin/codex"

  # A shell still starting holds typed input in a 1024-byte line and drops the
  # rest, Enter included; a long command goes through a script instead.
  local long i
  long="$(printf 'the scraper died on its first request; %.0s' $(seq 1 40))ENDOFPROMPT"
  WANT_AGENT=codex WANT_TMUX=1 \
    iw -m "$long" --detach feat/long -r backend >/dev/null 2>&1

  for i in $(seq 1 50); do [[ -s "$SB/codex-args" ]] && break; sleep 0.1; done
  assert_eq "the whole prompt reached the agent" "$long" "$(cat "$SB/codex-args" 2>/dev/null)"
  assert_eq "and the script removed itself" "" "$(ls "${TMPDIR:-/tmp}"/iwork-start.* 2>/dev/null)"
}

test_a_task_can_be_named_the_way_its_branch_was() {
  mk_repo backend
  iw feat/one -r backend >/dev/null 2>&1

  # The folder is the branch with the slashes flattened, a mapping iwork
  # invented and then refused to read back: every command afterwards insisted on
  # 'feat-one' and rejected the name the task was created with.
  assert_ok "the branch spelling resolves" iw --resolve-worktree-folder feat/one
  assert_contains "to the folder it made" "/feat-one" \
    "$(iw --resolve-worktree-folder feat/one 2>&1)"
  assert_contains "and the flat spelling still works" "/feat-one" \
    "$(iw --resolve-worktree-folder feat-one 2>&1)"
}

test_a_name_with_a_slash_says_what_the_folder_would_be() {
  mk_repo backend
  iw feat/one -r backend >/dev/null 2>&1

  # Nothing by that name exists either way, but the message now says what the
  # folder for it would be called instead of only that a slash is wrong.
  assert_contains "it names the flattened spelling" "'review-vignirs-prs'" \
    "$(iw --no-tmux rm -f review/vignirs/prs 2>&1; iw --resolve-worktree-folder review/vignirs-prs 2>&1)"
}

# --- update ------------------------------------------------------------------

# The suite's default claude stub exits at once, which is the shape of a *dead*
# agent. These need a live one -- something the pane keeps running -- and a
# version that an update command can be seen to change.
# tmux reports a pane's foreground command by the executable's own name, so a
# shell script called 'claude' shows up as its interpreter and a symlink to
# /bin/sleep shows up as sleep. Neither can stand in for an agent, and a copy of
# a signed system binary is killed on exec by macOS -- so the long-running half
# of the stub is compiled.
fake_claude() {
  command -v cc >/dev/null 2>&1 || return 1

  mkdir -p "$SB/libexec"
  printf '#include <unistd.h>\nint main(void){for(;;)sleep(60);return 0;}\n' > "$SB/agent.c"
  cc -o "$SB/libexec/claude" "$SB/agent.c" 2>/dev/null || return 1

  printf '2.0.0 (Claude Code)\n' > "$SB/claude-version"
  cat > "$SB/bin/claude" <<STUB
#!/bin/sh
case "\$1" in
  --version) cat "$SB/claude-version"; exit 0 ;;
esac
exec "$SB/libexec/claude"
STUB
  chmod +x "$SB/bin/claude"
}

bump_version_command() {
  printf "printf '3.0.0 (Claude Code)\\\\n' > %s" "$SB/claude-version"
}

# send-keys returns before the agent has started, and update-agents works out
# which agent a pane runs from the process in front of it -- so a test that does
# not wait finds no agents at all.
# send-keys returns before the shell has run anything, so a pane read straight
# afterwards is empty. Poll for the text instead.
pane_text_eventually() {
  local target="$1" needle="$2" pane="" waited=0 out=""

  pane="$(tmux_t list-panes -t "$target" -F '#{pane_id}' 2>/dev/null | head -1)"
  [[ -n "$pane" ]] || return 1

  while (( waited < 60 )); do
    out="$(tmux_t capture-pane -p -t "$pane" 2>/dev/null)"
    case "$out" in
      *"$needle"*) printf '%s' "$out"; return 0 ;;
    esac
    command sleep 0.1
    waited=$((waited + 1))
  done

  printf '%s' "$out"
  return 1
}

wait_for_agent() {
  local pane=""
  pane="$(tmux_t list-panes -t "$1" -F '#{pane_id}' 2>/dev/null | head -1)"
  [[ -n "$pane" ]] || return 1
  wait_for_pane_command "$pane" claude
}

agent_pid_of() {
  local pane="" shell_pid=""
  pane="$(tmux_t list-panes -t "$1" -F '#{pane_id}' 2>/dev/null | head -1)"
  [[ -n "$pane" ]] || return 1
  shell_pid="$(tmux_t display-message -p -t "$pane" '#{pane_pid}' 2>/dev/null)"
  [[ -n "$shell_pid" ]] || return 1
  pgrep -P "$shell_pid" 2>/dev/null | head -1
}

test_update_detects_how_each_agent_was_installed() {
  # How a tool is upgraded is read off where its binary actually lives, so that
  # a dmg, an npm install and a brew cask are not all handed brew's command --
  # and so a tool that cannot be upgraded from the CLI says so instead of having
  # something wrong run against it.
  local fake="$SB/fakeinst"
  mkdir -p "$fake/bin"

  mk_at() {
    mkdir -p "$(dirname "$fake/$1")"
    printf '#!/bin/sh\nexit 0\n' > "$fake/$1"
    chmod +x "$fake/$1"
    ln -sf "$fake/$1" "$fake/bin/$2"
  }

  # Not named claude or codex: the sandbox stubs those on PATH ahead of this,
  # and the stub would be what got detected.
  mk_at 'opt/homebrew/Caskroom/caskish/0.1/bin/caskish'         caskish
  mk_at 'usr/lib/node_modules/@anthropic-ai/claude-code/cli.js' npmish
  mk_at 'Applications/Claude.app/Contents/MacOS/claude'         dmgish

  local out
  out="$(PATH="$fake/bin:$PATH" iw --detect-agent-update caskish 2>&1)"
  assert_eq "a brew cask names its cask" "brew upgrade --cask caskish" "$out"

  out="$(PATH="$fake/bin:$PATH" iw --detect-agent-update npmish 2>&1)"
  assert_eq "an npm install names its package" "npm install -g @anthropic-ai/claude-code@latest" "$out"

  PATH="$fake/bin:$PATH" assert_fails "an app bundle has no command to run" \
    iw --detect-agent-update dmgish
  assert_contains "and says why" "app bundle" \
    "$(PATH="$fake/bin:$PATH" iw --detect-agent-update dmgish 2>&1)"

  unset -f mk_at
}

test_update_dry_run_names_the_command_and_changes_nothing() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  fake_claude || { printf '    skip (no cc to build the agent stub)\n'; return 0; }
  WANT_TMUX=1 iw --detach feat/one -r backend >/dev/null 2>&1
  wait_for_agent '=tasks:feat-one' || { printf '    skip (agent never started)\n'; return 0; }

  local before out
  before="$(agent_pid_of '=tasks:feat-one')"
  out="$(WANT_TMUX=1 WANT_UPDATE_CLAUDE="$(bump_version_command)" iw update-agents -n 2>&1)"

  assert_contains "the version it is on is named" "2.0.0" "$out"
  assert_contains "and the command that would run" "claude-version" "$out"
  assert_contains "and the agent it would restart" "feat-one: would restart" "$out"
  assert_eq "while the agent is untouched" "$before" "$(agent_pid_of '=tasks:feat-one')"
  assert_grep "and the version is unchanged" "2.0.0" "$SB/claude-version"
}

test_update_restarts_agents_when_the_version_moves() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  fake_claude || { printf '    skip (no cc to build the agent stub)\n'; return 0; }
  WANT_TMUX=1 iw --detach feat/one -r backend >/dev/null 2>&1
  wait_for_agent '=tasks:feat-one' || { printf '    skip (agent never started)\n'; return 0; }

  local before
  before="$(agent_pid_of '=tasks:feat-one')"
  [[ -n "$before" ]] || { printf '    skip (no live agent in the pane)\n'; return 0; }

  WANT_TMUX=1 WANT_UPDATE_CLAUDE="$(bump_version_command)" iw update-agents -f >/dev/null 2>&1

  assert_grep "the update ran" "3.0.0" "$SB/claude-version"

  # The point of the restart: the process is a new one, so it is running the
  # binary the update just put there.
  local waited=0 after=""
  while (( waited < 60 )); do
    after="$(agent_pid_of '=tasks:feat-one')"
    [[ -n "$after" && "$after" != "$before" ]] && break
    command sleep 0.1
    waited=$((waited + 1))
  done
  if [[ -n "$after" && "$after" != "$before" ]]; then ok; else
    bad "the agent was not restarted (pid still '$before')"
  fi
}

test_update_stops_when_the_version_did_not_move() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  fake_claude || { printf '    skip (no cc to build the agent stub)\n'; return 0; }
  WANT_TMUX=1 iw --detach feat/one -r backend >/dev/null 2>&1
  wait_for_agent '=tasks:feat-one' || { printf '    skip (agent never started)\n'; return 0; }

  local before out
  before="$(agent_pid_of '=tasks:feat-one')"
  # An update that changes nothing should not churn every agent for nothing.
  out="$(WANT_TMUX=1 WANT_UPDATE_CLAUDE="true" iw update-agents -f 2>&1)"

  assert_contains "it says there is nothing to restart" "nothing needs restarting" "$out"
  assert_eq "and the agent is left running" "$before" "$(agent_pid_of '=tasks:feat-one')"
}

test_update_leaves_a_working_agent_alone_unless_asked() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  fake_claude || { printf '    skip (no cc to build the agent stub)\n'; return 0; }
  WANT_TMUX=1 iw --detach feat/one -r backend >/dev/null 2>&1
  wait_for_agent '=tasks:feat-one' || { printf '    skip (agent never started)\n'; return 0; }
  # '*' is what the status hooks put on a window whose agent is mid-answer.
  tmux_t rename-window -t '=tasks:feat-one' '*feat-one' 2>/dev/null

  local before out
  before="$(agent_pid_of '=tasks:*feat-one')"
  out="$(WANT_TMUX=1 WANT_UPDATE_CLAUDE="$(bump_version_command)" iw update-agents -f 2>&1)"

  assert_contains "a working agent is reported, not restarted" "working right now" "$out"
  assert_eq "and left running" "$before" "$(agent_pid_of '=tasks:*feat-one')"

  printf '2.0.0 (Claude Code)\n' > "$SB/claude-version"
  assert_contains "--busy includes it" "feat-one: restarted" \
    "$(WANT_TMUX=1 WANT_UPDATE_CLAUDE="$(bump_version_command)" iw update-agents -f --busy 2>&1)"
}

test_update_does_not_restart_anything_when_the_update_fails() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  fake_claude || { printf '    skip (no cc to build the agent stub)\n'; return 0; }
  WANT_TMUX=1 iw --detach feat/one -r backend >/dev/null 2>&1
  wait_for_agent '=tasks:feat-one' || { printf '    skip (agent never started)\n'; return 0; }

  local before
  before="$(agent_pid_of '=tasks:feat-one')"
  # Restarting every agent onto a binary that did not change is pure churn.
  WANT_TMUX=1 WANT_UPDATE_CLAUDE="false" assert_fails "a failed update stops the run" \
    iw update-agents -f
  assert_contains "and says so" "no agent was restarted" \
    "$(WANT_TMUX=1 WANT_UPDATE_CLAUDE="false" iw update-agents -f 2>&1)"
  assert_eq "the agent is untouched" "$before" "$(agent_pid_of '=tasks:feat-one')"
}

# --- repos session -------------------------------------------------------------

# Panes of a window in the repos session, as "<count> <path-of-first>".
repo_window_panes() {
  local window="$1"
  tmux_t list-panes -t "=repos:$window" -F '#{pane_current_path}' 2>/dev/null |
    awk 'NR==1{p=$0} END{print NR, p}'
}

test_repos_opens_one_window_per_repo() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  mk_repo frontend
  WANT_TMUX=1 iw repos -d >/dev/null 2>&1
  assert_eq "a window per repo, in order" "backend frontend " "$(windows_of_session repos)"

  local panes
  panes="$(repo_window_panes backend)"
  assert_eq "split into two shells" "2" "${panes%% *}"
  case "${panes#* }" in
    */repos/backend) ok ;;
    *) bad "panes start in the repo (got '${panes#* }')" ;;
  esac
  assert_eq "tagged with its repo" "frontend" \
    "$(tmux_t show-options -wqv -t '=repos:frontend' @iwork_repo)"
}

test_repos_is_idempotent_and_adds_new_clones() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  WANT_TMUX=1 iw repos -d >/dev/null 2>&1
  assert_contains "a second run has nothing to do" "Every repo has a window" \
    "$(WANT_TMUX=1 iw repos -d 2>&1)"
  mk_repo frontend
  WANT_TMUX=1 iw repos -d >/dev/null 2>&1
  assert_eq "the new clone is appended" "backend frontend " "$(windows_of_session repos)"
}

test_repos_keeps_hand_made_windows_and_never_duplicates() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  mk_repo frontend
  mk_repo shared
  WANT_TMUX=1 iw repos -d >/dev/null 2>&1
  # A window of your own, a renamed iwork window, an agent-marked one, and a
  # hand-made window that already carries a repo's name.
  tmux_t new-window -d -t '=repos' -n scratch
  tmux_t rename-window -t '=repos:backend' be
  tmux_t rename-window -t '=repos:frontend' '*frontend'
  tmux_t kill-window -t '=repos:shared'
  tmux_t new-window -d -t '=repos' -n shared
  WANT_TMUX=1 iw repos -d >/dev/null 2>&1
  assert_eq "nothing added, nothing removed" "*frontend be scratch shared " \
    "$(windows_of_session repos | tr ' ' '\n' | sort | tr '\n' ' ' | sed 's/^ //')"
}

test_repos_reports_a_repo_that_is_gone_but_keeps_its_window() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  mk_repo frontend
  WANT_TMUX=1 iw repos -d >/dev/null 2>&1
  rm -rf "$SB_REPOS/frontend"
  assert_contains "the gone repo is named" "frontend: no longer in" \
    "$(WANT_TMUX=1 iw repos -d 2>&1)"
  assert_eq "and its window stays" "backend frontend " "$(windows_of_session repos)"
}

test_repos_dry_run_changes_nothing() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  assert_contains "the plan is printed" "backend: would open" \
    "$(WANT_TMUX=1 iw repos -n 2>&1)"
  assert_eq "no session made" "" "$(windows_of_session repos)"
}

test_repos_synced_by_other_commands_once_it_exists() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  WANT_TMUX=1 iw list >/dev/null 2>&1
  assert_eq "other commands never create it" "" "$(windows_of_session repos)"
  WANT_TMUX=1 iw repos -d >/dev/null 2>&1
  mk_repo frontend
  WANT_TMUX=1 iw list >/dev/null 2>&1
  assert_eq "but keep it whole" "backend frontend " "$(windows_of_session repos)"
  mk_repo shared
  WANT_TMUX=1 iw --sync-repos >/dev/null 2>&1
  assert_eq "and so does the tmux hook" "backend frontend shared " "$(windows_of_session repos)"
}

test_repos_concurrent_syncs_do_not_duplicate() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  WANT_TMUX=1 iw repos -d >/dev/null 2>&1
  mk_repo frontend
  mk_repo shared
  # Two session switches in a row fire the hook twice, in the background.
  # Waited on by pid: a bare wait would also wait for the sandbox's iworkd.
  local i pids=()
  for i in 1 2 3 4; do
    WANT_TMUX=1 iw --sync-repos >/dev/null 2>&1 &
    pids+=("$!")
  done
  wait "${pids[@]}"
  assert_eq "each new repo opened once" "backend frontend shared " "$(windows_of_session repos)"
}

test_resurrect_builds_the_repos_session() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  mk_repo frontend
  local out
  out="$(WANT_TMUX=1 iw resurrect 2>&1)"
  assert_contains "resurrect says so" "Repos:" "$out"
  assert_eq "a window per repo" "backend frontend " "$(windows_of_session repos)"
}

test_repos_branch_name_still_makes_a_task() {
  mk_repo backend
  iw repos -r backend >/dev/null 2>&1
  assert_dir "'iwork repos -r' is a task on branch 'repos'" "$SB_TASKS/repos/backend"
}

test_repos_session_name_may_not_shadow_a_task_session() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  mk_repo backend
  echo 'IWORK_REPOS_TMUX_SESSION=tasks-repos' >> "$SB/config"
  assert_contains "refused, and says why" "IWORK_REPOS_TMUX_SESSION='tasks-repos' is not usable" \
    "$(WANT_TMUX=1 iw repos -d 2>&1)"
  # Nor would resurrect then sweep the repo windows as leftover task windows.
  assert_eq "no session made" "" "$(windows_of_session tasks-repos)"
}

test_spawned_panes_turn_off_the_oh_my_zsh_update_prompt() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  tmux_supports_session_env || { printf '    skip (tmux before 3.2 gets no -e)\n'; return 0; }
  mk_repo backend

  cat > "$SB/bin/claude" <<STUB
#!/bin/sh
printf 'auto=%s prompt=%s\n' "\$DISABLE_AUTO_UPDATE" "\$DISABLE_UPDATE_PROMPT" >> "$SB/claude-env"
exit 0
STUB
  chmod +x "$SB/bin/claude"

  # A plain sh that keeps the pane's environment, which is the thing under test,
  # but not the operator's PATH: their shell startup would put a real claude
  # ahead of the stub.
  cat > "$SB/bin/plainsh" <<SH
#!/bin/sh
exec env -u ENV PATH="$SB/bin:/usr/bin:/bin" /bin/sh
SH
  chmod +x "$SB/bin/plainsh"

  # Whatever the operator's own environment holds must not make this pass.
  tmux_t start-server \; set -s exit-empty off \; set -g default-shell "$SB/bin/plainsh" \; \
    set-environment -gu DISABLE_AUTO_UPDATE \; set-environment -gu DISABLE_UPDATE_PROMPT >/dev/null 2>&1

  # The first task makes the session, the second adds a window to it: both ways
  # a pane is created.
  WANT_TMUX=1 iw --detach feat/one -r backend >/dev/null 2>&1
  WANT_TMUX=1 iw --detach feat/two -r backend >/dev/null 2>&1

  local waited=0
  while (( waited < 80 )) && [[ "$({ wc -l < "$SB/claude-env"; } 2>/dev/null | tr -d ' ')" != 2 ]]; do
    command sleep 0.1
    waited=$((waited + 1))
  done
  assert_eq "both agent panes start with the update check off" \
    "auto=true prompt=true
auto=true prompt=true" "$(cat "$SB/claude-env" 2>/dev/null)"
  # The session keeps none of it, so the operator's own windows there still get
  # oh-my-zsh's updates, and feat-two had it from new-window -e, not from the
  # session feat-one made.
  assert_eq "the session environment is left clean" "" \
    "$(tmux_t show-environment -t '=tasks' 2>/dev/null | grep '^DISABLE_' || true)"
}

# 'tmux new-session -e' is tmux 3.2; before that iwork passes no environment.
tmux_supports_session_env() {
  local version=""

  version="$(tmux -V 2>/dev/null || true)"
  [[ "$version" =~ ^tmux\ ([0-9]+)\.([0-9]+) ]] || return 1
  (( BASH_REMATCH[1] > 3 || (BASH_REMATCH[1] == 3 && BASH_REMATCH[2] >= 2) ))
}

# The laude bug as it was seen: oh-my-zsh asks whether to update at shell start
# and takes one key as the answer, which is the first byte of what iwork typed.
test_spawned_panes_survive_the_oh_my_zsh_update_question() {
  command -v tmux >/dev/null 2>&1 || { printf '    skip (no tmux)\n'; return 0; }
  tmux_supports_session_env || { printf '    skip (tmux before 3.2 gets no -e)\n'; return 0; }
  mk_repo backend

  cat > "$SB/bin/claude" <<STUB
#!/bin/sh
printf '%s\n' "\$*" >> "$SB/claude-argv"
exit 0
STUB
  chmod +x "$SB/bin/claude"

  # Asks the way oh-my-zsh does, unless told not to, and reads one raw key.
  cat > "$SB/bin/omzsh" <<SH
#!/bin/sh
if [ "\$DISABLE_AUTO_UPDATE" != true ]; then
  sleep 0.3
  printf '[oh-my-zsh] Would you like to update? [Y/n] '
  old="\$(stty -g)"
  stty -icanon -echo min 1
  dd bs=1 count=1 >/dev/null 2>&1
  stty "\$old"
  echo
fi
exec env -u ENV PATH="$SB/bin:/usr/bin:/bin" /bin/sh
SH
  chmod +x "$SB/bin/omzsh"

  tmux_t start-server \; set -s exit-empty off \; set -g default-shell "$SB/bin/omzsh" \; \
    set-environment -gu DISABLE_AUTO_UPDATE \; set-environment -gu DISABLE_UPDATE_PROMPT >/dev/null 2>&1

  # A new session and a window added to it: both ways an agent pane is made.
  WANT_TMUX=1 iw --detach feat/one -r backend >/dev/null 2>&1
  WANT_TMUX=1 iw --detach feat/two -r backend >/dev/null 2>&1

  local waited=0
  while (( waited < 50 )) && [[ "$({ wc -l < "$SB/claude-argv"; } 2>/dev/null | tr -d ' ')" != 2 ]]; do
    command sleep 0.1
    waited=$((waited + 1))
  done
  assert_eq "both agents start, with no key eaten" "2" \
    "$({ wc -l < "$SB/claude-argv"; } 2>/dev/null | tr -d ' ')"
}

# Asking tmux its version must not take iwork down where there is no tmux.
test_big_without_tmux_still_succeeds() {
  if PATH="/usr/bin:/bin" command -v tmux >/dev/null 2>&1; then
    printf '    skip (tmux is in /usr/bin or /bin, so it cannot be hidden)\n'
    return 0
  fi
  mk_repo backend
  local rc=0
  PATH="$SB/bin:/usr/bin:/bin" iw --big feat/one -r backend >/dev/null 2>&1 || rc=$?
  assert_eq "iwork --big exits 0 without tmux" "0" "$rc"
  assert_dir "and the worktree is there" "$SB_TASKS/feat-one/backend"
}

# Every sandbox runs a real iworkd, built once per suite from this checkout;
# without Go the suite cannot run.
IWORKD_BIN=""
IWORKD_DIR=""
IWORKD_BUILT=""
SB_IWORKD_PID=""
SB_SERVER_URL=""

need_iworkd() {
  if [[ -z "$IWORKD_BUILT" ]]; then
    IWORKD_BUILT=1
    command -v go >/dev/null 2>&1 || return 1
    IWORKD_DIR="$(mktemp -d "$TMP_BASE/iwork-test-iworkd.XXXXXX")" || return 1
    if ( cd "$TESTS_DIR/../server" && go build -o "$IWORKD_DIR/iworkd" . ) >"$IWORKD_DIR/build.log" 2>&1; then
      IWORKD_BIN="$IWORKD_DIR/iworkd"
    else
      echo "    (iworkd did not build; see $IWORKD_DIR/build.log)"
    fi
  fi
  [[ -n "$IWORKD_BIN" ]]
}

# On a port the OS picks, with its database in the sandbox; its output goes to
# a file so it cannot hold the suite's stdout open.
start_iworkd() {
  local token="${1:-}"
  local waited=0

  shift || true
  need_iworkd || return 1
  rm -f "$SB/iworkd.addr"
  HOME="$SB_HOME" IWORK_SERVER_TOKEN="$token" "$IWORKD_BIN" serve --db "$SB/iwork.db" --addr 127.0.0.1:0 --addr-file "$SB/iworkd.addr" \
    --state-dir "$SB_HOME/.local/share/iwork" --repo-dir "$SB_REPOS" \
    --projects-dir "$SB_PROJECTS" --tasks-dir "$SB_TASKS" --claude-dir "$SB_HOME/.claude/projects" \
    --pr-sync off --gh "$SB/no-gh" --claude "$SB/bin/claude" "$@" \
    </dev/null >"$SB/iworkd.log" 2>&1 &
  SB_IWORKD_PID=$!
  while [[ ! -s "$SB/iworkd.addr" ]] && (( waited < 50 )); do
    command sleep 0.1
    waited=$((waited + 1))
  done
  [[ -s "$SB/iworkd.addr" ]] || return 1
  SB_SERVER_URL="http://$(head -1 "$SB/iworkd.addr")"
}

# The iwork under test, installed the way a checkout is: its own server/ beside
# it, with the binary 'iwork server build' put there. Built once per suite and
# copied (mtimes kept, so the binary stays newer than the sources) into each
# test that needs one. HOME is the sandbox's, so go keeps the real caches.
IW_GO_ENV=()
CO=""
CO_URL=""
CO_PORT=""

need_checkout() {
  local tpl="$IWORKD_DIR/checkout"

  [[ -f "$tpl/server/iworkd.build" ]] && return 0
  need_iworkd || return 1
  IW_GO_ENV=(GOCACHE="$(go env GOCACHE)" GOMODCACHE="$(go env GOMODCACHE)" GOPATH="$(go env GOPATH)")
  mkdir -p "$tpl/server" || return 1
  cp -p "$IWORK_SRC" "$tpl/iwork" || return 1
  tar -C "$TESTS_DIR/../server" --exclude testdata --exclude '*_test.go' --exclude 'iworkd*' -cf - . | tar -C "$tpl/server" -xf - || return 1
  WANT_IWORK="$tpl/iwork" iw server build >"$IWORKD_DIR/checkout-build.log" 2>&1 || { cat "$IWORKD_DIR/checkout-build.log"; return 1; }
}

# A checkout of its own, and a server of its own on a port of its own, started
# by that checkout's iwork.
mk_checkout() {
  CO_PORT="$(free_port)"
  [[ -n "$CO_PORT" ]] || { printf '    skip (no python3 to pick a port)\n'; return 1; }
  if [[ -n "$(command -v iworkd 2>/dev/null)" ]]; then
    printf '    skip (an iworkd on PATH takes precedence over the checkout'"'"'s)\n'
    return 1
  fi
  need_checkout || { printf '    skip (could not build a checkout)\n'; return 1; }
  CO="$SB/co"
  CO_URL="http://127.0.0.1:$CO_PORT"
  cp -Rp "$IWORKD_DIR/checkout" "$CO" || return 1
  co_iw server start >/dev/null 2>&1 || { bad "the checkout's server did not start"; return 1; }
}

co_iw() {
  WANT_IWORK="$CO/iwork" WANT_SERVER_BIN="" WANT_SERVER_URL="$CO_URL" WANT_AUTOSTART="${CO_AUTOSTART:-on}" iw "$@"
}

co_pid() { cat "$SB_HOME/.local/state/iwork/iworkd.pid" 2>/dev/null; }

co_touch_source() {
  command sleep 1
  printf '\n// changed by a test\n' >> "$CO/server/main.go"
}

# One a test had iwork start (autostart, 'server start'), whether or not the
# test got as far as stopping it.
stop_autostarted_iworkd() {
  local pidfile="$SB_HOME/.local/state/iwork/iworkd.pid"
  local pid=""

  pid="$(cat "$pidfile" 2>/dev/null || true)"
  [[ -n "$pid" ]] || return 0
  if [[ "$(ps -p "$pid" -o comm= 2>/dev/null)" == *iworkd* ]]; then
    kill "$pid" 2>/dev/null
  fi
  rm -f "$pidfile"
}

stop_iworkd() {
  if [[ -n "$SB_IWORKD_PID" ]]; then
    kill "$SB_IWORKD_PID" 2>/dev/null
    wait "$SB_IWORKD_PID" 2>/dev/null
  fi
  SB_IWORKD_PID=""
  SB_SERVER_URL=""
}



marker_value() { sed -n "s/^$2=//p" "$1" 2>/dev/null; }

test_a_task_is_a_row_with_an_id_its_folder_carries() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  local marker="$SB_TASKS/feat-one/.iwork/task" id out
  assert_file "the task folder carries a marker" "$marker"
  id="$(marker_value "$marker" IWORK_TASK_ID)"
  assert_ok "naming the task's id" test -n "$id"
  assert_eq "and its project" "myproj" "$(marker_value "$marker" IWORK_PROJECT)"
  assert_eq "whose id the server knows" "$(marker_value "$marker" IWORK_PROJECT_ID)" \
    "$(sbcurl -s "$SB_SERVER_URL/api/projects/myproj" | cut -f1)"

  out="$(sbcurl -s "$SB_SERVER_URL/api/tasks/feat-one")"
  assert_eq "the server has the task by name" "$id" "$(printf '%s' "$out" | cut -f2)"
  assert_eq "with this machine's folder for it" "$SB_TASKS/feat-one" "$(printf '%s' "$out" | cut -f8)"

  assert_grep "CLAUDE.md is the server's context" "<!-- iwork:context -->" "$SB_TASKS/feat-one/CLAUDE.md"
  assert_grep "naming the task's id" "$id" "$SB_TASKS/feat-one/CLAUDE.md"
  assert_grep "and pointing at iwork context" "iwork context" "$SB_TASKS/feat-one/AGENTS.md"
  assert_contains "task show works for any task" "Task: feat-one  (id $id)" "$(iw task show feat-one 2>&1)"
  assert_fails "a second live task of that name is refused" iw feat/one -r backend
}

test_context_brief_report_docs_and_search() {
  mk_repo backend
  printf 'Find out why Hvítibjörn lapsed.\n' > "$SB/brief.md"
  local out
  out="$(iw feat/one -r backend -p myproj --brief "$SB/brief.md" 2>&1)"
  assert_contains "the brief is stored" "Stored the brief" "$out"
  assert_contains "and the agent is told to read it" "-m was not delivered" "$out"

  iw_in "$SB_TASKS/feat-one" decided "trial starts at approval" >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" todo --fix "backfill lapsed trials" >/dev/null 2>&1
  out="$(iw_in "$SB_TASKS/feat-one/backend" context 2>&1)"
  assert_contains "context starts with the brief" "Find out why Hvítibjörn lapsed." "$out"
  assert_contains "and what this task decided" "decision: trial starts at approval" "$out"
  assert_contains "and the project around it" "Project: myproj" "$out"
  assert_eq "brief prints it" "Find out why Hvítibjörn lapsed." "$(iw_in "$SB_TASKS/feat-one" brief 2>&1)"

  printf 'The clock ran from submit.\n' > "$SB/report.md"
  iw_in "$SB_TASKS/feat-one" report -f "$SB/report.md" >/dev/null 2>&1
  assert_eq "report reads back by task name" "The clock ran from submit." "$(iw report feat-one 2>&1)"
  printf '# Plan\n' > "$SB/plan.md"
  iw_in "$SB_TASKS/feat-one" doc put notes/plan.md -f "$SB/plan.md" >/dev/null 2>&1
  out="$(iw_in "$SB_TASKS/feat-one" doc ls 2>&1)"
  assert_contains "doc ls lists the project's note" "notes/plan.md" "$out"
  assert_contains "and the task's own documents" "tasks/feat-one/report.md" "$out"
  assert_eq "doc cat reads it" "# Plan" "$(iw_in "$SB_TASKS/feat-one" doc cat notes/plan.md 2>&1)"
  assert_fails "LOG.md is a view, not a document" iw_in "$SB_TASKS/feat-one" doc put LOG.md -f "$SB/plan.md"
  assert_fails "content must be named, not read from a stray stdin" iw_in "$SB_TASKS/feat-one" doc put notes/x.md

  out="$(iw_in "$SB_TASKS/feat-one" doc ls --all 2>&1)"
  assert_contains "doc ls --all lists a project's note with its project" "myproj  notes/plan.md" "$out"
  assert_contains "and a task's report under its task" "myproj/feat-one  report.md" "$out"
  assert_contains "a write with no session is the operator's or imported" "(you-or-imported)" "$out"
  assert_eq "--all takes a text filter" "1" "$(iw_in "$SB_TASKS/feat-one" doc ls --all plan 2>&1 | grep -c 'notes/plan.md')"
  assert_contains "and a kind" "report.md" "$(iw_in "$SB_TASKS/feat-one" doc ls --all --kind report 2>&1)"
  assert_eq "nothing matching prints nothing" "" "$(iw_in "$SB_TASKS/feat-one" doc ls --all zzznothing 2>&1)"
  assert_eq "--agent keeps only what no operator wrote last" "" "$(iw_in "$SB_TASKS/feat-one" doc ls --all --agent 2>&1)"

  out="$(iw_in "$SB_TASKS/feat-one" search hvitibjorn 2>&1)"
  assert_contains "search ignores accents" "Hvítibjörn" "$out"
  out="$(iw_in "$SB_TASKS/feat-one" search submi 2>&1)"
  assert_contains "and matches the last word as a prefix" "report.md" "$out"
  assert_fails "no match is exit 1, as grep" iw_in "$SB_TASKS/feat-one" search zzznothing

  out="$(iw_in "$SB_PROJECTS/myproj" doc cat --task notes/plan.md 2>&1)"
  assert_contains "--task outside a task says so" "--task needs to be run from inside a task" "$out"

  iw_in "$SB_TASKS/feat-one" doc rm notes/plan.md >/dev/null 2>&1
  assert_fails "a removed document is gone from view" iw_in "$SB_TASKS/feat-one" doc cat notes/plan.md
}

test_search_is_logged_and_the_assistant_is_told_apart() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" decided "trial starts at approval" >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" search approval >/dev/null 2>&1
  IWORK_ASSISTANT_THREAD=th1 iw_in "$SB_TASKS/feat-one" search approval --all >/dev/null 2>&1
  iw_in "$SB_TASKS/feat-one" search zzznothing >/dev/null 2>&1 || true
  local page
  page="$(sbcurl -s "$SB_SERVER_URL/search/log")"
  assert_contains "the log page lists the searches" "/search?q=approval" "$page"
  assert_contains "and the one that found nothing" "/search?q=zzznothing" "$page"
  assert_contains "the assistant's is told apart" "assistant, assistant" "$page"
  assert_contains "and a terminal's is the operator's" 'operator <span class="muted small">cli' "$(sbcurl -s "$SB_SERVER_URL/search/log?actor=operator")"
}

test_a_task_outside_any_project_keeps_its_own_memory() {
  mk_repo backend
  iw feat/solo -r backend >/dev/null 2>&1
  local out
  out="$(iw_in "$SB_TASKS/feat-solo" decided "kept on its own" 2>&1)"
  assert_contains "a decision without a project is the task's" "in task 'feat-solo'" "$out"
  iw_in "$SB_TASKS/feat-solo" todo --fix "still to do" >/dev/null 2>&1
  assert_contains "its context shows it" "kept on its own" "$(iw_in "$SB_TASKS/feat-solo" context 2>&1)"

  iw project add myproj feat-solo >/dev/null 2>&1
  assert_eq "joining a project rewrites the marker" "myproj" "$(marker_value "$SB_TASKS/feat-solo/.iwork/task" IWORK_PROJECT)"
  out="$(iw project show -p myproj 2>&1)"
  assert_contains "and what it recorded comes along" "kept on its own" "$out"
  assert_contains "todos too" "still to do" "$out"
}

test_a_session_older_than_its_tasks_registration_is_picked_up() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  # No SessionStart: the session was already running when the task got its row.
  local WANT_SESSION_ID="sess-before" WANT_CLAUDE_PID="$$" WANT_PANE="%9"
  hook_fire "$SB_TASKS/feat-one" '{"hook_event_name":"UserPromptSubmit"}' >/dev/null
  local out
  out="$(iw project agents myproj 2>&1)"
  assert_contains "its first prompt registers it" "sess-before" "$out"
  assert_contains "as working" "working" "$out"
}

test_hooks_register_the_session_and_point_out_stray_files() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1

  local out
  out="$(printf '%s' '{"hook_event_name":"SessionStart","transcript_path":"/tmp/t.jsonl"}' |
    WANT_SESSION_ID=sess-1 WANT_CLAUDE_PID=$$ WANT_PANE=%7 iw_in "$SB_TASKS/feat-one" --hook 2>&1)"
  assert_contains "SessionStart names the task" "you are working on task 'feat-one'" "$out"
  assert_contains "and gives its context" "Project: myproj" "$out"

  out="$(iw_in "$SB_TASKS/feat-one" project agents --json 2>&1)"
  assert_contains "the session is registered" '"session": "sess-1"' "$out"
  assert_contains "with its pane" '"pane": "%7"' "$out"

  printf '%s' '{"hook_event_name":"UserPromptSubmit"}' | WANT_SESSION_ID=sess-1 iw_in "$SB_TASKS/feat-one" --hook >/dev/null 2>&1
  assert_contains "a prompt marks it working" '"state": "working"' "$(iw_in "$SB_TASKS/feat-one" project agents --json 2>&1)"

  out="$(printf '{"hook_event_name":"PostToolUse","tool_name":"Write","tool_input":{"file_path":"%s"}}' "$SB_TASKS/feat-one/report.md" |
    WANT_SESSION_ID=sess-1 iw_in "$SB_TASKS/feat-one" --hook 2>&1)"
  assert_contains "a file written at the task root is pointed out" "additionalContext" "$out"
  assert_contains "with where it belongs" "iwork report -f report.md" "$out"
  out="$(printf '{"hook_event_name":"PostToolUse","tool_name":"Write","tool_input":{"file_path":"%s"}}' "$SB_TASKS/feat-one/backend/main.go" |
    WANT_SESSION_ID=sess-1 iw_in "$SB_TASKS/feat-one" --hook 2>&1)"
  assert_eq "a file inside a worktree is the work itself" "" "$out"
  out="$(printf '{"hook_event_name":"PostToolUse","tool_name":"Write","tool_input":{"file_path":"%s"}}' "$SB_TASKS/feat-one/report.md" |
    WANT_SESSION_ID=sess-1 iw_in "$SB_TASKS/feat-one" --hook 2>&1)"
  assert_eq "a stray file is pointed out once per session" "" "$out"
  out="$(printf '{"hook_event_name":"PostToolUse","tool_name":"Write","tool_input":{"file_path":"%s"}}' "$SB_TASKS/feat-one/report.md" |
    WANT_SESSION_ID=sess-2 iw_in "$SB_TASKS/feat-one" --hook 2>&1)"
  assert_contains "and again to the next session" "additionalContext" "$out"

  local pr='{"hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"gh pr create --fill"},"tool_response":"https://github.com/o/r/pull/9"}'
  printf '%s' "$pr" | iw_in "$SB_TASKS/feat-one" --hook >/dev/null 2>&1
  printf '%s' "$pr" | iw_in "$SB_TASKS/feat-one" --hook >/dev/null 2>&1
  assert_eq "a PR is logged once" "1" "$(grep -c 'pull/9' "$(pf myproj LOG.md)" | tr -d ' ')"

  printf '%s' '{"hook_event_name":"SessionEnd","reason":"prompt_input_exit"}' |
    WANT_SESSION_ID=sess-1 iw_in "$SB_TASKS/feat-one" --hook >/dev/null 2>&1
  assert_no_grep_str "an ended session is not live" "sess-1" "$(iw_in "$SB_TASKS/feat-one" project agents 2>&1)"
}

test_consult_asks_only_a_companion() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local d="$SB_TASKS/feat-one"
  assert_contains "a consult names a companion and a question" "usage: iwork consult" "$(iw_in "$d" consult sparring-partner 2>&1)"
  assert_contains "a task whose template has none has nobody to ask" "has no companions to consult" \
    "$(iw_in "$d" consult sparring-partner "Which helper?" 2>&1)"
}

test_consult_from_a_plans_lead_names_the_plan() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local ws="$SB_PROJECTS/myproj" out
  assert_contains "an unknown plan template is refused" "no plan template 'nope'" "$(iw_in "$ws" plan new "Paid plans" --template nope 2>&1)"
  iw_in "$ws" plan new "Paid plans" --template default >/dev/null 2>&1
  out="$(iw_in "$ws" plan show p1 2>&1)"
  assert_contains "show names the plan's template" "Template: iwork default (default)" "$out"
  assert_contains "and the companions its lead may consult" "plan-analyzer  Plan analyzer; 0 of 10 used" "$out"

  assert_contains "outside a task or a lead there is nobody to ask for" "a task's agent or a plan's lead" \
    "$(iw_in "$ws" consult plan-analyzer "Does today hold?" 2>&1)"
  out="$(WANT_PLAN_OF=p1 iw_in "$ws" consult sparring-partner "Does today hold?" 2>&1)"
  assert_contains "a lead's consult reaches the server as the plan's" "not a companion of this plan; it can consult plan-analyzer" "$out"
  out="$(WANT_PLAN_OF=p1 iw_in "$ws" consult plan-analyzer "Does today hold?" --diff 2>&1)"
  assert_contains "a plan has no diff to attach" "a plan has none" "$out"
}

test_ask_and_waiting_say_what_a_turn_ended_on() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local d="$SB_TASKS/feat-one" out
  local WANT_SESSION_ID="sess-ask" WANT_CLAUDE_PID="$$" WANT_PANE="%9"

  hook_fire "$d" '{"hook_event_name":"UserPromptSubmit"}' >/dev/null
  out="$(CLAUDE_CODE_SESSION_ID=sess-ask iw_in "$d" ask "Which plan, A or B?" --recommend "A" 2>&1)"
  assert_contains "a question is recorded, with its id" "Recorded q1" "$out"
  assert_contains "and the verb to close it" "iwork answered q1" "$out"
  out="$(CLAUDE_CODE_SESSION_ID=sess-ask iw_in "$d" ask "Which plan, A or B?" 2>&1)"
  assert_contains "asking the same again opens nothing" "Already open q1" "$out"
  CLAUDE_CODE_SESSION_ID=sess-ask iw_in "$d" ask "And the reviewers?" >/dev/null 2>&1
  out="$(iw_in "$d" project agents --json 2>&1)"
  assert_contains "the agents list says it needs the operator" '"needs_you": true' "$out"
  assert_contains "with its first question" "Which plan, A or B?" "$out"
  out="$(iw_in "$d" context 2>&1)"
  assert_contains "iwork context lists its open questions with ids" "(q2) And the reviewers?" "$out"

  hook_fire "$d" '{"hook_event_name":"Stop"}' >/dev/null
  hook_fire "$d" '{"hook_event_name":"UserPromptSubmit"}' >/dev/null
  assert_contains "a new turn does not throw a question away" "(q1) Which plan, A or B?" "$(iw_in "$d" context 2>&1)"

  out="$(CLAUDE_CODE_SESSION_ID=sess-ask iw_in "$d" answered q1 --note "they chose A" 2>&1)"
  assert_contains "the agent closes it" "Marked q1 answered" "$out"
  out="$(iw_in "$d" context 2>&1)"
  assert_no_grep_str "which is no longer listed" "(q1)" "$out"
  assert_contains "the other stays" "(q2)" "$out"
  assert_contains "answered takes a bare number" "Marked q2 answered" "$(CLAUDE_CODE_SESSION_ID=sess-ask iw_in "$d" answered 2 2>&1)"
  assert_contains "answered wants an id" "an id like q12" "$(iw_in "$d" answered soon 2>&1)"

  # waiting: recorded, and cleared by the next prompt through the hook.
  out="$(CLAUDE_CODE_SESSION_ID=sess-ask iw_in "$d" waiting "CI on backend#12" 2>&1)"
  assert_contains "a wait is recorded" "waiting on something else, not on you" "$out"
  hook_fire "$d" '{"hook_event_name":"Stop"}' >/dev/null
  out="$(iw_in "$d" project agents --json 2>&1)"
  assert_contains "the session is idle, waiting on it" '"label": "waiting on CI on backend#12"' "$out"
  assert_contains "from the agent" '"tip": "from the agent"' "$out"
  hook_fire "$d" '{"hook_event_name":"UserPromptSubmit"}' >/dev/null
  out="$(iw_in "$d" project agents --json 2>&1)"
  assert_no_grep_str "the next prompt clears it" "CI on backend#12" "$out"
  assert_contains "and the session is working" '"state": "working"' "$out"

  assert_contains "a PR given to --pr must be one" "not a pull request" "$(CLAUDE_CODE_SESSION_ID=sess-ask iw_in "$d" waiting "review" --pr nonsense 2>&1)"
  assert_contains "ask wants a question" "usage: iwork ask" "$(iw_in "$d" ask 2>&1)"
  assert_contains "waiting wants a reason" "usage: iwork waiting" "$(iw_in "$d" waiting 2>&1)"
}

test_the_assistant_may_not_say_what_a_turn_ended_on() {
  local out
  out="$(IWORK_ASSISTANT_THREAD=x iw ask "may I?" 2>&1)"
  assert_contains "ask is refused for the assistant" "may only read and propose" "$out"
  out="$(IWORK_ASSISTANT_THREAD=x iw waiting "CI" 2>&1)"
  assert_contains "so is waiting" "may only read and propose" "$out"
  out="$(IWORK_ASSISTANT_THREAD=x iw answered q1 2>&1)"
  assert_contains "and answered" "may only read and propose" "$out"
}

test_a_master_works_in_its_workspace() {
  iw project new myproj >/dev/null 2>&1
  local ws="$SB_PROJECTS/myproj" out
  assert_file "the workspace is marked" "$ws/.iwork/project"
  assert_grep "and given its master's context" "master" "$ws/CLAUDE.md"

  out="$(printf '%s' '{"hook_event_name":"SessionStart"}' | WANT_SESSION_ID=m-1 WANT_MASTER_OF=myproj iw_in "$ws" --hook 2>&1)"
  assert_contains "a session started as its master is the master" "you are the master session for project 'myproj'" "$out"
  printf 'where things stand\n' > "$SB/handoff.md"
  iw_in "$ws" handoff -f "$SB/handoff.md" >/dev/null 2>&1
  assert_contains "context names the newest handoff" "Latest handoff: notes/master-handoff-" "$(iw_in "$ws" context 2>&1)"
  assert_contains "whoami there names the project" "project: myproj" "$(iw_in "$ws" whoami 2>&1)"
}

test_a_server_that_is_down_refuses_or_is_out_of_step() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local out rc=0

  out="$(WANT_SERVER_URL=http://127.0.0.1:9 iw_in "$SB_TASKS/feat-one" todo --fix "lost?" 2>&1)" || rc=$?
  assert_eq "a write with no server fails" "1" "$rc"
  assert_contains "and says why" "cannot reach the iwork server" "$out"
  out="$(IWORKD_BIN="$SB/no-iworkd" WANT_SERVER_URL=http://127.0.0.1:9 iw_in "$SB_TASKS/feat-one" todo --fix "lost?" 2>&1)"
  assert_contains "with no server built, it says how to build one" "iwork server build" "$out"
  out="$(printf '%s' '{"hook_event_name":"SessionStart"}' | WANT_SERVER_URL=http://127.0.0.1:9 WANT_SESSION_ID=s iw_in "$SB_TASKS/feat-one" --hook 2>&1)"
  assert_eq "a hook with no server says nothing" "" "$out"

  stop_iworkd
  start_iworkd "" --min-client-api 99 || { bad "could not restart iworkd"; return 0; }
  out="$(iw_in "$SB_TASKS/feat-one" todo --fix "x" 2>&1)"
  assert_contains "an iwork too old for its server is told to update" "update iwork" "$out"
  out="$(printf '%s' '{"hook_event_name":"SessionStart"}' | WANT_SESSION_ID=s iw_in "$SB_TASKS/feat-one" --hook 2>&1)"
  assert_contains "and a session it refuses is told it has no memory" "this session has no project memory" "$out"

  stop_iworkd
  start_iworkd s3cret-token || { bad "could not restart iworkd"; return 0; }
  out="$(iw_in "$SB_TASKS/feat-one" todo --fix "x" 2>&1)"
  assert_contains "a server that wants a token says so" "IWORK_SERVER_TOKEN" "$out"
  assert_contains "the token works" "Captured" "$(WANT_SERVER_TOKEN=s3cret-token iw_in "$SB_TASKS/feat-one" todo --fix "x" 2>&1)"
}

test_server_calls_ignore_curlrc_and_proxies() {
  printf 'url = "http://127.0.0.1:9/"\n' > "$SB_HOME/.curlrc"
  local out
  out="$(http_proxy=http://127.0.0.1:9 HTTP_PROXY=http://127.0.0.1:9 all_proxy=http://127.0.0.1:9 iw project new viaproxy 2>&1)"
  assert_contains "neither ~/.curlrc nor a proxy gets between iwork and its server" "Created project 'viaproxy'" "$out"
}

test_migrate_moves_an_older_iworks_files_in() {
  mk_repo backend
  local p="$SB_PROJECTS/legacy" t="$SB_TASKS/feat-old"
  mkdir -p "$p/notes" "$t"
  printf '# legacy\n\nThe old way.\n' > "$p/PROJECT.md"
  printf '# Log — legacy\n\n- 2026-09-22 14:59  feat-old  decision: kept from the files\n' > "$p/LOG.md"
  printf '# Todo — legacy\n\n- [ ] (t0000aaaa) carried over — from feat-old, 2026-09-22 16:06\n' > "$p/TODO.md"
  printf '# timestamp\tevent\ttask\trepos\tref\tnote\n2026-09-22T14:52:29+0000\topened\tfeat-old\tbackend\tfeat/old\t\n' > "$p/history.tsv"
  printf '# Plan\n' > "$p/notes/plan.md"
  git -C "$SB_REPOS/backend" worktree add -q -b feat/old "$t/backend" 2>/dev/null
  ln -s "$p" "$t/.project"
  printf 'the old brief\n' > "$t/BRIEF.md"
  mkdir -p "$p/.claude" "$SB_HOME/.config/iwork"
  printf '{}\n' > "$p/.claude/settings.local.json"
  printf '<!-- iwork:repos -->\n- backend\n<!-- /iwork:repos -->\nmy own notes\n' > "$t/CLAUDE.md"
  printf 'old template\n' > "$SB_HOME/.config/iwork/task-context.md.tmpl"

  local out
  out="$(iw project show legacy 2>&1)"
  assert_contains "before migrating, a project in files says so" "iwork migrate" "$out"
  out="$(iw migrate --dry-run 2>&1)"
  assert_contains "a dry run reports" "Would import" "$out"
  assert_no_file "and moves nothing" "$t/.iwork/task"

  out="$(WANT_GROUP_STACK="backend" iw migrate 2>&1)"
  assert_contains "migrate verifies" "files match the database" "$out"
  assert_contains "and says it is done" "Moved in" "$out"
  assert_file "the task has its marker" "$t/.iwork/task"
  assert_no_file "the symlink is gone" "$t/.project"
  assert_no_file "the old LOG.md is moved aside" "$p/LOG.md"
  assert_ok "into the before-server folder" compgen -G "$SB_PROJECTS/.before-server-*/legacy/LOG.md"
  assert_ok "the brief left at the task root too" compgen -G "$SB_PROJECTS/.before-server-*/_tasks/feat-old/BRIEF.md"
  assert_file "the master's .claude/ stays where Claude Code reads it" "$p/.claude/settings.local.json"
  assert_ok "an old CLAUDE.md is kept before it is replaced" grep -q "my own notes" "$SB_PROJECTS"/.before-server-*/_tasks/feat-old/CLAUDE.md
  assert_grep "by the server's context" "<!-- iwork:context -->" "$t/CLAUDE.md"
  assert_contains "an old template is pointed out" "task-context.md.tmpl" "$out"

  out="$(iw_in "$t" context 2>&1)"
  assert_contains "the task knows its log" "decision: kept from the files" "$out"
  assert_contains "and its brief" "the old brief" "$out"
  assert_contains "and the project's todo" "carried over" "$(iw project show legacy 2>&1)"
  assert_eq "notes came across" "# Plan" "$(iw project cat -p legacy notes/plan.md 2>&1)"
  assert_contains "the repo group moved into the server" "@stack" "$(iw config group list 2>&1)"
  out="$(iw migrate 2>&1)"
  assert_contains "a second run is harmless" "Moved in" "$out"
}

test_refresh_context_after_a_template_change() {
  mk_repo backend
  iw feat/one -r backend >/dev/null 2>&1
  printf 'custom for {{.Task.Name}}\n' > "$SB/tmpl.md"
  iw template set task-context -f "$SB/tmpl.md" >/dev/null 2>&1
  printf 'notes the agent added\n' >> "$SB_TASKS/feat-one/CLAUDE.md"
  iw refresh-context --all >/dev/null 2>&1
  assert_grep "the new template is in force" "custom for feat-one" "$SB_TASKS/feat-one/CLAUDE.md"
  assert_grep "and what was added around the block stays" "notes the agent added" "$SB_TASKS/feat-one/CLAUDE.md"
  printf '{{.Task' > "$SB/bad.md"
  assert_fails "a template that does not parse is refused" iw template set task-context -f "$SB/bad.md"
  iw template reset task-context >/dev/null 2>&1
  assert_contains "reset goes back to the built-in one" "built in" "$(iw template list 2>&1 | grep task-context)"
}

test_autostart_starts_this_machines_server() {
  local port out
  port="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])' 2>/dev/null)"
  [[ -n "$port" ]] || { printf '    skip (no python3 to pick a port)\n'; return 0; }
  out="$(WANT_SERVER_URL="http://127.0.0.1:$port" WANT_AUTOSTART=on iw project new auto 2>&1)"
  assert_contains "a command that needs the server starts it" "starting this machine's server" "$out"
  assert_contains "and then does its work" "Created project 'auto'" "$out"
  assert_contains "status sees it" "running" "$(WANT_SERVER_URL="http://127.0.0.1:$port" iw server status 2>&1)"
  WANT_SERVER_URL="http://127.0.0.1:$port" iw server stop >/dev/null 2>&1
  assert_fails "stop stops it" sbcurl -sf "http://127.0.0.1:$port/api/health"
}

test_completion_never_starts_the_server() {
  local port out
  port="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])' 2>/dev/null)"
  [[ -n "$port" ]] || { printf '    skip (no python3 to pick a port)\n'; return 0; }
  out="$(WANT_SERVER_URL="http://127.0.0.1:$port" WANT_AUTOSTART=on iw --complete-projects "" 2>&1)"
  assert_no_grep_str "completion does not start a server" "starting this machine's server" "$out"
  assert_fails "and none is running" sbcurl -sf "http://127.0.0.1:$port/api/health"
}

test_server_start_leaves_a_running_server_alone() {
  local out
  out="$(iw server restart 2>&1)"
  assert_contains "a server that answers is left alone" "already running" "$out"
  assert_no_file "and no pid file claims it" "$SB_HOME/.local/state/iwork/iworkd.pid"
  assert_ok "and it still answers" sbcurl -sf "$SB_SERVER_URL/api/health"
}

test_whoami_and_guide() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local out
  out="$(iw_in "$SB_TASKS/feat-one" whoami 2>&1)"
  assert_contains "whoami names the server" "server:" "$out"
  assert_contains "the task" "task:    feat-one (id" "$out"
  assert_contains "and the project" "project: myproj (id" "$out"
  assert_contains "the guide is served" "# iwork for agents" "$(iw guide 2>&1)"
}

test_cull_and_rm_close_the_task_and_say_why() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  iw feat/two -r backend -p myproj >/dev/null 2>&1
  iw_in "$SB_PROJECTS/myproj" cull feat-one >/dev/null 2>&1
  iw rm -f feat-two >/dev/null 2>&1
  assert_contains "a culled task is closed as culled" '"close_reason": "culled"' "$(sbcurl -s "$SB_SERVER_URL/api/tasks/feat-one?format=json")"
  assert_contains "a removed one as removed" '"close_reason": "removed"' "$(sbcurl -s "$SB_SERVER_URL/api/tasks/feat-two?format=json")"
}

test_rm_while_the_server_is_down_frees_the_name() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local old new out
  old="$(marker_value "$SB_TASKS/feat-one/.iwork/task" IWORK_TASK_ID)"
  WANT_SERVER_URL=http://127.0.0.1:9 iw rm -f feat-one >/dev/null 2>&1
  assert_no_file "the folder went" "$SB_TASKS/feat-one"
  assert_eq "though the server still has the task live" "active" "$(sbcurl -s "$SB_SERVER_URL/api/tasks/feat-one" | cut -f3)"

  out="$(iw feat/one -r backend -p myproj 2>&1)"
  new="$(marker_value "$SB_TASKS/feat-one/.iwork/task" IWORK_TASK_ID)"
  assert_ok "the name can be used again" test -n "$new"
  assert_ok "as a new task" test "$new" != "$old"
  assert_contains "the old one is closed as gone" '"close_reason": "gone"' "$(sbcurl -s "$SB_SERVER_URL/api/tasks/$old?format=json")"
}

test_add_repo_with_the_server_down_keeps_the_task() {
  mk_repo backend
  mk_repo frontend
  iw feat/one -r backend >/dev/null 2>&1
  local id out
  id="$(marker_value "$SB_TASKS/feat-one/.iwork/task" IWORK_TASK_ID)"
  out="$(WANT_SERVER_URL=http://127.0.0.1:9 iw add-repo feat-one -r frontend 2>&1)"
  assert_dir "the worktree is added" "$SB_TASKS/feat-one/frontend"
  assert_contains "and it says the repos were not recorded" "could not record the repos" "$out"
  assert_no_grep_str "without advice to remove the task" "iwork rm" "$out"
  assert_eq "which keeps its id" "$id" "$(marker_value "$SB_TASKS/feat-one/.iwork/task" IWORK_TASK_ID)"
}

free_port() {
  python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])' 2>/dev/null
}

# A stand-in for launchctl and systemctl: it logs what it was asked and runs a
# sandbox iworkd on $1's port the way the service would.
mk_service_stub() {
  local port="$1"

  cat > "$SB/svcctl" <<STUB
#!/usr/bin/env bash
printf '%s\n' "\$*" >> "$SB/svc.log"
up() {
  HOME="$SB_HOME" "$IWORKD_BIN" serve --db "$SB/iwork.db" --addr 127.0.0.1:$port \\
    --state-dir "$SB_HOME/.local/share/iwork" --projects-dir "$SB_PROJECTS" --tasks-dir "$SB_TASKS" \\
    </dev/null >>"$SB/svc-iworkd.log" 2>&1 &
  echo \$! > "$SB/svc.pid"
}
down() {
  [[ -s "$SB/svc.pid" ]] || return 0
  kill "\$(cat "$SB/svc.pid")" 2>/dev/null
  while kill -0 "\$(cat "$SB/svc.pid")" 2>/dev/null; do sleep 0.1; done
  rm -f "$SB/svc.pid"
}
case "\$*" in
  bootstrap*|kickstart\ gui*|"--user start"*) [[ -s "$SB/svc.pid" ]] || up ;;
  "kickstart -k"*|"--user restart"*) down; up ;;
  bootout*|"--user stop"*) down ;;
esac
exit 0
STUB
  chmod +x "$SB/svcctl"
}

stop_service_stub() {
  [[ -s "$SB/svc.pid" ]] && kill "$(cat "$SB/svc.pid")" 2>/dev/null
  rm -f "$SB/svc.pid"
}

test_an_installed_service_runs_the_server() {
  local port url out manager unit
  port="$(free_port)"
  [[ -n "$port" ]] || { printf '    skip (no python3 to pick a port)\n'; return 0; }
  url="http://127.0.0.1:$port"
  mk_service_stub "$port"

  for manager in launchd systemd; do
    : > "$SB/svc.log"
    if [[ "$manager" == "launchd" ]]; then
      unit="$SB_HOME/Library/LaunchAgents/is.iwork.iworkd.plist"
    else
      unit="$SB_HOME/.config/systemd/user/iworkd.service"
    fi
    mkdir -p "${unit%/*}" && : > "$unit"

    out="$(WANT_SERVER_URL="$url" WANT_LAUNCHCTL="$SB/svcctl" WANT_SYSTEMCTL="$SB/svcctl" iw server start 2>&1)"
    assert_contains "$manager: start asks the service manager" "$manager runs it" "$out"
    assert_ok "$manager: and it answers" sbcurl -sf "$url/api/health"
    assert_contains "$manager: status says who runs it" "service: $manager" \
      "$(WANT_SERVER_URL="$url" iw server status 2>&1)"

    out="$(WANT_SERVER_URL="$url" WANT_LAUNCHCTL="$SB/svcctl" WANT_SYSTEMCTL="$SB/svcctl" iw server restart 2>&1)"
    assert_contains "$manager: restart goes through it too" "$manager runs it" "$out"

    out="$(WANT_SERVER_URL="$url" WANT_LAUNCHCTL="$SB/svcctl" WANT_SYSTEMCTL="$SB/svcctl" iw server stop 2>&1)"
    assert_contains "$manager: stop goes through it" "Stopped iworkd ($manager" "$out"
    assert_fails "$manager: and it is down" sbcurl -sf "$url/api/health"

    out="$(WANT_SERVER_URL="$url" WANT_AUTOSTART=on WANT_LAUNCHCTL="$SB/svcctl" WANT_SYSTEMCTL="$SB/svcctl" iw project new "via-$manager" 2>&1)"
    assert_contains "$manager: autostart asks it rather than starting its own" "asking $manager to start" "$out"
    assert_contains "$manager: and the command goes on" "Created project 'via-$manager'" "$out"
    assert_no_file "$manager: with no second iworkd beside it" "$SB_HOME/.local/state/iwork/iworkd.pid"

    if [[ "$manager" == "launchd" ]]; then
      assert_grep "launchd: started by bootstrap" "^bootstrap gui/" "$SB/svc.log"
      assert_grep "launchd: restarted by kickstart -k" "^kickstart -k gui/.*/is.iwork.iworkd" "$SB/svc.log"
      assert_grep "launchd: stopped by bootout" "^bootout gui/.*/is.iwork.iworkd" "$SB/svc.log"
    else
      assert_grep "systemd: started by systemctl" "^--user start iworkd.service" "$SB/svc.log"
      assert_grep "systemd: restarted" "^--user restart iworkd.service" "$SB/svc.log"
      assert_grep "systemd: stopped" "^--user stop iworkd.service" "$SB/svc.log"
    fi
    stop_service_stub
    rm -f "$unit"
  done
}

test_server_install_hands_iworkd_to_the_service_manager() {
  local port url out unit
  port="$(free_port)"
  [[ -n "$port" ]] || { printf '    skip (no python3 to pick a port)\n'; return 0; }
  url="http://127.0.0.1:$port"
  mk_service_stub "$port"
  case "$(uname -s)" in
    Darwin) unit="$SB_HOME/Library/LaunchAgents/is.iwork.iworkd.plist" ;;
    Linux) unit="$SB_HOME/.config/systemd/user/iworkd.service" ;;
    *) printf '    skip (no launchd or systemd here)\n'; return 0 ;;
  esac

  out="$(WANT_SERVER_URL="$url" WANT_LAUNCHCTL="$SB/svcctl" WANT_SYSTEMCTL="$SB/svcctl" iw server install 2>&1)"
  assert_contains "install says what it wrote" "Installed $unit" "$out"
  assert_file "the unit is in the sandbox's home" "$unit"
  assert_grep "naming the database" "$SB/iwork.db" "$unit"
  # The stub starts iworkd in the background; under a loaded machine it takes a moment.
  local i
  for i in $(seq 1 50); do
    sbcurl -sf "$url/api/health" >/dev/null 2>&1 && break
    command sleep 0.2
  done
  assert_ok "and the service manager started it" sbcurl -sf "$url/api/health"
  stop_service_stub
}

test_concurrent_autostarts_leave_one_server_and_its_pid_file() {
  local port url pid one two
  port="$(free_port)"
  [[ -n "$port" ]] || { printf '    skip (no python3 to pick a port)\n'; return 0; }
  url="http://127.0.0.1:$port"
  WANT_SERVER_URL="$url" WANT_AUTOSTART=on iw project new race-one >/dev/null 2>&1 &
  one=$!
  WANT_SERVER_URL="$url" WANT_AUTOSTART=on iw project new race-two >/dev/null 2>&1 &
  two=$!
  # Not a bare wait: that would wait for the watchdog too.
  wait "$one" "$two"
  pid="$(cat "$SB_HOME/.local/state/iwork/iworkd.pid" 2>/dev/null)"
  assert_ok "one server answers" sbcurl -sf "$url/api/health"
  assert_ok "and the pid file names a live iworkd" kill -0 "${pid:-0}"
  WANT_SERVER_URL="$url" iw server stop >/dev/null 2>&1
  assert_fails "which stop stops" sbcurl -sf "$url/api/health"
}

test_task_creation_checks_everything_before_creating_a_project() {
  mk_repo backend
  sbcurl -sf -o /dev/null -d name=feat-one -d branch=feat/one -d path=/elsewhere/feat-one "$SB_SERVER_URL/api/tasks"
  local out
  out="$(iw feat/one -r backend -p brandnew 2>&1)"
  assert_contains "a live task of that name elsewhere is refused" "already exists" "$out"
  assert_fails "before the project is created" iw project show brandnew

  git -C "$SB_REPOS/backend" checkout -q main
  ( cd "$SB_REPOS/backend" && iw park parked -p brandnew ) >/dev/null 2>&1
  assert_fails "park refuses a base branch before creating one too" iw project show brandnew
}

test_a_task_id_by_name_is_only_this_folders() {
  mk_repo backend
  sbcurl -sf -o /dev/null -d name=feat-x -d branch=feat/x -d path=/elsewhere/feat-x "$SB_SERVER_URL/api/tasks"
  mkdir -p "$SB_TASKS/feat-x"
  local out
  out="$(iw project add myproj feat-x 2>&1)"
  assert_contains "a folder is not the live task of its name elsewhere" "not registered" "$out"
}

test_folders_from_before_the_server_name_migrate() {
  mkdir -p "$SB_PROJECTS/legacy/notes" "$SB_TASKS/feat-old"
  printf '# Log\n' > "$SB_PROJECTS/legacy/LOG.md"
  local out
  out="$(iw_in "$SB_PROJECTS/legacy/notes" todo --fix "x" 2>&1)"
  assert_contains "a legacy project folder names migrate" "iwork migrate" "$out"
  out="$(iw_in "$SB_TASKS/feat-old" todo --fix "x" 2>&1)"
  assert_contains "a task folder with no marker is not migrated yet" "not migrated yet" "$out"
  assert_contains "and names migrate" "iwork migrate" "$out"
}

test_a_session_whose_marker_the_server_does_not_know_is_told() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  sed -i.bak 's/^IWORK_TASK_ID=.*/IWORK_TASK_ID=tk-unknown/' "$SB_TASKS/feat-one/.iwork/task"
  local out
  out="$(printf '%s' '{"hook_event_name":"SessionStart"}' | WANT_SESSION_ID=s-404 iw_in "$SB_TASKS/feat-one" --hook 2>&1)"
  assert_contains "it is told the server does not know its task" "task 'feat-one' is not known to the iwork server" "$out"
  assert_contains "and to tell the operator" "Tell the operator" "$out"
}

test_finders_files_are_not_strays() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  : > "$SB_TASKS/feat-one/.DS_Store"
  local out
  out="$(printf '{"hook_event_name":"PostToolUse","tool_name":"Write","tool_input":{"file_path":"%s"}}' "$SB_TASKS/feat-one/.DS_Store" |
    WANT_SESSION_ID=s-1 iw_in "$SB_TASKS/feat-one" --hook 2>&1)"
  assert_eq "a .DS_Store is not pointed out" "" "$out"
  commit_in_task feat-one backend push
  iw cull --all -p myproj >/dev/null 2>&1
  assert_no_file "nor does it keep a task from cull" "$SB_TASKS/feat-one"
}

test_migrate_takes_repo_groups_out_of_the_config_file() {
  mk_repo backend
  printf 'IWORK_REPO_GROUP_STACK="backend"\n' >> "$SB/config"
  iw migrate >/dev/null 2>&1
  assert_contains "the group is in the server" "@stack" "$(iw config group list 2>&1)"
  assert_no_grep "and no longer in the config file" "IWORK_REPO_GROUP_STACK" "$SB/config"

  printf 'IWORK_REPO_GROUP_STACK="backend"\n' >> "$SB/config"
  iw config group rm stack >/dev/null 2>&1
  assert_no_grep "rm takes a leftover copy out of the file too" "IWORK_REPO_GROUP_STACK" "$SB/config"
  assert_no_grep_str "so it is gone" "@stack" "$(iw config group list 2>&1)"
}

test_migrate_with_two_projects_leaves_project_less_tasks_alone() {
  mk_repo backend
  local name
  for name in alpha beta; do
    mkdir -p "$SB_PROJECTS/$name"
    printf '# Log — %s\n' "$name" > "$SB_PROJECTS/$name/LOG.md"
  done
  printf 'my own notes for the master\n' > "$SB_PROJECTS/alpha/CLAUDE.md"
  git -C "$SB_REPOS/backend" worktree add -q -b feat/solo "$SB_TASKS/feat-solo/backend" 2>/dev/null
  printf 'scratch\n' > "$SB_TASKS/feat-solo/notes.md"

  iw migrate -p alpha -p beta >/dev/null 2>&1
  assert_file "a task outside both projects keeps its files" "$SB_TASKS/feat-solo/notes.md"
  assert_grep "a hand-written CLAUDE.md in a project folder stays" "my own notes for the master" "$SB_PROJECTS/alpha/CLAUDE.md"
  assert_grep "and gains the server's block" "<!-- iwork:context -->" "$SB_PROJECTS/alpha/CLAUDE.md"
}

test_a_source_change_rebuilds_and_restarts_the_server() {
  mk_checkout || return 0
  local id0 id1 pid0 pid1 out
  id0="$(cat "$CO/server/iworkd.build")"
  pid0="$(co_pid)"
  assert_contains "the server reports the build it was built as" "$id0" "$(sbcurl -s "$CO_URL/api/health")"

  co_touch_source
  out="$(co_iw template list 2>&1)"
  assert_contains "the next command rebuilds and restarts" "iwork: rebuilt and restarted the server for the new version" "$out"
  assert_contains "and still does its work" "task-context" "$out"
  assert_eq "saying so once" "1" "$(printf '%s\n' "$out" | grep -c 'for the new version')"
  id1="$(cat "$CO/server/iworkd.build")"
  pid1="$(co_pid)"
  assert_ok "the build id follows the sources" test "$id1" != "$id0"
  assert_ok "the server is a new process" test -n "$pid1" -a "$pid1" != "$pid0"
  assert_contains "running the new build" "$id1" "$(sbcurl -s "$CO_URL/api/health")"
  assert_eq "no binary or temp file is left in server/" "" "$(ls "$CO/server" | grep -E '^iworkd\.(new|build\.)' || true)"

  out="$(co_iw template list 2>&1)"
  assert_no_grep_str "a second command does nothing" "for the new version" "$out"
  assert_eq "and leaves the server alone" "$pid1" "$(co_pid)"
}

test_a_server_older_than_its_binary_is_restarted() {
  mk_checkout || return 0
  local pid0 out
  pid0="$(co_pid)"
  co_touch_source
  # What 'iwork server build' does by hand: the new binary, the old server.
  co_iw server build >/dev/null 2>&1
  assert_eq "the build alone does not restart" "$pid0" "$(co_pid)"

  out="$(co_iw template list 2>&1)"
  assert_contains "the next command restarts it" "iwork: restarted the server for the new version" "$out"
  assert_no_grep_str "without a rebuild" "rebuilt" "$out"
  assert_ok "as a new process" test "$(co_pid)" != "$pid0"
  assert_contains "on the new build" "$(cat "$CO/server/iworkd.build")" "$(sbcurl -s "$CO_URL/api/health")"
  assert_no_grep_str "and once only" "for the new version" "$(co_iw template list 2>&1)"
}

test_no_rebuild_when_autostart_is_off_or_in_a_hook() {
  mk_checkout || return 0
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local pid0 id0 out
  pid0="$(co_pid)"
  id0="$(cat "$CO/server/iworkd.build")"
  co_touch_source

  out="$(CO_AUTOSTART=off co_iw template list 2>&1)"
  assert_no_grep_str "autostart off: no rebuild" "for the new version" "$out"
  out="$(printf '{"hook_event_name":"SessionStart"}' | ( cd "$SB_TASKS/feat-one" && WANT_SESSION_ID=hook-1 co_iw --hook 2>&1 ))"
  assert_no_grep_str "a hook: no rebuild" "for the new version" "$out"
  out="$(co_iw --complete-projects "" 2>&1)"
  assert_no_grep_str "a completion: no rebuild" "for the new version" "$out"
  out="$(co_iw server status 2>&1)"
  assert_no_grep_str "iwork server: no rebuild" "for the new version" "$out"
  assert_eq "the binary was not rebuilt" "$id0" "$(cat "$CO/server/iworkd.build")"
  assert_eq "and the server not restarted" "$pid0" "$(co_pid)"
  assert_ok "the source is still waiting for an ordinary command" test -n "$(find "$CO/server" -name main.go -newer "$CO/server/iworkd")"
}

test_without_go_the_stale_server_is_reported_once() {
  mk_checkout || return 0
  if [[ -n "$(PATH=/usr/bin:/bin command -v go 2>/dev/null)" ]]; then
    printf '    skip (go is in /usr/bin or /bin)\n'
    return 0
  fi
  local pid0 out
  pid0="$(co_pid)"
  co_touch_source
  out="$(PATH=/usr/bin:/bin co_iw template list 2>&1)"
  assert_contains "says the server is out of date" "the iwork server is out of date" "$out"
  assert_contains "and how to build it" "iwork server build" "$out"
  assert_contains "the command carries on with the old server" "task-context" "$out"
  out="$(PATH=/usr/bin:/bin co_iw template list 2>&1)"
  assert_no_grep_str "and says it once for that binary" "out of date" "$out"
  assert_eq "nothing was restarted" "$pid0" "$(co_pid)"
}

test_a_held_upgrade_lock_is_skipped_until_it_goes_stale() {
  mk_checkout || return 0
  local lock="$SB_HOME/.local/state/iwork/upgrade.lock" pid0 out
  pid0="$(co_pid)"
  mkdir -p "$lock"
  co_touch_source
  out="$(co_iw template list 2>&1)"
  assert_no_grep_str "a run that finds the lock held goes on without it" "for the new version" "$out"
  assert_contains "and its command works" "task-context" "$out"
  assert_dir "the lock is not its to remove" "$lock"
  assert_eq "no restart" "$pid0" "$(co_pid)"

  touch -t 200001010000 "$lock"
  out="$(co_iw template list 2>&1)"
  assert_contains "a lock left by a dead run is taken over" "rebuilt and restarted" "$out"
  assert_no_file "and released" "$lock"
}

test_commands_racing_a_rebuild_leave_one_server() {
  mk_checkout || return 0
  local i n=0 lines=0 pids=()
  co_touch_source
  for i in 1 2 3 4 5 6; do
    co_iw template list >"$SB/race.$i" 2>&1 &
    pids+=($!)
  done
  wait "${pids[@]}"
  for i in 1 2 3 4 5 6; do
    lines=$((lines + $(grep -c 'for the new version' "$SB/race.$i")))
  done
  assert_eq "one of them rebuilt and restarted" "1" "$lines"
  n="$(ps -axo command | grep -c "[i]workd serve .*--addr 127.0.0.1:$CO_PORT")"
  assert_eq "and one server is running" "1" "$n"
  assert_ok "which answers" sbcurl -sf "$CO_URL/api/health"
  assert_contains "on the new build" "$(cat "$CO/server/iworkd.build")" "$(sbcurl -s "$CO_URL/api/health")"
}


# --- setup and Codex hooks ------------------------------------------------------

session_column() {
  sqlite3 "$SB/iwork.db" "SELECT $2 FROM sessions WHERE id = '$1'" 2>/dev/null
}

test_hook_codex_registers_a_codex_session() {
  command -v sqlite3 >/dev/null 2>&1 || { printf '    skip (no sqlite3)\n'; return 0; }
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local dir="$SB_TASKS/feat-one" out="" sid="019c0001-aaaa-7bbb-8ccc-000000000001"
  local rollout="$SB_HOME/.codex/sessions/2026/12/02/rollout-2026-12-02T10-00-00-$sid.jsonl"
  mkdir -p "$(dirname "$rollout")" && : > "$rollout"

  # The environment's Claude session id must not leak into a Codex session.
  local WANT_SESSION_ID="claude-sess-not-this-one"
  out="$(printf '{"session_id":"%s","transcript_path":null,"cwd":"%s","hook_event_name":"SessionStart","model":"gpt-5","source":"startup"}' "$sid" "$dir" |
    iw_in "$dir" --hook --agent codex 2>&1)"
  assert_contains "the brief reaches the agent as it does for Claude" "myproj" "$out"
  assert_eq "registered as codex" "codex" "$(session_column "$sid" agent)"
  assert_eq "under the id in the payload" "" "$(session_column claude-sess-not-this-one agent)"
  assert_eq "with the rollout file found by session id" "$rollout" "$(session_column "$sid" transcript)"
  assert_eq "as a task session" "task" "$(session_column "$sid" role)"

  printf '{"session_id":"%s","hook_event_name":"UserPromptSubmit","prompt":"hi"}' "$sid" | iw_in "$dir" --hook --agent codex >/dev/null 2>&1
  assert_eq "a prompt means working" "working" "$(session_column "$sid" state)"
  printf '{"session_id":"%s","hook_event_name":"PermissionRequest","tool_name":"Bash"}' "$sid" | iw_in "$dir" --hook --agent codex >/dev/null 2>&1
  assert_eq "a permission request means waiting" "waiting" "$(session_column "$sid" state)"
  printf '{"session_id":"%s","hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"ls"}}' "$sid" | iw_in "$dir" --hook --agent codex >/dev/null 2>&1
  assert_eq "a finished tool call means working again" "working" "$(session_column "$sid" state)"
  printf '{"session_id":"%s","hook_event_name":"Stop"}' "$sid" | iw_in "$dir" --hook --agent codex >/dev/null 2>&1
  assert_eq "stop means waiting" "waiting" "$(session_column "$sid" state)"

  printf '{"session_id":"%s","transcript_path":"/x/own.jsonl","hook_event_name":"SessionStart","source":"resume"}' "$sid" | iw_in "$dir" --hook --agent codex >/dev/null 2>&1
  assert_eq "a transcript path in the payload wins" "/x/own.jsonl" "$(session_column "$sid" transcript)"

  printf '{"session_id":"%s","hook_event_name":"SessionStart"}' "other-sess" | iw_in "$dir" --hook --agent bogus >/dev/null 2>&1
  assert_eq "an unknown harness is ignored" "" "$(session_column other-sess agent)"
}

test_hook_codex_logs_a_pr_without_chatter() {
  mk_repo backend
  iw feat/one -r backend -p myproj >/dev/null 2>&1
  local dir="$SB_TASKS/feat-one" out=""
  out="$(printf '%s' '{"session_id":"s1","hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"gh pr create --fill"},"tool_response":"https://github.com/acme/api/pull/7"}' |
    iw_in "$dir" --hook --agent codex 2>&1)"
  assert_eq "nothing printed, which Codex may not expect from PostToolUse" "" "$out"
  assert_grep "the PR is in the log" "acme/api/pull/7" "$(pf myproj LOG.md)"
}

test_install_hooks_for_codex_keeps_other_tools_and_a_backup() {
  command -v python3 >/dev/null 2>&1 || { printf '    skip (no python3)\n'; return 0; }
  mkdir -p "$SB/codex"
  cat > "$SB/codex/hooks.json" <<'JSON'
{"hooks":{"SessionStart":[{"matcher":"startup|resume|clear","hooks":[{"type":"command","command":"other-tool register"}]}],
 "Stop":[{"hooks":[{"type":"command","command":"other-tool done"}]}]},"other":{"keep":"me"}}
JSON
  cp "$SB/codex/hooks.json" "$SB/original.json"

  iw install-hooks --agent codex "$SB/codex/hooks.json" >/dev/null 2>&1
  assert_eq "a copy of the original" "$(cat "$SB/original.json")" "$(cat "$SB/codex/hooks.json.iwork-backup")"
  assert_eq "the other tool's entries and keys are untouched, and iwork's are added" "other-tool register,other-tool done,keep=me,ev=PermissionRequest,PostToolUse,SessionEnd,SessionStart,Stop,UserPromptSubmit,iwork=6" "$(python3 - "$SB/codex/hooks.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
h = d["hooks"]
other = [e["hooks"][0]["command"] for ev in ("SessionStart", "Stop") for e in h[ev] if "other-tool" in e["hooks"][0]["command"]]
mine = sum(1 for ev in h.values() for e in ev for x in e["hooks"] if "--hook --agent codex" in x["command"])
print(",".join(other), "keep=" + d["other"]["keep"], "ev=" + ",".join(sorted(h)), "iwork=%d" % mine, sep=",", end="")
PY
)"
  assert_eq "SessionStart keeps the other tool's matcher" "startup|resume|clear" "$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["hooks"]["SessionStart"][0]["matcher"], end="")' "$SB/codex/hooks.json")"

  cp "$SB/codex/hooks.json" "$SB/after-first.json"
  iw install-hooks --agent codex "$SB/codex/hooks.json" >/dev/null 2>&1
  assert_eq "a second run changes nothing" "$(cat "$SB/after-first.json")" "$(cat "$SB/codex/hooks.json")"
  assert_eq "and the backup is still the original" "$(cat "$SB/original.json")" "$(cat "$SB/codex/hooks.json.iwork-backup")"
  assert_fails "an unknown harness is refused" iw install-hooks --agent gemini "$SB/x.json"
}

test_setup_on_an_empty_machine_and_again() {
  command -v python3 >/dev/null 2>&1 || { printf '    skip (no python3)\n'; return 0; }
  rm -f "$SB/config"
  mkdir -p "$SB_HOME/.claude" "$SB_HOME/.codex"
  printf '%s\n' '{"model":"opus","statusLine":{"type":"command","command":"my-status"},"permissions":{"allow":["Bash(ls)"]}}' > "$SB_HOME/.claude/settings.json"
  printf '%s\n' '{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"other-tool register"}]}],"PostToolUse":[{"hooks":[{"type":"command","command":"other-tool working"}]}]}}' > "$SB_HOME/.codex/hooks.json"
  local claude_before="" out=""
  claude_before="$(cat "$SB_HOME/.claude/settings.json")"

  out="$(iw setup --yes --skip login 2>&1)"
  assert_eq "setup succeeds" "0" "$?"
  assert_file "the config is written" "$SB/config"
  assert_grep "with the repo dir" "IWORK_REPO_DIR=" "$SB/config"
  assert_contains "the server is reported" "running at $SB_SERVER_URL" "$out"
  assert_contains "claude is hooked" "hooks:    claude, codex" "$out"
  assert_contains "the panel is linked" "panel:    $SB_SERVER_URL" "$out"
  assert_contains "migration state is reported" "migrate:  nothing to move in" "$out"
  assert_grep "claude's settings carry the hook" "iwork --hook" "$SB_HOME/.claude/settings.json"
  assert_eq "claude's other settings are as they were" "opus,my-status,Bash(ls)" "$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print(d["model"], d["statusLine"]["command"], d["permissions"]["allow"][0], sep=",", end="")' "$SB_HOME/.claude/settings.json")"
  assert_file "the original claude settings were kept" "$SB_HOME/.claude/settings.json.iwork-backup"
  assert_eq "and are what they were" "$claude_before" "$(cat "$SB_HOME/.claude/settings.json.iwork-backup")"
  assert_grep "codex has iwork's entries" "hook --agent codex" "$SB_HOME/.codex/hooks.json"
  assert_grep "and the other tool's survive" "other-tool working" "$SB_HOME/.codex/hooks.json"
  assert_file "with a backup" "$SB_HOME/.codex/hooks.json.iwork-backup"

  local sums_before="" sums_after=""
  sums_before="$(cksum "$SB/config" "$SB_HOME/.claude/settings.json" "$SB_HOME/.codex/hooks.json")"
  out="$(iw setup --yes --skip login 2>&1)"
  assert_eq "a second run succeeds" "0" "$?"
  sums_after="$(cksum "$SB/config" "$SB_HOME/.claude/settings.json" "$SB_HOME/.codex/hooks.json")"
  assert_eq "and changes nothing" "$sums_before" "$sums_after"
  assert_contains "it reports what is in place" "config:   in place" "$out"
  assert_contains "claude's hooks" "claude:   hooks in place" "$out"
  assert_contains "codex's hooks" "codex:    hooks in place" "$out"
  assert_no_grep_str "and offers nothing" "Will add" "$out"
}

test_setup_installs_the_login_service_once() {
  printf '#!/bin/sh\nexit 0\n' > "$SB/okctl"
  chmod +x "$SB/okctl"
  local out=""
  out="$(WANT_LAUNCHCTL="$SB/okctl" WANT_SYSTEMCTL="$SB/okctl" iw setup --yes --skip claude --skip codex 2>&1)"
  assert_eq "setup succeeds" "0" "$?"
  assert_contains "it says what it installs" "does not start at login" "$out"
  assert_contains "and that it did" "starts at login" "$out"
  out="$(WANT_LAUNCHCTL="$SB/okctl" WANT_SYSTEMCTL="$SB/okctl" iw setup --yes --skip claude --skip codex 2>&1)"
  assert_contains "the second run only reports it" "login:    iworkd starts at login" "$out"
  assert_no_grep_str "and installs nothing" "Installed" "$out"
}

test_setup_without_a_server_binary_or_go_says_so() {
  local out="" rc=0 shortpath="$SB/bin:/usr/bin:/bin"
  PATH="$shortpath" command -v go >/dev/null 2>&1 && { printf '    skip (go is in the base PATH)\n'; return 0; }
  out="$(PATH="$shortpath" WANT_SERVER_URL=http://127.0.0.1:9 WANT_SERVER_BIN="$SB/no-such-iworkd" iw setup --yes --skip claude --skip codex 2>&1)" || rc=$?
  assert_eq "setup reports it is unfinished" "1" "$rc"
  assert_contains "Go is named as what is missing" "needs Go" "$out"
  assert_contains "with where to get it" "go.dev/dl" "$out"
}

test_setup_skips_a_harness_that_is_not_installed() {
  rm -f "$SB/bin/codex"
  local out=""
  out="$(PATH="$SB/bin:/usr/bin:/bin" iw setup --yes --skip login --skip claude 2>&1)"
  assert_contains "it says so" "codex:    not installed here" "$out"
  assert_no_file "and creates nothing" "$SB_HOME/.codex"
}

# --- runner -------------------------------------------------------------------

echo "iwork tests  ($IWORK_SRC)"
echo ""

# An interrupted run leaves no sandbox server or tmux server behind.
cleanup_on_exit() {
  stop_watchdog
  if [[ -n "$SB" ]]; then
    stop_autostarted_iworkd
    stop_iworkd
    tmux_kill_server
  fi
  [[ -n "$IWORKD_DIR" ]] && rm -rf "$IWORKD_DIR"
  return 0
}
trap cleanup_on_exit EXIT
start_watchdog

for t in $(declare -F | awk '{print $3}' | grep '^test_'); do
  run_test "$t"
done

stop_watchdog
echo ""
if (( FAIL > 0 )); then
  echo "FAILED: $FAIL assertion(s), $PASS passed"
  echo ""
  printf '%s\n' "${FAILED_TESTS[@]}"
  exit 1
fi
echo "OK: $PASS assertions passed"
