package ws

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"mb-server/internal/importer"
	"mb-server/internal/schema"
)

func gid(n string) string { return "00000000-0000-4000-8000-" + strings.Repeat("0", 12-len(n)) + n }

// row maps column names to values; everything else is null, or empty for
// columns that cannot be null.
type row map[string]string

var fixture = map[string][]row{
	"area":                              {{"id": "1", "gid": gid("a1"), "name": "Iceland", "type": "1"}, {"id": "2", "gid": gid("a2"), "name": "Reykjavík", "type": "3"}},
	"area_type":                         {{"id": "1", "name": "Country", "gid": gid("b1")}, {"id": "3", "name": "City", "gid": gid("b3")}},
	"iso_3166_1":                        {{"area": "1", "code": "IS"}},
	"artist":                            {{"id": "1", "gid": gid("1"), "name": "Björk", "sort_name": "Björk", "type": "1", "area": "2", "gender": "2", "begin_date_year": "1965"}, {"id": "2", "gid": gid("2"), "name": "Guest", "sort_name": "Guest"}, {"id": "3", "gid": gid("3"), "name": "Producer", "sort_name": "Producer", "type": "1"}},
	"artist_type":                       {{"id": "1", "name": "Person", "gid": gid("c1")}},
	"artist_credit":                     {{"id": "1", "name": "Björk", "gid": gid("d1")}, {"id": "2", "name": "Björk feat. Guest", "gid": gid("d2")}},
	"artist_credit_name":                {{"artist_credit": "1", "position": "0", "artist": "1", "name": "Björk"}, {"artist_credit": "2", "position": "0", "artist": "1", "name": "Björk", "join_phrase": " feat. "}, {"artist_credit": "2", "position": "1", "artist": "2", "name": "G."}},
	"artist_alias":                      {{"id": "1", "artist": "1", "name": "Bjork", "sort_name": "Bjork", "locale": `\N`}},
	"artist_meta":                       {{"id": "1", "rating": "87", "rating_count": "5"}, {"id": "2", "rating": `\N`}},
	"release_group":                     {{"id": "1", "gid": gid("10"), "name": "Album", "artist_credit": "1", "type": "1"}, {"id": "2", "gid": gid("11"), "name": "Early", "artist_credit": "2", "type": "1"}, {"id": "3", "gid": gid("12"), "name": "Late", "artist_credit": "1", "type": "1"}, {"id": "4", "gid": gid("13"), "name": "Bootleg", "artist_credit": "1", "type": "1"}},
	"release_group_primary_type":        {{"id": "1", "name": "Album", "gid": gid("e1")}},
	"release_group_meta":                {{"id": "1", "first_release_date_year": "2001", "first_release_date_month": "8"}, {"id": "2", "first_release_date_year": "1999"}, {"id": "3"}, {"id": "4", "first_release_date_year": "1990"}},
	"release":                           {{"id": "1", "gid": gid("20"), "name": "Album", "artist_credit": "1", "release_group": "1", "status": "1", "language": "1", "barcode": "123", "quality": "-1"}, {"id": "2", "gid": gid("21"), "name": "Single", "artist_credit": "2", "release_group": "1", "quality": "-1", "barcode": `\N`}, {"id": "3", "gid": gid("22"), "name": "Bootleg", "artist_credit": "1", "release_group": "4", "status": "3", "quality": "-1", "barcode": `\N`}},
	"release_status":                    {{"id": "1", "name": "Official", "gid": gid("f1")}, {"id": "3", "name": "Bootleg", "gid": gid("f3")}},
	"release_gid_redirect":              {{"gid": gid("99"), "new_id": "1"}},
	"release_country":                   {{"release": "1", "country": "1", "date_year": "2001", "date_month": "8", "date_day": "27"}, {"release": "2", "country": "1", "date_year": "2000"}},
	"release_label":                     {{"id": "1", "release": "1", "label": "1", "catalog_number": "CAT 1"}, {"id": "2", "release": "1", "label": `\N`, "catalog_number": `\N`}},
	"label":                             {{"id": "1", "gid": gid("30"), "name": "Label"}},
	"language":                          {{"id": "1", "name": "English", "iso_code_3": "eng"}},
	"medium":                            {{"id": "1", "release": "1", "position": "1", "format": "1", "gid": gid("40"), "track_count": "3"}, {"id": "2", "release": "2", "position": "1", "format": "2", "gid": gid("41"), "track_count": "1"}},
	"medium_format":                     {{"id": "1", "name": "CD", "gid": gid("41"), "has_discids": "t"}, {"id": "2", "name": "Digital Media", "gid": gid("42")}},
	"medium_cdtoc":                      {{"id": "1", "medium": "1", "cdtoc": "1"}},
	"cdtoc":                             {{"id": "1", "discid": "disc", "track_count": "2", "leadout_offset": "900", "track_offset": "{150,400}"}},
	"recording":                         {{"id": "1", "gid": gid("50"), "name": "Song", "artist_credit": "2", "length": "1000"}, {"id": "2", "gid": gid("51"), "name": "Hidden", "artist_credit": "1", "length": `\N`}},
	"track":                             {{"id": "1", "gid": gid("60"), "recording": "2", "medium": "1", "position": "0", "number": "0", "name": "Hidden", "artist_credit": "1", "length": `\N`}, {"id": "2", "gid": gid("61"), "recording": "1", "medium": "1", "position": "1", "number": "A", "name": "Song", "artist_credit": "2", "length": "1000"}, {"id": "3", "gid": gid("62"), "recording": "2", "medium": "1", "position": "2", "number": "B", "name": "Data", "artist_credit": "1", "length": "5", "is_data_track": "t"}, {"id": "4", "gid": gid("63"), "recording": "1", "medium": "2", "position": "1", "number": "1", "name": "Song", "artist_credit": "2", "length": "1000"}},
	"isrc":                              {{"id": "1", "recording": "1", "isrc": "ISAAA0100001"}},
	"link_type":                         {{"id": "1", "gid": gid("70"), "name": "producer", "entity_type0": "artist", "entity_type1": "recording"}, {"id": "2", "gid": gid("71"), "name": "performance", "entity_type0": "recording", "entity_type1": "work", "entity1_cardinality": "1"}, {"id": "3", "gid": partOf, "name": "part of", "entity_type0": "area", "entity_type1": "area"}, {"id": "4", "gid": gid("73"), "name": "composer", "entity_type0": "artist", "entity_type1": "work"}, {"id": "5", "gid": gid("74"), "name": "remaster", "entity_type0": "recording", "entity_type1": "recording"}, {"id": "6", "gid": gid("75"), "name": "teacher", "entity_type0": "artist", "entity_type1": "artist"}, {"id": "7", "gid": gid("76"), "name": "discogs", "entity_type0": "artist", "entity_type1": "url"}},
	"link":                              {{"id": "1", "link_type": "1"}, {"id": "2", "link_type": "2"}, {"id": "3", "link_type": "3"}, {"id": "4", "link_type": "4"}, {"id": "5", "link_type": "5"}, {"id": "6", "link_type": "6"}, {"id": "7", "link_type": "7"}},
	"link_attribute":                    {{"link": "1", "attribute_type": "1"}},
	"link_attribute_type":               {{"id": "1", "root": "1", "gid": gid("80"), "name": "additional"}},
	"l_artist_recording":                {{"id": "1", "link": "1", "entity0": "3", "entity1": "1", "entity0_credit": "Prod."}},
	"l_artist_artist":                   {{"id": "1", "link": "6", "entity0": "1", "entity1": "2"}, {"id": "2", "link": "6", "entity0": "3", "entity1": "1"}},
	"l_artist_url":                      {{"id": "1", "link": "7", "entity0": "1", "entity1": "1"}},
	"url":                               {{"id": "1", "gid": gid("a0"), "url": "https://www.discogs.com/artist/1"}},
	"artist_isni":                       {{"artist": "1", "isni": "0000"}},
	"gender":                            {{"id": "2", "name": "Female", "gid": gid("c2")}},
	"annotation":                        {{"id": "1", "text": "new", "created": "2020-01-02 00:00:00+00"}, {"id": "2", "text": "old", "created": "2019-01-02 00:00:00+00"}},
	"artist_annotation":                 {{"artist": "1", "annotation": "1"}, {"artist": "1", "annotation": "2"}},
	"l_recording_recording":             {{"id": "1", "link": "5", "entity0": "1", "entity1": "2"}}, // both on release 1
	"l_recording_work":                  {{"id": "1", "link": "2", "entity0": "1", "entity1": "1"}},
	"l_artist_work":                     {{"id": "1", "link": "4", "entity0": "1", "entity1": "1"}},
	"l_area_area":                       {{"id": "1", "link": "3", "entity0": "1", "entity1": "2"}},
	"work":                              {{"id": "1", "gid": gid("90"), "name": "Song"}},
	"iswc":                              {{"id": "1", "work": "1", "iswc": "T-000"}},
	"work_language":                     {{"work": "1", "language": "1"}},
	"release_meta":                      {{"id": "1", "amazon_asin": "B00", "cover_art_presence": "present"}},
	"cover_art":                         {{"id": "7", "release": "1", "ordering": "1"}},
	"cover_art_type":                    {{"id": "7", "type_id": "1"}},
	"release_group_secondary_type":      {{"id": "1", "name": "Remix", "gid": gid("e2")}},
	"release_group_secondary_type_join": {{"release_group": "1", "secondary_type": "1"}},
}

func newServer(t *testing.T) *httptest.Server {
	t.Helper()
	_, srv := serveFile(t, importFixture(t))
	return srv
}

// importFixture returns the path of a database with the fixture in it.
func importFixture(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("bzip2"); err != nil {
		t.Skip("bzip2 not installed")
	}
	dir := t.TempDir()
	texts := map[string]string{}
	for _, tab := range schema.Tables() {
		var b strings.Builder
		for _, r := range fixture[tab.Name] {
			used := 0
			for i, c := range tab.Columns {
				if i > 0 {
					b.WriteByte('\t')
				}
				v, ok := r[c.Name]
				if ok {
					used++
				}
				if !ok {
					switch c.Kind {
					case schema.Text:
						v = ""
					case schema.Bool:
						v = "f"
					default:
						v = `\N`
						if strings.HasSuffix(c.Name, "_cardinality") || c.Name == "link_order" || c.Name == "child_order" {
							v = "0"
						}
					}
				}
				b.WriteString(v)
			}
			b.WriteByte('\n')
			if used != len(r) {
				t.Fatalf("%s: unknown column in %v", tab.Name, r)
			}
		}
		texts[tab.Name] = b.String()
	}
	for i, name := range importer.Archives {
		var buf bytes.Buffer
		w := tar.NewWriter(&buf)
		add := func(n, s string) {
			w.WriteHeader(&tar.Header{Name: n, Size: int64(len(s)), Mode: 0o644})
			w.Write([]byte(s))
		}
		add("SCHEMA_SEQUENCE", "31\n")
		add("REPLICATION_SEQUENCE", "7\n")
		if i == 0 {
			for n, s := range texts {
				if strings.HasPrefix(n, "cover_art") {
					n = "cover_art_archive." + n
				}
				add("mbdump/"+n, s)
			}
		}
		w.Close()
		cmd := exec.Command("bzip2", "-c")
		cmd.Stdin = &buf
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), out, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	db := filepath.Join(dir, "mb.db")
	if err := importer.Run(context.Background(), dir, db); err != nil {
		t.Fatal(err)
	}
	return db
}

func serveFile(t *testing.T, db string) (*Server, *httptest.Server) {
	t.Helper()
	s, err := Open(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	s.trace = func(query string, args []any) { checkPlan(t, s, query, args) }
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(func() { srv.Close(); s.Close() })
	return s, srv
}

var scans = regexp.MustCompile(`^SCAN (\w+)`)

// checkPlan fails the test when a query reads a whole table. That goes
// unnoticed with a few rows and takes seconds with millions.
func checkPlan(t *testing.T, s *Server, query string, args []any) {
	rows, err := s.db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Errorf("%v in %s", err, query)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var a, b, c int
		var detail string
		if err := rows.Scan(&a, &b, &c, &detail); err != nil {
			t.Error(err)
		}
		if m := scans.FindStringSubmatch(detail); m != nil && !slices.Contains([]string{"json_each", "ids", "up", "CONSTANT", "link_type", "link_attribute_type", "c", "s"}, m[1]) {
			t.Errorf("%s in %s", detail, query)
		}
	}
}

func get(t *testing.T, srv *httptest.Server, path string, want int) obj {
	t.Helper()
	res, err := srv.Client().Get(srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var o obj
	if err := json.NewDecoder(res.Body).Decode(&o); err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != want {
		t.Fatalf("%s: status %d, want %d: %v", path, res.StatusCode, want, o)
	}
	return o
}

// at follows a path such as "media.0.tracks.0.title".
func at(v any, path string) any {
	for p := range strings.SplitSeq(path, ".") {
		switch x := v.(type) {
		case map[string]any:
			var ok bool
			if v, ok = x[p]; !ok {
				return "<missing>"
			}
		case []any:
			i := int(p[0] - '0')
			if i >= len(x) {
				return "<missing>"
			}
			v = x[i]
		default:
			return "<missing>"
		}
	}
	if l, ok := v.([]any); ok && len(l) == 0 {
		return "<empty>"
	}
	return v
}

func check(t *testing.T, o obj, want map[string]any) {
	t.Helper()
	for path, w := range want {
		if got := at(o, path); !reflect.DeepEqual(got, w) {
			t.Errorf("%s = %#v, want %#v", path, got, w)
		}
	}
}

func TestDiscID(t *testing.T) {
	srv := newServer(t)
	check(t, get(t, srv, "/ws/2/discid/disc?cdstubs=no&inc=recordings+artist-credits&fmt=json", 200), map[string]any{
		"id": "disc", "offset-count": 2.0, "sectors": 900.0, "offsets.0": 150.0,
		"releases.0.title": "Album", "releases.1": "<missing>",
		"releases.0.media.0.discs.0.id": "disc", "releases.0.media.0.tracks.0.title": "Song"})
	get(t, srv, "/ws/2/discid/unknown?cdstubs=no", 404)

	// The CD and the digital release both have one track of 1000 ms.
	near := get(t, srv, "/ws/2/discid/unknown?toc=1+1+300+150&inc=recordings", 200) // 2 s
	check(t, near, map[string]any{"release-count": 1.0, "releases.0.title": "Album", "releases.0.media.0.tracks.0.length": 1000.0})
	near = get(t, srv, "/ws/2/discid/unknown?toc=1+1+300+150&media-format=all&limit=1", 200)
	check(t, near, map[string]any{"release-count": 1.0})
	near = get(t, srv, "/ws/2/discid/unknown?toc=1+1+300+150&media-format=all", 200)
	check(t, near, map[string]any{"release-count": 2.0, "releases.0.title": "Album", "releases.1.title": "Single", "releases.1.media.0.format": "Digital Media"})
	check(t, get(t, srv, "/ws/2/discid/?toc=1+1+1650+150", 200), map[string]any{"releases": "<empty>"})     // 20 s
	check(t, get(t, srv, "/ws/2/discid/-?toc=1+2+300+150+225", 200), map[string]any{"releases": "<empty>"}) // two tracks
	check(t, get(t, srv, "/ws/2/discid/disc?toc=1+1+300+150", 200), map[string]any{"id": "disc"})           // known ID wins
	for _, bad := range []string{"x", "1+1+300", "2+2+300+150", "1+2+300+200+150", "1+1+100+150", "1+3+300+150"} {
		get(t, srv, "/ws/2/discid/-?toc="+bad, 400)
	}
}

func titles(o obj, list string) string {
	var out []string
	for _, e := range o[list].([]any) {
		out = append(out, e.(map[string]any)["title"].(string))
	}
	return strings.Join(out, ",")
}

func TestArtist(t *testing.T) {
	srv := newServer(t)
	check(t, get(t, srv, "/ws/2/artist/"+gid("1")+"?inc=url-rels+artist-rels+aliases+annotation&fmt=json", 200), map[string]any{
		"name": "Björk", "gender": "Female", "country": "IS", "area.name": "Reykjavík", "area.type": nil, "begin-area": nil,
		"life-span.begin": "1965", "isnis.0": "0000", "ipis": "<empty>", "aliases.0.name": "Bjork", "annotation": "new",
		// sorted by the teacher: Björk before Producer
		"relations.0.artist.name": "Guest", "relations.0.direction": "forward",
		"relations.1.artist.name": "Producer", "relations.1.direction": "backward",
		"relations.2.url.resource": "https://www.discogs.com/artist/1"})
	get(t, srv, "/ws/2/artist/"+gid("77"), 404)
	get(t, srv, "/ws/2/artist/"+gid("1")+"?inc=works", 400) // not supported, and says so
}

func TestBrowse(t *testing.T) {
	srv := newServer(t)
	for path, want := range map[string]string{
		"release-group?artist=" + gid("1") + "&inc=artist-credits": "Early,Late,Album,Bootleg", // by date, remixes later, bootlegs last
		"release-group/?artist=" + gid("1") + "&limit=2&offset=1":  "Late,Album",
		"release-group?artist=" + gid("1") + "&offset=9":           "",
		"release-group?artist=" + gid("1") + "&type=remix":         "Album",
		"release-group?artist=" + gid("2"):                         "Early",
	} {
		if got := titles(get(t, srv, "/ws/2/"+path, 200), "release-groups"); got != want {
			t.Errorf("%s: got %s, want %s", path, got, want)
		}
	}
	for path, want := range map[string]string{
		"release?artist=" + gid("1") + "&inc=release-groups":       "Single,Album,Bootleg",
		"release/?artist=" + gid("1") + "&status=official|bootleg": "Album,Bootleg",
		"release?artist=" + gid("1") + "&type=remix&limit=1":       "Single",
		"release?release-group=" + gid("10") + "&inc=media":        "Single,Album",
	} {
		if got := titles(get(t, srv, "/ws/2/"+path, 200), "releases"); got != want {
			t.Errorf("%s: got %s, want %s", path, got, want)
		}
	}
	check(t, get(t, srv, "/ws/2/release-group?artist="+gid("1")+"&limit=1", 200), map[string]any{"release-group-count": 4.0, "release-group-offset": 0.0})
	check(t, get(t, srv, "/ws/2/release-group/"+gid("10")+"?inc=artist-credits", 200), map[string]any{"title": "Album", "artist-credit.0.name": "Björk"})
	get(t, srv, "/ws/2/release?artist="+gid("77"), 404)
	for _, bad := range []string{"release", "release?label=" + gid("30"), "release?artist=" + gid("1") + "&status=x", "release?artist=" + gid("1") + "&limit=x"} {
		get(t, srv, "/ws/2/"+bad, 400)
	}
}

func TestSearch(t *testing.T) {
	srv := newServer(t)
	for query, want := range map[string]string{
		`"bjork"`: "Björk", `artist:"Björk"`: "Björk", "G.": "Guest", // a credited name
		`"guest"`: "Guest", "producer guest": "Producer,Guest", `alias:"bjork"`: "Björk",
		`"nobody"`: "", `"guest producer"`: "", `"!!!"`: "",
	} {
		o := get(t, srv, "/ws/2/artist/?query="+url.QueryEscape(query)+"&limit=3&fmt=json", 200)
		var got []string
		for _, a := range o["artists"].([]any) {
			got = append(got, a.(map[string]any)["name"].(string))
		}
		slices.Sort(got)
		w := strings.Split(want, ",")
		slices.Sort(w)
		if strings.Join(got, ",") != strings.Join(w, ",") {
			t.Errorf("%s: got %v, want %s", query, got, want)
		}
	}
	check(t, get(t, srv, "/ws/2/artist?query=bjork", 200), map[string]any{"count": 1.0, "offset": 0.0, "artists.0.score": 100.0,
		"artists.0.sort-name": "Björk", "artists.0.country": "IS", "artists.0.aliases.0.name": "Bjork"})

	for query, want := range map[string]string{
		`artist:"Bjork" AND release:"Album"`:              "Album",
		`artist:"Bjork" AND release:"Album" AND tracks:3`: "Album",
		`artist:"Bjork" AND release:"Album" AND tracks:4`: "",
		`artist:"guest"`:                    "Single",
		`artist:"Björk feat. Guest"`:        "Single",
		`artist:"Björk"`:                    "Single,Album,Bootleg", // the oldest first, unknown dates last
		`release:"si\"ngle"`:                "",
		`artist:Bj\örk AND release:bootleg`: "Bootleg",
	} {
		if got := titles(get(t, srv, "/ws/2/release/?query="+url.QueryEscape(query)+"&fmt=json&limit=25", 200), "releases"); got != want {
			t.Errorf("%s: got %s, want %s", query, got, want)
		}
	}
	check(t, get(t, srv, "/ws/2/release?query=album", 200), map[string]any{"releases.0.score": 100.0, "releases.0.track-count": 1.0,
		"releases.0.artist-credit.0.name": "Björk", "releases.0.release-group.primary-type": "Album", "releases.0.label-info.0.label.name": "Label",
		"releases.0.media.0.format": "CD", "releases.0.media.0.tracks": "<missing>"})
	for _, bad := range []string{"", " ", `"open`, "a OR b", "(a b)", "arid:x", "a~"} {
		get(t, srv, "/ws/2/artist?query="+url.QueryEscape(bad), 400)
	}
	for query, want := range map[string]string{
		`releasegroup:"Album" AND artist:"Bjork"`:  "Album",
		`releasegroup:"Single" AND artist:"guest"`: "Album", // called that is only an edition
		`releasegroup:"Album" AND artist:"nobody"`: "",
		`artist:"Björk"`:                           "Bootleg,Album", // the first type without a second one first
	} {
		if got := titles(get(t, srv, "/ws/2/release-group/?query="+url.QueryEscape(query)+"&fmt=json&limit=5", 200), "release-groups"); got != want {
			t.Errorf("%s: got %s, want %s", query, got, want)
		}
	}
	check(t, get(t, srv, "/ws/2/release-group?query=album", 200), map[string]any{"count": 1.0, "release-groups.0.score": 100.0,
		"release-groups.0.artist-credit.0.artist.name": "Björk", "release-groups.0.first-release-date": "2001-08", "release-groups.0.count": 2.0,
		"release-groups.0.releases.0.status": "Official"})
	check(t, get(t, srv, "/ws/2/release-group?query=single", 200), map[string]any{"release-groups.0.score": 95.0})
	get(t, srv, "/ws/2/release-group?query=arid:x", 400)
	get(t, srv, "/ws/2/release?query=tracks:3", 400)
	get(t, srv, "/ws/2/release?query="+url.QueryEscape("album AND tracks:x"), 400)
}

func TestParseTOC(t *testing.T) {
	if got := parseTOC("1 3 22500 150 7650 15150"); !reflect.DeepEqual(got, []int64{100000, 100000, 98000}) {
		t.Errorf("got %v", got)
	}
}

func TestRelease(t *testing.T) {
	srv := newServer(t)
	plain := get(t, srv, "/ws/2/release/"+gid("20")+"?fmt=json", 200)
	check(t, plain, map[string]any{"title": "Album", "date": "2001-08-27", "country": "IS", "status": "Official", "barcode": "123",
		"quality": "normal", "asin": "B00", "cover-art-archive.front": true, "cover-art-archive.back": false, "cover-art-archive.count": 1.0,
		"text-representation.language": "eng", "release-events.0.area.name": "Iceland", "release-events.0.area.type": nil,
		"artist-credit": "<missing>", "media": "<missing>", "relations": "<missing>"})

	full := get(t, srv, "/ws/2/release/"+gid("20")+"?inc=aliases+artist-credits+recordings+discids+isrcs+labels+ratings+release-groups"+
		"+artist-rels+work-rels+recording-rels+recording-level-rels+work-level-rels", 200)
	check(t, full, map[string]any{
		"artist-credit.0.artist.country":                               "IS",
		"artist-credit.0.artist.aliases.0.name":                        "Bjork",
		"artist-credit.0.artist.rating":                                "<missing>",
		"release-group.primary-type":                                   "Album",
		"release-group.secondary-types.0":                              "Remix",
		"release-group.first-release-date":                             "2001-08",
		"release-group.artist-credit.0.artist.rating.value":            4.35,
		"label-info.0.catalog-number":                                  "CAT 1",
		"label-info.0.label.name":                                      "Label",
		"label-info.1.label":                                           nil,
		"relations":                                                    "<empty>",
		"media.0.track-count":                                          1.0,
		"media.0.track-offset":                                         0.0,
		"media.0.pregap.title":                                         "Hidden",
		"media.0.data-tracks.0.title":                                  "Data",
		"media.0.discs.0.offsets.1":                                    400.0,
		"media.0.tracks.0.number":                                      "A",
		"media.0.tracks.0.artist-credit.1.name":                        "G.",
		"media.0.tracks.0.artist-credit.0.artist.aliases.0.name":       "Bjork",
		"media.0.tracks.0.recording.artist-credit.0.artist.aliases":    "<missing>",
		"media.0.tracks.0.recording.isrcs.0":                           "ISAAA0100001",
		"media.0.tracks.0.recording.first-release-date":                "2000",
		"media.0.tracks.0.recording.relations.0.type":                  "producer",
		"media.0.tracks.0.recording.relations.0.direction":             "backward",
		"media.0.tracks.0.recording.relations.0.attributes.0":          "additional",
		"media.0.tracks.0.recording.relations.0.target-credit":         "Prod.",
		"media.0.tracks.0.recording.relations.0.artist.name":           "Producer",
		"media.0.tracks.0.recording.relations.0.artist.aliases":        "<missing>",
		"media.0.tracks.0.recording.relations.1.recording.title":       "Hidden",
		"media.0.tracks.0.recording.relations.1.recording.relations":   "<missing>", // or they would never end
		"media.0.tracks.0.recording.relations.2.work.iswcs.0":          "T-000",
		"media.0.tracks.0.recording.relations.2.work.language":         "eng",
		"media.0.tracks.0.recording.relations.2.work.relations.0.type": "composer",
		"media.0.tracks.0.recording.relations.2.work.relations.1":      "<missing>", // no other recordings of the work
	})
	if moved := get(t, srv, "/ws/2/release/"+gid("99"), 200); !reflect.DeepEqual(moved, plain) {
		t.Error("merged MBID does not lead to the release")
	}
	get(t, srv, "/ws/2/release/"+gid("77"), 404)
	get(t, srv, "/ws/2/release/nonsense", 400)
	get(t, srv, "/ws/2/release/"+gid("20")+"?inc=bogus", 400)
	get(t, srv, "/ws/2/release/"+gid("20")+"?fmt=xml", 400)
	get(t, srv, "/ws/2/other", 404)
}

func TestListsAreKept(t *testing.T) {
	var l lists
	for i := range keptLists + 1 {
		l.put(listKey{"q", int64(i)}, []int64{int64(i)})
	}
	if _, ok := l.get(listKey{"q", int64(0)}); ok || len(l.ids) != keptLists {
		t.Errorf("%d lists kept, the oldest too: %v", len(l.ids), ok)
	}
	if ids, ok := l.get(listKey{"q", int64(keptLists)}); !ok || ids[0] != keptLists {
		t.Errorf("the newest list is %v", ids)
	}
}
