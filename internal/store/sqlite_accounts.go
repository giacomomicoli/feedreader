package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// firstUserID is the account the migration creates unclaimed and gives
// every row that existed before accounts did.
const firstUserID = 1

const userCols = `id, COALESCE(username, ''), COALESCE(password_hash, ''), is_admin, created_at`

func scanUser(sc interface{ Scan(...any) error }) (User, error) {
	var u User
	var created int64
	if err := sc.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.IsAdmin, &created); err != nil {
		return User{}, classify(err)
	}
	u.CreatedAt = timeFromUnix(created)
	return u, nil
}

func (s *SQLite) Unclaimed(ctx context.Context) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM users WHERE id = ? AND password_hash IS NULL`, firstUserID).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("store: unclaimed: %w", err)
	}
	return n == 1, nil
}

func (s *SQLite) ClaimFirstUser(ctx context.Context, username, passwordHash string) (User, error) {
	if username == "" || passwordHash == "" {
		return User{}, fmt.Errorf("store: claim first user: %w", ErrInvalid)
	}
	// One statement: of two concurrent claims only one finds the row
	// unclaimed.
	res, err := s.db.ExecContext(ctx, `UPDATE users SET username = ?, username_key = ?, password_hash = ?
		WHERE id = ? AND password_hash IS NULL`, username, foldName(username), passwordHash, firstUserID)
	if err != nil {
		return User{}, fmt.Errorf("store: claim first user: %w", classify(err))
	}
	if n, err := res.RowsAffected(); err != nil {
		return User{}, fmt.Errorf("store: claim first user: %w", err)
	} else if n != 1 {
		return User{}, fmt.Errorf("store: claim first user: %w", ErrConflict)
	}
	return s.UserByID(ctx, firstUserID)
}

func (s *SQLite) UserByName(ctx context.Context, username string) (User, error) {
	u, err := scanUser(s.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users
		WHERE username_key = ? AND password_hash IS NOT NULL`, foldName(username)))
	if err != nil {
		return User{}, fmt.Errorf("store: user by name: %w", err)
	}
	return u, nil
}

func (s *SQLite) UserByID(ctx context.Context, id int64) (User, error) {
	u, err := scanUser(s.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE id = ?`, id))
	if err != nil {
		return User{}, fmt.Errorf("store: user %d: %w", id, err)
	}
	return u, nil
}

func (s *SQLite) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+userCols+` FROM users ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("store: list users: %w", err)
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list users: %w", err)
		}
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list users: %w", err)
	}
	return out, nil
}

func (s *SQLite) SetPassword(ctx context.Context, userID int64, passwordHash string) error {
	if passwordHash == "" {
		return fmt.Errorf("store: set password: %w", ErrInvalid)
	}
	return execOne(ctx, s.db, "store: set password of user", userID,
		`UPDATE users SET password_hash = ? WHERE id = ? AND password_hash IS NOT NULL`, passwordHash, userID)
}

func (s *SQLite) DeleteUser(ctx context.Context, id int64) error {
	// The foreign keys cascade to everything the user owns: feeds (and so
	// entries, tags on them, transcripts), folders, tags, digests,
	// settings, sessions and invites.
	return execOne(ctx, s.db, "store: delete user", id, `DELETE FROM users WHERE id = ?`, id)
}

func (s *SQLite) UnclaimUser(ctx context.Context, id int64) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if err := execOne(ctx, tx, "store: unclaim user", id, `UPDATE users
			SET username = NULL, username_key = NULL, password_hash = NULL WHERE id = ?`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, id); err != nil {
			return fmt.Errorf("store: unclaim user %d: %w", id, err)
		}
		return nil
	})
}

// --- sessions ---

func (s *SQLite) CreateSession(ctx context.Context, tokenHash []byte, userID int64, now, expires time.Time, maxPerUser int) error {
	if len(tokenHash) == 0 || maxPerUser < 1 {
		return fmt.Errorf("store: create session: %w", ErrInvalid)
	}
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (token_hash, user_id, created_at, seen_at, expires_at)
			VALUES (?, ?, ?, ?, ?)`, tokenHash, userID, now.Unix(), now.Unix(), expires.Unix()); err != nil {
			return fmt.Errorf("store: create session: %w", classify(err))
		}
		// Keep the newest maxPerUser: repeated sign-ins cannot grow the
		// table without bound.
		if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?1 AND token_hash NOT IN (
			SELECT token_hash FROM sessions WHERE user_id = ?1 ORDER BY created_at DESC, token_hash LIMIT ?2)`,
			userID, maxPerUser); err != nil {
			return fmt.Errorf("store: trim sessions: %w", err)
		}
		return nil
	})
}

func (s *SQLite) SessionUser(ctx context.Context, tokenHash []byte, now time.Time, p SessionPolicy) (User, error) {
	var seen int64
	row := s.db.QueryRowContext(ctx, `SELECT s.seen_at, u.id, COALESCE(u.username, ''), COALESCE(u.password_hash, ''),
		u.is_admin, u.created_at
		FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = ? AND s.expires_at > ? AND s.seen_at > ? AND u.password_hash IS NOT NULL`,
		tokenHash, now.Unix(), now.Add(-p.Idle).Unix())
	var u User
	var created int64
	if err := row.Scan(&seen, &u.ID, &u.Username, &u.PasswordHash, &u.IsAdmin, &created); err != nil {
		return User{}, fmt.Errorf("store: session: %w", classify(err))
	}
	u.CreatedAt = timeFromUnix(created)
	if seen <= now.Add(-p.Touch).Unix() {
		if _, err := s.db.ExecContext(ctx, `UPDATE sessions SET seen_at = ? WHERE token_hash = ?`,
			now.Unix(), tokenHash); err != nil {
			return User{}, fmt.Errorf("store: session: %w", err)
		}
	}
	return u, nil
}

func (s *SQLite) DeleteSession(ctx context.Context, tokenHash []byte) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash); err != nil {
		return fmt.Errorf("store: delete session: %w", err)
	}
	return nil
}

func (s *SQLite) DeleteOtherSessions(ctx context.Context, userID int64, keep []byte) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ? AND token_hash IS NOT ?`,
		userID, keep); err != nil {
		return fmt.Errorf("store: delete sessions of user %d: %w", userID, err)
	}
	return nil
}

func (s *SQLite) PurgeSessions(ctx context.Context, now time.Time, p SessionPolicy) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ? OR seen_at <= ?`,
		now.Unix(), now.Add(-p.Idle).Unix())
	if err != nil {
		return 0, fmt.Errorf("store: purge sessions: %w", err)
	}
	return res.RowsAffected()
}

// --- invites ---

func (s *SQLite) CreateInvite(ctx context.Context, tokenHash []byte, createdBy int64, now, expires time.Time, maxOpen int) (Invite, error) {
	if len(tokenHash) == 0 || !expires.After(now) {
		return Invite{}, fmt.Errorf("store: create invite: %w", ErrInvalid)
	}
	var inv Invite
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var open int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM invites
			WHERE created_by = ? AND used_at IS NULL AND expires_at > ?`, createdBy, now.Unix()).Scan(&open); err != nil {
			return err
		}
		if open >= maxOpen {
			return ErrLimit
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO invites (token_hash, created_by, created_at, expires_at)
			VALUES (?, ?, ?, ?)`, tokenHash, createdBy, now.Unix(), expires.Unix())
		if err != nil {
			return classify(err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		inv = Invite{ID: id, CreatedBy: createdBy, CreatedAt: timeFromUnix(now.Unix()), ExpiresAt: timeFromUnix(expires.Unix())}
		return nil
	})
	if err != nil {
		return Invite{}, fmt.Errorf("store: create invite: %w", err)
	}
	return inv, nil
}

func (s *SQLite) InviteLive(ctx context.Context, tokenHash []byte, now time.Time) (bool, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM invites
		WHERE token_hash = ? AND used_at IS NULL AND expires_at > ?`, tokenHash, now.Unix()).Scan(&n); err != nil {
		return false, fmt.Errorf("store: invite: %w", err)
	}
	return n == 1, nil
}

func (s *SQLite) ListInvites(ctx context.Context) ([]Invite, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT i.id, i.created_by, i.created_at, i.expires_at, i.used_at,
		COALESCE(u.username, '')
		FROM invites i LEFT JOIN users u ON u.id = i.used_by
		ORDER BY i.id DESC`)
	if err != nil {
		return nil, fmt.Errorf("store: list invites: %w", err)
	}
	defer rows.Close()
	var out []Invite
	for rows.Next() {
		var inv Invite
		var created, expires int64
		var used sql.NullInt64
		if err := rows.Scan(&inv.ID, &inv.CreatedBy, &created, &expires, &used, &inv.UsedByName); err != nil {
			return nil, fmt.Errorf("store: list invites: %w", err)
		}
		inv.CreatedAt, inv.ExpiresAt, inv.UsedAt = timeFromUnix(created), timeFromUnix(expires), timeFromNullUnix(used)
		out = append(out, inv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list invites: %w", err)
	}
	return out, nil
}

func (s *SQLite) DeleteInvite(ctx context.Context, id int64) error {
	return execOne(ctx, s.db, "store: delete invite", id, `DELETE FROM invites WHERE id = ?`, id)
}

func (s *SQLite) CreateUser(ctx context.Context, username, passwordHash string, now time.Time, maxUsers int) (User, error) {
	if username == "" || passwordHash == "" {
		return User{}, fmt.Errorf("store: create user: %w", ErrInvalid)
	}
	var id int64
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		id, err = insertUser(ctx, tx, username, passwordHash, now, maxUsers)
		return err
	})
	if err != nil {
		return User{}, fmt.Errorf("store: create user: %w", err)
	}
	return s.UserByID(ctx, id)
}

// insertUser adds a claimed, non-administrator user unless there are
// already maxUsers users.
func insertUser(ctx context.Context, tx *sql.Tx, username, passwordHash string, now time.Time, maxUsers int) (int64, error) {
	var users int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM users`).Scan(&users); err != nil {
		return 0, err
	}
	if users >= maxUsers {
		return 0, ErrLimit
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO users (username, username_key, password_hash, is_admin, created_at)
		VALUES (?, ?, ?, 0, ?)`, username, foldName(username), passwordHash, now.Unix())
	if err != nil {
		return 0, classify(err)
	}
	return res.LastInsertId()
}

func (s *SQLite) RedeemInvite(ctx context.Context, tokenHash []byte, username, passwordHash string, now time.Time, maxUsers int) (User, error) {
	if username == "" || passwordHash == "" || len(tokenHash) == 0 {
		return User{}, fmt.Errorf("store: redeem invite: %w", ErrInvalid)
	}
	var id int64
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		// The invite first: without a live one nothing else is checked,
		// so a stranger cannot probe which usernames exist.
		var inviteID int64
		if err := tx.QueryRowContext(ctx, `SELECT id FROM invites
			WHERE token_hash = ? AND used_at IS NULL AND expires_at > ?`, tokenHash, now.Unix()).Scan(&inviteID); err != nil {
			return classify(err)
		}
		var err error
		if id, err = insertUser(ctx, tx, username, passwordHash, now, maxUsers); err != nil {
			return err
		}
		// The write transaction (BEGIN IMMEDIATE) runs alone, and the
		// condition is repeated anyway: an invite is spent once.
		return execOne(ctx, tx, "invite", inviteID, `UPDATE invites SET used_at = ?, used_by = ?
			WHERE id = ? AND used_at IS NULL`, now.Unix(), id, inviteID)
	})
	if err != nil {
		return User{}, fmt.Errorf("store: redeem invite: %w", err)
	}
	return s.UserByID(ctx, id)
}
