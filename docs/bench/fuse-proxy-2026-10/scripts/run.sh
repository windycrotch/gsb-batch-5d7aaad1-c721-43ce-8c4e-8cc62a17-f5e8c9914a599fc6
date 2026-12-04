#!/bin/bash
# Reproduce the FUSE proxy benchmark on a Sysbox host. Uses only a scratch
# directory; touches no gha-scaleset state. Needs root (sudo), docker with
# sysbox-runc, /dev/fuse, python3, and a runner image (default: the local
# bbb-gha-runner:<VERSION>).
#
#   ./run.sh /srv/gha-bench [image]
#   FUSEPROBE=./fuseprobe ./run.sh /srv/gha-bench bbb-gha-runner:0.2.0   # no Go on the host
#
# Builds ../fuseprobe, mounts it over <scratch>/backing at <scratch>/mnt with
# the Sysbox uid shift, then runs every benchmark in a runner container as
# uid 1001 against the direct dir and the FUSE mount (twice each, alternating).
# Prints everything to stdout; removes the scratch dir at the end.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
S=${1:?scratch dir, e.g. /srv/gha-bench}
IMG=${2:-bbb-gha-runner:$(cat "$here/../../../../VERSION")}
SHIFT=$(awk -F: '$1=="sysbox"{print $2; exit}' /etc/subuid)
[[ -n $SHIFT ]] || { echo "no sysbox range in /etc/subuid" >&2; exit 1; }
[[ ! -e $S ]] || { echo "$S exists; pick an unused scratch dir" >&2; exit 1; }

# FUSEPROBE=/path/to/prebuilt/fuseprobe for hosts without Go.
if [[ -n ${FUSEPROBE:-} ]]; then
  install -m 0755 "$FUSEPROBE" "$S.fuseprobe"
else
  (cd "$here/../fuseprobe" && CGO_ENABLED=0 go build -o "$S.fuseprobe" .) ||
    { echo "no Go here: build fuseprobe elsewhere and pass FUSEPROBE=<binary>" >&2; exit 1; }
fi

sudo mkdir -p "$S/backing" "$S/mnt" "$S/direct"
sudo chown 1001:1001 "$S/backing"
sudo chown $((SHIFT + 1001)):$((SHIFT + 1001)) "$S/direct"   # what runner uid 1001 is on the host
cleanup() {
  sudo pkill -f "$S.fuseprobe" || true; sleep 1
  mountpoint -q "$S/mnt" && sudo umount -l "$S/mnt" || true
  sudo rm -rf "$S" "$S.fuseprobe" "$S.fuseprobe.log"
}
trap cleanup EXIT

mount_probe() {
  sudo pkill -f "$S.fuseprobe" || true; sleep 1
  mountpoint -q "$S/mnt" && sudo umount -l "$S/mnt" || true
  sudo sh -c 'exec "$0" "$@" >"$0.log" 2>&1' "$S.fuseprobe" -src "$S/backing" -mnt "$S/mnt" -shift "$SHIFT" "$@" &
  for _ in $(seq 20); do mountpoint -q "$S/mnt" && return; sleep 0.2; done
  sudo cat "$S.fuseprobe.log"; exit 1
}
inrunner() { # <dir> <script> <args...>
  local d=$1 s=$2; shift 2
  docker run --rm --runtime sysbox-runc --network none -v "$d:/mnt/v" -v "$here:/b:ro" \
    --entrypoint su "$IMG" runner -s /bin/sh -c "python3 /b/$s /mnt/v $*"
}
backing_of() { [[ $1 == mnt ]] && echo "$S/backing" || echo "$S/$1"; }

echo "# host: $(hostname) $(uname -r) $(nproc) vCPU, $(systemd-detect-virt 2>/dev/null || echo unknown)"
echo "# sysbox shift $SHIFT, image $IMG"
python3 "$here/pingpong.py" "wakeup unpinned"
taskset -c 0 python3 "$here/pingpong.py" "wakeup same cpu"

mount_probe
for r in 1 2; do for m in direct mnt; do
  echo "== small files, $m, round $r"; inrunner "$S/$m" smallfiles.py
done; done

for fs in each end; do for r in 1 2; do for m in direct mnt; do
  echo "== files, fsync=$fs, $m, round $r"
  sudo rm -rf "$(backing_of $m)/bb"
  inrunner "$S/$m" files.py write --fsync=$fs
  sudo python3 "$here/evict.py" "$(backing_of $m)/bb"
  echo "-- cold read"; inrunner "$S/$m" files.py read
  echo "-- warm read"; inrunner "$S/$m" files.py read
done; done; done

for kc in "" -keep-cache; do
  mount_probe $kc
  echo "== warm read via FUSE ${kc:-(no keep-cache)}"
  sudo rm -rf "$S/backing/bb"
  inrunner "$S/mnt" files.py write --fsync=end >/dev/null
  inrunner "$S/mnt" files.py read >/dev/null   # populate
  inrunner "$S/mnt" files.py read
done
