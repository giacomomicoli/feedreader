package web

import (
	"net/http"
	"sync"
	"time"
)

// rateLimiter is a token bucket per user: burst requests at once, then one
// more every interval. It bounds how often one account can make the server
// fetch on demand (refreshes, the add flow), on top of the scheduler's
// global worker limit. Entries are per user id, so there are at most as
// many as accounts ever made; a full bucket is dropped when the map grows.
type rateLimiter struct {
	burst int
	every time.Duration

	mu      sync.Mutex
	buckets map[int64]*bucket
}

type bucket struct {
	tokens float64
	at     time.Time
}

// rateLimiterMaxIdle bounds the map: past it, full buckets are forgotten.
const rateLimiterMaxIdle = 1000

func newRateLimiter(burst int, every time.Duration) *rateLimiter {
	return &rateLimiter{burst: burst, every: every, buckets: map[int64]*bucket{}}
}

// take spends one request of user's bucket. It returns 0 when the request
// may go ahead, or how long until it may.
func (l *rateLimiter) take(user int64, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[user]
	if !ok {
		if len(l.buckets) >= rateLimiterMaxIdle {
			l.forgetFull(now)
		}
		b = &bucket{tokens: float64(l.burst), at: now}
		l.buckets[user] = b
	}
	l.refill(b, now)
	if b.tokens >= 1 {
		b.tokens--
		return 0
	}
	return time.Duration((1 - b.tokens) * float64(l.every))
}

func (l *rateLimiter) refill(b *bucket, now time.Time) {
	if now.After(b.at) {
		b.tokens = min(float64(l.burst), b.tokens+float64(now.Sub(b.at))/float64(l.every))
		b.at = now
	}
}

func (l *rateLimiter) forgetFull(now time.Time) {
	for id, b := range l.buckets {
		if l.refill(b, now); b.tokens >= float64(l.burst) {
			delete(l.buckets, id)
		}
	}
}

// limited spends one request of l for the signed-in user. Over the limit it
// answers with how long to wait and returns true: a 429 page, or for htmx
// the message in #notice with status 200. htmx must not swap a 429 (a
// reverse proxy's own would replace the card or grid it was aimed at), so
// the app's answer uses a status it does swap, retargeted like its errors.
func (s *server) limited(w http.ResponseWriter, r *http.Request, l *rateLimiter, what string) bool {
	wait := l.take(userID(r.Context()), s.now())
	if wait == 0 {
		return false
	}
	msg := "Too many " + what + " in a short time. Try again in " + waitText(wait) + "."
	status := http.StatusTooManyRequests
	if isHTMX(r) {
		status = http.StatusOK
	}
	s.writeError(w, r, status, msg)
	return true
}
