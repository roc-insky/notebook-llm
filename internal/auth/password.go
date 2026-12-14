// Package auth implements password hashing; later tasks add sessions and
// request authentication.
package auth

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/crypto/argon2"
)

// Production argon2id parameters: 64 MiB of memory, 3 passes, 4 lanes, a
// 16-byte salt and a 32-byte key. The controller ruled m=65536,t=3,p=4,
// overriding spec §9's t=1.
const (
	memoryCost uint32 = 64 * 1024 // KiB, i.e. 64 MiB
	timeCost   uint32 = 3
	threads    uint8  = 4
	saltLength        = 16
	keyLength  uint32 = 32
)

// Bounds accepted when recurring a stored hash. They keep a corrupted or
// hostile encoding from asking for gigabytes of memory or thousands of passes;
// they are wide enough for any hash this package writes.
const (
	minMemory  = 8
	maxMemory  = 1 << 20 // 1 GiB
	minTime    = 1
	maxTime    = 64
	minThreads = 1
	maxThreads = 64
	minSaltLen = 8
	maxSaltLen = 64
	minKeyLen  = 16
	maxKeyLen  = 64
)

// HashPassword derives an argon2id hash of pw with the production parameters
// and returns the PHC encoding
// $argon2id$v=19$m=65536,t=3,p=4$<b64salt>$<b64hash>.
func HashPassword(pw string) (string, error) {
	salt := make([]byte, saltLength)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("auth: generate salt: %w", err)
	}
	key := argon2.IDKey([]byte(pw), salt, timeCost, memoryCost, threads, keyLength)
	return encode(key, salt), nil
}

// VerifyPassword reports whether pw matches encoded. A malformed encoding is a
// miss, not an error: callers treat every false as "wrong password". The
// comparison is constant time.
func VerifyPassword(encoded, pw string) bool {
	params, salt, want, ok := decode(encoded)
	if !ok {
		return false
	}
	got := argon2.IDKey([]byte(pw), salt, params.time, params.memory, params.threads, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// dummy holds a fixed salt for VerifyDummy. Initialized once.
var (
	dummyOnce sync.Once
	dummySalt []byte
)

// VerifyDummy performs one full-cost argon2id derivation and always returns
// false. The login handler calls it when a username does not exist, so a miss
// costs the same as a hit and account existence does not leak through response
// timing.
func VerifyDummy(pw string) bool {
	dummyOnce.Do(func() {
		dummySalt = bytes.Repeat([]byte{0x42}, saltLength)
	})
	_ = argon2.IDKey([]byte(pw), dummySalt, timeCost, memoryCost, threads, keyLength)
	return false
}

// params are the cost parameters read from an encoded hash.
type params struct {
	memory  uint32
	time    uint32
	threads uint8
}

// encode renders the PHC string for key and salt.
func encode(key, salt []byte) string {
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, memoryCost, timeCost, threads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key))
}

// decode parses encoded and returns its parameters, salt and key. It reports
// false for anything that is not a well-formed argon2id encoding this package
// is willing to evaluate.
func decode(encoded string) (params, []byte, []byte, bool) {
	var zero params

	// PHC form: "" | "argon2id" | "v=19" | "m=...,t=...,p=..." | salt | key
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return zero, nil, nil, false
	}
	if parts[2] != fmt.Sprintf("v=%d", argon2.Version) {
		return zero, nil, nil, false
	}

	p, ok := parseParams(parts[3])
	if !ok {
		return zero, nil, nil, false
	}

	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) < minSaltLen || len(salt) > maxSaltLen {
		return zero, nil, nil, false
	}
	key, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(key) < minKeyLen || len(key) > maxKeyLen {
		return zero, nil, nil, false
	}
	return p, salt, key, true
}

// parseParams parses "m=<KiB>,t=<passes>,p=<lanes>" with bounds checking.
func parseParams(s string) (params, bool) {
	fields := strings.Split(s, ",")
	if len(fields) != 3 {
		return params{}, false
	}

	m, ok := parseField(fields[0], "m=", 32)
	if !ok || m < minMemory || m > maxMemory {
		return params{}, false
	}
	t, ok := parseField(fields[1], "t=", 32)
	if !ok || t < minTime || t > maxTime {
		return params{}, false
	}
	p, ok := parseField(fields[2], "p=", 8)
	if !ok || p < minThreads || p > maxThreads {
		return params{}, false
	}
	return params{memory: uint32(m), time: uint32(t), threads: uint8(p)}, true
}

func parseField(field, prefix string, bits int) (uint64, bool) {
	if !strings.HasPrefix(field, prefix) {
		return 0, false
	}
	v, err := strconv.ParseUint(field[len(prefix):], 10, bits)
	if err != nil {
		return 0, false
	}
	return v, true
}
