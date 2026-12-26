package main

import (
	"bufio"
	"encoding/binary"
	"image"
	"io"
	"os"
	"runtime/debug"
	"strconv"
	"strings"

	"golang.org/x/sync/semaphore"

	"github.com/fbattke-de/s3gallery-index/index"
)

const (
	mb = 1 << 20
	// decoding with ffmpeg, heif-convert and so on, which can't be told how much they may use
	toolMemory = 500 * mb
	// scaled versions of a picture and their JPEGs
	outputMemory = 60 * mb
)

// memory limits how much is decoded at the same time, no matter how many cores there are.
type memory struct {
	sem   *semaphore.Weighted
	total int64
}

func newMemory(total int64) *memory {
	return &memory{semaphore.NewWeighted(total), total}
}

// limitRuntime makes the garbage collector respect the limit, too. By default it lets memory double.
func (m *memory) limitRuntime() {
	debug.SetGCPercent(50)
	debug.SetMemoryLimit(m.total + 256*mb)
}

// defaultMemory is a quarter of what is free, but between 1 and 4 GB.
func defaultMemory() int64 {
	const low, high = 1024 * mb, 4096 * mb
	return min(max(availableMemory()/4, low), high)
}

// availableMemory is 0 when unknown.
func availableMemory() int64 {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) > 1 && f[0] == "MemAvailable:" {
			kb, _ := strconv.ParseInt(f[1], 10, 64)
			return kb * 1024
		}
	}
	return 0
}

// estimate says how many bytes processing the file will take at most.
func (m *memory) estimate(path, e string, size int64) int64 {
	need := int64(toolMemory)
	if t := types[e]; t == index.TypeImage || t == index.TypeGIF {
		if n, ok := decodedSize(path); ok {
			need = size + n + outputMemory
		} else {
			need += size
		}
	}
	return min(need, m.total)
}

// decodedSize reads only the header.
func decodedSize(path string) (int64, bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer func() { _ = f.Close() }()
	cfg, format, err := image.DecodeConfig(bufio.NewReader(f))
	if err != nil {
		return 0, false
	}
	perPixel := int64(4)
	switch format {
	case "png", "tiff":
		perPixel = 8 // up to 16 bits per channel
	case "jpeg":
		perPixel = 3
		if _, err := f.Seek(0, io.SeekStart); err == nil && progressive(bufio.NewReader(f)) {
			perPixel += 12 // Go keeps all coefficients until the end
		}
	}
	return int64(cfg.Width) * int64(cfg.Height) * perPixel, true
}

func progressive(r *bufio.Reader) bool {
	if _, err := r.Discard(2); err != nil {
		return false
	}
	for {
		var h [4]byte
		if _, err := io.ReadFull(r, h[:]); err != nil || h[0] != 0xff || h[1] == 0xda {
			return false
		}
		if h[1] >= 0xc0 && h[1] <= 0xc3 {
			return h[1] == 0xc2
		}
		if _, err := r.Discard(int(binary.BigEndian.Uint16(h[2:])) - 2); err != nil {
			return false
		}
	}
}
