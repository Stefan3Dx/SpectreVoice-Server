package main

import (
	"fmt"
	"testing"
	"time"
)

// fanHub is a server with n sessions in the space, whose outgoing frames go to the returned sink (drained by a goroutine each), as in a busy space.
func fanHub(tb testing.TB, n int) (*hub, []*session) {
	tb.Helper()
	cfg := config{data: tb.TempDir(), name: "Test", maxUsers: 1000, udpMin: 40000, udpMax: 40400, maxRooms: 4, maxSubs: 10, maxSpaces: 4}
	s, err := newServer(cfg)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		s.bus.close()
		s.store.close()
		if s.udpMux != nil {
			_ = s.udpMux.Close()
		}
	})
	h := s.hub
	h.followPending.Store(true) // the watched streams' follow-up is not what is measured
	list := make([]*session, n)
	h.mu.Lock()
	for i := range list {
		ss := &session{sid: 1000 + i, uid: fmt.Sprintf("u%03d", i), name: fmt.Sprintf("Person %d", i), comm: spaceID, ch: 1 + int64(i%5), client: "pc 1.0.12", since: 1700000000000,
			out: make(chan []byte, 64), done: make(chan struct{})}
		h.sessions[ss.sid] = ss
		list[i] = ss
		go func() {
			for {
				select {
				case <-ss.out:
				case <-ss.done:
					return
				}
			}
		}()
	}
	h.mu.Unlock()
	tb.Cleanup(func() {
		for _, ss := range list {
			ss.close()
		}
	})
	return h, list
}

func BenchmarkMemberChanged300(b *testing.B) {
	h, list := fanHub(b, 300)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		h.mu.Lock()
		h.memberChanged(list[i%20])
		h.mu.Unlock()
	}
}

// The state op of 20 people toggling their microphone, 300 in the space, the small budget out of the way.
func BenchmarkStateToggle300(b *testing.B) {
	old := smallOpBurst
	smallOpBurst = 1e12
	defer func() { smallOpBurst = old }()
	h, list := fanHub(b, 300)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		h.dispatch(list[i%20], "state", map[string]any{"mic": i&32 == 0, "snd": false})
	}
}

// The same with the real budget: past the burst the updates are held and sent once a moment later.
func BenchmarkStateToggleBudget300(b *testing.B) {
	h, list := fanHub(b, 300)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		h.dispatch(list[i%20], "state", map[string]any{"mic": i&32 == 0, "snd": false})
	}
}

// What the clients receive for a member update, and for a burst of state ops past the budget (golden JSON).
func TestMemberFrameGolden(t *testing.T) {
	h, list := fanHub(t, 3)
	// the drain goroutines would take the frames: use sessions of our own
	a := &session{sid: 7, uid: "ua", name: "Ana \"A\" <b>", comm: spaceID, ch: 3, role: "admin", roles: []int64{4, 5}, client: "web", mic: true, talk: false, away: true, awayMsg: "brb", rtt: 31, loss: 2, since: 99, talker: true,
		out: make(chan []byte, 8), done: make(chan struct{})}
	other := &session{sid: 8, uid: "ub", comm: spaceID, out: make(chan []byte, 8), done: make(chan struct{})}
	away := &session{sid: 9, uid: "uc", comm: spaceID + 1, out: make(chan []byte, 8), done: make(chan struct{})} // another community
	h.mu.Lock()
	for _, o := range list {
		delete(h.sessions, o.sid)
	}
	h.sessions[7], h.sessions[8], h.sessions[9] = a, other, away
	h.memberChanged(a)
	h.mu.Unlock()
	want := `{"m":{"sid":7,"uid":"ua","name":"Ana \"A\" \u003cb\u003e","ch":3,"role":"admin","roles":[4,5],"client":"web","mic":true,"away":true,"awayMsg":"brb","rtt":31,"loss":2,"since":99,"talker":true},"t":"member"}`
	for _, o := range []*session{a, other} {
		select {
		case got := <-o.out:
			if string(got) != want {
				t.Fatalf("session %d got\n%s\nwant\n%s", o.sid, got, want)
			}
		default:
			t.Fatalf("session %d got no frame", o.sid)
		}
	}
	select {
	case got := <-away.out:
		t.Fatalf("another community heard %s", got)
	default:
	}
}

// State changes of rtt and loss alone, past the small budget, are held and told once (coalesced), the last values.
func TestStateRTTCoalesced(t *testing.T) {
	old := smallOpRate
	smallOpRate = 50 // the held update goes after 20 ms
	defer func() { smallOpRate = old }()
	h, list := fanHub(t, 2)
	h.mu.Lock()
	for _, o := range list {
		delete(h.sessions, o.sid)
	}
	a := &session{sid: 7, uid: "ua", comm: spaceID, out: make(chan []byte, 64), done: make(chan struct{})}
	b := &session{sid: 8, uid: "ub", comm: spaceID, out: make(chan []byte, 64), done: make(chan struct{})}
	h.sessions[7], h.sessions[8] = a, b
	h.mu.Unlock()
	for i := 1; i <= 40; i++ {
		h.dispatch(a, "state", map[string]any{"rtt": float64(i), "loss": float64(i % 3)})
	}
	time.Sleep(300 * time.Millisecond)
	n := len(b.out)
	if n > int(smallOpBurst)+2 || n < 2 {
		t.Fatalf("%d frames for 40 changes, want about the burst (%v) plus one held", n, smallOpBurst)
	}
	var last []byte
	for len(b.out) > 0 {
		last = <-b.out
	}
	if string(last) != `{"m":{"sid":7,"uid":"ua","name":"","ch":0,"rtt":40,"loss":1},"t":"member"}` {
		t.Fatalf("the last frame is not the final state: %s", last)
	}
}
