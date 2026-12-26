package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs/config/configfile"

	"github.com/fbattke-de/s3gallery-index/index"
)

// countdown is cancelled at the n-th time that somebody asks for it.
type countdown struct {
	context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	left   int
}

func (c *countdown) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.left--; c.left <= 0 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestStopAnywhere(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("RCLONE_CONFIG", filepath.Join(dir, "none"))
	configfile.Install()
	lib, cache := filepath.Join(dir, "lib"), filepath.Join(dir, "cache")
	noise := image.NewRGBA(image.Rect(0, 0, 300, 200))
	_, _ = rand.New(rand.NewSource(1)).Read(noise.Pix)
	for i := range 6 {
		p := filepath.Join(lib, fmt.Sprintf("%d/%d.jpg", i%2, i))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		var b bytes.Buffer
		_ = jpeg.Encode(&b, noise, &jpeg.Options{Quality: 60 + i})
		if err := os.WriteFile(p, b.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		day := time.Date(2020, time.Month(1+i), 1, 12, 0, 0, 0, time.UTC)
		_ = os.Chtimes(p, day, day)
	}
	run := func(ctx context.Context) error {
		a := &app{library: lib, dest: filepath.Join(lib, index.FolderName), thumbPx: 50, previewPx: 100, previewOver: 1000, memory: newMemory(1024 * mb)}
		return a.run(ctx, cache, "", 2, time.Hour, false)
	}
	// Pictures get into packs in random order, so names of packs and index may differ.
	content := func() string {
		dest := filepath.Join(lib, index.FolderName)
		var m index.Manifest
		b, _ := os.ReadFile(filepath.Join(dest, index.ManifestName))
		_ = json.Unmarshal(b, &m)
		b, _ = os.ReadFile(filepath.Join(dest, m.Index))
		ix, err := index.Read(bytes.NewReader(b))
		if err != nil {
			return err.Error()
		}
		part := func(pack string, off, n uint32) string {
			b, _ := os.ReadFile(filepath.Join(dest, pack))
			if n == 0 || uint64(off)+uint64(n) > uint64(len(b)) {
				return "missing"
			}
			sum := sha256.Sum256(b[off:][:n])
			return hex.EncodeToString(sum[:4])
		}
		s := ""
		for _, it := range ix.Items {
			s += fmt.Sprintln(ix.Dirs[it.Dir], it.Name, it.Size, it.Modified, it.Taken, it.W, it.H,
				part(ix.Packs[it.Pack].Name, it.Off, it.Len), part(ix.PreviewPacks[it.PreviewPack].Name, it.PreviewOff, it.PreviewLen))
		}
		return s
	}
	if err := run(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := content()
	if strings.Count(want, "\n") != 6 || strings.Contains(want, "missing") {
		t.Fatal(want)
	}
	for _, lost := range []string{"cache", "index", "both", "nothing"} {
		stopped := 0
		for n := 1; ; n += 1 + n/12 {
			if lost == "cache" || lost == "both" {
				_ = os.RemoveAll(cache)
			}
			if lost == "index" || lost == "both" {
				_ = os.RemoveAll(filepath.Join(lib, index.FolderName))
			}
			inner, cancel := context.WithCancel(context.Background())
			err := run(&countdown{Context: inner, cancel: cancel, left: n})
			cancel()
			if err == nil {
				break
			}
			if !errors.Is(err, errStopped) && !errors.Is(err, context.Canceled) {
				t.Fatalf("%s lost, stop %d: %v", lost, n, err)
			}
			stopped++
			if err := run(context.Background()); err != nil {
				t.Fatalf("%s lost, after stop %d: %v", lost, n, err)
			}
			if got := content(); got != want {
				t.Fatalf("%s lost, after stop %d: got\n%swant\n%s", lost, n, got, want)
			}
		}
		if stopped < 5 {
			t.Errorf("%s lost: only stopped %d times", lost, stopped)
		}
	}
}
