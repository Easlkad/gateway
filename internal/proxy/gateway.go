// Package proxy is the gateway's reverse proxy. It picks a route by the
// listener a request came in on and its Host, cleans up headers in both
// directions, passes the client address on and streams responses through.
package proxy

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/Easlkad/gateway/internal/breaker"
	"github.com/Easlkad/gateway/internal/config"
	"github.com/Easlkad/gateway/internal/limit"
	"github.com/Easlkad/throttle"
	"github.com/Easlkad/throttle/throttlehttp"
)

// Gateway serves every route of a config.
type Gateway struct {
	log         *slog.Logger
	clock       throttle.Clock
	routes      []*route
	listeners   map[string]*router
	upstreams   map[string]*upstream // by upstream URL
	drain       drainer
	clientAddr  func(*http.Request) netip.Addr
	limitKey    throttlehttp.KeyFunc
	ipLimit     *limit.Policy // over all routes; nil for none
	trusted     []netip.Prefix
	upstreamIP  string   // header the client address goes upstream in
	ipHeaders   []string // client address headers removed before that
	bodyTimeout time.Duration
	home        string // link on error pages

	stop     chan struct{} // ends the health checks
	stopOnce sync.Once
	health   sync.WaitGroup
}

// Option configures a Gateway.
type Option func(*Gateway)

// WithClock replaces the clock of the rate limiters and breakers, for tests.
func WithClock(c throttle.Clock) Option { return func(g *Gateway) { g.clock = c } }

// router holds the routes of one listener.
type router struct {
	hosts map[string]*route
	any   *route // takes every host not in hosts
}

// New builds the gateway for a validated config and starts the health
// checks of its upstreams; Close stops them.
func New(c *config.Config, log *slog.Logger, opts ...Option) *Gateway {
	g := &Gateway{
		log:         log,
		clock:       throttle.SystemClock,
		listeners:   map[string]*router{},
		upstreams:   map[string]*upstream{},
		clientAddr:  throttlehttp.ClientAddr(c.ClientIPHeader, c.Trusted...),
		limitKey:    throttlehttp.ClientIP(c.ClientIPHeader, c.Trusted...),
		trusted:     c.Trusted,
		upstreamIP:  c.UpstreamIPHeader,
		bodyTimeout: c.Server.BodyReadTimeout.D(),
		home:        c.Home,
		stop:        make(chan struct{}),
	}
	for _, opt := range opts {
		opt(g)
	}
	if c.IPLimit != nil {
		g.ipLimit = &limit.Policy{Name: "ip", Limiter: limit.New(*c.IPLimit, throttle.WithClock(g.clock))}
	}
	for _, h := range []string{"X-Real-IP", "CF-Connecting-IP", "True-Client-IP", "X-Client-IP", c.ClientIPHeader, c.UpstreamIPHeader} {
		if h = http.CanonicalHeaderKey(h); h != "" && !slices.Contains(g.ipHeaders, h) {
			g.ipHeaders = append(g.ipHeaders, h)
		}
	}
	for _, rc := range c.Routes {
		rt := g.newRoute(rc)
		g.routes = append(g.routes, rt)
		for _, l := range rc.Listen {
			lr := g.listeners[l]
			if lr == nil {
				lr = &router{hosts: map[string]*route{}}
				g.listeners[l] = lr
			}
			if len(rc.Hosts) == 0 {
				lr.any = rt
			}
			for _, h := range rc.Hosts {
				lr.hosts[h] = rt
			}
		}
	}
	for _, u := range g.upstreams {
		if u.breaker != nil && !u.cfg.NoHealthCheck {
			g.health.Go(func() { g.checkHealth(u) })
		}
	}
	return g
}

// upstream is a backend and its breaker, shared by the routes to it.
type upstream struct {
	url     string
	cfg     config.Breaker
	breaker *breaker.Breaker // nil when disabled
}

func (g *Gateway) upstream(c config.Route) *upstream {
	key := c.UpstreamURL.String()
	if u := g.upstreams[key]; u != nil {
		return u
	}
	u := &upstream{url: key, cfg: c.Breaker}
	if !c.Breaker.Disabled {
		b := c.Breaker
		u.breaker = breaker.New(breaker.Config{
			Window:         b.Window.D(),
			MinRequests:    b.MinRequests,
			FailureRatio:   b.FailureRatio,
			OpenFor:        b.OpenFor.D(),
			MaxOpenFor:     b.MaxOpenFor.D(),
			HealthFailures: b.HealthFailures,
		}, g.clock, func(from, to breaker.State) {
			g.log.Info("breaker", "upstream", c.UpstreamURL.Host, "from", from.String(), "to", to.String())
		})
	}
	g.upstreams[key] = u
	return u
}

// checkHealth asks the upstream's health path every interval until Close.
// It has a client of its own, so a busy route cannot crowd its checks out.
func (g *Gateway) checkHealth(u *upstream) {
	interval := u.cfg.HealthInterval.D()
	client := &http.Client{
		Timeout:   min(interval, 5*time.Second),
		Transport: &http.Transport{MaxConnsPerHost: 1, DisableCompression: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	defer client.CloseIdleConnections()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-g.stop:
			return
		case <-t.C:
		}
		ok := false
		resp, err := client.Get(u.url + u.cfg.HealthPath)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			resp.Body.Close()
			ok = resp.StatusCode >= 200 && resp.StatusCode < 300
		}
		u.breaker.Health(ok)
	}
}

// Listeners returns every address the gateway serves routes on, sorted.
func (g *Gateway) Listeners() []string {
	var ls []string
	for l := range g.listeners {
		ls = append(ls, l)
	}
	slices.Sort(ls)
	return ls
}

// Handler serves the routes of one listener. It returns nil for an address
// that is not one of Listeners.
func (g *Gateway) Handler(listen string) http.Handler {
	lr := g.listeners[listen]
	if lr == nil {
		return nil
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-ID")
		if !validRequestID(id) {
			id = newRequestID()
		}
		w.Header().Set("X-Request-ID", id)
		r = r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id))

		rw := &responseWriter{ResponseWriter: w}
		defer g.recover(rw, r)
		rt := lr.lookup(r.Host)
		if rt == nil {
			g.fail(rw, r, http.StatusNotFound, "Nothing is served under this address.")
			return
		}
		rt.ServeHTTP(rw, r)
	})
}

func (lr *router) lookup(host string) *route {
	if rt, ok := lr.hosts[normalizeHost(host)]; ok {
		return rt
	}
	return lr.any
}

// recover turns a panic into a 500, or drops the connection when the
// response has already started. http.ErrAbortHandler is how the reverse
// proxy aborts a broken stream; it is passed on untouched.
func (g *Gateway) recover(w *responseWriter, r *http.Request) {
	v := recover()
	if v == nil {
		return
	}
	if v == http.ErrAbortHandler {
		panic(v)
	}
	g.log.Error("panic", "panic", v, "request_id", RequestID(r.Context()), "stack", string(debug.Stack()))
	if w.status != 0 {
		panic(http.ErrAbortHandler)
	}
	g.fail(w, r, http.StatusInternalServerError, "Something went wrong in the gateway.")
}

// Drain ends every streaming response (SSE) and every stream that starts
// from now on, so a graceful shutdown does not wait for them; clients
// reconnect to the next instance. It returns how many streams it ended.
func (g *Gateway) Drain() int { return g.drain.drain() }

// Close stops the health checks and closes idle upstream connections.
func (g *Gateway) Close() {
	g.stopOnce.Do(func() { close(g.stop) })
	g.health.Wait()
	for _, rt := range g.routes {
		rt.transport.CloseIdleConnections()
	}
}

// fromTrusted reports whether the peer is one of the trusted proxies.
func (g *Gateway) fromTrusted(r *http.Request) bool {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := ap.Addr().Unmap()
	for _, p := range g.trusted {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}
