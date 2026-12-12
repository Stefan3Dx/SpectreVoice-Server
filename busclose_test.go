package main

import (
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// dirListing lists what is under dir (path, size, time), to see whether anything was written there.
func dirListing(t *testing.T, dir string) string {
	t.Helper()
	var out []string
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		out = append(out, fmt.Sprintf("%s %d %d", strings.TrimPrefix(p, dir), info.Size(), info.ModTime().UnixNano()))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return strings.Join(out, "\n")
}

// CI (-race, Linux): "TempDir RemoveAll cleanup: unlinkat …/bus: directory not empty" after TestOwnerGivesLei.
// A bus socket is hijacked, so the test server's Close (as http.Server.Shutdown) doesn't wait for it: when the
// client closed it at the test's end, the server's last-out save (leave) ran after the cleanup, into a folder
// being removed, and a failed save was then retried by a saver that never stopped. Now the cleanup (and a
// shutdown) closes the bus: the open sockets close and save, the saver stops, nothing is written after.
func TestBusNothingWrittenAfterClose(t *testing.T) {
	data, err := os.MkdirTemp("", "svbusclose")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(data)
	s, err := newServer(config{data: data, name: "Test", maxUsers: 50, udpMin: 40000, udpMax: 40400, maxRooms: 4, maxSubs: 10, maxSpaces: 4})
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(s.handler())
	closed := false
	defer func() {
		if !closed {
			closeTestServer(s, hs)
		}
	}()
	ana, _ := dialV(t, hs, newKey(t), "Ana", "")
	defer ana.ws.Close()
	u := "ws" + strings.TrimPrefix(hs.URL, "http") + "/bus?space=" + mainSpace + "&token=" + url.QueryEscape(s.makeToken(ana.uid))
	ws, _, err := websocket.DefaultDialer.Dial(u, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	var m map[string]any
	if ws.ReadJSON(&m) != nil || m["t"] != "state" {
		t.Fatal(m)
	}
	_ = ws.WriteJSON(map[string]any{"t": "put", "kind": "scores", "id": ana.uid, "v": map[string]any{"n": 7}})
	for m["t"] != "put" {
		m = nil
		if err := ws.ReadJSON(&m); err != nil {
			t.Fatal(err)
		}
		if m["t"] == "error" {
			t.Fatal(m)
		}
	}

	// The client still holds its socket when the server is cleaned up (as a test's deferred Close)
	closeTestServer(s, hs)
	closed = true
	busDir := filepath.Join(data, "bus")
	saved, err := os.ReadFile(spaceFile(busDir, mainSpace))
	if err != nil || !strings.Contains(string(saved), `"n":7`) {
		t.Fatalf("the open space wasn't saved at the close: %s %v", saved, err)
	}
	before := dirListing(t, busDir)
	_ = ws.Close()
	_ = ana.ws.Close()
	time.Sleep(500 * time.Millisecond)
	if after := dirListing(t, busDir); after != before {
		t.Fatalf("written in the bus folder after the close:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	select {
	case <-s.bus.saverDone:
	case <-time.After(time.Second):
		t.Fatal("the bus saver still runs after the close")
	}
	// A second close (shutdown, then the cleanup) is harmless
	s.bus.close()
}
