package ws

import "database/sql"

// lookupArtist returns an artist with what inc asks for.
func (q *request) lookupArtist(mbid string) any {
	q.onlyIncs("artist", "aliases", "annotation", "genres", "tags", "ratings")
	id := q.find("artist", mbid)
	if q.err != nil {
		return nil
	}
	list := []int64{id}
	artists := q.load("artist", list)
	q.addArtistDetails(artists)
	return q.renderTop("artist", list, artists)
}

// addArtistDetails adds what only requested artists show.
func (q *request) addArtistDetails(artists map[int64]*entity) {
	list := keysOf(artists)
	type places struct{ area, begin, end sql.NullInt64 }
	of := map[int64]places{}
	var areaIDs []int64
	var p period
	q.eachID("SELECT e.id, e.gender, e.area, e.begin_area, e.end_area, "+periodCols("e")+" FROM ids CROSS JOIN artist e ON e.id = ids.id", list, func(scan scanner) {
		var id int64
		var gender sql.NullInt64
		var at places
		scan(append([]any{&id, &gender, &at.area, &at.begin, &at.end}, p.dest()...)...)
		f, g, span := artists[id].fields, q.mem.name("gender", gender), obj{}
		p.into(span)
		f["gender"], f["gender-id"], f["life-span"] = g.name, g.gid, span
		f["ipis"], f["isnis"] = []string{}, []string{}
		of[id] = at
		areaIDs = append(areaIDs, at.area.Int64, at.begin.Int64, at.end.Int64)
	})
	areas := q.load("area", unique(areaIDs))
	area := func(id sql.NullInt64) any {
		if a := areas[id.Int64]; a != nil {
			return areaWithoutType(a)
		}
		return nil
	}
	for id, at := range of {
		f := artists[id].fields
		f["area"], f["begin-area"], f["end-area"] = area(at.area), area(at.begin), area(at.end)
	}
	for _, code := range []string{"ipi", "isni"} {
		q.eachID("SELECT c.artist, c."+code+" FROM ids CROSS JOIN artist_"+code+" c ON c.artist = ids.id ORDER BY c."+code, list, func(scan scanner) {
			var id int64
			var v string
			scan(&id, &v)
			f := artists[id].fields
			f[code+"s"] = append(f[code+"s"].([]string), v)
		})
	}
}

// lookupGroup returns a release group with what inc asks for.
func (q *request) lookupGroup(mbid string) any {
	q.onlyIncs("release-group", groupIncs...)
	id := q.find("release_group", mbid)
	if q.err != nil {
		return nil
	}
	list := q.groups([]int64{id})
	if q.err != nil {
		return nil
	}
	return list[0]
}

var groupIncs = []string{"artist-credits", "artists", "aliases", "annotation", "genres", "tags", "ratings"}

// groups renders release groups as requested by inc, in the given order.
func (q *request) groups(idList []int64) []obj {
	groups := q.load("release_group", idList)
	q.addGroupTypes(groups)
	if q.inc["artist-credits"] {
		var credits []int64
		for _, g := range groups {
			credits = append(credits, g.credit)
		}
		q.loadCredits(credits)
		q.loadCreditExtras(credits)
	}
	return q.renderAll("release_group", idList, groups)
}

// renderAll finishes requested entities other than releases: annotations,
// relations, aliases, tags and ratings.
func (q *request) renderAll(typ string, idList []int64, entities map[int64]*entity) []obj {
	q.loadExtras(typ, idList)
	notes := q.annotations(typ, idList)
	q.loadRelations(map[string][]int64{typ: idList})
	if q.err != nil {
		return nil
	}
	out := make([]obj, 0, len(idList))
	for _, id := range idList {
		o := q.render(entities[id], view{top: true})
		if q.inc["annotation"] {
			o["annotation"] = notes[id]
		}
		out = append(out, o)
	}
	return out
}

func (q *request) renderTop(typ string, idList []int64, entities map[int64]*entity) any {
	if list := q.renderAll(typ, idList, entities); len(list) > 0 {
		return list[0]
	}
	return nil
}

// annotations returns the newest annotation of each entity, if asked for.
func (q *request) annotations(typ string, idList []int64) map[int64]any {
	notes := map[int64]any{}
	if !q.inc["annotation"] {
		return notes
	}
	q.eachID(`SELECT ids.id, (SELECT a.text FROM `+typ+`_annotation ea CROSS JOIN annotation a ON a.id = ea.annotation
		WHERE ea.`+typ+` = ids.id ORDER BY a.created DESC, a.id DESC LIMIT 1) FROM ids`, idList, func(scan scanner) {
		var id int64
		var text sql.NullString
		scan(&id, &text)
		notes[id] = str(text)
	})
	return notes
}
