package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// The outside mark. An agent gets it before it is handed anything that may carry text
// from outside the sandbox, and everything it says afterwards carries it on. Nothing an
// agent can ask for removes it: only Reset and Restore do, and both are the human's.
//
// Contacts are the hosts and agents one agent has dealt with. Those from before its
// mark were its own choice; a new one afterwards may be the choice of whoever wrote
// what it read.

const outsideSchema = `
CREATE TABLE IF NOT EXISTS marks(agent TEXT PRIMARY KEY, at INTEGER NOT NULL, reason TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS contacts(agent TEXT NOT NULL, kind TEXT NOT NULL, target TEXT NOT NULL, at INTEGER NOT NULL, PRIMARY KEY(agent, kind, target));
`

// Kinds of contacts.
const (
	ToHost  = "host"
	ToAgent = "agent"
)

const maxContacts = 1000 // of one kind for one agent; later ones count as new

// migrate brings a database made before marks existed up to date. What its log and
// queues show decides who is marked, so an update does not clear anyone.
func migrate(db *sql.DB) error {
	t, err := db.Begin() // takes the write lock, so two processes cannot both do this
	if err != nil {
		return err
	}
	defer t.Rollback()
	var n int
	if err := t.QueryRow("SELECT count(*) FROM pragma_table_info('messages') WHERE name='outside'").Scan(&n); err != nil || n > 0 {
		return err
	}
	for _, q := range []string{
		"ALTER TABLE messages ADD COLUMN outside INTEGER NOT NULL DEFAULT 0",
		"ALTER TABLE approvals ADD COLUMN outside INTEGER NOT NULL DEFAULT 0",
		"UPDATE messages SET outside=1 WHERE source='agent' AND sender IN (SELECT remote FROM tasks)",
		"UPDATE approvals SET outside=1 WHERE agent IN (SELECT remote FROM tasks)",
		`INSERT OR IGNORE INTO marks SELECT agent, min(at), 'it used the internet before AgentOS kept this mark' FROM events
			WHERE kind='network' AND (text LIKE 'connected to %' OR text LIKE 'code connected to %') GROUP BY agent`,
		`INSERT OR IGNORE INTO marks SELECT recipient, min(at), 'it got a message from another sandbox' FROM messages
			WHERE outside AND status!='queued' GROUP BY recipient`,
		"INSERT OR IGNORE INTO contacts SELECT agent, 'host', substr(text, 14), at FROM events WHERE kind='network' AND text LIKE 'connected to %'",
		"INSERT OR IGNORE INTO contacts SELECT sender, 'agent', recipient, at FROM messages WHERE source='agent' AND recipient!='user'",
		"INSERT OR IGNORE INTO contacts SELECT recipient, 'agent', sender, at FROM messages WHERE source='agent' AND recipient!='user' AND status!='queued'",
	} {
		if _, err := t.Exec(q); err != nil {
			return err
		}
	}
	return t.Commit()
}

// Mark says since when, and why, an agent may have read text from outside.
type Mark struct {
	At     time.Time `json:"at"`
	Reason string    `json:"reason"`
}

// Marked returns an agent's mark, or nil.
func (s *Store) Marked(agent string) (*Mark, error) {
	var at int64
	var m Mark
	err := s.db.QueryRow("SELECT at, reason FROM marks WHERE agent=?", agent).Scan(&at, &m.Reason)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	m.At = time.UnixMilli(at)
	return &m, err
}

// Mark marks an agent. It must be called before the agent gets what the mark is for.
// It reports whether the agent was unmarked until now.
func (s *Store) Mark(agent, reason string) (first bool, err error) {
	if m, err := s.Marked(agent); err != nil || m != nil {
		return false, err
	}
	err = s.tx(func(t *sql.Tx) error {
		r, err := t.Exec("INSERT OR IGNORE INTO marks VALUES(?,?,?)", agent, now(), reason)
		if err == nil {
			n, _ := r.RowsAffected()
			first = n > 0
		}
		return err
	})
	return first, err
}

func marked(t *sql.Tx, agent string) (yes bool, err error) {
	err = t.QueryRow("SELECT EXISTS(SELECT 1 FROM marks WHERE agent=?)", agent).Scan(&yes)
	return yes, err
}

func addContact(t *sql.Tx, agent, kind, target string) error {
	_, err := t.Exec("INSERT OR IGNORE INTO contacts VALUES(?,?,?,?)", agent, kind, target, now())
	return err
}

func unmark(t *sql.Tx, agents []string) error {
	for _, a := range agents {
		if _, err := t.Exec("DELETE FROM marks WHERE agent=?", a); err != nil {
			return err
		}
	}
	return nil
}

// Contact reports whether an agent may turn to a host or another agent without being
// new to it. Anyone is fine for an unmarked agent, and is remembered. Looking at the
// mark and remembering are one step, so a mark cannot slip in between.
func (s *Store) Contact(agent, kind, target string) (known bool, err error) {
	if err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM contacts WHERE agent=? AND kind=? AND target=?)", agent, kind, target).Scan(&known); err != nil || known {
		return known, err
	}
	err = s.tx(func(t *sql.Tx) error {
		is, err := marked(t, agent)
		if known = !is; err != nil || is {
			return err
		}
		var n int
		if err := t.QueryRow("SELECT count(*) FROM contacts WHERE agent=? AND kind=?", agent, kind).Scan(&n); err != nil || n >= maxContacts {
			return err
		}
		return addContact(t, agent, kind, target)
	})
	return known, err
}

// Heard remembers that an agent was given a message from another, so that it may answer.
func (s *Store) Heard(agent, from string) error {
	return s.tx(func(t *sql.Tx) error { return addContact(t, agent, ToAgent, from) })
}

// AskHost returns the human's standing decision on a connection, and asks for one if
// there is none: status is new, waiting, refused or done. A refusal counts until the
// next run.
func (s *Store) AskHost(a Approval) (id int64, status string, err error) {
	a.Kind = "host"
	err = s.tx(func(t *sql.Tx) error {
		err := t.QueryRow("SELECT id, status FROM approvals WHERE agent=? AND kind='host' AND recipient=? AND status IN ('waiting','refused') ORDER BY id DESC LIMIT 1", a.Agent, a.To).Scan(&id, &status)
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var known bool // approved a moment ago
		if err := t.QueryRow("SELECT EXISTS(SELECT 1 FROM contacts WHERE agent=? AND kind='host' AND target=?)", a.Agent, a.To).Scan(&known); err != nil {
			return err
		}
		if status = "done"; !known {
			status = "new"
			id, err = hold(t, a)
			return err
		}
		return nil
	})
	return id, status, err
}

// ForgetRefusals lets agents ask again about hosts that were refused in an earlier run.
func (s *Store) ForgetRefusals() error {
	_, err := s.db.Exec("UPDATE approvals SET status='expired' WHERE kind='host' AND status='refused'")
	return err
}

// Reset forgets everything agents were given or kept, marks included. The caller has
// emptied the workspaces of these agents first; any other keeps its mark. Goals, the
// log and what was spent stay.
func (s *Store) Reset(emptied []string) error {
	return s.tx(func(t *sql.Tx) error {
		if err := unmark(t, emptied); err != nil {
			return err
		}
		for _, table := range []string{"messages", "unread", "state", "approvals", "tasks", "contacts"} {
			if _, err := t.Exec("DELETE FROM " + table); err != nil {
				return err
			}
		}
		_, err := t.Exec("DELETE FROM meta WHERE key='stopped' OR key LIKE 'context:%' OR key LIKE 'task:%'")
		return err
	})
}

// upToDate copies a saved database and migrates the copy, so that one saved by an older
// version can be restored and is itself never changed.
func upToDate(path string) (copied string, done func(), err error) {
	dir, err := os.MkdirTemp(filepath.Dir(path), "restore-")
	if err != nil {
		return "", nil, err
	}
	done = func() { os.RemoveAll(dir) }
	data, err := os.ReadFile(path)
	copied = filepath.Join(dir, "state.db")
	if err == nil {
		err = os.WriteFile(copied, data, 0o600)
	}
	if err == nil {
		var old *Store
		if old, err = Open(copied); err == nil {
			err = old.Close()
		}
	}
	if err != nil {
		done()
		return "", nil, fmt.Errorf("reading %s: %w", path, err)
	}
	return copied, done, nil
}
