package limit_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Easlkad/gateway/internal/config"
	"github.com/Easlkad/gateway/internal/limit"
	"github.com/Easlkad/throttle"
	"github.com/Easlkad/throttle/throttletest"
)

var start = time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

func policy(t *testing.T, name string, l config.Limit) (*limit.Policy, *throttletest.Clock) {
	t.Helper()
	clock := throttletest.NewClock(start)
	return &limit.Policy{Name: name, Limiter: limit.New(l, throttle.WithClock(clock))}, clock
}

// TestAlgorithms checks that each algorithm is built with the policy's
// numbers: a burst of 3 (or 3 per window) passes and the 4th is refused.
func TestAlgorithms(t *testing.T) {
	for _, alg := range config.Algorithms {
		l := config.Limit{Algorithm: alg, Rate: 3, Per: config.Duration(time.Minute)}
		if l.Bucket() {
			l.Burst = 3
		}
		p, _ := policy(t, "route", l)
		for i := range 4 {
			d := limit.Check(context.Background(), "k", p)
			if allowed := d.Denied == nil; allowed != (i < 3) {
				t.Errorf("%s: request %d allowed %v", alg, i, allowed)
			}
		}
	}
}

func TestLeakyBucketWaits(t *testing.T) {
	p, _ := policy(t, "route", config.Limit{Algorithm: "leaky_bucket", Rate: 1, Per: config.Duration(time.Second), Burst: 5})
	limit.Check(context.Background(), "k", p)
	if d := limit.Check(context.Background(), "k", p); d.Denied != nil || d.Wait != time.Second {
		t.Errorf("second request: %+v", d)
	}
}

func TestCheckStopsAtFirstDenial(t *testing.T) {
	route, _ := policy(t, "route", config.Limit{Algorithm: "token_bucket", Rate: 1, Per: config.Duration(time.Minute), Burst: 1})
	ip, _ := policy(t, "ip", config.Limit{Algorithm: "token_bucket", Rate: 2, Per: config.Duration(time.Minute), Burst: 2})
	ctx := context.Background()
	limit.Check(ctx, "k", route, ip)
	// Refused by the route: the ip allowance is left alone...
	if d := limit.Check(ctx, "k", route, ip); d.Denied != route {
		t.Fatalf("denied by %v", d.Denied)
	}
	// ...so one request is still left on it.
	if d := limit.Check(ctx, "k", nil, ip); d.Denied != nil {
		t.Fatal("ip allowance was used up by a refused request")
	}
	d := limit.Check(ctx, "k", nil, ip)
	if d.Denied != ip {
		t.Fatalf("denied by %v", d.Denied)
	}
	h := http.Header{}
	d.SetHeaders(h)
	if h.Get("RateLimit-Limit") != "2" || h.Get("RateLimit-Remaining") != "0" || h.Get("Retry-After") != "30" || h.Get("RateLimit-Reset") != "60" {
		t.Errorf("headers %v", h)
	}
}

func TestSeconds(t *testing.T) {
	for d, want := range map[time.Duration]string{0: "0", time.Nanosecond: "1", time.Second: "1", 1500 * time.Millisecond: "2"} {
		if got := limit.Seconds(d); got != want {
			t.Errorf("%v: %s, want %s", d, got, want)
		}
	}
}
