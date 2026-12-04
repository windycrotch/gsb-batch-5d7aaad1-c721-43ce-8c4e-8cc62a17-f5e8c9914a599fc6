#!/bin/bash
# rfc GHA-032 spike: cloned /var/lib/docker for Sysbox runners on btrfs.
# Run as root on a Sysbox host, outside production profiles (own names,
# own network: none). Steps:
#   1 nested overlay2 on a btrfs clone inside a Sysbox runner
#   2 ID shifting: does Sysbox rewrite the bound clone (time, owner change)?
#   3 quota on a clone (EDQUOT inside, others unaffected)
#   4 dockerd on a clone of an exited runner's state
#   5 burst: N runners on clones of a warm base vs empty dirs
# Usage: spike.sh <step|all> [N]
set -euo pipefail
POOL=${POOL:-/srv/gha-spike/pool}      # btrfs mountpoint
IMG=${IMG:-/srv/gha-spike/pool.img}
SIZE=${SIZE:-60G}
RUNNER=${RUNNER:-ghcr.io/bigbadbyte/lib-devops/gha-runner:0.19.2}
WARM=${WARM:-"node:22 python:3.12 golang:1.25"}   # images pulled into the base
N=${2:-10}
log() { printf '%s %s\n' "$(date +%T)" "$*"; }

pool_up() {
	mountpoint -q "$POOL" && return
	mkdir -p "$POOL" "$(dirname "$IMG")"
	[ -f "$IMG" ] || { truncate -s "$SIZE" "$IMG"; mkfs.btrfs -q "$IMG"; }
	mount -o loop,noatime "$IMG" "$POOL"
}

# A runner container like gha-scaleset starts it, minus GitHub: entrypoint
# replaced by "start dockerd, wait ready, run $2".
runner() { # name dockerdir cmd
	docker run -d --name "$1" --runtime sysbox-runc --network none \
		-v "$2:/var/lib/docker" --entrypoint bash "$RUNNER" -c \
		"dockerd >/var/log/dockerd.log 2>&1 & for i in \$(seq 300); do docker info >/dev/null 2>&1 && break; sleep 0.2; done; $3" >/dev/null
}
waitdone() { docker wait "$1" >/dev/null; docker logs "$1" 2>&1 | tail -20; }

step1() { # nested overlay2 on a clone; also builds the warm base
	pool_up
	[ -d "$POOL/base" ] || btrfs subvolume create "$POOL/base" >/dev/null
	log "warm the base (needs network for the pulls)"
	docker run -d --name spike-warm --runtime sysbox-runc -v "$POOL/base:/var/lib/docker" \
		--entrypoint bash "$RUNNER" -c "dockerd >/var/log/dockerd.log 2>&1 & for i in \$(seq 300); do docker info >/dev/null 2>&1 && break; sleep 0.2; done; for i in $WARM; do docker pull -q \$i; done; docker info --format 'driver={{.Driver}} images={{.Images}}'; docker run --rm ${WARM%% *} true && echo RUN-OK; kill %1; wait" >/dev/null
	waitdone spike-warm; docker rm -f spike-warm >/dev/null
	btrfs property set "$POOL/base" ro true
	log "base size: $(du -sh "$POOL/base" | cut -f1)"
	btrfs subvolume snapshot "$POOL/base" "$POOL/c1" >/dev/null
	runner spike-c1 "$POOL/c1" "docker info --format 'driver={{.Driver}} images={{.Images}}'; docker run --rm ${WARM%% *} node -e 'console.log(\"NESTED-RUN-OK\")' 2>/dev/null || docker run --rm ${WARM%% *} true && echo NESTED-RUN-OK"
	waitdone spike-c1; docker rm -f spike-c1 >/dev/null
}

step2() { # does Sysbox rewrite the bound clone?
	pool_up
	btrfs subvolume delete "$POOL/c2" >/dev/null 2>&1 || true
	btrfs subvolume snapshot "$POOL/base" "$POOL/c2" >/dev/null
	before=$(btrfs filesystem du -s --raw "$POOL/c2" | awk 'NR==2{print $2}')
	owner_before=$(stat -c %u "$POOL/c2/image")
	t0=$(date +%s.%N)
	runner spike-c2 "$POOL/c2" "echo BOOTED"
	waitdone spike-c2 >/dev/null; t1=$(date +%s.%N)
	docker rm -f spike-c2 >/dev/null
	excl=$(btrfs filesystem du -s --raw "$POOL/c2" | awk 'NR==2{print $2}')
	log "owner before=$owner_before after=$(stat -c %u "$POOL/c2/image")"
	log "boot+dockerd $(echo "$t1-$t0" | bc)s; exclusive bytes after boot: $excl (before: $before)"
}

step3() { # quota on a clone
	pool_up
	btrfs quota enable --simple "$POOL" 2>/dev/null || btrfs quota enable "$POOL"
	btrfs subvolume delete "$POOL/c3" >/dev/null 2>&1 || true
	btrfs subvolume snapshot "$POOL/base" "$POOL/c3" >/dev/null
	id=$(btrfs subvolume show "$POOL/c3" | awk '/Subvolume ID/{print $3}')
	btrfs qgroup limit -e 1G "0/$id" "$POOL"
	runner spike-c3 "$POOL/c3" "dd if=/dev/zero of=/var/lib/docker/fill bs=1M count=3000 2>&1 | tail -1; echo dd-rc=\$?"
	waitdone spike-c3; docker rm -f spike-c3 >/dev/null
	btrfs qgroup show -re "$POOL" | grep -E "qgroupid|0/$id"
}

step4() { # clone of an exited runner's state
	pool_up
	btrfs subvolume delete "$POOL/c4a" "$POOL/c4b" >/dev/null 2>&1 || true
	btrfs subvolume snapshot "$POOL/base" "$POOL/c4a" >/dev/null
	runner spike-c4a "$POOL/c4a" "docker run -d --name leftover ${WARM%% *} sleep 3600 >/dev/null; docker volume create v1 >/dev/null; echo LEFT"
	waitdone spike-c4a >/dev/null; docker rm -f spike-c4a >/dev/null
	btrfs subvolume snapshot -r "$POOL/c4a" "$POOL/base4" >/dev/null 2>&1 || true
	btrfs subvolume snapshot "$POOL/base4" "$POOL/c4b" >/dev/null
	runner spike-c4b "$POOL/c4b" "docker ps -a --format '{{.Names}} {{.Status}}'; docker volume ls -q; docker run --rm ${WARM%% *} true && echo SECOND-RUN-OK"
	waitdone spike-c4b; docker rm -f spike-c4b >/dev/null
	btrfs subvolume delete "$POOL/base4" >/dev/null 2>&1 || true
}

reg_up() { # warm local registry: the "warm registry cache" baseline
	docker inspect spike-reg >/dev/null 2>&1 && return
	docker run -d --name spike-reg -p 127.0.0.1:5999:5000 registry:2 >/dev/null
	sleep 2
	for i in $WARM; do
		docker pull -q "$i" >/dev/null
		docker tag "$i" "127.0.0.1:5999/$i"
		docker push -q "127.0.0.1:5999/$i" >/dev/null
	done
}

step5() { # burst: N runners pull the same images from a warm local registry
	pool_up
	reg_up
	reg="$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' spike-reg):5000"
	for mode in clone empty; do
		for i in $(seq "$N"); do
			d="$POOL/b-$mode-$i"
			btrfs subvolume delete "$d" >/dev/null 2>&1 || rm -rf "$d"
			if [ "$mode" = clone ]; then btrfs subvolume snapshot "$POOL/base" "$d" >/dev/null; else mkdir -p "$d"; fi
		done
		sync; echo 3 >/proc/sys/vm/drop_caches
		t0=$(date +%s%N)
		for i in $(seq "$N"); do
			docker run -d --name "spike-b$i" --runtime sysbox-runc -v "$POOL/b-$mode-$i:/var/lib/docker" \
				--entrypoint bash "$RUNNER" -c "echo '{\"insecure-registries\":[\"$reg\"]}' >/etc/docker/daemon.json
				s=\$(date +%s%N); dockerd >/var/log/dockerd.log 2>&1 &
				for i in \$(seq 600); do docker info >/dev/null 2>&1 && break; sleep 0.1; done
				r=\$(date +%s%N); for i in $WARM; do docker pull -q $reg/\$i >/dev/null || echo PULLFAIL \$i; done
				e=\$(date +%s%N); echo READY \$(( (r-s)/1000000 )) PULL \$(( (e-r)/1000000 ))" >/dev/null
		done
		for i in $(seq "$N"); do docker wait "spike-b$i" >/dev/null; done
		t1=$(date +%s%N)
		res=$(for i in $(seq "$N"); do docker logs "spike-b$i" 2>&1 | grep -E '^(READY|PULLFAIL)'; done)
		fails=$(echo "$res" | grep -c PULLFAIL || true)
		pct() { echo "$res" | awk -v f="$1" '$1=="READY"{print $f}' | sort -n | awk '{a[NR]=$1} END{printf "p50=%d max=%d", a[int((NR+1)/2)], a[NR]}'; }
		log "$mode N=$N wall=$(( (t1-t0)/1000000 ))ms dockerd-ready[ms] $(pct 2) pull[ms] $(pct 4) pullfails=$fails"
		for i in $(seq "$N"); do docker rm -f "spike-b$i" >/dev/null; done
	done
}

cleanup() {
	docker ps -aq --filter name=spike- | xargs -r docker rm -f >/dev/null
	if mountpoint -q "$POOL"; then umount "$POOL"; fi
	rm -f "$IMG"
}

case ${1:-all} in
1) step1 ;; 2) step2 ;; 3) step3 ;; 4) step4 ;; 5) step5 ;; cleanup) cleanup ;;
all) step1; step2; step3; step4; step5 ;;
*) echo "usage: $0 1|2|3|4|5|all|cleanup [N]"; exit 2 ;;
esac
