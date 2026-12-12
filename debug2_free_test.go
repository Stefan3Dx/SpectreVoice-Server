//go:build !plus

package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// d2PlusRig: a server with an active donation and a donation service that counts its Plus downloads. The loop is
// stopped (the donation taken away) and the test's hooks put back at the end.
func d2PlusRig(t *testing.T, exec func(string) error) (*server, *fakeLS, *atomic.Int32) {
	t.Helper()
	// upgradeRetry is left alone: a loop another test left behind (its service gone) sleeps on it. No download
	// fails here, so only the exec back-off is shortened.
	oldExec, oldExecRetry := execPlus, upgradeExecRetry
	execPlus, upgradeExecRetry = exec, 5*time.Millisecond
	ls := newFakeLS(t)
	var downloads atomic.Int32
	target, _ := url.Parse(ls.URL)
	proxy := httputil.NewSingleHostReverseProxy(target)
	counting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/plus" {
			downloads.Add(1)
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(counting.Close)
	s, _ := newTestServer(t, func(c *config) { c.licenseURL = counting.URL; c.vendorKey = ls.vendor; c.owners = "" })
	t.Cleanup(func() {
		s.lic.mu.Lock()
		s.lic.tokens = map[string]*slotClaims{}
		s.lic.mu.Unlock()
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			s.lic.upMu.Lock()
			going := s.lic.upgrading
			s.lic.upMu.Unlock()
			if !going {
				break
			}
			if time.Now().After(end) {
				t.Error("the upgrade loop didn't end")
				return
			}
		}
		execPlus, upgradeExecRetry = oldExec, oldExecRetry
	})
	sl := 150
	exp := time.Now().Add(24 * time.Hour).UnixMilli()
	ls.mu.Lock()
	ls.grants[s.lic.fp] = []fakeGrant{{lic: "D-d2", slots: sl, exp: exp, hw: s.lic.hw}}
	ls.mu.Unlock()
	if err := s.lic.add(ls.sign(slotClaims{V: 2, Lic: "D-d2", Tier: "gift", Srv: s.lic.fp, Hw: s.lic.hw, Exp: exp, Slots: &sl})); err != nil {
		t.Fatal(err)
	}
	return s, ls, &downloads
}

// d2KeepPlus puts a genuine Plus build of version ver in data/bin, as fetchPlus leaves one.
func d2KeepPlus(t *testing.T, data string, ls *fakeLS, ver string) string {
	t.Helper()
	dir := filepath.Join(data, "bin")
	_ = os.MkdirAll(dir, 0o750)
	body := []byte("#!/bin/sh\necho kept " + ver + "\n")
	h := sha256.Sum256(body)
	sum := hex.EncodeToString(h[:])
	m := plusMeta{Version: ver, Arch: runtime.GOARCH, SHA256: sum, Sig: base64.RawURLEncoding.EncodeToString(signRaw(ls.vk, plusSigned(ver, runtime.GOARCH, sum)))}
	path := filepath.Join(dir, plusName)
	if err := os.WriteFile(path, body, 0o750); err != nil {
		t.Fatal(err)
	}
	mb, _ := json.Marshal(m)
	if err := os.WriteFile(path+".json", mb, 0o640); err != nil {
		t.Fatal(err)
	}
	return path
}

// d2RunLoop runs the upgrade loop until it ends by itself (the build ran).
func d2RunLoop(t *testing.T, s *server) {
	t.Helper()
	done := make(chan struct{})
	go func() { s.lic.upgradeLoop(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the upgrade loop didn't end")
	}
}

// server-d2-5: when the Plus build can't be run in place, it is downloaded once, not on every pass.
func TestDebug2PlusExecFailsDownloadsOnce(t *testing.T) {
	var execs atomic.Int32
	var paths atomic.Value
	s, _, downloads := d2PlusRig(t, func(p string) error {
		paths.Store(p)
		execs.Add(1)
		return errors.New("not supported by windows")
	})
	go s.lic.upgradeLoop()
	for end := time.Now().Add(5 * time.Second); execs.Load() < 5; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("exec tried %d times", execs.Load())
		}
	}
	if n := downloads.Load(); n != 1 {
		t.Fatalf("%d downloads for %d passes", n, execs.Load())
	}
	if p := paths.Load(); p != filepath.Join(s.cfg.data, "bin", plusName) {
		t.Fatalf("ran %v", p)
	}
	if err := s.lic.upgradeErr(); err == nil || !strings.Contains(err.Error(), "not supported by windows") {
		t.Fatalf("upgradeErr: %v", err)
	}
}

// server-d2-5: a genuine kept build of this version is run without downloading.
func TestDebug2PlusKeptNotDownloaded(t *testing.T) {
	ran := make(chan string, 4)
	s, ls, downloads := d2PlusRig(t, func(p string) error { ran <- p; return nil })
	kept := d2KeepPlus(t, s.cfg.data, ls, "9.9.9")
	d2RunLoop(t, s)
	if n := downloads.Load(); n != 0 {
		t.Fatalf("%d downloads with a genuine build kept", n)
	}
	if p := <-ran; p != kept {
		t.Fatalf("ran %q", p)
	}
}

// server-d2-5: a kept build older than this server is replaced by a download.
func TestDebug2PlusOlderKeptDownloaded(t *testing.T) {
	oldVer := version
	version = "1.0.0"
	t.Cleanup(func() { version = oldVer })
	ran := make(chan string, 4)
	s, ls, downloads := d2PlusRig(t, func(p string) error { ran <- p; return nil })
	d2KeepPlus(t, s.cfg.data, ls, "0.5.0")
	d2RunLoop(t, s)
	if n := downloads.Load(); n != 1 {
		t.Fatalf("%d downloads with an older build kept", n)
	}
	<-ran
	if _, m, err := verifyPlus(s.cfg.data, s.lic.vendor); err != nil || m.Version != "9.9.9" {
		t.Fatal(err, m)
	}
}
