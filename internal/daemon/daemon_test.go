package daemon

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mb-server/internal/importer"
	"mb-server/internal/schema"
)

const export = "20260101-000000"

// dumps makes archives with every table, all empty but for one artist.
func dumps(t *testing.T, sequence int, artist string) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	var sums strings.Builder
	made := time.Now().UTC().Format("2006-01-02 15:04:05.999999-07") + "\n"
	for _, name := range importer.Archives {
		var buf bytes.Buffer
		w := tar.NewWriter(&buf)
		add := func(n, s string) {
			w.WriteHeader(&tar.Header{Name: n, Size: int64(len(s)), Mode: 0o644})
			w.Write([]byte(s))
		}
		add("TIMESTAMP", made)
		add("SCHEMA_SEQUENCE", fmt.Sprintln(sequence))
		add("REPLICATION_SEQUENCE", "7\n")
		if name == "mbdump.tar.bz2" {
			for _, tab := range schema.Tables() {
				row := ""
				if tab.Name == "artist" {
					for i, c := range tab.Columns {
						v := `\N`
						switch {
						case c.Name == "id":
							v = "1"
						case c.Name == "gid":
							v = "00000000-0000-4000-8000-000000000001"
						case c.Kind == schema.Text:
							v = artist
						case c.Kind == schema.Bool:
							v = "f"
						}
						if i > 0 {
							row += "\t"
						}
						row += v
					}
					row += "\n"
				}
				add("mbdump/"+tab.Name, row)
			}
		}
		w.Close()
		cmd := exec.Command("bzip2", "-c")
		cmd.Stdin = &buf
		out, err := cmd.Output()
		if err != nil {
			t.Skip("bzip2: ", err)
		}
		files[name] = out
		fmt.Fprintf(&sums, "%x *%s\n", sha256.Sum256(out), name)
	}
	files["SHA256SUMS"] = []byte(sums.String())
	return files
}

type mirror struct {
	mu     sync.Mutex
	files  map[string][]byte
	gets   []string
	broken func(w http.ResponseWriter, r *http.Request, b []byte) bool
}

func (m *mirror) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.URL.Path == "/LATEST" {
		fmt.Fprintln(w, export)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/"+export+"/")
	b, ok := m.files[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodGet {
		m.gets = append(m.gets, name+" "+r.Header.Get("Range"))
		if m.broken != nil && m.broken(w, r, b) {
			return
		}
	}
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
}

func ask(t *testing.T, d *Daemon) (int, string) {
	t.Helper()
	w := httptest.NewRecorder()
	d.ServeHTTP(w, httptest.NewRequest("GET", "/ws/2/artist/00000000-0000-4000-8000-000000000001", nil))
	return w.Code, w.Body.String()
}

func start(t *testing.T, db string, m *mirror) *Daemon {
	t.Helper()
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	d, err := Open(context.Background(), db, filepath.Join(filepath.Dir(db), "token"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	d.service, d.space = srv.URL+"/", 0
	return d
}

func setMeta(t *testing.T, db, key, value string) {
	t.Helper()
	c, err := sql.Open("sqlite", db)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Exec("UPDATE mb_server_meta SET value = ? WHERE key = ?", value, key); err != nil {
		t.Fatal(err)
	}
}

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 500 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for " + what)
}

func TestSetsItselfUp(t *testing.T) {
	db := filepath.Join(t.TempDir(), "mb.db")
	m := &mirror{files: dumps(t, schema.Sequence, "First")}
	d := start(t, db, m)
	if code, body := ask(t, d); code != 503 || !strings.Contains(body, "being set up") {
		t.Errorf("before: %d %s", code, body)
	}
	run := func(d *Daemon) (stop func()) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { d.Run(ctx); close(done) }()
		return func() { cancel(); <-done }
	}
	shows := func(d *Daemon, name string) func() bool {
		return func() bool {
			code, body := ask(t, d)
			return code == 200 && strings.Contains(body, `"`+name+`"`)
		}
	}
	stop := run(d)
	until(t, "the setup", shows(d, "First"))
	stop()
	d.Close()
	if left, _ := filepath.Glob(db + ".*"); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}

	// Fresh data is kept, even without a token.
	m = &mirror{files: dumps(t, schema.Sequence, "Second")}
	d = start(t, db, m)
	stop = run(d)
	time.Sleep(50 * time.Millisecond)
	stop()
	if !shows(d, "First")() || len(m.gets) != 0 {
		t.Errorf("fresh data was replaced: %v", m.gets)
	}
	d.Close()

	// Old data is replaced, and answers requests until then.
	setMeta(t, db, "timestamp", time.Now().UTC().Add(-29*24*time.Hour).Format("2006-01-02 15:04:05.999999-07"))
	d = start(t, db, m)
	stop = run(d)
	until(t, "the replacement", func() bool {
		if code, body := ask(t, d); code != 200 {
			t.Fatalf("during the replacement: %d %s", code, body)
		}
		return shows(d, "Second")()
	})
	stop()
	d.Close()

	// So is data of an older schema, with a token as well.
	setMeta(t, db, "schema_sequence", fmt.Sprint(schema.Sequence-1))
	os.WriteFile(filepath.Join(filepath.Dir(db), "token"), []byte("secret\n"), 0o600)
	d = start(t, db, &mirror{files: dumps(t, schema.Sequence, "Third")})
	stop = run(d)
	until(t, "the new schema", shows(d, "Third"))
	stop()
	if d.up == nil {
		t.Error("no updates in spite of the token")
	}
	d.Close()

	// A newer one is left alone.
	setMeta(t, db, "schema_sequence", fmt.Sprint(schema.Sequence+1))
	if _, err := Open(context.Background(), db, ""); err == nil {
		t.Error("opened a database of a newer schema")
	}
}

func TestFailedReplacementKeepsTheDatabase(t *testing.T) {
	db := filepath.Join(t.TempDir(), "mb.db")
	d := start(t, db, &mirror{files: dumps(t, schema.Sequence, "First")})
	if err := d.renew(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, m := range []*mirror{
		{files: dumps(t, schema.Sequence+1, "Newer")},
		{files: map[string][]byte{}},
	} {
		d.Close()
		d = start(t, db, m)
		if err := d.renew(context.Background()); err == nil {
			t.Error("no error")
		}
		if code, body := ask(t, d); code != 200 || !strings.Contains(body, "First") {
			t.Errorf("%d %s", code, body)
		}
	}
}
