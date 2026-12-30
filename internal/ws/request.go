package ws

import (
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// request collects everything loaded while answering one call. The first
// error sticks in err and turns later queries into no-ops.
type request struct {
	ctx      context.Context
	s        *Server
	mem      *memory
	tx       *sql.Tx
	err      error
	inc      map[string]bool
	relTypes []string // target types of the requested *-rels

	credits map[int64][]creditName
	artists map[int64]*entity
	extras  map[key]*extra
	rels    map[key][]*relation
}

type key struct {
	typ string // table name, such as "release_group"
	id  int64
}

func newRequest(ctx context.Context, s *Server) *request {
	return &request{ctx: ctx, s: s, mem: s.mem.Load(), inc: map[string]bool{}, credits: map[int64][]creditName{},
		artists: map[int64]*entity{}, extras: map[key]*extra{}, rels: map[key][]*relation{}}
}

var knownIncs = strings.Fields(`aliases annotation artist-credits artists collections discids genres isrcs labels
	media ratings recordings releases release-groups tags works various-artists
	user-collections user-genres user-ratings user-tags
	recording-level-rels release-group-level-rels work-level-rels`)

// relatable lists the entity types in the order their relations are returned.
var relatable = []string{"area", "artist", "event", "genre", "instrument", "label", "place",
	"recording", "release", "release_group", "series", "url", "work"}

func (q *request) parseInc(inc string) {
	for _, i := range strings.FieldsFunc(strings.ToLower(inc), func(r rune) bool { return r == ' ' || r == '+' }) {
		if i == "mediums" {
			i = "media"
		}
		if t, ok := strings.CutSuffix(i, "-rels"); ok && slices.Contains(relatable, strings.ReplaceAll(t, "-", "_")) {
			q.inc[i] = true
			continue
		}
		if !slices.Contains(knownIncs, i) {
			q.err = httpError{http.StatusBadRequest, i + " is not a valid option for the inc parameter."}
			return
		}
		q.inc[i] = true
	}
	if q.inc["artists"] {
		q.inc["artist-credits"] = true
	}
	if q.inc["discids"] {
		q.inc["media"] = true
	}
	for _, t := range relatable {
		if q.inc[strings.ReplaceAll(t, "_", "-")+"-rels"] {
			q.relTypes = append(q.relTypes, t)
		}
	}
}

type scanner func(dest ...any)

// each runs a query and calls f for every row.
func (q *request) each(query string, args []any, f func(scanner)) {
	if q.err != nil {
		return
	}
	if q.s.trace != nil {
		q.s.trace(query, args)
	}
	var rows *sql.Rows
	var err error
	if q.tx != nil {
		rows, err = q.tx.QueryContext(q.ctx, query, args...)
	} else {
		rows, err = q.s.db.QueryContext(q.ctx, query, args...)
	}
	if err != nil {
		q.err = fmt.Errorf("%w in %s", err, query)
		return
	}
	defer rows.Close()
	for rows.Next() {
		f(func(dest ...any) {
			if err := rows.Scan(dest...); err != nil && q.err == nil {
				q.err = fmt.Errorf("%w in %s", err, query)
			}
		})
		if q.err != nil {
			return
		}
	}
	if err := rows.Err(); err != nil {
		q.err = err
	}
}

// eachID is each for queries starting "FROM ids": the ids become a table with
// the single column id. CROSS JOIN keeps SQLite from reordering the loops.
func (q *request) eachID(query string, ids []int64, f func(scanner)) {
	if len(ids) == 0 {
		return
	}
	var b strings.Builder
	b.WriteByte('[')
	for i, id := range ids {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatInt(id, 10))
	}
	b.WriteByte(']')
	q.each("WITH ids(id) AS (SELECT value FROM json_each(?)) "+query, []any{b.String()}, f)
}

// find resolves an MBID, following redirects left by merges.
func (q *request) find(typ, mbid string) int64 {
	if q.err != nil {
		return 0
	}
	gid, err := parseMBID(mbid)
	if err != nil {
		q.err = err
		return 0
	}
	var id int64
	get := func(query string) {
		if id == 0 {
			q.each(query, []any{gid}, func(scan scanner) { scan(&id) })
		}
	}
	get("SELECT id FROM " + typ + " WHERE gid = ?")
	if typ != "genre" { // genres are never merged
		get("SELECT new_id FROM " + typ + "_gid_redirect WHERE gid = ?")
	}
	if id == 0 && q.err == nil {
		q.err = errNotFound
	}
	return id
}

func (m *memory) name(table string, id sql.NullInt64) named {
	if !id.Valid {
		return named{}
	}
	return m.names[table][id.Int64]
}

func str(s sql.NullString) any {
	if s.Valid {
		return s.String
	}
	return nil
}

func num(n sql.NullInt64) any {
	if n.Valid {
		return n.Int64
	}
	return nil
}

func uuid(b []byte) any {
	if len(b) != 16 {
		return nil
	}
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

type date struct{ y, m, d sql.NullInt64 }

func (d date) String() string {
	month, day := d.m.Int64 != 0, d.d.Int64 != 0
	s := ""
	switch {
	case d.y.Valid:
		s = fmt.Sprintf("%04d", d.y.Int64)
	case month || day:
		s = "????"
	}
	if month {
		s += fmt.Sprintf("-%02d", d.m.Int64)
	} else if day {
		s += "-??"
	}
	if day {
		s += fmt.Sprintf("-%02d", d.d.Int64)
	}
	return s
}

func (d date) orNull() any {
	if s := d.String(); s != "" {
		return s
	}
	return nil
}

// compare sorts missing parts last, as PostgreSQL does.
func (d date) compare(e date) int {
	for _, p := range [][2]sql.NullInt64{{d.y, e.y}, {d.m, e.m}, {d.d, e.d}} {
		if p[0] == p[1] {
			continue
		}
		if !p[0].Valid || p[1].Valid && p[0].Int64 > p[1].Int64 {
			return 1
		}
		return -1
	}
	return 0
}

type period struct {
	begin, end date
	ended      bool
}

func (p period) into(o obj) {
	o["begin"], o["end"], o["ended"] = p.begin.orNull(), p.end.orNull(), p.ended
}

func (p *period) dest() []any {
	return []any{&p.begin.y, &p.begin.m, &p.begin.d, &p.end.y, &p.end.m, &p.end.d, &p.ended}
}

func periodCols(t string) string {
	return strings.ReplaceAll(`#.begin_date_year, #.begin_date_month, #.begin_date_day,
		#.end_date_year, #.end_date_month, #.end_date_day, #.ended`, "#", t)
}
