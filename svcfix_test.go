package main

import (
	"crypto/x509"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A connected app gets a fresh token over its socket before the welcome's runs out.
func TestTokenRefreshedOverSocket(t *testing.T) {
	old := tokenRefresh
	tokenRefresh = 100 * time.Millisecond
	defer func() { tokenRefresh = old }()
	s, hs := newTestServer(t, nil)
	tokenRefresh = old
	a, _ := dialV(t, hs, newKey(t), "Ana", "")
	m := a.wait(isT("token"))
	tok, _ := m["token"].(string)
	if uid, ok := s.checkToken(tok); !ok || uid != a.uid {
		t.Fatalf("refreshed token: %q -> %q %v", tok, uid, ok)
	}
}

// The role command writes the database from another process: the running server takes it at the next hello.
func TestRoleFromDatabaseAtHello(t *testing.T) {
	s, hs := newTestServer(t, nil)
	key := newKey(t)
	a, _ := dialV(t, hs, key, "Ana", "")
	if _, err := s.store.db.Exec(`UPDATE users SET role='admin' WHERE uid=?`, a.uid); err != nil {
		t.Fatal(err)
	}
	if r := s.store.role(a.uid); r != roleMember {
		t.Fatalf("cached before the hello: %q", r)
	}
	_ = a.ws.Close()
	b, _ := dialV(t, hs, key, "Ana", "")
	if r := s.store.role(b.uid); r != roleAdmin {
		t.Fatalf("after the hello: %q", r)
	}
	// And taken away again
	if _, err := s.store.db.Exec(`UPDATE users SET role='' WHERE uid=?`, b.uid); err != nil {
		t.Fatal(err)
	}
	_ = b.ws.Close()
	dialV(t, hs, key, "Ana", "")
	s.store.mu.Lock()
	_, ok := s.store.roles[b.uid]
	s.store.mu.Unlock()
	if ok {
		t.Fatal("the cache keeps a role the database no longer has")
	}
}

// A hello turned away because the server is full keeps its invite's use; one that gets in counts it.
func TestInviteNotSpentWhenFull(t *testing.T) {
	s, hs := newTestServer(t, func(c *config) { c.maxUsers = 1 })
	in := &invite{Comm: spaceID, By: "x", Created: time.Now().UnixMilli(), MaxUses: 1}
	if err := s.store.addInvite(in); err != nil {
		t.Fatal(err)
	}
	a, _ := dialV(t, hs, newKey(t), "Ana", "")
	key := newKey(t)
	if c, e := dialVWith(t, hs, key, "Bob", map[string]any{"invite": in.Code}); c != nil || e["why"] != "full" {
		t.Fatalf("let in on a full server: %v", e)
	}
	if got, _ := s.store.invite(in.Code); got.Uses != 0 {
		t.Fatalf("a refused hello spent the invite: %d uses", got.Uses)
	}
	_ = a.ws.Close()
	deadline := time.Now().Add(5 * time.Second)
	key2 := newKey(t)
	for {
		c, e := dialVWith(t, hs, key2, "Carl", map[string]any{"invite": in.Code})
		if c != nil {
			break
		}
		if e["why"] != "full" || time.Now().After(deadline) {
			t.Fatalf("not let in once there was room: %v", e)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if got, _ := s.store.invite(in.Code); got.Uses != 1 {
		t.Fatalf("uses after getting in: %d", got.Uses)
	}
}

// A restart in the middle of an upload: its row (with the reserved size) and partial blob go at the next start;
// finished files stay, and an empty folder (unmounted?) wipes nothing.
func TestChannelFilesSweepPartial(t *testing.T) {
	s, _ := newTestServer(t, nil)
	cf := s.chfiles
	add := func(size int64, blob int) int64 {
		res, err := cf.db.Exec(`INSERT INTO chfiles(ch,comm,parent,name,size,by,at) VALUES(1,?,0,'f',?,'u',1)`, spaceID, size)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		if blob >= 0 {
			if err := os.WriteFile(filepath.Join(cf.dir, strconv.FormatInt(id, 10)), make([]byte, blob), 0o640); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	has := func(id int64) bool {
		_, _, _, err := cf.item(id)
		return err == nil
	}
	// No blobs at all yet: the rows stay
	lone := add(7, -1)
	cf.sweepPartial()
	if !has(lone) {
		t.Fatal("rows removed although the folder is empty")
	}
	partial, whole, empty := add(1000, 10), add(5, 5), add(0, 0)
	if _, err := newChannelFiles(s, cf.dir); err != nil {
		t.Fatal(err)
	}
	if has(partial) || has(lone) {
		t.Fatal("an unfinished upload stays listed")
	}
	if _, err := os.Stat(filepath.Join(cf.dir, strconv.FormatInt(partial, 10))); !os.IsNotExist(err) {
		t.Fatal("the partial blob stays", err)
	}
	if !has(whole) || !has(empty) {
		t.Fatal("a finished file was removed")
	}
}

// The backup copies the database on a connection of its own: it finishes while the server's only connection is
// busy (a long query, or the watchdog's probe waiting behind the copy), and the copy holds the data.
func TestBackupCopyOwnConnection(t *testing.T) {
	data := t.TempDir()
	st, err := openStore(filepath.Join(data, backupDBName))
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	if _, err := st.db.Exec(`INSERT INTO users(uid,pub,name,created,seen) VALUES('u1','p','Ana',1,1)`); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	conn, err := st.db.Conn(ctx) // the pool's only one, held
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "copy.db")
	done := make(chan error, 1)
	go func() { done <- copyDB(st.db, data, dst) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		_ = conn.Close()
		t.Fatal("the copy waited for the server's connection")
	}
	_ = conn.Close()
	if !strings.Contains(dumpDB(t, dst), "Ana") {
		t.Fatal("the copy lacks the data")
	}
	// The usual way, the server's pool free: the file found from the database itself
	if f := dbFile(st.db, ""); !strings.HasSuffix(filepath.ToSlash(f), "/"+backupDBName) {
		t.Fatalf("database file %q", f)
	}
	// In memory: copied on the database itself
	mem, err := sql.Open("sqlite", "file::memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	mem.SetMaxOpenConns(1)
	_, _ = mem.Exec(`CREATE TABLE x(a TEXT); INSERT INTO x VALUES('mem')`)
	dst2 := filepath.Join(t.TempDir(), "mem.db")
	if err := copyDB(mem, "", dst2); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dumpDB(t, dst2), "mem") {
		t.Fatal("the in-memory copy lacks the data")
	}
}

// A song whose stream stays open but sends nothing is given up after botStall, not after maxSongTime.
func TestMusicBotStall(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close() // open, silent
		}
	}()
	old := botStall
	botStall = 700 * time.Millisecond
	defer func() { botStall = old }()
	s, hs := newTestServer(t, func(c *config) { c.music = true; c.ytdlp = "ffmpeg"; c.ffmpeg = "ffmpeg" })
	ana, _ := dialV(t, hs, newKey(t), "Ana", "")
	s.music.resolveFn = func(q string) (song, error) { return song{Title: "Mut", URL: "tcp"}, nil }
	ffmpegInput = func(u string) []string { return []string{"-f", "s16le", "-i", "tcp://" + ln.Addr().String()} }
	defer func() { ffmpegInput = defaultFFmpegInput }()
	start := time.Now()
	ana.send(map[string]any{"t": "say", "to": "c:" + itoa(int(chanID(t, ana.wel, "Lobby"))), "text": "!play ceva"})
	ana.wait(func(m map[string]any) bool {
		mm, _ := m["m"].(map[string]any)
		return m["t"] == "msg" && strings.Contains(str(mm, "text"), "Nu pot reda")
	})
	if d := time.Since(start); d > 6*time.Second {
		t.Fatalf("given up only after %v", d)
	}
}

// A paused song isn't taken for a stalled one: only the wait for ffmpeg counts.
func TestMusicBotPauseNotStall(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	old := botStall
	botStall = 1500 * time.Millisecond
	defer func() { botStall = old }()
	s, hs := newTestServer(t, func(c *config) { c.music = true; c.ytdlp = "ffmpeg"; c.ffmpeg = "ffmpeg" })
	ana, _ := dialV(t, hs, newKey(t), "Ana", "")
	va := newVoiceClient(t, ana)
	stop := make(chan struct{})
	defer close(stop)
	go va.pump(stop)
	time.Sleep(300 * time.Millisecond)
	s.music.resolveFn = func(q string) (song, error) { return song{Title: "Ton", URL: "lavfi"}, nil }
	ffmpegInput = func(u string) []string { return []string{"-f", "lavfi", "-i", "sine=frequency=440:duration=4"} }
	defer func() { ffmpegInput = defaultFFmpegInput }()
	lobby := "c:" + itoa(int(chanID(t, ana.wel, "Lobby")))
	heard := func() int {
		va.mu.Lock()
		defer va.mu.Unlock()
		n := 0
		for k, v := range va.got {
			if k != "s"+itoa(ana.sid) {
				n += v
			}
		}
		return n
	}
	waitHeard := func(n int) {
		deadline := time.Now().Add(8 * time.Second)
		for heard() < n {
			if time.Now().After(deadline) {
				t.Fatalf("heard %d packets, want %d", heard(), n)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	ana.send(map[string]any{"t": "say", "to": lobby, "text": "!play ceva"})
	waitHeard(10)
	ana.send(map[string]any{"t": "say", "to": lobby, "text": "!pause"})
	time.Sleep(3 * botStall)
	before := heard()
	ana.send(map[string]any{"t": "say", "to": lobby, "text": "!resume"})
	waitHeard(before + 40)
	for _, m := range ana.seen {
		if mm, _ := m["m"].(map[string]any); m["t"] == "msg" && strings.Contains(str(mm, "text"), "Nu pot reda") {
			t.Fatal("a paused song was given up")
		}
	}
}

// A donation token that doesn't match this start's machine parts is kept (just not used); expired and broken ones go.
func TestDonationKeptOnHardwareMismatch(t *testing.T) {
	ls := newFakeLS(t)
	defer ls.Close()
	s, _ := newTestServer(t, func(c *config) { c.licenseURL = ls.URL; c.vendorKey = ls.vendor })
	dir := filepath.Join(s.cfg.data, "slots")
	sl := 150
	now := time.Now().UnixMilli()
	write := func(name, tok string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(tok+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	other := write("other.tok", ls.sign(slotClaims{V: 2, Lic: "D-1", Tier: "gift", Srv: s.lic.fp, Hw: []string{"x", "y", "z"}, Iat: now, Exp: now + 3600_000, Slots: &sl}))
	ended := write("ended.tok", ls.sign(slotClaims{V: 2, Lic: "D-2", Tier: "gift", Srv: s.lic.fp, Hw: s.lic.hw, Iat: now - 7200_000, Exp: now - 3600_000, Slots: &sl}))
	junk := write("junk.tok", "not a token")
	good := write("good.tok", ls.sign(slotClaims{V: 2, Lic: "D-3", Tier: "gift", Srv: s.lic.fp, Hw: s.lic.hw, Iat: now, Exp: now + 3600_000, Slots: &sl}))
	l, err := newLicensing(s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal("a token for other machine parts was deleted:", err)
	}
	for _, p := range []string{ended, junk} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s kept: %v", p, err)
		}
	}
	if _, err := os.Stat(good); err != nil {
		t.Fatal(err)
	}
	l.mu.Lock()
	_, loadedOther := l.tokens["other.tok"]
	_, loadedGood := l.tokens["good.tok"]
	l.mu.Unlock()
	if loadedOther || !loadedGood {
		t.Fatalf("loaded: other %v, good %v", loadedOther, loadedGood)
	}
}

// A long name cut on a space or a dot comes out the same when cleaned again: the link the upload gives works.
func TestCleanFileNameIdempotent(t *testing.T) {
	a, b := strings.Repeat("a", 119), strings.Repeat("b", 10)
	for _, in := range []string{
		a + " " + b,
		a + "." + strings.Repeat("b", 20),
		strings.Repeat("c", 200) + ".txt",
		strings.Repeat("d", 115) + ". " + strings.Repeat("e", 20) + ".txt",
		"photo.jpg", "my file (1).pdf", "...", " . ", "",
		"../../etc/passwd", `a\b\c.txt`, "x/y/z.tar.gz",
		strings.Repeat("f", 120), strings.Repeat("g", 118) + " .",
	} {
		once := cleanFileName(in)
		if twice := cleanFileName(once); twice != once {
			t.Errorf("%q: %q then %q", in, once, twice)
		}
		if len(once) > 120 || once == "" || strings.HasSuffix(once, ".") || strings.HasSuffix(once, " ") {
			t.Errorf("%q: %q", in, once)
		}
	}
	// Short names as before
	if got := cleanFileName("my file (1).pdf"); got != "my file (1).pdf" {
		t.Fatal(got)
	}
}

// The data folder's size is remembered between the admin page's refreshes, and walked again once it's old.
func TestCachedDirSize(t *testing.T) {
	old := diskCacheFor
	defer func() { diskCacheFor = old }()
	diskCacheFor = time.Hour
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "a"), make([]byte, 100), 0o600)
	if n := cachedDirSize(dir); n != 100 {
		t.Fatalf("first: %d", n)
	}
	_ = os.WriteFile(filepath.Join(dir, "b"), make([]byte, 50), 0o600)
	if n := cachedDirSize(dir); n != 100 {
		t.Fatalf("not remembered: %d", n)
	}
	diskCacheFor = 0
	if n := cachedDirSize(dir); n != 100 {
		t.Fatalf("an old one is shown while walked again: %d", n)
	}
	deadline := time.Now().Add(5 * time.Second)
	for cachedDirSize(dir) != 150 {
		if time.Now().After(deadline) {
			t.Fatal("never walked again")
		}
		time.Sleep(20 * time.Millisecond)
	}
	diskCacheFor = time.Hour
	for { // the walk the last call may have started, done before the folder goes
		diskCache.mu.Lock()
		b := diskCache.busy
		diskCache.mu.Unlock()
		if b == "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Another folder (another server): its own size at once
	other := t.TempDir()
	_ = os.WriteFile(filepath.Join(other, "c"), make([]byte, 7), 0o600)
	if n := cachedDirSize(other); n != 7 {
		t.Fatalf("other folder: %d", n)
	}
}

// A stop (SIGTERM) writes what the bus changed in its last seconds at once, not at the saver's next tick.
func TestShutdownSavesBus(t *testing.T) {
	s, _ := newTestServer(t, nil)
	b := s.bus
	b.fileMu.Lock()
	b.mu.Lock()
	sp, err := b.load("shut")
	if err == nil {
		sp.set("lei", "u1", json.RawMessage(`{"v":42}`))
		sp.dirty = true
	}
	b.mu.Unlock()
	b.fileMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	s.shutdown(&http.Server{})
	data, err := os.ReadFile(spaceFile(b.dir, "shut"))
	if err != nil || !strings.Contains(string(data), `"v":42`) {
		t.Fatalf("not saved at the stop: %s %v", data, err)
	}
}

// A bot paused with songs queued isn't idle: it keeps the queue past botIdle and plays on at !resume. With
// nothing queued it still leaves after botIdle.
func TestMusicBotPausedKeepsQueue(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	old := botIdle
	botIdle = 300 * time.Millisecond
	defer func() { botIdle = old }()
	s, hs := newTestServer(t, func(c *config) { c.music = true; c.ytdlp = "ffmpeg"; c.ffmpeg = "ffmpeg" })
	ana, _ := dialV(t, hs, newKey(t), "Ana", "")
	n := 0
	s.music.resolveFn = func(q string) (song, error) { n++; return song{Title: "Ton" + itoa(n), URL: "lavfi"}, nil }
	ffmpegInput = func(u string) []string { return []string{"-f", "lavfi", "-i", "sine=frequency=440:duration=30"} }
	defer func() { ffmpegInput = defaultFFmpegInput }()
	lobby := "c:" + itoa(int(chanID(t, ana.wel, "Lobby")))
	say := func(text string) { ana.send(map[string]any{"t": "say", "to": lobby, "text": text}) }
	botSaid := func(part string) func(map[string]any) bool {
		return func(m map[string]any) bool {
			mm, _ := m["m"].(map[string]any)
			return m["t"] == "msg" && strings.Contains(str(mm, "text"), part)
		}
	}
	// Reads what came for d, failing on a goodbye
	noGoodbye := func(d time.Duration) {
		end := time.After(d)
		for {
			select {
			case m := <-ana.in:
				if botSaid("Plec")(m) {
					t.Fatalf("the paused bot left: %v", m)
				}
				ana.seen = append(ana.seen, m)
			case <-end:
				return
			}
		}
	}
	say("!play unu")
	ana.wait(botSaid("▶ Ton1"))
	say("!play doi")
	ana.wait(botSaid("➕ Ton2"))
	say("!pause")
	time.Sleep(200 * time.Millisecond)
	say("!skip") // the paused song ends, the next one waits for !resume
	noGoodbye(4 * botIdle)
	s.music.mu.Lock()
	b := s.music.bots[spaceID]
	s.music.mu.Unlock()
	if b == nil {
		t.Fatal("the paused bot is gone")
	}
	b.mu.Lock()
	queued, stopped := len(b.queue), b.stopped
	b.mu.Unlock()
	if queued != 1 || stopped {
		t.Fatalf("queue %d, stopped %v", queued, stopped)
	}
	say("!resume")
	ana.wait(botSaid("▶ Ton2"))
	// Nothing left once this one is skipped: botIdle later it goes
	say("!skip")
	ana.wait(botSaid("Plec, nu mai e nimic"))
}

// A channel file still being uploaded isn't listed, served or deleted; one whose row goes meanwhile (its channel
// deleted) doesn't answer as stored and leaves no blob behind.
func TestChannelFileUploadPending(t *testing.T) {
	s, hs := newTestServer(t, func(c *config) { c.fileMB = 10 })
	cf := s.chfiles
	ana, _ := dialV(t, hs, newKey(t), "Ana", "")
	lobby := chanID(t, ana.wel, "Lobby")
	type answer struct {
		code int
		body string
	}
	start := func(name string) (*io.PipeWriter, int64, chan answer) {
		pr, pw := io.Pipe()
		req, _ := http.NewRequest("POST", hs.URL+"/cf/upload?ch="+itoa(int(lobby))+"&folder=0&name="+name, pr)
		req.Header.Set("Authorization", "Bearer "+ana.tok)
		done := make(chan answer, 1)
		go func() {
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				done <- answer{code: -1, body: err.Error()}
				return
			}
			b, _ := io.ReadAll(res.Body)
			res.Body.Close()
			done <- answer{res.StatusCode, string(b)}
		}()
		if _, err := pw.Write([]byte("hello ")); err != nil {
			t.Fatal(err)
		}
		var id int64
		deadline := time.Now().Add(5 * time.Second)
		for id == 0 || !cf.isPending(id) {
			if time.Now().After(deadline) {
				t.Fatal("the upload never started")
			}
			_ = cf.db.QueryRow(`SELECT id FROM chfiles WHERE name=?`, name).Scan(&id)
			time.Sleep(20 * time.Millisecond)
		}
		return pw, id, done
	}
	list := func() []any {
		ana.send(map[string]any{"t": "cf-list", "ch": lobby, "folder": 0})
		items, _ := ana.wait(isT("cf"))["items"].([]any)
		return items
	}
	get := func(id int64) (int, string) {
		res, err := http.Get(hs.URL + "/cf/" + itoa(int(id)) + "?token=" + ana.tok)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res.StatusCode, string(b)
	}

	pw, id, done := start("a.txt")
	if items := list(); len(items) != 0 {
		t.Fatalf("listed while uploading: %v", items)
	}
	if code, _ := get(id); code != 404 {
		t.Fatalf("served while uploading: %d", code)
	}
	ana.send(map[string]any{"t": "cf-del", "id": id})
	if e := ana.wait(isT("error")); e["why"] != "busy" {
		t.Fatalf("deleted while uploading: %v", e)
	}
	_, _ = pw.Write([]byte("world"))
	pw.Close()
	if a := <-done; a.code != 200 {
		t.Fatalf("upload: %v", a)
	}
	items := list()
	if len(items) != 1 || items[0].(map[string]any)["size"] != float64(11) {
		t.Fatalf("after the upload: %v", items)
	}
	if code, body := get(id); code != 200 || body != "hello world" {
		t.Fatalf("download: %d %q", code, body)
	}

	// Its channel goes in the middle (dropChannels): no 200, no blob left
	pw, id, done = start("b.txt")
	cf.removeTree(id)
	_, _ = pw.Write([]byte("world"))
	pw.Close()
	if a := <-done; a.code == 200 {
		t.Fatalf("a deleted upload answered as stored: %v", a)
	}
	if _, err := os.Stat(filepath.Join(cf.dir, strconv.FormatInt(id, 10))); !os.IsNotExist(err) {
		t.Fatalf("the blob stays: %v", err)
	}
	if cf.isPending(id) {
		t.Fatal("still marked as uploading")
	}
}

// The web client's fixes that need a browser to run (no e2e here): their shape, checked in the files served.
//   - app.js: a first connection that never got its welcome stops at the form with the error, not retried for ever
//   - settings.js: waiting for the push-to-talk key ends when the dialog closes or the button loses focus
//   - streams.js: no picture after NO_PICTURE asks the stats first; sound only isn't subscribed again
func TestWebClientFixesShape(t *testing.T) {
	read := func(name string) string {
		b, err := webFiles.ReadFile("web/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(b), "\r\n", "\n")
	}
	app := read("app.js")
	i := strings.Index(app, "ws.onclose = () => {")
	j := strings.Index(app, "emit('app:down', { retry: S.phase !== 'off' });")
	if i < 0 || j < i || !strings.Contains(app[i:j], "if (S.phase !== 'off' && !S.wasOn) { failed(t('errWs')); return; }") {
		t.Fatal("app.js: a never-welcomed socket's close is retried")
	}
	set := read("settings.js")
	for _, want := range []string{"onclose: () => { if (stopGrab) stopGrab(); }", "ptt.onblur = () => { if (stopGrab) stopGrab(); };",
		"document.removeEventListener('keydown', grab, true);"} {
		if !strings.Contains(set, want) {
			t.Fatalf("settings.js lacks %q", want)
		}
	}
	str := read("streams.js")
	i = strings.Index(str, "later(w, NO_PICTURE, () => {")
	if i < 0 {
		t.Fatal("streams.js: no NO_PICTURE timer")
	}
	cb := str[i:]
	if k, c := strings.Index(cb, "soundOnly(pc)"), strings.Index(cb, "closeConn(w, false)"); k < 0 || c < k {
		t.Fatal("streams.js: subscribed again without looking at what arrives")
	}
	if !strings.Contains(str, "async function soundOnly(pc)") || !strings.Contains(str, "s.type !== 'inbound-rtp'") {
		t.Fatal("streams.js: soundOnly missing")
	}
}

// The music state carries the position (frozen while paused), the song's asker and the skip votes, and a `join`
// tells everyone the bot's new channel (the apps' music dock).
func TestMusicStatusFields(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg")
	}
	ownerKey := newKey(t)
	spki, _ := x509.MarshalPKIXPublicKey(&ownerKey.PublicKey)
	s, hs := newTestServer(t, func(c *config) {
		c.music = true
		c.ytdlp = "ffmpeg"
		c.ffmpeg = "ffmpeg"
		c.owners = uidOf(spki)
	})
	ana, _ := dialV(t, hs, ownerKey, "Ana", "")
	bob, _ := dialV(t, hs, newKey(t), "Bob", "")
	cy, _ := dialV(t, hs, newKey(t), "Cy", "")
	stop := make(chan struct{})
	defer close(stop)
	for _, c := range []*tclient{ana, bob, cy} {
		go newVoiceClient(t, c).pump(stop)
	}
	time.Sleep(300 * time.Millisecond)
	s.music.resolveFn = func(q string) (song, error) { return song{Title: "Ton", URL: "lavfi", Secs: 8}, nil }
	ffmpegInput = func(u string) []string { return []string{"-f", "lavfi", "-i", "sine=frequency=440:duration=8"} }
	defer func() { ffmpegInput = defaultFFmpegInput }()
	lobby := "c:" + itoa(int(chanID(t, ana.wel, "Lobby")))
	ana.send(map[string]any{"t": "say", "to": lobby, "text": "!play ceva"})
	state := func(c *tclient) map[string]any {
		c.t.Helper()
		// the voice pump reads the same channel and may eat the answer: ask again until one is seen
		for i := 0; i < 20; i++ {
			c.send(map[string]any{"t": "music", "cmd": "queue"})
			deadline := time.After(400 * time.Millisecond)
		read:
			for {
				select {
				case m := <-c.in:
					if m["t"] == "music" && m["now"] != nil {
						return m
					}
				case <-deadline:
					break read
				}
			}
		}
		c.t.Fatal("no music state with a song")
		return nil
	}
	pos := func(m map[string]any) float64 { p, _ := m["pos"].(float64); return p }
	var m map[string]any
	deadline := time.Now().Add(8 * time.Second)
	for m = state(ana); pos(m) < 400; m = state(ana) {
		if time.Now().After(deadline) {
			t.Fatalf("the position never grew: %v", m)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if now := m["now"].(map[string]any); now["uid"] != ana.uid {
		t.Fatalf("the asker: %v, want %v", now["uid"], ana.uid)
	}
	if v, _ := m["votes"].(float64); v != 0 {
		t.Fatalf("votes %v", m["votes"])
	}
	// a skip vote with three listeners (2 needed) is told
	bob.send(map[string]any{"t": "music", "cmd": "skip"})
	v := bob.wait(func(m map[string]any) bool { f, _ := m["votes"].(float64); return m["t"] == "music" && f == 1 })
	if now, _ := v["now"].(map[string]any); now == nil {
		t.Fatalf("the vote frame lost the song: %v", v)
	}
	// paused: the position stands still
	ana.send(map[string]any{"t": "say", "to": lobby, "text": "!pause"})
	for i := 0; i < 20 && state(ana)["paused"] != true; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(700 * time.Millisecond) // a frame in flight when the pause came
	a := pos(state(ana))
	time.Sleep(500 * time.Millisecond)
	if b := pos(state(ana)); b-a > 20 { // one 20 ms frame may still be in flight
		t.Fatalf("the position moved while paused: %v -> %v", a, b)
	}
	// someone neither boss nor in the bot's channel is refused (the app greys the buttons out for them)
	afk := chanID(t, ana.wel, "AFK")
	dan, _ := dialV(t, hs, newKey(t), "Dan", "")
	dan.send(map[string]any{"t": "join", "ch": afk})
	for i := 0; i < 100 && chOf(s, dan.sid) != afk; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	dan.send(map[string]any{"t": "music", "cmd": "pause"})
	if e := dan.wait(isT("error")); e["op"] != "music" || e["why"] != "here" {
		t.Fatalf("an outsider's pause: %v", e)
	}
	// `join` (the owner, elsewhere) sends a music frame with the new channel to everyone
	ana.send(map[string]any{"t": "join", "ch": afk})
	for i := 0; i < 100 && chOf(s, ana.sid) != afk; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	ana.send(map[string]any{"t": "music", "cmd": "join"})
	j := dan.wait(func(m map[string]any) bool { c, _ := m["ch"].(float64); return m["t"] == "music" && int64(c) == afk })
	if int64(j["ch"].(float64)) != afk {
		t.Fatalf("join: the frame names ch %v, want %d", j["ch"], afk)
	}
}
