package main

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestStopWhileOpening(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	db, err := bolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	// waits for the lock, which is as impossible to interrupt as reading a large file
	if _, err := openCache(ctx, path, &progress{}); !errors.Is(err, errStopped) || time.Since(start) > time.Second {
		t.Errorf("%v after %s", err, time.Since(start))
	}
}
