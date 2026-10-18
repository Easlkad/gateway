package obs

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Easlkad/throttle"
)

// Buckets are the upper bounds of the latency histogram, in seconds. The
// panel's percentiles are read from the same buckets as /metrics.
var Buckets = [...]float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

const nBuckets = len(Buckets) + 1 // the last one has no bound

func bucket(d time.Duration) int {
	s := d.Seconds()
	for i, b := range Buckets {
		if s <= b {
			return i
		}
	}
	return len(Buckets)
}

// Kinds of answers, in the order the panel's series list them.
const (
	kindOK      = iota // 1xx to 3xx
	kindClient         // 4xx from the upstream or the gateway, except its 429
	kindServer         // 5xx, except the breaker's 503
	kindLimited        // refused by a rate limit
	kindBreaker        // refused by an open breaker
	nKinds
)

func kind(e Entry) int {
	switch {
	case e.Limit != "":
		return kindLimited
	case e.Breaker:
		return kindBreaker
	case e.Status >= 500:
		return kindServer
	case e.Status >= 400:
		return kindClient
	}
	return kindOK
}

// historyLen is how many seconds the panel can look back.
const historyLen = 300

type second struct {
	t    int64 // unix second this slot counts
	n    [nKinds]uint32
	hist [nBuckets]uint32
}

// Route is the numbers of one route.
type Route struct {
	name    string
	builtin bool
	breaker func() string

	inflight atomic.Int64

	mu      sync.Mutex
	history [historyLen]second
	// Since the start, for /metrics.
	classes  [6]uint64 // by status / 100
	limited  map[string]uint64
	rejected uint64
	bytes    uint64
	hist     [nBuckets]uint64
	sum      float64 // seconds
}

// Begin marks a request as in flight until it is recorded.
func (r *Route) Begin() { r.inflight.Add(1) }

func (r *Route) record(now int64, e Entry) {
	r.inflight.Add(-1)
	k := kind(e)
	// Refusals take no time worth knowing and would hide the upstream's.
	timed := k != kindLimited && k != kindBreaker
	b := bucket(e.TTFB)

	r.mu.Lock()
	defer r.mu.Unlock()
	s := &r.history[now%historyLen]
	if s.t != now {
		*s = second{t: now}
	}
	s.n[k]++
	if c := e.Status / 100; c >= 1 && c <= 5 {
		r.classes[c]++
	}
	switch k {
	case kindLimited:
		if r.limited == nil {
			r.limited = map[string]uint64{}
		}
		r.limited[e.Limit]++
	case kindBreaker:
		r.rejected++
	}
	r.bytes += uint64(max(e.Bytes, 0))
	if timed {
		s.hist[b]++
		r.hist[b]++
		r.sum += e.TTFB.Seconds()
	}
}

// Snapshot is what the panel polls for.
type Snapshot struct {
	Now      int64          `json:"now"`  // unix milliseconds
	Last     int64          `json:"last"` // the newest whole second the series cover
	Routes   []RouteStats   `json:"routes"`
	Breakers []BreakerEvent `json:"breakers"` // the latest last
}

// RouteStats is one route in a Snapshot. Kinds are counted in the order
// ok, client error, server error, rate limited, breaker open.
type RouteStats struct {
	Name     string  `json:"name"`
	Builtin  bool    `json:"builtin,omitempty"`
	Breaker  string  `json:"breaker,omitempty"`
	InFlight int64   `json:"inflight"`
	RPS      float64 `json:"rps"` // over the last 10 seconds
	// P50 and P95 are the time to response headers over the last minute,
	// in milliseconds; nil without requests.
	P50 *float64 `json:"p50"`
	P95 *float64 `json:"p95"`
	// Totals are over the whole history.
	Totals [nKinds]uint64 `json:"totals"`
	// Series has the seconds after since that saw requests, each as
	// [unix second, then the kinds].
	Series [][nKinds + 1]int64 `json:"series"`
}

// Snapshot returns the numbers up to the last whole second. Series only
// hold seconds after since (a unix second); 0 sends the whole history.
func (o *Observer) Snapshot(since int64) Snapshot {
	now := o.clock.Now()
	last := now.Unix() - 1
	snap := Snapshot{Now: now.UnixMilli(), Last: last, Routes: make([]RouteStats, 0, len(o.routes))}
	for _, r := range o.routes {
		snap.Routes = append(snap.Routes, r.stats(last, since))
	}
	o.mu.Lock()
	snap.Breakers = append([]BreakerEvent{}, o.events...)
	o.mu.Unlock()
	return snap
}

func (r *Route) stats(last, since int64) RouteStats {
	st := RouteStats{Name: r.name, Builtin: r.builtin, Breaker: r.breaker(), InFlight: r.inflight.Load(),
		Series: [][nKinds + 1]int64{}}
	var minute [nBuckets]uint64
	var recent uint64

	r.mu.Lock()
	for t := last - historyLen + 1; t <= last; t++ {
		s := &r.history[t%historyLen]
		if s.t != t {
			continue
		}
		var p [nKinds + 1]int64
		p[0] = t
		var n uint64
		for k, c := range s.n {
			p[k+1] = int64(c)
			st.Totals[k] += uint64(c)
			n += uint64(c)
		}
		if t > last-10 {
			recent += n
		}
		if t > last-60 {
			for i, c := range s.hist {
				minute[i] += uint64(c)
			}
		}
		if t > since && n > 0 {
			st.Series = append(st.Series, p)
		}
	}
	r.mu.Unlock()

	st.RPS = float64(recent) / 10
	if v, ok := quantile(&minute, 0.5); ok {
		st.P50 = &v
	}
	if v, ok := quantile(&minute, 0.95); ok {
		st.P95 = &v
	}
	return st
}

// quantile estimates the q-quantile of a histogram in milliseconds, assuming
// the values are spread evenly inside each bucket. Values above the last
// bound count as that bound.
func quantile(h *[nBuckets]uint64, q float64) (float64, bool) {
	var total uint64
	for _, c := range h {
		total += c
	}
	if total == 0 {
		return 0, false
	}
	rank := q * float64(total)
	var cum, lo float64
	for i, c := range h {
		if i == len(Buckets) {
			break
		}
		hi := Buckets[i]
		if c > 0 && cum+float64(c) >= rank {
			return (lo + (hi-lo)*(rank-cum)/float64(c)) * 1000, true
		}
		cum += float64(c)
		lo = hi
	}
	return Buckets[len(Buckets)-1] * 1000, true
}

// anonymizer hashes client keys with a key that lives only in memory and
// changes every UTC day: one day's requests from an address can be told
// apart from others, but the address cannot be recovered, and days cannot
// be linked.
type anonymizer struct {
	clock throttle.Clock
	mu    sync.Mutex
	day   int64
	key   [32]byte
}

func newAnonymizer(clock throttle.Clock) *anonymizer {
	return &anonymizer{clock: clock, day: -1}
}

func (a *anonymizer) hash(s string) string {
	if s == "" {
		return ""
	}
	day := a.clock.Now().Unix() / 86400
	a.mu.Lock()
	if day != a.day {
		_, _ = rand.Read(a.key[:])
		a.day = day
	}
	key := a.key
	a.mu.Unlock()
	m := hmac.New(sha256.New, key[:])
	m.Write([]byte(s))
	return hex.EncodeToString(m.Sum(nil)[:8])
}
