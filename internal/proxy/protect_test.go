package proxy_test

import (
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func get(t *testing.T, ts *httptest.Server, host string, header ...string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", ts.URL+"/", nil)
	req.Host = host
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	return do(t, req)
}

func TestRateLimits(t *testing.T) {
	var hits atomic.Int32
	up := echo("up", &hits)
	gw := newGateway(t, `{"listen":[":8080"],"ip_limit":{"rate":3,"per":"1m"},"routes":[
		{"name":"a","hosts":["a"],"upstream":"%[1]s","rate_limit":{"rate":2,"per":"1m"}},
		{"name":"b","hosts":["b"],"upstream":"%[1]s"}]}`, up)
	ts := serve(t, gw, ":8080")

	for i, want := range []int{200, 200, 429} {
		if resp, body := get(t, ts, "a"); resp.StatusCode != want {
			t.Fatalf("a #%d: %d %s", i, resp.StatusCode, body)
		}
	}
	resp, body := get(t, ts, "a")
	h := resp.Header
	if h.Get("RateLimit-Limit") != "2" || h.Get("RateLimit-Remaining") != "0" || h.Get("Retry-After") != "30" ||
		!strings.Contains(body, "429 Too Many Requests") || !strings.Contains(body, h.Get("X-Request-ID")) {
		t.Errorf("429: %v %q", h, body)
	}
	if hits.Load() != 2 {
		t.Errorf("upstream saw %d requests", hits.Load())
	}
	// The refusals on a did not use up the allowance over all routes: one of
	// the three is left for b.
	if resp, _ := get(t, ts, "b"); resp.StatusCode != 200 || resp.Header.Get("RateLimit-Limit") != "" {
		t.Fatalf("b: %d %v", resp.StatusCode, resp.Header)
	}
	if resp, _ := get(t, ts, "b"); resp.StatusCode != 429 || resp.Header.Get("RateLimit-Limit") != "3" {
		t.Fatalf("b over the ip limit: %d %v", resp.StatusCode, resp.Header)
	}
}

func TestRateLimitKeyFromTrustedProxy(t *testing.T) {
	gw := newGateway(t, `{"listen":[":8080"],"trusted_proxies":["127.0.0.0/8"],"client_ip_header":"X-Real-IP",
		"routes":[{"name":"a","upstream":"%s","rate_limit":{"rate":1,"per":"1m"}}]}`, echo("a", nil))
	ts := serve(t, gw, ":8080")
	for _, ip := range []string{"192.0.2.1", "192.0.2.2", "2001:db8::1"} {
		if resp, _ := get(t, ts, "a", "X-Real-IP", ip); resp.StatusCode != 200 {
			t.Fatalf("%s: %d", ip, resp.StatusCode)
		}
	}
	// The same /64 is the same client.
	if resp, _ := get(t, ts, "a", "X-Real-IP", "2001:db8::2"); resp.StatusCode != 429 {
		t.Fatalf("same /64: %d", resp.StatusCode)
	}
}

func TestKeyLimit(t *testing.T) {
	var hits atomic.Int32
	gw := newGateway(t, `{"listen":[":8080"],"trusted_proxies":["127.0.0.0/8"],"client_ip_header":"X-Real-IP",
		"ip_limit":{"rate":4,"per":"1m"},"routes":[
		{"name":"a","hosts":["a"],"upstream":"%[1]s","key_limit":{"header":"Authorization","rate":2,"per":"1m"}},
		{"name":"b","hosts":["b"],"upstream":"%[1]s"}]}`, echo("up", &hits))
	ts := serve(t, gw, ":8080")
	key := func(k, ip string) []string { return []string{"Authorization", "Bearer " + k, "X-Real-IP", ip} }

	// One key from two addresses shares one allowance.
	for i, c := range []struct {
		h    []string
		want int
	}{{key("k1", "192.0.2.1"), 200}, {key("k1", "192.0.2.2"), 200}, {key("k1", "192.0.2.3"), 429}} {
		if resp, body := get(t, ts, "a", c.h...); resp.StatusCode != c.want {
			t.Fatalf("k1 #%d: %d %s", i, resp.StatusCode, body)
		}
	}
	resp, _ := get(t, ts, "a", key("k1", "192.0.2.1")...)
	if h := resp.Header; h.Get("RateLimit-Limit") != "2" || h.Get("Retry-After") != "30" {
		t.Errorf("429 headers: %v", h)
	}
	// The refusals did not use up the address's allowance: 192.0.2.1 made
	// one allowed request, so three are left, and a second key behind the
	// same address gets its own two.
	for i, want := range []int{200, 200, 429} {
		if resp, _ := get(t, ts, "a", key("k2", "192.0.2.1")...); resp.StatusCode != want {
			t.Fatalf("k2 #%d: %d", i, resp.StatusCode)
		}
	}
	// Without the header only the address limits apply.
	for i, want := range []int{200, 429} {
		if resp, _ := get(t, ts, "a", "X-Real-IP", "192.0.2.1"); resp.StatusCode != want {
			t.Fatalf("no key #%d: %d", i, resp.StatusCode)
		}
	}
	// The key limit is the route's own: the same key on b is not counted.
	if resp, _ := get(t, ts, "b", key("k1", "192.0.2.9")...); resp.StatusCode != 200 {
		t.Fatalf("b: %d", resp.StatusCode)
	}
	if hits.Load() != 6 {
		t.Errorf("upstream saw %d requests", hits.Load())
	}
	if !strings.Contains(metrics(t, gw), `gateway_rate_limited_total{route="a",policy="key"} 3`) {
		t.Errorf("metrics:\n%s", metrics(t, gw))
	}
}

// TestDemoRateLimitHeadersPass checks that a demo's own rate limit headers
// reach the client as they are, not doubled up with the gateway's.
func TestDemoRateLimitHeadersPass(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("RateLimit-Limit", "99")
	}))
	gw := newGateway(t, `{"listen":[":8080"],"ip_limit":{"rate":5},"routes":[{"name":"a","upstream":"%s","rate_limit":{"rate":5}}]}`, up)
	resp, _ := get(t, serve(t, gw, ":8080"), "a")
	if v := resp.Header.Values("RateLimit-Limit"); len(v) != 1 || v[0] != "99" {
		t.Errorf("RateLimit-Limit %q", v)
	}
}

// flaky answers 500 or 503 while broken and records what it got.
type flaky struct {
	broken, sick atomic.Bool
	hits         atomic.Int32
}

func (f *flaky) server() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			if f.sick.Load() {
				w.WriteHeader(500)
			}
			return
		}
		f.hits.Add(1)
		if f.broken.Load() {
			http.Error(w, "busy", http.StatusServiceUnavailable)
		}
	}))
}

func TestUpstream5xxDoesNotTripByDefault(t *testing.T) {
	f := &flaky{}
	f.broken.Store(true)
	gw := newGateway(t, `{"listen":[":8080"],"routes":[{"name":"a","upstream":"%s",
		"breaker":{"min_requests":3,"no_health_check":true}}]}`, f.server())
	ts := serve(t, gw, ":8080")
	for range 10 {
		get(t, ts, "a")
	}
	if f.hits.Load() != 10 {
		t.Errorf("the demo's own 503s opened the breaker: %d of 10 reached it", f.hits.Load())
	}
}

func TestBreakerCounting5xx(t *testing.T) {
	f := &flaky{}
	f.broken.Store(true)
	gw := newGateway(t, `{"listen":[":8080"],"routes":[{"name":"a","upstream":"%s",
		"breaker":{"count_5xx":true,"min_requests":3,"open_for":"200ms","no_health_check":true}}]}`, f.server())
	ts := serve(t, gw, ":8080")
	for range 3 {
		if resp, _ := get(t, ts, "a"); resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "" {
			t.Fatalf("upstream answer: %d %v", resp.StatusCode, resp.Header)
		}
	}
	resp, body := get(t, ts, "a")
	if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "1" || !strings.Contains(body, "giving it a moment") {
		t.Fatalf("open: %d %v %q", resp.StatusCode, resp.Header, body)
	}
	if f.hits.Load() != 3 {
		t.Fatalf("upstream reached while open: %d", f.hits.Load())
	}

	f.broken.Store(false)
	time.Sleep(250 * time.Millisecond)
	for range 3 {
		if resp, _ := get(t, ts, "a"); resp.StatusCode != 200 {
			t.Fatalf("after recovery: %d", resp.StatusCode)
		}
	}
}

func TestBreakerOnUnreachableUpstream(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	gw := newGateway(t, `{"listen":[":8080"],"routes":[{"name":"a","upstream":"%s",
		"breaker":{"min_requests":2,"no_health_check":true}}]}`, down)
	ts := serve(t, gw, ":8080")
	for _, want := range []int{502, 502, 503, 503} {
		if resp, _ := get(t, ts, "a"); resp.StatusCode != want {
			t.Fatalf("%d, want %d", resp.StatusCode, want)
		}
	}
}

// TestClientsGivingUpDoNotTrip checks that requests the client cancels are
// not held against the upstream.
func TestClientsGivingUpDoNotTrip(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			select {
			case <-time.After(5 * time.Second):
			case <-r.Context().Done():
			}
		}
	}))
	gw := newGateway(t, `{"listen":[":8080"],"routes":[{"name":"a","upstream":"%s",
		"breaker":{"min_requests":2,"no_health_check":true}}]}`, up)
	ts := serve(t, gw, ":8080")
	client := &http.Client{Timeout: 50 * time.Millisecond}
	for range 4 {
		req, _ := http.NewRequest("GET", ts.URL+"/slow", nil)
		req.Host = "a"
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
			t.Fatal("slow request answered")
		}
	}
	time.Sleep(50 * time.Millisecond) // the gateway sees the cancels
	if resp, _ := get(t, ts, "a"); resp.StatusCode != 200 {
		t.Fatalf("breaker opened on cancels: %d", resp.StatusCode)
	}
}

// eventually polls the route until it answers want.
func eventually(t *testing.T, ts *httptest.Server, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		resp, _ := get(t, ts, "a")
		if resp.StatusCode == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("still %d, want %d", resp.StatusCode, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHealthChecks(t *testing.T) {
	f := &flaky{}
	gw := newGateway(t, `{"listen":[":8080"],"routes":[{"name":"a","upstream":"%s",
		"breaker":{"health_interval":"20ms","health_failures":2,"open_for":"50ms","max_open_for":"50ms"}}]}`, f.server())
	ts := serve(t, gw, ":8080")
	f.sick.Store(true)
	// No traffic failed, yet the health checks open the breaker...
	eventually(t, ts, 503)
	f.sick.Store(false)
	// ...and close it again once the upstream is healthy.
	eventually(t, ts, 200)
}

func TestErrorPages(t *testing.T) {
	gw := newGateway(t, `{"listen":[":8080"],"home":"https://lab.example/","routes":[
		{"name":"a","hosts":["a"],"upstream":"%s","rate_limit":{"rate":1,"per":"1m"}}]}`, echo("a", nil))
	ts := serve(t, gw, ":8080")

	resp, body := get(t, ts, "nowhere")
	if ct := resp.Header.Get("Content-Type"); resp.StatusCode != 404 || !strings.HasPrefix(ct, "text/plain") || resp.Header.Get("Content-Security-Policy") != "" {
		t.Errorf("plain: %d %s", resp.StatusCode, ct)
	}

	browser := []string{"Accept", "text/html,application/xhtml+xml,*/*;q=0.8"}
	resp, body = get(t, ts, "nowhere", browser...)
	if ct := resp.Header.Get("Content-Type"); resp.StatusCode != 404 || ct != "text/html; charset=utf-8" {
		t.Fatalf("html: %d %s", resp.StatusCode, ct)
	}
	if !strings.Contains(body, "Nothing here") || !strings.Contains(body, resp.Header.Get("X-Request-ID")) ||
		!strings.Contains(body, `href="https://lab.example/"`) {
		t.Errorf("page: %s", body)
	}
	// The CSP allows exactly the page's own style element and nothing else.
	css := regexp.MustCompile(`(?s)<style>(.*)</style>`).FindStringSubmatch(body)
	if css == nil {
		t.Fatal("no style element")
	}
	sum := sha256.Sum256([]byte(css[1]))
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.HasPrefix(csp, "default-src 'none'; style-src 'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'") {
		t.Errorf("CSP %q does not match the style", csp)
	}

	get(t, ts, "a")
	resp, body = get(t, ts, "a", browser...)
	if resp.StatusCode != 429 || !strings.Contains(body, "try again in 60 seconds") {
		t.Errorf("429 page: %d %s", resp.StatusCode, body)
	}
}
