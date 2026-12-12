package main

// The web client: a page the server itself serves at /app/, so someone invited can come in without installing
// anything: voice and chat, streams (watching, sharing the screen), the server's TV, channel files. Plain files
// embedded in the binary (ES modules, no build step; texts in i18n-<lang>.json); the page talks to /v1/ws, /streams,
// /tv/…, /cf/… and /files on its own origin with the session's token, so nothing else server-side is needed: no CORS,
// no cookies.

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

//go:embed web/index.html web/*.js web/*.css web/*.json web/games/*.js
var webFiles embed.FS

// webCSP: scripts and styles only from this server, connections only to it (its own WebSocket), nothing else.
const webCSP = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data: blob:; " +
	"media-src 'self' blob:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// webAsset: one embedded file, prepared once: its bytes, a gzip copy (nil when that isn't smaller), its type and
// a validator (a hash of the bytes, not the build's version: that is "dev" in unversioned builds).
type webAsset struct {
	raw, gz []byte
	ctype   string
	etag    string // the hash, unquoted; the gzip copy's tag is etag+"-gz"
	rawLen  string
	gzLen   string
}

var (
	webAssetsOnce sync.Once
	webAssets     map[string]*webAsset // keyed by the name under web/ ("app.js", "games/x.js")
)

// loadWebAssets walks the embed once (on the first request, so tests and the CLI pay nothing).
func loadWebAssets() map[string]*webAsset {
	webAssetsOnce.Do(func() {
		m := map[string]*webAsset{}
		_ = fs.WalkDir(webFiles, "web", func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			raw, err := webFiles.ReadFile(p)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(raw)
			a := &webAsset{raw: raw, etag: hex.EncodeToString(sum[:8]), rawLen: strconv.Itoa(len(raw))}
			switch {
			case strings.HasSuffix(p, ".html"):
				a.ctype = "text/html; charset=utf-8"
			case strings.HasSuffix(p, ".js"):
				a.ctype = "text/javascript; charset=utf-8"
			case strings.HasSuffix(p, ".css"):
				a.ctype = "text/css; charset=utf-8"
			case strings.HasSuffix(p, ".json"):
				a.ctype = "application/json; charset=utf-8"
			}
			var buf bytes.Buffer
			if zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression); err == nil {
				if _, err := zw.Write(raw); err == nil && zw.Close() == nil && buf.Len() < len(raw) {
					a.gz = buf.Bytes()
					a.gzLen = strconv.Itoa(len(a.gz))
				}
			}
			m[strings.TrimPrefix(p, "web/")] = a
			return nil
		})
		webAssets = m
	})
	return webAssets
}

// acceptsGzip: does Accept-Encoding list gzip (or *) with a non-zero q?
func acceptsGzip(h string) bool {
	for _, part := range strings.Split(h, ",") {
		tok, params, _ := strings.Cut(part, ";")
		tok = strings.TrimSpace(tok)
		if !strings.EqualFold(tok, "gzip") && !strings.EqualFold(tok, "x-gzip") && tok != "*" {
			continue
		}
		zero := false
		for _, p := range strings.Split(params, ";") {
			k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
			if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
				if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && f == 0 {
					zero = true
				}
			}
		}
		if !zero {
			return true
		}
	}
	return false
}

// etagMatches: does If-None-Match name this file (either representation)? Tolerant of a W/ prefix and of a proxy
// that rewrote the suffix, since Caddy's encode may weaken or change the tag on the way.
func etagMatches(inm, hash string) bool {
	for _, t := range strings.Split(inm, ",") {
		t = strings.TrimSpace(t)
		if t == "*" {
			return true
		}
		t = strings.Trim(strings.TrimPrefix(t, "W/"), `"`)
		if t == hash || t == hash+"-gz" {
			return true
		}
	}
	return false
}

// GET /app/ (index.html), /app/<module>.js, /app/games/<module>.js, /app/app.css, /app/i18n-<lang>.json.
// The files are prepared once (loadWebAssets): gzip when the client takes it, and an ETag on everything but the page
// itself (no-store), so a reload costs a 304 per module instead of the whole client again.
func (s *server) handleWebApp(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/app" {
		http.Redirect(w, r, "/app/"+map[bool]string{true: "?" + r.URL.RawQuery, false: ""}[r.URL.RawQuery != ""], http.StatusMovedPermanently)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/app/")
	if name == "" {
		name = "index.html"
	}
	a := loadWebAssets()[name]
	// One folder deep only for the games' modules (web/games/*.js)
	if a == nil || strings.Contains(strings.TrimPrefix(name, "games/"), "/") {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	if a.ctype != "" {
		h.Set("Content-Type", a.ctype)
	}
	html := strings.HasSuffix(name, ".html")
	if html {
		h.Set("Content-Security-Policy", webCSP)
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Permissions-Policy", "microphone=(self), display-capture=(self), camera=(), geolocation=()")
		h.Set("Cache-Control", "no-store")
	} else if a.ctype != "" {
		h.Set("Cache-Control", "no-cache")
	}
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Vary", "Accept-Encoding")
	gz := a.gz != nil && acceptsGzip(r.Header.Get("Accept-Encoding"))
	if !html {
		tag := `"` + a.etag + `"`
		if gz {
			tag = `"` + a.etag + `-gz"`
		}
		h.Set("ETag", tag)
		if inm := r.Header.Get("If-None-Match"); inm != "" && etagMatches(inm, a.etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	body, n := a.raw, a.rawLen
	if gz {
		body, n = a.gz, a.gzLen
		h.Set("Content-Encoding", "gzip")
	}
	h.Set("Content-Length", n)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}
