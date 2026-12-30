package ws

import (
	"cmp"
	"database/sql"
	"maps"
	"slices"
)

var quality = map[int64]string{-1: "normal", 0: "low", 1: "normal", 2: "high"}

type releaseEvent struct {
	date    date
	country sql.NullInt64
}

// loadReleases fills in the fields every release has, wherever it appears.
func (q *request) loadReleases(run func(string, []any, func(*entity)), out map[int64]*entity) {
	var name string
	var credit, qual int64
	var barcode sql.NullString
	var language, script sql.NullInt64
	run("e.name, e.artist_credit, e.barcode, e.quality, e.language, e.script",
		[]any{&name, &credit, &barcode, &qual, &language, &script}, func(e *entity) {
			e.sort, e.credit = name, credit
			e.fields["title"], e.fields["barcode"], e.fields["quality"] = name, str(barcode), quality[qual]
			e.fields["status"], e.fields["status-id"], e.fields["packaging"], e.fields["packaging-id"] = nil, nil, nil, nil
			e.fields["text-representation"] = obj{"language": q.mem.name("language", language).name, "script": q.mem.name("script", script).name}
			if q.inc["release-groups"] {
				e.fields["release-group"] = nil
			}
			if q.inc["media"] || q.inc["recordings"] {
				e.fields["media"] = []obj{}
			}
		})

	var idList, countries []int64
	for id := range out {
		idList = append(idList, id)
	}
	events := map[int64][]releaseEvent{}
	q.eachID(`SELECT c.release, c.country, c.date_year, c.date_month, c.date_day FROM ids CROSS JOIN release_country c ON c.release = ids.id
		UNION ALL
		SELECT c.release, NULL, c.date_year, c.date_month, c.date_day FROM ids CROSS JOIN release_unknown_country c ON c.release = ids.id`,
		idList, func(scan scanner) {
			var id int64
			var e releaseEvent
			scan(&id, &e.country, &e.date.y, &e.date.m, &e.date.d)
			events[id] = append(events[id], e)
			countries = append(countries, e.country.Int64)
		})
	areas := q.load("area", unique(countries))
	for id, list := range events {
		slices.SortFunc(list, func(a, b releaseEvent) int {
			if c := a.date.compare(b.date); c != 0 {
				return c
			}
			switch { // events without a country come last
			case !a.country.Valid || !b.country.Valid:
				return cmp.Compare(btoi(!a.country.Valid), btoi(!b.country.Valid))
			}
			return compareNames(areas[a.country.Int64].sort, areas[b.country.Int64].sort)
		})
		var all []obj
		for i, ev := range list {
			var area, code any
			if a := areas[ev.country.Int64]; a != nil {
				area = areaWithoutType(a)
				if codes, _ := a.fields["iso-3166-1-codes"].([]string); len(codes) > 0 {
					code = codes[0]
				}
			}
			d := ev.date.String()
			if i == 0 {
				out[id].fields["date"], out[id].fields["country"] = d, code
			}
			all = append(all, obj{"date": d, "area": area})
		}
		out[id].fields["release-events"] = all
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// areaWithoutType matches the official output, where the areas of release
// events carry a null type.
func areaWithoutType(a *entity) obj {
	o := maps.Clone(a.fields)
	o["type"], o["type-id"] = nil, nil
	return o
}

// addReleaseTypes adds status, packaging and cover art to requested releases.
func (q *request) addReleaseTypes(releases map[int64]*entity) {
	list := keysOf(releases)
	q.eachID("SELECT r.id, r.status, r.packaging FROM ids CROSS JOIN release r ON r.id = ids.id", list, func(scan scanner) {
		var id int64
		var status, packaging sql.NullInt64
		scan(&id, &status, &packaging)
		s, p := q.mem.name("release_status", status), q.mem.name("release_packaging", packaging)
		f := releases[id].fields
		f["status"], f["status-id"], f["packaging"], f["packaging-id"] = s.name, s.gid, p.name, p.gid
	})
	q.eachID(`SELECT m.id, m.amazon_asin, m.cover_art_presence,
			(SELECT count(*) FROM cover_art c WHERE c.release = m.id),
			EXISTS (SELECT 1 FROM cover_art c JOIN cover_art_type t ON t.id = c.id WHERE c.release = m.id AND t.type_id = 1),
			EXISTS (SELECT 1 FROM cover_art c JOIN cover_art_type t ON t.id = c.id WHERE c.release = m.id AND t.type_id = 2)
		FROM ids CROSS JOIN release_meta m ON m.id = ids.id`, list, func(scan scanner) {
		var id, count int64
		var asin, presence sql.NullString
		var front, back bool
		scan(&id, &asin, &presence, &count, &front, &back)
		present := presence.String == "present"
		if !present {
			count, front, back = 0, false, false
		}
		f := releases[id].fields
		f["asin"] = str(asin)
		f["cover-art-archive"] = obj{"artwork": present, "darkened": presence.String == "darkened", "count": count, "front": front, "back": back}
	})
}

// addGroupTypes adds types and first release dates to requested release groups.
func (q *request) addGroupTypes(groups map[int64]*entity) {
	list := keysOf(groups)
	q.eachID(`SELECT g.id, g.type, m.first_release_date_year, m.first_release_date_month, m.first_release_date_day
		FROM ids CROSS JOIN release_group g ON g.id = ids.id LEFT JOIN release_group_meta m ON m.id = g.id`, list, func(scan scanner) {
		var id int64
		var typ sql.NullInt64
		var d date
		scan(&id, &typ, &d.y, &d.m, &d.d)
		t := q.mem.name("release_group_primary_type", typ)
		f := groups[id].fields
		f["primary-type"], f["primary-type-id"], f["first-release-date"] = t.name, t.gid, d.String()
	})
	q.eachID(`SELECT j.release_group, t.name, t.gid FROM ids CROSS JOIN release_group_secondary_type_join j ON j.release_group = ids.id
		CROSS JOIN release_group_secondary_type t ON t.id = j.secondary_type ORDER BY t.name`, list, func(scan scanner) {
		var id int64
		var name string
		var gid []byte
		scan(&id, &name, &gid)
		f := groups[id].fields
		f["secondary-types"] = append(f["secondary-types"].([]any), name)
		f["secondary-type-ids"] = append(f["secondary-type-ids"].([]any), uuid(gid))
	})
}

// addFirstReleaseDates works out when recordings first came out, from all
// releases they appear on.
func (q *request) addFirstReleaseDates(recordings map[int64]*entity) {
	first := map[int64]date{}
	// One SELECT per table: SQLite would read a UNION of both in full first.
	const from = ` FROM ids CROSS JOIN track t ON t.recording = ids.id
		CROSS JOIN medium m ON m.id = t.medium
		CROSS JOIN release r ON r.id = m.release AND r.status IS NOT 6 ` // 6 is "Cancelled"
	q.eachID(`SELECT DISTINCT t.recording, d.date_year, d.date_month, d.date_day`+from+`CROSS JOIN release_country d ON d.release = r.id
			WHERE d.date_year IS NOT NULL OR d.date_month IS NOT NULL OR d.date_day IS NOT NULL
		UNION
		SELECT t.recording, d.date_year, d.date_month, d.date_day`+from+`CROSS JOIN release_unknown_country d ON d.release = r.id`, keysOf(recordings), func(scan scanner) {
		var id int64
		var d date
		scan(&id, &d.y, &d.m, &d.d)
		if old, ok := first[id]; !ok || d.compare(old) < 0 {
			first[id] = d
		}
	})
	for id, d := range first {
		recordings[id].fields["first-release-date"] = d.String()
	}
}

type medium struct {
	id     int64
	fields obj
	tracks []track
}

type track struct {
	gid, number, name any
	position          int64
	recording, credit int64
	length            any
	data              bool
}

func (q *request) loadMedia(releases []int64) map[int64][]*medium {
	out := map[int64][]*medium{}
	byID := map[int64]*medium{}
	q.eachID(`SELECT m.id, m.release, m.gid, m.position, m.format, m.name, m.track_count,
			(SELECT count(*) FROM track t WHERE t.medium = m.id AND t.position > 0 AND NOT t.is_data_track)
		FROM ids CROSS JOIN medium m ON m.release = ids.id ORDER BY m.release, m.position`, releases, func(scan scanner) {
		m := &medium{}
		var release, position, count, cdCount int64
		var gid []byte
		var format sql.NullInt64
		var name string
		scan(&m.id, &release, &gid, &position, &format, &name, &count, &cdCount)
		f := q.mem.name("medium_format", format)
		m.fields = obj{"id": uuid(gid), "title": name, "position": position, "format": f.name, "format-id": f.gid, "track-count": cdCount}
		if q.inc["discids"] {
			m.fields["discs"] = []obj{}
		}
		out[release] = append(out[release], m)
		byID[m.id] = m
	})
	list := keysOf(byID)
	if q.inc["discids"] {
		q.eachID(`SELECT DISTINCT mc.medium, c.discid, c.track_count, c.leadout_offset, c.track_offset
			FROM ids CROSS JOIN medium_cdtoc mc ON mc.medium = ids.id CROSS JOIN cdtoc c ON c.id = mc.cdtoc ORDER BY c.discid`, list, func(scan scanner) {
			var id, count, leadout int64
			var discid, toc string
			scan(&id, &discid, &count, &leadout, &toc)
			f := byID[id].fields
			f["discs"] = append(f["discs"].([]obj), renderDisc(discid, count, leadout, toc))
		})
	}
	if q.inc["recordings"] {
		q.eachID(`SELECT t.medium, t.gid, t.number, t.name, t.position, t.recording, t.artist_credit, t.length, t.is_data_track
			FROM ids CROSS JOIN track t ON t.medium = ids.id ORDER BY t.medium, t.position`, list, func(scan scanner) {
			var id int64
			var gid []byte
			var number, name string
			var length sql.NullInt64
			var t track
			scan(&id, &gid, &number, &name, &t.position, &t.recording, &t.credit, &length, &t.data)
			t.gid, t.number, t.name, t.length = uuid(gid), number, name, num(length)
			byID[id].tracks = append(byID[id].tracks, t)
		})
	}
	return out
}

func (q *request) renderMedium(m *medium, recordings map[int64]*entity, v view) obj {
	o := m.fields
	render := func(t track) obj {
		tv := v
		tv.trackCredit = t.credit
		to := obj{"id": t.gid, "number": t.number, "title": t.name, "position": t.position, "length": t.length,
			"recording": q.render(recordings[t.recording], tv)}
		if q.inc["artist-credits"] {
			to["artist-credit"] = q.renderCredit(t.credit, v)
		}
		return to
	}
	var tracks, data []obj
	for _, t := range m.tracks {
		switch {
		case t.position == 0:
			o["pregap"] = render(t)
		case t.data:
			data = append(data, render(t))
		default:
			tracks = append(tracks, render(t))
		}
	}
	if tracks != nil {
		o["tracks"] = tracks
		o["track-offset"] = max(m.tracks[0].position-1, 0)
	}
	if data != nil {
		o["data-tracks"] = data
	}
	return o
}

func (q *request) lookupRelease(mbid string) any {
	id := q.find("release", mbid)
	if q.err != nil {
		return nil
	}
	list := q.releases([]int64{id})
	if q.err != nil {
		return nil
	}
	return list[0]
}

// releases renders releases as requested by inc, in the given order.
func (q *request) releases(idList []int64) []obj {
	releases := q.load("release", idList)
	q.addReleaseTypes(releases)
	q.loadExtras("release", idList)
	sources := map[string][]int64{"release": idList}
	var credits []int64
	for _, r := range releases {
		credits = append(credits, r.credit)
	}

	notes := q.annotations("release", idList)

	type labelInfo struct {
		label   sql.NullInt64
		catalog sql.NullString
	}
	labelInfos := map[int64][]labelInfo{}
	var labels map[int64]*entity
	if q.inc["labels"] {
		var labelIDs []int64
		q.eachID("SELECT rl.release, rl.label, rl.catalog_number FROM ids CROSS JOIN release_label rl ON rl.release = ids.id", idList, func(scan scanner) {
			var id int64
			var l labelInfo
			scan(&id, &l.label, &l.catalog)
			labelInfos[id] = append(labelInfos[id], l)
			labelIDs = append(labelIDs, l.label.Int64)
		})
		labels = q.load("label", unique(labelIDs))
		q.loadExtras("label", labelIDs)
	}

	groupOf := map[int64]int64{}
	var groups map[int64]*entity
	if q.inc["release-groups"] {
		q.eachID("SELECT r.id, r.release_group FROM ids CROSS JOIN release r ON r.id = ids.id", idList, func(scan scanner) {
			var id, group int64
			scan(&id, &group)
			groupOf[id] = group
		})
		var groupIDs []int64
		for _, g := range groupOf {
			groupIDs = append(groupIDs, g)
		}
		groupIDs = unique(groupIDs)
		groups = q.load("release_group", groupIDs)
		q.addGroupTypes(groups)
		q.loadExtras("release_group", groupIDs)
		for _, g := range groups {
			credits = append(credits, g.credit)
		}
		if q.inc["release-group-level-rels"] {
			sources["release_group"] = groupIDs
		}
	}

	var media map[int64][]*medium
	var recordings map[int64]*entity
	if q.inc["media"] || q.inc["recordings"] {
		media = q.loadMedia(idList)
		var recordingIDs []int64
		for _, list := range media {
			for _, m := range list {
				for _, t := range m.tracks {
					recordingIDs = append(recordingIDs, t.recording)
					credits = append(credits, t.credit)
				}
			}
		}
		recordingIDs = unique(recordingIDs)
		recordings = q.load("recording", recordingIDs)
		q.addFirstReleaseDates(recordings)
		q.loadExtras("recording", recordingIDs)
		for _, r := range recordings {
			credits = append(credits, r.credit)
		}
		if q.inc["recording-level-rels"] {
			sources["recording"] = recordingIDs
		}
	}

	if q.inc["artist-credits"] {
		q.loadCredits(credits)
		q.loadCreditExtras(credits)
	}
	q.loadRelations(sources)
	if q.err != nil {
		return nil
	}

	out := make([]obj, 0, len(idList))
	for _, id := range idList {
		r := releases[id]
		o := q.render(r, view{top: true})
		if q.inc["annotation"] {
			o["annotation"] = notes[id]
		}
		if q.inc["collections"] || q.inc["user-collections"] {
			o["collections"] = []obj{} // collections are not part of the dumps
		}
		if q.inc["labels"] {
			infos := labelInfos[id]
			name := func(l labelInfo) string {
				if e := labels[l.label.Int64]; e != nil {
					return e.sort
				}
				return ""
			}
			slices.SortStableFunc(infos, func(a, b labelInfo) int {
				return cmp.Or(cmp.Compare(btoi(!a.catalog.Valid), btoi(!b.catalog.Valid)),
					compareNames(a.catalog.String, b.catalog.String), compareNames(name(a), name(b)))
			})
			list := []obj{}
			for _, l := range infos {
				var label any
				if e := labels[l.label.Int64]; e != nil {
					label = q.render(e, view{})
				}
				list = append(list, obj{"catalog-number": str(l.catalog), "label": label})
			}
			o["label-info"] = list
		}
		inner := view{ratings: true, releaseCredit: r.credit}
		if q.inc["release-groups"] {
			o["release-group"] = q.render(groups[groupOf[id]], inner)
		}
		if media != nil {
			list := []obj{}
			for _, m := range media[id] {
				list = append(list, q.renderMedium(m, recordings, inner))
			}
			o["media"] = list
		}
		out = append(out, o)
	}
	return out
}
