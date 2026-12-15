package main

// Budgets for what one person can make the server do for everyone (Debug 4): chat lines kept and sent to a whole
// community, mention pushes to someone's phone, and the small ops that rebroadcast a member (name, state) or an
// event (event-rsvp).

import (
	"sync"
	"time"
	"unicode/utf8"
)

// Vars so tests can change them.
var (
	// Kept chat lines (say: channels, the server chat, plaintext private ones) per person, over all their sessions
	chatRate  = 2.0
	chatBurst = 10.0
	// A line longer than this costs chatLongCost
	chatLongRunes = 1000
	chatLongCost  = 3.0
	// name, state, event-rsvp: per session
	smallOpRate  = 2.0
	smallOpBurst = 5.0
	// Mention pushes: one a recipient per sender in this time, and so many recipients a minute per sender (the
	// permission-gated @everyone isn't counted against the latter)
	mentionCooldown = 30 * time.Second
	mentionPerMin   = 20.0
	// cf-mkdir: per session, and folders one person may make in a channel (those with "files" aren't limited)
	cfMkdirRate      = 1.0
	cfMkdirBurst     = 5.0
	cfMkdirPerPerson = 200
)

// chatPruneAt: past this many people in the chat budgets, the full ones go (a fresh one starts full: nothing changes).
const chatPruneAt = 4096

// chatLimiter: the chat budget of each person.
type chatLimiter struct {
	mu sync.Mutex
	m  map[string]*callBucket
}

// take: may uid keep a line of text now? Long lines cost more.
func (c *chatLimiter) take(uid, text string) bool {
	cost := 1.0
	if utf8.RuneCountInString(text) > chatLongRunes {
		cost = chatLongCost
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]*callBucket{}
	}
	if len(c.m) > chatPruneAt {
		for k, b := range c.m {
			if b.tokens+now.Sub(b.at).Seconds()*chatRate >= chatBurst {
				delete(c.m, k)
			}
		}
	}
	b := c.m[uid]
	if b == nil {
		b = &callBucket{tokens: chatBurst, at: now}
		c.m[uid] = b
	}
	b.tokens = min(chatBurst, b.tokens+now.Sub(b.at).Seconds()*chatRate)
	b.at = now
	if b.tokens < cost {
		return false
	}
	b.tokens -= cost
	return true
}

// mentionGate: which mention pushes a sender may still cause (pusher.mention).
type mentionGate struct {
	mu   sync.Mutex
	last map[string]time.Time   // "from\x00to": the last mention push
	per  map[string]*callBucket // from: recipients a minute
	at   time.Time              // last pruned
}

// allow filters to (the recipients of one message from from): those not pushed by from within mentionCooldown,
// and, unless all (a permitted @everyone), as many as from's per-minute budget still covers.
func (g *mentionGate) allow(from string, to []string, all bool) []string {
	now := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.last == nil {
		g.last, g.per = map[string]time.Time{}, map[string]*callBucket{}
	}
	if now.Sub(g.at) > time.Minute && (len(g.last) > chatPruneAt || len(g.per) > chatPruneAt) {
		g.at = now
		for k, t := range g.last {
			if now.Sub(t) >= mentionCooldown {
				delete(g.last, k)
			}
		}
		for k, b := range g.per {
			if b.tokens+now.Sub(b.at).Minutes()*mentionPerMin >= mentionPerMin {
				delete(g.per, k)
			}
		}
	}
	b := g.per[from]
	if b == nil {
		b = &callBucket{tokens: mentionPerMin, at: now}
		g.per[from] = b
	}
	b.tokens = min(mentionPerMin, b.tokens+now.Sub(b.at).Minutes()*mentionPerMin)
	b.at = now
	var out []string
	for _, u := range to {
		k := from + "\x00" + u
		if t, ok := g.last[k]; ok && now.Sub(t) < mentionCooldown {
			continue
		}
		if !all {
			if b.tokens < 1 {
				break
			}
			b.tokens--
		}
		g.last[k] = now
		out = append(out, u)
	}
	return out
}
