package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// AgentStat is what one agent of a review template brought to the reviews
// the operator decided: findings they sent or set aside.
type AgentStat struct {
	Role, Name string
	Reviews    int
	Raised     int
	Picked     int
	Dismissed  int
	Reasons    map[string]int
	// Fixed went out and the author fixed; Alone are picked ones no other
	// agent of the review raised.
	Fixed   int
	Alone   int
	CostUSD float64
}

func (a AgentStat) ReasonsText() string {
	var parts []string
	for _, k := range dismissReasons {
		if n := a.Reasons[k]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", whyLabels[k], n))
		}
	}
	return strings.Join(parts, ", ")
}

func (a AgentStat) PerDollar() float64 {
	if a.CostUSD == 0 {
		return 0
	}
	return float64(a.Picked) / a.CostUSD
}

const reviewStatsDays = 90

// sent says whether a finding went out in a review, now or in an earlier
// round: a round that reopens it clears posted_at but keeps its round.
func (f Finding) sent() bool { return f.Round > 0 || f.Picked() || f.PostedAt != "" }

// ReviewStats are a template's agents over the reviews of the last 90 days
// in which the operator sent or set aside an agent's finding, the master
// first, and how many reviews that is. A review from before templates was
// read with the built-in one. The cost is of reading and checking the change,
// not of the operator's conversation with the master.
func (s *Store) ReviewStats(ctx context.Context, slug string) ([]AgentStat, int, error) {
	since := s.now().UTC().AddDate(0, 0, -reviewStatsDays).Format(time.RFC3339)
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM code_reviews WHERE updated_at >= ?
		AND (json_extract(nullif(template, ''), '$.slug') = ? OR (template = '' AND ? = ?)) ORDER BY id`, since, slug, slug, defaultReviewTemplate)
	if err != nil {
		return nil, 0, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	by := map[string]*AgentStat{}
	var order []string
	n := 0
	for _, id := range ids {
		findings, err := s.reviewFindings(ctx, id)
		if err != nil {
			return nil, 0, err
		}
		if !slices.ContainsFunc(findings, func(f Finding) bool { return f.Source != "operator" && (f.sent() || f.State == "dismissed") }) {
			continue
		}
		runs, err := s.reviewRuns(ctx, id)
		if err != nil {
			return nil, 0, err
		}
		n++
		seen := map[string]bool{}
		stat := func(role string) *AgentStat {
			st := by[role]
			if st == nil {
				st = &AgentStat{Role: role, Name: roleName(role), Reasons: map[string]int{}}
				by[role] = st
				order = append(order, role)
			}
			if !seen[role] {
				seen[role] = true
				st.Reviews++
			}
			return st
		}
		for _, r := range runs {
			if r.Step == "read" || r.Step == "check" {
				stat(r.Role).CostUSD += r.Cost
			}
		}
		for _, f := range findings {
			if f.Source == "operator" {
				continue
			}
			st := stat(f.Source)
			st.Raised++
			switch {
			case f.sent():
				st.Picked++
				if f.Outcome == "fixed" {
					st.Fixed++
				}
				if !raisedByAnother(findings, f) {
					st.Alone++
				}
			case f.State == "dismissed":
				st.Dismissed++
				if f.DismissReason != "" {
					st.Reasons[f.DismissReason]++
				}
			}
		}
	}
	out := make([]AgentStat, 0, len(order))
	for _, role := range order {
		out = append(out, *by[role])
	}
	slices.SortStableFunc(out, func(a, b AgentStat) int {
		if a.Role == "master" {
			return -1
		}
		if b.Role == "master" {
			return 1
		}
		return 0
	})
	return out, n, nil
}

// raisedByAnother says whether another agent of the review pointed at the same
// lines: a few lines either side, in the same file of the same pull request.
func raisedByAnother(all []Finding, f Finding) bool {
	return slices.ContainsFunc(all, func(g Finding) bool {
		if f.Path == "" {
			return g.Source != f.Source && g.Source != "operator" && g.Path == "" && g.Repo == f.Repo && g.Number == f.Number && g.Area == f.Area
		}
		d := g.Line - f.Line
		return g.Source != f.Source && g.Source != "operator" && g.Repo == f.Repo && g.Number == f.Number && g.Path == f.Path && d >= -3 && d <= 3
	})
}
