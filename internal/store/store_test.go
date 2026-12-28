package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func open(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func fresh(t *testing.T) *Store { return open(t, filepath.Join(t.TempDir(), "odd ?#% name.db")) }

func send(t *testing.T, s *Store, source, priority, text string) int64 {
	t.Helper()
	from := source
	if source == Agent {
		from = "b"
	}
	id, err := s.Send(Message{Source: source, From: from, To: "a", Priority: priority, Text: text})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func next(t *testing.T, s *Store, humanOnly bool) string {
	t.Helper()
	m, err := s.Receive(context.Background(), "a", humanOnly, 0)
	if err != nil {
		t.Fatal(err)
	}
	if m == nil {
		return ""
	}
	return m.Text
}

func TestQueueOrder(t *testing.T) {
	s := fresh(t)
	send(t, s, Agent, "low", "6")
	send(t, s, Agent, "normal", "4")
	send(t, s, Agent, "normal", "5")
	send(t, s, Human, "normal", "3")
	send(t, s, Agent, "high", "2")
	send(t, s, Human, "urgent", "1")
	var got string
	for range 7 {
		got += next(t, s, false)
	}
	if got != "123456" {
		t.Fatal(got)
	}
}

func TestHumanOnlyLeavesAgentMessages(t *testing.T) {
	s := fresh(t)
	send(t, s, Agent, "high", "agent")
	send(t, s, Human, "low", "human")
	if a, b, c := next(t, s, true), next(t, s, true), next(t, s, false); a != "human" || b != "" || c != "agent" {
		t.Fatal(a, b, c)
	}
}

func TestUnfinishedMessageComesBack(t *testing.T) {
	s := fresh(t)
	send(t, s, Human, "normal", "one")
	send(t, s, Human, "normal", "two")
	next(t, s, false)
	if err := s.Recover(); err != nil { // crash while working on "one"
		t.Fatal(err)
	}
	if got := next(t, s, false); got != "one" {
		t.Fatalf("lost it, got %q", got)
	}
	next(t, s, false) // asking for "two" finishes "one"
	s.Recover()
	if got := next(t, s, false); got != "two" {
		t.Fatalf("got %q", got)
	}
	s.Finish("a")
	s.Recover()
	if got := next(t, s, false); got != "" {
		t.Fatalf("finished message came back: %q", got)
	}
}

// Another process (agentos send) must wake an agent that is already waiting.
func TestWakesOnChangeFromElsewhere(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	s, other := open(t, path), open(t, path)
	time.AfterFunc(300*time.Millisecond, func() { send(t, other, Human, "normal", "hi") })
	start := time.Now()
	m, err := s.Receive(context.Background(), "a", false, 10*time.Second)
	if err != nil || m == nil || m.Text != "hi" {
		t.Fatal(m, err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v", d)
	}
}

func TestEachMessageIsDeliveredOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	s, other := open(t, path), open(t, path)
	var wg sync.WaitGroup
	for w, st := range []*Store{s, other} {
		wg.Go(func() {
			for i := range 100 {
				send(t, st, Agent, "normal", fmt.Sprint(w, "-", i))
			}
		})
	}
	seen := map[string]bool{}
	for range 200 {
		m, err := s.Receive(context.Background(), "a", false, 10*time.Second)
		if err != nil || m == nil {
			t.Fatal(m, err)
		}
		if seen[m.Text] {
			t.Fatalf("%s twice", m.Text)
		}
		seen[m.Text] = true
	}
	wg.Wait()
}

func TestGoals(t *testing.T) {
	s := fresh(t)
	s.SeedGoal("", "from file")
	s.SeedGoal("a", "part")
	if err := s.SetGoal("", "from human", []string{"a"}); err != nil {
		t.Fatal(err)
	}
	s.SeedGoal("", "from file") // restart with the same file keeps the human's goal
	g, err := s.Goal("a")
	if err != nil || g.Sandbox != "from human" || g.Agent != "part" || g.Version != 3 {
		t.Fatalf("%+v %v", g, err)
	}
	m, _ := s.Receive(context.Background(), "a", false, 0)
	if m == nil || m.Kind != "goal" || m.Source != Human || m.Text != "from human" {
		t.Fatalf("%+v", m)
	}
	s.SeedGoal("", "edited file")
	if g, _ := s.Goal("a"); g.Sandbox != "edited file" {
		t.Fatalf("%+v", g)
	}
	if h, _ := s.GoalHistory(); len(h) != 4 {
		t.Fatalf("history: %+v", h)
	}
}

func TestLimits(t *testing.T) {
	s := fresh(t)
	for range maxQueued {
		send(t, s, Agent, "normal", "x")
	}
	if _, err := s.Send(Message{Source: Agent, From: "b", To: "a", Priority: "normal", Text: "x"}); !errors.Is(err, ErrQueueFull) {
		t.Fatal(err)
	}
	send(t, s, Human, "normal", "the human always gets through")
	if err := s.SaveState("a", "k", strings.Repeat("é", maxState/4)); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveState("a", "k2", strings.Repeat("é", maxState/4)); !errors.Is(err, ErrStateFull) {
		t.Fatal(err)
	}
	if err := s.SaveState("b", "k", "each agent has its own"); err != nil {
		t.Fatal(err)
	}
	if v, ok, _ := s.LoadState("c", "k"); ok {
		t.Fatalf("read another agent's state: %q", v)
	}
}
