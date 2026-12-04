#!/usr/bin/env bash
# Builds the Kache binary and runs the standalone end-to-end verification
# sample (verify/e2e_check.py) against a real process.
#
# Usage: bash verify/run_e2e.sh
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
RUN_DIR="$ROOT/verify/run"
mkdir -p "$RUN_DIR"

# The evaluation sandbox may keep the module cache under the workbench
# config-home; fall back to the machine-wide cache if the default is empty.
if [ -z "${GOMODCACHE:-}" ] && [ -d "/c/Users/admin/go/pkg/mod/github.com" ]; then
  export GOMODCACHE='C:\Users\admin\go\pkg\mod'
  export GOPROXY=off
fi

EXE="$RUN_DIR/kache-e2e.exe"
echo "==> building $EXE"
( cd "$ROOT" && go build -o "$EXE" . )

# Start from a clean data directory so the sample is reproducible.
rm -rf "$RUN_DIR/data"

echo "==> running end-to-end checks"
python "$ROOT/verify/e2e_check.py" --exe "$EXE" --workdir "$RUN_DIR/data"
