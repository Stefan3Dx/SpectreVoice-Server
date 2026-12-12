package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// Debug 2 regressions (server-d2-*).

// upload posts body as name for tok and returns the status and the link.
func d2Upload(t *testing.T, base, tok, name string, body io.Reader) (int, string) {
	t.Helper()
	res, err := http.Post(base+"/files?token="+url.QueryEscape(tok)+"&name="+url.QueryEscape(name), "", body)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var up struct {
		URL string `json:"url"`
	}
	_ = json.NewDecoder(res.Body).Decode(&up)
	return res.StatusCode, up.URL
}

// noRedirect is a client that shows redirects instead of following them.
var noRedirect = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Timeout:       10 * time.Second,
}

// server-d2-2: a file named index.html is served (ServeFile redirected it to its folder, a 404).
func TestDebug2IndexHTMLDownload(t *testing.T) {
	s, srv := newTestServer(t, nil)
	s.files = &fileStore{dir: t.TempDir(), maxSize: 1 << 20, keep: time.Hour}
	tok := s.makeToken(newUID(t))
	code, link := d2Upload(t, srv.URL, tok, "index.html", strings.NewReader("<p>site</p>"))
	if code != 200 || !strings.HasSuffix(link, "/index.html") {
		t.Fatalf("upload: %d %q", code, link)
	}
	res, err := noRedirect.Get(srv.URL + link)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || string(b) != "<p>site</p>" {
		t.Fatalf("index.html download: %d %q (Location %q)", res.StatusCode, b, res.Header.Get("Location"))
	}
	if ct, cd := res.Header.Get("Content-Type"), res.Header.Get("Content-Disposition"); ct != "application/octet-stream" || !strings.HasPrefix(cd, "attachment") {
		t.Fatalf("index.html headers: %q %q", ct, cd)
	}

	// Range still works (video seeking), HEAD too, and a missing name is a 404
	_, link = d2Upload(t, srv.URL, tok, "a.txt", strings.NewReader("0123456789"))
	req, _ := http.NewRequest(http.MethodGet, srv.URL+link, nil)
	req.Header.Set("Range", "bytes=2-5")
	res, err = noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusPartialContent || string(b) != "2345" || res.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("range: %d %q %q", res.StatusCode, b, res.Header.Get("Content-Type"))
	}
	res, err = noRedirect.Head(srv.URL + link)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || res.ContentLength != 10 {
		t.Fatalf("head: %d %d", res.StatusCode, res.ContentLength)
	}
	id := strings.Split(strings.TrimPrefix(link, "/f/"), "/")[0]
	for _, p := range []string{"/f/" + id + "/missing.txt", "/f/" + id + "/space", "/f/" + id + "/.space", "/f/" + id + "/"} {
		res, err = noRedirect.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 404 {
			t.Fatalf("%s: %d", p, res.StatusCode)
		}
	}
}

// d2Pending starts an upload whose body comes from the returned pipe; its status arrives on the channel.
func d2Pending(t *testing.T, base, tok, name string) (*io.PipeWriter, chan int) {
	t.Helper()
	pr, pw := io.Pipe()
	req, _ := http.NewRequest(http.MethodPost, base+"/files?token="+url.QueryEscape(tok)+"&name="+name, pr)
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

func (fs *fileStore) d2Counts() (reserved int64, uids, ips int) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.reserved, len(fs.upUID), len(fs.upIP)
}

func d2WaitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); {
		if time.Now().After(end) {
			t.Fatalf("waited for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func d2Status(t *testing.T, got chan int) int {
	t.Helper()
	select {
	case c := <-got:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("the upload didn't end")
		return 0
	}
}

// server-d2-1: uploads at once are capped per person and per address, before anything is reserved.
func TestDebug2UploadCaps(t *testing.T) {
	s, srv := newTestServer(t, nil)
	fs := &fileStore{dir: t.TempDir(), maxSize: 8 << 20, keep: time.Hour, quota: 1 << 30, upPerUID: 2, upPerIP: 3}
	s.files = fs
	a, b, c := s.makeToken(newUID(t)), s.makeToken(newUID(t)), s.makeToken(newUID(t))
	a1, a1got := d2Pending(t, srv.URL, a, "a1.bin")
	a2, a2got := d2Pending(t, srv.URL, a, "a2.bin")
	d2WaitFor(t, "two uploads going", func() bool { r, _, _ := fs.d2Counts(); return r == 2*(8<<20) })
	if code, _ := d2Upload(t, srv.URL, a, "a3.txt", strings.NewReader("x")); code != http.StatusTooManyRequests {
		t.Fatalf("third upload of one person: %d", code)
	}
	if r, _, _ := fs.d2Counts(); r != 2*(8<<20) {
		t.Fatalf("the refused upload changed the reservation: %d", r)
	}
	// Someone else (same address, under its cap) still uploads
	if code, _ := d2Upload(t, srv.URL, b, "b1.txt", strings.NewReader("hello")); code != 200 {
		t.Fatalf("another person's upload: %d", code)
	}
	// The address's cap: b holds the third slot, c is refused
	b2, b2got := d2Pending(t, srv.URL, b, "b2.bin")
	d2WaitFor(t, "three uploads going", func() bool { r, _, _ := fs.d2Counts(); return r == 3*(8<<20) })
	if code, _ := d2Upload(t, srv.URL, c, "c.txt", strings.NewReader("x")); code != http.StatusTooManyRequests {
		t.Fatalf("over the address's cap: %d", code)
	}
	for i, p := range []*io.PipeWriter{a1, a2, b2} {
		_, _ = p.Write([]byte("data"))
		p.Close()
		if code := d2Status(t, []chan int{a1got, a2got, b2got}[i]); code != 200 {
			t.Fatalf("pending upload %d: %d", i, code)
		}
	}
	d2WaitFor(t, "counters back to zero", func() bool { r, u, i := fs.d2Counts(); return r == 0 && u == 0 && i == 0 })
	if code, _ := d2Upload(t, srv.URL, a, "again.txt", strings.NewReader("x")); code != 200 {
		t.Fatalf("upload after the others ended: %d", code)
	}
	// A normal multi-MB upload still goes through and downloads whole
	big := strings.Repeat("0123456789abcdef", 3<<16) // 3 MB
	code, link := d2Upload(t, srv.URL, c, "big.bin", strings.NewReader(big))
	if code != 200 {
		t.Fatalf("big upload: %d", code)
	}
	res, err := http.Get(srv.URL + link)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(got) != big {
		t.Fatalf("big download: %d bytes", len(got))
	}
}

// server-d2-1: a stalled or trickling upload ends soon and gives its reservation back.
func TestDebug2UploadStall(t *testing.T) {
	s, srv := newTestServer(t, nil)
	dir := t.TempDir()
	fs := &fileStore{dir: dir, maxSize: 8 << 20, keep: time.Hour, quota: 1 << 30, spaceQuota: 1 << 30,
		upIdle: 300 * time.Millisecond, upGrace: 400 * time.Millisecond, upMinRate: 1 << 20}
	s.files = fs
	tok := s.makeToken(newUID(t))
	check := func(what string) {
		t.Helper()
		d2WaitFor(t, what+": counters back", func() bool { r, u, i := fs.d2Counts(); return r == 0 && u == 0 && i == 0 })
		fs.mu.Lock()
		res := fs.spaceRes[mainSpace]
		fs.mu.Unlock()
		if res != 0 {
			t.Fatalf("%s: space reservation %d", what, res)
		}
		if left, _ := os.ReadDir(dir); len(left) != 0 {
			t.Fatalf("%s: %d folders left", what, len(left))
		}
	}
	// Silent after a few bytes: the idle deadline ends it
	pw, got := d2Pending(t, srv.URL, tok, "stall.bin")
	_, _ = pw.Write([]byte("abc"))
	start := time.Now()
	if code := d2Status(t, got); code != http.StatusBadRequest {
		t.Fatalf("stalled upload: %d", code)
	}
	if el := time.Since(start); el > 3*time.Second {
		t.Fatalf("stalled upload took %v", el)
	}
	check("stall")
	// A byte every 50 ms (never silent for the idle time): the rate floor ends it after the grace
	pw, got = d2Pending(t, srv.URL, tok, "trickle.bin")
	stop := make(chan struct{})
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
	defer close(stop)
	if code := d2Status(t, got); code != http.StatusBadRequest {
		t.Fatalf("trickling upload: %d", code)
	}
	check("trickle")
	// A quick upload is untouched by the floor
	if code, _ := d2Upload(t, srv.URL, tok, "quick.txt", strings.NewReader("quick")); code != 200 {
		t.Fatalf("quick upload: %d", code)
	}
}

// server-d2-3: temp-edit hashes a password a few times a minute per person, no more.
func TestDebug2TempEditPasswordRate(t *testing.T) {
	s, hs := newTestServer(t, nil)
	key := newKey(t)
	bob, _ := dialV(t, hs, key, "Bob", "")
	bob.send(map[string]any{"t": "temp-create", "name": "b"})
	id := int64(bob.wait(isDone("temp-create"))["id"].(float64))
	pass := func() string {
		s.hub.mu.Lock()
		defer s.hub.mu.Unlock()
		return s.hub.chans[id].pass
	}
	edit := func(c *tclient, m map[string]any) map[string]any {
		t.Helper()
		m["t"], m["id"] = "temp-edit", id
		c.send(m)
		return c.wait(func(m map[string]any) bool {
			return (m["t"] == "done" || m["t"] == "error") && m["op"] == "temp-edit"
		})
	}
	// Five go through; the same password twice keeps its hash
	var p1 string
	for i, p := range []string{"p1", "p1", "p2", "p3", "p4"} {
		if r := edit(bob, map[string]any{"password": p}); r["t"] != "done" {
			t.Fatalf("edit %d: %v", i, r)
		}
		if i == 0 {
			p1 = pass()
		} else if i == 1 && pass() != p1 {
			t.Fatal("the same password was hashed again")
		}
	}
	kept := pass()
	work := tempPassWork.Load()
	// The sixth within the minute is refused and changes nothing
	if r := edit(bob, map[string]any{"password": "p6"}); r["t"] != "error" || r["why"] != "rate" {
		t.Fatalf("sixth: %v", r)
	}
	if pass() != kept {
		t.Fatal("a refused edit changed the password")
	}
	// Another session of the same person is limited too
	bob2, _ := dialV(t, hs, key, "Bob", "")
	if r := edit(bob2, map[string]any{"password": "p7"}); r["t"] != "error" || r["why"] != "rate" {
		t.Fatalf("second session: %v", r)
	}
	// Many more cost no bcrypt at all
	for i := 0; i < 100; i++ {
		bob.send(map[string]any{"t": "temp-edit", "id": id, "password": fmt.Sprint("x", i)})
	}
	for i := 0; i < 100; i++ {
		if r := bob.wait(isErrOp("temp-edit")); r["why"] != "rate" {
			t.Fatalf("flood %d: %v", i, r)
		}
	}
	if n := tempPassWork.Load() - work; n != 0 {
		t.Fatalf("%d bcrypt runs while limited", n)
	}
	// A name alone, and taking the password away, still work while limited
	if r := edit(bob, map[string]any{"name": "renamed"}); r["t"] != "done" {
		t.Fatalf("name only: %v", r)
	}
	if r := edit(bob, map[string]any{"password": ""}); r["t"] != "done" || pass() != "" {
		t.Fatalf("clearing: %v", r)
	}
	s.hub.mu.Lock()
	c := *s.hub.chans[id]
	s.hub.mu.Unlock()
	if c.Name != "renamed" || c.HasPass {
		t.Fatalf("channel: %+v", c)
	}
}

// server-d2-4: dm-read keeps marks only for conversations there are, and a bounded number per person.
func TestDebug2DMReadOnlyRealConversations(t *testing.T) {
	s, hs := newTestServer(t, nil)
	kb := newKey(t)
	ana, _ := dialV(t, hs, newKey(t), "Ana", "")
	b1, _ := dialV(t, hs, kb, "Bob", "")
	b2, _ := dialV(t, hs, kb, "Bob", "")
	db := s.store.db
	rows := func() (n int) {
		_ = db.QueryRow(`SELECT COUNT(*) FROM dm_reads WHERE uid=?`, b1.uid).Scan(&n)
		return
	}
	say := func(from, to string) int64 {
		r, err := db.Exec(`INSERT INTO messages(conv,from_uid,from_name,text,at) VALUES(?,?,?,?,?)`, dmConv(from, to), from, "x", "hi", time.Now().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		id, _ := r.LastInsertId()
		return id
	}
	// Made-up people: refused, nothing kept
	for i := 0; i < 15; i++ {
		b1.send(map[string]any{"t": "dm-read", "with": newUID(t), "id": 5})
		if e := refusal(b1, "dm-read"); e["why"] != "bad" {
			t.Fatalf("made-up %d: %v", i, e)
		}
	}
	if n := rows(); n != 0 {
		t.Fatalf("%d rows for made-up conversations", n)
	}
	// A real one: kept, told to the other session, capped at its newest message, never back
	id := say(ana.uid, b1.uid)
	b1.send(map[string]any{"t": "dm-read", "with": ana.uid, "id": id + 1000})
	if r := b2.wait(isT("dm-read")); r["with"] != ana.uid || int64(r["id"].(float64)) != id {
		t.Fatalf("echo: %v", r)
	}
	b1.send(map[string]any{"t": "dm-read", "with": ana.uid, "id": 1})
	if r := b2.wait(isT("dm-read")); int64(r["id"].(float64)) != id {
		t.Fatalf("went back: %v", r)
	}
	if n := rows(); n != 1 {
		t.Fatalf("rows: %d", n)
	}
	// At the cap: a new conversation is refused (full), the one marked already still moves on
	for i := 0; i < maxDMReads-1; i++ {
		if _, err := db.Exec(`INSERT INTO dm_reads(uid,conv,last) VALUES(?,?,1)`, b1.uid, fmt.Sprint("d:fill", i)); err != nil {
			t.Fatal(err)
		}
	}
	cara, _ := dialV(t, hs, newKey(t), "Cara", "")
	cid := say(cara.uid, b1.uid)
	b1.send(map[string]any{"t": "dm-read", "with": cara.uid, "id": cid})
	if e := refusal(b1, "dm-read"); e["why"] != "full" {
		t.Fatalf("past the cap: %v", e)
	}
	id2 := say(ana.uid, b1.uid)
	b1.send(map[string]any{"t": "dm-read", "with": ana.uid, "id": id2})
	if r := b2.wait(isT("dm-read")); r["with"] != ana.uid || int64(r["id"].(float64)) != id2 {
		t.Fatalf("existing at the cap: %v", r)
	}
	if n := rows(); n != maxDMReads {
		t.Fatalf("rows at the cap: %d", n)
	}
}

// server-d2-6: a request body that trickles in is cut after the body deadline (the server has no ReadTimeout).
func TestDebug2BodyDeadline(t *testing.T) {
	old := bodyWait
	bodyWait = 300 * time.Millisecond
	t.Cleanup(func() { bodyWait = old })
	freshCrashLimits(t, 100, 100)
	bt := newBusTest(t, nil, nil)
	tok := url.QueryEscape(bt.token(newUID(t), false))
	host := strings.TrimPrefix(bt.srv.URL, "http://")
	for _, path := range []string{"/crash?token=" + tok + "&name=x&file=f.txt", "/backup/" + strings.Repeat("d", 32) + "?token=" + tok} {
		c, err := net.Dial("tcp", host)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fmt.Fprintf(c, "PUT %s HTTP/1.1\r\nHost: %s\r\nContent-Length: 1000\r\n\r\nA", path, host)
		start := time.Now()
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		line, err := bufio.NewReader(c).ReadString('\n')
		c.Close()
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			t.Fatalf("%s: the server still waits for the body after %v", path, time.Since(start))
		}
		if strings.Contains(line, " 200 ") {
			t.Fatalf("%s: a cut body was taken: %q", path, line)
		}
		if el := time.Since(start); el > 3*time.Second {
			t.Fatalf("%s: cut after %v", path, el)
		}
	}
	// Whole bodies still go in, also on a kept-alive connection after the deadline would have passed
	for i, path := range []string{"/crash?token=" + tok + "&name=x&file=f.txt", "/backup/" + strings.Repeat("e", 32) + "?token=" + tok} {
		req, _ := http.NewRequest(http.MethodPut, bt.srv.URL+path, strings.NewReader("stack"))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatalf("%s: %d", path, res.StatusCode)
		}
		if i == 0 {
			time.Sleep(2 * bodyWait)
		}
	}
}

// server-d2-6: once the whole body is in, the deadline is lifted, so work after the read (the soundboard's
// transcode runs under the request's context) isn't cancelled when it passes.
func TestDebug2BodyDeadlineLifted(t *testing.T) {
	got := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lift := bodyDeadline(w, r, 100*time.Millisecond)
		_, _ = io.ReadAll(r.Body)
		lift()
		time.Sleep(400 * time.Millisecond)
		got <- r.Context().Err()
	}))
	defer srv.Close()
	res, err := http.Post(srv.URL, "", strings.NewReader("body"))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if err := <-got; err != nil {
		t.Fatalf("the request's context ended: %v", err)
	}
}

// server-d2-1/6: an upload with a Content-Length that stalls is cut too (not only a chunked one).
func TestDebug2UploadStallWithLength(t *testing.T) {
	s, srv := newTestServer(t, nil)
	s.files = &fileStore{dir: t.TempDir(), maxSize: 8 << 20, keep: time.Hour, upIdle: 300 * time.Millisecond}
	host := strings.TrimPrefix(srv.URL, "http://")
	c, err := net.Dial("tcp", host)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = fmt.Fprintf(c, "POST /files?token=%s&name=a.bin HTTP/1.1\r\nHost: %s\r\nContent-Length: 100000\r\n\r\nA", url.QueryEscape(s.makeToken(newUID(t))), host)
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	start := time.Now()
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil || !strings.Contains(line, " 400 ") || time.Since(start) > 3*time.Second {
		t.Fatalf("stalled upload: %q %v after %v", line, err, time.Since(start))
	}
}

// server-d2-8: the call limits' maps drop what no longer limits anyone; whoever is limited stays limited.
func TestDebug2CallMapsPruned(t *testing.T) {
	ch := newCallHub(0)
	now := time.Now()
	old := now.Add(-2 * time.Hour)
	for i := 0; i < 500; i++ {
		ch.pairs[fmt.Sprint("old", i, ">x")] = []time.Time{old}
		ch.invites[fmt.Sprint("old", i)] = &callBucket{tokens: 0, at: old}
	}
	full := make([]time.Time, callPairHour)
	for i := range full {
		full[i] = now.Add(-time.Duration(i+1) * time.Minute)
	}
	ch.pairs["L>x"] = full
	ch.invites["E"] = &callBucket{tokens: 0, at: now}                     // empty
	ch.invites["P"] = &callBucket{tokens: 2, at: now.Add(-time.Second)}   // part refilled
	ch.invites["F"] = &callBucket{tokens: callInviteBurst - 0.5, at: old} // refilled long ago
	ch.prune(now)
	if len(ch.pairs) != 1 || len(ch.invites) != 2 || ch.invites["E"] == nil || ch.invites["P"] == nil {
		t.Fatalf("after the prune: %d pairs, %d callers", len(ch.pairs), len(ch.invites))
	}
	if len(ch.pairs["L>x"]) < callPairHour || takeBucket(ch.invites, "E", callInviteBurst, callInviteRate) {
		t.Fatal("a limited caller was let go by the prune")
	}

	// Through the server: an invite past the threshold clears them; a refused one leaves no empty history
	s, _, a, b := callPair(t, func(c *config) { c.callsRoute = "p2p" })
	s.calls.mu.Lock()
	for i := 0; i < callPruneAt+10; i++ {
		s.calls.pairs[fmt.Sprint("old", i, ">x")] = []time.Time{old}
		s.calls.invites[fmt.Sprint("old", i)] = &callBucket{tokens: 0, at: old}
	}
	s.calls.invites[b.uid] = &callBucket{tokens: 0, at: time.Now().Add(time.Hour)} // b has no invites left
	s.calls.mu.Unlock()
	b.send(map[string]any{"t": "call-invite", "to": a.uid})
	if e := b.wait(isT("error")); e["op"] != "call-invite" || e["why"] != "rate" {
		t.Fatal(e)
	}
	ring(t, a, b)
	s.calls.mu.Lock()
	_, kept := s.calls.pairs[b.uid+">"+a.uid]
	np, ni := len(s.calls.pairs), len(s.calls.invites)
	s.calls.mu.Unlock()
	if kept {
		t.Fatal("a refused invite left an empty history")
	}
	if np != 1 || ni != 2 {
		t.Fatalf("after an invite past the threshold: %d pairs, %d callers", np, ni)
	}
}
