// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"strconv"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestAuthenticatorRegistryVersion(t *testing.T) {
	// The metric is package-global; assert relative behavior instead of an
	// absolute starting value so the test is order independent.
	start := CurrentAuthenticatorRegistryVersion()

	SetAuthenticatorRegistryVersion(start + 1)
	if got := CurrentAuthenticatorRegistryVersion(); got != start+1 {
		t.Fatalf("expected version %d, got %d", start+1, got)
	}
	if got := int64(testutil.ToFloat64(authenticatorRegistryVersion)); got != start+1 {
		t.Fatalf("expected gauge value %d, got %d", start+1, got)
	}

	SetAuthenticatorRegistryVersion(start + 5)
	if got := CurrentAuthenticatorRegistryVersion(); got != start+5 {
		t.Fatalf("expected version %d, got %d", start+5, got)
	}

	// The same value must be readable through the Prometheus exposition format,
	// which is what the /metrics endpoint serves.
	expected := `
# HELP oidc_webhook_authenticator_authenticator_registry_version Monotonically increasing version of the currently effective authenticator registry. The registry is replaced atomically and only fully successful rebuilds increment the version.
# TYPE oidc_webhook_authenticator_authenticator_registry_version gauge
oidc_webhook_authenticator_authenticator_registry_version ` + strconv.FormatInt(start+5, 10) + `
`
	if err := testutil.CollectAndCompare(
		authenticatorRegistryVersion,
		strings.NewReader(expected),
		"oidc_webhook_authenticator_authenticator_registry_version",
	); err != nil {
		t.Fatalf("unexpected metric exposition: %v", err)
	}
}
