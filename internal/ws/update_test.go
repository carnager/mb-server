package ws

import (
	"archive/tar"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"mb-server/internal/replicate"
	"mb-server/internal/schema"
)

// packetOf builds a packet from changes "xid table old new", the rows as JSON
// with the columns that matter; the others are filled in.
func packetOf(t *testing.T, number, schemaSequence int, changes [][4]string) []byte {
	t.Helper()
	full := func(table, row string) string {
		if row == "" {
			return `\N`
		}
		given := map[string]any{}
		if err := json.Unmarshal([]byte(row), &given); err != nil {
			t.Fatalf("%s: %v", row, err)
		}
		for _, tab := range schema.Tables() {
			for _, c := range tab.Columns {
				if _, ok := given[c.Name]; tab.Name == table && !ok {
					switch c.Kind {
					case schema.Text:
						given[c.Name] = ""
					case schema.Bool:
						given[c.Name] = false
					default:
						given[c.Name] = nil
						if c.Name == "link_order" || c.Name == "child_order" {
							given[c.Name] = 0
						}
					}
				}
			}
		}
		b, _ := json.Marshal(given)
		return strings.ReplaceAll(string(b), `\`, `\\`)
	}
	var data strings.Builder
	for i, c := range changes {
		op := "u"
		if c[2] == "" {
			op = "i"
		} else if c[3] == "" {
			op = "d"
		}
		space, table, ok := strings.Cut(c[1], ".")
		if !ok {
			space, table = "musicbrainz", c[1]
		}
		fmt.Fprintf(&data, "%d\t%s.%s\t%s\t%s\t%s\t%s\t\\N\t\\N\n", i+1, space, table, op, c[0], full(table, c[2]), full(table, c[3]))
	}
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, f := range [][2]string{{"TIMESTAMP", "2026-01-01 00:00:00+00\n"}, {"SCHEMA_SEQUENCE", fmt.Sprint(schemaSequence)},
		{"REPLICATION_SEQUENCE", fmt.Sprint(number)}, {"mbdump/pending_data", data.String()}} {
		w.WriteHeader(&tar.Header{Name: f[0], Size: int64(len(f[1])), Mode: 0o644})
		w.Write([]byte(f[1]))
	}
	w.Close()
	cmd := exec.Command("bzip2", "-c")
	cmd.Stdin = &buf
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestUpdate(t *testing.T) {
	ctx := context.Background()
	db := importFixture(t)
	up, err := replicate.Open(ctx, db, "secret")
	if err != nil {
		t.Fatal(err)
	}
	defer up.Close()
	s, srv := serveFile(t, db)

	g := func(n string) string { return `"gid":"` + gid(n) + `"` }
	artist := `{"id":1,` + g("1") + `,"name":"Björk","sort_name":"Björk","type":1,"area":2,"gender":2,"begin_date_year":1965,"edits_pending":%d}`
	producer := `{"id":3,` + g("3") + `,"name":"%s","sort_name":"%[1]s","type":1}`
	track := `{"id":4,` + g("63") + `,"recording":1,"medium":2,"position":1,"number":"1","name":"Song","artist_credit":2,"length":%d}`
	packet := packetOf(t, 8, 31, [][4]string{
		{"2", "artist_credit", "", `{"id":3,"name":"Nóva",` + g("d3") + `}`}, // its transaction ends last, so it comes last
		{"1", "artist", fmt.Sprintf(artist, 0), fmt.Sprintf(artist, 1)},      // nothing we store
		{"1", "artist", fmt.Sprintf(producer, "Producer"), fmt.Sprintf(producer, `No\\va \"x\"`)},
		{"1", "artist_alias", `{"id":1,"artist":1,"name":"Bjork","sort_name":"Bjork","locale":null}`, ""},
		{"1", "track", fmt.Sprintf(track, 1000), fmt.Sprintf(track, 61000)},
		{"1", "medium", "", `{"id":3,"release":3,"position":1,"format":1,` + g("43") + `,"track_count":1}`},
		{"1", "track", "", `{"id":5,` + g("64") + `,"recording":2,"medium":3,"position":1,"number":"1","name":"New","artist_credit":1,"length":90000}`},
		{"1", "release", `{"id":2,` + g("21") + `,"name":"Single","artist_credit":2,"release_group":1,"quality":-1,"barcode":null}`,
			`{"id":2,` + g("21") + `,"name":"Maxi","artist_credit":2,"release_group":1,"quality":-1,"barcode":null}`},
		{"1", "release_country", `{"release":2,"country":1,"date_year":2000}`, `{"release":2,"country":2,"date_year":2000}`}, // a changed key
		{"1", "release_tag", "", `{"release":2,"tag":1,"count":1}`},
		{"1", "tag", "", `{"id":1,"name":"trip hop"}`},
		{"1", "artist_meta", `{"id":1,"rating":87,"rating_count":5}`, `{"id":1,"rating":null,"rating_count":null}`},
		{"1", "artist_meta", `{"id":2,"rating":null,"rating_count":null}`, `{"id":2,"rating":40,"rating_count":1}`},
		{"1", "annotation", "", `{"id":3,"text":"newest","created":"2020-01-02T00:00:00.5+00:00"}`},
		{"1", "artist_annotation", "", `{"artist":1,"annotation":3}`},
		{"1", "cdtoc", "", `{"id":2,"discid":"disc2","track_count":1,"leadout_offset":6900,"track_offset":[150]}`},
		{"1", "medium_cdtoc", "", `{"id":2,"medium":3,"cdtoc":2}`},
		{"1", "cover_art_archive.cover_art", `{"id":7,"release":1,"ordering":1}`, ""},
		{"1", "event_art_archive.cover_art", "", `{"id":8,"release":1,"ordering":1}`}, // not one of ours
		{"1", "release_status", `{"id":3,"name":"Bootleg",` + g("f3") + `}`, `{"id":3,"name":"Pirate",` + g("f3") + `}`},
		{"2", "artist_credit_name", "", `{"artist_credit":3,"position":0,"artist":3,"name":"Nóva"}`},
		{"2", "release", "", `{"id":4,` + g("23") + `,"name":"Debut","artist_credit":3,"release_group":1,"quality":-1,"barcode":null}`},
	})
	if _, _, err := up.Apply(ctx, packetOf(t, 8, 32, nil), 8); err == nil || !strings.Contains(err.Error(), "schema 32") {
		t.Errorf("another schema: %v", err)
	}
	if _, _, err := up.Apply(ctx, packet, 9); err == nil {
		t.Error("a packet with another number was applied")
	}
	mbz := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.FormValue("token") != "secret":
			w.WriteHeader(http.StatusForbidden)
		case strings.HasSuffix(r.URL.Path, "/replication-info"):
			fmt.Fprint(w, `{"last_packet":"replication-8.tar.bz2"}`)
		case strings.HasSuffix(r.URL.Path, "/replication-8-v2.tar.bz2"):
			w.Write(packet)
		default:
			t.Errorf("asked for %s", r.URL.Path)
		}
	}))
	defer mbz.Close()
	up.Service = mbz.URL + "/"
	for range 2 { // the second time there is nothing to do
		if err := up.CatchUp(ctx, s.Reload); err != nil {
			t.Fatal(err)
		}
	}

	check(t, get(t, srv, "/ws/2/release/"+gid("21")+"?inc=recordings+tags", 200), map[string]any{
		"title": "Maxi", "release-events.0.area.name": "Reykjavík", "media.0.tracks.0.length": 61000.0, "tags.0.name": "trip hop"})
	check(t, get(t, srv, "/ws/2/release/"+gid("22"), 200), map[string]any{"status": "Pirate"})
	check(t, get(t, srv, "/ws/2/release/"+gid("20"), 200), map[string]any{"cover-art-archive.count": 0.0})
	check(t, get(t, srv, "/ws/2/artist/"+gid("1")+"?inc=aliases+annotation+ratings", 200), map[string]any{
		"aliases": "<empty>", "annotation": "newest", "rating.value": nil})
	check(t, get(t, srv, "/ws/2/artist/"+gid("2")+"?inc=ratings", 200), map[string]any{"rating.value": 2.0})
	check(t, get(t, srv, "/ws/2/artist/"+gid("3"), 200), map[string]any{"name": `No\va "x"`})
	check(t, get(t, srv, "/ws/2/discid/disc2", 200), map[string]any{"releases.0.title": "Bootleg"})
	check(t, get(t, srv, "/ws/2/release?query=release:debut+AND+artist:nova", 200), map[string]any{"count": 1.0})
	check(t, get(t, srv, "/ws/2/release?query=release:single", 200), map[string]any{"count": 0.0})

	// What was brought up to date is what a new import would have made.
	d, err := sql.Open("sqlite", "file:"+db)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	d.SetMaxOpenConns(1)
	content := func() string {
		var b strings.Builder
		for _, q := range []string{"SELECT * FROM temp.a", "SELECT * FROM temp.r", "SELECT * FROM medium_toc ORDER BY medium"} {
			rows, err := d.Query(q)
			if err != nil {
				t.Fatal(err)
			}
			columns, _ := rows.Columns()
			for rows.Next() {
				v := make([]any, len(columns))
				p := make([]any, len(columns))
				for i := range v {
					p[i] = &v[i]
				}
				rows.Scan(p...)
				fmt.Fprintln(&b, v...)
			}
			rows.Close()
		}
		return b.String()
	}
	exec := func(stmts ...string) {
		for _, s := range stmts {
			if _, err := d.Exec(s); err != nil {
				t.Fatalf("%s: %v", s, err)
			}
		}
	}
	vocab := []string{"CREATE VIRTUAL TABLE temp.a USING fts5vocab(main, artist_search, instance)", "CREATE VIRTUAL TABLE temp.r USING fts5vocab(main, release_search, instance)"}
	exec(vocab...)
	updated := content()
	exec("DROP TABLE temp.a", "DROP TABLE temp.r", "DROP TABLE artist_search", "DROP TABLE release_search", "DROP TABLE medium_toc")
	exec(schema.Derived()...)
	exec(schema.Search()...)
	exec(vocab...)
	if made := content(); made != updated || !strings.Contains(made, "debut") {
		t.Errorf("updated:\n%s\nmade anew:\n%s", updated, made)
	}

	up.Service = "http://127.0.0.1:1/"
	if err := up.CatchUp(ctx, s.Reload); err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("no connection: %v", err)
	}
}

// The server only asks for packets once its data is a week old.
func TestUpdateWeekly(t *testing.T) {
	db := importFixture(t)
	up, err := replicate.Open(context.Background(), db, "secret")
	if err != nil {
		t.Fatal(err)
	}
	defer up.Close()
	packet := packetOf(t, 8, 31, nil)
	var asked atomic.Int32
	mbz := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if strings.HasSuffix(r.URL.Path, "/replication-info") {
			fmt.Fprint(w, `{"last_packet":"replication-8.tar.bz2"}`)
			return
		}
		w.Write(packet)
	}))
	defer mbz.Close()
	up.Service = mbz.URL + "/"
	d, err := sql.Open("sqlite", "file:"+db)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	run := func(age, limit time.Duration) (applied int) {
		at := time.Now().UTC().Add(-age).Format("2006-01-02 15:04:05.999999-07")
		if _, err := d.Exec("INSERT OR REPLACE INTO mb_server_meta VALUES ('timestamp', ?)", at); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		up.Run(ctx, func(context.Context) error { applied++; cancel(); return nil })
		return applied
	}
	if n := run(6*24*time.Hour, 200*time.Millisecond); n != 0 || asked.Load() != 0 {
		t.Errorf("after six days: %d packets, %d requests", n, asked.Load())
	}
	if n := run(8*24*time.Hour, 2*time.Second); n != 1 || asked.Load() != 2 {
		t.Errorf("after eight days: %d packets, %d requests", n, asked.Load())
	}
}
