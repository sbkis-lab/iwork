package main

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestAGrowingTranscriptIsToldToOpenPanels(t *testing.T) {
	r := newAttnRig(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tk, err := r.store.CreateTask(ctx, NewTask{Name: "fix-x", Branch: "fix-x"})
	if err != nil {
		t.Fatal(err)
	}
	path := r.transcript(r.claudeDir, "s1.jsonl", `{"type":"user","message":{"content":"hello"}}`)
	if err := r.store.StartSession(ctx, NewSession{ID: "s1", Agent: "claude", Role: "task", TaskID: tk.ID, PID: os.Getpid(), Transcript: path}); err != nil {
		t.Fatal(err)
	}
	ch := r.store.events.Subscribe()
	defer r.store.events.Unsubscribe(ch)
	go r.s.watchTranscripts(ctx)

	next := func(wait time.Duration) (Event, bool) {
		deadline := time.After(wait)
		for {
			select {
			case e := <-ch:
				if e.Kind == "lines" {
					return e, true
				}
			case <-deadline:
				return Event{}, false
			}
		}
	}
	if e, ok := next(2500 * time.Millisecond); ok {
		t.Fatalf("an unchanged transcript is not news: %+v", e)
	}
	r.appendTo(path, `{"type":"assistant","message":{"content":"hi"}}`)
	e, ok := next(3 * time.Second)
	if !ok || e.Session != "s1" || e.Task != tk.ID {
		t.Fatalf("its growth is told: %v %+v", ok, e)
	}
}
