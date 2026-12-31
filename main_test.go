package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestMain(m *testing.M) {
	disableSSRFCheck = true // origin servers in these tests are on localhost
	m.Run()
}

func doReq(t *testing.T, target string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	proxyHandler(w, httptest.NewRequest("GET", target, nil))
	return w
}

func TestValidation(t *testing.T) {
	if w := doReq(t, "/image"); w.Code != 400 || !strings.Contains(w.Body.String(), "Missing 'url'") {
		t.Errorf("missing url: got %d %q", w.Code, w.Body.String())
	}
	for _, bad := range []string{"notaurl", "ftp://x/y.png", "file:///etc/passwd", "http://"} {
		if w := doReq(t, "/image?url="+url.QueryEscape(bad)); w.Code != 400 {
			t.Errorf("%s: expected 400, got %d", bad, w.Code)
		}
	}
	// CORS must be present even on errors
	if w := doReq(t, "/image"); w.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Error("missing CORS header on 400")
	}
}

func TestProxyStreamsAndSetsHeaders(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "image/*,*/*;q=0.8" {
			t.Error("origin headers not forwarded")
		}
		if _, ok := r.Header["Referer"]; ok {
			t.Errorf("unexpected default Referer %q", r.Header.Get("Referer"))
		}
		w.Header().Set("Content-Type", "image/png")
		w.WriteHeader(200)
		w.Write([]byte("pngbytes"))
	}))
	defer origin.Close()

	w := doReq(t, "/image?url="+url.QueryEscape(origin.URL+"/a.png"))
	body, _ := io.ReadAll(w.Body)
	if w.Code != 200 || string(body) != "pngbytes" || w.Header().Get("Content-Type") != "image/png" {
		t.Errorf("got %d %q ct=%q", w.Code, body, w.Header().Get("Content-Type"))
	}
}

// A full Chrome-on-Windows UA is what sweetcare, revolutionparts, and similar
// CDNs require; a bare "Mozilla/5.0" was the cause of their 403s.
func TestOriginUserAgentIsFullBrowserUA(t *testing.T) {
	got := ""
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.UserAgent()
		w.Header().Set("Content-Type", "image/png")
		w.WriteHeader(200)
	}))
	defer origin.Close()

	w := doReq(t, "/image?url="+url.QueryEscape(origin.URL+"/a.png"))
	if w.Code != 200 {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if !strings.Contains(got, "Chrome/") || !strings.Contains(got, "Windows NT 10.0; Win64; x64") {
		t.Errorf("user agent %q is not a full Chrome/Windows UA", got)
	}
	if got == "Mozilla/5.0" {
		t.Error("bare UA sent — the sweetcare 403 regression")
	}
}

func TestOriginHeadersConfigurable(t *testing.T) {
	old := originHeaders
	originHeaders = map[string]string{
		"User-Agent": "TestAgent/1.0",
		"Accept":     "image/png",
		"Referer":    "https://example.com/",
	}
	t.Cleanup(func() { originHeaders = old })

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for k, v := range originHeaders {
			if r.Header.Get(k) != v {
				t.Errorf("header %s = %q, want %q", k, r.Header.Get(k), v)
			}
		}
		w.Header().Set("Content-Type", "image/png")
		w.WriteHeader(200)
	}))
	defer origin.Close()

	if w := doReq(t, "/image?url="+url.QueryEscape(origin.URL+"/a.png")); w.Code != 200 {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

func TestNormalizeVertbaudetFstrz(t *testing.T) {
	cases := map[string]string{
		// Frisbii reverse-proxied path → direct CDN (fixes the 403).
		"https://www.vertbaudet.fr/fstrz/r/s/media.vertbaudet.fr/Pictures/vertbaudet/1459868/jean-large-fille.jpg": "https://media.vertbaudet.fr/Pictures/vertbaudet/1459868/jean-large-fille.jpg",
		"https://www.vertbaudet.fr/fstrz/r/s/media.vertbaudet.fr/Pictures/vertbaudet/1402886/x.jpg?w=100":          "https://media.vertbaudet.fr/Pictures/vertbaudet/1402886/x.jpg?w=100",
		// Already-direct and unrelated URLs are untouched.
		"https://media.vertbaudet.fr/Pictures/vertbaudet/1450502/sweat.jpg": "https://media.vertbaudet.fr/Pictures/vertbaudet/1450502/sweat.jpg",
		"https://www.vertbaudet.fr/Pictures/vertbaudet/999/x.jpg":           "https://www.vertbaudet.fr/Pictures/vertbaudet/999/x.jpg",
		"https://www.sephora.com/img/x.jpg":                                 "https://www.sephora.com/img/x.jpg",
	}
	for in, want := range cases {
		u, err := url.Parse(in)
		if err != nil {
			t.Fatalf("parse %s: %v", in, err)
		}
		normalizeOriginURL(u)
		if got := u.String(); got != want {
			t.Errorf("%s: got %q, want %q", in, got, want)
		}
	}
}

func TestNormalizeFirebaseAltMedia(t *testing.T) {
	cases := map[string]string{
		"https://firebasestorage.googleapis.com/v0/b/x.appspot.com/o/img":         "https://firebasestorage.googleapis.com/v0/b/x.appspot.com/o/img?alt=media",
		"https://firebasestorage.googleapis.com/v0/b/x/o/img?token=abc&alt=media": "https://firebasestorage.googleapis.com/v0/b/x/o/img?token=abc&alt=media",
		"https://firebasestorage.googleapis.com/v0/b/x/o/img?alt=media":           "https://firebasestorage.googleapis.com/v0/b/x/o/img?alt=media",
		"https://www.google.com/img/x.jpg":                                        "https://www.google.com/img/x.jpg",
	}
	for in, want := range cases {
		u, err := url.Parse(in)
		if err != nil {
			t.Fatalf("parse %s: %v", in, err)
		}
		normalizeOriginURL(u)
		if got := u.String(); got != want {
			t.Errorf("%s: got %q, want %q", in, got, want)
		}
	}
}

func TestOriginStatusPassthrough(t *testing.T) {
	origin := httptest.NewServer(http.NotFoundHandler())
	defer origin.Close()
	if w := doReq(t, "/image?url="+url.QueryEscape(origin.URL)); w.Code != 404 {
		t.Errorf("expected 404 passthrough, got %d", w.Code)
	}
}

func TestOriginUnreachable(t *testing.T) {
	if w := doReq(t, "/image?url="+url.QueryEscape("http://127.0.0.1:1/x.png")); w.Code != 502 {
		t.Errorf("expected 502, got %d", w.Code)
	}
}

func TestRedirectBlocking(t *testing.T) {
	// Origin that redirects to a private IP — redirect should be blocked
	// even though the initial request to localhost is allowed (SSRF bypass).
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer origin.Close()

	w := doReq(t, "/image?url="+url.QueryEscape(origin.URL+"/redirect"))
	if w.Code != 502 {
		t.Errorf("expected 502 from blocked redirect, got %d", w.Code)
	}
}

func TestRedirectLimit(t *testing.T) {
	// Redirect loop — should be stopped at 5 hops.
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.String(), http.StatusFound)
	}))
	defer origin.Close()

	w := doReq(t, "/image?url="+url.QueryEscape(origin.URL+"/loop"))
	if w.Code != 502 {
		t.Errorf("expected 502 from redirect loop, got %d", w.Code)
	}
}

func TestSecurityHeaders(t *testing.T) {
	want := map[string]string{
		"X-Content-Type-Options":  "nosniff",
		"Content-Security-Policy": "default-src 'none'; sandbox",
		"Referrer-Policy":         "no-referrer",
	}

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`))
	}))
	defer origin.Close()

	recs := map[string]*httptest.ResponseRecorder{
		"svg passthrough": doReq(t, "/image?url="+url.QueryEscape(origin.URL+"/x.svg")),
		"error response":  doReq(t, "/image"),
	}
	health := httptest.NewRecorder()
	healthHandler(health, httptest.NewRequest("GET", "/health", nil))
	recs["health"] = health

	for label, w := range recs {
		for h, v := range want {
			if got := w.Header().Get(h); got != v {
				t.Errorf("%s: %s = %q, want %q", label, h, got, v)
			}
		}
	}
}

func TestInFlightLimit(t *testing.T) {
	// Saturate the semaphore, then confirm the next request sheds load.
	for range maxInFlight {
		inFlight <- struct{}{}
	}
	t.Cleanup(func() {
		for range maxInFlight {
			<-inFlight
		}
	})

	w := doReq(t, "/image?url="+url.QueryEscape("http://example.com/x.png"))
	if w.Code != 503 {
		t.Errorf("expected 503 when saturated, got %d", w.Code)
	}
}

func TestRateLimiterTableCap(t *testing.T) {
	rl := newRateLimiter(20, 40)
	for i := range maxTrackedClients {
		rl.clients[strconv.Itoa(i)] = &clientBucket{tokens: 1, last: time.Now()}
	}
	if rl.Allow("new-client") {
		t.Error("expected a full table to refuse an unknown client")
	}
	if !rl.Allow("42") { // already tracked, still served
		t.Error("expected a tracked client to still be allowed")
	}
}

func TestHostAllowlist(t *testing.T) {
	// Empty allowlist allows everything, so the proxy keeps working unconfigured.
	if !hostAllowed("evil.example") {
		t.Error("empty allowlist should allow any host")
	}

	allowedHosts = []string{"sephora.com", "cdn.example.net"}
	t.Cleanup(func() { allowedHosts = nil })

	for _, h := range []string{"sephora.com", "www.sephora.com", "SEPHORA.COM", "cdn.example.net:8443"} {
		if !hostAllowed(h) {
			t.Errorf("%s: expected allowed", h)
		}
	}
	for _, h := range []string{"evil.example", "sephora.com.evil.example", "notsephora.com", "example.net"} {
		if hostAllowed(h) {
			t.Errorf("%s: expected blocked", h)
		}
	}

	if w := doReq(t, "/image?url="+url.QueryEscape("http://evil.example/x.png")); w.Code != 403 {
		t.Errorf("expected 403 for disallowed host, got %d", w.Code)
	}
}

func TestClientIP(t *testing.T) {
	req := func(xff string) *http.Request {
		r := httptest.NewRequest("GET", "/image", nil)
		r.RemoteAddr = "203.0.113.9:1234"
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		return r
	}

	// No trusted proxies: the header is untrusted and must be ignored.
	if got := clientIP(req("1.2.3.4")); got != "203.0.113.9" {
		t.Errorf("hops=0: got %q, want RemoteAddr", got)
	}

	trustedProxyHops = 1
	t.Cleanup(func() { trustedProxyHops = 0 })

	if got := clientIP(req("198.51.100.7")); got != "198.51.100.7" {
		t.Errorf("hops=1: got %q", got)
	}
	// A client prepending a forged entry must not shift the choice.
	if got := clientIP(req("1.2.3.4, 198.51.100.7")); got != "198.51.100.7" {
		t.Errorf("hops=1 spoofed: got %q, want the proxy-appended entry", got)
	}
	if got := clientIP(req("")); got != "203.0.113.9" {
		t.Errorf("hops=1 no header: got %q, want RemoteAddr", got)
	}
}

func TestOversizedContentLengthRejected(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Content-Length", "999999999") // ~1 GB, past the 50 MB cap
		w.WriteHeader(200)
	}))
	defer origin.Close()

	if w := doReq(t, "/image?url="+url.QueryEscape(origin.URL+"/big.png")); w.Code != 502 {
		t.Errorf("expected 502 for oversized Content-Length, got %d", w.Code)
	}
}

func TestRedactURL(t *testing.T) {
	// Query strings hold tokens and must never reach the log.
	if got := redactURL("https://cdn.example/a.png?sig=secret"); got != "https://cdn.example/a.png?redacted" {
		t.Errorf("query not redacted: %q", got)
	}
	// A newline would let a caller forge log lines.
	if got := redactURL("https://cdn.example/a.png\n2026-01-01 forged entry"); strings.ContainsAny(got, "\r\n") {
		t.Errorf("control characters survived: %q", got)
	}
	// Unparseable input still gets scrubbed rather than returned as-is.
	if got := redactURL("::not a url::\x00\n"); strings.ContainsAny(got, "\r\n\x00") {
		t.Errorf("control characters survived the error branch: %q", got)
	}
}

func TestIsPrivateIP(t *testing.T) {
	blocked := []string{
		"127.0.0.1", "::1", "0.0.0.0", "::",
		"10.1.2.3", "172.16.0.1", "172.31.255.255", "192.168.1.1",
		"169.254.169.254", "fe80::1",
		"100.64.0.1", "198.18.0.1", "198.19.0.1", "192.0.0.1",
		"224.0.0.1", "239.255.255.250", "ff02::1", // multicast beyond link-local
		"240.0.0.1", "255.255.255.255", "0.1.2.3", // reserved / broadcast / this-network
		"fc00::1", "fd12:3456::1", // unique-local
		"2002:7f00:0001::",               // 6to4 wrapping 127.0.0.1
		"2001:0:5d58:d802:0:0:f5ff:fffe", // Teredo, public server, 10.0.0.1 client
		"::ffff:169.254.169.254",         // v4-mapped metadata
		"64:ff9b::7f00:1",                // NAT64 wrapping 127.0.0.1
		"64:ff9b::a9fe:a9fe",             // NAT64 wrapping the metadata address
		"64:ff9b:1::5db8:d822",           // local-use NAT64 prefix
		"::7f00:1", "fec0::1",            // IPv4-compatible, site-local
		"168.63.129.16", // Azure platform endpoint
	}
	for _, s := range blocked {
		if !isPrivateIP(net.ParseIP(s)) {
			t.Errorf("%s: expected blocked", s)
		}
	}
	allowed := []string{"93.184.216.34", "1.1.1.1", "172.32.0.1", "192.169.0.1", "2606:4700::1111",
		"64:ff9b::5db8:d822", "168.63.129.17"} // NAT64 wrapping a public address
	for _, s := range allowed {
		if isPrivateIP(net.ParseIP(s)) {
			t.Errorf("%s: expected allowed", s)
		}
	}
}

// ssrfControl is the real boundary — it sees the resolved IP, so it holds even
// when DNS rebinding makes the pre-flight hostname check pass.
func TestSSRFControl(t *testing.T) {
	disableSSRFCheck = false
	t.Cleanup(func() { disableSSRFCheck = true })

	for _, addr := range []string{
		"169.254.169.254:80", // cloud metadata — the rebinding target
		"127.0.0.1:8080",
		"10.0.0.1:443",
		"[::1]:80",
		"metadata.google.internal:80", // unresolved name must never reach connect
	} {
		if err := ssrfControl("tcp", addr, nil); err == nil {
			t.Errorf("%s: expected block, got nil", addr)
		}
	}
	if err := ssrfControl("tcp", "93.184.216.34:443", nil); err != nil {
		t.Errorf("public IP blocked: %v", err)
	}
}

func TestSSRFBlocking(t *testing.T) {
	disableSSRFCheck = false
	t.Cleanup(func() { disableSSRFCheck = true })

	tests := []struct {
		label string
		url   string
	}{
		{"loopback IPv4", "http://127.0.0.1:9999/img.png"},
		{"loopback IPv6", "http://[::1]:9999/img.png"},
		{"loopback IPv6 no port", "http://[::1]/img.png"},
		{"unique-local IPv6 no port", "http://[fd00::1]/img.png"},
		{"v4-mapped metadata", "http://[::ffff:169.254.169.254]/img.png"},
		{"private 10.x", "http://10.0.0.1/img.png"},
		{"private 172.16", "http://172.16.0.1/img.png"},
		{"private 192.168", "http://192.168.1.1/img.png"},
		{"link-local", "http://169.254.169.254/img.png"},
		{"unspecified", "http://0.0.0.0/img.png"},
		{"hostname localhost", "http://localhost:9999/img.png"},
		{"hostname .local", "http://myhost.local/img.png"},
		{"hostname .internal", "http://myhost.internal/img.png"},
	}
	for _, tt := range tests {
		w := doReq(t, "/image?url="+url.QueryEscape(tt.url))
		if w.Code != 403 {
			t.Errorf("%s: expected 403, got %d", tt.label, w.Code)
		}
	}
}

// A passed DNS check is reused until it expires; failures never are.
func TestResolvedHostCache(t *testing.T) {
	oldLookup, oldCache := lookupIPAddr, resolvedHosts
	resolvedHosts = &hostCache{expires: make(map[string]time.Time)}
	t.Cleanup(func() { lookupIPAddr, resolvedHosts = oldLookup, oldCache })

	lookups := 0
	answer := func(ip string, err error) {
		lookupIPAddr = func(context.Context, string) ([]net.IPAddr, error) {
			lookups++
			return []net.IPAddr{{IP: net.ParseIP(ip)}}, err
		}
	}
	check := func(label, host string, wantBlocked bool, wantLookups int) {
		t.Helper()
		lookups = 0
		if blocked, _ := isBlockedHost(host); blocked != wantBlocked || lookups != wantLookups {
			t.Errorf("%s: blocked=%v lookups=%d, want %v and %d", label, blocked, lookups, wantBlocked, wantLookups)
		}
	}

	answer("", errors.New("no such host"))
	check("unresolvable", "cdn.example", true, 1)
	answer("10.0.0.1", nil)
	check("private", "cdn.example", true, 1)
	answer("93.184.216.34", nil)
	check("failures were not cached", "cdn.example", false, 1)
	check("pass is cached, ignoring case and port", "CDN.example:443", false, 0)

	answer("10.0.0.1", nil)
	resolvedHosts.expires["cdn.example"] = time.Now().Add(-time.Second)
	check("expired pass is looked up again", "cdn.example", true, 1)

	for i := range maxResolvedHosts {
		resolvedHosts.expires[strconv.Itoa(i)] = time.Now()
	}
	resolvedHosts.add("new.example")
	if n := len(resolvedHosts.expires); n > maxResolvedHosts {
		t.Errorf("cache grew to %d entries, cap is %d", n, maxResolvedHosts)
	}
}

// A second full burst must run on the connections the first one opened.
func TestOriginConnectionsReusedAcrossBursts(t *testing.T) {
	var conns atomic.Int64
	var arrived sync.WaitGroup
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		arrived.Done()
		arrived.Wait() // hold every request until all are in flight
		w.Header().Set("Content-Type", "image/png")
		w.Write([]byte("x"))
	}))
	origin.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	origin.Start()
	defer origin.Close()

	for range 2 {
		arrived.Add(maxConnsPerHost)
		var burst sync.WaitGroup
		for range maxConnsPerHost {
			burst.Go(func() { doReq(t, "/image?url="+url.QueryEscape(origin.URL+"/a.png")) })
		}
		burst.Wait()
		time.Sleep(50 * time.Millisecond) // let the connections return to the pool
	}
	if n := conns.Load(); n != maxConnsPerHost {
		t.Errorf("two bursts of %d opened %d connections, want them reused", maxConnsPerHost, n)
	}
}

// ── Image caching ───────────────────────────────────────────────────

func doImageReq(t *testing.T, method, target string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	proxyHandler(w, req)
	return w
}

// originCaching is one of each caching header, with Cache-Control on two lines.
var originCaching = http.Header{
	"Cache-Control": {"public, max-age=600", "no-transform"},
	"Expires":       {"Thu, 22 Oct 2015 07:28:00 GMT"},
	"Age":           {"42"},
	"Etag":          {`"v1"`},
	"Last-Modified": {"Wed, 21 Oct 2015 07:28:00 GMT"},
}

func setCaching(w http.ResponseWriter) {
	for h, values := range originCaching {
		w.Header()[h] = values
	}
}

func checkCaching(t *testing.T, label string, got http.Header, forwarded bool) {
	t.Helper()
	for _, h := range cachingHeaders {
		var want []string
		if forwarded {
			want = originCaching.Values(h)
		}
		if !slices.Equal(got.Values(h), want) {
			t.Errorf("%s: %s = %q, want %q", label, h, got.Values(h), want)
		}
	}
}

func TestImageCachingHeadersPassedThrough(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		if r.URL.Path == "/cached" {
			setCaching(w)
		}
		w.Write([]byte("png"))
	}))
	defer origin.Close()

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		for path, forwarded := range map[string]bool{"/cached": true, "/plain": false} {
			w := doImageReq(t, method, "/image?url="+url.QueryEscape(origin.URL+path), nil)
			wantBody := "png"
			if method == http.MethodHead {
				wantBody = ""
			}
			if w.Code != http.StatusOK || w.Body.String() != wantBody {
				t.Errorf("%s %s: got %d %q", method, path, w.Code, w.Body.String())
			}
			checkCaching(t, method+" "+path, w.Header(), forwarded)
		}
	}
}

// Only a successful image may be cached on the origin's terms.
func TestImageCachingHeadersWithheldFromErrors(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setCaching(w)
		if r.URL.Path == "/big" {
			w.Header().Set("Content-Length", strconv.Itoa(maxResponseBytes+1))
			return
		}
		status, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/"))
		w.WriteHeader(status)
	}))
	defer origin.Close()

	for path, want := range map[string]int{
		"/203": 203, "/206": 206, "/403": 403, "/404": 404, "/500": 500,
		"/big": http.StatusBadGateway,
	} {
		w := doReq(t, "/image?url="+url.QueryEscape(origin.URL+path))
		if w.Code != want {
			t.Errorf("%s: got %d, want %d", path, w.Code, want)
		}
		checkCaching(t, path, w.Header(), false)
	}
}

// The origin decides whether the client's copy is current, also when it sits
// behind a redirect, and its 304 reaches the client without a body.
func TestImageRevalidation(t *testing.T) {
	const since = "Wed, 21 Oct 2015 07:28:00 GMT"
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/moved" {
			http.Redirect(w, r, "/a.png", http.StatusFound)
			return
		}
		if got := r.Header.Get("If-Modified-Since"); got != since {
			t.Errorf("origin If-Modified-Since = %q, want %q", got, since)
		}
		setCaching(w)
		w.Header().Set("Content-Type", "image/png")
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Write([]byte("png"))
	}))
	defer origin.Close()

	// The redirect policy refuses loopback targets, so lift it for this test.
	oldPolicy := originClient.CheckRedirect
	originClient.CheckRedirect = nil
	t.Cleanup(func() { originClient.CheckRedirect = oldPolicy })

	for _, tt := range []struct {
		method, path, etag, body string
		status                   int
	}{
		{http.MethodGet, "/a.png", `"v1"`, "", http.StatusNotModified},
		{http.MethodHead, "/a.png", `"v1"`, "", http.StatusNotModified},
		{http.MethodGet, "/moved", `"v1"`, "", http.StatusNotModified},
		{http.MethodGet, "/a.png", `"old"`, "png", http.StatusOK},
	} {
		label := tt.method + " " + tt.path + " " + tt.etag
		w := doImageReq(t, tt.method, "/image?url="+url.QueryEscape(origin.URL+tt.path),
			map[string]string{"If-None-Match": tt.etag, "If-Modified-Since": since})
		if w.Code != tt.status || w.Body.String() != tt.body {
			t.Errorf("%s: got %d %q, want %d %q", label, w.Code, w.Body.String(), tt.status, tt.body)
		}
		checkCaching(t, label, w.Header(), true)
		if tt.status == http.StatusNotModified {
			checkBare304(t, label, w.Header())
		}
	}
}

// checkBare304 checks that a 304 describes no body but keeps the usual headers.
func checkBare304(t *testing.T, label string, h http.Header) {
	t.Helper()
	for _, name := range []string{"Content-Type", "Content-Length"} {
		if v, ok := h[name]; ok {
			t.Errorf("%s: unexpected %s %q", label, name, v)
		}
	}
	for _, name := range []string{"Access-Control-Allow-Origin", "Content-Security-Policy", "X-Content-Type-Options", "Referrer-Policy"} {
		if h.Get(name) == "" {
			t.Errorf("%s: %s missing", label, name)
		}
	}
}

// A 304 may state the length of the image it stands for. Go's server strips
// that header, so the response is written by hand.
func TestImageNotModifiedAboveSizeCap(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		fmt.Fprintf(buf, "HTTP/1.1 304 Not Modified\r\nETag: \"v1\"\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", maxResponseBytes+1)
		buf.Flush()
	}))
	defer origin.Close()

	w := doImageReq(t, http.MethodGet, "/image?url="+url.QueryEscape(origin.URL), map[string]string{"If-None-Match": `"v1"`})
	if w.Code != http.StatusNotModified || w.Body.Len() != 0 || w.Header().Get("ETag") != `"v1"` {
		t.Errorf("got %d %q ETag=%q, want an empty 304", w.Code, w.Body.String(), w.Header().Get("ETag"))
	}
	checkBare304(t, "over the cap", w.Header())
}

func TestImageBadConditionalsDropped(t *testing.T) {
	var got http.Header
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "image/png")
		w.Write([]byte("png"))
	}))
	defer origin.Close()

	const etag, date = `"v1"`, "Wed, 21 Oct 2015 07:28:00 GMT"
	long := strings.Repeat("x", 257)
	for _, tt := range []struct {
		label     string
		send      map[string]string
		wantETag  string
		wantSince string
	}{
		{"long ETag", map[string]string{"If-None-Match": long}, "", ""},
		{"control character in ETag", map[string]string{"If-None-Match": "a\nb"}, "", ""},
		{"long date", map[string]string{"If-Modified-Since": long}, "", ""},
		{"control character in date", map[string]string{"If-Modified-Since": "a\x7fb"}, "", ""},
		{"bad ETag, good date", map[string]string{"If-None-Match": long, "If-Modified-Since": date}, "", ""},
		{"empty ETag, good date", map[string]string{"If-None-Match": "", "If-Modified-Since": date}, "", ""},
		{"good ETag, bad date", map[string]string{"If-None-Match": etag, "If-Modified-Since": long}, etag, ""},
		{"date alone", map[string]string{"If-Modified-Since": date}, "", date},
	} {
		got = nil
		w := doImageReq(t, http.MethodGet, "/image?url="+url.QueryEscape(origin.URL), tt.send)
		if w.Code != http.StatusOK || w.Body.String() != "png" {
			t.Errorf("%s: got %d %q, want a normal fetch", tt.label, w.Code, w.Body.String())
		}
		if got.Get("If-None-Match") != tt.wantETag || got.Get("If-Modified-Since") != tt.wantSince {
			t.Errorf("%s: origin got If-None-Match=%q If-Modified-Since=%q", tt.label,
				got.Get("If-None-Match"), got.Get("If-Modified-Since"))
		}
	}
}

// ── Video ───────────────────────────────────────────────────────────

func doVideoReq(t *testing.T, method, target string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	videoHandler(w, req)
	return w
}

// Revalidation and cache lifetimes are for /image only.
func TestVideoDoesNotCacheLikeImages(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, h := range []string{"If-None-Match", "If-Modified-Since", "Cache-Control"} {
			if v := r.Header.Get(h); v != "" {
				t.Errorf("origin received %s %q", h, v)
			}
		}
		setCaching(w)
		w.Header().Set("Content-Type", "video/mp4")
		w.Write([]byte("data"))
	}))
	defer origin.Close()

	w := doVideoReq(t, http.MethodGet, "/video?url="+url.QueryEscape(origin.URL), map[string]string{
		"If-None-Match":     `"v1"`,
		"If-Modified-Since": "Wed, 21 Oct 2015 07:28:00 GMT",
		"Cache-Control":     "no-cache",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("got %d, want 200", w.Code)
	}
	for _, h := range []string{"Cache-Control", "Expires", "Age"} {
		if v := w.Header().Get(h); v != "" {
			t.Errorf("%s = %q, want none", h, v)
		}
	}
	for _, h := range []string{"ETag", "Last-Modified"} {
		if got, want := w.Header().Get(h), originCaching.Get(h); got != want {
			t.Errorf("%s = %q, want %q", h, got, want)
		}
	}
}

func TestParseRangeHeader(t *testing.T) {
	valid := map[string]string{
		"bytes=0-99":      "bytes=0-99",
		"bytes=100-":      "bytes=100-",
		"bytes=-500":      "bytes=-500",
		"bytes=0-0":       "bytes=0-0",
		" bytes=005-010 ": "bytes=5-10", // canonicalized from parsed integers
		"BYTES=0-1":       "bytes=0-1",
	}
	for in, want := range valid {
		if got, ok := parseRangeHeader(in); !ok || got != want {
			t.Errorf("parseRangeHeader(%q) = %q, %v; want %q, true", in, got, ok, want)
		}
	}
	for _, in := range []string{
		"", "bytes=", "bytes=-", "bytes=-0", "bytes=10-5",
		"bytes=0-10,20-30", // multi-range unsupported
		"bytes=abc-def", "bytes=+1-5", "bytes=1 -5", "items=0-5",
		"bytes=99999999999999999999999-", // overflows int64
		"bytes=0-1-2",
	} {
		if got, ok := parseRangeHeader(in); ok {
			t.Errorf("parseRangeHeader(%q) = %q, true; want rejection", in, got)
		}
	}
}

func TestValidConditional(t *testing.T) {
	if !validConditional(`"abc123"`) || !validConditional("Wed, 21 Oct 2015 07:28:00 GMT") {
		t.Error("legitimate ETag/date rejected")
	}
	for _, bad := range []string{"", "a\nb", strings.Repeat("x", 257)} {
		if validConditional(bad) {
			t.Errorf("validConditional(%q) = true; want false", bad)
		}
	}
}

// A seek: the validated Range and a sane If-Range reach the origin in
// canonical form, and the 206 metadata a player needs comes back.
func TestVideoRangePassthrough(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Range"); got != "bytes=2-5" {
			t.Errorf("origin Range = %q, want canonical bytes=2-5", got)
		}
		if got := r.Header.Get("If-Range"); got != `"v1"` {
			t.Errorf("origin If-Range = %q, want forwarded ETag", got)
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Range", "bytes 2-5/11")
		w.Header().Set("ETag", `"v1"`)
		w.WriteHeader(http.StatusPartialContent)
		w.Write([]byte("cdef"))
	}))
	defer origin.Close()

	w := doVideoReq(t, http.MethodGet, "/video?url="+url.QueryEscape(origin.URL+"/v.mp4"), map[string]string{
		"Range":    "bytes=002-005",
		"If-Range": `"v1"`,
	})
	if w.Code != http.StatusPartialContent || w.Body.String() != "cdef" {
		t.Errorf("got %d %q, want 206 slice", w.Code, w.Body.String())
	}
	if w.Header().Get("Content-Range") != "bytes 2-5/11" {
		t.Errorf("Content-Range = %q", w.Header().Get("Content-Range"))
	}
	if w.Header().Get("Accept-Ranges") != "bytes" {
		t.Errorf("Accept-Ranges = %q, want bytes advertised", w.Header().Get("Accept-Ranges"))
	}
	if !strings.Contains(w.Header().Get("Access-Control-Expose-Headers"), "Content-Range") {
		t.Error("Content-Range not exposed to cross-origin fetch players")
	}
}

func TestVideoInvalidRangeRejected(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		t.Error("origin contacted for a malformed Range")
	}))
	defer origin.Close()

	for _, rng := range []string{"bytes=abc", "bytes=0-10,20-30", "bytes=10-5", "items=0-5"} {
		w := doVideoReq(t, http.MethodGet, "/video?url="+url.QueryEscape(origin.URL+"/v.mp4"), map[string]string{"Range": rng})
		if w.Code != http.StatusBadRequest {
			t.Errorf("Range %q: got %d, want 400", rng, w.Code)
		}
	}
}

func TestVideoContentTypeEnforcement(t *testing.T) {
	cases := map[string]string{
		"video/webm": "video/webm",
		"VIDEO/MP4":  "VIDEO/MP4", // MIME types are case-insensitive
		"text/html":  defaultVideoContentType,
		"image/png":  defaultVideoContentType, // a still image is not a video
		"":           defaultVideoContentType,
	}
	for originCT, want := range cases {
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if originCT != "" {
				w.Header().Set("Content-Type", originCT)
			}
			w.Write([]byte("data"))
		}))
		w := doVideoReq(t, http.MethodGet, "/video?url="+url.QueryEscape(origin.URL+"/v"), nil)
		origin.Close()
		if got := w.Header().Get("Content-Type"); got != want {
			t.Errorf("origin Content-Type %q: got %q, want %q", originCT, got, want)
		}
	}

	// The mirror image: a video served through /image is demoted to a still.
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.Write([]byte("data"))
	}))
	defer origin.Close()
	if w := doReq(t, "/image?url="+url.QueryEscape(origin.URL+"/v.mp4")); w.Header().Get("Content-Type") != defaultContentType {
		t.Errorf("/image with video origin: Content-Type = %q, want %q", w.Header().Get("Content-Type"), defaultContentType)
	}
}

func TestVideoOversizedContentLengthRejected(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Length", strconv.FormatInt(maxVideoResponseBytes+1, 10))
		w.WriteHeader(http.StatusOK)
	}))
	defer origin.Close()

	w := doVideoReq(t, http.MethodGet, "/video?url="+url.QueryEscape(origin.URL+"/big.mp4"), nil)
	if w.Code != http.StatusBadGateway {
		t.Errorf("expected 502 for oversized Content-Length, got %d", w.Code)
	}
}

func TestVideoHeadReturnsHeadersOnly(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Length", "11")
		w.Write([]byte("0123456789a"))
	}))
	defer origin.Close()

	w := doVideoReq(t, http.MethodHead, "/video?url="+url.QueryEscape(origin.URL+"/v.mp4"), nil)
	if w.Code != http.StatusOK || w.Body.Len() != 0 {
		t.Errorf("HEAD: got %d with %d body bytes, want 200 headers only", w.Code, w.Body.Len())
	}
	if w.Header().Get("Content-Length") != "11" || w.Header().Get("Accept-Ranges") != "bytes" {
		t.Errorf("HEAD headers wrong: CL=%q Accept-Ranges=%q", w.Header().Get("Content-Length"), w.Header().Get("Accept-Ranges"))
	}
}

func TestVideoRangeNotSatisfiablePassthrough(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Range", "bytes */11")
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
	}))
	defer origin.Close()

	w := doVideoReq(t, http.MethodGet, "/video?url="+url.QueryEscape(origin.URL+"/v.mp4"), map[string]string{"Range": "bytes=99-"})
	if w.Code != http.StatusRequestedRangeNotSatisfiable || w.Header().Get("Content-Range") != "bytes */11" {
		t.Errorf("got %d Content-Range=%q, want 416 passthrough", w.Code, w.Header().Get("Content-Range"))
	}
}

func TestVideoInFlightLimit(t *testing.T) {
	for i := 0; i < maxVideoInFlight; i++ {
		videoInFlight <- struct{}{}
	}
	t.Cleanup(func() {
		for i := 0; i < maxVideoInFlight; i++ {
			<-videoInFlight
		}
	})

	w := doVideoReq(t, http.MethodGet, "/video?url="+url.QueryEscape("http://example.com/v.mp4"), nil)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("expected 503 when video pool saturated, got %d", w.Code)
	}
	// The image pool is a separate budget and stays available.
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write([]byte("x"))
	}))
	defer origin.Close()
	if w := doReq(t, "/image?url="+url.QueryEscape(origin.URL+"/a.png")); w.Code != http.StatusOK {
		t.Errorf("image pool starved by saturated video pool: got %d", w.Code)
	}
}

func TestVideoOptionsCORS(t *testing.T) {
	w := httptest.NewRecorder()
	optionsHandler(w, httptest.NewRequest(http.MethodOptions, "/video", nil))
	if w.Code != http.StatusNoContent {
		t.Fatalf("got %d, want 204", w.Code)
	}
	if got := w.Header().Get("Access-Control-Allow-Headers"); !strings.Contains(got, "Range") {
		t.Errorf("preflight does not allow Range header: %q", got)
	}
}

// ── Audit regressions ───────────────────────────────────────────────

// stallingOrigin sends headers and one byte, then nothing until released.
func stallingOrigin(t *testing.T, contentType string) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok" {
			w.Header().Set("Content-Type", "image/png")
			w.Write([]byte("ok"))
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Write([]byte("x"))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); origin.Close() })
	return origin
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func TestStalledImageIsCutOff(t *testing.T) {
	old := imageFetchTimeout
	imageFetchTimeout = 200 * time.Millisecond
	t.Cleanup(func() { imageFetchTimeout = old })
	origin := stallingOrigin(t, "image/png")
	proxy := httptest.NewServer(newHandler())
	defer proxy.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(proxy.URL + "/image?url=" + url.QueryEscape(origin.URL+"/stall"))
	if err == nil {
		_, err = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	var netErr net.Error
	if err == nil || (errors.As(err, &netErr) && netErr.Timeout()) {
		t.Errorf("err = %v, want the proxy to drop the connection", err)
	}
	waitFor(t, "the image slot to be freed", func() bool { return len(inFlight) == 0 })
}

type slowReader struct {
	chunk int
	every time.Duration
}

func (s slowReader) Read(p []byte) (int, error) {
	time.Sleep(s.every)
	return min(s.chunk, len(p)), nil
}
func (slowReader) Close() error { return nil }

func TestVideoOriginMustMakeProgress(t *testing.T) {
	for _, tt := range []struct {
		label     string
		src       slowReader
		cancelled bool
	}{
		{"one byte every 30s", slowReader{1, 30 * time.Second}, true},
		{"16 KiB every second", slowReader{16 << 10, time.Second}, false},
	} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			body := newIdleTimeoutReadCloser(tt.src, cancel, videoOriginIdleTimeout)
			defer body.Close()
			buf := make([]byte, 32<<10)
			for start := time.Now(); time.Since(start) < 10*time.Minute && ctx.Err() == nil; {
				body.Read(buf)
			}
			if got := ctx.Err() != nil; got != tt.cancelled {
				t.Errorf("%s: cancelled=%v, want %v", tt.label, got, tt.cancelled)
			}
		})
	}
}

func TestPerClientLimit(t *testing.T) {
	release := make(chan struct{})
	var running atomic.Int64
	h := perClientLimit(2, func(http.ResponseWriter, *http.Request) {
		running.Add(1)
		<-release
	})
	serve := func(addr string) int {
		r := httptest.NewRequest("GET", "/image", nil)
		r.RemoteAddr = addr
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { serve("203.0.113.1:1") })
	}
	waitFor(t, "both requests to start", func() bool { return running.Load() == 2 })
	if code := serve("203.0.113.1:2"); code != http.StatusTooManyRequests {
		t.Errorf("third concurrent request: got %d, want 429", code)
	}
	wg.Go(func() { serve("203.0.113.2:1") })
	waitFor(t, "another client to be served", func() bool { return running.Load() == 3 })
	close(release)
	wg.Wait()
	if code := serve("203.0.113.1:3"); code != http.StatusOK {
		t.Errorf("after slots were released: got %d, want 200", code)
	}
}

func TestVideoDoesNotStarveImagesOnSameHost(t *testing.T) {
	origin := stallingOrigin(t, "video/mp4")
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	for range maxConnsPerHost {
		wg.Go(func() {
			defer func() { _ = recover() }() // the handler aborts when cancelled
			r := httptest.NewRequestWithContext(ctx, "GET", "/video?url="+url.QueryEscape(origin.URL+"/stall"), nil)
			videoHandler(httptest.NewRecorder(), r)
		})
	}
	defer wg.Wait()
	defer cancel()
	waitFor(t, "the video pool to fill", func() bool { return len(videoInFlight) == maxVideoInFlight })

	imgCtx, imgCancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer imgCancel()
	w := httptest.NewRecorder()
	proxyHandler(w, httptest.NewRequestWithContext(imgCtx, "GET", "/image?url="+url.QueryEscape(origin.URL+"/ok"), nil))
	if w.Code != http.StatusOK {
		t.Errorf("image from a host with %d open videos: got %d, want 200", maxConnsPerHost, w.Code)
	}
}

func TestLogsHoldNoSecrets(t *testing.T) {
	for _, u := range []string{
		"https://user:SECRET@cdn.example/a.png",
		"https://cdn.example/a.png?sig=SECRET;x=1", // Query() drops this pair
		"https://cdn.example/%zz?sig=SECRET",       // unparseable
	} {
		if got := redactURL(u); strings.Contains(got, "SECRET") {
			t.Errorf("redactURL(%q) = %q", u, got)
		}
	}

	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://bad host/?sig=SECRET")
		w.WriteHeader(http.StatusFound)
	}))
	defer origin.Close()
	doReq(t, "/image?url="+url.QueryEscape("http://u:SECRET@127.0.0.1:1/a.png?sig=SECRET"))
	doReq(t, "/image?url="+url.QueryEscape(origin.URL))
	if got := logs.String(); strings.Contains(got, "SECRET") || strings.Count(got, "Failed to fetch") != 2 {
		t.Errorf("want two redacted failures, got:\n%s", got)
	}
}

func TestClientIPNormalization(t *testing.T) {
	r := httptest.NewRequest("GET", "/image", nil)
	r.RemoteAddr = "[2001:db8:1:2:aaaa::1]:1234"
	if got := clientIP(r); got != "2001:db8:1:2::/64" {
		t.Errorf("IPv6 key = %q, want its /64", got)
	}
	trustedProxyHops = 1
	t.Cleanup(func() { trustedProxyHops = 0 })
	r.Header.Add("X-Forwarded-For", "6.6.6.6") // forged by the client
	r.Header.Add("X-Forwarded-For", "198.51.100.7:5555")
	if got := clientIP(r); got != "198.51.100.7" {
		t.Errorf("key = %q, want the entry on the proxy's own line", got)
	}
}

func TestRateLimiterRecoversFromFullTable(t *testing.T) {
	rl := newRateLimiter(20, 40)
	for i := range maxTrackedClients {
		rl.clients[strconv.Itoa(i)] = &clientBucket{last: time.Now().Add(-3 * time.Second)}
	}
	rl.lastPrune = time.Now().Add(-2 * time.Second)
	if !rl.Allow("new-client") {
		t.Error("new client refused although every bucket had refilled")
	}
}

// An incomplete body must not reach the client as a complete response.
func TestIncompleteBodyAbortsResponse(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write([]byte("0123456789"))
		w.(http.Flusher).Flush() // no Content-Length
		switch r.URL.Path {
		case "/over":
			w.Write([]byte("x"))
		case "/drop":
			panic(http.ErrAbortHandler)
		}
	}))
	defer origin.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveProxy(w, r, mediaKind{
			name: "image", defaultContentType: defaultContentType, contentTypePrefix: "image/",
			maxBytes: 10, semaphore: inFlight, client: originClient,
		})
	}))
	defer proxy.Close()

	for path, wantErr := range map[string]bool{"/exact": false, "/over": true, "/drop": true} {
		resp, err := http.Get(proxy.URL + "/?url=" + url.QueryEscape(origin.URL+path))
		if err == nil {
			_, err = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		if (err != nil) != wantErr {
			t.Errorf("%s: err = %v, want error: %v", path, err, wantErr)
		}
	}
}

func TestInvalidOriginStatus(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		c.Read(make([]byte, 4096))
		io.WriteString(c, "HTTP/1.1 099 X\r\nContent-Length: 0\r\n\r\n")
	}()
	if w := doReq(t, "/image?url="+url.QueryEscape("http://"+l.Addr().String())); w.Code != http.StatusBadGateway {
		t.Errorf("got %d, want 502", w.Code)
	}
}

func TestSafeContentType(t *testing.T) {
	video := mediaKind{defaultContentType: defaultVideoContentType, contentTypePrefix: "video/"}
	image := mediaKind{defaultContentType: defaultContentType, contentTypePrefix: "image/"}
	for _, tt := range []struct {
		kind     mediaKind
		in, want string
	}{
		{image, "image/png, text/html", defaultContentType},
		{image, "image/png; a=b, text/html", "image/png"},
		{image, "image/svg+xml; charset=utf-8", "image/svg+xml; charset=utf-8"},
		{video, `video/mp4; codecs="avc1.4d, mp4a.40"`, `video/mp4; codecs="avc1.4d, mp4a.40"`},
	} {
		if got := safeContentType(tt.in, tt.kind); got != tt.want {
			t.Errorf("safeContentType(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestLoopDetection(t *testing.T) {
	var marked atomic.Bool
	origin := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		marked.Store(r.Header.Get(loopHeader) != "")
	}))
	defer origin.Close()
	target := "/image?url=" + url.QueryEscape(origin.URL)
	doReq(t, target)
	if !marked.Load() {
		t.Error("origin request does not carry the loop marker")
	}
	r := httptest.NewRequest("GET", target, nil)
	r.Header.Set(loopHeader, "1")
	w := httptest.NewRecorder()
	proxyHandler(w, r)
	if w.Code != http.StatusLoopDetected {
		t.Errorf("got %d, want 508", w.Code)
	}
}

func TestRoutesSetSecurityHeadersAndExemptHealth(t *testing.T) {
	h := newHandler()
	get := func(method, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		if w.Header().Get("Content-Security-Policy") == "" || w.Header().Get("Referrer-Policy") == "" {
			t.Errorf("%s %s (%d): security headers missing", method, path, w.Code)
		}
		return w
	}
	if w := get("GET", "/nope"); w.Code != http.StatusNotFound {
		t.Errorf("unknown path: got %d, want 404", w.Code)
	}
	if w := get("POST", "/image"); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: got %d, want 405", w.Code)
	}
	limited := false
	for range 100 {
		limited = get("GET", "/image").Code == http.StatusTooManyRequests || limited
	}
	if !limited {
		t.Error("rate limiter never triggered")
	}
	if w := get("GET", "/health"); w.Code != http.StatusOK {
		t.Errorf("/health while rate limited: got %d, want 200", w.Code)
	}
}
