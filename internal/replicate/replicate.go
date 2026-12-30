// Package replicate keeps the database up to date with the packets
// MetaBrainz publishes every hour.
package replicate

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"mb-server/internal/schema"
)

const (
	service   = "https://metabrainz.org/api/musicbrainz/"
	maxAge    = 7 * 24 * time.Hour // of the data, before it is updated
	interval  = time.Hour          // between looks at its age
	maxPacket = 1 << 30
)

type Updater struct {
	db      *sql.DB
	token   string
	Service string // where the packets are
	client  *http.Client
	tables  map[string]*schema.Table
}

// Open opens the database for writing. It has to be called before anything
// else reads the database, as it turns on the write-ahead log that lets
// lookups go on during an update.
func Open(ctx context.Context, path, token string) (*Updater, error) {
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+
		"?mode=rw&_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=cache_size(-65536)&_pragma=temp_store(MEMORY)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // the temporary tables belong to a connection
	db.SetConnMaxLifetime(0)
	for _, t := range schema.Changed {
		if _, err := db.ExecContext(ctx, "CREATE TEMP TABLE "+t+" (id INTEGER PRIMARY KEY)"); err != nil {
			db.Close()
			return nil, err
		}
	}
	client := &http.Client{Timeout: 10 * time.Minute, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		r.Header.Del("Referer") // has the token in it
		if len(via) > 5 {
			return errors.New("too many redirects")
		}
		return nil
	}}
	u := &Updater{db: db, token: token, Service: service, client: client, tables: map[string]*schema.Table{}}
	for _, t := range schema.Tables() {
		u.tables[t.Name] = &t
	}
	return u, nil
}

func (u *Updater) Close() error { return u.db.Close() }

// Run updates the database whenever it is a week old, until ctx ends, and calls
// applied after each packet. It looks at the age every hour instead of waiting
// for a week, as a timer stands still while the computer sleeps.
func (u *Updater) Run(ctx context.Context, applied func(context.Context) error) {
	for ctx.Err() == nil {
		due, err := u.due(ctx, time.Now())
		if err == nil && due {
			err = u.CatchUp(ctx, applied)
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("update: %v", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(interval):
		}
	}
}

// due reports whether the data is old enough for an update.
func (u *Updater) due(ctx context.Context, now time.Time) (bool, error) {
	var v string
	if err := u.db.QueryRowContext(ctx, "SELECT value FROM mb_server_meta WHERE key = 'timestamp'").Scan(&v); err != nil {
		return false, err
	}
	t, err := time.Parse("2006-01-02 15:04:05.999999-07", v)
	if err != nil {
		return false, fmt.Errorf("age of the data: %w", err)
	}
	return now.Sub(t) >= maxAge, nil
}

// CatchUp applies every packet published since the last one.
func (u *Updater) CatchUp(ctx context.Context, applied func(context.Context) error) error {
	var have int
	if err := u.db.QueryRowContext(ctx, "SELECT CAST(value AS INTEGER) FROM mb_server_meta WHERE key = 'replication_sequence'").Scan(&have); err != nil {
		return err
	}
	b, err := u.get(ctx, "replication-info")
	if err != nil {
		return err
	}
	var info struct {
		Last string `json:"last_packet"`
	}
	if err := json.Unmarshal(b, &info); err != nil {
		return err
	}
	name, _, _ := strings.Cut(strings.TrimPrefix(info.Last, "replication-"), ".")
	last, err := strconv.Atoi(strings.TrimSuffix(name, "-v2"))
	if err != nil {
		return fmt.Errorf("unexpected last packet %q", info.Last)
	}
	for n := have + 1; n <= last; n++ {
		start := time.Now()
		b, err := u.get(ctx, fmt.Sprintf("replication-%d-v2.tar.bz2", n))
		if err != nil {
			return fmt.Errorf("packet %d: %w", n, err)
		}
		loaded := time.Now()
		p, rows, err := u.Apply(ctx, b, n)
		if err != nil {
			return fmt.Errorf("packet %d: %w", n, err)
		}
		if err := applied(ctx); err != nil {
			return err
		}
		log.Printf("updated to packet %d of %d, from %s: %d rows, downloaded in %s, applied in %s", n, last, p, rows,
			loaded.Sub(start).Round(time.Millisecond), time.Since(loaded).Round(time.Millisecond))
	}
	return nil
}

// Apply applies packet number n and returns the time it was made.
func (u *Updater) Apply(ctx context.Context, b []byte, n int) (timestamp string, rows int, err error) {
	p, err := readPacket(b, u.tables)
	if err != nil {
		return "", 0, err
	}
	if p.sequence != n {
		return "", 0, fmt.Errorf("it is number %d", p.sequence)
	}
	if rows, err = apply(ctx, u.db, p); err != nil {
		return "", 0, err
	}
	// Keeps the log small; one still being read is emptied the next time.
	if _, err := u.db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		log.Printf("update: checkpoint: %v", err)
	}
	return p.timestamp, rows, nil
}

func (u *Updater) get(ctx context.Context, name string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.Service+name+"?token="+url.QueryEscape(u.token), nil)
	if err != nil {
		return nil, errors.New("bad address")
	}
	req.Header.Set("User-Agent", "mb-server")
	res, err := u.client.Do(req)
	if err != nil {
		// The error names the address, and that has the token in it.
		if e := (*url.Error)(nil); errors.As(err, &e) {
			err = e.Err
		}
		return nil, fmt.Errorf("asking metabrainz.org: %w", err)
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusForbidden, http.StatusUnauthorized, http.StatusBadRequest:
		return nil, fmt.Errorf("metabrainz.org answered %s: is the token right?", res.Status)
	default:
		return nil, fmt.Errorf("metabrainz.org answered %s", res.Status)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, maxPacket))
	if err != nil {
		return nil, fmt.Errorf("downloading: %w", err)
	}
	return b, nil
}
