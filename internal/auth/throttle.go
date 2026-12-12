package auth

import (
	"container/list"
	"sync"
	"time"
)

// Throttle slows down password guessing per username: after free failures
// in a row each attempt must wait twice as long as the last, up to max. A
// success clears the name. There is no lockout, and no per-address limit:
// behind a reverse proxy every client has the proxy's address, and
// forwarded headers are not trusted.
type Throttle struct {
	free int
	max  time.Duration
	cap  int

	mu    sync.Mutex
	names map[string]*list.Element
	lru   *list.List // of *failures, most recent first
}

type failures struct {
	name  string
	n     int
	until time.Time
}

// NewThrottle returns a Throttle that tracks at most capNames names,
// forgetting the least recently failed beyond that.
func NewThrottle(free int, max time.Duration, capNames int) *Throttle {
	return &Throttle{free: free, max: max, cap: capNames, names: map[string]*list.Element{}, lru: list.New()}
}

// Reserve is called before a password is checked. If name must still
// wait, it returns how long, and the attempt is refused without being
// counted. Otherwise it returns 0 and counts the attempt as a failure at
// once, arming the next wait, so that simultaneous attempts cannot slip
// in between the check and the count; a right password then calls
// Succeed.
func (t *Throttle) Reserve(name string, now time.Time) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.names[name]
	if ok {
		if d := e.Value.(*failures).until.Sub(now); d > 0 {
			return d
		}
		t.lru.MoveToFront(e)
	} else {
		e = t.lru.PushFront(&failures{name: name})
		t.names[name] = e
		if t.lru.Len() > t.cap {
			old := t.lru.Back()
			t.lru.Remove(old)
			delete(t.names, old.Value.(*failures).name)
		}
	}
	f := e.Value.(*failures)
	f.n++
	if f.n > t.free {
		d := time.Second << min(f.n-t.free-1, 30)
		f.until = now.Add(min(d, t.max))
	}
	return 0
}

// Succeed forgets name's failures, the reserved attempt's included.
func (t *Throttle) Succeed(name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if e, ok := t.names[name]; ok {
		t.lru.Remove(e)
		delete(t.names, name)
	}
}
