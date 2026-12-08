// Package audit is a trigger-based MySQL audit log that stores its rows in a separate schema.
package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	logsTable     = "super_audit_logs"
	registryTable = "super_audit_tracked_tables"
)

var seedExcluded = []string{
	"migrations", "password_resets", "password_reset_tokens", "sessions", "cache", "cache_locks",
	"jobs", "job_batches", "failed_jobs", "personal_access_tokens", "seaql_migrations",
}

var skipTypes = []string{
	"blob", "binary", "varbinary", "longblob", "mediumblob", "tinyblob", "geometry", "point",
	"linestring", "polygon", "multipoint", "multilinestring", "multipolygon", "geometrycollection", "geomcollection",
}

// Config holds the package settings. DB must be connected to the app schema.
type Config struct {
	Database       string // audit schema name
	DeltaLogging   bool
	ExcludedTables []string // read only when a table is first registered
}

// Auditor manages triggers, the registry and the logs.
type Auditor struct {
	db  *sql.DB
	cfg Config
}

// New returns an Auditor. An empty Database means "audit_db".
func New(db *sql.DB, cfg Config) *Auditor {
	if cfg.Database == "" {
		cfg.Database = "audit_db"
	}
	return &Auditor{db: db, cfg: cfg}
}

func ident(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }
func literal(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, "'", "''").Replace(s) + "'"
}

func (a *Auditor) qualified(table string) string { return ident(a.cfg.Database) + "." + ident(table) }

// Migrate creates the audit schema and its two tables.
func (a *Auditor) Migrate(ctx context.Context) error {
	statements := []string{
		"CREATE DATABASE IF NOT EXISTS " + ident(a.cfg.Database),
		"CREATE TABLE IF NOT EXISTS " + a.qualified(logsTable) + ` (
			id BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
			table_name VARCHAR(255) NOT NULL,
			record_id VARCHAR(255) NOT NULL,
			action VARCHAR(10) NOT NULL,
			old_data JSON NULL,
			new_data JSON NULL,
			user_id BIGINT UNSIGNED NULL,
			url TEXT NULL,
			payload JSON NULL,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NULL,
			INDEX idx_table_record (table_name, record_id),
			INDEX idx_action (action),
			INDEX idx_user_id (user_id),
			INDEX idx_created_at (created_at))`,
		"CREATE TABLE IF NOT EXISTS " + a.qualified(registryTable) + ` (
			id BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
			table_name VARCHAR(255) NOT NULL UNIQUE,
			enabled BOOLEAN NOT NULL DEFAULT TRUE,
			delta_logging_override BOOLEAN NULL,
			hidden_columns JSON NULL,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP)`,
	}
	for _, s := range statements {
		if _, err := a.db.ExecContext(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

func (a *Auditor) strings(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := a.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (a *Auditor) appTables(ctx context.Context) ([]string, error) {
	return a.strings(ctx, "SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_TYPE = 'BASE TABLE' ORDER BY TABLE_NAME")
}

// validate checks a user-supplied name against the catalog before it reaches any SQL.
func (a *Auditor) validate(ctx context.Context, table string) error {
	if table == logsTable || table == registryTable {
		return fmt.Errorf("table %q is protected and cannot be audited", table)
	}
	tables, err := a.appTables(ctx)
	if err != nil {
		return err
	}
	if !slices.Contains(tables, table) {
		return fmt.Errorf("table %q not found", table)
	}
	return nil
}

type entry struct {
	enabled bool
	delta   sql.NullBool
}

func (a *Auditor) entry(ctx context.Context, table string) (*entry, error) {
	var e entry
	err := a.db.QueryRowContext(ctx, "SELECT enabled, delta_logging_override FROM "+a.qualified(registryTable)+" WHERE table_name = ?", table).Scan(&e.enabled, &e.delta)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &e, err
}

func (a *Auditor) delta(e *entry) bool {
	if e != nil && e.delta.Valid {
		return e.delta.Bool
	}
	return a.cfg.DeltaLogging
}

// Setup registers unknown tables and (re)creates triggers. With no names it covers every
// enabled table. Naming a table does not enable one that is disabled; use Include.
func (a *Auditor) Setup(ctx context.Context, names ...string) ([]string, error) {
	tables := names
	if len(tables) == 0 {
		all, err := a.appTables(ctx)
		if err != nil {
			return nil, err
		}
		for _, t := range all {
			if t != logsTable && t != registryTable {
				tables = append(tables, t)
			}
		}
	}
	var done []string
	var failures []error
	for _, t := range tables {
		if err := a.validate(ctx, t); err != nil {
			failures = append(failures, err)
			continue
		}
		e, err := a.entry(ctx, t)
		if err != nil {
			return done, err
		}
		if e == nil {
			enabled := !slices.Contains(seedExcluded, t) && !slices.Contains(a.cfg.ExcludedTables, t)
			if _, err := a.db.ExecContext(ctx, "INSERT INTO "+a.qualified(registryTable)+" (table_name, enabled) VALUES (?, ?)", t, enabled); err != nil {
				return done, err
			}
			e = &entry{enabled: enabled}
		}
		if !e.enabled {
			continue
		}
		if err := a.createTriggers(ctx, t, a.delta(e)); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", t, err))
			continue
		}
		done = append(done, t)
	}
	return done, errors.Join(failures...)
}

// Drop removes the triggers of the named tables, or of every app table. The registry is untouched.
func (a *Auditor) Drop(ctx context.Context, names ...string) error {
	if len(names) == 0 {
		all, err := a.appTables(ctx)
		if err != nil {
			return err
		}
		names = all
	}
	for _, t := range names {
		if t == logsTable || t == registryTable {
			continue
		}
		if err := a.validate(ctx, t); err != nil {
			return err
		}
		for _, event := range []string{"insert", "update", "delete"} {
			if _, err := a.db.ExecContext(ctx, "DROP TRIGGER IF EXISTS "+ident("after_"+event+"_"+t)); err != nil {
				return err
			}
		}
	}
	return nil
}

// Rebuild drops and recreates triggers.
func (a *Auditor) Rebuild(ctx context.Context, names ...string) ([]string, error) {
	if err := a.Drop(ctx, names...); err != nil {
		return nil, err
	}
	return a.Setup(ctx, names...)
}

// IncludeOptions are the optional registry settings. Nil means "leave as it is".
type IncludeOptions struct {
	Delta         *bool
	HiddenColumns []string
}

// Include starts tracking a table.
func (a *Auditor) Include(ctx context.Context, table string, opts IncludeOptions) error {
	if err := a.validate(ctx, table); err != nil {
		return err
	}
	var hidden, delta any
	if opts.HiddenColumns != nil {
		b, err := json.Marshal(opts.HiddenColumns)
		if err != nil {
			return err
		}
		hidden = string(b)
	}
	if opts.Delta != nil {
		delta = *opts.Delta
	}
	_, err := a.db.ExecContext(ctx, "INSERT INTO "+a.qualified(registryTable)+` (table_name, enabled, delta_logging_override, hidden_columns) VALUES (?, TRUE, ?, ?)
		ON DUPLICATE KEY UPDATE enabled = TRUE, delta_logging_override = COALESCE(?, delta_logging_override), hidden_columns = COALESCE(?, hidden_columns)`,
		table, delta, hidden, delta, hidden)
	if err != nil {
		return err
	}
	present, err := a.triggerCount(ctx, table)
	if err != nil || (present == 3 && opts.Delta == nil) {
		return err
	}
	e, err := a.entry(ctx, table)
	if err != nil {
		return err
	}
	return a.createTriggers(ctx, table, a.delta(e))
}

// Exclude stops tracking a table. Existing log rows are kept.
func (a *Auditor) Exclude(ctx context.Context, table string) error {
	if err := a.validate(ctx, table); err != nil {
		return err
	}
	if _, err := a.db.ExecContext(ctx, "INSERT INTO "+a.qualified(registryTable)+" (table_name, enabled) VALUES (?, FALSE) ON DUPLICATE KEY UPDATE enabled = FALSE", table); err != nil {
		return err
	}
	return a.Drop(ctx, table)
}

func (a *Auditor) triggerCount(ctx context.Context, table string) (n int, err error) {
	err = a.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.TRIGGERS WHERE TRIGGER_SCHEMA = DATABASE() AND TRIGGER_NAME IN (?, ?, ?)",
		"after_insert_"+table, "after_update_"+table, "after_delete_"+table).Scan(&n)
	return
}

func (a *Auditor) createTriggers(ctx context.Context, table string, delta bool) error {
	keys, err := a.strings(ctx, "SELECT COLUMN_NAME FROM information_schema.KEY_COLUMN_USAGE WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND CONSTRAINT_NAME = 'PRIMARY'", table)
	if err != nil {
		return err
	}
	if len(keys) != 1 {
		return errors.New("needs a single-column primary key")
	}
	rows, err := a.db.QueryContext(ctx, "SELECT COLUMN_NAME, DATA_TYPE FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? ORDER BY ORDINAL_POSITION", table)
	if err != nil {
		return err
	}
	defer rows.Close()
	var columns []string
	for rows.Next() {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			return err
		}
		if !slices.Contains(skipTypes, strings.ToLower(kind)) {
			columns = append(columns, name)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := a.Drop(ctx, table); err != nil {
		return err
	}
	for _, s := range a.TriggerSQL(table, keys[0], columns, delta) {
		if _, err := a.db.ExecContext(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

// TriggerSQL returns the insert, update and delete trigger statements.
func (a *Auditor) TriggerSQL(table, key string, columns []string, delta bool) []string {
	object := func(prefix string) string {
		parts := make([]string, len(columns))
		for i, c := range columns {
			parts[i] = literal(c) + ", " + prefix + "." + ident(c)
		}
		return "JSON_OBJECT(" + strings.Join(parts, ", ") + ")"
	}
	insert := func(row, action, oldData, newData string) string {
		return "INSERT INTO " + a.qualified(logsTable) + " (table_name, record_id, action, user_id, url, payload, old_data, new_data, created_at) VALUES (" +
			literal(table) + ", " + row + "." + ident(key) + ", '" + action + "', @current_user_id, @current_url, @current_request_payload, " +
			oldData + ", " + newData + ", NOW());"
	}
	trigger := func(event, body string) string {
		return "CREATE TRIGGER " + ident("after_"+strings.ToLower(event)+"_"+table) + " AFTER " + event + " ON " + ident(table) + " FOR EACH ROW BEGIN " + body + " END"
	}

	var update strings.Builder
	update.WriteString("DECLARE o JSON DEFAULT JSON_OBJECT(); DECLARE n JSON DEFAULT JSON_OBJECT(); ")
	for _, c := range columns {
		path := literal(`$."` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(c) + `"`)
		fmt.Fprintf(&update, "IF NOT (BINARY OLD.%[1]s <=> BINARY NEW.%[1]s) THEN SET o = JSON_SET(o, %[2]s, OLD.%[1]s); SET n = JSON_SET(n, %[2]s, NEW.%[1]s); END IF; ", ident(c), path)
	}
	oldData, newData := "o", "n"
	if !delta {
		oldData, newData = object("OLD"), object("NEW")
	}
	update.WriteString("IF JSON_LENGTH(n) > 0 THEN " + insert("NEW", "update", oldData, newData) + " END IF;")

	return []string{
		trigger("INSERT", insert("NEW", "insert", "NULL", object("NEW"))),
		trigger("UPDATE", update.String()),
		trigger("DELETE", insert("OLD", "delete", object("OLD"), "NULL")),
	}
}
