package fetch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"archive/tar"

	"mb-server/internal/importer"
	"mb-server/internal/schema"
)

func TestLatest(t *testing.T) {
	pause = time.Millisecond
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	s := fmt.Sprintln(schema.Sequence)
	w.WriteHeader(&tar.Header{Name: "SCHEMA_SEQUENCE", Size: int64(len(s)), Mode: 0o644})
	w.Write([]byte(s))
	w.Close()
	cmd := exec.Command("bzip2", "-c")
	cmd.Stdin = &buf
	small, err := cmd.Output()
	if err != nil {
		t.Skip("bzip2: ", err)
	}
	files := map[string][]byte{importer.CoverArt: small}
	for i, name := range importer.Archives {
		if name != importer.CoverArt {
			files[name] = bytes.Repeat([]byte(fmt.Sprintf("%d of many ", i)), 50000)
		}
	}
	sums := ""
	for name, b := range files {
		sums += fmt.Sprintf("%x *%s\n", sha256.Sum256(b), name)
	}
	var asked []string
	cut := true // the first answers for the big files end too early
	damage := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := filepath.Base(r.URL.Path)
		switch name {
		case "LATEST":
			fmt.Fprintln(w, "20260202-000000")
			return
		case "SHA256SUMS":
			fmt.Fprint(w, sums)
			return
		}
		b := files[name]
		if r.Method == http.MethodGet {
			asked = append(asked, name+" "+r.Header.Get("Range"))
			if damage {
				b = bytes.ToUpper(b)
			}
			if cut && r.Header.Get("Range") == "" && name != importer.CoverArt {
				w.Header().Set("Content-Length", fmt.Sprint(len(b)))
				w.Write(b[:200000])
				w.(http.Flusher).Flush()
				panic(http.ErrAbortHandler)
			}
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
	}))
	defer srv.Close()
	dir := filepath.Join(t.TempDir(), "download")
	os.MkdirAll(filepath.Join(dir, "20260101-000000"), 0o755) // an older export
	os.MkdirAll(filepath.Join(dir, "mine"), 0o755)
	var last, total int64
	latest := func(space int64) (string, error) {
		return Latest(context.Background(), srv.URL+"/", dir, space, func(d, all int64) { last, total = d, all })
	}
	if _, err := latest(1 << 60); err == nil || !strings.Contains(err.Error(), "not enough space") || len(asked) != 0 {
		t.Errorf("space: %v, %v", err, asked)
	}
	check := func(path string, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		for name, b := range files {
			if got, _ := os.ReadFile(filepath.Join(path, name)); !bytes.Equal(got, b) {
				t.Errorf("%s: %d bytes that differ from the original's %d", name, len(got), len(b))
			}
		}
		if last != total || total == 0 {
			t.Errorf("progress ended at %d of %d", last, total)
		}
	}
	path, err := latest(0)
	check(path, err)
	if n := len(asked); n != 5 || !strings.Contains(asked[2], " bytes=") {
		t.Errorf("asked for %q", asked)
	}
	if left, _ := os.ReadDir(dir); len(left) != 2 {
		t.Errorf("left: %v", left)
	}
	asked = nil
	check(latest(0)) // everything is there
	if len(asked) != 0 {
		t.Errorf("asked again for %q", asked)
	}
	// Complete, but stopped before it was checked.
	big := filepath.Join(path, "mbdump.tar.bz2")
	os.Rename(big, big+".part")
	check(latest(0))
	// Damaged: not kept, and downloaded anew the next time.
	os.Remove(big)
	cut, damage = false, true
	if _, err := latest(0); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Errorf("damaged: %v", err)
	}
	damage = false
	check(latest(0))
}
