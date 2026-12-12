package main

import (
	"bytes"
	"compress/gzip"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// discardRW: a ResponseWriter that keeps headers and the status and drops the body, so a benchmark measures the
// handler and not a recorder's buffer.
type discardRW struct {
	h    http.Header
	code int
	n    int
}

func (d *discardRW) Header() http.Header         { return d.h }
func (d *discardRW) WriteHeader(c int)           { d.code = c }
func (d *discardRW) Write(p []byte) (int, error) { d.n += len(p); return len(p), nil }

// BenchmarkWebAppStreamsJS: one GET of a mid-sized module, as a browser (gzip) and as a client without it.
func BenchmarkWebAppStreamsJS(b *testing.B) {
	s := &server{}
	for _, ae := range []string{"gzip", ""} {
		b.Run("ae="+ae, func(b *testing.B) {
			r := httptest.NewRequest("GET", "/app/streams.js", nil)
			if ae != "" {
				r.Header.Set("Accept-Encoding", ae)
			}
			b.ReportAllocs()
			for b.Loop() {
				w := &discardRW{h: http.Header{}}
				s.handleWebApp(w, r)
				if w.code != 0 && w.code != 200 {
					b.Fatal(w.code)
				}
			}
		})
	}
}

// webGet: one request to the web client with the given headers, the body as sent (not decompressed).
func webGet(t testing.TB, url string, hdr map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	// An explicit Accept-Encoding stops the transport from decompressing behind our back
	if _, ok := hdr["Accept-Encoding"]; !ok {
		req.Header.Set("Accept-Encoding", "identity")
	}
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res, b
}

func gunzip(t testing.TB, b []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestWebAppGzipAndETag(t *testing.T) {
	_, hs := newTestServer(t, nil)
	want, _ := webFiles.ReadFile("web/app.js")
	// (a) gzip when asked for
	res, body := webGet(t, hs.URL+"/app/app.js", map[string]string{"Accept-Encoding": "gzip, deflate, br"})
	gzTag := res.Header.Get("ETag")
	if res.StatusCode != 200 || res.Header.Get("Content-Encoding") != "gzip" || res.Header.Get("Vary") != "Accept-Encoding" ||
		!strings.HasSuffix(gzTag, `-gz"`) || res.Header.Get("Cache-Control") != "no-cache" || res.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("gzip: %d %v", res.StatusCode, res.Header)
	}
	if !bytes.Equal(gunzip(t, body), want) {
		t.Fatal("gzip body differs from the embed")
	}
	if res.Header.Get("Content-Length") != strconv.Itoa(len(body)) || len(body) >= len(want) {
		t.Fatal(res.Header.Get("Content-Length"), len(body), len(want))
	}
	// (b) raw for identity, and for gzip;q=0
	for _, ae := range []string{"identity", "gzip;q=0", "br"} {
		res, body = webGet(t, hs.URL+"/app/app.js", map[string]string{"Accept-Encoding": ae})
		if res.StatusCode != 200 || res.Header.Get("Content-Encoding") != "" || !bytes.Equal(body, want) || res.Header.Get("Vary") != "Accept-Encoding" {
			t.Fatalf("%s: %d %v", ae, res.StatusCode, res.Header)
		}
	}
	rawTag := res.Header.Get("ETag")
	if rawTag == "" || rawTag == gzTag || strings.TrimSuffix(gzTag, `-gz"`)+`"` != rawTag {
		t.Fatal(rawTag, gzTag)
	}
	// (c) 304 for either tag, weak or not, in a list, or *; 200 for another one
	for _, inm := range []string{gzTag, rawTag, "W/" + gzTag, "W/" + rawTag, `"other", ` + rawTag, "*"} {
		for _, ae := range []string{"gzip", "identity"} {
			res, body = webGet(t, hs.URL+"/app/app.js", map[string]string{"If-None-Match": inm, "Accept-Encoding": ae})
			if res.StatusCode != 304 || len(body) != 0 || res.Header.Get("ETag") == "" || res.Header.Get("Cache-Control") != "no-cache" ||
				res.Header.Get("Vary") != "Accept-Encoding" {
				t.Fatalf("%s %s: %d %v", inm, ae, res.StatusCode, res.Header)
			}
		}
	}
	res, body = webGet(t, hs.URL+"/app/app.js", map[string]string{"If-None-Match": `"0123456789abcdef"`})
	if res.StatusCode != 200 || !bytes.Equal(body, want) {
		t.Fatal(res.StatusCode)
	}
	// A tag of one file is no good for another
	res, _ = webGet(t, hs.URL+"/app/core.js", map[string]string{"If-None-Match": rawTag})
	if res.StatusCode != 200 {
		t.Fatal(res.StatusCode)
	}
	// (d) the page: no-store, CSP, never a 304, no ETag; gzip is fine
	for _, ae := range []string{"gzip", "identity"} {
		res, body = webGet(t, hs.URL+"/app/", map[string]string{"If-None-Match": "*", "Accept-Encoding": ae})
		if res.StatusCode != 200 || res.Header.Get("Cache-Control") != "no-store" || res.Header.Get("ETag") != "" ||
			!strings.Contains(res.Header.Get("Content-Security-Policy"), "default-src 'none'") || res.Header.Get("X-Frame-Options") != "DENY" {
			t.Fatalf("index %s: %d %v", ae, res.StatusCode, res.Header)
		}
		if ae == "gzip" && res.Header.Get("Content-Encoding") == "gzip" {
			body = gunzip(t, body)
		}
		if !bytes.Contains(body, []byte(`<script type="module" src="app.js">`)) {
			t.Fatal(ae, string(body))
		}
	}
}

// (e) every embedded file is served, identical to the embed, both ways.
func TestWebAppServesWholeEmbed(t *testing.T) {
	_, hs := newTestServer(t, nil)
	n := 0
	err := fs.WalkDir(webFiles, "web", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		want, _ := webFiles.ReadFile(p)
		name := strings.TrimPrefix(p, "web/")
		res, body := webGet(t, hs.URL+"/app/"+name, map[string]string{"Accept-Encoding": "identity"})
		if res.StatusCode != 200 || !bytes.Equal(body, want) {
			t.Fatalf("%s raw: %d", name, res.StatusCode)
		}
		res, body = webGet(t, hs.URL+"/app/"+name, map[string]string{"Accept-Encoding": "gzip"})
		if res.Header.Get("Content-Encoding") == "gzip" {
			body = gunzip(t, body)
		}
		if res.StatusCode != 200 || !bytes.Equal(body, want) {
			t.Fatalf("%s gzip: %d", name, res.StatusCode)
		}
		n++
		return nil
	})
	if err != nil || n < 30 {
		t.Fatal(err, n)
	}
}

func TestAcceptsGzip(t *testing.T) {
	for h, want := range map[string]bool{
		"": false, "identity": false, "gzip": true, "GZIP": true, "br, gzip": true, "gzip;q=0": false, "gzip; q=0.0": false,
		"gzip;q=0.5": true, "*": true, "*;q=0": false, "x-gzip": true, "gzipx": false, "deflate, br": false,
	} {
		if acceptsGzip(h) != want {
			t.Errorf("%q: %v", h, !want)
		}
	}
}

// TestWebAppModuleGraphBytes: what a page load costs on the wire, the module graph of app.js plus the CSS the page
// links and the English texts: raw, as served with gzip, and on a warm reload (all 304s).
func TestWebAppModuleGraphBytes(t *testing.T) {
	_, hs := newTestServer(t, nil)
	imp := regexp.MustCompile(`(?m)(?:^|[\s;}])(?:import|export)\s[^'"]*?from\s*['"](\.[^'"]+)['"]|import\s*\(\s*['"](\.[^'"]+)['"]\s*\)|^import\s+['"](\.[^'"]+)['"]`)
	seen := map[string]bool{}
	var queue []string
	add := func(n string) {
		if !seen[n] {
			seen[n] = true
			queue = append(queue, n)
		}
	}
	add("app.js")
	idx, _ := webFiles.ReadFile("web/index.html")
	for _, m := range regexp.MustCompile(`href="([^"?]+\.css)"`).FindAllSubmatch(idx, -1) {
		add(string(m[1]))
	}
	add("i18n-en.json")
	for i := 0; i < len(queue); i++ {
		n := queue[i]
		if !strings.HasSuffix(n, ".js") {
			continue
		}
		src, err := webFiles.ReadFile("web/" + n)
		if err != nil {
			t.Fatal(n, err)
		}
		for _, m := range imp.FindAllSubmatch(src, -1) {
			rel := string(m[1]) + string(m[2]) + string(m[3])
			add(path.Clean(path.Join(path.Dir(n), rel)))
		}
	}
	var raw, gz, warm, n304 int
	for _, n := range queue {
		res, body := webGet(t, hs.URL+"/app/"+n, map[string]string{"Accept-Encoding": "gzip"})
		if res.StatusCode != 200 {
			t.Fatalf("%s: %d", n, res.StatusCode)
		}
		want, _ := webFiles.ReadFile("web/" + n)
		raw += len(want)
		gz += len(body)
		res, body = webGet(t, hs.URL+"/app/"+n, map[string]string{"Accept-Encoding": "gzip", "If-None-Match": res.Header.Get("ETag")})
		warm += len(body)
		if res.StatusCode == 304 {
			n304++
		}
	}
	t.Logf("module graph: %d files, %d B raw, %d B as served with gzip, warm reload %d B in %d 304s", len(queue), raw, gz, warm, n304)
	if n304 != len(queue) || warm != 0 || gz*2 > raw {
		t.Fatal(n304, warm, gz, raw)
	}
}
