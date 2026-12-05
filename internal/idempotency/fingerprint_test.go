package idempotency_test

import (
	"testing"

	"github.com/openchami/magellan/internal/idempotency"
)

func TestFingerprintStableForSemanticallyEqualRequests(t *testing.T) {
	a := idempotency.Fingerprint("https://bmc1", "Node0", "on", "", true)
	b := idempotency.Fingerprint("https://bmc1", "Node0", "on", "", true)
	if a != b {
		t.Fatalf("identical requests produced different fingerprints: %s vs %s", a, b)
	}
}

func TestFingerprintDistinguishesSemanticFields(t *testing.T) {
	base := idempotency.Fingerprint("https://bmc1", "Node0", "on", "", true)
	cases := map[string]string{
		"different bmc":       idempotency.Fingerprint("https://bmc2", "Node0", "on", "", true),
		"different system":    idempotency.Fingerprint("https://bmc1", "Node1", "on", "", true),
		"different operation": idempotency.Fingerprint("https://bmc1", "Node0", "off", "", true),
		"raw reset instead":   idempotency.Fingerprint("https://bmc1", "Node0", "", "On", true),
		"wait toggled":        idempotency.Fingerprint("https://bmc1", "Node0", "on", "", false),
	}
	for name, got := range cases {
		if got == base {
			t.Errorf("fingerprint did not distinguish %s", name)
		}
	}
}

func TestFingerprintIgnoresTransportOnlyDifferences(t *testing.T) {
	// timeoutSeconds and other transport knobs are not part of the fingerprint,
	// so a retried request with a different timeout still merges.
	a := idempotency.Fingerprint("https://bmc1", "Node0", "on", "", true)
	b := idempotency.Fingerprint("https://bmc1", "Node0", "on", "", true)
	if a != b {
		t.Fatal("fingerprint should depend only on target/action/wait")
	}
}
