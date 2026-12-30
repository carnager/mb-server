package ws

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"mb-server/internal/schema"
)

// lookupDisc returns the releases that contain a CD, by its disc ID. If the ID
// is unknown and the table of contents is given, it returns releases whose
// tracks are about as long instead.
func (q *request) lookupDisc(discid, toc string, allFormats bool, limit int) any {
	q.inc["media"], q.inc["discids"] = true, true
	var disc obj
	q.each("SELECT track_count, leadout_offset, track_offset FROM cdtoc WHERE discid = ? LIMIT 1", []any{discid}, func(scan scanner) {
		var count, leadout int64
		var toc string
		scan(&count, &leadout, &toc)
		disc = renderDisc(discid, count, leadout, toc)
	})
	if q.err == nil && disc == nil && toc != "" {
		return q.lookupTOC(toc, allFormats, limit)
	}
	if q.err == nil && disc == nil {
		q.err = httpError{http.StatusNotFound, "Not Found"}
	}
	var list []int64
	q.each(`SELECT DISTINCT m.release FROM cdtoc c
		CROSS JOIN medium_cdtoc mc ON mc.cdtoc = c.id
		CROSS JOIN medium m ON m.id = mc.medium
		WHERE c.discid = ? ORDER BY m.release`, []any{discid}, func(scan scanner) {
		var id int64
		scan(&id)
		list = append(list, id)
	})
	releases := q.releases(list)
	if q.err != nil {
		return nil
	}
	disc["releases"] = releases
	return disc
}

// renderDisc describes a disc; toc lists its track offsets, comma-separated.
func renderDisc(discid string, count, leadout int64, toc string) obj {
	offsets := []int64{}
	for s := range strings.SplitSeq(toc, ",") {
		n, _ := strconv.ParseInt(s, 10, 64)
		offsets = append(offsets, n)
	}
	return obj{"id": discid, "offset-count": count, "sectors": leadout, "offsets": offsets}
}

const (
	tocTolerance = 10000 // milliseconds each track may be off
	tocLimit     = 25    // releases returned unless asked otherwise
	tocMaxLimit  = 100
)

// parseTOC reads "first last leadout offset1 offset2 ..." in CD sectors and
// returns the track lengths in milliseconds, or nil if it is malformed.
func parseTOC(toc string) []int64 {
	var n []int64
	for _, f := range strings.Fields(toc) {
		v, err := strconv.ParseInt(f, 10, 32)
		if err != nil || v < 0 {
			return nil
		}
		n = append(n, v)
	}
	if len(n) < 4 || n[0] != 1 || n[1] > 99 || int(n[1]) != len(n)-3 {
		return nil
	}
	offsets := append(n[3:len(n):len(n)], n[2])
	lengths := make([]int64, n[1])
	for i := range lengths {
		if offsets[i+1] <= offsets[i] {
			return nil
		}
		lengths[i] = (offsets[i+1] - offsets[i]) * 1000 / 75
	}
	return lengths
}

// lookupTOC lists releases with a medium whose track lengths resemble the
// disc's, closest first. With allFormats this includes digital releases, which
// often have the same tracks as the CD. See schema.Derived for the table.
func (q *request) lookupTOC(toc string, allFormats bool, limit int) any {
	lengths := parseTOC(toc)
	if lengths == nil {
		q.err = httpError{http.StatusBadRequest, "Invalid TOC"}
		return nil
	}
	var sum, count [schema.TOCBuckets]int64
	for i, l := range lengths {
		b := i
		if len(lengths) >= len(sum) {
			b = i * len(sum) / len(lengths)
		}
		sum[b] += l
		count[b]++
	}
	where, distance := "", ""
	args := []any{len(lengths)}
	for i := range sum {
		where += fmt.Sprintf(" AND t.d%d BETWEEN ? AND ?", i+1)
		args = append(args, sum[i]-tocTolerance*count[i], sum[i]+tocTolerance*count[i])
		distance += fmt.Sprintf(" + (t.d%[1]d - %[2]d) * (t.d%[1]d - %[2]d)", i+1, sum[i])
	}
	if !allFormats {
		where += " AND t.disc"
	}
	list := []int64{}
	q.each(`SELECT m.release FROM medium_toc t CROSS JOIN medium m ON m.id = t.medium WHERE t.tracks = ?`+where+
		` GROUP BY m.release ORDER BY min(0`+distance+`), m.release LIMIT `+strconv.Itoa(limit), args, func(scan scanner) {
		var id int64
		scan(&id)
		list = append(list, id)
	})
	releases := q.releases(list)
	return obj{"releases": releases, "release-count": len(releases), "release-offset": 0}
}
