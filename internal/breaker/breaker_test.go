package breaker_test

import (
	"sync"
	"testing"
	"time"

	"github.com/Easlkad/gateway/internal/breaker"
	"github.com/Easlkad/throttle/throttletest"
)

var cfg = breaker.Config{
	Window:         10 * time.Second,
	MinRequests:    4,
	FailureRatio:   0.5,
	OpenFor:        15 * time.Second,
	MaxOpenFor:     time.Minute,
	HealthFailures: 3,
}

func newBreaker(t *testing.T) (*breaker.Breaker, *throttletest.Clock, *[]string) {
	t.Helper()
	clock := throttletest.NewClock(time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC))
	var changes []string
	b := breaker.New(cfg, clock, func(from, to breaker.State) {
		changes = append(changes, from.String()+">"+to.String())
	})
	return b, clock, &changes
}

// send lets one request through and records o, failing if it is refused.
func send(t *testing.T, b *breaker.Breaker, o breaker.Outcome) {
	t.Helper()
	done, _, ok := b.Allow()
	if !ok {
		t.Fatalf("refused in %v", b.State())
	}
	done(o)
}

func want(t *testing.T, b *breaker.Breaker, s breaker.State) {
	t.Helper()
	if got := b.State(); got != s {
		t.Fatalf("state %v, want %v", got, s)
	}
}

func TestTripsOnFailureRatio(t *testing.T) {
	b, clock, changes := newBreaker(t)
	// Three failures are below MinRequests, however bad they look.
	for range 3 {
		send(t, b, breaker.Failure)
	}
	want(t, b, breaker.Closed)
	send(t, b, breaker.Success)
	// 3 of 4 failed already, but only a failure trips it.
	want(t, b, breaker.Closed)
	send(t, b, breaker.Failure)
	want(t, b, breaker.Open)

	clock.Advance(5 * time.Second)
	if _, retry, ok := b.Allow(); ok || retry != 10*time.Second {
		t.Fatalf("open: ok %v retry %v", ok, retry)
	}
	if (*changes)[0] != "closed>open" {
		t.Errorf("changes %v", *changes)
	}
}

func TestWindowSlides(t *testing.T) {
	b, clock, _ := newBreaker(t)
	for range 3 {
		send(t, b, breaker.Failure)
	}
	// Those failures have left the window by the time more arrive.
	clock.Advance(11 * time.Second)
	for range 3 {
		send(t, b, breaker.Success)
	}
	send(t, b, breaker.Failure)
	want(t, b, breaker.Closed)
}

func TestIgnoredOutcomesDoNotCount(t *testing.T) {
	b, _, _ := newBreaker(t)
	for range 10 {
		send(t, b, breaker.Ignore)
	}
	for range 2 {
		send(t, b, breaker.Failure)
	}
	want(t, b, breaker.Closed)
}

func trip(t *testing.T, b *breaker.Breaker) {
	t.Helper()
	for range cfg.MinRequests {
		send(t, b, breaker.Failure)
	}
	want(t, b, breaker.Open)
}

func TestHalfOpenProbe(t *testing.T) {
	b, clock, changes := newBreaker(t)
	trip(t, b)
	clock.Advance(cfg.OpenFor)
	want(t, b, breaker.HalfOpen)

	done, _, ok := b.Allow()
	if !ok {
		t.Fatal("probe refused")
	}
	// Only one probe at a time.
	if _, retry, ok := b.Allow(); ok || retry != time.Second {
		t.Fatalf("second probe: ok %v retry %v", ok, retry)
	}
	done(breaker.Success)
	done(breaker.Failure) // a second call is ignored
	want(t, b, breaker.Closed)
	if got := *changes; len(got) != 3 || got[1] != "open>half-open" || got[2] != "half-open>closed" {
		t.Errorf("changes %v", got)
	}
}

func TestBackoffDoublesAndResets(t *testing.T) {
	b, clock, _ := newBreaker(t)
	trip(t, b)
	for _, d := range []time.Duration{15 * time.Second, 30 * time.Second, time.Minute, time.Minute} {
		clock.Advance(d)
		send(t, b, breaker.Failure) // the probe fails
		_, retry, ok := b.Allow()
		if next := min(2*d, cfg.MaxOpenFor); ok || retry != next {
			t.Fatalf("after %v open: ok %v retry %v, want %v", d, ok, retry, next)
		}
	}
	clock.Advance(time.Minute)
	send(t, b, breaker.Success)
	want(t, b, breaker.Closed)
	// Closing starts the next trip from the shortest open time again.
	trip(t, b)
	if _, retry, _ := b.Allow(); retry != cfg.OpenFor {
		t.Errorf("retry %v after reset", retry)
	}
}

func TestIgnoredProbeFreesTheSlot(t *testing.T) {
	b, clock, _ := newBreaker(t)
	trip(t, b)
	clock.Advance(cfg.OpenFor)
	send(t, b, breaker.Ignore)
	want(t, b, breaker.HalfOpen)
	send(t, b, breaker.Success)
	want(t, b, breaker.Closed)
}

func TestStaleOutcomesAreDropped(t *testing.T) {
	b, clock, _ := newBreaker(t)
	// A request goes out while the breaker is closed...
	slow, _, _ := b.Allow()
	trip(t, b)
	clock.Advance(cfg.OpenFor)
	probe, _, _ := b.Allow()
	// ...and its failure arrives during the probe: it must not decide.
	slow(breaker.Failure)
	want(t, b, breaker.HalfOpen)
	probe(breaker.Success)
	want(t, b, breaker.Closed)
}

func TestHealthChecks(t *testing.T) {
	b, clock, _ := newBreaker(t)
	b.Health(false)
	b.Health(false)
	b.Health(true) // a success in between resets the run
	b.Health(false)
	b.Health(false)
	want(t, b, breaker.Closed)
	b.Health(false)
	want(t, b, breaker.Open)

	// While open, a healthy check does not cut the open time short.
	b.Health(true)
	want(t, b, breaker.Open)
	clock.Advance(cfg.OpenFor)
	// Once half-open, a health check is the probe.
	b.Health(false)
	want(t, b, breaker.Open)
	clock.Advance(2 * cfg.OpenFor)
	b.Health(true)
	want(t, b, breaker.Closed)
}

func TestConcurrent(t *testing.T) {
	b := breaker.New(cfg, nil, nil)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for j := range 500 {
				if done, _, ok := b.Allow(); ok {
					done(breaker.Outcome((i + j) % 3))
				}
				if j%50 == 0 {
					b.Health(j%100 == 0)
				}
				_ = b.State()
			}
		})
	}
	wg.Wait()
}
