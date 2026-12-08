//! Records the user, URL and input of the current request on every connection it uses.

use axum::{
    body::{to_bytes, Body},
    extract::{FromRequest, Multipart, Request},
    http::{header, request::Parts, HeaderMap},
    middleware::Next,
    response::Response,
};
use serde_json::{Map, Value};
use sqlx::mysql::{MySqlConnection, MySqlPoolOptions};

use crate::Session;

const MAX_PAYLOAD: usize = 1 << 20;

tokio::task_local! {
    static SESSION: Session;
}

/// Runs `future` with `session` applied to connections it takes from a [`pool_options`] pool.
/// Tasks spawned inside it do not inherit the session.
pub async fn scope<F: std::future::Future>(session: Session, future: F) -> F::Output {
    SESSION.scope(session, future).await
}

async fn apply(conn: &mut MySqlConnection) -> Result<(), sqlx::Error> {
    let (user, url, payload) = SESSION
        .try_with(|s| (s.user_id, s.url.clone(), s.masked_payload()))
        .unwrap_or_default();
    sqlx::query("SET @current_user_id = ?, @current_url = ?, @current_request_payload = ?")
        .bind(user)
        .bind(url)
        .bind(payload)
        .execute(conn)
        .await?;
    Ok(())
}

/// Adds the hooks that set (or clear) the session each time a connection is handed out.
pub fn pool_options(options: MySqlPoolOptions) -> MySqlPoolOptions {
    options
        .after_connect(|conn, _| Box::pin(async move { apply(conn).await }))
        .before_acquire(|conn, _| Box::pin(async move { apply(conn).await.map(|()| true) }))
}

fn sensitive(key: &str) -> bool {
    ["password", "password_confirmation", "secret", "_token"].contains(&key.to_lowercase().as_str())
}

/// Replaces the values of matching query parameters, keeping their order.
pub(crate) fn mask_url(url: &str, hide: impl Fn(&str) -> bool) -> String {
    let Some((base, query)) = url.split_once('?') else { return url.to_owned() };
    let parts: Vec<String> = query
        .split('&')
        .map(|part| {
            let name = part.split('=').next().unwrap_or_default();
            match form_urlencoded::parse(name.as_bytes()).next() {
                Some((decoded, _)) if hide(&decoded) => format!("{name}=********"),
                _ => part.to_owned(),
            }
        })
        .collect();
    format!("{base}?{}", parts.join("&"))
}

fn pairs(encoded: &str, out: &mut Map<String, Value>) {
    for (k, v) in form_urlencoded::parse(encoded.as_bytes()) {
        out.insert(k.into_owned(), Value::from(v.into_owned()));
    }
}

async fn body_input(headers: &HeaderMap, bytes: &[u8], out: &mut Map<String, Value>) {
    let kind = headers.get(header::CONTENT_TYPE).and_then(|v| v.to_str().ok()).unwrap_or_default();
    if kind.starts_with("application/json") {
        if let Ok(Value::Object(object)) = serde_json::from_slice(bytes) {
            out.extend(object);
        }
    } else if kind.starts_with("application/x-www-form-urlencoded") {
        pairs(&String::from_utf8_lossy(bytes), out);
    } else if kind.starts_with("multipart/form-data") {
        let request = Request::builder().header(header::CONTENT_TYPE, kind).body(Body::from(bytes.to_vec()));
        let Ok(request) = request else { return };
        let Ok(mut form) = Multipart::from_request(request, &()).await else { return };
        while let Ok(Some(field)) = form.next_field().await {
            let Some(name) = field.name().map(str::to_owned) else { continue };
            if let Some(file) = field.file_name() {
                out.insert(name, Value::from(format!("[File: {file}]")));
            } else if let Ok(text) = field.text().await {
                out.insert(name, Value::from(text));
            }
        }
    }
}

/// Middleware body. `user_id` comes from the app's own authentication (None for guests).
///
/// ```ignore
/// router.layer(axum::middleware::from_fn(|req: Request, next: Next| async move {
///     let user = my_user_id(req.headers());
///     super_audit::capture_request(user, req, next).await
/// }))
/// ```
pub async fn capture_request(user_id: Option<u64>, request: Request, next: Next) -> Response {
    let (parts, body): (Parts, Body) = request.into_parts();
    let mut input = Map::new();
    pairs(parts.uri.query().unwrap_or_default(), &mut input);

    let header_text = |name: &str| parts.headers.get(name).and_then(|v| v.to_str().ok());
    let url = format!(
        "{}://{}{}",
        header_text("x-forwarded-proto").filter(|p| *p == "https").unwrap_or("http"),
        header_text("host").unwrap_or("localhost"),
        parts.uri.path_and_query().map_or("/", |p| p.as_str())
    );

    // Only bodies that declare a small size are read; larger ones pass through untouched.
    let length = header_text("content-length").and_then(|v| v.parse::<usize>().ok());
    let body = match length {
        Some(n) if n > 0 && n <= MAX_PAYLOAD => match to_bytes(body, MAX_PAYLOAD).await {
            Ok(bytes) => {
                body_input(&parts.headers, &bytes, &mut input).await;
                Body::from(bytes)
            }
            Err(_) => return axum::response::IntoResponse::into_response(axum::http::StatusCode::BAD_REQUEST),
        },
        _ => body,
    };

    let session = Session { user_id, url: Some(mask_url(&url, sensitive)), payload: Some(input) };
    scope(session, next.run(Request::from_parts(parts, body))).await
}
