package main

// Push notifications (Firebase Cloud Messaging, HTTP v1) for people who aren't connected: private messages,
// mentions (@Name, and @everyone for those allowed), community invites to games are left to the apps.
//
//	<- {"t":"push-token","token":…,"platform":"android"}   this device's FCM token (kept for the uid)
//	<- {"t":"push-off","token":…}                          forget it (sign out, notifications off)
//
// The server needs SV_PUSH_CREDENTIALS: a Firebase service account's key (JSON). The message is a data message,
// so the app shows it its own way; nothing is kept at Google beyond delivery.

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type pusher struct {
	project  string
	email    string
	tokenURI string
	key      *rsa.PrivateKey
	api      string // https://fcm.googleapis.com (tests point it elsewhere)
	http     *http.Client
	st       *store

	mu      sync.Mutex
	access  string
	expires time.Time
	queue   chan pushJob
	// urgent: a call's pushes (ring, end), apart from the rest so a mention to hundreds or a slow relay can't hold
	// a ring back past its life. A lane per device (by its token): a call's end never overtakes its ring.
	// Empty (tests): they go in queue like the rest.
	urgent  []chan pushJob
	dropped atomic.Int64 // general pushes dropped on a full queue (logged now and then)
	// relay: no credentials of its own, the pushes go through the donation service (pushrelay.go)
	relay func(token string, data map[string]string, ttl string) error
	// mentions: how many mention pushes each sender may still cause (limits.go)
	mentions mentionGate
}

type pushJob struct {
	uid  string
	data map[string]string
	ttl  string // "": a day; a call's ring lasts its own time (calls.go)
	only string // one device's token ("": all of uid's)
	// What apps with a push key get, sealed for them (pushseal.go); nil: data
	sealed map[string]string
}

func newPusher(credFile string, st *store) (*pusher, error) {
	raw, err := os.ReadFile(credFile)
	if err != nil {
		return nil, err
	}
	var a struct {
		ProjectID   string `json:"project_id"`
		ClientEmail string `json:"client_email"`
		PrivateKey  string `json:"private_key"`
		TokenURI    string `json:"token_uri"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, fmt.Errorf("service account file: %w", err)
	}
	block, _ := pem.Decode([]byte(a.PrivateKey))
	if block == nil || a.ClientEmail == "" || a.ProjectID == "" {
		return nil, errors.New("service account file has no private_key, client_email or project_id")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("service account key isn't RSA")
	}
	if a.TokenURI == "" {
		a.TokenURI = "https://oauth2.googleapis.com/token"
	}
	if err := st.migratePush(); err != nil {
		return nil, err
	}
	p := &pusher{project: a.ProjectID, email: a.ClientEmail, tokenURI: a.TokenURI, key: rk, api: "https://fcm.googleapis.com",
		http: &http.Client{Timeout: 15 * time.Second}, st: st, queue: make(chan pushJob, 1000)}
	p.start()
	return p, nil
}

const (
	pushWorkers  = 4                // senders of the general queue (nudges: their order doesn't matter)
	pushLanes    = 4                // a call's lanes, each its own sender
	callPushWait = 10 * time.Second // the longest a call's push may take: less than its ring lasts (45 s)
)

// start makes the call lanes and starts the senders.
func (p *pusher) start() {
	p.urgent = make([]chan pushJob, pushLanes)
	for i := range p.urgent {
		p.urgent[i] = make(chan pushJob, 64)
		go p.lane(p.urgent[i])
	}
	for range pushWorkers {
		go p.loop()
	}
}

func (st *store) migratePush() error {
	_, err := st.db.Exec(`CREATE TABLE IF NOT EXISTS push_tokens(token TEXT PRIMARY KEY, uid TEXT NOT NULL, platform TEXT NOT NULL DEFAULT '', updated INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS push_tokens_uid ON push_tokens(uid);`)
	if err != nil {
		return err
	}
	// The device's own key for what only it may read (a call's caller, calls.go) and the address it dials
	for _, col := range []string{"pkey", "addr"} {
		if !st.hasColumn("push_tokens", col) {
			if _, err := st.db.Exec(`ALTER TABLE push_tokens ADD COLUMN ` + col + ` TEXT NOT NULL DEFAULT ''`); err != nil {
				return err
			}
		}
	}
	return nil
}

func (st *store) pushTokens(uid string) []string {
	rows, err := st.db.Query(`SELECT token FROM push_tokens WHERE uid=?`, uid)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var t string
		if rows.Scan(&t) == nil {
			out = append(out, t)
		}
	}
	return out
}

func (p *pusher) accessToken() (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.access != "" && time.Now().Before(p.expires) {
		return p.access, nil
	}
	enc := base64.RawURLEncoding
	now := time.Now().Unix()
	head, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claims, _ := json.Marshal(map[string]any{"iss": p.email, "scope": "https://www.googleapis.com/auth/firebase.messaging",
		"aud": p.tokenURI, "iat": now, "exp": now + 3600})
	unsigned := enc.EncodeToString(head) + "." + enc.EncodeToString(claims)
	h := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, p.key, crypto.SHA256, h[:])
	if err != nil {
		return "", err
	}
	resp, err := p.http.PostForm(p.tokenURI, url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {unsigned + "." + enc.EncodeToString(sig)}})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var t struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &t) != nil || t.AccessToken == "" {
		return "", fmt.Errorf("google token: %s", resp.Status)
	}
	p.access = t.AccessToken
	p.expires = time.Now().Add(time.Duration(max(t.ExpiresIn-120, 60)) * time.Second)
	return p.access, nil
}

// notify queues a notification for uid's devices (dropped when the queue is full: it's only a nudge).
func (p *pusher) notify(uid string, data map[string]string) {
	if p == nil {
		return
	}
	select {
	case p.queue <- pushJob{uid: uid, data: data}:
	default:
		p.drop()
	}
}

// drop counts a general push the full queue had no room for: logged the first time and every 100th after.
func (p *pusher) drop() {
	if n := p.dropped.Add(1); n%100 == 1 {
		log.Printf("push: queue full, %d notifications dropped so far", n)
	}
}

// lane sends a call's pushes, one after the other.
func (p *pusher) lane(ch chan pushJob) {
	for j := range ch {
		if err := p.sendWithin(j.only, j.data, j.ttl, callPushWait); err != nil {
			log.Printf("push %s: %v", j.uid, err)
		}
	}
}

func (p *pusher) loop() {
	for j := range p.queue {
		if j.only != "" {
			// One device, already sealed for it (a call's push, calls.go)
			if err := p.sendWithin(j.only, j.data, j.ttl, callPushWait); err != nil {
				log.Printf("push %s: %v", j.uid, err)
			}
			continue
		}
		// Each phone its own: sealed for it when it gave a push key (pushseal.go), else the open data
		for _, t := range p.st.pushTargets(j.uid) {
			if err := p.sendTTL(t.token, j.dataFor(t), j.ttl); err != nil {
				log.Printf("push %s: %v", j.uid, err)
			}
		}
	}
}

var errGoneToken = errors.New("token no longer valid")

func (p *pusher) send(token string, data map[string]string) error { return p.sendTTL(token, data, "") }

// notifyOne queues a push for one device of uid, living ttl ("": a day).
func (p *pusher) notifyOne(uid, token string, data map[string]string, ttl string) {
	if p == nil {
		return
	}
	q := p.queue
	if len(p.urgent) > 0 {
		h := fnv.New32a()
		_, _ = h.Write([]byte(token))
		q = p.urgent[h.Sum32()%uint32(len(p.urgent))]
	}
	select {
	case q <- pushJob{uid: uid, data: data, ttl: ttl, only: token}:
	default:
		log.Printf("push: call push for %s dropped, queue full", uid)
	}
}

func (p *pusher) sendTTL(token string, data map[string]string, ttl string) error {
	return p.sendWithin(token, data, ttl, 0)
}

// relayed sends through the donation service, forgetting a token it says is gone.
func (p *pusher) relayed(token string, data map[string]string, ttl string) error {
	err := p.relay(token, data, ttl)
	if errors.Is(err, errGoneToken) {
		_, _ = p.st.db.Exec(`DELETE FROM push_tokens WHERE token=?`, token)
	}
	return err
}

// sendWithin sends one push, giving up after wait (0: the client's own timeout).
func (p *pusher) sendWithin(token string, data map[string]string, ttl string, wait time.Duration) error {
	if ttl == "" {
		ttl = "86400s"
	}
	if p.relay != nil {
		if wait <= 0 {
			return p.relayed(token, data, ttl)
		}
		// The relay's own client waits up to a minute: past wait, the sender goes on to the next push and this
		// one finishes (a gone token still forgotten) on its own
		done := make(chan error, 1)
		go func() { done <- p.relayed(token, data, ttl) }()
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case err := <-done:
			return err
		case <-t.C:
			return fmt.Errorf("relay: no answer in %s", wait)
		}
	}
	at, err := p.accessToken()
	if err != nil {
		return err
	}
	ctx := context.Background()
	if wait > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, wait)
		defer cancel()
	}
	body, _ := json.Marshal(map[string]any{"message": map[string]any{
		"token": token, "data": data,
		"android": map[string]any{"priority": "HIGH", "ttl": ttl},
	}})
	req, _ := http.NewRequestWithContext(ctx, "POST", p.api+"/v1/projects/"+p.project+"/messages:send", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+at)
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == 404 || (resp.StatusCode == 400 && bytes.Contains(b, []byte("UNREGISTERED"))) {
		_, _ = p.st.db.Exec(`DELETE FROM push_tokens WHERE token=?`, token)
		return errGoneToken
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("fcm %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	return nil
}

// maxPushTokens: devices kept per person for notifications.
const maxPushTokens = 10

var pushTokenRe = regexp.MustCompile(`^[A-Za-z0-9_:\-.]{20,1000}$`)

func (s *server) pushOp(ss *session, t string, m map[string]any) bool {
	switch t {
	case "push-token":
		tok := str(m, "token")
		if !pushTokenRe.MatchString(tok) {
			ss.refuse(t, "bad", "bad token")
			return true
		}
		if s.push == nil {
			return true // the server doesn't send push notifications: nothing to keep
		}
		// The app's push key: its notifications are sealed for it (pushseal.go)
		pk := str(m, "key")
		if !pushKeyOK(pk) {
			pk = ""
		}
		_, err := s.store.db.Exec(`INSERT INTO push_tokens(token,uid,platform,updated,pkey) VALUES(?,?,?,?,?) ON CONFLICT(token) DO UPDATE SET uid=excluded.uid, platform=excluded.platform, updated=excluded.updated, pkey=excluded.pkey`,
			tok, ss.uid, clip(str(m, "platform"), 20), time.Now().UnixMilli(), pk)
		if err != nil {
			ss.refuse(t, "server", err.Error())
			return true
		}
		s.pushKeyOf(tok, ss.uid, m) // a call's sealed push (calls.go)
		// A person's devices, the newest few: tokens made up by the thousand can't fill the database (or make each
		// notification thousands of requests to Google)
		_, _ = s.store.db.Exec(`DELETE FROM push_tokens WHERE uid=? AND token NOT IN (SELECT token FROM push_tokens WHERE uid=? ORDER BY updated DESC, rowid DESC LIMIT ?)`,
			ss.uid, ss.uid, maxPushTokens)
	case "push-off":
		if s.push != nil {
			_, _ = s.store.db.Exec(`DELETE FROM push_tokens WHERE token=? AND uid=?`, str(m, "token"), ss.uid)
		}
	default:
		return false
	}
	return true
}

// online: uid has a connection now.
func (h *hub) online(uid string) bool {
	for _, o := range h.sessions {
		if o.uid == uid {
			return true
		}
	}
	return false
}

var mentionRe = regexp.MustCompile(`@([\p{L}\p{N}_.\-]{1,32})`)

// pushFor tells the offline people a message concerns: the other one of a private chat; those @named in a
// channel (everyone, for @everyone when allowed).
func (h *hub) pushFor(ss *session, msg *chatMsg, ch int64, other string) {
	p := h.s.push
	if p == nil {
		return
	}
	text := msg.Text
	if msg.Enc != "" || other != "" {
		// A private message: only who wrote (the app: "New message from X"), never the words, even with
		// SV_PUSH_CONTENT and even a plaintext one from an older app (docs/E2E.md §6)
		text = ""
	}
	if len([]rune(text)) > 180 {
		text = string([]rune(text)[:180]) + "…"
	}
	if other != "" {
		h.mu.Lock()
		on := h.online(other)
		h.mu.Unlock()
		if !on {
			full := map[string]string{"kind": "dm", "title": msg.Name, "body": text, "from": ss.uid, "conv": "u:" + ss.uid}
			open := h.s.pushData(full)
			// Sealed for the phone (pushseal.go): who, where, and the envelope for a preview it decrypts itself
			sealed := map[string]string{"kind": "dm", "title": msg.Name, "from": ss.uid, "conv": "u:" + ss.uid, "id": fmt.Sprint(msg.ID), "at": fmt.Sprint(msg.At)}
			if srv := open["srv"]; srv != "" {
				sealed["srv"] = srv
			}
			if msg.Enc != "" {
				sealed["e"] = msg.Enc
			}
			p.notifySealed(other, open, sealed)
		}
		return
	}
	found := mentionRe.FindAllStringSubmatch(msg.Text, 20)
	if len(found) == 0 {
		return
	}
	h.mu.Lock()
	var comm int64
	var cname string
	if ch < 0 {
		comm, cname = -ch, "general"
	} else if c := h.chans[ch]; c != nil {
		comm, cname = c.Comm, c.Name
		if c.pass != "" {
			h.mu.Unlock()
			return // a locked channel: its words don't leave it, not even as a notification
		}
	}
	everyone := h.may(ss, pMentionAll)
	h.mu.Unlock()
	if comm == 0 {
		return
	}
	names, _ := h.s.store.namesIn(comm)
	want := map[string]bool{}
	for _, f := range found {
		n := strings.ToLower(f[1])
		if (n == "everyone" || n == "toti" || n == "toți") && everyone {
			for _, uids := range names {
				for _, u := range uids {
					want[u] = true
				}
			}
			break
		}
		for _, u := range names[n] {
			want[u] = true
		}
	}
	delete(want, ss.uid)
	if len(want) > 500 {
		return
	}
	// Blocks hold for mentions too: nobody who blocked the sender (or was blocked) gets their pushes
	blk := h.s.store.blockedWith(ss.uid)
	h.mu.Lock()
	for u := range want {
		if h.online(u) || blk[u] {
			delete(want, u)
		}
	}
	h.mu.Unlock()
	to := make([]string, 0, len(want))
	for u := range want {
		to = append(to, u)
	}
	sort.Strings(to)
	// One push a recipient per sender in mentionCooldown, and a cap a minute (limits.go): a flood of @name can't
	// bomb a phone or fill the queue others' pushes wait in
	all := everyone && everyoneSaid(found)
	for _, u := range p.mentions.allow(ss.uid, to, all) {
		p.notify(u, h.s.pushData(map[string]string{"kind": "mention", "title": msg.Name + " · #" + cname, "body": text, "from": ss.uid, "conv": map[bool]string{true: fmt.Sprintf("g:%d", comm), false: fmt.Sprintf("c:%d", ch)}[ch < 0], "comm": fmt.Sprint(comm)}))
	}
}

// everyoneSaid: the mentions include @everyone (or its Romanian forms).
func everyoneSaid(found [][]string) bool {
	for _, f := range found {
		if n := strings.ToLower(f[1]); n == "everyone" || n == "toti" || n == "toți" {
			return true
		}
	}
	return false
}

// pushData: what goes through Google to the phone. By default nothing of the message (who, what): only that there
// is one, and where, so the app opens it from this server. SV_PUSH_CONTENT=true sends the name and text too.
func (s *server) pushData(d map[string]string) map[string]string {
	out := d
	if !s.cfg.pushContent {
		if d["kind"] == "dm" {
			out = map[string]string{"kind": "dm"} // not even who wrote (conv names them): the app asks its server
		} else if d["kind"] == "event" {
			out = map[string]string{"kind": "event", "ev": d["ev"], "when": d["when"]} // not the title
		} else {
			out = map[string]string{"kind": d["kind"], "conv": d["conv"], "comm": d["comm"]}
		}
	}
	// Which server it's from (the app may know several): the host the invites name
	if u, err := url.Parse(s.cfg.inviteBase); err == nil && u.Host != "" {
		out["srv"] = u.Host
	}
	return out
}
