package main

import (
	"context"
	"errors"
	"log"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
)

// unfinished is the end of the names of files that are still being written into the index folder.
const unfinished = ".tmp"

// staging writes files of a local index folder under another name first, so that a file with
// its final name is always complete, even if the program is killed or the power fails.
type staging struct {
	// dir is in the cache, so nothing unfinished gets uploaded with the library
	dir string
	// inPlace: dir is on another disk, from where files cannot be renamed into the index folder
	inPlace atomic.Bool
}

func (s *staging) write(target string, data []byte) error {
	folder := filepath.Dir(target)
	if err := os.MkdirAll(folder, 0o777); err != nil {
		return err
	}
	if s.dir != "" && !s.inPlace.Load() {
		err := replace(filepath.Join(s.dir, filepath.Base(target)+unfinished), target, data)
		if !errors.Is(err, syscall.EXDEV) {
			return err
		}
		s.inPlace.Store(true)
	}
	return replace(target+unfinished, target, data)
}

// replace writes data to tmp and renames that to target.
func replace(tmp, target string, data []byte) (err error) {
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()
	_, err = f.Write(data)
	if err == nil {
		// else the new name can be on the disk before the content
		if err = f.Sync(); errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) {
			err = nil // some network drives cannot do that
		}
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err = os.Rename(tmp, target); err != nil {
		return err
	}
	// The order matters: packs, then the index, then the manifest. Not all file systems can do
	// this for folders, and the file itself is complete anyway.
	if d, e := os.Open(filepath.Dir(target)); e == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// isUnfinished recognizes what a killed run left behind in the index folder.
func isUnfinished(name string) bool {
	final, ok := strings.CutSuffix(name, unfinished)
	return ok && ours(final)
}

func (a *app) removeUnfinished(ctx context.Context, existing map[string]int64) {
	for name := range existing {
		if !isUnfinished(name) {
			continue
		}
		o, err := a.out.NewObject(ctx, name)
		if err == nil {
			err = o.Remove(ctx)
		}
		if err != nil {
			log.Printf("could not delete unfinished %s: %v", path.Base(name), err)
			continue
		}
		delete(existing, name)
	}
}
