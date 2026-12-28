package gateway

import (
	"encoding/json"
	"sync"
	"time"
)

// LiveEvent is one piece of a model's answer, or the start or end of a turn.
type LiveEvent struct {
	Pos   int64
	Agent string
	Turn  int64
	Kind  string // turn.start | llm.update | turn.end
	Data  json.RawMessage
}

// Hub keeps recent live events. Viewers read from it at their own pace, so a slow
// one never holds up an agent; it only misses what has been dropped.
type Hub struct {
	mu     sync.Mutex
	events []LiveEvent
	size   int
	pos    int64
	turns  map[string]int64
	wake   chan struct{}
}

const (
	hubEvents = 5000
	hubBytes  = 16 << 20
)

// NewHub numbers events from the clock, so positions keep rising across restarts.
func NewHub() *Hub {
	return &Hub{pos: time.Now().UnixMilli(), turns: map[string]int64{}, wake: make(chan struct{})}
}

func (h *Hub) NextTurn(agent string) int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.turns[agent]++
	return h.turns[agent]
}

func (h *Hub) Publish(agent string, turn int64, kind string, data any) {
	raw, err := json.Marshal(data) // also puts provider JSON on one line
	if err != nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pos++
	h.events = append(h.events, LiveEvent{h.pos, agent, turn, kind, raw})
	h.size += len(raw)
	drop := 0
	for len(h.events)-drop > 1 && (len(h.events)-drop > hubEvents || h.size > hubBytes) {
		h.size -= len(h.events[drop].Data)
		drop++
	}
	h.events = h.events[drop:]
	close(h.wake)
	h.wake = make(chan struct{})
}

// Since returns events after pos and a channel that closes when more arrive. A
// negative pos means only what comes next; the returned position is where to go on from.
func (h *Hub) Since(pos int64, agent string) (out []LiveEvent, next int64, more <-chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if pos >= 0 {
		for _, e := range h.events {
			if e.Pos > pos && (agent == "" || e.Agent == agent) {
				out = append(out, e)
			}
		}
	}
	return out, h.pos, h.wake
}
