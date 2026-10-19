package config_test

import (
	"strings"
	"testing"
	"time"

	"github.com/Easlkad/gateway/internal/config"
)

func TestExample(t *testing.T) {
	c, err := config.Load("../../gateway.example.json")
	if err != nil {
		t.Fatal(err)
	}
	site, relay, quorum := c.Routes[0], c.Routes[1], c.Routes[2]
	if strings.Join(site.Listen, ",") != ":8080" || strings.Join(site.Methods, ",") != "GET,HEAD" ||
		site.Timeout.D() != 30*time.Second || site.MaxBodyBytes != 1<<20 || site.MaxConns != 64 {
		t.Errorf("site defaults: %+v", site)
	}
	if site.UpstreamURL.String() != "http://site:8080" {
		t.Errorf("site upstream %v", site.UpstreamURL)
	}
	if relay.MaxBodyBytes != 65536 || strings.Join(relay.Methods, ",") != "GET,HEAD,POST" {
		t.Errorf("relay: %+v", relay)
	}
	if strings.Join(quorum.Listen, ",") != ":8086" {
		t.Errorf("quorum listen %v", quorum.Listen)
	}
	if len(c.Trusted) != 1 || c.Trusted[0].String() != "172.16.0.0/12" || c.Server.MaxHeaderBytes != 16384 {
		t.Errorf("top level: %+v", c)
	}
}

func TestDefaults(t *testing.T) {
	c, err := config.Parse(strings.NewReader(`{"routes":[{"name":"a","listen":[":8080"],"hosts":["A.Example"],"upstream":"http://a:80/"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	s := c.Server
	if s.ReadHeaderTimeout.D() != 5*time.Second || s.BodyReadTimeout.D() != 15*time.Second ||
		s.IdleTimeout.D() != time.Minute || s.ShutdownTimeout.D() != 20*time.Second || c.UpstreamIPHeader != "X-Real-IP" {
		t.Errorf("defaults: %+v %q", s, c.UpstreamIPHeader)
	}
	if c.Routes[0].Hosts[0] != "a.example" || c.Routes[0].UpstreamURL.String() != "http://a:80" {
		t.Errorf("route: %+v", c.Routes[0])
	}
	b := c.Routes[0].Breaker
	if b.Window.D() != 10*time.Second || b.MinRequests != 10 || b.FailureRatio != 0.5 || b.OpenFor.D() != 15*time.Second ||
		b.MaxOpenFor.D() != 2*time.Minute || b.HealthPath != "/healthz" || b.HealthInterval.D() != 5*time.Second ||
		b.HealthFailures != 3 || b.Count5xx || b.Disabled || b.NoHealthCheck {
		t.Errorf("breaker defaults: %+v", b)
	}
	if c.IPLimit != nil || c.Routes[0].RateLimit != nil {
		t.Errorf("limits without config: %+v %+v", c.IPLimit, c.Routes[0].RateLimit)
	}
}

func TestLimitDefaults(t *testing.T) {
	c, err := config.Parse(strings.NewReader(`{"listen":[":1"],"ip_limit":{"rate":20},
		"routes":[{"name":"a","hosts":["a"],"upstream":"http://a","rate_limit":{"algorithm":"sliding_window","rate":5,"per":"1m"}},
			{"name":"b","hosts":["b"],"upstream":"http://b","key_limit":{"header":"Authorization","rate":3}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if l := *c.IPLimit; l.Algorithm != "token_bucket" || l.Per.D() != time.Second || l.Burst != 20 {
		t.Errorf("ip_limit: %+v", l)
	}
	if l := *c.Routes[0].RateLimit; l.Burst != 0 || l.Per.D() != time.Minute {
		t.Errorf("rate_limit: %+v", l)
	}
	if l := c.Routes[1].KeyLimit; l.Header != "Authorization" || l.Algorithm != "token_bucket" || l.Burst != 3 || l.Per.D() != time.Second {
		t.Errorf("key_limit: %+v", l)
	}
}

func TestPanelDefaults(t *testing.T) {
	c, err := config.Parse(strings.NewReader(`{"listen":[":8080"],"routes":[{"name":"a","hosts":["a"],"upstream":"http://a"}],
		"panel":{"hosts":["Gateway.Example"],"canary":{"breaker":{"open_for":"3s"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	p := c.Panel
	if strings.Join(p.Listen, ",") != ":8080" || p.Hosts[0] != "gateway.example" {
		t.Errorf("panel: %+v", p)
	}
	if l := *p.EchoLimit; l.Algorithm != "token_bucket" || l.Rate != 1 || l.Burst != 5 || l.Per.D() != time.Second {
		t.Errorf("echo_limit: %+v", l)
	}
	if l := *p.RateLimit; l.Rate != 5 || l.Burst != 30 {
		t.Errorf("rate_limit: %+v", l)
	}
	cn := p.Canary
	b := cn.Breaker
	if cn.BreakFor.D() != 20*time.Second || cn.Cooldown.D() != time.Minute || cn.RateLimit.Burst != 10 ||
		b.OpenFor.D() != 3*time.Second || b.MaxOpenFor.D() != 10*time.Second || b.MinRequests != 4 ||
		b.HealthInterval.D() != 2*time.Second || b.HealthFailures != 2 || b.Window.D() != 10*time.Second || b.HealthPath != "/healthz" {
		t.Errorf("canary: %+v", cn)
	}
	page, echo, canary := p.Routes()
	if page.Name != "panel" || strings.Join(page.Methods, ",") != "GET,HEAD,POST" || !page.Breaker.Disabled || page.RateLimit != p.RateLimit {
		t.Errorf("page route: %+v", page)
	}
	if echo.Name != "echo" || strings.Join(echo.Methods, ",") != "GET,HEAD" || echo.RateLimit != p.EchoLimit || echo.Hosts[0] != "gateway.example" {
		t.Errorf("echo route: %+v", echo)
	}
	if canary.Name != "canary" || canary.Breaker != b || canary.UpstreamURL.String() != "http://canary.internal" || canary.Timeout.D() != 5*time.Second {
		t.Errorf("canary route: %+v", canary)
	}
}

func TestInvalid(t *testing.T) {
	route := func(extra string) string {
		return `{"routes":[{"name":"a","listen":[":8080"],"upstream":"http://a:80"` + extra + `}]}`
	}
	cases := []struct {
		name, json, want string
	}{
		{"unknown field", `{"routs":[]}`, `unknown field "routs"`},
		{"trailing data", route("") + `{}`, "trailing data"},
		{"no routes", `{"routes":[]}`, "at least one route"},
		{"bad name", `{"routes":[{"name":"A b","listen":[":1"],"upstream":"http://a"}]}`, "name must be"},
		{"duplicate name", `{"listen":[":1"],"routes":[{"name":"a","upstream":"http://a"},{"name":"a","hosts":["x"],"upstream":"http://b"}]}`, "duplicate name"},
		{"scheme", route(`,"upstream":"ftp://a"`), "http:// or https://"},
		{"path", route(`,"upstream":"http://a/api"`), "path prefixes"},
		{"query", route(`,"upstream":"http://a?x=1"`), "only have a scheme"},
		{"no upstream host", route(`,"upstream":"http://"`), "has no host"},
		{"method", route(`,"methods":["GET","TRACE"]`), `method "TRACE"`},
		{"host with port", route(`,"hosts":["a.example:80"]`), `host "a.example:80"`},
		{"host underscore", route(`,"hosts":["a_b.example"]`), `host "a_b.example"`},
		{"host trailing dot", route(`,"hosts":["a.example."]`), `host "a.example."`},
		{"no listener", `{"routes":[{"name":"a","upstream":"http://a"}]}`, "no listener"},
		{"bad listen", route(`,"listen":["8080"]`), `listen "8080"`},
		{"admin clash", `{"admin":":8080",` + route("")[1:], "is the admin address"},
		{"two catch-alls", `{"listen":[":1"],"routes":[{"name":"a","upstream":"http://a"},{"name":"b","upstream":"http://b"}]}`, "already takes every host"},
		{"host twice", `{"listen":[":1"],"routes":[{"name":"a","hosts":["x"],"upstream":"http://a"},{"name":"b","hosts":["X"],"upstream":"http://b"}]}`, "host x on :1 already belongs"},
		{"cidr", `{"trusted_proxies":["10.0.0.1"],` + route("")[1:], "not a CIDR"},
		{"header without trust", `{"client_ip_header":"X-Real-IP",` + route("")[1:], "no effect without trusted_proxies"},
		{"duration string", route(`,"timeout":30`), "must be a string"},
		{"duration value", route(`,"timeout":"soon"`), "invalid duration"},
		{"negative", `{"server":{"idle_timeout":"-1s"},` + route("")[1:], "idle_timeout: must be positive"},
		{"header bytes", `{"server":{"max_header_bytes":10},` + route("")[1:], "max_header_bytes"},
		{"home", `{"home":"lab.example",` + route("")[1:], `home: "lab.example"`},
		{"algorithm", route(`,"rate_limit":{"algorithm":"gcra","rate":1}`), `algorithm "gcra"`},
		{"no rate", `{"ip_limit":{},` + route("")[1:], "ip_limit: rate must be positive"},
		{"window burst", route(`,"rate_limit":{"algorithm":"fixed_window","rate":5,"burst":10}`), "burst is only for"},
		{"too fast", route(`,"rate_limit":{"rate":10,"per":"5ns"}`), "more than one per nanosecond"},
		{"key header", route(`,"key_limit":{"header":"Auth orization","rate":1}`), `key_limit: header "Auth orization"`},
		{"key rate", route(`,"key_limit":{"header":"Authorization"}`), "key_limit: rate must be positive"},
		{"ratio", route(`,"breaker":{"failure_ratio":1.5}`), "failure_ratio"},
		{"open times", route(`,"breaker":{"open_for":"1m","max_open_for":"30s"}`), "max_open_for is shorter"},
		{"health path", route(`,"breaker":{"health_path":"healthz"}`), `health_path "healthz"`},
		{"breaker clash", `{"listen":[":1"],"routes":[{"name":"a","hosts":["a"],"upstream":"http://u"},{"name":"b","hosts":["b"],"upstream":"http://u/","breaker":{"count_5xx":true}}]}`,
			"breaker differs from that of another route to http://u"},
		{"panel name", `{"listen":[":1"],"panel":{"hosts":["g"]},"routes":[{"name":"echo","hosts":["a"],"upstream":"http://a"}]}`,
			`route "echo": the name is taken by the panel`},
		{"panel host", `{"listen":[":1"],"panel":{"hosts":["A"]},"routes":[{"name":"a","hosts":["a"],"upstream":"http://a"}]}`,
			"panel: host a on :1 already belongs to route \"a\""},
		{"panel catch-all", `{"listen":[":1"],"panel":{},"routes":[{"name":"a","upstream":"http://a"}]}`, "panel: route \"a\" already takes every host"},
		{"panel admin", `{"admin":":9","panel":{"listen":[":9"]},` + route(`,"hosts":["a"]`)[1:], `panel: listen ":9" is the admin address`},
		{"echo limit", `{"panel":{"echo_limit":{"rate":-1}},` + route(`,"hosts":["a"]`)[1:], "panel.echo_limit: rate must be positive"},
		{"canary breaker off", `{"panel":{"canary":{"breaker":{"disabled":true}}},` + route(`,"hosts":["a"]`)[1:], "cannot be disabled"},
		{"canary breaker", `{"panel":{"canary":{"breaker":{"failure_ratio":2}}},` + route(`,"hosts":["a"]`)[1:], "panel.canary: breaker.failure_ratio"},
		{"canary cooldown", `{"panel":{"canary":{"break_for":"1m","cooldown":"30s"}},` + route(`,"hosts":["a"]`)[1:], "cooldown: is shorter than break_for"},
		{"panel field", `{"panel":{"echo":{}},` + route("")[1:], `unknown field "echo"`},
	}
	for _, c := range cases {
		_, err := config.Parse(strings.NewReader(c.json))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err %v, want %q", c.name, err, c.want)
		}
	}
}

func TestAllErrorsReported(t *testing.T) {
	_, err := config.Parse(strings.NewReader(`{"trusted_proxies":["x"],"routes":[{"name":"a","listen":[":1"],"upstream":"ftp://a","methods":["TRACE"]}]}`))
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{"not a CIDR", "http:// or https://", `method "TRACE"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%v", want, err)
		}
	}
}
