package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/rclone/rclone/fs"
	bolt "go.etcd.io/bbolt"

	"github.com/fbattke-de/s3gallery-index/index"
)

// canonical makes sure that different ways to write a local path mean the same library.
func canonical(path string) string {
	if strings.Contains(path, ":") {
		return path // a remote
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	// the index folder may not exist yet, so only its parents can be resolved
	rest := ""
	for p := abs; ; p = filepath.Dir(p) {
		if real, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(real, rest)
		}
		if p == filepath.Dir(p) {
			return abs
		}
		rest = filepath.Join(filepath.Base(p), rest)
	}
}

func databasePath(cache, library, dest string) string {
	sum := sha256.Sum256([]byte(library + "\n" + dest))
	return filepath.Join(cache, hex.EncodeToString(sum[:6])+".db")
}

// adoptDatabase renames a database of an older version, which used the path as it was typed.
func adoptDatabase(cache, library, dest, path string) error {
	old := databasePath(cache, library, dest)
	if old == path {
		return nil
	}
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	err := os.Rename(old, path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

type fingerprint struct {
	size, mtime int64
	ext         string
}

// takeOver finds photos that are new under their path but not really new: they were
// moved or renamed, or the cache is lost and the index folder still knows them.
func (a *app) takeOver(ctx context.Context) error {
	var missing []*file
	known := map[fingerprint][]string{}
	if err := a.db.View(func(tx *bolt.Tx) error {
		for _, f := range a.files {
			if ctx.Err() != nil {
				return errStopped
			}
			if r := getRecord(tx, f.path); r == nil || r.Size != f.size || r.RemoteTime != f.mtime {
				missing = append(missing, f)
			}
		}
		if len(missing) == 0 {
			return nil
		}
		return tx.Bucket(filesBucket).ForEach(func(k, _ []byte) error {
			if ctx.Err() != nil {
				return errStopped
			}
			if r := getRecord(tx, string(k)); r != nil && r.Failed == "" {
				p := string(k)
				fp := fingerprint{r.Size, r.RemoteTime, ext(p)}
				known[fp] = append(known[fp], p)
			}
			return nil
		})
	}); err != nil || len(missing) == 0 {
		return err
	}

	present := make(map[string]bool, len(a.files))
	for _, f := range a.files {
		present[f.path] = true
	}
	var left []*file
	var batch []pending
	for i, f := range missing {
		if ctx.Err() != nil {
			return errStopped
		}
		if from := pick(known[fingerprint{f.size, f.mtime, ext(f.path)}], f.path); from == "" {
			left = append(left, f)
		} else if err := a.db.View(func(tx *bolt.Tx) error {
			batch = append(batch, pending{f.path, getRecord(tx, from), bytes.Clone(tx.Bucket(thumbsBucket).Get([]byte(from)))})
			if present[from] {
				a.summary.copied++
			} else {
				a.summary.moved++
			}
			return nil
		}); err != nil {
			return err
		}
		if len(batch) == perPack || i == len(missing)-1 {
			if err := a.store(batch); err != nil {
				return err
			}
			batch = nil
		}
	}
	if len(left) > 0 {
		a.progress.phase("Looking for new photos in the index folder", "", 0)
	}
	restored, err := a.restore(ctx, left)
	a.summary.restored = restored
	if ctx.Err() != nil {
		return errStopped
	}
	if err != nil {
		// nothing is lost, it only takes longer
		log.Printf("Could not read the previous index, processing the photos again: %v", err)
	} else if restored > 0 {
		a.progress.end("took over " + number(restored) + " photos")
	}
	return nil
}

// pick chooses the known path that is the same file. Several files of the same size and
// time need the same name, too.
func pick(paths []string, path string) string {
	if len(paths) == 1 {
		return paths[0]
	}
	found := ""
	for _, p := range paths {
		if filepath.Base(p) == filepath.Base(path) {
			if found != "" {
				return ""
			}
			found = p
		}
	}
	return found
}

func (a *app) readManifest(ctx context.Context) (m index.Manifest, err error) {
	b, err := a.read(ctx, index.ManifestName)
	if errors.Is(err, fs.ErrorObjectNotFound) || errors.Is(err, fs.ErrorDirNotFound) {
		return m, nil
	}
	if err == nil {
		err = json.Unmarshal(b, &m)
	}
	return m, err
}

// restore rebuilds the cache from the published index, its packs and the manifest.
func (a *app) restore(ctx context.Context, files []*file) (int, error) {
	if len(files) == 0 {
		return 0, nil
	}
	m, err := a.readManifest(ctx)
	if err != nil || m.Index == "" || m.Settings == "" {
		return 0, err
	}
	if m.Version != index.Version {
		return 0, fmt.Errorf("it has version %d", m.Version)
	}
	b, err := a.read(ctx, m.Index)
	if err != nil {
		return 0, err
	}
	ix, err := index.Read(bytes.NewReader(b))
	if err != nil {
		return 0, err
	}
	wanted := make(map[string]*file, len(files))
	for _, f := range files {
		wanted[f.path] = f
	}
	byPack := map[int32][]int{}
	for i, it := range ix.Items {
		p := it.Name
		if d := ix.Dirs[it.Dir]; d != "" {
			p = d + "/" + p
		}
		f := wanted[p]
		// without a thumbnail, it is worth another try
		if f != nil && it.Pack >= 0 && it.Len > 0 && it.Size == f.size && (it.Modified == f.mtime || it.Modified == localTime(f)) {
			ix.Items[i].Name = p
			byPack[it.Pack] = append(byPack[it.Pack], i)
		}
	}
	n := 0
	for pack, items := range byPack {
		if ctx.Err() != nil {
			return n, errStopped
		}
		data, err := a.read(ctx, ix.Packs[pack].Name)
		if errors.Is(err, fs.ErrorObjectNotFound) || err == nil && len(data) != int(ix.Packs[pack].Size) {
			log.Printf("%s is missing or damaged. Its photos are processed again.", ix.Packs[pack].Name)
			continue
		}
		if err != nil {
			return n, err
		}
		var batch []pending
		for _, i := range items {
			it := &ix.Items[i]
			if uint64(it.Off)+uint64(it.Len) > uint64(len(data)) {
				return n, fmt.Errorf("%s is damaged", ix.Packs[pack].Name)
			}
			f := wanted[it.Name]
			r := &record{Size: f.size, RemoteTime: f.mtime, FileTime: localTime(f), PreviewSet: m.Settings,
				Meta: Meta{Taken: it.Taken, Lat: it.Lat, Lon: it.Lon, HasGPS: it.Lat != 0 || it.Lon != 0, W: it.W, H: it.H, Duration: it.Duration, Color: it.Color}}
			if it.PreviewPack >= 0 {
				r.PrevPack, r.PrevOff, r.PrevLen = ix.PreviewPacks[it.PreviewPack].Name, it.PreviewOff, it.PreviewLen
			}
			batch = append(batch, pending{it.Name, r, data[it.Off:][:it.Len]})
		}
		if err := a.store(batch); err != nil {
			return n, err
		}
		n += len(batch)
	}
	return n, nil
}

// localTime is 0 without a local copy.
func localTime(f *file) int64 {
	if f.local != "" {
		if st, err := os.Stat(f.local); err == nil {
			return st.ModTime().UnixMilli()
		}
	}
	return 0
}
