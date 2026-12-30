package ws

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"sync"
	"unicode"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

type relation struct {
	id, link           int64
	target             *entity
	targetID, entity0  int64
	backward           bool
	order              int64
	sourceName, tgName string // credited names
	period             period
	typ                linkType
	attrs              []relAttr
}

type relAttr struct {
	linkAttr
	credited, text string
}

func (q *request) renderRelation(r *relation, v view) obj {
	names, values, attrIDs, credits := []string{}, obj{}, obj{}, obj{}
	creditable := false
	for _, a := range r.attrs {
		names = append(names, a.name)
		attrIDs[a.name] = a.gid
		if a.text != "" {
			values[a.name] = a.text
		}
		if a.credited != "" {
			credits[a.name] = a.credited
		}
		creditable = creditable || a.creditable
	}
	o := obj{"type": r.typ.name, "type-id": r.typ.gid, "direction": "forward",
		"attributes": names, "attribute-values": values, "attribute-ids": attrIDs,
		"target-type": r.target.typ, r.target.typ: q.render(r.target, v),
		"source-credit": r.sourceName, "target-credit": r.tgName}
	if r.backward {
		o["direction"] = "backward"
	}
	if r.order != 0 {
		o["ordering-key"] = r.order
	}
	if creditable {
		o["attribute-credits"] = credits
	}
	r.period.into(o)
	return o
}

// loadRelations loads the requested relations of all source entities, by
// type. With work-level-rels, works that turn up get their own relations.
func (q *request) loadRelations(sources map[string][]int64) {
	if len(q.relTypes) == 0 {
		return
	}
	q.relationsOf(sources, false)
	works := map[int64]*entity{}
	for typ, list := range sources {
		for _, id := range list {
			for _, r := range q.rels[key{typ, id}] {
				if r.target.typ == "work" {
					works[r.target.id] = r.target
				}
			}
		}
	}
	if len(works) == 0 {
		return
	}
	q.addWorkDetails(works)
	q.loadExtras("work", keysOf(works))
	if q.inc["work-level-rels"] {
		q.relationsOf(map[string][]int64{"work": keysOf(works)}, true)
	}
}

// relationsOf fills q.rels. skipMany leaves out link types where one entity
// has a flood of relations, such as all recordings of a work.
func (q *request) relationsOf(sources map[string][]int64, skipMany bool) {
	links := map[int64]*relation{} // one representative per link
	targets := map[string][]int64{}
	found := map[key][]*relation{}
	for typ, list := range sources {
		for _, id := range list {
			if q.rels[key{typ, id}] == nil {
				q.rels[key{typ, id}] = []*relation{}
			}
		}
		for _, target := range q.relTypes {
			collect := func(table, from, to string, backward bool) {
				where := ""
				if skipMany {
					where = " JOIN link_type lt ON lt.id = k.link_type WHERE lt." + from + "_cardinality = 0"
				}
				q.eachID(`SELECT ids.id, l.id, l.link, l.`+to+`, l.entity0, l.link_order, l.`+from+`_credit, l.`+to+`_credit,
						k.link_type, `+periodCols("k")+`
					FROM ids CROSS JOIN `+table+` l ON l.`+from+` = ids.id CROSS JOIN link k ON k.id = l.link`+where, list, func(scan scanner) {
					r := &relation{backward: backward}
					var source, linkType int64
					scan(append([]any{&source, &r.id, &r.link, &r.targetID, &r.entity0, &r.order, &r.sourceName, &r.tgName, &linkType}, r.period.dest()...)...)
					r.typ = q.mem.links[linkType]
					links[r.link] = r
					targets[target] = append(targets[target], r.targetID)
					k := key{typ + ">" + target, source}
					found[k] = append(found[k], r)
				})
			}
			if typ <= target {
				collect("l_"+typ+"_"+target, "entity0", "entity1", false)
			}
			if typ >= target {
				collect("l_"+target+"_"+typ, "entity1", "entity0", true)
			}
		}
	}

	attrs := map[int64][]relAttr{}
	q.eachID(`SELECT la.link, la.attribute_type, ifnull(c.credited_as, ''), ifnull(t.text_value, '')
		FROM ids CROSS JOIN link_attribute la ON la.link = ids.id
		LEFT JOIN link_attribute_credit c ON c.link = la.link AND c.attribute_type = la.attribute_type
		LEFT JOIN link_attribute_text_value t ON t.link = la.link AND t.attribute_type = la.attribute_type`, keysOf(links), func(scan scanner) {
		var link, typ int64
		var a relAttr
		scan(&link, &typ, &a.credited, &a.text)
		a.linkAttr = q.mem.attrs[typ]
		attrs[link] = append(attrs[link], a)
	})
	for _, list := range attrs {
		slices.SortFunc(list, func(a, b relAttr) int { return cmp.Compare(a.name, b.name) })
	}

	loaded := map[string]map[int64]*entity{}
	var credits []int64
	for typ, list := range targets {
		loaded[typ] = q.load(typ, unique(list))
		if q.inc["artist-credits"] {
			for _, e := range loaded[typ] {
				if e.credit != 0 {
					credits = append(credits, e.credit)
				}
			}
		}
	}
	q.loadCredits(credits)
	if q.err != nil {
		return
	}

	for _, typ := range slices.Sorted(maps.Keys(sources)) {
		for _, target := range q.relTypes {
			// Relations between two entities of one type are sorted by the
			// entity on the left side, even if that is the source.
			same := typ == target
			var self map[int64]*entity
			if same {
				self = q.load(typ, unique(sources[typ]))
				if q.err != nil {
					return
				}
			}
			for _, id := range sources[typ] {
				list := found[key{typ + ">" + target, id}]
				list = slices.DeleteFunc(list, func(r *relation) bool {
					r.target, r.attrs = loaded[target][r.targetID], attrs[r.link]
					return r.target == nil
				})
				slices.SortFunc(list, func(a, b *relation) int {
					if c := cmp.Or(comparePlain(a.typ.name, b.typ.name), a.period.begin.compare(b.period.begin),
						a.period.end.compare(b.period.end), cmp.Compare(btoi(a.period.ended), btoi(b.period.ended))); c != 0 {
						return c
					}
					an, bn, at, bt := a.target.sort, b.target.sort, a.targetID, b.targetID
					if same {
						at, bt = a.entity0, b.entity0
						if !a.backward {
							an = self[id].sort
						}
						if !b.backward {
							bn = self[id].sort
						}
					}
					compare := compareNames
					if target == "url" {
						compare = comparePlain
					}
					return cmp.Or(compare(an, bn), cmp.Compare(at, bt), cmp.Compare(a.id, b.id))
				})
				k := key{typ, id}
				q.rels[k] = append(q.rels[k], list...)
			}
		}
	}
}

// addWorkDetails adds ISWCs and languages to works.
func (q *request) addWorkDetails(works map[int64]*entity) {
	list := keysOf(works)
	q.eachID("SELECT i.work, i.iswc FROM ids CROSS JOIN iswc i ON i.work = ids.id ORDER BY i.iswc, i.id", list, func(scan scanner) {
		var id int64
		var iswc string
		scan(&id, &iswc)
		f := works[id].fields
		f["iswcs"] = append(f["iswcs"].([]string), iswc)
	})
	q.eachID(`SELECT w.work, coalesce(l.iso_code_3, l.iso_code_2t) FROM ids CROSS JOIN work_language w ON w.work = ids.id
		CROSS JOIN language l ON l.id = w.language`, list, func(scan scanner) {
		var id int64
		var code string
		scan(&id, &code)
		f := works[id].fields
		langs := append(f["languages"].([]string), code)
		f["languages"], f["language"] = langs, langs[0]
		if len(langs) > 1 {
			f["language"] = "mul"
		}
	})
}

var collators = sync.Pool{New: func() any { return collate.New(language.Und, collate.Numeric) }}

// compareNames orders names the way musicbrainz.org does.
func compareNames(a, b string) int {
	if a == b {
		return 0
	}
	c := collators.Get().(*collate.Collator)
	defer collators.Put(c)
	return c.CompareString(a, b)
}

// comparePlain orders URLs and relationship types, which musicbrainz.org
// leaves to its database's locale: letters and digits first, whatever the case.
func comparePlain(a, b string) int {
	return cmp.Or(cmp.Compare(plain(a), plain(b)), cmp.Compare(a, b))
}

func plain(s string) string {
	return strings.Map(func(r rune) rune {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return -1
		}
		return unicode.ToLower(r)
	}, s)
}

func keysOf[V any](m map[int64]V) []int64 { return slices.Sorted(maps.Keys(m)) }
