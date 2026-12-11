package main

import (
	"context"
	"time"
)

// effective sets each session's Effective state. One that ended its turn
// (waiting or idle) while background subagents it started still run is
// "background": it resumes by itself when they report, so it is not waiting
// on the operator. Once the last one is done, failed or stale it is its stored
// state again. The harness caches what it read of each transcript, so this
// costs a directory listing per session.
//
// One still waiting after that is waiting only if it needs the operator (see
// attention.go); otherwise it is idle, with Attn saying what it waits on.
func (s *Server) effective(ctx context.Context, ss []Session) {
	between := map[int]bool{}
	for i := range ss {
		x := &ss[i]
		x.Effective = x.State
		if (x.State != "waiting" && x.State != "idle") || x.Transcript == "" {
			if x.State == "waiting" {
				between[i] = true
			}
			continue
		}
		n, longest := 0, time.Duration(0)
		for _, a := range s.harness(x.Agent).Info(x.Transcript, true).Subagents {
			if a.State == "running" {
				n++
				longest = max(longest, a.Elapsed)
			}
		}
		switch {
		case n > 0:
			x.Effective, x.Background = "background", plural(n, "subagent")+" · "+elapsedLabel(longest)
		case x.State == "waiting":
			between[i] = true
		}
	}
	if len(ss) > 0 {
		s.applyAttention(ctx, ss, between)
	}
}

// liveSessions are the live sessions as the panel shows them, State being
// the effective one.
func (s *Server) liveSessions(ctx context.Context, f SessionFilter) ([]Session, error) {
	ss, err := s.store.LiveSessions(ctx, f)
	s.effective(ctx, ss)
	for i := range ss {
		ss[i].State = ss[i].Effective
	}
	return ss, err
}
