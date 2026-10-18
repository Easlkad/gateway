package proxy

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Easlkad/gateway/internal/config"
)

func TestNormalizeHost(t *testing.T) {
	for in, want := range map[string]string{
		"A.Example":       "a.example",
		"a.example.:8080": "a.example",
		"[::1]:8080":      "::1",
		"[::1]":           "::1",
		"127.0.0.1:80":    "127.0.0.1",
		"":                "",
		"a..b":            "",
		"a b":             "",
		"x:y:z":           "",
		"[fe80::1%eth0]":  "",
		"bücher.example":  "",
	} {
		if got := normalizeHost(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func FuzzNormalizeHost(f *testing.F) {
	for _, s := range []string{"a.example", "A.EXAMPLE.:80", "[::1]:8080", "[::1]", "::1", "", "a..b", "x:y:z", "[[a]]", "a.:80.", "\x00"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, h string) {
		n := normalizeHost(h)
		if n != "" && !config.ValidHost(n) {
			t.Fatalf("%q → invalid %q", h, n)
		}
		if again := normalizeHost(n); again != n {
			t.Fatalf("%q → %q → %q: not idempotent", h, n, again)
		}
	})
}

func TestRecover(t *testing.T) {
	g := &Gateway{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	run := func(h func(w http.ResponseWriter)) (rec *httptest.ResponseRecorder, panicked any) {
		rec = httptest.NewRecorder()
		defer func() { panicked = recover() }()
		rw := &responseWriter{ResponseWriter: rec}
		r := httptest.NewRequest("GET", "/", nil)
		func() {
			defer g.recover(rw, r)
			h(rw)
		}()
		return rec, nil
	}

	rec, p := run(func(http.ResponseWriter) { panic("boom") })
	if p != nil || rec.Code != 500 || !strings.Contains(rec.Body.String(), "went wrong") {
		t.Errorf("before the response: %v %d %q", p, rec.Code, rec.Body)
	}
	_, p = run(func(w http.ResponseWriter) { w.Write([]byte("half")); panic("boom") })
	if p != http.ErrAbortHandler {
		t.Errorf("after the response started: %v", p)
	}
	_, p = run(func(http.ResponseWriter) { panic(http.ErrAbortHandler) })
	if p != http.ErrAbortHandler {
		t.Errorf("ErrAbortHandler: %v", p)
	}
}
