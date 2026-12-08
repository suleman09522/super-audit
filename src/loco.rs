//! Loco tasks. Settings come from `settings.audit` in config/*.yaml.

use async_trait::async_trait;
use loco_rs::{
    app::AppContext,
    task::{Task, TaskInfo, Tasks, Vars},
    Error, Result,
};
use sqlx::mysql::MySqlPoolOptions;

use crate::{Auditor, Config, PruneOptions, ViewerConfig};

fn setting<'a>(ctx: &'a AppContext, key: &str) -> Option<&'a serde_json::Value> {
    ctx.config.settings.as_ref()?.get("audit")?.get(key)
}

fn text(ctx: &AppContext, key: &str) -> Option<String> {
    setting(ctx, key)?.as_str().map(str::to_owned)
}

/// Builds the Auditor from `settings.audit`. The pool connects on first use.
pub fn auditor(ctx: &AppContext) -> Result<Auditor> {
    let url = text(ctx, "database_url").ok_or_else(|| Error::string("settings.audit.database_url is missing"))?;
    let pool = crate::pool_options(MySqlPoolOptions::new()).connect_lazy(&url).map_err(|e| Error::string(&e.to_string()))?;
    let mut config = Config::default();
    if let Some(database) = text(ctx, "database") {
        config.database = database;
    }
    if let Some(delta) = setting(ctx, "delta_logging").and_then(serde_json::Value::as_bool) {
        config.delta_logging = delta;
    }
    if let Some(list) = setting(ctx, "excluded_tables").and_then(serde_json::Value::as_array) {
        config.excluded_tables = list.iter().filter_map(|v| v.as_str().map(str::to_owned)).collect();
    }
    Ok(Auditor::new(pool, config))
}

/// Reads `settings.audit.viewer`.
pub fn viewer_config(ctx: &AppContext) -> ViewerConfig {
    let viewer = setting(ctx, "viewer");
    let get = |k: &str| viewer.and_then(|v| v.get(k));
    ViewerConfig {
        enabled: get("enabled").and_then(serde_json::Value::as_bool).unwrap_or(false),
        auth_mode: get("auth_mode").and_then(|v| v.as_str()).unwrap_or("host").to_owned(),
        token: get("token").and_then(|v| v.as_str()).unwrap_or_default().to_owned(),
    }
}

#[derive(Clone, Copy)]
enum Kind {
    Migrate,
    Setup,
    Drop,
    Rebuild,
    Include,
    Exclude,
    Status,
    Prune,
}

struct AuditTask(Kind, &'static str);

fn list(vars: &Vars, key: &str) -> Option<Vec<String>> {
    let v = vars.cli.get(key)?;
    Some(v.split(',').map(str::trim).filter(|s| !s.is_empty()).map(str::to_owned).collect())
}

fn flag(vars: &Vars, key: &str) -> Result<Option<bool>> {
    match vars.cli.get(key).map(String::as_str) {
        None => Ok(None),
        Some("true") => Ok(Some(true)),
        Some("false") => Ok(Some(false)),
        Some(_) => Err(Error::string(&format!("{key} must be true or false"))),
    }
}

#[async_trait]
impl Task for AuditTask {
    fn task(&self) -> TaskInfo {
        TaskInfo { name: self.1.to_string(), detail: "Super Audit".to_string() }
    }

    async fn run(&self, ctx: &AppContext, vars: &Vars) -> Result<()> {
        let a = auditor(ctx)?;
        let tables = list(vars, "tables").unwrap_or_default();
        let table = vars.cli.get("table");
        let required = || table.ok_or_else(|| Error::string("table:<name> is required"));
        let fail = |e: crate::Error| Error::string(&e.to_string());
        let report = |done: Vec<String>| done.iter().for_each(|t| println!("Created triggers for: {t}"));
        match self.0 {
            Kind::Migrate => a.migrate().await.map_err(fail)?,
            Kind::Setup => report(a.setup(&tables).await.map_err(fail)?),
            Kind::Drop => a.drop_triggers(&tables).await.map_err(fail)?,
            Kind::Rebuild => report(a.rebuild(&tables).await.map_err(fail)?),
            Kind::Include => {
                let hidden = list(vars, "hidden_columns");
                a.include(required()?, flag(vars, "delta")?, hidden.as_deref()).await.map_err(fail)?;
            }
            Kind::Exclude => a.exclude(required()?).await.map_err(fail)?,
            Kind::Status => {
                println!("table | enabled | triggers | delta | hidden columns");
                for s in a.status(table.map(String::as_str)).await.map_err(fail)? {
                    let delta = s.delta.map_or("default".to_string(), |d| d.to_string());
                    let note = if s.mismatch() { "  <- MISMATCH" } else { "" };
                    println!("{} | {} | {} | {delta} | {}{note}", s.table, s.enabled, s.triggers, s.hidden.join(","));
                }
            }
            Kind::Prune => {
                // A missing days: must never mean "delete everything".
                let days = vars.cli.get("days").and_then(|d| d.parse().ok()).ok_or_else(|| Error::string("days:N is required"))?;
                let dry_run = flag(vars, "dry_run")?.unwrap_or(false);
                let batch_size = vars.cli.get("batch_size").and_then(|d| d.parse().ok()).unwrap_or(5000);
                let n = a.prune(PruneOptions { days, table: table.cloned(), dry_run, batch_size }).await.map_err(fail)?;
                println!("{} {n} row(s)", if dry_run { "Would delete" } else { "Deleted" });
            }
        }
        Ok(())
    }
}

/// Call from `Hooks::register_tasks`.
pub fn register(tasks: &mut Tasks) {
    for (kind, name) in [
        (Kind::Migrate, "audit_migrate"),
        (Kind::Setup, "setup_triggers"),
        (Kind::Drop, "drop_triggers"),
        (Kind::Rebuild, "rebuild_triggers"),
        (Kind::Include, "audit_include"),
        (Kind::Exclude, "audit_exclude"),
        (Kind::Status, "audit_status"),
        (Kind::Prune, "audit_prune"),
    ] {
        tasks.register(AuditTask(kind, name));
    }
}
