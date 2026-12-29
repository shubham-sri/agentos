// Package store keeps one sandbox's goals, message queues, saved state and event log.
//
// Who may write what is decided by who can open this file. It lives in a private host
// folder that is never mounted into a container, so a row with source "human" can only
// come from the agentos command. Agents reach the store through the gateway, which
// always writes source "agent" and the sender name taken from the agent's own pipe.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const (
	Human = "human"
	Agent = "agent"
	User  = "user" // recipient name for messages to the human

	maxQueued = 1000 // messages from agents waiting for one agent
	keepLog   = 50_000
	keepDone  = 10_000
	maxState  = 8 << 20
)

var Priorities = map[string]int{"low": 0, "normal": 1, "high": 2, "urgent": 3}

func priorityName(n int) string {
	for name, v := range Priorities {
		if v == n {
			return name
		}
	}
	return "normal"
}

var (
	ErrQueueFull = errors.New("the recipient's queue is full; try again later")
	ErrStateFull = errors.New("saved state is limited to 8 MB per agent; use /workspace for files")
)

const schema = `
CREATE TABLE IF NOT EXISTS goals(version INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, agent TEXT NOT NULL, text TEXT NOT NULL, origin TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS seeds(agent TEXT PRIMARY KEY, text TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS messages(id INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, source TEXT NOT NULL, sender TEXT NOT NULL,
  recipient TEXT NOT NULL, kind TEXT NOT NULL, priority INTEGER NOT NULL, text TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'queued');
CREATE INDEX IF NOT EXISTS queue ON messages(recipient, status);
CREATE TABLE IF NOT EXISTS state(agent TEXT, key TEXT, value TEXT NOT NULL, PRIMARY KEY(agent, key));
CREATE TABLE IF NOT EXISTS usage(agent TEXT, provider TEXT, model TEXT, calls INTEGER NOT NULL, input INTEGER NOT NULL, output INTEGER NOT NULL, usd REAL NOT NULL,
  PRIMARY KEY(agent, provider, model));
CREATE TABLE IF NOT EXISTS events(id INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, agent TEXT NOT NULL, kind TEXT NOT NULL, text TEXT NOT NULL);
`

type Store struct {
	db   *sql.DB
	stop chan struct{}
	mu   sync.Mutex
	wake chan struct{} // closed and replaced whenever something changes
}

func Open(path string) (*Store, error) {
	// Taking the write lock up front lets busy_timeout apply; upgrading a read lock fails at once.
	q := url.Values{"_txlock": {"immediate"}, "_pragma": {"busy_timeout(5000)", "journal_mode(WAL)", "synchronous(NORMAL)"}}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Opaque: (&url.URL{Path: path}).EscapedPath(), RawQuery: q.Encode()}).String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(schema + controlSchema + taskSchema + outsideSchema)
	if err == nil {
		err = migrate(db)
	}
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}
	s := &Store{db: db, stop: make(chan struct{}), wake: make(chan struct{})}
	go s.watch()
	return s, nil
}

func (s *Store) Close() error {
	close(s.stop)
	return s.db.Close()
}

// watch notices changes made by another process, such as agentos send.
func (s *Store) watch() {
	last := -1
	for {
		select {
		case <-s.stop:
			return
		case <-time.After(150 * time.Millisecond):
		}
		var v int
		if s.db.QueryRow("PRAGMA data_version").Scan(&v) == nil && v != last {
			last = v
			s.changed()
		}
	}
}

func (s *Store) changed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	close(s.wake)
	s.wake = make(chan struct{})
}

// Changed returns a channel that closes at the next change.
func (s *Store) Changed() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wake
}

func now() int64 { return time.Now().UnixMilli() }

// Goal is what an agent is working towards. Only the human sets either part.
type Goal struct {
	Sandbox string `json:"sandbox"`
	Agent   string `json:"agent"`
	Version int64  `json:"version"`
}

type GoalChange struct {
	Version int64
	At      time.Time
	Agent   string // empty: the whole sandbox
	Text    string
	Origin  string // config, human, human message or snapshot
}

func (s *Store) Goal(agent string) (g Goal, err error) {
	for _, part := range []struct {
		scope string
		text  *string
	}{{"", &g.Sandbox}, {agent, &g.Agent}} {
		var v int64
		err := s.db.QueryRow("SELECT version, text FROM goals WHERE agent=? ORDER BY version DESC LIMIT 1", part.scope).Scan(&v, part.text)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return g, err
		}
		g.Version = max(g.Version, v)
	}
	return g, nil
}

func (s *Store) GoalHistory() (out []GoalChange, err error) {
	rows, err := s.db.Query("SELECT version, at, agent, text, origin FROM goals ORDER BY version")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var g GoalChange
		var at int64
		if err := rows.Scan(&g.Version, &at, &g.Agent, &g.Text, &g.Origin); err != nil {
			return nil, err
		}
		g.At = time.UnixMilli(at)
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *Store) tx(f func(*sql.Tx) error) error {
	t, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer t.Rollback()
	if err := f(t); err != nil {
		return err
	}
	if err := t.Commit(); err != nil {
		return err
	}
	s.changed()
	return nil
}

// SeedGoal applies a goal from sandbox.toml, but only when the file's text changed.
// A goal set later by command therefore survives a restart.
func (s *Store) SeedGoal(agent, text string) error {
	return s.tx(func(t *sql.Tx) error {
		var old string
		err := t.QueryRow("SELECT text FROM seeds WHERE agent=?", agent).Scan(&old)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if old == text {
			return nil
		}
		if _, err := t.Exec("INSERT OR REPLACE INTO seeds VALUES(?,?)", agent, text); err != nil {
			return err
		}
		_, err = t.Exec("INSERT INTO goals(at,agent,text,origin) VALUES(?,?,?,'config')", now(), agent, text)
		return err
	})
}

// SetGoal records a goal from the human and tells every affected agent.
// An empty agent means the whole sandbox.
func (s *Store) SetGoal(agent, text string, notify []string) error {
	return s.tx(func(t *sql.Tx) error { return setGoal(t, agent, text, "human", notify) })
}

func setGoal(t *sql.Tx, agent, text, origin string, notify []string) error {
	if _, err := t.Exec("INSERT INTO goals(at,agent,text,origin) VALUES(?,?,?,?)", now(), agent, text, origin); err != nil {
		return err
	}
	for _, to := range notify {
		if _, err := t.Exec("INSERT INTO messages(at,source,sender,recipient,kind,priority,text) VALUES(?,?,?,?,'goal',?,?)",
			now(), Human, Human, to, Priorities["high"], text); err != nil {
			return err
		}
	}
	return nil
}

type Message struct {
	ID       int64  `json:"id"`
	Source   string `json:"source"` // human or agent, set by the kernel
	From     string `json:"from"`
	Kind     string `json:"kind"` // message or goal
	Priority string `json:"priority"`
	Text     string `json:"text"`
	SentAt   string `json:"sent_at"`
	To       string `json:"-"`
	Outside  bool   `json:"outside_content"` // may carry text from outside the sandbox; set by the kernel
}

// Send queues a message. Messages to the user go to the inbox. What a marked agent
// sends is marked, whatever m says.
func (s *Store) Send(m Message) (id int64, err error) {
	id, _, err = s.Post(m)
	return id, err
}

// Post is Send, and also reports whether the message was marked.
func (s *Store) Post(m Message) (id int64, outside bool, err error) {
	p, ok := Priorities[m.Priority]
	if !ok {
		return 0, false, fmt.Errorf("unknown priority %q", m.Priority)
	}
	err = s.tx(func(t *sql.Tx) error {
		if m.Source != Human {
			var n int
			if err := t.QueryRow("SELECT count(*) FROM messages WHERE recipient=? AND status='queued' AND source!='human'", m.To).Scan(&n); err != nil {
				return err
			}
			if n >= maxQueued && m.To != User {
				return ErrQueueFull
			}
		}
		if m.Source != Human && !m.Outside {
			if m.Outside, err = marked(t, m.From); err != nil {
				return err
			}
		}
		status := "queued"
		if m.To == User {
			status = "done" // nothing collects these one by one
		}
		r, err := t.Exec("INSERT INTO messages(at,source,sender,recipient,kind,priority,text,status,outside) VALUES(?,?,?,?,'message',?,?,?,?)",
			now(), m.Source, m.From, m.To, p, m.Text, status, m.Outside)
		if err != nil {
			return err
		}
		if id, err = r.LastInsertId(); err == nil && id%1000 == 0 {
			_, err = t.Exec("DELETE FROM messages WHERE status='done' AND id<=?", id-keepDone)
		}
		return err
	})
	return id, m.Outside, err
}

const messageCols = "id, at, source, sender, recipient, kind, priority, text, outside"

func scanMessage(scan func(...any) error) (m Message, err error) {
	var at int64
	var p int
	err = scan(&m.ID, &at, &m.Source, &m.From, &m.To, &m.Kind, &p, &m.Text, &m.Outside)
	m.Priority, m.SentAt = priorityName(p), time.UnixMilli(at).UTC().Format(time.RFC3339)
	return m, err
}

// Receive waits for the agent's next message: highest priority first, then human
// before agent, then oldest. Asking for the next message means the last is finished.
// It returns nil when nothing arrives in time.
func (s *Store) Receive(ctx context.Context, agent string, humanOnly bool, wait time.Duration) (*Message, error) {
	if err := s.Finish(agent); err != nil {
		return nil, err
	}
	timeout := time.NewTimer(wait)
	defer timeout.Stop()
	for {
		changed := s.Changed() // before looking, so nothing slips in between
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		m, err := scanMessage(s.db.QueryRow(`UPDATE messages SET status='delivered' WHERE id=(
			SELECT id FROM messages WHERE recipient=? AND status='queued' AND (source='human' OR NOT ?)
			ORDER BY priority DESC, source='human' DESC, id LIMIT 1) RETURNING `+messageCols, agent, humanOnly).Scan)
		if err == nil {
			return &m, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		select {
		case <-changed:
		case <-timeout.C:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Finish marks everything handed to the agent as dealt with.
func (s *Store) Finish(agent string) error {
	_, err := s.db.Exec("UPDATE messages SET status='done' WHERE recipient=? AND status='delivered'", agent)
	return err
}

// Pending counts messages that someone has yet to finish with.
func (s *Store) Pending(recipient string) (n int, err error) {
	err = s.db.QueryRow("SELECT count(*) FROM messages WHERE recipient=? AND status!='done'", recipient).Scan(&n)
	return n, err
}

// Requeue puts back one message that could not be handed over.
func (s *Store) Requeue(id int64) error {
	_, err := s.db.Exec("UPDATE messages SET status='queued' WHERE id=? AND status='delivered'", id)
	s.changed()
	return err
}

// Recover puts back messages an agent had when it was stopped or crashed.
func (s *Store) Recover() error {
	_, err := s.db.Exec("UPDATE messages SET status='queued' WHERE status='delivered'")
	return err
}

// Inbox returns the latest messages sent to the human, oldest first.
func (s *Store) Inbox(limit int) (out []Message, err error) {
	rows, err := s.db.Query("SELECT * FROM (SELECT "+messageCols+" FROM messages WHERE recipient=? ORDER BY id DESC LIMIT ?) ORDER BY id", User, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		m, err := scanMessage(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) SaveState(agent, key, value string) error {
	return s.tx(func(t *sql.Tx) error {
		var used int
		if err := t.QueryRow("SELECT coalesce(sum(length(CAST(value AS BLOB))+length(CAST(key AS BLOB))),0) FROM state WHERE agent=? AND key!=?", agent, key).Scan(&used); err != nil {
			return err
		}
		if used+len(key)+len(value) > maxState {
			return ErrStateFull
		}
		_, err := t.Exec("INSERT OR REPLACE INTO state VALUES(?,?,?)", agent, key, value)
		return err
	})
}

func (s *Store) LoadState(agent, key string) (value string, ok bool, err error) {
	err = s.db.QueryRow("SELECT value FROM state WHERE agent=? AND key=?", agent, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return value, err == nil, err
}

type Event struct {
	ID    int64
	At    time.Time
	Agent string
	Kind  string // output, message, network, model, code, goal, guard, outside or kernel
	Text  string
}

func (s *Store) Log(agent, kind, text string) error {
	r, err := s.db.Exec("INSERT INTO events(at,agent,kind,text) VALUES(?,?,?,?)", now(), agent, kind, text)
	if err != nil {
		return err
	}
	if id, _ := r.LastInsertId(); id%1000 == 0 {
		_, err = s.db.Exec("DELETE FROM events WHERE id<=?", id-keepLog)
	}
	return err
}

// Events returns events after an id, oldest first. With after < 0 it returns the
// latest ones instead.
func (s *Store) Events(after int64, agent string, limit int) (out []Event, err error) {
	q := "SELECT id, at, agent, kind, text FROM events WHERE id>? AND (?='' OR agent=?) ORDER BY id LIMIT ?"
	if after < 0 {
		q = "SELECT * FROM (SELECT id, at, agent, kind, text FROM events WHERE id>? AND (?='' OR agent=?) ORDER BY id DESC LIMIT ?) ORDER BY id"
	}
	rows, err := s.db.Query(q, after, agent, agent, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var e Event
		var at int64
		if err := rows.Scan(&e.ID, &at, &e.Agent, &e.Kind, &e.Text); err != nil {
			return nil, err
		}
		e.At = time.UnixMilli(at)
		out = append(out, e)
	}
	return out, rows.Err()
}

// Usage is what one agent has used of one model since the sandbox was created.
type Usage struct {
	Agent    string  `json:"agent"`
	Provider string  `json:"provider"`
	Model    string  `json:"model"`
	Calls    int64   `json:"calls"`
	Input    int64   `json:"input_tokens"`
	Output   int64   `json:"output_tokens"`
	USD      float64 `json:"usd"`
}

func (s *Store) AddUsage(u Usage) error {
	_, err := s.db.Exec(`INSERT INTO usage VALUES(?,?,?,1,?,?,?) ON CONFLICT DO UPDATE SET
		calls=calls+1, input=input+excluded.input, output=output+excluded.output, usd=usd+excluded.usd`,
		u.Agent, u.Provider, u.Model, u.Input, u.Output, u.USD)
	return err
}

func (s *Store) Spent(agent string) (usd float64, err error) {
	err = s.db.QueryRow("SELECT coalesce(sum(usd),0) FROM usage WHERE agent=?", agent).Scan(&usd)
	return usd, err
}

func (s *Store) Usage() (out []Usage, err error) {
	rows, err := s.db.Query("SELECT * FROM usage ORDER BY agent, provider, model")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var u Usage
		if err := rows.Scan(&u.Agent, &u.Provider, &u.Model, &u.Calls, &u.Input, &u.Output, &u.USD); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}
