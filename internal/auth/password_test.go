package auth_test

import (
	"encoding/base64"
	"strings"
	"testing"

	"notebook/internal/auth"
)

func TestHashVerifyAcceptsCorrectRejectsWrong(t *testing.T) {
	h, err := auth.HashPassword("correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if !auth.VerifyPassword(h, "correct horse") {
		t.Fatal("should verify")
	}
	if auth.VerifyPassword(h, "wrong") {
		t.Fatal("must not verify")
	}
}

func TestHashPasswordEncodesArgon2idParams(t *testing.T) {
	h, err := auth.HashPassword("pw")
	if err != nil {
		t.Fatal(err)
	}

	// PHC form: $argon2id$v=19$m=65536,t=3,p=4$<b64salt>$<b64hash>
	parts := strings.Split(h, "$")
	if len(parts) != 6 {
		t.Fatalf("encoded hash has %d fields, want 6: %q", len(parts), h)
	}
	if parts[0] != "" {
		t.Fatalf("encoded hash must start with $, got %q", h)
	}
	if parts[1] != "argon2id" {
		t.Fatalf("algorithm = %q, want argon2id", parts[1])
	}
	if parts[2] != "v=19" {
		t.Fatalf("version = %q, want v=19", parts[2])
	}
	if parts[3] != "m=65536,t=3,p=4" {
		t.Fatalf("params = %q, want m=65536,t=3,p=4", parts[3])
	}

	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		t.Fatalf("salt is not raw std base64: %v", err)
	}
	if len(salt) != 16 {
		t.Fatalf("salt length = %d, want 16", len(salt))
	}
	key, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		t.Fatalf("hash is not raw std base64: %v", err)
	}
	if len(key) != 32 {
		t.Fatalf("key length = %d, want 32", len(key))
	}
}

func TestHashPasswordUsesFreshSalt(t *testing.T) {
	a, err := auth.HashPassword("same password")
	if err != nil {
		t.Fatal(err)
	}
	b, err := auth.HashPassword("same password")
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatal("two hashes of the same password must differ (fresh salt)")
	}
	if !auth.VerifyPassword(a, "same password") || !auth.VerifyPassword(b, "same password") {
		t.Fatal("both hashes must verify")
	}
}

func TestVerifyPasswordRejectsMalformed(t *testing.T) {
	good, err := auth.HashPassword("secret")
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(good, "$")
	truncated := good[:len(good)-4]

	cases := map[string]string{
		"empty":            "",
		"plain text":       "secret",
		"missing hash":     strings.Join(parts[:5], "$"),
		"missing salt":     "$argon2id$v=19$m=65536,t=3,p=4$" + parts[5],
		"bad salt base64":  "$argon2id$v=19$m=65536,t=3,p=4$!!!$" + parts[5],
		"bad hash base64":  "$argon2id$v=19$m=65536,t=3,p=4$" + parts[4] + "$!!!",
		"wrong algorithm":  strings.Replace(good, "argon2id", "argon2i", 1),
		"wrong version":    strings.Replace(good, "v=19", "v=18", 1),
		"zero memory":      strings.Replace(good, "m=65536", "m=0", 1),
		"zero time":        strings.Replace(good, "t=3", "t=0", 1),
		"zero parallelism": strings.Replace(good, "p=4", "p=0", 1),
		"missing params":   "$argon2id$v=19$" + parts[4] + "$" + parts[5],
		"truncated hash":   truncated,
		"one-byte hash":    "$argon2id$v=19$m=65536,t=3,p=4$" + parts[4] + "$AA",
	}
	for name, encoded := range cases {
		t.Run(name, func(t *testing.T) {
			if auth.VerifyPassword(encoded, "secret") {
				t.Fatalf("VerifyPassword(%q, %q) = true, want false", encoded, "secret")
			}
			if auth.VerifyPassword(encoded, "other") {
				t.Fatalf("VerifyPassword(%q, %q) = true, want false", encoded, "other")
			}
		})
	}
}

func TestVerifyDummyNeverAuthenticates(t *testing.T) {
	if auth.VerifyDummy("secret") {
		t.Fatal("VerifyDummy must always return false")
	}
	if auth.VerifyDummy("") {
		t.Fatal("VerifyDummy must always return false")
	}
}
