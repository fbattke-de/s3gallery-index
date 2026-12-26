package main

import (
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/term"
)

const slowFile = 20 * time.Second

// progress shows what the program is doing: in a terminal as a line that is updated every
// second, otherwise (output to a file) as a new line now and then. The zero value is silent.
type progress struct {
	mu       sync.Mutex
	out      io.Writer
	width    func() int // nil without a terminal
	shown    bool
	stop     chan struct{}
	name     string // of the current phase
	unit     string
	start    time.Time
	done     int
	total    int // 0 when unknown
	bytes    int64
	errors   int
	folder   string
	running  map[string]time.Time
	reported map[string]bool
}

// open takes over the log, so that log lines and the status line don't mix.
func (p *progress) open(f *os.File) {
	p.out = f
	every := 15 * time.Second
	if fd := int(f.Fd()); term.IsTerminal(fd) && os.Getenv("TERM") != "dumb" {
		every = time.Second
		p.width = func() int {
			w, _, err := term.GetSize(fd)
			if err != nil || w < 20 {
				return 80
			}
			return w
		}
	}
	p.stop = make(chan struct{})
	log.SetOutput(p)
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		last := time.Now()
		for {
			select {
			case <-p.stop:
				return
			case now := <-ticker.C:
				for _, path := range p.slow(now) {
					log.Printf("Still busy with %s", path)
				}
				if now.Sub(last) < every-time.Second/2 {
					continue
				}
				last = now
				p.mu.Lock()
				line := p.status(now)
				if p.width != nil {
					p.draw(line)
				}
				p.mu.Unlock()
				if p.width == nil && line != "" {
					log.Print(line)
				}
			}
		}
	}()
}

func (p *progress) close() {
	if p.stop == nil {
		return
	}
	close(p.stop)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stop, p.name = nil, ""
	p.clear()
	log.SetOutput(p.out)
}

// Write prints a log line above the status line.
func (p *progress) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	again := p.shown
	p.clear()
	n, err := p.out.Write(b)
	if again {
		p.draw(p.status(time.Now()))
	}
	return n, err
}

func (p *progress) clear() {
	if p.shown {
		_, _ = io.WriteString(p.out, "\r\x1b[K")
		p.shown = false
	}
}

func (p *progress) draw(line string) {
	p.clear()
	if line != "" {
		_, _ = io.WriteString(p.out, shorten(line, p.width()-1))
		p.shown = true
	}
}

// phase ends the current phase and starts the next one.
func (p *progress) phase(name, unit string, total int) {
	p.end("")
	p.mu.Lock()
	p.name, p.unit, p.total, p.start = name, unit, total, time.Now()
	p.done, p.bytes, p.errors, p.folder = 0, 0, 0, ""
	if p.width != nil {
		p.draw(p.status(p.start))
	}
	silent := p.out == nil || p.width != nil
	p.mu.Unlock()
	if !silent {
		log.Print(name, " ...")
	}
}

// end reports how long the phase took and what came out of it.
func (p *progress) end(result string) {
	p.mu.Lock()
	name, took := p.name, time.Since(p.start)
	if result == "" && p.done > 0 {
		result = number(p.done) + " " + p.unit
	}
	p.name = ""
	p.clear()
	p.mu.Unlock()
	if name == "" || p.out == nil || result == "" && p.width == nil && took < time.Second {
		return
	}
	if result != "" {
		name += ": " + result
	}
	log.Printf("%s (%s)", name, duration(took))
}

func (p *progress) add(n int, bytes int64, folder string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.done += n
	p.bytes += bytes
	p.folder = folder
}

func (p *progress) failed() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.errors++
}

// begin notes that work on a file starts. The result is called when it is over.
func (p *progress) begin(path string) func() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.running == nil {
		p.running, p.reported = map[string]time.Time{}, map[string]bool{}
	}
	p.running[path] = time.Now()
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		delete(p.running, path)
		delete(p.reported, path)
	}
}

// slow returns files that take unusually long, each of them once.
func (p *progress) slow(now time.Time) (paths []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for path, since := range p.running {
		if now.Sub(since) > slowFile && !p.reported[path] {
			p.reported[path] = true
			paths = append(paths, path)
		}
	}
	return paths
}

func (p *progress) status(now time.Time) string {
	if p.name == "" {
		return ""
	}
	took := now.Sub(p.start)
	parts := []string{p.name}
	if p.total > 0 {
		parts = append(parts, fmt.Sprintf("%s of %s (%d%%)", number(p.done), number(p.total), p.done*100/p.total))
	} else if p.done > 0 {
		parts = append(parts, number(p.done)+" "+p.unit)
	}
	if s := took.Seconds(); p.bytes > 0 && s >= 1 {
		parts = append(parts, fmt.Sprintf("%.1f/s", float64(p.done)/s), fmt.Sprintf("%.1f MB/s", float64(p.bytes)/1e6/s))
	}
	if p.errors > 0 {
		parts = append(parts, "errors: "+number(p.errors))
	}
	if p.total > 0 && p.done > 0 && took > 3*time.Second {
		left := time.Duration(float64(took) / float64(p.done) * float64(p.total-p.done))
		parts = append(parts, "about "+duration(left)+" left")
	} else {
		parts = append(parts, duration(took))
	}
	if p.folder != "" {
		parts = append(parts, p.folder)
	}
	return strings.Join(parts, " | ")
}

func shorten(s string, width int) string {
	s = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return '?'
		}
		return r
	}, s)
	if utf8.RuneCountInString(s) <= width {
		return s
	}
	return string([]rune(s)[:max(0, width-3)]) + "..."
}

// number writes 14409 as 14,409.
func number(n int) string {
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func duration(d time.Duration) string {
	switch {
	case d < 10*time.Second:
		return fmt.Sprintf("%.1fs", d.Seconds())
	case d < time.Minute:
		return fmt.Sprintf("%.0fs", d.Seconds())
	case d < time.Hour:
		d = d.Round(time.Second)
		return fmt.Sprintf("%dm%02ds", d/time.Minute, d%time.Minute/time.Second)
	}
	d = d.Round(time.Minute)
	return fmt.Sprintf("%dh%02dm", d/time.Hour, d%time.Hour/time.Minute)
}

func size(n int64) string {
	switch {
	case n >= 1e9:
		return fmt.Sprintf("%.1f GB", float64(n)/1e9)
	case n >= 1e6:
		return fmt.Sprintf("%.1f MB", float64(n)/1e6)
	}
	return fmt.Sprintf("%.0f KB", float64(n)/1e3)
}
