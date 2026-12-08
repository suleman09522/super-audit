package audit

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"strings"
)

//go:embed web/dashboard.html
var dashboard []byte

const redacted = "██████"

// ViewerConfig controls the read-only viewer. It is off unless Enabled.
type ViewerConfig struct {
	Enabled  bool
	AuthMode string // "host" (default) or "token"
	Token    string
}

// LogEntry is one row of the JSON API.
type LogEntry struct {
	ID        uint64  `json:"id"`
	Table     string  `json:"table_name"`
	RecordID  string  `json:"record_id"`
	Action    string  `json:"action"`
	OldData   any     `json:"old_data"`
	NewData   any     `json:"new_data"`
	UserID    *uint64 `json:"user_id"`
	URL       *string `json:"url"`
	Payload   any     `json:"payload"`
	CreatedAt string  `json:"created_at"`
}

// Filter selects log rows.
type Filter struct {
	Table, Action, UserID, From, To string
	Page, PerPage                   int
}

func redact(v any, hidden map[string]bool, deep bool) {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			if hidden[k] {
				t[k] = redacted
			} else if deep {
				redact(child, hidden, deep)
			}
		}
	case []any:
		for _, child := range t {
			redact(child, hidden, deep)
		}
	}
}

func decode(raw []byte) any {
	if raw == nil {
		return nil
	}
	var v any
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.UseNumber()
	if d.Decode(&v) != nil {
		return nil
	}
	return v
}

// Logs returns one redacted page of rows and the total match count.
func (a *Auditor) Logs(ctx context.Context, f Filter) ([]LogEntry, int64, error) {
	statuses, err := a.Status(ctx, "")
	if err != nil {
		return nil, 0, err
	}
	hidden := map[string]map[string]bool{}
	for _, s := range statuses {
		hidden[s.Table] = map[string]bool{}
		for _, c := range s.Hidden {
			hidden[s.Table][c] = true
		}
	}

	where := " WHERE 1=1"
	var args []any
	add := func(clause, value string) {
		if value != "" {
			where += " AND " + clause
			args = append(args, value)
		}
	}
	add("table_name = ?", f.Table)
	add("action = ?", f.Action)
	add("user_id = ?", f.UserID)
	add("created_at >= ?", f.From)
	add("created_at < DATE_ADD(?, INTERVAL 1 DAY)", f.To)

	var total int64
	if err := a.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+a.qualified(logsTable)+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, f.PerPage, (f.Page-1)*f.PerPage)
	rows, err := a.db.QueryContext(ctx, "SELECT id, table_name, record_id, action, old_data, new_data, user_id, url, payload, "+
		"DATE_FORMAT(CONVERT_TZ(created_at, @@session.time_zone, '+00:00'), '%Y-%m-%dT%H:%i:%sZ') FROM "+
		a.qualified(logsTable)+where+" ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?", args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []LogEntry{}
	for rows.Next() {
		var e LogEntry
		var oldRaw, newRaw, payload []byte
		if err := rows.Scan(&e.ID, &e.Table, &e.RecordID, &e.Action, &oldRaw, &newRaw, &e.UserID, &e.URL, &payload, &e.CreatedAt); err != nil {
			return nil, 0, err
		}
		e.OldData, e.NewData, e.Payload = decode(oldRaw), decode(newRaw), decode(payload)
		redact(e.OldData, hidden[e.Table], false)
		redact(e.NewData, hidden[e.Table], false)
		redact(e.Payload, hidden[e.Table], true)
		if e.URL != nil {
			masked := maskURL(*e.URL, func(k string) bool { return hidden[e.Table][k] })
			e.URL = &masked
		}
		out = append(out, e)
	}
	return out, total, rows.Err()
}

// Handler serves /_audit, /_audit/api/logs and /_audit/api/tables.
// In "host" mode it has no auth of its own: wrap it in the app's admin middleware.
func (a *Auditor) Handler(v ViewerConfig) http.Handler {
	if !v.Enabled {
		return http.NotFoundHandler()
	}
	respond := func(w http.ResponseWriter, body any, err error) {
		if err != nil {
			log.Printf("super-audit viewer: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(body)
	}
	guard := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			switch v.AuthMode {
			case "", "host":
			case "token":
				got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
				if v.Token == "" || !ok || subtle.ConstantTimeCompare([]byte(got), []byte(v.Token)) != 1 {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
			default: // a typo must not open the viewer
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next(w, r)
		}
	}
	page := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(dashboard)
	}
	// The static page holds no data, so in token mode it loads without the token.
	if v.AuthMode != "token" {
		page = guard(page)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /_audit", page)
	mux.HandleFunc("GET /_audit/{$}", page)
	mux.HandleFunc("GET /_audit/api/logs", guard(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		f := Filter{Table: q.Get("table"), Action: q.Get("action"), UserID: q.Get("user_id"), From: q.Get("from"), To: q.Get("to"), Page: 1, PerPage: 50}
		if n, err := strconv.Atoi(q.Get("page")); err == nil && n > 0 && n <= 1_000_000 {
			f.Page = n
		}
		if n, err := strconv.Atoi(q.Get("per_page")); err == nil && n > 0 {
			f.PerPage = min(n, 200)
		}
		data, total, err := a.Logs(r.Context(), f)
		respond(w, map[string]any{"data": data, "meta": map[string]any{"page": f.Page, "per_page": f.PerPage, "total": total}}, err)
	}))
	mux.HandleFunc("GET /_audit/api/tables", guard(func(w http.ResponseWriter, r *http.Request) {
		statuses, err := a.Status(r.Context(), "")
		out := []map[string]any{}
		for _, s := range statuses {
			out = append(out, map[string]any{"table_name": s.Table, "enabled": s.Enabled, "hidden_columns": s.Hidden})
		}
		respond(w, out, err)
	}))
	return mux
}
