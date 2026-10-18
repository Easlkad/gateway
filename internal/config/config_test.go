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
