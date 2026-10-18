package canary

import (
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/Easlkad/throttle/throttletest"
)

func get(t *testing.T, c *Canary, path string) (*http.Response, error) {
	t.Helper()
	req, _ := http.NewRequest("GET", "http://canary.internal"+path, nil)
	return c.RoundTrip(req)
}

func TestBreakAndHeal(t *testing.T) {
	clock := throttletest.NewClock(time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC))
	c := New(clock, 20*time.Second, time.Minute)

	resp, err := get(t, c, "/")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("healthy: %v %v", resp, err)
	}
	if b, _ := io.ReadAll(resp.Body); string(b) != `{"canary":"healthy"}`+"\n" || resp.ContentLength != int64(len(b)) {
		t.Errorf("body %q", b)
	}
	if resp, _ := get(t, c, "/healthz"); resp.StatusCode != 200 {
		t.Errorf("health %d", resp.StatusCode)
	}

	if _, ok := c.Break(); !ok {
		t.Fatal("first break refused")
	}
	if _, err := get(t, c, "/healthz"); !errors.Is(err, ErrBroken) {
		t.Errorf("broken: %v", err)
	}
	if s := c.State(); !s.Broken || s.HealsInMs != 20000 || s.NextBreakInMs != 60000 || s.BreakForMs != 20000 {
		t.Errorf("state %+v", s)
	}
	clock.Advance(30 * time.Second)
	if retry, ok := c.Break(); ok || retry != 30*time.Second {
		t.Errorf("break in the cooldown: %v %v", retry, ok)
	}
	if s := c.State(); s.Broken || s.HealsInMs != 0 || s.NextBreakInMs != 30000 {
		t.Errorf("healed: %+v", s)
	}
	if _, err := get(t, c, "/"); err != nil {
		t.Errorf("healed: %v", err)
	}
	clock.Advance(30 * time.Second)
	if _, ok := c.Break(); !ok {
		t.Error("break after the cooldown refused")
	}
}
