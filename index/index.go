// Package index defines the files that the indexer writes and the app reads.
//
//	manifest.json            small, names the current index
//	index-<hash>.bin.gz      all metadata, one file
//	packs/<month>-<hash>.pack  thumbnails, simply concatenated JPEGs
//	previews/<hash>.pack     screen-sized versions of large or unusual originals, also JPEGs
//
// The app loads thumbnail packs as a whole and only the needed part of a preview pack.
//
// Names contain a content hash, so a file never changes once written.
package index

import (
	"bufio"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
)

const (
	// FolderName is hidden, so the indexer and other galleries skip it.
	FolderName   = ".s3gallery"
	ManifestName = "manifest.json"
	Version      = 2
	magic        = 0x53334958 // "S3IX"

	TypeImage = 0
	TypeVideo = 1
	TypeGIF   = 2
	TypeRaw   = 3
)

type Manifest struct {
	Version   int    `json:"version"`
	Library   string `json:"library"`
	Index     string `json:"index"`
	IndexSize int64  `json:"index_size"`
	Items     int    `json:"items"`
	Packs     int    `json:"packs"`
	PackBytes int64  `json:"pack_bytes"`
	Created   string `json:"created"`
	// how the pictures were made; the indexer needs it to rebuild a lost cache
	Settings string `json:"settings"`
}

type Pack struct {
	Name  string
	Size  uint32
	Count uint32
}

type Item struct {
	Dir      uint32
	Name     string
	Size     int64
	Modified int64 // ms since epoch
	Taken    int64 // ms since epoch
	W, H     uint32
	Type     uint8
	Duration uint32 // seconds
	Place    int32  // -1: unknown
	Lat, Lon float32
	Pack     int32 // -1: no thumbnail
	Off, Len uint32
	// -1: open the original
	PreviewPack            int32
	PreviewOff, PreviewLen uint32
	Color                  [3]uint8
}

type Index struct {
	Library string
	Dirs    []string
	Places  []string
	Packs   []Pack
	// screen-sized pictures
	PreviewPacks []Pack
	Items        []Item
}

type writer struct {
	w   *bufio.Writer
	err error
}

func (w *writer) num(v any) {
	if w.err == nil {
		w.err = binary.Write(w.w, binary.BigEndian, v)
	}
}

func (w *writer) str(s string) {
	if len(s) > math.MaxUint16 {
		w.err = fmt.Errorf("string too long: %d bytes", len(s))
		return
	}
	w.num(uint16(len(s)))
	if w.err == nil {
		_, w.err = w.w.WriteString(s)
	}
}

func (ix *Index) Write(out io.Writer) error {
	zw, _ := gzip.NewWriterLevel(out, 6)
	w := &writer{w: bufio.NewWriterSize(zw, 1<<16)}
	w.num(uint32(magic))
	w.num(uint32(Version))
	w.str(ix.Library)
	w.num(uint32(len(ix.Dirs)))
	for _, s := range ix.Dirs {
		w.str(s)
	}
	w.num(uint32(len(ix.Places)))
	for _, s := range ix.Places {
		w.str(s)
	}
	for _, packs := range [][]Pack{ix.Packs, ix.PreviewPacks} {
		w.num(uint32(len(packs)))
		for _, p := range packs {
			w.str(p.Name)
			w.num(p.Size)
			w.num(p.Count)
		}
	}
	w.num(uint32(len(ix.Items)))
	for i := range ix.Items {
		it := &ix.Items[i]
		w.num(it.Dir)
		w.str(it.Name)
		w.num([]int64{it.Size, it.Modified, it.Taken})
		w.num([]uint32{it.W, it.H})
		w.num(it.Type)
		w.num(it.Duration)
		w.num(it.Place)
		w.num([]float32{it.Lat, it.Lon})
		w.num(it.Pack)
		w.num([]uint32{it.Off, it.Len})
		w.num(it.PreviewPack)
		w.num([]uint32{it.PreviewOff, it.PreviewLen})
		w.num(it.Color)
	}
	if w.err != nil {
		return w.err
	}
	if err := w.w.Flush(); err != nil {
		return err
	}
	return zw.Close()
}

type reader struct {
	r   *bufio.Reader
	err error
}

func (r *reader) num(v any) {
	if r.err == nil {
		r.err = binary.Read(r.r, binary.BigEndian, v)
	}
}

func (r *reader) count() uint32 {
	var n uint32
	r.num(&n)
	if n > 50_000_000 {
		r.err = errors.New("corrupt index")
		return 0
	}
	return n
}

func (r *reader) str() string {
	var n uint16
	r.num(&n)
	if r.err != nil {
		return ""
	}
	b := make([]byte, n)
	_, r.err = io.ReadFull(r.r, b)
	return string(b)
}

func Read(in io.Reader) (*Index, error) {
	zr, err := gzip.NewReader(in)
	if err != nil {
		return nil, err
	}
	r := &reader{r: bufio.NewReaderSize(zr, 1<<16)}
	if m := uint32(0); true {
		r.num(&m)
		if r.err == nil && m != magic {
			return nil, errors.New("not an index file")
		}
		r.num(&m)
		if r.err == nil && m != Version {
			return nil, fmt.Errorf("index version %d not supported", m)
		}
	}
	ix := &Index{Library: r.str()}
	for n := r.count(); n > 0 && r.err == nil; n-- {
		ix.Dirs = append(ix.Dirs, r.str())
	}
	for n := r.count(); n > 0 && r.err == nil; n-- {
		ix.Places = append(ix.Places, r.str())
	}
	for _, packs := range []*[]Pack{&ix.Packs, &ix.PreviewPacks} {
		for n := r.count(); n > 0 && r.err == nil; n-- {
			p := Pack{Name: r.str()}
			r.num(&p.Size)
			r.num(&p.Count)
			*packs = append(*packs, p)
		}
	}
	for n := r.count(); n > 0 && r.err == nil; n-- {
		var it Item
		r.num(&it.Dir)
		it.Name = r.str()
		for _, p := range []any{&it.Size, &it.Modified, &it.Taken, &it.W, &it.H, &it.Type, &it.Duration,
			&it.Place, &it.Lat, &it.Lon, &it.Pack, &it.Off, &it.Len, &it.PreviewPack, &it.PreviewOff, &it.PreviewLen, &it.Color} {
			r.num(p)
		}
		ix.Items = append(ix.Items, it)
	}
	return ix, r.err
}
