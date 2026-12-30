// Package fetch downloads the newest MusicBrainz dumps.
package fetch

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"mb-server/internal/importer"
)

// Service is where the full exports are.
const Service = "https://data.metabrainz.org/pub/musicbrainz/data/fullexport/"

// DatabaseSpace is what building a database takes, next to the downloads.
const DatabaseSpace = 32 << 30

const stalled = time.Minute // without any data, before asking again

var (
	pause = 10 * time.Second // before asking again
	tries = 30               // in a row without getting any data

	version = regexp.MustCompile(`^\d{8}-\d{6}$`)
	client  = &http.Client{}
)

// Latest downloads the newest dumps below dir and returns the directory they
// are in. What an earlier call left there is continued. progress is told how
// much there is so far.
func Latest(ctx context.Context, service, dir string, space int64, progress func(done, total int64)) (string, error) {
	b, err := small(ctx, service+"LATEST")
	if err != nil {
		return "", err
	}
	v := strings.TrimSpace(string(b))
	if !version.MatchString(v) {
		return "", fmt.Errorf("unexpected newest export %q", v)
	}
	into := filepath.Join(dir, v)
	old, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	for _, e := range old { // an export no longer offered cannot be continued
		if version.MatchString(e.Name()) && e.Name() != v {
			if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
				return "", err
			}
		}
	}
	if err := os.MkdirAll(into, 0o755); err != nil {
		return "", err
	}
	manifest, err := small(ctx, service+v+"/SHA256SUMS")
	if err != nil {
		return "", err
	}
	sums := map[string]string{}
	for line := range strings.Lines(string(manifest)) {
		if f := strings.Fields(line); len(f) == 2 {
			sums[strings.TrimPrefix(f[1], "*")] = strings.ToLower(f[0])
		}
	}

	// The smallest one first: it tells whether we can use this export at all.
	files := []string{importer.CoverArt}
	for _, name := range importer.Archives {
		if name != importer.CoverArt {
			files = append(files, name)
		}
	}
	var done, total int64
	for _, name := range files {
		if len(sums[name]) != sha256.Size*2 {
			return "", fmt.Errorf("no checksum for %s", name)
		}
		n, err := size(ctx, service+v+"/"+name)
		if err != nil {
			return "", err
		}
		total += n
		done += have(filepath.Join(into, name)) + have(filepath.Join(into, name+".part"))
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(into, &fs); err != nil {
		return "", err
	}
	if free, need := int64(fs.Bavail)*int64(fs.Bsize), total-done+space; free < need {
		return "", fmt.Errorf("not enough space in %s: it takes %d GB, and %d GB are free", dir, need>>30+1, free>>30)
	}
	done = 0
	for _, name := range files {
		path := filepath.Join(into, name)
		if have(path) == 0 {
			if err := file(ctx, service+v+"/"+name, path+".part", func(n int64) { progress(done+n, total) }); err != nil {
				return "", fmt.Errorf("%s: %w", name, err)
			}
			if err := verify(path+".part", sums[name]); err != nil {
				os.Remove(path + ".part")
				return "", fmt.Errorf("%s: %w", name, err)
			}
			if err := os.Rename(path+".part", path); err != nil {
				return "", err
			}
		}
		done += have(path)
		progress(done, total)
		if name == importer.CoverArt {
			if err := importer.CheckSchema(path); err != nil {
				return "", err
			}
		}
	}
	return into, nil
}

func have(path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return st.Size()
}

// file downloads url to path, going on where it was after an interruption.
func file(ctx context.Context, url, path string, progress func(int64)) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	at, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	for failed := 0; ; {
		before := at
		complete, err := part(ctx, url, f, &at, progress)
		if complete {
			return f.Close()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.As(err, new(*os.PathError)) { // the disk, not the network
			return err
		}
		if failed++; at > before {
			failed = 0
		}
		if failed >= tries {
			return err
		}
		log.Printf("download interrupted, going on in %s: %v", pause, err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pause):
		}
	}
}

func part(ctx context.Context, url string, f *os.File, at *int64, progress func(int64)) (complete bool, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	watch := time.AfterFunc(stalled, cancel)
	defer watch.Stop()
	req, err := request(ctx, http.MethodGet, url)
	if err != nil {
		return false, err
	}
	if *at > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", *at))
	}
	res, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusPartialContent && strings.HasPrefix(res.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-", *at)):
	case res.StatusCode == http.StatusRequestedRangeNotSatisfiable && res.Header.Get("Content-Range") == fmt.Sprintf("bytes */%d", *at):
		return true, nil // all there already
	case res.StatusCode == http.StatusOK, res.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		if err := f.Truncate(0); err != nil {
			return false, err
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return false, err
		}
		*at = 0
		if res.StatusCode != http.StatusOK {
			return false, errors.New("what was there did not fit")
		}
	default:
		return false, fmt.Errorf("the server answered %s", res.Status)
	}
	buf := make([]byte, 1<<20)
	for {
		n, err := res.Body.Read(buf)
		if n > 0 {
			watch.Reset(stalled)
			if _, err := f.Write(buf[:n]); err != nil {
				return false, err
			}
			*at += int64(n)
			progress(*at)
		}
		if err == io.EOF {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
}

func verify(path, sum string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, bufio.NewReaderSize(f, 1<<20)); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != sum {
		return errors.New("the download is damaged: its checksum is wrong")
	}
	return nil
}

func request(ctx context.Context, method, url string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err == nil {
		req.Header.Set("User-Agent", "mb-server")
	}
	return req, err
}

func small(ctx context.Context, url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, stalled)
	defer cancel()
	req, err := request(ctx, http.MethodGet, url)
	if err != nil {
		return nil, err
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: the server answered %s", url, res.Status)
	}
	return io.ReadAll(io.LimitReader(res.Body, 1<<20))
}

func size(ctx context.Context, url string) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, stalled)
	defer cancel()
	req, err := request(ctx, http.MethodHead, url)
	if err != nil {
		return 0, err
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK || res.ContentLength <= 0 {
		return 0, fmt.Errorf("%s: the server answered %s", url, res.Status)
	}
	return res.ContentLength, nil
}
