package main

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/fs/config/configfile"
	bolt "go.etcd.io/bbolt"

	"github.com/fbattke-de/s3gallery-index/index"
)

// Screen-sized pictures are taken over from single files, merged when packs are small,
// and stay readable throughout.
func TestPreviewPacks(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("RCLONE_CONFIG", filepath.Join(dir, "none"))
	configfile.Install()
	lib := filepath.Join(dir, "lib")
	out := filepath.Join(lib, index.FolderName)
	_ = os.MkdirAll(lib, 0o755)
	noise := image.NewRGBA(image.Rect(0, 0, 900, 600))
	_, _ = rand.New(rand.NewSource(1)).Read(noise.Pix)
	write := func(name string, q int) {
		var b bytes.Buffer
		_ = jpeg.Encode(&b, noise, &jpeg.Options{Quality: q})
		if err := os.WriteFile(filepath.Join(lib, name), b.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	newApp := func() *app {
		return &app{library: lib, dest: out, thumbPx: 100, previewPx: 300, previewOver: 1000, memory: newMemory(1024 * mb)}
	}
	check := func(photos, packs int) *index.Index {
		t.Helper()
		if err := newApp().run(context.Background(), filepath.Join(dir, "cache"), "", 2, time.Hour, false); err != nil {
			t.Fatal(err)
		}
		names, _ := filepath.Glob(filepath.Join(out, "index-*"))
		var ix *index.Index
		newest := time.Time{}
		for _, n := range names {
			if st, _ := os.Stat(n); st.ModTime().After(newest) {
				f, _ := os.Open(n)
				var err error
				if ix, err = index.Read(f); err != nil {
					t.Fatal(err)
				}
				_ = f.Close()
				newest = st.ModTime()
			}
		}
		if len(ix.Items) != photos || len(ix.PreviewPacks) != packs {
			t.Fatalf("%d photos in %d packs, want %d in %d", len(ix.Items), len(ix.PreviewPacks), photos, packs)
		}
		for _, it := range ix.Items {
			b, err := os.ReadFile(filepath.Join(out, ix.PreviewPacks[it.PreviewPack].Name))
			if err != nil {
				t.Fatal(err)
			}
			c, err := jpeg.DecodeConfig(bytes.NewReader(b[it.PreviewOff:][:it.PreviewLen]))
			if err != nil || c.Width != 300 {
				t.Errorf("%s: %v %v", it.Name, c, err)
			}
		}
		return ix
	}
	write("a.jpg", 90)
	write("b.jpg", 91)
	first := check(2, 1)
	write("c.jpg", 92)
	if second := check(3, 1); second.PreviewPacks[0].Name == first.PreviewPacks[0].Name {
		t.Error("the small pack was not merged")
	}
	if third := check(3, 1); len(third.Items) != 3 {
		t.Error("nothing should have changed")
	}

	// state of an older version: a single, larger file
	a := newApp()
	big, _ := encode(noise, 80, nil)
	legacy := filepath.Join(out, "previews", "ab", "ab12.jpg")
	_ = os.MkdirAll(filepath.Dir(legacy), 0o755)
	if err := os.WriteFile(legacy, big, 0o644); err != nil {
		t.Fatal(err)
	}
	withDB(t, a, filepath.Join(dir, "cache"), func() {
		r := a.record("a.jpg")
		r.Preview, r.PrevPack, r.PreviewSet = "ab12", "", "100/2048/1000"
		r.Taken = 1234567890000 // would be lost if the original was processed again
		if err := a.store([]pending{{"a.jpg", r, nil}}); err != nil {
			t.Fatal(err)
		}
	})
	ix := check(3, 1)
	if ix.Items[2].Name != "a.jpg" || ix.Items[2].Taken != 1234567890000 {
		t.Errorf("not taken over: %+v", ix.Items[2])
	}
	if _, err := os.Stat(filepath.Dir(legacy)); err == nil {
		t.Error("the single file is still there")
	}
}

func withDB(t *testing.T, a *app, cache string, f func()) {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(cache, "*.db"))
	db, err := bolt.Open(files[0], 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	a.db = db
	f()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}
