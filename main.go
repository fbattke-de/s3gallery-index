// s3gallery-index prepares a photo library on an rclone remote for the gallery app.
// It never changes photos and writes only to the index folder. The library can be a local
// folder that is synced to the remote afterwards, or the remote itself.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	_ "github.com/rclone/rclone/backend/alias"
	_ "github.com/rclone/rclone/backend/crypt"
	_ "github.com/rclone/rclone/backend/local"
	_ "github.com/rclone/rclone/backend/s3"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configfile"
	"github.com/rclone/rclone/fs/filter"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/fs/walk"
	bolt "go.etcd.io/bbolt"

	"github.com/fbattke-de/s3gallery-index/index"
	"github.com/fbattke-de/s3gallery-index/internal/places"
)

const (
	perPack   = 250
	orphanAge = 14 * 24 * time.Hour
)

// version is set when building: -ldflags "-X main.version=$(git rev-parse --short HEAD)"
var version = "unknown"

var (
	filesBucket  = []byte("files")
	thumbsBucket = []byte("thumbs")
	orphanBucket = []byte("orphans")
)

// record is what the local cache knows about one library file.
type record struct {
	Size, RemoteTime int64
	FileTime         int64
	Preview          string // key of a single file, only from older versions
	PrevPack         string // "" : none
	PrevOff, PrevLen uint32
	PreviewSet       string // settings the preview was made with
	Failed           string // why there is no thumbnail
	Content          string // of a failed file, see contentOf; empty if not known yet
	Meta
}

type file struct {
	path  string // relative to the library, with /
	size  int64
	mtime int64
	obj   fs.Object
	local string
	guess int64
}

type patterns []string

func (p *patterns) String() string     { return strings.Join(*p, " ") }
func (p *patterns) Set(s string) error { *p = append(*p, s); return nil }

type app struct {
	library, dest string
	lib, out      fs.Fs
	local         string
	db            *bolt.DB
	exclude       []string
	excludeFrom   string
	thumbPx       int
	previewPx     int
	previewOver   int64
	files         []*file
	memory        *memory
	previews      *previewWriter
	staging       staging
	progress      progress
	summary       summary
}

func main() {
	log.SetFlags(log.Ltime)
	library := flag.String("library", "", "photo library: a local folder such as ~/Pictures, or an rclone remote such as secret:Fotos")
	dest := flag.String("index", "", "folder for index and thumbnails (default: .s3gallery inside the library)")
	local := flag.String("local", "", "for a remote library: the same photos on this computer; saves downloading them")
	cache := flag.String("cache", "", "cache folder (default ~/.cache/s3gallery)")
	only := flag.String("only", "", "only index paths starting with this, e.g. 2024/ (for a first try)")
	var exclude patterns
	flag.Var(&exclude, "exclude", "leave out files matching this rclone pattern; can be repeated")
	excludeFrom := flag.String("exclude-from", "", "file with rclone exclude patterns")
	thumb := flag.Int("thumb-size", 400, "longer side of the thumbnails in pixels")
	jobs := flag.Int("jobs", runtime.NumCPU(), "pictures processed at the same time")
	memMB := flag.Int64("memory", 0, "memory for decoding pictures in MB (default: a quarter of what is free, 1000 to 4000)")
	previewPx := flag.Int("preview-size", 1600, "longer side of the full-screen version in pixels")
	previewOver := flag.Int64("preview-over", 1000, "make a full-screen version for files larger than this many KB")
	every := flag.Duration("publish-every", 20*time.Minute, "publish intermediate results this often")
	retry := flag.Bool("retry-failed", false, "try unreadable files again")
	flag.Parse()
	if *library == "" || flag.NArg() > 0 {
		flag.Usage()
		os.Exit(2)
	}
	if *dest == "" {
		*dest = join(*library, index.FolderName)
	}
	ctx := stopOnSignal()
	a := &app{library: strings.TrimSuffix(*library, "/"), dest: strings.TrimSuffix(*dest, "/"), local: *local,
		exclude: exclude, excludeFrom: *excludeFrom, thumbPx: *thumb, previewPx: *previewPx, previewOver: *previewOver * 1000}
	limit := defaultMemory()
	if *memMB > 0 {
		limit = *memMB * mb
	}
	a.memory = newMemory(limit)
	a.memory.limitRuntime()
	a.progress.open(os.Stderr)
	log.Printf("s3gallery-index %s, %d jobs, %s for decoding. Ctrl+C stops, the next run continues.", version, max(1, *jobs), size(limit))
	err := a.run(ctx, *cache, *only, max(1, *jobs), *every, *retry)
	a.progress.close()
	if err != nil {
		if errors.Is(err, errStopped) || ctx.Err() != nil {
			log.Printf("Stopped after %s, %s photos were processed. The next run continues here.",
				duration(time.Since(a.summary.start)), number(a.summary.finished))
			os.Exit(130)
		}
		log.Fatal("Error: ", err)
	}
}

// stopOnSignal returns a context that ends with Ctrl+C. The second Ctrl+C ends the program at once.
func stopOnSignal() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-signals
		signal.Stop(signals)
		cancel()
		log.Print("Stopping, saving finished photos ... (Ctrl+C again: stop at once)")
	}()
	return ctx
}

func (a *app) run(ctx context.Context, cache, only string, jobs int, every time.Duration, retry bool) (err error) {
	a.summary.start = time.Now()
	ci := fs.GetConfig(ctx)
	ci.LogLevel = fs.LogLevelCritical // errors that matter are returned and reported below
	configfile.Install()
	ci.UseServerModTime = true // else S3 needs one extra request per file

	typedLibrary, typedDest := a.library, a.dest
	a.library, a.dest = canonical(a.library), canonical(a.dest)
	if !separate(a.library, a.dest) {
		return errors.New("inside the library, the index needs a hidden folder such as " + index.FolderName)
	}
	if a.lib, err = fs.NewFs(ctx, a.library); err != nil {
		return fmt.Errorf("library: %w", err)
	}
	if a.local == "" && a.lib.Features().IsLocal {
		a.local = a.lib.Root()
	}
	if a.out, err = fs.NewFs(ctx, a.dest); err != nil {
		return fmt.Errorf("index folder: %w", err)
	}
	if err = a.checkDest(ctx); err != nil {
		return err
	}
	if cache == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return err
		}
		cache = filepath.Join(base, "s3gallery")
	}
	if err = os.MkdirAll(cache, 0o700); err != nil {
		return err
	}
	dbPath := databasePath(cache, a.library, a.dest)
	if err = adoptDatabase(cache, typedLibrary, typedDest, dbPath); err != nil {
		return err
	}
	log.Printf("Library: %s", a.library)
	log.Printf("Index folder: %s", a.dest)
	log.Printf("Cache: %s", dbPath)
	if a.db, err = openCache(ctx, dbPath, &a.progress); err != nil {
		return err
	}
	defer func() { _ = a.db.Close() }()
	a.previews = &previewWriter{a: a}
	if err = a.db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{filesBucket, thumbsBucket, orphanBucket} {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}

	// /tmp is often in memory. The database is locked, so anything left in here is from an aborted run.
	tmp := strings.TrimSuffix(dbPath, ".db") + "-tmp"
	if err = os.RemoveAll(tmp); err != nil {
		return err
	}
	if err = os.MkdirAll(tmp, 0o700); err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	a.staging.dir = tmp
	// also for the tools started from here
	for k, v := range map[string]string{"TMPDIR": tmp, "MAGICK_TEMPORARY_PATH": tmp, "MAGICK_MEMORY_LIMIT": "400MiB", "MAGICK_MAP_LIMIT": "400MiB", "MAGICK_THREAD_LIMIT": "1"} {
		if err = os.Setenv(k, v); err != nil {
			return err
		}
	}

	a.progress.phase("Reading the library", "photos and videos", 0)
	if err = a.list(ctx, only); err != nil {
		return err
	}
	a.progress.phase("Comparing with the cache", "", 0)
	if err = a.takeOver(ctx); err != nil {
		return err
	}
	a.progress.phase("Checking the index folder", "", 0)
	before := a.published(ctx)
	for _, f := range a.files {
		delete(before, f.path)
	}
	a.summary.removed = max(0, len(before)-a.summary.moved)
	existing, err := a.listDest(ctx)
	if err != nil {
		return err
	}
	a.removeUnfinished(ctx, existing)
	todo, err := a.outdated(ctx, retry, existing)
	if err != nil {
		return err
	}
	download := int64(0)
	for _, f := range todo {
		if f.local == "" {
			download += f.size
		}
	}
	a.progress.end(fmt.Sprintf("%s to process, %s are up to date", number(len(todo)), number(len(a.files)-len(todo))))
	if download > 0 {
		log.Printf("%s will be downloaded for that", size(download))
	}
	missingTools(todo)

	if len(todo) > 0 {
		a.progress.phase("Processing", "photos and videos", len(todo))
	}
	err = a.processAll(ctx, todo, jobs, every)
	// also when stopped, to keep what is done
	if e := a.previews.flush(context.WithoutCancel(ctx)); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err = a.publish(ctx, true); err != nil {
		return err
	}
	a.progress.end("")
	a.summary.print(len(a.files), strings.TrimSuffix(dbPath, ".db"))
	return nil
}

func join(remote, name string) string {
	if strings.HasSuffix(remote, ":") || strings.HasSuffix(remote, "/") {
		return remote + name
	}
	return remote + "/" + name
}

// separate tells whether listing the library never returns index files: the index is
// either somewhere else or in a hidden folder, which list skips.
func separate(library, dest string) bool {
	lib, out := join(library, ""), join(dest, "")
	if strings.HasPrefix(lib, out) {
		return false
	}
	return !strings.HasPrefix(out, lib) || hidden(strings.TrimPrefix(out, lib))
}

// checkDest refuses folders that hold something else, because old index files get deleted.
func (a *app) checkDest(ctx context.Context) error {
	entries, err := a.out.List(ctx, "")
	if errors.Is(err, fs.ErrorDirNotFound) || len(entries) == 0 && err == nil {
		return nil
	}
	if err != nil {
		return fmt.Errorf("index folder: %w", err)
	}
	for _, e := range entries {
		if n := e.Remote(); !ours(n) && !isUnfinished(n) && n != "packs" && n != "previews" {
			return fmt.Errorf("%s contains %q, which is not part of an index. Please choose an empty folder", a.dest, n)
		}
	}
	return nil
}

func ours(name string) bool {
	return name == index.ManifestName ||
		strings.HasPrefix(name, "index-") && strings.HasSuffix(name, ".bin.gz") ||
		strings.HasPrefix(name, "packs/") && strings.HasSuffix(name, ".pack") ||
		strings.HasPrefix(name, "previews/") && strings.HasSuffix(name, ".pack") || isLegacyPreview(name)
}

// listDest returns name and size of all files in the index folder.
func (a *app) listDest(ctx context.Context) (map[string]int64, error) {
	existing := map[string]int64{}
	err := walk.ListR(ctx, a.out, "", true, -1, walk.ListObjects, func(entries fs.DirEntries) error {
		for _, e := range entries {
			existing[e.Remote()] = e.Size()
		}
		return nil
	})
	if errors.Is(err, fs.ErrorDirNotFound) {
		err = nil
	}
	return existing, err
}

func (a *app) list(ctx context.Context, only string) error {
	opt := filter.Opt
	opt.ExcludeRule = append([]string{"Originals/**", ".picasaoriginals/**"}, a.exclude...) // Picasa's backups
	if a.excludeFrom != "" {
		opt.ExcludeFrom = []string{a.excludeFrom}
	}
	rules, err := filter.NewFilter(&opt)
	if err != nil {
		return fmt.Errorf("exclude rules: %w", err)
	}
	ctx = filter.ReplaceConfig(ctx, rules)
	var mu sync.Mutex
	err = walk.ListR(ctx, a.lib, "", false, -1, walk.ListObjects, func(entries fs.DirEntries) error {
		mu.Lock()
		defer mu.Unlock()
		for _, e := range entries {
			if ctx.Err() != nil {
				return errStopped
			}
			o, ok := e.(fs.Object)
			if !ok || o.Size() <= 0 || !strings.HasPrefix(o.Remote(), only) {
				continue
			}
			if _, ok := types[ext(o.Remote())]; !ok || hidden(o.Remote()) {
				continue
			}
			f := &file{path: o.Remote(), size: o.Size(), mtime: o.ModTime(ctx).UnixMilli(), obj: o}
			f.guess = f.mtime
			if a.local != "" {
				p := filepath.Join(a.local, filepath.FromSlash(f.path))
				if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Size() == f.size {
					f.local, f.guess = p, st.ModTime().UnixMilli()
				}
			}
			if t := dateFromName(filepath.Base(f.path)); t != 0 {
				f.guess = t
			}
			a.files = append(a.files, f)
			a.progress.add(1, 0, path.Dir(f.path))
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("listing the library: %w", err)
	}
	if len(a.files) == 0 {
		return errors.New("no photos found, nothing changed")
	}
	// newest first, so an intermediate index is already useful
	sort.Slice(a.files, func(i, j int) bool {
		if a.files[i].guess != a.files[j].guess {
			return a.files[i].guess > a.files[j].guess
		}
		return a.files[i].path < a.files[j].path
	})
	return nil
}

func hidden(p string) bool { return strings.HasPrefix(p, ".") || strings.Contains(p, "/.") }

func (a *app) previewSet() string {
	return fmt.Sprintf("%d/%dq%d/%d", a.thumbPx, a.previewPx, previewQuality, a.previewOver)
}

func getRecord(tx *bolt.Tx, path string) *record {
	b := tx.Bucket(filesBucket).Get([]byte(path))
	if b == nil {
		return nil
	}
	r := &record{}
	if gob.NewDecoder(bytes.NewReader(b)).Decode(r) != nil {
		return nil
	}
	return r
}

func (a *app) outdated(ctx context.Context, retry bool, existing map[string]int64) (todo []*file, err error) {
	records := make([]*record, len(a.files))
	packs := previewNeeds{}
	if err = a.db.View(func(tx *bolt.Tx) error {
		for i, f := range a.files {
			if ctx.Err() != nil {
				return errStopped
			}
			records[i] = getRecord(tx, f.path)
			packs.add(records[i])
		}
		return nil
	}); err != nil {
		return nil, err
	}
	for name, n := range packs {
		if have, ok := existing[name]; ok && have < n {
			log.Printf("%s is damaged: it has %d bytes instead of at least %d. Its photos are processed again.", name, have, n)
		}
	}
	for i, f := range a.files {
		r := records[i]
		if r == nil || r.Size != f.size || r.RemoteTime != f.mtime || r.PreviewSet != a.previewSet() ||
			retry && r.Failed != "" || !packs.complete(r.PrevPack, existing) {
			todo = append(todo, f)
			if r == nil {
				a.summary.count(f.path, &a.summary.added)
			} else {
				a.summary.count(f.path, &a.summary.changed)
			}
		} else if r.Failed != "" && r.Content == "" { // from an older version, or it could not be read
			if a.examine(ctx, f, f.local, r); ctx.Err() != nil {
				return nil, errStopped
			}
			if r.Content == contentMedia && canBeTIFF(ext(f.path)) { // older versions could not develop it
				todo = append(todo, f)
				a.summary.count(f.path, &a.summary.changed)
				continue
			}
			if r.Content != "" {
				if err := a.store([]pending{{f.path, r, nil}}); err != nil {
					return nil, err
				}
			}
		}
	}
	return todo, nil
}

func (a *app) processAll(ctx context.Context, todo []*file, jobs int, every time.Duration) error {
	var done, netErrors atomic.Int64
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	work := make(chan *file)
	var wg sync.WaitGroup
	for range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for f := range work {
				over := a.progress.begin(f.path)
				bad, err := a.processOne(ctx, f)
				over()
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					log.Printf("%s: %v", f.path, err)
					a.progress.failed()
					if netErrors.Add(1) >= 50 {
						cancel(errors.New("too many transfer errors, please run again later"))
						return
					}
				} else if bad {
					a.progress.failed()
				}
				if err == nil {
					done.Add(1)
				}
				a.progress.add(1, f.size, path.Dir(f.path))
			}
		}()
	}
	publish := time.NewTicker(every)
	defer publish.Stop()
	for i := 0; i < len(todo); {
		select {
		case work <- todo[i]:
			i++
		case <-ctx.Done():
			i = len(todo)
		case <-publish.C:
			if err := a.publish(ctx, false); err != nil && ctx.Err() == nil {
				log.Printf("intermediate publish: %v", err)
			}
		}
	}
	close(work)
	wg.Wait()
	a.summary.finished = int(done.Load())
	if ctx.Err() != nil {
		if err := context.Cause(ctx); !errors.Is(err, context.Canceled) {
			return err
		}
		return errStopped
	}
	if n := netErrors.Load(); n > 0 {
		log.Printf("%d files had transfer errors and are left for the next run", n)
	}
	return nil
}

// processOne reports bad for an unreadable picture and an error for a failed transfer.
func (a *app) processOne(ctx context.Context, f *file) (bad bool, err error) {
	if a.upgrade(ctx, f) {
		return false, nil
	}
	local := f.local
	rec := &record{Size: f.size, RemoteTime: f.mtime, PreviewSet: a.previewSet()}
	if local == "" {
		tmp, err := os.CreateTemp("", "s3gallery-*."+ext(f.path))
		if err != nil {
			return false, err
		}
		defer func() { _ = os.Remove(tmp.Name()) }()
		r, err := f.obj.Open(ctx)
		if err == nil {
			_, err = io.Copy(tmp, r)
			_ = r.Close()
		}
		if e := tmp.Close(); err == nil {
			err = e
		}
		if err != nil {
			return false, err
		}
		local = tmp.Name()
	} else if st, err := os.Stat(local); err == nil {
		rec.FileTime = st.ModTime().UnixMilli()
	}
	need := a.memory.estimate(local, ext(f.path), f.size)
	if err := a.memory.sem.Acquire(ctx, need); err != nil {
		return false, err
	}
	res, perr := process(ctx, local, f.path, f.size, a.thumbPx, a.previewPx, a.previewOver)
	a.memory.sem.Release(need)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	rec.Meta = res.Meta
	if perr != nil {
		rec.Failed = perr.Error()
		if a.examine(ctx, f, local, rec); ctx.Err() != nil {
			return false, ctx.Err()
		}
		log.Printf("%s: %s", f.path, rec.Failed)
	}
	if res.thumb == nil {
		res.thumb = []byte{} // an old one must not stay
	}
	return perr != nil && rec.Content != contentOther, a.previews.save(ctx, f.path, rec, res.thumb, res.preview)
}

func (a *app) put(ctx context.Context, name string, data []byte) (err error) {
	for try := range 3 {
		if try > 0 {
			time.Sleep(time.Duration(try) * time.Second)
		}
		if a.out.Features().IsLocal {
			if err = a.staging.write(filepath.Join(a.out.Root(), filepath.FromSlash(name)), data); err == nil {
				a.summary.wrote(len(data))
				return nil
			}
			continue
		}
		info := object.NewStaticObjectInfo(name, time.Now(), int64(len(data)), true, nil, nil)
		if name == index.ManifestName {
			// overwrite in place where the backend distinguishes put and update
			if o, e := a.out.NewObject(ctx, name); e == nil {
				if err = o.Update(ctx, bytes.NewReader(data), info); err == nil {
					a.summary.wrote(len(data))
					return nil
				}
				continue
			}
		}
		if _, err = a.out.Put(ctx, bytes.NewReader(data), info); err == nil {
			a.summary.wrote(len(data))
			return nil
		} else if ctx.Err() != nil {
			return err
		}
	}
	return err
}

// missingTools warns before a long run, not after it.
func missingTools(todo []*file) {
	need := map[string]int{}
	for _, f := range todo {
		switch e := ext(f.path); {
		case types[e] == index.TypeVideo:
			need["ffmpeg"]++
		case types[e] == index.TypeRaw:
			need["exiftool"]++
		case e == "heic" || e == "heif":
			need["heif-convert"]++
		}
	}
	for tool, n := range need {
		if _, err := exec.LookPath(tool); err != nil {
			log.Printf("WARNING: %s is not installed, so %d files get no thumbnail. Install it, then run with --retry-failed.", tool, n)
		}
	}
}

type entry struct {
	f *file
	r *record
	t int64
}

// publish writes packs and index first and the manifest last, so the app always sees a complete state.
func (a *app) publish(ctx context.Context, final bool) error {
	if err := a.previews.flush(ctx); err != nil {
		return err
	}
	existing, err := a.listDest(ctx)
	if err != nil {
		return err
	}
	if final {
		a.progress.phase("Merging small packs", "", 0)
		if err := a.mergePreviews(ctx, existing); err != nil {
			return fmt.Errorf("merging packs: %w", err)
		}
		if existing, err = a.listDest(ctx); err != nil {
			return err
		}
	}

	var list []entry
	left := 0
	if err := a.db.View(func(tx *bolt.Tx) error {
		for _, f := range a.files {
			if ctx.Err() != nil {
				return errStopped
			}
			if r := getRecord(tx, f.path); r != nil && r.Size == f.size {
				if r.Content == contentOther {
					if left++; final {
						a.summary.leaveOut(f.path, r.Failed)
					}
					continue
				}
				t := r.Taken
				if t == 0 {
					t = dateFromName(filepath.Base(f.path))
				}
				if t == 0 {
					t = r.FileTime
				}
				if t == 0 {
					t = f.mtime
				}
				list = append(list, entry{f, r, t})
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if len(list) == 0 {
		if final && left > 0 {
			return errors.New("no photos found, nothing changed")
		}
		return nil
	}
	if final {
		a.progress.phase("Writing thumbnails", "thumbnails", len(list))
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].t != list[j].t {
			return list[i].t < list[j].t
		}
		return list[i].f.path > list[j].f.path
	})

	// Oldest first: new photos only touch the last pack of a month. Some storage
	// providers keep charging for replaced objects, so packs should rarely change.
	ix := &index.Index{Library: a.library}
	dirs, towns, previewPacks := map[string]uint32{}, map[string]int32{}, map[string]int32{}
	used := map[string]bool{index.ManifestName: true}
	var pack bytes.Buffer
	month, first := "", 0
	flush := func() error {
		if pack.Len() == 0 {
			first = len(ix.Items)
			return nil
		}
		sum := sha256.Sum256(pack.Bytes())
		name := fmt.Sprintf("packs/%s-%s.pack", month, hex.EncodeToString(sum[:8]))
		used[name] = true
		if have, ok := existing[name]; !ok || have != int64(pack.Len()) {
			if ok {
				log.Printf("%s is damaged: it has %d bytes instead of %d. Writing it again.", name, have, pack.Len())
			}
			if err := a.put(ctx, name, pack.Bytes()); err != nil {
				return err
			}
		}
		n := uint32(0)
		for i := first; i < len(ix.Items); i++ {
			if ix.Items[i].Len > 0 {
				ix.Items[i].Pack = int32(len(ix.Packs))
				n++
			}
		}
		ix.Packs = append(ix.Packs, index.Pack{Name: name, Size: uint32(pack.Len()), Count: n})
		pack.Reset()
		first = len(ix.Items)
		return nil
	}
	for _, e := range list {
		if ctx.Err() != nil {
			return errStopped
		}
		if m := time.UnixMilli(e.t).UTC().Format("2006-01"); m != month || len(ix.Items)-first >= perPack {
			if err := flush(); err != nil {
				return err
			}
			month = m
		}
		dir, name := "", e.f.path
		if i := strings.LastIndexByte(name, '/'); i >= 0 {
			dir, name = name[:i], name[i+1:]
		}
		d, ok := dirs[dir]
		if !ok {
			d = uint32(len(ix.Dirs))
			dirs[dir] = d
			ix.Dirs = append(ix.Dirs, dir)
		}
		it := index.Item{Dir: d, Name: name, Size: e.f.size, Modified: e.f.mtime, Taken: e.t, W: e.r.W, H: e.r.H,
			Type: types[ext(name)], Duration: e.r.Duration, Place: -1, Pack: -1, PreviewPack: -1, Color: e.r.Color}
		if e.r.FileTime != 0 {
			it.Modified = e.r.FileTime
		}
		if e.r.HasGPS {
			it.Lat, it.Lon = e.r.Lat, e.r.Lon
			if town := places.Lookup(float64(it.Lat), float64(it.Lon)); town != "" {
				p, ok := towns[town]
				if !ok {
					p = int32(len(ix.Places))
					towns[town] = p
					ix.Places = append(ix.Places, town)
				}
				it.Place = p
			}
		}
		if e.r.PrevPack != "" {
			p, ok := previewPacks[e.r.PrevPack]
			if !ok {
				p = int32(len(ix.PreviewPacks))
				previewPacks[e.r.PrevPack] = p
				ix.PreviewPacks = append(ix.PreviewPacks, index.Pack{Name: e.r.PrevPack, Size: uint32(existing[e.r.PrevPack])})
				used[e.r.PrevPack] = true
			}
			ix.PreviewPacks[p].Count++
			it.PreviewPack, it.PreviewOff, it.PreviewLen = p, e.r.PrevOff, e.r.PrevLen
		}
		if err := a.db.View(func(tx *bolt.Tx) error {
			t := tx.Bucket(thumbsBucket).Get([]byte(e.f.path))
			it.Off, it.Len = uint32(pack.Len()), uint32(len(t))
			pack.Write(t)
			return nil
		}); err != nil {
			return err
		}
		ix.Items = append(ix.Items, it)
		if final {
			a.progress.add(1, 0, "")
			if e.r.Failed != "" {
				a.summary.fail(e.f.path, e.r.Failed)
			}
		}
	}
	if err := flush(); err != nil {
		return err
	}

	if final {
		a.progress.phase("Writing the index", "", 0)
	}
	slices.Reverse(ix.Items) // the app shows the newest first

	var buf bytes.Buffer
	if err := ix.Write(&buf); err != nil {
		return err
	}
	sum := sha256.Sum256(buf.Bytes())
	m := index.Manifest{Version: index.Version, Library: a.library, Index: "index-" + hex.EncodeToString(sum[:8]) + ".bin.gz",
		IndexSize: int64(buf.Len()), Items: len(ix.Items), Packs: len(ix.Packs), Created: time.Now().UTC().Format(time.RFC3339), Settings: a.previewSet()}
	for _, p := range ix.Packs {
		m.PackBytes += int64(p.Size)
	}
	previewBytes := int64(0)
	for _, p := range ix.PreviewPacks {
		previewBytes += int64(p.Size)
	}
	a.summary.indexSize, a.summary.thumbs, a.summary.previews = m.IndexSize, m.PackBytes, previewBytes
	used[m.Index] = true
	if old, err := a.readManifest(ctx); err == nil && existing[m.Index] == m.IndexSize && old.Index == m.Index && old.Settings == m.Settings {
		if final {
			a.progress.end("it is up to date")
		}
	} else {
		if have, ok := existing[m.Index]; ok && have != m.IndexSize {
			log.Printf("%s is damaged: it has %d bytes instead of %d. Writing it again.", m.Index, have, m.IndexSize)
		}
		if err := a.put(ctx, m.Index, buf.Bytes()); err != nil {
			return err
		}
		js, _ := json.MarshalIndent(m, "", "  ")
		if err := a.put(ctx, index.ManifestName, js); err != nil {
			return err
		}
		if !final {
			log.Printf("Published an intermediate index with %s photos and videos", number(m.Items))
		}
	}
	if !final {
		return nil
	}
	a.progress.phase("Cleaning up", "", 0)
	if err := a.removeLegacy(ctx, existing); err != nil {
		return err
	}
	return a.cleanup(ctx, existing, used)
}

// cleanup deletes index files that nothing has referred to for two weeks. Phones that
// have not updated yet keep working in the meantime.
func (a *app) cleanup(ctx context.Context, existing map[string]int64, used map[string]bool) error {
	now := time.Now()
	var old []string
	if err := a.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(orphanBucket)
		var back [][]byte
		if err := b.ForEach(func(k, _ []byte) error {
			if _, ok := existing[string(k)]; used[string(k)] || !ok {
				back = append(back, bytes.Clone(k))
			}
			return nil
		}); err != nil {
			return err
		}
		for _, k := range back {
			if err := b.Delete(k); err != nil {
				return err
			}
		}
		for name := range existing {
			if used[name] || !ours(name) || isLegacyPreview(name) {
				continue
			}
			if v := b.Get([]byte(name)); v == nil {
				if err := b.Put([]byte(name), []byte(now.Format(time.RFC3339))); err != nil {
					return err
				}
			} else if t, err := time.Parse(time.RFC3339, string(v)); err == nil && now.Sub(t) > orphanAge {
				old = append(old, name)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for _, name := range old {
		if ctx.Err() != nil {
			return errStopped
		}
		o, err := a.out.NewObject(ctx, name)
		if err == nil {
			err = o.Remove(ctx)
		}
		if err != nil {
			log.Printf("could not delete old %s: %v", name, err)
		}
	}
	return nil
}
