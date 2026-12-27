package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/fs/config/configfile"

	"github.com/fbattke-de/s3gallery-index/index"
)

// noisyLibrary has photos that all get a preview.
func noisyLibrary(t *testing.T, dir string, photos int) (lib, out string) {
	t.Helper()
	t.Setenv("TMPDIR", dir)
	configfile.Install()
	lib = filepath.Join(dir, "lib")
	noise := image.NewRGBA(image.Rect(0, 0, 300, 200))
	_, _ = rand.New(rand.NewSource(1)).Read(noise.Pix)
	_ = os.MkdirAll(lib, 0o755)
	for i := range photos {
		var b bytes.Buffer
		noise.Pix[0] = byte(i)
		noise.Pix[1000] = byte(i * 7)
		_ = jpeg.Encode(&b, noise, &jpeg.Options{Quality: 60 + i%30})
		name := fmt.Sprintf("IMG_2020%02d01_1200%02d.jpg", 1+i%4, i)
		if err := os.WriteFile(filepath.Join(lib, name), b.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return lib, filepath.Join(lib, index.FolderName)
}

func repairApp(lib string) *app {
	return &app{library: lib, dest: filepath.Join(lib, index.FolderName), thumbPx: 50, previewPx: 100, previewOver: 1000, memory: newMemory(1024 * mb)}
}

// runRepair returns how many photos were processed.
func runRepair(t *testing.T, a *app, cache string) int {
	t.Helper()
	// one job, so that packs get the same content and name every time
	if err := a.run(context.Background(), cache, "", 1, time.Hour, false); err != nil {
		t.Fatal(err)
	}
	return a.summary.finished
}

func snapshot(t *testing.T, out string) map[string]string {
	t.Helper()
	m := map[string]string{}
	if err := filepath.Walk(out, func(p string, st os.FileInfo, err error) error {
		if err == nil && st.Mode().IsRegular() {
			m[strings.TrimPrefix(p, out+"/")] = fmt.Sprint(st.Size(), st.ModTime().UnixNano())
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return m
}

var hashInName = regexp.MustCompile(`([0-9a-f]{16})\.(pack|bin\.gz)$`)

// checkFiles makes sure that every file with a final name is complete.
func checkFiles(t *testing.T, out string) {
	t.Helper()
	for name := range snapshot(t, out) {
		b, err := os.ReadFile(filepath.Join(out, name))
		if err != nil {
			t.Fatal(err)
		}
		if m := hashInName.FindStringSubmatch(name); m != nil {
			if sum := sha256.Sum256(b); hex.EncodeToString(sum[:8]) != m[1] {
				t.Errorf("%s has other content than its name says (%d bytes)", name, len(b))
			}
		} else if name == index.ManifestName {
			if !json.Valid(b) {
				t.Errorf("the manifest is incomplete: %q", b)
			}
		} else if !isUnfinished(name) {
			t.Errorf("unexpected file %s", name)
		}
	}
}

// checkIndex makes sure that all photos are listed and all their pictures can be read.
func checkIndex(t *testing.T, out string, photos int) {
	t.Helper()
	var m index.Manifest
	b, _ := os.ReadFile(filepath.Join(out, index.ManifestName))
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(filepath.Join(out, m.Index))
	ix, err := index.Read(bytes.NewReader(b))
	if err != nil || len(ix.Items) != photos {
		t.Fatalf("index: %v", err)
	}
	picture := func(p index.Pack, off, n uint32) {
		b, err := os.ReadFile(filepath.Join(out, p.Name))
		if err != nil || len(b) != int(p.Size) || int(off+n) > len(b) {
			t.Fatalf("%s: %v, %d bytes, want %d", p.Name, err, len(b), p.Size)
		}
		if _, err := jpeg.Decode(bytes.NewReader(b[off:][:n])); err != nil {
			t.Fatalf("%s at %d: %v", p.Name, off, err)
		}
	}
	for _, it := range ix.Items {
		if it.Pack < 0 || it.PreviewPack < 0 {
			t.Fatalf("%s has no pictures", it.Name)
		}
		picture(ix.Packs[it.Pack], it.Off, it.Len)
		picture(ix.PreviewPacks[it.PreviewPack], it.PreviewOff, it.PreviewLen)
	}
}

func TestRepairDamagedFiles(t *testing.T) {
	const photos = 12
	for _, kind := range []string{"previews/*.pack", "packs/2020-02-*.pack", "index-*.bin.gz", "manifest.json"} {
		for _, keep := range []string{"half", "all but one byte", "nothing"} {
			for _, lostCache := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/lostCache=%v", strings.ReplaceAll(kind, "/", "_"), keep, lostCache), func(t *testing.T) {
					dir := t.TempDir()
					lib, out := noisyLibrary(t, dir, photos)
					cache := filepath.Join(dir, "cache")
					if n := runRepair(t, repairApp(lib), cache); n != photos {
						t.Fatalf("processed %d", n)
					}
					before := snapshot(t, out)
					found, _ := filepath.Glob(filepath.Join(out, kind))
					if len(found) != 1 {
						t.Fatalf("%d files", len(found))
					}
					st, _ := os.Stat(found[0])
					size := map[string]int64{"half": st.Size() / 2, "all but one byte": st.Size() - 1}[keep]
					if err := os.Truncate(found[0], size); err != nil {
						t.Fatal(err)
					}
					if lostCache {
						_ = os.RemoveAll(cache)
					}
					n := runRepair(t, repairApp(lib), cache)
					if !lostCache {
						want := 0
						if strings.HasPrefix(kind, "previews") {
							want = photos
						}
						if n != want {
							t.Errorf("processed %d photos, want %d", n, want)
						}
					} else if strings.HasPrefix(kind, "packs") && n != photos/4 {
						t.Errorf("processed %d photos, want only those of the damaged pack", n)
					}
					checkFiles(t, out)
					checkIndex(t, out, photos)
					after := snapshot(t, out)
					for name, v := range before {
						if filepath.Join(out, name) != found[0] && !strings.HasPrefix(name, "index-") && name != index.ManifestName &&
							!strings.HasPrefix(name, "previews") && after[name] != v {
							t.Errorf("%s was undamaged, but written again", name)
						}
					}
					if n := runRepair(t, repairApp(lib), cache); n != 0 {
						t.Errorf("processed %d photos again", n)
					}
					if again := snapshot(t, out); fmt.Sprint(again) != fmt.Sprint(after) {
						t.Errorf("another run changed files:\n%v\n%v", after, again)
					}
				})
			}
		}
	}
}

// A pack may be longer than its photos need, because others were deleted.
func TestUnusedEndIsNoDamage(t *testing.T) {
	dir := t.TempDir()
	lib, out := noisyLibrary(t, dir, 6)
	cache := filepath.Join(dir, "cache")
	runRepair(t, repairApp(lib), cache)
	photos, _ := filepath.Glob(filepath.Join(lib, "*.jpg"))
	_ = os.Remove(photos[0])
	_ = os.Remove(photos[5])
	if n := runRepair(t, repairApp(lib), cache); n != 0 {
		t.Errorf("processed %d photos", n)
	}
	checkIndex(t, out, 4)
}

func TestRemoveUnfinished(t *testing.T) {
	dir := t.TempDir()
	lib, out := noisyLibrary(t, dir, 4)
	cache := filepath.Join(dir, "cache")
	runRepair(t, repairApp(lib), cache)
	before := snapshot(t, out)
	for _, name := range []string{"packs/2020-01-0123456789abcdef.pack.tmp", "previews/0123456789abcdef.pack.tmp", "index-0123456789abcdef.bin.gz.tmp", "manifest.json.tmp"} {
		if err := os.WriteFile(filepath.Join(out, name), []byte("half"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runRepair(t, repairApp(lib), cache)
	if after := snapshot(t, out); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("got %v, want %v", after, before)
	}
}

// TestKilledRun is the program that TestKill kills.
func TestKilledRun(t *testing.T) {
	lib := os.Getenv("KILL_LIBRARY")
	if lib == "" {
		t.Skip("only started by TestKill")
	}
	configfile.Install()
	a := repairApp(lib)
	a.staging.inPlace.Store(os.Getenv("KILL_IN_PLACE") != "")
	_ = a.run(context.Background(), os.Getenv("KILL_CACHE"), "", 2, 30*time.Millisecond, false)
}

func TestKill(t *testing.T) {
	const photos = 40
	for _, inPlace := range []string{"", "yes"} {
		t.Run("inPlace="+inPlace, func(t *testing.T) {
			dir := t.TempDir()
			lib, out := noisyLibrary(t, dir, photos)
			cache := filepath.Join(dir, "cache")
			random := rand.New(rand.NewSource(1))
			killed, leftovers := 0, 0
			start := func() *exec.Cmd {
				c := exec.Command(os.Args[0], "-test.run=^TestKilledRun$")
				c.Env = append(os.Environ(), "KILL_LIBRARY="+lib, "KILL_CACHE="+cache, "KILL_IN_PLACE="+inPlace)
				if err := c.Start(); err != nil {
					t.Fatal(err)
				}
				return c
			}
			// how long a run takes depends on the computer
			begin := time.Now()
			if err := start().Wait(); err != nil {
				t.Fatal(err)
			}
			full := time.Since(begin)
			for i := range 60 {
				if i%6 == 0 {
					_ = os.RemoveAll(out)
					_ = os.RemoveAll(cache)
				}
				c := start()
				timer := time.AfterFunc(time.Duration(random.Int63n(int64(full))), func() { _ = c.Process.Kill() })
				if c.Wait() != nil {
					killed++
				}
				timer.Stop()
				if _, err := os.Stat(out); err != nil {
					continue
				}
				checkFiles(t, out)
				for name := range snapshot(t, out) {
					if isUnfinished(name) {
						leftovers++
					}
				}
			}
			t.Logf("killed %d times, %d unfinished files", killed, leftovers)
			if killed < 10 {
				t.Errorf("only killed %d times", killed)
			}
			if inPlace == "" && leftovers > 0 {
				t.Errorf("%d unfinished files in the index folder", leftovers)
			}
			runRepair(t, repairApp(lib), cache)
			checkFiles(t, out)
			checkIndex(t, out, photos)
			after := snapshot(t, out)
			for name := range after {
				if isUnfinished(name) {
					t.Errorf("%s is still there", name)
				}
			}
			if n := runRepair(t, repairApp(lib), cache); n != 0 || fmt.Sprint(snapshot(t, out)) != fmt.Sprint(after) {
				t.Errorf("another run processed %d photos or changed files", n)
			}
		})
	}
}
