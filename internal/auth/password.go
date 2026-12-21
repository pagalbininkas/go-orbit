package auth

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/aurimasniekis/go-x/auth/password"
)

// PasswordMaxBytes bounds password input; longer input is rejected, never truncated.
const PasswordMaxBytes = password.DefaultMaxBytes

// Password errors (safe to show to users).
var (
	ErrPasswordTooLong = fmt.Errorf("password must be at most %d bytes", PasswordMaxBytes)
	ErrPasswordInvalid = errors.New("password contains invalid characters")
)

// PasswordTooShortError reports the configured minimum length.
type PasswordTooShortError struct{ Min int }

func (e PasswordTooShortError) Error() string {
	return fmt.Sprintf("password must be at least %d characters", e.Min)
}

// hasher hashes with argon2id (64 MiB, 3 passes, 2 lanes) and runs at most
// four computations at once, process-wide. Its minimum is one character:
// HashPassword applies the configured one, so that the rehash at sign-in and
// verification never do.
var hasher = newHasher()

func newHasher() *password.Hasher {
	h, err := password.New(password.WithConcurrency(4), password.WithMinLength(1))
	if err != nil {
		panic(err) // the options are constants
	}
	return h
}

// HashPassword returns a PHC-format argon2id hash of pw, which must have at
// least minChars characters after NFKC normalization. There are no
// composition rules.
func HashPassword(pw string, minChars int) (string, error) {
	n, err := hasher.Normalize(pw)
	switch {
	case errors.Is(err, password.ErrTooLong):
		return "", ErrPasswordTooLong
	case errors.Is(err, password.ErrInvalidCharacters):
		return "", ErrPasswordInvalid
	case errors.Is(err, password.ErrTooShort), err == nil && utf8.RuneCount(n) < minChars:
		return "", PasswordTooShortError{Min: minChars}
	case err != nil:
		return "", err
	}
	return hasher.Hash(context.Background(), pw)
}

// VerifyPassword checks pw against hash in constant time. needsRehash is true
// when the stored parameters differ from the current ones.
func VerifyPassword(hash, pw string) (ok, needsRehash bool) {
	// Not the request's context: a client that goes away must not turn a
	// right password into a failed sign-in.
	ok, needsRehash, err := hasher.Verify(context.Background(), hash, pw)
	if err != nil {
		return false, false
	}
	return ok, needsRehash
}

// VerifyDummy spends the same work as a real verification so response time
// does not reveal whether an account exists.
func VerifyDummy(pw string) { hasher.VerifyDummy(context.Background(), pw) }

func randomBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}
