package main

// Files shared in the chat: the app uploads them here (signed in) and posts a link; anyone with the link can
// download (in a browser too). Links are unguessable; old files are removed.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

type fileStore struct {
	dir     string
	maxSize int64
	keep    time.Duration
	quota   int64 // bytes all files may take together (0: no limit)
	// bytes one space (community) may take (0: no limit); files say theirs in <id>/.space
	spaceQuota int64

	mu        sync.Mutex
	used      int64 // bytes on disk, as last counted plus what was uploaded since
	reserved  int64 // bytes promised to uploads still going
	spaceUsed map[string]int64
	spaceRes  map[string]int64
	// uploading: the folders (ids) of uploads still going: their bytes are in reserved (then in used, by done), so
	// recount leaves them out
	uploading map[string]bool

	// Uploads going on per person and per address: a few stalled uploads can't hold the whole quota
	upUID map[string]int
	upIP  map[string]int

	// Limits on uploads (0: the default below; tests set them small)
	upPerUID  int           // uploads at once per person
	upPerIP   int           // and per address (people behind one NAT share it)
	upIdle    time.Duration // a silent connection ends after this
	upGrace   time.Duration // the rate floor applies after this
	upMinRate int64         // bytes a second, on average, an upload must keep up after upGrace
}

const (
	defUpPerUID  = 2
	defUpPerIP   = 6
	defUpIdle    = 30 * time.Second
	defUpGrace   = 20 * time.Second
	defUpMinRate = 16 << 10 // a 100 MB file needs ~116 KB/s to finish within the 15 minutes anyway
	upMaxTime    = 15 * time.Minute
)

func orDef[T int | int64 | time.Duration](v, def T) T {
	if v > 0 {
		return v
	}
	return def
}

// enter counts an upload in for uid and ip; false when either already has as many going as allowed.
func (fs *fileStore) enter(uid, ip string) bool {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.upUID[uid] >= orDef(fs.upPerUID, defUpPerUID) || fs.upIP[ip] >= orDef(fs.upPerIP, defUpPerIP) {
		return false
	}
	if fs.upUID == nil {
		fs.upUID, fs.upIP = map[string]int{}, map[string]int{}
	}
	fs.upUID[uid]++
	fs.upIP[ip]++
	return true
}

// leave counts it out again (keys at 0 go, so the maps can't grow).
func (fs *fileStore) leave(uid, ip string) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.upUID[uid]--; fs.upUID[uid] <= 0 {
		delete(fs.upUID, uid)
	}
	if fs.upIP[ip]--; fs.upIP[ip] <= 0 {
		delete(fs.upIP, ip)
	}
}

var errSlowUpload = errors.New("too slow")

// upReader reads an upload's body under a moving deadline: a connection silent for idle ends, so does one whose
// average rate after grace is under minRate, and all of it within upMaxTime. Each of those would otherwise hold
// its reservation (up to the largest file) for the whole 15 minutes.
type upReader struct {
	r               io.Reader
	rc              *http.ResponseController
	idle, grace     time.Duration
	minRate         int64
	start, end, nxt time.Time
	n               int64
}

func (fs *fileStore) newUpReader(w http.ResponseWriter, r io.Reader) *upReader {
	now := time.Now()
	return &upReader{r: r, rc: http.NewResponseController(w), idle: orDef(fs.upIdle, defUpIdle), grace: orDef(fs.upGrace, defUpGrace),
		minRate: orDef(fs.upMinRate, defUpMinRate), start: now, end: now.Add(upMaxTime)}
}

func (u *upReader) Read(p []byte) (int, error) {
	now := time.Now()
	if el := now.Sub(u.start); el > u.grace && float64(u.n) < float64(u.minRate)*el.Seconds() {
		return 0, errSlowUpload
	}
	if !now.Before(u.nxt) { // the deadline moves now and then, not on every read
		dl := now.Add(u.idle)
		if dl.After(u.end) {
			dl = u.end
		}
		_ = u.rc.SetReadDeadline(dl)
		u.nxt = now.Add(u.idle / 4)
	}
	n, err := u.r.Read(p)
	u.n += int64(n)
	return n, err
}

const spaceMark = ".space"

// usage adds up, in one walk, the shared files' sizes (all of them) and each space's (by the mark in each upload's
// folder; "" for files without one), leaving out the upload folders in skip.
func (fs *fileStore) usage(skip map[string]bool) (int64, map[string]int64) {
	var n int64
	per := map[string]int64{}
	spaceOf := map[string]string{} // an upload's folder: its space
	_ = filepath.WalkDir(fs.dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		parent := filepath.Dir(p)
		top := filepath.Clean(parent) == filepath.Clean(fs.dir)
		if d.IsDir() {
			if top && skip[d.Name()] {
				return filepath.SkipDir // still being uploaded: in reserved
			}
			if top && hexID.MatchString(d.Name()) {
				space := ""
				if b, err := os.ReadFile(filepath.Join(p, spaceMark)); err == nil {
					space = string(b)
				}
				spaceOf[p] = space
			}
			return nil
		}
		if d.Name() == spaceMark { // the marks aren't files people shared
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		n += info.Size()
		if space, ok := spaceOf[parent]; ok {
			per[space] += info.Size()
		}
		return nil
	})
	return n, per
}

// recount sets used from what's really on disk, without the uploads still going (they're in reserved, and done
// adds what they keep): with fs.mu held through the walk, an upload can't end (done) between the walk and the
// totals, so nothing is counted twice or lost.
func (fs *fileStore) recount() {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.used, fs.spaceUsed = fs.usage(fs.uploading)
}

// begin marks upload folder id as being written (recount leaves it out until done).
func (fs *fileStore) begin(id string) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.uploading == nil {
		fs.uploading = map[string]bool{}
	}
	fs.uploading[id] = true
}

// reserve promises an upload n bytes of the quota (and of its space's); false when they don't fit.
func (fs *fileStore) reserve(space string, n int64) bool {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.quota > 0 && fs.used+fs.reserved+n > fs.quota {
		return false
	}
	if fs.spaceUsed == nil {
		fs.spaceUsed = map[string]int64{}
	}
	if fs.spaceRes == nil {
		fs.spaceRes = map[string]int64{}
	}
	if space != "" && fs.spaceQuota > 0 && fs.spaceUsed[space]+fs.spaceRes[space]+n > fs.spaceQuota {
		return false
	}
	fs.reserved += n
	fs.spaceRes[space] += n
	return true
}

// done ends an upload's reservation (its folder id, "" when it made none); kept is how many bytes it really left on
// disk. In the same step it stops being left out of recount.
func (fs *fileStore) done(id, space string, reserved, kept int64) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.spaceUsed == nil {
		fs.spaceUsed = map[string]int64{}
	}
	if fs.spaceRes == nil {
		fs.spaceRes = map[string]int64{}
	}
	fs.reserved -= reserved
	fs.used += kept
	fs.spaceRes[space] -= reserved
	fs.spaceUsed[space] += kept
	delete(fs.uploading, id)
}

var safeName = regexp.MustCompile(`[^A-Za-z0-9._ ()\-\[\]]+`)

// Windows' device names (CON, NUL, COM1…: with any extension, the name opens the device, not a file): on a
// Windows server such a name gets a "_" in front. A var so tests check it on any OS; elsewhere these are
// ordinary names (and files kept under them before must still be found).
var (
	reservedNames  = runtime.GOOS == "windows"
	reservedNameRe = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9]|lpt[0-9])$`)
)

func cleanFileName(n string) string {
	n = filepath.Base(strings.ReplaceAll(n, "\\", "/"))
	n = safeName.ReplaceAllString(n, "_")
	n = strings.Trim(n, ". ")
	if n == "" {
		n = "file"
	}
	if reservedNames {
		// Windows reads the part before the first dot, its trailing spaces ignored ("NUL .txt" is NUL)
		base, _, _ := strings.Cut(n, ".")
		if reservedNameRe.MatchString(strings.TrimRight(base, " ")) {
			n = "_" + n
		}
	}
	if len(n) > 120 {
		ext := filepath.Ext(n)
		if len(ext) > 12 {
			ext = ""
		}
		// The cut may end on a space or a dot: trimmed again, so the name comes out the same when cleaned twice
		// (handleFile checks the link's name that way)
		n = strings.TrimRight(n[:120-len(ext)]+ext, ". ")
		if n == "" {
			n = "file"
		}
	}
	return n
}

// POST /files?token=…&name=…[&space=…] with the bytes as the body (space: the community, for its quota) -> {"url":"/f/<id>/<name>","size":n}
func (s *server) handleUpload(w http.ResponseWriter, r *http.Request) {
	fs := s.files
	if fs == nil {
		http.Error(w, "file sharing isn't set up on this server", http.StatusNotFound)
		return
	}
	uid, ok := s.tokenUID(r)
	if !ok {
		http.Error(w, "sign in first", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		http.Error(w, "POST the file", http.StatusMethodNotAllowed)
		return
	}
	maxSize := min(fs.maxSize, s.limits().FileMB<<20)
	if r.ContentLength > maxSize {
		http.Error(w, "too big", http.StatusRequestEntityTooLarge)
		return
	}
	// A few uploads at once per person and per address, before anything is reserved
	ip := requestIP(r)
	if !fs.enter(uid, ip) {
		http.Error(w, "too many uploads at once; wait for one to finish", http.StatusTooManyRequests)
		return
	}
	defer fs.leave(uid, ip)
	// Without a total limit, any signed-in app could fill the disk
	want := r.ContentLength
	if want < 0 {
		want = maxSize // not said up front: it could be as big as allowed
	}
	// The space the file is for, by its quota: one the server has (any other name would be a fresh quota of its
	// own, and one entry more in the counters, for whoever makes names up)
	space := r.URL.Query().Get("space")
	if !s.knownSpace(space) {
		space = mainSpace
	}
	if !fs.reserve(space, want) {
		http.Error(w, "the server's space for files is full", http.StatusInsufficientStorage)
		return
	}
	kept, id := int64(0), ""
	defer func() { fs.done(id, space, want, kept) }()
	name := cleanFileName(r.URL.Query().Get("name"))
	idb := make([]byte, 16)
	if _, err := rand.Read(idb); err != nil {
		http.Error(w, "no randomness", 500)
		return
	}
	id = hex.EncodeToString(idb)
	fs.begin(id) // before anything is on disk: a recount meanwhile leaves it out (it's in reserved)

	dir := filepath.Join(fs.dir, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if space != "" {
		_ = os.WriteFile(filepath.Join(dir, spaceMark), []byte(space), 0o644)
	}
	path := filepath.Join(dir, name)
	f, err := os.Create(path)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	// A trickling or stalled upload can't hold its reserved space for long
	n, err := io.Copy(f, http.MaxBytesReader(w, io.NopCloser(fs.newUpReader(w, r.Body)), maxSize))
	f.Close()
	if err != nil {
		os.RemoveAll(dir)
		http.Error(w, "upload failed: "+err.Error(), http.StatusBadRequest)
		return
	}
	kept = n
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{}) // all in: lifted (see bodyDeadline)
	log.Printf("file %s/%s (%d KB)", id, name, n>>10)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"url": "/f/" + id + "/" + name, "size": n})
}

var hexID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// GET /f/<id>/<name>: no key, the id is the secret
func (s *server) handleFile(w http.ResponseWriter, r *http.Request) {
	fs := s.files
	if fs == nil {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodDelete {
		s.deleteFile(w, r, strings.SplitN(strings.TrimPrefix(r.URL.Path, "/f/"), "/", 2)[0])
		return
	}
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/f/"), "/", 2)
	if len(parts) != 2 || !hexID.MatchString(parts[0]) || cleanFileName(parts[1]) != parts[1] {
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(fs.dir, parts[0], parts[1])
	ext := strings.ToLower(filepath.Ext(parts[1]))
	ct := mime.TypeByExtension(ext)
	inline := map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".mp4": true, ".webm": true, ".mp3": true, ".ogg": true, ".pdf": true, ".txt": true}[ext]
	if ct == "" || !inline {
		ct = "application/octet-stream"
	}
	if ext == ".txt" {
		ct = "text/plain; charset=utf-8"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; media-src 'self'; style-src 'unsafe-inline'")
	disp := "attachment"
	if inline {
		disp = "inline"
	}
	w.Header().Set("Content-Disposition", disp+`; filename="`+parts[1]+`"`)
	// ServeContent, not ServeFile: ServeFile redirects any path ending in /index.html to its folder (a 404 here), so
	// a file shared under that name could never be fetched. The name "" keeps the Content-Type set above.
	f, err := os.Open(path)
	if err != nil {
		w.Header().Del("Content-Disposition")
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		w.Header().Del("Content-Disposition")
		http.NotFound(w, r)
		return
	}
	http.ServeContent(w, r, "", info.ModTime(), f)
}

// sweep removes files older than keep, every hour.
func (fs *fileStore) sweep() {
	for {
		cut := time.Now().Add(-fs.keep)
		entries, _ := os.ReadDir(fs.dir)
		for _, e := range entries {
			if !e.IsDir() || !hexID.MatchString(e.Name()) {
				continue
			}
			if info, err := e.Info(); err == nil && info.ModTime().Before(cut) {
				os.RemoveAll(filepath.Join(fs.dir, e.Name()))
			}
		}
		fs.recount()
		time.Sleep(time.Hour)
	}
}
