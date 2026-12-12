package web

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/giacomomicoli/feedreader/internal/auth"
	"github.com/giacomomicoli/feedreader/internal/config"
	"github.com/giacomomicoli/feedreader/internal/store"
)

func login(e *testEnv, username, password string, opts ...reqOpt) *httptest.ResponseRecorder {
	return e.post("/login", url.Values{"username": {username}, "password": {password}}, append([]reqOpt{anonymous}, opts...)...)
}

func cookieNamed(w *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func TestAuth_SignedOutRequestsGoToSignIn(t *testing.T) {
	e := newTestEnv(t)
	w := e.get("/", anonymous)
	wantStatus(t, w, http.StatusSeeOther)
	if loc := w.Header().Get("Location"); loc != "/login" {
		t.Errorf("Location = %q, want /login", loc)
	}
	w = e.get("/entries?scope=all", anonymous, htmx)
	if w.Header().Get("HX-Redirect") != "/login" {
		t.Errorf("htmx request: HX-Redirect = %q, want /login", w.Header().Get("HX-Redirect"))
	}
	w = e.post("/folders", url.Values{"name": {"Sneaky"}}, anonymous)
	wantStatus(t, w, http.StatusSeeOther)
	if folders, _ := e.st.ListFolders(context.Background()); len(folders) != 0 {
		t.Errorf("a signed-out POST created %+v", folders)
	}
	// A cookie that names no session is no session.
	w = e.get("/", asUser(&http.Cookie{Name: sessionCookiePlain, Value: "forged"}))
	wantStatus(t, w, http.StatusSeeOther)
	// The sign-in page and its assets are reachable.
	wantStatus(t, e.get("/login", anonymous), http.StatusOK)
	wantStatus(t, e.get(e.srv.static.url("app.css"), anonymous), http.StatusOK)
}

func TestAuth_SignInSetsAFreshHttpOnlySession(t *testing.T) {
	e := newTestEnv(t)
	w := login(e, "Owner", testPassword) // usernames are case-insensitive
	wantStatus(t, w, http.StatusSeeOther)
	c := cookieNamed(w, sessionCookiePlain)
	if c == nil || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Secure || c.Path != "/" ||
		c.MaxAge != int(config.SessionMaxAge.Seconds()) {
		t.Fatalf("session cookie = %+v", c)
	}
	wantStatus(t, e.get("/", asUser(c)), http.StatusOK)
	// Over https (the browser's Origin says so) the cookie is __Host- and
	// Secure.
	w = login(e, testUsername, testPassword, withHeader("Origin", "https://"+testHost))
	if c := cookieNamed(w, sessionCookieSecure); c == nil || !c.Secure || c.Domain != "" || c.Path != "/" {
		t.Errorf("https sign-in cookie = %+v", c)
	}
}

func TestAuth_SignInReplacesThePresentedSession(t *testing.T) {
	e := newTestEnv(t)
	old := e.sessionCookie(e.owner.ID)
	w := e.post("/login", url.Values{"username": {testUsername}, "password": {testPassword}}, asUser(old))
	wantStatus(t, w, http.StatusSeeOther)
	if c := cookieNamed(w, sessionCookiePlain); c == nil || c.Value == old.Value {
		t.Fatalf("new cookie = %+v, want a new token", c)
	}
	wantStatus(t, e.get("/", asUser(old)), http.StatusSeeOther)
}

func TestAuth_WrongPasswordIsGenericAndThrottled(t *testing.T) {
	e := newTestEnv(t)
	logs := e.captureLogs()
	for _, user := range []string{testUsername, "nobody"} {
		w := login(e, user, "wrong password!")
		wantStatus(t, w, http.StatusUnauthorized)
		wantContains(t, w.Body.String(), "Wrong username or password.")
		if cookieNamed(w, sessionCookiePlain) != nil {
			t.Errorf("%s: a failed sign-in set a cookie", user)
		}
	}
	if strings.Contains(logs.String(), "nobody") || strings.Contains(logs.String(), "wrong password") {
		t.Errorf("the log names the attempt:\n%s", logs)
	}
	// Wrong passwords slow the name down; they never stop the right one.
	for range config.LoginFreeFailures + 3 {
		wantStatus(t, login(e, testUsername, "wrong password!"), http.StatusUnauthorized)
	}
	if d := e.delays.last(); d == 0 || d > config.LoginDelayCap {
		t.Errorf("delay after many failures = %s, want between 0 and the cap", d)
	}
	wantStatus(t, login(e, testUsername, testPassword), http.StatusSeeOther)
	// Another username is not affected.
	wantStatus(t, login(e, "nobody2", "wrong password!"), http.StatusUnauthorized)
	if d := e.delays.last(); d != 0 {
		t.Errorf("another name waited %s", d)
	}
}

func TestAuth_SignInRehashesOldCosts(t *testing.T) {
	e := newTestEnv(t)
	e.srv.hasher = auth.NewHasher(auth.Params{Time: 2, MemoryKiB: 64, Threads: 1}, 2, config.HashWait)
	wantStatus(t, login(e, testUsername, testPassword), http.StatusSeeOther)
	u, _ := e.st.UserByID(context.Background(), 1)
	if !strings.Contains(u.PasswordHash, ",t=2,") {
		t.Errorf("hash after sign-in = %q, want the new costs", u.PasswordHash)
	}
}

func TestAuth_SignOutEndsTheSession(t *testing.T) {
	e := newTestEnv(t)
	c := e.sessionCookie(e.owner.ID)
	if w := e.get("/logout", asUser(c)); w.Code < 400 {
		t.Errorf("GET /logout: status %d, want an error (sign-out is POST only)", w.Code)
	}
	wantStatus(t, e.get("/", asUser(c)), http.StatusOK)
	w := e.post("/logout", nil, asUser(c))
	wantStatus(t, w, http.StatusSeeOther)
	for _, name := range []string{sessionCookiePlain, sessionCookieSecure} {
		if got := cookieNamed(w, name); got == nil || got.MaxAge >= 0 {
			t.Errorf("%s not cleared: %+v", name, got)
		}
	}
	wantStatus(t, e.get("/", asUser(c)), http.StatusSeeOther)
	// Cross-site sign-out (or sign-in) is refused like any other POST.
	wantStatus(t, e.post("/logout", nil, withHeader("Sec-Fetch-Site", "cross-site")), http.StatusForbidden)
	wantStatus(t, e.post("/login", url.Values{"username": {testUsername}, "password": {testPassword}},
		anonymous, withHeader("Sec-Fetch-Site", "cross-site")), http.StatusForbidden)
}

func TestAuth_PagesAreNotCached(t *testing.T) {
	e := newTestEnv(t)
	for _, target := range []string{"/", "/login"} {
		if cc := e.get(target, asUser(e.cookie)).Header().Get("Cache-Control"); target == "/login" {
			cc = e.get(target, anonymous).Header().Get("Cache-Control")
			if cc != "no-store" {
				t.Errorf("%s: Cache-Control = %q, want no-store", target, cc)
			}
		} else if cc != "no-store" {
			t.Errorf("%s: Cache-Control = %q, want no-store", target, cc)
		}
	}
}

func TestAuth_UnclaimedServerSendsEveryoneToSetup(t *testing.T) {
	e := newTestEnv(t)
	if err := e.st.UnclaimUser(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	e.srv.claimed.Store(false)
	for _, target := range []string{"/", "/login"} {
		w := e.get(target, anonymous)
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/setup" {
			t.Errorf("%s: %d → %q, want 303 → /setup", target, w.Code, w.Header().Get("Location"))
		}
	}
}

// TestAuth_UsersSeeOnlyTheirOwnData: another user's ids answer 404, exactly
// like ids that do not exist, and change nothing.
func TestAuth_UsersSeeOnlyTheirOwnData(t *testing.T) {
	e := newTestEnv(t)
	folder := e.addFolder("Private folder")
	feed := e.addFeed(store.KindRSS, "private", "Private feed", folder.ID, makeEntries("p", 2))
	entry := e.entries(feed.ID)[0]
	bob := e.addAccount(2, "bob", "another long password")
	bc := e.sessionCookie(bob.ID)

	home := e.get("/", asUser(bc))
	wantStatus(t, home, http.StatusOK)
	wantNotContains(t, home.Body.String(), "Private feed", "Private folder", entry.Title)

	before := e.st.dump(t)
	for _, req := range []struct{ method, target string }{
		{"GET", fmt.Sprintf("/feeds/%d", feed.ID)},
		{"GET", fmt.Sprintf("/entries/%d", entry.ID)},
		{"GET", fmt.Sprintf("/?scope=feed&id=%d", feed.ID)},
		{"GET", fmt.Sprintf("/?scope=folder&id=%d", folder.ID)},
		{"POST", fmt.Sprintf("/feeds/%d/rename", feed.ID)},
		{"POST", fmt.Sprintf("/feeds/%d/unsubscribe", feed.ID)},
		{"POST", fmt.Sprintf("/folders/%d/delete", folder.ID)},
		{"POST", fmt.Sprintf("/entries/%d/read", entry.ID)},
		{"POST", fmt.Sprintf("/entries/%d/favourite", entry.ID)},
		{"POST", fmt.Sprintf("/entries/%d/tags", entry.ID)},
	} {
		w := e.do(req.method, req.target, url.Values{"title": {"Taken"}, "tag": {"x"}}, asUser(bc))
		if w.Code != http.StatusNotFound {
			t.Errorf("%s %s as another user: status %d, want 404", req.method, req.target, w.Code)
		}
	}
	if after := e.st.dump(t); after != before {
		t.Errorf("another user's requests changed user 1's data:\n got %s\nwant %s", after, before)
	}
	// Bob's mark-all-read does not reach user 1's entries.
	wantStatus(t, e.post("/mark-read", url.Values{"scope": {"all"}, "up_to": {"999999"}}, asUser(bc)), http.StatusSeeOther)
	if after := e.st.dump(t); after != before {
		t.Error("another user's mark-all-read changed user 1's entries")
	}
}

// unclaimedEnv is a test server whose first account still waits for the
// setup flow, with setup code token.
func unclaimedEnv(t *testing.T) (e *testEnv, token string) {
	t.Helper()
	e = newTestEnv(t)
	if err := e.st.UnclaimUser(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	e.srv.claimed.Store(false)
	token, digest, _ := auth.NewToken()
	e.srv.setup.Store(&digest)
	return e, token
}

func setupForm(token, username, pw, pw2 string) url.Values {
	return url.Values{"token": {token}, "username": {username}, "password": {pw}, "password2": {pw2}}
}

func TestSetup_CreatesTheAdministratorOnce(t *testing.T) {
	e, token := unclaimedEnv(t)
	page := e.get("/setup", anonymous)
	wantStatus(t, page, http.StatusOK)
	wantContains(t, page.Body.String(), `name="token"`, e.srv.static.url("token.js"))
	wantNotContains(t, page.Body.String(), token)

	for name, c := range map[string]struct {
		form   url.Values
		status int
	}{
		"wrong code":     {setupForm("not-the-code", "admin", testPassword, testPassword), http.StatusForbidden},
		"no code":        {setupForm("", "admin", testPassword, testPassword), http.StatusForbidden},
		"bad username":   {setupForm(token, "ad min", testPassword, testPassword), http.StatusUnprocessableEntity},
		"short password": {setupForm(token, "admin", "short", "short"), http.StatusUnprocessableEntity},
		"mismatch":       {setupForm(token, "admin", testPassword, testPassword+"!"), http.StatusUnprocessableEntity},
	} {
		w := e.post("/setup", c.form, anonymous)
		if w.Code != c.status || cookieNamed(w, sessionCookiePlain) != nil {
			t.Errorf("%s: status %d (cookie %v), want %d and no session", name, w.Code, cookieNamed(w, sessionCookiePlain), c.status)
		}
	}
	if un, _ := e.st.Unclaimed(context.Background()); !un {
		t.Fatal("a refused setup claimed the account")
	}

	w := e.post("/setup", setupForm(token, "Admin", testPassword, testPassword), anonymous)
	wantStatus(t, w, http.StatusSeeOther)
	c := cookieNamed(w, sessionCookiePlain)
	if c == nil {
		t.Fatal("no session after setup")
	}
	u, _ := e.st.UserByID(context.Background(), 1)
	if u.Username != "admin" || !u.IsAdmin {
		t.Errorf("user 1 after setup = %+v", u)
	}
	wantStatus(t, e.get("/", asUser(c)), http.StatusOK)
	// The code is spent: the same form again only leads to sign-in.
	w = e.post("/setup", setupForm(token, "intruder", testPassword, testPassword), anonymous)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" || cookieNamed(w, sessionCookiePlain) != nil {
		t.Errorf("setup after the claim: %d → %q", w.Code, w.Header().Get("Location"))
	}
	if w := e.get("/setup", anonymous); w.Header().Get("Location") != "/login" {
		t.Errorf("setup page after the claim: %d → %q", w.Code, w.Header().Get("Location"))
	}
	wantStatus(t, login(e, "admin", testPassword), http.StatusSeeOther)
}

// TestSetup_WrongCodesDoNotBlockTheRightOne: no wait builds up, so nobody
// can keep the owner from setting up by sending wrong codes.
func TestSetup_WrongCodesDoNotBlockTheRightOne(t *testing.T) {
	e, token := unclaimedEnv(t)
	for range 3 * config.LoginFreeFailures {
		e.post("/setup", setupForm("guess", "admin", testPassword, testPassword), anonymous)
	}
	wantStatus(t, e.post("/setup", setupForm(token, "admin", testPassword, testPassword), anonymous), http.StatusSeeOther)
}

// TestSetup_TakenUsernameIsExplainedAndTheCodeStaysValid: after
// -reset-admin (or with open sign-up before setup) another account can
// already have the chosen name. Setup says so, and the code still works
// with another name.
func TestSetup_TakenUsernameIsExplainedAndTheCodeStaysValid(t *testing.T) {
	e, token := unclaimedEnv(t)
	e.addAccount(2, "bob", testPassword)
	w := e.post("/setup", setupForm(token, "Bob", testPassword, testPassword), anonymous)
	wantStatus(t, w, http.StatusConflict)
	wantContains(t, w.Body.String(), "That username is taken")
	if cookieNamed(w, sessionCookiePlain) != nil {
		t.Error("a refused setup started a session")
	}
	wantStatus(t, e.post("/setup", setupForm(token, "admin", testPassword, testPassword), anonymous), http.StatusSeeOther)
	if u, _ := e.st.UserByID(context.Background(), 1); u.Username != "admin" {
		t.Errorf("user 1 = %+v", u)
	}
}

func TestSetup_WithoutACodeAsksForARestart(t *testing.T) {
	e, _ := unclaimedEnv(t)
	e.srv.setup.Store(nil)
	w := e.get("/setup", anonymous)
	wantStatus(t, w, http.StatusServiceUnavailable)
	wantContains(t, w.Body.String(), "Restart the server")
	wantStatus(t, e.post("/setup", setupForm("", "admin", testPassword, testPassword), anonymous), http.StatusForbidden)
}

// TestAuth_NoUsernameLockout is the review's repro: wrong passwords for a
// username, then a burst of them at once, then the right one. The right
// password signs in after at most config.LoginDelayCap; the burst ran no
// two password checks for the name at once (the throttle's own test), and
// its overflow is refused as busy without a check.
func TestAuth_NoUsernameLockout(t *testing.T) {
	e := newTestEnv(t)
	bob := e.addAccount(2, "bob", testPassword)
	for range 7 {
		wantStatus(t, login(e, "bob", "wrong password!"), http.StatusUnauthorized)
	}
	var wg sync.WaitGroup
	var other atomic.Int32
	start := make(chan struct{})
	for range 40 {
		wg.Go(func() {
			<-start
			switch login(e, "bob", "wrong password!").Code {
			case http.StatusUnauthorized, http.StatusServiceUnavailable:
			default:
				other.Add(1)
			}
		})
	}
	close(start)
	wg.Wait()
	if other.Load() != 0 {
		t.Errorf("%d burst answers were neither 401 nor 503", other.Load())
	}
	w := login(e, "bob", testPassword)
	wantStatus(t, w, http.StatusSeeOther)
	if cookieNamed(w, sessionCookiePlain) == nil {
		t.Fatal("no session for the right password")
	}
	if d := e.delays.last(); d > config.LoginDelayCap {
		t.Errorf("the right password waited %s, more than the cap %s", d, config.LoginDelayCap)
	}
	for _, d := range e.delays.all() {
		if d > config.LoginDelayCap {
			t.Fatalf("an attempt waited %s, more than the cap", d)
		}
	}
	// The same holds for the Account page's current-password check.
	bc := e.sessionCookie(bob.ID)
	form := url.Values{"current": {"wrong password!"}, "password": {"a brand new password"}, "password2": {"a brand new password"}}
	for range 9 {
		wantStatus(t, e.post("/account/password", form, asUser(bc)), http.StatusUnauthorized)
	}
	form.Set("current", testPassword)
	wantStatus(t, e.post("/account/password", form, asUser(bc)), http.StatusOK)
	if d := e.delays.last(); d == 0 || d > config.LoginDelayCap {
		t.Errorf("password change waited %s, want a delay up to the cap", d)
	}
}

// TestBusyAnswersSayWhenToRetry: every "busy, try again" answer carries a
// Retry-After of config.BusyRetryAfter; the setup page that needs a
// restart does not.
func TestBusyAnswersSayWhenToRetry(t *testing.T) {
	want := strconv.Itoa(int(config.BusyRetryAfter / time.Second))
	check := func(name string, w *httptest.ResponseRecorder) {
		t.Helper()
		wantStatus(t, w, http.StatusServiceUnavailable)
		wantContains(t, w.Body.String(), msgBusy)
		if got := w.Header().Get("Retry-After"); got != want {
			t.Errorf("%s: Retry-After = %q, want %q", name, got, want)
		}
	}
	noSlot := auth.NewHasher(testHashParams, 0, time.Millisecond) // every hash is refused

	e := newTestEnv(t)
	e.srv.hasher = noSlot
	check("sign-in", login(e, testUsername, testPassword))
	check("password change", e.post("/account/password", url.Values{"current": {testPassword},
		"password": {"a brand new password"}, "password2": {"a brand new password"}}))
	e.srv.cfg.Signup = config.SignupOpen
	check("sign-up", e.post("/signup", url.Values{"username": {"erin"}, "password": {testPassword},
		"password2": {testPassword}}, anonymous))

	// An attempt whose turn does not come in time is busy too: the first
	// attempt holds the name's turn (its delay blocks) while another tries.
	e2 := newTestEnv(t)
	entered, block := make(chan struct{}), make(chan struct{})
	e2.srv.throttle = auth.NewThrottle(auth.ThrottleParams{Free: 0, Step: time.Second, Cap: time.Second,
		MaxWaiting: config.LoginMaxWaiting, TurnWait: time.Millisecond, TrackedNames: 10,
		Sleep: func(context.Context, time.Duration) error {
			entered <- struct{}{}
			<-block
			return nil
		}})
	done := make(chan struct{})
	go func() { defer close(done); login(e2, testUsername, "wrong password!") }()
	<-entered
	check("turn not in time", login(e2, testUsername, testPassword))
	close(block)
	<-done

	u, token := unclaimedEnv(t)
	u.srv.hasher = noSlot
	check("setup", u.post("/setup", setupForm(token, "admin", testPassword, testPassword), anonymous))
	u.srv.setup.Store(nil)
	if w := u.get("/setup", anonymous); w.Header().Get("Retry-After") != "" {
		t.Errorf("setup without a code: Retry-After = %q, want none", w.Header().Get("Retry-After"))
	}
}
