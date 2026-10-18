// Package breaker is a circuit breaker for one upstream.
//
// Closed, it lets every request through and counts outcomes over a sliding
// window; when enough of them fail, or enough health checks in a row fail, it
// opens. Open, it refuses requests at once until its open time is over. Then
// it is half-open: the next request or health check is a probe. A probe that
// succeeds closes it; one that fails opens it again for twice as long, up to
// a maximum.
package breaker

import (
	"sync"
	"time"

	"github.com/Easlkad/throttle"
)

// State is where a breaker is.
type State int

const (
	Closed State = iota
	Open
	HalfOpen
)

func (s State) String() string {
	switch s {
	case Open:
		return "open"
	case HalfOpen:
		return "half-open"
	default:
		return "closed"
	}
}

// Outcome is what became of a request the breaker let through.
type Outcome int

const (
	Success Outcome = iota
	Failure
	// Ignore is a request that says nothing about the upstream, such as one
	// the client gave up on.
	Ignore
)

// Config is how a breaker trips and recovers.
type Config struct {
	Window         time.Duration // outcomes are counted over this span
	MinRequests    int           // fewer outcomes than this never trip it
	FailureRatio   float64       // the share of failures that trips it
	OpenFor        time.Duration // how long it first stays open
	MaxOpenFor     time.Duration // the most it stays open after doubling
	HealthFailures int           // failed health checks in a row that trip it
}

// slots is how many parts the window is counted in. The window slides by
// one part at a time.
const slots = 10

type slot struct {
	n             int64 // which part of time this slot counts
	total, failed int
}

// Breaker is safe for concurrent use.
type Breaker struct {
	cfg      Config
	clock    throttle.Clock
	onChange func(from, to State)

	mu          sync.Mutex
	state       State
	gen         uint64 // changes with every state; stale outcomes are dropped
	slots       [slots]slot
	openUntil   time.Time
	openFor     time.Duration
	probing     bool
	healthFails int
	changes     [][2]State // to report once the lock is released
}

// New returns a closed breaker. onChange, if not nil, is called after every
// change of state, outside the breaker's lock.
func New(c Config, clock throttle.Clock, onChange func(from, to State)) *Breaker {
	if clock == nil {
		clock = throttle.SystemClock
	}
	return &Breaker{cfg: c, clock: clock, onChange: onChange, openFor: c.OpenFor}
}

// State returns the current state.
func (b *Breaker) State() State {
	b.mu.Lock()
	defer b.unlock()
	b.tick(b.clock.Now())
	return b.state
}

// Allow asks to send one request upstream. If ok, done must be called with
// its outcome; calls after the first are ignored. If not, retry is how long
// until the breaker lets a request try again.
func (b *Breaker) Allow() (done func(Outcome), retry time.Duration, ok bool) {
	b.mu.Lock()
	defer b.unlock()
	now := b.clock.Now()
	b.tick(now)
	switch b.state {
	case Open:
		return nil, b.openUntil.Sub(now), false
	case HalfOpen:
		if b.probing {
			return nil, time.Second, false
		}
		b.probing = true
		return b.doneFunc(true), 0, true
	}
	return b.doneFunc(false), 0, true
}

func (b *Breaker) doneFunc(probe bool) func(Outcome) {
	gen := b.gen
	var once sync.Once
	return func(o Outcome) {
		once.Do(func() { b.record(gen, probe, o) })
	}
}

func (b *Breaker) record(gen uint64, probe bool, o Outcome) {
	b.mu.Lock()
	defer b.unlock()
	if gen != b.gen {
		return // the state changed while the request was out
	}
	now := b.clock.Now()
	if probe {
		b.probing = false
		b.settle(o, now)
		return
	}
	if o == Ignore {
		return
	}
	n := now.UnixNano() / int64(max(b.cfg.Window/slots, 1))
	s := &b.slots[n%slots]
	if s.n != n {
		*s = slot{n: n}
	}
	s.total++
	if o != Failure {
		return
	}
	s.failed++
	var total, failed int
	for _, s := range b.slots {
		if s.n > n-slots {
			total += s.total
			failed += s.failed
		}
	}
	if total >= b.cfg.MinRequests && float64(failed) >= b.cfg.FailureRatio*float64(total) {
		b.open(now, b.cfg.OpenFor)
	}
}

// Health records the result of a health check.
func (b *Breaker) Health(ok bool) {
	b.mu.Lock()
	defer b.unlock()
	now := b.clock.Now()
	b.tick(now)
	switch b.state {
	case Closed:
		if ok {
			b.healthFails = 0
			return
		}
		b.healthFails++
		if b.healthFails >= b.cfg.HealthFailures {
			b.open(now, b.cfg.OpenFor)
		}
	case HalfOpen:
		// A health check is as good a probe as a request.
		if ok {
			b.settle(Success, now)
		} else {
			b.settle(Failure, now)
		}
	}
	// Open: the open time is served in full; health is checked after it.
}

// settle decides a half-open breaker.
func (b *Breaker) settle(o Outcome, now time.Time) {
	switch o {
	case Success:
		b.openFor = b.cfg.OpenFor
		b.set(Closed)
	case Failure:
		b.open(now, min(2*b.openFor, b.cfg.MaxOpenFor))
	}
}

func (b *Breaker) open(now time.Time, d time.Duration) {
	b.openFor = d
	b.openUntil = now.Add(d)
	b.set(Open)
}

// tick moves an open breaker whose time is over to half-open.
func (b *Breaker) tick(now time.Time) {
	if b.state == Open && !now.Before(b.openUntil) {
		b.set(HalfOpen)
	}
}

func (b *Breaker) set(s State) {
	b.changes = append(b.changes, [2]State{b.state, s})
	b.state = s
	b.gen++
	b.probing = false
	b.healthFails = 0
	b.slots = [slots]slot{}
}

func (b *Breaker) unlock() {
	changes := b.changes
	b.changes = nil
	b.mu.Unlock()
	if b.onChange != nil {
		for _, c := range changes {
			b.onChange(c[0], c[1])
		}
	}
}
