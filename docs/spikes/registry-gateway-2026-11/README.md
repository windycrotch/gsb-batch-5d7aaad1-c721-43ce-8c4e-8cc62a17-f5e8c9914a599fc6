# Registry gateway spike (2026-11-05)

Prototype for rfc [GHA-006](../../../rfc/archive/GHA-006-registry-caches.md).
Not production code; its own Go module, outside the tool's build and CI.

| Path | What |
|---|---|
| `gateway/` | caching pull-through gateway: per-runner tokens in the path, per-runner upstream auth, grant model, content-addressed cache |
| `credhelper/` | `docker-credential-gha`: Docker credential helper that stores locally and relays logins to the gateway |
| `gwtest.sh` | end-to-end test on a Sysbox host (root, scratch ports 15100/15500, cleans up after itself) |
| `job-setup.sh`, `buildx.sh` | what the runner entrypoint would configure; buildx check |
| `front.py`, `build-private.sh` | fake Basic-auth private registry and its test image |
| `results-bbb-invoices-2026-11-05.txt` | output of the passing run |

Run: build `gateway`, `docker-credential-gha` and `crane`
(`github.com/google/go-containerregistry/cmd/crane`) for linux/amd64, copy
them with the scripts to `$SPIKE`, optionally put a read-only registry token
in `$SEC/ghcr.{user,token}`, then `sudo SPIKE=... SEC=... OUT=... bash gwtest.sh`.
Delete the token afterwards.
