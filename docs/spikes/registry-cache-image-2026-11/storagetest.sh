#!/bin/bash
# 0.6.0 check on bbb-invoices: `gha-scaleset registry-cache-storage` turns a
# plain cache dir into a loop-mounted ext4 image of exactly the limit, keeps
# its content, is idempotent, grows online, refuses to shrink, caps writes,
# and the registry cache serves from it. Scratch dir/user only. Run as root.
# Env: BIN (binary under test), SRC (an existing cache dir to copy, optional).
set -u
BIN=${BIN:?}; SRC=${SRC:-}
W=/srv/gha-stortest; U=gha-sttest; C=/tmp/stortest.yaml; CTL=/tmp/stortest-ctl
res() { echo "RESULT $*"; }
cleanup() {
  for p in $(pgrep -f "^$BIN registry-cache -config $C"); do kill "$p"; done; sleep 1
  mountpoint -q "$W" && umount "$W"
  rm -rf "$W" "$W.img" "$W.pre-image" "$C" "$CTL"
  userdel "$U" 2>/dev/null
  echo "cleaned: dirs=$(ls -d $W $W.img 2>/dev/null | wc -l) loops=$(losetup -a | grep -c stortest) user=$(id $U >/dev/null 2>&1 && echo yes || echo no)"
}
trap cleanup EXIT
cfg() {
  cat >"$C" <<EOF
url: https://github.com/bigbadbyte
name: stortest
token: x
runner: {image: i, registries: [docker.io]}
registryCache: {enabled: true, listen: "127.0.0.1:15599", control: $CTL/c.sock, dir: $W, storage: {limit: $1}}
EOF
  chmod 644 "$C"
}
store() { "$BIN" registry-cache-storage -owner "$U" -config "$C" 2>&1 | sed -E 's/^time=[^ ]+ //' | cut -c1-200; }

id "$U" >/dev/null 2>&1 || useradd --system --no-create-home --shell /usr/sbin/nologin "$U"
mkdir -p "$W"
[ -n "$SRC" ] && cp -a "$SRC/." "$W/"
before=$(find "$W" -type f | wc -l)
objs=$(find "$W/blobs" "$W/manifests" -type f -not -name "*.type" 2>/dev/null | wc -l)

echo "== 1: plain dir with $before files -> image"; cfg 1GiB; store
src=$(findmnt -n -o SOURCE "$W"); fs=$(findmnt -n -o FSTYPE "$W"); opts=$(findmnt -n -o OPTIONS "$W")
echo "mount: $src $fs $opts, size $(df -h --output=size "$W" | tail -1)"
after=$(find "$W" -type f -not -path "*/lost+found/*" | wc -l)
[[ "$src" == /dev/loop* && "$fs" == ext4 ]] && res "1a: cache dir is a loop-mounted ext4 image" || res "1a: NOT an image (FAIL)"
[ "$after" = "$before" ] && res "1b: existing $before files moved into the image" || res "1b: files $before -> $after (FAIL)"
[ "$(stat -c %U "$W")" = "$U" ] && [ "$(find "$W" -not -user "$U" -not -path "*/lost+found*" | wc -l)" = 0 ] && res "1c: owned by the cache user" || res "1c: ownership wrong (FAIL)"
[[ "$opts" == *nosuid* && "$opts" == *nodev* && "$opts" == *noexec* ]] && res "1d: mounted nosuid,nodev,noexec" || res "1d: mount options (FAIL: $opts)"
[ ! -e "$W.pre-image" ] && res "1e: no leftover of the old dir" || res "1e: leftover (FAIL)"

echo "== 2: idempotent"; store
[ "$(findmnt -n -o SOURCE "$W" | wc -l)" = 1 ] && res "2: second run keeps one mount" || res "2: mounted twice (FAIL)"

echo "== 3: grow to 2GiB"; cfg 2GiB; store
sz=$(df -B1M --output=size "$W" | tail -1 | tr -d ' ')
[ "$sz" -gt 1900 ] && res "3: grown online to ${sz} MiB" || res "3: not grown (FAIL: ${sz} MiB)"

echo "== 4: shrink refused"; cfg 1GiB
out=$(store); echo "$out" | tail -1
echo "$out" | grep -q "shrinking is not supported" && res "4: shrink refused" || res "4: shrink not refused (FAIL)"

echo "== 5: writes capped"; cfg 2GiB
setpriv --reuid="$U" --regid="$U" --clear-groups sh -c "dd if=/dev/zero of=$W/fill bs=1M count=3000 2>/dev/null; true"
got=$(stat -c %s "$W/fill"); echo "wrote $got of $((3000 * 1048576)) bytes"
[ "$got" -lt $((2048 * 1048576)) ] && res "5: 3000 MiB write stopped inside the 2 GiB image ($((got / 1048576)) MiB)" || res "5: NOT capped (FAIL: $got)"
rm -f "$W/fill"

echo "== 6: registry cache serves from the image"
install -d -o "$U" "$CTL"
setpriv --reuid="$U" --regid="$U" --clear-groups "$BIN" registry-cache -config "$C" >/tmp/stortest.log 2>&1 &
sleep 3
line=$(grep -E 'registry cache serving|level=ERROR' /tmp/stortest.log | sed -E 's/^time=[^ ]+ //' | cut -c1-200); echo "$line"
echo "$line" | grep -q "cached=$objs " && res "6: registry cache started on the image with all $objs cached objects" || res "6: FAIL ($line)"
rm -f /tmp/stortest.log
echo DONE
