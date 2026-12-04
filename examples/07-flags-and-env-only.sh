#!/bin/sh
# 07 - No config file: everything via flags and environment.
#
# Every key is a --<dotted.key> flag and a RUNBOX_<KEY> env variable
# (dots -> underscores, upper-case). Precedence: defaults < file < env < flags.
# Lists are comma-separated; an empty value clears the list (--labels '').
#
# Handy for containers/systemd drop-ins and for overriding one value of a file:
#   runbox -config /etc/runbox/config.yaml --maxRunners 1
#
# Lists of objects (registryCache.rules) take JSON on the CLI/env:
#   --registryCache.rules '[{"match":"^docker\\.io/library/postgres$","eviction":{"pin":true}}]'
#
# Inspect the merged result without starting:  ... -print-config
# Validate config + docker + GitHub credentials: ... -check

export RUNBOX_APP_PRIVATEKEYFILE=/etc/runbox/app.pem
# A private runner image (rfc GHA-028): the secret from env, never on the CLI
# (the process list). Add: --runner.imageAuth.username <user>
# export RUNBOX_RUNNER_IMAGEAUTH_PASSWORD=ghp_...

exec runbox \
  --url https://github.com/bigbadbyte \
  --name bbb-ci \
  --labels self-hosted,linux,x64 \
  --maxRunners 4 \
  --app.clientID Iv23liEXAMPLEclient1 \
  --app.installationID 12345678 \
  --runner.resources.max.cpus 4 \
  --runner.resources.max.memoryMB 10240 \
  --volumes.shared.hostPath /srv/runbox/shared \
  --volumes.repo.hostPath /srv/runbox/repos \
  --volumes.repo.mountPath /mnt/repo \
  --volumes.workflow.hostPath /srv/runbox/workflows \
  --runner.registries docker.io,ghcr.io \
  --registryCache.enabled true \
  --registryCache.storage.limit 30GiB \
  --registryCache.eviction.maxAge 14d \
  --registryCache.rules '[{"match":"^ghcr\\.io/bigbadbyte/.+-pr-","eviction":{"maxAge":"1d"},"staleMaxAge":"1d"}]' \
  --user runbox \
  --logFormat json \
  "$@"
