package main

import (
	"context"
	"database/sql"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Notices are what someone else did on GitHub that the operator may want to
// hear of at once: found by the PR sync, shown by whichever browser has
// notifications turned on and the panel open. Every kind is recorded; the
// settings decide which are shown.

type Notice struct {
	ID    int64  `json:"id"`
	Kind  string `json:"kind"`
	Title string `json:"title"`
	Body  string `json:"body"`
	URL   string `json:"url"`
	// Login is whose notice it is, Key the event it tells of.
	Login string `json:"-"`
	Key   string `json:"-"`
}

// noticeSettings is the setting that shows each kind.
var noticeSettings = map[string]string{
	"approved":          settingNotifyApproved,
	"changes_requested": settingNotifyChanges,
	"commented":         settingNotifyComments,
	"review":            settingNotifyReview,
	"assigned":          settingNotifyAssigned,
}

const (
	// noticeNew is how old an event on a PR first seen now may be, and
	// noticeLate on a known one: after a pause the sync tells what is still
	// news, not history.
	noticeNew  = 24 * time.Hour
	noticeLate = 7 * 24 * time.Hour
	noticeKept = 30 * 24 * time.Hour
)

// prNotices are the notices in what a sync saw of a PR, against what was known
// of it. me are the operator's logins in lower case.
func prNotices(old PullRequest, known bool, p PullRequest, me, bots map[string]bool, now time.Time) []Notice {
	var out []Notice
	add := func(kind, login, by, at, title string) {
		t, err := time.Parse(time.RFC3339, at)
		if err != nil || now.Sub(t) > noticeLate || (!known && now.Sub(t) > noticeNew) {
			return
		}
		out = append(out, Notice{Kind: kind, Login: login, Title: title + " " + path.Base(p.Repo) + "#" + strconv.Itoa(p.Number), Body: p.Title, URL: p.URL,
			Key: strings.ToLower(strings.Join([]string{kind, p.Ref().String(), login, by, at}, " "))})
	}
	if me[strings.ToLower(p.Author)] {
		verb := map[string]string{"approved": "approved", "changes_requested": "requested changes on", "commented": "commented on"}
		for _, r := range p.Reviewers {
			was, _ := old.reviewer(r.Login)
			if verb[r.State] == "" || me[strings.ToLower(r.Login)] || r.isBot(bots) || (was.State == r.State && was.ReviewedAt == r.ReviewedAt) {
				continue
			}
			add(r.State, p.Author, r.Login, r.ReviewedAt, r.Login+" "+verb[r.State])
		}
		return out
	}
	if p.State != "open" {
		return nil
	}
	for login := range me {
		if p.WaitingFor(login) && !(old.WaitingFor(login) && old.RequestedAt(login) == p.RequestedAt(login)) {
			if a := p.ask("review", login); !me[strings.ToLower(a.By)] {
				title := "Your review is wanted on"
				if a.By != "" {
					title = a.By + " wants your review of"
				}
				at := p.RequestedAt(login)
				if known && old.Draft {
					// Asked while a draft: what is new is that it is ready.
					at = p.UpdatedAt
				}
				add("review", login, a.By, at, title)
			}
		}
		has := func(x PullRequest) bool {
			return slices.ContainsFunc(x.Assignees, func(l string) bool { return strings.EqualFold(l, login) })
		}
		if has(p) && !has(old) {
			if a := p.ask("assigned", login); !me[strings.ToLower(a.By)] {
				title := "You were assigned to"
				if a.By != "" {
					title = a.By + " assigned you to"
				}
				add("assigned", login, a.By, a.At, title)
			}
		}
	}
	return out
}

// addNotices records the notices not recorded yet.
func (s *Store) addNotices(ctx context.Context, tx *sql.Tx, ns []Notice) error {
	added := int64(0)
	for _, n := range ns {
		res, err := tx.ExecContext(ctx, `INSERT INTO notices(event_key, kind, login, title, body, url, created_at) VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT(event_key) DO NOTHING`,
			n.Key, n.Kind, n.Login, n.Title, n.Body, n.URL, s.at())
		if err != nil {
			return err
		}
		k, _ := res.RowsAffected()
		added += k
	}
	if added == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM notices WHERE created_at < ?`, s.now().Add(-noticeKept).UTC().Format(time.RFC3339)); err != nil {
		return err
	}
	return s.change(ctx, tx, "notice", "", "")
}

// NoticesAfter are the last day's notices after one id that the settings show,
// oldest first, and the newest id there is.
func (s *Store) NoticesAfter(ctx context.Context, after int64) (ns []Notice, last int64, err error) {
	if err := s.db.QueryRowContext(ctx, `SELECT coalesce(max(id), 0) FROM notices`).Scan(&last); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, kind, title, body, url FROM notices WHERE id > ? AND id <= ? AND created_at >= ? ORDER BY id`,
		after, last, s.now().Add(-noticeNew).UTC().Format(time.RFC3339))
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	ns = []Notice{}
	for rows.Next() {
		var n Notice
		if err := rows.Scan(&n.ID, &n.Kind, &n.Title, &n.Body, &n.URL); err != nil {
			return nil, 0, err
		}
		ns = append(ns, n)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	on := s.settingsOn(ctx)
	return slices.DeleteFunc(ns, func(n Notice) bool { return !on[noticeSettings[n.Kind]] }), last, nil
}

// uiNotices is what a browser has not shown yet. One that asks for the first
// time, with no id to go on from, only learns where the list is now.
func (s *Server) uiNotices(w http.ResponseWriter, r *http.Request) {
	after, err := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	ns, last, qerr := s.store.NoticesAfter(r.Context(), after)
	if qerr != nil {
		http.Error(w, storeMessage(qerr), http.StatusInternalServerError)
		return
	}
	if err != nil {
		ns = []Notice{}
	}
	writeJSON(w, map[string]any{"last": last, "stay": s.store.settingsOn(r.Context())[settingNotifyStay], "notices": ns})
}
