#!/usr/bin/env bash
# Reproducible acceptance for the per-request config-generation pinning work.
# Runs the deterministic scenario suites at the processor level and through the
# real cmd/local HTTP entry, plus the existing regression guards (stale refresh,
# cross-generation drift, hot-reload revocation, tag-read semantics).
#
# Usage: scripts/acceptance-generation-pinning.sh [go-test-args...]
#   e.g. scripts/acceptance-generation-pinning.sh -race
set -euo pipefail

cd "$(dirname "$0")/.."

echo "==> build"
go build ./...

echo "==> handler generation-pinning acceptance (processor pipeline)"
go test ./internal/handler/ -run 'TestGenerationPinning' -v "$@"

echo "==> cmd/local generation acceptance through the HTTP service entry"
go test ./cmd/local/ -run 'TestLocalGenerationAcceptance' -v "$@"

echo "==> existing regression guards"
go test ./internal/handler/ -run 'TestConfigStale|TestHotReload_AuthorizationDecisionFollowsRemoteConfig|TestProcessRequestNeverAuthorizesAcrossGenerations|TestDriftSanity|TestProcessRequest_TagAuthReadFailureDenies' -v "$@"
go test ./internal/config/ -run 'TestProvider_Generation|TestProvider_FragmentReload_Race' -v "$@"
go test ./internal/validator/ -run 'TestValidate_ConcurrentHotSwap_Race' -v "$@"

echo "==> full suite"
go test ./... "$@"

echo
echo "Acceptance scenarios covered:"
echo "  A1 normal grant + unchanged credential structure ............ TestGenerationPinning_ReboundGrantUsesNewGenerationPath / TestLocalGenerationAcceptance_NormalGrantPreservesContract"
echo "  A2/A5 mid-request replacement + concurrent generation bind .. TestGenerationPinning_ReboundReauthorizesOnNewGeneration / TestGenerationPinning_ConcurrentRequestsBindGenerations / TestLocalGenerationAcceptance_MidRequestReplacementRebinds / TestLocalGenerationAcceptance_ConcurrentHTTPRequestsBindGenerations"
echo "  A3/A8 refresh rejected: last-good served + reason logged ... TestGenerationPinning_RefreshRejectionKeepsLastGoodAndLogsReason / TestLocalGenerationAcceptance_RefreshRejectionLogsReasonAndServesLastGood"
echo "  A4 tag read transient vs deterministic semantics ............ TestGenerationPinning_TagFailureSemanticsUnchanged / TestLocalGenerationAcceptance_TagReadFailureSemanticsOverHTTP / TestProcessRequest_TagAuthReadFailureDenies"
echo "  A6 terminal audit records consistent with the actual path ... all of the above assert the single audit record's stage/reason/role/sessionNameSource/configGeneration"
echo "  A7 response/error-code contract unchanged .................... full suite + errors mapping tests"
