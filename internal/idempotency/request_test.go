package idempotency

import (
	"errors"
	"strings"
	"testing"
)

func TestValidateRequestID(t *testing.T) {
	valid := []string{
		"0c3f2a9e-1b4d-4e7a-9f2c-8a1b2c3d4e5f", // UUID
		"req-20261205-0001",
		"req_20261205_0001",
		"01J9XYZ7K2M3N4P5Q6R7S8T9V", // ULID-like
		"42",
		"a.b:c_d-e",
		"   padded-id   ", // surrounding whitespace is trimmed
	}
	for _, id := range valid {
		if err := ValidateRequestID(id); err != nil {
			t.Errorf("ValidateRequestID(%q) unexpected error: %v", id, err)
		}
	}

	invalid := []string{
		"",
		"   ",
		"bad id",
		"bad/id",
		"bad\\id",
		"bad\nid",
		"日本語のrequest-id",
	}
	// An over-long but charset-valid id.
	overlong := make([]byte, MaxRequestIDLength+1)
	for i := range overlong {
		overlong[i] = 'a'
	}
	invalid = append(invalid, string(overlong))

	for _, id := range invalid {
		if err := ValidateRequestID(id); err == nil {
			t.Errorf("ValidateRequestID(%q) expected error, got nil", id)
		} else if !errors.Is(err, ErrInvalidRequestID) {
			t.Errorf("ValidateRequestID(%q) error = %v, want ErrInvalidRequestID", id, err)
		}
	}
}

func TestTaskIDForStableAndDistinct(t *testing.T) {
	id1 := TaskIDFor("req-1")
	id1Again := TaskIDFor("  req-1  ")
	if id1 != id1Again {
		t.Fatalf("TaskIDFor not normalized/stable: %q vs %q", id1, id1Again)
	}
	if id1 == TaskIDFor("req-2") {
		t.Fatal("different request ids produced same task id")
	}
	if len(id1) != len("exreq-")+32 {
		t.Fatalf("TaskIDFor length = %d, want %d", len(id1), len("exreq-")+32)
	}
	suffix := strings.TrimPrefix(id1, "exreq-")
	for _, r := range suffix {
		if !(r >= 'a' && r <= 'f' || r >= '0' && r <= '9') {
			t.Fatalf("unexpected character %q in task id suffix %q", r, suffix)
		}
	}
}

func TestRequestAndProcessedKeysNamespaced(t *testing.T) {
	if got := RequestKey("r1"); got != RequestKeyPrefix+"r1" {
		t.Fatalf("RequestKey = %q", got)
	}
	if got := ProcessedKey("r1"); got != ProcessedKeyPrefix+"r1" {
		t.Fatalf("ProcessedKey = %q", got)
	}
	if RequestKey("r1") == ProcessedKey("r1") {
		t.Fatal("request and processed keys must live in different namespaces")
	}
}
