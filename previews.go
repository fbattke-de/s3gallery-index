package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"fmt"
	"image"
	"io"
	"log"
	"strings"
	"sync"

	bolt "go.etcd.io/bbolt"

	"github.com/fbattke-de/s3gallery-index/index"
)

const (
	previewPackSize = 32 * mb
	// smaller packs are merged, so daily runs don't leave hundreds of tiny ones
	previewPackMin = previewPackSize / 4
)

// previewWriter collects screen-sized pictures into packs. The records of the photos are
// stored together with their pack, so an aborted run never refers to a pack that isn't there.
type previewWriter struct {
	a       *app
	mu      sync.Mutex
	buf     bytes.Buffer
	pending []pending
}

type pending struct {
	path  string
	rec   *record
	thumb []byte
}

// save stores a processed file. Without a thumb the existing one is kept.
func (w *previewWriter) save(ctx context.Context, path string, rec *record, thumb, preview []byte) error {
	if len(preview) == 0 {
		return w.a.store([]pending{{path, rec, thumb}})
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	rec.PrevOff, rec.PrevLen = uint32(w.buf.Len()), uint32(len(preview))
	w.buf.Write(preview)
	w.pending = append(w.pending, pending{path, rec, thumb})
	if w.buf.Len() < previewPackSize {
		return nil
	}
	return w.seal(ctx)
}

func (w *previewWriter) flush(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.seal(ctx)
}

func (w *previewWriter) seal(ctx context.Context) error {
	if len(w.pending) == 0 {
		return nil
	}
	sum := sha256.Sum256(w.buf.Bytes())
	name := "previews/" + hex.EncodeToString(sum[:8]) + ".pack"
	batch := w.pending
	w.pending = nil
	defer w.buf.Reset()
	if err := w.a.put(ctx, name, w.buf.Bytes()); err != nil {
		return fmt.Errorf("%d photos are left for the next run: %w", len(batch), err)
	}
	for _, p := range batch {
		p.rec.PrevPack = name
	}
	return w.a.store(batch)
}

func (a *app) store(batch []pending) error {
	return a.db.Batch(func(tx *bolt.Tx) error {
		for _, p := range batch {
			var buf bytes.Buffer
			if err := gob.NewEncoder(&buf).Encode(p.rec); err != nil {
				return err
			}
			if err := tx.Bucket(filesBucket).Put([]byte(p.path), buf.Bytes()); err != nil {
				return err
			}
			if p.thumb == nil {
				continue
			}
			if err := tx.Bucket(thumbsBucket).Put([]byte(p.path), p.thumb); err != nil {
				return err
			}
		}
		return nil
	})
}

func (a *app) record(path string) (r *record) {
	_ = a.db.View(func(tx *bolt.Tx) error {
		r = getRecord(tx, path)
		return nil
	})
	return r
}

func (a *app) read(ctx context.Context, name string) ([]byte, error) {
	o, err := a.out.NewObject(ctx, name)
	if err != nil {
		return nil, err
	}
	r, err := o.Open(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	return io.ReadAll(r)
}

// upgrade avoids processing a photo again whose screen-sized version was made with other
// settings. It returns false when the original is needed.
func (a *app) upgrade(ctx context.Context, f *file) bool {
	r := a.record(f.path)
	if r == nil || r.Size != f.size || r.RemoteTime != f.mtime || r.Failed != "" || r.PreviewSet == a.previewSet() ||
		!strings.HasPrefix(r.PreviewSet, fmt.Sprintf("%d/", a.thumbPx)) {
		return false
	}
	rec := *r
	rec.PreviewSet, rec.Preview = a.previewSet(), ""
	if r.Preview == "" {
		t := types[ext(f.path)]
		neverHasOne := t == index.TypeVideo || t == index.TypeGIF || phoneCanOpen(ext(f.path)) && f.size <= a.previewOver
		return neverHasOne && r.PrevPack == "" && a.store([]pending{{f.path, &rec, nil}}) == nil
	}
	data, err := a.read(ctx, legacyPreview(r.Preview))
	if err != nil {
		return false
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil || max(img.Bounds().Dx(), img.Bounds().Dy()) < min(a.previewPx, int(max(r.W, r.H))) {
		return false
	}
	preview, err := encode(shrink(img, a.previewPx), previewQuality, iccProfile(data))
	return err == nil && a.previews.save(ctx, f.path, &rec, nil, preview) == nil
}

// legacyPreview is where screen-sized versions were before there were packs.
func legacyPreview(key string) string { return "previews/" + key[:2] + "/" + key + ".jpg" }

func isLegacyPreview(name string) bool {
	return strings.HasPrefix(name, "previews/") && strings.HasSuffix(name, ".jpg")
}

// previewNeeds is how long every preview pack has to be at least, for the photos that refer to it.
type previewNeeds map[string]int64

func (n previewNeeds) add(r *record) {
	if r != nil && r.PrevPack != "" {
		n[r.PrevPack] = max(n[r.PrevPack], int64(r.PrevOff)+int64(r.PrevLen), 1)
	}
}

// complete tells whether a pack is there and not cut off. No pack at all is fine, too.
func (n previewNeeds) complete(pack string, existing map[string]int64) bool {
	return pack == "" || existing[pack] >= n[pack]
}

// mergePreviews rewrites packs of which little is left, be it because they were small
// from the start or because photos were changed or deleted.
func (a *app) mergePreviews(ctx context.Context, existing map[string]int64) error {
	live := map[string]int64{}
	needs := previewNeeds{}
	users := map[string][]string{}
	if err := a.db.View(func(tx *bolt.Tx) error {
		for _, f := range a.files {
			if ctx.Err() != nil {
				return errStopped
			}
			if r := getRecord(tx, f.path); r != nil && r.PrevPack != "" {
				needs.add(r)
				live[r.PrevPack] += int64(r.PrevLen)
				users[r.PrevPack] = append(users[r.PrevPack], f.path)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	var small []string
	wasted := false
	for name, n := range live {
		// a damaged one is left here if its photos could not be processed; the next run tries again
		if n < previewPackMin && needs.complete(name, existing) {
			small = append(small, name)
			wasted = wasted || n < existing[name]/2
		}
	}
	if len(small) < 2 && !wasted {
		return nil
	}
	for _, name := range small {
		if ctx.Err() != nil {
			return errStopped
		}
		data, err := a.read(ctx, name)
		if err != nil {
			return err
		}
		for _, path := range users[name] {
			r := a.record(path)
			if end := uint64(r.PrevOff) + uint64(r.PrevLen); end > uint64(len(data)) {
				return fmt.Errorf("%s is damaged, please delete it and start again", name)
			}
			if err := a.previews.save(ctx, path, r, nil, data[r.PrevOff:][:r.PrevLen]); err != nil {
				return err
			}
		}
	}
	return a.previews.flush(ctx)
}

// removeLegacy deletes single screen-sized files as soon as no photo needs them any more.
func (a *app) removeLegacy(ctx context.Context, existing map[string]int64) error {
	needed := map[string]bool{}
	if err := a.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(filesBucket).ForEach(func(k, _ []byte) error {
			if ctx.Err() != nil {
				return errStopped
			}
			if r := getRecord(tx, string(k)); r != nil && r.Preview != "" {
				needed[legacyPreview(r.Preview)] = true
			}
			return nil
		})
	}); err != nil {
		return err
	}
	dirs := map[string]bool{}
	n := 0
	for name := range existing {
		if !isLegacyPreview(name) || needed[name] {
			continue
		}
		if ctx.Err() != nil {
			return errStopped
		}
		o, err := a.out.NewObject(ctx, name)
		if err == nil {
			err = o.Remove(ctx)
		}
		if err != nil {
			return err
		}
		delete(existing, name)
		dirs[name[:strings.LastIndexByte(name, '/')]] = true
		n++
	}
	for d := range dirs {
		_ = a.out.Rmdir(ctx, d) // fails when something is left in it
	}
	if n > 0 {
		log.Printf("Replaced %d single files with packs", n)
	}
	return nil
}
