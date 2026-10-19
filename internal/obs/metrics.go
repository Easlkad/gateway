package obs

import (
	"bufio"
	"fmt"
	"io"
	"maps"
	"net/http"
	"runtime"
	"slices"
	"strconv"
)

// Metrics serves the metrics in the Prometheus text format. It belongs on
// the admin listener, never on a route.
func (o *Observer) Metrics() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = o.WriteMetrics(w)
	})
}

// counts is a copy of a route's totals, taken under its lock.
type counts struct {
	classes  [6]uint64
	limited  map[string]uint64
	rejected uint64
	bytes    uint64
	hist     [nBuckets]uint64
	sum      float64
}

func (r *Route) counts() counts {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := counts{classes: r.classes, rejected: r.rejected, bytes: r.bytes, hist: r.hist, sum: r.sum,
		limited: make(map[string]uint64, len(r.limited))}
	for k, v := range r.limited {
		c.limited[k] = v
	}
	return c
}

// WriteMetrics writes every metric in the Prometheus text format.
func (o *Observer) WriteMetrics(w io.Writer) error {
	all := make([]counts, len(o.routes))
	for i, r := range o.routes {
		all[i] = r.counts()
	}
	b := bufio.NewWriter(w)
	head := func(name, typ, help string) {
		fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
	}

	head("gateway_requests_total", "counter", "Requests answered, by route and status class.")
	for i, r := range o.routes {
		for c := 1; c <= 5; c++ {
			if n := all[i].classes[c]; n > 0 {
				fmt.Fprintf(b, "gateway_requests_total{route=%q,code=\"%dxx\"} %d\n", r.name, c, n)
			}
		}
	}
	head("gateway_rate_limited_total", "counter", "Requests refused by a rate limit, by route and policy (key, route or ip).")
	for i, r := range o.routes {
		for _, p := range slices.Sorted(maps.Keys(all[i].limited)) {
			fmt.Fprintf(b, "gateway_rate_limited_total{route=%q,policy=%q} %d\n", r.name, p, all[i].limited[p])
		}
	}
	head("gateway_breaker_rejected_total", "counter", "Requests refused because the upstream's breaker was open.")
	for i, r := range o.routes {
		fmt.Fprintf(b, "gateway_breaker_rejected_total{route=%q} %d\n", r.name, all[i].rejected)
	}
	head("gateway_response_bytes_total", "counter", "Response body bytes sent to clients.")
	for i, r := range o.routes {
		fmt.Fprintf(b, "gateway_response_bytes_total{route=%q} %d\n", r.name, all[i].bytes)
	}
	head("gateway_requests_in_flight", "gauge", "Requests being answered right now, streams included.")
	for _, r := range o.routes {
		fmt.Fprintf(b, "gateway_requests_in_flight{route=%q} %d\n", r.name, r.inflight.Load())
	}
	head("gateway_request_duration_seconds", "histogram",
		"Time until the response headers of requests that reached the upstream (or the panel).")
	for i, r := range o.routes {
		var cum uint64
		for j, n := range all[i].hist {
			cum += n
			le := "+Inf"
			if j < len(Buckets) {
				le = strconv.FormatFloat(Buckets[j], 'g', -1, 64)
			}
			fmt.Fprintf(b, "gateway_request_duration_seconds_bucket{route=%q,le=%q} %d\n", r.name, le, cum)
		}
		fmt.Fprintf(b, "gateway_request_duration_seconds_sum{route=%q} %s\n", r.name, strconv.FormatFloat(all[i].sum, 'g', -1, 64))
		fmt.Fprintf(b, "gateway_request_duration_seconds_count{route=%q} %d\n", r.name, cum)
	}
	head("gateway_breaker_state", "gauge", "The state of the route's upstream breaker: 1 for the current one.")
	for _, r := range o.routes {
		cur := r.breaker()
		if cur == "" {
			continue
		}
		for _, s := range []string{"closed", "open", "half-open"} {
			v := 0
			if s == cur {
				v = 1
			}
			fmt.Fprintf(b, "gateway_breaker_state{route=%q,state=%q} %d\n", r.name, s, v)
		}
	}
	head("gateway_unrouted_requests_total", "counter", "Requests no route took (404).")
	fmt.Fprintf(b, "gateway_unrouted_requests_total %d\n", o.unrouted.Load())
	head("go_goroutines", "gauge", "Number of goroutines that currently exist.")
	fmt.Fprintf(b, "go_goroutines %d\n", runtime.NumGoroutine())
	return b.Flush()
}
