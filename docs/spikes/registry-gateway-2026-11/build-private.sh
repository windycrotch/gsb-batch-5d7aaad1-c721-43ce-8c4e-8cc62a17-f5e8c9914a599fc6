#!/bin/bash
# Builds the fake private image inside a throwaway Sysbox helper on gha-ci and
# uploads it through the Basic-auth front ($PRIV, user u / pass p, plain http).
# BuildKit's push ignores insecure-registries, so the image is exported as an
# OCI layout and uploaded with crane (go-containerregistry), which speaks http.
set -eu
dockerd >/tmp/dd.log 2>&1 &
for _ in $(seq 60); do docker info >/dev/null 2>&1 && break; sleep 0.5; done
mkdir -p /tmp/img
printf 'FROM busybox:1.36\nRUN echo private-%s >/marker && head -c 3000000 /dev/urandom >/blob\n' "$RANDOM" >/tmp/img/Dockerfile
timeout 180 docker buildx build -q --provenance=false --output "type=oci,dest=/tmp/app.tar,tar=true" /tmp/img >/dev/null
mkdir -p /tmp/app && tar -C /tmp/app -xf /tmp/app.tar
mkdir -p ~/.docker && printf "{\"auths\":{\"%s\":{\"auth\":\"%s\"}}}" "$PRIV" "$(printf u:p | base64)" > ~/.docker/config.json
/spike/crane push --insecure /tmp/app "$PRIV/priv/app:1" >/dev/null
