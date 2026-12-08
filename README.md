# Super Audit for Rust (v2)

Trigger-based MySQL audit log stored in a separate schema, with a tracked-tables registry, a read-only viewer (axum) and pruning. The `loco` feature adds Loco tasks.

## Install

```toml
super-audit = { git = "https://github.com/suleman09522/super-audit", branch = "rust", features = ["loco"] }
```

## Loco

```rust
fn register_tasks(tasks: &mut Tasks) {
    super_audit::loco::register(tasks);
}

async fn after_routes(router: axum::Router, ctx: &AppContext) -> Result<axum::Router> {
    let auditor = super_audit::loco::auditor(ctx)?;
    Ok(router.merge(super_audit::router(auditor, super_audit::loco::viewer_config(ctx))))
}
```

```yaml
settings:
  audit:
    database_url: mysql://user:password@host:3306/app_db   # the app schema
    database: audit_db
    delta_logging: true
    excluded_tables: []
    viewer:
      enabled: false
      auth_mode: host   # or token
      token: ""
```

## Tasks

```
cargo loco task audit_migrate
cargo loco task setup_triggers [tables:a,b]
cargo loco task audit_include table:orders [delta:true] [hidden_columns:a,b]
cargo loco task audit_exclude table:orders
cargo loco task audit_status [table:orders]
cargo loco task rebuild_triggers
cargo loco task drop_triggers
cargo loco task audit_prune days:90 [table:orders] [dry_run:true] [batch_size:5000]
```

`drop_triggers` and `rebuild_triggers` do not ask for confirmation. Schedule `audit_prune` with cron or Loco's scheduler.

## Recording user, URL and request data

Build the app's pool with `pool_options`, and add the middleware after your auth:

```rust
let pool = super_audit::pool_options(MySqlPoolOptions::new()).connect(&url).await?;

router.layer(axum::middleware::from_fn(|request: Request, next: Next| async move {
    let user = my_user_id(request.headers()); // None for guests
    super_audit::capture_request(user, request, next).await
}))
```

Writes on that pool during the request then record them. Tasks you spawn do not inherit them; wrap those in `super_audit::scope`. `password`, `password_confirmation`, `secret` and `_token` are masked in the payload and URL.

## Viewer

In `host` mode the router has no auth of its own, so add your admin layer. Use HTTPS in production. Redaction applies to the viewer only; the raw values are still stored.

## Upgrading from v1

Install v2, run `audit_migrate`, then `rebuild_triggers`. Old rows are not copied.
