#!/bin/bash
# What the runner image entrypoint would do for the gateway (spike version).
# Env: GHA_GATEWAY_URL, GHA_GATEWAY_TOKEN, PRIV (fake private registry host:port).
set -eu
install -m 0755 /spike/docker-credential-gha /usr/local/bin/docker-credential-gha
# gateway URL + token for the credential helper: readable by the runner user only
install -d -m 0700 -o runner -g runner /home/runner/.config/gha
printf 'GHA_GATEWAY_URL=%s\nGHA_GATEWAY_TOKEN=%s\n' "$GHA_GATEWAY_URL" "$GHA_GATEWAY_TOKEN" >/home/runner/.config/gha/gateway.env
chown runner:runner /home/runner/.config/gha/gateway.env && chmod 0600 /home/runner/.config/gha/gateway.env
# one mirror per registry, through the gateway, registry + runner token in the path
for r in docker.io ghcr.io "$PRIV"; do
  srv=https://$r
  [ "$r" = docker.io ] && srv=https://registry-1.docker.io
  [ "$r" = "$PRIV" ] && srv=http://$r
  mkdir -p "/etc/docker/certs.d/$r"
  cat >"/etc/docker/certs.d/$r/hosts.toml" <<EOF
server = "$srv"
[host."$GHA_GATEWAY_URL/v2/r/$GHA_GATEWAY_TOKEN/$r"]
  capabilities = ["pull", "resolve"]
  override_path = true
EOF
done
echo "{\"insecure-registries\":[\"$PRIV\"]}" >/etc/docker/daemon.json
install -d -m 0700 -o runner -g runner /home/runner/.docker
echo '{"credsStore":"gha"}' >/home/runner/.docker/config.json
chown runner:runner /home/runner/.docker/config.json
dockerd --group docker >/var/log/dockerd.log 2>&1 &
for _ in $(seq 60); do docker info >/dev/null 2>&1 && break; sleep 0.5; done
