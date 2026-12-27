package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStatusLine(t *testing.T) {
	var out strings.Builder
	p := &progress{out: &out, width: func() int { return 200 }}
	now := time.Now()
	p.name, p.unit, p.total, p.start = "Processing", "photos", 14409, now.Add(-100*time.Second)
	p.add(1440, 5e9, "2019/Alps")
	p.failed()
	if got, want := p.status(now), "Processing | 1,440 of 14,409 (9%) | 14.4/s | 50.0 MB/s | errors: 1 | about 15m01s left | 2019/Alps"; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	p.draw("status")
	_, _ = p.Write([]byte("a log line\n"))
	if got := out.String(); !strings.HasPrefix(got, "status\r\x1b[Ka log line\nProcessing") {
		t.Errorf("%q", got)
	}
	over := p.begin("big.mp4")
	if s := p.slow(now.Add(time.Second)); len(s) != 0 {
		t.Error("too early", s)
	}
	if s := p.slow(now.Add(time.Minute)); len(s) != 1 {
		t.Error("not mentioned", s)
	}
	if s := p.slow(now.Add(time.Hour)); len(s) != 0 {
		t.Error("mentioned twice", s)
	}
	over()
}

func TestFormat(t *testing.T) {
	for got, want := range map[string]string{
		number(0): "0", number(999): "999", number(1000): "1,000", number(1234567): "1,234,567",
		duration(1500 * time.Millisecond): "1.5s", duration(75 * time.Second): "1m15s", duration(3*time.Hour + 4*time.Minute): "3h04m",
		size(2500): "2 KB", size(279158784): "279.2 MB", shorten("Größe\n123", 8): "Größe...", shorten("abc", 3): "abc",
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestSummary(t *testing.T) {
	base := filepath.Join(t.TempDir(), "cache")
	list := base + "-failed.txt"
	s := &summary{start: time.Now(), added: 20, changed: 1, moved: 2, restored: 3}
	for i := range 15 {
		s.fail(fmt.Sprintf("%02d.jpg", i), "bad\npicture")
	}
	text := strings.Join(s.lines(1026, base), "\n")
	for _, want := range []string{"1,026 photos", "      20 new", "   1,000 unchanged", "  09.jpg: bad picture\n  ... and 5 more", list} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in\n%s", want, text)
		}
	}
	if b, _ := os.ReadFile(list); strings.Count(string(b), "\n") != 15 {
		t.Errorf("%s", b)
	}
	s.failures = nil
	s.lines(1026, base)
	if _, err := os.Stat(list); err == nil {
		t.Error("the old list is still there")
	}
}
