package goravel

import (
	"database/sql"
	"mime/multipart"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/goravel/framework/contracts/database"
	"github.com/goravel/framework/contracts/database/driver"
	"github.com/goravel/framework/contracts/http"
	gormmysql "gorm.io/driver/mysql"

	audit "github.com/suleman09522/super-audit"
)

// Driver wraps Goravel's MySQL driver so ORM writes record who made them.
// Use it in config/database.go:
//
//	"via": func() (driver.Driver, error) { return auditgoravel.Driver(mysqlfacades.Mysql("mysql")) },
func Driver(base driver.Driver, err error) (driver.Driver, error) {
	if err != nil {
		return nil, err
	}
	return &auditDriver{Driver: base}, nil
}

type auditDriver struct {
	driver.Driver
	pool *database.Pool
}

func (d *auditDriver) Pool() database.Pool {
	if d.pool != nil {
		return *d.pool
	}
	pool := d.Driver.Pool()
	for _, configs := range [][]database.Config{pool.Writers, pool.Readers} {
		for i := range configs {
			dialector, ok := configs[i].Dialector.(*gormmysql.Dialector)
			if !ok {
				continue
			}
			parsed, err := mysqldriver.ParseDSN(dialector.DSN)
			if err != nil {
				continue
			}
			base, err := mysqldriver.NewConnector(parsed)
			if err != nil {
				continue
			}
			configs[i].Dialector = gormmysql.New(gormmysql.Config{DSNConfig: parsed, Conn: sql.OpenDB(audit.Connector(base))})
		}
	}
	d.pool = &pool
	return pool
}

// Middleware captures user, URL and input. Run it after authentication; user returns nil for guests.
// Writes must then use facades.Orm().WithContext(ctx.Request().Origin().Context()).
func Middleware(user func(http.Context) *uint64) http.Middleware { return middleware{user} }

type middleware struct{ user func(http.Context) *uint64 }

func (middleware) Signature() string { return "super-audit:capture" }

func (m middleware) Handle(ctx http.Context) {
	r := ctx.Request().Origin()
	// Goravel has already read the body, so take the input from its request.
	input := map[string]any{}
	for k, v := range ctx.Request().All() {
		switch file := v.(type) {
		case *multipart.FileHeader:
			v = "[File: " + file.Filename + "]"
		case []*multipart.FileHeader:
			if len(file) > 0 {
				v = "[File: " + file[0].Filename + "]"
			}
		}
		input[k] = v
	}
	*r = *audit.Capture(r, m.user(ctx), input)
	ctx.Request().Next()
}
