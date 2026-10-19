// Package obs is what the gateway knows about its traffic: an access log
// line per request, Prometheus metrics, and a per-second history of the last
// minutes for the live panel. Client addresses never reach any of them; the
// log carries a keyed hash that changes every day.
package obs

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Easlkad/throttle"
)

// Observer collects every route's numbers. It is safe for concurrent use.
type Observer struct {
	log   *slog.Logger
	clock throttle.Clock
	anon  *anonymizer

	routes   []*Route // in the order they were added; fixed after setup
	unrouted atomic.Int64

	mu     sync.Mutex
	events []BreakerEvent // the latest last, at most maxEvents
}

const maxEvents = 20

// New returns an Observer that logs requests to log. The clock times the
// history and the daily key of the client hash.
func New(log *slog.Logger, clock throttle.Clock) *Observer {
	if clock == nil {
		clock = throttle.SystemClock
	}
	return &Observer{log: log, clock: clock, anon: newAnonymizer(clock)}
}

// Route adds a route. breaker returns the state of its upstream's breaker,
// or "" when it has none; it may be nil. builtin marks the panel's own
// routes. Routes are added while the gateway is built, before any traffic.
func (o *Observer) Route(name string, builtin bool, breaker func() string) *Route {
	if breaker == nil {
		breaker = func() string { return "" }
	}
	r := &Route{name: name, builtin: builtin, breaker: breaker}
	o.routes = append(o.routes, r)
	return r
}

// Entry is one finished request.
type Entry struct {
	Route  *Route // nil when no route took the request
	Method string
	Path   string // as requested; logged as a template
	Status int
	// Duration is the whole exchange; TTFB is until the response headers.
	// Latency figures use TTFB, so a long stream does not count as slow.
	Duration, TTFB time.Duration
	Bytes          int64
	RequestID      string
	Client         string // the rate limit key; hashed before it is logged
	Limit          string // the policy that refused the request: "key", "route", "ip" or ""
	Breaker        bool   // refused because the upstream's breaker was open
}

// Record logs a request and counts it. A request that went through Begin
// is no longer in flight afterwards.
func (o *Observer) Record(e Entry) {
	route := "-"
	if e.Route != nil {
		route = e.Route.name
		e.Route.record(o.clock.Now().Unix(), e)
	} else {
		o.unrouted.Add(1)
	}
	attrs := []slog.Attr{
		slog.String("route", route),
		slog.String("method", e.Method),
		slog.String("path", PathTemplate(e.Path)),
		slog.Int("status", e.Status),
		slog.Float64("dur_ms", ms(e.Duration)),
		slog.Float64("ttfb_ms", ms(e.TTFB)),
		slog.Int64("bytes", e.Bytes),
		slog.String("request_id", e.RequestID),
		slog.String("client", o.anon.hash(e.Client)),
	}
	if e.Limit != "" {
		attrs = append(attrs, slog.String("limit", e.Limit))
	}
	if e.Breaker {
		attrs = append(attrs, slog.String("breaker", "open"))
	}
	o.log.LogAttrs(context.Background(), slog.LevelInfo, "request", attrs...)
}

// BreakerEvent is a change of a breaker's state.
type BreakerEvent struct {
	At       int64  `json:"at"` // unix milliseconds
	Upstream string `json:"upstream"`
	From     string `json:"from"`
	To       string `json:"to"`
}

// BreakerChange remembers a change of state for the panel. upstream names
// the breaker by the first route to it.
func (o *Observer) BreakerChange(upstream, from, to string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, BreakerEvent{o.clock.Now().UnixMilli(), upstream, from, to})
	if len(o.events) > maxEvents {
		o.events = o.events[len(o.events)-maxEvents:]
	}
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// PathTemplate makes a path fit for a log: no query, and segments that look
// like IDs (numbers, long hex, UUIDs, anything over 32 bytes) become ":id",
// so the log does not keep what users looked at. It is at most 128 bytes.
func PathTemplate(p string) string {
	if i := strings.IndexAny(p, "?#"); i >= 0 {
		p = p[:i]
	}
	if p == "" || p[0] != '/' {
		return "/"
	}
	segs := strings.Split(p[1:], "/")
	for i, s := range segs {
		if idLike(s) {
			segs[i] = ":id"
		}
	}
	p = "/" + strings.Join(segs, "/")
	if len(p) > 128 {
		p = p[:125] + "..."
	}
	return p
}

func idLike(s string) bool {
	if s == "" {
		return false
	}
	if len(s) > 32 {
		return true
	}
	// A word made of the letters a to f is not an ID; a hash or UUID has
	// digits too.
	digits, hex, anyDigit := true, len(s) >= 8, false
	for _, c := range s {
		isDigit := c >= '0' && c <= '9'
		anyDigit = anyDigit || isDigit
		digits = digits && isDigit
		hex = hex && (isDigit || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' || c == '-')
	}
	return digits || hex && anyDigit
}
