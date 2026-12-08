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

## Recording who made a change

Triggers read MySQL session variables, which belong to one connection. Nothing sets them automatically: call `Session::apply` on the connection that does the writes (or use `Auditor::execute_as`), or `user_id`, `url` and `payload` stay null. After `apply`, do not return that connection to the pool with the values still set.

## Viewer

In `host` mode the router has no auth of its own, so add your admin layer. Use HTTPS in production. Redaction applies to the viewer only; the raw values are still stored.

## Upgrading from v1

Install v2, run `audit_migrate`, then `rebuild_triggers`. Old rows are not copied.
