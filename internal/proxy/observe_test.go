package proxy_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Easlkad/gateway/internal/config"
	"github.com/Easlkad/gateway/internal/proxy"
	"github.com/Easlkad/throttle/throttletest"
)

// logBuffer collects the gateway's JSON log lines.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// requests returns the access log lines.
func (b *logBuffer) requests(t *testing.T) []map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []map[string]any
	for l := range strings.SplitSeq(strings.TrimSpace(b.buf.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatal(err, l)
		}
		if m["msg"] == "request" {
			out = append(out, m)
		}
	}
	return out
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newLoggedGateway(t *testing.T, cfg string, opts ...proxy.Option) (*proxy.Gateway, *logBuffer) {
	t.Helper()
	c, err := config.Parse(strings.NewReader(cfg))
	if err != nil {
		t.Fatal(err)
	}
	var lb logBuffer
	gw := proxy.New(c, slog.New(slog.NewJSONHandler(&lb, nil)), opts...)
	t.Cleanup(gw.Close)
	return gw, &lb
}

func metrics(t *testing.T, gw *proxy.Gateway) string {
	t.Helper()
	var b strings.Builder
	if err := gw.Observer().WriteMetrics(&b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestAccessLogAndMetrics(t *testing.T) {
	up := echo("up", nil)
	t.Cleanup(up.Close)
	gw, lb := newLoggedGateway(t, fmt.Sprintf(`{"listen":[":8080"],"routes":[
		{"name":"relay","hosts":["relay.example"],"upstream":%q,"rate_limit":{"rate":1,"per":"1m"}}]}`, up.URL))
	ts := serve(t, gw, ":8080")

	req, _ := http.NewRequest("GET", ts.URL+"/runs/1234/view?secret=1", nil)
	req.Host = "relay.example"
	resp, _ := do(t, req)
	if resp.StatusCode != 200 {
		t.Fatal(resp.Status)
	}
	if resp, _ := get(t, ts, "relay.example"); resp.StatusCode != 429 {
		t.Fatal(resp.Status)
	}
	if resp, _ := get(t, ts, "other.example"); resp.StatusCode != 404 {
		t.Fatal(resp.Status)
	}

	lines := lb.requests(t)
	if len(lines) != 3 {
		t.Fatalf("%d request lines:\n%s", len(lines), lb)
	}
	ok, limited, unrouted := lines[0], lines[1], lines[2]
	if ok["route"] != "relay" || ok["path"] != "/runs/:id/view" || ok["status"] != 200.0 || ok["method"] != "GET" ||
		ok["request_id"] != resp.Header.Get("X-Request-ID") || ok["bytes"].(float64) == 0 || ok["limit"] != nil {
		t.Errorf("ok line: %v", ok)
	}
	if limited["status"] != 429.0 || limited["limit"] != "route" {
		t.Errorf("limited line: %v", limited)
	}
	if unrouted["route"] != "-" || unrouted["status"] != 404.0 {
		t.Errorf("unrouted line: %v", unrouted)
	}
	if c := ok["client"].(string); len(c) != 16 || limited["client"] != c {
		t.Errorf("client hash: %v %v", ok["client"], limited["client"])
	}
	if s := lb.String(); strings.Contains(s, "127.0.0.1") || strings.Contains(s, "secret") {
		t.Errorf("the log keeps the address or the query:\n%s", s)
	}

	m := metrics(t, gw)
	for _, want := range []string{
		`gateway_requests_total{route="relay",code="2xx"} 1`,
		`gateway_requests_total{route="relay",code="4xx"} 1`,
		`gateway_rate_limited_total{route="relay",policy="route"} 1`,
		`gateway_request_duration_seconds_count{route="relay"} 1`,
		`gateway_breaker_state{route="relay",state="closed"} 1`,
		`gateway_requests_in_flight{route="relay"} 0`,
		"gateway_unrouted_requests_total 1",
	} {
		if !strings.Contains(m, want+"\n") {
			t.Errorf("metrics miss %q:\n%s", want, m)
		}
	}
}

const panelConfig = `{"listen":[":8080"],"routes":[{"name":"site","hosts":["lab.example"],"upstream":%q}],
	"panel":{"hosts":["gateway.example"],"echo_limit":{"rate":1,"per":"1m","burst":3},
		"canary":{"breaker":{"no_health_check":true}}}}`

func panelGateway(t *testing.T, opts ...proxy.Option) (*httptest.Server, *proxy.Gateway, *logBuffer) {
	t.Helper()
	up := echo("site", nil)
	t.Cleanup(up.Close)
	gw, lb := newLoggedGateway(t, fmt.Sprintf(panelConfig, up.URL), opts...)
	return serve(t, gw, ":8080"), gw, lb
}

func panelReq(t *testing.T, ts *httptest.Server, method, path string, header ...string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, ts.URL+path, nil)
	req.Host = "gateway.example"
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	return do(t, req)
}

func TestPanel(t *testing.T) {
	ts, _, _ := panelGateway(t)

	resp, body := panelReq(t, ts, "GET", "/")
	csp := resp.Header.Get("Content-Security-Policy")
	if resp.StatusCode != 200 || !strings.Contains(body, "Every demo on this site goes through this gateway") ||
		!strings.Contains(csp, "script-src 'self'") || !strings.Contains(body, "3 at once, then 1 per minute") {
		t.Fatalf("page: %d %v\n%s", resp.StatusCode, resp.Header, body)
	}
	if resp.Header.Get("RateLimit-Limit") != "30" {
		t.Errorf("the page's own limit headers: %v", resp.Header)
	}
	if resp, _ := panelReq(t, ts, "GET", "/static/panel.js"); resp.StatusCode != 200 || resp.Header.Get("Cache-Control") == "" {
		t.Errorf("static: %v", resp.Status)
	}
	if resp, body := panelReq(t, ts, "GET", "/nope", "Accept", "text/html"); resp.StatusCode != 404 || !strings.Contains(body, "Nothing here") {
		t.Errorf("not found: %v %s", resp.Status, body)
	}
	// The built-in paths belong to the panel's host only.
	req, _ := http.NewRequest("GET", ts.URL+"/demo/echo", nil)
	req.Host = "lab.example"
	if resp, body := do(t, req); resp.StatusCode != 200 || decode(t, body).Name != "site" {
		t.Errorf("echo path on another host: %v %s", resp.Status, body)
	}

	// The echo: three pass with the budget counting down, then 429.
	for i, want := range []string{"2", "1", "0"} {
		resp, body := panelReq(t, ts, "GET", "/demo/echo")
		if resp.StatusCode != 200 || resp.Header.Get("RateLimit-Remaining") != want || !strings.Contains(body, `"ok":true`) {
			t.Fatalf("echo #%d: %v %v %s", i, resp.Status, resp.Header, body)
		}
	}
	resp, _ = panelReq(t, ts, "GET", "/demo/echo")
	if resp.StatusCode != 429 || resp.Header.Get("RateLimit-Limit") != "3" || resp.Header.Get("Retry-After") != "60" {
		t.Errorf("echo over the limit: %v %v", resp.Status, resp.Header)
	}
	if resp, _ := panelReq(t, ts, "POST", "/demo/echo"); resp.StatusCode != 405 {
		t.Errorf("POST echo: %v", resp.Status)
	}

	// Cross-origin posts are refused before they break anything.
	if resp, _ := panelReq(t, ts, "POST", "/demo/canary/break", "Origin", "https://evil.example"); resp.StatusCode != 403 {
		t.Errorf("cross-origin break: %v", resp.Status)
	}
	if resp, _ := panelReq(t, ts, "POST", "/demo/canary/break", "Sec-Fetch-Site", "cross-site"); resp.StatusCode != 403 {
		t.Errorf("cross-site break: %v", resp.Status)
	}

	var st struct {
		Last   int64
		Routes []struct {
			Name    string
			Builtin bool
			Breaker string
			Totals  [5]int
		}
		Canary struct{ Broken bool }
	}
	_, body = panelReq(t, ts, "GET", "/api/stats?since=0")
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatal(err, body)
	}
	var names []string
	for _, r := range st.Routes {
		names = append(names, fmt.Sprintf("%s/%v/%s", r.Name, r.Builtin, r.Breaker))
	}
	if got := strings.Join(names, " "); got != "site/false/closed panel/true/ echo/true/ canary/true/closed" || st.Canary.Broken {
		t.Errorf("stats routes: %s %+v", got, st.Canary)
	}
	// The snapshot covers whole seconds only, so it may not have them yet;
	// the totals are checked through the metrics in the canary test.
}

func TestCanaryBreaker(t *testing.T) {
	clock := throttletest.NewClock(time.Now())
	ts, gw, lb := panelGateway(t, proxy.WithClock(clock))

	if resp, body := panelReq(t, ts, "GET", "/demo/canary"); resp.StatusCode != 200 || !strings.Contains(body, "healthy") {
		t.Fatalf("healthy canary: %v %s", resp.Status, body)
	}
	resp, body := panelReq(t, ts, "POST", "/demo/canary/break", "Origin", "http://gateway.example")
	if resp.StatusCode != 200 || !strings.Contains(body, `"broken":true`) {
		t.Fatalf("break: %v %s", resp.Status, body)
	}
	if resp, body := panelReq(t, ts, "POST", "/demo/canary/break"); resp.StatusCode != 429 || resp.Header.Get("Retry-After") != "60" ||
		!strings.Contains(body, "can be broken again") {
		t.Errorf("second break: %v %v %s", resp.Status, resp.Header, body)
	}

	// With the success before, three failures make four outcomes, at least
	// half of them failed: it opens.
	for i := range 3 {
		if resp, _ := panelReq(t, ts, "GET", "/demo/canary"); resp.StatusCode != 502 {
			t.Fatalf("broken #%d: %v", i, resp.Status)
		}
	}
	resp, _ = panelReq(t, ts, "GET", "/demo/canary")
	if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "5" {
		t.Fatalf("open: %v %v", resp.Status, resp.Header)
	}

	// Half-open while still broken: the probe fails and it opens for 10 s.
	clock.Advance(5 * time.Second)
	if resp, _ := panelReq(t, ts, "GET", "/demo/canary"); resp.StatusCode != 502 {
		t.Fatalf("failed probe: %v", resp.Status)
	}
	if resp, _ := panelReq(t, ts, "GET", "/demo/canary"); resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "10" {
		t.Fatalf("open again: %v %v", resp.Status, resp.Header)
	}
	// The canary heals after 20 s; the next probe closes the breaker.
	clock.Advance(15 * time.Second)
	if resp, _ := panelReq(t, ts, "GET", "/demo/canary"); resp.StatusCode != 200 {
		t.Fatalf("probe after healing: %v", resp.Status)
	}
	if resp, _ := panelReq(t, ts, "GET", "/demo/canary"); resp.StatusCode != 200 {
		t.Fatalf("closed: %v", resp.Status)
	}

	var st struct {
		Breakers []struct{ Upstream, From, To string }
	}
	_, body = panelReq(t, ts, "GET", "/api/stats")
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatal(err)
	}
	var changes []string
	for _, e := range st.Breakers {
		changes = append(changes, e.Upstream+":"+e.From+">"+e.To)
	}
	want := "canary:closed>open canary:open>half-open canary:half-open>open canary:open>half-open canary:half-open>closed"
	if got := strings.Join(changes, " "); got != want {
		t.Errorf("breaker changes:\n got %s\nwant %s", got, want)
	}

	m := metrics(t, gw)
	for _, w := range []string{
		`gateway_requests_total{route="canary",code="2xx"} 3`,
		`gateway_requests_total{route="canary",code="5xx"} 6`,
		`gateway_breaker_rejected_total{route="canary"} 2`,
		`gateway_breaker_state{route="canary",state="closed"} 1`,
	} {
		if !strings.Contains(m, w+"\n") {
			t.Errorf("metrics miss %q:\n%s", w, m)
		}
	}
	var refused int
	for _, l := range lb.requests(t) {
		if l["route"] == "canary" && l["breaker"] == "open" {
			refused++
		}
	}
	if refused != 2 {
		t.Errorf("%d breaker refusals logged", refused)
	}
}
