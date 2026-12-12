package auth

import (
	"container/list"
	"context"
	"sync"
	"time"
)

// ThrottleParams configure a Throttle (see config.Login*).
type ThrottleParams struct {
	Free int           // wrong passwords in a row before attempts are delayed
	Step time.Duration // the first delay; each further failure doubles it
	Cap  time.Duration // the longest delay
	// MaxWaiting is how many attempts for one name may wait for their
	// turn; more are refused with ErrBusy.
	MaxWaiting int
	// TurnWait is how long an attempt waits for its turn before it is
	// refused with ErrBusy.
	TurnWait     time.Duration
	TrackedNames int // names whose failures are kept, least recent forgotten
	// Sleep waits d or until ctx ends; nil sleeps on a timer. Tests
	// record the delays instead.
	Sleep func(ctx context.Context, d time.Duration) error
}

// Throttle slows down password guessing per username without ever locking
// anyone out. Attempts for one name take turns, one password check at a
// time, so simultaneous guesses get no more checks than sequential ones.
// After Free failures in a row each attempt first waits Step, doubling with
// every further failure up to Cap, and then goes ahead: the right password
// always gets in after at most Cap once nobody else is trying that name.
// A right password clears the count. There is no per-address limit:
// behind a reverse proxy every client has the proxy's address, and
// forwarded headers are not trusted.
type Throttle struct {
	p ThrottleParams

	mu    sync.Mutex
	names map[string]*list.Element
	lru   *list.List // of *nameState, most recent first
}

type nameState struct {
	name    string
	n       int           // failures in a row
	turn    chan struct{} // holds a token while an attempt has the turn
	waiting int           // attempts waiting for the turn
}

// NewThrottle returns a Throttle with the given parameters.
func NewThrottle(p ThrottleParams) *Throttle {
	if p.Sleep == nil {
		p.Sleep = sleep
	}
	return &Throttle{p: p, names: map[string]*list.Element{}, lru: list.New()}
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Verdict is the outcome of an attempt, given to the done func of Enter.
type Verdict int

const (
	// None: no password was checked (say, no hashing slot was free); the
	// count of failures stays as it was.
	None Verdict = iota
	Wrong
	Right
)

// Enter waits for name's turn and then for its delay, and returns done,
// which the caller must call once with the attempt's Verdict.
// It returns ErrBusy when MaxWaiting attempts already wait for the name or
// the turn does not come within TurnWait, and ctx's error when ctx ends.
func (t *Throttle) Enter(ctx context.Context, name string) (done func(Verdict), err error) {
	t.mu.Lock()
	st := t.state(name)
	if st.waiting >= t.p.MaxWaiting {
		t.mu.Unlock()
		return nil, ErrBusy
	}
	st.waiting++
	t.mu.Unlock()

	timer := time.NewTimer(t.p.TurnWait)
	defer timer.Stop()
	select {
	case st.turn <- struct{}{}:
	case <-timer.C:
		err = ErrBusy
	case <-ctx.Done():
		err = ctx.Err()
	}
	t.mu.Lock()
	st.waiting--
	delay := t.delay(st.n)
	t.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if err := t.p.Sleep(ctx, delay); err != nil {
		<-st.turn
		return nil, err
	}
	var once sync.Once
	return func(v Verdict) {
		once.Do(func() {
			t.mu.Lock()
			switch v {
			case Right:
				st.n = 0
			case Wrong:
				st.n++
			}
			t.mu.Unlock()
			<-st.turn
		})
	}, nil
}

// delay is the wait before an attempt after n failures in a row.
func (t *Throttle) delay(n int) time.Duration {
	if n < t.p.Free {
		return 0
	}
	return min(t.p.Step<<min(n-t.p.Free, 30), t.p.Cap)
}

// state returns name's state, tracking it if needed; t.mu is held. Past
// TrackedNames the least recent idle names are forgotten (a name in use
// is never dropped, so its turn stays one at a time).
func (t *Throttle) state(name string) *nameState {
	if e, ok := t.names[name]; ok {
		t.lru.MoveToFront(e)
		return e.Value.(*nameState)
	}
	st := &nameState{name: name, turn: make(chan struct{}, 1)}
	t.names[name] = t.lru.PushFront(st)
	for e := t.lru.Back(); e != nil && t.lru.Len() > t.p.TrackedNames; {
		prev := e.Prev()
		if old := e.Value.(*nameState); old != st && old.waiting == 0 && len(old.turn) == 0 {
			t.lru.Remove(e)
			delete(t.names, old.name)
		}
		e = prev
	}
	return st
}
