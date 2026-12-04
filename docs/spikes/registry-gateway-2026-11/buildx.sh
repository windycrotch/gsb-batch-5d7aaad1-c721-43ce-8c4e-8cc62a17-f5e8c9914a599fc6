#!/bin/bash
# buildx (docker-container driver) with a buildkitd.toml mirror pointing at the
# gateway path for the fake private registry. Runs as the runner user.
set -u
. "$HOME/.config/gha/gateway.env"
gw=${GHA_GATEWAY_URL#http://}
cat >/tmp/bk.toml <<EOF
[registry."$PRIV"]
  http = true
  mirrors = ["$gw/v2/r/$GHA_GATEWAY_TOKEN/$PRIV"]
[registry."$gw"]
  http = true
EOF
docker buildx rm bx >/dev/null 2>&1
docker buildx create --name bx --driver docker-container --driver-opt network=host --buildkitd-config /tmp/bk.toml >/dev/null 2>&1
timeout 240 docker buildx build --builder bx -q /tmp/b >/dev/null 2>&1
echo "buildx-rc=$?"
docker buildx rm bx >/dev/null 2>&1
