package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// What the human controls: messages waiting to be read for goal changes, things held
// for approval, the emergency stop and snapshots.

const controlSchema = `
CREATE TABLE IF NOT EXISTS unread(id INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, scope TEXT NOT NULL, recipients TEXT NOT NULL, priority TEXT NOT NULL, text TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS approvals(id INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, agent TEXT NOT NULL, kind TEXT NOT NULL,
  recipient TEXT NOT NULL, priority TEXT NOT NULL, text TEXT NOT NULL, guard TEXT NOT NULL, reason TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'waiting');
CREATE TABLE IF NOT EXISTS meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);
`

const maxWaiting = 50 // approvals one agent can have open, so it cannot bury you in them

var ErrTooManyHeld = errors.New("too many requests are waiting for the human; try again later")

// Unread is a message from the human that a guard has yet to read for a goal change.
type Unread struct {
	ID         int64
	Scope      string // the agent it was sent to; empty: all of them
	Recipients []string
	Priority   string
	Text       string
}

// FromHuman sends the human's message. With read, a guard looks at it first, and
// agents get it once ReadDone is called.
func (s *Store) FromHuman(scope string, recipients []string, priority, text string, read bool) error {
	if _, ok := Priorities[priority]; !ok {
		return fmt.Errorf("unknown priority %q", priority)
	}
	return s.tx(func(t *sql.Tx) error {
		if !read {
			return deliver(t, recipients, priority, text)
		}
		_, err := t.Exec("INSERT INTO unread(at,scope,recipients,priority,text) VALUES(?,?,?,?,?)", now(), scope, strings.Join(recipients, " "), priority, text)
		return err
	})
}

func deliver(t *sql.Tx, recipients []string, priority, text string) error {
	for _, to := range recipients {
		if _, err := t.Exec("INSERT INTO messages(at,source,sender,recipient,kind,priority,text) VALUES(?,?,?,?,'message',?,?)",
			now(), Human, Human, to, Priorities[priority], text); err != nil {
			return err
		}
	}
	return nil
}

// NextUnread returns the oldest message still to be read, most urgent first, or nil.
func (s *Store) NextUnread() (*Unread, error) {
	var u Unread
	var to string
	err := s.db.QueryRow(`SELECT id, scope, recipients, priority, text FROM unread
		ORDER BY CASE priority WHEN 'urgent' THEN 0 WHEN 'high' THEN 1 WHEN 'normal' THEN 2 ELSE 3 END, id LIMIT 1`).
		Scan(&u.ID, &u.Scope, &to, &u.Priority, &u.Text)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	u.Recipients = strings.Fields(to)
	return &u, err
}

// ReadDone delivers a message that was read, and first the new goal if it set one.
func (s *Store) ReadDone(u *Unread, newGoal string) error {
	return s.tx(func(t *sql.Tx) error {
		r, err := t.Exec("DELETE FROM unread WHERE id=?", u.ID)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n == 0 {
			return nil // someone else delivered it
		}
		if newGoal != "" {
			if err := setGoal(t, u.Scope, newGoal, "human message", u.Recipients); err != nil {
				return err
			}
		}
		return deliver(t, u.Recipients, u.Priority, u.Text)
	})
}

// Approval is something held until the human decides.
type Approval struct {
	ID       int64     `json:"id"`
	At       time.Time `json:"at"`
	Agent    string    `json:"agent"`
	Kind     string    `json:"kind"` // message | code | host
	To       string    `json:"to"`   // the recipient, the language of the code, or host:port
	Priority string    `json:"priority"`
	Text     string    `json:"text"`
	Guard    string    `json:"guard"`
	Reason   string    `json:"reason"`
	Status   string    `json:"status"`          // waiting | approved | refused | done | expired
	Outside  bool      `json:"outside_content"` // the agent was marked when it asked
}

func (s *Store) Hold(a Approval) (id int64, err error) {
	err = s.tx(func(t *sql.Tx) error { id, err = hold(t, a); return err })
	return id, err
}

func hold(t *sql.Tx, a Approval) (id int64, err error) {
	var n int
	if err := t.QueryRow("SELECT count(*) FROM approvals WHERE agent=? AND status='waiting'", a.Agent).Scan(&n); err != nil {
		return 0, err
	}
	if n >= maxWaiting {
		return 0, ErrTooManyHeld
	}
	if !a.Outside {
		if a.Outside, err = marked(t, a.Agent); err != nil {
			return 0, err
		}
	}
	r, err := t.Exec("INSERT INTO approvals(at,agent,kind,recipient,priority,text,guard,reason,outside) VALUES(?,?,?,?,?,?,?,?,?)",
		now(), a.Agent, a.Kind, a.To, a.Priority, a.Text, a.Guard, a.Reason, a.Outside)
	if err != nil {
		return 0, err
	}
	return r.LastInsertId()
}

const approvalCols = "SELECT id, at, agent, kind, recipient, priority, text, guard, reason, status, outside FROM approvals "

func scanApproval(scan func(...any) error) (a Approval, err error) {
	var at int64
	err = scan(&a.ID, &at, &a.Agent, &a.Kind, &a.To, &a.Priority, &a.Text, &a.Guard, &a.Reason, &a.Status, &a.Outside)
	a.At = time.UnixMilli(at)
	return a, err
}

// Waiting lists what the human has yet to decide.
func (s *Store) Waiting() (out []Approval, err error) {
	rows, err := s.db.Query(approvalCols + "WHERE status='waiting' ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		a, err := scanApproval(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) Approval(id int64) (Approval, error) {
	return scanApproval(s.db.QueryRow(approvalCols+"WHERE id=?", id).Scan)
}

// Decide records the human's answer. An approved message is delivered at once. Its
// recipient, or an approved host, is no longer new to that agent.
func (s *Store) Decide(id int64, approve bool) (a Approval, err error) {
	err = s.tx(func(t *sql.Tx) error {
		status := "refused"
		if approve {
			status = "approved"
		}
		a, err = scanApproval(t.QueryRow("UPDATE approvals SET status=? WHERE id=? AND status='waiting' RETURNING id, at, agent, kind, recipient, priority, text, guard, reason, status, outside", status, id).Scan)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("nothing with number %d is waiting", id)
		}
		if err != nil || !approve || a.Kind == "code" {
			return err
		}
		kind := ToHost
		if a.Kind == "message" {
			kind = ToAgent
			if _, err := t.Exec("INSERT INTO messages(at,source,sender,recipient,kind,priority,text,outside) VALUES(?,?,?,?,'message',?,?,?)",
				now(), Agent, a.Agent, a.To, Priorities[a.Priority], a.Text, a.Outside); err != nil {
				return err
			}
		}
		if err := addContact(t, a.Agent, kind, a.To); err != nil {
			return err
		}
		_, err := t.Exec("UPDATE approvals SET status='done' WHERE id=?", id)
		return err
	})
	return a, err
}

// ExpireCode closes requests to run code whose agent is no longer there to get the result.
func (s *Store) ExpireCode() error {
	return s.tx(func(t *sql.Tx) error {
		_, err := t.Exec("UPDATE approvals SET status='expired' WHERE kind='code' AND status IN ('waiting','approved')")
		return err
	})
}

// Get reads a value kept with Set, or "".
func (s *Store) Get(key string) (value string, err error) {
	err = s.db.QueryRow("SELECT value FROM meta WHERE key=?", key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return value, err
}

// Set keeps a value; an empty one removes it.
func (s *Store) Set(key, value string) error {
	return s.tx(func(t *sql.Tx) error {
		if value == "" {
			_, err := t.Exec("DELETE FROM meta WHERE key=?", key)
			return err
		}
		_, err := t.Exec("INSERT OR REPLACE INTO meta VALUES(?,?)", key, value)
		return err
	})
}

// Stop says why everything was stopped. While one is recorded, nothing runs.
type Stop struct {
	At       time.Time `json:"at"`
	Agent    string    `json:"agent"`
	Guard    string    `json:"guard"` // empty: the human pressed stop
	Reason   string    `json:"reason"`
	Evidence string    `json:"evidence"`
	Snapshot string    `json:"snapshot"`
}

func (s *Store) Stopped() (*Stop, error) {
	text, err := s.Get("stopped")
	if err != nil || text == "" {
		return nil, err
	}
	var st Stop
	return &st, json.Unmarshal([]byte(text), &st)
}

func (s *Store) SetStopped(st *Stop) error {
	if st == nil {
		return s.Set("stopped", "")
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return s.Set("stopped", string(b))
}

// Copy writes the whole database to a new file.
func (s *Store) Copy(path string) error {
	_, err := s.db.Exec("VACUUM INTO ?", path)
	return err
}

// Restore brings back queues, saved state and goals from a copy. The log and the
// record of what was spent stay as they are, so going back never hides either. Marks
// go back only for the agents in restored, whose files went back too. Others stay marked.
func (s *Store) Restore(path string, restored ...string) error {
	path, done, err := upToDate(path)
	if err != nil {
		return err
	}
	defer done()
	if _, err := s.db.Exec("ATTACH DATABASE ? AS old", path); err != nil {
		return err
	}
	defer s.db.Exec("DETACH DATABASE old")
	return s.tx(func(t *sql.Tx) error {
		if err := unmark(t, restored); err != nil {
			return err
		}
		for _, q := range []string{
			"INSERT OR IGNORE INTO marks SELECT * FROM old.marks",
			"DELETE FROM contacts", "INSERT INTO contacts SELECT * FROM old.contacts",
			"DELETE FROM messages", "INSERT INTO messages SELECT * FROM old.messages",
			"DELETE FROM unread", "INSERT INTO unread SELECT * FROM old.unread",
			"DELETE FROM state", "INSERT INTO state SELECT * FROM old.state",
			"DELETE FROM approvals", "INSERT INTO approvals SELECT * FROM old.approvals",
			// Goals keep their history: each old one that differs is set again.
			`INSERT INTO goals(at,agent,text,origin) SELECT ` + fmt.Sprint(now()) + `, o.agent, o.text, 'snapshot' FROM old.goals o
			 WHERE o.version=(SELECT max(version) FROM old.goals WHERE agent=o.agent)
			 AND o.text!=coalesce((SELECT text FROM goals g WHERE g.agent=o.agent ORDER BY version DESC LIMIT 1),'')`,
		} {
			if _, err := t.Exec(q); err != nil {
				return err
			}
		}
		return nil
	})
}
