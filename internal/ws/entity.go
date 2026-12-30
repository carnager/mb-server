package ws

import (
	"cmp"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// entity is a loaded MusicBrainz entity. fields holds what is always shown;
// render adds what depends on where it appears.
type entity struct {
	key
	credit int64  // artist credit, for types that have one
	sort   string // what relations to it are sorted by
	fields obj
}

type creditName struct {
	name, join string
	artist     int64
}

// extra holds the optional parts requested with inc=. It is shared by every
// place an entity shows up in a response.
type extra struct {
	aliases, tags, genres []obj
	rating, votes         any
	isrcs                 []string
}

// view says which optional parts to show at a point in the response. The
// rules mirror the official server, which leaves out repeated artist details.
type view struct {
	top           bool
	ratings       bool  // ratings are also shown below the top level
	inRelation    bool  // no aliases or tags on relation targets
	inWork        bool  // below the relations of a work
	releaseCredit int64 // artist credit of the surrounding release
	trackCredit   int64 // artist credit of the surrounding track
}

var (
	hasRating = []string{"artist", "event", "label", "place", "recording", "release_group", "work"}
)

func ids[E any](s []E, f func(E) int64) []int64 {
	seen := map[int64]bool{}
	var out []int64
	for _, e := range s {
		if id := f(e); id != 0 && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func unique(s []int64) []int64 { return ids(s, func(id int64) int64 { return id }) }

func (q *request) credited(credit, artist int64) bool {
	return slices.ContainsFunc(q.credits[credit], func(c creditName) bool { return c.artist == artist })
}

func (q *request) render(e *entity, v view) obj {
	o := maps.Clone(e.fields)
	x := q.extras[e.key]
	if x == nil {
		x = &extra{}
	}
	sub := v
	sub.top = false
	if e.credit != 0 && q.inc["artist-credits"] {
		o["artist-credit"] = q.renderCredit(e.credit, sub)
	}
	onRelease, onTrack := false, false
	if e.typ == "artist" {
		onRelease, onTrack = q.credited(v.releaseCredit, e.id), q.credited(v.trackCredit, e.id)
	}
	if q.inc["aliases"] && e.typ != "url" && !v.inRelation &&
		!(v.releaseCredit != 0 && v.trackCredit != 0 && (onRelease || onTrack)) {
		o["aliases"] = list(x.aliases)
	}
	if e.typ != "url" && e.typ != "genre" && !v.inRelation && !onRelease && !onTrack {
		if q.inc["tags"] {
			o["tags"] = list(x.tags)
		}
		if q.inc["genres"] {
			o["genres"] = list(x.genres)
		}
	}
	if q.inc["ratings"] && (v.top || v.ratings) && slices.Contains(hasRating, e.typ) {
		votes := x.votes
		if votes == nil {
			votes = 0
		}
		o["rating"] = obj{"value": x.rating, "votes-count": votes}
	}
	if e.typ == "recording" && q.inc["isrcs"] {
		o["isrcs"] = list(x.isrcs)
	}
	// Only works show relations inside another relation. Anything else could be
	// one of the sources again: linked recordings of one release, say.
	if rels, ok := q.rels[e.key]; ok && (!v.inRelation || e.typ == "work" && !v.inWork) {
		sub.inWork = e.typ == "work"
		sub.inRelation = true
		out := make([]obj, len(rels))
		for i, r := range rels {
			out[i] = q.renderRelation(r, sub)
		}
		o["relations"] = out
	}
	return o
}

// list keeps empty lists from being encoded as null.
func list[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func (q *request) renderCredit(id int64, v view) []obj {
	names := q.credits[id]
	out := make([]obj, len(names))
	for i, c := range names {
		out[i] = obj{"name": c.name, "joinphrase": c.join, "artist": q.render(q.artists[c.artist], v)}
	}
	return out
}

// loadCredits loads artist credits and the artists on them.
func (q *request) loadCredits(credits []int64) {
	todo := slices.DeleteFunc(unique(credits), func(id int64) bool { return q.credits[id] != nil })
	var artists []int64
	q.eachID(`SELECT n.artist_credit, n.name, n.join_phrase, n.artist
		FROM ids CROSS JOIN artist_credit_name n ON n.artist_credit = ids.id
		ORDER BY n.artist_credit, n.position`, todo, func(scan scanner) {
		var id int64
		var c creditName
		scan(&id, &c.name, &c.join, &c.artist)
		q.credits[id] = append(q.credits[id], c)
		if q.artists[c.artist] == nil {
			artists = append(artists, c.artist)
		}
	})
	for _, a := range q.load("artist", unique(artists)) {
		q.artists[a.id] = a
	}
}

// loadCreditExtras loads the extras of all artists on the given credits.
func (q *request) loadCreditExtras(credits []int64) {
	var artists []creditName
	for _, id := range credits {
		artists = append(artists, q.credits[id]...)
	}
	q.loadExtras("artist", ids(artists, func(c creditName) int64 { return c.artist }))
}

// loadExtras loads the aliases, tags, ratings and ISRCs asked for.
func (q *request) loadExtras(typ string, idList []int64) {
	idList = slices.DeleteFunc(unique(idList), func(id int64) bool { return q.extras[key{typ, id}] != nil })
	for _, id := range idList {
		q.extras[key{typ, id}] = &extra{}
	}
	if q.inc["aliases"] && typ != "url" {
		q.eachID(`SELECT a.`+typ+`, a.name, a.sort_name, a.locale, a.primary_for_locale, a.type, `+periodCols("a")+`
			FROM ids CROSS JOIN `+typ+`_alias a ON a.`+typ+` = ids.id
			ORDER BY a.name, a.locale NULLS LAST, a.primary_for_locale DESC,
				a.begin_date_year NULLS LAST, a.begin_date_month NULLS LAST, a.begin_date_day NULLS LAST,
				a.end_date_year NULLS LAST, a.end_date_month NULLS LAST, a.end_date_day NULLS LAST, a.sort_name, a.id`, idList, func(scan scanner) {
			var id int64
			var name, sortName string
			var locale sql.NullString
			var primary bool
			var typeID sql.NullInt64
			var p period
			scan(append([]any{&id, &name, &sortName, &locale, &primary, &typeID}, p.dest()...)...)
			t := q.mem.name(typ+"_alias_type", typeID)
			o := obj{"name": name, "sort-name": sortName, "locale": str(locale), "primary": nil, "type": t.name, "type-id": t.gid}
			if locale.String != "" {
				o["primary"] = primary
			}
			p.into(o)
			x := q.extras[key{typ, id}]
			x.aliases = append(x.aliases, o)
		})
	}
	if q.inc["tags"] && typ != "url" && typ != "genre" {
		q.eachID(`SELECT t.`+typ+`, tag.name, t.count FROM ids CROSS JOIN `+typ+`_tag t ON t.`+typ+` = ids.id
			CROSS JOIN tag ON tag.id = t.tag WHERE t.count > 0 ORDER BY tag.name`, idList, func(scan scanner) {
			var id, count int64
			var name string
			scan(&id, &name, &count)
			x := q.extras[key{typ, id}]
			x.tags = append(x.tags, obj{"name": name, "count": count})
		})
	}
	if q.inc["genres"] && typ != "url" && typ != "genre" {
		q.eachID(`SELECT t.`+typ+`, g.gid, g.name, g.comment, t.count FROM ids CROSS JOIN `+typ+`_tag t ON t.`+typ+` = ids.id
			CROSS JOIN tag ON tag.id = t.tag CROSS JOIN genre g ON g.name = tag.name
			WHERE t.count > 0 ORDER BY g.name`, idList, func(scan scanner) {
			var id, count int64
			var gid []byte
			var name, comment string
			scan(&id, &gid, &name, &comment, &count)
			x := q.extras[key{typ, id}]
			x.genres = append(x.genres, obj{"id": uuid(gid), "name": name, "disambiguation": comment, "count": count})
		})
	}
	if q.inc["ratings"] && slices.Contains(hasRating, typ) {
		q.eachID(`SELECT m.id, m.rating, m.rating_count FROM ids CROSS JOIN `+typ+`_meta m ON m.id = ids.id`, idList, func(scan scanner) {
			var id int64
			var rating, votes sql.NullInt64
			scan(&id, &rating, &votes)
			x := q.extras[key{typ, id}]
			x.votes = num(votes)
			if rating.Valid {
				x.rating = float64(rating.Int64) / 20
			}
		})
	}
	if q.inc["isrcs"] && typ == "recording" {
		q.eachID(`SELECT i.recording, i.isrc FROM ids CROSS JOIN isrc i ON i.recording = ids.id ORDER BY i.isrc`, idList, func(scan scanner) {
			var id int64
			var isrc string
			scan(&id, &isrc)
			x := q.extras[key{typ, id}]
			x.isrcs = append(x.isrcs, isrc)
		})
	}
}

// load fetches the basic fields of entities, keyed by id. Details that the
// official server only shows for directly requested entities are added by the
// caller; see addWorkDetails, addGroupTypes and addReleaseTypes.
func (q *request) load(typ string, idList []int64) map[int64]*entity {
	out := make(map[int64]*entity, len(idList))
	// cols follow "e.id, e.gid, e.comment"; scan receives their destinations.
	run := func(cols string, dest []any, fill func(e *entity)) {
		var id int64
		var gid []byte
		var comment sql.NullString
		if typ == "url" {
			cols = "NULL, " + cols
		} else {
			cols = "e.comment, " + cols
		}
		q.eachID("SELECT e.id, e.gid, "+cols+" FROM ids CROSS JOIN "+typ+" e ON e.id = ids.id", idList, func(scan scanner) {
			scan(append([]any{&id, &gid, &comment}, dest...)...)
			e := &entity{key: key{typ, id}, fields: obj{"id": uuid(gid)}}
			if typ != "url" {
				e.fields["disambiguation"] = comment.String
			}
			fill(e)
			out[id] = e
		})
	}
	setType := func(e *entity, id sql.NullInt64) {
		t := q.mem.name(typ+"_type", id)
		e.fields["type"], e.fields["type-id"] = t.name, t.gid
	}
	var name, text sql.NullString
	var typeID, n1, n2 sql.NullInt64

	switch typ {
	case "artist":
		areas := map[int64]sql.NullInt64{}
		run("e.name, e.sort_name, e.type, e.area", []any{&name, &text, &typeID, &n1}, func(e *entity) {
			e.sort = text.String
			e.fields["name"], e.fields["sort-name"] = name.String, text.String
			setType(e, typeID)
			areas[e.id] = n1
		})
		codes := q.countries(areas)
		for id, e := range out {
			e.fields["country"] = codes[areas[id].Int64]
		}
	case "label":
		run("e.name, e.label_code, e.type", []any{&name, &n1, &typeID}, func(e *entity) {
			e.sort = name.String
			e.fields["name"], e.fields["sort-name"], e.fields["label-code"] = name.String, name.String, num(n1)
			setType(e, typeID)
		})
	case "recording":
		var video bool
		run("e.name, e.artist_credit, e.length, e.video", []any{&name, &n1, &n2, &video}, func(e *entity) {
			e.sort, e.credit = name.String, n1.Int64
			e.fields["title"], e.fields["length"], e.fields["video"] = name.String, num(n2), video
		})
	case "work":
		run("e.name, e.type", []any{&name, &typeID}, func(e *entity) {
			e.sort = name.String
			e.fields["title"] = name.String
			e.fields["iswcs"], e.fields["attributes"], e.fields["languages"], e.fields["language"] = []string{}, []obj{}, []string{}, nil
			setType(e, typeID)
		})
	case "url":
		run("e.url", []any{&text}, func(e *entity) {
			e.sort = text.String
			e.fields["resource"] = text.String
		})
	case "release_group":
		run("e.name, e.artist_credit", []any{&name, &n1}, func(e *entity) {
			e.sort, e.credit = name.String, n1.Int64
			maps.Copy(e.fields, obj{"title": name.String, "primary-type": nil, "primary-type-id": nil,
				"secondary-types": []any{}, "secondary-type-ids": []any{}, "first-release-date": ""})
		})
	case "release":
		q.loadReleases(run, out)
	case "area":
		run("e.name, e.type", []any{&name, &typeID}, func(e *entity) {
			e.sort = name.String
			e.fields["name"], e.fields["sort-name"] = name.String, name.String
			setType(e, typeID)
		})
		for _, table := range []string{"iso_3166_1", "iso_3166_2", "iso_3166_3"} {
			field := strings.ReplaceAll(table, "_", "-") + "-codes"
			q.eachID("SELECT i.area, i.code FROM ids CROSS JOIN "+table+" i ON i.area = ids.id ORDER BY i.code", idList, func(scan scanner) {
				var id int64
				var code string
				scan(&id, &code)
				codes, _ := out[id].fields[field].([]string)
				out[id].fields[field] = append(codes, code)
			})
		}
	case "place":
		areaOf := map[int64]int64{}
		var address sql.NullString
		run("e.name, e.type, e.address, e.area, e.coordinates", []any{&name, &typeID, &address, &n1, &text}, func(e *entity) {
			e.sort = name.String
			e.fields["name"], e.fields["address"], e.fields["area"] = name.String, address.String, nil
			e.fields["coordinates"] = coordinates(text.String)
			setType(e, typeID)
			if n1.Valid {
				areaOf[e.id] = n1.Int64
			}
		})
		areas := q.load("area", unique(slices.Collect(maps.Values(areaOf))))
		for id, area := range areaOf {
			if a := areas[area]; a != nil {
				out[id].fields["area"] = a.fields
			}
		}
	case "event":
		var p period
		var setlist sql.NullString
		var cancelled bool
		run("e.name, e.type, e.time, e.setlist, e.cancelled, "+periodCols("e"),
			append([]any{&name, &typeID, &text, &setlist, &cancelled}, p.dest()...), func(e *entity) {
				e.sort = name.String
				span := obj{}
				p.into(span)
				t := text.String
				if len(t) > 5 {
					t = t[:5]
				}
				maps.Copy(e.fields, obj{"name": name.String, "time": t, "setlist": setlist.String, "cancelled": cancelled, "life-span": span})
				setType(e, typeID)
			})
	case "series":
		run("e.name, e.type", []any{&name, &typeID}, func(e *entity) {
			e.sort = name.String
			e.fields["name"] = name.String
			setType(e, typeID)
		})
	case "instrument":
		run("e.name, e.type, e.description", []any{&name, &typeID, &text}, func(e *entity) {
			e.sort = name.String
			e.fields["name"], e.fields["description"] = name.String, text.String
			setType(e, typeID)
		})
	case "genre":
		run("e.name", []any{&name}, func(e *entity) {
			e.sort = name.String
			e.fields["name"] = name.String
		})
	default:
		q.err = fmt.Errorf("cannot load %q", typ)
	}
	return out
}

// coordinates parses a PostgreSQL point, "(latitude,longitude)".
func coordinates(s string) any {
	lat, long, ok := strings.Cut(strings.Trim(s, "()"), ",")
	if !ok {
		return nil
	}
	x, err1 := strconv.ParseFloat(lat, 64)
	y, err2 := strconv.ParseFloat(long, 64)
	if cmp.Or(err1, err2) != nil {
		return nil
	}
	return obj{"latitude": x, "longitude": y}
}

// partOf is the MBID of the "area part of area" link type.
const partOf = "de7cc874-8b1b-3a05-8272-f3834c968fb7"

// countries finds the ISO code of the country each area lies in.
func (q *request) countries(areas map[int64]sql.NullInt64) map[int64]any {
	out := map[int64]any{}
	var todo []int64
	for _, a := range areas {
		if !a.Valid || slices.Contains(todo, a.Int64) {
			continue
		}
		if c, ok := q.mem.country.Load(a.Int64); ok {
			out[a.Int64] = c
		} else {
			todo = append(todo, a.Int64)
		}
	}
	if len(todo) == 0 {
		return out
	}
	gid, _ := parseMBID(partOf)
	for _, area := range todo {
		var code any
		q.each(`WITH RECURSIVE up(area, depth) AS (
				SELECT ?1, 0
				UNION
				SELECT l.entity0, up.depth + 1 FROM up
				CROSS JOIN l_area_area l ON l.entity1 = up.area
				CROSS JOIN link ON link.id = l.link
				WHERE link.link_type = (SELECT id FROM link_type WHERE gid = ?2) AND up.depth < 10)
			SELECT i.code FROM up CROSS JOIN iso_3166_1 i ON i.area = up.area CROSS JOIN area a ON a.id = up.area
			WHERE up.depth = 0 OR a.type = 1 ORDER BY up.depth, i.code LIMIT 1`, []any{area, gid}, func(scan scanner) {
			var c string
			scan(&c)
			code = c
		})
		if q.err != nil {
			return out
		}
		q.mem.country.Store(area, code)
		out[area] = code
	}
	return out
}
