package auth

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// cheap keeps the tests fast; the production costs are checked in config.
var cheap = Params{Time: 1, MemoryKiB: 64, Threads: 1}

func TestHashVerify(t *testing.T) {
	h := NewHasher(cheap, 2, time.Second)
	ctx := t.Context()
	phc, err := h.Hash(ctx, "correct horse battery")
	if err != nil || !strings.HasPrefix(phc, "$argon2id$v=19$m=64,t=1,p=1$") {
		t.Fatalf("Hash = %q, %v", phc, err)
	}
	if ok, rehash, err := h.Verify(ctx, phc, "correct horse battery"); !ok || rehash || err != nil {
		t.Errorf("right password: ok=%v rehash=%v err=%v", ok, rehash, err)
	}
	if ok, _, err := h.Verify(ctx, phc, "correct horse batterY"); ok || err != nil {
		t.Errorf("wrong password: ok=%v err=%v", ok, err)
	}
	// No such user: never ok, even with the dummy's own password.
	if ok, _, err := h.Verify(ctx, "", "unknown user"); ok || err != nil {
		t.Errorf("unknown user: ok=%v err=%v", ok, err)
	}
	// Other costs: ok, and due for a rehash.
	stronger := NewHasher(Params{Time: 2, MemoryKiB: 64, Threads: 1}, 1, time.Second)
	if ok, rehash, _ := stronger.Verify(ctx, phc, "correct horse battery"); !ok || !rehash {
		t.Errorf("old costs: ok=%v rehash=%v, want both", ok, rehash)
	}
	for _, bad := range []string{"plain", "$argon2i$v=19$m=64,t=1,p=1$c2FsdHNhbHQ$a2V5a2V5a2V5a2V5a2V5",
		"$argon2id$v=19$m=99999999,t=1,p=1$c2FsdHNhbHQ$a2V5a2V5a2V5a2V5a2V5"} {
		if _, _, err := h.Verify(ctx, bad, "x"); err == nil {
			t.Errorf("Verify(%q): no error", bad)
		}
	}
}

// TestHasher_BoundsConcurrentHashes: never more than slots hashes at once;
// beyond the wait an attempt is refused.
func TestHasher_BoundsConcurrentHashes(t *testing.T) {
	h := NewHasher(cheap, 2, 20*time.Millisecond)
	h.slots <- struct{}{}
	h.slots <- struct{}{} // both slots taken
	if _, err := h.Hash(t.Context(), "password-long-enough"); !errors.Is(err, ErrBusy) {
		t.Fatalf("Hash with no free slot: err = %v, want ErrBusy", err)
	}
	<-h.slots
	<-h.slots
	var running, peak atomic.Int32
	var wg sync.WaitGroup
	slow := NewHasher(Params{Time: 1, MemoryKiB: 4096, Threads: 1}, 2, 10*time.Second)
	orig := slow.slots
	for range 8 {
		wg.Go(func() {
			if err := slow.acquire(context.Background()); err != nil {
				t.Error(err)
				return
			}
			n := running.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			running.Add(-1)
			slow.release()
		})
	}
	wg.Wait()
	if peak.Load() > int32(cap(orig)) {
		t.Errorf("peak concurrent hashes = %d, want ≤ %d", peak.Load(), cap(orig))
	}
}

func TestTokens(t *testing.T) {
	a, da, err := NewToken()
	if err != nil || len(a) < 43 || len(da) != 32 {
		t.Fatalf("NewToken = %q, %x, %v", a, da, err)
	}
	b, _, _ := NewToken()
	if a == b {
		t.Error("two tokens are equal")
	}
	if !SameToken(a, da) || SameToken(b, da) || SameToken(a, da[:16]) || SameToken("", nil) {
		t.Error("SameToken")
	}
}

func TestRules(t *testing.T) {
	for in, want := range map[string]string{"Alice": "alice", " bob.s-1_x ": "bob.s-1_x"} {
		if got, err := NormalizeUsername(in); err != nil || got != want {
			t.Errorf("NormalizeUsername(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "a b", "аlice" /* Cyrillic a */, "x@y", strings.Repeat("a", 33)} {
		if _, err := NormalizeUsername(in); err == nil {
			t.Errorf("NormalizeUsername(%q): no error", in)
		}
	}
	if CheckPassword("short") == nil || CheckPassword(strings.Repeat("x", 1025)) == nil || CheckPassword("twelve chars") != nil {
		t.Error("CheckPassword bounds")
	}
}

// sleeps records the delays a Throttle asks for, without sleeping.
type sleeps struct {
	mu sync.Mutex
	d  []time.Duration
}

func (s *sleeps) sleep(_ context.Context, d time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.d = append(s.d, d)
	return nil
}

func (s *sleeps) last() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.d[len(s.d)-1]
}

func testThrottle(rec *sleeps) *Throttle {
	return NewThrottle(ThrottleParams{Free: 2, Step: 250 * time.Millisecond, Cap: 3 * time.Second,
		MaxWaiting: 2, TurnWait: time.Second, TrackedNames: 3, Sleep: rec.sleep})
}

func attempt(t *testing.T, th *Throttle, name string, ok bool) {
	t.Helper()
	done, err := th.Enter(t.Context(), name)
	if err != nil {
		t.Fatalf("Enter(%s): %v", name, err)
	}
	if ok {
		done(Right)
	} else {
		done(Wrong)
	}
}

// TestThrottle_DelayGrowsToTheCapAndNeverRefuses: past the free failures
// each attempt waits longer, doubling up to the cap, and always goes ahead
// after it; a right password clears the count.
func TestThrottle_DelayGrowsToTheCapAndNeverRefuses(t *testing.T) {
	rec := &sleeps{}
	th := testThrottle(rec)
	var got []time.Duration
	for range 9 {
		attempt(t, th, "a", false)
		got = append(got, rec.last())
	}
	want := []time.Duration{0, 0, 250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second,
		3 * time.Second, 3 * time.Second, 3 * time.Second}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("attempt %d waited %s, want %s (all: %v)", i+1, got[i], want[i], got)
		}
	}
	attempt(t, th, "b", false)
	if d := rec.last(); d != 0 {
		t.Errorf("another name waited %s", d)
	}
	// An attempt whose password was not checked changes nothing.
	if done, err := th.Enter(t.Context(), "a"); err != nil {
		t.Fatal(err)
	} else {
		done(None)
	}
	attempt(t, th, "a", false)
	if d := rec.last(); d != 3*time.Second {
		t.Errorf("after an unchecked attempt: waited %s, want the cap still", d)
	}
	attempt(t, th, "a", true) // the right password, after the cap
	if d := rec.last(); d != 3*time.Second {
		t.Errorf("right password waited %s, want the cap", d)
	}
	attempt(t, th, "a", false)
	if d := rec.last(); d != 0 {
		t.Errorf("after success: waited %s, want 0", d)
	}
	for _, n := range []string{"w", "x", "y", "z"} {
		attempt(t, th, n, false)
	}
	if len(th.names) > 3 || th.lru.Len() > 3 {
		t.Errorf("tracked names = %d, want at most 3", len(th.names))
	}
}

// TestThrottle_OneAttemptAtATimePerName: simultaneous attempts for one
// name take turns (each after its delay), so no two password checks for it
// run at once; at most MaxWaiting wait, the rest are refused as busy
// without a check. Other names are not held up.
func TestThrottle_OneAttemptAtATimePerName(t *testing.T) {
	th := testThrottle(&sleeps{})
	var active, maxActive, checked, busy atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 50 {
		wg.Go(func() {
			<-start
			done, err := th.Enter(context.Background(), "a")
			if errors.Is(err, ErrBusy) {
				busy.Add(1)
				return
			}
			if err != nil {
				t.Error(err)
				return
			}
			n := active.Add(1)
			for {
				m := maxActive.Load()
				if n <= m || maxActive.CompareAndSwap(m, n) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond) // the password check
			active.Add(-1)
			checked.Add(1)
			done(Wrong)
		})
	}
	close(start)
	wg.Wait()
	if maxActive.Load() != 1 {
		t.Errorf("%d checks for one name ran at once, want 1", maxActive.Load())
	}
	if checked.Load()+busy.Load() != 50 || busy.Load() == 0 {
		t.Errorf("checked %d, busy %d", checked.Load(), busy.Load())
	}
	// A turn that does not come in time is refused as busy.
	hold, err := th.Enter(context.Background(), "c")
	if err != nil {
		t.Fatal(err)
	}
	th.p.TurnWait = 20 * time.Millisecond
	if _, err := th.Enter(context.Background(), "c"); !errors.Is(err, ErrBusy) {
		t.Errorf("Enter while the turn is held past TurnWait: %v, want ErrBusy", err)
	}
	if done, err := th.Enter(context.Background(), "d"); err != nil {
		t.Errorf("another name is held up: %v", err)
	} else {
		done(Right)
	}
	hold(Wrong)
}
