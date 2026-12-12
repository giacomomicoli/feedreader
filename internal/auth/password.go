// Package auth holds the account primitives: argon2id password hashes
// behind a bounded number of concurrent hashes, random tokens stored only
// as digests, username and password rules, and the sign-in throttle.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"

	"github.com/giacomomicoli/feedreader/internal/config"
)

// ErrBusy reports that no hashing slot freed up in time: the caller should
// answer "try again in a moment".
var ErrBusy = errors.New("auth: too many sign-in attempts at once")

const (
	saltLen = 16
	keyLen  = 32
)

// Params are argon2id costs.
type Params struct {
	Time      uint32
	MemoryKiB uint32
	Threads   uint8
}

// DefaultParams are the costs of new hashes (see the config constants).
var DefaultParams = Params{Time: config.Argon2Time, MemoryKiB: config.Argon2MemoryKiB, Threads: config.Argon2Threads}

// Hasher hashes and verifies passwords, at most slots at a time: each hash
// holds MemoryKiB of memory, and sign-in attempts are unauthenticated.
type Hasher struct {
	params Params
	slots  chan struct{}
	wait   time.Duration
	dummy  string // verified against when the user does not exist
}

// NewHasher returns a Hasher with the given costs, running at most slots
// hashes at once and waiting up to wait for a free slot.
func NewHasher(p Params, slots int, wait time.Duration) *Hasher {
	h := &Hasher{params: p, slots: make(chan struct{}, slots), wait: wait}
	salt := make([]byte, saltLen)
	_, _ = rand.Read(salt)
	h.dummy = encode(p, salt, argon2.IDKey([]byte("unknown user"), salt, p.Time, p.MemoryKiB, p.Threads, keyLen))
	return h
}

func (h *Hasher) acquire(ctx context.Context) error {
	t := time.NewTimer(h.wait)
	defer t.Stop()
	select {
	case h.slots <- struct{}{}:
		return nil
	case <-t.C:
		return ErrBusy
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *Hasher) release() { <-h.slots }

// Hash returns the PHC string of a new argon2id hash of password.
func (h *Hasher) Hash(ctx context.Context, password string) (string, error) {
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("auth: salt: %w", err)
	}
	if err := h.acquire(ctx); err != nil {
		return "", err
	}
	defer h.release()
	p := h.params
	return encode(p, salt, argon2.IDKey([]byte(password), salt, p.Time, p.MemoryKiB, p.Threads, keyLen)), nil
}

// Verify reports whether password matches the stored PHC string, and
// whether the hash should be replaced because its costs are not the
// current ones. An empty stored hash (no such user) is checked against a
// dummy hash, so the answer takes as long as for a real user.
func (h *Hasher) Verify(ctx context.Context, stored, password string) (ok, rehash bool, err error) {
	real := stored != ""
	if !real {
		stored = h.dummy
	}
	p, salt, want, err := decode(stored)
	if err != nil {
		return false, false, err
	}
	if err := h.acquire(ctx); err != nil {
		return false, false, err
	}
	got := argon2.IDKey([]byte(password), salt, p.Time, p.MemoryKiB, p.Threads, uint32(len(want)))
	h.release()
	ok = subtle.ConstantTimeCompare(got, want) == 1 && real
	return ok, ok && p != h.params, nil
}

var b64 = base64.RawStdEncoding

func encode(p Params, salt, key []byte) string {
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, p.MemoryKiB, p.Time, p.Threads,
		b64.EncodeToString(salt), b64.EncodeToString(key))
}

// maxMemoryKiB bounds the cost a stored hash may ask for, so a tampered
// row cannot make one sign-in allocate gigabytes.
const maxMemoryKiB = 256 * 1024

func decode(s string) (Params, []byte, []byte, error) {
	bad := func() (Params, []byte, []byte, error) {
		return Params{}, nil, nil, errors.New("auth: malformed password hash")
	}
	parts := strings.Split(s, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" || parts[2] != fmt.Sprintf("v=%d", argon2.Version) {
		return bad()
	}
	var p Params
	if n, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.MemoryKiB, &p.Time, &p.Threads); err != nil || n != 3 ||
		p.Time < 1 || p.Threads < 1 || p.MemoryKiB < 8*uint32(p.Threads) || p.MemoryKiB > maxMemoryKiB || p.Time > 16 {
		return bad()
	}
	salt, err := b64.DecodeString(parts[4])
	if err != nil || len(salt) < 8 {
		return bad()
	}
	key, err := b64.DecodeString(parts[5])
	if err != nil || len(key) < 16 || len(key) > 64 {
		return bad()
	}
	return p, salt, key, nil
}
