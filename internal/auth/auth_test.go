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

func TestThrottle(t *testing.T) {
	th := NewThrottle(2, time.Minute, 3)
	t0 := time.Unix(1_000_000, 0)
	th.Fail("a", t0)
	th.Fail("a", t0)
	if d := th.Wait("a", t0); d != 0 {
		t.Errorf("after the free failures: wait %s, want 0", d)
	}
	th.Fail("a", t0)
	if d := th.Wait("a", t0); d != time.Second {
		t.Errorf("third failure: wait %s, want 1s", d)
	}
	for range 20 {
		th.Fail("a", t0)
	}
	if d := th.Wait("a", t0); d != time.Minute {
		t.Errorf("many failures: wait %s, want the 1m cap", d)
	}
	if d := th.Wait("b", t0); d != 0 {
		t.Errorf("another name waits %s", d)
	}
	th.Succeed("a")
	if d := th.Wait("a", t0); d != 0 {
		t.Errorf("after success: wait %s", d)
	}
	for _, n := range []string{"w", "x", "y", "z"} {
		th.Fail(n, t0)
	}
	if len(th.names) != 3 || th.lru.Len() != 3 {
		t.Errorf("tracked names = %d, want the cap 3", len(th.names))
	}
}
