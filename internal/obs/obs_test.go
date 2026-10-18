package obs

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/Easlkad/throttle/throttletest"
)

func TestPathTemplate(t *testing.T) {
	for in, want := range map[string]string{
		"":                    "/",
		"/":                   "/",
		"relative":            "/",
		"/api/stats?since=12": "/api/stats",
		"/runs/42/logs#x":     "/runs/:id/logs",
		"/r/0f3a9c21b7":       "/r/:id",
		"/r/2f1c3e4a-5b6d-4e7f-8a9b-0c1d2e3f4a5b": "/r/:id",
		"/r/facade":                      "/r/facade",
		"/r/deadbeefcafe":                "/r/deadbeefcafe", // hex letters only: a word
		"/static/panel.js":               "/static/panel.js",
		"/a/" + strings.Repeat("x", 40):  "/a/:id",
		"/" + strings.Repeat("abc/", 60): "/" + strings.Repeat("abc/", 31)[:124] + "...",
	} {
		if got := PathTemplate(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func newObserver(t *testing.T) (*Observer, *throttletest.Clock, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	clock := throttletest.NewClock(time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC))
	return New(slog.New(slog.NewJSONHandler(&buf, nil)), clock), clock, &buf
}

func TestSnapshot(t *testing.T) {
	o, clock, _ := newObserver(t)
	state := "closed"
	r := o.Route("relay", false, func() string { return state })
	o.Route("panel", true, nil)

	rec := func(e Entry) {
		r.Begin()
		e.Route = r
		o.Record(e)
	}
	t0 := clock.Now().Unix()
	for range 8 {
		rec(Entry{Status: 200, TTFB: 3 * time.Millisecond})
	}
	rec(Entry{Status: 200, TTFB: 300 * time.Millisecond})
	rec(Entry{Status: 404, TTFB: time.Millisecond})
	clock.Advance(time.Second)
	rec(Entry{Status: 502, TTFB: time.Millisecond})
	rec(Entry{Status: 429, Limit: "route"})
	rec(Entry{Status: 429, Limit: "ip"})
	rec(Entry{Status: 503, Breaker: true})
	r.Begin() // still in flight
	clock.Advance(time.Second)

	s := o.Snapshot(0)
	if s.Last != t0+1 || len(s.Routes) != 2 {
		t.Fatalf("snapshot: %+v", s)
	}
	rs := s.Routes[0]
	if rs.Name != "relay" || rs.Builtin || rs.Breaker != "closed" || rs.InFlight != 1 {
		t.Errorf("route: %+v", rs)
	}
	want := [][nKinds + 1]int64{{t0, 9, 1, 0, 0, 0}, {t0 + 1, 0, 0, 1, 2, 1}}
	if len(rs.Series) != 2 || rs.Series[0] != want[0] || rs.Series[1] != want[1] {
		t.Errorf("series %v, want %v", rs.Series, want)
	}
	if rs.Totals != [nKinds]uint64{9, 1, 1, 2, 1} || rs.RPS != 1.4 {
		t.Errorf("totals %v rps %v", rs.Totals, rs.RPS)
	}
	// 11 timed answers (refusals are not timed): the median is in the
	// 2.5-5 ms bucket, the 95th percentile in the 250-500 ms one.
	if rs.P50 == nil || *rs.P50 < 2.5 || *rs.P50 > 5 || rs.P95 == nil || *rs.P95 < 250 || *rs.P95 > 500 {
		t.Errorf("p50 %v p95 %v", deref(rs.P50), deref(rs.P95))
	}
	if p := s.Routes[1]; !p.Builtin || p.Breaker != "" || p.P50 != nil || len(p.Series) != 0 {
		t.Errorf("idle route: %+v", p)
	}

	// since leaves out what the page already has.
	if s := o.Snapshot(t0); len(s.Routes[0].Series) != 1 || s.Routes[0].Series[0][0] != t0+1 {
		t.Errorf("since: %v", s.Routes[0].Series)
	}
	// Ten seconds on, the rate is 0 but the history is still there; after
	// the history's length, it is gone, slots reused or not.
	clock.Advance(10 * time.Second)
	if rs := o.Snapshot(0).Routes[0]; rs.RPS != 0 || rs.Totals[0] != 9 || rs.P50 == nil {
		t.Errorf("10 s later: %+v", rs)
	}
	clock.Advance(historyLen * time.Second)
	rec(Entry{Status: 200})
	clock.Advance(time.Second)
	if rs := o.Snapshot(0).Routes[0]; rs.Totals != [nKinds]uint64{1} || len(rs.Series) != 1 || rs.P50 == nil {
		t.Errorf("after the history: %+v", rs)
	}
}

func deref(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestQuantile(t *testing.T) {
	var h [nBuckets]uint64
	if _, ok := quantile(&h, 0.5); ok {
		t.Error("empty histogram has a quantile")
	}
	h[bucket(7*time.Millisecond)] = 10 // 5..10 ms
	if v, _ := quantile(&h, 0.5); math.Abs(v-7.5) > 1e-9 {
		t.Errorf("p50 %v", v)
	}
	h[nBuckets-1] = 100
	if v, _ := quantile(&h, 0.95); v != 10000 {
		t.Errorf("over the last bound: %v", v)
	}
}

func TestBreakerEvents(t *testing.T) {
	o, _, _ := newObserver(t)
	for i := range maxEvents + 5 {
		o.BreakerChange("canary", "closed", string(rune('a'+i)))
	}
	ev := o.Snapshot(0).Breakers
	if len(ev) != maxEvents || ev[0].To != "f" || ev[len(ev)-1].To != string(rune('a'+maxEvents+4)) {
		t.Errorf("events: %v", ev)
	}
}

func TestAccessLog(t *testing.T) {
	o, clock, buf := newObserver(t)
	r := o.Route("relay", false, nil)
	r.Begin()
	o.Record(Entry{Route: r, Method: "GET", Path: "/runs/42?token=secret", Status: 429, Duration: 1500 * time.Microsecond,
		Bytes: 120, RequestID: "abc", Client: "203.0.113.7", Limit: "ip"})
	o.Record(Entry{Method: "GET", Path: "/", Status: 404, Client: "203.0.113.7"})
	clock.Advance(24 * time.Hour)
	o.Record(Entry{Method: "GET", Path: "/", Status: 404, Client: "203.0.113.7"})

	var lines []map[string]any
	for l := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatal(err, l)
		}
		lines = append(lines, m)
	}
	if strings.Contains(buf.String(), "203.0.113") || strings.Contains(buf.String(), "secret") {
		t.Errorf("the log keeps the address or the query:\n%s", buf)
	}
	l := lines[0]
	if l["msg"] != "request" || l["route"] != "relay" || l["path"] != "/runs/:id" || l["status"] != 429.0 ||
		l["dur_ms"] != 1.5 || l["bytes"] != 120.0 || l["request_id"] != "abc" || l["limit"] != "ip" || l["breaker"] != nil {
		t.Errorf("line: %v", l)
	}
	c := l["client"].(string)
	if len(c) != 16 || lines[1]["client"] != c || lines[1]["route"] != "-" {
		t.Errorf("client hash %q, same day %v", c, lines[1])
	}
	if lines[2]["client"] == c {
		t.Error("the client hash did not change with the day")
	}
	if o.unrouted.Load() != 2 || r.inflight.Load() != 0 {
		t.Errorf("unrouted %d, in flight %d", o.unrouted.Load(), r.inflight.Load())
	}
}

func TestMetrics(t *testing.T) {
	o, _, _ := newObserver(t)
	r := o.Route("relay", false, func() string { return "half-open" })
	o.Route("echo", true, nil)
	for _, e := range []Entry{
		{Status: 200, TTFB: 3 * time.Millisecond, Bytes: 10},
		{Status: 200, TTFB: 20 * time.Second, Bytes: 5},
		{Status: 429, Limit: "route"},
		{Status: 503, Breaker: true},
	} {
		r.Begin()
		e.Route = r
		o.Record(e)
	}
	o.Record(Entry{Status: 404})
	var b strings.Builder
	if err := o.WriteMetrics(&b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{
		"# TYPE gateway_requests_total counter\n",
		`gateway_requests_total{route="relay",code="2xx"} 2` + "\n",
		`gateway_requests_total{route="relay",code="4xx"} 1` + "\n",
		`gateway_requests_total{route="relay",code="5xx"} 1` + "\n",
		`gateway_rate_limited_total{route="relay",policy="route"} 1` + "\n",
		`gateway_breaker_rejected_total{route="relay"} 1` + "\n",
		`gateway_response_bytes_total{route="relay"} 15` + "\n",
		`gateway_requests_in_flight{route="relay"} 0` + "\n",
		`gateway_request_duration_seconds_bucket{route="relay",le="0.0025"} 0` + "\n",
		`gateway_request_duration_seconds_bucket{route="relay",le="0.005"} 1` + "\n",
		`gateway_request_duration_seconds_bucket{route="relay",le="10"} 1` + "\n",
		`gateway_request_duration_seconds_bucket{route="relay",le="+Inf"} 2` + "\n",
		`gateway_request_duration_seconds_sum{route="relay"} 20.003` + "\n",
		`gateway_request_duration_seconds_count{route="relay"} 2` + "\n",
		`gateway_breaker_state{route="relay",state="half-open"} 1` + "\n",
		`gateway_breaker_state{route="relay",state="open"} 0` + "\n",
		"gateway_unrouted_requests_total 1\n",
		"go_goroutines ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(out, `gateway_breaker_state{route="echo"`) || strings.Contains(out, `route="echo",code=`) {
		t.Errorf("echo has no breaker and no requests:\n%s", out)
	}
}

func FuzzPathTemplate(f *testing.F) {
	for _, s := range []string{"", "/", "/a/1?x", "/r/0f3a9c21b7", "//", "/a%2F1", "\x00/\xff", "?#"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, p string) {
		got := PathTemplate(p)
		if got == "" || got[0] != '/' || len(got) > 128 || strings.ContainsAny(got, "?#") {
			t.Fatalf("%q -> %q", p, got)
		}
		if again := PathTemplate(got); again != got && len(got) < 128 {
			t.Fatalf("not stable: %q -> %q -> %q", p, got, again)
		}
	})
}
