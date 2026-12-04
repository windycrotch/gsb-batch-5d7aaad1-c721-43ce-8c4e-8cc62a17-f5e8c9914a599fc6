#!/bin/bash
# rfc GHA-028 live check on bbb-invoices: the daemon pulls runner.image with
# runner.imageAuth from a password-protected registry. A scratch registry:3
# (htpasswd) on 127.0.0.1:5099 holds a copy of the released runner image;
# a scratch config (user: gha-scaleset, like prod) runs -check:
#   1. no imageAuth           -> preflight fails (unauthorized), clear error
#   2. imageAuth, wrong pass  -> fails, error names the user, not the secret
#   3. imageAuth via env      -> preflight pulls, ok (sysbox-runc and host)
#   4. passwordFile, user:    -> ok; the child never reads the file (handoff)
# Prints "CHECK <name> ok|FAIL <detail>". Cleans up. Run as root.
# Env: BIN, APPKEY, SRC_IMAGE (a local image to copy), OUT.
set -u
BIN=${BIN:?}; APPKEY=${APPKEY:?}; SRC=${SRC_IMAGE:?}; OUT=${OUT:?}
W=/tmp/gha-pi; R=127.0.0.1:5099; IMG=$R/gha-runner-private:probe
PW='pi-'$(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n')
exec >>"$OUT" 2>&1
check() { echo "CHECK $1 $2 ${3:-}"; }
cleanup() {
  docker rm -fv gha-pi-registry >/dev/null 2>&1
  docker rmi -f "$IMG" >/dev/null 2>&1
  docker logout "$R" >/dev/null 2>&1
  rm -rf "$W"
  echo "cleanup: registry=$(docker ps -aq --filter name=gha-pi-registry | wc -l) image=$(docker images -q "$IMG" | wc -l)"
}
trap cleanup EXIT
mkdir -p "$W/auth" "$W/state"; chmod 755 "$W"; chown gha-scaleset "$W/state"
docker run --rm --entrypoint htpasswd httpd:2-alpine -Bbn probe "$PW" >"$W/auth/htpasswd" 2>/dev/null \
  || printf 'probe:%s\n' "$(openssl passwd -apr1 "$PW")" >"$W/auth/htpasswd"
docker run -d --name gha-pi-registry -p "$R:5000" -v "$W/auth:/auth:ro" \
  -e REGISTRY_AUTH=htpasswd -e REGISTRY_AUTH_HTPASSWD_REALM=probe -e REGISTRY_AUTH_HTPASSWD_PATH=/auth/htpasswd \
  registry:3 >/dev/null
for _ in $(seq 30); do curl -s -o /dev/null -w '%{http_code}' "http://$R/v2/" | grep -q 401 && break; sleep 1; done
echo "$PW" | docker login "$R" -u probe --password-stdin >/dev/null && docker tag "$SRC" "$IMG" && docker push -q "$IMG" >/dev/null \
  && docker logout "$R" >/dev/null && docker rmi "$IMG" >/dev/null
[ -z "$(docker images -q "$IMG")" ] && check setup:image-only-in-registry ok || check setup:image-only-in-registry FAIL
curl -s -o /dev/null -w '%{http_code}' "http://$R/v2/gha-runner-private/manifests/probe" | grep -q 401 \
  && check setup:anonymous-refused ok || check setup:anonymous-refused FAIL

cfg() { # $1 runtime, $2 extra runner yaml
  cat >"$W/c.yaml" <<EOF
url: https://github.com/bigbadbyte
name: gha-pi
labels: [gha-pi]
maxRunners: 1
app: {clientID: Iv23liEXAMPLEclient1, installationID: 12345678, privateKeyFile: $APPKEY}
runner:
  image: $IMG
  runtime: $1
  allowedRuntimes: [sysbox-runc, host]
  network: gha-ci
$2
volumes: {shared: {hostPath: ""}, repo: {hostPath: ""}, workflow: {hostPath: ""}}
registryCache: {enabled: true, listen: auto, dir: /srv/gha/registry-cache, storage: {limit: 50GiB}}
metrics: {listen: "127.0.0.1:19481"}
user: gha-scaleset
EOF
  chmod 600 "$W/c.yaml"
}
run() { STATE_DIRECTORY=$W/state env "$@" "$BIN" -config "$W/c.yaml" -check 2>&1 | sed -E 's/^time=[^ ]+ //'; }
gone() { docker rmi -f "$IMG" >/dev/null 2>&1; true; }

gone; cfg sysbox-runc ""
o=$(run); echo "$o" | grep -q "preflight ok" && check 1:no-auth-refused FAIL "pulled without auth" \
  || { echo "$o" | grep -qiE "unauthorized|denied|no basic auth" && check 1:no-auth-refused ok "$(echo "$o" | grep -oiE 'runner image [^"]{0,140}' | head -1)" || check 1:no-auth-refused FAIL "$(echo "$o" | tail -2)"; }

gone; cfg sysbox-runc "  imageAuth: {username: probe}"
o=$(run GHA_SCALESET_RUNNER_IMAGEAUTH_PASSWORD=wrong-secret-xyz)
echo "$o" | grep -q "wrong-secret-xyz\|$PW" && check 2:secret-not-in-output FAIL || check 2:secret-not-in-output ok
echo "$o" | grep -q "(as probe)" && check 2:error-names-user ok || check 2:error-names-user FAIL "$(echo "$o" | grep -i error | tail -1 | cut -c1-200)"

for rt in sysbox-runc host; do
  gone; cfg $rt "  imageAuth: {username: probe}"
  o=$(run GHA_SCALESET_RUNNER_IMAGEAUTH_PASSWORD="$PW")
  echo "$o" | grep -q "preflight ok" && check 3:env-auth-$rt ok || check 3:env-auth-$rt FAIL "$(echo "$o" | grep -iE 'error|fail' | tail -1 | cut -c1-220)"
  echo "$o" | grep -q "$PW" && check 3:secret-not-in-output-$rt FAIL || check 3:secret-not-in-output-$rt ok
done

gone; printf '%s\n' "$PW" >"$W/pw"; chmod 600 "$W/pw"
cfg sysbox-runc "  imageAuth: {username: probe, passwordFile: $W/pw}"
o=$(run)
echo "$o" | grep -q "preflight ok" && check 4:passwordFile-user ok || check 4:passwordFile-user FAIL "$(echo "$o" | grep -iE 'error|fail' | tail -1 | cut -c1-220)"
sudo -u gha-scaleset cat "$W/pw" >/dev/null 2>&1 && check 4:file-unreadable-by-daemon-user FAIL || check 4:file-unreadable-by-daemon-user ok
echo DONE
