// Package proxy is the gateway's reverse proxy. It picks a route by the
// listener a request came in on and its Host, cleans up headers in both
// directions, passes the client address on and streams responses through.
package proxy

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/Easlkad/gateway/internal/breaker"
	"github.com/Easlkad/gateway/internal/canary"
	"github.com/Easlkad/gateway/internal/config"
	"github.com/Easlkad/gateway/internal/limit"
	"github.com/Easlkad/gateway/internal/obs"
	"github.com/Easlkad/gateway/internal/web"
	"github.com/Easlkad/throttle"
	"github.com/Easlkad/throttle/throttlehttp"
)

// Gateway serves every route of a config.
type Gateway struct {
	log         *slog.Logger
	clock       throttle.Clock
	obs         *obs.Observer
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
// checks of its upstreams; Close stops them. Requests are logged to log.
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
	g.obs = obs.New(log, g.clock)
	if c.IPLimit != nil {
		g.ipLimit = &limit.Policy{Name: "ip", Limiter: limit.New(*c.IPLimit, throttle.WithClock(g.clock))}
	}
	for _, h := range []string{"X-Real-IP", "CF-Connecting-IP", "True-Client-IP", "X-Client-IP", c.ClientIPHeader, c.UpstreamIPHeader} {
		if h = http.CanonicalHeaderKey(h); h != "" && !slices.Contains(g.ipHeaders, h) {
			g.ipHeaders = append(g.ipHeaders, h)
		}
	}
	for _, rc := range c.Routes {
		g.addRoute(rc, g.newRoute(rc, g.upstream(rc), false))
	}
	if p := c.Panel; p != nil {
		g.addPanel(p)
	}
	for _, u := range g.upstreams {
		if u.breaker != nil && !u.cfg.NoHealthCheck {
			g.health.Go(func() { g.checkHealth(u) })
		}
	}
	return g
}

func (g *Gateway) addRoute(rc config.Route, rt *route) {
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

// addPanel adds the live traffic page and its two built-in routes, which
// it hands /demo/echo and /demo/canary to.
func (g *Gateway) addPanel(p *config.Panel) {
	pc, ec, cc := p.Routes()
	cn := canary.New(g.clock, p.Canary.BreakFor.D(), p.Canary.Cooldown.D())
	// The canary is not keyed by URL: no route can share its breaker.
	up := g.newUpstream(cc, cn)
	g.upstreams["canary"] = up
	page := g.newRoute(pc, nil, true)
	echo := g.newRoute(ec, nil, true)
	echo.local = http.HandlerFunc(serveEcho)
	canaryRt := g.newRoute(cc, up, true)
	canaryRt.proxy.Transport = cn
	canaryRt.transport = nil
	page.local = web.New(web.Options{
		Panel:    p,
		Observer: g.obs,
		Canary:   cn,
		Home:     g.home,
		NotFound: func(w http.ResponseWriter, r *http.Request) {
			g.fail(w, r, http.StatusNotFound, "Nothing is served under this address.")
		},
	})
	page.paths = map[string]*route{"/demo/echo": echo, "/demo/canary": canaryRt}
	g.addRoute(pc, page)
	g.routes = append(g.routes, echo, canaryRt)
}

// serveEcho answers the panel's "try it yourself" requests.
func serveEcho(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	fmt.Fprintf(w, "{\"ok\":true,\"request_id\":%q}\n", RequestID(r.Context()))
}

// Observer returns what the gateway records about its traffic; its
// Metrics belong on the admin listener.
func (g *Gateway) Observer() *obs.Observer { return g.obs }

// upstream is a backend and its breaker, shared by the routes to it.
type upstream struct {
	name      string // the first route to it
	url       string
	cfg       config.Breaker
	breaker   *breaker.Breaker  // nil when disabled
	transport http.RoundTripper // for health checks; nil for a fresh one
}

func (g *Gateway) upstream(c config.Route) *upstream {
	key := c.UpstreamURL.String()
	if u := g.upstreams[key]; u != nil {
		return u
	}
	u := g.newUpstream(c, nil)
	g.upstreams[key] = u
	return u
}

func (g *Gateway) newUpstream(c config.Route, transport http.RoundTripper) *upstream {
	u := &upstream{name: c.Name, url: c.UpstreamURL.String(), cfg: c.Breaker, transport: transport}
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
			g.obs.BreakerChange(u.name, from.String(), to.String())
		})
	}
	return u
}

// checkHealth asks the upstream's health path every interval until Close.
// It has a client of its own, so a busy route cannot crowd its checks out.
func (g *Gateway) checkHealth(u *upstream) {
	interval := u.cfg.HealthInterval.D()
	transport := u.transport
	if transport == nil {
		transport = &http.Transport{MaxConnsPerHost: 1, DisableCompression: true}
	}
	client := &http.Client{
		Timeout:   min(interval, 5*time.Second),
		Transport: transport,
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
		start := time.Now()
		id := r.Header.Get("X-Request-ID")
		if !validRequestID(id) {
			id = newRequestID()
		}
		w.Header().Set("X-Request-ID", id)
		r = r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id))

		rw := &responseWriter{ResponseWriter: w}
		rt := lr.lookup(r)
		if rt != nil {
			rt.stats.Begin()
		}
		defer g.observe(rw, r, rt, start)
		defer g.recover(rw, r)
		if rt == nil {
			g.fail(rw, r, http.StatusNotFound, "Nothing is served under this address.")
			return
		}
		rt.serve(rw, r)
	})
}

// lookup picks the route by host, then the built-in route the path may
// name under it.
func (lr *router) lookup(r *http.Request) *route {
	rt, ok := lr.hosts[normalizeHost(r.Host)]
	if !ok {
		rt = lr.any
	}
	if sub := rt.sub(r.URL.Path); sub != nil {
		return sub
	}
	return rt
}

// observe records a finished request; it runs after recover, so a panic's
// 500 is what gets counted.
func (g *Gateway) observe(w *responseWriter, r *http.Request, rt *route, start time.Time) {
	d := time.Since(start)
	status := w.status
	if status == 0 {
		// Nothing was written: net/http sends a 200 for that, unless the
		// client is already gone (499, as nginx calls it).
		status = http.StatusOK
		if r.Context().Err() != nil {
			status = 499
		}
	}
	ttfb := d
	if !w.wroteAt.IsZero() {
		ttfb = w.wroteAt.Sub(start)
	}
	e := obs.Entry{
		Method:    r.Method,
		Path:      r.URL.EscapedPath(),
		Status:    status,
		Duration:  d,
		TTFB:      ttfb,
		Bytes:     w.bytes,
		RequestID: RequestID(r.Context()),
		Client:    g.limitKey(r),
		Limit:     w.limit,
		Breaker:   w.breakerOpen,
	}
	if rt != nil {
		e.Route = rt.stats
	}
	g.obs.Record(e)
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
		if rt.transport != nil {
			rt.transport.CloseIdleConnections()
		}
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
