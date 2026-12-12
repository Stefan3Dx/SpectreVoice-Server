package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSearchDoesNotStallWrites: 300k messages over 20 channels, a search with no match running, and 20 ms into it a
// send and a history page, timed. Measures what the search costs everyone else (go test -run SearchDoesNotStall -v).
func TestSearchDoesNotStallWrites(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds 300k messages")
	}
	st, err := openStore(filepath.Join(t.TempDir(), "spectre.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	tx, err := st.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 300000; i++ {
		if _, err := tx.Exec(`INSERT INTO messages(conv,from_uid,from_name,text,at,enc,sys) VALUES(?,?,?,?,?,?,?)`,
			fmt.Sprint("c:", i%20), "u1", "U", strings.Repeat("lorem ipsum dolor sit amet ", 3)+fmt.Sprint(i), i, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var convs []string
	for i := 0; i < 20; i++ {
		convs = append(convs, fmt.Sprint("c:", i))
	}
	sendC, histC := make(chan time.Duration, 1), make(chan time.Duration, 1)
	go func() {
		time.Sleep(20 * time.Millisecond)
		t0 := time.Now()
		if err := st.addMessage(&chatMsg{To: "c:1", From: "u", Name: "U", Text: "x", At: 1}); err != nil {
			t.Error(err)
		}
		sendC <- time.Since(t0)
	}()
	go func() {
		time.Sleep(20 * time.Millisecond)
		t0 := time.Now()
		if h, err := st.history("c:3", 0, 50); err != nil || len(h) != 50 {
			t.Error(len(h), err)
		}
		histC <- time.Since(t0)
	}()
	t0 := time.Now()
	items, _, err := st.searchFor(convs, "needle", 0, 50)
	took := time.Since(t0)
	send, hist := <-sendC, <-histC
	t.Logf("search (no match, 300k msgs) %v (%d, %v); during it: addMessage %v, history page %v", took, len(items), err, send, hist)
	// A deadline in the middle of the scan interrupts it, and frees its slot and its connection
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, _, err := st.searchCtx(ctx, convs, "needle", 0, 50); !errors.Is(err, errSearchSlow) {
		t.Fatal(err)
	}
	if len(st.searches) != 0 || st.rd.Stats().InUse != 0 {
		t.Fatal(len(st.searches), st.rd.Stats().InUse)
	}
}

// within: f must finish within d (the guard is generous: before the read pool these hung forever).
func within(t *testing.T, what string, d time.Duration, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s: still waiting after %v", what, d)
	}
}

func readTestStore(t *testing.T) *store {
	t.Helper()
	st, err := openStore(filepath.Join(t.TempDir(), "spectre.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.close)
	if st.rd == st.db {
		t.Fatal("no read pool")
	}
	for i := 1; i <= 5; i++ {
		if err := st.addMessage(&chatMsg{To: "c:1", From: "u", Name: "U", Text: fmt.Sprint("hello ", i), At: int64(i)}); err != nil {
			t.Fatal(err)
		}
	}
	return st
}

// (a) Reads don't wait for the writer: with its one connection held, history, its two other forms and search answer.
func TestReadsDontWaitForWriter(t *testing.T) {
	st := readTestStore(t)
	c, err := st.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	within(t, "reads", 10*time.Second, func() {
		if h, err := st.history("c:1", 0, 10); err != nil || len(h) != 5 || h[0].Text != "hello 1" || h[4].Text != "hello 5" {
			t.Error("history", h, err)
		}
		if h, err := st.historyAfter("c:1", 2, 10); err != nil || len(h) != 3 || h[0].ID != 3 {
			t.Error("historyAfter", h, err)
		}
		if h, older, newer, err := st.historyAround("c:1", 3, 1); err != nil || len(h) != 2 || !older || !newer || h[0].ID != 3 || h[1].ID != 4 {
			t.Error("historyAround", h, older, newer, err)
		}
		if h, more, err := st.searchFor([]string{"c:1"}, "HELLO", 0, 3); err != nil || len(h) != 3 || !more || h[0].ID != 5 {
			t.Error("search", h, more, err)
		}
	})
}

// (b) A read in progress (an open row iteration on the read pool) doesn't hold up a send; (c) and the next read sees
// the message sent.
func TestWriteDuringOpenRead(t *testing.T) {
	st := readTestStore(t)
	rows, err := st.rd.Query(`SELECT id FROM messages ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() {
		t.Fatal("no rows")
	}
	m := &chatMsg{To: "c:1", From: "u", Name: "U", Text: "while reading", At: 6}
	within(t, "addMessage", 10*time.Second, func() {
		if err := st.addMessage(m); err != nil {
			t.Error(err)
		}
	})
	rows.Close()
	h, err := st.history("c:1", 0, 10)
	if err != nil || len(h) != 6 || h[5].ID != m.ID || h[5].Text != "while reading" {
		t.Fatal(h, err)
	}
	// Read-your-writes right after each send, many times over
	for i := 0; i < 50; i++ {
		m := &chatMsg{To: "c:2", From: "u", Name: "U", Text: "x", At: int64(i)}
		if err := st.addMessage(m); err != nil {
			t.Fatal(err)
		}
		if h, err := st.history("c:2", 0, 1); err != nil || len(h) != 1 || h[0].ID != m.ID {
			t.Fatal(i, h, err)
		}
	}
	// A deleted message is still blanked through the pool
	if _, err := st.db.Exec(`UPDATE messages SET deleted=1 WHERE id=?`, m.ID); err != nil {
		t.Fatal(err)
	}
	if h, _ := st.historyAfter("c:1", m.ID-1, 1); len(h) != 1 || !h[0].Del || h[0].Text != "" {
		t.Fatal(h)
	}
}

// (d) A search past its deadline is refused with a clear error and leaks neither its slot nor a connection; so is one
// that can't get a slot in time; the next search works.
func TestSearchDeadline(t *testing.T) {
	st := readTestStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for i := 0; i < 10; i++ {
		if _, _, err := st.searchCtx(ctx, []string{"c:1"}, "hello", 0, 10); !errors.Is(err, errSearchSlow) {
			t.Fatal(err)
		}
	}
	if len(st.searches) != 0 || st.rd.Stats().InUse != 0 {
		t.Fatal(len(st.searches), st.rd.Stats().InUse)
	}
	// Every slot taken: a search waits for one only as long as its deadline
	for i := 0; i < cap(st.searches); i++ {
		st.searches <- struct{}{}
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel2()
	if _, _, err := st.searchCtx(ctx2, []string{"c:1"}, "hello", 0, 10); !errors.Is(err, errSearchSlow) {
		t.Fatal(err)
	}
	for i := 0; i < cap(st.searches); i++ {
		<-st.searches
	}
	if h, _, err := st.searchFor([]string{"c:1"}, "hello", 0, 10); err != nil || len(h) != 5 {
		t.Fatal(h, err)
	}
	if cap(st.searches) >= readPoolSize {
		t.Fatal("searches could take the whole read pool")
	}
}

// (e) close lets go of the file: the folder can be removed (Windows refuses while a handle is open).
func TestStoreCloseReleasesFile(t *testing.T) {
	dir, err := os.MkdirTemp(t.TempDir(), "st")
	if err != nil {
		t.Fatal(err)
	}
	st, err := openStore(filepath.Join(dir, "spectre.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.history("c:1", 0, 10); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.searchFor([]string{"c:1"}, "hello", 0, 10); err != nil {
		t.Fatal(err)
	}
	st.close()
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
}
