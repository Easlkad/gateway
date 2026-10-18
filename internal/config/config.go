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
	// Admin serves /healthz (and later /metrics). It is never a route listener.
	Admin string `json:"admin"`
	// TrustedProxies are the networks whose ClientIPHeader and X-Forwarded-*
	// headers are believed. Without them every peer is the client.
	TrustedProxies []string `json:"trusted_proxies"`
	// ClientIPHeader is the header a trusted proxy puts the client address
	// in, such as X-Real-IP or CF-Connecting-IP.
	ClientIPHeader string `json:"client_ip_header"`
	// UpstreamIPHeader is the header the gateway puts the client address in
	// for upstreams. Default X-Real-IP.
	UpstreamIPHeader string  `json:"upstream_ip_header"`
	Server           Server  `json:"server"`
	Routes           []Route `json:"routes"`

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

	// UpstreamURL is Upstream parsed.
	UpstreamURL *url.URL `json:"-"`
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

func (c *Config) defaults() {
	def := func(d *Duration, v time.Duration) {
		if *d == 0 {
			*d = Duration(v)
		}
	}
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
	for i := range c.Routes {
		r := &c.Routes[i]
		if len(r.Listen) == 0 {
			r.Listen = c.Listen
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

		if len(r.Listen) == 0 {
			bad("%s: no listener: set listen on the route or at the top level", at)
		}
		for _, h := range r.Hosts {
			if !ValidHost(h) {
				bad("%s: host %q is not a hostname or IP without a port", at, h)
			}
		}
		for _, l := range r.Listen {
			if !validAddr(l) {
				bad("%s: listen %q is not host:port", at, l)
				continue
			}
			if l == c.Admin {
				bad("%s: listen %q is the admin address", at, l)
			}
			if len(r.Hosts) == 0 {
				if other, ok := catchAll[l]; ok {
					bad("%s: %s already takes every host on %s", at, other, l)
				}
				catchAll[l] = at
				continue
			}
			if owner[l] == nil {
				owner[l] = map[string]string{}
			}
			for _, h := range r.Hosts {
				if other, ok := owner[l][h]; ok && other != at {
					bad("%s: host %s on %s already belongs to %s", at, h, l, other)
				}
				owner[l][h] = at
			}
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
