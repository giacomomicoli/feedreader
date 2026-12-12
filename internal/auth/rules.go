package auth

import (
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/giacomomicoli/feedreader/internal/config"
)

// Messages safe to show next to the form fields.
var (
	ErrUsername = errors.New("Use 1 to 32 characters: lower-case letters, digits, dot, dash or underscore.")
	ErrPassword = errors.New("Use at least 12 characters.")
)

// NormalizeUsername lower-cases name and checks it against the rules: 1 to
// UsernameMaxLen characters of [a-z0-9._-].
func NormalizeUsername(name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" || len(name) > config.UsernameMaxLen {
		return "", ErrUsername
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_') {
			return "", ErrUsername
		}
	}
	return name, nil
}

// CheckPassword checks a new password: PasswordMinLen characters at least,
// PasswordMaxBytes at most.
func CheckPassword(pw string) error {
	if utf8.RuneCountInString(pw) < config.PasswordMinLen || len(pw) > config.PasswordMaxBytes {
		return ErrPassword
	}
	return nil
}
