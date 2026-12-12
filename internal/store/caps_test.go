package store

import (
	"errors"
	"fmt"
	"testing"

	"github.com/giacomomicoli/feedreader/internal/config"
)

// TestCaps_PerUserLimits: each user may create up to the cap of feeds,
// folders, digests and tags, then ErrLimit; another user is unaffected.
func TestCaps_PerUserLimits(t *testing.T) {
	s := openTest(t)
	ctx := t.Context()
	const other = 2
	addTestUser(t, s, other, "other")
	entry := func(us UserStore, n int) int64 {
		f, err := us.CreateFeed(ctx, NewFeed{Kind: KindRSS, URL: fmt.Sprintf("https://e.example/%d", n), Title: "E",
			NextFetchAt: accT0}, []NewEntry{{GUID: "g", URL: "https://e.example/x", Title: "X", PublishedAt: accT0}}, 5)
		mustNo(t, err)
		p, err := us.ListEntries(ctx, ListQuery{Scope: Scope{Kind: ScopeFeed, ID: f.ID}, Limit: 1})
		mustNo(t, err)
		return p.Entries[0].ID
	}
	e1 := entry(s, 0)

	for i := 1; i < config.MaxFeedsPerUser; i++ {
		mustFeed(t, s, fmt.Sprintf("https://a.example/%d", i))
	}
	if _, err := s.CreateFeed(ctx, NewFeed{Kind: KindRSS, URL: "https://a.example/over", NextFetchAt: accT0}, nil, 5); !errors.Is(err, ErrLimit) {
		t.Errorf("feed over the cap: err = %v, want ErrLimit", err)
	}
	for i := range config.MaxFoldersPerUser {
		_, err := s.CreateFolder(ctx, fmt.Sprintf("F%d", i))
		mustNo(t, err)
	}
	if _, err := s.CreateFolder(ctx, "over"); !errors.Is(err, ErrLimit) {
		t.Errorf("folder over the cap: err = %v, want ErrLimit", err)
	}
	for i := range config.MaxDigestsPerUser {
		_, err := s.CreateDigest(ctx, fmt.Sprintf("D%d", i))
		mustNo(t, err)
	}
	if _, err := s.CreateDigest(ctx, "over"); !errors.Is(err, ErrLimit) {
		t.Errorf("digest over the cap: err = %v, want ErrLimit", err)
	}
	for i := range config.MaxTagsPerUser {
		_, err := s.AddEntryTag(ctx, e1, fmt.Sprintf("t%d", i))
		mustNo(t, err)
	}
	if _, err := s.AddEntryTag(ctx, e1, "over"); !errors.Is(err, ErrLimit) {
		t.Errorf("tag over the cap: err = %v, want ErrLimit", err)
	}
	if _, err := s.AddEntryTag(ctx, e1, "T0"); err != nil {
		t.Errorf("an existing tag at the cap: %v", err)
	}

	os := s.ForUser(other)
	e2 := entry(os, 1)
	if _, err := os.CreateFolder(ctx, "over"); err != nil {
		t.Errorf("another user's folder: %v", err)
	}
	if _, err := os.CreateDigest(ctx, "over"); err != nil {
		t.Errorf("another user's digest: %v", err)
	}
	if _, err := os.AddEntryTag(ctx, e2, "over"); err != nil {
		t.Errorf("another user's tag: %v", err)
	}
}
