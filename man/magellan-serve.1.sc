magellan-serve(1) "magellan" "OpenCHAMI"

# NAME

magellan serve - Run magellan as a long-lived BMC service (REST API)

# SYNOPSIS

*magellan serve* [OPTIONS]

# DESCRIPTION

The magellan serve command runs magellan as a persistent daemon exposing a REST
API for BMC inventory and power operations. The server runs until it receives
SIGINT or SIGTERM, then drains in-flight requests. The API is backed by the same
shared core as the CLI, so behavior is consistent across front-ends.

# OPTIONS

*--host* _host_
	Host/IP to bind (default: all interfaces)

*--port* _port_
	Port to listen on (default: 8500)

*--tls-cert* _file_
	Path to TLS certificate (enables HTTPS when set with --tls-key)

*--tls-key* _file_
	Path to TLS private key

*--auth-token* _token_
	Require this bearer token on /v1 routes (auth disabled when empty)

*--secrets-file* _file_
	Path to the node secrets file (used to resolve BMC credentials)

*--idempotency-file* _file_
	Path to the SQLite database that stores power-write idempotency records.
	Completed records survive a daemon restart so a retried key can never
	re-execute a power action. Defaults to a per-user state file
	(*$XDG_STATE_HOME/magellan/power-idempotency.db*); set to an empty string to
	keep records in memory only (they are lost on restart).

*--idempotency-ttl* _duration_
	How long a completed idempotency record remains valid (default: 24h). A key
	replayed after its TTL is treated as a new request.

*-i, --insecure* _scope_
	Skip TLS certificate verification for the given scope: *none* (verify
	everywhere, the default), *bmc* (BMC connections), *secrets* (the secret
	manager connection), or *both*. The bare form *-i*/*--insecure* (and the
	*true* alias) means *bmc*; *false* means *none*.

*--vendor* _name_
	Force a vendor plugin instead of auto-detecting the BMC vendor for every
	request served by the daemon. Accepted values are *generic*, *hpe*, *dell*,
	*supermicro*, *cray*, and *lenovo* (case-insensitive). Use *generic* to
	bypass vendor plugins entirely. When this flag is not set, the vendor plugin
	is auto-detected per BMC. An unrecognized value is an error and causes the
	daemon to exit at startup.

# ENVIRONMENT VARIABLES

- *SERVER_HOST* / *HOST*: Host/IP to bind
- *SERVER_PORT* / *PORT*: Port to listen on
- *SERVER_TLS_CERT* / *TLS_CERT*: TLS certificate path
- *SERVER_TLS_KEY* / *TLS_KEY*: TLS private key path
- *SERVER_AUTH_TOKEN* / *AUTH_TOKEN*: Bearer token required for /v1 routes
- *SERVER_VENDOR*: Vendor plugin to force for all requests
- *SECRETS_FILE*: Path to node secrets file
- *SERVER_IDEMPOTENCY_FILE* / *IDEMPOTENCY_FILE*: SQLite file for power-write idempotency records
- *SERVER_IDEMPOTENCY_TTL* / *IDEMPOTENCY_TTL*: Idempotency record validity window (e.g. 24h)
- *MAGELLAN_SHUTDOWN_GRACE*: Override the graceful-shutdown drain window (duration; mainly for testing)
- *INSECURE*: TLS verification scope (none, bmc, secrets, both; *true*/*false* accepted)

# AUTHENTICATION

When *--auth-token* is set, all requests to /v1/\* must include an
Authorization: Bearer <token> header. Liveness/readiness endpoints (/healthz,
/readyz) are unauthenticated. For simple testing, generate a token with
tokensmith (https://github.com/OpenCHAMI/tokensmith):

```
token=$(tokensmith --duration 1h)
curl -H "Authorization: Bearer $token" http://localhost:8500/v1/... or https:// if TLS enabled
```

# API ENDPOINTS

## GET /healthz

Liveness probe. Returns 200 OK when the server is running.

Example:

```
curl -s http://localhost:8500/healthz
```

Response:

```
{"status":"ok"}
```

## GET /readyz

Readiness probe. Returns 200 OK when the server is ready.

Example:

```
curl -s http://localhost:8500/readyz
```

Response:

```
{"status":"ready"}
```

## POST /v1/inventory

Crawl one or more BMCs for Redfish inventory. The response is the same
collect-format JSON array emitted by *magellan collect*, so it can be piped
directly into *magellan send*.

Request headers:
- *Content-Type*: application/json
- *Authorization*: Bearer <token> (required if auth enabled)

Body (any of the following):

Single BMC:

```
{
	"bmc": "https://127.0.0.1:5000"
}
```

Multiple BMCs:

```
{
	"bmcs": ["https://172.16.0.10", "https://172.16.0.11"]
}
```

Bare JSON array of BMC URLs:

```
["https://172.16.0.10", "https://172.16.0.11"]
```

Body fields:

- *bmc* (string, optional): a single BMC base URL
- *bmcs* (array of strings, optional): multiple BMC base URLs

At least one BMC is required (via *bmc*, *bmcs*, or a bare array); otherwise a 400 is returned.

Example:

```
curl -s -X POST http://localhost:8500/v1/inventory \\
	-H "Authorization: Bearer $token" \\
	-H "Content-Type: application/json" \\
	-d '{"bmcs":["https://172.16.0.10","https://172.16.0.11"]}'
```

Response headers: *Content-Type*: application/json

Response (200): a JSON array of collect-format objects, ready for *magellan send*:

```
[
	{
		"ID": "x1000c0s0b0",
		"FQDN": "172.16.0.10",
		"User": "admin",
		"Systems": [...],
		"Managers": [...],
		"SchemaVersion": 1
	}
]
```

Pipe straight into *magellan send*:

```
curl -s -X POST http://localhost:8500/v1/inventory \\
	-H "Authorization: Bearer $token" \\
	-H "Content-Type: application/json" \\
	-d '{"bmc":"https://172.16.0.10"}' | magellan send -d @- https://smd.example.com
```

Errors: 400 (missing/invalid body or no BMCs), 401 (bad token), 502 (BMC failure).

## GET /v1/power

Get current power state of a ComputerSystem.

Query parameters:

- *bmc* (required): BMC base URL
- *system* (required): ComputerSystem Redfish ID

Headers:

- *Authorization*: Bearer <token> (required if auth enabled)

Example:

```
curl -s "http://localhost:8500/v1/power?bmc=https://127.0.0.1:5000&system=Node0" \\
	-H "Authorization: Bearer $token"
```

Example with curl flags:

```
curl -s -G http://localhost:8500/v1/power \\
	-H "Authorization: Bearer $token" \\
	--data-urlencode "bmc=https://127.0.0.1:5000" \\
	--data-urlencode "system=Node0"
```

Response (200):

```
{
	"bmc": "https://127.0.0.1:5000",
	"system": "Node0",
	"powerState": "On"
}
```

## GET /v1/power/reset-types

Get supported reset types for a ComputerSystem.

Query parameters:

- *bmc* (required): BMC base URL
- *system* (required): ComputerSystem Redfish ID

Headers:

- *Authorization*: Bearer <token> (required if auth enabled)

Example:

```
curl -s "http://localhost:8500/v1/power/reset-types?bmc=https://127.0.0.1:5000&system=Node0" \\
	-H "Authorization: Bearer $token"
```

Example with curl flags:

```
curl -s -G http://localhost:8500/v1/power/reset-types \\
	-H "Authorization: Bearer $token" \\
	--data-urlencode "bmc=https://127.0.0.1:5000" \\
	--data-urlencode "system=Node0"
```

Response (200):

```
{
	"bmc": "https://127.0.0.1:5000",
	"system": "Node0",
	"resetTypes": ["On", "ForceOff", "GracefulShutdown", "ForceRestart", "Nmi"]
}
```

## POST /v1/power

Issue a power operation or raw reset, optionally confirming the resulting state.

Headers:

- *Content-Type*: application/json
- *Authorization*: Bearer <token> (required if auth enabled)

Body (vendor-neutral operation, optional wait):

```
{
	"bmc": "https://127.0.0.1:5000",
	"system": "Node0",
	"operation": "off",
	"wait": true,
	"timeoutSeconds": 120
}
```

Body (raw reset type):

```
{
	"bmc": "https://127.0.0.1:5000",
	"system": "Node0",
	"resetType": "ForceRestart"
}
```

Fields:

- *bmc* (required): BMC base URL
- *system* (required): ComputerSystem Redfish ID
- *operation* or *resetType* (exactly one required): vendor-neutral operation name or raw Redfish ResetType
- *wait* (optional): if true with operation, confirms transition to expected state
- *timeoutSeconds* (optional): timeout for wait confirmation
- *idempotencyKey* (optional): caller-generated key making the write idempotent; see IDEMPOTENCY

Vendor-neutral operations: on, off, soft-off, force-off, soft-restart, hard-restart, init.

Responses:

- 202 Accepted: operation issued (may not be confirmed)
- 200 OK: operation issued and confirmed
- 400 Bad Request: invalid/missing fields, unknown operation, or *wait* with *resetType*
- 409 Conflict: an *idempotencyKey* was reused with a different target or action
- 401 Unauthorized: missing/invalid bearer token (if auth enabled)
- 422 Unprocessable Entity: operation not supported by the target
- 502 Bad Gateway: BMC operation failed
- 503 Service Unavailable: the daemon is shutting down and no longer accepts new power writes

Response headers: *Content-Type*: application/json. Keyed responses also carry
*Idempotency-Key*, and replays/in-flight merges carry *Idempotency-Replay: true*.

Response bodies:

```
{"issued": true, "operation": "off"}
{"issued": true, "resetType": "ForceRestart"}
{"operation": "off", "status": "...", "finalState": "Off", "escalated": false, "escalatedTo": ""}
```

The last form is returned when *wait* is true.

Example (graceful off with confirmation):

```
curl -s -X POST http://localhost:8500/v1/power \\
	-H "Authorization: Bearer $token" \\
	-H "Content-Type: application/json" \\
	-d '{"bmc":"https://127.0.0.1:5000","system":"Node0","operation":"off","wait":true}'
```

# IDEMPOTENCY

Upstream tools may retry a power write after a network hiccup, and several tools
may target the same node concurrently. Without protection each retry would issue
another Redfish Reset and could reboot a machine repeatedly. Add an
*idempotencyKey* (any string you generate, e.g. a UUID) to the request body to
make the write idempotent:

- The first submission of a key executes the BMC action exactly once and stores
  its terminal response.
- Repeating the same key within its validity window (see *--idempotency-ttl*)
  returns the stored response byte-for-byte without another BMC action.
- A request that arrives while the first is still executing waits for and
  reuses its result instead of issuing a parallel action.
- Reusing a key with a different *bmc*, *system*, *operation*/*resetType*, or
  *wait* value is rejected with 409 Conflict.
- Records are persisted in the SQLite idempotency database, so a retried key
  after a daemon restart still cannot re-execute the action. A request whose
  leader process died before recording an outcome is recovered on the next
  start as an honest 202 "issued but unconfirmed" result rather than retried.
- An unconfirmable outcome (e.g. a *wait* that times out, or a restart whose
  final state is indistinguishable from its start) is reported as 202 with an
  explicit *status*, never disguised as success or failure.
- Requests without an *idempotencyKey* keep their original, non-idempotent
  behavior. During shutdown they are refused with 503.

Example (idempotent, retry-safe power-on):

```
curl -s -X POST http://localhost:8500/v1/power \\
	-H "Content-Type: application/json" \\
	-d '{"bmc":"https://127.0.0.1:5000","system":"Node0","operation":"on","idempotencyKey":"7f3a1c9e-2b4d-4f6a-9c11-0d5e7a2b8c3f"}'
```

# GRACEFUL SHUTDOWN

On SIGINT/SIGTERM the daemon stops accepting new power write requests (503 for
unknown keys) while it drains in-flight work. Replays and in-flight merges of
known keys still converge, and /healthz, /readyz, and the read-only power
endpoints keep answering until the listener closes. Requests still unfinished
when the grace period expires leave idempotency records that are recovered on
the next start as issued-but-unconfirmed.

# ERROR RESPONSES

Errors return JSON:

```
{"error": "message"}
```

Common cases: missing query params (400), unknown operation (400), missing/invalid token (401), unsupported operation (422), BMC connectivity/Redfish errors (502).

# TLS VERIFICATION

The daemon connects to BMCs using the URLs provided in requests. By default, TLS
certificate verification is performed. To skip verification (e.g. self-signed
certificates), start the daemon with *--insecure* (global) or pass
*insecure=true* as a query parameter or set the *X-Magellan-Insecure* header to
a truthy value (*true*, *1*, *t*, *yes*, *y*, *on*) on a per-request basis.

```
magellan serve --insecure --port 8500
curl -X POST "http://localhost:8500/v1/inventory?insecure=true" \\
	-H "Content-Type: application/json" \\
	-d '{"bmc":"https://127.0.0.1:5000"}'
```

# VENDOR SELECTION

magellan supports vendor-specific BMC behavior through a plugin system. By
default the daemon auto-detects each BMC's vendor and applies the matching
plugin. Pass *--vendor* (or set *SERVER_VENDOR*) to force a specific plugin for
every request instead:

- *generic*: bypass all vendor plugins and use only the built-in Redfish behavior
- *hpe*, *dell*, *supermicro*, *cray*, *lenovo*: force that vendor's plugin

An unrecognized value is a hard error: the daemon exits at startup rather than
silently falling back to the generic plugin.

```
magellan serve --vendor hpe --port 8500
SERVER_VENDOR=hpe magellan serve
```

# EXAMPLES

Start with HTTPS and token:

```
magellan serve --port 8500 --tls-cert cert.pem --tls-key key.pem --auth-token "$TOKEN"
```

Start on localhost, insecure (dev only):

```
magellan serve --host 127.0.0.1 --port 8080 --insecure
```

Start with the default port (8500) and a secrets file:

```
magellan serve --secrets-file secrets.json
```

Configure with environment variables:

```
SERVER_PORT=9000 SERVER_AUTH_TOKEN="$TOKEN" magellan serve
```

# SEE ALSO

*magellan*(1), *magellan-collect*(1), *magellan-power*(1), *magellan-settings*(1),
*magellan-send*(1)

