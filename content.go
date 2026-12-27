package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"unicode"
	"unicode/utf8"

	"github.com/rclone/rclone/fs"
)

// What the content of an unreadable file says about it, see record.Content.
const (
	contentMedia = "media" // starts like a photo or video
	contentZeros = "zeros" // starts with zeros only: probably a damaged photo
	contentOther = "other" // something else with the name of a photo; left out of the index
)

const headSize = 64 << 10

var errDocument = errors.New("a document, not a photo")

// examine finds out whether an unreadable file is a photo or video at all and completes the record.
// If the file can't be read, nothing is decided and the next run looks again.
func (a *app) examine(ctx context.Context, f *file, local string, r *record) {
	head, err := readHead(ctx, f, local)
	if err != nil {
		log.Printf("%s: could not check what it contains: %v", f.path, err)
		return
	}
	switch r.Content = contentOf(head, f.size); r.Content {
	case contentZeros:
		r.Failed = "damaged, it starts with zeros only: " + r.Failed
	case contentOther:
		r.Failed = "not a photo or video, but " + describe(head)
	}
}

func readHead(ctx context.Context, f *file, local string) ([]byte, error) {
	n := min(f.size, headSize)
	var in io.ReadCloser
	var err error
	if local != "" {
		in, err = os.Open(local)
	} else {
		in, err = f.obj.Open(ctx, &fs.RangeOption{Start: 0, End: n - 1})
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = in.Close() }()
	head := make([]byte, n)
	_, err = io.ReadFull(in, head)
	return head, err
}

// contentOf looks at the first bytes of a file. In doubt it says media, because that only
// lists a file without a thumbnail, while other hides it.
func contentOf(head []byte, size int64) string {
	switch {
	case isMedia(head, size):
		return contentMedia
	case len(bytes.Trim(head[:min(len(head), 512)], "\x00")) == 0:
		return contentZeros
	}
	return contentOther
}

var signatures = []string{
	"\xff\xd8\xff",            // JPEG
	"\x89PNG", "GIF8", "8BPS", // PNG, GIF, Photoshop
	"II*\x00", "MM\x00*", "II+\x00", "MM\x00+", // TIFF, BigTIFF, and raw photos such as DNG, NEF, ARW, CR2
	"IIU\x00", "IIRO", "IIRS", "MMOR", // RW2, ORF
	"FUJIFILMCCD-RAW", "II\x1a\x00\x00\x00HEAPCCDR", "\x00MRM", "FOVb", // RAF, CRW, MRW, X3F
	"II\xbc", "\xff\x4f\xff\x51", "\x00\x00\x00\x0cjP  ", // JPEG XR, JPEG 2000
	"\xff\x0a", "\x00\x00\x00\x0cJXL ", // JPEG XL
	"\x1a\x45\xdf\xa3",                 // Matroska, WebM
	"\x30\x26\xb2\x75\x8e\x66\xcf\x11", // ASF, WMV
	"FLV\x01", "OggS", ".RMF",
	"\x00\x00\x01\xb0", "\x00\x00\x01\xb3", // MPEG video without a container
}

func isMedia(head []byte, size int64) bool {
	for _, s := range signatures {
		if bytes.HasPrefix(head, []byte(s)) {
			return true
		}
	}
	return isRIFF(head) || isBMP(head) || isQuickTime(head, size) || isProgramStream(head) || isTransportStream(head)
}

func isRIFF(b []byte) bool {
	if len(b) < 12 || string(b[:4]) != "RIFF" {
		return false
	}
	kind := string(b[8:12])
	return kind == "WEBP" || kind == "AVI "
}

func isBMP(b []byte) bool {
	if len(b) < 18 || string(b[:2]) != "BM" {
		return false
	}
	switch binary.LittleEndian.Uint32(b[14:]) { // size of the second header
	case 12, 16, 40, 52, 56, 64, 108, 124:
		return true
	}
	return false
}

// isQuickTime recognises MP4, MOV, 3GP, HEIC, AVIF and CR3, also old videos without ftyp.
func isQuickTime(b []byte, size int64) bool {
	if len(b) < 8 {
		return false
	}
	n := int64(binary.BigEndian.Uint32(b))
	switch string(b[4:8]) {
	case "ftyp", "moov", "mdat":
		return n < 2 || n >= 8
	case "free", "skip", "wide", "pnot": // also words in a text, where n is huge
		return n >= 8 && n <= size
	}
	return false
}

// isProgramStream recognises MPEG-PS, also if something else comes before the first pack.
func isProgramStream(b []byte) bool {
	for {
		i := bytes.Index(b, []byte("\x00\x00\x01\xba"))
		if i < 0 || i+4 >= len(b) {
			return false
		}
		if v := b[i+4]; v&0xc0 == 0x40 || v&0xf0 == 0x20 { // MPEG-2, MPEG-1
			return true
		}
		b = b[i+4:]
	}
}

// isTransportStream recognises MPEG-TS and M2TS by the byte that starts every packet.
func isTransportStream(b []byte) bool {
	const packets = 5
	for _, n := range []int{188, 192, 204} {
	search:
		for i := 0; i < n && i+(packets-1)*n < len(b); i++ {
			for p := range packets {
				if b[i+p*n] != 0x47 {
					continue search
				}
			}
			return true
		}
	}
	return false
}

// isDocument finds PDF and PostScript. ImageMagick would make a picture of their first page.
func isDocument(b []byte) bool {
	return bytes.Contains(b[:min(len(b), 1024)], []byte("%PDF-")) || bytes.HasPrefix(b, []byte("%!PS"))
}

func describe(head []byte) string {
	switch {
	case isDocument(head):
		return "a PDF or PostScript document"
	case bytes.HasPrefix(head, []byte("PK\x03\x04")):
		return "a ZIP archive or office document"
	case bytes.HasPrefix(head, []byte("ID3")), bytes.HasPrefix(head, []byte("RIFF")) && len(head) >= 12 && string(head[8:12]) == "WAVE":
		return "a sound file"
	case isText(head):
		return "text"
	}
	return fmt.Sprintf("unknown data (it starts with % x)", head[:min(len(head), 8)])
}

func isText(b []byte) bool {
	for len(b) > 0 {
		r, n := utf8.DecodeRune(b)
		if r == utf8.RuneError && n == 1 {
			return len(b) < utf8.UTFMax // cut in the middle of a character
		}
		if unicode.IsControl(r) && !unicode.IsSpace(r) {
			return false
		}
		b = b[n:]
	}
	return true
}
