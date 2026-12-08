use serde_json::{Map, Value};
use sqlx::{Connection, MySqlConnection, Row};

use crate::{Auditor, Result, LOGS, REGISTRY};

#[derive(Debug)]
pub struct TableStatus {
    pub table: String,
    pub enabled: bool,
    /// "yes", "no" or "partial".
    pub triggers: &'static str,
    pub delta: Option<bool>,
    pub hidden: Vec<String>,
}

impl TableStatus {
    pub fn mismatch(&self) -> bool {
        self.triggers != if self.enabled { "yes" } else { "no" }
    }
}

#[derive(Debug, Default)]
pub struct PruneOptions {
    pub days: u32,
    pub table: Option<String>,
    pub dry_run: bool,
    /// 0 means 5000.
    pub batch_size: u32,
}

/// Who is making the changes.
#[derive(Debug, Default)]
pub struct Session {
    pub user_id: Option<u64>,
    pub url: Option<String>,
    pub payload: Option<Map<String, Value>>,
}

impl Session {
    pub(crate) fn masked_payload(&self) -> Option<String> {
        self.payload.as_ref().filter(|p| !p.is_empty()).map(|p| {
            let mut p = p.clone();
            for (k, v) in p.iter_mut() {
                if ["password", "password_confirmation", "secret", "_token"].contains(&k.to_lowercase().as_str()) {
                    *v = Value::from("********");
                }
            }
            Value::Object(p).to_string()
        })
    }

    /// Sets the variables the triggers read. Use the same connection for the writes.
    pub async fn apply(&self, conn: &mut MySqlConnection) -> Result<()> {
        let payload = self.masked_payload();
        sqlx::query("SET @current_user_id = ?").bind(self.user_id).execute(&mut *conn).await?;
        sqlx::query("SET @current_url = ?").bind(&self.url).execute(&mut *conn).await?;
        sqlx::query("SET @current_request_payload = ?").bind(payload).execute(&mut *conn).await?;
        Ok(())
    }
}

impl Auditor {
    /// Runs `statements` in one transaction carrying the session. The connection is closed
    /// afterwards, so the variables can never reach another user of the pool.
    pub async fn execute_as(&self, session: &Session, statements: &[&str]) -> Result<()> {
        let mut conn = self.pool.acquire().await?.detach();
        session.apply(&mut conn).await?;
        let mut tx = conn.begin().await?;
        for s in statements {
            sqlx::query(s).execute(&mut *tx).await?;
        }
        tx.commit().await?;
        conn.close().await?;
        Ok(())
    }

    /// The registry checked against the real triggers.
    pub async fn status(&self, table: Option<&str>) -> Result<Vec<TableStatus>> {
        let sql = format!(
            "SELECT table_name, enabled, delta_logging_override, hidden_columns FROM {} WHERE ? IS NULL OR table_name = ? ORDER BY table_name",
            self.qualified(REGISTRY)
        );
        let rows = sqlx::query(&sql).bind(table).bind(table).fetch_all(&self.pool).await?;
        let mut out = Vec::new();
        for r in rows {
            let table: String = r.try_get(0)?;
            let hidden: Option<sqlx::types::Json<Vec<String>>> = r.try_get(3)?;
            let triggers = match self.trigger_count(&table).await? {
                0 => "no",
                3 => "yes",
                _ => "partial",
            };
            out.push(TableStatus {
                enabled: r.try_get(1)?,
                delta: r.try_get(2)?,
                hidden: hidden.map(|h| h.0).unwrap_or_default(),
                triggers,
                table,
            });
        }
        Ok(out)
    }

    /// Deletes old rows in batches and returns how many were (or would be) deleted.
    pub async fn prune(&self, o: PruneOptions) -> Result<u64> {
        let batch = if o.batch_size == 0 { 5000 } else { o.batch_size };
        let filter = "WHERE created_at < NOW() - INTERVAL ? DAY AND (? IS NULL OR table_name = ?)";
        if o.dry_run {
            let sql = format!("SELECT COUNT(*) FROM {} {filter}", self.qualified(LOGS));
            let n: i64 = sqlx::query_scalar(&sql).bind(o.days).bind(&o.table).bind(&o.table).fetch_one(&self.pool).await?;
            return Ok(n as u64);
        }
        let sql = format!("DELETE FROM {} {filter} LIMIT ?", self.qualified(LOGS));
        let mut total = 0;
        loop {
            let n = sqlx::query(&sql).bind(o.days).bind(&o.table).bind(&o.table).bind(batch).execute(&self.pool).await?.rows_affected();
            total += n;
            if n < u64::from(batch) {
                return Ok(total);
            }
        }
    }
}
