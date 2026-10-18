package proxy_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Easlkad/gateway/internal/config"
	"github.com/Easlkad/gateway/internal/proxy"
)

// seen is what an echo upstream received.
type seen struct {
	Name, Host, Path, Query, Body string
	Header                        http.Header
}

// echo answers with what it received, plus the internal headers the gateway
// must not let out.
func echo(name string, hits *atomic.Int32) *httptest.Server {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		h := w.Header()
		h.Set("Server", "upstream/1.0")
		h.Set("X-Powered-By", "php")
		h.Set("X-Request-ID", "upstream-id")
		h.Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(seen{name, r.Host, r.URL.Path, r.URL.RawQuery, string(b), r.Header})
	}))
	return ts
}

func newGateway(t *testing.T, format string, upstreams ...*httptest.Server) *proxy.Gateway {
	t.Helper()
	args := make([]any, len(upstreams))
	for i, u := range upstreams {
		t.Cleanup(u.Close)
		args[i] = u.URL
	}
	c, err := config.Parse(strings.NewReader(fmt.Sprintf(format, args...)))
	if err != nil {
		t.Fatal(err)
	}
	gw := proxy.New(c, slog.New(slog.NewTextHandler(t.Output(), nil)))
	t.Cleanup(gw.Close)
	return gw
}

func serve(t *testing.T, gw *proxy.Gateway, listen string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(gw.Handler(listen))
	t.Cleanup(ts.Close)
	return ts
}

func do(t *testing.T, req *http.Request) (*http.Response, string) {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(b)
}

func decode(t *testing.T, body string) seen {
	t.Helper()
	var s seen
	if err := json.Unmarshal([]byte(body), &s); err != nil {
		t.Fatalf("%v: %q", err, body)
	}
	return s
}

var hexID = regexp.MustCompile(`^[0-9a-f]{24}$`)

func TestForwardingFromUntrustedPeer(t *testing.T) {
	gw := newGateway(t, `{"listen":[":8080"],"trusted_proxies":["10.0.0.0/8"],"client_ip_header":"X-Real-IP",
		"routes":[{"name":"relay","hosts":["relay.example"],"upstream":"%s"}]}`, echo("relay", nil))
	ts := serve(t, gw, ":8080")

	req, _ := http.NewRequest("GET", ts.URL+"/a/b?x=1", nil)
	req.Host = "relay.example"
	for k, v := range map[string]string{
		"X-Real-IP": "6.6.6.6", "X-Forwarded-For": "6.6.6.6", "X-Forwarded-Proto": "https",
		"X-Forwarded-Host": "evil.example", "CF-Connecting-IP": "6.6.6.6", "Forwarded": "for=6.6.6.6",
		"Connection": "Upgrade, X-Secret", "X-Secret": "1", "Upgrade": "websocket",
	} {
		req.Header.Set(k, v)
	}
	resp, body := do(t, req)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	s := decode(t, body)
	h := s.Header
	if s.Host != "relay.example" || s.Path != "/a/b" || s.Query != "x=1" {
		t.Errorf("host/path: %+v", s)
	}
	if h.Get("X-Real-IP") != "127.0.0.1" || h.Get("X-Forwarded-For") != "127.0.0.1" ||
		h.Get("X-Forwarded-Proto") != "http" || h.Get("X-Forwarded-Host") != "relay.example" {
		t.Errorf("spoofed client headers leaked: %v", h)
	}
	for _, k := range []string{"Cf-Connecting-Ip", "Forwarded", "X-Secret", "Upgrade"} {
		if _, ok := h[k]; ok {
			t.Errorf("%s reached the upstream: %v", k, h[k])
		}
	}
	if c := h.Get("Connection"); strings.Contains(strings.ToLower(c), "upgrade") {
		t.Errorf("Connection %q", c)
	}

	id := resp.Header.Values("X-Request-ID")
	if len(id) != 1 || !hexID.MatchString(id[0]) || h.Get("X-Request-ID") != id[0] {
		t.Errorf("request id: response %v, upstream %q", id, h.Get("X-Request-ID"))
	}
	if resp.Header.Get("Server") != "" || resp.Header.Get("X-Powered-By") != "" {
		t.Errorf("internal headers leaked: %v", resp.Header)
	}
}

func TestForwardingFromTrustedProxy(t *testing.T) {
	gw := newGateway(t, `{"listen":[":8080"],"trusted_proxies":["127.0.0.0/8"],"client_ip_header":"CF-Connecting-IP",
		"routes":[{"name":"site","upstream":"%s"}]}`, echo("site", nil))
	ts := serve(t, gw, ":8080")

	req, _ := http.NewRequest("GET", ts.URL, nil)
	req.Header.Set("CF-Connecting-IP", "2001:db8::7")
	req.Header.Set("X-Forwarded-For", "2001:db8::7")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Forwarded-Host", "lab.example")
	_, body := do(t, req)
	h := decode(t, body).Header
	if h.Get("X-Real-IP") != "2001:db8::7" || h.Get("X-Forwarded-For") != "2001:db8::7, 127.0.0.1" ||
		h.Get("X-Forwarded-Proto") != "https" || h.Get("X-Forwarded-Host") != "lab.example" {
		t.Errorf("trusted headers: %v", h)
	}
	if _, ok := h["Cf-Connecting-Ip"]; ok {
		t.Errorf("inbound client header passed on: %v", h)
	}
}

func TestRouting(t *testing.T) {
	gw := newGateway(t, `{"listen":[":8080"],"routes":[
		{"name":"a","hosts":["a.example"],"upstream":"%s"},
		{"name":"b","hosts":["b.example","b2.example"],"upstream":"%s"},
		{"name":"c","listen":[":8081"],"upstream":"%s"}]}`, echo("a", nil), echo("b", nil), echo("c", nil))
	main, other := serve(t, gw, ":8080"), serve(t, gw, ":8081")
	if l := strings.Join(gw.Listeners(), ","); l != ":8080,:8081" {
		t.Errorf("listeners %s", l)
	}
	cases := []struct {
		ts         *httptest.Server
		host, want string
	}{
		{main, "a.example", "a"},
		{main, "A.Example.:8080", "a"},
		{main, "b2.example", "b"},
		{main, "c.example", "404"},
		{main, "localhost", "404"},
		{other, "anything.example", "c"},
		{other, "a.example", "c"},
	}
	for _, c := range cases {
		req, _ := http.NewRequest("GET", c.ts.URL, nil)
		req.Host = c.host
		resp, body := do(t, req)
		got := fmt.Sprint(resp.StatusCode)
		if resp.StatusCode == 200 {
			got = decode(t, body).Name
		}
		if got != c.want {
			t.Errorf("%s: %s, want %s", c.host, got, c.want)
		}
		if resp.StatusCode == 404 && !strings.Contains(body, "Request ID: ") {
			t.Errorf("404 body %q", body)
		}
	}
}

func TestMethodsAndBodyLimit(t *testing.T) {
	var hits atomic.Int32
	gw := newGateway(t, `{"listen":[":8080"],"routes":[{"name":"a","upstream":"%s","methods":["GET","POST"],"max_body_bytes":10}]}`,
		echo("a", &hits))
	ts := serve(t, gw, ":8080")

	req, _ := http.NewRequest("DELETE", ts.URL, nil)
	if resp, _ := do(t, req); resp.StatusCode != 405 || resp.Header.Get("Allow") != "GET, POST" {
		t.Errorf("DELETE: %d Allow %q", resp.StatusCode, resp.Header.Get("Allow"))
	}

	req, _ = http.NewRequest("POST", ts.URL, strings.NewReader("12345678901"))
	if resp, _ := do(t, req); resp.StatusCode != 413 {
		t.Errorf("declared too large: %d", resp.StatusCode)
	}
	if hits.Load() != 0 {
		t.Errorf("upstream was called %d times", hits.Load())
	}

	// No Content-Length: the limit is found while streaming the body.
	req, _ = http.NewRequest("POST", ts.URL, io.MultiReader(strings.NewReader(strings.Repeat("x", 30))))
	if resp, _ := do(t, req); resp.StatusCode != 413 {
		t.Errorf("chunked too large: %d", resp.StatusCode)
	}

	req, _ = http.NewRequest("POST", ts.URL, io.MultiReader(strings.NewReader("1234567890")))
	resp, body := do(t, req)
	if resp.StatusCode != 200 || decode(t, body).Body != "1234567890" {
		t.Errorf("at the limit: %d %s", resp.StatusCode, body)
	}
}

func TestSlowBody(t *testing.T) {
	gw := newGateway(t, `{"listen":[":8080"],"server":{"body_read_timeout":"200ms"},
		"routes":[{"name":"a","upstream":"%s","methods":["POST"]}]}`, echo("a", nil))
	ts := serve(t, gw, ":8080")

	conn, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprint(conn, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\nhello")
	start := time.Now()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 408 || time.Since(start) > 2*time.Second {
		t.Errorf("%d after %v", resp.StatusCode, time.Since(start))
	}
}

func TestUpstreamFailures(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}))
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close() // its address now refuses connections
	gw := newGateway(t, `{"listen":[":8080"],"routes":[
		{"name":"slow","hosts":["slow"],"upstream":"%s","timeout":"100ms"},
		{"name":"down","hosts":["down"],"upstream":"%s"}]}`, slow, down)
	ts := serve(t, gw, ":8080")

	for host, want := range map[string]int{"slow": 504, "down": 502} {
		req, _ := http.NewRequest("GET", ts.URL, nil)
		req.Host = host
		resp, body := do(t, req)
		if resp.StatusCode != want || !strings.Contains(body, resp.Header.Get("X-Request-ID")) {
			t.Errorf("%s: %d %q", host, resp.StatusCode, body)
		}
	}
}

func TestRequestID(t *testing.T) {
	gw := newGateway(t, `{"listen":[":8080"],"routes":[{"name":"a","upstream":"%s"}]}`, echo("a", nil))
	ts := serve(t, gw, ":8080")
	for in, keep := range map[string]bool{
		"3f2c-91_ab.7":          true,
		"bad id!":               false,
		strings.Repeat("a", 65): false,
		"":                      false,
	} {
		req, _ := http.NewRequest("GET", ts.URL, nil)
		if in != "" {
			req.Header.Set("X-Request-ID", in)
		}
		resp, body := do(t, req)
		got, up := resp.Header.Get("X-Request-ID"), decode(t, body).Header.Get("X-Request-ID")
		if got != up || keep && got != in || !keep && !hexID.MatchString(got) {
			t.Errorf("in %q: response %q, upstream %q", in, got, up)
		}
	}
}

// sse sends one event and then holds the stream open until the request ends.
func sse(ended chan<- struct{}) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		ended <- struct{}{}
	}))
}

func TestStreamingAndDrain(t *testing.T) {
	ended := make(chan struct{}, 4)
	gw := newGateway(t, `{"listen":[":8080"],"routes":[{"name":"s","upstream":"%s"}]}`, sse(ended))
	ts := serve(t, gw, ":8080")

	resp, err := http.Get(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	line := make(chan string, 1)
	br := bufio.NewReader(resp.Body)
	go func() { s, _ := br.ReadString('\n'); line <- s }()
	select {
	case s := <-line:
		if s != "data: one\n" {
			t.Fatalf("first line %q", s)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the event was buffered instead of streamed")
	}

	if n := gw.Drain(); n != 1 {
		t.Errorf("Drain ended %d streams, want 1", n)
	}
	waitEnd(t, br, ended)

	// Streams that start after Drain end at once.
	resp2, err := http.Get(ts.URL)
	if err == nil {
		defer resp2.Body.Close()
		waitEnd(t, bufio.NewReader(resp2.Body), ended)
	}
}

func waitEnd(t *testing.T, br *bufio.Reader, ended <-chan struct{}) {
	t.Helper()
	done := make(chan struct{})
	go func() { io.Copy(io.Discard, br); close(done) }()
	for _, c := range []<-chan struct{}{done, ended} {
		select {
		case <-c:
		case <-time.After(2 * time.Second):
			t.Fatal("stream did not end")
		}
	}
}

func TestGracefulShutdown(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		fmt.Fprint(w, "finished")
	}))
	ended := make(chan struct{}, 1)
	gw := newGateway(t, `{"listen":[":8080"],"routes":[
		{"name":"slow","hosts":["slow"],"upstream":"%s"},
		{"name":"s","upstream":"%s"}]}`, slow, sse(ended))
	ts := serve(t, gw, ":8080")

	stream, err := http.Get(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	result := make(chan string, 1)
	go func() {
		req, _ := http.NewRequest("GET", ts.URL, nil)
		req.Host = "slow"
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			result <- err.Error()
			return
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		result <- string(b)
	}()
	time.Sleep(100 * time.Millisecond)

	start := time.Now()
	gw.Drain()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ts.Config.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("shutdown took %v", d)
	}
	if r := <-result; r != "finished" {
		t.Errorf("in-flight request: %q", r)
	}
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Error("the stream was not ended")
	}
}

// FuzzHandler sends hostile Host, client address and request ID headers
// through the whole gateway: it must never pass a spoofed address upstream
// or answer with a request ID that could break a header or a log line.
func FuzzHandler(f *testing.F) {
	up := echo("a", nil)
	defer up.Close()
	c, err := config.Parse(strings.NewReader(`{"listen":[":8080"],"trusted_proxies":["10.0.0.0/8"],"client_ip_header":"X-Real-IP",
		"routes":[{"name":"a","hosts":["a.example"],"upstream":"` + up.URL + `","breaker":{"disabled":true}}]}`))
	if err != nil {
		f.Fatal(err)
	}
	gw := proxy.New(c, slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer gw.Close()
	h := gw.Handler(":8080")
	validID := regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

	f.Add("a.example", "6.6.6.6", "6.6.6.6", "abc")
	f.Add("A.EXAMPLE.:80", "", "1.1.1.1, 2.2.2.2", "")
	f.Add("[::1]:80", "::1", "", "x y")
	f.Add("a.example\r\nX-Real-IP: 6.6.6.6", "\r\n", "\x00", "id\nX: y")
	f.Fuzz(func(t *testing.T, host, realIP, xff, id string) {
		req := httptest.NewRequest("GET", "/", nil) // from 192.0.2.1, untrusted
		req.Host = host
		req.Header["X-Real-IP"] = []string{realIP}
		req.Header["X-Forwarded-For"] = []string{xff}
		req.Header["X-Request-Id"] = []string{id}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		got := rec.Header().Values("X-Request-ID")
		if len(got) != 1 || !validID.MatchString(got[0]) || validID.MatchString(id) && got[0] != id {
			t.Fatalf("request id %q for %q", got, id)
		}
		switch rec.Code {
		case 200:
			var s seen
			if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
				t.Fatal(err)
			}
			if s.Header.Get("X-Real-IP") != "192.0.2.1" || s.Header.Get("X-Forwarded-For") != "192.0.2.1" {
				t.Fatalf("spoofed address upstream: %v", s.Header)
			}
		case 404, 502:
		default:
			t.Fatalf("status %d: %s", rec.Code, rec.Body)
		}
	})
}
