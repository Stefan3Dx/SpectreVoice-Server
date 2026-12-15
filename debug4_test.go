package main

import (
	"bytes"
	"crypto/x509"
	"database/sql"
	"fmt"
	"image"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
)

// Debug 4 (server-d2-*): regression tests for the server items of that round.

// d4Msg stores one message through the store, as the hub does.
func d4Msg(t *testing.T, st *store, conv, from, text string) int64 {
	t.Helper()
	m := &chatMsg{To: conv, From: from, Name: from[:3], Text: text, At: time.Now().UnixMilli()}
	if err := st.addMessage(m); err != nil {
		t.Fatal(err)
	}
	return m.ID
}

// server-d2-1: dms lists a person's private conversations from dm_convs (both halves of the conversation name), a
// '_' in a uid matches only itself (it was a LIKE wildcard), and wipeUser removes exactly their conversations.
func TestDebug4DMsFromIndex(t *testing.T) {
	st, err := openStore(filepath.Join(t.TempDir(), "spectre.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	// uid with '_' and its neighbour: under LIKE, 'd:A..._...:%' matched the neighbour's conversations too (and
	// case-insensitively: the lower-case one as well)
	under := "MMMMMMMMMM_MMMMMMMMM"
	neigh := "MMMMMMMMMMXMMMMMMMMM"
	lower := "mmmmmmmmmm_mmmmmmmmm"
	lo, hi := "AAAAAAAAAAAAAAAAAAAA", "zzzzzzzzzzzzzzzzzzzz"
	d4Msg(t, st, dmConv(under, lo), lo, "under is the higher half")
	last := d4Msg(t, st, dmConv(under, hi), under, "under is the lower half")
	d4Msg(t, st, dmConv(neigh, hi), neigh, "neighbour's own")
	d4Msg(t, st, dmConv(neigh, lo), lo, "neighbour's other")
	d4Msg(t, st, dmConv(lower, hi), hi, "lower-case one")
	d4Msg(t, st, chanConv(1), under, "a channel message")

	list, err := st.dms(under, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].With != hi || list[0].Last.ID != last || list[1].With != lo {
		t.Fatalf("dms(under): %+v", list)
	}
	if l, _ := st.dms(neigh, 100); len(l) != 2 {
		t.Fatalf("dms(neigh): %+v", l)
	}
	if l, _ := st.dms(under, 1); len(l) != 1 || l[0].With != hi {
		t.Fatalf("limit: %+v", l)
	}
	// A deleted last message is blanked, as before
	_ = st.deleteMessage(last)
	if l, _ := st.dms(under, 100); !l[0].Last.Del || l[0].Last.Text != "" {
		t.Fatalf("deleted: %+v", l[0])
	}

	n, err := st.wipeUser(under)
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 { // two private messages and the channel one
		t.Fatalf("wiped %d", n)
	}
	if l, _ := st.dms(under, 100); len(l) != 0 {
		t.Fatalf("after wipe: %+v", l)
	}
	if l, _ := st.dms(neigh, 100); len(l) != 2 {
		t.Fatalf("neighbour lost conversations: %+v", l)
	}
	if l, _ := st.dms(lower, 100); len(l) != 1 {
		t.Fatalf("lower-case uid lost its conversation: %+v", l)
	}
	if l, _ := st.dms(lo, 100); len(l) != 1 || l[0].With != neigh {
		t.Fatalf("other side still lists the wiped one: %+v", l)
	}
	var rows int
	_ = st.db.QueryRow(`SELECT COUNT(*) FROM dm_convs WHERE uid=?1 OR other=?1`, under).Scan(&rows)
	if rows != 0 {
		t.Fatalf("%d dm_convs rows left", rows)
	}
}

// server-d2-1: a database from before dm_convs (private messages, no rows there) is listed at start.
func TestDebug4DMConvsBackfill(t *testing.T) {
	path := filepath.Join(t.TempDir(), "spectre.db")
	st, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	a, b, c := "AAAAAAAAAAAAAAAAAAAA", "BBBBBBBBBBBBBBBBBBBB", "CCCCCCCCCCCCCCCCCCCC"
	for _, m := range []struct{ conv, from string }{{dmConv(a, b), a}, {dmConv(c, a), c}, {dmConv(b, c), b}, {chanConv(1), a}} {
		if _, err := st.db.Exec(`INSERT INTO messages(conv,from_uid,from_name,text,at) VALUES(?,?,?,?,?)`, m.conv, m.from, "x", "hi", 1); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.db.Exec(`DELETE FROM dm_convs`); err != nil {
		t.Fatal(err)
	}
	st.close()
	for i := 0; i < 2; i++ { // twice: the backfill runs every start and changes nothing the second time
		st, err = openStore(path)
		if err != nil {
			t.Fatal(err)
		}
		var n int
		_ = st.db.QueryRow(`SELECT COUNT(*) FROM dm_convs`).Scan(&n)
		if n != 6 {
			t.Fatalf("start %d: %d dm_convs rows, want 6", i, n)
		}
		if l, _ := st.dms(a, 100); len(l) != 2 {
			t.Fatalf("dms(a): %+v", l)
		}
		st.close()
	}
}

// server-d2-1: the dms query reads no messages table scan (EXPLAIN QUERY PLAN), and a timing with 200k messages
// (go test -run DMsTiming -v; skipped with -short) against the old LIKE query.
func TestDebug4DMsTiming(t *testing.T) {
	st, err := openStore(filepath.Join(t.TempDir(), "spectre.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	rows, err := st.db.Query(`EXPLAIN QUERY PLAN `+dmsQuery, "u", 100)
	if err != nil {
		t.Fatal(err)
	}
	var plan []string
	for rows.Next() {
		var id, parent, nu int
		var detail string
		if rows.Scan(&id, &parent, &nu, &detail) == nil {
			plan = append(plan, detail)
		}
	}
	rows.Close()
	for _, p := range plan {
		if strings.HasPrefix(p, "SCAN m") || strings.Contains(p, "SCAN messages") {
			t.Fatalf("dms scans messages: %q", plan)
		}
	}
	if testing.Short() {
		return
	}
	const total = 200000
	me := "MMMMMMMMMMMMMMMMMMMM"
	tx, err := st.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < total; i++ {
		conv := fmt.Sprint("c:", i%20)
		if i%10 == 0 {
			conv = dmConv(fmt.Sprintf("U%019d", i%500), fmt.Sprintf("V%019d", i%300))
		}
		if i%1000 == 0 {
			conv = dmConv(me, fmt.Sprintf("P%019d", (i/1000)%40))
		}
		if _, err := tx.Exec(`INSERT INTO messages(conv,from_uid,from_name,text,at) VALUES(?,?,?,?,?)`, conv, "u", "U", "lorem ipsum", i); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := st.backfillDMConvs(); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	l, err := st.dms(me, 100)
	now := time.Since(t0)
	if err != nil || len(l) != 40 {
		t.Fatalf("%d %v", len(l), err)
	}
	t0 = time.Now()
	r, err := st.db.Query(`SELECT m.id FROM messages m JOIN (SELECT conv, MAX(id) AS id FROM messages WHERE conv LIKE ? OR conv LIKE ? GROUP BY conv) l ON l.id=m.id ORDER BY m.id DESC LIMIT 100`, "d:"+me+":%", "d:%:"+me)
	if err != nil {
		t.Fatal(err)
	}
	for r.Next() {
	}
	r.Close()
	t.Logf("dms with %d messages: %v (the old LIKE query: %v)", total, now, time.Since(t0))
}

// server-d2-1: "dms" has its own budget per session: the 6th at once is refused "slow".
func TestDebug4DMsBudget(t *testing.T) {
	_, hs := newTestServer(t, nil)
	a, _ := dialV(t, hs, newKey(t), "Ana", "")
	for i := 0; i < 5; i++ {
		a.send(map[string]any{"t": "dms"})
	}
	a.send(map[string]any{"t": "dms"})
	if e := refusal(a, "dms"); e["why"] != "slow" {
		t.Fatal(e)
	}
	for i := 0; i < 5; i++ {
		a.wait(isT("dms"))
	}
}

// d4Drain gives everything c got up to the pong of a ping sent now: a session's messages are handled in order, so
// whatever its earlier messages caused is in there.
func d4Drain(t *testing.T, c *tclient) []map[string]any {
	t.Helper()
	n := fmt.Sprint("d4-", time.Now().UnixNano())
	c.send(map[string]any{"t": "ping", "n": n})
	var out []map[string]any
	isPong := func(m map[string]any) bool { return m["t"] == "pong" && m["n"] == n }
	out = append(out, c.seen...)
	c.seen = nil
	for i, m := range out {
		if isPong(m) {
			return out[:i]
		}
	}
	deadline := time.After(8 * time.Second)
	for {
		select {
		case m, ok := <-c.in:
			if !ok {
				t.Fatal("connection closed")
			}
			if isPong(m) {
				return out
			}
			out = append(out, m)
		case <-deadline:
			t.Fatal("no pong")
		}
	}
}

func d4Count(l []map[string]any, match func(map[string]any) bool) (n int) {
	for _, m := range l {
		if match(m) {
			n++
		}
	}
	return
}

func d4Rows(t *testing.T, s *server, conv string) (n int) {
	_ = s.store.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE conv=?`, conv).Scan(&n)
	return
}

// server-d2-2: chat lines kept have a budget per person over all their sessions: 40 at once from 3 sessions keep at
// most chatBurst, the rest refused "slow"; a moment later one more passes. Staff aren't limited.
func TestDebug4ChatRate(t *testing.T) {
	ownerKey := newKey(t)
	spki, _ := x509.MarshalPKIXPublicKey(&ownerKey.PublicKey)
	s, hs := newTestServer(t, func(c *config) { c.owners = uidOf(spki) })
	k := newKey(t)
	var ss []*tclient
	for i := 0; i < 3; i++ {
		c, _ := dialV(t, hs, k, "Ana", "")
		ss = append(ss, c)
	}
	lc := "c:" + itoa(int(chanID(t, ss[0].wel, "Lobby")))
	for i := 0; i < 40; i++ {
		ss[i%3].send(map[string]any{"t": "say", "to": lc, "text": "flood " + itoa(i)})
	}
	slow := 0
	for _, c := range ss {
		slow += d4Count(d4Drain(t, c), func(m map[string]any) bool { return m["t"] == "error" && m["op"] == "say" && m["why"] == "slow" })
	}
	kept := d4Rows(t, s, lc)
	if kept > int(chatBurst) || kept+slow != 40 {
		t.Fatalf("kept %d, refused %d (burst %v)", kept, slow, chatBurst)
	}
	time.Sleep(time.Duration(float64(time.Second)/chatRate) + 100*time.Millisecond) // the budget refills
	ss[0].send(map[string]any{"t": "say", "to": lc, "text": "after a moment"})
	d4Drain(t, ss[0])
	if n := d4Rows(t, s, lc); n != kept+1 {
		t.Fatalf("after a moment: %d rows, want %d", n, kept+1)
	}
	// The owner (staff): not limited
	o, _ := dialV(t, hs, ownerKey, "Owner", "")
	for i := 0; i < 40; i++ {
		o.send(map[string]any{"t": "say", "to": lc, "text": "staff " + itoa(i)})
	}
	if n := d4Count(d4Drain(t, o), func(m map[string]any) bool { return m["t"] == "error" }); n != 0 {
		t.Fatalf("staff refused %d times", n)
	}
	if n := d4Rows(t, s, lc); n != kept+41 {
		t.Fatalf("staff lines: %d rows", n)
	}
}

// Debug 4 follow-up: a line refused "slow" names the app's own id ("n", as the echo does), so an app knows which
// line to send again or put back in the box; one without an "n" is refused without it.
func TestDebug4ChatSlowNamesTheLine(t *testing.T) {
	_, hs := newTestServer(t, nil)
	c, _ := dialV(t, hs, newKey(t), "Ana", "")
	lc := "c:" + itoa(int(chanID(t, c.wel, "Lobby")))
	for i := 0; i < int(chatBurst)+2; i++ {
		c.send(map[string]any{"t": "say", "to": lc, "text": "line " + itoa(i), "n": "n" + itoa(i)})
	}
	c.send(map[string]any{"t": "say", "to": lc, "text": "no id"})
	var got []any
	sawNoID := false
	for _, m := range d4Drain(t, c) {
		if m["t"] != "error" || m["why"] != "slow" {
			continue
		}
		if n, ok := m["n"]; ok {
			got = append(got, n)
		} else {
			sawNoID = true
		}
	}
	want := []any{"n" + itoa(int(chatBurst)), "n" + itoa(int(chatBurst)+1)}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] || !sawNoID {
		t.Fatalf("refused n %v (want %v), one without n: %v", got, want, sawNoID)
	}
}

// server-d2-2: mention pushes: one a recipient per sender within mentionCooldown however many lines name them, and
// none to someone who blocked the sender.
func TestDebug4MentionPushes(t *testing.T) {
	s, hs := newTestServer(t, func(c *config) { c.pushContent = true })
	p := &pusher{queue: make(chan pushJob, 64)}
	s.push = p
	ana, _ := dialV(t, hs, newKey(t), "Ana", "")
	bob, _ := dialV(t, hs, newKey(t), "Bob", "")
	dan, _ := dialV(t, hs, newKey(t), "Dan", "")
	vic, _ := dialV(t, hs, newKey(t), "Victim", "")
	lc := "c:" + itoa(int(chanID(t, ana.wel, "Lobby")))
	gone(t, vic, ana)
	next := func(wait time.Duration) *pushJob {
		select {
		case j := <-p.queue:
			return &j
		case <-time.After(wait):
			return nil
		}
	}
	for i := 0; i < 10; i++ {
		ana.send(map[string]any{"t": "say", "to": lc, "text": "@Victim look " + itoa(i)})
	}
	d4Drain(t, ana)
	if j := next(5 * time.Second); j == nil || j.uid != vic.uid || j.data["from"] != ana.uid {
		t.Fatalf("first mention push: %+v", j)
	}
	if j := next(300 * time.Millisecond); j != nil {
		t.Fatalf("a second push within the cooldown: %+v", j)
	}
	// The victim blocked Bob: his mentions don't reach the phone; Dan's do
	if _, err := s.store.db.Exec(`INSERT INTO blocks(uid,other,at) VALUES(?,?,?)`, vic.uid, bob.uid, 1); err != nil {
		t.Fatal(err)
	}
	bob.send(map[string]any{"t": "say", "to": lc, "text": "@Victim from a blocked one"})
	d4Drain(t, bob)
	dan.send(map[string]any{"t": "say", "to": lc, "text": "@Victim from Dan"})
	d4Drain(t, dan)
	if j := next(5 * time.Second); j == nil || j.data["from"] != dan.uid {
		t.Fatalf("Dan's mention: %+v", j)
	}
	if j := next(300 * time.Millisecond); j != nil {
		t.Fatalf("a push past a block: %+v", j)
	}
}

// server-d2-2: name and state rebroadcast to everyone within a small budget: 20 name changes at once reach the
// others at most smallOpBurst times (the rest refused "slow"); 20 state changes at once are coalesced, and the last
// state still reaches them.
func TestDebug4SmallOps(t *testing.T) {
	_, hs := newTestServer(t, nil)
	ana, _ := dialV(t, hs, newKey(t), "Ana", "")
	bob, _ := dialV(t, hs, newKey(t), "Bob", "")
	d4Drain(t, bob)
	isAna := func(m map[string]any) bool {
		return m["t"] == "member" && int(m["m"].(map[string]any)["sid"].(float64)) == ana.sid
	}
	for i := 0; i < 20; i++ {
		ana.send(map[string]any{"t": "name", "name": "Ana " + itoa(i)})
	}
	slow := d4Count(d4Drain(t, ana), func(m map[string]any) bool { return m["t"] == "error" && m["op"] == "name" && m["why"] == "slow" })
	got := d4Count(d4Drain(t, bob), isAna)
	if got > int(smallOpBurst) || got+slow != 20 {
		t.Fatalf("%d name broadcasts, %d refused", got, slow)
	}
	// The same name again: nothing sent
	time.Sleep(time.Second) // the budget refills
	d4Drain(t, ana)
	ana.send(map[string]any{"t": "name", "name": "Ana " + itoa(got-1)})
	ana.send(map[string]any{"t": "name", "name": "Ana " + itoa(got-1)})
	d4Drain(t, ana)
	if n := d4Count(d4Drain(t, bob), isAna); n > 1 {
		t.Fatalf("an unchanged name sent %d times", n)
	}

	time.Sleep(3 * time.Second) // the budget refills
	for i := 0; i < 20; i++ {
		ana.send(map[string]any{"t": "state", "mic": i%2 == 0})
	}
	d4Drain(t, ana)
	got = d4Count(d4Drain(t, bob), isAna)
	if got > int(smallOpBurst) {
		t.Fatalf("%d state broadcasts at once", got)
	}
	// The held update comes a moment later with the last state (i=19: mic false; a lost one would leave mic true)
	m := bob.wait(isAna)["m"].(map[string]any)
	if m["mic"] == true {
		t.Fatalf("the last state is lost: %v", m)
	}
}

// server-d2-3: per-address limits count an IPv6 client by its /64 (IPv4 as it is), directly and through a trusted
// proxy; so 20 failed sign-ins from 20 addresses of one /64 close the gate for a 21st address of it.
func TestDebug4LimiterKeyIPv6(t *testing.T) {
	defer func(old []*net.IPNet) { trustedProxies = old }(trustedProxies)
	trustedProxies = nil
	req := func(remote, xff string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = remote
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		return r
	}
	for _, c := range []struct{ remote, xff, want string }{
		{"[2001:db8:1:2:aaaa::1]:5000", "", "2001:db8:1:2::"},
		{"[2001:db8:1:2:bbbb::9]:5000", "", "2001:db8:1:2::"},
		{"[2001:db8:1:3::1]:5000", "", "2001:db8:1:3::"},
		{"1.2.3.4:5000", "", "1.2.3.4"},
		{"[::ffff:1.2.3.4]:5000", "", "1.2.3.4"},
		{"[::1]:5000", "", "::1"},
		{"[fe80::1%eth0]:5000", "", "fe80::"},
		// Through the proxy (loopback): its last hop, the same keys
		{"127.0.0.1:5000", "2001:db8:1:2:aaaa::1", "2001:db8:1:2::"},
		{"127.0.0.1:5000", "6.6.6.6, 2001:db8:1:2:cccc::7", "2001:db8:1:2::"},
		{"127.0.0.1:5000", "::ffff:1.2.3.4", "1.2.3.4"},
		{"127.0.0.1:5000", "1.2.3.4", "1.2.3.4"},
	} {
		if got := requestIP(req(c.remote, c.xff)); got != c.want {
			t.Errorf("%s %q: %s, want %s", c.remote, c.xff, got, c.want)
		}
	}
	g := &ipGate{}
	for i := 0; i < gateFails; i++ {
		g.failed(requestIP(req(fmt.Sprintf("[2001:db8:1:2:%x::1]:5000", i+1), "")))
	}
	if g.begin(requestIP(req("[2001:db8:1:2:ffff::1]:5000", ""))) {
		t.Fatal("a new address of the same /64 got a fresh budget")
	}
	if !g.begin(requestIP(req("[2001:db8:1:3::1]:5000", ""))) {
		t.Fatal("another /64 was refused")
	}
}

// server-d2-4: no channel (0) is nowhere, not a shared room.
func TestDebug4HearsNowhere(t *testing.T) {
	if (hearing{sid: 1, ch: 0}).hears(2, 0) {
		t.Fatal("two people in no channel hear each other")
	}
	if !(hearing{sid: 1, ch: 5}).hears(2, 5) {
		t.Fatal("the same channel: not heard")
	}
	if (hearing{sid: 1, ch: 5}).hears(2, 6) {
		t.Fatal("another channel: heard")
	}
	if !(hearing{sid: 1, ch: 0, whisper: true, toSid: map[int]bool{2: true}}).hears(2, 0) {
		t.Fatal("a whisper to a sid in no channel: not heard")
	}
}

// d4Senders: whose voices (sids) the server sends sid's voice connection now, and whether it is set up.
func d4Senders(s *server, sid int) (map[int]bool, bool) {
	s.voice.mu.Lock()
	p := s.voice.peers[sid]
	s.voice.mu.Unlock()
	if p == nil {
		return nil, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[int]bool{}
	for k := range p.senders {
		out[k] = true
	}
	return out, p.ready
}

// d4Speak sends loud Opus frames on vc's track until stop.
func d4Speak(vc *voiceClient, stop chan struct{}) {
	seq := uint16(0)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
		}
		seq++
		p := &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: seq, Timestamp: uint32(seq) * 960}, Payload: []byte{0xf8, 0xff, 0xfe}}
		for _, e := range vc.pc.GetSenders()[0].GetParameters().HeaderExtensions {
			if e.URI == sdp.AudioLevelURI {
				_ = p.SetExtension(uint8(e.ID), []byte{0x80 | 20})
			}
		}
		_ = vc.track.WriteRTP(p)
	}
}

// server-d2-4: two people in no channel (a server with no voice channel to land in) get no voice of each other and
// aren't shown talking; in one channel they do; one moved to no channel again: the voice goes both ways.
func TestDebug4NowhereIsNotARoom(t *testing.T) {
	s, hs := newTestServer(t, nil)
	s.hub.mu.Lock()
	var lobby int64
	for id, c := range s.hub.chans {
		if c.Name == "Lobby" {
			lobby = id
		}
		c.Kind = "text" // nobody lands anywhere
	}
	s.hub.mu.Unlock()
	a, _ := dialV(t, hs, newKey(t), "A", "")
	b, _ := dialV(t, hs, newKey(t), "B", "")
	if chOf(s, a.sid) != 0 || chOf(s, b.sid) != 0 {
		t.Fatal("not nowhere", chOf(s, a.sid), chOf(s, b.sid))
	}
	va, vb := newVoiceClient(t, a), newVoiceClient(t, b)
	stop := make(chan struct{})
	defer close(stop)
	go va.pump(stop)
	go vb.pump(stop)
	go d4Speak(va, stop)
	go d4Speak(vb, stop)
	deadline := time.Now().Add(15 * time.Second)
	for {
		_, ra := d4Senders(s, a.sid)
		_, rb := d4Senders(s, b.sid)
		if ra && rb {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("voice connections not set up")
		}
		time.Sleep(50 * time.Millisecond)
	}
	s.voice.sync(0)
	time.Sleep(time.Second) // ten talk ticks with both speaking
	sa, _ := d4Senders(s, a.sid)
	sb, _ := d4Senders(s, b.sid)
	if sa[b.sid] || sb[a.sid] {
		t.Fatalf("in no channel they hear each other: a gets %v, b gets %v", sa, sb)
	}
	va.mu.Lock()
	talkB := va.talk[b.sid]
	va.mu.Unlock()
	if talkB {
		t.Fatal("shown talking in no channel")
	}
	// Both in the Lobby (a voice channel again): each gets the other, and talking shows
	s.hub.mu.Lock()
	s.hub.chans[lobby].Kind = ""
	s.hub.mu.Unlock()
	a.send(map[string]any{"t": "join", "ch": lobby})
	b.send(map[string]any{"t": "join", "ch": lobby})
	for {
		sa, _ = d4Senders(s, a.sid)
		sb, _ = d4Senders(s, b.sid)
		va.mu.Lock()
		talkB = va.talk[b.sid]
		va.mu.Unlock()
		if sa[b.sid] && sb[a.sid] && talkB {
			break
		}
		if time.Now().After(deadline.Add(10 * time.Second)) {
			t.Fatalf("in one channel: a gets %v, b gets %v, talk %v", sa, sb, talkB)
		}
		time.Sleep(50 * time.Millisecond)
	}
	// B to no channel: the voice goes both ways
	s.hub.mu.Lock()
	s.hub.sessions[b.sid].ch = 0
	s.hub.mu.Unlock()
	s.voice.sync(lobby, 0)
	sa, _ = d4Senders(s, a.sid)
	sb, _ = d4Senders(s, b.sid)
	if sa[b.sid] || sb[a.sid] {
		t.Fatalf("after leaving for no channel: a gets %v, b gets %v", sa, sb)
	}
}

// d4Whisper: what the hub keeps of sid's whisper now.
func d4Whisper(s *server, sid int) (bool, []int, []int64) {
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	o := s.hub.sessions[sid]
	return o.whispering, slices.Clone(o.whisperTo), slices.Clone(o.whisperCh)
}

// server-d2-5: someone banned from a channel can't whisper into it, nor to the people sitting in it; a ban given while
// such a whisper is on takes it out (the others told); someone not banned still whispers there.
func TestDebug4WhisperChannelBan(t *testing.T) {
	ownerKey := newKey(t)
	spki, _ := x509.MarshalPKIXPublicKey(&ownerKey.PublicKey)
	s, hs := newTestServer(t, func(c *config) { c.owners = uidOf(spki) })
	ana, _ := dialV(t, hs, ownerKey, "Ana", "")
	eve, _ := dialV(t, hs, newKey(t), "Eve", "")
	cara, _ := dialV(t, hs, newKey(t), "Cara", "")
	dan, _ := dialV(t, hs, newKey(t), "Dan", "")
	lobby, afk := chanID(t, ana.wel, "Lobby"), chanID(t, ana.wel, "AFK")
	cara.send(map[string]any{"t": "join", "ch": afk})
	memberIn(ana, cara.uid, afk)
	ana.send(map[string]any{"t": "ch-ban", "uid": eve.uid, "ch": afk})
	ana.wait(isDone("ch-ban"))

	// (a) into the channel
	eve.send(map[string]any{"t": "whisper", "on": true, "chs": []any{afk}})
	d4Drain(t, eve)
	// (left on with nothing to whisper to: heard by nobody, as with every target dropped before)
	if _, to, chs := d4Whisper(s, eve.sid); len(to) != 0 || len(chs) != 0 {
		t.Fatalf("banned, whispering into the channel: %v %v", to, chs)
	}
	// (b) to someone sitting in it
	eve.send(map[string]any{"t": "whisper", "on": true, "sids": []any{cara.sid}})
	d4Drain(t, eve)
	if _, to, chs := d4Whisper(s, eve.sid); len(to) != 0 || len(chs) != 0 {
		t.Fatalf("banned, whispering to someone in the channel: %v %v", to, chs)
	}
	// Elsewhere still: the Lobby
	eve.send(map[string]any{"t": "whisper", "on": true, "chs": []any{afk, lobby}})
	d4Drain(t, eve)
	if on, _, chs := d4Whisper(s, eve.sid); !on || !slices.Equal(chs, []int64{lobby}) {
		t.Fatalf("the Lobby: %v %v", on, chs)
	}

	// (d) not banned: whispers into AFK and to Cara
	dan.send(map[string]any{"t": "whisper", "on": true, "chs": []any{afk}, "sids": []any{cara.sid}})
	d4Drain(t, dan)
	if on, to, chs := d4Whisper(s, dan.sid); !on || !slices.Equal(to, []int{cara.sid}) || !slices.Equal(chs, []int64{afk}) {
		t.Fatalf("not banned: %v %v %v", on, to, chs)
	}
	// (c) then banned from AFK: the whisper there ends, and everyone is told
	d4Drain(t, ana)
	ana.send(map[string]any{"t": "ch-ban", "uid": dan.uid, "ch": afk})
	ana.wait(isDone("ch-ban"))
	if _, to, chs := d4Whisper(s, dan.sid); len(to) != 0 || len(chs) != 0 {
		t.Fatalf("after the ban: %v %v", to, chs)
	}
	if l := d4Drain(t, ana); d4Count(l, func(m map[string]any) bool {
		return m["t"] == "member" && int(m["m"].(map[string]any)["sid"].(float64)) == dan.sid
	}) == 0 {
		t.Fatal("nobody told of the whisper's change")
	}
	// The voice: nobody in AFK hears Dan now
	s.hub.mu.Lock()
	o := s.hub.sessions[dan.sid]
	sp := hearing{sid: o.sid, ch: o.ch, whisper: o.whispering, toSid: map[int]bool{}, toCh: map[int64]bool{}}
	for _, c := range o.whisperCh {
		sp.toCh[c] = true
	}
	for _, x := range o.whisperTo {
		sp.toSid[x] = true
	}
	s.hub.mu.Unlock()
	if sp.hears(cara.sid, afk) {
		t.Fatal("Cara in AFK still hears Dan")
	}
}

// server-d2-6: what one bus member can make the server ask Google: one ask at a time and playRate a minute per
// person, a token Google refused remembered (for anyone), playConcurrent asks at once in all.
func TestDebug4PlayBudget(t *testing.T) {
	google, calls := fakeGoogle(t, map[string]string{})
	bt := newBusTest(t, nil, nil)
	bt.s.bus.mu.Lock()
	bt.s.bus.playV = testPlayVerifier(t, google, bt.s.bus.dir)
	bt.s.bus.mu.Unlock()

	// (a) 50 made-up tokens from one person: at most playRate asks
	me := newUID(t)
	c := bt.dial("play", me)
	for i := 0; i < 50; i++ {
		c.write(map[string]any{"t": "play", "product": "donate_5", "token": fmt.Sprintf("tok-random-%06d", i)})
	}
	whys := map[string]int{}
	for i := 0; i < 50; i++ {
		m := c.expect("play")
		whys[m["why"].(string)]++
	}
	if n := calls.Load(); n > int32(playRate) || n == 0 {
		t.Fatalf("%d asks to Google from one person (answers %v)", n, whys)
	}

	// (b) a token Google refused, handed in by two others: asked once
	calls.Store(0)
	for _, u := range []string{newUID(t), newUID(t)} {
		d := bt.dial("play", u)
		d.write(map[string]any{"t": "play", "product": "donate_5", "token": "tok-refused-0001"})
		if m := d.expect("play"); m["why"] != "google" {
			t.Fatal(m)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("the refused token asked %d times", n)
	}
}

// server-d2-6: Google slow: 20 people at once start at most playConcurrent asks; the others are told "busy".
func TestDebug4PlayConcurrent(t *testing.T) {
	release := make(chan struct{})
	var now, most atomic.Int32
	google := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			_, _ = w.Write([]byte(`{"access_token":"AT","expires_in":3600}`))
			return
		}
		n := now.Add(1)
		for {
			m := most.Load()
			if n <= m || most.CompareAndSwap(m, n) {
				break
			}
		}
		<-release
		now.Add(-1)
		http.Error(w, "gone", http.StatusGone)
	}))
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	t.Cleanup(google.Close)
	t.Cleanup(free) // before google.Close (cleanups run last first)
	bt := newBusTest(t, nil, nil)
	bt.s.bus.mu.Lock()
	bt.s.bus.playV = testPlayVerifier(t, google, bt.s.bus.dir)
	bt.s.bus.mu.Unlock()
	_, _ = bt.s.bus.playV.accessToken() // the token first, so the asks below go straight to the purchase

	answers := make(chan map[string]any, 20)
	for i := 0; i < 20; i++ {
		d := bt.dial("play", newUID(t))
		d.write(map[string]any{"t": "play", "product": "donate_5", "token": fmt.Sprintf("tok-slow-%06d", i)})
		go func() {
			var m map[string]any
			_ = d.ws.SetReadDeadline(time.Now().Add(20 * time.Second))
			if d.ws.ReadJSON(&m) == nil {
				answers <- m
			} else {
				answers <- nil
			}
		}()
	}
	busy := 0
	for busy < 20-playConcurrent {
		select {
		case m := <-answers:
			if m == nil || m["why"] != "busy" {
				t.Fatalf("while Google is slow: %v", m)
			}
			busy++
		case <-time.After(10 * time.Second):
			t.Fatalf("only %d told busy; asks at once: %d", busy, most.Load())
		}
	}
	if n := most.Load(); n > int32(playConcurrent) {
		t.Fatalf("%d asks at once", n)
	}
	free()
	for i := 0; i < playConcurrent; i++ {
		if m := <-answers; m == nil || m["why"] != "google" {
			t.Fatalf("after Google answered: %v", m)
		}
	}
	if n := most.Load(); n != int32(playConcurrent) {
		t.Fatalf("%d asks at once, want %d", n, playConcurrent)
	}
}

// d4CFUpload posts body as name into folder of channel ch.
func d4CFUpload(t *testing.T, hs *httptest.Server, tok string, ch, folder int64, name, body string) int {
	req, _ := http.NewRequest(http.MethodPost, hs.URL+"/cf/upload?ch="+itoa(int(ch))+"&folder="+itoa(int(folder))+"&name="+name, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Error(err)
		return 0
	}
	_, _ = io.Copy(io.Discard, res.Body)
	res.Body.Close()
	return res.StatusCode
}

func d4Orphans(s *server) (n int) {
	_ = s.store.db.QueryRow(`SELECT COUNT(*) FROM chfiles c WHERE parent<>0 AND NOT EXISTS(SELECT 1 FROM chfiles p WHERE p.id=c.parent)`).Scan(&n)
	return
}

// server-d2-7: a folder deleted while an upload into it waits for upMu (past its first look at the folder): the
// upload is refused (404) and leaves no row behind with no folder, so the community's space adds up.
func TestDebug4ChannelFileDeleteRace(t *testing.T) {
	s, hs := newTestServer(t, func(c *config) { c.fileMB = 10 })
	ana, _ := dialV(t, hs, newKey(t), "Ana", "")
	lobby := chanID(t, ana.wel, "Lobby")
	ana.send(map[string]any{"t": "cf-mkdir", "ch": lobby, "folder": 0, "name": "Gone"})
	folder := int64(ana.wait(isT("cf"))["items"].([]any)[0].(map[string]any)["id"].(float64))
	cf := s.chfiles

	cf.upMu.Lock() // the upload stops right where it takes it
	done := make(chan int, 1)
	go func() { done <- d4CFUpload(t, hs, ana.tok, lobby, folder, "late.txt", "hello world") }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		cf.up.mu.Lock()
		in := cf.up.upUID[ana.uid]
		cf.up.mu.Unlock()
		if in == 1 {
			break
		}
		if time.Now().After(deadline) {
			cf.upMu.Unlock()
			t.Fatal("the upload never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// What cf-del does under upMu: nothing pending in the folder, so it goes
	for _, x := range cf.tree(folder) {
		if cf.isPending(x) {
			t.Fatal("pending")
		}
	}
	cf.removeTree(folder)
	cf.upMu.Unlock()
	if code := <-done; code != http.StatusNotFound {
		t.Fatalf("upload into a deleted folder: %d", code)
	}
	if n := d4Orphans(s); n != 0 {
		t.Fatalf("%d rows with no folder", n)
	}
	var sum sql.NullInt64
	_ = s.store.db.QueryRow(`SELECT SUM(size) FROM chfiles WHERE comm=?`, spaceID).Scan(&sum)
	if u := cf.used(spaceID); u != 0 || sum.Int64 != 0 {
		t.Fatalf("space used %d (rows %d) with nothing listed", u, sum.Int64)
	}

	// The real cf-del refuses while an upload is pending under the folder, and takes it when none is
	ana.send(map[string]any{"t": "cf-mkdir", "ch": lobby, "folder": 0, "name": "Busy"})
	busy := int64(ana.wait(isT("cf"))["items"].([]any)[0].(map[string]any)["id"].(float64))
	if !cf.removeIdle(busy + 1000) { // nothing there: fine
		t.Fatal("removeIdle of nothing")
	}
	cf.setPending(busy)
	ana.send(map[string]any{"t": "cf-del", "id": busy})
	if e := refusal(ana, "cf-del"); e["why"] != "busy" {
		t.Fatal(e)
	}
	cf.clearPending(busy)
	ana.send(map[string]any{"t": "cf-del", "id": busy})
	ana.wait(isT("cf"))
	if _, _, _, err := cf.item(busy); err == nil {
		t.Fatal("not deleted")
	}
}

// server-d2-7: at start, rows whose folder is gone (and what is below them) go, with their blobs.
func TestDebug4ChannelFileOrphansSwept(t *testing.T) {
	s, _ := newTestServer(t, nil)
	db := s.store.db
	ins := func(parent int64, dir int, size int64) int64 {
		r, err := db.Exec(`INSERT INTO chfiles(ch,comm,parent,name,dir,size,by,at) VALUES(1,1,?,'x',?,?,'u',1)`, parent, dir, size)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := r.LastInsertId()
		return id
	}
	keep := ins(0, 1, 0)
	kept := ins(keep, 0, 5)
	orphanDir := ins(999999, 1, 0)
	under := ins(orphanDir, 0, 7)
	orphan := ins(888888, 0, 11)
	for _, id := range []int64{kept, under, orphan} {
		if err := os.WriteFile(filepath.Join(s.chfiles.dir, itoa(int(id))), []byte(strings.Repeat("x", 5)), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(s.chfiles.dir, itoa(int(under))), []byte(strings.Repeat("x", 7)), 0o640)
	_ = os.WriteFile(filepath.Join(s.chfiles.dir, itoa(int(orphan))), []byte(strings.Repeat("x", 11)), 0o640)
	s.chfiles.sweepOrphans()
	if n := d4Orphans(s); n != 0 {
		t.Fatalf("%d orphans left", n)
	}
	for _, id := range []int64{orphanDir, under, orphan} {
		if _, _, _, err := s.chfiles.item(id); err == nil {
			t.Fatalf("row %d kept", id)
		}
		if _, err := os.Stat(filepath.Join(s.chfiles.dir, itoa(int(id)))); err == nil {
			t.Fatalf("blob %d kept", id)
		}
	}
	if _, _, _, err := s.chfiles.item(kept); err != nil {
		t.Fatal("a file in a real folder went")
	}
	if u := s.chfiles.used(1); u != 5 {
		t.Fatalf("used %d", u)
	}
}

// server-d2-7: cf-mkdir: the 6th at once is refused "slow"; past cfMkdirPerPerson folders of one's own in a channel,
// "full".
func TestDebug4ChannelFileMkdirLimits(t *testing.T) {
	_, hs := newTestServer(t, nil)
	ana, _ := dialV(t, hs, newKey(t), "Ana", "")
	lobby := chanID(t, ana.wel, "Lobby")
	for i := 0; i < 6; i++ {
		ana.send(map[string]any{"t": "cf-mkdir", "ch": lobby, "folder": 0, "name": "f" + itoa(i)})
	}
	l := d4Drain(t, ana)
	if n := d4Count(l, func(m map[string]any) bool { return m["t"] == "cf" }); n != 5 {
		t.Fatalf("%d folders made at once", n)
	}
	if n := d4Count(l, func(m map[string]any) bool { return m["t"] == "error" && m["why"] == "slow" }); n != 1 {
		t.Fatalf("%d refused", n)
	}
	defer func(r, b float64, p int) { cfMkdirRate, cfMkdirBurst, cfMkdirPerPerson = r, b, p }(cfMkdirRate, cfMkdirBurst, cfMkdirPerPerson)
	cfMkdirRate, cfMkdirBurst, cfMkdirPerPerson = 1000, 1000, 8
	time.Sleep(50 * time.Millisecond) // the budget refills at the new rate
	for i := 0; i < 4; i++ {
		ana.send(map[string]any{"t": "cf-mkdir", "ch": lobby, "folder": 0, "name": "g" + itoa(i)})
	}
	l = d4Drain(t, ana)
	if n := d4Count(l, func(m map[string]any) bool { return m["t"] == "cf" }); n != 3 {
		t.Fatalf("%d folders made up to the cap", n)
	}
	if n := d4Count(l, func(m map[string]any) bool { return m["t"] == "error" && m["why"] == "full" }); n != 1 {
		t.Fatalf("%d refused full", n)
	}
}

// server-d2-8: a recount while an upload is going doesn't count its bytes twice: after it ends, used is what is on
// disk (not twice the file), nothing is reserved, and the rest of the quota can still be taken. An upload that fails
// (keeps 0 bytes) leaves used as it was.
func TestDebug4RecountDuringUpload(t *testing.T) {
	const q, size = 1000, 300
	fs := &fileStore{dir: t.TempDir(), quota: q, spaceQuota: q}
	const space = "sp"
	if !fs.reserve(space, size) {
		t.Fatal("reserve")
	}
	id := strings.Repeat("ab", 16)
	fs.begin(id)
	dir := filepath.Join(fs.dir, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, spaceMark), []byte(space), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "f.bin"), make([]byte, size/2), 0o644) // part of it written
	fs.recount()
	_ = os.WriteFile(filepath.Join(dir, "f.bin"), make([]byte, size), 0o644) // all of it
	fs.done(id, space, size, size)
	fs.mu.Lock()
	used, spaceUsed, reserved := fs.used, fs.spaceUsed[space], fs.reserved
	fs.mu.Unlock()
	if used != size || spaceUsed != size || reserved != 0 {
		t.Fatalf("used %d, space %d, reserved %d; want %d, %d, 0", used, spaceUsed, reserved, size, size)
	}
	if !fs.reserve(space, q-size) {
		t.Fatal("the rest of the quota is refused")
	}
	fs.done("", space, q-size, 0)

	// A failed upload: recount in the middle, nothing kept
	id2 := strings.Repeat("cd", 16)
	if !fs.reserve(space, size) {
		t.Fatal("reserve 2")
	}
	fs.begin(id2)
	_ = os.MkdirAll(filepath.Join(fs.dir, id2), 0o755)
	_ = os.WriteFile(filepath.Join(fs.dir, id2, "g.bin"), make([]byte, 100), 0o644)
	fs.recount()
	_ = os.RemoveAll(filepath.Join(fs.dir, id2))
	fs.done(id2, space, size, 0)
	for _, when := range []string{"right after it", "after the next recount"} {
		fs.mu.Lock()
		used, reserved = fs.used, fs.reserved
		fs.mu.Unlock()
		if used != size || reserved != 0 {
			t.Fatalf("a failed upload, %s: used %d, reserved %d", when, used, reserved)
		}
		fs.recount()
	}
}

// server-d2-9: a logo that failed and is fetched again after 10 minutes keeps its one place in the cache's order;
// a stale second copy used to push the fresh logo out early, long before tvLogoEntries others came.
func TestDebug4TVLogoRetryKeepsOnePlace(t *testing.T) {
	tvLoopbackOK = true
	defer func() { tvLoopbackOK = false }()
	var pic bytes.Buffer
	_ = png.Encode(&pic, image.NewRGBA(image.Rect(0, 0, 8, 8)))
	var asksA atomic.Int32
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/a.png" {
			if asksA.Add(1) == 1 {
				http.Error(w, "down", http.StatusServiceUnavailable)
				return
			}
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pic.Bytes())
	}))
	defer hs.Close()
	l := newTVLogos(false, nil)
	a := hs.URL + "/a.png"
	if _, _, ok := l.get(a); ok {
		t.Fatal("the first fetch should fail")
	}
	l.mu.Lock()
	l.m[a].at = time.Now().Add(-11 * time.Minute)
	l.mu.Unlock()
	if _, _, ok := l.get(a); !ok {
		t.Fatal("the retry failed")
	}
	count := func() (inOrder, order, m int) {
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, o := range l.order {
			if o == a {
				inOrder++
			}
		}
		return inOrder, len(l.order), len(l.m)
	}
	if in, o, m := count(); in != 1 || o != m {
		t.Fatalf("a is %d times in the order (%d keys, %d entries)", in, o, m)
	}
	// As many others as still fit beside it: a stays cached
	for i := 0; i < tvLogoEntries-1; i++ {
		if _, _, ok := l.get(hs.URL + "/o.png?n=" + strconv.Itoa(i)); !ok {
			t.Fatalf("logo %d", i)
		}
	}
	if _, _, ok := l.get(a); !ok || asksA.Load() != 2 {
		t.Fatalf("a was pushed out early: asked %d times", asksA.Load())
	}
	if in, o, m := count(); in != 1 || o != m || o != tvLogoEntries {
		t.Fatalf("a %d times, %d keys, %d entries", in, o, m)
	}
}

// server-d2-7: uploads and folder deletions at the same time, many rounds (run it under -race too): whatever wins,
// no row is ever left with no folder, and the space used is what the rows that remain hold.
func TestDebug4ChannelFileDeleteRaceLoop(t *testing.T) {
	defer func(r, b float64) { cfMkdirRate, cfMkdirBurst = r, b }(cfMkdirRate, cfMkdirBurst)
	cfMkdirRate, cfMkdirBurst = 1000, 1000
	s, hs := newTestServer(t, func(c *config) { c.fileMB = 10 })
	ana, _ := dialV(t, hs, newKey(t), "Ana", "")
	lobby := chanID(t, ana.wel, "Lobby")
	rounds := 40
	if testing.Short() {
		rounds = 10
	}
	for i := 0; i < rounds; i++ {
		ana.send(map[string]any{"t": "cf-mkdir", "ch": lobby, "folder": 0, "name": "r" + itoa(i)})
		var folder int64
		for _, it := range ana.wait(isT("cf"))["items"].([]any) {
			if m := it.(map[string]any); m["name"] == "r"+itoa(i) {
				folder = int64(m["id"].(float64))
			}
		}
		done := make(chan int, 1)
		go func() { done <- d4CFUpload(t, hs, ana.tok, lobby, folder, "f.txt", strings.Repeat("x", 4096)) }()
		ana.send(map[string]any{"t": "cf-del", "id": folder})
		code := <-done
		if code != 200 && code != 404 && code != 410 {
			t.Fatalf("round %d: upload %d", i, code)
		}
		d4Drain(t, ana)
		if n := d4Orphans(s); n != 0 {
			t.Fatalf("round %d: %d rows with no folder (upload %d)", i, n, code)
		}
	}
	var sum sql.NullInt64
	_ = s.store.db.QueryRow(`SELECT SUM(size) FROM chfiles WHERE comm=? AND (parent=0 OR parent IN (SELECT id FROM chfiles))`, spaceID).Scan(&sum)
	if u := s.chfiles.used(spaceID); u != sum.Int64 {
		t.Fatalf("used %d, listed rows hold %d", u, sum.Int64)
	}
}
