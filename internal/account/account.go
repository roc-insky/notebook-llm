// Package account holds the identity rules shared by the CLI and the HTTP
// layer: what a username looks like, what a password must be, and how a
// bootstrap account id and temporary password are generated. Both entry
// points must agree, otherwise the CLI can create an account nobody can log
// into.
package account

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

const (
	// UsernameMin and UsernameMax bound the normalized name. They match the
	// admin API's rules (Task 10b); login itself only trims, so every account
	// this package accepts is necessarily loggable.
	UsernameMin = 3
	UsernameMax = 32

	// TempPasswordLen is 20 base32 characters, i.e. 100 bits from crypto/rand.
	TempPasswordLen = 20

	tempPasswordAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"
)

var usernamePattern = regexp.MustCompile(`^[a-z0-9_-]+$`)

// NormalizeUsername trims surrounding space and validates the account name.
// The returned name is the one to store and compare against.
func NormalizeUsername(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("username is required")
	}
	if len(name) < UsernameMin || len(name) > UsernameMax {
		return "", fmt.Errorf("username must be %d-%d characters", UsernameMin, UsernameMax)
	}
	if !usernamePattern.MatchString(name) {
		return "", errors.New("username may contain only a-z, 0-9, '_' and '-'")
	}
	return name, nil
}

// ValidatePassword applies the login rule. Login hashes whatever non-empty
// password is presented and never trims it, so a valid password here is
// exactly a non-empty string with no other shape constraints.
func ValidatePassword(password string) error {
	if password == "" {
		return errors.New("password is required")
	}
	return nil
}

// NewTempPassword returns a fresh random temporary password. Callers must
// print it (or hand it to the user) and never log it.
func NewTempPassword() (string, error) {
	buf := make([]byte, TempPasswordLen)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate password: %w", err)
	}
	out := make([]byte, TempPasswordLen)
	for i, b := range buf {
		out[i] = tempPasswordAlphabet[int(b)&0x1f]
	}
	return string(out), nil
}

// NewUserID returns the prefixed random identifier the users table stores.
// It matches the HTTP admin handler's shape (u- plus 16 random bytes).
func NewUserID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate user id: %w", err)
	}
	return "u-" + hex.EncodeToString(buf), nil
}
