package main

import (
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// Debug 3 regressions (server-d1-*).

// d3CfUpload starts a channel-file upload for tok whose body comes from the returned pipe (no Content-Length); its
// status arrives on the channel.
func d3CfUpload(t *testing.T, base, tok string, ch int64, name string) (*io.PipeWriter, chan int) {
	t.Helper()
	pr, pw := io.Pipe()
	req, _ := http.NewRequest(http.MethodPost, base+"/cf/upload?ch="+itoa(int(ch))+"&folder=0&name="+name, pr)
	req.Header.Set("Authorization", "Bearer "+tok)
	got := make(chan int, 1)
	go func() {
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			got <- -1
			return
		}
		res.Body.Close()
		got <- res.StatusCode
	}()
	t.Cleanup(func() { _ = pw.CloseWithError(io.ErrClosedPipe) })
	return pw, got
}

// d3CfPost uploads body whole; the status and the answer.
func d3CfPost(t *testing.T, base, tok string, ch int64, name, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, base+"/cf/upload?ch="+itoa(int(ch))+"&folder=0&name="+name, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	return res.StatusCode, string(b)
}

func (cf *channelFiles) d3Rows(name string) int {
	var n int
	_ = cf.db.QueryRow(`SELECT COUNT(*) FROM chfiles WHERE name=?`, name).Scan(&n)
	return n
}

func (cf *channelFiles) d3Going() (uids, ips int) {
	cf.up.mu.Lock()
	defer cf.up.mu.Unlock()
	return len(cf.up.upUID), len(cf.up.upIP)
}

// server-d1-1: channel-file uploads are capped per person at once, before anything is reserved.
func TestDebug3ChannelFileUploadCaps(t *testing.T) {
	s, hs := newTestServer(t, func(c *config) { c.fileMB = 10 })
	cf := s.chfiles
	cf.up.upPerUID = 2
	ana, _ := dialV(t, hs, newKey(t), "Ana", "")
	lobby := chanID(t, ana.wel, "Lobby")
	p1, got1 := d3CfUpload(t, hs.URL, ana.tok, lobby, "a1.bin")
	p2, got2 := d3CfUpload(t, hs.URL, ana.tok, lobby, "a2.bin")
	_, _ = p1.Write([]byte("one "))
	_, _ = p2.Write([]byte("two "))
	d2WaitFor(t, "two uploads going", func() bool { return cf.d3Rows("a1.bin") == 1 && cf.d3Rows("a2.bin") == 1 })
	if code, body := d3CfPost(t, hs.URL, ana.tok, lobby, "a3.txt", "x"); code != http.StatusTooManyRequests {
		t.Fatalf("third upload of one person: %d %q", code, body)
	}
	if n := cf.d3Rows("a3.txt"); n != 0 {
		t.Fatalf("the refused upload left %d rows", n)
	}
	_, _ = p1.Write([]byte("done"))
	p1.Close()
	if code := d2Status(t, got1); code != 200 {
		t.Fatalf("first upload: %d", code)
	}
	// One slot free again
	if code, body := d3CfPost(t, hs.URL, ana.tok, lobby, "a4.txt", "hello"); code != 200 || !strings.Contains(body, `"size":5`) {
		t.Fatalf("upload after one ended: %d %q", code, body)
	}
	_, _ = p2.Write([]byte("done"))
	p2.Close()
	if code := d2Status(t, got2); code != 200 {
		t.Fatalf("second upload: %d", code)
	}
	d2WaitFor(t, "counters back to zero", func() bool { u, i := cf.d3Going(); return u == 0 && i == 0 })
}

// server-d1-1: a stalled channel-file upload ends soon and gives the community's space back (it held it for 15
// minutes, everyone else got 507).
func TestDebug3ChannelFileUploadStall(t *testing.T) {
	// 1 MB for all channel files on the server, 1 MB the largest file: one upload with no length reserves it all
	s, hs := newTestServer(t, func(c *config) { c.fileMB = 1; c.cfQuota = 1 })
	cf := s.chfiles
	cf.up.upIdle, cf.up.upGrace, cf.up.upMinRate = 300*time.Millisecond, 400*time.Millisecond, 1<<20
	ana, _ := dialV(t, hs, newKey(t), "Ana", "")
	bob, _ := dialV(t, hs, newKey(t), "Bob", "")
	lobby := chanID(t, ana.wel, "Lobby")
	comm, _ := cf.readable(ana.uid, lobby)
	before := cf.used(comm)

	pw, got := d3CfUpload(t, hs.URL, ana.tok, lobby, "stall.bin")
	_, _ = pw.Write([]byte("a"))
	d2WaitFor(t, "the upload started", func() bool { return cf.d3Rows("stall.bin") == 1 })
	start := time.Now()
	if code := d2Status(t, got); code != http.StatusBadRequest {
		t.Fatalf("stalled upload: %d", code)
	}
	if el := time.Since(start); el > 3*time.Second {
		t.Fatalf("stalled upload took %v", el)
	}
	if n := cf.d3Rows("stall.bin"); n != 0 {
		t.Fatalf("the stalled upload's row stays (%d)", n)
	}
	if ents, _ := os.ReadDir(cf.dir); len(ents) != 0 {
		t.Fatalf("%d blobs left", len(ents))
	}
	if u := cf.used(comm); u != before {
		t.Fatalf("used %d, was %d", u, before)
	}
	if code, body := d3CfPost(t, hs.URL, bob.tok, lobby, "bob.txt", "hello bob"); code != 200 {
		t.Fatalf("another member's upload after the stall: %d %q", code, body)
	}
	// A byte every 50 ms (never silent for the idle time): the rate floor ends it after the grace
	pw, got = d3CfUpload(t, hs.URL, ana.tok, lobby, "trickle.bin")
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
				if _, err := pw.Write([]byte("x")); err != nil {
					return
				}
			}
		}
	}()
	if code := d2Status(t, got); code != http.StatusBadRequest {
		t.Fatalf("trickling upload: %d", code)
	}
	if n := cf.d3Rows("trickle.bin"); n != 0 {
		t.Fatalf("the trickling upload's row stays (%d)", n)
	}
	d2WaitFor(t, "counters back to zero", func() bool { u, i := cf.d3Going(); return u == 0 && i == 0 })
	// An ordinary upload: answered with its id and size, and listed
	code, body := d3CfPost(t, hs.URL, ana.tok, lobby, "quick.txt", "quick")
	if code != 200 || !strings.Contains(body, `"size":5`) || !strings.Contains(body, `"id":`) {
		t.Fatalf("quick upload: %d %q", code, body)
	}
	ana.send(map[string]any{"t": "cf-list", "ch": lobby, "folder": 0})
	items, _ := ana.wait(isT("cf"))["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("listed: %v", items)
	}
}

// d3Hello signs in with key as the address xff (the test client is loopback, a trusted proxy: X-Forwarded-For
// counts); welcome or the refusal.
func d3Hello(t *testing.T, url string, key *ecdsa.PrivateKey, name, xff string, extra map[string]any) map[string]any {
	t.Helper()
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(url, "http")+"/v1/ws", http.Header{"X-Forwarded-For": {xff}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	var ch map[string]any
	if err := ws.ReadJSON(&ch); err != nil || ch["t"] != "challenge" {
		t.Fatalf("challenge: %v %v", ch, err)
	}
	nonce, _ := base64.StdEncoding.DecodeString(ch["n"].(string))
	spki, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	h := sha256.Sum256(append([]byte(authPrefix), nonce...))
	sig, _ := ecdsa.SignASN1(rand.Reader, key, h[:])
	hello := map[string]any{"t": "hello", "pub": base64.StdEncoding.EncodeToString(spki), "sig": base64.StdEncoding.EncodeToString(sig), "name": name, "client": "test/1"}
	for k, v := range extra {
		hello[k] = v
	}
	_ = ws.WriteJSON(hello)
	var w map[string]any
	if err := ws.ReadJSON(&w); err != nil {
		t.Fatal(err)
	}
	return w
}

// server-d1-2: the first-time identities budget per address, unit level.
func TestDebug3GateNewcomer(t *testing.T) {
	old, oldW := gateFresh, gateFreshWindow
	defer func() { gateFresh, gateFreshWindow = old, oldW }()
	gateFresh, gateFreshWindow = 3, time.Hour
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	g := &ipGate{now: func() time.Time { return now }}
	for i := range 3 {
		if !g.newcomer("203.0.113.5") {
			t.Fatalf("newcomer %d refused", i)
		}
	}
	if g.newcomer("203.0.113.5") {
		t.Fatal("over the budget let in")
	}
	if !g.newcomer("198.51.100.7") {
		t.Fatal("another address refused")
	}
	for range 10 {
		if !g.newcomer("127.0.0.1") || !g.newcomer("::1") {
			t.Fatal("loopback refused")
		}
	}
	now = now.Add(59 * time.Minute)
	if g.newcomer("203.0.113.5") {
		t.Fatal("let in within the window")
	}
	now = now.Add(2 * time.Minute)
	if !g.newcomer("203.0.113.5") {
		t.Fatal("refused after the window")
	}
	// The other maps are made with the first use, whichever it is
	g2 := &ipGate{}
	g2.failed("203.0.113.9")
	if !g2.newcomer("203.0.113.9") || !g2.begin("203.0.113.9") {
		t.Fatal("fresh gate")
	}
	g2.end("203.0.113.9")
}

// server-d1-2: one address can't mint unlimited users and members; known people, invites and the server's password
// aren't counted.
func TestDebug3NewIdentitiesPerAddress(t *testing.T) {
	old := gateFresh
	defer func() { gateFresh = old }()
	gateFresh = 3
	s, hs := newTestServer(t, nil)
	count := func(table string) int {
		var n int
		if err := s.store.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	const ip = "203.0.113.50"
	var keys []*ecdsa.PrivateKey
	for i := range 3 {
		k := newKey(t)
		keys = append(keys, k)
		if w := d3Hello(t, hs.URL, k, "P"+itoa(i), ip, nil); w["t"] != "welcome" {
			t.Fatalf("newcomer %d: %v", i, w)
		}
	}
	users, members := count("users"), count("memberships")
	fourth := newKey(t)
	if w := d3Hello(t, hs.URL, fourth, "Admin", ip, nil); w["t"] != "error" || w["why"] != "rate" || w["op"] != "hello" {
		t.Fatalf("fourth newcomer: %v", w)
	}
	if u, m := count("users"), count("memberships"); u != users || m != members {
		t.Fatalf("rows written for the refused one: users %d->%d, memberships %d->%d", users, u, members, m)
	}
	if s.store.known(uidOfKey(fourth)) {
		t.Fatal("the refused one is known")
	}
	// A refusal for this isn't a failed sign-in (it doesn't push the address towards the failed-sign-in gate)
	s.hub.gate.mu.Lock()
	fails := len(s.hub.gate.fails[ip])
	s.hub.gate.mu.Unlock()
	if fails != 0 {
		t.Fatalf("counted as failed sign-ins: %d", fails)
	}
	// Someone already seen comes back from the same address
	if w := d3Hello(t, hs.URL, keys[0], "P0", ip, nil); w["t"] != "welcome" {
		t.Fatalf("returning person: %v", w)
	}
	// A newcomer with an invite gets in
	in := &invite{Comm: spaceID, By: "U", Created: time.Now().UnixMilli(), MaxUses: 5}
	if err := s.store.addInvite(in); err != nil {
		t.Fatal(err)
	}
	if w := d3Hello(t, hs.URL, newKey(t), "Invited", ip, map[string]any{"invite": in.Code}); w["t"] != "welcome" {
		t.Fatalf("invited newcomer: %v", w)
	}
	// Another address has its own budget
	if w := d3Hello(t, hs.URL, fourth, "Dana", "198.51.100.8", nil); w["t"] != "welcome" {
		t.Fatalf("another address: %v", w)
	}
	// Loopback (local tools, tests) is never counted
	for i := range 5 {
		if w := d3Hello(t, hs.URL, newKey(t), "L"+itoa(i), "127.0.0.1", nil); w["t"] != "welcome" {
			t.Fatalf("loopback %d: %v", i, w)
		}
	}
}

// server-d1-2: with a server password, newcomers who give it aren't counted.
func TestDebug3NewIdentitiesWithPassword(t *testing.T) {
	old := gateFresh
	defer func() { gateFresh = old }()
	gateFresh = 1
	_, hs := newTestServer(t, func(c *config) { c.joinPass = "pw" })
	for i := range 3 {
		if w := d3Hello(t, hs.URL, newKey(t), "P"+itoa(i), "203.0.113.60", map[string]any{"password": "pw"}); w["t"] != "welcome" {
			t.Fatalf("newcomer %d with the password: %v", i, w)
		}
	}
}

// server-d1-3: the daily bonus takes only a day that is today in some time zone.
func TestDebug3LeiDailyWindow(t *testing.T) {
	old := leiNow
	defer func() { leiNow = old }()
	bt := newBusTest(t, nil, nil)
	day := func(at time.Time, d int) string { return at.AddDate(0, 0, d).Format("2006-01-02") }
	n := 0
	try := func(at time.Time, d string) []map[string]any {
		leiNow = func() time.Time { return at }
		n++
		a := bt.dial("daily", "U"+itoa(n))
		return a.do(map[string]any{"t": "lei", "op": "daily", "day": d, "ref": "r"})
	}
	// One person at 15:00 UTC on D: D-1 refused (it was paid), D and D+1 taken, D+2 refused, D again "once"
	at := time.Date(2026, 3, 10, 15, 0, 0, 0, time.UTC)
	leiNow = func() time.Time { return at }
	a := bt.dial("daily", "A")
	daily := func(d string) []map[string]any {
		return a.do(map[string]any{"t": "lei", "op": "daily", "day": d, "ref": "r"})
	}
	mustRefuse(t, daily(day(at, -1)), "lei", "day")
	mustTake(t, daily(day(at, 0)))
	mustTake(t, daily(day(at, 1)))
	mustRefuse(t, daily(day(at, 2)), "lei", "day")
	mustRefuse(t, daily(day(at, 0)), "lei", "once")
	if v := bt.purse("daily", "A"); v != leiStart+2*leiDaily {
		t.Fatalf("purse %v: not two bonuses", v)
	}
	// 05:00 UTC: yesterday still is today out west; tomorrow isn't anywhere yet
	early := time.Date(2026, 3, 10, 5, 0, 0, 0, time.UTC)
	leiNow = func() time.Time { return early }
	b := bt.dial("daily", "B")
	mustTake(t, b.do(map[string]any{"t": "lei", "op": "daily", "day": day(early, -1)}))
	mustTake(t, b.do(map[string]any{"t": "lei", "op": "daily", "day": day(early, 0)}))
	mustRefuse(t, b.do(map[string]any{"t": "lei", "op": "daily", "day": day(early, 1)}), "lei", "day")
	// Honest clients at the edges of the time zones
	late := time.Date(2026, 3, 10, 23, 30, 0, 0, time.UTC)
	mustTake(t, try(late, late.Add(14*time.Hour).Format("2006-01-02")))  // UTC+14: D+1
	mustTake(t, try(late, late.Add(-12*time.Hour).Format("2006-01-02"))) // UTC-12: D
	night := time.Date(2026, 3, 10, 0, 30, 0, 0, time.UTC)
	mustTake(t, try(night, night.Add(-12*time.Hour).Format("2006-01-02"))) // UTC-12: D-1
	mustTake(t, try(night, night.Add(14*time.Hour).Format("2006-01-02")))  // UTC+14: D
	mustRefuse(t, try(night, day(night, 1)), "lei", "day")
}

// server-d1-4: e2e-publish has its own budget; a record published again unchanged tells nobody.
func TestDebug3E2EPublishRate(t *testing.T) {
	oldGap := pokeGap
	defer func() { pokeGap = oldGap }()
	pokeGap = 0 // the pokes below only mark the end of what Bob got
	s, hs := newTestServer(t, nil)
	ka, kb := newKey(t), newKey(t)
	// Bob first: the first person on a server may be its owner (staff isn't limited)
	b, _ := dialVWith(t, hs, kb, "Bogdan", map[string]any{"dev": "dev-b"})
	a, _ := dialVWith(t, hs, ka, "Ana", map[string]any{"dev": "dev-a"})
	if s.hub.staff(a.uid) {
		t.Fatal("Ana is staff: the test needs an ordinary member")
	}
	now := time.Now().UnixMilli()
	const sent = 20
	for i := range sent {
		a.send(map[string]any{"t": "e2e-publish", "rec": e2eRec(t, ka, "dev-a", now+int64(i))})
	}
	published, rated := 0, 0
	for published+rated < sent {
		m := a.wait(func(m map[string]any) bool {
			return m["t"] == "e2e-published" || (m["t"] == "error" && m["op"] == "e2e-publish")
		})
		switch {
		case m["t"] == "e2e-published":
			published++
		case m["why"] == "rate":
			rated++
		default:
			t.Fatalf("refused: %v", m)
		}
	}
	if published != int(e2ePubBurst) || rated != sent-int(e2ePubBurst) {
		t.Fatalf("published %d, rate-refused %d", published, rated)
	}
	// What Bob got so far: a poke from Ana after it all marks the end (her read loop is in order)
	countChanged := func() int {
		t.Helper()
		a.send(map[string]any{"t": "poke", "uid": b.uid})
		n := 0
		for {
			m := b.wait(func(m map[string]any) bool { return m["t"] == "e2e-changed" || m["t"] == "poke" })
			if m["t"] == "poke" {
				return n
			}
			n++
		}
	}
	if n := countChanged(); n > int(e2ePubBurst) {
		t.Fatalf("Bob was told %d times", n)
	}
	// The budget comes back
	time.Sleep(time.Duration(float64(time.Second)/e2ePubRate) + 100*time.Millisecond)
	rec := e2eRec(t, ka, "dev-a", now+100)
	a.send(map[string]any{"t": "e2e-publish", "rec": rec})
	a.wait(isT("e2e-published"))
	if n := countChanged(); n != 1 {
		t.Fatalf("a new key: Bob told %d times", n)
	}
	seen := func() int64 {
		var v int64
		if err := s.store.db.QueryRow(`SELECT seen FROM e2e_devices WHERE uid=? AND dev=?`, a.uid, "dev-a").Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	was := seen()
	// The same record again: answered, seen moves, nobody told
	time.Sleep(time.Duration(float64(time.Second)/e2ePubRate) + 100*time.Millisecond)
	a.send(map[string]any{"t": "e2e-publish", "rec": rec})
	a.wait(isT("e2e-published"))
	if n := countChanged(); n != 0 {
		t.Fatalf("an unchanged key: Bob told %d times", n)
	}
	if seen() <= was {
		t.Fatal("seen didn't move")
	}
}

// server-d1-6: secret.key is replaced only when there is none or it's too short; unreadable is an error.
func TestDebug3LoadSecret(t *testing.T) {
	oldTries, oldPause := secretReadTries, secretReadPause
	defer func() { secretReadTries, secretReadPause = oldTries, oldPause }()
	secretReadTries, secretReadPause = 2, 10*time.Millisecond

	// A first run makes one, the next reads it
	dir := t.TempDir()
	k1, err := loadSecret(dir)
	if err != nil || len(k1) != 32 {
		t.Fatal(len(k1), err)
	}
	k2, err := loadSecret(dir)
	if err != nil || string(k2) != string(k1) {
		t.Fatal("a second start changed the key", err)
	}
	// One there already (longer than 32 bytes too): as it is
	dir = t.TempDir()
	f := filepath.Join(dir, "secret.key")
	long := []byte(strings.Repeat("k", 40))
	if err := os.WriteFile(f, long, 0o600); err != nil {
		t.Fatal(err)
	}
	if k, err := loadSecret(dir); err != nil || string(k) != string(long) {
		t.Fatal("kept key", err)
	}
	// Unreadable (a folder in its place): an error, nothing replaced or made
	dir = t.TempDir()
	f = filepath.Join(dir, "secret.key")
	if err := os.Mkdir(f, 0o700); err != nil {
		t.Fatal(err)
	}
	if k, err := loadSecret(dir); err == nil || k != nil {
		t.Fatalf("unreadable key: %d bytes, %v", len(k), err)
	} else if errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if st, err := os.Stat(f); err != nil || !st.IsDir() {
		t.Fatal("the unreadable one was replaced", err)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 1 {
		t.Fatalf("%d entries in the folder", len(ents))
	}
	// Too short: put aside as secret.key.bad, a new one made
	dir = t.TempDir()
	f = filepath.Join(dir, "secret.key")
	if err := os.WriteFile(f, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f+".bad", []byte("older bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	k, err := loadSecret(dir)
	if err != nil || len(k) != 32 {
		t.Fatal(len(k), err)
	}
	if b, _ := os.ReadFile(f + ".bad"); string(b) != "short" {
		t.Fatalf("secret.key.bad: %q", b)
	}
	if b, _ := os.ReadFile(f); string(b) != string(k) {
		t.Fatal("the new key isn't on disk")
	}
}
