# Super Audit for Go (v2)

Trigger-based MySQL audit log stored in a separate schema, with a tracked-tables registry, a read-only viewer and pruning. Works with `database/sql`; `goravel/` adds console commands.

## Install

```bash
go get github.com/suleman09522/super-audit@go
```

## Goravel

```go
func Auditor() (*audit.Auditor, error) {
	db, err := facades.Orm().DB()
	if err != nil {
		return nil, err
	}
	return audit.New(db, audit.Config{Database: "audit_db", DeltaLogging: true}), nil
}

// bootstrap/app.go
WithCommands(func() []console.Command { return auditgoravel.Commands(Auditor) })
```

Config is passed in code; there is no `config/audit.go` and no separate audit connection. The app connection must be allowed to create the audit schema and triggers.

## Commands

```
go run . artisan audit:migrate
go run . artisan audit:setup-triggers [--tables=a,b]
go run . artisan audit:include [--delta|--no-delta] [--hidden-columns=a,b] orders
go run . artisan audit:exclude orders
go run . artisan audit:status [--tables=orders]
go run . artisan audit:rebuild-triggers [--force]
go run . artisan audit:drop-triggers [--force]
go run . artisan audit:prune --days=90 [--table=orders] [--dry-run] [--batch-size=5000]
```

Options go before the table name. Schedule `audit:prune` with `facades.Schedule()`.

## Recording user, URL and request data

Two changes in the app, then writes record them:

```go
// config/database.go, on the mysql connection
"via": func() (driver.Driver, error) { return auditgoravel.Driver(mysqlfacades.Mysql("mysql")) },

// routes, after your auth middleware; return nil for guests
facades.Route().Middleware(auditgoravel.Middleware(userID))
```

Write with the request context, otherwise the fields are null:

```go
facades.Orm().WithContext(ctx.Request().Origin().Context()).Query().Exec(...)
```

Without Goravel, use `sql.OpenDB(audit.Connector(mysqlConnector))`, `audit.Middleware`, and the `...Context` methods. `password`, `password_confirmation`, `secret` and `_token` are masked in the payload and URL.

## Viewer

Off by default. `a.Handler(audit.ViewerConfig{Enabled: true, AuthMode: "token", Token: secret})` serves `/_audit`, `/_audit/api/logs` and `/_audit/api/tables`. In `host` mode it has no auth of its own, so put your admin middleware in front. Use HTTPS in production. Redaction applies to the viewer only; the raw values are still stored.

## Upgrading from v1

Install v2, run `audit:migrate`, then `audit:rebuild-triggers --force`. Old rows are not copied.
