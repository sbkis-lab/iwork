package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// BulkFailure is one selected item the action did not apply to; the rest of
// the selection went through.
type BulkFailure struct {
	ID     int64  `json:"id"`
	Handle string `json:"handle,omitempty"`
	Reason string `json:"reason"`
}

// BulkDone is an item the action applied to, for the actions that report
// each one.
type BulkDone struct {
	ID     int64  `json:"id"`
	Handle string `json:"handle"`
	Note   string `json:"note,omitempty"`
}

type BulkResult struct {
	Applied int           `json:"applied"`
	Done    []BulkDone    `json:"done,omitempty"`
	Failed  []BulkFailure `json:"failed"`
	Summary string        `json:"summary"`
}

func (r *BulkResult) fail(id int64, handle string, err error) {
	r.Failed = append(r.Failed, BulkFailure{ID: id, Handle: handle, Reason: storeMessage(err)})
}

func (r *BulkResult) done(d Todo, note string) {
	r.Applied++
	r.Done = append(r.Done, BulkDone{ID: d.ID, Handle: d.Handle, Note: note})
}

// summarize words the outcome for the operator: what went through, then up to
// three that did not, with why.
func (r *BulkResult) summarize(did string) {
	var b strings.Builder
	fmt.Fprintf(&b, "%d %s", r.Applied, did)
	if len(r.Failed) > 0 {
		fmt.Fprintf(&b, "; %d not", len(r.Failed))
		for i, f := range r.Failed {
			if i == 3 {
				b.WriteString(" ...")
				break
			}
			name := f.Handle
			if name == "" {
				name = fmt.Sprintf("#%d", f.ID)
			}
			sep := ": "
			if i > 0 {
				sep = ", "
			}
			if strings.HasPrefix(f.Reason, name+" ") {
				b.WriteString(sep + f.Reason)
			} else {
				b.WriteString(sep + name + " (" + f.Reason + ")")
			}
		}
	}
	r.Summary = b.String()
}

func uniqueIDs(ids []int64) []int64 {
	seen := map[int64]bool{}
	var out []int64
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// BulkTodos applies one action to many todos in a single transaction: done,
// drop, reopen, queue, unqueue, kind (arg: the kind, or unsorted) or gate
// (arg: a condition as --after takes it, empty to clear). Each todo is checked
// as the single-todo action would; one that is refused is reported and the
// others still go through.
func (s *Store) BulkTodos(ctx context.Context, ids []int64, action, arg string) (BulkResult, error) {
	var kind string
	var gate TodoGate
	var did string
	var err error
	switch action {
	case "done":
		did = "done"
	case "drop":
		did = "dropped"
	case "reopen":
		did = "reopened"
	case "queue":
		did = "queued"
	case "unqueue":
		did = "unqueued"
	case "kind":
		if kind, err = todoKind(arg); err == nil {
			did = "set to " + kind
			if kind == "" {
				did = "set to unsorted"
			}
		}
	case "gate":
		did = "now waiting"
		if after := oneline(arg); after != "" {
			gate, err = s.gateFor(ctx, after, "")
		} else {
			did = "no longer waiting"
		}
	default:
		err = invalidf("the action is done, drop, reopen, queue, unqueue, kind or gate")
	}
	if err != nil {
		return BulkResult{}, err
	}
	if ids = uniqueIDs(ids); len(ids) == 0 {
		return BulkResult{}, invalidf("nothing is selected")
	}

	res := BulkResult{Failed: []BulkFailure{}}
	var todos []Todo
	for _, id := range ids {
		t, err := s.TodoByID(ctx, id)
		if err == ErrNotFound {
			res.fail(id, "", fmt.Errorf("it no longer exists"))
			continue
		}
		if err != nil {
			return BulkResult{}, err
		}
		todos = append(todos, t)
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		for _, t := range todos {
			var refused error
			var apply func() error
			switch action {
			case "done", "drop":
				status := map[string]string{"done": "done", "drop": "dropped"}[action]
				if t.Status != "open" {
					refused = invalidf("it is %s", t.Status)
				}
				apply = func() error { return s.setStatusTx(ctx, tx, t, status, "", "") }
			case "reopen":
				if t.Status == "open" {
					refused = invalidf("it is open already")
				}
				apply = func() error { return s.setStatusTx(ctx, tx, t, "open", "", "") }
			case "queue", "unqueue":
				queued := action == "queue"
				skip, err := queueCheck(t, queued)
				if refused = err; skip {
					refused = invalidf("it is %s", t.Status)
				}
				apply = func() error { return s.setQueuedTx(ctx, tx, t, queued) }
			case "kind":
				apply = func() error { return s.setKindTx(ctx, tx, t, kind) }
			case "gate":
				refused = gateCheck(t, gate)
				apply = func() error { return s.setGateTx(ctx, tx, t, gate) }
			}
			if refused != nil {
				res.fail(t.ID, t.Handle, refused)
				continue
			}
			if err := apply(); err != nil {
				return err
			}
			res.Applied++
		}
		return nil
	})
	if err != nil {
		return BulkResult{}, err
	}
	if gate.Kind != "" && res.Applied > 0 {
		if _, err := s.OpenDueGates(ctx); err != nil {
			return BulkResult{}, err
		}
	}
	res.summarize(did)
	return res, nil
}

// BulkRevoke withdraws many log entries for one reason, in a single
// transaction; one that is not active any more is reported and skipped.
func (s *Store) BulkRevoke(ctx context.Context, ids []int64, reason, by string) (BulkResult, error) {
	if oneline(reason) == "" {
		return BulkResult{}, invalidf("say why they are revoked; the reason is what agents and you will see later")
	}
	if ids = uniqueIDs(ids); len(ids) == 0 {
		return BulkResult{}, invalidf("nothing is selected")
	}
	res := BulkResult{Failed: []BulkFailure{}}
	var entries []LogEntry
	for _, id := range ids {
		e, err := s.LogEntryByID(ctx, id)
		if err == ErrNotFound {
			res.fail(id, "", fmt.Errorf("it no longer exists"))
			continue
		}
		if err != nil {
			return BulkResult{}, err
		}
		if e.Status != "active" {
			res.fail(id, e.Ref(), inactiveError(e))
			continue
		}
		entries = append(entries, e)
	}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		for _, e := range entries {
			if err := s.revokeLogTx(ctx, tx, e, reason, by); errors.Is(err, ErrConflict) {
				res.fail(e.ID, e.Ref(), err)
				continue
			} else if err != nil {
				return err
			}
			res.Applied++
		}
		return nil
	})
	if err != nil {
		return BulkResult{}, err
	}
	res.summarize("revoked")
	return res, nil
}
