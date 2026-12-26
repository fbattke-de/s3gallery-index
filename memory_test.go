package main

import (
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
)

func TestEstimate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.jpg")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(f, image.NewGray(image.Rect(0, 0, 2000, 1000)), nil); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got, want := newMemory(1024*mb).estimate(path, "jpg", 1000), int64(1000+2000*1000*3+outputMemory); got != want {
		t.Errorf("JPEG: %d, want %d", got, want)
	}
	// more than allowed must not block forever
	if got := newMemory(10*mb).estimate("missing.mp4", "mp4", 1000); got != 10*mb {
		t.Errorf("video: %d", got)
	}
}
