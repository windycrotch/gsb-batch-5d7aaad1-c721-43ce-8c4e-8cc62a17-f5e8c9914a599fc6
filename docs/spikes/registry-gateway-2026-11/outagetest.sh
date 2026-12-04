#!/bin/bash
# GHA-007 live check: registry outage with a warm cache. Scratch gateway as an
# unprivileged throwaway user (uid 65533), scratch ports; the "outage" is an
# OUTPUT reject for that uid only (prod and the real gateway unaffected).
# Runs on the host as root. Env: BIN (gha-scaleset under test), OUT.
set -u
BIN=${BIN:?}; OUT=${OUT:?}; W=/tmp/gw-outage/work; PORT=15500; UIDT=65533
exec >>"$OUT/outage.out" 2>&1
res() { echo "RESULT $*"; }
kill_exact() { local p; for p in $(pgrep -f "^$1"); do [ "$p" != $$ ] && kill "$p" 2>/dev/null; done; }
cleanup() {
  kill_exact "$BIN gateway "
  while iptables -D OUTPUT -m owner --uid-owner $UIDT -p tcp --dport 443 -j REJECT --reject-with tcp-reset 2>/dev/null; do :; done
  echo "cleanup: outage rule $(iptables -S OUTPUT | grep -c "uid-owner $UIDT")"
}
trap cleanup EXIT
rm -rf "$W"; mkdir -p "$W/cache" "$W/ctl"; chown -R $UIDT:$UIDT "$W"; chmod 755 /tmp/gw-outage "$W"
cat >"$W/gw.yaml" <<EOF
url: https://github.com/bigbadbyte
app: {clientID: Iv1.x, installationID: 1, privateKeyFile: /nonexistent/app.pem}
gateway: {enabled: true, listen: "127.0.0.1:$PORT", control: $W/ctl/c.sock, dir: $W/cache, storage: {limit: 1GiB}, upstreamTimeout: 5s}
runner: {registries: [ghcr.io]}
EOF
chmod 644 "$W/gw.yaml"
setpriv --reuid=$UIDT --regid=$UIDT --clear-groups "$BIN" gateway -config "$W/gw.yaml" >"$W/gw.log" 2>&1 &
for _ in $(seq 40); do [ -S "$W/ctl/c.sock" ] && break; sleep 0.3; done
ctl() { curl -s --unix-socket "$W/ctl/c.sock" "$@"; }
TA=outageAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA; TB=outageBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB
ctl -X PUT http://gw/runners/$TA -o /dev/null; ctl -X PUT http://gw/runners/$TB -o /dev/null
B=http://127.0.0.1:$PORT/v2/r
A="Accept: application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json"
pull() { # <token> -> http code of index manifest + all amd64 layers
  local tok=$1 code m l
  code=$(curl -s -o "$W/idx" -w '%{http_code}' -H "$A" "$B/$tok/ghcr.io/containerd/busybox/manifests/1.36")
  [ "$code" = 200 ] || { echo "$code"; return; }
  m=$(python3 -c 'import json;d=json.load(open("'"$W/idx"'"));print([x["digest"] for x in d["manifests"] if x["platform"]["architecture"]=="amd64"][0])')
  code=$(curl -s -o "$W/man" -w '%{http_code}' -H "$A" "$B/$tok/ghcr.io/containerd/busybox/manifests/$m")
  [ "$code" = 200 ] || { echo "$code"; return; }
  for l in $(python3 -c 'import json;print(" ".join(x["digest"] for x in json.load(open("'"$W/man"'"))["layers"]))'); do
    code=$(curl -s -o /dev/null -w '%{http_code}' "$B/$tok/ghcr.io/containerd/busybox/blobs/$l"); [ "$code" = 200 ] || { echo "$code"; return; }
  done
  echo 200
}
echo "warm-up (A, upstream reachable): $(pull $TA)"
iptables -I OUTPUT 1 -m owner --uid-owner $UIDT -p tcp --dport 443 -j REJECT --reject-with tcp-reset
echo "outage on: gateway user can't reach any https registry"
r=$(pull $TA); [ "$r" = 200 ] && res "1: cached public image served to A during outage" || res "1: A FAILED ($r)"
r=$(pull $TB); [ "$r" = 200 ] && res "2: cached public image served to B (never pulled it) during outage" || res "2: B FAILED ($r)"
r=$(curl -s -o /dev/null -w '%{http_code}' -H "$A" "$B/$TA/ghcr.io/containerd/busybox/manifests/1.35")
[ "$r" != 200 ] && res "3: uncached tag not served during outage ($r)" || res "3: UNCACHED TAG SERVED (BAD)"
echo "stats: $(ctl http://gw/stats)"
grep -c "serving cached manifest" "$W/gw.log" | sed 's/^/stale log lines: /'
iptables -D OUTPUT -m owner --uid-owner $UIDT -p tcp --dport 443 -j REJECT --reject-with tcp-reset
r=$(pull $TA); [ "$r" = 200 ] && res "4: after outage, normal path works" || res "4: FAILED after outage ($r)"
echo DONE
