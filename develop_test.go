package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

type testTag struct {
	id, kind int
	values   []float64
	text     string
}

func num(id, kind int, v ...float64) testTag { return testTag{id: id, kind: kind, values: v} }

// testTIFF writes pictures with 16 bits per color, uncompressed. sub[i] pictures are inside of the first one.
func testTIFF(order binary.AppendByteOrder, first, sub [][]testTag, pixels func(w, h, samples int) []uint16) []byte {
	b := []byte("II*\x00\x00\x00\x00\x00")
	if order == binary.AppendByteOrder(binary.BigEndian) {
		b = []byte("MM\x00*\x00\x00\x00\x00")
	}
	o := order.(binary.ByteOrder)
	write := func(tags []testTag, next uint32) uint32 {
		get := func(id int) int {
			for _, t := range tags {
				if t.id == id {
					return int(t.values[0])
				}
			}
			return 0
		}
		strip := len(b)
		for _, v := range pixels(get(256), get(257), get(277)) {
			b = order.AppendUint16(b, v)
		}
		tags = append(slices.Clone(tags), num(273, 4, float64(strip)), num(279, 4, float64(len(b)-strip)), num(278, 4, float64(get(257))), num(259, 3, 1))
		slices.SortFunc(tags, func(x, y testTag) int { return x.id - y.id })
		dir := order.AppendUint16(nil, uint16(len(tags)))
		for _, t := range tags {
			v := []byte(t.text)
			n := len(v)
			for _, x := range t.values {
				n++
				switch t.kind {
				case 3:
					v = order.AppendUint16(v, uint16(x))
				case 4:
					v = order.AppendUint32(v, uint32(x))
				case 10:
					v = order.AppendUint32(order.AppendUint32(v, uint32(int32(math.Round(x*10000)))), 10000)
				}
			}
			dir = order.AppendUint32(order.AppendUint16(order.AppendUint16(dir, uint16(t.id)), uint16(t.kind)), uint32(n))
			if len(v) <= 4 {
				dir = append(dir, append(v, 0, 0, 0, 0)[:4]...)
			} else {
				b = append(b, make([]byte, len(b)%2)...)
				dir = order.AppendUint32(dir, uint32(len(b)))
				b = append(b, v...)
			}
		}
		b = append(b, make([]byte, len(b)%2)...)
		at := uint32(len(b))
		b = order.AppendUint32(append(b, dir...), next)
		return at
	}
	var inside []float64
	for _, s := range sub {
		inside = append(inside, float64(write(s, 0)))
	}
	next := uint32(0)
	for i := len(first) - 1; i >= 0; i-- {
		tags := first[i]
		if i == 0 && len(inside) > 0 {
			tags = append(slices.Clone(tags), num(330, 4, inside...))
		}
		next = write(tags, next)
	}
	o.PutUint32(b[4:], next)
	return b
}

func picture(w, h, kind, samples, reduced int, more ...testTag) []testTag {
	bits := num(258, 3, slices.Repeat([]float64{16}, samples)...)
	return append([]testTag{num(254, 4, float64(reduced)), num(256, 4, float64(w)), num(257, 4, float64(h)), bits,
		num(262, 3, float64(kind)), num(277, 3, float64(samples))}, more...)
}

// left half dark, right half bright
func halves(w, h, samples int) []uint16 {
	p := make([]uint16, 0, w*h*samples)
	for range h {
		for x := range w {
			v := []uint16{3000, 6000, 12000}
			if x >= w/2 {
				v = []uint16{20000, 20000, 20000}
			}
			p = append(p, v[:samples]...)
		}
	}
	return p
}

func needMagick(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"magick", "convert"} {
		if p, err := exec.LookPath(tool); err == nil {
			// ffmpeg can read the simple files that are made here
			only := t.TempDir()
			if err := os.Symlink(p, filepath.Join(only, tool)); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", only)
			t.Setenv("TMPDIR", t.TempDir())
			return
		}
	}
	t.Skip("no ImageMagick")
}

func near(got, want color.Color) bool {
	r, g, b, _ := got.RGBA()
	R, G, B, _ := want.RGBA()
	d := func(x, y uint32) bool { return max(x, y)-min(x, y) < 700 }
	return d(r, R) && d(g, G) && d(b, B)
}

func srgb(r, g, b float64) color.Color {
	f := func(v float64) uint16 { return uint16(65535 * gamma(min(max(v, 0), 1))) }
	return color.NRGBA64{R: f(r), G: f(g), B: f(b), A: 0xffff}
}

var d65 = num(50721, 10, 3.2405, -1.5371, -0.4985, -0.9693, 1.8760, 0.0416, 0.0556, -0.2040, 1.0572) // a camera that sees sRGB

func TestDevelop(t *testing.T) {
	needMagick(t)
	const lin = photometricLinearRaw
	dark := []float64{3000 / 65535., 6000 / 65535., 12000 / 65535.}
	xmp := testTag{id: 700, kind: 1, text: `<x photoshop:DateCreated="2011-01-01T00:00:00"><exif:DateTimeOriginal>2012-03-04T05:06:07+09:00</exif:DateTimeOriginal>`}
	taken := time.Date(2012, 3, 4, 5, 6, 7, 0, time.Local).UnixMilli()
	for _, order := range []binary.AppendByteOrder{binary.LittleEndian, binary.BigEndian} {
		for _, c := range []struct {
			name       string
			first, sub [][]testTag
			full, size image.Point
			dark       color.Color
		}{
			{"linear", [][]testTag{picture(80, 40, lin, 3, 0, d65, xmp)}, nil, image.Pt(80, 40), image.Pt(80, 40), srgb(dark[0], dark[1], dark[2])},
			{"exposure", [][]testTag{picture(80, 40, lin, 3, 0, d65, xmp, num(50730, 10, 1))}, nil, image.Pt(80, 40), image.Pt(80, 40), srgb(2*dark[0], 2*dark[1], 2*dark[2])},
			{"black and white level", [][]testTag{picture(80, 40, lin, 3, 0, xmp, num(50714, 3, 1000, 1000, 1000), num(50717, 3, 33000, 33000, 33000))}, nil,
				image.Pt(80, 40), image.Pt(80, 40), srgb(2000/32000., 5000/32000., 11000/32000.)},
			{"white balance", [][]testTag{picture(80, 40, lin, 3, 0, d65, xmp, num(50728, 10, 0.25, 0.5, 1))}, nil,
				image.Pt(80, 40), image.Pt(80, 40), srgb(4*dark[0], 2*dark[1], dark[2])},
			{"plain RGB", [][]testTag{picture(80, 40, photometricRGB, 3, 0, d65)}, nil, image.Pt(80, 40), image.Pt(80, 40), color.NRGBA64{R: 3000, G: 6000, B: 12000, A: 0xffff}},
			{"thumbnail first, then the photo", [][]testTag{picture(16, 8, photometricRGB, 3, 1, d65, xmp), picture(400, 200, lin, 3, 0)}, nil,
				image.Pt(400, 200), image.Pt(100, 50), srgb(dark[0], dark[1], dark[2])},
			{"photo inside, with a mask", [][]testTag{picture(16, 8, photometricRGB, 3, 1, d65, xmp)}, [][]testTag{picture(400, 200, lin, 3, 0), picture(500, 200, 4, 1, 4)},
				image.Pt(400, 200), image.Pt(100, 50), srgb(dark[0], dark[1], dark[2])},
			{"panorama", [][]testTag{picture(900, 100, lin, 3, 0, d65, xmp)}, nil, image.Pt(900, 100), image.Pt(250, 28), srgb(dark[0], dark[1], dark[2])},
		} {
			m := Meta{}
			img, full, err := develop(context.Background(), testTIFF(order, c.first, c.sub, halves), 100, &m)
			if err != nil {
				t.Errorf("%s: %v", c.name, err)
				continue
			}
			if full != c.full || img.Bounds().Size() != c.size {
				t.Errorf("%s: %v %v", c.name, full, img.Bounds())
			}
			if got := img.At(3, 3); !near(got, c.dark) {
				t.Errorf("%s: got %v, want %v", c.name, got, c.dark)
			}
			if c.name != "plain RGB" && m.Taken != taken {
				t.Errorf("%s: taken %v", c.name, time.UnixMilli(m.Taken))
			}
		}
	}
}

func TestDevelopRefuses(t *testing.T) {
	const lin = photometricLinearRaw
	for name, tags := range map[string][][]testTag{
		"sensor pattern":                {picture(80, 40, 32803, 1, 0)},
		"thumbnail with sensor pattern": {picture(16, 8, photometricRGB, 3, 1), picture(400, 200, 32803, 1, 0)},
		"larger pattern than picture":   {picture(80, 40, photometricRGB, 3, 0), picture(400, 200, 32803, 1, 0)},
		"grey":                          {picture(80, 40, 1, 1, 0)},
		"only a thumbnail":              {picture(80, 40, photometricRGB, 3, 1)},
		"needs a table":                 {picture(80, 40, lin, 3, 0, num(50712, 3, 0, 1, 2))},
		"floating point":                {picture(80, 40, lin, 3, 0, num(339, 3, 3, 3, 3))},
	} {
		if _, _, err := develop(context.Background(), testTIFF(binary.LittleEndian, tags, nil, halves), 100, &Meta{}); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// Damaged files must not crash the indexer.
func TestReadDamagedTIFF(t *testing.T) {
	good := testTIFF(binary.LittleEndian, [][]testTag{picture(16, 8, photometricRGB, 3, 1, d65), picture(20, 10, photometricLinearRaw, 3, 0)},
		[][]testTag{picture(10, 10, photometricLinearRaw, 3, 0)}, halves)
	try := func(b []byte) {
		if tf, err := readTIFF(b); err == nil {
			if d, err := tf.mainPicture(); err == nil {
				newDeveloper(d, tf.dirs[0])
			}
		}
	}
	for n := range len(good) {
		try(good[:n])
	}
	for i := 4; i < len(good); i++ {
		for _, v := range []byte{0, 1, 0x7f, 0xff} {
			b := bytes.Clone(good)
			b[i] = v
			try(b)
		}
	}
}

func TestDevelopedSize(t *testing.T) {
	for full, want := range map[image.Point]image.Point{
		image.Pt(6000, 4000): image.Pt(1600, 1067), image.Pt(4000, 6000): image.Pt(1067, 1600), image.Pt(800, 600): image.Pt(800, 600),
		image.Pt(6000, 2000): image.Pt(2400, 800), image.Pt(20000, 2000): image.Pt(4000, 400), image.Pt(3000, 300): image.Pt(3000, 300),
	} {
		if got := developedSize(full, 1600); got != want {
			t.Errorf("%v: got %v, want %v", full, got, want)
		}
	}
}

// The next normal run processes files that an older version could not read, but only once.
func TestDevelopAfterUpdate(t *testing.T) {
	needMagick(t)
	dir := t.TempDir()
	lib, out := noisyLibrary(t, dir, 1)
	cache := filepath.Join(dir, "cache")
	write := func(name string, tags []testTag) {
		if err := os.WriteFile(filepath.Join(lib, name), testTIFF(binary.LittleEndian, [][]testTag{tags}, nil, halves), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("photo.dng", picture(400, 200, photometricLinearRaw, 3, 0, d65))
	write("sensor.dng", picture(400, 200, 32803, 1, 0))
	if n := runRepair(t, repairApp(lib), cache); n != 3 {
		t.Fatalf("%d processed", n)
	}
	edit(t, cache, func(path string, r *record) {
		switch path {
		case "photo.dng":
			if r.Failed != "" || r.W != 400 || r.H != 200 || r.PrevPack == "" {
				t.Errorf("%+v", r)
			}
		case "sensor.dng":
			if r.Failed == "" || r.Content != contentMedia {
				t.Errorf("%+v", r)
			}
		default:
			return
		}
		*r = record{Size: r.Size, RemoteTime: r.RemoteTime, FileTime: r.FileTime, PreviewSet: r.PreviewSet, Failed: "no installed tool can read this format"}
	})
	a := repairApp(lib)
	if n := runRepair(t, a, cache); n != 2 || len(a.summary.failures) != 1 || a.summary.failures["sensor.dng"] == "" {
		t.Errorf("after the update, %d processed, failed %v", n, a.summary.failures)
	}
	files := snapshot(t, out)
	if n := runRepair(t, repairApp(lib), cache); n != 0 || len(files) != len(snapshot(t, out)) {
		t.Errorf("then %d processed", n)
	}
}
