package audit

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
)

const maxPayload = 1 << 20

func sensitive(key string) bool {
	switch strings.ToLower(key) {
	case "password", "password_confirmation", "secret", "_token":
		return true
	}
	return false
}

// maskURL replaces the values of matching query parameters, keeping their order.
func maskURL(raw string, hide func(string) bool) string {
	base, query, found := strings.Cut(raw, "?")
	if !found {
		return raw
	}
	parts := strings.Split(query, "&")
	for i, part := range parts {
		name, _, _ := strings.Cut(part, "=")
		if decoded, err := url.QueryUnescape(name); err == nil && hide(decoded) {
			parts[i] = name + "=********"
		}
	}
	return base + "?" + strings.Join(parts, "&")
}

type sessionKey struct{}

// NewContext returns a context carrying the session for connections from Connector.
func NewContext(ctx context.Context, s Session) context.Context {
	return context.WithValue(ctx, sessionKey{}, s)
}

// Capture adds the request's user, URL and input to its context. The request body stays readable.
// Pass extra when a framework has already parsed the input.
func Capture(r *http.Request, userID *uint64, extra ...map[string]any) *http.Request {
	payload := input(r)
	for _, values := range extra {
		for k, v := range values {
			payload[k] = v
		}
	}
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	return r.WithContext(NewContext(r.Context(), Session{
		UserID: userID, URL: maskURL(scheme+"://"+r.Host+r.URL.RequestURI(), sensitive), Payload: payload,
	}))
}

// Middleware captures every request. user returns nil for guests.
func Middleware(user func(*http.Request) *uint64, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, Capture(r, user(r)))
	})
}

// input merges the query string with a JSON, form or multipart body of up to 1 MB.
func input(r *http.Request) map[string]any {
	out := map[string]any{}
	add := func(values url.Values) {
		for k, v := range values {
			if len(v) == 1 {
				out[k] = v[0]
			} else {
				out[k] = v
			}
		}
	}
	add(r.URL.Query())
	if r.Body == nil || r.ContentLength <= 0 || r.ContentLength > maxPayload {
		return out
	}
	body, err := io.ReadAll(r.Body)
	r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), r.Body))
	if err != nil {
		return out
	}
	kind, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch kind {
	case "application/json":
		var object map[string]any
		d := json.NewDecoder(bytes.NewReader(body))
		d.UseNumber()
		if d.Decode(&object) == nil {
			for k, v := range object {
				out[k] = v
			}
		}
	case "application/x-www-form-urlencoded":
		if values, err := url.ParseQuery(string(body)); err == nil {
			add(values)
		}
	case "multipart/form-data":
		form, err := multipart.NewReader(bytes.NewReader(body), params["boundary"]).ReadForm(maxPayload)
		if err == nil {
			add(form.Value)
			for k, files := range form.File {
				if len(files) > 0 {
					out[k] = "[File: " + files[0].Filename + "]"
				}
			}
			_ = form.RemoveAll()
		}
	}
	return out
}

// Connector wraps a MySQL connector so a connection takes the session of the context
// that uses it, and loses it before anyone else gets the connection.
func Connector(base driver.Connector) driver.Connector { return connector{base} }

type connector struct{ driver.Connector }

type mysqlConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
	driver.NamedValueChecker
	driver.SessionResetter
	driver.Validator
}

func (c connector) Connect(ctx context.Context) (driver.Conn, error) {
	base, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	full, ok := base.(mysqlConn)
	if !ok {
		_ = base.Close()
		return nil, driver.ErrSkip
	}
	conn := &capturing{mysqlConn: full}
	if err := conn.apply(ctx); err != nil {
		_ = base.Close()
		return nil, err
	}
	return conn, nil
}

type capturing struct {
	mysqlConn
	current [3]any // user, url, payload as set on the server
}

func (c *capturing) apply(ctx context.Context) error {
	s, _ := ctx.Value(sessionKey{}).(Session)
	_, args := s.Statements()
	next := [3]any{args[0][0], args[1][0], args[2][0]}
	if next == c.current {
		return nil
	}
	values := make([]driver.NamedValue, 3)
	for i, v := range next {
		if id, ok := v.(uint64); ok {
			v = int64(id)
		}
		values[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	const query = "SET @current_user_id = ?, @current_url = ?, @current_request_payload = ?"
	stmt, err := c.mysqlConn.PrepareContext(ctx, query)
	if err != nil {
		return err
	}
	defer stmt.Close()
	if _, err := stmt.(driver.StmtExecContext).ExecContext(ctx, values); err != nil {
		return err
	}
	c.current = next
	return nil
}

// ResetSession runs when the pool hands out a used connection.
func (c *capturing) ResetSession(ctx context.Context) error {
	if err := c.mysqlConn.ResetSession(ctx); err != nil {
		return err
	}
	return c.apply(ctx)
}

func (c *capturing) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if ctx.Value(sessionKey{}) != nil {
		if err := c.apply(ctx); err != nil {
			return nil, err
		}
	}
	return c.mysqlConn.BeginTx(ctx, opts)
}

func (c *capturing) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if ctx.Value(sessionKey{}) != nil {
		if err := c.apply(ctx); err != nil {
			return nil, err
		}
	}
	return c.mysqlConn.ExecContext(ctx, query, args)
}
