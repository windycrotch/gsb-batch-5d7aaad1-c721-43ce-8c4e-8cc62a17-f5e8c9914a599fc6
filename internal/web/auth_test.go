package web_test

import (
	"strings"
	"testing"

	"github.com/desynkro/repoherder/internal/web"
)

func TestPasswordRoundTrip(t *testing.T) {
	hash, err := web.HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatalf("HashPassword returned error: %v", err)
	}
	if !strings.HasPrefix(hash, "argon2id$v=19$m=65536,t=3,p=2$") {
		t.Fatalf("unexpected hash format: %s", hash)
	}
	if !web.VerifyPassword(hash, "correct horse battery staple") {
		t.Fatal("VerifyPassword rejected the correct password")
	}
	if web.VerifyPassword(hash, "wrong password") {
		t.Fatal("VerifyPassword accepted the wrong password")
	}
}

func TestPasswordHashDoesNotContainPlaintext(t *testing.T) {
	password := "this must never appear in the hash"
	hash, err := web.HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(hash, password) {
		t.Fatal("hash contains the plaintext password")
	}
}

func TestPasswordHashUsesSalt(t *testing.T) {
	first, err := web.HashPassword("same password")
	if err != nil {
		t.Fatal(err)
	}
	second, err := web.HashPassword("same password")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("two hashes of the same password are identical")
	}
}

func TestVerifyPasswordRejectsMalformedHashes(t *testing.T) {
	bad := []string{
		"",
		"plaintext",
		"argon2i$v=19$m=65536,t=3,p=2$c2FsdA$aGFzaA",
		"argon2id$v=19$m=65536,t=3,p=2$not-base64$also-not",
		"argon2id$v=19$m=0,t=3,p=2$c2FsdA$aGFzaA",
	}
	for _, hash := range bad {
		if web.VerifyPassword(hash, "anything") {
			t.Fatalf("VerifyPassword accepted malformed hash %q", hash)
		}
	}
}
