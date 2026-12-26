package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/jpeg"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/fs/config/configfile"

	"github.com/fbattke-de/s3gallery-index/index"
)

// Neither moving photos nor losing the cache may cost anything. The photos are replaced
// by garbage of the same size and time, so processing one again would fail.
func TestTakeOver(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("RCLONE_CONFIG", filepath.Join(dir, "none"))
	configfile.Install()
	lib, cache := filepath.Join(dir, "lib"), filepath.Join(dir, "cache")
	noise := image.NewRGBA(image.Rect(0, 0, 900, 600))
	_, _ = rand.New(rand.NewSource(1)).Read(noise.Pix)
	day := time.Date(2020, 5, 1, 12, 0, 0, 0, time.UTC)
	for i, name := range []string{"a/1.jpg", "a/2.jpg", "b/3.jpg"} {
		p := filepath.Join(lib, name)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		var b bytes.Buffer
		_ = jpeg.Encode(&b, noise, &jpeg.Options{Quality: 80 + i})
		if err := os.WriteFile(p, b.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, day, day.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	run := func(library string) index.Manifest {
		t.Helper()
		a := &app{library: library, dest: join(library, index.FolderName), thumbPx: 100, previewPx: 300, previewOver: 1000, memory: newMemory(1024 * mb)}
		if err := a.run(context.Background(), cache, "", 2, time.Hour, false); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(lib, index.FolderName, index.ManifestName))
		if err != nil {
			t.Fatal(err)
		}
		var m index.Manifest
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	thumbs := func(m index.Manifest) (names []string) {
		f, err := os.Open(filepath.Join(lib, index.FolderName, m.Index))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		ix, err := index.Read(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range ix.Items {
			if it.Len > 0 && it.PreviewLen > 0 {
				names = append(names, ix.Dirs[it.Dir]+"/"+it.Name)
			}
		}
		return names
	}
	first := run(lib)
	if n := thumbs(first); len(n) != 3 {
		t.Fatal(n)
	}
	for _, name := range []string{"a/1.jpg", "a/2.jpg", "b/3.jpg"} {
		p := filepath.Join(lib, name)
		st, _ := os.Stat(p)
		_ = os.WriteFile(p, make([]byte, st.Size()), 0o644)
		_ = os.Chtimes(p, day, st.ModTime())
	}

	t.Chdir(dir)
	if m := run("lib"); m.Index != first.Index {
		t.Error("a relative path is the same library")
	}
	if dbs, _ := filepath.Glob(filepath.Join(cache, "*.db")); len(dbs) != 1 {
		t.Errorf("databases: %q", dbs)
	}

	if err := os.RemoveAll(cache); err != nil {
		t.Fatal(err)
	}
	if m := run(lib); m.Index != first.Index {
		t.Errorf("not restored: %v", thumbs(m))
	}

	if err := os.Rename(filepath.Join(lib, "a"), filepath.Join(lib, "c")); err != nil {
		t.Fatal(err)
	}
	if n := thumbs(run(lib)); len(n) != 3 || n[2] != "c/1.jpg" {
		t.Errorf("after moving: %q", n)
	}
}

func TestAdoptDatabase(t *testing.T) {
	dir := t.TempDir()
	old, path := databasePath(dir, "lib/", "x"), databasePath(dir, "/lib", "x")
	if err := os.WriteFile(old, []byte("db"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := adoptDatabase(dir, "lib/", "x", path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Error(err)
	}
}
