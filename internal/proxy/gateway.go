// Package proxy is the gateway's reverse proxy. It picks a route by the
// listener a request came in on and its Host, cleans up headers in both
// directions, passes the client address on and streams responses through.
package proxy

import (
	"context"
	"log/slog"
	"net/http"
	"net/netip"
	"runtime/debug"
	"slices"
	"time"

	"github.com/Easlkad/gateway/internal/config"
	"github.com/Easlkad/throttle/throttlehttp"
)

// Gateway serves every route of a config.
type Gateway struct {
	log         *slog.Logger
	routes      []*route
	listeners   map[string]*router
	drain       drainer
	clientAddr  func(*http.Request) netip.Addr
	trusted     []netip.Prefix
	upstreamIP  string   // header the client address goes upstream in
	ipHeaders   []string // client address headers removed before that
	bodyTimeout time.Duration
}

// router holds the routes of one listener.
type router struct {
	hosts map[string]*route
	any   *route // takes every host not in hosts
}

// New builds the gateway for a validated config.
func New(c *config.Config, log *slog.Logger) *Gateway {
	g := &Gateway{
		log:         log,
		listeners:   map[string]*router{},
		clientAddr:  throttlehttp.ClientAddr(c.ClientIPHeader, c.Trusted...),
		trusted:     c.Trusted,
		upstreamIP:  c.UpstreamIPHeader,
		bodyTimeout: c.Server.BodyReadTimeout.D(),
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
	return g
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
			fail(rw, r, http.StatusNotFound, "Nothing is served under this address.")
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
	fail(w, r, http.StatusInternalServerError, "Something went wrong in the gateway.")
}

// Drain ends every streaming response (SSE) and every stream that starts
// from now on, so a graceful shutdown does not wait for them; clients
// reconnect to the next instance. It returns how many streams it ended.
func (g *Gateway) Drain() int { return g.drain.drain() }

// Close closes idle upstream connections.
func (g *Gateway) Close() {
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
