package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// seedReads fills the tables the read paths use: people, events with RSVPs, the Lei log, invites, channel files.
func seedReads(tb testing.TB, s *server, people, events int) {
	tb.Helper()
	db := s.store.db
	tx, err := db.Begin()
	if err != nil {
		tb.Fatal(err)
	}
	now := time.Now().UnixMilli()
	for i := 0; i < people; i++ {
		u := fmt.Sprintf("u%05d", i)
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO users(uid,pub,name,created,seen) VALUES(?,?,?,?,?)`, []any{u, "", "Person " + u, now, now}},
			{`INSERT INTO memberships(comm,uid,joined) VALUES(?,?,?)`, []any{spaceID, u, now}},
			{`INSERT INTO blocks(uid,other,at) VALUES(?,?,?)`, []any{u, fmt.Sprintf("u%05d", (i+1)%people), now}},
			{`INSERT INTO lei_log(at,by,to_uid,amount,reason,balance) VALUES(?,?,?,?,?,?)`, []any{now + int64(i), "u00000", u, 5, "x", 5}},
			{`INSERT INTO chfiles(ch,comm,parent,name,dir,size,by,at) VALUES(?,?,?,?,?,?,?,?)`, []any{7, spaceID, 0, "file " + u, 0, 10, u, now}},
		} {
			if _, err := tx.Exec(q.sql, q.args...); err != nil {
				tb.Fatal(q.sql, err)
			}
		}
	}
	for i := 0; i < events; i++ {
		res, err := tx.Exec(`INSERT INTO events(title,about,start,end_at,ch,by,created) VALUES(?,?,?,?,?,?,?)`, fmt.Sprint("Event ", i), "", now+int64(i)*3600_000, 0, 0, "u00000", now)
		if err != nil {
			tb.Fatal(err)
		}
		id, _ := res.LastInsertId()
		for j := 0; j < 20 && j < people; j++ {
			if _, err := tx.Exec(`INSERT INTO event_rsvp(event,uid,kind,at) VALUES(?,?,?,?)`, id, fmt.Sprintf("u%05d", j), "going", now); err != nil {
				tb.Fatal(err)
			}
		}
	}
	for i := 0; i < 50; i++ {
		if _, err := tx.Exec(`INSERT INTO invites(code,comm,channel,by,created) VALUES(?,?,?,?,?)`, fmt.Sprintf("code%04d", i), spaceID, 0, "u00000", now+int64(i)); err != nil {
			tb.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
}

// Each of the reads the lists make, as a func.
func readOps(s *server) map[string]func() error {
	st := s.store
	return map[string]func() error{
		"members page (directory)": func() error { _, _, err := s.hub.directory("u00001", ""); return err },
		"events list":              func() error { _, err := st.eventList("u00001", time.Now()); return err },
		"Lei log":                  func() error { st.leiLog(100); return nil },
		"channel files listing":    func() error { _, _, err := s.chfiles.contents(7, 0); return err },
		"invites list":             func() error { _, err := st.invitesOf(spaceID); return err },
		"blocks list":              func() error { st.blocksOf("u00001"); return nil },
	}
}

// With the one writer connection taken (a write in progress, however long) every list still answers: they read
// on the pool. Before, each of them queued behind the writer.
func TestListReadsDoNotWaitForWriter(t *testing.T) {
	s, _ := newTestServer(t, nil)
	seedReads(t, s, 50, 10)
	if s.store.rd == s.store.db {
		t.Fatal("no read pool")
	}
	conn, err := s.store.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for name, op := range readOps(s) {
		within(t, name, 2*time.Second, func() {
			if err := op(); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		})
	}
}

// The plan of each of those queries uses an index: none scans messages, memberships, event_rsvp or chfiles whole.
func TestReadQueryPlans(t *testing.T) {
	s, _ := newTestServer(t, nil)
	seedReads(t, s, 200, 20)
	now := time.Now().UnixMilli()
	const ev = `SELECT ` + eventCols + ` FROM events `
	queries := []struct {
		name, sql string
		args      []any
	}{
		{"members page", dirMembersSQL, []any{spaceID}},
		{"member roles", dirRolesSQL, []any{spaceID}},
		{"blocks list", blocksOfSQL, []any{"u00001"}},
		{"events now", ev + eventsNowSQL, []any{now - 8*24*3600_000, now, now, now, now, now, 250}},
		{"events past", ev + eventsPastSQL, []any{now, now, 55}},
		{"event counts", eventCountsSQL, []any{1}},
		{"my rsvps", eventMineSQL, []any{"u00001"}},
		{"Lei log", leiLogSQL, []any{100}},
		{"channel files", cfListSQL, []any{7, 0}},
		{"channel files path", cfPathSQL, []any{1}},
		{"channel files used", cfUsedSQL, []any{spaceID}},
		{"invites list", invitesOfSQL, []any{spaceID}},
	}
	// Tables that are large or grow without bound; reading one whole is what these must not do
	big := []string{"messages", "memberships", "event_rsvp", "chfiles", "lei_log", "users", "blocks", "invites", "events"}
	for _, q := range queries {
		plan := explain(t, s.store.rd, q.sql, q.args...)
		for _, line := range plan {
			for _, tbl := range big {
				// "SCAN memberships", "SCAN m" (an alias) are told apart by what the query names: check the alias too
				if strings.HasPrefix(line, "SCAN "+tbl) && !strings.Contains(line, "USING") {
					t.Errorf("%s: full scan: %s\n%s", q.name, line, strings.Join(plan, "\n"))
				}
			}
			if strings.HasPrefix(line, "SCAN ") && !strings.Contains(line, "USING") && !strings.Contains(q.sql, "ORDER BY l.id DESC LIMIT") {
				t.Errorf("%s: full scan: %s\n%s", q.name, line, strings.Join(plan, "\n"))
			}
		}
		t.Logf("%s: %s", q.name, strings.Join(plan, " | "))
	}
}

func explain(t *testing.T, db *sql.DB, q string, args ...any) []string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+q, args...)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		out = append(out, detail)
	}
	return out
}

// Latency of each read while writers commit batches without a pause (go test -run ListReadsUnderWrites -v):
// the numbers of the move to the read pool.
func TestListReadsUnderWrites(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds a busy server")
	}
	s, _ := newTestServer(t, nil)
	seedReads(t, s, 1000, 100)
	if os.Getenv("SV_READS_ON_WRITER") != "" { // the "before": every read on the writer connection, as it was
		defer func(rd *sql.DB) { _ = rd.Close() }(s.store.rd)
		s.store.rd = s.store.db
	}
	var stop atomic.Bool
	var wg sync.WaitGroup
	var batches atomic.Int64
	for w := 0; w < 3; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				tx, err := s.store.db.Begin()
				if err != nil {
					return
				}
				for i := 0; i < 300; i++ {
					_, _ = tx.Exec(`INSERT INTO messages(conv,from_uid,from_name,text,at,enc,sys) VALUES(?,?,?,?,?,?,?)`, "c:1", "u1", "U", strings.Repeat("x", 200), 1, "", "")
				}
				_ = tx.Commit()
				batches.Add(1)
			}
		}()
	}
	time.Sleep(200 * time.Millisecond)
	ops := readOps(s)
	names := make([]string, 0, len(ops))
	for n := range ops {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		var d []time.Duration
		for i := 0; i < 8; i++ {
			t0 := time.Now()
			if err := ops[n](); err != nil {
				t.Error(n, err)
			}
			d = append(d, time.Since(t0))
		}
		sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
		var sum time.Duration
		for _, x := range d {
			sum += x
		}
		t.Logf("%-26s mean %7.2f ms  p50 %7.2f  p95 %7.2f  max %7.2f", n, ms(sum/time.Duration(len(d))), ms(d[len(d)/2]), ms(d[len(d)-1]), ms(d[len(d)-1]))
	}
	stop.Store(true)
	wg.Wait()
	t.Logf("write batches during the run: %d", batches.Load())
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
