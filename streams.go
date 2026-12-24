package main

// Streams (screen and camera) through the server: the streamer sends its picture once; the server forwards it to
// every viewer. A room is named by its streamer's uid (and an optional ":suffix"), so only that identity may
// publish it; anyone on the server may watch.
//
// Signalling is JSON over a WebSocket at /streams?token=…:
//
//	{"type":"publish","room":R,"sdp":OFFER,"dev":D} -> {"type":"answer","sdp":…} ("dev", optional: the streaming
//	                                            app's device; the stream's channel is that session's)
//	{"type":"subscribe","room":R,"dev":D}    -> {"type":"offer","sdp":…} ; reply {"type":"answer","sdp":…}
//	                                            (the offer once the stream has a track: a viewer that comes before
//	                                            the first frame waits for it; a new watch of the same person and
//	                                            device "dev", optional, replaces the old one)
//	{"type":"candidate","candidate":C,"mid":M,"mline":N} both ways
//	{"type":"layer","q":"h"|"m"|"l"|"auto"}   a viewer's layer choice (simulcast streams, see simulcast.go)
//	server -> {"type":"layer","layer":L,"q":Q,"layers":[…]} the layer sent to the viewer
//	server -> {"type":"ended"} when the room's streamer leaves, {"type":"error","message":…}
//
// A streamer whose connection drops (its socket closes without a close frame, with the close code 4000 "back
// soon", or its PeerConnection fails) isn't ended at once: its room, its live entry and its viewers wait pubGrace
// for it. A publish of the same room by the same person within that time takes the room over: the viewers keep
// their connections and tracks, and the new connection's packets go on in them with the numbers carried on, so they
// only see the picture stand still for a moment. A publish from the same device ("dev") also takes over a room
// whose old connection the server still thinks alive (the app came back on a new socket before the old one timed
// out). A stream ended on purpose (a close frame, any other code) ends at once, as before.
//
// GET /streams/status?room=R&token=… answers {"live":bool,"viewers":n,"bytes":b,"sfuBytes":t,"mode":…,"p2p":n}: live and
// viewers through the SFU, the media bytes the SFU got for R and for every stream since it started, and for a P2P
// stream (p2p.go) "mode":"p2p" with its peer-to-peer viewer count.

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

type message struct {
	Type      string  `json:"type"`
	Room      string  `json:"room,omitempty"`
	SDP       string  `json:"sdp,omitempty"`
	Candidate string  `json:"candidate,omitempty"`
	Mid       *string `json:"mid,omitempty"`
	MLine     *uint16 `json:"mline,omitempty"`
	Message   string  `json:"message,omitempty"`
	Live      *bool   `json:"live,omitempty"`
	Viewers   *int    `json:"viewers,omitempty"`
	Title     string  `json:"title,omitempty"`
	Dev       string  `json:"dev,omitempty"` // subscribe: the app's device (optional): its new watch replaces its old one
	// Simulcast: the layer a viewer asks for ("h", "m", "l", "auto"), the one sent, and the ones the streamer has
	Q      string   `json:"q,omitempty"`
	Layer  string   `json:"layer,omitempty"`
	Layers []string `json:"layers,omitempty"`
	// /streams/status: media bytes the SFU got (this room, all), and a P2P stream's mode and viewers
	Bytes    *int64 `json:"bytes,omitempty"`
	SFUBytes *int64 `json:"sfuBytes,omitempty"`
	Mode     string `json:"mode,omitempty"`
	P2P      *int   `json:"p2p,omitempty"`
	// "ended" / "error": why, for the apps ("channel": the viewer isn't in the streamer's voice channel)
	Why string `json:"why,omitempty"`
}

// statStreamIn: media bytes the SFU got from streamers (all rooms, since it started).
var statStreamIn atomic.Int64

// A WebSocket with one writer at a time.
type conn struct {
	ws   *websocket.Conn
	mu   sync.Mutex
	gone atomic.Bool // its handler has ended: the connection is closed
}

func (c *conn) send(m message) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_ = c.ws.WriteJSON(m)
}

type subscriber struct {
	uid     string
	dev     string // the app's device, when it says ("": unknown)
	pc      *webrtc.PeerConnection
	c       *conn
	mu      sync.Mutex
	pending bool        // an offer is out, waiting for the answer
	again   bool        // tracks changed meanwhile: offer again after it
	offered atomic.Bool // its first offer went out (a viewer that came before the first frame waits for it)
	// Simulcast: what the viewer asked ("auto" or a rid), its layer switcher, the auto rule's memory, and what its
	// RTCP said since the last tick
	sw     atomic.Pointer[switcher]
	pick   picker
	linkMu sync.Mutex // guards asked, pick, link and sent
	asked  string
	link   linkSample
	sent   string // the layer last reported to the viewer
}

// wanted: what the viewer asked for ("auto" or a rid).
func (sub *subscriber) wanted() string {
	sub.linkMu.Lock()
	defer sub.linkMu.Unlock()
	return sub.asked
}

type room struct {
	name      string
	mu        sync.Mutex
	publisher *webrtc.PeerConnection
	pubConn   *conn
	dev       string // the publishing app's device ("" unknown)
	// The streamer's connection dropped: the room waits pubGrace for it (lostGen tells a newer drop from an older)
	lost      bool
	lostGen   uint64
	tracks    []*webrtc.TrackLocalStaticRTP
	feeds     []*feed                // the plain tracks (not simulcast layers) and who feeds them
	simOwner  *webrtc.PeerConnection // the publisher whose layers feed the simulcast switchers
	ssrcs     []webrtc.SSRC          // the publisher's video SSRCs, for key frame requests
	subs      map[*subscriber]bool
	lastKey   time.Time                 // the last key frame asked of the streamer (asked at most twice a second)
	ended     bool                      // endRoom ran: no new viewers
	sim       *simulcast                // the layered picture of a simulcast streamer (nil: one picture, forwarded as is)
	keyAt     map[webrtc.SSRC]time.Time // per layer: the last key frame asked
	stop      chan struct{}             // closed when the room ends (stops the auto loop)
	bytes     atomic.Int64              // media the streamer sent us
	local     bool                      // the server's own TV (tv.go): no streamer, ffmpeg sends a key frame every 2 s
	localLive atomic.Bool               // the TV's picture is coming
	onViewers func()                    // told when a viewer comes or goes (the TV: who's watching, tvparty.go)
}

func (s *server) handleStreamStatus(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		http.Error(w, "sign in first", http.StatusUnauthorized)
		return
	}
	name := r.URL.Query().Get("room")
	s.mu.Lock()
	rm := s.rooms[name]
	s.mu.Unlock()
	live, viewers, bytes := false, 0, int64(0)
	if rm != nil {
		rm.mu.Lock()
		live = (rm.publisher != nil || rm.lost || (rm.local && rm.localLive.Load())) && (len(rm.tracks) > 0 || rm.sim != nil)
		viewers = len(rm.subs)
		rm.mu.Unlock()
		bytes = rm.bytes.Load()
	}
	all := statStreamIn.Load()
	out := message{Type: "status", Room: name, Live: &live, Viewers: &viewers, Bytes: &bytes, SFUBytes: &all}
	if n, ok := s.p2pViewers(name); ok {
		out.Mode, out.P2P = "p2p", &n
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (s *server) handleStreams(w http.ResponseWriter, r *http.Request) {
	uid, ok := s.tokenUID(r)
	if !ok {
		http.Error(w, "sign in first", http.StatusUnauthorized)
		return
	}
	// A few stream connections per person (each one a connection of ours, with its UDP ports)
	if !streamConns.take(uid) {
		http.Error(w, "too many stream connections", http.StatusTooManyRequests)
		return
	}
	defer streamConns.give(uid)
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(1 << 20)
	c := &conn{ws: ws}
	tokens, refill, cands := float64(streamBurst), time.Now(), 0
	var pc *webrtc.PeerConnection
	var sub *subscriber
	var rm *room
	var readErr error // why the connection ended (nil: we ended it)
	defer func() {
		c.gone.Store(true)
		_ = ws.Close()
		if rm != nil {
			if sub != nil {
				rm.removeSub(sub)
			} else if pc != nil {
				if backSoon(readErr) {
					s.losePublisher(rm, pc, false)
				} else {
					s.endPublisher(rm, pc, c)
				}
			}
		}
		if pc != nil {
			_ = pc.Close()
		}
	}()
	// Keepalive: the reverse proxy shouldn't drop a quiet connection. A connection that stops answering is
	// closed, so its stream ends and the streamer can come back (a live one can't be taken over)
	_ = ws.SetReadDeadline(time.Now().Add(busReadTimeout))
	ws.SetPongHandler(func(string) error { return ws.SetReadDeadline(time.Now().Add(busReadTimeout)) })
	go func() {
		t := time.NewTicker(25 * time.Second)
		defer t.Stop()
		for range t.C {
			c.mu.Lock()
			err := ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second))
			c.mu.Unlock()
			if err != nil {
				_ = ws.Close()
				return
			}
		}
	}()

	for {
		var m message
		if err := ws.ReadJSON(&m); err != nil {
			readErr = err
			return
		}
		_ = ws.SetReadDeadline(time.Now().Add(busReadTimeout))
		// Signalling is a handful of messages: a flood closes the connection
		now := time.Now()
		tokens = min(streamBurst, tokens+now.Sub(refill).Seconds()*streamRate)
		refill = now
		if tokens < 1 {
			return
		}
		tokens--
		switch m.Type {
		case "publish":
			if pc != nil {
				c.send(message{Type: "error", Message: "already publishing or watching"})
				continue
			}
			if (m.Room != uid && !strings.HasPrefix(m.Room, uid+":")) || strings.HasPrefix(m.Room, tvRoomPrefix) {
				c.send(message{Type: "error", Message: "you may only stream as yourself"})
				return
			}
			callRoom := isCallRoom(m.Room)
			if callRoom && !s.callRoomAllowed(uid, m.Room, true) {
				c.send(message{Type: "error", Message: "not in that call"})
				return
			}
			var comm int64
			if s.hub != nil && !callRoom {
				var may bool
				if comm, may = s.hub.streamComm(uid); !may {
					c.send(message{Type: "error", Message: "not allowed to stream here"})
					return
				}
			}
			if n := mlines(m.SDP); n == 0 || n > maxStreamTracks {
				c.send(message{Type: "error", Message: "a stream has a picture and its sound"})
				return
			}
			var adopted bool
			rm, adopted, err = s.openRoom(m.Room, uid, clip(m.Dev, 64), c)
			if err != nil {
				rm = nil
				c.send(message{Type: "error", Message: err.Error()})
				return
			}
			pc, err = s.publish(rm, c, m.SDP)
			if err != nil {
				// The room was opened for this stream: it mustn't stay behind, taking a place and the name
				s.endRoom(rm, nil)
				rm = nil
				c.send(message{Type: "error", Message: err.Error()})
				return
			}
			if s.hub != nil && !callRoom { // a call's sound isn't a stream anyone sees live
				if adopted {
					s.hub.keepLive(rm.name, uid, clip(m.Title, 80), clip(m.Dev, 64), comm)
				} else {
					s.hub.setLive(rm.name, uid, clip(m.Title, 80), clip(m.Dev, 64), comm, true)
				}
			}
		case "subscribe":
			if pc != nil {
				c.send(message{Type: "error", Message: "already publishing or watching"})
				continue
			}
			s.mu.Lock()
			rm = s.rooms[m.Room]
			s.mu.Unlock()
			// The server's TV starts its channel when someone comes to watch
			if rm == nil && m.Room == tvRoom && s.hub != nil && s.hub.mayWatch(uid, m.Room) {
				rm = s.tv.ensure()
			}
			if rm == nil || (s.hub != nil && !s.hub.mayWatch(uid, m.Room)) {
				end := message{Type: "ended"}
				if rm != nil && s.hub != nil && !s.hub.inChannelOf(uid, m.Room) {
					end.Why = "channel" // live, but in another channel
				}
				c.send(end)
				return
			}
			sub, err = s.subscribe(rm, c, uid, clip(m.Dev, 64))
			if err != nil {
				c.send(message{Type: "error", Message: err.Error()})
				return
			}
			pc = sub.pc
		case "answer":
			if sub == nil {
				continue
			}
			if err := sub.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: m.SDP}); err != nil {
				log.Printf("[%s] viewer answer: %v", rm.name, err)
				return
			}
			sub.mu.Lock()
			sub.pending = false
			again := sub.again
			sub.again = false
			sub.mu.Unlock()
			if again {
				rm.offerTo(sub)
			}
		case "layer":
			// Simulcast viewers: the layer wanted (a bad one is ignored)
			if sub != nil && validLayer(m.Q) {
				rm.chooseLayer(sub, m.Q)
			}
		case "candidate":
			if pc == nil || m.Candidate == "" || len(m.Candidate) > maxCandLen {
				continue
			}
			if cands++; cands > maxCands {
				continue
			}
			_ = pc.AddICECandidate(webrtc.ICECandidateInit{Candidate: m.Candidate, SDPMid: m.Mid, SDPMLineIndex: m.MLine})
		}
	}
}

// openRoom makes the room c will stream to, or gives it the room its streamer is coming back to (adopted).
func (s *server) openRoom(name, uid, dev string, c *conn) (*room, bool, error) {
	if name == "" || len(name) > 200 {
		return nil, false, errors.New("bad room name")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Two streams per person at most (a screen and a camera): the server's few aren't one person's
	mine := 0
	for k := range s.rooms {
		if k != name && !isCallRoom(k) && !isCallRoom(name) && (k == uid || strings.HasPrefix(k, uid+":")) {
			mine++
		}
	}
	mine += s.p2pCount(uid, name) // and its peer-to-peer ones (p2p.go)
	if mine >= 2 {
		return nil, false, errors.New("you already have two streams live")
	}
	if old := s.rooms[name]; old != nil {
		// Every app has the key, so a room name is no proof of who streams: while the streamer is still
		// connected, nobody else takes the room over, except the same device coming back on a new connection.
		// A room whose streamer dropped (waiting for it) is taken over with its viewers; one whose connection is
		// gone for good (a restart) is let go.
		old.mu.Lock()
		owner := old.pubConn
		alive := owner != nil && !owner.gone.Load()
		waiting := old.lost && !old.ended
		sameDev := dev != "" && old.dev == dev && alive && !old.ended && old.publisher != nil
		if !old.local && !isCallRoom(name) && (waiting || sameDev) {
			prev := old.publisher
			old.publisher = nil
			old.pubConn = c
			old.dev = dev
			old.lost = false
			old.lostGen++
			old.ssrcs = nil
			old.mu.Unlock()
			log.Printf("[%s] streamer back on a new connection: the room and its viewers stay", name)
			if prev != nil {
				go func() { _ = prev.Close() }()
			}
			if alive && owner != c && owner.ws != nil {
				go func() { _ = owner.ws.Close() }()
			}
			return old, true, nil
		}
		old.mu.Unlock()
		if alive {
			return nil, false, errors.New("this stream is already live")
		}
		go s.endRoom(old, nil)
	} else if len(s.rooms) >= s.cfg.maxRooms {
		return nil, false, errors.New("too many streams on this server")
	}
	rm := &room{name: name, subs: map[*subscriber]bool{}, pubConn: c, dev: dev, keyAt: map[webrtc.SSRC]time.Time{}, stop: make(chan struct{})}
	s.rooms[name] = rm
	return rm, false, nil
}

// pubGrace: how long a room waits for a streamer whose connection dropped.
const pubGrace = 20 * time.Second

// streamerGrace is the server's wait for a lost streamer: pubGrace, or a test's own (s.graceTest, nanoseconds; set
// atomically so a server's WebRTC callbacks never race a test that changes it).
func (s *server) streamerGrace() time.Duration {
	if d := s.graceTest.Load(); d != 0 {
		return time.Duration(d)
	}
	return pubGrace
}

// closeBackSoon: the close code an app sends when it drops a stream connection to make a new one at once (a
// network change): the server waits for it as for a connection lost without a close frame.
const closeBackSoon = 4000

// backSoon: a stream connection that ended this way may come back (lost, not closed on purpose).
func backSoon(err error) bool {
	if err == nil {
		return false
	}
	var ce *websocket.CloseError
	if errors.As(err, &ce) {
		return ce.Code == websocket.CloseAbnormalClosure || ce.Code == closeBackSoon
	}
	return true // a reset, a timeout: no close frame came
}

// losePublisher: pc's connection dropped. The room, its live entry and its viewers wait pubGrace for the streamer
// to come back (openRoom); then it ends. Call rooms end at once. [hangUp]: close the streamer's socket too, so its
// app hears it (a failed PeerConnection while the socket still works); not for a PeerConnection the app closed,
// whose close frame (a stop on purpose, endPublisher) may still be on its way.
func (s *server) losePublisher(rm *room, pc *webrtc.PeerConnection, hangUp bool) {
	grace := s.streamerGrace()
	if isCallRoom(rm.name) || grace <= 0 {
		s.endRoom(rm, pc)
		return
	}
	rm.mu.Lock()
	if rm.publisher != pc || rm.ended {
		rm.mu.Unlock()
		return
	}
	rm.publisher = nil
	rm.lost = true
	rm.lostGen++
	gen := rm.lostGen
	rm.ssrcs = nil
	pub := rm.pubConn
	rm.mu.Unlock()
	log.Printf("[%s] streamer lost: the stream waits %s for it", rm.name, grace)
	go func() { _ = pc.Close() }()
	if hangUp && pub != nil && pub.ws != nil {
		go func() { _ = pub.ws.Close() }() // the app hears it at once (its PeerConnection may have failed alone)
	}
	time.AfterFunc(grace, func() {
		rm.mu.Lock()
		still := rm.lost && rm.lostGen == gen && !rm.ended
		rm.mu.Unlock()
		if still {
			log.Printf("[%s] the streamer didn't come back", rm.name)
			s.endRoom(rm, nil)
		}
	})
}

// endPublisher: c (publishing pc) ended its stream on purpose; a room already waiting for it ends too.
func (s *server) endPublisher(rm *room, pc *webrtc.PeerConnection, c *conn) {
	rm.mu.Lock()
	mine := rm.publisher == pc || (rm.lost && rm.pubConn == c)
	rm.mu.Unlock()
	if mine {
		s.endRoom(rm, nil)
	}
}

// endRoom closes a room when its publisher leaves ([only]: only if that's still its publisher).
func (s *server) endRoom(rm *room, only *webrtc.PeerConnection) {
	rm.mu.Lock()
	if only != nil && rm.publisher != only {
		rm.mu.Unlock()
		return
	}
	subs := rm.subs
	rm.subs = map[*subscriber]bool{}
	rm.ended = true
	rm.lost = false
	pub := rm.publisher
	rm.publisher = nil
	rm.tracks = nil
	if rm.stop != nil {
		close(rm.stop)
		rm.stop = nil
	}
	rm.mu.Unlock()
	s.mu.Lock()
	gone := s.rooms[rm.name] == rm
	if gone {
		delete(s.rooms, rm.name)
	}
	s.mu.Unlock()
	if gone && s.hub != nil {
		s.hub.setLive(rm.name, "", "", "", 0, false)
	}
	for sub := range subs {
		// Each viewer on its own: a stuck one can't hold up the rest
		go func(sub *subscriber) {
			sub.c.send(message{Type: "ended"})
			_ = sub.pc.Close()
		}(sub)
	}
	if pub != nil && pub != only {
		_ = pub.Close()
	}
	if rm.onViewers != nil && len(subs) > 0 {
		rm.onViewers()
	}
	log.Printf("[%s] ended", rm.name)
}

// endStreamsOf ends uid's streams through the server (banned, kicked, no longer allowed to stream): its stream
// socket is apart from its session, so closing the session alone left them broadcasting. dev: only that device's
// streams (and those whose device isn't known), "" all of them; comm: only that community's, 0 any; calls: their
// calls' sound too. The server's TV and P2P streams (p2p.go) aren't touched. No lock held.
func (s *server) endStreamsOf(uid, dev string, comm int64, calls bool) {
	if uid == "" {
		return
	}
	s.mu.Lock()
	var rms []*room
	for name, rm := range s.rooms {
		if rm.local || name == tvRoom || strings.HasPrefix(name, tvRoomPrefix) || (name != uid && !strings.HasPrefix(name, uid+":")) {
			continue
		}
		if isCallRoom(name) && !calls {
			continue
		}
		rms = append(rms, rm)
	}
	s.mu.Unlock()
	for _, rm := range rms {
		if (dev != "" || comm != 0) && !isCallRoom(rm.name) && s.hub != nil {
			// The live entry says which device streams it, and where (h.mu taken on its own, never with s.mu)
			s.hub.mu.Lock()
			ls, ok := s.hub.live[rm.name]
			s.hub.mu.Unlock()
			if dev != "" && (!ok || (ls.Dev != "" && ls.Dev != dev)) {
				continue // not live (yet), or another device's
			}
			if comm != 0 && ok && ls.Comm != comm {
				continue // streaming in another community
			}
		}
		rm.mu.Lock()
		pc := rm.pubConn
		rm.mu.Unlock()
		s.endRoom(rm, nil)
		if pc != nil {
			go pc.send(message{Type: "ended"}) // the app stops sending its picture
		}
	}
}

func (s *server) newPC(c *conn) (*webrtc.PeerConnection, error) {
	pc, err := s.webrtcAPI().NewPeerConnection(webrtc.Configuration{ICEServers: s.ice})
	if err != nil {
		return nil, err
	}
	pc.OnICECandidate(func(cand *webrtc.ICECandidate) {
		if cand == nil {
			return
		}
		ci := cand.ToJSON()
		c.send(message{Type: "candidate", Candidate: ci.Candidate, Mid: ci.SDPMid, MLine: ci.SDPMLineIndex})
	})
	return pc, nil
}

func (s *server) publish(rm *room, c *conn, offer string) (*webrtc.PeerConnection, error) {
	pc, err := s.newPC(c)
	if err != nil {
		return nil, err
	}
	pc.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		if remote.RID() != "" && remote.Kind() == webrtc.RTPCodecTypeVideo {
			rm.readLayer(remote, pc)
			return
		}
		codec := remote.Codec().RTPCodecCapability
		rm.mu.Lock()
		// A streamer coming back feeds the track its viewers already have
		f := rm.claimFeed(remote.Kind(), codec, pc)
		var subs []*subscriber
		if f == nil {
			if len(rm.tracks) >= maxStreamTracks {
				rm.mu.Unlock()
				return
			}
			local, err := webrtc.NewTrackLocalStaticRTP(codec, remote.ID(), "spectre")
			if err != nil {
				rm.mu.Unlock()
				log.Printf("[%s] track: %v", rm.name, err)
				return
			}
			f = &feed{local: local, kind: remote.Kind(), codec: codec}
			f.owner.Store(pc)
			rm.feeds = append(rm.feeds, f)
			rm.tracks = append(rm.tracks, local)
			subs = make([]*subscriber, 0, len(rm.subs))
			for sub := range rm.subs {
				subs = append(subs, sub)
			}
		}
		if remote.Kind() == webrtc.RTPCodecTypeVideo {
			rm.ssrcs = append(rm.ssrcs, remote.SSRC())
		}
		rm.mu.Unlock()
		log.Printf("[%s] %s track %s", rm.name, remote.Kind(), codec.MimeType)
		for _, sub := range subs {
			// Like the tracks a viewer gets when joining: its key frame requests go on to the streamer
			if sender, err := sub.pc.AddTrack(f.local); err == nil {
				go rm.forwardRTCP(sub, sender)
				go rm.offerTo(sub) // a viewer that's slow to take it doesn't hold up the stream
			}
		}
		var lastErr time.Time
		readRTP(remote, func(p *rtp.Packet) bool {
			n := int64(p.MarshalSize())
			rm.bytes.Add(n)
			statStreamIn.Add(n)
			if f.owner.Load() != pc {
				return false // a newer connection of the streamer feeds it now
			}
			// One viewer's error isn't everyone's: keep forwarding
			if err := f.write(pc, p); err != nil && !errors.Is(err, io.ErrClosedPipe) && time.Since(lastErr) > 10*time.Second {
				lastErr = time.Now()
				log.Printf("[%s] forward: %v", rm.name, err)
			}
			return true
		})
	})
	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		switch st {
		case webrtc.PeerConnectionStateFailed:
			s.losePublisher(rm, pc, true) // the network: it may come back
		case webrtc.PeerConnectionStateClosed:
			// The app closed it (DTLS close_notify): a stop on purpose ends the room when its close frame comes; an
			// app that went away without one comes back or the grace ends it (our own Close of a detached
			// publisher changes nothing)
			s.losePublisher(rm, pc, false)
		}
	})
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		_ = pc.Close()
		return nil, err
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		_ = pc.Close()
		return nil, err
	}
	if err := pc.SetLocalDescription(answer); err != nil {
		_ = pc.Close()
		return nil, err
	}
	rm.mu.Lock()
	if rm.ended {
		rm.mu.Unlock()
		_ = pc.Close()
		return nil, errors.New("the stream ended")
	}
	rm.publisher = pc
	rm.pubConn = c
	rm.mu.Unlock()
	c.send(message{Type: "answer", SDP: pc.LocalDescription().SDP})
	log.Printf("[%s] streamer in", rm.name)
	return pc, nil
}

// sameWatcher: [o] is the same person's watch from the same device as (uid, dev), which a new one replaces (one
// watch per person and device; an app that doesn't name its device has one per person).
func sameWatcher(o *subscriber, uid, dev string) bool {
	return uid != "" && o.uid == uid && (dev == "" || o.dev == "" || o.dev == dev)
}

// subscribe makes [uid]'s viewer of the room. Its own earlier watch from the same device (a connection that
// dropped and is still open here, for up to 75 s) is replaced. A viewer that comes before the streamer's first
// track (the stream is announced at the publish) waits in the room and is offered the tracks as they come.
func (s *server) subscribe(rm *room, c *conn, uid, dev string) (*subscriber, error) {
	rm.mu.Lock()
	n := 0
	for o := range rm.subs {
		if !sameWatcher(o, uid, dev) {
			n++
		}
	}
	if n >= s.cfg.maxSubs {
		rm.mu.Unlock()
		return nil, errors.New("this stream has as many viewers as it may")
	}
	tracks := append([]*webrtc.TrackLocalStaticRTP(nil), rm.tracks...)
	sim := rm.sim
	rm.mu.Unlock()
	pc, err := s.newPC(c)
	if err != nil {
		return nil, err
	}
	sub := &subscriber{pc: pc, c: c, uid: uid, dev: dev, asked: "auto"}
	for _, t := range tracks {
		sender, err := pc.AddTrack(t)
		if err != nil {
			_ = pc.Close()
			return nil, err
		}
		go rm.forwardRTCP(sub, sender)
	}
	if sim != nil {
		if err := rm.addSwitcher(sub, sim); err != nil {
			_ = pc.Close()
			return nil, err
		}
	}
	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		if st == webrtc.PeerConnectionStateConnected {
			rm.keyFrame()
		}
		if st == webrtc.PeerConnectionStateFailed || st == webrtc.PeerConnectionStateClosed {
			rm.removeSub(sub)
		}
		if st == webrtc.PeerConnectionStateFailed {
			// Its socket goes too: the app watches again on a new one instead of waiting on a dead connection
			go func() { _ = c.ws.Close() }()
		}
	})
	if subscribeGap != nil {
		subscribeGap(rm)
	}
	// The room may have ended meanwhile (its streamer left): not joined to a dead room
	rm.mu.Lock()
	if rm.ended {
		rm.mu.Unlock()
		_ = pc.Close()
		return nil, errors.New("the stream ended")
	}
	// Tracks (or the first simulcast layer) that came while this viewer was being made weren't given to it by
	// OnTrack/readLayer (it wasn't among the viewers yet): it takes them here, once
	var late []*webrtc.TrackLocalStaticRTP
	for _, t := range rm.tracks {
		if !slices.Contains(tracks, t) {
			late = append(late, t)
		}
	}
	var lateSim *simulcast
	if sim == nil {
		lateSim = rm.sim
	}
	var replaced []*subscriber
	for o := range rm.subs {
		if sameWatcher(o, uid, dev) {
			replaced = append(replaced, o)
			delete(rm.subs, o)
		}
	}
	rm.subs[sub] = true
	n = len(rm.subs)
	roomSim := rm.sim
	rm.mu.Unlock()
	if rm.onViewers != nil {
		rm.onViewers()
	}
	for _, o := range replaced {
		rm.dropReplaced(o, roomSim)
	}
	for _, t := range late {
		if sender, err := pc.AddTrack(t); err == nil {
			go rm.forwardRTCP(sub, sender)
		}
	}
	if lateSim != nil {
		_ = rm.addSwitcher(sub, lateSim)
	}
	if len(tracks) == 0 && len(late) == 0 && sim == nil && lateSim == nil {
		// Nothing to offer yet: an offer without media has no ICE in it, and the viewer's answer would be refused.
		// OnTrack / readLayer give it the tracks (it's in rm.subs now) and offer them
		log.Printf("[%s] viewer in (%d), waiting for the stream's first frame", rm.name, n)
		return sub, nil
	}
	log.Printf("[%s] viewer in (%d)", rm.name, n)
	rm.offerTo(sub)
	return sub, nil
}

// dropReplaced ends a viewer that a newer watch of the same person and device replaced (already out of rm.subs).
func (rm *room) dropReplaced(o *subscriber, sim *simulcast) {
	if sim != nil {
		sim.mu.Lock()
		delete(sim.viewers, o)
		sim.mu.Unlock()
	}
	log.Printf("[%s] viewer %s replaced by its new watch", rm.name, o.uid)
	go func() {
		// Told, in case it's still there (not "already watching": an app would subscribe again on that)
		o.c.send(message{Type: "error", Message: "you're watching this stream on another connection now"})
		_ = o.pc.Close()
		_ = o.c.ws.Close()
	}()
}

// switchGiveUp: a layer switch whose key frame hasn't come in this long goes to a smaller layer (or stays).
var switchGiveUp = 2500 * time.Millisecond

// viewerConnectWait: a viewer must be connected this long after its first offer, else it's let go.
const viewerConnectWait = 30 * time.Second

// subscribeGap: tests run it while a viewer is being made (a track arriving just then).
var subscribeGap func(*room)

// offerTo sends a viewer a (new) offer, or remembers to once the one out is answered.
func (rm *room) offerTo(sub *subscriber) {
	sub.mu.Lock()
	if sub.pending {
		sub.again = true
		sub.mu.Unlock()
		return
	}
	sub.pending = true
	sub.mu.Unlock()
	if sub.offered.CompareAndSwap(false, true) {
		// A viewer that never connects doesn't keep its connection (and ports) for ever
		time.AfterFunc(viewerConnectWait, func() {
			if sub.pc.ConnectionState() != webrtc.PeerConnectionStateConnected {
				rm.removeSub(sub)
				_ = sub.pc.Close()
			}
		})
	}
	offer, err := sub.pc.CreateOffer(nil)
	if err == nil {
		err = sub.pc.SetLocalDescription(offer)
	}
	if err != nil {
		log.Printf("[%s] offer: %v", rm.name, err)
		// Not stuck waiting for an answer that will never come
		sub.mu.Lock()
		sub.pending = false
		sub.mu.Unlock()
		return
	}
	sub.c.send(message{Type: "offer", SDP: sub.pc.LocalDescription().SDP})
}

// forwardRTCP passes a viewer's key frame requests on to the streamer and keeps what its reports say about the
// link (loss, bandwidth, NACKs) for the layer choice.
func (rm *room) forwardRTCP(sub *subscriber, sender *webrtc.RTPSender) {
	for {
		pkts, _, err := sender.ReadRTCP()
		if err != nil {
			return
		}
		for _, p := range pkts {
			switch p := p.(type) {
			case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
				rm.keyFrameFor(sub)
			case *rtcp.ReceiverReport:
				if sub.sw.Load() != nil {
					for _, r := range p.Reports {
						sub.linkMu.Lock()
						sub.link.lossPct = float64(r.FractionLost) * 100 / 256
						sub.linkMu.Unlock()
					}
				}
			case *rtcp.ReceiverEstimatedMaximumBitrate:
				if sub.sw.Load() != nil {
					sub.linkMu.Lock()
					sub.link.rembKbps = int(p.Bitrate / 1000)
					sub.linkMu.Unlock()
				}
			case *rtcp.TransportLayerNack:
				if sw := sub.sw.Load(); sw != nil {
					// Only what the viewer's link lost: a packet the streamer's upload lost never reached us
					n := 0
					for _, pair := range p.Nacks {
						for _, seq := range pair.PacketList() {
							if sw.wasSent(seq) {
								n++
							}
						}
					}
					sub.linkMu.Lock()
					sub.link.nacks += n
					sub.linkMu.Unlock()
				}
			}
		}
	}
}

// keyFrameFor asks the streamer for a key frame where [sub] needs one: its layer, or the whole picture.
func (rm *room) keyFrameFor(sub *subscriber) {
	if sw := sub.sw.Load(); sub != nil && sw != nil {
		cur, want := sw.current()
		if want != "" && want != cur {
			cur = want
		}
		if l := rm.layerOf(cur); l != nil {
			rm.keyFrameOn(l.ssrc)
			return
		}
	}
	rm.keyFrame()
}

func (rm *room) keyFrame() {
	rm.mu.Lock()
	pub := rm.publisher
	ssrcs := append([]webrtc.SSRC(nil), rm.ssrcs...)
	// Many viewers joining at once each ask for one: the streamer's encoder gets one key frame for all
	if time.Since(rm.lastKey) < 500*time.Millisecond {
		rm.mu.Unlock()
		return
	}
	rm.lastKey = time.Now()
	rm.mu.Unlock()
	if pub == nil {
		return
	}
	for _, ssrc := range ssrcs {
		_ = pub.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: uint32(ssrc)}})
	}
}

// keyFrameOn asks the streamer for a key frame of one layer (at most twice a second per layer).
func (rm *room) keyFrameOn(ssrc webrtc.SSRC) {
	rm.mu.Lock()
	pub := rm.publisher
	if time.Since(rm.keyAt[ssrc]) < 500*time.Millisecond {
		rm.mu.Unlock()
		return
	}
	rm.keyAt[ssrc] = time.Now()
	rm.mu.Unlock()
	if pub != nil {
		_ = pub.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: uint32(ssrc)}})
	}
}

// ====== Simulcast in the room ======

// layerOf: the room's layer [rid] (nil without simulcast or that layer).
func (rm *room) layerOf(rid string) *layer {
	rm.mu.Lock()
	sim := rm.sim
	rm.mu.Unlock()
	if sim == nil {
		return nil
	}
	sim.mu.RLock()
	defer sim.mu.RUnlock()
	return sim.layers[rid]
}

// readLayer takes one layer of a simulcast streamer: the first one makes the room layered (every viewer gets its
// own switched track), then its packets go to each viewer's switcher.
func (rm *room) readLayer(remote *webrtc.TrackRemote, pc *webrtc.PeerConnection) {
	rid := remote.RID()
	rm.mu.Lock()
	if rm.ended {
		// A layer of a room that already ended: nothing to forward it to (and no auto loop to start, it would
		// never stop)
		rm.mu.Unlock()
		return
	}
	sim := rm.sim
	first := sim == nil
	if first {
		sim = &simulcast{codec: remote.Codec().RTPCodecCapability, id: remote.ID(), layers: map[string]*layer{}, viewers: map[*subscriber]*switcher{}}
		rm.sim = sim
	}
	sim.mu.Lock()
	if sim.layers[rid] == nil && len(sim.layers) >= maxStreamTracks {
		sim.mu.Unlock()
		rm.mu.Unlock()
		return
	}
	if !first && !strings.EqualFold(sim.codec.MimeType, remote.Codec().MimeType) {
		// A streamer that came back with another codec: its viewers' tracks can't take it
		sim.mu.Unlock()
		rm.mu.Unlock()
		log.Printf("[%s] layer %q in %s, the room's picture is %s: not forwarded", rm.name, rid, remote.Codec().MimeType, sim.codec.MimeType)
		return
	}
	// The first layer of a streamer that came back: every viewer joins its layer again at a key frame, the
	// numbers carried on
	back := !first && rm.simOwner != pc
	rm.simOwner = pc
	l := &layer{rid: rid, ssrc: remote.SSRC()}
	l.last.Store(time.Now().UnixNano())
	sim.layers[rid] = l
	if back {
		for _, sw := range sim.viewers {
			sw.resume()
		}
	}
	sim.mu.Unlock()
	rm.ssrcs = append(rm.ssrcs, remote.SSRC())
	subs := make([]*subscriber, 0, len(rm.subs))
	for sub := range rm.subs {
		subs = append(subs, sub)
	}
	stop := rm.stop
	rm.mu.Unlock()
	log.Printf("[%s] video layer %q %s", rm.name, rid, remote.Codec().MimeType)
	if first {
		for _, sub := range subs {
			if err := rm.addSwitcher(sub, sim); err == nil {
				go rm.offerTo(sub)
			}
		}
		go rm.autoLoop(sim, stop)
	} else {
		// Viewers that waited for this layer (asked before it came) get it at its first key frame
		for _, sub := range subs {
			rm.tellLayer(sub, false)
		}
	}
	readRTP(remote, func(p *rtp.Packet) bool {
		now := time.Now()
		l.bytes.Add(int64(len(p.Payload) + 12))
		rm.bytes.Add(int64(len(p.Payload) + 12))
		statStreamIn.Add(int64(len(p.Payload) + 12))
		l.last.Store(now.UnixNano())
		sim.mu.RLock()
		if sim.layers[rid] != l {
			sim.mu.RUnlock()
			return false // the streamer's newer connection sends this layer now
		}
		views := make([]*subscriber, 0, len(sim.viewers))
		for sub := range sim.viewers {
			views = append(views, sub)
		}
		sim.mu.RUnlock()
		for i, sub := range views {
			pkt := p
			if i < len(views)-1 {
				cp := *p
				pkt = &cp
			}
			if sub.sw.Load().push(rid, pkt) {
				rm.tellLayer(sub, true)
			}
		}
		return true
	})
}

// addSwitcher gives a viewer its own video track, fed by one layer at a time.
func (rm *room) addSwitcher(sub *subscriber, sim *simulcast) error {
	track, err := webrtc.NewTrackLocalStaticRTP(sim.codec, sim.id, "spectre")
	if err != nil {
		return err
	}
	sender, err := sub.pc.AddTrack(track)
	if err != nil {
		return err
	}
	sw := newSwitcher(track, sim.codec.MimeType)
	sub.sw.Store(sw)
	go rm.forwardRTCP(sub, sender)
	sim.mu.Lock()
	sim.viewers[sub] = sw
	sim.mu.Unlock()
	rm.chooseLayer(sub, sub.wanted())
	return nil
}

// chooseLayer applies a viewer's request: a rid (the nearest sending one), or auto (the best, then the rule).
func (rm *room) chooseLayer(sub *subscriber, q string) {
	rm.mu.Lock()
	sim := rm.sim
	rm.mu.Unlock()
	sub.linkMu.Lock()
	sub.asked = q
	if q == "auto" {
		sub.pick = picker{}
	}
	sub.linkMu.Unlock()
	sw := sub.sw.Load()
	if sim == nil || sw == nil {
		return
	}
	// Auto starts from the best layer and steps down when the link can't take it
	now := time.Now()
	want := "h"
	if q != "auto" {
		want = q
	}
	rm.switchTo(sub, sim.nearest(want, now))
}

// switchTo makes a viewer's switcher move to [rid] (a key frame of it is asked of the streamer).
func (rm *room) switchTo(sub *subscriber, rid string) {
	sw := sub.sw.Load()
	if rid == "" || sw == nil {
		return
	}
	if sw.choose(rid) {
		if l := rm.layerOf(rid); l != nil {
			rm.keyFrameOn(l.ssrc)
		}
	}
	rm.tellLayer(sub, false)
}

// tellLayer sends the viewer its layer status (the layer, what it asked, the layers there are) when it changed
// ([force]: even if not).
func (rm *room) tellLayer(sub *subscriber, force bool) {
	rm.mu.Lock()
	sim := rm.sim
	rm.mu.Unlock()
	sw := sub.sw.Load()
	if sim == nil || sw == nil {
		return
	}
	cur, _ := sw.current()
	rids := sim.rids()
	sub.linkMu.Lock()
	asked := sub.asked
	// The layers there are count too: a viewer that came before all of them is told when the others arrive
	key := cur + "/" + asked + "/" + strings.Join(rids, ",")
	changed := sub.sent != key
	sub.sent = key
	sub.linkMu.Unlock()
	if !changed && !force {
		return
	}
	sub.c.send(message{Type: "layer", Layer: cur, Q: asked, Layers: rids})
}

// autoLoop, once a second: measures each layer's rate and moves the auto viewers by what their links say.
func (rm *room) autoLoop(sim *simulcast, stop chan struct{}) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	last := time.Now()
	for {
		select {
		case <-stop:
			return
		case now := <-t.C:
			rm.autoTick(sim, now, now.Sub(last).Seconds())
			last = now
		}
	}
}

// autoTick: one second of autoLoop (dt: the seconds since the last).
func (rm *room) autoTick(sim *simulcast, now time.Time, dt float64) {
	var infos []layerInfo
	for _, l := range sim.ordered() {
		b := l.bytes.Swap(0)
		if dt > 0 {
			k := int64(float64(b) * 8 / 1000 / dt)
			old := l.kbps.Load()
			if old > 0 {
				k = (old + k) / 2
			}
			l.kbps.Store(k)
		}
		if l.alive(now) {
			infos = append(infos, layerInfo{rid: l.rid, kbps: int(l.kbps.Load())})
		}
	}
	sim.mu.RLock()
	views := make([]*subscriber, 0, len(sim.viewers))
	for sub := range sim.viewers {
		views = append(views, sub)
	}
	sim.mu.RUnlock()
	for _, sub := range views {
		sw := sub.sw.Load()
		up := sw.upstreamLoss()
		sub.linkMu.Lock()
		s := sub.link
		asked := sub.asked
		sub.link.nacks = 0
		sub.linkMu.Unlock()
		// The viewer's reports count the streamer's own losses too (gaps the server passed on): only the rest is its link's
		s.lossPct = max(0, s.lossPct-up)
		if asked != "auto" {
			// A layer asked for that wasn't sending yet: taken as soon as it is
			if cur, _ := sw.current(); cur != asked {
				rm.switchTo(sub, sim.nearest(asked, now))
			}
			continue
		}
		cur, want := sw.current()
		if want != "" && want != cur {
			if sim.sending(want, now) {
				wait := sw.pendingFor(now)
				if wait < switchGiveUp {
					// On its way: asked again (the key frame may have been lost on the streamer's upload)
					if l := rm.layerOf(want); l != nil && wait > time.Second {
						rm.keyFrameOn(l.ssrc)
					}
					continue
				}
				// Its key frame isn't coming through (that layer too much for the streamer's upload): a smaller one,
				// so a viewer with nothing yet gets a picture instead of waiting
				if lower := sim.below(want, now); lower != "" && (cur == "" || !sim.sending(cur, now)) {
					log.Printf("[%s] viewer %s: no key frame of %s in %s, taking %s", rm.name, sub.uid, want, wait.Round(time.Millisecond), lower)
					rm.switchTo(sub, lower)
				} else if cur != "" && sim.sending(cur, now) {
					rm.switchTo(sub, cur)
				}
				continue
			}
			// The layer it waits for stopped (the encoder dropped it, short of bandwidth or CPU) before its key
			// frame came: back to what is sending, or a viewer that has nothing yet would stay black for good
			target := cur
			if !sim.sending(cur, now) {
				target = sim.nearest(want, now)
			}
			rm.switchTo(sub, target)
			continue
		}
		sub.linkMu.Lock()
		next := sub.pick.step(cur, infos, s, now)
		sub.linkMu.Unlock()
		if next != cur {
			log.Printf("[%s] viewer %s: layer %s → %s (loss %.0f%%, est %d kbit/s, nacks %d)", rm.name, sub.uid, cur, next, s.lossPct, s.rembKbps, s.nacks)
			rm.switchTo(sub, next)
		}
	}
}

func (rm *room) removeSub(sub *subscriber) {
	rm.mu.Lock()
	_, was := rm.subs[sub]
	delete(rm.subs, sub)
	n := len(rm.subs)
	sim := rm.sim
	rm.mu.Unlock()
	if sim != nil {
		sim.mu.Lock()
		delete(sim.viewers, sub)
		sim.mu.Unlock()
	}
	if was {
		_ = sub.pc.Close()
		log.Printf("[%s] viewer out (%d)", rm.name, n)
		if rm.onViewers != nil {
			rm.onViewers()
		}
	}
}

// rtpReader is what readRTP reads: a pion TrackRemote.
type rtpReader interface {
	Read(b []byte) (int, interceptor.Attributes, error)
}

// readRTP hands each packet of [r] to [handle] until a read fails or handle returns false. Like voice.go, it reads
// into one buffer and unmarshals into one packet, instead of ReadRTP's buffer and packet per call (thousands a
// second per streamer). The packet is only good until handle returns: WriteRTP marshals per binding before it
// returns and the simulcast sent log keeps numbers only, so nothing holds on to it. A packet that doesn't parse is
// skipped.
func readRTP(r rtpReader, handle func(p *rtp.Packet) bool) {
	buf := make([]byte, 1500)
	var p rtp.Packet
	for {
		n, _, err := r.Read(buf)
		if err != nil {
			return
		}
		if p.Unmarshal(buf[:n]) != nil {
			continue
		}
		if !handle(&p) {
			return
		}
	}
}

// A plain track of a room (the sound, or a picture without simulcast) and the publisher feeding it. A streamer that
// comes back feeds the same track: its sequence numbers go on from the last ones sent and its timestamps from the
// time that passed, so a viewer sees one stream with a gap, never a new one.
type feed struct {
	local *webrtc.TrackLocalStaticRTP
	kind  webrtc.RTPCodecType
	codec webrtc.RTPCodecCapability
	owner atomic.Pointer[webrtc.PeerConnection]

	mu      sync.Mutex
	src     *webrtc.PeerConnection // whose numbers the offsets are for
	started bool
	lastSeq uint16
	lastTS  uint32
	lastAt  time.Time
	seqOff  uint16
	tsOff   uint32
}

// claimFeed gives pc a track of that kind and codec whose publisher is gone (nil: none); rm.mu held.
func (rm *room) claimFeed(kind webrtc.RTPCodecType, codec webrtc.RTPCodecCapability, pc *webrtc.PeerConnection) *feed {
	for _, f := range rm.feeds {
		if f.kind != kind || !strings.EqualFold(f.codec.MimeType, codec.MimeType) || f.codec.ClockRate != codec.ClockRate || f.codec.Channels != codec.Channels {
			continue
		}
		if o := f.owner.Load(); o != pc && o != rm.publisher {
			f.owner.Store(pc)
			return f
		}
	}
	return nil
}

// write sends src's packet on, renumbered when src isn't the publisher the track had.
func (f *feed) write(src *webrtc.PeerConnection, p *rtp.Packet) error {
	f.mu.Lock()
	now := time.Now()
	if f.src != src {
		if f.started {
			gap := uint32(now.Sub(f.lastAt).Seconds() * float64(f.codec.ClockRate))
			f.seqOff = f.lastSeq + 1 - p.SequenceNumber
			f.tsOff = f.lastTS + max(gap, 1) - p.Timestamp
		}
		f.src = src
	}
	p.SequenceNumber += f.seqOff
	p.Timestamp += f.tsOff
	if !f.started || int16(p.SequenceNumber-f.lastSeq) > 0 {
		f.lastSeq = p.SequenceNumber
	}
	if !f.started || int32(p.Timestamp-f.lastTS) > 0 {
		f.lastTS = p.Timestamp
	}
	f.lastAt = now
	f.started = true
	f.mu.Unlock()
	return f.local.WriteRTP(p)
}

// Limits on the streams' signalling: messages a second (and a burst), tracks a stream may have.
const (
	streamRate      = 20
	streamBurst     = 60
	maxStreamTracks = 4
)

// streamConns: /streams connections per person.
var streamConns = &connCount{max: 8}

type connCount struct {
	mu  sync.Mutex
	max int
	n   map[string]int
}

func (c *connCount) take(uid string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == nil {
		c.n = map[string]int{}
	}
	if c.n[uid] >= c.max {
		return false
	}
	c.n[uid]++
	return true
}

func (c *connCount) give(uid string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n[uid] <= 1 {
		delete(c.n, uid)
	} else {
		c.n[uid]--
	}
}
