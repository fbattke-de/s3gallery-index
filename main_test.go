package main

import (
	"bytes"
	"context"
	"encoding/gob"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configfile"

	"github.com/fbattke-de/s3gallery-index/index"
)

// The tests must not read the rclone configuration of whoever runs them.
func TestMain(m *testing.M) {
	if err := config.SetConfigPath(""); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

func TestRecordKeepsMetadata(t *testing.T) {
	var b bytes.Buffer
	in := record{Size: 5, Meta: Meta{Taken: 42, W: 3, HasGPS: true}}
	if err := gob.NewEncoder(&b).Encode(in); err != nil {
		t.Fatal(err)
	}
	var out record
	if err := gob.NewDecoder(&b).Decode(&out); err != nil || out != in {
		t.Fatalf("%+v %v", out, err)
	}
}

func TestOrientate(t *testing.T) {
	// a 2x1 picture: red left, blue right
	src := image.NewRGBA(image.Rect(0, 0, 2, 1))
	red, blue := color.RGBA{255, 0, 0, 255}, color.RGBA{0, 0, 255, 255}
	src.Set(0, 0, red)
	src.Set(1, 0, blue)
	for o, want := range map[int][3]int{1: {2, 1, 0}, 3: {2, 1, 1}, 6: {1, 2, 0}, 8: {1, 2, 1}} {
		m := orientate(src, o)
		first := red
		if want[2] == 1 {
			first = blue
		}
		if m.Bounds().Dx() != want[0] || m.Bounds().Dy() != want[1] || m.At(0, 0) != color.Color(first) {
			t.Errorf("orientation %d: %v %v", o, m.Bounds(), m.At(0, 0))
		}
	}
}

func TestDateFromName(t *testing.T) {
	for name, want := range map[string]string{
		"IMG_20190412_153012.jpg":              "2019-04-12 15:30:12",
		"IMG-20190412-WA0003.jpg":              "2019-04-12 12:00:00",
		"Screenshot_2021-03-04-05-06-07_x.png": "2021-03-04 05:06:07",
		"DSC01234.JPG":                         "",
		"1920x1080.png":                        "",
		"scan 20191399.jpg":                    "",
		"signal-2022-01-02-030405.jpg":         "2022-01-02 03:04:05",
		"PXL_20230708_091011123.MP.jpg":        "2023-07-08 09:10:11",
	} {
		got := ""
		if ms := dateFromName(name); ms != 0 {
			got = time.UnixMilli(ms).Format("2006-01-02 15:04:05")
		}
		if got != want {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}
}

func TestSeparate(t *testing.T) {
	for _, c := range []struct {
		lib, out string
		want     bool
	}{{"x:Fotos", "x:Foto-Index", true}, {"x:Fotos", "x:Fotos/.s3gallery", true}, {"x:", "x:.s3gallery", true},
		{"x:Fotos", "x:Fotos/Index", false}, {"x:A/", "x:A", false}, {"x:A/B", "x:A", false}, {"x:Fotos", "y:Fotos", true}} {
		if separate(c.lib, c.out) != c.want {
			t.Errorf("%v", c)
		}
	}
}

// A new photo must leave all packs of other months and earlier full packs untouched.
func TestPublishIsIncrementalAndGuarded(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir) // run changes it
	configfile.Install()
	lib, out := filepath.Join(dir, "lib"), filepath.Join(dir, "lib", index.FolderName)
	pic, _ := encode(image.NewRGBA(image.Rect(0, 0, 40, 30)), 80, nil)
	write := func(name string) {
		p := filepath.Join(lib, name)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, pic, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a/Originals/IMG_20190101_100000.jpg")
	write("a/My Software.jpg")
	run := func(dest string) error {
		a := &app{library: lib, dest: dest, exclude: []string{"*Software*"}, thumbPx: 400, previewPx: 2048, previewOver: 1 << 20, memory: newMemory(1024 * mb)}
		return a.run(context.Background(), filepath.Join(dir, "cache"), "", 2, time.Hour, false)
	}
	packs := func() map[string]bool {
		l, _ := filepath.Glob(filepath.Join(out, "packs", "*"))
		m := map[string]bool{}
		for _, p := range l {
			m[p] = true
		}
		return m
	}
	write("a/IMG_20190101_100000.jpg")
	write("a/IMG_20190202_100000.jpg")
	if err := run(out); err != nil {
		t.Fatal(err)
	}
	before := packs()
	write("b/IMG_20190203_100000.jpg")
	if err := run(out); err != nil {
		t.Fatal(err)
	}
	after := packs()
	if len(before) != 2 || len(after) != 3 {
		t.Fatalf("packs before %d, after %d", len(before), len(after))
	}
	names, _ := filepath.Glob(filepath.Join(out, "index-*"))
	newest, newestTime := "", time.Time{}
	for _, n := range names {
		if st, _ := os.Stat(n); st.ModTime().After(newestTime) {
			newest, newestTime = n, st.ModTime()
		}
	}
	f, _ := os.Open(newest)
	defer func() { _ = f.Close() }()
	ix, err := index.Read(f)
	if err != nil || len(ix.Items) != 3 || ix.Items[0].Name != "IMG_20190203_100000.jpg" || ix.Dirs[ix.Items[0].Dir] != "b" {
		t.Fatalf("%v %+v", err, ix)
	}
	for _, it := range ix.Items {
		if it.Pack < 0 || it.Len == 0 || it.Off+it.Len > ix.Packs[it.Pack].Size {
			t.Errorf("bad thumbnail position %+v", it)
		}
	}
	foreign := filepath.Join(dir, "foreign")
	_ = os.MkdirAll(foreign, 0o755)
	_ = os.WriteFile(filepath.Join(foreign, "thesis.doc"), pic, 0o644)
	if err := run(foreign); err == nil {
		t.Fatal("a folder with other files must be refused")
	}
}
