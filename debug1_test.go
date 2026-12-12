package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Debug 1 regressions (server-d1-*).

// storedRaw is the raw record kind/id holds in the loaded space (nil: none).
func (bt *busTest) storedRaw(space, kind, id string) json.RawMessage {
	bt.s.bus.mu.Lock()
	defer bt.s.bus.mu.Unlock()
	sp := bt.s.bus.spaces[space]
	if sp == nil {
		return nil
	}
	raw, ok := sp.state[kind][id]
	if !ok {
		return nil
	}
	if raw == nil {
		return json.RawMessage{}
	}
	return raw
}

// noNullPut fails when one of msgs is a put whose value is null (a record wiped by a value JSON can't carry).
func noNullPut(t *testing.T, msgs []map[string]any) {
	t.Helper()
	for _, m := range msgs {
		if m["t"] == "put" && m["v"] == nil {
			t.Fatalf("a put with v:null: %v", m)
		}
	}
}

// server-d1-1: two incr of 1e308 on someone else's scores record (or two add of 1e308 on one's profile) overflow
// to +Inf; the record must stay, finite and bounded, never be stored as nothing.
func TestDebug1NumberOverflowKeepsRecord(t *testing.T) {
	bt := newBusTest(t, nil, nil)
	const space = "ovf"
	victim, attacker := "AAAAAAAAAAAAAAAAAAAA", "BBBBBBBBBBBBBBBBBBBB"
	a := bt.dial(space, victim)
	b := bt.dial(space, attacker)
	mustTake(t, a.do(map[string]any{"t": "put", "kind": "scores", "id": victim, "v": map[string]any{"name": "Ana", "a": map[string]any{"c": 3.0}}}))
	var seen []map[string]any
	for i := 0; i < 2; i++ {
		seen = append(seen, b.do(map[string]any{"t": "incr", "kind": "scores", "id": victim, "inc": map[string]any{"a.b": 1e308}})...)
	}
	seen = append(seen, a.sync()...)
	noNullPut(t, seen)
	check := func(kind, id, field string, get func(map[string]any) float64) {
		t.Helper()
		raw := bt.storedRaw(space, kind, id)
		if len(raw) == 0 || !json.Valid(raw) {
			t.Fatalf("%s/%s stored as %q", kind, id, raw)
		}
		rec := decodeRecord(raw)
		if field != "" && rec[field] == nil {
			t.Fatalf("%s/%s lost %q: %s", kind, id, field, raw)
		}
		if v := get(rec); math.IsInf(v, 0) || math.IsNaN(v) || math.Abs(v) > busNumMax {
			t.Fatalf("%s/%s out of range: %v", kind, id, v)
		}
	}
	group := func(rec map[string]any) float64 { g, _ := rec["a"].(map[string]any); return num(g["b"]) }
	check("scores", victim, "name", group)
	if g, _ := decodeRecord(bt.storedRaw(space, "scores", victim))["a"].(map[string]any); num(g["c"]) != 3 {
		t.Fatalf("the other counter changed: %v", g)
	}
	// A value planted with put is pulled back by the next incr instead of overflowing
	mustTake(t, a.do(map[string]any{"t": "put", "kind": "scores", "id": victim, "v": map[string]any{"name": "Ana", "a": map[string]any{"b": 1e308}}}))
	noNullPut(t, b.do(map[string]any{"t": "incr", "kind": "scores", "id": victim, "inc": map[string]any{"a.b": 1e308}}))
	check("scores", victim, "name", group)
	noNullPut(t, b.do(map[string]any{"t": "incr", "kind": "scores", "id": victim, "max": map[string]any{"a.m": 1e308}}))
	check("scores", victim, "name", func(rec map[string]any) float64 { g, _ := rec["a"].(map[string]any); return num(g["m"]) })
	// add on one's own profile
	mustTake(t, a.do(map[string]any{"t": "put", "kind": "profiles", "id": victim, "v": map[string]any{"name": "Ana"}}))
	seen = nil
	for i := 0; i < 2; i++ {
		seen = append(seen, a.do(map[string]any{"t": "add", "kind": "profiles", "id": victim, "d": 1e308})...)
	}
	noNullPut(t, seen)
	check("profiles", victim, "name", func(rec map[string]any) float64 { return num(rec["v"]) })
}

// server-d1-4: the last one out unloads the space; when that final save fails the space must stay in memory,
// dirty, and go once a later save works (before, its changes since the last save were lost).
func TestDebug1UnloadKeepsUnsavedSpace(t *testing.T) {
	bt := newBusTest(t, nil, nil)
	const space = "unl"
	b := bt.s.bus
	if b.dir == "" {
		t.Skip("bus without a folder")
	}
	c := bt.dial(space, "AAAAAAAAAAAAAAAAAAAA")
	mustTake(t, c.do(map[string]any{"t": "put", "kind": "scores", "id": "first", "v": map[string]any{"n": 1.0}}))
	b.saveDirty()
	f := spaceFile(b.dir, space)
	if _, err := os.Stat(f); err != nil {
		t.Fatal(err)
	}
	mustTake(t, c.do(map[string]any{"t": "put", "kind": "scores", "id": "second", "v": map[string]any{"n": 2.0}}))
	// The final save can't replace the file: a folder with something in it stands where it goes
	if err := os.Remove(f); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(f, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = c.ws.Close()
	var kept *busSpace
	for i := 0; ; i++ {
		b.mu.Lock()
		sp := b.spaces[space]
		left := sp == nil || len(sp.clients) == 0 && sp.unload
		if left {
			kept = sp
		}
		b.mu.Unlock()
		if left {
			break
		}
		if i > 500 {
			t.Fatal("never left")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if kept == nil {
		t.Fatal("the space was unloaded unsaved: its last changes are lost")
	}
	b.mu.Lock()
	dirty := kept.dirty
	b.mu.Unlock()
	if !dirty {
		t.Fatal("kept but not dirty: never saved again")
	}
	if err := os.RemoveAll(f); err != nil {
		t.Fatal(err)
	}
	b.saveDirty()
	data, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	var st map[string]map[string]json.RawMessage
	if err := json.Unmarshal(data, &st); err != nil || st["scores"]["second"] == nil || st["scores"]["first"] == nil {
		t.Fatalf("saved: %s (%v)", data, err)
	}
	b.mu.Lock()
	still := b.spaces[space] != nil
	b.mu.Unlock()
	if still {
		t.Fatal("saved but still loaded")
	}
	// Loaded again from the file, the second record is there
	c = bt.dial(space, "AAAAAAAAAAAAAAAAAAAA")
	if c.state["scores"]["second"] == nil {
		t.Fatalf("after loading: %v", c.state["scores"])
	}
}

// server-d1-5: a refund share whose purse can't be written stays in the pot (that person's alone), and the pot
// isn't deleted (before, those Lei were destroyed).
func TestDebug1RefundKeepsUnpaid(t *testing.T) {
	bt := newBusTest(t, nil, nil)
	const space = "refund"
	k := bt.dial(space, "K")
	a := bt.dial(space, "A")
	pb := bt.dial(space, "B")
	all := []string{"K", "A", "B"}
	// B's purse can't be written while a field too big for a record sits in it
	block := func(on bool) {
		t.Helper()
		bt.s.bus.mu.Lock()
		defer bt.s.bus.mu.Unlock()
		sp := bt.s.bus.spaces[space]
		rec := decodeRecord(sp.state["lei"]["B"])
		if on {
			rec["pad"] = strings.Repeat("x", busMaxValue)
		} else {
			delete(rec, "pad")
		}
		raw, _ := json.Marshal(rec)
		sp.set("lei", "B", raw)
	}
	fill := func(id string) {
		t.Helper()
		mustTake(t, k.do(map[string]any{"t": "pot", "op": "open", "id": id, "kind": "POKER"}))
		mustTake(t, a.do(map[string]any{"t": "pot", "op": "allow", "id": id, "keeper": "K", "n": 500.0}))
		mustTake(t, pb.do(map[string]any{"t": "pot", "op": "allow", "id": id, "keeper": "K", "n": 500.0}))
		mustTake(t, k.do(map[string]any{"t": "pot", "op": "move", "id": id, "d": map[string]any{"A": -300.0, "B": -200.0}}))
	}
	keptForB := func(id string) {
		t.Helper()
		p := bt.pot(space, id)
		if p == nil {
			t.Fatal("the pot was deleted with B's Lei in it")
		}
		if p.V != 200 || len(p.In) != 1 || p.In["B"] != 200 {
			t.Fatalf("kept: %+v", p)
		}
		if bt.purse(space, "A") != 1000 || bt.purse(space, "B") != 800 {
			t.Fatalf("purses: A %v B %v", bt.purse(space, "A"), bt.purse(space, "B"))
		}
	}
	fill("t1")
	total := bt.lei(space, all...)
	block(true)
	mustRefuse(t, k.do(map[string]any{"t": "pot", "op": "close", "id": "t1"}), "pot", "full")
	keptForB("t1")
	if got := bt.lei(space, all...); got != total {
		t.Fatalf("Lei lost: %v, was %v", got, total)
	}
	// Opening it again doesn't mix B's leftover into a new game
	mustRefuse(t, k.do(map[string]any{"t": "pot", "op": "open", "id": "t1", "kind": "POKER"}), "pot", "full")
	keptForB("t1")
	block(false)
	mustTake(t, k.do(map[string]any{"t": "pot", "op": "close", "id": "t1"}))
	if bt.pot(space, "t1") != nil || bt.purse(space, "B") != 1000 || bt.lei(space, all...) != total {
		t.Fatalf("after the retry: %+v B %v", bt.pot(space, "t1"), bt.purse(space, "B"))
	}
	// The same through the sweep of a pot nobody touched for a day
	fill("t2")
	block(true)
	now := time.Now()
	bt.s.bus.mu.Lock()
	bt.s.bus.spaces[space].sweepPots(now.Add(potIdleFull + time.Hour))
	bt.s.bus.mu.Unlock()
	keptForB("t2")
	if bt.lei(space, all...) != total {
		t.Fatal("Lei lost in the sweep")
	}
	block(false)
	bt.s.bus.mu.Lock()
	bt.s.bus.spaces[space].sweepPots(now.Add(2*potIdleFull + 3*time.Hour))
	bt.s.bus.mu.Unlock()
	if bt.pot(space, "t2") != nil || bt.purse(space, "B") != 1000 || bt.lei(space, all...) != total {
		t.Fatalf("after the second sweep: %+v B %v", bt.pot(space, "t2"), bt.purse(space, "B"))
	}
}

// server-d1-6: a /v1/link socket sending only messages that are refused is closed after linkMaxRefusals, and
// a rendezvous on other sockets meanwhile still works (before, it was answered until the TTL).
func TestDebug1LinkRefusalsClose(t *testing.T) {
	s, hs := newTestServer(t, nil)
	for _, flood := range []map[string]any{{"t": "nope"}, {"t": "link-msg", "m": 5}} {
		f := linkDial(t, hs)
		a := linkDial(t, hs)
		id := a.open()
		var b *lclient
		// Message by message (each answer read before the next is sent: a socket closed with unread data in it
		// may lose what it had sent); a real rendezvous goes on in the middle of it
		replies, last := 0, ""
		var err error
		for i := 0; i < 200; i++ {
			if i == 10 {
				b = linkDial(t, hs)
				b.send(map[string]any{"t": "link-join", "id": id, "m": "hi"})
				b.next("link-joined")
				a.next("link-peer")
				a.send(map[string]any{"t": "link-msg", "m": "to-b"})
				if m := b.next("link-msg"); m["m"] != "to-b" {
					t.Fatalf("msg %v", m)
				}
			}
			if err = f.ws.WriteJSON(flood); err != nil {
				break
			}
			_ = f.ws.SetReadDeadline(time.Now().Add(5 * time.Second))
			var m map[string]any
			if err = f.ws.ReadJSON(&m); err != nil {
				break
			}
			replies++
			last, _ = m["why"].(string)
		}
		var ne net.Error
		if err == nil || errors.As(err, &ne) && ne.Timeout() {
			t.Fatalf("%v: the socket stayed open (%d replies, %v)", flood, replies, err)
		}
		if replies != linkMaxRefusals+1 || last != "rate" {
			t.Fatalf("%v: %d replies, the last %q", flood, replies, last)
		}
		_ = a.ws.Close()
		_ = b.ws.Close()
		_ = f.ws.Close()
	}
	for i := 0; ; i++ {
		s.link.mu.Lock()
		n := len(s.link.byIP)
		s.link.mu.Unlock()
		if n == 0 {
			break
		}
		if i > 300 {
			t.Fatalf("%d addresses still counted", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// server-d1-7: on a Windows server, upload names that are device names (NUL, aux.txt, COM1…) get a "_" in front,
// so the upload is a file and not the device.
func TestDebug1ReservedFileNames(t *testing.T) {
	old := reservedNames
	t.Cleanup(func() { reservedNames = old })
	prefixed := []string{"NUL", "nul", "Aux.txt", "COM1", "com9.tar.gz", "LPT1.", "NUL .txt", "CON", "prn.doc", "lpt0"}
	same := []string{"console.txt", "com10.txt", "nulls", "a.nul", "_NUL", "file", "my aux.txt"}
	long := "aux." + strings.Repeat("y", 196)
	reservedNames = true
	for _, n := range append(prefixed, long) {
		got := cleanFileName(n)
		base, _, _ := strings.Cut(got, ".")
		if !strings.HasPrefix(got, "_") || reservedNameRe.MatchString(strings.TrimRight(base, " ")) || len(got) > 120 {
			t.Fatalf("%q -> %q", n, got)
		}
		if again := cleanFileName(got); again != got {
			t.Fatalf("%q -> %q -> %q: not the same when cleaned twice", n, got, again)
		}
	}
	for _, n := range same {
		if got := cleanFileName(n); got != n {
			t.Fatalf("%q -> %q", n, got)
		}
	}
	reservedNames = false
	for _, n := range prefixed {
		if got := cleanFileName(n); strings.HasPrefix(got, "_") {
			t.Fatalf("not on Windows: %q -> %q", n, got)
		}
	}
	// Through the server: the upload is kept under _NUL and comes back whole
	reservedNames = true
	_, hs := newTestServer(t, func(c *config) { c.files, c.fileMB, c.fileDays = true, 10, 1 })
	a, _ := dialV(t, hs, newKey(t), "A", "")
	body := strings.Repeat("spectre", 100)
	res, err := http.Post(hs.URL+"/files?token="+a.tok+"&name=NUL", "application/octet-stream", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	var up struct {
		URL  string `json:"url"`
		Size int    `json:"size"`
	}
	err = json.NewDecoder(res.Body).Decode(&up)
	res.Body.Close()
	if err != nil || res.StatusCode != 200 || !strings.HasSuffix(up.URL, "/_NUL") || up.Size != len(body) {
		t.Fatalf("upload: %d %+v %v", res.StatusCode, up, err)
	}
	res, err = http.Get(hs.URL + up.URL)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || string(got) != body {
		t.Fatalf("download: %d, %d bytes", res.StatusCode, len(got))
	}
}

// freshCrashLimits gives the test its own crash-report limiters (they're the server's, shared by all tests).
func freshCrashLimits(t *testing.T, perIP, all int) {
	t.Helper()
	u, i, a := crashLimit, crashIPLimit, crashAllLimit
	t.Cleanup(func() { crashLimit, crashIPLimit, crashAllLimit = u, i, a })
	crashLimit = &perUID{max: 5, per: time.Hour}
	crashIPLimit = &perUID{max: perIP, per: time.Hour}
	crashAllLimit = &perUID{max: all, per: time.Hour}
}

// server-d1-8: crash reports are limited per address and for the whole server too (identities are free), and the
// limiter never forgets everyone at once when it holds many keys.
func TestDebug1CrashLimits(t *testing.T) {
	put := func(s *server, url string) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPut, url+"/crash?token="+s.makeToken(newUID(t))+"&name=x&file=f.txt", strings.NewReader("stack"))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	// (a) per address: a fresh identity each time doesn't help
	freshCrashLimits(t, 3, 100)
	s, hs := newTestServer(t, nil)
	for i := 0; i < 3; i++ {
		if c := put(s, hs.URL); c != 200 {
			t.Fatalf("report %d: %d", i, c)
		}
	}
	if c := put(s, hs.URL); c != http.StatusTooManyRequests {
		t.Fatalf("4th from one address: %d", c)
	}
	// (b) the whole server
	freshCrashLimits(t, 100, 2)
	for i := 0; i < 2; i++ {
		if c := put(s, hs.URL); c != 200 {
			t.Fatalf("report %d: %d", i, c)
		}
	}
	if c := put(s, hs.URL); c != http.StatusTooManyRequests {
		t.Fatalf("3rd on the server: %d", c)
	}
	// (c) a limiter full of live keys: one at its max stays refused, a new one is refused; once they expire,
	// they're forgotten and new keys come in
	p := &perUID{max: 1, per: time.Hour}
	if !p.allow("k0") {
		t.Fatal("first")
	}
	now := time.Now()
	for i := 1; i <= perUIDKeys; i++ {
		p.seen[fmt.Sprintf("k%d", i)] = []time.Time{now}
	}
	if p.allow("k0") {
		t.Fatal("a key at its max allowed again: the limiter forgot everyone")
	}
	if p.allow("new") {
		t.Fatal("a new key allowed in a full limiter")
	}
	for k := range p.seen {
		p.seen[k] = []time.Time{now.Add(-2 * time.Hour)}
	}
	if !p.allow("new") || len(p.seen) != 1 {
		t.Fatalf("expired keys kept: %d", len(p.seen))
	}
}

// server-d1-2: the web client's DM attachment preview counts the bytes that come (a message saying "1 byte" can't
// make the tab download and decrypt a 500 MB upload by itself), and another conversation revokes the object URLs:
// web/e2e/dmfiles-test.mjs drives web/dmfiles.js in node (skipped without node).
func TestDebug1DmPreviewCap(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("needs node")
	}
	out, err := exec.Command(node, "web/e2e/dmfiles-test.mjs").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("dmfiles: %v\n%s", err, out)
	}
}

// Invites made in the same ms (Windows' clock) are still listed newest first: the pc-rust test
// real_invites_create_list_use_revoke failed 4 in 40 under load when the order of equal `created` was left to SQLite.
func TestDebug1InvitesSameMsNewestFirst(t *testing.T) {
	st, err := openStore(filepath.Join(t.TempDir(), "spectre.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	if err := st.migrateInvites(); err != nil {
		t.Fatal(err)
	}
	var codes []string
	for range 5 {
		in := &invite{Comm: 1, By: "O", Created: 1_700_000_000_000}
		if err := st.addInvite(in); err != nil {
			t.Fatal(err)
		}
		codes = append(codes, in.Code)
	}
	l, err := st.invitesOf(1)
	if err != nil || len(l) != len(codes) {
		t.Fatal(err, l)
	}
	for i, in := range l {
		if want := codes[len(codes)-1-i]; in.Code != want {
			t.Fatalf("item %d = %s, want %s (made %v)", i, in.Code, want, codes)
		}
	}
}
