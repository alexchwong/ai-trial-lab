package jobs

import (
	"sync"
	"time"
)

// Event is a step change streamed to the UI via server-sent events.
type Event struct {
	Operation string `json:"operation"`
	Seq       int    `json:"seq"`
	Step      string `json:"step"`
	State     string `json:"state"`
	Detail    string `json:"detail,omitempty"`
	At        string `json:"at"`
}

// Bus fans out operation events to subscribers.
type Bus struct {
	mu   sync.Mutex
	subs map[string][]chan Event
}

// Subscribe returns a channel for an operation and an unsubscribe func.
func (b *Bus) Subscribe(op string) (<-chan Event, func()) {
	ch := make(chan Event, 64)
	b.mu.Lock()
	if b.subs == nil {
		b.subs = map[string][]chan Event{}
	}
	b.subs[op] = append(b.subs[op], ch)
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		list := b.subs[op]
		for i, c := range list {
			if c == ch {
				b.subs[op] = append(list[:i], list[i+1:]...)
				close(ch)
				break
			}
		}
	}
}

// Publish sends without blocking; slow subscribers miss events but can
// re-read the journal.
func (b *Bus) Publish(e Event) {
	if e.At == "" {
		e.At = time.Now().UTC().Format(time.RFC3339)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, c := range b.subs[e.Operation] {
		select {
		case c <- e:
		default:
		}
	}
}
