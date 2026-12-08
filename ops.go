package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
)

// TableStatus is one registry row checked against the real triggers.
type TableStatus struct {
	Table    string
	Enabled  bool
	Triggers string // yes, no or partial
	Delta    *bool
	Hidden   []string
}

// Mismatch reports a registry row that disagrees with the database.
func (s TableStatus) Mismatch() bool {
	return (s.Enabled && s.Triggers != "yes") || (!s.Enabled && s.Triggers != "no")
}

// Status lists the registry, optionally for one table.
func (a *Auditor) Status(ctx context.Context, table string) ([]TableStatus, error) {
	rows, err := a.db.QueryContext(ctx, "SELECT table_name, enabled, delta_logging_override, hidden_columns FROM "+a.qualified(registryTable)+
		" WHERE ? = '' OR table_name = ? ORDER BY table_name", table, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TableStatus{}
	for rows.Next() {
		var s TableStatus
		var delta sql.NullBool
		var hidden []byte
		if err := rows.Scan(&s.Table, &s.Enabled, &delta, &hidden); err != nil {
			return nil, err
		}
		if delta.Valid {
			s.Delta = &delta.Bool
		}
		s.Hidden = []string{}
		if hidden != nil {
			if err := json.Unmarshal(hidden, &s.Hidden); err != nil {
				return nil, err
			}
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		n, err := a.triggerCount(ctx, out[i].Table)
		if err != nil {
			return nil, err
		}
		out[i].Triggers = map[int]string{0: "no", 3: "yes"}[n]
		if out[i].Triggers == "" {
			out[i].Triggers = "partial"
		}
	}
	return out, nil
}

// PruneOptions configure Prune.
type PruneOptions struct {
	Days      int
	Table     string
	DryRun    bool
	BatchSize int
}

// Prune deletes old rows in batches and returns how many were (or would be) deleted.
func (a *Auditor) Prune(ctx context.Context, o PruneOptions) (int64, error) {
	if o.BatchSize <= 0 {
		o.BatchSize = 5000
	}
	if o.Days < 0 {
		o.Days = 0
	}
	where := " WHERE created_at < NOW() - INTERVAL ? DAY"
	args := []any{o.Days}
	if o.Table != "" {
		where += " AND table_name = ?"
		args = append(args, o.Table)
	}
	var total int64
	if o.DryRun {
		err := a.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+a.qualified(logsTable)+where, args...).Scan(&total)
		return total, err
	}
	args = append(args, o.BatchSize)
	for {
		res, err := a.db.ExecContext(ctx, "DELETE FROM "+a.qualified(logsTable)+where+" LIMIT ?", args...)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
		if n < int64(o.BatchSize) {
			return total, nil
		}
	}
}

// Session says who is making the changes.
type Session struct {
	UserID  *uint64
	URL     string
	Payload map[string]any
}

// Statements returns the SQL that sets the session variables read by the triggers.
// Run them on the same connection as the writes.
func (s Session) Statements() (queries []string, args [][]any) {
	var user, url, payload any
	if s.UserID != nil {
		user = *s.UserID
	}
	if s.URL != "" {
		url = s.URL
	}
	if len(s.Payload) > 0 {
		masked := map[string]any{}
		for k, v := range s.Payload {
			switch strings.ToLower(k) {
			case "password", "password_confirmation", "secret", "_token":
				v = "********"
			}
			masked[k] = v
		}
		if b, err := json.Marshal(masked); err == nil {
			payload = string(b)
		}
	}
	return []string{"SET @current_user_id = ?", "SET @current_url = ?", "SET @current_request_payload = ?"},
		[][]any{{user}, {url}, {payload}}
}

// WithSession runs fn in a transaction carrying the session variables, then clears them
// so they do not leak to the next user of the pooled connection.
func (a *Auditor) WithSession(ctx context.Context, s Session, fn func(*sql.Tx) error) error {
	conn, err := a.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	defer func() {
		queries, args := Session{}.Statements()
		for i, q := range queries {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), q, args[i]...)
		}
	}()
	queries, args := s.Statements()
	for i, q := range queries {
		if _, err := conn.ExecContext(ctx, q, args[i]...); err != nil {
			return err
		}
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
