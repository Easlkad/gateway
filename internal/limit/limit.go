// Package limit applies the gateway's rate limits with the throttle library:
// one limiter per route and one over all routes, both keyed by the client
// address.
package limit

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/Easlkad/gateway/internal/config"
	"github.com/Easlkad/throttle"
)

// New builds an in-memory limiter for a validated policy.
func New(l config.Limit, opts ...throttle.Option) throttle.Limiter {
	rate := throttle.Rate{N: l.Rate, Per: l.Per.D()}
	switch l.Algorithm {
	case "leaky_bucket":
		return throttle.NewMemory(throttle.LeakyBucket{Capacity: l.Burst, Rate: rate}, opts...)
	case "fixed_window":
		return throttle.NewMemory(throttle.FixedWindow{Limit: l.Rate, Window: l.Per.D()}, opts...)
	case "sliding_window":
		return throttle.NewMemory(throttle.SlidingWindowCounter{Limit: l.Rate, Window: l.Per.D()}, opts...)
	case "sliding_log":
		return throttle.NewMemory(throttle.SlidingWindowLog{Limit: l.Rate, Window: l.Per.D()}, opts...)
	default:
		return throttle.NewMemory(throttle.TokenBucket{Capacity: l.Burst, Rate: rate}, opts...)
	}
}

// Policy is a limiter with the name it is reported under.
type Policy struct {
	Name    string // "key", "route" or "ip"
	Limiter throttle.Limiter
}

// Decision is the outcome of every policy for one request.
type Decision struct {
	// Denied is the policy that refused the request; nil when allowed.
	Denied *Policy
	// Result is the denying policy's result, for its headers. When every
	// policy allowed the request, it is the first one's.
	Result throttle.Result
	// Wait is how long the request must wait its turn (leaky buckets).
	Wait time.Duration
}

// Check asks each policy in order and stops at the first that denies, so a
// request refused by one does not use up the ones after it. A limiter that
// fails lets the request through: an in-memory store only fails on bugs, and
// a bug in limiting should not take the demos down.
func Check(ctx context.Context, key string, policies ...*Policy) Decision {
	var d Decision
	first := true
	for _, p := range policies {
		if p == nil {
			continue
		}
		res, err := p.Limiter.Allow(ctx, key)
		if err != nil {
			continue
		}
		if !res.Allowed {
			return Decision{Denied: p, Result: res}
		}
		if first {
			d.Result, first = res, false
		}
		d.Wait = max(d.Wait, res.Wait)
	}
	return d
}

// SetHeaders writes the rate limit headers of Result: RateLimit-Limit,
// RateLimit-Remaining, RateLimit-Reset and Retry-After, as throttlehttp does.
// The gateway sets them on denials only, and on answers it makes itself:
// answers from the demos carry their own for their own limits.
func (d Decision) SetHeaders(h http.Header) {
	res := d.Result
	h.Set("RateLimit-Limit", strconv.Itoa(res.Limit))
	h.Set("RateLimit-Remaining", strconv.Itoa(res.Remaining))
	h.Set("RateLimit-Reset", Seconds(res.ResetAfter))
	if res.RetryAfter > 0 {
		h.Set("Retry-After", Seconds(res.RetryAfter))
	}
}

// Seconds rounds d up to whole seconds: waiting less than a Retry-After
// would only be refused again.
func Seconds(d time.Duration) string {
	return strconv.FormatInt(int64((d+time.Second-1)/time.Second), 10)
}
