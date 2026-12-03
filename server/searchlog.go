package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	settingSearchLogDays = "search_log_days"
	searchLogPage        = 50
	// A refinement is a search followed this soon by another from the same session.
	refineWithin = 60 * time.Second
	// Typing in the switcher sends a query per keystroke; a longer query that
	// starts with the last one, this soon after it, replaces it.
	switchBurst = 2 * time.Second
)

// LogHit is one of the first results of a logged search.
type LogHit struct {
	Kind  string `json:"kind"`
	Ref   string `json:"ref"`
	Title string `json:"title"`
	URL   string `json:"url"`
}

// SearchRecord is one search as it is logged and listed; the *Name fields are
// only filled when listing.
type SearchRecord struct {
	ID             int64
	At             string
	Source         string
	Actor          string
	SessionID      string
	TaskID         string
	TaskName       string
	ProjectID      string
	ProjectName    string
	Role           string
	Query          string
	Scope          string
	ScopeProjectID string
	ScopeProject   string
	ScopeTaskID    string
	ScopeTask      string
	Only           string
	ResultCount    int
	Top            []LogHit
	DurationMS     int64
}

func (s *Store) SearchLogDays(ctx context.Context) int {
	d, _ := settingDef(settingSearchLogDays)
	v, ok := s.settingValues(ctx)[settingSearchLogDays]
	if !ok {
		v = d.Default
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		n, _ = strconv.Atoi(d.Default)
	}
	return n
}

// RecordSearch logs a search and returns its id; 0 when the log is off.
func (s *Store) RecordSearch(ctx context.Context, r SearchRecord) (int64, error) {
	if s.SearchLogDays(ctx) == 0 || strings.TrimSpace(r.Query) == "" {
		return 0, nil
	}
	top, _ := json.Marshal(r.Top[:min(5, len(r.Top))])
	if len(r.Top) == 0 {
		top = []byte("[]")
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO search_log(at, source, actor, session_id, task_id, project_id, role, query, scope,
		scope_project_id, scope_task_id, only, result_count, top_hits, duration_ms, server_id) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		s.at(), r.Source, r.Actor, nullable(r.SessionID), nullable(r.TaskID), nullable(r.ProjectID), r.Role, r.Query, r.Scope,
		nullable(r.ScopeProjectID), nullable(r.ScopeTaskID), r.Only, r.ResultCount, string(top), r.DurationMS, nullable(s.Self))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ReplaceSearch rewrites a logged search with the one that took its place.
func (s *Store) ReplaceSearch(ctx context.Context, id int64, r SearchRecord) error {
	top, _ := json.Marshal(r.Top[:min(5, len(r.Top))])
	if len(r.Top) == 0 {
		top = []byte("[]")
	}
	_, err := s.db.ExecContext(ctx, `UPDATE search_log SET at = ?, query = ?, result_count = ?, top_hits = ?, duration_ms = ? WHERE id = ?`,
		s.at(), r.Query, r.ResultCount, string(top), r.DurationMS, id)
	return err
}

// PruneSearchLog drops entries older than the retention; with the log off
// (0 days) nothing is kept.
func (s *Store) PruneSearchLog(ctx context.Context) {
	cutoff := s.now().Add(-time.Duration(s.SearchLogDays(ctx)) * 24 * time.Hour).UTC().Format(time.RFC3339)
	_, _ = s.db.ExecContext(ctx, `DELETE FROM search_log WHERE at < ?`, cutoff)
}

// sessionWho is a session's role, task and project.
func (s *Store) sessionWho(ctx context.Context, id string) (role, taskID, projectID string, ok bool) {
	err := s.db.QueryRowContext(ctx, `SELECT role, coalesce(task_id, ''), coalesce(project_id, '') FROM sessions WHERE id = ?`, id).Scan(&role, &taskID, &projectID)
	return role, taskID, projectID, err == nil
}

type SearchLogFilter struct {
	Source string
	Actor  string
	Task   string
	// Project matches who searched or where the search looked.
	Project string
	Zero    bool
	Text    string
	// Range is 24h, 7d or 30d.
	Range string
	Page  int
}

func (f SearchLogFilter) since(now time.Time) string {
	d := map[string]time.Duration{"24h": 24 * time.Hour, "30d": 30 * 24 * time.Hour}[f.Range]
	if d == 0 {
		d = 7 * 24 * time.Hour
	}
	return now.Add(-d).UTC().Format(time.RFC3339)
}

func (f SearchLogFilter) where(now time.Time, zero bool) (string, []any) {
	where := []string{"l.at >= ?"}
	args := []any{f.since(now)}
	add := func(c string, a ...any) {
		where = append(where, c)
		args = append(args, a...)
	}
	if f.Source != "" {
		add("l.source = ?", f.Source)
	}
	if f.Actor != "" {
		add("l.actor = ?", f.Actor)
	}
	if f.Task != "" {
		add("(l.task_id = ? OR l.scope_task_id = ?)", f.Task, f.Task)
	}
	if f.Project != "" {
		add("(l.project_id = ? OR l.scope_project_id = ?)", f.Project, f.Project)
	}
	if zero {
		add("l.result_count = 0")
	}
	if f.Text != "" {
		add("l.query LIKE ? ESCAPE '\\'", "%"+strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_").Replace(f.Text)+"%")
	}
	return strings.Join(where, " AND "), args
}

const searchLogFrom = ` FROM search_log l LEFT JOIN tasks t ON t.id = l.task_id LEFT JOIN projects p ON p.id = l.project_id
	LEFT JOIN tasks st ON st.id = l.scope_task_id LEFT JOIN projects sp ON sp.id = l.scope_project_id`

// SearchLog lists the searches newest first, a page of searchLogPage, with how many match.
func (s *Store) SearchLog(ctx context.Context, f SearchLogFilter) ([]SearchRecord, int, error) {
	where, args := f.where(s.now(), f.Zero)
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*)`+searchLogFrom+` WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT l.id, l.at, l.source, l.actor, coalesce(l.session_id, ''), coalesce(l.task_id, ''), coalesce(t.name, ''),
		coalesce(l.project_id, ''), coalesce(p.name, ''), l.role, l.query, l.scope, coalesce(l.scope_project_id, ''), coalesce(sp.name, ''),
		coalesce(l.scope_task_id, ''), coalesce(st.name, ''), l.only, l.result_count, l.top_hits, l.duration_ms`+searchLogFrom+`
		WHERE `+where+` ORDER BY l.id DESC LIMIT ? OFFSET ?`, append(args, searchLogPage, max(f.Page, 0)*searchLogPage)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []SearchRecord
	for rows.Next() {
		var r SearchRecord
		var top string
		if err := rows.Scan(&r.ID, &r.At, &r.Source, &r.Actor, &r.SessionID, &r.TaskID, &r.TaskName, &r.ProjectID, &r.ProjectName, &r.Role,
			&r.Query, &r.Scope, &r.ScopeProjectID, &r.ScopeProject, &r.ScopeTaskID, &r.ScopeTask, &r.Only, &r.ResultCount, &top, &r.DurationMS); err != nil {
			return nil, 0, err
		}
		_ = json.Unmarshal([]byte(top), &r.Top)
		out = append(out, r)
	}
	return out, total, rows.Err()
}

type QueryCount struct {
	Query string
	Count int
	// AvgResults is the mean number of results those searches found.
	AvgResults float64
}

type WhoCount struct {
	Actor string
	Role  string
	Task  string
	// TaskID is empty for the operator, the assistant and a master.
	TaskID  string
	Project string
	Count   int
	Zero    int
}

// Refinement is a search and the one the same session ran next, within
// refineWithin: where the first wording did not do.
type Refinement struct {
	Query, Next string
	Count       int
	// FirstResults is how many results the first one found, the last time.
	FirstResults int
}

type SearchLogStats struct {
	Total       int
	Zero        int
	AvgResults  float64
	AvgMS       float64
	ZeroQueries []QueryCount
	Repeated    []QueryCount
	Who         []WhoCount
	Refined     []Refinement
}

const statsRows = 10

// SearchLogStats sums up the range of f and the filters but its paging and
// zero-only choice.
func (s *Store) SearchLogStats(ctx context.Context, f SearchLogFilter) (SearchLogStats, error) {
	var st SearchLogStats
	where, args := f.where(s.now(), false)
	var avgR, avgMS sql.NullFloat64
	if err := s.db.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(l.result_count = 0), 0), avg(l.result_count), avg(l.duration_ms) FROM search_log l
		LEFT JOIN tasks t ON t.id = l.task_id LEFT JOIN projects p ON p.id = l.project_id WHERE `+where, args...).Scan(&st.Total, &st.Zero, &avgR, &avgMS); err != nil {
		return st, err
	}
	st.AvgResults, st.AvgMS = avgR.Float64, avgMS.Float64
	if st.Total == 0 {
		return st, nil
	}
	counts := func(extra, having string) ([]QueryCount, error) {
		rows, err := s.db.QueryContext(ctx, `SELECT min(l.query), count(*), avg(l.result_count) FROM search_log l WHERE `+where+extra+`
			GROUP BY lower(l.query) `+having+` ORDER BY count(*) DESC, max(l.id) DESC LIMIT `+strconv.Itoa(statsRows), args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []QueryCount
		for rows.Next() {
			var q QueryCount
			if err := rows.Scan(&q.Query, &q.Count, &q.AvgResults); err != nil {
				return nil, err
			}
			out = append(out, q)
		}
		return out, rows.Err()
	}
	var err error
	if st.ZeroQueries, err = counts(" AND l.result_count = 0", ""); err != nil {
		return st, err
	}
	if st.Repeated, err = counts("", "HAVING count(*) > 1"); err != nil {
		return st, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT l.actor, l.role, coalesce(l.task_id, ''), coalesce(t.name, ''), coalesce(p.name, ''), count(*), sum(l.result_count = 0)
		FROM search_log l LEFT JOIN tasks t ON t.id = l.task_id LEFT JOIN projects p ON p.id = l.project_id WHERE `+where+`
		GROUP BY l.actor, l.role, l.task_id, l.project_id ORDER BY count(*) DESC LIMIT `+strconv.Itoa(statsRows), args...)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var w WhoCount
		if err := rows.Scan(&w.Actor, &w.Role, &w.TaskID, &w.Task, &w.Project, &w.Count, &w.Zero); err != nil {
			return st, err
		}
		st.Who = append(st.Who, w)
	}
	if err := rows.Err(); err != nil {
		return st, err
	}
	st.Refined, err = s.refinements(ctx, where, args)
	return st, err
}

// refinements pairs each search with the next one of its session, when that
// came soon enough and says something else.
func (s *Store) refinements(ctx context.Context, where string, args []any) ([]Refinement, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT l.session_id, l.at, l.query, l.result_count FROM search_log l WHERE `+where+`
		AND l.session_id IS NOT NULL ORDER BY l.session_id, l.id LIMIT 50000`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type row struct {
		session, query string
		at             time.Time
		results        int
	}
	var prev row
	pairs := map[[2]string]*Refinement{}
	for rows.Next() {
		var cur row
		var at string
		if err := rows.Scan(&cur.session, &at, &cur.query, &cur.results); err != nil {
			return nil, err
		}
		cur.at, _ = time.Parse(time.RFC3339, at)
		if prev.session == cur.session && cur.at.Sub(prev.at) <= refineWithin && !strings.EqualFold(prev.query, cur.query) {
			k := [2]string{strings.ToLower(prev.query), strings.ToLower(cur.query)}
			p := pairs[k]
			if p == nil {
				p = &Refinement{Query: prev.query, Next: cur.query}
				pairs[k] = p
			}
			p.Count++
			p.FirstResults = prev.results
		}
		prev = cur
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]Refinement, 0, len(pairs))
	for _, p := range pairs {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Query+out[i].Next < out[j].Query+out[j].Next
	})
	return out[:min(statsRows, len(out))], nil
}

// searchRecord is who asked, from the request: the session in X-Iwork-Session
// is an agent, the assistant when its role says so or the CLI passed the
// assistant's thread; with neither it is the operator.
func (s *Server) searchRecord(r *http.Request, source, q string) SearchRecord {
	rec := SearchRecord{Source: source, Actor: "operator", Query: q, Scope: "all"}
	if id := strings.TrimSpace(r.Header.Get("X-Iwork-Session")); id != "" {
		if role, task, project, ok := s.store.sessionWho(r.Context(), id); ok {
			rec.Actor, rec.SessionID, rec.Role, rec.TaskID, rec.ProjectID = "agent", id, role, task, project
		}
	}
	if rec.Role == "assistant" || strings.TrimSpace(r.Header.Get("X-Iwork-Assistant-Thread")) != "" {
		rec.Actor, rec.Role = "assistant", "assistant"
		if source == "cli" {
			rec.Source = "assistant"
		}
	}
	return rec
}

func (s *Server) logSearch(rec SearchRecord, took time.Duration) {
	rec.DurationMS = took.Milliseconds()
	_, _ = s.store.RecordSearch(context.Background(), rec)
}

func logHits(hits []SearchHit) []LogHit {
	var out []LogHit
	for _, h := range hits[:min(5, len(hits))] {
		out = append(out, LogHit{Kind: h.Source, Ref: h.Ref, Title: h.Title, URL: hitPath(h)})
	}
	return out
}

func hitPath(h SearchHit) string {
	switch h.Source {
	case "doc":
		return "/doc?id=" + url.QueryEscape(h.Ref)
	case "todo":
		if h.ProjectID != "" {
			return "/todos?status=all&project=" + url.QueryEscape(h.ProjectID)
		}
		return "/t/" + h.TaskID
	}
	if h.TaskID != "" {
		return "/t/" + h.TaskID
	}
	return "/p/" + h.ProjectID
}

type switchLast struct {
	id    int64
	query string
	at    time.Time
}

// logSwitch records a switcher query; one that extends the client's last
// within switchBurst is the same typing, so it replaces that entry.
func (s *Server) logSwitch(r *http.Request, q string, items []switchItem, took time.Duration) {
	if q == "" {
		return
	}
	rec := s.searchRecord(r, "switch", q)
	rec.ResultCount, rec.DurationMS = len(items), took.Milliseconds()
	for _, it := range items[:min(5, len(items))] {
		rec.Top = append(rec.Top, LogHit{Kind: it.Kind, Ref: it.URL, Title: it.Label, URL: it.URL})
	}
	client, _, _ := net.SplitHostPort(r.RemoteAddr)
	if client == "" {
		client = r.RemoteAddr
	}
	now := s.store.now()
	ctx := context.Background()
	s.switchMu.Lock()
	defer s.switchMu.Unlock()
	for k, v := range s.switchSeen {
		if now.Sub(v.at) > time.Minute {
			delete(s.switchSeen, k)
		}
	}
	last, ok := s.switchSeen[client]
	if ok && now.Sub(last.at) <= switchBurst && len(q) > len(last.query) && strings.HasPrefix(strings.ToLower(q), strings.ToLower(last.query)) {
		_ = s.store.ReplaceSearch(ctx, last.id, rec)
		s.switchSeen[client] = switchLast{id: last.id, query: q, at: now}
		return
	}
	id, _ := s.store.RecordSearch(ctx, rec)
	if id != 0 {
		s.switchSeen[client] = switchLast{id: id, query: q, at: now}
	}
}

func (s *Server) uiSearchLog(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := SearchLogFilter{Source: q.Get("source"), Actor: q.Get("actor"), Zero: q.Get("zero") == "1", Text: strings.TrimSpace(q.Get("q")), Range: q.Get("range")}
	if f.Range != "24h" && f.Range != "30d" {
		f.Range = "7d"
	}
	f.Page, _ = strconv.Atoi(q.Get("page"))
	var errText string
	taskRef, projectRef := strings.TrimSpace(q.Get("task")), q.Get("project")
	if taskRef != "" {
		if t, err := s.store.ResolveTask(r.Context(), taskRef); err == nil {
			f.Task = t.ID
		} else {
			f.Task, errText = "none", "No task '"+taskRef+"'."
		}
	}
	if projectRef != "" {
		if p, err := s.store.ResolveProject(r.Context(), projectRef); err == nil {
			f.Project = p.ID
		} else {
			f.Project, errText = "none", "No project '"+projectRef+"'."
		}
	}
	recs, total, err := s.store.SearchLog(r.Context(), f)
	if err != nil {
		fail(w, err, "search log")
		return
	}
	stats, err := s.store.SearchLogStats(r.Context(), f)
	if err != nil {
		fail(w, err, "search log")
		return
	}
	projects, _ := s.store.Projects(r.Context(), false)
	paging := url.Values{}
	for k, v := range q {
		if k != "page" && len(v) > 0 && v[0] != "" {
			paging[k] = v
		}
	}
	data := pageData{"Title": "Search log", "Records": recs, "Total": total, "Stats": stats, "Filter": f, "TaskRef": taskRef,
		"ProjectRef": projectRef, "Projects": projects, "Error": errText, "Days": s.store.SearchLogDays(r.Context()),
		"PageSize": searchLogPage, "Live": false}
	if f.Page > 0 {
		paging.Set("page", strconv.Itoa(f.Page-1))
		data["Newer"] = "?" + paging.Encode()
	}
	if (f.Page+1)*searchLogPage < total {
		paging.Set("page", strconv.Itoa(f.Page+1))
		data["Older"] = "?" + paging.Encode()
	}
	s.render(w, r, "search_log", data)
}
