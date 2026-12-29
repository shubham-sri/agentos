package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// before is the schema of version 0.1, with what a used sandbox holds.
const before = `
CREATE TABLE goals(version INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, agent TEXT NOT NULL, text TEXT NOT NULL, origin TEXT NOT NULL);
CREATE TABLE seeds(agent TEXT PRIMARY KEY, text TEXT NOT NULL);
CREATE TABLE messages(id INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, source TEXT NOT NULL, sender TEXT NOT NULL,
  recipient TEXT NOT NULL, kind TEXT NOT NULL, priority INTEGER NOT NULL, text TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'queued');
CREATE INDEX queue ON messages(recipient, status);
CREATE TABLE state(agent TEXT, key TEXT, value TEXT NOT NULL, PRIMARY KEY(agent, key));
CREATE TABLE usage(agent TEXT, provider TEXT, model TEXT, calls INTEGER NOT NULL, input INTEGER NOT NULL, output INTEGER NOT NULL, usd REAL NOT NULL,
  PRIMARY KEY(agent, provider, model));
CREATE TABLE events(id INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, agent TEXT NOT NULL, kind TEXT NOT NULL, text TEXT NOT NULL);
CREATE TABLE unread(id INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, scope TEXT NOT NULL, recipients TEXT NOT NULL, priority TEXT NOT NULL, text TEXT NOT NULL);
CREATE TABLE approvals(id INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, agent TEXT NOT NULL, kind TEXT NOT NULL,
  recipient TEXT NOT NULL, priority TEXT NOT NULL, text TEXT NOT NULL, guard TEXT NOT NULL, reason TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'waiting');
CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE tasks(incoming INTEGER NOT NULL, remote TEXT NOT NULL, id TEXT NOT NULL, agent TEXT NOT NULL, key TEXT NOT NULL, context TEXT NOT NULL,
  at INTEGER NOT NULL, updated INTEGER NOT NULL, state TEXT NOT NULL, question TEXT NOT NULL, answer TEXT NOT NULL DEFAULT '', approval INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY(incoming, remote, id), UNIQUE(incoming, remote, agent, key));
INSERT INTO messages(at,source,sender,recipient,kind,priority,text) VALUES(1,'human','human','quiet','message',1,'from you');
INSERT INTO messages(at,source,sender,recipient,kind,priority,text) VALUES(1,'agent','partner','quiet','message',0,'from afar');
INSERT INTO messages(at,source,sender,recipient,kind,priority,text,status) VALUES(1,'agent','quiet','writer','message',1,'hi','done');
INSERT INTO approvals(at,agent,kind,recipient,priority,text,guard,reason) VALUES(1,'quiet','message','online','normal','held','g','r');
INSERT INTO tasks(incoming,remote,id,agent,key,context,at,updated,state,question) VALUES(1,'partner','t','quiet','k','c',1,1,'working','q');
INSERT INTO events(at,agent,kind,text) VALUES(1,'online','network','connected to example.com:443');
INSERT INTO events(at,agent,kind,text) VALUES(1,'coder','network','code connected to example.com:443');
INSERT INTO events(at,agent,kind,text) VALUES(1,'quiet','network','blocked connection to example.com:443: no');
`

func oldDatabase(t *testing.T) string {
	file := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(before); err != nil {
		t.Fatal(err)
	}
	return file
}

func isMarked(t *testing.T, s *Store, agent string) bool {
	t.Helper()
	m, err := s.Marked(agent)
	if err != nil {
		t.Fatal(err)
	}
	return m != nil
}

func known(t *testing.T, s *Store, agent, kind, target string) bool {
	t.Helper()
	ok, err := s.Contact(agent, kind, target)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func TestOldDatabaseOpensAndKeepsWhatItKnows(t *testing.T) {
	file := oldDatabase(t)
	for range 2 { // the second time there is nothing left to change
		s := open(t, file)
		for agent, want := range map[string]bool{"online": true, "coder": true, "quiet": false, "writer": false} {
			if isMarked(t, s, agent) != want {
				t.Errorf("%s: marked is %v", agent, !want)
			}
		}
		if !known(t, s, "online", ToHost, "example.com:443") || known(t, s, "online", ToHost, "other.com:443") {
			t.Error("known hosts were lost, or made up")
		}
		if w, err := s.Waiting(); err != nil || len(w) != 1 || w[0].Text != "held" || w[0].Outside {
			t.Errorf("%+v %v", w, err)
		}
	}
	s := open(t, file)
	for _, outside := range []bool{false, true} { // yours first, then the one from afar
		if m, err := s.Receive(context.Background(), "quiet", false, 0); err != nil || m == nil || m.Outside != outside {
			t.Errorf("%+v %v", m, err)
		}
	}
}

func TestOldSnapshotCanBeRestored(t *testing.T) {
	old, s := oldDatabase(t), blank(t)
	for range 2 {
		if err := s.Restore(old, "online", "quiet"); err != nil {
			t.Fatal(err)
		}
	}
	if !isMarked(t, s, "online") || isMarked(t, s, "quiet") {
		t.Error("wrong marks")
	}
}

func TestMarkIsCarriedOnByTheStore(t *testing.T) {
	s := blank(t)
	post := func(from string) bool {
		_, outside, err := s.Post(Message{Source: Agent, From: from, To: "b", Priority: "normal", Text: "x"})
		if err != nil {
			t.Fatal(err)
		}
		return outside
	}
	early, _ := s.Hold(Approval{Agent: "a", Kind: "message", To: "b", Priority: "normal", Text: "early"})
	if post("a") {
		t.Error("marked too soon")
	}
	for _, want := range []bool{true, false} {
		if first, err := s.Mark("a", "why"); err != nil || first != want {
			t.Error(first, err)
		}
	}
	late, _ := s.Hold(Approval{Agent: "a", Kind: "message", To: "b", Priority: "normal", Text: "late"})
	if !post("a") || post("c") {
		t.Error("the wrong messages are marked")
	}
	s.Decide(early, true)
	s.Decide(late, true)
	want := []bool{false, true, false, false, true}
	for i := range want {
		if m, _ := s.Receive(context.Background(), "b", false, 0); m == nil || m.Outside != want[i] {
			t.Errorf("message %d: %+v", i, m)
		}
	}
}

func TestMarkGoesOnlyWithTheFiles(t *testing.T) {
	s := blank(t)
	s.Mark("early", "x")
	copy := filepath.Join(t.TempDir(), "copy.db")
	if err := s.Copy(copy); err != nil {
		t.Fatal(err)
	}
	s.Mark("late", "x")
	s.Mark("nofiles", "x")
	known(t, s, "clean", ToHost, "h:1")
	if err := s.Restore(copy, "early", "late"); err != nil {
		t.Fatal(err)
	}
	if !isMarked(t, s, "early") || isMarked(t, s, "late") || !isMarked(t, s, "nofiles") {
		t.Error("after going back")
	}
	if err := s.Reset([]string{"early"}); err != nil {
		t.Fatal(err)
	}
	if isMarked(t, s, "early") || !isMarked(t, s, "nofiles") {
		t.Error("after a reset")
	}
}

func TestHostApprovalIsForOneAgentAndPlace(t *testing.T) {
	s := blank(t)
	for _, a := range []string{"a", "b"} {
		if !known(t, s, a, ToHost, "before:443") {
			t.Error("an unmarked agent was held up")
		}
		s.Mark(a, "x")
	}
	ask := func(want string) int64 {
		t.Helper()
		id, status, err := s.AskHost(Approval{Agent: "a", To: "new:443"})
		if err != nil || status != want {
			t.Fatalf("%s %v, want %s", status, err, want)
		}
		return id
	}
	id := ask("new")
	if ask("waiting") != id {
		t.Error("asked twice")
	}
	s.Decide(id, false)
	ask("refused")
	s.ForgetRefusals()
	id = ask("new")
	if a, err := s.Decide(id, true); err != nil || a.Kind != "host" || !a.Outside {
		t.Errorf("%+v %v", a, err)
	}
	ask("done")
	for _, c := range []struct {
		agent, kind, target string
		want                bool
	}{{"a", ToHost, "new:443", true}, {"a", ToHost, "before:443", true}, {"a", ToHost, "new:80", false}, {"a", ToAgent, "new:443", false}, {"b", ToHost, "new:443", false}} {
		if known(t, s, c.agent, c.kind, c.target) != c.want {
			t.Errorf("%+v", c)
		}
	}
	if m, _ := s.Receive(context.Background(), "new:443", false, 0); m != nil {
		t.Error("approving a host sent a message")
	}
}
