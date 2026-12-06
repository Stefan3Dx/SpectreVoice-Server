package main

import (
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
)

// A streamer's connection that drops (a network spike) doesn't end its stream: the room, the live entry and the
// viewers wait pubGrace; the streamer publishing again takes the room over and the viewer's track goes on (no new
// offer, the numbers carried on). Stopping on purpose still ends it at once.

// gracePub: a VP8 publisher of made-up frames for room, as device dev.
type gracePub struct {
	c    *client
	stop chan struct{}
}

func startGracePub(t *testing.T, wsURL, room, dev string) *gracePub {
	t.Helper()
	c := dial(t, wsURL)
	track, _ := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8}, "video", "share")
	if _, err := c.pc.AddTrack(track); err != nil {
		t.Fatal(err)
	}
	go c.read(nil)
	offer, _ := c.pc.CreateOffer(nil)
	_ = c.pc.SetLocalDescription(offer)
	c.send(message{Type: "publish", Room: room, SDP: offer.SDP, Title: "Joc", Dev: dev})
	p := &gracePub{c: c, stop: make(chan struct{})}
	go func() {
		frame := make([]byte, 800)
		frame[0] = 0x10 // a VP8 key frame's first byte
		for {
			select {
			case <-p.stop:
				return
			case <-time.After(33 * time.Millisecond):
				_ = track.WriteSample(media.Sample{Data: frame, Duration: 33 * time.Millisecond})
			}
		}
	}()
	return p
}

// drop: the network goes (no close frame).
func (p *gracePub) drop() {
	close(p.stop)
	_ = p.c.pc.Close()
	_ = p.c.ws.UnderlyingConn().Close()
}

// end: stopped on purpose (a close frame).
func (p *gracePub) end() {
	close(p.stop)
	_ = p.c.pc.Close()
	_ = p.c.ws.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
	_ = p.c.ws.Close()
}

// graceViewer: a viewer recording the sequence numbers of the one track it gets, its offers and "ended".
type graceViewer struct {
	c      *client
	mu     sync.Mutex
	seqs   []uint16
	tracks int
	ended  chan bool
}

func startGraceViewer(t *testing.T, wsURL, room string) *graceViewer {
	t.Helper()
	v := &graceViewer{c: dial(t, wsURL), ended: make(chan bool, 4)}
	v.c.pc.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		v.mu.Lock()
		v.tracks++
		v.mu.Unlock()
		for {
			p, _, err := tr.ReadRTP()
			if err != nil {
				return
			}
			v.mu.Lock()
			v.seqs = append(v.seqs, p.SequenceNumber)
			v.mu.Unlock()
		}
	})
	go v.c.read(v.ended)
	v.c.send(message{Type: "subscribe", Room: room, Dev: "viewer"})
	return v
}

func (v *graceViewer) packets() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.seqs)
}

func waitFor(t *testing.T, what string, d time.Duration, f func() bool) {
	t.Helper()
	until := time.Now().Add(d)
	for !f() {
		if time.Now().After(until) {
			t.Fatal(what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func waitTracks(t *testing.T, s *server, room string) {
	t.Helper()
	waitFor(t, "never live", 10*time.Second, func() bool {
		s.mu.Lock()
		rm := s.rooms[room]
		s.mu.Unlock()
		if rm == nil {
			return false
		}
		rm.mu.Lock()
		defer rm.mu.Unlock()
		return len(rm.tracks) > 0
	})
}

func graceSetup(t *testing.T) (*server, *httptest.Server, string, string, string) {
	s, ts := newTestServer(t, nil)
	ac, _ := dialV(t, ts, newKey(t), "Alice", "")
	vc, _ := dialV(t, ts, newKey(t), "Vio", "")
	base := "ws" + strings.TrimPrefix(ts.URL, "http") + "/streams?token="
	return s, ts, ac.uid, base + url.QueryEscape(s.makeToken(ac.uid)), base + url.QueryEscape(s.makeToken(vc.uid))
}

func TestStreamerDropWaitsAndComesBack(t *testing.T) {
	old := pubGrace
	pubGrace = 5 * time.Second
	defer func() { pubGrace = old }()
	s, ts, alice, pubURL, viewURL := graceSetup(t)
	room := alice
	pub := startGracePub(t, pubURL, room, "pc1")
	waitTracks(t, s, room)
	v := startGraceViewer(t, viewURL, room)
	waitFor(t, "the viewer got nothing", 15*time.Second, func() bool { return v.packets() > 20 })

	// the network goes: nothing ends, the status still says live
	pub.drop()
	time.Sleep(1500 * time.Millisecond)
	select {
	case <-v.ended:
		t.Fatal("the viewer was told the stream ended at the drop")
	default:
	}
	if !roomUp(s, room) || !liveUp(s, room) {
		t.Fatal("the room or its live entry went at the drop")
	}
	res, err := ts.Client().Get(ts.URL + "/streams/status?room=" + url.QueryEscape(room) + "&token=" + url.QueryEscape(s.makeToken(alice)))
	if err != nil {
		t.Fatal(err)
	}
	var st message
	_ = json.NewDecoder(res.Body).Decode(&st)
	_ = res.Body.Close()
	if st.Live == nil || !*st.Live || st.Viewers == nil || *st.Viewers != 1 {
		t.Fatalf("status while waiting: %+v", st)
	}

	// the streamer comes back on a new connection: the same track goes on, numbered on
	before := v.packets()
	v.mu.Lock()
	last := v.seqs[len(v.seqs)-1]
	v.mu.Unlock()
	pub2 := startGracePub(t, pubURL, room, "pc1")
	waitFor(t, "no packets after the streamer came back", 15*time.Second, func() bool { return v.packets() > before+20 })
	v.mu.Lock()
	next, tracks := v.seqs[before], v.tracks
	v.mu.Unlock()
	if d := next - last; d == 0 || d > 50 {
		t.Fatalf("the numbers jumped: %d then %d", last, next)
	}
	if tracks != 1 {
		t.Fatalf("the viewer got %d tracks: not the same one", tracks)
	}
	s.hub.mu.Lock()
	ls := s.hub.live[room]
	s.hub.mu.Unlock()
	if ls.Mode == "p2p" || ls.UID != alice {
		t.Fatalf("live entry after the return: %+v", ls)
	}

	// stopped on purpose: the viewer is told at once
	pub2.end()
	select {
	case <-v.ended:
	case <-time.After(3 * time.Second):
		t.Fatal("the viewer wasn't told the stream ended")
	}
	waitGone(t, s, room)
}

func TestStreamerDropEndsAfterTheGrace(t *testing.T) {
	old := pubGrace
	pubGrace = 600 * time.Millisecond
	defer func() { pubGrace = old }()
	s, _, alice, pubURL, viewURL := graceSetup(t)
	pub := startGracePub(t, pubURL, alice, "pc1")
	waitTracks(t, s, alice)
	v := startGraceViewer(t, viewURL, alice)
	waitFor(t, "the viewer got nothing", 15*time.Second, func() bool { return v.packets() > 10 })
	pub.drop()
	t0 := time.Now()
	select {
	case <-v.ended:
		if time.Since(t0) < 400*time.Millisecond {
			t.Fatal("ended before the grace")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the viewer wasn't told after the grace")
	}
	waitGone(t, s, alice)
}

// A close with code 4000 ("back soon": an app dropping its socket to make a new one) waits as a drop does.
func TestBackSoon(t *testing.T) {
	ce := func(code int) error { return &websocket.CloseError{Code: code} }
	for _, c := range []struct {
		err  error
		back bool
	}{
		{nil, false},
		{ce(websocket.CloseNormalClosure), false},
		{ce(websocket.CloseNoStatusReceived), false},
		{ce(websocket.CloseGoingAway), false},
		{ce(websocket.CloseAbnormalClosure), true},
		{ce(closeBackSoon), true},
		{errTest("connection reset"), true},
	} {
		if got := backSoon(c.err); got != c.back {
			t.Errorf("%v: %v", c.err, got)
		}
	}
}

type errTest string

func (e errTest) Error() string { return string(e) }

// The same device publishing again while its old connection still looks alive takes the room over (the app came
// back before the server noticed); another device is refused as before.
func TestSameDeviceTakesItsRoomOver(t *testing.T) {
	s, _ := newTestServer(t, nil)
	first, second, other := &conn{}, &conn{}, &conn{}
	rm, adopted, err := s.openRoom("r", "u", "pc1", first)
	if err != nil || adopted {
		t.Fatal(err, adopted)
	}
	live, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	rm.mu.Lock()
	rm.publisher = live
	rm.mu.Unlock()
	if _, _, err := s.openRoom("r", "u", "phone", other); err == nil {
		t.Fatal("another device took the room over")
	}
	if _, _, err := s.openRoom("r", "u", "", other); err == nil {
		t.Fatal("an app without a device took the room over")
	}
	got, adopted, err := s.openRoom("r", "u", "pc1", second)
	if err != nil || !adopted || got != rm {
		t.Fatalf("the same device: %v %v", err, adopted)
	}
	rm.mu.Lock()
	defer rm.mu.Unlock()
	if rm.pubConn != second || rm.publisher != nil {
		t.Fatal("not handed over")
	}
}
