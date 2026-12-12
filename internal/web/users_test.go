package web

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/giacomomicoli/feedreader/internal/config"
)

var inviteLinkRE = regexp.MustCompile(`value="(https?://[^"]+)/invite#([A-Za-z0-9_-]+)"`)

// createInvite makes an invite as the owner and returns the link's origin
// and code. The POST redirects to the Users page, which shows the link
// once (opts apply to both requests).
func createInvite(t *testing.T, e *testEnv, opts ...reqOpt) (origin, code string) {
	t.Helper()
	p := e.post("/users/invites", nil, opts...)
	wantStatus(t, p, http.StatusSeeOther)
	if loc := p.Header().Get("Location"); loc != "/users" {
		t.Fatalf("Location = %q, want /users", loc)
	}
	w := e.get("/users", opts...)
	wantStatus(t, w, http.StatusOK)
	wantContains(t, w.Body.String(), "expires in 7 days")
	m := inviteLinkRE.FindStringSubmatch(w.Body.String())
	if m == nil {
		t.Fatalf("no invite link in the page:\n%s", w.Body.String())
	}
	return m[1], m[2]
}

func inviteForm(code, username string) url.Values {
	return url.Values{"token": {code}, "username": {username}, "password": {testPassword}, "password2": {testPassword}}
}

func TestUsers_OnlyForAdministrators(t *testing.T) {
	e := newTestEnv(t)
	bob := e.addAccount(2, "bob", testPassword)
	bc := e.sessionCookie(bob.ID)
	for _, req := range []struct{ method, target string }{
		{"GET", "/users"}, {"POST", "/users/invites"}, {"GET", "/users/1/delete"}, {"POST", "/users/1/delete"},
	} {
		if w := e.do(req.method, req.target, url.Values{}, asUser(bc)); w.Code != http.StatusNotFound {
			t.Errorf("%s %s as a non-administrator: %d, want 404", req.method, req.target, w.Code)
		}
	}
	if invs, _ := e.st.ListInvites(context.Background()); len(invs) != 1 { // addAccount's own
		t.Errorf("invites = %+v", invs)
	}
	if u, _ := e.st.UserByID(context.Background(), 1); u.Username != testUsername {
		t.Error("user 1 changed")
	}
	home := e.get("/", asUser(bc)).Body.String()
	wantNotContains(t, home, `href="/users"`)
	wantContains(t, e.get("/").Body.String(), `href="/users"`, `href="/account"`)
}

func TestInvite_SignUpOnceWithALinkFromTheAdministrator(t *testing.T) {
	e := newTestEnv(t)
	origin, code := createInvite(t, e)
	if origin != "http://"+testHost {
		t.Errorf("link origin = %q", origin)
	}
	if o, _ := createInvite(t, e, withHeader("Origin", "https://"+testHost)); o != "https://"+testHost {
		t.Errorf("link origin over https = %q", o)
	}
	// The list of invites never shows a code again (only its digest is
	// stored: the store takes digests).
	wantNotContains(t, e.get("/users").Body.String(), code)

	page := e.get("/invite", anonymous)
	wantStatus(t, page, http.StatusOK)
	wantContains(t, page.Body.String(), `name="token"`)

	wantStatus(t, e.post("/invite", inviteForm("wrong", "carol"), anonymous), http.StatusForbidden)
	wantStatus(t, e.post("/invite", inviteForm(code, testUsername), anonymous), http.StatusConflict)
	w := e.post("/invite", inviteForm(code, "Carol"), anonymous)
	wantStatus(t, w, http.StatusSeeOther)
	c := cookieNamed(w, sessionCookiePlain)
	if c == nil {
		t.Fatal("no session after sign-up")
	}
	home := e.get("/", asUser(c))
	wantStatus(t, home, http.StatusOK)
	wantContains(t, home.Body.String(), "Signed in as <strong>carol</strong>")
	wantNotContains(t, home.Body.String(), `href="/users"`)
	wantStatus(t, e.post("/invite", inviteForm(code, "dave"), anonymous), http.StatusForbidden)
	wantContains(t, e.get("/users").Body.String(), "Used by carol")
}

// TestInvite_ReloadingTheUsersPageMakesNoInviteAndHidesTheLink: creation
// is POST-redirect-GET, so reloading makes no second invite; the link is
// shown once, to the session that made it only.
func TestInvite_ReloadingTheUsersPageMakesNoInviteAndHidesTheLink(t *testing.T) {
	e := newTestEnv(t)
	other := e.sessionCookie(e.owner.ID)
	wantStatus(t, e.post("/users/invites", nil), http.StatusSeeOther)
	wantNotContains(t, e.get("/users", asUser(other)).Body.String(), `id="invite-link"`)
	if m := inviteLinkRE.FindStringSubmatch(e.get("/users").Body.String()); m == nil {
		t.Fatal("the session that made the invite does not see its link")
	}
	wantNotContains(t, e.get("/users").Body.String(), `id="invite-link"`)
	if invs, _ := e.st.ListInvites(context.Background()); len(invs) != 1 {
		t.Errorf("invites = %d, want 1", len(invs))
	}
}

func TestInvite_ClosedSignupRefusesLinks(t *testing.T) {
	e := newTestEnv(t)
	_, code := createInvite(t, e)
	e.srv.cfg.Signup = config.SignupClosed
	wantStatus(t, e.get("/invite", anonymous), http.StatusForbidden)
	wantStatus(t, e.post("/invite", inviteForm(code, "carol"), anonymous), http.StatusForbidden)
	wantStatus(t, e.post("/users/invites", nil), http.StatusForbidden)
	wantContains(t, e.get("/users").Body.String(), "Sign-up is closed")
	if _, err := e.st.UserByName(context.Background(), "carol"); err == nil {
		t.Error("an account was created with sign-up closed")
	}
}

func TestUsers_DeleteAnotherUserAndEverythingTheyOwn(t *testing.T) {
	e := newTestEnv(t)
	wantStatus(t, e.post("/users/1/delete", nil), http.StatusBadRequest)
	wantStatus(t, e.get("/users/1/delete"), http.StatusBadRequest)
	bob := e.addAccount(2, "bob", testPassword)
	bc := e.sessionCookie(bob.ID)
	bs := e.st.ForUser(bob.ID)
	if _, err := bs.CreateFolder(context.Background(), "Bob's"); err != nil {
		t.Fatal(err)
	}
	wantContains(t, e.get(fmt.Sprintf("/users/%d/delete", bob.ID)).Body.String(), "Delete bob?")
	wantStatus(t, e.post(fmt.Sprintf("/users/%d/delete", bob.ID), nil), http.StatusSeeOther)
	if _, err := e.st.UserByID(context.Background(), bob.ID); err == nil {
		t.Error("bob still exists")
	}
	if folders, _ := bs.ListFolders(context.Background()); len(folders) != 0 {
		t.Errorf("bob's folders survived: %+v", folders)
	}
	wantStatus(t, e.get("/", asUser(bc)), http.StatusSeeOther)
}

func TestAccount_PasswordChangeSignsOutOtherSessions(t *testing.T) {
	e := newTestEnv(t)
	other := e.sessionCookie(e.owner.ID)
	form := func(cur, pw, pw2 string) url.Values {
		return url.Values{"current": {cur}, "password": {pw}, "password2": {pw2}}
	}
	const newPW = "a brand new password"
	wantStatus(t, e.get("/account"), http.StatusOK)
	wantStatus(t, e.post("/account/password", form("wrong password!", newPW, newPW)), http.StatusUnauthorized)
	wantStatus(t, e.post("/account/password", form(testPassword, newPW, newPW+"x")), http.StatusUnprocessableEntity)
	wantStatus(t, e.post("/account/password", form(testPassword, "short", "short")), http.StatusUnprocessableEntity)
	wantStatus(t, e.get("/", asUser(other)), http.StatusOK)
	w := e.post("/account/password", form(testPassword, newPW, newPW))
	wantStatus(t, w, http.StatusOK)
	wantContains(t, w.Body.String(), "Password changed")
	wantStatus(t, e.get("/"), http.StatusOK)
	wantStatus(t, e.get("/", asUser(other)), http.StatusSeeOther)
	wantStatus(t, login(e, testUsername, testPassword), http.StatusUnauthorized)
	wantStatus(t, login(e, testUsername, newPW), http.StatusSeeOther)
}

func TestCaps_FolderLimitIsExplained(t *testing.T) {
	e := newTestEnv(t)
	for i := range config.MaxFoldersPerUser {
		if _, err := e.st.CreateFolder(context.Background(), fmt.Sprintf("F%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	w := e.post("/folders", url.Values{"name": {"One more"}}, htmx)
	wantStatus(t, w, http.StatusUnprocessableEntity)
	wantContains(t, w.Body.String(), fmt.Sprintf("at most %d folders", config.MaxFoldersPerUser))
}

func TestSignup_OnlyWhenOpen(t *testing.T) {
	e := newTestEnv(t)
	form := url.Values{"username": {"erin"}, "password": {testPassword}, "password2": {testPassword}}
	wantStatus(t, e.get("/signup", anonymous), http.StatusNotFound)
	wantStatus(t, e.post("/signup", form, anonymous), http.StatusNotFound)
	wantNotContains(t, e.get("/login", anonymous).Body.String(), `href="/signup"`)

	e.srv.cfg.Signup = config.SignupOpen
	wantContains(t, e.get("/login", anonymous).Body.String(), `href="/signup"`)
	wantStatus(t, e.get("/signup", anonymous), http.StatusOK)
	wantStatus(t, e.post("/signup", url.Values{"username": {testUsername}, "password": {testPassword},
		"password2": {testPassword}}, anonymous), http.StatusConflict)
	w := e.post("/signup", form, anonymous)
	wantStatus(t, w, http.StatusSeeOther)
	c := cookieNamed(w, sessionCookiePlain)
	if c == nil {
		t.Fatal("no session after sign-up")
	}
	u, err := e.st.UserByName(context.Background(), "erin")
	if err != nil || u.IsAdmin {
		t.Errorf("signed-up user = %+v, %v; want a non-administrator", u, err)
	}
	wantStatus(t, e.get("/", asUser(c)), http.StatusOK)
	wantStatus(t, e.get("/users", asUser(c)), http.StatusNotFound)
	wantStatus(t, e.post("/signup", form, anonymous, withHeader("Sec-Fetch-Site", "cross-site")), http.StatusForbidden)
}

func TestAdd_PrivateAddressRefusalIsExplained(t *testing.T) {
	msg, ok := userFacing(fmt.Errorf("fetch: %w", fetchPrivateErr()), 1<<20)
	if !ok || !strings.Contains(msg, "private network") {
		t.Errorf("userFacing = %q, %v", msg, ok)
	}
}
