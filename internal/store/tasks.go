package store

import (
	"database/sql"
	"errors"
	"time"
)

// Tasks tie a request that crossed the border of the sandbox to its answer.

const taskSchema = `
CREATE TABLE IF NOT EXISTS tasks(incoming INTEGER NOT NULL, remote TEXT NOT NULL, id TEXT NOT NULL, agent TEXT NOT NULL, key TEXT NOT NULL, context TEXT NOT NULL,
  at INTEGER NOT NULL, updated INTEGER NOT NULL, state TEXT NOT NULL, question TEXT NOT NULL, answer TEXT NOT NULL DEFAULT '', approval INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY(incoming, remote, id), UNIQUE(incoming, remote, agent, key));
`

// States of a task. The last four are final.
const (
	TaskHeld     = "held" // waits for the human
	TaskWorking  = "working"
	TaskDone     = "done"
	TaskFailed   = "failed"
	TaskRejected = "rejected"
	TaskCanceled = "canceled"
)

const (
	maxOpenTasks = 100 // per caller
	keepTasks    = 30 * 24 * time.Hour
)

var ErrTooManyTasks = errors.New("too many open tasks; wait for one to end")

type Task struct {
	Incoming bool
	Remote   string // the caller or peer
	ID       string
	Agent    string // the agent here
	Key      string // the sender's id for the message, so sending twice does nothing twice
	Context  string
	At       time.Time
	Updated  time.Time
	State    string
	Question string
	Answer   string
	Approval int64
}

func (t Task) Open() bool { return t.State == TaskHeld || t.State == TaskWorking }

const taskCols = "incoming, remote, id, agent, key, context, at, updated, state, question, answer, approval"

func scanTask(scan func(...any) error) (t Task, err error) {
	var at, up int64
	err = scan(&t.Incoming, &t.Remote, &t.ID, &t.Agent, &t.Key, &t.Context, &at, &up, &t.State, &t.Question, &t.Answer, &t.Approval)
	t.At, t.Updated = time.UnixMilli(at), time.UnixMilli(up)
	return t, err
}

// OpenTask records a task, and in the same step delivers its message if there is one.
// If the task was recorded before, it returns that one and delivers nothing.
func (s *Store) OpenTask(t Task, m *Message) (out Task, err error) {
	err = s.tx(func(x *sql.Tx) error {
		out, err = scanTask(x.QueryRow("SELECT "+taskCols+" FROM tasks WHERE incoming=? AND remote=? AND agent=? AND key=?", t.Incoming, t.Remote, t.Agent, t.Key).Scan)
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var n int
		if err := x.QueryRow("SELECT count(*) FROM tasks WHERE incoming=? AND remote=? AND state IN ('held','working')", t.Incoming, t.Remote).Scan(&n); err != nil {
			return err
		}
		if n >= maxOpenTasks && t.Incoming {
			return ErrTooManyTasks
		}
		if _, err := x.Exec("DELETE FROM tasks WHERE updated<? AND state NOT IN ('held','working')", now()-keepTasks.Milliseconds()); err != nil {
			return err
		}
		// A peer that asked something back goes on with the same task.
		how := "INSERT"
		if !t.Incoming {
			how = "INSERT OR REPLACE"
		}
		if _, err := x.Exec(how+" INTO tasks("+taskCols+") VALUES(?,?,?,?,?,?,?,?,?,?,?,?)", t.Incoming, t.Remote, t.ID, t.Agent, t.Key, t.Context,
			now(), now(), t.State, t.Question, t.Answer, t.Approval); err != nil {
			return err
		}
		if m != nil {
			if err := insertMessage(x, *m); err != nil {
				return err
			}
		}
		out, err = scanTask(x.QueryRow("SELECT "+taskCols+" FROM tasks WHERE incoming=? AND remote=? AND id=?", t.Incoming, t.Remote, t.ID).Scan)
		return err
	})
	return out, err
}

// insertMessage delivers a message from a remote agent, so it is always marked.
func insertMessage(x *sql.Tx, m Message) error {
	_, err := x.Exec("INSERT INTO messages(at,source,sender,recipient,kind,priority,text,outside) VALUES(?,?,?,?,'message',?,?,1)",
		now(), Agent, m.From, m.To, Priorities["normal"], m.Text)
	return err
}

// Task returns nil if there is no such task.
func (s *Store) Task(incoming bool, remote, id string) (*Task, error) {
	return one(scanTask(s.db.QueryRow("SELECT "+taskCols+" FROM tasks WHERE incoming=? AND remote=? AND id=?", incoming, remote, id).Scan))
}

// TaskByKey finds a task by the id its sender gave the message.
func (s *Store) TaskByKey(incoming bool, remote, agent, key string) (*Task, error) {
	return one(scanTask(s.db.QueryRow("SELECT "+taskCols+" FROM tasks WHERE incoming=? AND remote=? AND agent=? AND key=?", incoming, remote, agent, key).Scan))
}

// OldestTask is the one that an agent's next answer belongs to.
func (s *Store) OldestTask(remote, agent string) (*Task, error) {
	return one(scanTask(s.db.QueryRow("SELECT "+taskCols+" FROM tasks WHERE incoming AND remote=? AND agent=? AND state='working' ORDER BY at, rowid LIMIT 1", remote, agent).Scan))
}

func one(t Task, err error) (*Task, error) {
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &t, err
}

// Tasks lists the latest first. An empty agent or state means any.
func (s *Store) Tasks(incoming bool, remote, agent, state string) (out []Task, err error) {
	rows, err := s.db.Query("SELECT "+taskCols+" FROM tasks WHERE incoming=? AND remote=? AND (?='' OR agent=?) AND (?='' OR state=?) ORDER BY updated DESC, rowid DESC",
		incoming, remote, agent, agent, state, state)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		t, err := scanTask(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// EndTask gives an open task its result. It reports whether the task was still open.
// With a message, that is delivered in the same step.
func (s *Store) EndTask(t Task, state, answer string, m *Message) (ended bool, err error) {
	err = s.tx(func(x *sql.Tx) error {
		r, err := x.Exec("UPDATE tasks SET state=?, answer=?, updated=? WHERE incoming=? AND remote=? AND id=? AND state IN ('held','working')",
			state, answer, now(), t.Incoming, t.Remote, t.ID)
		if err != nil {
			return err
		}
		n, _ := r.RowsAffected()
		if ended = n > 0; ended && m != nil {
			return insertMessage(x, *m)
		}
		return nil
	})
	return ended, err
}

// ContinueTask delivers a further message for an open task.
func (s *Store) ContinueTask(t Task, m Message) error {
	return s.tx(func(x *sql.Tx) error {
		if _, err := x.Exec("UPDATE tasks SET question=question||char(10)||?, updated=? WHERE incoming=? AND remote=? AND id=?", m.Text, now(), t.Incoming, t.Remote, t.ID); err != nil {
			return err
		}
		return insertMessage(x, m)
	})
}

// SettleHeld brings tasks that waited for the human up to date with the decisions.
func (s *Store) SettleHeld() error {
	var n int
	if err := s.db.QueryRow("SELECT count(*) FROM tasks JOIN approvals a ON a.id=approval WHERE state='held' AND a.status!='waiting'").Scan(&n); err != nil || n == 0 {
		return err
	}
	return s.tx(func(x *sql.Tx) error {
		_, err := x.Exec(`UPDATE tasks SET updated=?, state=CASE (SELECT status FROM approvals WHERE id=approval) WHEN 'done' THEN 'working' ELSE 'rejected' END
			WHERE state='held' AND (SELECT status FROM approvals WHERE id=approval)!='waiting'`, now())
		return err
	})
}

// FailTasks ends what an agent left unanswered when it finished.
func (s *Store) FailTasks(agent string) error {
	return s.tx(func(x *sql.Tx) error {
		_, err := x.Exec("UPDATE tasks SET state='failed', updated=? WHERE incoming AND agent=? AND state='working'", now(), agent)
		return err
	})
}
