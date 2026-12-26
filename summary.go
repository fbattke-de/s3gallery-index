package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fbattke-de/s3gallery-index/index"
)

// at most this many unreadable files are shown, all of them are in a file
const failuresShown = 10

// summary collects what a run did.
type summary struct {
	start                       time.Time
	added, changed              int // to be processed
	finished                    int // of those
	moved, copied, restored     int
	removed                     int
	writtenFiles                int
	writtenBytes                int64
	indexSize, thumbs, previews int64
	mu                          sync.Mutex
	failures                    map[string]string // reason by path, also from previous runs
}

func (s *summary) wrote(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writtenFiles++
	s.writtenBytes += int64(n)
}

func (s *summary) fail(path, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failures == nil {
		s.failures = map[string]string{}
	}
	s.failures[path] = strings.Join(strings.Fields(reason), " ")
}

// published returns the paths of the last published index, nil when there is none.
func (a *app) published(ctx context.Context) map[string]bool {
	m, err := a.readManifest(ctx)
	if err != nil || m.Index == "" || m.Version != index.Version {
		return nil
	}
	b, err := a.read(ctx, m.Index)
	if err != nil {
		return nil
	}
	ix, err := index.Read(bytes.NewReader(b))
	if err != nil {
		return nil
	}
	paths := make(map[string]bool, len(ix.Items))
	for _, it := range ix.Items {
		paths[strings.TrimPrefix(ix.Dirs[it.Dir]+"/"+it.Name, "/")] = true
	}
	return paths
}

// lines describes the finished run. The complete list of failures goes to the file failed.
func (s *summary) lines(files int, failed string) []string {
	unchanged := files - s.added - s.changed - s.moved - s.copied - s.restored
	l := []string{fmt.Sprintf("Finished in %s: %s photos and videos", duration(time.Since(s.start)), number(files))}
	for _, c := range []struct {
		n    int
		what string
	}{
		{s.added, "new"}, {s.changed, "changed, or processed again"}, {max(0, unchanged), "unchanged"},
		{s.moved, "moved or renamed"}, {s.copied, "copies of known photos"},
		{s.restored, "taken over from the index folder"}, {s.removed, "no longer in the library"},
	} {
		if c.n > 0 {
			l = append(l, fmt.Sprintf("  %8s %s", number(c.n), c.what))
		}
	}
	l = append(l, fmt.Sprintf("Index %s, thumbnails %s, screen-sized pictures %s", size(s.indexSize), size(s.thumbs), size(s.previews)))
	if s.writtenFiles == 0 {
		l = append(l, "Nothing was written to the index folder")
	} else {
		l = append(l, fmt.Sprintf("Written to the index folder: %s files, %s", number(s.writtenFiles), size(s.writtenBytes)))
	}
	if len(s.failures) == 0 {
		_ = os.Remove(failed)
		return l
	}
	var all []string
	for path, reason := range s.failures {
		all = append(all, path+": "+reason)
	}
	sort.Strings(all)
	l = append(l, fmt.Sprintf("Without a thumbnail, because they could not be read: %s. --retry-failed tries them again.", number(len(all))))
	for i, f := range all {
		if i == failuresShown {
			l = append(l, fmt.Sprintf("  ... and %s more", number(len(all)-i)))
			break
		}
		l = append(l, "  "+f)
	}
	if err := os.WriteFile(failed, []byte(strings.Join(all, "\n")+"\n"), 0o600); err != nil {
		return append(l, fmt.Sprintf("The complete list could not be saved: %v", err))
	}
	return append(l, "Complete list: "+failed)
}

func (s *summary) print(files int, failed string) {
	for _, l := range s.lines(files, failed) {
		log.Print(l)
	}
}
