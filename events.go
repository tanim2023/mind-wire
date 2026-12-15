package main

import (
	"context"
	"sync"
	"time"
)

// Event is one live update sent to the web page (server-sent events).
type Event map[string]any

// runStream keeps every event of one run so a late subscriber can replay it from the start.
type runStream struct {
	mu     sync.Mutex
	cond   *sync.Cond
	events []Event
	done   bool
	cancel context.CancelFunc
}

func (s *runStream) emit(e Event) {
	s.mu.Lock()
	s.events = append(s.events, e)
	s.mu.Unlock()
	s.cond.Broadcast()
}

func (s *runStream) close() {
	s.mu.Lock()
	s.done = true
	s.mu.Unlock()
	s.cond.Broadcast()
}

// follow calls fn for every event (past and future) until the run ends or ctx is cancelled.
func (s *runStream) follow(ctx context.Context, fn func(Event)) {
	stop := context.AfterFunc(ctx, s.cond.Broadcast)
	defer stop()
	i := 0
	for {
		s.mu.Lock()
		for i >= len(s.events) && !s.done && ctx.Err() == nil {
			s.cond.Wait()
		}
		batch := s.events[i:]
		i = len(s.events)
		done := s.done
		s.mu.Unlock()
		for _, e := range batch {
			fn(e)
		}
		if ctx.Err() != nil || (done && len(batch) == 0) {
			return
		}
	}
}

// Hub holds the live run streams and a global low-volume feed (memory changes, run start/end, tool calls).
type Hub struct {
	mu   sync.Mutex
	runs map[int64]*runStream
	subs map[chan Event]struct{}
}

func newHub() *Hub { return &Hub{runs: map[int64]*runStream{}, subs: map[chan Event]struct{}{}} }

func (h *Hub) open(id int64, cancel context.CancelFunc) *runStream {
	s := &runStream{cancel: cancel}
	s.cond = sync.NewCond(&s.mu)
	h.mu.Lock()
	h.runs[id] = s
	h.mu.Unlock()
	return s
}

func (h *Hub) get(id int64) *runStream {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.runs[id]
}

// cancelAll stops every run that is queued or in progress (used when the process shuts down).
func (h *Hub) cancelAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, s := range h.runs {
		s.cancel()
	}
}

func (h *Hub) finish(id int64) {
	if s := h.get(id); s != nil {
		s.close()
		time.AfterFunc(2*time.Minute, func() {
			h.mu.Lock()
			delete(h.runs, id)
			h.mu.Unlock()
		})
	}
}

func (h *Hub) publish(e Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- e:
		default: // slow page: drop rather than block the agent
		}
	}
}

func (h *Hub) subscribe() (chan Event, func()) {
	ch := make(chan Event, 128)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}
}
