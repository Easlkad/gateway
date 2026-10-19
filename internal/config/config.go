// Package config loads and validates the gateway's JSON config. A config
// with a single mistake is refused as a whole: the gateway never starts with
// half its routes.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Config is the whole gateway config.
type Config struct {
	// Listen is where routes without their own Listen are served.
	Listen []string `json:"listen"`
	// Admin serves /healthz and /metrics. It is never a route listener.
	Admin string `json:"admin"`
	// TrustedProxies are the networks whose ClientIPHeader and X-Forwarded-*
	// headers are believed. Without them every peer is the client.
	TrustedProxies []string `json:"trusted_proxies"`
	// ClientIPHeader is the header a trusted proxy puts the client address
	// in, such as X-Real-IP or CF-Connecting-IP.
	ClientIPHeader string `json:"client_ip_header"`
	// UpstreamIPHeader is the header the gateway puts the client address in
	// for upstreams. Default X-Real-IP.
	UpstreamIPHeader string `json:"upstream_ip_header"`
	// Home is the site the error pages link back to, e.g.
	// https://lab.easlkad.live/. Empty for no link.
	Home string `json:"home"`
	// IPLimit is a limit per client address over all routes together.
	IPLimit *Limit  `json:"ip_limit"`
	Server  Server  `json:"server"`
	Routes  []Route `json:"routes"`
	// Panel is the gateway's own live traffic page; nil for none.
	Panel *Panel `json:"panel"`

	// Trusted is TrustedProxies parsed.
	Trusted []netip.Prefix `json:"-"`
}

// Server holds the limits of the listening side.
type Server struct {
	ReadHeaderTimeout Duration `json:"read_header_timeout"` // default 5s
	// BodyReadTimeout bounds reading a request body, so a client cannot
	// hold a connection by trickling one byte at a time. Default 15s.
	BodyReadTimeout Duration `json:"body_read_timeout"`
	IdleTimeout     Duration `json:"idle_timeout"`     // default 60s
	ShutdownTimeout Duration `json:"shutdown_timeout"` // default 20s
	MaxHeaderBytes  int      `json:"max_header_bytes"` // default 16 KiB
}

// Route maps requests to one upstream.
type Route struct {
	Name string `json:"name"`
	// Listen overrides Config.Listen for this route.
	Listen []string `json:"listen"`
	// Hosts the route answers for. Empty means every host on its listeners.
	Hosts    []string `json:"hosts"`
	Upstream string   `json:"upstream"`
	// Timeout is how long the upstream may take to send response headers.
	// Streams (SSE) are not cut by it once they have started. Default 30s.
	Timeout      Duration `json:"timeout"`
	MaxBodyBytes int64    `json:"max_body_bytes"` // default 1 MiB
	Methods      []string `json:"methods"`        // default GET, HEAD
	// MaxConns caps the connections to the upstream. Default 64.
	MaxConns int `json:"max_conns"`
	// RateLimit is a limit per client address on this route.
	RateLimit *Limit `json:"rate_limit"`
	// KeyLimit is a limit per API key on this route; nil for none.
	KeyLimit *KeyLimit `json:"key_limit"`
	Breaker  Breaker   `json:"breaker"`

	// UpstreamURL is Upstream parsed.
	UpstreamURL *url.URL `json:"-"`
}

// Panel is the live traffic page, served by the gateway itself on its own
// host. Two built-in routes sit under it: /demo/echo, limited tightly so a
// visitor can run into a 429 of their own, and /demo/canary, an upstream
// inside the gateway that visitors can break to watch its breaker open and
// close again. None of them reach a real demo.
type Panel struct {
	Listen []string `json:"listen"` // default Config.Listen
	Hosts  []string `json:"hosts"`  // empty for every host on Listen
	// RateLimit covers the page and its polling. Default 5/s, burst 30.
	RateLimit *Limit `json:"rate_limit"`
	// EchoLimit is the limit visitors try out. Default 1/s, burst 5.
	EchoLimit *Limit `json:"echo_limit"`
	Canary    Canary `json:"canary"`

	routes [3]Route // page, echo, canary; built by defaults
}

// Canary is the upstream visitors may break.
type Canary struct {
	// BreakFor is how long a break lasts. Default 20s.
	BreakFor Duration `json:"break_for"`
	// Cooldown is the least time between two breaks, over all visitors
	// together. Default 60s.
	Cooldown Duration `json:"cooldown"`
	// RateLimit is per visitor. Default 2/s, burst 10.
	RateLimit *Limit `json:"rate_limit"`
	// Breaker defaults to a fast one, so a visit shows a whole cycle:
	// window 10s, min_requests 4, open_for 5s, max_open_for 10s, health
	// checks every 2s, 2 failed in a row trip it.
	Breaker Breaker `json:"breaker"`
}

// Built-in route names, reserved when there is a panel.
const (
	PanelRoute  = "panel"
	EchoRoute   = "echo"
	CanaryRoute = "canary"
)

// Routes returns the panel's built-in routes with every default filled in.
// The canary's upstream is a placeholder: the gateway serves it in-process.
func (p *Panel) Routes() (page, echo, canary Route) { return p.routes[0], p.routes[1], p.routes[2] }

// Algorithms are the rate limiting algorithms of the throttle library.
var Algorithms = []string{"token_bucket", "leaky_bucket", "fixed_window", "sliding_window", "sliding_log"}

// Limit is a rate limit policy: Rate requests per Per. For the buckets,
// Burst is their capacity; the window algorithms allow Rate per window.
type Limit struct {
	Algorithm string   `json:"algorithm"` // default token_bucket
	Rate      int      `json:"rate"`
	Per       Duration `json:"per"`   // default 1s
	Burst     int      `json:"burst"` // default Rate; buckets only
}

// KeyLimit counts the requests that carry Header by its value, so one API
// key gets the same allowance from any number of addresses and two keys
// behind one address get one each. Values are kept as SHA-256 digests only.
// Requests without the header are left to the address limits, which still
// apply to every request.
type KeyLimit struct {
	Header string `json:"header"`
	Limit
}

// Bucket reports whether the algorithm has a Burst.
func (l *Limit) Bucket() bool { return strings.HasSuffix(l.Algorithm, "_bucket") }

// Breaker is the circuit breaker of a route's upstream. Routes that share an
// upstream share its breaker, so they must configure it the same way.
//
// It opens when at least MinRequests requests in Window got an outcome and
// FailureRatio of them failed, or when HealthFailures health checks in a
// row failed. It stays open for OpenFor, doubled after every failed retry up
// to MaxOpenFor, then lets one request through (half-open) to decide.
type Breaker struct {
	Disabled     bool     `json:"disabled"`
	Window       Duration `json:"window"`        // default 10s
	MinRequests  int      `json:"min_requests"`  // default 10
	FailureRatio float64  `json:"failure_ratio"` // default 0.5
	OpenFor      Duration `json:"open_for"`      // default 15s
	MaxOpenFor   Duration `json:"max_open_for"`  // default 2m
	// Count5xx counts 5xx answers of the upstream as failures. By default
	// only failures to get an answer (connection errors, timeouts) count:
	// the demos answer 503 on purpose, which says nothing about their health.
	Count5xx bool `json:"count_5xx"`
	// NoHealthCheck turns off the periodic GET of HealthPath.
	NoHealthCheck  bool     `json:"no_health_check"`
	HealthPath     string   `json:"health_path"`     // default /healthz
	HealthInterval Duration `json:"health_interval"` // default 5s
	HealthFailures int      `json:"health_failures"` // default 3
}

// Duration is a time.Duration written as a string such as "30s".
type Duration time.Duration

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return errors.New(`duration must be a string such as "30s"`)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

// D returns the time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// Load reads, parses and validates the config at path.
func Load(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	c, err := Parse(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// Parse decodes a config, fills in defaults and validates it. Unknown fields
// are errors, so a typo is not silently ignored.
func Parse(r io.Reader) (*Config, error) {
	b, err := io.ReadAll(io.LimitReader(r, 1<<20))
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, errors.New("trailing data after the config object")
	}
	c.defaults()
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func def(d *Duration, v time.Duration) {
	if *d == 0 {
		*d = Duration(v)
	}
}

func (c *Config) defaults() {
	def(&c.Server.ReadHeaderTimeout, 5*time.Second)
	def(&c.Server.BodyReadTimeout, 15*time.Second)
	def(&c.Server.IdleTimeout, 60*time.Second)
	def(&c.Server.ShutdownTimeout, 20*time.Second)
	if c.Server.MaxHeaderBytes == 0 {
		c.Server.MaxHeaderBytes = 16 << 10
	}
	if c.UpstreamIPHeader == "" {
		c.UpstreamIPHeader = "X-Real-IP"
	}
	c.IPLimit.defaults()
	for i := range c.Routes {
		c.Routes[i].defaults(c.Listen)
	}
	if c.Panel != nil {
		c.Panel.defaults(c.Listen)
	}
}

func (r *Route) defaults(listen []string) {
	if len(r.Listen) == 0 {
		r.Listen = listen
	}
	def(&r.Timeout, 30*time.Second)
	if r.MaxBodyBytes == 0 {
		r.MaxBodyBytes = 1 << 20
	}
	if len(r.Methods) == 0 {
		r.Methods = []string{"GET", "HEAD"}
	}
	if r.MaxConns == 0 {
		r.MaxConns = 64
	}
	for j, h := range r.Hosts {
		r.Hosts[j] = strings.ToLower(h)
	}
	r.RateLimit.defaults()
	if r.KeyLimit != nil {
		r.KeyLimit.Limit.defaults()
	}
	b := &r.Breaker
	def(&b.Window, 10*time.Second)
	def(&b.OpenFor, 15*time.Second)
	def(&b.MaxOpenFor, 2*time.Minute)
	def(&b.HealthInterval, 5*time.Second)
	if b.MinRequests == 0 {
		b.MinRequests = 10
	}
	if b.FailureRatio == 0 {
		b.FailureRatio = 0.5
	}
	if b.HealthPath == "" {
		b.HealthPath = "/healthz"
	}
	if b.HealthFailures == 0 {
		b.HealthFailures = 3
	}
}

func (p *Panel) defaults(listen []string) {
	if len(p.Listen) == 0 {
		p.Listen = listen
	}
	for j, h := range p.Hosts {
		p.Hosts[j] = strings.ToLower(h)
	}
	limit := func(l **Limit, rate, burst int) {
		if *l == nil {
			*l = &Limit{Rate: rate, Burst: burst}
		}
		(*l).defaults()
	}
	limit(&p.RateLimit, 5, 30)
	limit(&p.EchoLimit, 1, 5)
	cn := &p.Canary
	limit(&cn.RateLimit, 2, 10)
	def(&cn.BreakFor, 20*time.Second)
	def(&cn.Cooldown, time.Minute)
	b := &cn.Breaker
	def(&b.OpenFor, 5*time.Second)
	def(&b.MaxOpenFor, 10*time.Second)
	def(&b.HealthInterval, 2*time.Second)
	if b.MinRequests == 0 {
		b.MinRequests = 4
	}
	if b.HealthFailures == 0 {
		b.HealthFailures = 2
	}

	off := Breaker{Disabled: true}
	p.routes = [3]Route{
		{Name: PanelRoute, Hosts: p.Hosts, Methods: []string{"GET", "HEAD", "POST"}, MaxBodyBytes: 4 << 10,
			RateLimit: p.RateLimit, Breaker: off},
		{Name: EchoRoute, Hosts: p.Hosts, MaxBodyBytes: 1 << 10, RateLimit: p.EchoLimit, Breaker: off},
		{Name: CanaryRoute, Hosts: p.Hosts, Upstream: "http://canary.internal", Timeout: Duration(5 * time.Second),
			MaxBodyBytes: 1 << 10, MaxConns: 16, RateLimit: cn.RateLimit, Breaker: cn.Breaker},
	}
	for i := range p.routes {
		p.routes[i].defaults(p.Listen)
	}
	p.routes[2].UpstreamURL, _ = parseUpstream(p.routes[2].Upstream)
	cn.Breaker = p.routes[2].Breaker
}

func (l *Limit) defaults() {
	if l == nil {
		return
	}
	if l.Algorithm == "" {
		l.Algorithm = "token_bucket"
	}
	if l.Per == 0 {
		l.Per = Duration(time.Second)
	}
	if l.Burst == 0 && l.Bucket() {
		l.Burst = l.Rate
	}
}

func (l *Limit) validate(at string, bad func(string, ...any)) {
	if l == nil {
		return
	}
	if !slices.Contains(Algorithms, l.Algorithm) {
		bad("%s: algorithm %q is not one of %s", at, l.Algorithm, strings.Join(Algorithms, ", "))
		return
	}
	if l.Rate <= 0 {
		bad("%s: rate must be positive", at)
	}
	if l.Per <= 0 {
		bad("%s: per must be positive", at)
	} else if l.Rate > 0 && l.Bucket() && l.Per.D()/time.Duration(l.Rate) == 0 {
		bad("%s: rate is more than one per nanosecond", at)
	}
	switch {
	case !l.Bucket() && l.Burst != 0:
		bad("%s: burst is only for token_bucket and leaky_bucket", at)
	case l.Burst < 0:
		bad("%s: burst must be positive", at)
	}
}

func (b *Breaker) validate(at string, bad func(string, ...any)) {
	for _, d := range []struct {
		name string
		d    Duration
	}{{"window", b.Window}, {"open_for", b.OpenFor}, {"max_open_for", b.MaxOpenFor}, {"health_interval", b.HealthInterval}} {
		if d.d <= 0 {
			bad("%s: breaker.%s must be positive", at, d.name)
		}
	}
	if b.MaxOpenFor < b.OpenFor {
		bad("%s: breaker.max_open_for is shorter than open_for", at)
	}
	if b.MinRequests < 1 {
		bad("%s: breaker.min_requests must be positive", at)
	}
	if !(b.FailureRatio > 0 && b.FailureRatio <= 1) {
		bad("%s: breaker.failure_ratio must be above 0 and at most 1", at)
	}
	if b.HealthFailures < 1 {
		bad("%s: breaker.health_failures must be positive", at)
	}
	if !strings.HasPrefix(b.HealthPath, "/") || strings.ContainsAny(b.HealthPath, "?# ") {
		bad("%s: breaker.health_path %q is not a path", at, b.HealthPath)
	}
}

var (
	nameRE    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	headerRE  = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
	methodSet = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"}
)

// validate collects every problem rather than stopping at the first one.
func (c *Config) validate() error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	for _, p := range c.TrustedProxies {
		pfx, err := netip.ParsePrefix(p)
		if err != nil {
			bad("trusted_proxies: %q is not a CIDR such as 172.16.0.0/12", p)
			continue
		}
		c.Trusted = append(c.Trusted, pfx.Masked())
	}
	if c.ClientIPHeader != "" {
		if !headerRE.MatchString(c.ClientIPHeader) {
			bad("client_ip_header: %q is not a header name", c.ClientIPHeader)
		}
		if len(c.TrustedProxies) == 0 {
			bad("client_ip_header: has no effect without trusted_proxies")
		}
	}
	if !headerRE.MatchString(c.UpstreamIPHeader) {
		bad("upstream_ip_header: %q is not a header name", c.UpstreamIPHeader)
	}

	c.IPLimit.validate("ip_limit", bad)
	if c.Home != "" {
		if u, err := url.Parse(c.Home); err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
			bad("home: %q is not an http(s) URL", c.Home)
		}
	}

	s := c.Server
	for _, d := range []struct {
		name string
		d    Duration
	}{
		{"read_header_timeout", s.ReadHeaderTimeout}, {"body_read_timeout", s.BodyReadTimeout},
		{"idle_timeout", s.IdleTimeout}, {"shutdown_timeout", s.ShutdownTimeout},
	} {
		if d.d < 0 {
			bad("server.%s: must be positive", d.name)
		}
	}
	if s.MaxHeaderBytes < 1024 || s.MaxHeaderBytes > 1<<20 {
		bad("server.max_header_bytes: %d is outside 1 KiB..1 MiB", s.MaxHeaderBytes)
	}

	if c.Admin != "" && !validAddr(c.Admin) {
		bad("admin: %q is not host:port", c.Admin)
	}
	for _, l := range c.Listen {
		if !validAddr(l) {
			bad("listen: %q is not host:port", l)
		}
	}

	if len(c.Routes) == 0 {
		bad("routes: at least one route is needed")
	}
	names := map[string]bool{}
	// Per listener: which route owns each host, and the catch-all route.
	owner := map[string]map[string]string{}
	catchAll := map[string]string{}
	claim := func(at string, listen, hosts []string) {
		if len(listen) == 0 {
			bad("%s: no listener: set listen on the route or at the top level", at)
		}
		for _, h := range hosts {
			if !ValidHost(h) {
				bad("%s: host %q is not a hostname or IP without a port", at, h)
			}
		}
		for _, l := range listen {
			if !validAddr(l) {
				bad("%s: listen %q is not host:port", at, l)
				continue
			}
			if l == c.Admin {
				bad("%s: listen %q is the admin address", at, l)
			}
			if len(hosts) == 0 {
				if other, ok := catchAll[l]; ok {
					bad("%s: %s already takes every host on %s", at, other, l)
				}
				catchAll[l] = at
				continue
			}
			if owner[l] == nil {
				owner[l] = map[string]string{}
			}
			for _, h := range hosts {
				if other, ok := owner[l][h]; ok && other != at {
					bad("%s: host %s on %s already belongs to %s", at, h, l, other)
				}
				owner[l][h] = at
			}
		}
	}
	// The breaker config of each upstream, from the first route using it.
	breakers := map[string]Breaker{}
	for i := range c.Routes {
		r := &c.Routes[i]
		at := fmt.Sprintf("routes[%d]", i)
		if r.Name != "" {
			at = fmt.Sprintf("route %q", r.Name)
		}
		switch {
		case !nameRE.MatchString(r.Name):
			bad("%s: name must be lowercase letters, digits and dashes", at)
		case names[r.Name]:
			bad("%s: duplicate name", at)
		}
		names[r.Name] = true

		u, err := parseUpstream(r.Upstream)
		if err != nil {
			bad("%s: upstream: %v", at, err)
		}
		r.UpstreamURL = u
		r.RateLimit.validate(at+": rate_limit", bad)
		if k := r.KeyLimit; k != nil {
			if !headerRE.MatchString(k.Header) {
				bad("%s: key_limit: header %q is not a header name", at, k.Header)
			}
			k.Limit.validate(at+": key_limit", bad)
		}
		r.Breaker.validate(at, bad)
		if u != nil {
			if b, ok := breakers[u.String()]; !ok {
				breakers[u.String()] = r.Breaker
			} else if b != r.Breaker {
				bad("%s: breaker differs from that of another route to %s", at, u)
			}
		}

		if r.Timeout < 0 {
			bad("%s: timeout must be positive", at)
		}
		if r.MaxBodyBytes < 0 {
			bad("%s: max_body_bytes must be positive", at)
		}
		if r.MaxConns < 0 {
			bad("%s: max_conns must be positive", at)
		}
		for _, m := range r.Methods {
			if !slices.Contains(methodSet, m) {
				bad("%s: method %q is not one of %s", at, m, strings.Join(methodSet, ", "))
			}
		}

		claim(at, r.Listen, r.Hosts)
	}

	if p := c.Panel; p != nil {
		for _, n := range []string{PanelRoute, EchoRoute, CanaryRoute} {
			if names[n] {
				bad("route %q: the name is taken by the panel", n)
			}
		}
		claim("panel", p.Listen, p.Hosts)
		p.RateLimit.validate("panel.rate_limit", bad)
		p.EchoLimit.validate("panel.echo_limit", bad)
		cn := p.Canary
		cn.RateLimit.validate("panel.canary.rate_limit", bad)
		if cn.Breaker.Disabled {
			bad("panel.canary.breaker: the canary is there to show its breaker; it cannot be disabled")
		}
		cn.Breaker.validate("panel.canary", bad)
		switch {
		case cn.BreakFor <= 0:
			bad("panel.canary.break_for: must be positive")
		case cn.Cooldown < cn.BreakFor:
			bad("panel.canary.cooldown: is shorter than break_for")
		}
	}
	return errors.Join(errs...)
}

func parseUpstream(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, err
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return nil, fmt.Errorf("%q must start with http:// or https://", s)
	case u.Host == "":
		return nil, fmt.Errorf("%q has no host", s)
	case u.User != nil || u.RawQuery != "" || u.Fragment != "":
		return nil, fmt.Errorf("%q may only have a scheme, host and port", s)
	case u.Path != "" && u.Path != "/":
		return nil, fmt.Errorf("%q: path prefixes are not supported", s)
	}
	u.Path = ""
	return u, nil
}

func validAddr(s string) bool {
	_, port, err := net.SplitHostPort(s)
	if err != nil {
		return false
	}
	n, err := strconv.Atoi(port)
	return err == nil && n > 0 && n < 65536
}

// ValidHost reports whether h is a lowercase DNS name or an IP address,
// without a port or a trailing dot: the form hosts are matched in.
func ValidHost(h string) bool {
	if a, err := netip.ParseAddr(h); err == nil {
		return a.Zone() == ""
	}
	if h == "" || len(h) > 253 {
		return false
	}
	for label := range strings.SplitSeq(h, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}
