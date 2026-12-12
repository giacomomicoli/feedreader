package sched

import (
	"context"
	"strconv"
)

// userKey is the context key of the user an add-flow request acts for.
type userKey struct{}

// WithUser returns ctx carrying the user an add-flow request acts for. The
// add flow's caches (the preview fetches and the confirmed YouTube
// channels, see ResolveFetcher) are kept per user, so callers of the
// resolver pass the user this way; Preview and Subscribe take it as an
// argument. A request without one is cached under no user, which no
// Subscribe of a user ever reads.
func WithUser(ctx context.Context, userID int64) context.Context {
	return context.WithValue(ctx, userKey{}, userID)
}

// userOf returns the user WithUser stored in ctx, or 0.
func userOf(ctx context.Context) int64 {
	id, _ := ctx.Value(userKey{}).(int64)
	return id
}

// cacheKey is the preview cache key of url for the user of ctx.
func cacheKey(ctx context.Context, url string) string {
	return strconv.FormatInt(userOf(ctx), 10) + " " + url
}
