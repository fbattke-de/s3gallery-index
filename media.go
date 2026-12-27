package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rwcarlsen/goexif/exif"
	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"

	"github.com/fbattke-de/s3gallery-index/index"
)

const (
	thumbQuality   = 70
	previewQuality = 80
	maxPixels      = 400_000_000
)

var types = map[string]uint8{}

func init() {
	for t, list := range map[uint8]string{
		index.TypeImage: "jpg jpeg png webp bmp heic heif avif tif tiff",
		index.TypeGIF:   "gif",
		index.TypeVideo: "mp4 mkv webm avi 3gp mov m4v 3gpp mts m2ts mpg mpeg wmv flv",
		index.TypeRaw:   "dng orf nef arw rw2 cr2 cr3 raf",
	} {
		for _, e := range strings.Fields(list) {
			types[e] = t
		}
	}
}

func ext(name string) string {
	return strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
}

// formats that Android shows without help
func phoneCanOpen(e string) bool {
	switch e {
	case "jpg", "jpeg", "png", "webp", "bmp", "gif":
		return true
	}
	return false
}

type Meta struct {
	Taken    int64 // ms, 0 = unknown
	Lat, Lon float32
	HasGPS   bool
	W, H     uint32
	Duration uint32
	Color    [3]uint8
}

type result struct {
	Meta
	thumb, preview []byte
}

// process reads one media file and renders its thumbnail and, if needed, its preview.
func process(ctx context.Context, path, name string, size int64, thumbPx, previewPx int, previewOver int64) (*result, error) {
	e := ext(name)
	typ := types[e]
	res := &result{}
	if typ == index.TypeVideo {
		return res, processVideo(ctx, path, thumbPx, res)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return res, err
	}
	orient := readExif(data, &res.Meta)
	img, icc, err := decode(ctx, path, e, data, &orient)
	developed := false
	var full image.Point
	if err != nil && canBeTIFF(e) && ctx.Err() == nil {
		if m, size, derr := develop(ctx, data, previewPx, &res.Meta); derr == nil {
			img, full, developed, err = m, size, true, nil
		}
	}
	if err != nil {
		return res, err
	}
	if !developed {
		full = img.Bounds().Size()
	}
	res.W, res.H = uint32(full.X), uint32(full.Y)
	if orient >= 5 {
		res.W, res.H = res.H, res.W
	}
	long := max(full.X, full.Y)
	src := img
	if typ != index.TypeGIF && (!phoneCanOpen(e) || size > previewOver) {
		small := img
		if !developed { // that is small enough already
			small = shrink(img, previewPx)
		}
		pv, err := encode(orientate(small, orient), previewQuality, icc)
		if err != nil {
			return res, err
		}
		// a preview that saves little is only a second copy
		if !phoneCanOpen(e) || int64(len(pv)) < size/2 || long > 2*previewPx {
			res.preview = pv
		}
		src = small
	}
	return res, finish(res, orientate(shrink(src, thumbPx), orient), icc)
}

func finish(res *result, thumb image.Image, icc []byte) (err error) {
	res.Color = average(thumb)
	if len(icc) > 1024 { // not worth it on a 12 KB picture
		icc = nil
	}
	res.thumb, err = encode(thumb, thumbQuality, icc)
	return err
}

func decode(ctx context.Context, path, e string, data []byte, orient *int) (image.Image, []byte, error) {
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil && types[e] != index.TypeRaw {
		if cfg.Width*cfg.Height > maxPixels {
			return nil, nil, errors.New("picture too large")
		}
		if img, _, err := image.Decode(bytes.NewReader(data)); err == nil {
			return img, iccProfile(data), nil
		}
	}
	if isDocument(data) {
		return nil, nil, errDocument
	}
	// Go can't read it: let an installed tool turn it into a JPEG.
	tmp, err := os.MkdirTemp("", "s3gallery-")
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	out := filepath.Join(tmp, "out.jpg")
	in, err := filepath.Abs(path)
	if err != nil {
		return nil, nil, err
	}
	type tool struct {
		args    []string
		rotated bool // the tool already applied the orientation
		stdout  bool
	}
	var tools []tool
	if types[e] == index.TypeRaw {
		for _, tag := range []string{"-JpgFromRaw", "-PreviewImage"} {
			tools = append(tools, tool{[]string{"exiftool", "-b", tag, in}, false, true})
		}
		tools = append(tools, tool{[]string{"ffmpeg", "-v", "error", "-noautorotate", "-threads", "1", "-i", in, "-frames:v", "1", "-q:v", "2", "-y", out}, false, false})
	} else {
		tools = append(tools,
			tool{[]string{"heif-convert", "-q", "95", in, out}, true, false},
			tool{[]string{"magick", in + "[0]", "-auto-orient", out}, true, false},
			tool{[]string{"convert", in + "[0]", "-auto-orient", out}, true, false},
			tool{[]string{"ffmpeg", "-v", "error", "-threads", "1", "-i", in, "-frames:v", "1", "-q:v", "2", "-y", out}, true, false},
			tool{[]string{"ffmpeg", "-v", "error", "-threads", "1", "-i", in, "-vf", validColors(nil), "-frames:v", "1", "-q:v", "2", "-y", out}, true, false})
	}
	first := errors.New("no installed tool can read this format")
	for i, t := range tools {
		if _, err := exec.LookPath(t.args[0]); err != nil {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		so, err := command(cctx, t.args[0], t.args[1:]...).Output()
		cancel()
		if err != nil {
			if i == 0 {
				first = toolError(t.args[0], err)
			}
			continue
		}
		if !t.stdout {
			if so, err = os.ReadFile(out); err != nil {
				continue
			}
		}
		img, _, err := image.Decode(bytes.NewReader(so))
		if err != nil {
			continue
		}
		if t.rotated {
			*orient = 1
		}
		return img, iccProfile(so), nil
	}
	return nil, nil, first
}

// validColors is an ffmpeg filter that replaces missing or invalid color descriptions. Some cameras
// write a reserved value, for which ffmpeg 8 refuses to make a picture. Valid ones stay.
func validColors(colors map[string]string) string {
	var set []string
	for _, c := range [][2]string{{"color_primaries", "color_primaries"}, {"color_transfer", "color_trc"}, {"color_space", "colorspace"}} {
		if v := colors[c[0]]; v == "" || v == "unknown" || v == "reserved" {
			set = append(set, c[1]+"=bt709")
		}
	}
	if len(set) == 0 {
		return "null"
	}
	return "setparams=" + strings.Join(set, ":")
}

var logPrefix = regexp.MustCompile(`^(\[[^\]]* @ 0x[0-9a-f]+\] *)+`)

// toolError adds what the program said. The first line names the cause, later ones only its consequences.
func toolError(tool string, err error) error {
	if errors.Is(err, exec.ErrNotFound) {
		return fmt.Errorf("%s is not installed", tool)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		for _, l := range strings.Split(string(exit.Stderr), "\n") {
			if l = logPrefix.ReplaceAllString(strings.TrimSpace(l), ""); l != "" {
				return fmt.Errorf("%s: %s (%w)", tool, shorten(l, 200), err)
			}
		}
	}
	return fmt.Errorf("%s: %w", tool, err)
}

func processVideo(ctx context.Context, path string, thumbPx int, res *result) error {
	in, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	probe, err := command(cctx, "ffprobe", "-v", "error", "-show_entries",
		"format=duration:format_tags=creation_time,com.apple.quicktime.creationdate:stream=codec_type,color_space,color_transfer,color_primaries",
		"-of", "default=nw=1", in).Output()
	if err != nil {
		return toolError("ffprobe", err)
	}
	colors, video := map[string]string{}, false
	for _, l := range strings.Split(string(probe), "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(l), "=")
		switch k {
		case "codec_type":
			video = v == "video" && len(colors) == 0
		case "color_space", "color_transfer", "color_primaries":
			if video {
				colors[k] = v
			}
		case "duration":
			d, _ := strconv.ParseFloat(v, 64)
			res.Duration = uint32(math.Round(d))
		case "TAG:creation_time", "TAG:com.apple.quicktime.creationdate":
			for _, f := range []string{time.RFC3339Nano, "2006-01-02T15:04:05-0700"} {
				if t, err := time.Parse(f, v); err == nil && plausible(t) {
					res.Taken = t.UnixMilli()
				}
			}
		}
	}
	at := "1"
	if res.Duration < 2 {
		at = "0"
	}
	var img image.Image
	var first error
	// The first attempt is right for nearly all videos and leaves their colors alone.
	for _, try := range [][]string{{at}, {at, "-vf", validColors(colors)}, {"0", "-vf", validColors(colors)}} {
		args := append([]string{"-v", "error", "-threads", "1", "-ss", try[0], "-i", in}, try[1:]...)
		b, err := command(cctx, "ffmpeg", append(args, "-frames:v", "1", "-f", "image2pipe", "-c:v", "mjpeg", "-q:v", "2", "-")...).Output()
		if err != nil {
			err = toolError("ffmpeg", err)
		} else if len(b) == 0 {
			err = errors.New("ffmpeg: no picture found")
		} else {
			img, _, err = image.Decode(bytes.NewReader(b))
		}
		if err == nil {
			break
		}
		if first == nil {
			first = err
		}
		if cctx.Err() != nil {
			break
		}
	}
	if img == nil {
		return first
	}
	res.W, res.H = uint32(img.Bounds().Dx()), uint32(img.Bounds().Dy())
	return finish(res, shrink(img, thumbPx), nil)
}

func shrink(src image.Image, long int) image.Image {
	b := src.Bounds()
	m := max(b.Dx(), b.Dy())
	if m <= long {
		return src
	}
	w, h := max(1, b.Dx()*long/m), max(1, b.Dy()*long/m)
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	if !opaque(src) {
		draw.Draw(dst, dst.Bounds(), image.White, image.Point{}, draw.Src)
	}
	draw.BiLinear.Scale(dst, dst.Bounds(), src, b, draw.Over, nil)
	return dst
}

func opaque(m image.Image) bool {
	switch m.(type) {
	case *image.YCbCr, *image.Gray, *image.CMYK:
		return true
	}
	o, ok := m.(interface{ Opaque() bool })
	return ok && o.Opaque()
}

// orientate applies the EXIF orientation 1..8.
func orientate(src image.Image, o int) image.Image {
	if o < 2 || o > 8 {
		return src
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	in := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(in, in.Bounds(), src, b.Min, draw.Src)
	ow, oh := w, h
	if o >= 5 {
		ow, oh = h, w
	}
	out := image.NewRGBA(image.Rect(0, 0, ow, oh))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var dx, dy int
			switch o {
			case 2:
				dx, dy = w-1-x, y
			case 3:
				dx, dy = w-1-x, h-1-y
			case 4:
				dx, dy = x, h-1-y
			case 5:
				dx, dy = y, x
			case 6:
				dx, dy = h-1-y, x
			case 7:
				dx, dy = h-1-y, w-1-x
			case 8:
				dx, dy = y, w-1-x
			}
			copy(out.Pix[out.PixOffset(dx, dy):][:4], in.Pix[in.PixOffset(x, y):][:4])
		}
	}
	return out
}

func average(m image.Image) [3]uint8 {
	px := image.NewRGBA(image.Rect(0, 0, 1, 1))
	draw.BiLinear.Scale(px, px.Bounds(), m, m.Bounds(), draw.Src, nil)
	c := px.At(0, 0).(color.RGBA)
	return [3]uint8{c.R, c.G, c.B}
}

func encode(m image.Image, q int, icc []byte) ([]byte, error) {
	if !opaque(m) { // JPEG has no transparency
		bg := image.NewRGBA(image.Rect(0, 0, m.Bounds().Dx(), m.Bounds().Dy()))
		draw.Draw(bg, bg.Bounds(), image.White, image.Point{}, draw.Src)
		draw.Draw(bg, bg.Bounds(), m, m.Bounds().Min, draw.Over)
		m = bg
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, m, &jpeg.Options{Quality: q}); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	if len(icc) == 0 || len(icc) > 65000 {
		return b, nil
	}
	seg := append([]byte{0xff, 0xd8, 0xff, 0xe2, 0, 0}, "ICC_PROFILE\x00\x01\x01"...)
	seg = append(seg, icc...)
	binary.BigEndian.PutUint16(seg[4:], uint16(len(seg)-4))
	return append(seg, b[2:]...), nil
}

// iccProfile returns the embedded colour profile of a JPEG unless it is plain sRGB.
func iccProfile(b []byte) []byte {
	const tag = "ICC_PROFILE\x00"
	for i := 2; i+4 < len(b) && b[i] == 0xff && b[i+1] != 0xda; {
		n := int(binary.BigEndian.Uint16(b[i+2:]))
		if n < 2 || i+2+n > len(b) {
			return nil
		}
		seg := b[i+4 : i+2+n]
		if b[i+1] == 0xe2 && bytes.HasPrefix(seg, []byte(tag)) && len(seg) > len(tag)+2 {
			p := seg[len(tag)+2:]
			if seg[len(tag)+1] != 1 || bytes.Contains(p, []byte("sRGB")) || bytes.Contains(p, []byte("s\x00R\x00G\x00B")) {
				return nil
			}
			return p
		}
		i += 2 + n
	}
	return nil
}

// readExif fills date and position and returns the orientation.
func readExif(data []byte, m *Meta) int {
	x, err := exif.Decode(bytes.NewReader(data))
	if x == nil || (err != nil && exif.IsCriticalError(err)) {
		// HEIC and others: the same TIFF block, just wrapped differently
		head := data[:min(len(data), 4<<20)]
		for _, t := range []string{"Exif\x00\x00II*\x00", "Exif\x00\x00MM\x00*"} {
			if i := bytes.Index(head, []byte(t)); i >= 0 {
				x, _ = exif.Decode(bytes.NewReader(data[i+6:]))
				break
			}
		}
	}
	if x == nil {
		return 1
	}
	for _, f := range []exif.FieldName{exif.DateTimeOriginal, exif.DateTimeDigitized, exif.DateTime} {
		if tag, err := x.Get(f); err == nil {
			s, _ := tag.StringVal()
			t, err := time.ParseInLocation("2006:01:02 15:04:05", strings.TrimRight(strings.TrimSpace(s), "\x00"), time.Local)
			if err == nil && plausible(t) {
				m.Taken = t.UnixMilli()
				break
			}
		}
	}
	if lat, lon, err := x.LatLong(); err == nil && !math.IsNaN(lat) && !math.IsNaN(lon) &&
		math.Abs(lat) <= 90 && math.Abs(lon) <= 180 && (lat != 0 || lon != 0) {
		m.Lat, m.Lon, m.HasGPS = float32(lat), float32(lon), true
	}
	if tag, err := x.Get(exif.Orientation); err == nil {
		if o, err := tag.Int(0); err == nil {
			return o
		}
	}
	return 1
}

func plausible(t time.Time) bool {
	return t.Year() >= 1971 && t.Before(time.Now().Add(48*time.Hour))
}

var nameDate = regexp.MustCompile(`(?:^|[^0-9])((?:19|20)\d\d)[-_.]?([01]\d)[-_.]?([0-3]\d)(?:[-_. T]*([0-2]\d)[-_.:]?([0-5]\d)[-_.:]?([0-5]\d))?`)

// dateFromName understands names such as IMG_20190412_153012 and IMG-20190412-WA0003.
func dateFromName(name string) int64 {
	g := nameDate.FindStringSubmatch(name)
	if g == nil {
		return 0
	}
	hms := "12:00:00"
	if g[4] != "" {
		hms = g[4] + ":" + g[5] + ":" + g[6]
	}
	t, err := time.ParseInLocation("2006-01-02 15:04:05", g[1]+"-"+g[2]+"-"+g[3]+" "+hms, time.Local)
	if err != nil || !plausible(t) {
		return 0
	}
	return t.UnixMilli()
}

// command runs in its own process group. Otherwise Ctrl+C in the terminal ends it before this
// program knows about it, and the file would be remembered as unreadable.
func command(ctx context.Context, name string, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, name, args...)
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return c
}
