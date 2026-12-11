package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var version = "dev"

// buildID names the sources a binary was built from. 'iwork server build'
// sets it with -ldflags; a running server that reports another one than the
// binary on disk is older than it.
var buildID = ""

func usage() {
	fmt.Fprint(os.Stderr, `iworkd — the iwork server and control panel, one per machine.

Usage:
  iworkd serve  --db <file> [--addr 127.0.0.1:7420] [--state-dir <d>] [--token <t>]
                [--projects-dir <d>] [--tasks-dir <d>] [--repo-dir <d>] [--claude-dir <d>] [--codex-dir <d>] [--context-windows <m=n,...>]
                [--iwork <path>] [--allow-spawn] [--min-client-api N]
                [--pr-sync on|off] [--pr-sync-interval 90s] [--pr-sync-days 10] [--gh <path>]
                [--claude <path>] [--assistant-dir <d>] [--assistant-model claude-sonnet-5-5] [--assistant-tools <list>]
                [--assistant-turn-limit 10m]
  iworkd import --db <file> --projects-dir <d> [--tasks-dir <d>] [--project <p>]...
                [--dry-run] [--write-markers]
  iworkd verify --db <file> --projects-dir <d> [--tasks-dir <d>] [--project <p>]...
  iworkd export --db <file> --out <dir> [--project <p>]...
  iworkd version
  iworkd assistant-guard     the assistant's PreToolUse hook (run by Claude Code)

'iwork server' and 'iwork migrate' run these with the paths from the iwork
config. The token can also come from IWORK_SERVER_TOKEN.
`)
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

var allowNetworkFS = os.Getenv("IWORKD_ALLOW_NETWORK_FS") == "1"

func defaultStateDir() string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "iwork")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "iwork")
}

// openRegistered opens the database and registers this machine in it, so
// every row this process writes says which server wrote it.
func openRegistered(path, stateDir, panelURL string) (*Store, error) {
	s, err := openDB(path, true)
	if err != nil {
		return nil, err
	}
	if _, err := s.Register(context.Background(), expandHome(stateDir), panelURL); err != nil {
		s.Close()
		return nil, fmt.Errorf("registering this machine: %w", err)
	}
	return s, nil
}

// openDB opens the database, creating or upgrading it if migrate is set;
// otherwise it must exist at the schema this binary knows.
func openDB(path string, migrate bool) (*Store, error) {
	if path == "" {
		return nil, errors.New("--db is required")
	}
	if !migrate {
		if _, err := os.Stat(path); err != nil {
			return nil, fmt.Errorf("no database at %s: %w", path, err)
		}
	} else if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// The file may be a link onto a mount; judge where it really lives.
	real := filepath.Dir(path)
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		real = filepath.Dir(resolved)
	}
	if fsType, network := networkFilesystem(real); network && !allowNetworkFS {
		return nil, fmt.Errorf("%s is on a network filesystem (%s). SQLite's locking does not work there, and several machines writing one file over it corrupts it. "+
			"Run iworkd on the machine that has the disk and point IWORK_SERVER_URL at it instead (docs/server.md). IWORKD_ALLOW_NETWORK_FS=1 overrides this", path, fsType)
	}
	var s *Store
	var err error
	if migrate {
		s, err = OpenStore(path, nil)
	} else {
		s, err = OpenStoreAsIs(path)
	}
	if err != nil {
		return nil, err
	}
	if m := s.Migration; m.To != m.From {
		if m.From == 0 {
			fmt.Fprintf(os.Stderr, "iworkd: created %s at schema v%d\n", path, m.To)
		} else {
			fmt.Fprintf(os.Stderr, "iworkd: upgraded %s from schema v%d to v%d (the old file is kept at %s)\n", path, m.From, m.To, m.Backup)
		}
	}
	return s, nil
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func onOff(v string) (bool, error) {
	switch strings.ToLower(v) {
	case "on", "1", "yes", "true":
		return true, nil
	case "off", "0", "no", "false":
		return false, nil
	}
	return false, fmt.Errorf("on or off, not %q", v)
}

// parseInterval takes a Go duration (90s, 5m) or a number of seconds.
func parseInterval(v string) (time.Duration, error) {
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return time.Duration(n) * time.Second, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("a duration such as 90s or 5m, not %q", v)
	}
	return d, nil
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = cmdServe(os.Args[2:])
	case "import":
		err = cmdImport(os.Args[2:])
	case "verify":
		err = cmdVerify(os.Args[2:])
	case "export":
		err = cmdExport(os.Args[2:])
	case "hold":
		err = cmdHold(os.Args[2:])
	case "assistant-guard":
		os.Exit(cmdAssistantGuard(os.Stdin, os.Stderr))
	case "version", "--version":
		fmt.Println(version)
	case "-h", "--help", "help":
		usage()
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "iworkd:", err)
		os.Exit(1)
	}
}

func cmdServe(args []string) error {
	forgetCaller()
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	db := fs.String("db", "", "SQLite database file")
	addr := fs.String("addr", "127.0.0.1:7420", "listen address")
	addrFile := fs.String("addr-file", "", "write the address actually bound to this file (for port 0)")
	token := fs.String("token", os.Getenv("IWORK_SERVER_TOKEN"), "bearer token required by the API and UI")
	projectsDir := fs.String("projects-dir", "", "local project workspaces, for Claude memory lookup")
	tasksDir := fs.String("tasks-dir", "", "task folders, to tell live tasks from closed ones")
	repoDir := fs.String("repo-dir", "", "IWORK_REPO_DIR: the repositories, which the assistant may read")
	claudeDir := fs.String("claude-dir", "~/.claude/projects", "Claude Code's per-directory state")
	codexDir := fs.String("codex-dir", "~/.codex/sessions", "Codex's session files")
	contextWindows := fs.String("context-windows", os.Getenv("IWORK_CONTEXT_WINDOWS"), "model context sizes overriding the built-in ones: model=tokens,model=tokens")
	iworkBin := fs.String("iwork", "", "the iwork CLI, used to start tasks from the UI")
	allowSpawn := fs.Bool("allow-spawn", false, "let the UI start tasks by running iwork on this machine")
	minClient := fs.Int("min-client-api", 1, "refuse iwork CLIs that speak an older API than this")
	stateDir := fs.String("state-dir", defaultStateDir(), "where this machine's identity file lives")
	prSync := fs.String("pr-sync", "on", "sync this machine's gh account's pull requests from GitHub (on or off)")
	prInterval := fs.String("pr-sync-interval", "90s", "how often to sync pull requests (at least 30s)")
	prDays := fs.Int("pr-sync-days", 10, "sync the pull requests opened in this many recent days")
	ghBin := fs.String("gh", envOr("IWORK_GH", "gh"), "the gh binary the PR sync runs")
	claudeBin := fs.String("claude", envOr("IWORK_CLAUDE", "claude"), "the claude binary the assistant on Now runs")
	assistantDir := fs.String("assistant-dir", "", "the assistant's folder (default <state-dir>/assistant)")
	assistantModel := fs.String("assistant-model", envOr("IWORK_ASSISTANT_MODEL", defaultAssistantModel), "the model the assistant runs on by default; the panel also offers the other current models")
	assistantToolList := fs.String("assistant-tools", os.Getenv("IWORK_ASSISTANT_TOOLS"), "the assistant's allowlist, in Claude Code's permission syntax (+ adds to the default)")
	turnLimit := fs.String("assistant-turn-limit", "10m", "how long one assistant turn may run")
	_ = fs.Parse(args)

	syncOn, err := onOff(*prSync)
	if err != nil {
		return fmt.Errorf("--pr-sync: %w", err)
	}
	interval, err := parseInterval(*prInterval)
	if err != nil {
		return fmt.Errorf("--pr-sync-interval: %w", err)
	}
	limit, err := parseInterval(*turnLimit)
	if err != nil {
		return fmt.Errorf("--assistant-turn-limit: %w", err)
	}

	host := *addr
	if h, _, err := net.SplitHostPort(*addr); err == nil {
		host = h
	}
	if *token == "" && host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return errors.New("refusing to listen beyond localhost without a token (--token or IWORK_SERVER_TOKEN)")
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	store, err := openRegistered(expandHome(*db), *stateDir, "http://"+ln.Addr().String())
	if err != nil {
		ln.Close()
		return err
	}
	defer store.Close()
	store.ConfigurePRSync(PRSyncConfig{On: syncOn, Interval: interval, Days: *prDays, GH: *ghBin})
	if *addrFile != "" {
		if err := os.WriteFile(*addrFile, []byte(ln.Addr().String()+"\n"), 0o600); err != nil {
			return err
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	fatal := make(chan error, 1)
	go func() {
		if err := store.Background(ctx); err != nil {
			fatal <- err
			cancel()
		}
	}()
	_, _ = store.Reap(ctx)
	assistantCfg := AssistantConfig{Claude: findClaude(*claudeBin), Dir: expandHome(*assistantDir), Model: *assistantModel,
		Allow: assistantTools(*assistantToolList), TurnLimit: limit, ServerURL: "http://" + ln.Addr().String(),
		Roots: nonEmpty(expandHome(*tasksDir), expandHome(*projectsDir), expandHome(*repoDir)), RepoDir: expandHome(*repoDir)}
	if assistantCfg.Dir == "" {
		assistantCfg.Dir = filepath.Join(expandHome(*stateDir), "assistant")
	}
	if self, err := os.Executable(); err == nil {
		assistantCfg.Guard = self
	}
	if err := prepareAssistantDir(assistantCfg.Dir, store.Self, expandHome(*tasksDir), expandHome(*projectsDir)); err != nil {
		fmt.Fprintln(os.Stderr, "iworkd: the assistant is off:", err)
		assistantCfg.Dir = ""
	}
	classifierCfg := ClassifierConfig{Claude: assistantCfg.Claude, Dir: filepath.Join(expandHome(*stateDir), "classifier")}
	if err := prepareClassifierDir(classifierCfg.Dir, expandHome(*tasksDir), expandHome(*projectsDir)); err != nil {
		fmt.Fprintln(os.Stderr, "iworkd: finished turns are not classified:", err)
		classifierCfg.Dir = ""
	}
	handler := NewServer(store, ServeConfig{
		Token: *token, TasksDir: expandHome(*tasksDir), ProjectsDir: expandHome(*projectsDir),
		ClaudeDir: expandHome(*claudeDir), CodexDir: expandHome(*codexDir), ContextWindows: *contextWindows, IworkBin: *iworkBin, AllowSpawn: *allowSpawn, MinClientAPI: *minClient,
		Assistant: assistantCfg, Classifier: classifierCfg, ReviewDir: filepath.Join(expandHome(*stateDir), "code-reviews"),
		LookDir: filepath.Join(expandHome(*stateDir), "look"), HeldDir: heldDir(expandHome(*stateDir)), UploadDir: filepath.Join(expandHome(*stateDir), "uploads"),
	})
	// Requests do not inherit ctx, so a signal lets in-flight writes finish.
	// Open event streams would hold Shutdown until its timeout; they end as it starts.
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	srv.RegisterOnShutdown(handler.EndStreams)
	go handler.catchUpTurns(handler.streams)
	go handler.reviewLoop(handler.streams)
	go handler.codeReviewLoop(handler.streams)
	go handler.warmReviews(ctx)
	handler.followHeld()
	handler.forgetUploadsDaily()
	handler.watchAccounts()
	go handler.retryHeldLoop(handler.streams)
	go handler.watchTranscripts(handler.streams)

	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	fmt.Fprintf(os.Stderr, "iworkd %s listening on http://%s (db %s, server %s)\n", version, ln.Addr(), *db, shortID(store.Self))
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	// The store closes only after in-flight writes have finished, and after
	// the assistant's turns have been stopped and recorded.
	<-done
	handler.assistant.Shutdown(8 * time.Second)
	handler.endReviews(5 * time.Second)
	select {
	case err := <-fatal:
		return err
	default:
		return nil
	}
}

func cmdImport(args []string) error {
	fs := flag.NewFlagSet("import", flag.ExitOnError)
	db := fs.String("db", "", "SQLite database file")
	projectsDir := fs.String("projects-dir", "", "IWORK_PROJECTS_DIR to read")
	tasksDir := fs.String("tasks-dir", "", "IWORK_TASKS_DIR: task folders to register, and files left in them")
	dry := fs.Bool("dry-run", false, "report what would be imported and change nothing")
	markers := fs.Bool("write-markers", false, "write .iwork/ markers into the project and task folders")
	stateDir := fs.String("state-dir", defaultStateDir(), "where this machine's identity file lives")
	var only multiFlag
	fs.Var(&only, "project", "import only this project (repeatable)")
	_ = fs.Parse(args)
	path := expandHome(*db)
	if *dry {
		tmp, err := os.MkdirTemp("", "iwork-dry-run-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		if path, err = dryRunCopy(path, tmp); err != nil {
			return err
		}
	}
	store, err := openRegistered(path, *stateDir, "")
	if err != nil {
		return err
	}
	defer store.Close()
	reports, err := Import(context.Background(), store, ImportOptions{
		ProjectsDir: expandHome(*projectsDir), TasksDir: expandHome(*tasksDir), Only: only, DryRun: *dry, WriteMarkers: *markers && !*dry,
	})
	printImport(reports, *dry)
	return err
}

// dryRunCopy is the database a dry run may create, upgrade and write to: a
// copy of the real one in dir, or a new one there when there is none yet.
func dryRunCopy(path, dir string) (string, error) {
	out := filepath.Join(dir, "iwork.db")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return out, nil
	} else if err != nil {
		return "", err
	}
	escaped := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(path)
	db, err := sql.Open("sqlite", "file:"+escaped+"?mode=ro&_pragma=busy_timeout(10000)")
	if err != nil {
		return "", err
	}
	defer db.Close()
	if _, err := db.Exec(`VACUUM INTO ?`, out); err != nil {
		return "", fmt.Errorf("copying %s for the dry run: %w", path, err)
	}
	return out, nil
}

func printImport(reports []ImportReport, dry bool) {
	verb := "Imported"
	if dry {
		verb = "Would import (dry run, nothing written)"
	}
	fmt.Printf("%s:\n", verb)
	for _, r := range reports {
		created := ""
		if r.Created {
			created = " (new)"
		}
		fmt.Printf("  %s%s\n", r.Project, created)
		fmt.Printf("    log %d  todos %d new, %d updated  tasks %d  sessions %d  documents %d\n",
			r.Log, r.Todos, r.TodosUpdated, r.Tasks, r.Sessions, r.Docs)
		if r.DocsKept > 0 {
			fmt.Printf("    %d document(s) kept as they are in the database, which has newer edits\n", r.DocsKept)
		}
		for _, u := range r.Unparsed {
			fmt.Printf("    not understood, kept only in the archived original: %s\n", u)
		}
		for _, s := range r.Skipped {
			fmt.Printf("    skipped %s\n", s)
		}
	}
}

func cmdVerify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	db := fs.String("db", "", "SQLite database file")
	projectsDir := fs.String("projects-dir", "", "IWORK_PROJECTS_DIR to compare against")
	tasksDir := fs.String("tasks-dir", "", "IWORK_TASKS_DIR: the task folders whose files were imported")
	var only multiFlag
	fs.Var(&only, "project", "verify only this project (repeatable)")
	_ = fs.Parse(args)
	store, err := openDB(expandHome(*db), false)
	if err != nil {
		return err
	}
	defer store.Close()
	issues, checked, err := Verify(context.Background(), store, expandHome(*projectsDir), expandHome(*tasksDir), only)
	if err != nil {
		return err
	}
	for _, i := range issues {
		fmt.Printf("  %s/%s: %s\n", i.Project, i.Path, i.Problem)
	}
	if len(issues) > 0 {
		return fmt.Errorf("%d of %d files differ", len(issues), checked)
	}
	fmt.Printf("OK: %d files match the database\n", checked)
	return nil
}

func cmdExport(args []string) error {
	fs := flag.NewFlagSet("export", flag.ExitOnError)
	db := fs.String("db", "", "SQLite database file")
	out := fs.String("out", "", "directory to write (must be new or empty)")
	var only multiFlag
	fs.Var(&only, "project", "export only this project (repeatable)")
	_ = fs.Parse(args)
	if *out == "" {
		return errors.New("--out is required")
	}
	store, err := openDB(expandHome(*db), false)
	if err != nil {
		return err
	}
	defer store.Close()
	written, err := Export(context.Background(), store, expandHome(*out), only)
	for _, w := range written {
		fmt.Printf("  %s\n", w)
	}
	if err == nil {
		fmt.Printf("Exported %d project(s) to %s\n", len(written), *out)
	}
	return err
}
