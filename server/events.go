package main

import "sync"

type Event struct {
	Project string `json:"project"`
	Task    string `json:"task"`
	Kind    string `json:"kind"`
	At      string `json:"at"`
	// Session is set on a "lines" event: that session's transcript grew.
	Session string `json:"session,omitempty"`
}

// Broker fans changes out to the open event streams. A subscriber that falls
// behind loses events rather than stalling the poller: the panel only uses
// them as a cue to re-fetch, so a dropped one costs a refresh, not data.
type Broker struct {
	mu   sync.Mutex
	subs map[chan Event]struct{}
}

func NewBroker() *Broker { return &Broker{subs: map[chan Event]struct{}{}} }

func (b *Broker) Subscribe() chan Event {
	ch := make(chan Event, 64)
	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()
	return ch
}

func (b *Broker) Unsubscribe(ch chan Event) {
	b.mu.Lock()
	delete(b.subs, ch)
	b.mu.Unlock()
}

func (b *Broker) Subscribers() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.subs)
}

func (b *Broker) Publish(e Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.subs {
		select {
		case ch <- e:
		default:
		}
	}
}
