package main

// What the server keeps in SQLite (<data>/spectre.db): people (by uid), the channel tree, chat history.

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite"
)

type role string

const (
	roleMember role = ""
	roleMod    role = "mod"
	roleAdmin  role = "admin"
	roleOwner  role = "owner"
)

var roleRank = map[role]int{roleMember: 0, roleMod: 1, roleAdmin: 2, roleOwner: 3}

func (r role) atLeast(o role) bool { return roleRank[r] >= roleRank[o] }

func validRole(r string) bool { _, ok := roleRank[role(r)]; return ok }

type channel struct {
	ID       int64  `json:"id"`
	Comm     int64  `json:"comm"`
	Parent   int64  `json:"parent"`
	Name     string `json:"name"`
	Topic    string `json:"topic,omitempty"`
	Pos      int    `json:"pos"`
	MaxUsers int    `json:"max,omitempty"`
	Default  bool   `json:"default,omitempty"`
	HasPass  bool   `json:"locked,omitempty"`
	// The voice's quality level here (0: the server's default; see quality.go), capped by the server's tier
	Quality int `json:"quality,omitempty"`
	// An emoji before the name, a picture (https URL) for its page
	Icon string `json:"icon,omitempty"`
	Pic  string `json:"pic,omitempty"`
	// "": a voice channel (with its own chat); "text": a chat channel, nobody joins; "spacer": a line between channels
	Kind string `json:"kind,omitempty"`
	// Moderated: only those allowed (mute_voice) and those they let talk are heard
	Moderated bool `json:"moderated,omitempty"`
	// A temporary channel (tempch.go): only in memory, made by Owner (its channel admin), gone once empty a while
	Temp       bool   `json:"temp,omitempty"`
	Owner      string `json:"owner,omitempty"`
	pass       string // bcrypt
	emptySince time.Time
}

type chatMsg struct {
	ID   int64  `json:"id"`
	To   string `json:"to"`
	From string `json:"from"`
	Name string `json:"name"`
	Text string `json:"text"`
	At   int64  `json:"at"`
	Edit int64  `json:"edit,omitempty"`
	Del  bool   `json:"del,omitempty"`
	// An end-to-end encrypted private message (e2e.go): the sender's envelope, opaque here; Text is "" then
	Enc string `json:"e2e,omitempty"`
	// A line the server writes itself (calls.go: a call's "Missed call", "Call · 12 min"), JSON; never edited
	Sys string `json:"sys,omitempty"`
}

// msgCols: a message row as chatMsg scans it.
const msgCols = "id,conv,from_uid,from_name,text,at,edited,deleted,enc,sys"

type store struct {
	db *sql.DB // the one writer connection: every write, transaction and read-then-write goes here
	// rd: a pool of read-only connections (query_only) for history and search, so a long search doesn't hold up
	// sends and history loads behind the writer; WAL lets them read while it writes. st.db when it couldn't be opened.
	rd *sql.DB
	// searches: at most this many searches at once (searchFor), fewer than rd's connections, so searches never take
	// all of them from history loads
	searches chan struct{}
	mu       sync.Mutex
	roles    map[string]role // cached
	// roleGen counts setRole's changes to roles, so a loadRole that read the database before one doesn't undo it
	roleGen uint64
}

const schema = `
CREATE TABLE IF NOT EXISTS users(uid TEXT PRIMARY KEY, pub TEXT NOT NULL, name TEXT NOT NULL DEFAULT '', role TEXT NOT NULL DEFAULT '', created INTEGER NOT NULL, seen INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS user_state(uid TEXT PRIMARY KEY, last_comm INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS channels(id INTEGER PRIMARY KEY, parent INTEGER NOT NULL DEFAULT 0, name TEXT NOT NULL, topic TEXT NOT NULL DEFAULT '', pos INTEGER NOT NULL DEFAULT 0, pass TEXT NOT NULL DEFAULT '', max_users INTEGER NOT NULL DEFAULT 0, is_default INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS messages(id INTEGER PRIMARY KEY, conv TEXT NOT NULL, from_uid TEXT NOT NULL, from_name TEXT NOT NULL, text TEXT NOT NULL, at INTEGER NOT NULL, edited INTEGER NOT NULL DEFAULT 0, deleted INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS messages_conv ON messages(conv, id);
CREATE INDEX IF NOT EXISTS messages_from ON messages(from_uid);
CREATE TABLE IF NOT EXISTS e2e_devices(uid TEXT NOT NULL, dev TEXT NOT NULL, rec TEXT NOT NULL, ts INTEGER NOT NULL, seen INTEGER NOT NULL, PRIMARY KEY(uid, dev));
CREATE TABLE IF NOT EXISTS dm_convs(uid TEXT NOT NULL, other TEXT NOT NULL, conv TEXT NOT NULL, PRIMARY KEY(uid, other)) WITHOUT ROWID;
`

func openStore(path string) (*store, error) {
	// synchronous(NORMAL): in WAL the database stays consistent after any crash; only the last commits before an OS
	// crash or power loss can be lost (a process crash loses nothing). FULL would fsync on every commit.
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // one writer connection (SQLite serialises writes anyway), plus the read pool (st.rd) for history and search
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	st := &store{db: db, roles: map[string]role{}, searches: make(chan struct{}, searchConcurrency)}
	// End-to-end encrypted private messages (e2e.go): their envelope, in a column of its own
	if !st.hasColumn("messages", "enc") {
		if _, err := db.Exec(`ALTER TABLE messages ADD COLUMN enc TEXT NOT NULL DEFAULT ''`); err != nil {
			return nil, fmt.Errorf("schema: %w", err)
		}
	}
	// The server's own lines (calls.go)
	if !st.hasColumn("messages", "sys") {
		if _, err := db.Exec(`ALTER TABLE messages ADD COLUMN sys TEXT NOT NULL DEFAULT ''`); err != nil {
			return nil, fmt.Errorf("schema: %w", err)
		}
	}
	if err := st.backfillDMConvs(); err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	var n int
	_ = db.QueryRow(`SELECT COUNT(*) FROM channels`).Scan(&n)
	if n == 0 {
		// A new server: one channel everyone lands in, and an AFK one
		_, _ = db.Exec(`INSERT INTO channels(parent,name,pos,is_default) VALUES(0,'Lobby',0,1),(0,'AFK',100,0)`)
	}
	rows, err := db.Query(`SELECT uid, role FROM users WHERE role != ''`)
	if err == nil {
		for rows.Next() {
			var u, r string
			if rows.Scan(&u, &r) == nil {
				st.roles[u] = role(r)
			}
		}
		rows.Close()
	}
	// The read pool, opened after the schema and its migrations ran on the writer. query_only rather than mode=ro: a
	// mode=ro connection in WAL depends on the -shm/-wal files in more ways, one more thing to fail on odd volumes.
	st.rd = db
	if rd, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=query_only(1)"); err != nil {
		log.Printf("store: no read pool (%v): history and search share the writer", err)
	} else if err := rd.Ping(); err != nil {
		_ = rd.Close()
		log.Printf("store: no read pool (%v): history and search share the writer", err)
	} else {
		rd.SetMaxOpenConns(readPoolSize)
		rd.SetMaxIdleConns(readPoolSize)
		st.rd = rd
	}
	return st, nil
}

const (
	readPoolSize      = 4
	searchConcurrency = 2 // < readPoolSize
)

func (st *store) close() {
	if st.rd != nil && st.rd != st.db {
		_ = st.rd.Close()
	}
	_ = st.db.Close()
}

// seen records a proven uid (its key and name) and gives its role.
func (st *store) seen(uid, pub, name string) role {
	now := time.Now().UnixMilli()
	_, _ = st.db.Exec(`INSERT INTO users(uid,pub,name,created,seen) VALUES(?,?,?,?,?) ON CONFLICT(uid) DO UPDATE SET name=excluded.name, seen=excluded.seen`, uid, pub, name, now, now)
	return st.loadRole(uid)
}

// known: has uid signed in here before (a users row)? On a database error yes: a hiccup never turns people away.
func (st *store) known(uid string) bool {
	var n int
	err := st.db.QueryRow(`SELECT 1 FROM users WHERE uid=?`, uid).Scan(&n)
	return err == nil || !errors.Is(err, sql.ErrNoRows)
}

// loadRole reads a uid's role from the database again and keeps it in the cache: the role command (main.go)
// writes it from another process while this one runs. On a database error the cached one stays.
func (st *store) loadRole(uid string) role {
	st.mu.Lock()
	gen := st.roleGen
	st.mu.Unlock()
	var r string
	err := st.db.QueryRow(`SELECT role FROM users WHERE uid=?`, uid).Scan(&r)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return st.role(uid)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.roleGen != gen {
		return st.roles[uid] // changed here meanwhile: that one is newer
	}
	if role(r) == roleMember {
		delete(st.roles, uid)
	} else {
		st.roles[uid] = role(r)
	}
	return role(r)
}

func (st *store) role(uid string) role {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.roles[uid]
}

func (st *store) setRole(uid string, r role) error {
	res, err := st.db.Exec(`UPDATE users SET role=? WHERE uid=?`, string(r), uid)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// Not seen yet: kept anyway, so an owner can be named before they first connect
		if _, err := st.db.Exec(`INSERT INTO users(uid,pub,role,created,seen) VALUES(?, '', ?, ?, 0)`, uid, string(r), time.Now().UnixMilli()); err != nil {
			return err
		}
	}
	st.mu.Lock()
	st.roleGen++
	if r == roleMember {
		delete(st.roles, uid)
	} else {
		st.roles[uid] = r
	}
	st.mu.Unlock()
	return nil
}

func (st *store) userName(uid string) string {
	var n string
	_ = st.rd.QueryRow(`SELECT name FROM users WHERE uid=?`, uid).Scan(&n)
	return n
}

func (st *store) channels() ([]*channel, error) {
	rows, err := st.db.Query(`SELECT id,comm,parent,name,topic,pos,pass,max_users,is_default,quality,icon,pic,kind,moderated FROM channels ORDER BY parent,pos,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*channel
	for rows.Next() {
		c := &channel{}
		var def, mod int
		if err := rows.Scan(&c.ID, &c.Comm, &c.Parent, &c.Name, &c.Topic, &c.Pos, &c.pass, &c.MaxUsers, &def, &c.Quality, &c.Icon, &c.Pic, &c.Kind, &mod); err != nil {
			return nil, err
		}
		c.Default = def == 1
		c.Moderated = mod == 1
		c.HasPass = c.pass != ""
		out = append(out, c)
	}
	return out, rows.Err()
}

func hashPass(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	if len(p) > 72 {
		return "", errors.New("password too long")
	}
	h, err := bcrypt.GenerateFromPassword([]byte(p), bcrypt.DefaultCost)
	return string(h), err
}

func (c *channel) passOK(p string) bool {
	return c.pass == "" || bcrypt.CompareHashAndPassword([]byte(c.pass), []byte(p)) == nil
}

func (st *store) saveChannel(c *channel) error {
	def := 0
	if c.Default {
		def = 1
	}
	if c.Default {
		if _, err := st.db.Exec(`UPDATE channels SET is_default=0 WHERE comm=?`, c.Comm); err != nil {
			return err
		}
	}
	if c.ID == 0 {
		res, err := st.db.Exec(`INSERT INTO channels(parent,name,topic,pos,pass,max_users,is_default,comm,quality,icon,pic,kind,moderated) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, c.Parent, c.Name, c.Topic, c.Pos, c.pass, c.MaxUsers, def, c.Comm, c.Quality, c.Icon, c.Pic, c.Kind, b2i(c.Moderated))
		if err != nil {
			return err
		}
		c.ID, _ = res.LastInsertId()
		return nil
	}
	_, err := st.db.Exec(`UPDATE channels SET parent=?,name=?,topic=?,pos=?,pass=?,max_users=?,is_default=?,quality=?,icon=?,pic=?,kind=?,moderated=? WHERE id=?`, c.Parent, c.Name, c.Topic, c.Pos, c.pass, c.MaxUsers, def, c.Quality, c.Icon, c.Pic, c.Kind, b2i(c.Moderated), c.ID)
	return err
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// migrateChannels adds the columns newer servers keep for a channel.
func (st *store) migrateChannels() error {
	for _, c := range []struct{ name, def string }{
		{"quality", "INTEGER NOT NULL DEFAULT 0"}, {"icon", "TEXT NOT NULL DEFAULT ''"}, {"pic", "TEXT NOT NULL DEFAULT ''"},
		{"kind", "TEXT NOT NULL DEFAULT ''"}, {"moderated", "INTEGER NOT NULL DEFAULT 0"},
	} {
		if !st.hasColumn("channels", c.name) {
			if _, err := st.db.Exec(`ALTER TABLE channels ADD COLUMN ` + c.name + ` ` + c.def); err != nil {
				return err
			}
		}
	}
	return nil
}

func (st *store) deleteChannel(id int64) error { return st.deleteChannels([]int64{id}) }

// deleteChannels deletes channels, their messages and bans in one step: all of them, or (an error) none.
func (st *store) deleteChannels(ids []int64) error {
	// Asked before the transaction: the one connection is the transaction's until it ends
	var mods int
	_ = st.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='mods'`).Scan(&mods)
	tx, err := st.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, id := range ids {
		if _, err := tx.Exec(`DELETE FROM channels WHERE id=?`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM messages WHERE conv=?`, chanConv(id)); err != nil {
			return err
		}
		if mods > 0 {
			if _, err := tx.Exec(`DELETE FROM mods WHERE kind='ch-ban' AND ch=?`, id); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func chanConv(id int64) string { return fmt.Sprintf("c:%d", id) }

// dmConv names the private conversation of two uids, the same whoever writes.
func dmConv(a, b string) string {
	if a > b {
		a, b = b, a
	}
	return "d:" + a + ":" + b
}

// dmOther gives the other uid of a private conversation, or "" when uid isn't in it.
func dmOther(conv, uid string) string {
	rest, ok := strings.CutPrefix(conv, "d:")
	if !ok {
		return ""
	}
	a, b, ok := strings.Cut(rest, ":")
	switch {
	case !ok:
		return ""
	case a == uid:
		return b
	case b == uid:
		return a
	}
	return ""
}

func (st *store) addMessage(m *chatMsg) error {
	const ins = `INSERT INTO messages(conv,from_uid,from_name,text,at,enc,sys) VALUES(?,?,?,?,?,?,?)`
	a, b, dm := dmPair(m.To)
	if !dm {
		res, err := st.db.Exec(ins, m.To, m.From, m.Name, m.Text, m.At, m.Enc, m.Sys)
		if err != nil {
			return err
		}
		m.ID, _ = res.LastInsertId()
		return nil
	}
	// A private message: the conversation is listed for both (dm_convs, what dms reads) in the same step
	tx, err := st.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(ins, m.To, m.From, m.Name, m.Text, m.At, m.Enc, m.Sys)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO dm_convs(uid,other,conv) VALUES(?1,?2,?3),(?2,?1,?3)`, a, b, m.To); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	m.ID, _ = res.LastInsertId()
	return nil
}

// dmPair splits a private conversation's name (dmConv) into its two uids; false for any other conversation. A uid
// never holds ':' (uidOf: base64url).
func dmPair(conv string) (a, b string, ok bool) {
	rest, ok := strings.CutPrefix(conv, "d:")
	if !ok {
		return "", "", false
	}
	a, b, ok = strings.Cut(rest, ":")
	if !ok || a == "" || b == "" || strings.Contains(b, ":") {
		return "", "", false
	}
	return a, b, true
}

// backfillDMConvs lists in dm_convs the private conversations a database from before it already holds (every
// start; INSERT OR IGNORE, so a second run changes nothing). An index range on messages_conv, not a scan.
func (st *store) backfillDMConvs() error {
	rows, err := st.db.Query(`SELECT DISTINCT conv FROM messages WHERE conv >= 'd:' AND conv < 'd;'`)
	if err != nil {
		return err
	}
	var convs []string
	for rows.Next() {
		var c string
		if rows.Scan(&c) == nil {
			convs = append(convs, c)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(convs) == 0 {
		return nil
	}
	tx, err := st.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, c := range convs {
		a, b, ok := dmPair(c)
		if !ok {
			continue
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO dm_convs(uid,other,conv) VALUES(?1,?2,?3),(?2,?1,?3)`, a, b, c); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// history gives up to limit messages of conv older than before (0: the newest), oldest first.
func (st *store) history(conv string, before int64, limit int) ([]chatMsg, error) {
	if before <= 0 {
		before = 1 << 62
	}
	rows, err := st.rd.Query(`SELECT `+msgCols+` FROM messages WHERE conv=? AND id<? ORDER BY id DESC LIMIT ?`, conv, before, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []chatMsg
	for rows.Next() {
		var m chatMsg
		var del int
		if err := rows.Scan(&m.ID, &m.To, &m.From, &m.Name, &m.Text, &m.At, &m.Edit, &del, &m.Enc, &m.Sys); err != nil {
			return nil, err
		}
		if del == 1 {
			m.Del, m.Text, m.Enc = true, "", ""
		}
		out = append(out, m)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, rows.Err()
}

func (st *store) scanMessages(rows *sql.Rows) ([]chatMsg, error) {
	defer rows.Close()
	var out []chatMsg
	for rows.Next() {
		var m chatMsg
		var del int
		if err := rows.Scan(&m.ID, &m.To, &m.From, &m.Name, &m.Text, &m.At, &m.Edit, &del, &m.Enc, &m.Sys); err != nil {
			return nil, err
		}
		if del == 1 {
			m.Del, m.Text, m.Enc = true, "", ""
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// historyAfter gives up to limit messages of conv newer than after, oldest first (an app catching up).
func (st *store) historyAfter(conv string, after int64, limit int) ([]chatMsg, error) {
	rows, err := st.rd.Query(`SELECT `+msgCols+` FROM messages WHERE conv=? AND id>? ORDER BY id ASC LIMIT ?`, conv, after, limit)
	if err != nil {
		return nil, err
	}
	return st.scanMessages(rows)
}

// historyAround gives up to half messages up to and including id and half after it, oldest first, and whether
// older and newer ones exist beyond them.
func (st *store) historyAround(conv string, id int64, half int) (items []chatMsg, older, newer bool, err error) {
	rows, err := st.rd.Query(`SELECT `+msgCols+` FROM messages WHERE conv=? AND id<=? ORDER BY id DESC LIMIT ?`, conv, id, half+1)
	if err != nil {
		return nil, false, false, err
	}
	before, err := st.scanMessages(rows)
	if err != nil {
		return nil, false, false, err
	}
	if older = len(before) > half; older {
		before = before[:half]
	}
	for i, j := 0, len(before)-1; i < j; i, j = i+1, j-1 {
		before[i], before[j] = before[j], before[i]
	}
	rows, err = st.rd.Query(`SELECT `+msgCols+` FROM messages WHERE conv=? AND id>? ORDER BY id ASC LIMIT ?`, conv, id, half+1)
	if err != nil {
		return nil, false, false, err
	}
	after, err := st.scanMessages(rows)
	if err != nil {
		return nil, false, false, err
	}
	if newer = len(after) > half; newer {
		after = after[:half]
	}
	return append(before, after...), older, newer, nil
}

func (st *store) message(id int64) (*chatMsg, error) {
	var m chatMsg
	var del int
	err := st.db.QueryRow(`SELECT `+msgCols+` FROM messages WHERE id=?`, id).Scan(&m.ID, &m.To, &m.From, &m.Name, &m.Text, &m.At, &m.Edit, &del, &m.Enc, &m.Sys)
	if err != nil {
		return nil, err
	}
	m.Del = del == 1
	return &m, nil
}

func (st *store) editMessage(id int64, text string, at int64) error {
	_, err := st.db.Exec(`UPDATE messages SET text=?, edited=? WHERE id=?`, text, at, id)
	return err
}

func (st *store) deleteMessage(id int64) error {
	_, err := st.db.Exec(`UPDATE messages SET text='', enc='', deleted=1 WHERE id=?`, id)
	return err
}

type dmSummary struct {
	With string  `json:"with"`
	Name string  `json:"name"`
	Last chatMsg `json:"last"`
	// What they read of it (people.go): the last id, and how many of the other's messages came after
	Read    int64 `json:"read"`
	Unread  int   `json:"unread"`
	Blocked bool  `json:"blocked,omitempty"`
}

// dmsQuery: uid's private conversations (dm_convs) with their newest message, the most recent first. Index lookups
// only (dm_convs' key, messages_conv per conversation): never a scan of messages. A listed conversation with no
// message left joins nothing and is not shown.
const dmsQuery = `SELECT m.id,m.conv,m.from_uid,m.from_name,m.text,m.at,m.edited,m.deleted,m.enc,m.sys FROM dm_convs d
		JOIN messages m ON m.id=(SELECT MAX(id) FROM messages WHERE conv=d.conv)
		WHERE d.uid=? ORDER BY m.id DESC LIMIT ?`

// dms lists uid's private conversations, the most recent first. On the read pool: the writer stays free for sends.
func (st *store) dms(uid string, limit int) ([]dmSummary, error) {
	rows, err := st.rd.Query(dmsQuery, uid, limit)
	if err != nil {
		return nil, err
	}
	var out []dmSummary
	for rows.Next() {
		var m chatMsg
		var del int
		if err := rows.Scan(&m.ID, &m.To, &m.From, &m.Name, &m.Text, &m.At, &m.Edit, &del, &m.Enc, &m.Sys); err != nil {
			rows.Close()
			return nil, err
		}
		if del == 1 {
			m.Del, m.Text, m.Enc = true, "", ""
		}
		out = append(out, dmSummary{With: dmOther(m.To, uid), Last: m})
	}
	rows.Close()
	for i := range out {
		_ = st.rd.QueryRow(`SELECT name FROM users WHERE uid=?`, out[i].With).Scan(&out[i].Name)
	}
	return out, nil
}

// wipeUser forgets what the server keeps about uid (its account deletion): its messages and its row.
func (st *store) wipeUser(uid string) (int, error) {
	// Their messages anywhere, and both sides of their private conversations (found in dm_convs, never by a
	// pattern over conv: no scan of messages, and no '_' in a uid matching other people's conversations)
	rows, err := st.db.Query(`SELECT conv FROM dm_convs WHERE uid=?`, uid)
	if err != nil {
		return 0, err
	}
	var convs []string
	for rows.Next() {
		var c string
		if rows.Scan(&c) == nil {
			convs = append(convs, c)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	tx, err := st.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var n int64
	res, err := tx.Exec(`DELETE FROM messages WHERE from_uid=?`, uid)
	if err != nil {
		return 0, err
	}
	k, _ := res.RowsAffected()
	n += k
	for _, c := range convs {
		res, err := tx.Exec(`DELETE FROM messages WHERE conv=?`, c)
		if err != nil {
			return 0, err
		}
		k, _ := res.RowsAffected()
		n += k
	}
	if _, err := tx.Exec(`DELETE FROM dm_convs WHERE uid=?1 OR other=?1`, uid); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}

	// What else the server keeps about them: devices for push, where they're a member (not what they own),
	// their roles there, where they were last. Bans stay (they're the community's, not the person's).
	for _, q := range []string{
		`DELETE FROM push_tokens WHERE uid=?`,
		`DELETE FROM dm_reads WHERE uid=?`,
		`DELETE FROM blocks WHERE uid=?1 OR other=?1`,
		`DELETE FROM e2e_devices WHERE uid=?`,
		`DELETE FROM event_rsvp WHERE uid=?`,
		`DELETE FROM event_mute WHERE uid=?`,
		`DELETE FROM member_roles WHERE uid=?`,
		`DELETE FROM memberships WHERE uid=? AND comm NOT IN (SELECT id FROM communities WHERE owner=?1)`,
		`DELETE FROM user_state WHERE uid=?`,
		`DELETE FROM comm_requests WHERE uid=?`,
		`DELETE FROM admitted WHERE uid=?`,
		`UPDATE sounds SET by_uid='', by_name='' WHERE by_uid=?`,
		`DELETE FROM users WHERE uid=? AND role=''`,
	} {
		if _, err := st.db.Exec(q, uid); err != nil && !strings.Contains(err.Error(), "no such table") {
			return int(n), err
		}
	}
	return int(n), nil
}

// namesIn: the members of comm by the names they go by (lower case), for mentions.
func (st *store) namesIn(comm int64) (map[string][]string, error) {
	rows, err := st.db.Query(`SELECT u.uid, u.name FROM users u JOIN memberships m ON m.uid=u.uid WHERE m.comm=?`, comm)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var u, n string
		if rows.Scan(&u, &n) == nil && n != "" {
			k := strings.ToLower(n)
			out[k] = append(out[k], u)
		}
	}
	return out, rows.Err()
}

// hasColumnValue: some row of table has col = v.
func (st *store) hasColumnValue(table, col, v string) bool {
	var n int
	_ = st.db.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE `+col+` = ?`, v).Scan(&n)
	return n > 0
}
