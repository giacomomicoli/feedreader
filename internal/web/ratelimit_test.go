package web

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/giacomomicoli/feedreader/internal/config"
	"github.com/giacomomicoli/feedreader/internal/store"
)

func TestRateLimiter(t *testing.T) {
	l := newRateLimiter(3, time.Minute)
	t0 := time.Unix(1_000_000, 0)
	for i := range 3 {
		if d := l.take(1, t0); d != 0 {
			t.Fatalf("take %d: wait %s", i+1, d)
		}
	}
	if d := l.take(1, t0); d != time.Minute {
		t.Errorf("over the burst: wait %s, want 1m", d)
	}
	if d := l.take(2, t0); d != 0 {
		t.Errorf("another user waits %s", d)
	}
	if d := l.take(1, t0.Add(30*time.Second)); d != 30*time.Second {
		t.Errorf("half way: wait %s, want 30s", d)
	}
	if d := l.take(1, t0.Add(time.Minute)); d != 0 {
		t.Errorf("after a minute: wait %s, want 0", d)
	}
	if d := l.take(1, t0.Add(time.Minute)); d == 0 {
		t.Error("one token came back, two were taken")
	}
	// Idle long enough, the bucket is full again, never fuller.
	t1 := t0.Add(time.Hour)
	for range 3 {
		l.take(1, t1)
	}
	if d := l.take(1, t1); d == 0 {
		t.Error("the bucket held more than its burst")
	}
}

// TestLimits_RefreshAndAddChecks: each user gets a burst of refreshes and
// of add-flow checks, then one every interval from internal/config; past
// that the answer is 429 with a message, and no fetch is asked for.
func TestLimits_RefreshAndAddChecks(t *testing.T) {
	e := newTestEnv(t)
	t0 := time.Now()
	e.srv.now = func() time.Time { return t0 }
	for range config.RefreshAllBurst {
		wantStatus(t, e.post("/refresh", url.Values{"scope": {"all"}}), http.StatusSeeOther)
	}
	wantStatus(t, e.post("/refresh", url.Values{"scope": {"all"}}), http.StatusTooManyRequests)
	// For htmx the message goes to #notice with a status htmx swaps (it
	// never swaps a 429, which could be a proxy's).
	w := e.post("/refresh", url.Values{"scope": {"all"}}, htmx)
	wantStatus(t, w, http.StatusOK)
	wantContains(t, w.Body.String(), "Try again in")
	if w.Header().Get("HX-Retarget") != "#notice" {
		t.Errorf("HX-Retarget = %q", w.Header().Get("HX-Retarget"))
	}
	// Another user is not affected.
	bob := e.addAccount(2, "bob", testPassword)
	wantStatus(t, e.post("/refresh", url.Values{"scope": {"all"}}, asUser(e.sessionCookie(bob.ID))), http.StatusSeeOther)
	// The interval later, one more.
	e.srv.now = func() time.Time { return t0.Add(config.RefreshAllEvery) }
	wantStatus(t, e.post("/refresh", url.Values{"scope": {"all"}}), http.StatusSeeOther)

	f := e.addFeed(store.KindRSS, "limited", "Limited", 0, nil)
	feedForm := url.Values{"scope": {"feed"}, "id": {idStr(f.ID)}}
	for range config.RefreshFeedBurst {
		wantStatus(t, e.post("/refresh", feedForm), http.StatusSeeOther)
	}
	wantStatus(t, e.post("/refresh", feedForm), http.StatusTooManyRequests)

	for i := range config.AddChecksBurst {
		w := e.post("/add/resolve", url.Values{"url": {fmt.Sprintf("https://site%d.example/", i)}})
		if w.Code == http.StatusTooManyRequests {
			t.Fatalf("add check %d refused", i+1)
		}
	}
	wantStatus(t, e.post("/add/resolve", url.Values{"url": {"https://one-more.example/"}}), http.StatusTooManyRequests)
	wantStatus(t, e.post("/add/preview", url.Values{"feed_url": {"https://one-more.example/rss"}}), http.StatusTooManyRequests)
	wantStatus(t, e.post("/add/subscribe", url.Values{"feed_url": {"https://one-more.example/rss"}}), http.StatusTooManyRequests)
}
