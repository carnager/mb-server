// Package importer builds the SQLite file from the official MusicBrainz dumps.
package importer

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"

	"mb-server/internal/bz2"
	"mb-server/internal/schema"
)

// Archives are the dump files we need, in import order.
var Archives = []string{"mbdump-derived.tar.bz2", CoverArt, "mbdump.tar.bz2"}

// CoverArt is the smallest of them.
const CoverArt = "mbdump-cover-art-archive.tar.bz2"

const (
	batchBytes = 256 << 10
	rowsPerSQL = 40
)

type importer struct {
	db     *sql.DB
	tables map[string]*schema.Table
	loaded map[string]bool
	meta   map[string]string

	say         func(string)
	done, total int64 // bytes of the archives
}

// seen follows how far a file has been read.
type seen struct {
	*os.File
	at atomic.Int64
}

func (s *seen) ReadAt(b []byte, off int64) (int, error) {
	n, err := s.File.ReadAt(b, off)
	for end := off + int64(n); ; {
		if at := s.at.Load(); end <= at || s.at.CompareAndSwap(at, end) {
			return n, err
		}
	}
}

// Run imports the archives in dir. The new database only replaces dbPath once
// it is complete.
func Run(ctx context.Context, dir, dbPath string) error {
	tmp, err := Build(ctx, dir, dbPath, func(string) {})
	if err != nil {
		return err
	}
	return Replace(tmp, dbPath)
}

// CheckSchema reports whether this version can import the archive at path.
func CheckSchema(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	z := bz2.NewReader(f, st.Size())
	defer z.Close()
	im := &importer{meta: map[string]string{}}
	for tr := tar.NewReader(z); im.meta["schema_sequence"] == ""; {
		h, err := tr.Next()
		if err != nil {
			return fmt.Errorf("looking for its schema: %w", err)
		}
		if err := im.info(h.Name, tr); err != nil {
			return err
		}
	}
	return nil
}

// Build imports the archives in dir into a new file next to dbPath and returns
// its path. say is told how far it is.
func Build(ctx context.Context, dir, dbPath string, say func(string)) (built string, err error) {
	start := time.Now()
	var total int64
	for _, name := range Archives {
		st, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			return "", err
		}
		total += st.Size()
	}
	tmp := dbPath + ".importing"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	// Sorting for the big indexes spills to disk; /tmp is often too small.
	os.Setenv("SQLITE_TMPDIR", filepath.Dir(dbPath))
	db, err := sql.Open("sqlite", "file:"+tmp)
	if err != nil {
		return "", err
	}
	defer func() {
		db.Close()
		if err != nil {
			os.Remove(tmp)
		}
	}()
	db.SetMaxOpenConns(1)
	im := &importer{db: db, tables: map[string]*schema.Table{}, loaded: map[string]bool{}, meta: map[string]string{}, say: say, total: total}
	stmts := []string{"PRAGMA page_size=8192", "PRAGMA journal_mode=OFF", "PRAGMA synchronous=OFF",
		"PRAGMA locking_mode=EXCLUSIVE", fmt.Sprintf("PRAGMA cache_size=-%d", cacheSize()), "PRAGMA threads=8",
		"CREATE TABLE mb_server_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL) WITHOUT ROWID"}
	all := schema.Tables()
	for i := range all {
		im.tables[all[i].Name] = &all[i]
		stmts = append(stmts, all[i].Create())
	}
	if err := im.exec(ctx, stmts...); err != nil {
		return "", err
	}
	for _, name := range Archives {
		if err := im.archive(ctx, filepath.Join(dir, name)); err != nil {
			return "", fmt.Errorf("%s: %w", name, err)
		}
	}
	// The export leaves out empty tables, which some relationship tables are.
	// Any other table missing means the dumps are not what we expect.
	for _, t := range all {
		if !im.loaded[t.Name] && !strings.HasPrefix(t.Name, "l_") {
			return "", fmt.Errorf("table %s is missing from the dumps", t.Name)
		}
	}
	log.Printf("loaded all tables in %s, building indexes", time.Since(start).Round(time.Second))
	var indexes []string
	for _, t := range all {
		indexes = append(indexes, t.Indexes()...)
	}
	if err := im.steps(ctx, "step 2 of 3, indexes", indexes); err != nil {
		return "", err
	}
	log.Print("building the disc and search tables")
	if err := im.steps(ctx, "step 3 of 3, disc and search tables", append(schema.Derived(), schema.Search()...)); err != nil {
		return "", err
	}
	for k, v := range im.meta {
		if _, err := db.ExecContext(ctx, "INSERT INTO mb_server_meta VALUES (?, ?)", k, v); err != nil {
			return "", err
		}
	}
	if err := db.Close(); err != nil {
		return "", err
	}
	if err := syncFile(tmp); err != nil {
		return "", err
	}
	log.Printf("import finished in %s", time.Since(start).Round(time.Second))
	return tmp, nil
}

// Replace puts a new database in the place of dbPath, which nothing may have
// open.
func Replace(tmp, dbPath string) error {
	// The log of an updated database must not be taken for the new one's.
	for _, ext := range []string{"-wal", "-shm"} {
		if err := os.Remove(dbPath + ext); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := os.Rename(tmp, dbPath); err != nil {
		return err
	}
	return nil
}

// cacheSize is how much memory in KB an import may take for its cache: a third
// of what is free, up to 4 GB.
func cacheSize() int {
	const most = 4_000_000
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return most / 8
	}
	defer f.Close()
	for s := bufio.NewScanner(f); s.Scan(); {
		if v, ok := strings.CutPrefix(s.Text(), "MemAvailable:"); ok {
			if kb, err := strconv.Atoi(strings.TrimSpace(strings.TrimSuffix(v, "kB"))); err == nil {
				return min(most, kb/3)
			}
		}
	}
	return most / 8
}

func syncFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// steps runs statements that take long.
func (im *importer) steps(ctx context.Context, what string, stmts []string) error {
	for i, s := range stmts {
		im.say(fmt.Sprintf("%s: %d of %d", what, i+1, len(stmts)))
		if err := im.exec(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

func (im *importer) exec(ctx context.Context, stmts ...string) error {
	for _, s := range stmts {
		if _, err := im.db.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("%s: %w", s, err)
		}
	}
	return nil
}

func (im *importer) archive(ctx context.Context, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	at := &seen{File: f}
	defer func() { im.done += st.Size() }()
	stop, stopped := make(chan struct{}), make(chan struct{})
	defer func() { close(stop); <-stopped }()
	go func(before int64) {
		defer close(stopped)
		for tick := time.NewTicker(time.Second); ; {
			im.say(fmt.Sprintf("step 1 of 3, loading the tables: %d%%", (before+at.at.Load())*100/im.total))
			select {
			case <-stop:
				tick.Stop()
				return
			case <-tick.C:
			}
		}
	}(im.done)
	z := bz2.NewReader(at, st.Size())
	defer z.Close()
	tr := tar.NewReader(bufio.NewReaderSize(z, 1<<20))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		dir, name := filepath.Split(h.Name)
		if dir != "mbdump/" {
			if err := im.info(name, tr); err != nil {
				return err
			}
			continue
		}
		name = name[strings.LastIndexByte(name, '.')+1:] // drop "cover_art_archive."
		t := im.tables[name]
		if t == nil {
			continue
		}
		start := time.Now()
		rows, err := im.load(ctx, t, tr)
		if err != nil {
			return err
		}
		im.loaded[name] = true
		if d := time.Since(start); d > 2*time.Second {
			log.Printf("%-28s %11d rows in %s", name, rows, d.Round(time.Second))
		}
	}
}

// info records the small text files next to the tables. All archives have to
// come from the same export.
func (im *importer) info(name string, r io.Reader) error {
	key := map[string]string{"SCHEMA_SEQUENCE": "schema_sequence", "REPLICATION_SEQUENCE": "replication_sequence", "TIMESTAMP": "timestamp"}[name]
	if key == "" {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(r, 1024))
	if err != nil {
		return err
	}
	v := strings.TrimSpace(string(b))
	if key == "schema_sequence" && v != strconv.Itoa(schema.Sequence) {
		return fmt.Errorf("dump has schema %s, but this version of mb-server needs schema %d", v, schema.Sequence)
	}
	if old, ok := im.meta[key]; ok && old != v {
		return fmt.Errorf("archives come from different exports: %s is %q and %q", name, old, v)
	}
	im.meta[key] = v
	return nil
}

type parsed struct {
	args []any
	err  error
}

// load reads one table. Lines are parsed on all cores and inserted in order.
func (im *importer) load(ctx context.Context, t *schema.Table, r io.Reader) (rows int, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stored := len(t.Stored())
	workers := runtime.GOMAXPROCS(0)
	queue := make(chan chan parsed, workers*2)
	slots := make(chan struct{}, workers)
	done := make(chan struct{})
	defer func() { cancel(); <-done }() // r must not be used after we return
	go func() {
		defer close(done)
		defer close(queue)
		send := func(work func() parsed) bool {
			res := make(chan parsed, 1)
			select {
			case queue <- res:
			case <-ctx.Done():
				return false
			}
			slots <- struct{}{}
			go func() { res <- work(); <-slots }()
			return true
		}
		var carry []byte
		for {
			buf := make([]byte, len(carry)+batchBytes)
			copy(buf, carry)
			n, err := io.ReadFull(r, buf[len(carry):])
			buf = buf[:len(carry)+n]
			eof := err == io.EOF || err == io.ErrUnexpectedEOF
			if err != nil && !eof {
				send(func() parsed { return parsed{err: err} })
				return
			}
			carry = nil
			if !eof {
				end := bytes.LastIndexByte(buf, '\n') + 1
				buf, carry = buf[:end], buf[end:]
			}
			if len(buf) > 0 && !send(func() parsed {
				args, err := parseRows(t, stored, buf)
				return parsed{args, err}
			}) {
				return
			}
			if eof {
				return
			}
		}
	}()

	tx, err := im.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	stmts := map[int]*sql.Stmt{}
	insert := func(n int, args []any) error {
		st := stmts[n]
		if st == nil {
			row := "(?" + strings.Repeat(",?", stored-1) + ")"
			var err error
			st, err = tx.PrepareContext(ctx, fmt.Sprintf("INSERT INTO %q VALUES %s%s", t.Name, row, strings.Repeat(","+row, n-1)))
			if err != nil {
				return err
			}
			stmts[n] = st
		}
		_, err := st.ExecContext(ctx, args...)
		return err
	}
	for res := range queue {
		p := <-res
		if p.err != nil {
			return rows, p.err
		}
		for len(p.args) > 0 {
			n := min(rowsPerSQL, len(p.args)/stored)
			if err := insert(n, p.args[:n*stored]); err != nil {
				return rows, fmt.Errorf("%s: %w", t.Name, err)
			}
			p.args = p.args[n*stored:]
			rows += n
		}
	}
	if err := ctx.Err(); err != nil {
		return rows, err
	}
	return rows, tx.Commit()
}
