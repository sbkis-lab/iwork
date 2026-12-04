package main

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

// briefTTL is how long a pending brief waits to be fetched: it is written the
// moment a task is started, so anything older was abandoned.
const briefTTL = 24 * time.Hour

// CreateBrief keeps a brief until the CLI starting its task fetches it.
func (s *Store) CreateBrief(ctx context.Context, text, by string) (string, error) {
	id := newID()
	_, err := s.db.ExecContext(ctx, `INSERT INTO pending_briefs(id, text, created_at, created_by) VALUES(?,?,?,?)`, id, text, s.at(), by)
	return id, err
}

// PendingBrief is a brief not yet stored as a task's. One already used is a
// conflict, not a second copy: the text lives in the task now.
func (s *Store) PendingBrief(ctx context.Context, id string) (string, error) {
	var text string
	var consumed sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT text, consumed_at FROM pending_briefs WHERE id = ?`, id).Scan(&text, &consumed)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if consumed.Valid {
		return "", conflictf("this brief was already stored as a task's brief")
	}
	return text, nil
}

// ConsumeBrief marks a brief used and drops its text.
func (s *Store) ConsumeBrief(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE pending_briefs SET consumed_at = ?, text = '' WHERE id = ? AND consumed_at IS NULL`, s.at(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		_, err := s.PendingBrief(ctx, id)
		return err
	}
	return nil
}

func (s *Store) DeleteBrief(ctx context.Context, id string) {
	_, _ = s.db.ExecContext(ctx, `DELETE FROM pending_briefs WHERE id = ?`, id)
}

func (s *Store) PruneBriefs(ctx context.Context) {
	cutoff := s.now().Add(-briefTTL).UTC().Format(time.RFC3339)
	_, _ = s.db.ExecContext(ctx, `DELETE FROM pending_briefs WHERE created_at < ?`, cutoff)
}

const briefMax = 1 << 20

// postBrief holds a brief for a task that is about to be started with
// 'iwork --brief-from <id>': the id is the reply.
func (s *Server) postBrief(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, briefMax))
	if err != nil || strings.TrimSpace(string(body)) == "" {
		writeText(w, http.StatusBadRequest, "send the brief as the request body, at most 1 MiB")
		return
	}
	id, err := s.store.CreateBrief(r.Context(), string(body), "api")
	if err != nil {
		fail(w, err, "brief")
		return
	}
	writeText(w, http.StatusCreated, id)
}

// getBrief is what 'iwork --brief-from' fetches. Reading does not use the
// brief up, so a start that fails before the task exists can be retried.
func (s *Server) getBrief(w http.ResponseWriter, r *http.Request) {
	text, err := s.store.PendingBrief(r.Context(), r.PathValue("id"))
	if err != nil {
		fail(w, err, "brief")
		return
	}
	writeText(w, http.StatusOK, text)
}

func (s *Server) consumeBrief(w http.ResponseWriter, r *http.Request) {
	if err := s.store.ConsumeBrief(r.Context(), r.PathValue("id")); err != nil {
		fail(w, err, "brief")
		return
	}
	writeText(w, http.StatusOK, "")
}
