package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/giacomomicoli/feedreader/internal/auth"
	"github.com/giacomomicoli/feedreader/internal/config"
	"github.com/giacomomicoli/feedreader/internal/store"
)

// adminOnly answers 404 to anyone but an administrator, as for a page that
// does not exist.
func (s *server) adminOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if sess, ok := sessionOf(r.Context()); !ok || !sess.user.IsAdmin {
			s.handleNotFound(w, r)
			return
		}
		h(w, r)
	}
}

// usersView is the Users page.
type usersView struct {
	Users        []userRow
	Invites      []inviteRow
	NewLink      string // the invite link just made, shown once
	Error        string
	SignupClosed bool
	MaxOpen      int
	TTL          string
}

type userRow struct {
	ID       int64
	Username string
	Admin    bool
	Self     bool
	Created  string
}

type inviteRow struct {
	ID      int64
	Created string
	Status  string
	Open    bool
}

func (s *server) loadUsersView(r *http.Request) (usersView, error) {
	ctx := r.Context()
	v := usersView{SignupClosed: s.cfg.Signup == config.SignupClosed, MaxOpen: config.MaxOpenInvites,
		TTL: fmt.Sprintf("%d days", int(config.InviteTTL/(24*time.Hour)))}
	users, err := s.store.ListUsers(ctx)
	if err != nil {
		return v, err
	}
	me := userID(ctx)
	for _, u := range users {
		v.Users = append(v.Users, userRow{ID: u.ID, Username: u.Username, Admin: u.IsAdmin, Self: u.ID == me,
			Created: absTime(u.CreatedAt)})
	}
	invites, err := s.store.ListInvites(ctx)
	if err != nil {
		return v, err
	}
	now := s.now()
	for _, inv := range invites {
		row := inviteRow{ID: inv.ID, Created: absTime(inv.CreatedAt)}
		switch {
		case !inv.UsedAt.IsZero() && inv.UsedByName != "":
			row.Status = "Used by " + inv.UsedByName
		case !inv.UsedAt.IsZero():
			row.Status = "Used (account since deleted)"
		case !inv.ExpiresAt.After(now):
			row.Status = "Expired"
		default:
			row.Status, row.Open = "Open until "+absTime(inv.ExpiresAt), true
		}
		v.Invites = append(v.Invites, row)
	}
	return v, nil
}

func (s *server) renderUsers(w http.ResponseWriter, r *http.Request, status int, v usersView) {
	s.renderPage(w, r, status, "users", "Users", store.Scope{}, v)
}

func (s *server) handleUsers(w http.ResponseWriter, r *http.Request) {
	v, err := s.loadUsersView(r)
	if err != nil {
		s.fail(w, r, fmt.Errorf("users page: %w", err))
		return
	}
	sess, _ := sessionOf(r.Context())
	v.NewLink = s.newLinks.take(sess.token, s.now())
	s.renderUsers(w, r, http.StatusOK, v)
}

func (s *server) handleInviteCreate(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Signup == config.SignupClosed {
		s.fail(w, r, &httpError{status: http.StatusForbidden, msg: "Sign-up is closed on this server."})
		return
	}
	tok, digest, err := auth.NewToken()
	if err != nil {
		s.fail(w, r, err)
		return
	}
	now := s.now()
	_, createErr := s.store.CreateInvite(r.Context(), digest, userID(r.Context()), now, now.Add(config.InviteTTL),
		config.MaxOpenInvites)
	v, err := s.loadUsersView(r)
	if err != nil {
		s.fail(w, r, fmt.Errorf("users page: %w", err))
		return
	}
	switch {
	case errors.Is(createErr, store.ErrLimit):
		v.Error = fmt.Sprintf("There are already %d unused invite links: revoke one first.", config.MaxOpenInvites)
		s.renderUsers(w, r, http.StatusUnprocessableEntity, v)
		return
	case createErr != nil:
		s.fail(w, r, fmt.Errorf("create invite: %w", createErr))
		return
	}
	s.log.Info("invite created", "by", userID(r.Context()))
	sess, _ := sessionOf(r.Context())
	s.newLinks.put(sess.token, siteOrigin(r)+"/invite#"+tok, now)
	http.Redirect(w, r, "/users", http.StatusSeeOther)
}

// newLinkShownFor is how long a new invite link waits for the Users page
// that shows it, after the redirect that follows its creation.
const newLinkShownFor = 5 * time.Minute

// newLinks holds each session's invite link just made until the Users page
// shows it, once: creation is POST-redirect-GET (reloading makes no second
// invite), and the code never goes into a URL or a cookie.
type newLinks struct {
	mu    sync.Mutex
	links map[string]newLink // by session token digest
}

type newLink struct {
	url     string
	expires time.Time
}

func (n *newLinks) put(session []byte, link string, now time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.links == nil {
		n.links = map[string]newLink{}
	}
	for k, l := range n.links {
		if !l.expires.After(now) {
			delete(n.links, k)
		}
	}
	n.links[string(session)] = newLink{url: link, expires: now.Add(newLinkShownFor)}
}

// take returns the session's pending link, if any, and forgets it.
func (n *newLinks) take(session []byte, now time.Time) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	l, ok := n.links[string(session)]
	delete(n.links, string(session))
	if !ok || !l.expires.After(now) {
		return ""
	}
	return l.url
}

// siteOrigin is the scheme and host the browser reached this server at:
// the Origin of its POST when that names the same host (which the
// cross-origin check already requires), else plain http and the Host.
// Forwarded headers are never used.
func siteOrigin(r *http.Request) string {
	if o, err := url.Parse(r.Header.Get("Origin")); err == nil && (o.Scheme == "https" || o.Scheme == "http") &&
		strings.EqualFold(o.Host, r.Host) {
		return o.Scheme + "://" + o.Host
	}
	return "http://" + r.Host
}

func (s *server) handleInviteDelete(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.store.DeleteInvite(r.Context(), id); err != nil {
		s.fail(w, r, fmt.Errorf("delete invite: %w", err))
		return
	}
	s.redirect(w, r, "/users")
}

// userForDelete loads the user named by {id}, refusing the signed-in one.
func (s *server) userForDelete(r *http.Request) (store.User, error) {
	id, err := pathID(r, "id")
	if err != nil {
		return store.User{}, err
	}
	if id == userID(r.Context()) {
		return store.User{}, badRequest("You cannot delete your own account.")
	}
	return s.store.UserByID(r.Context(), id)
}

func (s *server) handleUserDeleteConfirm(w http.ResponseWriter, r *http.Request) {
	u, err := s.userForDelete(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	name := u.Username
	if name == "" {
		name = "this account"
	}
	s.renderPage(w, r, http.StatusOK, "confirm", "Delete user", store.Scope{}, confirmView{
		Heading: "Delete " + name + "?",
		Lines: []string{"This deletes the account and everything in it: sources, entries, folders, tags and digests.",
			"It cannot be undone."},
		Action: fmt.Sprintf("/users/%d/delete", u.ID), Button: "Delete user", CancelHref: "/users",
	})
}

func (s *server) handleUserDelete(w http.ResponseWriter, r *http.Request) {
	u, err := s.userForDelete(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.store.DeleteUser(r.Context(), u.ID); err != nil {
		s.fail(w, r, fmt.Errorf("delete user: %w", err))
		return
	}
	s.log.Info("user deleted", "user", u.ID, "by", userID(r.Context()))
	s.redirect(w, r, "/users")
}

// --- sign-up through an invite ---

func inviteView(username, msg string) authView {
	return authView{Title: "Create your account", Heading: "Create your account",
		Intro:  "You were invited to this feed reader. Your feeds and settings are your own.",
		Action: "/invite", Button: "Create account", Username: username, Error: msg,
		Token: true, TokenLabel: "Invite code", NewAccount: true}
}

func (s *server) signupClosed(w http.ResponseWriter, r *http.Request) bool {
	if s.cfg.Signup != config.SignupClosed {
		return false
	}
	v := inviteView("", "Sign-up is closed on this server.")
	v.Closed = true
	s.renderAuth(w, r, http.StatusForbidden, v)
	return true
}

func (s *server) handleInvitePage(w http.ResponseWriter, r *http.Request) {
	if s.signupClosed(w, r) {
		return
	}
	s.renderAuth(w, r, http.StatusOK, inviteView("", ""))
}

// msgBadInvite answers an unknown, used or expired invite code.
const msgBadInvite = "This invite link is not valid any more. Ask for a new one."

func (s *server) handleInvite(w http.ResponseWriter, r *http.Request) {
	if s.signupClosed(w, r) {
		return
	}
	if err := parseForm(r); err != nil {
		s.fail(w, r, err)
		return
	}
	ctx := r.Context()
	username := r.PostForm.Get("username")
	tok := r.PostForm.Get("token")
	if tok == "" || len(tok) > maxTokenLen {
		s.renderAuth(w, r, http.StatusForbidden, inviteView(username, msgBadInvite))
		return
	}
	digest := auth.Digest(tok)
	// Checked before hashing the password: a stranger without a live
	// invite gets no password hashed and learns nothing about usernames.
	live, err := s.store.InviteLive(ctx, digest, s.now())
	if err != nil {
		s.fail(w, r, fmt.Errorf("invite: %w", err))
		return
	}
	if !live {
		s.renderAuth(w, r, http.StatusForbidden, inviteView(username, msgBadInvite))
		return
	}
	name, pwHash, status, msg := s.newCredentials(r)
	if msg != "" {
		if status == http.StatusServiceUnavailable {
			setBusyRetry(w)
		}
		s.renderAuth(w, r, status, inviteView(username, msg))
		return
	}
	u, err := s.store.RedeemInvite(ctx, digest, name, pwHash, s.now(), config.MaxUsers)
	switch {
	case errors.Is(err, store.ErrNotFound):
		s.renderAuth(w, r, http.StatusForbidden, inviteView(username, msgBadInvite))
		return
	case errors.Is(err, store.ErrConflict):
		s.renderAuth(w, r, http.StatusConflict, inviteView(username, "That username is taken. Choose another."))
		return
	case errors.Is(err, store.ErrLimit):
		s.renderAuth(w, r, http.StatusForbidden, inviteView(username, "This server has no room for more accounts."))
		return
	case err != nil:
		s.fail(w, r, fmt.Errorf("invite: %w", err))
		return
	}
	if err := s.startSession(w, r, u); err != nil {
		s.fail(w, r, fmt.Errorf("invite: %w", err))
		return
	}
	s.log.Info("account created from an invite", "user", u.ID)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// --- account ---

type accountPageView struct {
	Username string
	Error    string
	Saved    string
}

func (s *server) renderAccount(w http.ResponseWriter, r *http.Request, status int, v accountPageView) {
	sess, _ := sessionOf(r.Context())
	v.Username = sess.user.Username
	s.renderPage(w, r, status, "account", "Account", store.Scope{}, v)
}

func (s *server) handleAccount(w http.ResponseWriter, r *http.Request) {
	s.renderAccount(w, r, http.StatusOK, accountPageView{})
}

func (s *server) handlePasswordChange(w http.ResponseWriter, r *http.Request) {
	if err := parseForm(r); err != nil {
		s.fail(w, r, err)
		return
	}
	ctx := r.Context()
	sess, _ := sessionOf(ctx)
	key := sess.user.Username
	done, err := s.throttle.Enter(ctx, key)
	if err != nil {
		if errors.Is(err, auth.ErrBusy) {
			setBusyRetry(w)
			s.renderAccount(w, r, http.StatusServiceUnavailable, accountPageView{Error: msgBusy})
		}
		return
	}
	verdict := auth.None
	defer func() { done(verdict) }()
	cur := r.PostForm.Get("current")
	if len(cur) > config.PasswordMaxBytes {
		cur = cur[:config.PasswordMaxBytes]
	}
	ok, _, err := s.hasher.Verify(ctx, sess.user.PasswordHash, cur)
	if errors.Is(err, auth.ErrBusy) {
		setBusyRetry(w)
		s.renderAccount(w, r, http.StatusServiceUnavailable, accountPageView{Error: msgBusy})
		return
	}
	if err != nil {
		s.fail(w, r, fmt.Errorf("change password: %w", err))
		return
	}
	if !ok {
		verdict = auth.Wrong
		s.renderAccount(w, r, http.StatusUnauthorized, accountPageView{Error: "The current password is wrong."})
		return
	}
	verdict = auth.Right
	pw := r.PostForm.Get("password")
	if err := auth.CheckPassword(pw); err != nil {
		s.renderAccount(w, r, http.StatusUnprocessableEntity, accountPageView{Error: "New password: " + err.Error()})
		return
	}
	if r.PostForm.Get("password2") != pw {
		s.renderAccount(w, r, http.StatusUnprocessableEntity, accountPageView{Error: "The two new passwords differ."})
		return
	}
	h, err := s.hasher.Hash(ctx, pw)
	if errors.Is(err, auth.ErrBusy) {
		setBusyRetry(w)
		s.renderAccount(w, r, http.StatusServiceUnavailable, accountPageView{Error: msgBusy})
		return
	}
	if err != nil {
		s.fail(w, r, fmt.Errorf("change password: %w", err))
		return
	}
	if err := s.store.SetPassword(ctx, sess.user.ID, h); err != nil {
		s.fail(w, r, fmt.Errorf("change password: %w", err))
		return
	}
	// Whoever knew the old password is signed out everywhere else.
	if err := s.store.DeleteOtherSessions(ctx, sess.user.ID, sess.token); err != nil {
		s.fail(w, r, fmt.Errorf("change password: %w", err))
		return
	}
	s.log.Info("password changed", "user", sess.user.ID)
	s.renderAccount(w, r, http.StatusOK, accountPageView{Saved: "Password changed. Other sessions were signed out."})
}

// --- open sign-up ---

func signupView(username, msg string) authView {
	return authView{Title: "Create an account", Heading: "Create an account",
		Intro:  "Your feeds and settings are your own.",
		Action: "/signup", Button: "Create account", Username: username, Error: msg, NewAccount: true}
}

// signupOpen answers 404 unless FR_SIGNUP=open, as for a page that does
// not exist.
func (s *server) signupOpen(w http.ResponseWriter, r *http.Request) bool {
	if s.cfg.Signup == config.SignupOpen {
		return true
	}
	s.handleNotFound(w, r)
	return false
}

func (s *server) handleSignupPage(w http.ResponseWriter, r *http.Request) {
	if s.signupOpen(w, r) {
		s.renderAuth(w, r, http.StatusOK, signupView("", ""))
	}
}

func (s *server) handleSignup(w http.ResponseWriter, r *http.Request) {
	if !s.signupOpen(w, r) {
		return
	}
	if err := parseForm(r); err != nil {
		s.fail(w, r, err)
		return
	}
	username := r.PostForm.Get("username")
	name, pwHash, status, msg := s.newCredentials(r)
	if msg != "" {
		if status == http.StatusServiceUnavailable {
			setBusyRetry(w)
		}
		s.renderAuth(w, r, status, signupView(username, msg))
		return
	}
	u, err := s.store.CreateUser(r.Context(), name, pwHash, s.now(), config.MaxUsers)
	switch {
	case errors.Is(err, store.ErrConflict):
		s.renderAuth(w, r, http.StatusConflict, signupView(username, "That username is taken. Choose another."))
		return
	case errors.Is(err, store.ErrLimit):
		s.renderAuth(w, r, http.StatusForbidden, signupView(username, "This server has no room for more accounts."))
		return
	case err != nil:
		s.fail(w, r, fmt.Errorf("sign up: %w", err))
		return
	}
	if err := s.startSession(w, r, u); err != nil {
		s.fail(w, r, fmt.Errorf("sign up: %w", err))
		return
	}
	s.log.Info("account created by open sign-up", "user", u.ID)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
