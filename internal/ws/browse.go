package ws

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"

	"modernc.org/sqlite"
)

// Collations for ORDER BY, the same as musicbrainz.org's.
func init() {
	sqlite.MustRegisterCollationUtf8("name", compareNames)
	sqlite.MustRegisterCollationUtf8("plain", comparePlain)
}

const (
	pageSize    = 25
	maxPageSize = 100
)

// page reads limit and offset.
func (q *request) page(form url.Values) (limit, offset int) {
	number := func(name string, or int) int {
		s := form.Get(name)
		if s == "" {
			return or
		}
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			q.err = httpError{http.StatusBadRequest, "The 'limit' and 'offset' parameters must be positive integers"}
		}
		return n
	}
	limit, offset = number("limit", pageSize), number("offset", 0)
	if limit == 0 {
		limit = pageSize
	}
	return min(limit, maxPageSize), offset
}

// choices turns a list such as "album|live" into the ids those names have in
// the given tables, one list per table.
func (q *request) choices(list, what string, tables ...string) [][]int64 {
	out := make([][]int64, len(tables))
next:
	for name := range strings.SplitSeq(strings.ToLower(list), "|") {
		if name == "" {
			continue
		}
		for i, table := range tables {
			for id, n := range q.mem.names[table] {
				if s, _ := n.name.(string); strings.ToLower(s) == name {
					out[i] = append(out[i], id)
					continue next
				}
			}
		}
		q.err = httpError{http.StatusBadRequest, name + " is not a recognized " + what + "."}
		return out
	}
	return out
}

func in(column string, ids []int64) string {
	s := make([]string, len(ids))
	for i, id := range ids {
		s[i] = strconv.FormatInt(id, 10)
	}
	return column + " IN (" + strings.Join(s, ",") + ")"
}

// typeFilter returns conditions on release group g for the type parameter.
func (q *request) typeFilter(form url.Values) string {
	types := q.choices(form.Get("type"), "release-group type", "release_group_primary_type", "release_group_secondary_type")
	where := ""
	if len(types[0]) > 0 {
		where += " AND " + in("g.type", types[0])
	}
	if len(types[1]) > 0 {
		where += " AND EXISTS (SELECT 1 FROM release_group_secondary_type_join j WHERE j.release_group = g.id AND " + in("j.secondary_type", types[1]) + ")"
	}
	return where
}

// sortDate makes a date sortable, with missing parts last.
func sortDate(prefix string) string {
	p := func(part, missing string) string { return "ifnull(" + prefix + part + ", " + missing + ")" }
	return "iif(coalesce(" + prefix + "year, " + prefix + "month, " + prefix + "day) IS NULL, NULL, " +
		p("year", "9999") + " * 10000 + " + p("month", "99") + " * 100 + " + p("day", "99") + ")"
}

// firstDate is the sortable date a release first came out.
func firstDate(release string) string {
	date := sortDate("e.date_")
	return `(SELECT min(d) FROM (SELECT ` + date + ` AS d FROM release_country e WHERE e.release = ` + release + `
		UNION ALL SELECT ` + date + ` FROM release_unknown_country e WHERE e.release = ` + release + `))`
}

// browseGroups lists an artist's release groups.
func (q *request) browseGroups(form url.Values) any {
	q.onlyIncs("release-group", groupIncs...)
	artist := q.linked("release-group", form, "artist")
	limit, offset := q.page(form)
	// Secondary types as strings that sort like the arrays in PostgreSQL.
	secondary := func(value string) string {
		return "(SELECT group_concat(char(100 + n), '') FROM (SELECT DISTINCT " + value + " AS n FROM release_group_secondary_type_join j " +
			"CROSS JOIN release_group_secondary_type t ON t.id = j.secondary_type WHERE j.release_group = g.id ORDER BY 1))"
	}
	const official = "(EXISTS (SELECT 1 FROM release r WHERE r.release_group = g.id AND (r.status IS NULL OR r.status IN (1, 5))) " +
		"OR NOT EXISTS (SELECT 1 FROM release r WHERE r.release_group = g.id))"
	list, total := q.pageOf(`SELECT g.id FROM (SELECT DISTINCT n.artist_credit FROM artist_credit_name n WHERE n.artist = ?) c
		CROSS JOIN release_group g ON g.artist_credit = c.artist_credit
		LEFT JOIN release_group_meta m ON m.id = g.id
		LEFT JOIN release_group_primary_type t ON t.id = g.type
		WHERE true`+q.typeFilter(form)+`
		ORDER BY NOT `+official+`, t.child_order, g.type, `+secondary("t.child_order")+`, `+secondary("t.id")+`,
			`+sortDate("m.first_release_date_")+` NULLS LAST, g.name COLLATE name, g.id`,
		artist, limit, offset)
	groups := q.groups(list)
	return obj{"release-groups": groups, "release-group-count": total, "release-group-offset": offset}
}

// browseReleases lists the releases of an artist or a release group.
func (q *request) browseReleases(form url.Values) any {
	by := "artist"
	if form.Has("release-group") {
		by = "release-group"
	}
	id := q.linked("release", form, by)
	limit, offset := q.page(form)
	where := ""
	if s := q.choices(form.Get("status"), "release status", "release_status")[0]; len(s) > 0 {
		where += " AND " + in("r.status", s)
	}
	const (
		catalog = `(SELECT group_concat(n, ' ') FROM (SELECT DISTINCT l.catalog_number AS n FROM release_label l
			WHERE l.release = r.id AND l.catalog_number IS NOT NULL ORDER BY 1 COLLATE plain))`
		country = `(SELECT min(i.code) FROM release_country e CROSS JOIN iso_3166_1 i ON i.area = e.country WHERE e.release = r.id)`
	)
	date := firstDate("r.id")
	var query string
	if by == "artist" {
		query = `SELECT r.id FROM (SELECT DISTINCT n.artist_credit FROM artist_credit_name n WHERE n.artist = ?) c
			CROSS JOIN release r ON r.artist_credit = c.artist_credit
			CROSS JOIN release_group g ON g.id = r.release_group
			WHERE true` + where + q.typeFilter(form) + `
			ORDER BY ` + date + ` NULLS LAST, ` + catalog + ` COLLATE plain NULLS LAST, ` + country + ` NULLS LAST,
				iif(r.barcode = '', 0, CAST(r.barcode AS INTEGER)) NULLS LAST, r.name COLLATE name, r.id`
	} else {
		query = `SELECT r.id FROM release r WHERE r.release_group = ?` + where + `
			ORDER BY ` + date + ` NULLS LAST, (SELECT min(a.name COLLATE plain) FROM release_country e CROSS JOIN area a ON a.id = e.country WHERE e.release = r.id) COLLATE plain NULLS LAST,
				r.barcode NULLS LAST, r.id`
	}
	list, total := q.pageOf(query, id, limit, offset)
	releases := q.releases(list)
	return obj{"releases": releases, "release-count": total, "release-offset": offset}
}

// linked returns the entity to browse by. It has to exist.
func (q *request) linked(what string, form url.Values, by string) int64 {
	if q.err != nil {
		return 0
	}
	if !form.Has(by) {
		q.err = httpError{http.StatusBadRequest, "This server cannot list " + what + "s by the given parameters."}
		return 0
	}
	return q.find(strings.ReplaceAll(by, "-", "_"), form.Get(by))
}

// pageOf runs a query for sorted ids and returns one page of them and how
// many there are.
func (q *request) pageOf(query string, arg any, limit, offset int) ([]int64, int) {
	key := listKey{query, arg}
	list, ok := q.mem.lists.get(key)
	if !ok {
		list = []int64{}
		q.each(query, []any{arg}, func(scan scanner) {
			var id int64
			scan(&id)
			list = append(list, id)
		})
		if q.err == nil && len(list) > limit {
			q.mem.lists.put(key, list)
		}
	}
	total := len(list)
	from := min(offset, total)
	return slices.Clip(list[from:min(from+limit, total)]), total
}

// lists keeps the last long lists: clients ask for one page after the other,
// and sorting hundreds of thousands of releases takes seconds.
type lists struct {
	mu   sync.Mutex
	ids  map[listKey][]int64
	keys []listKey // oldest first
}

type listKey struct {
	query string
	arg   any
}

const keptLists = 32

func (l *lists) get(key listKey) ([]int64, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	ids, ok := l.ids[key]
	return ids, ok
}

func (l *lists) put(key listKey, ids []int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.ids[key]; ok {
		return
	}
	if len(l.keys) == keptLists {
		delete(l.ids, l.keys[0])
		l.keys = l.keys[1:]
	}
	if l.ids == nil {
		l.ids = map[listKey][]int64{}
	}
	l.ids[key] = ids
	l.keys = append(l.keys, key)
}

// onlyIncs refuses inc values this server has no answer for, rather than
// leaving something out without a word.
func (q *request) onlyIncs(what string, known ...string) {
	for inc := range q.inc {
		if q.err == nil && !strings.HasSuffix(inc, "-rels") && !slices.Contains(known, inc) {
			q.err = httpError{http.StatusBadRequest, "This server does not support inc=" + inc + " for " + what + "."}
		}
	}
}
