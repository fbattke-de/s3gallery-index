package main

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	bolt "go.etcd.io/bbolt"

	"github.com/fbattke-de/s3gallery-index/index"
)

func TestContentOf(t *testing.T) {
	packets := func(size, sync int) string {
		b := bytes.Repeat([]byte{0x55}, 8*size)
		for i := sync; i < len(b); i += size {
			b[i] = 0x47
		}
		return string(b)
	}
	bmp := "BM\x00\x10\x00\x00\x00\x00\x00\x00\x36\x00\x00\x00\x28\x00\x00\x00\x01"
	for _, c := range []struct{ name, head, want string }{
		{"jpeg", "\xff\xd8\xff\xe1xx", contentMedia},
		{"png", "\x89PNG\r\n\x1a\n", contentMedia},
		{"gif", "GIF89a", contentMedia},
		{"webp", "RIFF\x10\x00\x00\x00WEBPVP8 ", contentMedia},
		{"avi", "RIFF\x10\x00\x00\x00AVI LIST", contentMedia},
		{"bmp", bmp, contentMedia},
		{"tiff", "II*\x00\x08\x00\x00\x00", contentMedia},
		{"tiff, big endian", "MM\x00*\x00\x00\x00\x08", contentMedia},
		{"rw2", "IIU\x00\x18\x00\x00\x00", contentMedia},
		{"orf", "IIRO\x08\x00\x00\x00", contentMedia},
		{"raf", "FUJIFILMCCD-RAW 0201", contentMedia},
		{"heic", "\x00\x00\x00\x18ftypheic", contentMedia},
		{"cr3", "\x00\x00\x00\x18ftypcrx ", contentMedia},
		{"3gp", "\x00\x00\x00\x18ftyp3gp5", contentMedia},
		{"mov without ftyp", "\x00\x00\x00\x08wide\x00\x10\x00\x00mdat", contentMedia},
		{"mov starting with mdat", "\x7f\x10\x00\x00mdat", contentMedia},
		{"mov, 64 bit size", "\x00\x00\x00\x01mdat\x00\x00\x00\x01", contentMedia},
		{"mkv", "\x1a\x45\xdf\xa3\x01", contentMedia},
		{"wmv", "\x30\x26\xb2\x75\x8e\x66\xcf\x11\xa6", contentMedia},
		{"flv", "FLV\x01\x05", contentMedia},
		{"mpeg-1", "\x00\x00\x01\xba\x21\x00", contentMedia},
		{"mpeg-2 after some zeros", strings.Repeat("\x00", 2048) + "\x00\x00\x01\xba\x44\x00", contentMedia},
		{"mpeg-ts", packets(188, 0), contentMedia},
		{"mpeg-ts, first packet cut off", packets(188, 100), contentMedia},
		{"m2ts", packets(192, 4), contentMedia},
		{"zeros", strings.Repeat("\x00", 5000), contentZeros},
		{"few zeros", "\x00\x00\x00", contentZeros},
		{"zeros, then data", strings.Repeat("\x00", 512) + "abc", contentZeros},
		{"text", "Hello world, this is a text.\n", contentOther},
		{"text like a bmp", "BMW and other cars are not pictures", contentOther},
		{"text like a mov", "The free world, and more text", contentOther},
		{"text with many G", strings.Repeat("G and more ", 2000), contentOther},
		{"pdf", "%PDF-1.7\n", contentOther},
		{"zip", "PK\x03\x04\x14\x00", contentOther},
		{"wav", "RIFF\x10\x00\x00\x00WAVEfmt ", contentOther},
		{"program", "\x7fELF\x02\x01\x01\x00", contentOther},
	} {
		if got := contentOf([]byte(c.head), 1<<20); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
}

func TestDescribe(t *testing.T) {
	for head, want := range map[string]string{
		"%PDF-1.7": "PDF", "PK\x03\x04": "ZIP", "ID3\x03": "sound", "Grüße\n": "text", "Gr\xc3": "text", "\x7fELF\x01": "7f 45 4c 46 01",
	} {
		if got := describe([]byte(head)); !strings.Contains(got, want) {
			t.Errorf("%q: %s", head, got)
		}
	}
}

// itemsOf returns the paths in the published index.
func itemsOf(t *testing.T, lib string) []string {
	t.Helper()
	a := repairApp(lib)
	ctx := context.Background()
	openOut(t, a)
	return slices.Sorted(maps.Keys(a.published(ctx)))
}

func edit(t *testing.T, cache string, change func(path string, r *record)) {
	t.Helper()
	dbs, _ := filepath.Glob(filepath.Join(cache, "*.db"))
	db, err := bolt.Open(dbs[0], 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	records := map[string]*record{}
	_ = db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(filesBucket).ForEach(func(k, _ []byte) error {
			records[string(k)] = getRecord(tx, string(k))
			return nil
		})
	})
	for path, r := range records {
		change(path, r)
		if err := (&app{db: db}).store([]pending{{path, r, nil}}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLeaveOutOtherFiles(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	dir := t.TempDir()
	lib, _ := noisyLibrary(t, dir, 2)
	cache := filepath.Join(dir, "cache")
	write := func(name string, b []byte) {
		if err := os.WriteFile(filepath.Join(lib, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var z, photo bytes.Buffer
	zw := zip.NewWriter(&z)
	w, _ := zw.Create("notes.txt")
	_, _ = w.Write([]byte("notes"))
	_ = zw.Close()
	pdf := []byte("%PDF-1.4\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj 2 0 obj<</Type/Pages/Kids[3 0 R]/Count 1>>endobj " +
		"3 0 obj<</Type/Page/Parent 2 0 R/MediaBox[0 0 99 99]>>endobj trailer<</Root 1 0 R>>\n%%EOF")
	var others []string
	for _, e := range []string{"jpg", "dng", "mp4"} {
		write("text."+e, []byte(strings.Repeat("This is only a text.\n", 500)))
		write("document."+e, pdf)
		write("archive."+e, z.Bytes())
		others = append(others, "text."+e, "document."+e, "archive."+e)
	}
	_ = jpeg.Encode(&photo, image.NewGray(image.Rect(0, 0, 400, 300)), nil)
	write("cut.jpg", photo.Bytes()[:200])
	video := filepath.Join(dir, "v.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=size=64x48:duration=1", video).CombinedOutput(); err != nil {
		t.Skipf("%s", out)
	}
	b, _ := os.ReadFile(video)
	write("cut.mp4", b[:300])
	write("zeros.jpg", make([]byte, 3000))
	write("later.heic", []byte("\x00\x00\x00\x18ftypheic\x00\x00\x00\x00mif1heic")) // as if its tool was missing

	run := func(retry bool) *summary {
		t.Helper()
		a := repairApp(lib)
		if err := a.run(context.Background(), cache, "", 2, time.Hour, retry); err != nil {
			t.Fatal(err)
		}
		return &a.summary
	}
	left := func(s *summary) []string { return slices.Sorted(maps.Keys(s.leftOut)) }
	failed := []string{"cut.jpg", "cut.mp4", "later.heic", "zeros.jpg"}
	want := append([]string{"IMG_20200101_120000.jpg", "IMG_20200201_120001.jpg"}, failed...)
	slices.Sort(others)
	check := func(what string, s *summary) {
		t.Helper()
		if got := itemsOf(t, lib); !slices.Equal(got, want) {
			t.Errorf("%s: the index has %v", what, got)
		}
		if got := left(s); !slices.Equal(got, others) {
			t.Errorf("%s: left out %v", what, got)
		}
		if got := slices.Sorted(maps.Keys(s.failures)); !slices.Equal(got, failed) {
			t.Errorf("%s: failed %v", what, got)
		}
	}

	s := run(false)
	check("first run", s)
	if s.added != len(want) || !strings.Contains(s.failures["zeros.jpg"], "damaged") || !strings.Contains(s.leftOut["document.jpg"], "PDF") {
		t.Errorf("%d new, %v %v", s.added, s.failures, s.leftOut)
	}
	text := strings.Join(s.lines(len(want)+len(others), filepath.Join(dir, "list")), "\n")
	if !strings.Contains(text, fmt.Sprintf(": %d photos", len(want))) || strings.Contains(text, "unchanged") {
		t.Error(text)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "list-left-out.txt")); strings.Count(string(b), "\n") != len(others) {
		t.Errorf("%s", b)
	}

	files := snapshot(t, filepath.Join(lib, index.FolderName))
	s = run(false)
	check("second run", s)
	if s.finished != 0 || s.writtenFiles != 0 || !maps.Equal(files, snapshot(t, filepath.Join(lib, index.FolderName))) {
		t.Errorf("the second run processed %d files and wrote %d", s.finished, s.writtenFiles)
	}

	s = run(true)
	check("--retry-failed", s)
	if s.finished != len(others)+len(failed) {
		t.Errorf("--retry-failed processed %d files", s.finished)
	}

	// a cache of an older version has the error only
	edit(t, cache, func(_ string, r *record) {
		if r.Failed != "" {
			r.Failed, r.Content = "exit status 1", ""
		}
	})
	s = run(false)
	check("old cache", s)
	if s.finished != 0 {
		t.Errorf("%d files were processed for an old cache", s.finished)
	}

	if err := os.RemoveAll(cache); err != nil {
		t.Fatal(err)
	}
	check("lost cache", run(false))

	// moved, copied and replaced by a real photo
	if err := os.Rename(filepath.Join(lib, "text.dng"), filepath.Join(lib, "moved.dng")); err != nil {
		t.Fatal(err)
	}
	write("copy.mp4", []byte(strings.Repeat("This is only a text.\n", 500)))
	write("archive.jpg", photo.Bytes())
	others = slices.DeleteFunc(append(others, "moved.dng", "copy.mp4"), func(s string) bool { return s == "text.dng" || s == "archive.jpg" })
	slices.Sort(others)
	want = append(want, "archive.jpg")
	slices.Sort(want)
	check("moved", run(false))
}

// Without the first bytes, nothing is decided.
func TestExamineNeedsTheFile(t *testing.T) {
	r := &record{Failed: "broken"}
	(&app{}).examine(context.Background(), &file{path: "a.jpg", size: 100}, filepath.Join(t.TempDir(), "a.jpg"), r)
	if r.Content != "" || r.Failed != "broken" {
		t.Errorf("%+v", r)
	}
	short := filepath.Join(t.TempDir(), "b.jpg")
	_ = os.WriteFile(short, []byte("text"), 0o644)
	(&app{}).examine(context.Background(), &file{path: "b.jpg", size: 100}, short, r)
	if r.Content != "" {
		t.Errorf("%+v", r)
	}
}

func openOut(t *testing.T, a *app) {
	t.Helper()
	var err error
	if a.out, err = fs.NewFs(context.Background(), a.dest); err != nil {
		t.Fatal(err)
	}
}
