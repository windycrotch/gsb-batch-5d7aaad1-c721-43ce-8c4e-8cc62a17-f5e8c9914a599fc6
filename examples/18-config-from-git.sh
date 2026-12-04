#!/bin/sh
# 18 - Config from git, reloaded in-process (rfc GHA-029).
#
# Bootstrap a host with only the binary, its secrets in env, and this
# command. The config document lives in a repository; runbox fetches
# it at start and every config.interval (and on SIGHUP: systemctl reload),
# writes it to -config (0600, the fallback when git is unreachable) and
# applies changes without a restart where possible (see -h "Config reload").
#
# config.* is command line / env only: a config file can't set it.
# Never put secrets in the repository: reference host files, or set them in
# env (the App key, runner image password, the source token below).
#
# As a systemd drop-in (systemctl edit runbox):
#   [Service]
#   Environment=RUNBOX_CONFIG_SRC_TYPE=git
#   Environment=RUNBOX_CONFIG_SRC_URL=https://github.com/bigbadbyte/infra
#   Environment=RUNBOX_CONFIG_SRC_PATH=hosts/bbb-invoices/runbox.yaml
#   EnvironmentFile=/etc/runbox/secrets.env   # RUNBOX_CONFIG_SRC_SECRET=..., 0600

# Fine-grained GitHub token, Contents: read on that one repository.
export RUNBOX_CONFIG_SRC_SECRET="${RUNBOX_CONFIG_SRC_SECRET:?}"
# The App key in env too, so the repository can say nothing about it.
export RUNBOX_APP_PRIVATEKEY="${RUNBOX_APP_PRIVATEKEY:?}"

exec runbox \
  -config /etc/runbox/config.yaml \
  --config.src.type git \
  --config.src.url https://github.com/bigbadbyte/infra \
  --config.src.ref main \
  --config.src.path hosts/bbb-invoices/runbox.yaml \
  --config.src.origins 'https://github\.com/bigbadbyte/infra' \
  --config.interval 5m \
  --config.timeout 30s \
  "$@"

# SSH instead of HTTPS (deploy key, read-only):
#   --config.src.url git@github.com:bigbadbyte/infra.git
#   --config.src.secretFile /etc/runbox/deploy-key   (or RUNBOX_CONFIG_SRC_SECRET)
#   --config.src.knownHosts /etc/runbox/known_hosts  (ssh-keyscan github.com, verified)
#   --config.src.identity git
