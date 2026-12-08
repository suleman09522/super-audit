use std::collections::HashMap;

use axum::{
    extract::{Query, Request, State},
    http::{header, StatusCode},
    middleware::{self, Next},
    response::{Html, IntoResponse, Response},
    routing::get,
    Json, Router,
};
use serde::Serialize;
use serde_json::{json, Value};
use sqlx::Row;
use subtle::ConstantTimeEq;

use crate::{Auditor, Result, LOGS};

const DASHBOARD: &str = include_str!("../web/dashboard.html");
const REDACTED: &str = "██████";

/// The viewer is off unless `enabled`.
#[derive(Clone, Debug, Default)]
pub struct ViewerConfig {
    pub enabled: bool,
    /// "host" (default, also "") or "token".
    pub auth_mode: String,
    pub token: String,
}

#[derive(Debug, Serialize)]
pub struct LogEntry {
    pub id: u64,
    pub table_name: String,
    pub record_id: String,
    pub action: String,
    pub old_data: Option<Value>,
    pub new_data: Option<Value>,
    pub user_id: Option<u64>,
    pub url: Option<String>,
    pub payload: Option<Value>,
    pub created_at: String,
}

#[derive(Debug, Default)]
pub struct Filter {
    pub table: Option<String>,
    pub action: Option<String>,
    pub user_id: Option<String>,
    pub from: Option<String>,
    pub to: Option<String>,
    pub page: u64,
    pub per_page: u64,
}

fn redact(v: &mut Value, hidden: &[String], deep: bool) {
    match v {
        Value::Object(map) => {
            for (k, child) in map.iter_mut() {
                if hidden.contains(k) {
                    *child = Value::from(REDACTED);
                } else if deep {
                    redact(child, hidden, deep);
                }
            }
        }
        Value::Array(items) => items.iter_mut().for_each(|c| redact(c, hidden, deep)),
        _ => {}
    }
}

impl Auditor {
    /// One redacted page of rows and the total match count.
    pub async fn logs(&self, f: &Filter) -> Result<(Vec<LogEntry>, i64)> {
        let hidden: HashMap<String, Vec<String>> = self.status(None).await?.into_iter().map(|s| (s.table, s.hidden)).collect();

        let mut clause = String::from(" WHERE 1=1");
        let mut args = Vec::new();
        for (sql, value) in [
            ("table_name = ?", &f.table),
            ("action = ?", &f.action),
            ("user_id = ?", &f.user_id),
            ("created_at >= ?", &f.from),
            ("created_at < DATE_ADD(?, INTERVAL 1 DAY)", &f.to),
        ] {
            if let Some(v) = value.as_ref().filter(|v| !v.is_empty()) {
                clause += " AND ";
                clause += sql;
                args.push(v.clone());
            }
        }

        let count_sql = format!("SELECT COUNT(*) FROM {}{clause}", self.qualified(LOGS));
        let mut count = sqlx::query_scalar::<_, i64>(&count_sql);
        for a in &args {
            count = count.bind(a);
        }
        let total = count.fetch_one(&self.pool).await?;

        let sql = format!(
            "SELECT id, table_name, record_id, action, old_data, new_data, user_id, url, payload, DATE_FORMAT(CONVERT_TZ(created_at, @@session.time_zone, '+00:00'), '%Y-%m-%dT%H:%i:%sZ') FROM {}{clause} ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?",
            self.qualified(LOGS)
        );
        let mut query = sqlx::query(&sql);
        for a in &args {
            query = query.bind(a);
        }
        let rows = query.bind(f.per_page).bind((f.page.max(1) - 1) * f.per_page).fetch_all(&self.pool).await?;

        let mut out = Vec::new();
        for r in rows {
            let table_name: String = r.try_get(1)?;
            let columns = hidden.get(&table_name).map(Vec::as_slice).unwrap_or_default();
            let read = |i: usize, deep: bool| -> Result<Option<Value>> {
                let mut v: Option<Value> = r.try_get(i)?;
                if let Some(v) = v.as_mut() {
                    redact(v, columns, deep);
                }
                Ok(v)
            };
            out.push(LogEntry {
                id: r.try_get(0)?,
                record_id: r.try_get(2)?,
                action: r.try_get(3)?,
                old_data: read(4, false)?,
                new_data: read(5, false)?,
                user_id: r.try_get(6)?,
                url: r.try_get::<Option<String>, _>(7)?.map(|u| crate::capture::mask_url(&u, |k| columns.iter().any(|c| c == k))),
                payload: read(8, true)?,
                created_at: r.try_get(9)?,
                table_name,
            });
        }
        Ok((out, total))
    }
}

fn respond(result: Result<Value>) -> Response {
    match result {
        Ok(body) => ([(header::CACHE_CONTROL, "no-store")], Json(body)).into_response(),
        Err(e) => {
            eprintln!("super-audit viewer: {e}");
            (StatusCode::INTERNAL_SERVER_ERROR, "internal error").into_response()
        }
    }
}

async fn logs(State(a): State<Auditor>, Query(q): Query<HashMap<String, String>>) -> Response {
    let number = |k: &str| q.get(k).and_then(|v| v.parse::<u64>().ok()).filter(|n| *n > 0);
    let f = Filter {
        table: q.get("table").cloned(),
        action: q.get("action").cloned(),
        user_id: q.get("user_id").cloned(),
        from: q.get("from").cloned(),
        to: q.get("to").cloned(),
        page: number("page").filter(|n| *n <= 1_000_000).unwrap_or(1),
        per_page: number("per_page").unwrap_or(50).min(200),
    };
    respond(a.logs(&f).await.map(|(data, total)| json!({"data": data, "meta": {"page": f.page, "per_page": f.per_page, "total": total}})))
}

async fn tables(State(a): State<Auditor>) -> Response {
    respond(a.status(None).await.map(|rows| {
        rows.iter().map(|s| json!({"table_name": s.table, "enabled": s.enabled, "hidden_columns": s.hidden})).collect()
    }))
}

async fn guard(State(v): State<ViewerConfig>, request: Request, next: Next) -> Response {
    let allowed = match v.auth_mode.as_str() {
        "" | "host" => true,
        "token" => request
            .headers()
            .get(header::AUTHORIZATION)
            .and_then(|h| h.to_str().ok())
            .and_then(|h| h.strip_prefix("Bearer "))
            .is_some_and(|got| !v.token.is_empty() && bool::from(got.as_bytes().ct_eq(v.token.as_bytes()))),
        _ => false, // a typo must not open the viewer
    };
    if allowed {
        next.run(request).await
    } else {
        StatusCode::UNAUTHORIZED.into_response()
    }
}

/// Routes for /_audit. In "host" mode add the app's admin auth layer to the result.
pub fn router(auditor: Auditor, viewer: ViewerConfig) -> Router {
    if !viewer.enabled {
        return Router::new();
    }
    let guarded = middleware::from_fn_with_state(viewer.clone(), guard);
    let page = Router::new()
        .route("/_audit", get(|| async { Html(DASHBOARD) }))
        .route("/_audit/", get(|| async { Html(DASHBOARD) }));
    // The static page holds no data, so in token mode it loads without the token.
    let page = if viewer.auth_mode == "token" { page } else { page.route_layer(guarded.clone()) };
    Router::new()
        .route("/_audit/api/logs", get(logs))
        .route("/_audit/api/tables", get(tables))
        .route_layer(guarded)
        .with_state(auditor)
        .merge(page)
}
