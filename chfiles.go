package main

// Each channel's files: folders and files people keep there (not only what's linked in the chat). Who may read the
// channel may see and download them; anyone there may upload and make folders; one deletes one's own, and those
// with "files" anything.
//
//	<- {"t":"cf-list","ch":…,"folder":0}            -> {"t":"cf","ch","folder","path":[…],"items":[…],"used","quota"}
//	<- {"t":"cf-mkdir","ch":…,"folder":…,"name":…}
//	<- {"t":"cf-del","id":…}  <- {"t":"cf-rename","id":…,"name":…}
//	POST /cf/upload?ch=…&folder=…&name=…  (token)    GET /cf/<id>?token=…
//
// The files are on disk by id (<data>/channel-files/<id>), so no name can reach outside; the tree is in SQLite.

import (
	"database/sql"
	"errors"
	"io/fs"
	"sync"

	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type cfItem struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Dir    bool   `json:"dir,omitempty"`
	Size   int64  `json:"size,omitempty"`
	By     string `json:"by"`
	ByName string `json:"byName,omitempty"`
	At     int64  `json:"at"`
}

type channelFiles struct {
	s   *server
	dir string
	db  *sql.DB
	// upMu: checking the space left and taking it is one step (parallel uploads can't each see it all free)
	upMu sync.Mutex
	// pending: files still being uploaded (their row holds the reserved size): not listed, served or changed yet
	pendMu  sync.Mutex
	pending map[int64]bool
	// up: the same caps chat-file uploads have (per person and address at once, stall and slow-rate cut); only its
	// counters and limits are used (chfiles has no dir or quota of its own there)
	up fileStore
}

func newChannelFiles(s *server, dir string) (*channelFiles, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	_, err := s.store.db.Exec(`CREATE TABLE IF NOT EXISTS chfiles(id INTEGER PRIMARY KEY, ch INTEGER NOT NULL, comm INTEGER NOT NULL, parent INTEGER NOT NULL DEFAULT 0,
name TEXT NOT NULL, dir INTEGER NOT NULL DEFAULT 0, size INTEGER NOT NULL DEFAULT 0, by TEXT NOT NULL, at INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS chfiles_ch ON chfiles(ch, parent);
CREATE INDEX IF NOT EXISTS chfiles_comm ON chfiles(comm);`)
	if err != nil {
		return nil, err
	}
	cf := &channelFiles{s: s, dir: dir, db: s.store.db, pending: map[int64]bool{}}
	cf.up.freeMin = s.cfg.fileFreeMB << 20
	cf.sweepOrphans()
	cf.sweepPartial()
	return cf, nil
}

// sweepOrphans removes, at start, rows whose folder is gone (left by a folder deleted while an upload went into it,
// before cf-del and the upload shared upMu): never listed, yet counted in the community's space. Their blobs too;
// again until none is left (an orphan folder's own content is orphaned by its removal).
func (cf *channelFiles) sweepOrphans() {
	gone := 0
	for range 64 {
		rows, err := cf.db.Query(`SELECT id FROM chfiles WHERE parent<>0 AND parent NOT IN (SELECT id FROM chfiles)`)
		if err != nil {
			return
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if rows.Scan(&id) == nil {
				ids = append(ids, id)
			}
		}
		rows.Close() // before deleting: the database has one connection
		if len(ids) == 0 {
			break
		}
		for _, id := range ids {
			_, _ = cf.db.Exec(`DELETE FROM chfiles WHERE id=?`, id)
			_ = os.Remove(filepath.Join(cf.dir, strconv.FormatInt(id, 10)))
		}
		gone += len(ids)
	}
	if gone > 0 {
		log.Printf("channel files: %d left in folders that were deleted removed", gone)
	}
}

// sweepPartial removes, at start, the files an upload left unfinished when the server stopped in the middle (the
// row keeps its reserved size until the upload ends): a blob shorter than its row, or none at all. A folder with no
// blobs at all while rows say there are files is left alone: more likely the wrong or an unmounted folder.
func (cf *channelFiles) sweepPartial() {
	ents, err := os.ReadDir(cf.dir)
	if err != nil {
		return
	}
	type row struct{ id, size int64 }
	var all []row
	rows, err := cf.db.Query(`SELECT id, size FROM chfiles WHERE dir=0`)
	if err != nil {
		return
	}
	for rows.Next() {
		var x row
		if rows.Scan(&x.id, &x.size) == nil {
			all = append(all, x)
		}
	}
	rows.Close() // before deleting: the database has one connection
	gone, missing := 0, 0
	for _, x := range all {
		fi, err := os.Stat(filepath.Join(cf.dir, strconv.FormatInt(x.id, 10)))
		switch {
		case err == nil && fi.Size() < x.size:
		case errors.Is(err, fs.ErrNotExist):
			if len(ents) == 0 {
				missing++
				continue
			}
		default:
			continue
		}
		cf.removeTree(x.id)
		gone++
	}
	if missing > 0 {
		log.Printf("channel files: %s is empty but %d files are listed; left as they are (is the data folder right?)", cf.dir, missing)
	}
	if gone > 0 {
		log.Printf("channel files: %d left unfinished by an upload removed", gone)
	}
}

// readable: uid may see channel ch's files now (a member of its community, in it or allowed past its lock).
func (cf *channelFiles) readable(uid string, ch int64) (int64, bool) {
	h := cf.s.hub
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.chans[ch]
	if c == nil || c.Temp { // a temporary channel keeps nothing
		return 0, false
	}
	for _, o := range h.sessions {
		if o.uid == uid && o.comm == c.Comm && h.mayRead(o, ch) {
			return c.Comm, true
		}
	}
	return 0, false
}

func (cf *channelFiles) item(id int64) (cfItem, int64, int64, error) {
	var it cfItem
	var ch, comm int64
	var dir int
	err := cf.db.QueryRow(`SELECT id,name,dir,size,by,at,ch,comm FROM chfiles WHERE id=?`, id).Scan(&it.ID, &it.Name, &dir, &it.Size, &it.By, &it.At, &ch, &comm)
	it.Dir = dir == 1
	return it, ch, comm, err
}

func (cf *channelFiles) isPending(id int64) bool {
	cf.pendMu.Lock()
	defer cf.pendMu.Unlock()
	return cf.pending[id]
}

// pendingBytes: what uploads still going have reserved in their rows (nil-safe).
func (cf *channelFiles) pendingBytes() int64 {
	if cf == nil {
		return 0
	}
	cf.pendMu.Lock()
	ids := make([]any, 0, len(cf.pending))
	for id := range cf.pending {
		ids = append(ids, id)
	}
	cf.pendMu.Unlock()
	var sum int64
	for _, id := range ids {
		var n int64
		_ = cf.db.QueryRow(`SELECT size FROM chfiles WHERE id=?`, id).Scan(&n)
		sum += n
	}
	return sum
}

func (cf *channelFiles) setPending(id int64) {
	cf.pendMu.Lock()
	cf.pending[id] = true
	cf.pendMu.Unlock()
}

func (cf *channelFiles) clearPending(id int64) {
	cf.pendMu.Lock()
	delete(cf.pending, id)
	cf.pendMu.Unlock()
}

func (cf *channelFiles) used(comm int64) int64 { return usedOn(cf.db, comm) }

// usedOn: the bytes a community's channel files take, read on [db] (a listing reads it on the read pool; a
// quota check before an upload stays on the writer, in step with it).
func usedOn(db *sql.DB, comm int64) int64 {
	var n sql.NullInt64
	_ = db.QueryRow(cfUsedSQL, comm).Scan(&n)
	return n.Int64
}

// folderOK: folder is 0 (the channel's top) or one of ch's folders.
func (cf *channelFiles) folderOK(ch, folder int64) bool {
	if folder == 0 {
		return true
	}
	var n int
	_ = cf.db.QueryRow(`SELECT COUNT(*) FROM chfiles WHERE id=? AND ch=? AND dir=1`, folder, ch).Scan(&n)
	return n == 1
}

// contents reads a folder's listing and its way up (for the breadcrumbs) on the read pool: a listing has no write
// to keep in step with, and a busy writer doesn't hold it up.
func (cf *channelFiles) contents(ch, folder int64) (items, path []cfItem, err error) {
	rd := cf.s.store.rd
	rows, err := rd.Query(cfListSQL, ch, folder)
	if err != nil {
		return nil, nil, err
	}
	items = []cfItem{}
	for rows.Next() {
		var it cfItem
		var dir int
		if rows.Scan(&it.ID, &it.Name, &dir, &it.Size, &it.By, &it.At, &it.ByName) == nil && !cf.isPending(it.ID) {
			it.Dir = dir == 1
			items = append(items, it)
		}
	}
	rows.Close()
	path = []cfItem{}
	for f, i := folder, 0; f != 0 && i < 32; i++ {
		var it cfItem
		var parent int64
		if rd.QueryRow(cfPathSQL, f).Scan(&it.ID, &it.Name, &parent) != nil {
			break
		}
		path = append([]cfItem{it}, path...)
		f = parent
	}
	return items, path, nil
}

const (
	cfListSQL = `SELECT f.id,f.name,f.dir,f.size,f.by,f.at,COALESCE(u.name,'') FROM chfiles f LEFT JOIN users u ON u.uid=f.by WHERE f.ch=? AND f.parent=? ORDER BY f.dir DESC, f.name COLLATE NOCASE`
	cfPathSQL = `SELECT id,name,parent FROM chfiles WHERE id=?`
	cfUsedSQL = `SELECT SUM(size) FROM chfiles WHERE comm=?`
)

func (cf *channelFiles) list(ss *session, ch, folder int64) {
	comm, ok := cf.readable(ss.uid, ch)
	if !ok || !cf.folderOK(ch, folder) {
		ss.refuse("cf-list", "gone", "no such channel or folder")
		return
	}
	items, path, err := cf.contents(ch, folder)
	if err != nil {
		ss.refuse("cf-list", "server", err.Error())
		return
	}
	ss.send(map[string]any{"t": "cf", "ch": ch, "folder": folder, "path": path, "items": items,
		"used": usedOn(cf.s.store.rd, comm), "quota": cf.s.limits().ChannelFilesMB << 20, "maxFile": min(cf.s.cfg.fileMB, cf.s.limits().FileMB) << 20})
}

func (cf *channelFiles) op(ss *session, t string, m map[string]any) bool {
	if cf == nil {
		return false
	}
	switch t {
	case "cf-list":
		cf.list(ss, i64(m, "ch"), i64(m, "folder"))
	case "cf-mkdir":
		ch, folder := i64(m, "ch"), i64(m, "folder")
		name := cleanFileName(str(m, "name"))
		comm, ok := cf.readable(ss.uid, ch)
		if !ok || !cf.folderOK(ch, folder) || name == "" {
			ss.refuse(t, "bad", "can't make that folder")
			return true
		}
		h := cf.s.hub
		h.mu.Lock()
		boss := h.permsOf(comm, ss.uid)&pFiles != 0
		h.mu.Unlock()
		if !boss && !ss.cfMkdir.take(cfMkdirRate, cfMkdirBurst) {
			ss.refuse(t, "slow", "slow down")
			return true
		}
		var n, mine int
		_ = cf.db.QueryRow(`SELECT COUNT(*) FROM chfiles WHERE ch=?`, ch).Scan(&n)
		_ = cf.db.QueryRow(`SELECT COUNT(*) FROM chfiles WHERE ch=? AND dir=1 AND by=?`, ch, ss.uid).Scan(&mine)
		if n >= 5000 {
			ss.refuse(t, "full", "too many files here")
			return true
		}
		if mine >= cfMkdirPerPerson && !boss {
			ss.refuse(t, "full", "you have made too many folders here")
			return true
		}
		// The folder it goes in is looked at again with upMu, as an upload does: a cf-del can't remove it in between
		cf.upMu.Lock()
		if !cf.folderOK(ch, folder) {
			cf.upMu.Unlock()
			ss.refuse(t, "bad", "can't make that folder")
			return true
		}
		_, err := cf.db.Exec(`INSERT INTO chfiles(ch,comm,parent,name,dir,by,at) VALUES(?,?,?,?,1,?,?)`, ch, comm, folder, name, ss.uid, time.Now().UnixMilli())
		cf.upMu.Unlock()
		if err != nil {
			ss.refuse(t, "server", err.Error())
			return true
		}
		cf.list(ss, ch, folder)
	case "cf-del", "cf-rename":
		id := i64(m, "id")
		it, ch, comm, err := cf.item(id)
		if err != nil {
			ss.refuse(t, "gone", "no such file")
			return true
		}
		// A file still being uploaded (or a folder with one in it) waits for the upload to end
		busy := cf.isPending(id)
		if t == "cf-del" && it.Dir {
			for _, x := range cf.tree(id) {
				busy = busy || cf.isPending(x)
			}
		}
		if busy {
			ss.refuse(t, "busy", "still uploading")
			return true
		}
		if c, ok := cf.readable(ss.uid, ch); !ok || c != comm {
			ss.refuse(t, "gone", "no such file")
			return true
		}
		// The right to manage files in the file's own community (not in whichever one this session is in)
		h := cf.s.hub
		h.mu.Lock()
		boss := h.permsOf(comm, ss.uid)&pFiles != 0
		h.mu.Unlock()
		if it.By != ss.uid && !boss {
			ss.refuse(t, "role", "not yours")
			return true
		}
		// One's own folder goes with what's in it: not when others' files are in there (that's for "files")
		if t == "cf-del" && it.Dir && !boss && cf.othersIn(id, ss.uid) {
			ss.refuse(t, "role", "others' files are in this folder")
			return true
		}
		var parent int64
		_ = cf.db.QueryRow(`SELECT parent FROM chfiles WHERE id=?`, id).Scan(&parent)
		if t == "cf-rename" {
			name := cleanFileName(str(m, "name"))
			if name == "" {
				ss.refuse(t, "bad", "a name, please")
				return true
			}
			_, _ = cf.db.Exec(`UPDATE chfiles SET name=? WHERE id=?`, name, id)
		} else if !cf.removeIdle(id) {
			// An upload (or a new folder) went into it since the look above
			ss.refuse(t, "busy", "still uploading")
			return true
		}
		cf.list(ss, ch, parent)
	default:
		return false
	}
	return true
}

// othersIn: something under folder id was put there by someone other than uid.
func (cf *channelFiles) othersIn(id int64, uid string) bool {
	for _, x := range cf.tree(id)[1:] {
		var by string
		if cf.db.QueryRow(`SELECT by FROM chfiles WHERE id=?`, x).Scan(&by) == nil && by != uid {
			return true
		}
	}
	return false
}

// removeIdle deletes id (and all below it) unless an upload is still going there, as one step with uploads and new
// folders (upMu: they check their folder and insert their row under it), so nothing can land in a folder between
// the look and the delete and be left with no folder. False (nothing deleted) when busy.
func (cf *channelFiles) removeIdle(id int64) bool {
	cf.upMu.Lock()
	defer cf.upMu.Unlock()
	ids := cf.tree(id)
	for _, x := range ids {
		if cf.isPending(x) {
			return false
		}
	}
	for _, x := range ids {
		_, _ = cf.db.Exec(`DELETE FROM chfiles WHERE id=?`, x)
		_ = os.Remove(filepath.Join(cf.dir, strconv.FormatInt(x, 10)))
	}
	return true
}

// removeTree deletes a file, or a folder with everything in it.
func (cf *channelFiles) removeTree(id int64) {
	for _, x := range cf.tree(id) {
		_, _ = cf.db.Exec(`DELETE FROM chfiles WHERE id=?`, x)
		_ = os.Remove(filepath.Join(cf.dir, strconv.FormatInt(x, 10)))
	}
}

// tree: id and everything below it.
func (cf *channelFiles) tree(id int64) []int64 {
	ids := []int64{id}
	for i := 0; i < len(ids) && i < 100000; i++ {
		rows, err := cf.db.Query(`SELECT id FROM chfiles WHERE parent=?`, ids[i])
		if err != nil {
			break
		}
		for rows.Next() {
			var c int64
			if rows.Scan(&c) == nil {
				ids = append(ids, c)
			}
		}
		rows.Close()
	}
	return ids
}

// dropBy deletes the files uid put in channels (their account is wiped); how many.
func (cf *channelFiles) dropBy(uid string) int {
	rows, err := cf.db.Query(`SELECT id FROM chfiles WHERE by=? AND dir=0`, uid)
	if err != nil {
		return 0
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close() // before removeTree: one DB connection
	for _, id := range ids {
		cf.removeTree(id)
	}
	return len(ids)
}

// dropChannels: deleted channels take their files with them.
func (cf *channelFiles) dropChannels(chs []int64) {
	if cf == nil {
		return
	}
	for _, ch := range chs {
		rows, err := cf.db.Query(`SELECT id FROM chfiles WHERE ch=? AND parent=0`, ch)
		if err != nil {
			continue
		}
		var top []int64
		for rows.Next() {
			var id int64
			if rows.Scan(&id) == nil {
				top = append(top, id)
			}
		}
		rows.Close()
		for _, id := range top {
			cf.removeTree(id)
		}
	}
}

func (cf *channelFiles) handleUpload(w http.ResponseWriter, r *http.Request) {
	if cf == nil {
		http.NotFound(w, r)
		return
	}
	uid, ok := cf.s.tokenUID(r)
	if !ok {
		http.Error(w, "sign in first", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		http.Error(w, "POST the file", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	ch, _ := strconv.ParseInt(q.Get("ch"), 10, 64)
	folder, _ := strconv.ParseInt(q.Get("folder"), 10, 64)
	name := cleanFileName(q.Get("name"))
	comm, ok := cf.readable(uid, ch)
	if !ok || !cf.folderOK(ch, folder) || name == "" {
		http.Error(w, "no such channel or folder", http.StatusNotFound)
		return
	}
	lim := cf.s.limits()
	maxFile := min(cf.s.cfg.fileMB, lim.FileMB) << 20
	if r.ContentLength > maxFile {
		http.Error(w, "too big", http.StatusRequestEntityTooLarge)
		return
	}
	// A few uploads at once per person and per address, before anything is reserved: a few stalled uploads can't
	// hold the community's whole space
	ip := requestIP(r)
	if !cf.up.enter(uid, ip) {
		http.Error(w, "too many uploads at once; wait for one to finish", http.StatusTooManyRequests)
		return
	}
	defer cf.up.leave(uid, ip)
	cf.upMu.Lock()
	// The folder again, now that a cf-del (which takes upMu) can't remove it before the row is in
	if !cf.folderOK(ch, folder) {
		cf.upMu.Unlock()
		http.Error(w, "no such channel or folder", http.StatusNotFound)
		return
	}
	left := lim.ChannelFilesMB<<20 - cf.used(comm)

	var items int
	_ = cf.db.QueryRow(`SELECT COUNT(*) FROM chfiles WHERE ch=?`, ch).Scan(&items)
	if left <= 0 || r.ContentLength > left || items >= 5000 {
		cf.upMu.Unlock()
		http.Error(w, "the server's space for channel files is full", http.StatusInsufficientStorage)
		return
	}
	// The whole server's disk (all communities together) and each person's share: making communities can't fill it
	var total, mine sql.NullInt64
	_ = cf.db.QueryRow(`SELECT SUM(size) FROM chfiles`).Scan(&total)
	_ = cf.db.QueryRow(`SELECT SUM(size) FROM chfiles WHERE by=?`, uid).Scan(&mine)
	if q := cf.s.cfg.cfQuota << 20; q > 0 {
		left = min(left, q-total.Int64)
	}
	if q := cf.s.cfg.cfUserMB << 20; q > 0 {
		left = min(left, q-mine.Int64)
	}
	if left <= 0 || r.ContentLength > left {
		cf.upMu.Unlock()
		http.Error(w, "the server's space for files is full", http.StatusInsufficientStorage)
		return
	}
	if cf.up.diskLow(cf.dir, reserve0(r.ContentLength, maxFile, left), cf.pendingBytes()+cf.s.files.reservedNow()) {
		cf.upMu.Unlock()
		http.Error(w, "the server's disk is nearly full", http.StatusInsufficientStorage)
		return
	}
	// The row holds the most it may become until the upload ends (then its real size)
	reserve := min(maxFile, left)
	if r.ContentLength > 0 {
		reserve = min(reserve, r.ContentLength)
	}
	res, err := cf.db.Exec(`INSERT INTO chfiles(ch,comm,parent,name,size,by,at) VALUES(?,?,?,?,?,?,?)`, ch, comm, folder, name, reserve, uid, time.Now().UnixMilli())
	if err != nil {
		cf.upMu.Unlock()
		http.Error(w, err.Error(), 500)
		return
	}
	id, _ := res.LastInsertId()
	// Hidden until its real size is in the row (marked before upMu goes, so nobody sees it unmarked)
	cf.setPending(id)
	cf.upMu.Unlock()
	defer cf.clearPending(id)
	path := filepath.Join(cf.dir, strconv.FormatInt(id, 10))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o640)
	if err != nil {
		cf.removeTree(id)
		http.Error(w, err.Error(), 500)
		return
	}
	// A trickling or stalled upload can't hold its reserved space for long (moving deadline, rate floor)
	n, err := io.Copy(f, http.MaxBytesReader(w, io.NopCloser(cf.up.newUpReader(w, r.Body, reserve)), reserve))
	f.Close()
	if err != nil {
		cf.removeTree(id)
		http.Error(w, "upload failed: "+err.Error(), http.StatusBadRequest)
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{}) // all in: lifted (see bodyDeadline)
	// The row may have gone meanwhile (its channel deleted, its uploader's account wiped): so does the file
	up, err := cf.db.Exec(`UPDATE chfiles SET size=? WHERE id=?`, n, id)
	if err == nil {
		var rows int64
		rows, err = up.RowsAffected()
		if err == nil && rows == 0 {
			err = errors.New("gone")
		}
	}
	if err != nil {
		_ = os.Remove(path)
		http.Error(w, "the file was deleted meanwhile", http.StatusGone)
		return
	}
	log.Printf("channel file %d %q in %d (%d KB) by %s", id, name, ch, n>>10, uid)
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"id":%d,"size":%d}`, id, n)
}

// GET /cf/<id>?token=…
func (cf *channelFiles) handleDownload(w http.ResponseWriter, r *http.Request) {
	if cf == nil {
		http.NotFound(w, r)
		return
	}
	uid, ok := cf.s.tokenUID(r)
	if !ok {
		http.Error(w, "sign in first", http.StatusUnauthorized)
		return
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/cf/"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	it, ch, _, err := cf.item(id)
	if err != nil || it.Dir || cf.isPending(id) {
		http.NotFound(w, r)
		return
	}
	if _, ok := cf.readable(uid, ch); !ok {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(filepath.Join(cf.dir, strconv.FormatInt(id, 10)))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	ct := mime.TypeByExtension(filepath.Ext(it.Name))
	if ct == "" || strings.HasPrefix(ct, "text/html") {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": it.Name}))
	http.ServeContent(w, r, "", time.UnixMilli(it.At), f)
}

// reserve0: the bytes an upload may take (its length when said, else the most allowed).
func reserve0(contentLength, maxFile, left int64) int64 {
	r := min(maxFile, left)
	if contentLength > 0 {
		r = min(r, contentLength)
	}
	return r
}
