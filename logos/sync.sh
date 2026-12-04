#!/usr/bin/env sh
# Copy the generated brand assets into the embedded static directory.
set -eu
cd "$(dirname "$0")"
cp banner.svg favicon.svg icon.svg lockup.svg lockup-dark.svg lockup-auth.svg lockup-auth-dark.svg logo.svg ../internal/web/static/brand/
