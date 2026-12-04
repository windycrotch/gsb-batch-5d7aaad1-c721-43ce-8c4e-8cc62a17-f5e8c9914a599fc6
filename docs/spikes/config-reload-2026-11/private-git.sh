#!/bin/bash
# rfc GHA-029 / CFG-001 live check against a PRIVATE git server: a scratch
# Gitea (docker, 127.0.0.1:3099 HTTP, :2299 SSH) with a private repository,
# a read-only access token and a read-only deploy key. Then:
#   A. fetch: HTTPS + token, SSH + deploy key + known_hosts; refusals:
#      anonymous, wrong token, wrong key, wrong host key
#   B. gitops: a scratch daemon (user: gha-scaleset) bootstrapped ONLY from
#      the private repo (secret in env, no config file on disk); a push to
#      the repo is applied in-process (minRunners 0 -> 1, same pids); the
#      daemon never sees the source secret
# Prints "CHECK <name> ok|FAIL <detail>". Cleans up. Run as root.
# Env: BIN, APPKEY, IMAGE, OUT.
set -u
BIN=${BIN:?}; APPKEY=${APPKEY:?}; IMAGE=${IMAGE:?}; OUT=${OUT:?}
W=/tmp/gha-pg; G=http://127.0.0.1:3099; M=127.0.0.1:19495
exec >>"$OUT" 2>&1
check() { echo "CHECK $1 $2 ${3:-}"; }
DPID=
cleanup() {
  [ -n "$DPID" ] && { kill "$DPID" 2>/dev/null; for _ in $(seq 60); do kill -0 "$DPID" 2>/dev/null || break; sleep 1; done; }
  if [ -s "$W/state/config.yaml" ]; then
    STATE_DIRECTORY=$W/state "$BIN" -config "$W/state/config.yaml" -kill-busy-on-exit >/dev/null 2>&1 & k=$!; sleep 10; kill $k 2>/dev/null; wait $k 2>/dev/null
    "$BIN" -config "$W/state/config.yaml" -delete-scaleset -profile default >/dev/null 2>&1 && echo "scale set deleted"
  fi
  for c in $(docker ps -aq --filter name=gha-pg-); do docker rm -fv "$c" >/dev/null; done
  docker rm -fv gha-pg-gitea >/dev/null 2>&1
  rm -rf "$W"
  echo "cleanup: containers=$(docker ps -aq --filter name=gha-pg- | wc -l) gitea=$(docker ps -aq --filter name=gha-pg-gitea | wc -l)"
}
trap cleanup EXIT
mkdir -p "$W/gitea" "$W/state" "$W/work"; chown 1000:1000 "$W/gitea"; chown gha-scaleset "$W/state"; chmod 755 "$W"

# --- Gitea: private repo, token, deploy key --------------------------------
docker run -d --name gha-pg-gitea -p 127.0.0.1:3099:3000 -p 127.0.0.1:2299:2222 -v "$W/gitea:/var/lib/gitea" \
  -e GITEA__security__INSTALL_LOCK=true -e GITEA__server__ROOT_URL=$G/ -e GITEA__server__SSH_PORT=2299 \
  -e GITEA__server__START_SSH_SERVER=true -e GITEA__service__DISABLE_REGISTRATION=true \
  -e GITEA__database__DB_TYPE=sqlite3 gitea/gitea:1.24-rootless >/dev/null
for _ in $(seq 60); do curl -sf "$G/api/healthz" >/dev/null && break; sleep 1; done
PW=pg-$(head -c 9 /dev/urandom | od -An -tx1 | tr -d ' \n')
docker exec gha-pg-gitea gitea admin user create --username ops --password "$PW" --email ops@example.invalid --admin --must-change-password=false >/dev/null
api() { curl -s -u "ops:$PW" -H 'Content-Type: application/json' "$@"; }
api -X POST "$G/api/v1/user/repos" -d '{"name":"infra","private":true,"default_branch":"main"}' >/dev/null
TOK=$(api -X POST "$G/api/v1/users/ops/tokens" -d '{"name":"ro","scopes":["read:repository"]}' | python3 -c 'import sys,json;print(json.load(sys.stdin)["sha1"])')
ssh-keygen -q -t ed25519 -N '' -f "$W/deploy" -C deploy
ssh-keygen -q -t ed25519 -N '' -f "$W/other" -C other
api -X POST "$G/api/v1/repos/ops/infra/keys" -d "{\"title\":\"ro\",\"key\":\"$(cat "$W/deploy.pub")\",\"read_only\":true}" >/dev/null
# Gitea's built-in SSH server has an RSA host key: scan every type
for _ in $(seq 20); do ssh-keyscan -p 2299 127.0.0.1 2>/dev/null | grep -v '^#' >"$W/known_hosts"; [ -s "$W/known_hosts" ] && break; sleep 1; done
ssh-keygen -q -t rsa -b 2048 -N '' -f "$W/fakehost" -C fake
awk -v k="$(cut -d' ' -f1,2 "$W/fakehost.pub")" '{print $1" "k}' "$W/known_hosts" | head -1 >"$W/known_hosts.bad"
[ -n "$TOK" ] && [ -s "$W/known_hosts" ] && check setup:gitea ok "private repo, token (read:repository), read-only deploy key" || check setup:gitea FAIL "tok=${#TOK} kh=$(wc -c <"$W/known_hosts")"

cfg() { # $1 = minRunners
  cat <<EOF
url: https://github.com/bigbadbyte
name: gha-pg
labels: [gha-pg]
minRunners: $1
maxRunners: 2
app: {clientID: Iv23liEXAMPLEclient1, installationID: 12345678, privateKeyFile: $APPKEY}
runner:
  image: $IMAGE
  namePrefix: gha-pg-
  network: gha-ci
  registries: [docker.io, ghcr.io]
volumes: {shared: {hostPath: ""}, repo: {hostPath: ""}, workflow: {hostPath: ""}}
registryCache: {enabled: true, listen: auto, dir: /srv/gha/registry-cache, storage: {limit: 50GiB}}
metrics: {listen: "$M"}
user: gha-scaleset
EOF
}
push() { # $1 = minRunners
  cd "$W/work" || return
  mkdir -p hosts/bbb && cfg "$1" >hosts/bbb/gha-scaleset.yaml
  git add -A && git -c user.name=ops -c user.email=ops@example.invalid commit -qm "minRunners $1" && git push -q origin main 2>/dev/null
  cd - >/dev/null || return
}
(cd "$W/work" && git init -q -b main && git remote add origin "http://ops:$PW@127.0.0.1:3099/ops/infra.git")
push 0
anon=$(curl -s -o /dev/null -w '%{http_code}' "$G/ops/infra.git/info/refs?service=git-upload-pack")
[ "$anon" = 401 ] || [ "$anon" = 404 ] && check setup:private ok "anonymous HTTP $anon" || check setup:private FAIL "anonymous HTTP $anon"

# --- A. fetch over HTTPS-style token and SSH (the -print-config path) ------
PC=$W/pc.yaml
pc() { rm -f "$PC"; "$BIN" -config "$PC" --config.src.type git --config.src.path hosts/bbb/gha-scaleset.yaml "$@" -print-config 2>&1; }
o=$(GHA_SCALESET_CONFIG_SRC_SECRET="$TOK" pc --config.src.url "$G/ops/infra.git" --config.src.identity ops)
grep -q "minRunners: 0" "$PC" 2>/dev/null && echo "$o" | grep -q "^minRunners=0\|minRunners=0" && check A1:http-token ok "fetched + resolved" || check A1:http-token FAIL "$(echo "$o" | tail -2)"
o=$(pc --config.src.url "$G/ops/infra.git")
echo "$o" | grep -qiE "authentication failed|not found" && [ ! -s "$PC" ] && check A2:http-anonymous-refused ok "$(echo "$o" | grep -oiE '(authentication failed|repository not found)[^"]*' | head -1)" || check A2:http-anonymous-refused FAIL "$(echo "$o" | tail -1)"
o=$(GHA_SCALESET_CONFIG_SRC_SECRET=wrong-token-zz pc --config.src.url "$G/ops/infra.git" --config.src.identity ops)
echo "$o" | grep -qiE "authentication failed|not found" && ! echo "$o" | grep -q wrong-token-zz && check A3:http-wrong-token ok "refused, token not echoed" || check A3:http-wrong-token FAIL "$(echo "$o" | tail -1)"
o=$(pc --config.src.url "ssh://git@127.0.0.1:2299/ops/infra.git" --config.src.secretFile "$W/deploy" --config.src.knownHosts "$W/known_hosts")
grep -q "minRunners: 0" "$PC" 2>/dev/null && check A4:ssh-deploy-key ok || check A4:ssh-deploy-key FAIL "$(echo "$o" | tail -2)"
o=$(pc --config.src.url "ssh://git@127.0.0.1:2299/ops/infra.git" --config.src.secretFile "$W/other" --config.src.knownHosts "$W/known_hosts")
echo "$o" | grep -q "authentication failed" && check A5:ssh-wrong-key ok || check A5:ssh-wrong-key FAIL "$(echo "$o" | tail -1)"
o=$(pc --config.src.url "ssh://git@127.0.0.1:2299/ops/infra.git" --config.src.secretFile "$W/deploy" --config.src.knownHosts "$W/known_hosts.bad")
echo "$o" | grep -qiE "HOST KEY MISMATCH|knownHosts" && check A6:ssh-host-key-mismatch ok || check A6:ssh-host-key-mismatch FAIL "$(echo "$o" | tail -1)"
o=$(pc --config.src.url "git@127.0.0.1:ops/infra.git" --config.src.secretFile "$W/deploy" --config.src.knownHosts "$W/known_hosts")
check A7:scp-form info "$(echo "$o" | grep -oE 'error[^"]{0,90}|minRunners=0' | head -1) (port 22 implied: expected to fail here)"

# --- B. gitops: daemon bootstrapped only from the private repo --------------
export GHA_SCALESET_CONFIG_SRC_SECRET="$TOK"
STATE_DIRECTORY=$W/state "$BIN" -config "$W/state/config.yaml" \
  --config.src.type git --config.src.url "$G/ops/infra.git" --config.src.identity ops \
  --config.src.path hosts/bbb/gha-scaleset.yaml --config.interval 10s >"$W/d.log" 2>&1 &
DPID=$!
unset GHA_SCALESET_CONFIG_SRC_SECRET
for _ in $(seq 120); do grep -q 'msg=listening' "$W/d.log" && break; sleep 1; done
grep -q 'msg="config fetched"' "$W/d.log" && grep -q 'msg=listening' "$W/d.log" && check B1:bootstrap-from-private-repo ok "$(grep -oE 'version=[0-9a-f]{12}' "$W/d.log" | head -1)" || check B1:bootstrap-from-private-repo FAIL "$(sed -E 's/^time=[^ ]+ //' "$W/d.log" | grep -E 'ERROR|fatal' | head -2)"
[ "$(stat -c %a "$W/state/config.yaml" 2>/dev/null)" = 600 ] && check B2:mirror-0600 ok || check B2:mirror-0600 FAIL
child=$(pgrep -u gha-scaleset -f "$BIN -config $W/state/config.yaml" | head -1)
[ -n "$child" ] && ! tr '\0' '\n' </proc/"$child"/environ | grep -q "$TOK" && check B3:child-never-sees-secret ok "pid $child" || check B3:child-never-sees-secret FAIL "child=$child"
[ -n "$child" ] && ! grep -rqs "$TOK" "$W/state" && check B4:secret-not-on-disk ok || check B4:secret-not-on-disk FAIL
push 1
for _ in $(seq 60); do [ "$(docker ps -q --filter name=gha-pg- | wc -l)" -ge 1 ] && break; sleep 2; done
[ "$(docker ps -q --filter name=gha-pg- | wc -l)" -ge 1 ] && check B5:push-applied-live ok "warm runner after the push" || check B5:push-applied-live FAIL "$(sed -E 's/^time=[^ ]+ //' "$W/d.log" | grep -iE 'config|ERROR' | tail -3)"
[ "$(pgrep -u gha-scaleset -f "$BIN -config $W/state/config.yaml" | head -1)" = "$child" ] && kill -0 "$DPID" && check B6:no-restart ok || check B6:no-restart FAIL
for _ in $(seq 30); do grep -q "minRunners: 1" "$W/state/config.yaml" && break; sleep 1; done
grep -q "minRunners: 1" "$W/state/config.yaml" && check B7:mirror-updated ok || check B7:mirror-updated FAIL
sed -E 's/^time=[^ ]+ //' "$W/d.log" | grep -E 'config reloaded' | head -1 | cut -c1-220
echo DONE
