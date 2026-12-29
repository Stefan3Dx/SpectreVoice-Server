package main

import (
	"archive/tar"
	"compress/gzip"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 1024 MB files of any type (1.0.19): the limits, the deadline, the disk guard, the welcome, the old defaults.

// zeros is n bytes of 0, read without holding them.
type zeros struct{ n int64 }

func (z *zeros) Read(p []byte) (int, error) {
	if z.n <= 0 {
		return 0, io.EOF
	}
	k := int64(len(p))
	if k > z.n {
		k = z.n
	}
	clear(p[:k])
	z.n -= k
	return int(k), nil
}

func bigPost(t *testing.T, base, tok, name string, n int64) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, base+"/files?token="+url.QueryEscape(tok)+"&name="+url.QueryEscape(name), &zeros{n})
	req.ContentLength = n
	res, err := (&http.Client{Timeout: 5 * time.Minute}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

func TestUploadDeadlineScales(t *testing.T) {
	if d := uploadDeadline(100 << 20); d < upMaxTime {
		t.Fatalf("100 MB: %v", d)
	}
	if d := uploadDeadline(1 << 30); d > upMaxLong {
		t.Fatalf("1 GB: %v", d)
	}
	// A steady upload above the rate floor (here 20 KB/s, floor 16) must finish within its deadline
	steady := time.Duration((1<<30)/(20<<10)) * time.Second
	if d := uploadDeadline(1 << 30); d < steady {
		t.Fatalf("1 GB at 20 KB/s needs %v, the deadline is %v", steady, d)
	}
	if d := uploadDeadline(1 << 40); d != upMaxLong {
		t.Fatalf("huge: %v", d)
	}
	if uploadDeadline(0) != upMaxTime {
		t.Fatal("zero")
	}
}

func TestUploadLimitSealedOverhead(t *testing.T) {
	max := int64(1024 << 20)
	if uploadLimit(max, "a.png") != max {
		t.Fatal("a plain file has no allowance")
	}
	// 1024 MB sealed: 16 bytes per 64 KiB piece on top
	sealed := max + (max/65536)*16
	if got := uploadLimit(max, "file.sve"); got < sealed {
		t.Fatalf("a 1024 MB file sealed (%d) must fit: %d", sealed, got)
	}
}

// A file at the cap goes in, one byte over is refused, a sealed name may carry the STREAM overhead, any type goes.
func TestUploadAtTheCap(t *testing.T) {
	const cap = 8 << 20
	bt := newBusTest(t, nil, func(s *server) {
		s.files = &fileStore{dir: t.TempDir(), maxSize: cap, keep: time.Hour}
	})
	tok := bt.token("U", false)
	for _, name := range []string{"a.png", "b.exe", "c.iso", "d.weird", "e"} {
		if c := bigPost(t, bt.srv.URL, tok, name, 1<<20); c != 200 {
			t.Fatalf("%s: %d", name, c)
		}
	}
	if c := bigPost(t, bt.srv.URL, tok, "cap.bin", cap); c != 200 {
		t.Fatalf("at the cap: %d", c)
	}
	if c := bigPost(t, bt.srv.URL, tok, "over.bin", cap+1); c != http.StatusRequestEntityTooLarge {
		t.Fatalf("cap+1: %d", c)
	}
	over := int64(cap + cap/4096 + 16)
	if c := bigPost(t, bt.srv.URL, tok, "file.sve", over); c != 200 {
		t.Fatalf("sealed at cap + overhead: %d", c)
	}
	if c := bigPost(t, bt.srv.URL, tok, "file.sve", cap+cap/4096+64<<10+1); c != http.StatusRequestEntityTooLarge {
		t.Fatalf("sealed past the allowance: %d", c)
	}
}

// The real 1 GB: accepted at 1024 MB, refused one byte over (streams to disk; skipped with -short).
func TestUploadOneGigabyte(t *testing.T) {
	if testing.Short() {
		t.Skip("writes 1 GB")
	}
	bt := newBusTest(t, nil, func(s *server) {
		s.files = &fileStore{dir: t.TempDir(), maxSize: 1024 << 20, keep: time.Hour}
	})
	tok := bt.token("U", false)
	if c := bigPost(t, bt.srv.URL, tok, "big.bin", 1024<<20); c != 200 {
		t.Fatalf("1024 MB: %d", c)
	}
	if c := bigPost(t, bt.srv.URL, tok, "big2.bin", 1024<<20+1); c != http.StatusRequestEntityTooLarge {
		t.Fatalf("1024 MB + 1: %d", c)
	}
}

func TestUploadRefusedOnLowDisk(t *testing.T) {
	old := freeBytesFn
	t.Cleanup(func() { freeBytesFn = old })
	free := int64(10 << 20)
	freeBytesFn = func(string) (int64, bool) { return free, true }
	bt := newBusTest(t, nil, func(s *server) {
		s.files = &fileStore{dir: t.TempDir(), maxSize: 8 << 20, keep: time.Hour, freeMin: 4 << 20}
	})
	tok := bt.token("U", false)
	if c := bigPost(t, bt.srv.URL, tok, "a.bin", 1<<20); c != 200 {
		t.Fatalf("room enough: %d", c)
	}
	if c := bigPost(t, bt.srv.URL, tok, "b.bin", 7<<20); c != http.StatusInsufficientStorage {
		t.Fatalf("would leave under the floor: %d", c)
	}
}

func TestUploadPerPersonQuota(t *testing.T) {
	bt := newBusTest(t, nil, func(s *server) {
		s.files = &fileStore{dir: t.TempDir(), maxSize: 8 << 20, keep: time.Hour, userQuota: 3 << 20}
	})
	a, b := bt.token("A", false), bt.token("B", false)
	if c := bigPost(t, bt.srv.URL, a, "1.bin", 2<<20); c != 200 {
		t.Fatalf("first: %d", c)
	}
	if c := bigPost(t, bt.srv.URL, a, "2.bin", 2<<20); c != http.StatusInsufficientStorage {
		t.Fatalf("A over the person's share: %d", c)
	}
	if c := bigPost(t, bt.srv.URL, b, "3.bin", 2<<20); c != 200 {
		t.Fatalf("B has its own share: %d", c)
	}
	// Counted again from disk (restart, sweep): the marks say whose files they are
	bt.s.files.recount()
	if c := bigPost(t, bt.srv.URL, a, "4.bin", 2<<20); c != http.StatusInsufficientStorage {
		t.Fatalf("after a recount: %d", c)
	}
}

func TestWelcomeFileMBFollowsTheSetting(t *testing.T) {
	_, hs := newTestServer(t, func(c *config) { c.files = true; c.fileMB = 100 })
	a, _ := dialV(t, hs, newKey(t), "Ana", "")
	wel := a.wel
	lim := wel["tier"].(map[string]any)["limits"].(map[string]any)
	if lim["fileMB"].(float64) != 100 {
		t.Fatalf("fileMB %v", lim["fileMB"])
	}
	_, hs2 := newTestServer(t, func(c *config) { c.files = true; c.fileMB = 1024 })
	b, _ := dialV(t, hs2, newKey(t), "Ana", "")
	wel2 := b.wel
	if wel2["tier"].(map[string]any)["limits"].(map[string]any)["fileMB"].(float64) != 1024 {
		t.Fatal("the tier's 1024 MB isn't what the apps are told")
	}
}

func TestLegacyFileLimits(t *testing.T) {
	old := func() config { return config{fileMB: 100, fileQuota: 5120, fileSpaceMB: 1024} }
	c := old()
	if !legacyFileLimits(&c, "") || c.fileMB != 1024 || c.fileQuota != 20480 || c.fileSpaceMB != 0 {
		t.Fatalf("the old trio: %+v", c)
	}
	c = old()
	if legacyFileLimits(&c, "keep") || c.fileMB != 100 {
		t.Fatal("keep ignored")
	}
	c = old()
	c.fileQuota = 8000
	if legacyFileLimits(&c, "") || c.fileMB != 100 || c.fileQuota != 8000 {
		t.Fatalf("a chosen value changed: %+v", c)
	}
}

func tarHas(t *testing.T, file, prefix string) bool {
	t.Helper()
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err != nil {
			return false
		}
		if strings.HasPrefix(h.Name, prefix) {
			return true
		}
	}
}

// Shared files stay out of the daily backup (GBs that don't compress) unless SV_BACKUP_FILES=true; a restore of
// such a backup leaves the live files where they are.
func TestBackupLeavesSharedFilesOut(t *testing.T) {
	t.Setenv("SV_ENV_FILE", filepath.Join(t.TempDir(), "none.env"))
	s, _ := newTestServer(t, func(c *config) { c.backupKeep = 5; c.files = true })
	put := func(rel string) {
		p := filepath.Join(s.cfg.data, rel)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte("payload"), 0o644)
	}
	put("files/ab/pic.png")
	put("channel-files/1")
	f, err := s.backupNow()
	if err != nil {
		t.Fatal(err)
	}
	if tarHas(t, f, "data/files/ab") || tarHas(t, f, "data/channel-files/1") {
		t.Fatal("shared files are in the default backup")
	}
	t.Setenv("SV_BACKUP_FILES", "true")
	time.Sleep(1100 * time.Millisecond)
	f2, err := s.backupNow()
	if err != nil {
		t.Fatal(err)
	}
	if !tarHas(t, f2, "data/files/ab/pic.png") || !tarHas(t, f2, "data/channel-files/1") {
		t.Fatal("SV_BACKUP_FILES=true leaves them out")
	}
	// Restore the file-less backup over a folder that has live files: they stay
	dst := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dst, "files", "cd"), 0o755)
	_ = os.WriteFile(filepath.Join(dst, "files", "cd", "live.bin"), []byte("live"), 0o644)
	if _, err := restoreBackup(dst, "", f); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "files", "cd", "live.bin")); err != nil || string(b) != "live" {
		t.Fatalf("the live file went aside: %v", err)
	}
}

// The web client checks a file's size before it uploads (and a private file's, which is encrypted in memory):
// web/e2e/filelimit-test.mjs drives web/filelimit.js in node (skipped without node).
func TestWebFileLimit(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("needs node")
	}
	out, err := exec.Command(node, "web/e2e/filelimit-test.mjs").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("filelimit: %v\n%s", err, out)
	}
}

// Channel files get the same low-disk check as /files (cf.up had no floor: it never refused).
func TestChannelFileRefusedOnLowDisk(t *testing.T) {
	old := freeBytesFn
	t.Cleanup(func() { freeBytesFn = old })
	freeBytesFn = func(string) (int64, bool) { return 10 << 20, true }
	s, hs := newTestServer(t, func(c *config) { c.fileMB = 8; c.fileFreeMB = 4 })
	_ = s
	ana, _ := dialV(t, hs, newKey(t), "Ana", "")
	lobby := chanID(t, ana.wel, "Lobby")
	if code, body := d3CfPost(t, hs.URL, ana.tok, lobby, "a.txt", strings.Repeat("x", 1<<20)); code != 200 {
		t.Fatalf("room enough: %d %q", code, body)
	}
	if code, body := d3CfPost(t, hs.URL, ana.tok, lobby, "b.txt", strings.Repeat("x", 7<<20)); code != http.StatusInsufficientStorage {
		t.Fatalf("would leave under the floor: %d %q", code, body)
	}
}

// Uploads still going count as taken: two that each fit alone can't both start.
func TestDiskLowCountsReserved(t *testing.T) {
	old := freeBytesFn
	t.Cleanup(func() { freeBytesFn = old })
	freeBytesFn = func(string) (int64, bool) { return 10 << 20, true }
	fs := &fileStore{freeMin: 4 << 20}
	if fs.diskLow("", 5<<20, 0) {
		t.Fatal("one 5 MB fits")
	}
	fs.reserved = 5 << 20
	if !fs.diskLow("", 5<<20, 0) {
		t.Fatal("a second 5 MB must be refused while the first is reserved")
	}
	fs.reserved = 0
	if !fs.diskLow("", 5<<20, 2<<20) {
		t.Fatal("channel-file reservations count too")
	}
}
