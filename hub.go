package main

// The voice server's own connection: one WebSocket per app (GET /v1/ws), JSON messages with a "t" field.
//
//	-> {"t":"challenge","n":…}
//	<- {"t":"hello","pub":…,"sig":…,"name":…,"client":"android/1.2.0","password":…}
//	-> {"t":"welcome","sid":…,"uid":…,"token":…,"role":…,"server":{…},"channels":[…],"members":[…]}
//	-> or {"t":"error","op":"hello","why":…,"message":…}: why is bad, auth, bot, name, password, banned, many, full,
//	   or rate (too many first-time identities from one address lately: 30 an hour; invites, the server's
//	   password, staff, bots and anyone seen here before don't count)
//
// After that, both ways (see the handlers below): join, say/history/dms/edit/unsay, relay, poke, state, name,
// ch-save/ch-del/move (admins), rtc/ice (voice, voice.go). The server sends channel/channel-del,
// member/member-left, talk, msg, history, dms, poke, rtc/ice and error. Bots (bots.go, docs/BOTS.md) use the same
// connection with their own keys.

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/crypto/bcrypt"
	"log"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

const (
	maxText     = 4000
	maxName     = 32
	historyPage = 50
	sessQueue   = 512
)

// Vars so tests can change them.
var (
	sessRatePerSec float64 = 40
	sessRateBurst  float64 = 200
	helloTimeout           = 15 * time.Second
	// One person's connections at once (a PC, a phone, a tablet); admins aren't counted
	maxSessionsPerUID = 3
	// The "dms" list a session may ask for: two a second, bursts of five
	dmsRate, dmsBurst = 2.0, 5.0
)

type session struct {
	// relay budget (bytes it may still pass on to others; only its own read loop touches these)
	relayLeft float64
	relayAt   time.Time
	sid       int
	uid       string
	name      string
	role      role    // the simple role in its community (for the apps that show only that)
	roles     []int64 // its roles in its community
	client    string
	comm      int64  // the space it's in (spaceID once past the hello; 0 before)
	base      string // how the app reached the server (https://sfu.example.com), for links
	ch        int64
	mic       bool // muted microphone
	snd       bool // muted sound (deafened)
	away      bool
	talk      bool
	ws        *websocket.Conn
	out       chan []byte
	done      chan struct{}
	once      sync.Once
	voice     *voicePeer
	// Whisper: while on, the voice goes only to these sessions and channels (not to one's own channel)
	whisperTo  []int
	whisperCh  []int64
	whispering bool
	nonce      string // the app's own (the server signs it: license.go)
	awayMsg    string
	rtt, loss  int   // the app's own measure of its connection (ms, % lost)
	since      int64 // connected at (ms)
	vmuted     bool  // a moderator silenced the voice
	talker     bool  // may talk in a moderated channel
	bot        bool  // a bot: the music bot, or a registered one (api)
	api        bool  // a registered bot (bots.go): someone else's program, with its own key
	tokens     float64
	refill     time.Time
	passTries  []time.Time // channel password attempts (its own read loop only)
	dev        string      // the device it came from (optional; the app's own random id)
	vTokens    float64     // voice changes it may still make now (its read loop only)
	vRefill    time.Time
	sTokens    float64 // chat searches it may still make now (search.go; its read loop only)
	sRefill    time.Time
	// End-to-end encryption (e2e.go; its read loop only): budgets, and whether it published its device's key (an
	// app that can encrypt never sends a private message in plaintext)
	e2eSay, e2eKeys, e2ePub bucket
	e2e                     bool
	drops                   int
	people                  bucket // the member list, read markers, blocks (people.go; its read loop only)
	dmsB                    bucket // the private conversations list ("dms"; its read loop only)
	small                   bucket // name, state, event-rsvp (limits.go; its read loop only)
	cfMkdir                 bucket // new channel-file folders (chfiles.go; its read loop only)
	// A member update held back by the small budget is on its way (state; h.mu held)
	memberPending bool
}

type member struct {
	SID    int     `json:"sid"`
	UID    string  `json:"uid"`
	Name   string  `json:"name"`
	Ch     int64   `json:"ch"`
	Role   role    `json:"role,omitempty"`
	Roles  []int64 `json:"roles,omitempty"`
	Client string  `json:"client,omitempty"`
	Mic    bool    `json:"mic,omitempty"`
	Snd    bool    `json:"snd,omitempty"`
	Away   bool    `json:"away,omitempty"`
	Talk   bool    `json:"talk,omitempty"`
	Whisp  bool    `json:"whisper,omitempty"`
	AwayM  string  `json:"awayMsg,omitempty"`
	RTT    int     `json:"rtt,omitempty"`
	Loss   int     `json:"loss,omitempty"`
	Since  int64   `json:"since,omitempty"`
	VMuted bool    `json:"vmuted,omitempty"`
	Talker bool    `json:"talker,omitempty"`
	Bot    bool    `json:"bot,omitempty"`
}

// A stream on the server now (streams.go), told to everyone so the apps show who's live.
type liveStream struct {
	Room  string `json:"room"`
	UID   string `json:"uid"`
	Title string `json:"title,omitempty"`
	Since int64  `json:"since"`
	Comm  int64  `json:"comm,omitempty"` // only that community is told (and may watch)
	// "p2p": the streamer's app sends it to each viewer itself (p2p.go), asked through its session SID; else the SFU
	Mode string `json:"mode,omitempty"`
	SID  int    `json:"sid,omitempty"`
	// The streamer's voice channel: only those in it may watch (watchch.go); told again when the streamer moves
	Ch int64 `json:"ch,omitempty"`
	// An SFU stream: the device it's sent from (its publish's "dev"), so the channel is that session's, not the
	// lowest of the person's (a phone left in the lobby put a PC's stream there); "" an app that doesn't say
	Dev string `json:"-"`
}

// What the state op can change (to tell whether it did); h.mu held.
type stateSnap struct {
	mic, snd, away, talk bool
	awayMsg              string
	rtt, loss            int
}

func (ss *session) stateNow() stateSnap {
	return stateSnap{ss.mic, ss.snd, ss.away, ss.talk, ss.awayMsg, ss.rtt, ss.loss}
}

func (ss *session) member() member {
	return member{SID: ss.sid, UID: ss.uid, Name: ss.name, Ch: ss.ch, Role: ss.role, Roles: ss.roles, Client: ss.client, Mic: ss.mic, Snd: ss.snd, Away: ss.away, Talk: ss.talk, Whisp: ss.whispering,
		AwayM: ss.awayMsg, RTT: ss.rtt, Loss: ss.loss, Since: ss.since, VMuted: ss.vmuted, Talker: ss.talker, Bot: ss.bot}
}

func (ss *session) close() {
	ss.once.Do(func() {
		close(ss.done)
		if ss.ws != nil {
			_ = ss.ws.Close()
		}
	})
}

// send queues v for the session's writer; one too far behind is let go.
func (ss *session) send(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	ss.queue(data)
}

func (ss *session) queue(data []byte) {
	select {
	case <-ss.done:
		return
	default:
	}
	select {
	case ss.out <- data:
	default:
		log.Printf("session %d (%s) falls behind, let go", ss.sid, ss.uid)
		ss.close()
	}
}

func (ss *session) writer() {
	t := time.NewTicker(25 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ss.done:
			return
		case data := <-ss.out:
			_ = ss.ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := ss.ws.WriteMessage(websocket.TextMessage, data); err != nil {
				ss.close()
				return
			}
		case <-t.C:
			if err := ss.ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)); err != nil {
				ss.close()
				return
			}
		}
	}
}

func (ss *session) allow() bool {
	now := time.Now()
	rate, burst := sessRatePerSec, sessRateBurst
	if ss.api {
		rate, burst = botRatePerSec, botRateBurst // a program has no reason to be fast
	}
	if ss.refill.IsZero() {
		ss.tokens, ss.refill = burst, now
	}
	ss.tokens = min(burst, ss.tokens+now.Sub(ss.refill).Seconds()*rate)
	ss.refill = now
	if ss.tokens < 1 {
		ss.drops++
		return false
	}
	ss.tokens--
	return true
}

func (ss *session) refuse(op, why, msg string) {
	ss.send(map[string]any{"t": "error", "op": op, "why": why, "message": msg})
}

type hub struct {
	s        *server
	mu       sync.Mutex
	sessions map[int]*session
	chans    map[int64]*channel
	next     int
	live     map[string]liveStream
	acc      map[int64]*commAccess
	gate     ipGate
	tempNext int64                  // the last temporary channel's id (tempch.go)
	tempMade map[string][]time.Time // when each person made their last temporary channels (rate)
	tempPass map[string][]time.Time // when temp-edit last hashed a password for each person (rate)
	pokeAt   map[string]time.Time   // the last poke from one person to another ("from\x00to"), for pokeGap
	// Streams watched from the streamer's channel (watchch.go): when each person's last session went, and
	// whether a look at the channels is on its way
	leftAt        map[string]time.Time
	watchGrace    time.Duration
	followPending atomic.Bool
	// One ch-save or ch-del at a time: each lets go of mu for the database (and a password's hashing), and
	// mustn't undo the other. Taken before mu, never while holding it
	chanMu sync.Mutex
	// Each person's budget for chat lines kept (limits.go)
	chat chatLimiter
}

func newHub(s *server) (*hub, error) {
	h := &hub{s: s, sessions: map[int]*session{}, chans: map[int64]*channel{}, live: map[string]liveStream{}, acc: map[int64]*commAccess{}, tempMade: map[string][]time.Time{}, tempPass: map[string][]time.Time{}, pokeAt: map[string]time.Time{}, leftAt: map[string]time.Time{}, watchGrace: watchGrace}
	cs, err := s.store.channels()
	if err != nil {
		return nil, err
	}
	if err := s.store.migratePeople(); err != nil {
		return nil, err
	}
	for _, c := range cs {
		// Only the space's own: the channels of communities from before stay in the database, hidden (space.go)
		if c.Comm == spaceID {
			h.chans[c.ID] = c
		}
	}
	go h.tempLoop(tempTick)
	go h.tokenLoop(tokenRefresh)
	return h, nil
}

// tokenLoop gives every connected app a new token now and then: the one from the welcome runs out after
// tokenLife, and a socket kept up by pings never gets another welcome, so files, streams and the bus would stop
func (h *hub) tokenLoop(every time.Duration) {
	for range time.Tick(every) {
		h.mu.Lock()
		for _, ss := range h.sessions {
			if ss.bot && !ss.api {
				continue // the music bot lives in this process and has no use for one
			}
			ss.send(map[string]any{"t": "token", "token": h.s.makeToken(ss.uid)})
		}
		h.mu.Unlock()
	}
}

// broadcast sends v to every session that passes keep (nil: all); h.mu held.
func (h *hub) broadcast(v any, keep func(*session) bool) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	for _, ss := range h.sessions {
		if keep == nil || keep(ss) {
			ss.queue(data)
		}
	}
}

// toComm sends v to everyone in community comm; h.mu held.
func (h *hub) toComm(comm int64, v any) {
	h.broadcast(v, func(o *session) bool { return o.comm == comm })
}

// memberFrame is the "member" frame; its fields sit in the order the keys had as a map (sorted), so the bytes
// are the same, with no map to build per update.
type memberFrame struct {
	M member `json:"m"`
	T string `json:"t"`
}

// memberChanged tells ss's community about it; h.mu held.
func (h *hub) memberChanged(ss *session) {
	h.toComm(ss.comm, memberFrame{M: ss.member(), T: "member"})
	h.channelsChanged() // a channel may have changed: the streams watched follow (watchch.go)
}

// memberLater sends ss's member update once, a moment from now (what it is then), unless one is on its way already;
// h.mu held. For updates past the small budget (state): coalesced, never lost.
func (h *hub) memberLater(ss *session) {
	if ss.memberPending {
		return
	}
	ss.memberPending = true
	time.AfterFunc(time.Duration(float64(time.Second)/smallOpRate), func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		ss.memberPending = false
		if h.sessions[ss.sid] == ss {
			h.memberChanged(ss)
		}
	})
}

// defaultChannel is where a newcomer to comm lands; h.mu held.
func (h *hub) defaultChannel(comm int64) int64 {
	var first int64
	for _, c := range h.sortedChannels(comm) {
		if c.Kind != "" || c.Temp { // text and spacers: nobody lands in them; temporary ones aren't the server's
			continue
		}
		if c.Default {
			return c.ID
		}
		if first == 0 && c.pass == "" {
			first = c.ID
		}
	}
	return first
}

// landingFor: where o goes when it is taken out of channel from: the default channel, or nowhere (0) when that is
// the channel it leaves or one it is banned from (as in mayLandIn; its password and limit don't count, it's where
// newcomers land); h.mu held.
func (h *hub) landingFor(o *session, from int64) int64 {
	def := h.defaultChannel(o.comm)
	if def == 0 || def == from {
		return 0
	}
	if h.s.mods != nil && h.s.mods.channelBanned(o.uid, def) && !h.may(o, pChannelBan) {
		return 0
	}
	return def
}

func (h *hub) sortedChannels(comm int64) []*channel {
	out := make([]*channel, 0, len(h.chans))
	for _, c := range h.chans {
		if c.Comm == comm {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Parent != out[j].Parent {
			return out[i].Parent < out[j].Parent
		}
		if out[i].Pos != out[j].Pos {
			return out[i].Pos < out[j].Pos
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (h *hub) countIn(ch int64) int {
	n := 0
	for _, ss := range h.sessions {
		if ss.ch == ch {
			n++
		}
	}
	return n
}

// mayRead: a channel's chat is for its community; a locked one's only for who is in it (and who may pass locks).
func (h *hub) mayRead(ss *session, ch int64) bool {
	c := h.chans[ch]
	return c != nil && c.Comm == ss.comm && (c.pass == "" || ss.ch == ch || h.may(ss, pBypassLocks))
}

var upgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }, ReadBufferSize: 4096, WriteBufferSize: 4096}

func cleanName(n string) string {
	n = strings.Join(strings.Fields(n), " ")
	if utf8.RuneCountInString(n) > maxName {
		n = string([]rune(n)[:maxName])
	}
	return n
}

func (h *hub) handle(w http.ResponseWriter, r *http.Request) {
	// Unfinished handshakes and failed sign-ins per address: many idle sockets, or guessing the server's password,
	// get turned away before any work
	ip := requestIP(r)
	if !h.gate.begin(ip) {
		http.Error(w, "too many connections from your address; wait a little", http.StatusTooManyRequests)
		return
	}
	handshaking := true
	defer func() {
		if handshaking {
			h.gate.end(ip)
		}
	}()
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(64 << 10)
	nonce := make([]byte, 32)
	_, _ = rand.Read(nonce)
	_ = ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if ws.WriteJSON(map[string]any{"t": "challenge", "n": base64.StdEncoding.EncodeToString(nonce), "version": version}) != nil {
		_ = ws.Close()
		return
	}
	fail := func(why, msg string) {
		if why == "auth" || why == "password" || why == "bad" {
			h.gate.failed(ip)
		}
		_ = ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
		_ = ws.WriteJSON(map[string]any{"t": "error", "op": "hello", "why": why, "message": msg})
		_ = ws.Close()
	}
	_ = ws.SetReadDeadline(time.Now().Add(helloTimeout))
	var hello struct {
		T        string `json:"t"`
		Pub      string `json:"pub"`
		Sig      string `json:"sig"`
		Name     string `json:"name"`
		Client   string `json:"client"`
		Password string `json:"password"`
		Invite   string `json:"invite"` // an invite's code (optional): its channel, and the password skipped if it says so
		Nonce    string `json:"nonce"`
		V        int    `json:"v"`
		Dev      string `json:"dev"` // this device (optional): a new connection from it replaces its old one
		Ch       int64  `json:"ch"`  // the channel the app was in (optional): back there after a reconnect, if still allowed
	}
	if ws.ReadJSON(&hello) != nil || hello.T != "hello" {
		fail("bad", "say hello first")
		return
	}
	sig, _ := base64.StdEncoding.DecodeString(hello.Sig)
	// v2: signed for the host this request came to (Caddy keeps the Host header), so a signature made for another
	// server is refused here
	var uid string
	if hello.V >= 2 {
		uid, err = verifyIdentityV2(hello.Pub, r.Host, nonce, sig)
		if err != nil {
			err = errors.New("signature not for this server (" + hostOnly(r.Host) + ")")
		}
	} else {
		uid, err = verifyIdentity(hello.Pub, nonce, sig)
	}
	if err != nil {
		fail("auth", err.Error())
		return
	}
	name := cleanName(hello.Name)
	// A registered bot (bots.go): the name its manager gave it
	bot := h.s.store.botOf(uid)
	if bot != nil {
		if bot.Comm != spaceID {
			fail("bot", "this bot was registered in a community this server no longer has")
			return
		}
		name = bot.Name
	}
	if name == "" {
		fail("name", "choose a name")
		return
	}
	// Nothing is written for a visitor until the password and bans let them in. The password: the server's, or an
	// invite that skips it (invites.go), or let in that way before; the server's owners and admins never need it.
	// The role read again from the database: the role command may have changed it while the server runs
	rl := h.s.store.loadRole(uid)
	var inv *invite
	if hello.Invite != "" && bot == nil {
		if in, err := h.s.store.invite(hello.Invite); err == nil && in.Comm == spaceID && in.valid() {
			inv = in
		}
	}
	needPass := bot == nil && h.s.hasPassword() && !rl.atLeast(roleAdmin) && !h.s.store.admitted(uid)
	passOK := !needPass || h.s.passwordOK(hello.Password)
	if !passOK && (inv == nil || !inv.Bypass) {
		fail("password", "wrong server password")
		return
	}
	if h.s.mods.banned(uid, 0) || h.s.mods.banned(uid, spaceID) {
		fail("banned", "you are banned from this server")
		return
	}
	// Counted once it lets someone in: not for a member coming back with it (an app that sends it again on each
	// reconnect), unless it's what skips the password for them
	already := h.s.store.isMember(spaceID, uid)
	counted, admittedNow := false, false
	if inv != nil && (!already || !passOK) {
		// One that skipped the password lets them back without it later
		used, err := h.s.useInvite(inv.Code)
		if err != nil && !passOK {
			fail("password", "wrong server password")
			return
		}
		inv = used
		counted = inv != nil
		if inv != nil && inv.Bypass && !passOK {
			h.s.store.admit(uid, inv.Code)
			admittedNow = true // needPass: they weren't before
		}
	}
	// refund: refused after all (too many places, full), the use and the admission are given back, and a newcomer
	// isn't left a member (dropMember: no other session of theirs is in, which a sibling hello may have just made)
	refund := func(dropMember bool) {
		if counted {
			h.s.unuseInvite(inv.Code)
		}
		if admittedNow {
			h.s.store.unadmit(uid)
		}
		if dropMember && !already && bot == nil {
			_ = h.s.store.leave(spaceID, uid)
		}
	}
	// A key never seen here, let in by nothing but being able to connect (no invite, no server password, not
	// staff, not a bot): a few such first-time identities an hour per address, so a script can't mint unlimited
	// users, members and member-list entries. Not given back on a later refusal: seen() writes the row below.
	if inv == nil && !(needPass && passOK) && bot == nil && !rl.atLeast(roleAdmin) && !h.s.store.known(uid) && !h.gate.newcomer(ip) {
		refund(false)
		fail("rate", "too many new people from your address; try again later")
		return
	}
	rl = h.s.store.seen(uid, hello.Pub, name)
	_ = h.s.store.join(spaceID, uid)
	ss := &session{uid: uid, name: name, client: clip(hello.Client, 40), base: requestBase(r), ws: ws, out: make(chan []byte, sessQueue), done: make(chan struct{}),
		nonce: clip(hello.Nonce, 100), since: time.Now().UnixMilli(), dev: clip(hello.Dev, 64)}
	if bot != nil {
		ss.bot, ss.api = true, true
	}
	pre := h.preEnter()
	info := h.s.serverInfo()
	tvFull, tvPub := h.s.tv.state(true), h.s.tv.state(false)
	sbw := h.s.sb.welcome()
	pre.wantCh = hello.Ch
	h.mu.Lock()
	// The same device again (a dropped Wi-Fi, before the old socket timed out): the old one goes, and doesn't count
	mine, gone := 0, 0
	for _, o := range h.sessions {
		if o.uid != uid || (o.bot && !o.api) {
			continue
		}
		if ss.dev != "" && o.dev == ss.dev {
			gone++
			go o.close()
			continue
		}
		mine++
	}
	if mine >= maxSessionsPerUID && !rl.atLeast(roleAdmin) {
		dropMember := mine == 0 && gone == 0
		h.mu.Unlock()
		refund(dropMember)
		fail("many", "you're connected from too many places")
		return
	}
	if mu := h.s.maxUsers(); mu > 0 && h.people()-gone >= mu && !rl.atLeast(roleAdmin) && bot == nil {
		dropMember := mine == 0 && gone == 0
		h.mu.Unlock()
		refund(dropMember)
		fail("full", "the server is full")
		return
	}
	if bot != nil && h.botSessions() >= maxBotSessions {
		dropMember := mine == 0 && gone == 0
		h.mu.Unlock()
		refund(dropMember)
		fail("full", "too many bots on this server")
		return
	}
	h.next++
	ss.sid = h.next
	h.sessions[ss.sid] = ss
	srv := map[string]any{"motd": h.s.cfg.motd, "version": version, "ice": h.s.publicICE(uid),
		"audio": audioLevels, "video": videoLevels, "audioDefault": h.s.cfg.audioLevel, "music": h.s.music.enabled(), "files": h.s.chfiles != nil,
		"people": true, "membersSeen": h.s.cfg.membersSeen} // people.go: members, dm-read, block
	if r := h.s.callRoute(); r != "off" {
		srv["calls"] = r // calls.go: how this server's calls go ("p2p", "sfu"); none: no calls here
	}
	for k, v := range info {
		srv[k] = v
	}
	welcome := map[string]any{
		"t": "welcome", "sid": ss.sid, "uid": uid, "token": h.s.makeToken(uid), "server": srv, "tier": h.s.lic.welcome(),
	}
	if bot != nil {
		welcome["bot"] = true
	}
	for k, v := range h.enterWith(ss, pre) {
		welcome[k] = v
	}
	if !ss.api {
		welcome["tv"] = tvPub
		if h.may(ss, pTV) {
			welcome["tv"] = tvFull
		}
		if sbw != nil {
			welcome["sb"] = sbw
		}
	}
	ss.send(welcome)
	h.mu.Unlock()
	h.callsWelcome(ss)
	if inv != nil && inv.Channel != 0 {
		h.join(ss, inv.Channel, "")
	}
	statJoins.Add(1)
	log.Printf("in: %s %q (%s) sid %d", uid, name, ss.client, ss.sid)
	go ss.writer()
	defer h.leave(ss)
	handshaking = false
	h.gate.end(ip)

	_ = ws.SetReadDeadline(time.Now().Add(busReadTimeout))
	ws.SetPongHandler(func(string) error { return ws.SetReadDeadline(time.Now().Add(busReadTimeout)) })
	for {
		var m map[string]any
		if err := ws.ReadJSON(&m); err != nil {
			return
		}
		_ = ws.SetReadDeadline(time.Now().Add(busReadTimeout))
		t, _ := m["t"].(string)
		if !h.staff(ss.uid) && !ss.allow() {
			if ss.drops >= busRateDrops {
				return
			}
			if ss.drops%50 == 1 {
				ss.refuse(t, "rate", "too many messages, slow down")
			}
			continue
		}
		// What re-negotiates everyone's voice (moving, whispering, a new offer) has its own, slower budget
		if voiceOps[t] || (t == "rtc" && m["type"] == "offer") {
			if !h.staff(ss.uid) && !ss.voiceOp() {
				ss.refuse(t, "rate", "slow down")
				continue
			}
		}
		if why := h.botAllowed(ss, t); why != "" {
			ss.refuse(t, "bot", why)
			continue
		}
		h.dispatch(ss, t, m)
	}
}

func (h *hub) leave(ss *session) {
	ss.close()
	h.mu.Lock()
	delete(h.sessions, ss.sid)
	if !ss.bot && !h.online(ss.uid) {
		go h.s.store.touchSeen(ss.uid) // last seen (people.go)
	}
	if !ss.bot && len(h.channelsOf(ss.uid)) == 0 {
		// Their last session: their watches stay a while (a reconnect), then end (watchch.go)
		h.leftAt[ss.uid] = time.Now()
		time.AfterFunc(h.watchGrace+time.Second, h.channelsChanged)
	}
	h.channelsChanged()
	ch, whisp := ss.ch, ss.whispering
	h.toComm(ss.comm, map[string]any{"t": "member-left", "sid": ss.sid, "uid": ss.uid})
	h.mu.Unlock()
	h.s.voice.drop(ss)
	h.p2pGone(ss)
	h.callsGone(ss)
	if whisp {
		h.s.voice.syncAll()
	} else {
		h.s.voice.sync(ch)
	}
	log.Printf("out: %s sid %d", ss.uid, ss.sid)
}

func str(m map[string]any, k string) string { v, _ := m[k].(string); return v }

func i64(m map[string]any, k string) int64 {
	switch v := m[k].(type) {
	case float64:
		return int64(v)
	case string:
		n, _ := strconv.ParseInt(v, 10, 64)
		return n
	}
	return 0
}

func boolOf(m map[string]any, k string) (bool, bool) { v, ok := m[k].(bool); return v, ok }

func (h *hub) dispatch(ss *session, t string, m map[string]any) {
	switch t {
	case "ping":
		ss.send(map[string]any{"t": "pong", "n": m["n"]})
	case "join":
		h.join(ss, i64(m, "ch"), str(m, "password"))
	case "say", "relay":
		h.say(ss, t, str(m, "to"), m)
	case "history":
		h.history(ss, str(m, "to"), i64(m, "before"), i64(m, "after"), i64(m, "around"))
	case "search":
		h.search(ss, m)
	case "dms":
		// Its own budget (an app asks once a connection, and after a reconnect): a flood can't keep the database busy
		if !h.staff(ss.uid) && !ss.dmsB.take(dmsRate, dmsBurst) {
			ss.refuse(t, "slow", "slow down")
			return
		}
		list, err := h.s.store.dms(ss.uid, 100)
		if err != nil {
			ss.refuse(t, "server", err.Error())
			return
		}
		h.s.store.dmUnread(ss.uid, list)
		ss.send(map[string]any{"t": "dms", "items": list})
	case "edit", "unsay":
		h.edit(ss, t, i64(m, "id"), str(m, "text"))
	case "poke":
		h.poke(ss, str(m, "uid"), str(m, "text"))
	case "state":
		h.mu.Lock()
		was := ss.stateNow()
		if v, ok := boolOf(m, "mic"); ok {
			ss.mic = v
		}
		if v, ok := boolOf(m, "snd"); ok {
			ss.snd = v
		}
		if v, ok := boolOf(m, "away"); ok {
			ss.away = v
			if !v {
				ss.awayMsg = ""
			}
		}
		if v, ok := m["awayMsg"].(string); ok {
			ss.awayMsg = clip(strings.TrimSpace(v), 120)
		}
		if _, ok := m["rtt"]; ok {
			ss.rtt = int(min(max(i64(m, "rtt"), 0), 60000))
			ss.loss = int(min(max(i64(m, "loss"), 0), 100))
		}
		if ss.mic && ss.talk {
			ss.talk = false
		}
		// Told to everyone only when something changed, and within the small budget; past it the update is held
		// and sent once a moment later (never refused: the server must end up with the app's real state)
		if was != ss.stateNow() {
			if h.staff(ss.uid) || ss.small.take(smallOpRate, smallOpBurst) {
				h.memberChanged(ss)
			} else {
				h.memberLater(ss)
			}
		}
		h.mu.Unlock()
	case "name":
		n := cleanName(str(m, "name"))
		if n == "" {
			ss.refuse(t, "name", "choose a name")
			return
		}
		h.mu.Lock()
		same := ss.name == n
		h.mu.Unlock()
		if same {
			return // nothing changes: nothing written, nobody told
		}
		if !h.staff(ss.uid) && !ss.small.take(smallOpRate, smallOpBurst) {
			ss.refuse(t, "slow", "slow down")
			return
		}
		h.mu.Lock()
		ss.name = n
		h.memberChanged(ss)
		h.mu.Unlock()
		h.s.store.seen(ss.uid, "", n)
	case "ch-save":
		h.saveChannel(ss, m)
	case "ch-del":
		h.deleteChannel(ss, i64(m, "id"))
	case "move":
		h.move(ss, int(i64(m, "sid")), i64(m, "ch"))
	case "whisper":
		h.whisper(ss, m)
	case "rtc", "ice":
		h.s.voice.signal(ss, t, m)
	case "p2p-live", "p2p-join", "p2p-offer", "p2p-answer", "p2p-ice", "p2p-bye":
		h.p2pOp(ss, t, m)
	case "tv":
		h.tvOp(ss, m)
	case "sb":
		h.soundboardOp(ss, m)
	case "e2e-publish", "e2e-keys", "e2e-say":
		h.e2eOp(ss, t, m)
	case "call-invite", "call-accept", "call-decline", "call-cancel", "call-end", "call-sdp", "call-ice", "call-rejoin":
		h.callOp(ss, t, m)
	default:
		if !h.peopleOp(ss, t, m) && !h.communityOp(ss, t, m) && !h.s.mods.dispatch(ss, t, m) && !h.s.inviteOp(ss, t, m) && !h.s.pushOp(ss, t, m) &&
			!h.s.licenseOp(ss, t, m) && !h.s.adminOp(ss, t, m) && !h.featureOp(ss, t, m) && !h.tempOp(ss, t, m) && !h.s.eventOp(ss, t, m) && !h.s.leiOp(ss, t, m) && !h.s.music.op(ss, t, m) && !h.s.chfiles.op(ss, t, m) && !h.botOp(ss, t, m) {
			ss.refuse(t, "bad", "unknown message")
		}
	}
}

// join moves ss into channel ch (a password, room for one more), and its voice with it.
func (h *hub) join(ss *session, ch int64, pass string) {
	// The password first, without the hub's lock: bcrypt takes ~80 ms, and wrong passwords on a loop would hold
	// everyone up. A few tries a minute per session.
	h.mu.Lock()
	var hash string
	if c := h.chans[ch]; c != nil && c.pass != "" && !h.may(ss, pBypassLocks) && !h.tempAdmin(ss, c) {
		hash = c.pass
	}
	h.mu.Unlock()
	if hash != "" {
		if !ss.passTry() {
			ss.refuse("join", "rate", "too many password tries; wait a minute")
			return
		}
		if bcrypt.CompareHashAndPassword([]byte(hash), []byte(pass)) != nil {
			ss.refuse("join", "password", "wrong channel password")
			return
		}
	}
	h.mu.Lock()
	c := h.chans[ch]
	switch {
	case c == nil || c.Comm != ss.comm:
		h.mu.Unlock()
		ss.refuse("join", "gone", "no such channel")
		return
	case ss.ch == ch:
		h.mu.Unlock()
		return
	case c.Kind == "spacer" || c.Kind == "text":
		h.mu.Unlock()
		ss.refuse("join", "bad", "not a voice channel")
		return
	case !h.may(ss, pBypassLocks) && !h.tempAdmin(ss, c) && c.pass != "" && c.pass != hash:
		// The password changed meanwhile (or was just set): ask again
		h.mu.Unlock()
		ss.refuse("join", "password", "wrong channel password")
		return
	case !h.may(ss, pBypassLocks) && !h.tempAdmin(ss, c) && c.MaxUsers > 0 && h.countIn(ch) >= c.MaxUsers:
		h.mu.Unlock()
		ss.refuse("join", "full", "the channel is full")
		return
	case h.s.mods.channelBanned(ss.uid, ch) && !h.may(ss, pChannelBan):
		h.mu.Unlock()
		ss.refuse("join", "banned", "you are banned from this channel")
		return
	}
	old := ss.ch
	ss.ch = ch
	ss.talk = false
	ss.talker = false
	h.memberChanged(ss)
	h.mu.Unlock()
	h.s.voice.sync(old, ch)
	h.s.music.joined(ss, ch)
}

func (h *hub) move(ss *session, sid int, ch int64) {
	if sid == ss.sid {
		// Moving oneself (dragging oneself) is a join, with its rules: the password and the limit only staff
		// with bypass_locks get past (move is for bringing others in)
		h.join(ss, ch, "")
		return
	}
	h.mu.Lock()
	if !h.may(ss, pMove) {
		h.mu.Unlock()
		ss.refuse("move", "role", "not allowed")
		return
	}
	o, c := h.sessions[sid], h.chans[ch]
	switch {
	case o == nil || c == nil || o.comm != ss.comm || c.Comm != ss.comm:
		h.mu.Unlock()
		ss.refuse("move", "gone", "no such person or channel")
		return
	case o.ch == ch:
		h.mu.Unlock()
		return
	case c.Kind != "":
		h.mu.Unlock()
		ss.refuse("move", "bad", "not a voice channel")
		return
	case !h.outranks(ss, o.uid):
		h.mu.Unlock()
		ss.refuse("move", "role", "they rank as high as you")
		return
	case h.s.mods.channelBanned(o.uid, ch) && !h.may(ss, pChannelBan):
		// Who may lift the ban may also bring them in; a mover without it doesn't get round the ban
		h.mu.Unlock()
		ss.refuse("move", "banned", "they are banned from that channel")
		return
	}
	// Staff moving someone (pMove, ranking above them) gets past the channel's password and its limit, as a
	// moderator does in TeamSpeak: the move is theirs to answer for, and it's how they bring someone in.
	old := o.ch
	o.ch = ch
	o.talk, o.talker = false, false
	h.memberChanged(o)
	name := c.Name
	h.mu.Unlock()
	// Told who and where ("X moved you to Y")
	o.send(map[string]any{"t": "moved", "ch": ch, "by": ss.name, "name": name})
	h.s.voice.sync(old, ch)
	h.s.music.joined(o, ch)
}

// target works out a "to": "c:<channel>" or "u:<uid>"; the conversation and who gets it.
func (h *hub) target(ss *session, to string) (conv string, ch int64, other string, err error) {
	switch {
	case strings.HasPrefix(to, "c:"):
		ch, _ = strconv.ParseInt(to[2:], 10, 64)
		h.mu.Lock()
		ok := h.mayRead(ss, ch)
		h.mu.Unlock()
		if !ok {
			return "", 0, "", fmt.Errorf("no such channel, or it's locked")
		}
		return chanConv(ch), ch, "", nil
	case strings.HasPrefix(to, "g:"):
		// The server chat, everyone on the server
		comm, _ := strconv.ParseInt(to[2:], 10, 64)
		if comm == 0 || comm != h.commOf(ss) {
			return "", 0, "", fmt.Errorf("not this server's chat")
		}
		return to, -comm, "", nil
	case strings.HasPrefix(to, "u:"):
		other = to[2:]
		if !uidRe.MatchString(other) || other == ss.uid {
			return "", 0, "", fmt.Errorf("bad recipient")
		}
		return dmConv(ss.uid, other), 0, other, nil
	}
	return "", 0, "", fmt.Errorf("bad recipient")
}

// deliver sends v to who should get a message in conv; h.mu held.
func (h *hub) deliver(v any, ch int64, a, b string) {
	if ch < 0 {
		h.broadcast(v, func(o *session) bool { return o.comm == -ch })
		return
	}
	if ch != 0 {
		h.broadcast(v, func(o *session) bool { return h.mayRead(o, ch) })
		return
	}
	h.broadcast(v, func(o *session) bool { return o.uid == a || o.uid == b })
}

func (h *hub) say(ss *session, t, to string, m map[string]any) {
	conv, ch, other, err := h.target(ss, to)
	if err != nil {
		ss.refuse(t, "bad", err.Error())
		return
	}
	if comm := h.commOf(ss); comm != 0 && h.s.mods.muted(ss.uid, comm) {
		ss.refuse(t, "muted", "you can't write here for now")
		return
	}
	// Private messages only to people of this server (not to any uid)
	if other != "" && !h.s.store.isMember(spaceID, other) {
		ss.refuse(t, "bad", "they aren't on this server")
		return
	}
	if other != "" && h.blocked(ss.uid, other) {
		ss.refuse(t, "blocked", "they can't get your messages")
		return
	}
	if t == "relay" {
		// Games and other app-to-app messages: passed on, never kept
		data, ok := m["data"]
		if !ok {
			return
		}
		raw, _ := json.Marshal(data)
		if len(raw) > 32<<10 {
			ss.refuse(t, "full", "too long")
			return
		}
		// A byte budget (64 KB/s, bursts of 256 KB): one app can't flood a whole community off the server
		now := time.Now()
		ss.relayLeft = min(256<<10, ss.relayLeft+now.Sub(ss.relayAt).Seconds()*(64<<10))
		ss.relayAt = now
		if ss.relayLeft < float64(len(raw)) {
			ss.refuse(t, "slow", "too much at once")
			return
		}
		ss.relayLeft -= float64(len(raw))
		h.mu.Lock()
		h.deliver(map[string]any{"t": "relay", "to": conv, "from": ss.uid, "sid": ss.sid, "name": ss.name, "data": json.RawMessage(raw)}, ch, ss.uid, other)
		h.mu.Unlock()
		return
	}
	// An app that published its device's key encrypts private messages (e2e-say): a plaintext one from it is a
	// mistake, never a quiet fall back
	if other != "" && ss.e2e {
		ss.refuse(t, "e2e", "private messages go end-to-end encrypted (e2e-say)")
		return
	}
	text := strings.TrimSpace(str(m, "text"))
	if text == "" || utf8.RuneCountInString(text) > maxText {
		ss.refuse(t, "bad", "empty or too long")
		return
	}
	// Each line is kept for ever and sent to a whole community: a budget per person, over all their sessions
	// (limits.go); staff aren't limited, as with e2e-say
	if !h.staff(ss.uid) && !h.chat.take(ss.uid, text) {
		// "n": the app's own id of the line, so it knows which one to send again (or put back in the box)
		e := map[string]any{"t": "error", "op": t, "why": "slow", "message": "you're writing too fast, wait a moment"}
		if n := str(m, "n"); n != "" {
			e["n"] = clip(n, 64)
		}
		ss.send(e)
		return
	}
	msg := &chatMsg{To: conv, From: ss.uid, Name: ss.name, Text: text, At: time.Now().UnixMilli()}

	if err := h.s.store.addMessage(msg); err != nil {
		log.Printf("chat: %v", err)
		ss.refuse(t, "server", "not saved")
		return
	}
	statMessages.Add(1)
	out := map[string]any{"t": "msg", "m": msg}
	if n := str(m, "n"); n != "" {
		out["n"] = clip(n, 64) // the app's own id, so it can match its pending message
	}
	h.mu.Lock()
	h.deliver(out, ch, ss.uid, other)
	h.mu.Unlock()
	if !ss.api { // a bot's words don't wake anyone's phone
		go h.pushFor(ss, msg, ch, other)
	}
	if ch > 0 && strings.HasPrefix(text, "!") {
		go h.s.music.command(ss, ch, text)
	}
}

// history: the last page of a chat (before: older pages), the messages after an id (a reconnecting app catches
// up from the last one it has), or the page around one (a search result).
func (h *hub) history(ss *session, to string, before, after, around int64) {
	conv, _, _, err := h.target(ss, to)
	if err != nil {
		ss.refuse("history", "bad", err.Error())
		return
	}
	out := map[string]any{"t": "history", "to": conv, "before": before}
	var items []chatMsg
	more := false
	switch {
	case around > 0:
		var older, newer bool
		items, older, newer, err = h.s.store.historyAround(conv, around, historyPage/2)
		out["around"], out["moreAfter"] = around, newer
		more = older
	case after > 0:
		items, err = h.s.store.historyAfter(conv, after, historyPage+1)
		out["after"] = after
		if more = len(items) > historyPage; more {
			items = items[:historyPage]
		}
	default:
		items, err = h.s.store.history(conv, before, historyPage+1)
		if more = len(items) > historyPage; more {
			items = items[1:]
		}
	}
	if err != nil {
		ss.refuse("history", "server", err.Error())
		return
	}
	if items == nil {
		items = []chatMsg{}
	}
	out["items"], out["more"] = items, more
	ss.send(out)
}

// edit changes or takes back a message: its writer, or a moderator for a channel's.
func (h *hub) edit(ss *session, t string, id int64, text string) {
	msg, err := h.s.store.message(id)
	if err != nil || msg.Del {
		ss.refuse(t, "gone", "no such message")
		return
	}
	mine := msg.From == ss.uid
	isChan := strings.HasPrefix(msg.To, "c:")
	isComm := strings.HasPrefix(msg.To, "g:")
	if t == "edit" && !mine {
		ss.refuse(t, "owner", "not yours")
		return
	}
	if t == "edit" && msg.Sys != "" {
		ss.refuse(t, "owner", "the server's own line (a call) can't be edited")
		return
	}
	if t == "edit" && msg.Enc != "" {
		// The server can't rewrite what it can't read: take it back and write again
		ss.refuse(t, "e2e", "an end-to-end encrypted message can't be edited")
		return
	}
	// One's own message, but only where one may still write: in the community and the channel now, not banned
	// or muted there (a banned person can't rewrite what they left behind)
	if mine && (isChan || isComm) {
		cid, _ := strconv.ParseInt(msg.To[2:], 10, 64)
		h.mu.Lock()
		comm := ss.comm
		ok := false
		if isChan {
			ok = h.mayRead(ss, cid)
		} else {
			ok = cid == comm
		}
		h.mu.Unlock()
		if !ok || h.s.mods.banned(ss.uid, comm) || (t == "edit" && h.s.mods.muted(ss.uid, comm)) {
			ss.refuse(t, "owner", "you can't change messages there now")
			return
		}
	}
	if t == "unsay" && !mine {
		ok := false
		if isChan {
			cid, _ := strconv.ParseInt(msg.To[2:], 10, 64)
			h.mu.Lock()
			c := h.chans[cid]
			ok = c != nil && c.Comm == ss.comm && h.may(ss, pDeleteMessages)
			h.mu.Unlock()
		}
		if isComm {
			cid, _ := strconv.ParseInt(msg.To[2:], 10, 64)
			h.mu.Lock()
			ok = cid == ss.comm && h.may(ss, pDeleteMessages)
			h.mu.Unlock()
		}
		if !ok {
			ss.refuse(t, "owner", "not yours")
			return
		}
	}
	text = strings.TrimSpace(text)
	if t == "edit" {
		if text == "" || utf8.RuneCountInString(text) > maxText {
			ss.refuse(t, "bad", "empty or too long")
			return
		}
		msg.Text, msg.Edit = text, time.Now().UnixMilli()
		err = h.s.store.editMessage(id, text, msg.Edit)
	} else {
		msg.Text, msg.Del, msg.Enc = "", true, ""
		err = h.s.store.deleteMessage(id)
	}
	if err != nil {
		ss.refuse(t, "server", err.Error())
		return
	}
	var ch int64
	a, b := "", ""
	if isChan {
		ch, _ = strconv.ParseInt(msg.To[2:], 10, 64)
	} else if isComm {
		ch, _ = strconv.ParseInt(msg.To[2:], 10, 64)
		ch = -ch
	} else {
		rest := strings.TrimPrefix(msg.To, "d:")
		a, b, _ = strings.Cut(rest, ":")
	}
	h.mu.Lock()
	h.deliver(map[string]any{"t": "msg", "m": msg}, ch, a, b)
	h.mu.Unlock()
}

// pokeGap: one poke per this from one person to another (staff aside); a var for the tests.
var pokeGap = 5 * time.Second

func (h *hub) poke(ss *session, uid, text string) {
	text = clip(strings.TrimSpace(text), 200)
	// Muted from writing: no text through a poke either (as say)
	if comm := h.commOf(ss); comm != 0 && h.s.mods.muted(ss.uid, comm) {
		ss.refuse("poke", "muted", "you can't write here for now")
		return
	}
	if !uidRe.MatchString(uid) || !h.s.store.isMember(spaceID, uid) {
		ss.refuse("poke", "gone", "they aren't here")
		return
	}
	if h.blocked(ss.uid, uid) {
		ss.refuse("poke", "blocked", "they can't get your pokes")
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	key, now := ss.uid+"\x00"+uid, time.Now()
	if now.Sub(h.pokeAt[key]) < pokeGap && !h.staff(ss.uid) {
		ss.refuse("poke", "rate", "wait a moment before poking them again")
		return
	}
	n := 0
	for _, o := range h.sessions {
		if o.uid == uid {
			o.send(map[string]any{"t": "poke", "from": ss.uid, "name": ss.name, "text": text})
			n++
		}
	}
	if n == 0 {
		ss.refuse("poke", "gone", "they aren't here")
		return
	}
	if len(h.pokeAt) > 1024 {
		for k, at := range h.pokeAt {
			if now.Sub(at) >= pokeGap {
				delete(h.pokeAt, k)
			}
		}
	}
	h.pokeAt[key] = now
}

func (h *hub) saveChannel(ss *session, m map[string]any) {
	h.chanMu.Lock()
	defer h.chanMu.Unlock()
	h.mu.Lock()
	allowed := ss.comm != 0 && h.may(ss, pManageChannels)
	h.mu.Unlock()
	if !allowed {
		ss.refuse("ch-save", "role", "not allowed")
		return
	}
	name := cleanName(str(m, "name"))
	if name == "" {
		ss.refuse("ch-save", "bad", "a channel needs a name")
		return
	}
	h.mu.Lock()
	id := i64(m, "id")
	var c channel
	if id != 0 {
		old := h.chans[id]
		if old == nil || old.Comm != ss.comm {
			h.mu.Unlock()
			ss.refuse("ch-save", "gone", "no such channel")
			return
		}
		if old.Temp {
			h.mu.Unlock()
			ss.refuse("ch-save", "bad", "a temporary channel is changed with temp-edit")
			return
		}
		c = *old
	} else {
		c.Comm = ss.comm
	}
	c.Name = name
	c.Topic = clip(str(m, "topic"), 500)
	c.Parent = i64(m, "parent")
	c.Pos = int(i64(m, "pos"))
	c.MaxUsers = max(0, int(i64(m, "max")))
	if v, ok := boolOf(m, "default"); ok {
		c.Default = v
	}
	if _, ok := m["quality"]; ok {
		c.Quality = clampAudio(int(i64(m, "quality")), h.s.limits().AudioMax)
	}
	if v, ok := m["icon"].(string); ok {
		c.Icon = clip(strings.TrimSpace(v), 16)
	}
	if v, ok := m["pic"].(string); ok {
		v = strings.TrimSpace(v)
		if v != "" && !strings.HasPrefix(v, "https://") {
			h.mu.Unlock()
			ss.refuse("ch-save", "bad", "a channel picture is an https link")
			return
		}
		c.Pic = clip(v, 400)
	}
	if v, ok := m["kind"].(string); ok && (v == "" || v == "spacer" || v == "text") {
		c.Kind = v
	}
	if v, ok := boolOf(m, "moderated"); ok {
		c.Moderated = v
	}
	if c.Parent != 0 && (h.chans[c.Parent] == nil || h.chans[c.Parent].Comm != c.Comm || h.chans[c.Parent].Temp || c.Parent == c.ID || (c.ID != 0 && h.isUnder(c.Parent, c.ID))) {
		h.mu.Unlock()
		ss.refuse("ch-save", "bad", "bad parent")
		return
	}
	if id == 0 && h.savedChannels(c.Comm) >= 500 {
		h.mu.Unlock()
		ss.refuse("ch-save", "full", "too many channels")
		return
	}
	h.mu.Unlock()
	if p, ok := m["password"].(string); ok {
		hp, err := hashPass(p)
		if err != nil {
			ss.refuse("ch-save", "bad", err.Error())
			return
		}
		c.pass = hp
	}
	if c.Kind == "text" || c.Kind == "spacer" {
		// Text channels are read by the whole community (their history stays on the server); nobody lands in them
		c.pass, c.Default, c.MaxUsers, c.Moderated = "", false, 0, false
	}
	c.HasPass = c.pass != ""
	if err := h.s.store.saveChannel(&c); err != nil {
		ss.refuse("ch-save", "server", err.Error())
		return
	}
	h.mu.Lock()
	if id != 0 && (h.chans[c.ID] == nil || h.chans[c.ID].Temp) {
		// Gone meanwhile: not brought back
		h.mu.Unlock()
		ss.refuse("ch-save", "gone", "no such channel")
		return
	}
	if c.Default {
		for _, o := range h.chans {
			if o.Default && o.ID != c.ID && o.Comm == c.Comm {
				o.Default = false
			}
		}
	}
	cp := c
	h.chans[c.ID] = &cp
	h.toComm(c.Comm, map[string]any{"t": "channel", "c": cp})
	// Turned into a text channel or a spacer: who was talking in it goes to the default channel (nowhere when
	// banned from it)
	var def int64
	nowhere := false
	if c.Kind != "" {
		def = h.defaultChannel(c.Comm)
		for _, o := range h.sessions {
			if o.ch == c.ID && o.comm == c.Comm {
				o.ch, o.talk, o.talker = h.landingFor(o, c.ID), false, false
				nowhere = nowhere || o.ch == 0
				h.memberChanged(o)
			}
		}
	}
	h.mu.Unlock()
	log.Printf("channel %d %q saved by %s", c.ID, c.Name, ss.uid)
	if id != 0 {
		chs := []int64{c.ID, def} // moderated or not changes who's heard
		if nowhere {
			chs = append(chs, 0)
		}
		h.s.voice.sync(chs...)
	}
}

// savedChannels: comm's channels in the table (temporary ones aren't); h.mu held.
func (h *hub) savedChannels(comm int64) int {
	n := 0
	for _, c := range h.chans {
		if c.Comm == comm && !c.Temp {
			n++
		}
	}
	return n
}

// isUnder: is ch somewhere below anc; h.mu held.
func (h *hub) isUnder(ch, anc int64) bool {
	for i := 0; i < 64 && ch != 0; i++ {
		c := h.chans[ch]
		if c == nil {
			return false
		}
		if c.Parent == anc {
			return true
		}
		ch = c.Parent
	}
	return false
}

func (h *hub) deleteChannel(ss *session, id int64) {
	h.chanMu.Lock()
	h.mu.Lock()
	c := h.chans[id]
	if c == nil || c.Comm != ss.comm {
		h.mu.Unlock()
		h.chanMu.Unlock()
		return
	}
	if c.Temp {
		h.mu.Unlock()
		h.chanMu.Unlock()
		h.tempOp(ss, "temp-del", map[string]any{"id": float64(id)})
		return
	}
	defer h.chanMu.Unlock()
	if !h.may(ss, pManageChannels) {
		h.mu.Unlock()
		ss.refuse("ch-del", "role", "not allowed")
		return
	}
	// The channel and everything under it; whoever is in them goes to the default channel
	gone := []int64{id}
	for cid := range h.chans {
		if h.isUnder(cid, id) {
			gone = append(gone, cid)
		}
	}
	isGone := map[int64]bool{}
	for _, g := range gone {
		isGone[g] = true
	}
	def := h.defaultChannel(c.Comm)
	if isGone[def] {
		h.mu.Unlock()
		ss.refuse("ch-del", "bad", "make another channel the default first")
		return
	}
	h.mu.Unlock()
	// All in one step: a failure leaves the database as it was, like what's kept here
	if err := h.s.store.deleteChannels(gone); err != nil {
		ss.refuse("ch-del", "server", err.Error())
		return
	}
	h.s.chfiles.dropChannels(gone)
	if h.s.mods != nil {
		h.s.mods.dropScope([]string{"ch-ban"}, gone...)
	}
	h.mu.Lock()
	var moved []*session
	nowhere := false
	for _, o := range h.sessions {
		if isGone[o.ch] {
			o.ch = h.landingFor(o, o.ch) // the default channel, or nowhere when banned from it
			nowhere = nowhere || o.ch == 0
			o.talk, o.talker = false, false
			moved = append(moved, o)
		}
	}
	for _, g := range gone {
		delete(h.chans, g)
		h.toComm(c.Comm, map[string]any{"t": "channel-del", "id": g})
	}
	for _, o := range moved {
		h.memberChanged(o)
	}
	h.mu.Unlock()
	if nowhere {
		gone = append(gone, 0)
	}
	h.s.voice.sync(append(gone, def)...)
}

// people: how many are connected (bots don't take a place); h.mu held.
func (h *hub) people() int {
	n := 0
	for _, o := range h.sessions {
		if !o.bot {
			n++
		}
	}
	return n
}

// sessionsOf gives a uid's sessions (a person may be on a phone and a PC).
func (h *hub) sessionsOf(uid string) []*session {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []*session
	for _, o := range h.sessions {
		if o.uid == uid {
			out = append(out, o)
		}
	}
	return out
}

// refreshRoles works out again everyone's roles in comm (roles or memberships changed) and tells them; h.mu held.
func (h *hub) refreshRoles(comm int64) {
	h.forget(comm)
	a := h.access(comm)
	for _, o := range h.sessions {
		if o.comm != comm {
			continue
		}
		nr, ids := h.legacyRole(comm, o.uid), a.member[o.uid]
		o.role, o.roles = nr, ids
		o.send(map[string]any{"t": "role", "role": nr, "roles": ids, "perms": permList(h.permsOf(comm, o.uid)), "staff": h.staff(o.uid)})
		h.memberChanged(o)
	}
	if h.s.voice != nil {
		h.s.voice.syncAllSoon() // the speak permission may have changed (h.mu is held here)
	}
	// Streaming is checked when a stream starts: one whose streamer may no longer stream ends now (through the
	// SFU; p2p.go has its own). Apart, since ending a room takes h.mu.
	cut := map[string]bool{}
	for room, ls := range h.live {
		if ls.Comm == comm && ls.Mode != "p2p" && room != tvRoom && !isCallRoom(room) && h.permsOf(comm, ls.UID)&pStream == 0 {
			cut[ls.UID] = true
		}
	}
	for uid := range cut {
		go h.s.endStreamsOf(uid, "", comm, false)
	}
}

// setLive records a stream starting or ending and tells its community.
func (h *hub) setLive(room, uid, title, dev string, comm int64, on bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if on {
		ls := liveStream{Room: room, UID: uid, Title: title, Since: time.Now().UnixMilli(), Comm: comm}
		if dev != "" && h.devOnline(uid, dev) {
			ls.Dev = dev // else (a device we don't know) any of the person's sessions, as before
		}
		ls.Ch = h.streamChannel(ls)
		h.live[room] = ls
		h.toComm(comm, map[string]any{"t": "live", "on": true, "s": ls})
		return
	}
	ls, ok := h.live[room]
	if !ok || ls.Mode == "p2p" {
		// A stream that moved from the SFU to P2P stays live (p2p.go ends it)
		return
	}
	delete(h.live, room)
	h.toComm(ls.Comm, map[string]any{"t": "live", "on": false, "s": liveStream{Room: room}})
}

// keepLive: a stream whose streamer came back on a new connection (streams.go): its entry stays as it was (since,
// channel), with the new connection's title and device; the community hears of it only when the title changed.
// An entry that isn't the person's SFU stream any more (it went peer to peer meanwhile) is made again.
func (h *hub) keepLive(room, uid, title, dev string, comm int64) {
	h.mu.Lock()
	ls, ok := h.live[room]
	if !ok || ls.Mode == "p2p" || ls.UID != uid {
		h.mu.Unlock()
		h.setLive(room, uid, title, dev, comm, true)
		return
	}
	changed := ls.Title != title
	ls.Title = title
	if dev != "" && h.devOnline(uid, dev) {
		ls.Dev = dev
	}
	h.live[room] = ls
	if changed {
		h.toComm(ls.Comm, map[string]any{"t": "live", "on": true, "s": ls})
	}
	h.mu.Unlock()
}

// devOnline: uid has a session from device dev now; h.mu held.
func (h *hub) devOnline(uid, dev string) bool {
	for _, o := range h.sessions {
		if o.uid == uid && !o.bot && o.dev == dev {
			return true
		}
	}
	return false
}

// streamComm: the community uid streams in (where its app is now), if it may stream there.
func (h *hub) streamComm(uid string) (int64, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, o := range h.sessions {
		if o.uid == uid && !o.bot && o.comm != 0 {
			return o.comm, h.may(o, pStream)
		}
	}
	return 0, false
}

// mayWatch: uid may watch room (a member of the stream's community, in the streamer's voice channel: watchch.go).
func (h *hub) mayWatch(uid, room string) bool {
	if isCallRoom(room) {
		return h.s.callRoomAllowed(uid, room, false) // a call's sound: only the other person of the call
	}
	if room == tvRoom {
		// The server's TV: everyone on the server, from any channel
		return h.s.tv.enabled() && h.s.store.isMember(spaceID, uid) && !h.s.mods.banned(uid, spaceID)
	}
	h.mu.Lock()
	ls, ok := h.live[room]
	in := ok && h.inStreamChannel(uid, ls, false)
	h.mu.Unlock()
	return ok && in && (ls.Comm == 0 || h.s.store.isMember(ls.Comm, uid)) && !h.s.mods.banned(uid, ls.Comm)
}

// liveList: comm's streams now, oldest first; h.mu held.
func (h *hub) liveList(comm int64) []liveStream {
	out := make([]liveStream, 0, len(h.live))
	for _, l := range h.live {
		if l.Comm == comm {
			out = append(out, l)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Since < out[j].Since })
	return out
}

// whisper: {"t":"whisper","on":true,"sids":[…],"chs":[…]} talks only to those people and channels while on;
// {"t":"whisper","on":false} back to one's channel. The voice is moved at once (a new offer to whoever changes).
func (h *hub) whisper(ss *session, m map[string]any) {
	on, _ := boolOf(m, "on")
	var sids []int
	var chs []int64
	if on {
		if l, ok := m["sids"].([]any); ok {
			for _, v := range l {
				if f, ok := v.(float64); ok && len(sids) < 50 {
					sids = append(sids, int(f))
				}
			}
		}
		if l, ok := m["chs"].([]any); ok {
			for _, v := range l {
				if f, ok := v.(float64); ok && len(chs) < 20 {
					chs = append(chs, int64(f))
				}
			}
		}
		if len(sids) == 0 && len(chs) == 0 {
			on = false
		}
	}
	// The blocks read before the lock: the whole hub doesn't wait on the database
	var blk map[string]bool
	if on && len(sids) > 0 {
		blk = h.s.store.blockedWith(ss.uid)
	}
	h.mu.Lock()
	if on {
		// A channel one may not hear (locked, not in it) isn't whispered to, unless an admin; nor one they are
		// banned from (the rule join and move keep): a whisper is no way back into it
		kept := chs[:0]
		for _, c := range chs {
			if h.chans[c] != nil && h.chans[c].Comm == ss.comm && (h.chans[c].pass == "" || ss.ch == c || h.may(ss, pBypassLocks)) && !h.whisperBanned(ss, c) {
				kept = append(kept, c)
			}
		}
		chs = kept
	}
	if on {
		// Only people in the same community, not where one blocked the other (people.go), and not people sitting in
		// a channel the whisperer is banned from
		kept := sids[:0]
		for _, sid := range sids {
			if o := h.sessions[sid]; o != nil && o.comm == ss.comm && (o.uid == ss.uid || (!blk[o.uid] && !h.whisperBanned(ss, o.ch))) {
				kept = append(kept, sid)
			}
		}
		sids = kept
	}
	changed := ss.whispering != on || !equalInts(ss.whisperTo, sids) || !equalInt64s(ss.whisperCh, chs)
	ss.whispering, ss.whisperTo, ss.whisperCh = on, sids, chs
	if changed {
		h.memberChanged(ss)
	}
	h.mu.Unlock()
	if changed {
		h.s.voice.syncAll()
	}
}

// whisperBanned: ss may not whisper into channel ch (0: none), being banned from it, as join and move refuse; h.mu
// held (the bans are in memory).
func (h *hub) whisperBanned(ss *session, ch int64) bool {
	return ch != 0 && h.s.mods != nil && h.s.mods.channelBanned(ss.uid, ch) && !h.may(ss, pChannelBan)
}

// unwhisperBanned takes channel ch, and the sessions sitting in it, out of the whispers of uid's sessions now banned
// from it; h.mu held. True when a whisper changed (the voice must sync all).
func (h *hub) unwhisperBanned(uid string, ch int64) bool {
	changed := false
	for _, o := range h.sessions {
		if o.uid != uid || !o.whispering || !h.whisperBanned(o, ch) {
			continue
		}
		chs := slices.DeleteFunc(slices.Clone(o.whisperCh), func(c int64) bool { return c == ch })
		sids := slices.DeleteFunc(slices.Clone(o.whisperTo), func(sid int) bool {
			t := h.sessions[sid]
			return t != nil && t.uid != uid && t.ch == ch
		})
		if len(chs) == len(o.whisperCh) && len(sids) == len(o.whisperTo) {
			continue
		}
		// Left on even with nothing left to whisper to (heard by nobody, as whisper() does when every target is
		// dropped): turned off here, the voice would go to their own channel while they still hold the whisper key
		o.whisperCh, o.whisperTo = chs, sids
		h.memberChanged(o)
		changed = true
	}
	return changed
}

func equalInts(a, b []int) bool {

	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func equalInt64s(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// passTry: may this session try a channel password now? Five a minute.
func (ss *session) passTry() bool {
	now := time.Now()
	kept := ss.passTries[:0]
	for _, t := range ss.passTries {
		if now.Sub(t) < time.Minute {
			kept = append(kept, t)
		}
	}
	ss.passTries = kept
	if len(kept) >= 5 {
		return false
	}
	ss.passTries = append(ss.passTries, now)
	return true
}

// ipGate: per address, the handshakes still going, the sign-ins that failed lately and the first-time identities
// let in lately.
type ipGate struct {
	mu      sync.Mutex
	pending map[string]int
	fails   map[string][]time.Time
	fresh   map[string][]time.Time
	now     func() time.Time // the clock for fresh (nil: time.Now; tests move it)
}

const (
	gatePending = 20 // unfinished handshakes from one address
	gateFails   = 20 // failed sign-ins from one address in 10 minutes
)

// First-time identities (keys never seen here) one address may bring in per gateFreshWindow. Not lower: phones
// behind a carrier's NAT and dorms share an address. Vars so tests can lower them.
var (
	gateFresh       = 30
	gateFreshWindow = time.Hour
)

// initMaps: all the maps at once (none is ever nil after); g.mu held.
func (g *ipGate) initMaps() {
	if g.pending == nil {
		g.pending = map[string]int{}
	}
	if g.fails == nil {
		g.fails = map[string][]time.Time{}
	}
	if g.fresh == nil {
		g.fresh = map[string][]time.Time{}
	}
}

// gateFree: this machine itself (tests, local tools; behind the proxy the real address comes in its header)
func gateFree(ip string) bool { return ip == "127.0.0.1" || ip == "::1" }

func (g *ipGate) begin(ip string) bool {
	if gateFree(ip) {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.initMaps()
	if g.pending[ip] >= gatePending || len(g.recent(ip)) >= gateFails {
		return false
	}
	g.pending[ip]++
	return true
}

func (g *ipGate) end(ip string) {
	if gateFree(ip) {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pending[ip] <= 1 {
		delete(g.pending, ip)
	} else {
		g.pending[ip]--
	}
}

func (g *ipGate) failed(ip string) {
	if gateFree(ip) {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.initMaps()
	g.fails[ip] = append(g.recent(ip), time.Now())
	// Old addresses go (the map can't grow for ever)
	if len(g.fails) > 10000 {
		for k := range g.fails {
			if len(g.recent(k)) == 0 {
				delete(g.fails, k)
			}
		}
	}
}

// recent: ip's failures in the last 10 minutes; g.mu held.
func (g *ipGate) recent(ip string) []time.Time {
	kept := g.fails[ip][:0]
	for _, t := range g.fails[ip] {
		if time.Since(t) < 10*time.Minute {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		delete(g.fails, ip)
		return nil
	}
	g.fails[ip] = kept
	return kept
}

// newcomer counts a first-time identity in for ip; false when ip already brought gateFresh in the last window.
func (g *ipGate) newcomer(ip string) bool {
	if gateFree(ip) {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.initMaps()
	if len(g.recentFresh(ip)) >= gateFresh {
		return false
	}
	g.fresh[ip] = append(g.fresh[ip], g.clock())
	// Old addresses go (the map can't grow for ever)
	if len(g.fresh) > 10000 {
		for k := range g.fresh {
			g.recentFresh(k)
		}
	}
	return true
}

func (g *ipGate) clock() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

// recentFresh: ip's first-time identities within the window (an address with none goes); g.mu held.
func (g *ipGate) recentFresh(ip string) []time.Time {
	now := g.clock()
	kept := g.fresh[ip][:0]
	for _, t := range g.fresh[ip] {
		if now.Sub(t) < gateFreshWindow {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		delete(g.fresh, ip)
		return nil
	}
	g.fresh[ip] = kept
	return kept
}

// uidRe: a person's uid (base64url of 15 bytes).
var uidRe = regexp.MustCompile(`^[A-Za-z0-9_-]{20}$`)

// commOf: the session's space (set once at the hello; read under the lock as other goroutines do).
func (h *hub) commOf(ss *session) int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return ss.comm
}

// voiceOps: the messages that make the server re-offer voice to others.
var voiceOps = map[string]bool{"join": true, "whisper": true, "move": true, "community-join": true, "invite-use": true, "talker": true, "ch-kick": true}

// voiceOp: may this session change voice now? Three a second, bursts of ten.
func (ss *session) voiceOp() bool {
	now := time.Now()
	if ss.vRefill.IsZero() {
		ss.vTokens = 10
	} else {
		ss.vTokens = min(10, ss.vTokens+now.Sub(ss.vRefill).Seconds()*3)
	}
	ss.vRefill = now
	if ss.vTokens < 1 {
		return false
	}
	ss.vTokens--
	return true
}
