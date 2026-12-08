// Package goravel plugs super-audit into a Goravel application.
package goravel

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/goravel/framework/contracts/console"
	"github.com/goravel/framework/contracts/console/command"

	audit "github.com/suleman09522/super-audit"
)

// Factory builds the Auditor when a command runs, after the app has booted.
type Factory func() (*audit.Auditor, error)

type cmd struct {
	name, description string
	flags             []command.Flag
	run               func(console.Context, *audit.Auditor) error
	factory           Factory
}

func (c *cmd) Signature() string      { return c.name }
func (c *cmd) Description() string    { return c.description }
func (c *cmd) Extend() command.Extend { return command.Extend{Category: "audit", Flags: c.flags} }

func (c *cmd) Handle(ctx console.Context) error {
	a, err := c.factory()
	if err == nil {
		err = c.run(ctx, a)
	}
	if err != nil {
		ctx.Error(err.Error())
	}
	return err
}

func list(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func tableArg(ctx console.Context) (string, error) {
	if t := ctx.Argument(0); t != "" {
		return t, nil
	}
	return "", fmt.Errorf("a table name is required")
}

// Commands returns the audit:* console commands.
func Commands(factory Factory) []console.Command {
	tables := &command.StringFlag{Name: "tables", Usage: "comma-separated tables"}
	force := &command.BoolFlag{Name: "force", Usage: "skip the confirmation prompt"}
	confirmed := func(ctx console.Context) bool {
		return ctx.OptionBool("force") || ctx.Confirm("This changes audit triggers. Continue?")
	}
	report := func(ctx console.Context, done []string, err error) error {
		for _, t := range done {
			ctx.Info("Created triggers for: " + t)
		}
		return err
	}
	commands := []*cmd{
		{name: "audit:migrate", description: "Create the audit schema and tables",
			run: func(ctx console.Context, a *audit.Auditor) error { return a.Migrate(ctx) }},
		{name: "audit:setup-triggers", description: "Register tables and create triggers", flags: []command.Flag{tables},
			run: func(ctx console.Context, a *audit.Auditor) error {
				done, err := a.Setup(ctx, list(ctx.Option("tables"))...)
				return report(ctx, done, err)
			}},
		{name: "audit:drop-triggers", description: "Drop audit triggers", flags: []command.Flag{tables, force},
			run: func(ctx console.Context, a *audit.Auditor) error {
				if !confirmed(ctx) {
					return nil
				}
				return a.Drop(ctx, list(ctx.Option("tables"))...)
			}},
		{name: "audit:rebuild-triggers", description: "Drop and recreate audit triggers", flags: []command.Flag{tables, force},
			run: func(ctx console.Context, a *audit.Auditor) error {
				if !confirmed(ctx) {
					return nil
				}
				done, err := a.Rebuild(ctx, list(ctx.Option("tables"))...)
				return report(ctx, done, err)
			}},
		{name: "audit:include", description: "Start tracking a table",
			flags: []command.Flag{
				&command.BoolFlag{Name: "delta", Usage: "log only changed columns"},
				&command.BoolFlag{Name: "no-delta", Usage: "log whole rows"},
				&command.StringFlag{Name: "hidden-columns", Usage: "comma-separated columns to redact in the viewer"},
			},
			run: func(ctx console.Context, a *audit.Auditor) error {
				table, err := tableArg(ctx)
				if err != nil {
					return err
				}
				opts := audit.IncludeOptions{HiddenColumns: list(ctx.Option("hidden-columns"))}
				on, off := ctx.OptionBool("delta"), ctx.OptionBool("no-delta")
				if on && off {
					return fmt.Errorf("use either --delta or --no-delta")
				}
				if on || off {
					opts.Delta = &on
				}
				return a.Include(ctx, table, opts)
			}},
		{name: "audit:exclude", description: "Stop tracking a table",
			run: func(ctx console.Context, a *audit.Auditor) error {
				table, err := tableArg(ctx)
				if err != nil {
					return err
				}
				return a.Exclude(ctx, table)
			}},
		{name: "audit:status", description: "Show tracked tables",
			flags: []command.Flag{&command.StringFlag{Name: "tables", Usage: "one table"}},
			run: func(ctx console.Context, a *audit.Auditor) error {
				statuses, err := a.Status(ctx, ctx.Option("tables"))
				if err != nil {
					return err
				}
				ctx.Line("table | enabled | triggers | delta | hidden columns")
				for _, s := range statuses {
					delta, note := "default", ""
					if s.Delta != nil {
						delta = fmt.Sprint(*s.Delta)
					}
					if s.Mismatch() {
						note = "  <- MISMATCH"
					}
					ctx.Line(fmt.Sprintf("%s | %t | %s | %s | %s%s", s.Table, s.Enabled, s.Triggers, delta, strings.Join(s.Hidden, ","), note))
				}
				return nil
			}},
		{name: "audit:prune", description: "Delete old audit rows",
			flags: []command.Flag{
				&command.StringFlag{Name: "days", Usage: "keep this many days (required)"},
				&command.StringFlag{Name: "table", Usage: "only this table"},
				&command.BoolFlag{Name: "dry-run", Usage: "only count"},
				&command.IntFlag{Name: "batch-size", Value: 5000},
			},
			run: func(ctx console.Context, a *audit.Auditor) error {
				// A missing --days must never mean "delete everything".
				days, err := strconv.Atoi(ctx.Option("days"))
				if err != nil || days < 0 {
					return fmt.Errorf("--days=N is required")
				}
				n, err := a.Prune(ctx, audit.PruneOptions{Days: days, Table: ctx.Option("table"), DryRun: ctx.OptionBool("dry-run"), BatchSize: ctx.OptionInt("batch-size")})
				if err != nil {
					return err
				}
				verb := "Deleted"
				if ctx.OptionBool("dry-run") {
					verb = "Would delete"
				}
				ctx.Info(fmt.Sprintf("%s %d row(s)", verb, n))
				return nil
			}},
	}
	out := make([]console.Command, len(commands))
	for i, c := range commands {
		c.factory = factory
		out[i] = c
	}
	return out
}
