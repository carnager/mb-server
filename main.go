// mb-server is a small, read-only MusicBrainz API server backed by one SQLite
// file.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"mb-server/internal/daemon"
	"mb-server/internal/importer"
)

const usage = `Usage:
  mb-server serve  [-listen 127.0.0.1:5000] [-db data/mb.db] [-token data/token]   answer API requests
  mb-server import [-dumps data/dumps] [-db data/mb.db]   build the database from dump files you have

Without a database, serve first downloads the newest data (9 GB) and builds one.
With a MetaBrainz access token in the token file it brings the data up to date
every week; without one it downloads everything anew every four weeks.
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
	if err := os.MkdirAll(filepath.Dir(db), 0o755); err != nil {
		return err
	}
	d, err := daemon.Open(ctx, db, tokenFile)
	if err != nil {
		return err
	}
	defer d.Close()
	l, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	log.Printf("listening on http://%s", listen)
	var running sync.WaitGroup
	defer running.Wait()
	defer stop()
	running.Go(func() { d.Run(ctx) })
	srv := &http.Server{Handler: d, ReadHeaderTimeout: 10 * time.Second}
	running.Go(func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(c)
	})
	if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
