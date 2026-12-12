package web

import (
	"context"
	"net/http"

	"github.com/giacomomicoli/feedreader/internal/store"
)

type userKey struct{}

// withUserID returns ctx carrying the signed-in user's id.
func withUserID(ctx context.Context, id int64) context.Context {
	return context.WithValue(ctx, userKey{}, id)
}

// userID returns the id of the user the request acts for. Handlers run only
// behind the middleware that sets it; without one it is 0, which owns no
// rows, so a missing user can never read or change anyone's data.
func userID(ctx context.Context) int64 {
	id, _ := ctx.Value(userKey{}).(int64)
	return id
}

// us is the store as seen by the request's user: every read and write
// through it is limited to that user's rows.
func (s *server) us(ctx context.Context) store.UserStore {
	return s.store.ForUser(userID(ctx))
}

// asOwner makes every request act for user 1, the owner of all data until
// accounts exist.
func asOwner(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(withUserID(r.Context(), 1)))
	})
}
