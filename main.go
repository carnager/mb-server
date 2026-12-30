// mb-server is a small, read-only MusicBrainz API server backed by one SQLite
// file.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"mb-server/internal/importer"
	"mb-server/internal/replicate"
	"mb-server/internal/ws"
)

const usage = `Usage:
  mb-server import [-dumps data/dumps] [-db data/mb.db]   build the database from dump files
  mb-server serve  [-listen 127.0.0.1:5000] [-db data/mb.db] [-token data/token]   answer API requests

With a MetaBrainz access token in the token file, serve keeps the database up
to date every week.
`

func main() {
	log.SetFlags(log.LstdFlags)
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	db := fs.String("db", "data/mb.db", "SQLite database file")
	var err error
	switch os.Args[1] {
	case "import":
		dumps := fs.String("dumps", "data/dumps", "directory with the mbdump*.tar.bz2 files")
		fs.Parse(os.Args[2:])
		err = importer.Run(ctx, *dumps, *db)
	case "serve":
		listen := fs.String("listen", "127.0.0.1:5000", "address to listen on")
		token := fs.String("token", "", "file with the MetaBrainz access token for weekly updates (default: token next to the database)")
		fs.Parse(os.Args[2:])
		if *token == "" {
			*token = filepath.Join(filepath.Dir(*db), "token")
		}
		err = serve(ctx, *listen, *db, *token)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		log.Fatal(err)
	}
}

func serve(ctx context.Context, listen, db, tokenFile string) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var up *replicate.Updater
	token, err := os.ReadFile(tokenFile)
	switch {
	case err == nil:
		if up, err = replicate.Open(ctx, db, strings.TrimSpace(string(token))); err != nil {
			return fmt.Errorf("%s: %w", db, err)
		}
		defer up.Close()
	case errors.Is(err, os.ErrNotExist):
		log.Printf("no weekly updates: there is no token in %s", tokenFile)
	default:
		return err
	}
	s, err := ws.Open(ctx, db)
	if err != nil {
		return err
	}
	defer s.Close()
	if up != nil {
		var updates sync.WaitGroup
		updates.Go(func() { up.Run(ctx, s.Reload) })
		defer updates.Wait()
		defer stop()
	}
	srv := &http.Server{Addr: listen, Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(c)
	}()
	log.Printf("listening on http://%s", listen)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
