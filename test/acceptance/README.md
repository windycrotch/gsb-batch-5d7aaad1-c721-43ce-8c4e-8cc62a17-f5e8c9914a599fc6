# Power-write idempotency acceptance tests

These tests exercise the real `magellan serve` daemon over HTTP against a
locally built Redfish stub that counts the `#ComputerSystem.Reset` actions it
actually receives. That count is the ground truth for "the BMC was told to
reset exactly once". They complement the in-process Go tests
(`internal/idempotency`, `internal/server`) by validating behavior through the
real HTTP entry point, including process signals and restart.

## What is verified

1. **Repeated submission of one key** — four retries of the same
   `idempotencyKey` return the first response byte-for-byte and the stub
   receives exactly one Reset.
2. **Conflict** — the same key with a different action or target is rejected
   with `409 Conflict`, and no extra Reset is issued.
3. **In-flight merge** — while the first request is blocked inside the stub,
   five concurrent same-key requests wait and all converge on the single
   result; only one Reset reaches the BMC.
4. **Graceful shutdown (SIGTERM)** — new power writes are refused (`503`),
   health and read-only endpoints keep answering, the in-flight request and a
   same-key replay converge, and the process exits after draining.
5. **Restart persistence** — after restarting the daemon against the same
   idempotency database, the completed key still blocks re-execution and the
   conflict rule still applies.
6. **Honest unconfirmed result** — a `wait` that cannot confirm (frozen BMC
   state) returns `202` with `status: timed-out`, and replaying it issues no
   second Reset.

## Running

Build the binary first, then run the driver:

```sh
go build -o /tmp/magellan .
python -I acceptance_test.py --magellan /tmp/magellan
```

The driver:

- generates a master key and provisions a local secrets file holding default
  BMC credentials (the stub accepts any basic-auth pair),
- starts `redfish_stub.py` (plain HTTP; the daemon is run with `--insecure bmc`),
- starts the daemon with `--idempotency-file` pointed at a temp database and
  `MAGELLAN_SHUTDOWN_GRACE=60s` so the deliberately blocked in-flight request
  always has time to converge,
- prints one `[PASS]`/`[FAIL]` line per assertion and exits non-zero on any
  failure.

All artifacts (secrets, idempotency DB, process logs) are written to a fresh
temp directory whose path is printed at the start; on failure the driver tails
the daemon and stub logs.

## Files

- `redfish_stub.py` — self-contained Redfish service with controllable Reset
  blocking (`/control/block-reset`, `/control/unblock-reset`) and a
  `/reset-count` introspection endpoint.
- `acceptance_test.py` — the scenario driver described above.
