package main

import (
	"context"
	"os"
	"time"
)

// watchTranscripts tells the open panels, by a "lines" event, when a live
// session's transcript on this machine grows, so its tile fetches its tail at
// once instead of polling for it. It stats files only while a panel is open.
func (s *Server) watchTranscripts(ctx context.Context) {
	sizes := map[string]int64{}
	var sessions []Session
	var listed time.Time
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if s.store.events.Subscribers() == 0 {
			continue
		}
		if time.Since(listed) > 5*time.Second {
			sessions, _ = s.store.LiveSessions(ctx, SessionFilter{ServerID: s.store.Self})
			listed = time.Now()
		}
		seen := map[string]bool{}
		for _, ss := range sessions {
			p, ok := s.transcriptFile(ss)
			if !ok {
				continue
			}
			fi, err := os.Stat(p)
			if err != nil {
				continue
			}
			seen[ss.ID] = true
			if old, known := sizes[ss.ID]; known && old != fi.Size() {
				s.store.events.Publish(Event{Kind: "lines", Session: ss.ID, Project: ss.ProjectID, Task: ss.TaskID})
			}
			sizes[ss.ID] = fi.Size()
		}
		for id := range sizes {
			if !seen[id] {
				delete(sizes, id)
			}
		}
	}
}

func (s *Server) transcriptFile(ss Session) (string, bool) {
	dir := s.config.ClaudeDir
	if ss.Agent == "codex" {
		dir = s.config.CodexDir
	}
	return insideDir(dir, ss.Transcript)
}
