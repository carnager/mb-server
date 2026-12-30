package ws

import (
	"cmp"
	"database/sql"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"mb-server/internal/schema"
)

// clause is one part of a search such as artist:"nirvana".
type clause struct{ field, text string }

// parseQuery reads the part of the Lucene syntax that programs use: words and
// "phrases", each after an optional field:, joined by AND. Anything else is
// refused rather than misunderstood. loose is set for plain words without AND.
func parseQuery(s string, fields ...string) (out []clause, loose bool, err error) {
	bad := func(msg string) ([]clause, bool, error) {
		return nil, false, httpError{http.StatusBadRequest, msg}
	}
	r := []rune(s)
	words := 0
	and := false
	for i := 0; i < len(r); {
		if unicode.IsSpace(r[i]) {
			i++
			continue
		}
		c, quoted, escaped := clause{}, false, false
		var b strings.Builder
	word:
		for ; i < len(r); i++ {
			switch {
			case r[i] == '\\' && i+1 < len(r):
				i++
				escaped = true
				b.WriteRune(r[i])
			case r[i] == '"':
				quoted = true
				for i++; i < len(r) && r[i] != '"'; i++ {
					if r[i] == '\\' && i+1 < len(r) {
						i++
					}
					b.WriteRune(r[i])
				}
				if i == len(r) {
					return bad("The query has an unclosed quote.")
				}
			case r[i] == ':' && c.field == "" && !quoted && b.Len() > 0:
				c.field = strings.ToLower(b.String())
				b.Reset()
			case strings.ContainsRune("()[]{}^~", r[i]):
				return bad("This server does not support " + string(r[i]) + " in queries.")
			case unicode.IsSpace(r[i]):
				break word
			default:
				b.WriteRune(r[i])
			}
		}
		c.text = b.String()
		if !quoted && !escaped && c.field == "" {
			switch c.text {
			case "AND", "&&":
				and = true
				continue
			case "OR", "||", "NOT", "!":
				return bad("This server does not support " + c.text + " in queries.")
			}
		}
		if c.field != "" && !slices.Contains(fields, c.field) {
			return bad("This server cannot search by " + c.field + ".")
		}
		if !quoted && c.field == "" {
			words++
		}
		if strings.TrimSpace(c.text) != "" {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return bad("The query is empty.")
	}
	return out, !and && words == len(out), nil
}

// match builds an FTS5 expression from clauses. columns maps fields to columns
// of the search table. With exact, the text has to be the whole name.
func match(list []clause, columns map[string]string, op string, exact bool) string {
	var parts []string
	for _, c := range list {
		text := c.text
		if exact {
			text = schema.NameStart + " " + text + " " + schema.NameEnd
		}
		parts = append(parts, "{"+columns[c.field]+`} : "`+strings.ReplaceAll(text, `"`, `""`)+`"`)
	}
	return strings.Join(parts, " "+op+" ")
}

type hit struct {
	id    int64
	score int
}

const maxHits = 1000 // considered for sorting

// search collects hits, best first, from one FTS5 expression after another.
// Each may award at most the given score.
func (q *request) search(table, where string, tries []struct {
	expr string
	best int
}) []hit {
	seen := map[int64]bool{}
	var out []hit
	for _, t := range tries {
		top := 0.0
		q.each("SELECT s.rowid, s.rank FROM "+table+" s WHERE "+table+" MATCH ?"+where+" ORDER BY s.rank LIMIT "+strconv.Itoa(maxHits),
			[]any{t.expr}, func(scan scanner) {
				var id int64
				var rank float64 // negative, lower is better
				scan(&id, &rank)
				if top == 0 {
					top = rank
				}
				if !seen[id] {
					seen[id] = true
					score := t.best
					if top < 0 {
						score = int(float64(t.best) * rank / top)
					}
					out = append(out, hit{id, max(score, 1)})
				}
			})
	}
	return out
}

type try = struct {
	expr string
	best int
}

// searchArtists finds artists by name, alias or a name they were credited as.
func (q *request) searchArtists(form url.Values) any {
	q.onlyIncs("artist searches")
	limit, offset := q.page(form)
	list, loose, err := parseQuery(form.Get("query"), "artist", "name", "alias", "sortname")
	if err != nil && q.err == nil {
		q.err = err
	}
	if q.err != nil {
		return nil
	}
	if loose { // the words may be a whole name
		var words []string
		for _, c := range list {
			words = append(words, c.text)
		}
		list = []clause{{"", strings.Join(words, " ")}}
	}
	all := map[string]string{"": "name other", "artist": "name other", "name": "name", "alias": "other", "sortname": "other"}
	name := map[string]string{"": "name", "artist": "name", "name": "name", "alias": "other", "sortname": "other"}
	exact := q.search("artist_search", "", []try{{match(list, name, "AND", true), 100}})
	for i := range exact {
		exact[i].score = 100
	}
	// Many artists share a name: those with more albums come first. Names
	// without letters, such as "!!!", all look the same to the index.
	albums := map[int64]int64{}
	q.eachID(`SELECT a.id, a.name, (SELECT count(*) FROM artist_credit_name n CROSS JOIN release_group g ON g.artist_credit = n.artist_credit
		WHERE n.artist = a.id) FROM ids CROSS JOIN artist a ON a.id = ids.id`, ids(exact, func(h hit) int64 { return h.id }), func(scan scanner) {
		var id, n int64
		var name string
		scan(&id, &name, &n)
		albums[id] = n
		if plain(name) == "" && name != list[0].text {
			albums[id] = -1
		}
	})
	exact = slices.DeleteFunc(exact, func(h hit) bool { return albums[h.id] < 0 })
	slices.SortStableFunc(exact, func(a, b hit) int {
		return cmp.Or(cmp.Compare(albums[b.id], albums[a.id]), cmp.Compare(a.id, b.id))
	})
	tries := []try{{match(list, all, "AND", true), 94}, {match(list, all, "AND", false), 90}}
	if plain(list[0].text) == "" {
		tries = nil
	}
	var anyWord []try // only if nothing has them all
	if loose {
		var words []clause
		for w := range strings.FieldsSeq(list[0].text) {
			words = append(words, clause{"", w})
		}
		tries = append(tries, try{match(words, all, "AND", false), 80})
		if len(words) > 1 {
			anyWord = []try{{match(words, all, "OR", false), 60}}
		}
	}
	hits := exact
	if len(exact) < offset+limit || len(exact) == 0 {
		have := map[int64]bool{}
		for _, h := range exact {
			have[h.id] = true
		}
		more := q.search("artist_search", "", tries)
		if len(exact)+len(more) == 0 {
			more = q.search("artist_search", "", anyWord)
		}
		for _, h := range more {
			if !have[h.id] {
				hits = append(hits, h)
			}
		}
	}
	slices.SortStableFunc(hits, func(a, b hit) int { return cmp.Compare(b.score, a.score) })
	total := len(hits)
	hits = hits[min(offset, total):min(offset+limit, total)]
	idList := ids(hits, func(h hit) int64 { return h.id })
	q.inc["aliases"], q.inc["tags"] = true, true
	artists := q.load("artist", idList)
	q.addArtistDetails(artists)
	return q.found("artists", total, offset, hits, q.renderAll("artist", idList, artists))
}

// searchReleases finds releases by title, artist and number of tracks.
func (q *request) searchReleases(form url.Values) any {
	q.onlyIncs("release searches")
	limit, offset := q.page(form)
	list, _, err := parseQuery(form.Get("query"), "release", "artist", "tracks")
	if err != nil && q.err == nil {
		q.err = err
	}
	where, tracks := "", 0
	list = slices.DeleteFunc(list, func(c clause) bool {
		if c.field != "tracks" {
			return false
		}
		n, err := strconv.Atoi(c.text)
		if err != nil && q.err == nil {
			q.err = httpError{http.StatusBadRequest, "tracks has to be a number."}
		}
		// In total or on one disc: a hybrid SACD has each track three times.
		tracks = n
		where += fmt.Sprintf(" AND (SELECT sum(m.track_count) = %[1]d OR max(m.track_count = %[1]d) FROM medium m WHERE m.release = s.rowid)", n)
		return true
	})
	if q.err == nil && len(list) == 0 {
		q.err = httpError{http.StatusBadRequest, "The query needs a title or an artist."}
	}
	if q.err != nil {
		return nil
	}
	columns := map[string]string{"": "title", "release": "title", "artist": "artist"}
	exact := q.search("release_search", where, []try{{match(list, columns, "AND", true), 100}})
	for i := range exact {
		exact[i].score = 100
	}
	hits := exact
	if len(exact) < offset+limit {
		have := map[int64]bool{}
		for _, h := range exact {
			have[h.id] = true
		}
		for _, h := range q.search("release_search", where, []try{{match(list, columns, "AND", false), 90}}) {
			if !have[h.id] {
				hits = append(hits, h)
			}
		}
	}
	// Editions of an album score the same: the oldest first. Those with the
	// right number of tracks on one of several discs come after the others.
	dates := map[int64]int64{}
	part := map[int64]bool{}
	q.eachID("SELECT ids.id, ifnull("+firstDate("ids.id")+", 99999999), (SELECT ifnull(sum(m.track_count), 0) FROM medium m WHERE m.release = ids.id) FROM ids",
		ids(hits, func(h hit) int64 { return h.id }), func(scan scanner) {
			var id, d, n int64
			scan(&id, &d, &n)
			dates[id], part[id] = d, tracks > 0 && int(n) != tracks
		})
	for i, h := range hits {
		if part[h.id] {
			hits[i].score = h.score * 96 / 100
		}
	}
	slices.SortStableFunc(hits, func(a, b hit) int {
		return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(dates[a.id], dates[b.id]), cmp.Compare(a.id, b.id))
	})
	total := len(hits)
	hits = hits[min(offset, total):min(offset+limit, total)]
	for _, inc := range []string{"artist-credits", "labels", "media", "release-groups"} {
		q.inc[inc] = true
	}
	releases := q.releases(ids(hits, func(h hit) int64 { return h.id }))
	for _, r := range releases {
		count := int64(0)
		media, _ := r["media"].([]obj)
		for _, m := range media {
			n, _ := m["track-count"].(int64)
			count += n
		}
		r["track-count"] = count
	}
	return q.found("releases", total, offset, hits, releases)
}

// searchGroups finds release groups by title and artist, through the titles of
// their releases: one without any, or named like none of them, is not found.
func (q *request) searchGroups(form url.Values) any {
	q.onlyIncs("release-group searches")
	limit, offset := q.page(form)
	list, _, err := parseQuery(form.Get("query"), "releasegroup", "release", "artist")
	if err != nil && q.err == nil {
		q.err = err
	}
	if q.err != nil {
		return nil
	}
	title := ""
	for _, c := range list {
		if c.field != "artist" {
			title = strings.TrimSpace(title + " " + c.text)
		}
	}
	columns := map[string]string{"": "title", "releasegroup": "title", "release": "title", "artist": "artist"}
	releases := q.search("release_search", "", []try{{match(list, columns, "AND", true), 100}})
	for i := range releases {
		releases[i].score = 100
	}
	releases = append(releases, q.search("release_search", "", []try{{match(list, columns, "AND", false), 90}})...)
	scores := map[int64]int{}
	for _, h := range releases {
		scores[h.id] = max(scores[h.id], h.score)
	}
	type group struct {
		hit
		order, date int64
	}
	found := map[int64]*group{}
	q.eachID(`SELECT ids.id, g.id, g.name, ifnull(t.child_order, 99) * 2
			+ EXISTS (SELECT 1 FROM release_group_secondary_type_join j WHERE j.release_group = g.id), ifnull(`+sortDate("m.first_release_date_")+`, 99999999)
		FROM ids CROSS JOIN release r ON r.id = ids.id CROSS JOIN release_group g ON g.id = r.release_group
		LEFT JOIN release_group_meta m ON m.id = g.id
		LEFT JOIN release_group_primary_type t ON t.id = g.type`, keysOf(scores), func(scan scanner) {
		var release int64
		var name string
		var g group
		scan(&release, &g.id, &name, &g.order, &g.date)
		g.score = scores[release]
		if g.score == 100 && title != "" && plain(name) != plain(title) {
			g.score = 95 // only an edition of it is called that
		}
		if have := found[g.id]; have == nil || have.score < g.score {
			found[g.id] = &g
		}
	})
	// Of several with the same name albums come first, then the oldest.
	groups := slices.SortedFunc(maps.Values(found), func(a, b *group) int {
		return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(a.order, b.order), cmp.Compare(a.date, b.date), cmp.Compare(a.id, b.id))
	})
	total := len(groups)
	var hits []hit
	for _, g := range groups[min(offset, total):min(offset+limit, total)] {
		hits = append(hits, g.hit)
	}
	idList := ids(hits, func(h hit) int64 { return h.id })
	q.inc["artist-credits"], q.inc["tags"] = true, true
	items := q.groups(idList)
	editions := map[int64][]obj{}
	q.eachID("SELECT ids.id, r.gid, r.name, r.status FROM ids CROSS JOIN release r ON r.release_group = ids.id ORDER BY r.id", idList, func(scan scanner) {
		var id int64
		var gid []byte
		var name string
		var status sql.NullInt64
		scan(&id, &gid, &name, &status)
		o := obj{"id": uuid(gid), "title": name}
		if s, ok := q.mem.names["release_status"][status.Int64]; ok {
			o["status"], o["status-id"] = s.name, s.gid
		}
		editions[id] = append(editions[id], o)
	})
	for i, o := range items {
		o["releases"], o["count"] = editions[idList[i]], len(editions[idList[i]])
	}
	return q.found("release-groups", total, offset, hits, items)
}

func (q *request) found(list string, total, offset int, hits []hit, items []obj) any {
	if q.err != nil {
		return nil
	}
	for i, o := range items {
		o["score"] = hits[i].score
	}
	return obj{"created": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), "count": total, "offset": offset, list: items}
}
