package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/giacomomicoli/feedreader/internal/auth"
	"github.com/giacomomicoli/feedreader/internal/config"
	"github.com/giacomomicoli/feedreader/internal/store"
)

// Session cookies. A sign-in made over https (by the browser's own account:
// the Origin of the sign-in POST, never a forwarded header) gets the
// __Host- cookie, which browsers only accept with Secure, Path=/ and no
// Domain, and which a plain-http page cannot set or overwrite. Over plain
// http it gets the plain one. The __Host- cookie wins when both are sent.
const (
	sessionCookieSecure = "__Host-fr_session"
	sessionCookiePlain  = "fr_session"
	// maxTokenLen bounds a presented token before it is hashed: real ones
	// are 43 characters.
	maxTokenLen = 128
)

// sessionPolicy is the idle timeout and last-seen write interval of
// sessions.
var sessionPolicy = store.SessionPolicy{Idle: config.SessionIdle, Touch: config.SessionTouch}

// session is the signed-in user of a request.
type session struct {
	user  store.User
	token []byte // digest of the cookie's token
}

type sessionKey struct{}

func withSession(ctx context.Context, sess session) context.Context {
	return context.WithValue(ctx, sessionKey{}, sess)
}

func sessionOf(ctx context.Context) (session, bool) {
	sess, ok := ctx.Value(sessionKey{}).(session)
	return sess, ok
}

// userID returns the id of the signed-in user. Handlers of user data run
// only behind authenticate; without a session it is 0, which owns no
// rows, so a missing user can never read or change anyone's data.
func userID(ctx context.Context) int64 {
	sess, _ := sessionOf(ctx)
	return sess.user.ID
}

// us is the store as seen by the request's user: every read and write
// through it is limited to that user's rows.
func (s *server) us(ctx context.Context) store.UserStore {
	return s.store.ForUser(userID(ctx))
}

// isPublic reports whether a path is reached without signing in: the
// sign-in, setup, invite and sign-out forms and the static assets they use.
// Everything else needs a session (deny by default).
func isPublic(path string) bool {
	switch path {
	case "/login", "/logout", "/setup", "/invite", "/signup", "/favicon.ico":
		return true
	}
	return strings.HasPrefix(path, "/static/")
}

// authenticate puts the signed-in user in the request context, or sends
// the browser to sign in (or to the setup page while no account exists).
// It runs inside crossOrigin, so the sign-in and setup POSTs are protected
// from cross-site forgery like every other.
func (s *server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isPublic(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		unclaimed, err := s.unclaimed(r.Context())
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if unclaimed {
			s.redirect(w, r, "/setup")
			return
		}
		sess, ok, err := s.lookupSession(r)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if !ok {
			s.redirect(w, r, "/login")
			return
		}
		next.ServeHTTP(w, r.WithContext(withSession(r.Context(), sess)))
	})
}

// unclaimed reports whether the first account still waits for the setup
// flow. Once claimed it stays claimed for the life of the process (a reset
// takes the command line and a restart), so the answer is cached.
func (s *server) unclaimed(ctx context.Context) (bool, error) {
	if s.claimed.Load() {
		return false, nil
	}
	un, err := s.store.Unclaimed(ctx)
	if err != nil {
		return false, fmt.Errorf("check accounts: %w", err)
	}
	if !un {
		s.claimed.Store(true)
	}
	return un, nil
}

// presentedToken returns the session token the request carries, if any.
func presentedToken(r *http.Request) (string, bool) {
	for _, name := range []string{sessionCookieSecure, sessionCookiePlain} {
		if c, err := r.Cookie(name); err == nil && c.Value != "" && len(c.Value) <= maxTokenLen {
			return c.Value, true
		}
	}
	return "", false
}

// lookupSession returns the live session of the request's cookie.
func (s *server) lookupSession(r *http.Request) (session, bool, error) {
	tok, ok := presentedToken(r)
	if !ok {
		return session{}, false, nil
	}
	digest := auth.Digest(tok)
	u, err := s.store.SessionUser(r.Context(), digest, s.now(), sessionPolicy)
	if errors.Is(err, store.ErrNotFound) {
		return session{}, false, nil
	}
	if err != nil {
		return session{}, false, fmt.Errorf("session: %w", err)
	}
	return session{user: u, token: digest}, true, nil
}

// startSession signs u in: a new session row and cookie, never one the
// client brought (no session fixation). The session the request carried,
// if any, is ended.
func (s *server) startSession(w http.ResponseWriter, r *http.Request, u store.User) error {
	if old, ok := presentedToken(r); ok {
		if err := s.store.DeleteSession(r.Context(), auth.Digest(old)); err != nil {
			return err
		}
	}
	tok, digest, err := auth.NewToken()
	if err != nil {
		return err
	}
	now := s.now()
	if err := s.store.CreateSession(r.Context(), digest, u.ID, now, now.Add(config.SessionMaxAge),
		config.MaxSessionsPerUser); err != nil {
		return err
	}
	secure := strings.HasPrefix(r.Header.Get("Origin"), "https://")
	name := sessionCookiePlain
	if secure {
		name = sessionCookieSecure
	}
	http.SetCookie(w, &http.Cookie{Name: name, Value: tok, Path: "/", MaxAge: int(config.SessionMaxAge / time.Second),
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode})
	return nil
}

// clearSessionCookies tells the browser to drop both session cookies.
func clearSessionCookies(w http.ResponseWriter) {
	for _, name := range []string{sessionCookieSecure, sessionCookiePlain} {
		http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: "/", MaxAge: -1, HttpOnly: true,
			Secure: name == sessionCookieSecure, SameSite: http.SameSiteLaxMode})
	}
}

// authView is what the "auth-layout" template receives.
type authView struct {
	Title, Heading, Intro string
	Action, Button        string
	Username              string
	Error                 string
	// Token asks for the setup or invite token, labelled TokenLabel.
	Token      bool
	TokenLabel string
	// NewAccount asks for a new password, twice, with the rules shown.
	NewAccount bool
	// Closed shows Error instead of the form.
	Closed bool
	// SignupLink offers open sign-up under the sign-in form.
	SignupLink bool
}

func (s *server) renderAuth(w http.ResponseWriter, r *http.Request, status int, v authView) {
	var buf bytes.Buffer
	if err := s.tmpl.base.ExecuteTemplate(&buf, "auth-layout", v); err != nil {
		s.fail(w, r, fmt.Errorf("render auth page: %w", err))
		return
	}
	writeHTML(w, status, &buf)
}

func loginView(username, msg string) authView {
	return authView{Title: "Sign in", Heading: "Sign in", Action: "/login", Button: "Sign in",
		Username: username, Error: msg}
}

func (s *server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if unclaimed, err := s.unclaimed(r.Context()); err != nil {
		s.fail(w, r, err)
		return
	} else if unclaimed {
		s.redirect(w, r, "/setup")
		return
	}
	if _, ok, _ := s.lookupSession(r); ok {
		s.redirect(w, r, "/")
		return
	}
	v := loginView("", "")
	v.SignupLink = s.cfg.Signup == config.SignupOpen
	s.renderAuth(w, r, http.StatusOK, v)
}

// msgBusy answers an attempt that found every hashing slot taken, or a
// username's queue of attempts full; setBusyRetry goes with it.
const msgBusy = "The server is busy. Try again in a moment."

// setBusyRetry tells the client when to try a busy answer again (RFC 9110,
// section 10.2.3).
func setBusyRetry(w http.ResponseWriter) {
	w.Header().Set("Retry-After", strconv.Itoa(int(config.BusyRetryAfter/time.Second)))
}

func (s *server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if err := parseForm(r); err != nil {
		s.fail(w, r, err)
		return
	}
	ctx := r.Context()
	raw := r.PostForm.Get("username")
	pw := r.PostForm.Get("password")
	name, nameErr := auth.NormalizeUsername(raw)
	key := name
	if nameErr != nil {
		key = "" // every malformed name shares one budget
	}
	// Attempts for one name take turns and, after a few wrong passwords,
	// wait a little; the right password always gets in.
	done, err := s.throttle.Enter(ctx, key)
	if err != nil {
		if errors.Is(err, auth.ErrBusy) {
			setBusyRetry(w)
			s.renderAuth(w, r, http.StatusServiceUnavailable, loginView(name, msgBusy))
		}
		return // otherwise the client went away
	}
	verdict := auth.None
	defer func() { done(verdict) }()
	var u store.User
	if nameErr == nil && len(pw) <= config.PasswordMaxBytes {
		var err error
		if u, err = s.store.UserByName(ctx, name); err != nil && !errors.Is(err, store.ErrNotFound) {
			s.fail(w, r, fmt.Errorf("sign in: %w", err))
			return
		}
	}
	if len(pw) > config.PasswordMaxBytes {
		pw = pw[:config.PasswordMaxBytes]
	}
	// An unknown user is checked against a dummy hash: the answer takes
	// as long as for a real one.
	ok, rehash, err := s.hasher.Verify(ctx, u.PasswordHash, pw)
	if errors.Is(err, auth.ErrBusy) {
		setBusyRetry(w)
		s.renderAuth(w, r, http.StatusServiceUnavailable, loginView(name, msgBusy))
		return
	}
	if err != nil {
		s.fail(w, r, fmt.Errorf("sign in: %w", err))
		return
	}
	if !ok {
		verdict = auth.Wrong
		// A hash of the name, never the name: people type passwords into
		// the username field.
		s.log.Info("sign-in failed", "name_hash", nameHash(key))
		s.renderAuth(w, r, http.StatusUnauthorized, loginView(name, "Wrong username or password."))
		return
	}
	verdict = auth.Right
	if rehash {
		if h, err := s.hasher.Hash(ctx, pw); err == nil {
			if err := s.store.SetPassword(ctx, u.ID, h); err != nil {
				s.log.Warn("could not update the password hash", "user", u.ID, "err", err)
			}
		}
	}
	if err := s.startSession(w, r, u); err != nil {
		s.fail(w, r, fmt.Errorf("sign in: %w", err))
		return
	}
	s.log.Info("signed in", "user", u.ID)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if tok, ok := presentedToken(r); ok {
		if err := s.store.DeleteSession(r.Context(), auth.Digest(tok)); err != nil {
			s.fail(w, r, fmt.Errorf("sign out: %w", err))
			return
		}
	}
	clearSessionCookies(w)
	s.redirect(w, r, "/login")
}

// waitText renders a throttle wait in whole seconds or minutes.
func waitText(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%d seconds", int((d+time.Second-1)/time.Second))
	}
	return fmt.Sprintf("%d minutes", int((d+time.Minute-1)/time.Minute))
}

// nameHash is a short, stable stand-in for a username in logs.
func nameHash(name string) string {
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:4])
}

// newLoginThrottle returns the sign-in throttle with the config.Login*
// values; sleep nil sleeps for real (tests record the delays).
func newLoginThrottle(sleep func(context.Context, time.Duration) error) *auth.Throttle {
	return auth.NewThrottle(auth.ThrottleParams{Free: config.LoginFreeFailures, Step: config.LoginDelayStep,
		Cap: config.LoginDelayCap, MaxWaiting: config.LoginMaxWaiting, TurnWait: config.LoginTurnWait,
		TrackedNames: config.LoginTrackedNames, Sleep: sleep})
}
