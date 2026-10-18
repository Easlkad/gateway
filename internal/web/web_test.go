package web

import (
	"testing"
	"time"

	"github.com/Easlkad/gateway/internal/config"
)

func TestDescribe(t *testing.T) {
	for _, c := range []struct {
		l    config.Limit
		want string
	}{
		{config.Limit{Algorithm: "token_bucket", Rate: 1, Per: config.Duration(time.Second), Burst: 5}, "5 at once, then 1 per second"},
		{config.Limit{Algorithm: "leaky_bucket", Rate: 2, Per: config.Duration(time.Minute), Burst: 4}, "2 per minute, queueing up to 4"},
		{config.Limit{Algorithm: "sliding_window", Rate: 300, Per: config.Duration(10 * time.Second)}, "300 per 10 s (sliding window)"},
		{config.Limit{Algorithm: "fixed_window", Rate: 3, Per: config.Duration(1500 * time.Millisecond)}, "3 per 1.5s (fixed window)"},
	} {
		if got := Describe(c.l); got != c.want {
			t.Errorf("%+v: %q, want %q", c.l, got, c.want)
		}
	}
}
