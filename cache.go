package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"time"

	bolt "go.etcd.io/bbolt"
)

var errStopped = errors.New("stopped. The next run continues here")

// openCache opens the database. bbolt itself neither shows progress nor can be interrupted.
func openCache(ctx context.Context, path string, p *progress) (*bolt.DB, error) {
	if st, err := os.Stat(path); err == nil {
		p.phase("Opening the cache, "+size(st.Size()), "", 0)
		readAhead(ctx, path, st.Size())
	}
	type result struct {
		db  *bolt.DB
		err error
	}
	opened := make(chan result, 1)
	go func() {
		// Without the list of free pages in the file, bbolt has to read the whole file, page by page.
		// Files of older versions have none, it is added on the first opening.
		db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 2 * time.Second, FreelistType: bolt.FreelistMapType})
		opened <- result{db, err}
	}()
	slow := time.After(5 * time.Second)
	for {
		select {
		case r := <-opened:
			if r.err != nil {
				return nil, fmt.Errorf("cache (is another run active?): %w", r.err)
			}
			return r.db, nil
		case <-slow:
			log.Print("The cache has to be read completely once, this can take a few minutes. The next start is faster.")
		case <-ctx.Done():
			// don't keep the file locked if the program goes on
			go func() {
				if r := <-opened; r.err == nil {
					_ = r.db.Close()
				}
			}()
			return nil, errStopped
		}
	}
}

// readAhead brings the file into the memory of the system. Reading everything in one go is
// many times faster than bbolt's single pages. Skipped when the file is too large for that.
func readAhead(ctx context.Context, path string, size int64) {
	if size > availableMemory()/2 {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, 4*mb)
	for ctx.Err() == nil {
		if _, err := io.ReadFull(f, buf); err != nil {
			return
		}
	}
}
