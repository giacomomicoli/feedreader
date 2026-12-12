package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"testing"
	"time"
)

var (
	accT0  = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	policy = SessionPolicy{Idle: 7 * 24 * time.Hour, Touch: 5 * time.Minute}
)

func tokenHash(s string) []byte {
	h := sha256.Sum256([]byte(s))
	return h[:]
}

func claim(t *testing.T, s *testDB) User {
	t.Helper()
	u, err := s.ClaimFirstUser(t.Context(), "owner", "$argon2id$hash")
	if err != nil {
		t.Fatalf("ClaimFirstUser: %v", err)
	}
	return u
}

func TestClaimFirstUser_OnceOnly(t *testing.T) {
	s := openTest(t)
	ctx := t.Context()
	if un, err := s.Unclaimed(ctx); err != nil || !un {
		t.Fatalf("Unclaimed on a new database = %v, %v; want true", un, err)
	}
	if _, err := s.UserByName(ctx, "owner"); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unclaimed user is found by name: %v", err)
	}
	u := claim(t, s)
	if u.ID != 1 || u.Username != "owner" || !u.IsAdmin || u.PasswordHash == "" {
		t.Errorf("claimed user = %+v", u)
	}
	if un, _ := s.Unclaimed(ctx); un {
		t.Error("still unclaimed after the claim")
	}
	if _, err := s.ClaimFirstUser(ctx, "intruder", "$argon2id$other"); !errors.Is(err, ErrConflict) {
		t.Errorf("second claim: err = %v, want ErrConflict", err)
	}
	if got, _ := s.UserByID(ctx, 1); got.Username != "owner" || got.PasswordHash != "$argon2id$hash" {
		t.Errorf("the second claim changed user 1: %+v", got)
	}
}

func TestClaimFirstUser_ConcurrentClaimsOneWins(t *testing.T) {
	s := openTest(t)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		wg.Go(func() {
			_, err := s.ClaimFirstUser(context.Background(), "u"+string(rune('a'+i)), "$argon2id$x")
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	won := 0
	for err := range errs {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, ErrConflict):
			t.Errorf("claim: %v", err)
		}
	}
	if won != 1 {
		t.Errorf("%d claims succeeded, want 1", won)
	}
}

func TestSessions_LifetimeIdleAndCap(t *testing.T) {
	s := openTest(t)
	ctx := t.Context()
	u := claim(t, s)
	mustNo(t, s.CreateSession(ctx, tokenHash("a"), u.ID, accT0, accT0.Add(30*24*time.Hour), 2))
	if got, err := s.SessionUser(ctx, tokenHash("a"), accT0.Add(time.Hour), policy); err != nil || got.ID != u.ID {
		t.Fatalf("SessionUser = %+v, %v", got, err)
	}
	if _, err := s.SessionUser(ctx, tokenHash("b"), accT0, policy); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown token: err = %v", err)
	}
	// Idle: a week after the last request.
	if _, err := s.SessionUser(ctx, tokenHash("a"), accT0.Add(time.Hour+policy.Idle), policy); !errors.Is(err, ErrNotFound) {
		t.Errorf("idle session: err = %v, want ErrNotFound", err)
	}
	// Used every few days, it still ends at its expiry.
	mustNo(t, s.CreateSession(ctx, tokenHash("c"), u.ID, accT0, accT0.Add(10*24*time.Hour), 2))
	for d := 3; d < 10; d += 3 {
		if _, err := s.SessionUser(ctx, tokenHash("c"), accT0.Add(time.Duration(d)*24*time.Hour), policy); err != nil {
			t.Fatalf("day %d: %v", d, err)
		}
	}
	if _, err := s.SessionUser(ctx, tokenHash("c"), accT0.Add(10*24*time.Hour), policy); !errors.Is(err, ErrNotFound) {
		t.Errorf("expired session: err = %v, want ErrNotFound", err)
	}
	// The cap keeps the newest.
	for i, tok := range []string{"d", "e", "f"} {
		at := accT0.Add(time.Duration(i+1) * time.Minute)
		mustNo(t, s.CreateSession(ctx, tokenHash(tok), u.ID, at, at.Add(time.Hour), 2))
	}
	var n int
	mustNo(t, s.db.QueryRowContext(ctx, `SELECT count(*) FROM sessions WHERE user_id = ?`, u.ID).Scan(&n))
	if n != 2 {
		t.Errorf("sessions after the cap = %d, want 2", n)
	}
	if _, err := s.SessionUser(ctx, tokenHash("d"), accT0.Add(4*time.Minute), policy); !errors.Is(err, ErrNotFound) {
		t.Errorf("the oldest session survived the cap: %v", err)
	}
}

func TestSessions_DeleteOthersKeepsOne(t *testing.T) {
	s := openTest(t)
	ctx := t.Context()
	u := claim(t, s)
	for _, tok := range []string{"a", "b", "c"} {
		mustNo(t, s.CreateSession(ctx, tokenHash(tok), u.ID, accT0, accT0.Add(time.Hour), 10))
	}
	mustNo(t, s.DeleteOtherSessions(ctx, u.ID, tokenHash("b")))
	for tok, live := range map[string]bool{"a": false, "b": true, "c": false} {
		_, err := s.SessionUser(ctx, tokenHash(tok), accT0, policy)
		if (err == nil) != live {
			t.Errorf("session %s: err = %v, want live=%v", tok, err, live)
		}
	}
	mustNo(t, s.DeleteSession(ctx, tokenHash("b")))
	if _, err := s.SessionUser(ctx, tokenHash("b"), accT0, policy); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted session: err = %v", err)
	}
}

func TestUnclaimUser_EndsSessionsKeepsData(t *testing.T) {
	s := openTest(t)
	ctx := t.Context()
	u := claim(t, s)
	f := mustFeed(t, s, "https://a.example/feed")
	mustNo(t, s.CreateSession(ctx, tokenHash("a"), u.ID, accT0, accT0.Add(time.Hour), 10))
	mustNo(t, s.UnclaimUser(ctx, u.ID))
	if un, _ := s.Unclaimed(ctx); !un {
		t.Error("not unclaimed")
	}
	if _, err := s.SessionUser(ctx, tokenHash("a"), accT0, policy); !errors.Is(err, ErrNotFound) {
		t.Errorf("session survived: %v", err)
	}
	if _, err := s.GetFeed(ctx, f.ID); err != nil {
		t.Errorf("feed lost: %v", err)
	}
	claim(t, s)
}

func TestInvites_SingleUseExpiringAndCapped(t *testing.T) {
	s := openTest(t)
	ctx := t.Context()
	admin := claim(t, s)
	exp := accT0.Add(7 * 24 * time.Hour)
	if _, err := s.CreateInvite(ctx, tokenHash("i1"), admin.ID, accT0, exp, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateInvite(ctx, tokenHash("i2"), admin.ID, accT0, accT0.Add(time.Hour), 2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateInvite(ctx, tokenHash("i3"), admin.ID, accT0, exp, 2); !errors.Is(err, ErrLimit) {
		t.Errorf("third open invite: err = %v, want ErrLimit", err)
	}
	// Unknown token: not found, and the username is not even checked.
	if _, err := s.RedeemInvite(ctx, tokenHash("nope"), "owner", "$h", accT0, 10); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown invite with a taken name: err = %v, want ErrNotFound", err)
	}
	// Taken name: the invite stays usable.
	if _, err := s.RedeemInvite(ctx, tokenHash("i1"), "OWNER", "$h", accT0, 10); !errors.Is(err, ErrConflict) {
		t.Errorf("taken name: err = %v, want ErrConflict", err)
	}
	u, err := s.RedeemInvite(ctx, tokenHash("i1"), "bob", "$h", accT0, 10)
	if err != nil || u.Username != "bob" || u.IsAdmin {
		t.Fatalf("redeem = %+v, %v", u, err)
	}
	if _, err := s.RedeemInvite(ctx, tokenHash("i1"), "carol", "$h", accT0, 10); !errors.Is(err, ErrNotFound) {
		t.Errorf("spent invite: err = %v, want ErrNotFound", err)
	}
	if _, err := s.RedeemInvite(ctx, tokenHash("i2"), "carol", "$h", accT0.Add(time.Hour), 10); !errors.Is(err, ErrNotFound) {
		t.Errorf("expired invite: err = %v, want ErrNotFound", err)
	}
	invs, err := s.ListInvites(ctx)
	if err != nil || len(invs) != 2 || invs[1].UsedByName != "bob" || invs[1].UsedAt.IsZero() {
		t.Errorf("ListInvites = %+v, %v", invs, err)
	}
	// The user cap.
	mustNo(t, s.DeleteInvite(ctx, invs[0].ID))
	if _, err := s.CreateInvite(ctx, tokenHash("i4"), admin.ID, accT0, exp, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RedeemInvite(ctx, tokenHash("i4"), "dave", "$h", accT0, 2); !errors.Is(err, ErrLimit) {
		t.Errorf("redeem at the user cap: err = %v, want ErrLimit", err)
	}
}

func TestDeleteUser_RemovesEverythingTheyOwn(t *testing.T) {
	s := openTest(t)
	ctx := t.Context()
	admin := claim(t, s)
	mustNo(t, func() error {
		_, err := s.CreateInvite(ctx, tokenHash("i"), admin.ID, accT0, accT0.Add(time.Hour), 5)
		return err
	}())
	bob, err := s.RedeemInvite(ctx, tokenHash("i"), "bob", "$h", accT0, 10)
	mustNo(t, err)
	before := dumpDB(t, s)
	bs := s.ForUser(bob.ID)
	folder, err := bs.CreateFolder(ctx, "Bob's")
	mustNo(t, err)
	_, err = bs.CreateFeed(ctx, NewFeed{Kind: KindRSS, URL: "https://b.example/feed", Title: "B", FolderID: folder.ID,
		NextFetchAt: accT0}, []NewEntry{{GUID: "g", URL: "https://b.example/1", Title: "One", PublishedAt: accT0}}, 5)
	mustNo(t, err)
	mustNo(t, bs.SetTranscriptsSetting(ctx, true, accT0))
	mustNo(t, s.CreateSession(ctx, tokenHash("bs"), bob.ID, accT0, accT0.Add(time.Hour), 5))
	mustNo(t, s.DeleteUser(ctx, bob.ID))
	if after := dumpDB(t, s); after != before {
		t.Errorf("rows left after deleting the user:\n got %s\nwant %s", after, before)
	}
	var sessions int
	mustNo(t, s.db.QueryRowContext(ctx, `SELECT count(*) FROM sessions WHERE user_id = ?`, bob.ID).Scan(&sessions))
	if sessions != 0 {
		t.Errorf("%d sessions left", sessions)
	}
}

func mustNo(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func mustFeed(t *testing.T, s *testDB, url string) Feed {
	t.Helper()
	f, err := s.CreateFeed(t.Context(), NewFeed{Kind: KindRSS, URL: url, Title: "F", NextFetchAt: accT0}, nil, 5)
	mustNo(t, err)
	return f
}
