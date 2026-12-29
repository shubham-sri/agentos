package store

import (
	"context"
	"path/filepath"
	"testing"
)

func blank(t *testing.T) *Store {
	s, err := Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func take(t *testing.T, s *Store, agent string) string {
	m, err := s.Receive(context.Background(), agent, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if m == nil {
		return ""
	}
	return m.Kind + ":" + m.Source + ":" + m.Text
}

func TestUnreadMessageWaitsForGuardThenBringsItsGoal(t *testing.T) {
	s := blank(t)
	s.SeedGoal("", "old")
	s.FromHuman("", []string{"a", "b"}, "normal", "only three tools", true)
	if m := take(t, s, "a"); m != "" {
		t.Fatalf("delivered before it was read: %s", m)
	}
	u, err := s.NextUnread()
	if err != nil || u == nil || len(u.Recipients) != 2 {
		t.Fatal(u, err)
	}
	for range 2 { // the second time must change nothing
		if err := s.ReadDone(u, "new"); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []string{"goal:human:new", "message:human:only three tools", ""} {
		if got := take(t, s, "b"); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	if h, _ := s.GoalHistory(); len(h) != 2 || h[1].Origin != "human message" {
		t.Errorf("%+v", h)
	}
}

func TestApprovedMessageStaysFromTheAgent(t *testing.T) {
	s := blank(t)
	id, err := s.Hold(Approval{Agent: "a", Kind: "message", To: "b", Priority: "high", Text: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	no, _ := s.Hold(Approval{Agent: "a", Kind: "message", To: "b", Priority: "high", Text: "no"})
	if m := take(t, s, "b"); m != "" {
		t.Fatalf("delivered while held: %s", m)
	}
	if _, err := s.Decide(id, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(id, true); err == nil {
		t.Error("approved twice")
	}
	s.Decide(no, false)
	if m := take(t, s, "b"); m != "message:agent:hi" {
		t.Errorf("got %q", m)
	}
	if m := take(t, s, "b"); m != "" {
		t.Errorf("a refused message arrived: %q", m)
	}
}

func TestHeldRequestsAreLimited(t *testing.T) {
	s := blank(t)
	for range maxWaiting {
		if _, err := s.Hold(Approval{Agent: "a", Kind: "message"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Hold(Approval{Agent: "a", Kind: "message"}); err != ErrTooManyHeld {
		t.Errorf("got %v", err)
	}
}

func TestRestoreKeepsLogAndSpending(t *testing.T) {
	s := blank(t)
	s.SeedGoal("", "first")
	s.SaveState("a", "k", "old")
	s.FromHuman("a", []string{"a"}, "normal", "job", false)
	copy := filepath.Join(t.TempDir(), "copy.db")
	if err := s.Copy(copy); err != nil {
		t.Fatal(err)
	}
	take(t, s, "a")
	s.SaveState("a", "k", "new")
	s.SetGoal("", "second", nil)
	s.AddUsage(Usage{Agent: "a", USD: 3})
	s.Log("a", "output", "later")
	if err := s.Restore(copy); err != nil {
		t.Fatal(err)
	}
	if v, _, _ := s.LoadState("a", "k"); v != "old" {
		t.Errorf("state %q", v)
	}
	if m := take(t, s, "a"); m != "message:human:job" {
		t.Errorf("queue: %q", m)
	}
	if g, _ := s.Goal("a"); g.Sandbox != "first" {
		t.Errorf("goal %+v", g)
	}
	if h, _ := s.GoalHistory(); len(h) != 3 {
		t.Errorf("history was lost: %+v", h)
	}
	if usd, _ := s.Spent("a"); usd != 3 {
		t.Errorf("spending was reset to %v", usd)
	}
	if e, _ := s.Events(-1, "", 9); len(e) != 1 {
		t.Errorf("log: %+v", e)
	}
	if err := s.Restore(copy); err != nil {
		t.Errorf("a second restore: %v", err)
	}
}
