// Package schema describes the MusicBrainz tables kept in the SQLite file.
package schema

import (
	_ "embed"
	"fmt"
	"slices"
	"strings"
)

// Sequence is the MusicBrainz schema version tables.txt was written for.
const Sequence = 31

//go:embed tables.txt
var tablesTxt string

// Kinds of columns as they appear in the dump.
const (
	Int    = 'i'
	Text   = 't'
	UUID   = 'u' // stored as a 16-byte blob
	Bool   = 'b' // stored as 0 or 1
	Array  = 'a' // integer array, stored as "1,2,3"
	Time   = 's' // stored as text the way PostgreSQL writes it, which sorts
	Ignore = '-' // present in the dump, not stored
)

type Column struct {
	Name     string
	Kind     byte
	PK       bool
	Required bool // rows without a value are not stored
}

type Table struct {
	Name    string
	Columns []Column // every column in the dump, in dump order
}

// Tables returns all imported tables in file order.
func Tables() []Table {
	var out []Table
	for line := range strings.Lines(tablesTxt) {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] == "#" {
			continue
		}
		t := Table{Name: f[0]}
		for _, spec := range f[1:] {
			spec, pk := strings.CutSuffix(spec, "!")
			spec, required := strings.CutSuffix(spec, "?")
			name, kind, _ := strings.Cut(spec, ":")
			t.Columns = append(t.Columns, Column{name, kind[0], pk, required})
		}
		out = append(out, t)
	}
	return out
}

// Stored returns the columns that end up in SQLite.
func (t Table) Stored() []Column {
	return slices.DeleteFunc(slices.Clone(t.Columns), func(c Column) bool { return c.Kind == Ignore })
}

func (t Table) has(col string) bool {
	return slices.ContainsFunc(t.Columns, func(c Column) bool { return c.Name == col && c.Kind != Ignore })
}

// Create returns the CREATE TABLE statement.
func (t Table) Create() string {
	var cols, pk []string
	intPK := false
	for _, c := range t.Stored() {
		typ := "INTEGER"
		switch c.Kind {
		case Text, Array, Time:
			typ = "TEXT"
		case UUID:
			typ = "BLOB"
		}
		cols = append(cols, fmt.Sprintf("%q %s", c.Name, typ))
		if c.PK {
			pk = append(pk, fmt.Sprintf("%q", c.Name))
			intPK = c.Kind == Int
		}
	}
	if len(pk) == 1 && intPK { // becomes the rowid, needs no second index
		return fmt.Sprintf("CREATE TABLE %q (%s, PRIMARY KEY (%s))", t.Name, strings.Join(cols, ", "), pk[0])
	}
	return fmt.Sprintf("CREATE TABLE %q (%s, PRIMARY KEY (%s)) WITHOUT ROWID",
		t.Name, strings.Join(cols, ", "), strings.Join(pk, ", "))
}

// Entities whose MBIDs can be looked up. Tracks and media have MBIDs too, but
// nothing looks them up, and the track index alone would be over a gigabyte.
var entities = []string{"area", "artist", "event", "genre", "instrument", "label", "place",
	"recording", "release", "release_group", "series", "url", "work"}

var extraIndexes = map[string][]string{
	"artist_credit_name": {"artist"},
	"release":            {"artist_credit", "release_group"},
	"release_group":      {"artist_credit"},
	"recording":          {"artist_credit"},
	"medium":             {"release"},
	"track":              {"medium", "recording"},
	"release_label":      {"release", "label"},
	"release_country":    {"country"},
	"isrc":               {"recording", "isrc"},
	"iswc":               {"work", "iswc"},
	"medium_cdtoc":       {"medium", "cdtoc"},
	"cdtoc":              {"discid"},
	"url":                {"url"},
	"work_attribute":     {"work"},
	"cover_art":          {"release"},
	"iso_3166_1":         {"area"},
	"iso_3166_2":         {"area"},
	"iso_3166_3":         {"area"},
	"tag":                {"name"},
	"genre":              {"name"},
}

// Indexes returns the CREATE INDEX statements, built after loading.
func (t Table) Indexes() []string {
	var out []string
	add := func(unique, col string) {
		out = append(out, fmt.Sprintf("CREATE %sINDEX \"%s_%s\" ON %q (%q)", unique, t.Name, col, t.Name, col))
	}
	if slices.Contains(entities, t.Name) {
		add("UNIQUE ", "gid")
	}
	if owner, ok := strings.CutSuffix(t.Name, "_alias"); ok && t.has(owner) {
		add("", owner)
	}
	if strings.HasPrefix(t.Name, "l_") {
		add("", "entity0")
		add("", "entity1")
	}
	for _, col := range extraIndexes[t.Name] {
		add("", col)
	}
	return out
}

// TOCBuckets is how many sums a medium's track lengths are condensed into.
const TOCBuckets = 6

// Derived returns statements for tables computed from others, run after the
// indexes exist.
//
// medium_toc finds media by the lengths of their tracks. The tracks are spread
// evenly over d1 to d6, each the sum of its tracks in milliseconds, following
// the official server. Only media with all track lengths are listed. disc says
// whether the format can have disc IDs, which digital releases cannot.
func Derived() []string {
	var cols []string
	for i := 1; i <= TOCBuckets; i++ {
		cols = append(cols, fmt.Sprintf("d%d INTEGER NOT NULL", i))
	}
	return []string{
		"CREATE TABLE medium_toc (tracks INTEGER NOT NULL, " + strings.Join(cols, ", ") +
			", medium INTEGER NOT NULL, disc INTEGER NOT NULL, PRIMARY KEY (tracks, d1, medium)) WITHOUT ROWID",
		"CREATE INDEX medium_toc_medium ON medium_toc (medium)",
		discRows(""),
	}
}

// discRows fills medium_toc from the tracks t that where, if any, selects.
func discRows(where string) string {
	var sums []string
	for i := range TOCBuckets {
		sums = append(sums, fmt.Sprintf("sum(iif(bucket = %d, length, 0))", i))
	}
	return fmt.Sprintf(`INSERT INTO medium_toc SELECT n, %s, medium, disc FROM (
			SELECT medium, disc, length, n, iif(n < %[2]d, i, i * %[2]d / n) AS bucket FROM (
				SELECT t.medium, ifnull(f.has_discids, 1) AS disc, t.length, count(*) OVER (PARTITION BY t.medium) AS n,
					row_number() OVER (PARTITION BY t.medium ORDER BY t.position) - 1 AS i
				FROM track t JOIN medium m ON m.id = t.medium LEFT JOIN medium_format f ON f.id = m.format
				WHERE t.position > 0 AND NOT t.is_data_track%[3]s))
			GROUP BY medium HAVING count(length) = n AND n <= 99 AND sum(length) < 4800000
			ORDER BY 1, 2, medium`, strings.Join(sums, ", "), TOCBuckets, where)
}

// Each name in the search tables stands between these words, so that a search
// can ask for a whole name and never matches across two of them.
const (
	NameStart = "xqnamestartqx"
	NameEnd   = "xqnameendqx"
)

// Search returns statements for the full-text tables, whose rowids are those
// of the artists and releases.
//
// artist_search has the artist's name, and as other the sort name, aliases and
// names the artist was credited as. release_search has the title, and as
// artist the credit as printed and the names of the artists in it.
func Search() []string {
	create := func(table, columns string) string {
		return "CREATE VIRTUAL TABLE " + table + " USING fts5(" + columns + `, content='', contentless_delete=1, tokenize="unicode61 remove_diacritics 2")`
	}
	return []string{
		create("artist_search", "name, other"),
		artistRows(""),
		"INSERT INTO artist_search (artist_search) VALUES ('optimize')",
		create("release_search", "title, artist"),
		releaseRows(""),
		"INSERT INTO release_search (release_search) VALUES ('optimize')",
	}
}

func searchName(expr string) string {
	return "'" + NameStart + " ' || " + expr + " || ' " + NameEnd + "'"
}

func artistRows(where string) string {
	return "INSERT INTO artist_search (rowid, name, other) SELECT a.id, " + searchName("a.name") + `, (
		SELECT group_concat(` + searchName("n") + `, ' ') FROM (
			SELECT a.sort_name AS n
			UNION SELECT l.name FROM artist_alias l WHERE l.artist = a.id
			UNION SELECT l.sort_name FROM artist_alias l WHERE l.artist = a.id
			UNION SELECT c.name FROM artist_credit_name c WHERE c.artist = a.id)
		WHERE n <> a.name) FROM artist a` + where
}

func releaseRows(where string) string {
	return "INSERT INTO release_search (rowid, title, artist) SELECT r.id, " + searchName("r.name") + ", " + searchName("c.name") + ` || ifnull((
		SELECT ' ' || group_concat(` + searchName("n") + `, ' ') FROM (
			SELECT DISTINCT a.name AS n FROM artist_credit_name acn CROSS JOIN artist a ON a.id = acn.artist WHERE acn.artist_credit = c.id)
		WHERE n <> c.name), '')
		FROM release r CROSS JOIN artist_credit c ON c.id = r.artist_credit` + where
}

// Changed are the temporary tables, each with a column id, that name what
// Refresh brings up to date.
var Changed = []string{"changed_medium", "changed_artist", "changed_release"}

// Refresh returns the statements that recompute the rows of the derived and
// search tables for the media, artists and releases in the Changed tables.
func Refresh() []string {
	return []string{
		"DELETE FROM medium_toc WHERE medium IN (SELECT id FROM changed_medium)",
		discRows(" AND t.medium IN (SELECT id FROM changed_medium)"),
		"DELETE FROM artist_search WHERE rowid IN (SELECT id FROM changed_artist)",
		artistRows(" WHERE a.id IN (SELECT id FROM changed_artist)"),
		"DELETE FROM release_search WHERE rowid IN (SELECT id FROM changed_release)",
		releaseRows(" WHERE r.id IN (SELECT id FROM changed_release)"),
	}
}
