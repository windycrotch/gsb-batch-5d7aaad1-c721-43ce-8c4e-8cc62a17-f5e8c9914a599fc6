package idempotency

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// Fingerprint canonicalizes the BMC-affecting semantics of a power request so
// that two requests with the same target and action share one fingerprint even
// if their other fields differ.
//
// The fingerprint deliberately includes only fields that change what the BMC
// is asked to do:
//
//   - target:   BMC URI and ComputerSystem ID
//   - action:   the vendor-neutral Operation, or the raw Redfish ResetType
//   - wait:     whether confirmation of the target power state is requested
//
// It deliberately excludes wait's timeout, the insecure override, and any future
// transport-only knobs: those change how the request is conveyed, not the power
// action being deduplicated. The first request's semantics always win; a later
// request that differs on any included field is rejected as a conflict.
func Fingerprint(bmcURI, systemID, operation, resetType string, wait bool) string {
	kind, value := "operation", operation
	if resetType != "" {
		kind, value = "resetType", resetType
	}
	raw := fmt.Sprintf("v1\nbmc=%s\nsystem=%s\n%s=%s\nwait=%t",
		bmcURI, systemID, kind, value, wait)
	sum := sha256.Sum256([]byte(raw))
	return "sha256:" + hex.EncodeToString(sum[:])
}
