package main

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
)

// "Crash on voice resume" (pc-rust PLAN.md): an app whose relayed path died made a new voice connection; its old
// one failed on the server up to half a minute later, and that late failure sent an rtc-reset that broke the new,
// working connection (the voice came back only about a minute after the drop). A late failure of a connection
// already replaced is only closed now.
func TestVoiceLateFailureOfAReplacedConnection(t *testing.T) {
	s, hs := newTestServer(t, nil)
	a, _ := dialV(t, hs, newKey(t), "A", "")
	var resets atomic.Int32
	var cur atomic.Pointer[voiceClient]
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case m, ok := <-a.in:
				if !ok {
					return
				}
				vc := cur.Load()
				switch m["t"] {
				case "rtc-reset":
					resets.Add(1)
				case "ice":
					c := webrtc.ICECandidateInit{Candidate: m["c"].(string)}
					if mid, ok := m["mid"].(string); ok {
						c.SDPMid = &mid
					}
					if vc != nil {
						_ = vc.pc.AddICECandidate(c)
					}
				case "rtc":
					if vc == nil {
						continue
					}
					desc := webrtc.SessionDescription{SDP: m["sdp"].(string)}
					if m["type"] == "answer" {
						desc.Type = webrtc.SDPTypeAnswer
						_ = vc.pc.SetRemoteDescription(desc)
						continue
					}
					desc.Type = webrtc.SDPTypeOffer
					_ = vc.pc.SetRemoteDescription(desc)
					ans, _ := vc.pc.CreateAnswer(nil)
					_ = vc.pc.SetLocalDescription(ans)
					a.send(map[string]any{"t": "rtc", "type": "answer", "sdp": ans.SDP})
				}
			}
		}
	}()
	waitUp := func(vc *voiceClient) {
		deadline := time.Now().Add(10 * time.Second)
		for vc.pc.ConnectionState() != webrtc.PeerConnectionStateConnected {
			if time.Now().After(deadline) {
				t.Fatalf("not connected: %v", vc.pc.ConnectionState())
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	// the first connection, up
	first := newVoiceClientDeferred(t, a, &cur)
	waitUp(first)
	old := s.voice.peer(a.sid)
	if old == nil {
		t.Fatal("no server peer")
	}
	// the app gives up on it and makes a new one (another DTLS certificate): the server replaces the peer
	second := newVoiceClientDeferred(t, a, &cur)
	waitUp(second)
	now := s.voice.peer(a.sid)
	if now == nil || now == old {
		t.Fatal("the new connection did not replace the old peer")
	}
	// the old peer's late failure
	s.voice.failed(old)
	time.Sleep(time.Second)
	if n := resets.Load(); n != 0 {
		t.Fatalf("%d rtc-reset(s) for a replaced connection's failure: the working one was broken", n)
	}
	if s.voice.peer(a.sid) != now {
		t.Fatal("the current peer was dropped")
	}
	if second.pc.ConnectionState() != webrtc.PeerConnectionStateConnected {
		t.Fatalf("the new connection: %v", second.pc.ConnectionState())
	}
	// the current connection's own failure still resets it
	s.voice.failed(now)
	deadline := time.Now().Add(3 * time.Second)
	for resets.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if resets.Load() != 1 {
		t.Fatal("no rtc-reset for the current connection's failure")
	}
}

// newVoiceClientDeferred is newVoiceClient whose signalling the caller's reader routes to it (published in cur
// before its offer goes out).
func newVoiceClientDeferred(t *testing.T, c *tclient, cur *atomic.Pointer[voiceClient]) *voiceClient {
	return newVoiceClientWith(t, c, func(v *voiceClient) { cur.Store(v) })
}
