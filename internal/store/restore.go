package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
)

// Going back restores every table but these, so a table added later comes along by itself.
var notRestored = []string{
	"events", // the log
	"usage",  // money that was spent stays spent
	"tasks",  // what was sent to and answered for other machines; it stops things being sent twice
	"goals",  // keeps its history: each old one that differs is set again
	"seeds",  // what sandbox.toml says
	"meta",   // see keptMeta
	"marks",  // go back only together with the files of their agent
}

// Decisions of the human that going back must not undo: the stop itself, what code
// may do in this run, and which cards of others are trusted. And what belongs to tasks.
const keptMeta = "(key='stopped' OR key LIKE 'code:%' OR key LIKE 'card:%' OR key LIKE 'context:%' OR key LIKE 'task:%')"

const latestGoals = "SELECT agent, text FROM %[1]s.goals g WHERE version=(SELECT max(version) FROM %[1]s.goals WHERE agent=g.agent)"

type querier interface {
	Query(string, ...any) (*sql.Rows, error)
}

func names(q querier, query string, args ...any) (out []string, err error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func tables(q querier, schema string) ([]string, error) {
	return names(q, "SELECT name FROM "+schema+".sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
}

func columns(q querier, schema, table string) ([]string, error) {
	return names(q, "SELECT name FROM pragma_table_info(?, ?) ORDER BY cid", table, schema)
}

// Restore brings back queues, saved state, approvals and goals from a copy. The log and
// the record of what was spent stay as they are, so going back never hides either. Marks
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
		here, err := tables(t, "main")
		if err != nil {
			return err
		}
		there, err := tables(t, "old")
		if err != nil {
			return err
		}
		var run []string
		for _, table := range here {
			if slices.Contains(notRestored, table) || !slices.Contains(there, table) {
				continue
			}
			now, err := columns(t, "main", table)
			if err != nil {
				return err
			}
			old, err := columns(t, "old", table)
			if err != nil {
				return err
			}
			both := strings.Join(slices.DeleteFunc(now, func(c string) bool { return !slices.Contains(old, c) }), ", ")
			run = append(run, "DELETE FROM main."+table, "INSERT INTO main."+table+"("+both+") SELECT "+both+" FROM old."+table)
		}
		if err := unmark(t, restored); err != nil {
			return err
		}
		run = append(run, "INSERT OR IGNORE INTO main.marks SELECT * FROM old.marks", "DELETE FROM main.meta WHERE NOT "+keptMeta, "INSERT INTO main.meta SELECT * FROM old.meta WHERE NOT "+keptMeta,
			`INSERT INTO main.goals(at,agent,text,origin) SELECT `+fmt.Sprint(now())+`, o.agent, o.text, 'snapshot' FROM (`+fmt.Sprintf(latestGoals, "old")+`) o
			 WHERE o.text!=coalesce((SELECT text FROM main.goals g WHERE g.agent=o.agent ORDER BY version DESC LIMIT 1),'')`)
		for _, q := range run {
			if _, err := t.Exec(q); err != nil {
				return err
			}
		}
		return nil
	})
}

// Signature changes when something changes that Restore would bring back. The log and
// the spending do not count.
func (s *Store) Signature() (string, error) {
	t, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer t.Rollback()
	all, err := tables(t, "main")
	if err != nil {
		return "", err
	}
	queries := []string{fmt.Sprintf(latestGoals, "main") + " ORDER BY agent", "SELECT key, value FROM meta WHERE NOT " + keptMeta + " ORDER BY key",
		"SELECT agent, reason FROM marks ORDER BY agent"}
	for _, table := range all {
		if !slices.Contains(notRestored, table) {
			cols, err := columns(t, "main", table)
			if err != nil {
				return "", err
			}
			list := strings.Join(cols, ", ")
			queries = append(queries, "SELECT "+list+" FROM main."+table+" ORDER BY "+list)
		}
	}
	h := sha256.New()
	for _, q := range queries {
		fmt.Fprintf(h, "%q\n", q)
		if err := hashRows(t, h, q); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func hashRows(t *sql.Tx, w interface{ Write([]byte) (int, error) }, query string) error {
	rows, err := t.Query(query)
	if err != nil {
		return err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	row, to := make([]any, len(cols)), make([]any, len(cols))
	for i := range row {
		to[i] = &row[i]
	}
	for rows.Next() {
		if err := rows.Scan(to...); err != nil {
			return err
		}
		for _, v := range row {
			fmt.Fprintf(w, "%q,", fmt.Sprint(v))
		}
		w.Write([]byte("\n"))
	}
	return rows.Err()
}
