package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// A server is one machine running iworkd. Its identity is a UUID it makes on
// first start and keeps in a file next to its state, not the hostname (which
// changes) or a hardware id (which VMs share or lack). The hardware id is kept
// only as a hash, to recognise the machine when that file is lost: a reinstall
// then reclaims its old row instead of appearing as a new machine.

type identityFile struct {
	ID string `json:"id"`
}

type ServerInfo struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Hostname      string `json:"hostname"`
	OSUser        string `json:"os_user"`
	Platform      string `json:"platform"`
	Version       string `json:"version"`
	SchemaVersion int    `json:"schema_version"`
	PanelURL      string `json:"panel_url"`
	CreatedAt     string `json:"created_at"`
	LastSeenAt    string `json:"last_seen_at"`
	Online        bool   `json:"online"`
	Self          bool   `json:"self"`
}

// A server not heard from for this long is shown as offline, and the
// sessions it reported are shown as unknown rather than live.
const offlineAfter = 3 * time.Minute

var ioregUUID = regexp.MustCompile(`"IOPlatformUUID" = "([^"]+)"`)

func hardwareID() string {
	switch runtime.GOOS {
	case "darwin":
		out, err := exec.Command("ioreg", "-rd1", "-c", "IOPlatformExpertDevice").Output()
		if err == nil {
			if m := ioregUUID.FindSubmatch(out); m != nil {
				return string(m[1])
			}
		}
	case "linux":
		for _, p := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
			if b, err := os.ReadFile(p); err == nil && len(strings.TrimSpace(string(b))) > 0 {
				return strings.TrimSpace(string(b))
			}
		}
	}
	return ""
}

func fingerprint() string {
	id := hardwareID()
	if id == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("iwork-server:" + id))
	return hex.EncodeToString(sum[:])
}

func machineName(hostname string) string {
	if runtime.GOOS == "darwin" {
		if out, err := exec.Command("scutil", "--get", "ComputerName").Output(); err == nil {
			if n := strings.TrimSpace(string(out)); n != "" {
				return n
			}
		}
	}
	return hostname
}

// Register makes sure this machine has a row, recording who and what it is
// now, and sets s.Self. stateDir holds the identity file.
func (s *Store) Register(ctx context.Context, stateDir, panelURL string) (ServerInfo, error) {
	host, _ := os.Hostname()
	if i := strings.IndexByte(host, '.'); i > 0 {
		host = host[:i]
	}
	username := ""
	if u, err := user.Current(); err == nil {
		username = u.Username
	}
	fp := fingerprint()
	idPath := filepath.Join(stateDir, "server.json")

	var id string
	if b, err := os.ReadFile(idPath); err == nil {
		var f identityFile
		if json.Unmarshal(b, &f) == nil {
			id = f.ID
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return ServerInfo{}, err
	}
	// An identity file copied from another machine names that machine's row.
	if id != "" && fp != "" {
		var stored string
		_ = s.db.QueryRowContext(ctx, `SELECT coalesce(fingerprint, '') FROM servers WHERE id = ?`, id).Scan(&stored)
		if stored != "" && stored != fp {
			id = ""
		}
	}
	if id == "" && fp != "" {
		_ = s.db.QueryRowContext(ctx, `SELECT id FROM servers WHERE fingerprint = ?`, fp).Scan(&id)
	}
	if id == "" {
		id = newID()
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return ServerInfo{}, err
	}
	b, _ := json.Marshal(identityFile{ID: id})
	if err := os.WriteFile(idPath, append(b, '\n'), 0o600); err != nil {
		return ServerInfo{}, err
	}

	now := s.at()
	schema := s.SchemaVersion(ctx)
	err := s.tx(ctx, func(tx *sql.Tx) error {
		// A fingerprint belongs to one machine; if another row holds it (an
		// identity file copied from elsewhere), this row does not claim it.
		var holder string
		_ = tx.QueryRowContext(ctx, `SELECT id FROM servers WHERE fingerprint = ?`, fp).Scan(&holder)
		fpValue := nullable(fp)
		if holder != "" && holder != id {
			fpValue = nil
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO servers(id, name, hostname, fingerprint, os_user, platform, version, schema_version, panel_url, created_at, last_seen_at)
			VALUES(?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(id) DO UPDATE SET hostname = excluded.hostname, fingerprint = coalesce(excluded.fingerprint, servers.fingerprint),
				os_user = excluded.os_user, platform = excluded.platform, version = excluded.version,
				schema_version = excluded.schema_version, panel_url = excluded.panel_url, last_seen_at = excluded.last_seen_at`,
			id, machineName(host), host, fpValue, username, runtime.GOOS+"/"+runtime.GOARCH, version, schema, nullable(panelURL), now, now)
		if err != nil {
			return err
		}
		s.Self = id
		return s.change(ctx, tx, "server", "", "")
	})
	if err != nil {
		return ServerInfo{}, err
	}
	return s.Server(ctx, id)
}

func (s *Store) Heartbeat(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE servers SET last_seen_at = ? WHERE id = ?`, s.at(), s.Self)
	return err
}

func (s *Store) RenameServer(ctx context.Context, id, name string) error {
	name = oneline(name)
	if name == "" {
		return invalidf("a server needs a name")
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE servers SET name = ? WHERE id = ?`, name, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return s.change(ctx, tx, "server", "", "")
	})
}

func (s *Store) scanServer(row interface{ Scan(...any) error }) (ServerInfo, error) {
	var si ServerInfo
	var panel sql.NullString
	err := row.Scan(&si.ID, &si.Name, &si.Hostname, &si.OSUser, &si.Platform, &si.Version, &si.SchemaVersion, &panel, &si.CreatedAt, &si.LastSeenAt)
	si.PanelURL = panel.String
	si.Self = si.ID == s.Self
	si.Online = s.serverOnline(si.ID, si.LastSeenAt)
	return si, err
}

const serverCols = `id, name, hostname, os_user, platform, version, schema_version, panel_url, created_at, last_seen_at`

func (s *Store) Server(ctx context.Context, id string) (ServerInfo, error) {
	si, err := s.scanServer(s.db.QueryRowContext(ctx, `SELECT `+serverCols+` FROM servers WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return si, ErrNotFound
	}
	return si, err
}

func (s *Store) Servers(ctx context.Context) ([]ServerInfo, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+serverCols+` FROM servers ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ServerInfo
	for rows.Next() {
		si, err := s.scanServer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, si)
	}
	return out, rows.Err()
}

// Reap ends this server's sessions whose process is gone. Only this machine can
// check its own pids, and once ended here every machine sees it.
func (s *Store) Reap(ctx context.Context) (int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, pid, state_at, coalesce(pane, '') FROM sessions WHERE server_id = ? AND ended_at IS NULL AND pid IS NOT NULL`, s.Self)
	if err != nil {
		return 0, err
	}
	type dead struct{ id string }
	var gone []dead
	for rows.Next() {
		var id, at, pane string
		var pid int
		if err := rows.Scan(&id, &pid, &at, &pane); err != nil {
			rows.Close()
			return 0, err
		}
		// A held agent's Claude may come and go; its holder is the agent.
		if pane == heldPane && s.heldAlive != nil && s.heldAlive(id) {
			continue
		}
		if !sessionAlive(pid, at) {
			gone = append(gone, dead{id})
		}
	}
	rows.Close()
	for _, d := range gone {
		if err := s.EndSession(ctx, d.id, "gone"); err != nil && !errors.Is(err, ErrNotFound) {
			return 0, err
		}
	}
	return len(gone), nil
}

// Background keeps this server's row fresh, ends sessions whose process died,
// opens todo gates whose time has come, records the branches of the task
// folders here and syncs PRs when set up to, and turns
// the changes table into events for this server's panel. It returns
// an error when another machine has upgraded the shared database past what
// this binary can read; the caller stops serving.
func (s *Store) Background(ctx context.Context) error {
	var last int64
	_ = s.db.QueryRowContext(ctx, `SELECT coalesce(max(id), 0) FROM changes`).Scan(&last)
	beat := time.NewTicker(time.Minute)
	reap := time.NewTicker(30 * time.Second)
	poll := time.NewTicker(time.Second)
	prune := time.NewTicker(time.Hour)
	defer beat.Stop()
	defer reap.Stop()
	defer poll.Stop()
	defer prune.Stop()
	go s.syncLoop(ctx)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-beat.C:
			_ = s.Heartbeat(ctx)
			_, _ = s.OpenDueGates(ctx)
			if err := s.schemaReadable(ctx); err != nil {
				return err
			}
		case <-reap.C:
			_, _ = s.Reap(ctx)
		case <-prune.C:
			_, _ = s.db.ExecContext(ctx, `DELETE FROM changes WHERE at < ?`, s.now().Add(-24*time.Hour).UTC().Format(time.RFC3339))
			s.PruneSearchLog(ctx)
			s.PruneBriefs(ctx)
		case <-poll.C:
			last = s.pollChanges(ctx, last)
		}
	}
}

// schemaReadable re-checks, while running, what migrateDB checks at open.
func (s *Store) schemaReadable(ctx context.Context) error {
	need, err := minReaderSchema(ctx, s.db)
	if err != nil || need <= s.known {
		return nil
	}
	return fmt.Errorf("%w: another machine upgraded the database, which now needs iwork that knows schema v%d; this one knows up to v%d. Update iwork on this machine", ErrSchemaTooNew, need, s.known)
}

func (s *Store) pollChanges(ctx context.Context, after int64) int64 {
	rows, err := s.db.QueryContext(ctx, `SELECT id, kind, coalesce(project_id, ''), coalesce(task_id, ''), at FROM changes WHERE id > ? ORDER BY id LIMIT 500`, after)
	if err != nil {
		return after
	}
	defer rows.Close()
	for rows.Next() {
		var e Event
		var id int64
		if rows.Scan(&id, &e.Kind, &e.Project, &e.Task, &e.At) == nil {
			s.events.Publish(e)
			after = id
		}
	}
	return after
}
