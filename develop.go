package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Some raw files are not from a camera, but were put together by a program, such as panoramas and HDR photos saved
// as DNG. They have a finished picture with three linear colors per pixel and often no embedded JPEG. ImageMagick
// can read its pixels as a plain TIFF, only brightness and colors are left to do.

const (
	photometricRGB       = 2
	photometricLinearRaw = 34892
)

var errNotDeveloped = errors.New("no full-color picture found")

// canBeTIFF tells which raw formats are a TIFF inside.
func canBeTIFF(e string) bool {
	switch e {
	case "dng", "nef", "arw", "cr2":
		return true
	}
	return false
}

// develop returns a raw photo with at most the size of a preview, and the full size.
func develop(ctx context.Context, data []byte, previewPx int, m *Meta) (image.Image, image.Point, error) {
	var full image.Point
	t, err := readTIFF(data)
	if err != nil {
		return nil, full, err
	}
	d, err := t.mainPicture()
	if err != nil {
		return nil, full, err
	}
	full = image.Pt(int(d.number(256, 0)), int(d.number(257, 0)))
	img, err := t.render(ctx, d, full, developedSize(full, previewPx))
	if err != nil {
		return nil, full, err
	}
	if d.number(262, 0) == photometricLinearRaw {
		newDeveloper(d, t.dirs[0]).apply(img)
	}
	if m.Taken == 0 {
		m.Taken = xmpDate(t.dirs[0].bytes(700))
	}
	return img, full, nil
}

// developedSize gives wide panoramas more than the usual size, as the phone can't open the original to zoom in.
// The shorter side gets half the size of a preview, if the longer one is not more than 2.5 previews then.
func developedSize(full image.Point, previewPx int) image.Point {
	long, short := float64(max(full.X, full.Y)), float64(min(full.X, full.Y))
	px := float64(previewPx)
	px = min(max(px, px/2*long/short), px*2.5, long)
	return image.Pt(max(1, int(math.Round(float64(full.X)*px/long))), max(1, int(math.Round(float64(full.Y)*px/long))))
}

func (t *tiff) render(ctx context.Context, d *tiffDir, full, size image.Point) (*image.NRGBA64, error) {
	tmp, err := os.MkdirTemp("", "s3gallery-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	in, out := filepath.Join(tmp, "in.tif"), filepath.Join(tmp, "out.png")
	if err := t.save(in, d); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	for _, tool := range []string{"magick", "convert"} {
		if _, err = exec.LookPath(tool); err != nil {
			continue
		}
		// Linear values are scaled as they are, that is how light mixes.
		if _, err = command(ctx, tool, "tiff:"+in+"[0]", "-alpha", "off", "-filter", "Box", "-resize", fmt.Sprintf("%dx%d!", size.X, size.Y),
			"-strip", "-depth", "16", "-define", "png:bit-depth=16", "-define", "png:color-type=2", "png:"+out).Output(); err != nil {
			err = toolError(tool, err)
			continue
		}
		f, err := os.Open(out)
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }()
		src, _, err := image.Decode(f)
		if err != nil {
			return nil, err
		}
		img := image.NewNRGBA64(image.Rectangle{Max: src.Bounds().Size()})
		for y := range img.Rect.Max.Y {
			for x := range img.Rect.Max.X {
				img.Set(x, y, src.At(src.Bounds().Min.X+x, src.Bounds().Min.Y+y))
			}
		}
		return img, nil
	}
	return nil, err
}

// developer turns linear camera values into sRGB: black and white level, white balance, color matrix, exposure.
// Nothing depends on the content of the photo.
type developer struct {
	black, scale [3]float64
	matrix       [3][3]float64
	exposure     float64
}

func newDeveloper(d, first *tiffDir) *developer {
	dev := &developer{exposure: math.Pow(2, first.real(50730, 0, 0)), matrix: [3][3]float64{{1, 0, 0}, {0, 1, 0}, {0, 0, 1}}}
	if e := first.real(50730, 0, 0); math.Abs(e) > 5 {
		dev.exposure = 1
	}
	top := float64(uint64(1)<<min(d.number(258, 16), 32) - 1)
	perPixel := d.count(50714) == 3 // else one for all, or a pattern for sensors
	neutral := [3]float64{1, 1, 1}
	low := math.Inf(1)
	for c := range 3 {
		if n := first.real(50728, c, 1); first.count(50728) == 3 && n > 0 { // AsShotNeutral
			neutral[c] = n
		}
		low = min(low, 1/neutral[c])
	}
	for c := range 3 {
		i := 0
		if perPixel {
			i = c
		}
		dev.black[c] = d.real(50714, i, 0) / top
		i = 0
		if d.count(50717) == 3 {
			i = c
		}
		white := d.real(50717, i, top) / top
		if white <= dev.black[c] {
			dev.black[c], white = 0, 1
		}
		dev.scale[c] = 1 / (white - dev.black[c]) / neutral[c] / low
	}
	tag := 50721 // ColorMatrix1
	if first.count(50722) == 9 && first.number(50779, 0) == 21 {
		tag = 50722 // ColorMatrix2 is for daylight
	}
	if first.count(tag) == 9 {
		if m, ok := cameraToSRGB(first, tag); ok {
			dev.matrix = m
		}
	}
	return dev
}

// cameraToSRGB inverts the matrix from sRGB to the camera. Rows are normalized, so that white stays white.
func cameraToSRGB(d *tiffDir, tag int) (inv [3][3]float64, ok bool) {
	toXYZ := [3][3]float64{{0.4124564, 0.3575761, 0.1804375}, {0.2126729, 0.7151522, 0.0721750}, {0.0193339, 0.1191920, 0.9503041}}
	var m [3][3]float64
	for r := range 3 {
		sum := 0.0
		for c := range 3 {
			for k := range 3 {
				m[r][c] += d.real(tag, 3*r+k, 0) * toXYZ[k][c]
			}
			sum += m[r][c]
		}
		if sum <= 0 {
			return inv, false
		}
		for c := range 3 {
			m[r][c] /= sum
		}
	}
	det := 0.0
	for c := range 3 {
		det += m[0][c] * (m[1][(c+1)%3]*m[2][(c+2)%3] - m[1][(c+2)%3]*m[2][(c+1)%3])
	}
	if math.Abs(det) < 1e-3 {
		return inv, false
	}
	for r := range 3 {
		for c := range 3 {
			a, b, e, f := (c+1)%3, (c+2)%3, (r+1)%3, (r+2)%3
			inv[r][c] = (m[a][e]*m[b][f] - m[a][f]*m[b][e]) / det
		}
	}
	return inv, true
}

func (dev *developer) apply(m *image.NRGBA64) {
	for y := range m.Rect.Dy() {
		for x := range m.Rect.Dx() {
			p := m.NRGBA64At(x, y)
			in := [3]float64{float64(p.R), float64(p.G), float64(p.B)}
			for c := range 3 {
				in[c] = min(max((in[c]/65535-dev.black[c])*dev.scale[c], 0), 1) // white clouds stay white
			}
			var out [3]uint16
			for r := range 3 {
				v := 0.0
				for c := range 3 {
					v += dev.matrix[r][c] * in[c]
				}
				out[r] = uint16(math.Round(65535 * gamma(min(max(v*dev.exposure, 0), 1))))
			}
			m.SetNRGBA64(x, y, color.NRGBA64{R: out[0], G: out[1], B: out[2], A: 0xffff})
		}
	}
}

func gamma(v float64) float64 {
	if v <= 0.0031308 {
		return 12.92 * v
	}
	return 1.055*math.Pow(v, 1/2.4) - 0.055
}

var xmpDates = regexp.MustCompile(`(?:exif:DateTimeOriginal|photoshop:DateCreated|xmp:CreateDate)(?:="|>)\s*(\d{4})[-:](\d\d)[-:](\d\d)[T ](\d\d:\d\d:\d\d)`)

// xmpDate is the date in the XMP metadata, for files without EXIF.
func xmpDate(xmp []byte) int64 {
	best := int64(0)
	for _, g := range xmpDates.FindAllSubmatch(xmp, -1) {
		s := fmt.Sprintf("%s-%s-%s %s", g[1], g[2], g[3], g[4])
		t, err := time.ParseInLocation("2006-01-02 15:04:05", s, time.Local)
		if err != nil || !plausible(t) {
			continue
		}
		if strings.HasPrefix(string(g[0]), "exif:") {
			return t.UnixMilli()
		}
		if best == 0 {
			best = t.UnixMilli()
		}
	}
	return best
}

// tiff is a TIFF file, of which only the directories are read.
type tiff struct {
	data  []byte
	order binary.ByteOrder
	dirs  []*tiffDir
}

type tiffDir struct {
	t      *tiff
	offset uint32
	tags   map[int]tiffTag
}

type tiffTag struct {
	kind  uint16
	count uint32
	data  []byte
}

var tiffSizes = []uint64{0, 1, 1, 2, 4, 8, 1, 1, 2, 4, 8, 4, 8, 4}

func readTIFF(data []byte) (*tiff, error) {
	t := &tiff{data: data}
	switch {
	case len(data) < 8:
	case string(data[:4]) == "II*\x00":
		t.order = binary.LittleEndian
	case string(data[:4]) == "MM\x00*":
		t.order = binary.BigEndian
	}
	if t.order == nil {
		return nil, errNotDeveloped
	}
	t.read(t.order.Uint32(data[4:]), 0)
	if len(t.dirs) == 0 {
		return nil, errNotDeveloped
	}
	return t, nil
}

// read adds a directory, the ones inside it and the ones after it.
func (t *tiff) read(offset uint32, depth int) {
	for offset != 0 && depth < 4 && len(t.dirs) < 100 {
		for _, d := range t.dirs {
			if d.offset == offset {
				return
			}
		}
		start := uint64(offset)
		if start+2 > uint64(len(t.data)) {
			return
		}
		n := uint64(t.order.Uint16(t.data[start:]))
		if start+2+12*n+4 > uint64(len(t.data)) {
			return
		}
		d := &tiffDir{t, offset, map[int]tiffTag{}}
		t.dirs = append(t.dirs, d)
		for i := range n {
			e := t.data[start+2+12*i:][:12]
			tag := tiffTag{kind: t.order.Uint16(e[2:]), count: t.order.Uint32(e[4:])}
			if int(tag.kind) >= len(tiffSizes) {
				continue
			}
			size := tiffSizes[tag.kind] * uint64(tag.count)
			if size <= 4 {
				tag.data = e[8:][:size]
			} else if at := uint64(t.order.Uint32(e[8:])); at+size <= uint64(len(t.data)) {
				tag.data = t.data[at:][:size]
			} else {
				continue
			}
			d.tags[int(t.order.Uint16(e))] = tag
		}
		for i := range d.count(330) {
			t.read(uint32(d.number2(330, i, 0)), depth+1)
		}
		offset = t.order.Uint32(t.data[start+2+12*n:])
	}
}

func (d *tiffDir) count(tag int) int {
	return int(d.tags[tag].count)
}

func (d *tiffDir) bytes(tag int) []byte { return d.tags[tag].data }

func (d *tiffDir) number(tag int, missing uint64) uint64 { return d.number2(tag, 0, missing) }

func (d *tiffDir) number2(tag, i int, missing uint64) uint64 {
	return uint64(max(0, d.real(tag, i, float64(missing))))
}

func (d *tiffDir) real(tag, i int, missing float64) float64 {
	e, ok := d.tags[tag]
	if !ok || i >= int(e.count) {
		return missing
	}
	b, o := e.data[uint64(i)*tiffSizes[e.kind]:], d.t.order
	v := math.NaN()
	switch e.kind {
	case 1, 7:
		v = float64(b[0])
	case 3:
		v = float64(o.Uint16(b))
	case 4, 13:
		v = float64(o.Uint32(b))
	case 5:
		v = float64(o.Uint32(b)) / float64(o.Uint32(b[4:]))
	case 6:
		v = float64(int8(b[0]))
	case 8:
		v = float64(int16(o.Uint16(b)))
	case 9:
		v = float64(int32(o.Uint32(b)))
	case 10:
		v = float64(int32(o.Uint32(b))) / float64(int32(o.Uint32(b[4:])))
	case 11:
		v = float64(math.Float32frombits(o.Uint32(b)))
	case 12:
		v = math.Float64frombits(o.Uint64(b))
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return missing
	}
	return v
}

// mainPicture is the largest one. If that is the pattern of a camera sensor, smaller ones don't count:
// they are only thumbnails, and the pattern is not a picture yet.
func (t *tiff) mainPicture() (*tiffDir, error) {
	var best *tiffDir
	area := uint64(0)
	for _, d := range t.dirs {
		if a := d.number(256, 0) * d.number(257, 0); a > area && d.number(262, 0) != 4 && d.number(254, 0)&4 == 0 { // no masks
			best, area = d, a
		}
	}
	if best == nil {
		return nil, errNotDeveloped
	}
	kind := best.number(262, 0)
	switch {
	case area > maxPixels:
		return nil, errors.New("picture too large")
	case kind != photometricRGB && kind != photometricLinearRaw, best.number(277, 1) != 3, best.number(254, 0)&1 != 0,
		best.number(339, 1) != 1, // not whole numbers
		best.count(50712) > 0:    // needs a table to become linear
		return nil, errNotDeveloped
	}
	return best, nil
}

// save writes the file so that programs find the picture d first.
func (t *tiff) save(name string, d *tiffDir) (err error) {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if e := f.Close(); err == nil {
			err = e
		}
	}()
	head := append([]byte(nil), t.data[:8]...)
	t.order.PutUint32(head[4:], d.offset)
	if _, err = f.Write(head); err == nil {
		_, err = f.Write(t.data[8:])
	}
	return err
}
