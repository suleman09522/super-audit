//! Trigger-based MySQL audit log that stores its rows in a separate schema.

use sqlx::{MySqlPool, Row};

#[cfg(feature = "loco")]
pub mod loco;
mod capture;
mod ops;
mod viewer;

pub use capture::{capture_request, pool_options, scope};
pub use ops::{PruneOptions, Session, TableStatus};
pub use viewer::{router, Filter, LogEntry, ViewerConfig};

const LOGS: &str = "super_audit_logs";
const REGISTRY: &str = "super_audit_tracked_tables";
const SEED_EXCLUDED: &[&str] = &[
    "migrations", "password_resets", "password_reset_tokens", "sessions", "cache", "cache_locks",
    "jobs", "job_batches", "failed_jobs", "personal_access_tokens", "seaql_migrations",
];
const SKIP_TYPES: &[&str] = &[
    "blob", "binary", "varbinary", "longblob", "mediumblob", "tinyblob", "geometry", "point",
    "linestring", "polygon", "multipoint", "multilinestring", "multipolygon", "geometrycollection", "geomcollection",
];

#[derive(Debug)]
pub enum Error {
    Db(sqlx::Error),
    Invalid(String),
}

impl std::fmt::Display for Error {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Error::Db(e) => write!(f, "{e}"),
            Error::Invalid(m) => f.write_str(m),
        }
    }
}
impl std::error::Error for Error {}
impl From<sqlx::Error> for Error {
    fn from(e: sqlx::Error) -> Self {
        Error::Db(e)
    }
}
pub type Result<T> = std::result::Result<T, Error>;

#[derive(Clone, Debug)]
pub struct Config {
    /// Audit schema name.
    pub database: String,
    pub delta_logging: bool,
    /// Read only when a table is first registered.
    pub excluded_tables: Vec<String>,
}

impl Default for Config {
    fn default() -> Self {
        Self { database: "audit_db".into(), delta_logging: true, excluded_tables: Vec::new() }
    }
}

/// Manages triggers, the registry and the logs. The pool must point at the app schema.
#[derive(Clone)]
pub struct Auditor {
    pool: MySqlPool,
    config: Config,
}

fn ident(s: &str) -> String {
    format!("`{}`", s.replace('`', "``"))
}

fn literal(s: &str) -> String {
    format!("'{}'", s.replace('\\', "\\\\").replace('\'', "''"))
}

impl Auditor {
    pub fn new(pool: MySqlPool, config: Config) -> Self {
        Self { pool, config }
    }

    fn qualified(&self, table: &str) -> String {
        format!("{}.{}", ident(&self.config.database), ident(table))
    }

    /// Creates the audit schema and its two tables.
    pub async fn migrate(&self) -> Result<()> {
        let statements = [
            format!("CREATE DATABASE IF NOT EXISTS {}", ident(&self.config.database)),
            format!(
                "CREATE TABLE IF NOT EXISTS {} (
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
                    INDEX idx_created_at (created_at))",
                self.qualified(LOGS)
            ),
            format!(
                "CREATE TABLE IF NOT EXISTS {} (
                    id BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
                    table_name VARCHAR(255) NOT NULL UNIQUE,
                    enabled BOOLEAN NOT NULL DEFAULT TRUE,
                    delta_logging_override BOOLEAN NULL,
                    hidden_columns JSON NULL,
                    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
                    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP)",
                self.qualified(REGISTRY)
            ),
        ];
        for s in &statements {
            sqlx::raw_sql(s).execute(&self.pool).await?;
        }
        Ok(())
    }

    async fn app_tables(&self) -> Result<Vec<String>> {
        Ok(sqlx::query_scalar(
            "SELECT CAST(TABLE_NAME AS CHAR) FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_TYPE = 'BASE TABLE' ORDER BY TABLE_NAME",
        )
        .fetch_all(&self.pool)
        .await?)
    }

    /// Checks a user-supplied name against the catalog before it reaches any SQL.
    async fn validate(&self, table: &str) -> Result<()> {
        if table == LOGS || table == REGISTRY {
            return Err(Error::Invalid(format!("table '{table}' is protected and cannot be audited")));
        }
        if !self.app_tables().await?.iter().any(|t| t == table) {
            return Err(Error::Invalid(format!("table '{table}' not found")));
        }
        Ok(())
    }

    /// (enabled, delta override) of a registry row.
    async fn entry(&self, table: &str) -> Result<Option<(bool, Option<bool>)>> {
        let sql = format!("SELECT enabled, delta_logging_override FROM {} WHERE table_name = ?", self.qualified(REGISTRY));
        let row = sqlx::query(&sql).bind(table).fetch_optional(&self.pool).await?;
        Ok(match row {
            Some(r) => Some((r.try_get(0)?, r.try_get(1)?)),
            None => None,
        })
    }

    /// Registers unknown tables and (re)creates triggers. An empty list covers every table.
    /// Naming a table does not enable one that is disabled; use `include`.
    pub async fn setup(&self, names: &[String]) -> Result<Vec<String>> {
        let tables = if names.is_empty() {
            self.app_tables().await?.into_iter().filter(|t| t != LOGS && t != REGISTRY).collect()
        } else {
            names.to_vec()
        };
        let (mut done, mut failures) = (Vec::new(), Vec::new());
        for t in tables {
            if let Err(e) = self.validate(&t).await {
                failures.push(e.to_string());
                continue;
            }
            let (enabled, delta) = match self.entry(&t).await? {
                Some(e) => e,
                None => {
                    let enabled = !SEED_EXCLUDED.contains(&t.as_str()) && !self.config.excluded_tables.contains(&t);
                    let sql = format!("INSERT INTO {} (table_name, enabled) VALUES (?, ?)", self.qualified(REGISTRY));
                    sqlx::query(&sql).bind(&t).bind(enabled).execute(&self.pool).await?;
                    (enabled, None)
                }
            };
            if !enabled {
                continue;
            }
            match self.create_triggers(&t, delta.unwrap_or(self.config.delta_logging)).await {
                Ok(()) => done.push(t),
                Err(e) => failures.push(format!("{t}: {e}")),
            }
        }
        if failures.is_empty() {
            Ok(done)
        } else {
            Err(Error::Invalid(failures.join("\n")))
        }
    }

    /// Removes triggers of the named tables, or of every table. The registry is untouched.
    pub async fn drop_triggers(&self, names: &[String]) -> Result<()> {
        let tables = if names.is_empty() { self.app_tables().await? } else { names.to_vec() };
        for t in tables.iter().filter(|t| *t != LOGS && *t != REGISTRY) {
            self.validate(t).await?;
            for event in ["insert", "update", "delete"] {
                let sql = format!("DROP TRIGGER IF EXISTS {}", ident(&format!("after_{event}_{t}")));
                sqlx::raw_sql(&sql).execute(&self.pool).await?;
            }
        }
        Ok(())
    }

    pub async fn rebuild(&self, names: &[String]) -> Result<Vec<String>> {
        self.drop_triggers(names).await?;
        self.setup(names).await
    }

    /// Starts tracking a table. `None` leaves a stored setting as it is.
    pub async fn include(&self, table: &str, delta: Option<bool>, hidden: Option<&[String]>) -> Result<()> {
        self.validate(table).await?;
        let hidden = hidden.map(|h| serde_json::json!(h).to_string());
        let sql = format!(
            "INSERT INTO {} (table_name, enabled, delta_logging_override, hidden_columns) VALUES (?, TRUE, ?, ?)
             ON DUPLICATE KEY UPDATE enabled = TRUE, delta_logging_override = COALESCE(?, delta_logging_override), hidden_columns = COALESCE(?, hidden_columns)",
            self.qualified(REGISTRY)
        );
        sqlx::query(&sql).bind(table).bind(delta).bind(&hidden).bind(delta).bind(&hidden).execute(&self.pool).await?;
        if delta.is_none() && self.trigger_count(table).await? == 3 {
            return Ok(());
        }
        let stored = self.entry(table).await?.and_then(|e| e.1);
        self.create_triggers(table, stored.unwrap_or(self.config.delta_logging)).await
    }

    /// Stops tracking a table. Existing log rows are kept.
    pub async fn exclude(&self, table: &str) -> Result<()> {
        self.validate(table).await?;
        let sql = format!(
            "INSERT INTO {} (table_name, enabled) VALUES (?, FALSE) ON DUPLICATE KEY UPDATE enabled = FALSE",
            self.qualified(REGISTRY)
        );
        sqlx::query(&sql).bind(table).execute(&self.pool).await?;
        self.drop_triggers(&[table.to_string()]).await
    }

    async fn trigger_count(&self, table: &str) -> Result<i64> {
        Ok(sqlx::query_scalar(
            "SELECT COUNT(*) FROM information_schema.TRIGGERS WHERE TRIGGER_SCHEMA = DATABASE() AND TRIGGER_NAME IN (?, ?, ?)",
        )
        .bind(format!("after_insert_{table}"))
        .bind(format!("after_update_{table}"))
        .bind(format!("after_delete_{table}"))
        .fetch_one(&self.pool)
        .await?)
    }

    async fn create_triggers(&self, table: &str, delta: bool) -> Result<()> {
        let keys: Vec<String> = sqlx::query_scalar(
            "SELECT CAST(COLUMN_NAME AS CHAR) FROM information_schema.KEY_COLUMN_USAGE WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND CONSTRAINT_NAME = 'PRIMARY'",
        )
        .bind(table)
        .fetch_all(&self.pool)
        .await?;
        if keys.len() != 1 {
            return Err(Error::Invalid("needs a single-column primary key".into()));
        }
        let rows = sqlx::query(
            "SELECT CAST(COLUMN_NAME AS CHAR), CAST(DATA_TYPE AS CHAR) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? ORDER BY ORDINAL_POSITION",
        )
        .bind(table)
        .fetch_all(&self.pool)
        .await?;
        let mut columns = Vec::new();
        for r in rows {
            let kind: String = r.try_get(1)?;
            if !SKIP_TYPES.contains(&kind.to_lowercase().as_str()) {
                columns.push(r.try_get::<String, _>(0)?);
            }
        }
        self.drop_triggers(&[table.to_string()]).await?;
        for s in self.trigger_sql(table, &keys[0], &columns, delta) {
            sqlx::raw_sql(&s).execute(&self.pool).await?;
        }
        Ok(())
    }

    /// The insert, update and delete trigger statements.
    pub fn trigger_sql(&self, table: &str, key: &str, columns: &[String], delta: bool) -> [String; 3] {
        let object = |prefix: &str| {
            let parts: Vec<String> = columns.iter().map(|c| format!("{}, {prefix}.{}", literal(c), ident(c))).collect();
            format!("JSON_OBJECT({})", parts.join(", "))
        };
        let insert = |row: &str, action: &str, old: &str, new: &str| {
            format!(
                "INSERT INTO {} (table_name, record_id, action, user_id, url, payload, old_data, new_data, created_at) VALUES ({}, {row}.{}, '{action}', @current_user_id, @current_url, @current_request_payload, {old}, {new}, NOW());",
                self.qualified(LOGS),
                literal(table),
                ident(key)
            )
        };
        let trigger = |event: &str, body: String| {
            format!(
                "CREATE TRIGGER {} AFTER {event} ON {} FOR EACH ROW BEGIN {body} END",
                ident(&format!("after_{}_{table}", event.to_lowercase())),
                ident(table)
            )
        };
        let mut update = String::from("DECLARE o JSON DEFAULT JSON_OBJECT(); DECLARE n JSON DEFAULT JSON_OBJECT(); ");
        for c in columns {
            let path = literal(&format!("$.\"{}\"", c.replace('\\', "\\\\").replace('"', "\\\"")));
            let c = ident(c);
            update += &format!("IF NOT (BINARY OLD.{c} <=> BINARY NEW.{c}) THEN SET o = JSON_SET(o, {path}, OLD.{c}); SET n = JSON_SET(n, {path}, NEW.{c}); END IF; ");
        }
        let (old, new) = if delta { ("o".to_string(), "n".to_string()) } else { (object("OLD"), object("NEW")) };
        update += &format!("IF JSON_LENGTH(n) > 0 THEN {} END IF;", insert("NEW", "update", &old, &new));

        [
            trigger("INSERT", insert("NEW", "insert", "NULL", &object("NEW"))),
            trigger("UPDATE", update),
            trigger("DELETE", insert("OLD", "delete", &object("OLD"), "NULL")),
        ]
    }
}
