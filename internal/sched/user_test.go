package sched

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/giacomomicoli/feedreader/internal/store"
)

// addUser adds a claimed user straight to the database and returns its id.
func addUser(t *testing.T, st testStore, name string) int64 {
	t.Helper()
	db, err := sql.Open("sqlite", st.(sqliteUser1).path)
	mustNoErr(t, err)
	defer db.Close()
	res, err := db.ExecContext(t.Context(), `INSERT INTO users (username, username_key, password_hash, is_admin, created_at)
		VALUES (?, ?, 'x', 0, 0)`, name, name)
	mustNoErr(t, err)
	id, err := res.LastInsertId()
	mustNoErr(t, err)
	return id
}

func TestRefreshAll_SchedulesOnlyTheUsersOwnFeeds(t *testing.T) {
	st := openStore(t)
	later := t0.Add(time.Hour)
	mine := addFeed(t, st, feedURL, later)
	other := addUser(t, st, "other")
	theirs, err := st.ForUser(other).CreateFeed(t.Context(), store.NewFeed{URL: "https://b.example/feed",
		Title: "B", Kind: store.KindRSS, NextFetchAt: later}, nil, 0)
	mustNoErr(t, err)
	s := newClockedScheduler(t, st, staticFetcher(nil, errors.New("unused")), newClock(t0))
	mustNoErr(t, s.RefreshAll(t.Context(), other))
	if got := getFeed(t, st, mine.ID); !got.NextFetchAt.Equal(later) {
		t.Errorf("user 1's feed next fetch = %s, want it untouched at %s", got.NextFetchAt, later)
	}
	if got, _ := st.FeedByID(t.Context(), theirs.ID); !got.NextFetchAt.Equal(t0) {
		t.Errorf("the user's own feed next fetch = %s, want now", got.NextFetchAt)
	}
}

func TestUserScopedCalls_AnotherUsersFeedIsNotFound(t *testing.T) {
	st := openStore(t)
	f := addFeed(t, st, feedURL, t0)
	other := addUser(t, st, "other")
	s := newClockedScheduler(t, st, staticFetcher(nil, errors.New("unused")), newClock(t0))
	for name, call := range map[string]func() error{
		"Refresh":    func() error { return s.Refresh(t.Context(), other, f.ID) },
		"Reschedule": func() error { return s.Reschedule(t.Context(), other, f.ID) },
		"SetMode": func() error {
			_, err := s.SetMode(t.Context(), other, f.ID, "videos")
			return err
		},
		"SetFeedTranscripts": func() error { return s.SetFeedTranscripts(t.Context(), other, f.ID, false) },
	} {
		if err := call(); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s of user 1's feed as another user: err = %v, want ErrNotFound", name, err)
		}
	}
	if got := getFeed(t, st, f.ID); got != f {
		t.Errorf("user 1's feed changed:\n got %+v\nwant %+v", got, f)
	}
}

// TestPreview_CacheIsPerUser: one user's preview never stands in for
// another's fetch, so no user learns what another just previewed.
func TestPreview_CacheIsPerUser(t *testing.T) {
	st := openStore(t)
	other := addUser(t, st, "other")
	fetcher := staticFetcher(ok(feedURL, atomDoc("Feed", itemsNewestFirst("e", 1, t0)...)), nil)
	s := newClockedScheduler(t, st, fetcher, newClock(t0))
	_, err := s.Preview(t.Context(), 1, feedURL)
	mustNoErr(t, err)
	_, err = s.Preview(t.Context(), 1, feedURL)
	mustNoErr(t, err)
	if n := fetcher.CallCount(); n != 1 {
		t.Fatalf("fetches after two previews by one user = %d, want 1", n)
	}
	_, err = s.Preview(t.Context(), other, feedURL)
	mustNoErr(t, err)
	if n := fetcher.CallCount(); n != 2 {
		t.Errorf("fetches after another user's preview = %d, want 2", n)
	}
	if _, err := s.Subscribe(t.Context(), other, Subscription{FeedURL: feedURL}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetFeedByURL(t.Context(), feedURL); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the other user's subscription shows up for user 1: err = %v", err)
	}
}
