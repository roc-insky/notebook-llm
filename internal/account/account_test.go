package account

import (
	"strings"
	"testing"
)

func TestNormalizeUsername(t *testing.T) {
	ok := []string{"alice", "  alice  ", "a_b-c", "abc", strings.Repeat("a", 32)}
	for _, in := range ok {
		got, err := NormalizeUsername(in)
		if err != nil {
			t.Errorf("NormalizeUsername(%q) error: %v", in, err)
			continue
		}
		if want := strings.TrimSpace(in); got != want {
			t.Errorf("NormalizeUsername(%q) = %q, want %q", in, got, want)
		}
	}
	bad := []string{"", "  ", "ab", strings.Repeat("a", 33), "Alice", "a b", "a@b", "alice!"}
	for _, in := range bad {
		if got, err := NormalizeUsername(in); err == nil {
			t.Errorf("NormalizeUsername(%q) = %q, want error", in, got)
		}
	}
}

func TestValidatePassword(t *testing.T) {
	if err := ValidatePassword(""); err == nil {
		t.Fatal("empty password accepted")
	}
	if err := ValidatePassword(" x "); err != nil {
		t.Fatalf("non-empty password rejected: %v", err)
	}
}

func TestNewTempPasswordShape(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 64; i++ {
		pw, err := NewTempPassword()
		if err != nil {
			t.Fatal(err)
		}
		if len(pw) != TempPasswordLen {
			t.Fatalf("password %q length = %d", pw, len(pw))
		}
		for _, r := range pw {
			if !strings.ContainsRune(tempPasswordAlphabet, r) {
				t.Fatalf("password %q contains %q", pw, r)
			}
		}
		seen[pw] = true
	}
	if len(seen) != 64 {
		t.Fatalf("passwords repeated: %d unique", len(seen))
	}
}

func TestNewUserIDShape(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 32; i++ {
		id, err := NewUserID()
		if err != nil {
			t.Fatal(err)
		}
		if len(id) != 2+32 || !strings.HasPrefix(id, "u-") {
			t.Fatalf("id %q has wrong shape", id)
		}
		seen[id] = true
	}
	if len(seen) != 32 {
		t.Fatal("user ids repeated")
	}
}
