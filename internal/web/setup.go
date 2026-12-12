package web

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/giacomomicoli/feedreader/internal/auth"
	"github.com/giacomomicoli/feedreader/internal/store"
)

func setupView(username, msg string) authView {
	return authView{Title: "Set up", Heading: "Create the administrator account",
		Intro:  "This account owns everything already on this server. The setup link is printed in the server's log at startup.",
		Action: "/setup", Button: "Create account", Username: username, Error: msg,
		Token: true, TokenLabel: "Setup code", NewAccount: true}
}

func (s *server) handleSetupPage(w http.ResponseWriter, r *http.Request) {
	unclaimed, err := s.unclaimed(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if !unclaimed {
		s.redirect(w, r, "/login")
		return
	}
	if s.setupDigest() == nil {
		v := setupView("", "Restart the server: it prints a setup link while no account exists.")
		v.Closed = true
		s.renderAuth(w, r, http.StatusServiceUnavailable, v)
		return
	}
	s.renderAuth(w, r, http.StatusOK, setupView("", ""))
}

func (s *server) handleSetup(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	unclaimed, err := s.unclaimed(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if !unclaimed {
		s.redirect(w, r, "/login")
		return
	}
	if err := parseForm(r); err != nil {
		s.fail(w, r, err)
		return
	}
	username := r.PostForm.Get("username")
	// Wrong codes are not throttled: a 256-bit code cannot be guessed, and
	// checking one costs a SHA-256, while a shared wait would let anyone
	// keep the owner from setting up. Nothing is hashed before it matches.
	digest := s.setupDigest()
	if digest == nil || !auth.SameToken(r.PostForm.Get("token"), digest) {
		s.log.Warn("setup attempt with a wrong code")
		s.renderAuth(w, r, http.StatusForbidden, setupView(username,
			"That setup code is not valid. Use the link printed in the server's log at its latest start."))
		return
	}
	name, pwHash, status, msg := s.newCredentials(r)
	if msg != "" {
		if status == http.StatusServiceUnavailable {
			setBusyRetry(w)
		}
		s.renderAuth(w, r, status, setupView(username, msg))
		return
	}
	u, err := s.store.ClaimFirstUser(ctx, name, pwHash)
	if errors.Is(err, store.ErrConflict) {
		// Either a concurrent request claimed the account, or another
		// account has this name (after -reset-admin, or with open
		// sign-up). In the second case the code stays valid.
		if un, uerr := s.store.Unclaimed(ctx); uerr == nil && un {
			s.renderAuth(w, r, http.StatusConflict, setupView(username, "That username is taken. Choose another."))
			return
		}
		s.redirect(w, r, "/login")
		return
	}
	if err != nil {
		s.fail(w, r, fmt.Errorf("setup: %w", err))
		return
	}
	s.claimed.Store(true)
	s.setup.Store(nil) // the code worked once; it never works again
	if err := s.startSession(w, r, u); err != nil {
		s.fail(w, r, fmt.Errorf("setup: %w", err))
		return
	}
	s.log.Info("administrator account created", "user", u.ID)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// setupDigest returns the digest of the setup code, nil once it is used.
func (s *server) setupDigest() []byte {
	if p := s.setup.Load(); p != nil {
		return *p
	}
	return nil
}

// newCredentials checks the username and the new password (typed twice)
// of a sign-up form and hashes the password. On a problem it returns the
// status and the message to show.
func (s *server) newCredentials(r *http.Request) (name, pwHash string, status int, msg string) {
	name, err := auth.NormalizeUsername(r.PostForm.Get("username"))
	if err != nil {
		return "", "", http.StatusUnprocessableEntity, "Username: " + err.Error()
	}
	pw := r.PostForm.Get("password")
	if err := auth.CheckPassword(pw); err != nil {
		return "", "", http.StatusUnprocessableEntity, "Password: " + err.Error()
	}
	if r.PostForm.Get("password2") != pw {
		return "", "", http.StatusUnprocessableEntity, "The two passwords differ."
	}
	pwHash, err = s.hasher.Hash(r.Context(), pw)
	if errors.Is(err, auth.ErrBusy) {
		return "", "", http.StatusServiceUnavailable, msgBusy
	}
	if err != nil {
		return "", "", http.StatusInternalServerError, "Something went wrong. Try again in a moment."
	}
	return name, pwHash, 0, ""
}
