package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
)

// tokenBytes is the entropy of session, setup and invite tokens.
const tokenBytes = 32

// NewToken returns a random URL-safe token and its digest, the only form in
// which it is stored.
func NewToken() (token string, digest []byte, err error) {
	b := make([]byte, tokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", nil, fmt.Errorf("auth: token: %w", err)
	}
	token = base64.RawURLEncoding.EncodeToString(b)
	return token, Digest(token), nil
}

// Digest returns the SHA-256 of a token.
func Digest(token string) []byte {
	d := sha256.Sum256([]byte(token))
	return d[:]
}

// SameToken compares a presented token with a known digest in constant
// time (digests have a fixed length, so neither content nor length leaks).
func SameToken(presented string, digest []byte) bool {
	return len(digest) == sha256.Size && subtle.ConstantTimeCompare(Digest(presented), digest) == 1
}
