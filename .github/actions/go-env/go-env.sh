#!/bin/bash
# go-env (rfc GHA-036): pick the Go toolchain and caches for this job.
#   in:  GO_MOD (go.mod path), SHARED (shared cache dir), GITHUB_ENV,
#        GITHUB_PATH, GITHUB_OUTPUT
#   out: source=image|shared|setup-go
# image:  the runner image ships the go.mod version on PATH.
# shared: <SHARED>/go/sdk/<version> (the first job downloads and unpacks it
#         into a temp dir and renames it in place, so concurrent jobs never
#         see a half-unpacked tree).
# Both put GOCACHE/GOMODCACHE on <SHARED>/go (kept across ephemeral runners).
# setup-go: no writable shared cache; the action's step does the rest.
set -euo pipefail
: "${GO_MOD:?}" "${SHARED:?}" "${GITHUB_OUTPUT:?}" "${GITHUB_ENV:?}" "${GITHUB_PATH:?}"

out() { echo "source=$1" >>"$GITHUB_OUTPUT"; echo "go-env: $2"; }

want=go$(awk '$1=="go"{print $2; exit}' "$GO_MOD")
if ! { [ -d "$SHARED" ] && [ -w "$SHARED" ] && mkdir -p "$SHARED/go/build" "$SHARED/go/mod" "$SHARED/go/sdk" 2>/dev/null; }; then
  out setup-go "no writable shared cache at $SHARED: actions/setup-go"
  exit 0
fi
{ echo "GOCACHE=$SHARED/go/build"; echo "GOMODCACHE=$SHARED/go/mod"; echo "GOFLAGS=-modcacherw"; echo "GOTOOLCHAIN=local"; } >>"$GITHUB_ENV"

have=$(go env GOVERSION 2>/dev/null || true)
if [ "$have" = "$want" ]; then
  out image "$have from the runner image, caches in $SHARED/go"
  exit 0
fi

case $(uname -m) in
  x86_64) arch=amd64 ;; aarch64|arm64) arch=arm64 ;;
  *) echo "go-env: unsupported machine $(uname -m)" >&2; exit 1 ;;
esac
sdk="$SHARED/go/sdk/$want.linux-$arch"
if [ ! -x "$sdk/bin/go" ]; then
  tmp=$(mktemp -d "$SHARED/go/sdk/.unpack.XXXXXX")
  trap 'rm -rf "$tmp"' EXIT
  curl -fsSL --retry 3 "https://go.dev/dl/$want.linux-$arch.tar.gz" | tar -xz -C "$tmp"
  # another job may have won the race: keep its copy
  mv -T "$tmp/go" "$sdk" 2>/dev/null || [ -x "$sdk/bin/go" ]
  note="downloaded to"
else
  note="reused from"
fi
echo "$sdk/bin" >>"$GITHUB_PATH"
out shared "$want $note $sdk (image has '${have:-none}'), caches in $SHARED/go"
