package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// "Waiting for you" means an agent needs the operator, not that its turn
// ended. A session needs them while it has an open question (questions.go). A
// turn that ended without one is sorted in this order, the first that applies
// deciding:
//
//  1. what the agent said itself: iwork waiting (it waits on something else,
//     optionally a pull request, which ends the wait when the pull request
//     moves); iwork ask opens a question instead;
//  2. the operator's own input being the last thing in the transcript;
//  3. a classification of the final message, or "unclassified" without one;
//  4. the task's pull requests: checks still running, or reviewers not yet
//     heard from, are waits on others;
//  5. otherwise the classification: a report or a finished job is idle, an
//     external wait is someone else's; a question is opened as an item.
//
// Only an open question and unclassified count as waiting on the operator. The
// rows below hold what rules 1 and 3 found; rules 2 and 4 are applied when
// read, so a command the operator types after the turn, or a pull request
// that moves, changes the answer without an event.

const (
	kindAsks         = "asks_you"
	kindReport       = "report"
	kindFinished     = "finished"
	kindExternal     = "external"
	kindIdleOperator = "idle_operator"
	kindUnclassified = "unclassified"

	srcExplicit   = "explicit"
	srcOperator   = "operator_input"
	srcClassifier = "classifier"
	srcPR         = "pr"
	srcNone       = "none"

	layerExplicit = "explicit"
	layerTurn     = "turn"

	maxQuestions    = 10
	maxQuestionText = 800
	maxActions      = 10
	maxActionText   = 300
	maxShortText    = 200
)

// attentionRow is one stored layer of a session's attention.
type attentionRow struct {
	SessionID string
	Layer     string
	Kind      string
	Source    string
	Actions   []string
	External  string
	PR        string
	// PRSeen is the state of PR when the agent said it was waiting, which a
	// later state is compared with.
	PRSeen    string
	Summary   string
	TurnKey   string
	UpdatedAt string
}

type attentionSet struct {
	Explicit, Turn *attentionRow
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:6])
}

// tidy is s on one line without control characters, cut to max runes.
func tidy(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		s = string(r[:max-1]) + "…"
	}
	return s
}

func (s *Store) sessionScope(ctx context.Context, id string) (projectID, taskID string, err error) {
	var p, t sql.NullString
	err = s.db.QueryRowContext(ctx, `SELECT project_id, task_id FROM sessions WHERE id = ?`, id).Scan(&p, &t)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	return p.String, t.String, err
}

func marshalJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil || string(b) == "null" {
		return "[]"
	}
	return string(b)
}

func putAttention(ctx context.Context, tx *sql.Tx, r attentionRow, at string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO session_attention(session_id, layer, kind, source, actions, external, pr, pr_seen, summary, turn_key, updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(session_id, layer) DO UPDATE SET kind = excluded.kind, source = excluded.source,
			actions = excluded.actions, external = excluded.external, pr = excluded.pr, pr_seen = excluded.pr_seen, summary = excluded.summary,
			turn_key = excluded.turn_key, updated_at = excluded.updated_at`,
		r.SessionID, r.Layer, r.Kind, r.Source, marshalJSON(r.Actions), r.External, r.PR, r.PRSeen, r.Summary, r.TurnKey, at)
	return err
}

// PutAttention writes a layer of a session's attention.
func (s *Store) PutAttention(ctx context.Context, r attentionRow) error {
	projectID, taskID, err := s.sessionScope(ctx, r.SessionID)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := putAttention(ctx, tx, r, s.at()); err != nil {
			return err
		}
		return s.change(ctx, tx, "session", projectID, taskID)
	})
}

// UpdateTurnAttention replaces the turn layer of a session only while it still
// describes the turn named by r.TurnKey: a classification that finishes after
// the next turn began is thrown away.
func (s *Store) UpdateTurnAttention(ctx context.Context, r attentionRow) (bool, error) {
	projectID, taskID, err := s.sessionScope(ctx, r.SessionID)
	if err != nil {
		return false, err
	}
	r.Layer = layerTurn
	done := false
	err = s.tx(ctx, func(tx *sql.Tx) error {
		var key string
		err := tx.QueryRowContext(ctx, `SELECT turn_key FROM session_attention WHERE session_id = ? AND layer = 'turn'`, r.SessionID).Scan(&key)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && key != r.TurnKey) {
			return nil
		}
		if err != nil {
			return err
		}
		done = true
		if err := putAttention(ctx, tx, r, s.at()); err != nil {
			return err
		}
		return s.change(ctx, tx, "session", projectID, taskID)
	})
	return done, err
}

// ClearAttention forgets what a session's last turn needed: its next one began.
func (s *Store) ClearAttention(ctx context.Context, id string) error {
	projectID, taskID, err := s.sessionScope(ctx, id)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM session_attention WHERE session_id = ?`, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		return s.change(ctx, tx, "session", projectID, taskID)
	})
}

func scanAttention(rows *sql.Rows) (attentionRow, error) {
	var r attentionRow
	var as string
	if err := rows.Scan(&r.SessionID, &r.Layer, &r.Kind, &r.Source, &as, &r.External, &r.PR, &r.PRSeen, &r.Summary, &r.TurnKey, &r.UpdatedAt); err != nil {
		return r, err
	}
	_ = json.Unmarshal([]byte(as), &r.Actions)
	return r, nil
}

// AttentionRows are the stored layers of the given sessions.
func (s *Store) AttentionRows(ctx context.Context, ids []string) (map[string]attentionSet, error) {
	out := map[string]attentionSet{}
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := s.db.QueryContext(ctx, `SELECT session_id, layer, kind, source, actions, external, pr, pr_seen, summary, turn_key, updated_at
		FROM session_attention WHERE session_id IN (`+placeholders(len(ids))+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		r, err := scanAttention(rows)
		if err != nil {
			return nil, err
		}
		set := out[r.SessionID]
		if r.Layer == layerExplicit {
			set.Explicit = &r
		} else {
			set.Turn = &r
		}
		out[r.SessionID] = set
	}
	return out, rows.Err()
}

func (s *Store) attentionRow(ctx context.Context, id, layer string) (*attentionRow, error) {
	set, err := s.AttentionRows(ctx, []string{id})
	if err != nil {
		return nil, err
	}
	if layer == layerExplicit {
		return set[id].Explicit, nil
	}
	return set[id].Turn, nil
}

// CallerSession is the session an agent's command came from: the one its
// header names, else, for an agent that cannot say (Codex's commands carry no
// session id), the live session of its task or project's master that most
// recently changed state while working.
func (s *Store) CallerSession(ctx context.Context, sc Scope) (Session, error) {
	if sc.SessionID != "" {
		var x Session
		err := s.db.QueryRowContext(ctx, `SELECT id, role, agent FROM sessions WHERE id = ? AND ended_at IS NULL`, sc.SessionID).Scan(&x.ID, &x.Role, &x.Agent)
		if err == nil {
			return x, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return x, err
		}
	}
	q, arg := `task_id = ?`, sc.TaskID
	if sc.TaskID == "" {
		q, arg = `project_id = ? AND role = 'master'`, sc.ProjectID
	}
	var x Session
	err := s.db.QueryRowContext(ctx, `SELECT id, role, agent FROM sessions WHERE ended_at IS NULL AND `+q+`
		ORDER BY state = 'working' DESC, state_at DESC LIMIT 1`, arg).Scan(&x.ID, &x.Role, &x.Agent)
	if errors.Is(err, sql.ErrNoRows) {
		return x, invalidf("no live agent session to say it for: run this from an agent session in the task or project")
	}
	return x, err
}

// WaitOnSomething records that the agent waits on something other than the
// operator; false when it has open questions for them, which stand.
func (s *Store) WaitOnSomething(ctx context.Context, sessionID, what string, pr *PRRef) (bool, error) {
	what = tidy(what, maxShortText)
	if what == "" {
		return false, invalidf("say what it waits on")
	}
	if open, _ := s.OpenQuestions(ctx, QuestionFilter{SessionID: sessionID}); len(open) > 0 {
		return false, nil
	}
	r := attentionRow{SessionID: sessionID, Layer: layerExplicit, Kind: kindExternal, Source: srcExplicit, External: what}
	if pr != nil {
		r.PR = pr.String()
		if p, err := s.PR(ctx, *pr); err == nil {
			r.PRSeen = prSignature(p)
		}
	}
	return true, s.PutAttention(ctx, r)
}

// prSignature is the parts of a pull request's state an agent's wait is about.
func prSignature(p PullRequest) string {
	var rs []string
	for _, r := range p.Reviewers {
		if r.State != "" {
			rs = append(rs, strings.ToLower(r.Login)+":"+r.State+":"+r.ReviewedAt)
		}
	}
	sort.Strings(rs)
	return strings.Join([]string{p.State, p.Checks, p.HeadOID, p.Review, strings.Join(rs, ",")}, "|")
}

// prMoved is whether a pull request has changed in a way that ends a wait on
// it: it merged or closed, its checks finished, or someone reviewed it. seen is
// its prSignature when the wait began, empty if no sync had it then; since is
// when the wait began.
func prMoved(seen string, cur PullRequest, since string) bool {
	if cur.SyncedAt == "" {
		return false
	}
	terminal := cur.Checks == "success" || cur.Checks == "failure"
	if seen == "" {
		return cur.State != "open" || (terminal && cur.SyncedAt > since)
	}
	f := strings.SplitN(seen, "|", 5)
	if len(f) < 5 {
		return false
	}
	state, checks, head, review, reviews := f[0], f[1], f[2], f[3], f[4]
	cs := prSignature(cur)
	curReviews := cs[strings.LastIndex(cs, "|")+1:]
	switch {
	case cur.State != state:
		return true
	case terminal && (checks == "pending" || head != cur.HeadOID):
		return true
	case cur.Review != review || curReviews != reviews:
		return true
	}
	return false
}

// Attention is what a session needs, as shown.
type Attention struct {
	Kind   string `json:"kind"`
	Source string `json:"source"`
	// Needs is whether the operator has to act: the session is waiting on them.
	Needs     bool           `json:"needs_you"`
	Questions []QuestionItem `json:"questions,omitempty"`
	Actions   []string       `json:"actions,omitempty"`
	External  string         `json:"external,omitempty"`
	PR        string         `json:"pr,omitempty"`
	Summary   string         `json:"summary,omitempty"`
	// Label says it in a few words, Tip where it came from.
	Label string `json:"label"`
	Tip   string `json:"tip"`
}

// First is the first open question.
func (a Attention) First() QuestionItem {
	if len(a.Questions) == 0 {
		return QuestionItem{}
	}
	return a.Questions[0]
}

// MoreQuestions are the questions after the first, which the inbox folds.
func (a Attention) MoreQuestions() []QuestionItem {
	if len(a.Questions) < 2 {
		return nil
	}
	return a.Questions[1:]
}

func sourceTip(source string) string {
	switch source {
	case srcExplicit:
		return "from the agent"
	case srcPR:
		return "from its PR"
	case srcClassifier:
		return "classified"
	case srcOperator:
		return "your own input is the last thing in the session"
	}
	return "not classified"
}

func prShort(r PRRef) string { return repoName(r.Repo) + "#" + strconv.Itoa(r.Number) }

func (a Attention) withLabel() Attention {
	a.Tip = sourceTip(a.Source)
	switch {
	case a.Needs && a.Kind == kindUnclassified:
		a.Label = "waiting"
	case a.Needs:
		a.Label = "needs you"
	case a.Kind == kindIdleOperator:
		a.Label = "idle · you typed last"
	case a.Source == srcPR || a.Kind == kindExternal:
		a.Label = "waiting on " + a.External
		if a.PR != "" && a.Source != srcPR {
			a.Label += " (" + a.PR + ")"
		}
	case a.Kind == kindFinished:
		a.Label = "idle · finished"
		if a.Summary != "" {
			a.Label += ": " + a.Summary
		}
	default:
		a.Label = "idle · reported"
		if a.Summary != "" {
			a.Label += ": " + a.Summary
		}
	}
	return a
}

// attnEnv is what the rules look up: the settings and the pull requests.
type attnEnv struct {
	classify bool
	bots     map[string]bool
	accounts map[string]bool
	pr       func(ref string) (PullRequest, bool)
	linked   func(taskID string) []PullRequest
	turn     func(x Session) TurnFacts
}

// resolve applies the rules to a session whose turn ended; open are its open
// questions.
func (e attnEnv) resolve(x Session, set attentionSet, open []QuestionItem) Attention {
	var actions []string
	if t := set.Turn; t != nil {
		actions = t.Actions
	}
	if len(open) > 0 {
		return Attention{Kind: kindAsks, Source: open[0].attentionSource(), Needs: true, Questions: open, Actions: actions}.withLabel()
	}
	if ex := set.Explicit; ex != nil {
		if ex.PR == "" {
			return Attention{Kind: kindExternal, Source: srcExplicit, External: ex.External}.withLabel()
		}
		p, known := e.pr(ex.PR)
		if !known || !prMoved(ex.PRSeen, p, ex.UpdatedAt) {
			return Attention{Kind: kindExternal, Source: srcExplicit, External: ex.External, PR: ex.PR}.withLabel()
		}
	}
	if e.turn(x).operatorLast() {
		return Attention{Kind: kindIdleOperator, Source: srcOperator}.withLabel()
	}
	base := Attention{Kind: kindUnclassified, Source: srcNone}
	if t := set.Turn; t != nil {
		switch {
		case t.Source == srcOperator:
			return Attention{Kind: kindIdleOperator, Source: srcOperator}.withLabel()
		case t.Source == srcClassifier && e.classify:
			base = Attention{Kind: t.Kind, Source: srcClassifier, Actions: t.Actions, External: t.External, Summary: t.Summary}
			if base.Kind == kindAsks {
				// Its questions were all closed, answered or dismissed.
				base.Kind = kindReport
			}
		}
	}
	if a, ok := e.prWait(x); ok {
		return a.withLabel()
	}
	base.Needs = base.Kind == kindUnclassified
	return base.withLabel()
}

// prWait is the wait on others that the task's open pull requests show:
// checks that still run, else people asked to review who have not.
func (e attnEnv) prWait(x Session) (Attention, bool) {
	if x.TaskID == "" {
		return Attention{}, false
	}
	var open []PullRequest
	for _, p := range e.linked(x.TaskID) {
		if p.State == "open" && p.SyncedAt != "" {
			open = append(open, p)
		}
	}
	for _, p := range open {
		if p.Checks == "pending" {
			ref := prShort(p.Ref())
			return Attention{Kind: kindExternal, Source: srcPR, External: "CI (" + ref + ")", PR: ref}, true
		}
	}
	for _, p := range open {
		if p.Draft || (p.Checks != "success" && p.Checks != "none") {
			continue
		}
		var names []string
		for _, r := range reviewPeople(p, e.bots).waitingOn(p) {
			if !e.accounts[strings.ToLower(r.Login)] {
				names = append(names, r.Login)
			}
		}
		if len(names) > 0 {
			ref := prShort(p.Ref())
			return Attention{Kind: kindExternal, Source: srcPR, External: "review: " + strings.Join(names, ", ") + " (" + ref + ")", PR: ref}, true
		}
	}
	return Attention{}, false
}

func (s *Server) attnEnv(ctx context.Context) attnEnv {
	accounts := s.store.ghAccounts(ctx)
	set := s.store.PRSettings(ctx)
	linked := map[string][]PullRequest{}
	return attnEnv{
		classify: s.store.ClassifySettings(ctx).Enabled,
		bots:     set.botSet(),
		accounts: accounts,
		pr: func(ref string) (PullRequest, bool) {
			r, ok := parsePRRef(ref)
			if !ok {
				return PullRequest{}, false
			}
			p, err := s.store.PR(ctx, r)
			return p, err == nil
		},
		linked: func(taskID string) []PullRequest {
			if _, ok := linked[taskID]; !ok {
				linked[taskID], _ = s.store.TaskPRs(ctx, taskID)
			}
			return linked[taskID]
		},
		turn: func(x Session) TurnFacts {
			if x.Transcript == "" {
				return TurnFacts{}
			}
			return s.harness(x.Agent).Turn(x.Transcript)
		},
	}
}

// applyAttention sets what each session needs. between are the ones whose turn
// ended: those that need the operator stay waiting, the rest are idle with what
// they wait on to show. Any session with an open question needs the operator.
func (s *Server) applyAttention(ctx context.Context, ss []Session, between map[int]bool) {
	ids := make([]string, len(ss))
	for i := range ss {
		ids[i] = ss[i].ID
	}
	sets, err := s.store.AttentionRows(ctx, ids)
	if err != nil {
		return
	}
	open, _ := s.store.OpenQuestions(ctx, QuestionFilter{SessionIDs: ids})
	bySession := map[string][]QuestionItem{}
	for _, q := range open {
		bySession[q.SessionID] = append(bySession[q.SessionID], q)
	}
	env := s.attnEnv(ctx)
	for i := range ss {
		qs := bySession[ss[i].ID]
		switch {
		case between[i]:
			a := env.resolve(ss[i], sets[ss[i].ID], qs)
			ss[i].Attn = &a
			if !a.Needs {
				ss[i].Effective = "idle"
			}
		case len(qs) > 0:
			a := Attention{Kind: kindAsks, Source: qs[0].attentionSource(), Needs: true, Questions: qs}.withLabel()
			ss[i].Attn = &a
		}
	}
}

// Needs is whether the session is waiting on the operator: its turn ended
// with nothing else to explain it, or it has a question open.
func (x Session) Needs() bool {
	return x.State == "waiting" || (x.Attn != nil && x.Attn.Needs)
}
