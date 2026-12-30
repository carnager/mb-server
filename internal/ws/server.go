// Package ws answers the read-only JSON part of the MusicBrainz web service
// (/ws/2) from the imported SQLite file.
package ws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"

	"mb-server/internal/importer"
	"mb-server/internal/schema"
)

type obj = map[string]any

type Server struct {
	db  *sql.DB
	mem atomic.Pointer[memory]

	trace func(query string, args []any) // lets tests check every query
}

// memory is what is kept from the database as it was at the last Reload. A
// request uses the same one to its end.
type memory struct {
	names   map[string]map[int64]named // small lookup tables by table name
	links   map[int64]linkType
	attrs   map[int64]linkAttr
	country sync.Map // area id -> ISO code of the country around it, or nil
	lists   lists
}

type named struct {
	name, gid any
	order     int64
}

type linkType struct {
	name, gid    string
	card0, card1 int64
}

type linkAttr struct {
	name, gid  string
	creditable bool
}

// Open opens the database read-only and loads the small lookup tables.
func Open(ctx context.Context, path string) (*Server, error) {
	dsn := "file:" + (&url.URL{Path: path}).EscapedPath() + "?mode=ro&_pragma=mmap_size(68719476736)&_pragma=cache_size(-65536)&_pragma=query_only(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(runtime.GOMAXPROCS(0))
	db.SetMaxIdleConns(runtime.GOMAXPROCS(0))
	s := &Server{db: db}
	if err := s.Reload(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s: %w (has it been imported?)", path, err)
	}
	return s, nil
}

// ErrOldSchema means that the database was made for an older MusicBrainz schema.
var ErrOldSchema = errors.New("the database is of an older MusicBrainz schema")

// Timestamp returns the time the data is from.
func (s *Server) Timestamp(ctx context.Context) (time.Time, error) {
	return schema.Timestamp(ctx, s.db)
}

func (s *Server) Close() error { return s.db.Close() }

// Reload reads the small lookup tables, at first and after an update.
func (s *Server) Reload(ctx context.Context) error {
	var v string
	if err := s.db.QueryRowContext(ctx, "SELECT value FROM mb_server_meta WHERE key = 'schema_sequence'").Scan(&v); err != nil {
		return err
	}
	if n, err := strconv.Atoi(v); err == nil && n < schema.Sequence {
		return ErrOldSchema
	}
	if v != strconv.Itoa(schema.Sequence) {
		return fmt.Errorf("database has schema %s, need %d", v, schema.Sequence)
	}
	m := &memory{links: map[int64]linkType{}, attrs: map[int64]linkAttr{}}
	m.names = map[string]map[int64]named{}
	for _, t := range schema.Tables() {
		q := ""
		switch {
		case strings.HasSuffix(t.Name, "_type") && !strings.HasPrefix(t.Name, "link_") && t.Name != "orderable_link_type" && t.Name != "cover_art_type",
			t.Name == "gender", t.Name == "medium_format", t.Name == "release_status", t.Name == "release_packaging":
			q = "SELECT id, name, gid, child_order FROM " + t.Name
		case t.Name == "language":
			q = "SELECT id, iso_code_3, NULL, 0 FROM language"
		case t.Name == "script":
			q = "SELECT id, iso_code, NULL, 0 FROM script"
		default:
			continue
		}
		table := map[int64]named{}
		m.names[t.Name] = table
		rows, err := s.db.QueryContext(ctx, q)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int64
			var n sql.NullString
			var g []byte
			var e named
			if err := rows.Scan(&id, &n, &g, &e.order); err != nil {
				rows.Close()
				return err
			}
			e.name, e.gid = str(n), uuid(g)
			table[id] = e
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	q := &request{ctx: ctx, s: s}
	q.each("SELECT id, name, gid, entity0_cardinality, entity1_cardinality FROM link_type", nil, func(scan scanner) {
		var id int64
		var l linkType
		var g []byte
		scan(&id, &l.name, &g, &l.card0, &l.card1)
		l.gid, _ = uuid(g).(string)
		m.links[id] = l
	})
	q.each(`SELECT id, name, gid, EXISTS (SELECT 1 FROM link_creditable_attribute_type WHERE attribute_type = id)
		FROM link_attribute_type`, nil, func(scan scanner) {
		var id int64
		var a linkAttr
		var g []byte
		scan(&id, &a.name, &g, &a.creditable)
		a.gid, _ = uuid(g).(string)
		m.attrs[id] = a
	})
	if q.err == nil {
		s.mem.Store(m)
	}
	return q.err
}

// Handler serves /ws/2.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws/2/release/{mbid}", s.handle(func(q *request, r *http.Request) any {
		return q.lookupRelease(r.PathValue("mbid"))
	}))
	mux.HandleFunc("GET /ws/2/release-group/{mbid}", s.handle(func(q *request, r *http.Request) any {
		return q.lookupGroup(r.PathValue("mbid"))
	}))
	mux.HandleFunc("GET /ws/2/artist/{mbid}", s.handle(func(q *request, r *http.Request) any {
		return q.lookupArtist(r.PathValue("mbid"))
	}))
	groups := s.handle(func(q *request, r *http.Request) any {
		if r.Form.Has("query") {
			return q.searchGroups(r.Form)
		}
		return q.browseGroups(r.Form)
	})
	mux.HandleFunc("GET /ws/2/release-group", groups)
	mux.HandleFunc("GET /ws/2/release-group/{$}", groups)
	releases := s.handle(func(q *request, r *http.Request) any {
		if r.Form.Has("query") {
			return q.searchReleases(r.Form)
		}
		return q.browseReleases(r.Form)
	})
	mux.HandleFunc("GET /ws/2/release", releases)
	mux.HandleFunc("GET /ws/2/release/{$}", releases)
	artists := s.handle(func(q *request, r *http.Request) any { return q.searchArtists(r.Form) })
	mux.HandleFunc("GET /ws/2/artist", artists)
	mux.HandleFunc("GET /ws/2/artist/{$}", artists)
	disc := s.handle(func(q *request, r *http.Request) any {
		limit, err := strconv.Atoi(r.FormValue("limit"))
		if err != nil || limit < 1 {
			limit = tocLimit
		}
		return q.lookupDisc(r.PathValue("id"), r.FormValue("toc"), r.FormValue("media-format") == "all", min(limit, tocMaxLimit))
	})
	mux.HandleFunc("GET /ws/2/discid/{id}", disc)
	mux.HandleFunc("GET /ws/2/discid/{$}", disc) // only with toc=
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			fail(w, http.StatusMethodNotAllowed, "This server is read-only.")
			return
		}
		fail(w, http.StatusNotFound, "Not Found")
	})
	return mux
}

type httpError struct {
	code int
	msg  string
}

func (e httpError) Error() string { return e.msg }

var errNotFound = httpError{http.StatusNotFound, "Not Found"}

// handle wraps a lookup with parameter parsing and error handling.
func (s *Server) handle(f func(*request, *http.Request) any) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		q := newRequest(r.Context(), s)
		var body []byte
		if fm := r.FormValue("fmt"); fm != "" && fm != "json" {
			q.err = httpError{http.StatusBadRequest, "This server only supports fmt=json."}
		} else {
			q.parseInc(r.FormValue("inc"))
		}
		if q.err == nil {
			// The whole answer comes from one snapshot of the database.
			tx, err := s.db.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
			if err != nil {
				q.err = err
			} else {
				q.tx = tx
				res := f(q, r)
				tx.Rollback()
				if q.err == nil {
					body, q.err = encode(res)
				}
			}
		}
		var he httpError
		switch {
		case q.err == nil:
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Write(body)
		case errors.As(q.err, &he):
			fail(w, he.code, he.msg)
		case r.Context().Err() != nil: // client went away
			return
		default:
			log.Printf("%s: %v", r.URL, q.err)
			fail(w, http.StatusInternalServerError, "Internal server error")
		}
		if d := time.Since(start); d > time.Second {
			log.Printf("slow request: %s took %s", r.URL, d.Round(time.Millisecond))
		}
	}
}

func encode(v any) ([]byte, error) {
	var b strings.Builder
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	err := e.Encode(v)
	return []byte(b.String()), err
}

func fail(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	b, _ := encode(obj{"error": msg, "help": "For usage, please see: https://musicbrainz.org/development/mmd"})
	w.Write(b)
}

func parseMBID(s string) ([]byte, error) {
	b, err := importer.ParseUUID(strings.ToLower(s))
	if err != nil {
		return nil, httpError{http.StatusBadRequest, "Invalid mbid."}
	}
	return b, nil
}
