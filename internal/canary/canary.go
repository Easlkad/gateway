// Package canary is an upstream that lives inside the gateway and that
// visitors may break on purpose, so the panel can show a circuit breaker at
// work without touching a real demo. It is an http.RoundTripper: requests to
// it go through the same reverse proxy, breaker and health checks as any
// other upstream; only the network is left out.
package canary

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Easlkad/throttle"
)

// ErrBroken is what a request to a broken canary fails with, as a dial to a
// dead backend would.
var ErrBroken = errors.New("canary: connection refused (broken on purpose)")

// Canary is safe for concurrent use.
type Canary struct {
	clock    throttle.Clock
	breakFor time.Duration
	cooldown time.Duration
	// delay is the most a healthy answer is held back, so latency figures
	// have something to show.
	delay time.Duration

	mu          sync.Mutex
	brokenUntil time.Time
	nextBreak   time.Time
}

// New returns a healthy canary. A break lasts breakFor; the next one may
// start cooldown after the last one started.
func New(clock throttle.Clock, breakFor, cooldown time.Duration) *Canary {
	if clock == nil {
		clock = throttle.SystemClock
	}
	return &Canary{clock: clock, breakFor: breakFor, cooldown: cooldown, delay: 8 * time.Millisecond}
}

// Break breaks the canary for its break time. If the cooldown has not
// passed yet, it does nothing and returns how long until it has.
func (c *Canary) Break() (retry time.Duration, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clock.Now()
	if now.Before(c.nextBreak) {
		return c.nextBreak.Sub(now), false
	}
	c.brokenUntil = now.Add(c.breakFor)
	c.nextBreak = now.Add(c.cooldown)
	return 0, true
}

// State is the canary as the panel shows it.
type State struct {
	Broken bool `json:"broken"`
	// HealsInMs is how long the break still lasts; 0 when healthy.
	HealsInMs int64 `json:"healsInMs"`
	// NextBreakInMs is how long until it may be broken again.
	NextBreakInMs int64 `json:"nextBreakInMs"`
	BreakForMs    int64 `json:"breakForMs"`
}

// State reports whether the canary is broken and for how long.
func (c *Canary) State() State {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clock.Now()
	s := State{BreakForMs: c.breakFor.Milliseconds()}
	if now.Before(c.brokenUntil) {
		s.Broken = true
		s.HealsInMs = c.brokenUntil.Sub(now).Milliseconds()
	}
	if now.Before(c.nextBreak) {
		s.NextBreakInMs = c.nextBreak.Sub(now).Milliseconds()
	}
	return s
}

func (c *Canary) broken() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.clock.Now().Before(c.brokenUntil)
}

// RoundTrip answers a request as the canary. Broken, it fails at once;
// healthy, it answers 200 after a few milliseconds.
func (c *Canary) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(req.Body, 1<<10))
		req.Body.Close()
	}
	if c.broken() {
		return nil, ErrBroken
	}
	if err := wait(req.Context(), rand.N(c.delay+1)); err != nil {
		return nil, err
	}
	body := `{"canary":"healthy"}` + "\n"
	ctype := "application/json"
	if req.URL.Path == "/healthz" {
		body, ctype = "ok\n", "text/plain; charset=utf-8"
	}
	h := http.Header{}
	h.Set("Content-Type", ctype)
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("Cache-Control", "no-store")
	resp := &http.Response{
		Status:        "200 OK",
		StatusCode:    http.StatusOK,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        h,
		ContentLength: int64(len(body)),
		Body:          io.NopCloser(strings.NewReader(body)),
		Request:       req,
	}
	if req.Method == http.MethodHead {
		resp.Body = http.NoBody
	}
	return resp, nil
}

func wait(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
