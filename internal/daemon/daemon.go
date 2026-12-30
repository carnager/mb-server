// Package daemon runs the server: it gets the data by itself, answers requests
// and keeps the data up to date.
package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"mb-server/internal/fetch"
	"mb-server/internal/importer"
	"mb-server/internal/replicate"
	"mb-server/internal/ws"
)

const (
	retry  = 10 * time.Minute    // after a failed setup
	look   = time.Hour           // between looks at the age of the data
	maxAge = 28 * 24 * time.Hour // of the data without a token, before it is downloaded anew
)

// Daemon answers requests from the database at its path.
type Daemon struct {
	db      string
	token   string
	service string
	space   int64

	status atomic.Pointer[string] // what the setup is doing

	mu      sync.RWMutex // held for writing while the database is replaced
	ws      *ws.Server   // nil until there is a database
	handler http.Handler
	up      *replicate.Updater // nil without a token
}

// Open opens the database if there is one. Run gets one otherwise.
func Open(ctx context.Context, db, tokenFile string) (*Daemon, error) {
	d := &Daemon{db: db, service: fetch.Service, space: fetch.DatabaseSpace}
	d.say("starting")
	b, err := os.ReadFile(tokenFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	d.token = strings.TrimSpace(string(b))
	if d.token == "" {
		log.Printf("no weekly updates: there is no MetaBrainz supporter token in %s; everything is downloaded anew every four weeks", tokenFile)
		log.Print("for a token, free for personal use, sign up at https://metabrainz.org/supporters/account-type and create it at https://metabrainz.org/profile")
	}
	switch _, err := os.Stat(db); {
	case errors.Is(err, os.ErrNotExist):
		log.Printf("there is no database at %s yet", db)
		return d, nil
	case err != nil:
		return nil, err
	}
	if err := d.open(ctx); errors.Is(err, ws.ErrOldSchema) {
		log.Printf("%v: getting new data", err)
	} else if err != nil {
		return nil, err
	}
	return d, nil
}

func (d *Daemon) open(ctx context.Context) error {
	// Looked at first, as an updater must not touch a database of another schema.
	s, err := ws.Open(ctx, d.db)
	if err != nil {
		return err
	}
	if d.token != "" {
		s.Close() // the updater has to be first
		up, err := replicate.Open(ctx, d.db, d.token)
		if err != nil {
			return fmt.Errorf("%s: %w", d.db, err)
		}
		if s, err = ws.Open(ctx, d.db); err != nil {
			up.Close()
			return err
		}
		d.up = up
	}
	d.ws, d.handler = s, s.Handler()
	return nil
}

func (d *Daemon) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.close()
}

func (d *Daemon) close() {
	if d.ws != nil {
		d.ws.Close()
	}
	if d.up != nil {
		d.up.Close()
	}
	d.ws, d.handler, d.up = nil, nil, nil
}

func (d *Daemon) say(s string) { d.status.Store(&s) }

func (d *Daemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.handler != nil {
		d.handler.ServeHTTP(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Retry-After", "60")
	w.WriteHeader(http.StatusServiceUnavailable)
	json.NewEncoder(w).Encode(map[string]string{"error": "This server is still being set up: " + *d.status.Load() + "."})
}

// Run gets the data if there is none and keeps it up to date until ctx ends.
func (d *Daemon) Run(ctx context.Context) {
	for d.ws == nil && ctx.Err() == nil {
		if err := d.renew(ctx); err != nil && ctx.Err() == nil {
			log.Printf("setup: %v; trying again in %s", err, retry)
			d.say("it failed and is tried again soon (" + err.Error() + ")")
			sleep(ctx, retry)
		}
	}
	if d.up != nil {
		d.up.Run(ctx, d.ws.Reload)
		return
	}
	for ; ctx.Err() == nil; sleep(ctx, look) {
		at, err := d.ws.Timestamp(ctx)
		if err == nil && time.Since(at) >= maxAge {
			err = d.renew(ctx)
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("update: %v", err)
		}
	}
}

func sleep(ctx context.Context, t time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(t):
	}
}

// renew downloads and imports the newest dumps. Requests are answered from the
// database there is until the new one is complete.
func (d *Daemon) renew(ctx context.Context) error {
	dir := d.db + ".download"
	var mu sync.Mutex
	logged := time.Now()
	report := func(s string) {
		d.say(s)
		mu.Lock()
		defer mu.Unlock()
		if time.Since(logged) >= 30*time.Second {
			logged = time.Now()
			log.Print(s)
		}
	}
	log.Print("downloading the newest MusicBrainz data, about 9 GB")
	from, err := fetch.Latest(ctx, d.service, dir, d.space, func(done, total int64) {
		report(fmt.Sprintf("downloading, %d%% of %.1f GB", done*100/total, float64(total)/1e9))
	})
	if err != nil {
		return err
	}
	log.Print("building the database, which takes ten minutes or more")
	built, err := importer.Build(ctx, from, d.db, func(s string) { report("building the database, " + s) })
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.close()
	if err := importer.Replace(built, d.db); err != nil {
		return errors.Join(err, d.open(ctx))
	}
	if err := d.open(ctx); err != nil {
		return err
	}
	log.Print("ready")
	return os.RemoveAll(filepath.Clean(dir))
}
