package store

import (
	"path/filepath"
	"testing"
)

func TestSignatureFollowsOnlyWhatIsRestored(t *testing.T) {
	s := blank(t)
	s.SeedGoal("", "first")
	s.SaveState("a", "k", "1")
	sign := func() string {
		t.Helper()
		v, err := s.Signature()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	copy := filepath.Join(t.TempDir(), "copy.db")
	if err := s.Copy(copy); err != nil {
		t.Fatal(err)
	}
	before := sign()
	s.Log("a", "output", "hello")
	s.AddUsage(Usage{Agent: "a", USD: 1})
	s.SaveState("a", "k", "1")
	s.SetStopped(&Stop{Reason: "x"})
	if sign() != before {
		t.Error("changed though nothing did")
	}
	for name, change := range map[string]func(){
		"state":    func() { s.SaveState("a", "k", "2") },
		"message":  func() { s.FromHuman("a", []string{"a"}, "normal", "job", false) },
		"goal":     func() { s.SetGoal("", "second", nil) },
		"approval": func() { s.Hold(Approval{Agent: "a", Kind: "message"}) },
	} {
		change()
		if sign() == before {
			t.Errorf("%s: not noticed", name)
		}
		if err := s.Restore(copy); err != nil {
			t.Fatal(err)
		}
		if sign() != before {
			t.Errorf("%s: not undone", name)
		}
	}
	if st, _ := s.Stopped(); st == nil {
		t.Error("going back forgot the stop")
	}
}

func TestRestoreTakesNewTablesAndOldCopies(t *testing.T) {
	s := blank(t)
	s.Set("card:partner", "old card")
	s.Set("other", "old")
	s.db.Exec("CREATE TABLE later(x TEXT)")
	s.db.Exec("INSERT INTO later VALUES('one')")
	s.SaveState("a", "k", "1")
	copy := filepath.Join(t.TempDir(), "copy.db")
	if err := s.Copy(copy); err != nil {
		t.Fatal(err)
	}
	s.db.Exec("UPDATE later SET x='two'")
	s.db.Exec("ALTER TABLE state ADD COLUMN mark INTEGER NOT NULL DEFAULT 0") // after the copy was made
	s.db.Exec("UPDATE state SET value='2', mark=1")
	s.Set("card:partner", "new card")
	s.Set("other", "new")
	if err := s.Restore(copy); err != nil {
		t.Fatal(err)
	}
	var x, value string
	var mark int
	s.db.QueryRow("SELECT x FROM later").Scan(&x)
	s.db.QueryRow("SELECT value, mark FROM state").Scan(&value, &mark)
	card, _ := s.Get("card:partner")
	other, _ := s.Get("other")
	if x != "one" || value != "1" || mark != 0 || card != "new card" || other != "old" {
		t.Error(x, value, mark, card, other)
	}
	if err := s.Restore(filepath.Join(t.TempDir(), "none.db")); err == nil {
		t.Error("restored from nothing")
	}
}
