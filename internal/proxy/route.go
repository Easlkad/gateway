package proxy

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Easlkad/gateway/internal/breaker"
	"github.com/Easlkad/gateway/internal/config"
	"github.com/Easlkad/gateway/internal/limit"
	"github.com/Easlkad/gateway/internal/obs"
	"github.com/Easlkad/throttle"
)

type route struct {
	g         *Gateway
	name      string
	upstream  *url.URL
	methods   []string
	allow     string
	maxBody   int64
	limit     *limit.Policy    // nil for none
	keyLimit  *limit.Policy    // nil for none
	keyHeader string           // the header keyLimit counts by
	breaker   *breaker.Breaker // nil when disabled
	count5xx  bool
	transport *http.Transport // nil when the route has no network upstream
	proxy     *httputil.ReverseProxy
	stats     *obs.Route
	// local answers in place of the upstream (the panel's own routes).
	local http.Handler
	// paths are built-in routes under this one, by exact path.
	paths map[string]*route
}

// newRoute builds a route to up; with no upstream, local must be set.
func (g *Gateway) newRoute(c config.Route, up *upstream, builtin bool) *route {
	rt := &route{
		g:        g,
		name:     c.Name,
		upstream: c.UpstreamURL,
		methods:  c.Methods,
		allow:    strings.Join(c.Methods, ", "),
		maxBody:  c.MaxBodyBytes,
		count5xx: c.Breaker.Count5xx,
	}
	var state func() string
	if up != nil && up.breaker != nil {
		rt.breaker = up.breaker
		state = func() string { return up.breaker.State().String() }
	}
	rt.stats = g.obs.Route(c.Name, builtin, state)
	if c.RateLimit != nil {
		rt.limit = &limit.Policy{Name: "route", Limiter: limit.New(*c.RateLimit, throttle.WithClock(g.clock))}
	}
	if c.KeyLimit != nil {
		rt.keyLimit = &limit.Policy{Name: "key", Limiter: limit.New(c.KeyLimit.Limit, throttle.WithClock(g.clock))}
		rt.keyHeader = c.KeyLimit.Header
	}
	if up == nil {
		return rt
	}
	rt.transport = &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: c.Timeout.D(),
		ExpectContinueTimeout: time.Second,
		MaxConnsPerHost:       c.MaxConns,
		MaxIdleConns:          c.MaxConns,
		MaxIdleConnsPerHost:   c.MaxConns,
		IdleConnTimeout:       90 * time.Second,
		// Pass Accept-Encoding and compressed bodies through as they are.
		DisableCompression: true,
	}
	rt.proxy = &httputil.ReverseProxy{
		Rewrite:        rt.rewrite,
		Transport:      rt.transport,
		ModifyResponse: rt.modifyResponse,
		ErrorHandler:   rt.proxyError,
		ErrorLog:       slog.NewLogLogger(g.log.Handler(), slog.LevelWarn),
	}
	return rt
}

// exchange is what a route knows about one request while it is proxied.
type exchange struct {
	cancel context.CancelFunc // ends the upstream request, used by Drain
	body   *body
	done   func(breaker.Outcome) // tells the breaker; only the first call counts
}

type exchangeKey struct{}

// sub returns the built-in route for a path under rt, or nil.
func (rt *route) sub(path string) *route {
	if rt == nil {
		return nil
	}
	return rt.paths[path]
}

// key returns what the key limit counts r by, or "" when it does not apply:
// no key limit, or no key on the request. Only a digest of the value is
// kept, so the limiter's memory holds no API keys.
func (rt *route) key(r *http.Request) string {
	if rt.keyLimit == nil {
		return ""
	}
	v := r.Header.Get(rt.keyHeader)
	if v == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(v))
	return string(sum[:])
}

// limited answers 429 for the policy that refused r.
func (rt *route) limited(w *responseWriter, r *http.Request, d limit.Decision) {
	w.limit = d.Denied.Name
	d.SetHeaders(w.Header())
	rt.g.fail(w, r, http.StatusTooManyRequests, "You are sending requests faster than this service accepts.")
}

func (rt *route) serve(w *responseWriter, r *http.Request) {
	if !slices.Contains(rt.methods, r.Method) {
		w.Header().Set("Allow", rt.allow)
		rt.g.fail(w, r, http.StatusMethodNotAllowed, "This method is not allowed here.")
		return
	}
	if r.ContentLength > rt.maxBody {
		rt.g.tooLarge(w, r)
		return
	}
	// The narrowest limit first: a request refused by the key's limit does
	// not use up its address's, and one refused by the route's does not use
	// up the address's over all routes.
	var wait time.Duration
	if key := rt.key(r); key != "" {
		d := limit.Check(r.Context(), key, rt.keyLimit)
		if d.Denied != nil {
			rt.limited(w, r, d)
			return
		}
		wait = d.Wait
	}
	d := limit.Check(r.Context(), rt.g.limitKey(r), rt.limit, rt.g.ipLimit)
	if d.Denied != nil {
		rt.limited(w, r, d)
		return
	}
	if wait = max(wait, d.Wait); wait > 0 && !sleep(r.Context(), wait) {
		return // the client is gone
	}
	if rt.local != nil {
		// No upstream sets limit headers of its own here, so the gateway's
		// can go on every answer, and visitors can watch them count down.
		if rt.limit != nil {
			d.SetHeaders(w.Header())
		}
		rt.local.ServeHTTP(w, r)
		return
	}
	done := func(breaker.Outcome) {}
	if rt.breaker != nil {
		var retry time.Duration
		var ok bool
		if done, retry, ok = rt.breaker.Allow(); !ok {
			w.breakerOpen = true
			w.Header().Set("Retry-After", limit.Seconds(retry))
			rt.g.fail(w, r, http.StatusServiceUnavailable, "This service failed several times in a row, so the gateway is giving it a moment to recover.")
			return
		}
	}
	// Whatever is not decided by the time the request ends (a panic, say)
	// says nothing about the upstream.
	defer done(breaker.Ignore)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	ex := &exchange{cancel: cancel, done: done}
	if r.Body != nil && r.Body != http.NoBody {
		ex.body = &body{rc: http.MaxBytesReader(w, r.Body, rt.maxBody), ctl: http.NewResponseController(w)}
		if rt.g.bodyTimeout > 0 {
			_ = ex.body.ctl.SetReadDeadline(time.Now().Add(rt.g.bodyTimeout))
		}
		r.Body = ex.body
	}
	defer rt.g.drain.remove(ex)
	rt.proxy.ServeHTTP(w, r.WithContext(context.WithValue(ctx, exchangeKey{}, ex)))
}

func (rt *route) rewrite(pr *httputil.ProxyRequest) {
	in, out := pr.In, pr.Out
	g := rt.g
	pr.SetURL(rt.upstream)
	// Keep the Host the browser used: the demos compare it with Origin.
	out.Host = in.Host

	// X-Forwarded-* from the client side were removed before Rewrite; a
	// trusted proxy's are put back and extended.
	trusted := g.fromTrusted(in)
	if xff := in.Header["X-Forwarded-For"]; trusted && xff != nil {
		out.Header["X-Forwarded-For"] = xff
	}
	pr.SetXForwarded()
	if trusted {
		if v := in.Header.Get("X-Forwarded-Proto"); v == "http" || v == "https" {
			out.Header.Set("X-Forwarded-Proto", v)
		}
		if v := in.Header.Get("X-Forwarded-Host"); v != "" {
			out.Header.Set("X-Forwarded-Host", v)
		}
	}

	// Compared without regard to case: Del only removes the canonical key,
	// and a header map built by hand need not be canonical.
	for k := range out.Header {
		if slices.ContainsFunc(g.ipHeaders, func(h string) bool { return strings.EqualFold(h, k) }) {
			delete(out.Header, k)
		}
	}
	if ip := g.clientAddr(in); ip.IsValid() {
		out.Header.Set(g.upstreamIP, ip.String())
	}
	out.Header.Set("X-Request-ID", RequestID(in.Context()))

	// No demo speaks WebSocket, so upgrades are not passed on.
	out.Header.Del("Upgrade")
	out.Header.Del("Connection")
}

func (rt *route) modifyResponse(resp *http.Response) error {
	h := resp.Header
	h.Del("Server")
	h.Del("X-Powered-By")
	h.Del("X-Request-ID") // the gateway's own is already set
	ex, _ := resp.Request.Context().Value(exchangeKey{}).(*exchange)
	if ex == nil {
		return nil
	}
	if rt.count5xx && resp.StatusCode >= 500 {
		ex.done(breaker.Failure)
	} else {
		ex.done(breaker.Success)
	}
	if isStream(h) {
		rt.g.drain.add(ex)
	}
	return nil
}

// sleep waits for d or until ctx ends, and reports whether d passed.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func isStream(h http.Header) bool {
	mt, _, _ := mime.ParseMediaType(h.Get("Content-Type"))
	return mt == "text/event-stream"
}

func (rt *route) proxyError(w http.ResponseWriter, r *http.Request, err error) {
	ex, _ := r.Context().Value(exchangeKey{}).(*exchange)
	if berr := ex.bodyErr(); berr != nil {
		var mbe *http.MaxBytesError
		switch {
		case errors.As(berr, &mbe):
			rt.g.tooLarge(w, r)
		case errors.Is(berr, os.ErrDeadlineExceeded):
			w.Header().Set("Connection", "close")
			rt.g.fail(w, r, http.StatusRequestTimeout, "The request body arrived too slowly.")
		}
		// Otherwise the client went away while sending it.
		return
	}
	if r.Context().Err() != nil {
		return // the client is gone; nobody reads an answer
	}
	// Only now is it the upstream's fault: the body and the client were fine.
	ex.done(breaker.Failure)
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout() {
		rt.g.log.Warn("upstream timeout", "route", rt.name, "request_id", RequestID(r.Context()), "err", err)
		rt.g.fail(w, r, http.StatusGatewayTimeout, "The service took too long to answer.")
		return
	}
	rt.g.log.Warn("upstream error", "route", rt.name, "request_id", RequestID(r.Context()), "err", err)
	rt.g.fail(w, r, http.StatusBadGateway, "The service is not reachable right now.")
}

func (g *Gateway) tooLarge(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Connection", "close")
	g.fail(w, r, http.StatusRequestEntityTooLarge, "The request body is too large.")
}

// body is a request body with a size limit and a read deadline. The
// deadline is lifted once the body is read, so it never cuts a response.
type body struct {
	rc   io.ReadCloser
	ctl  *http.ResponseController
	mu   sync.Mutex
	done bool
	err  error // first error other than io.EOF
}

func (b *body) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if err != nil {
		b.mu.Lock()
		if !b.done {
			b.done = true
			if err == io.EOF {
				_ = b.ctl.SetReadDeadline(time.Time{})
			} else {
				// net/http tries to read what is left of a broken body
				// before it answers; make those reads fail at once.
				_ = b.ctl.SetReadDeadline(time.Now())
				b.err = err
			}
		}
		b.mu.Unlock()
	}
	return n, err
}

func (b *body) Close() error { return b.rc.Close() }

func (ex *exchange) bodyErr() error {
	if ex == nil || ex.body == nil {
		return nil
	}
	ex.body.mu.Lock()
	defer ex.body.mu.Unlock()
	return ex.body.err
}

// drainer tracks the streaming responses in flight.
type drainer struct {
	mu      sync.Mutex
	streams map[*exchange]struct{}
	closed  bool
}

func (d *drainer) add(ex *exchange) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		ex.cancel()
		return
	}
	if d.streams == nil {
		d.streams = map[*exchange]struct{}{}
	}
	d.streams[ex] = struct{}{}
}

func (d *drainer) remove(ex *exchange) {
	d.mu.Lock()
	delete(d.streams, ex)
	d.mu.Unlock()
}

func (d *drainer) drain() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	n := len(d.streams)
	for ex := range d.streams {
		ex.cancel()
	}
	clear(d.streams)
	return n
}
