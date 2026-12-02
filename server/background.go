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
func (s *Server) effective(ss []Session) {
	for i := range ss {
		x := &ss[i]
		x.Effective = x.State
		if (x.State != "waiting" && x.State != "idle") || x.Transcript == "" {
			continue
		}
		n, longest := 0, time.Duration(0)
		for _, a := range s.harness(x.Agent).Info(x.Transcript, true).Subagents {
			if a.State == "running" {
				n++
				longest = max(longest, a.Elapsed)
			}
		}
		if n > 0 {
			x.Effective, x.Background = "background", plural(n, "subagent")+" · "+elapsedLabel(longest)
		}
	}
}

// liveSessions are the live sessions as the panel shows them, State being
// the effective one.
func (s *Server) liveSessions(ctx context.Context, f SessionFilter) ([]Session, error) {
	ss, err := s.store.LiveSessions(ctx, f)
	s.effective(ss)
	for i := range ss {
		ss[i].State = ss[i].Effective
	}
	return ss, err
}
