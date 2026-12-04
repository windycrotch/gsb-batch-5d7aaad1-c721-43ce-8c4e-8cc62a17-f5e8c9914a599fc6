# Ephemeral GitHub Actions runner with its own Docker daemon.
# Designed to run under Sysbox (docker run --runtime=sysbox-runc), or confined
# runc (rfc GHA-017; gha-scaleset sets GHA_RUNNER_CONFINED=1). NOT --privileged.
# Multi-arch: linux/amd64 and linux/arm64 (the base image is published for both).
ARG RUNNER_VERSION=2.338.1
ARG GO_VERSION=1.27.3

# docker-credential-gha (registry cache credential relay), static, built from
# this repository's sources (build context: the repository root, see Makefile).
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION} AS credhelper
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
COPY cmd/docker-credential-gha ./cmd/docker-credential-gha
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w" -o /out/docker-credential-gha ./cmd/docker-credential-gha

FROM ghcr.io/actions/actions-runner:${RUNNER_VERSION}

ARG COMPOSE_VERSION=2.40.3
ARG TARGETARCH
USER root

# dockerd needs iptables (+ ip/xz/pigz for image handling); tini reaps zombies.
# Everything here comes from the Ubuntu archive. The base image also lists
# the git-core PPA (Launchpad), which this step doesn't need: it is set
# aside for the install and restored after, so a Launchpad outage (503,
# seen on the 0.19.0 release build) can't fail the build, and the runner
# image keeps the PPA for jobs exactly as the base image ships it.
RUN set -e; ppa=$(ls /etc/apt/sources.list.d/*git-core* 2>/dev/null || true); \
    for f in $ppa; do mv "$f" "$f.off"; done; \
    apt-get update -y \
 && apt-get install -y --no-install-recommends \
      iptables nftables iproute2 ca-certificates xz-utils pigz tini \
      zstd make build-essential python3 python3-venv rsync \
 && rm -rf /var/lib/apt/lists/* \
 && for f in $ppa; do mv "$f.off" "$f"; done \
 && case "${TARGETARCH:-$(dpkg --print-architecture)}" in \
      amd64) compose_arch=x86_64 ;; \
      arm64) compose_arch=aarch64 ;; \
      *) echo "unsupported architecture: ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
 && curl -fsSL -o /usr/local/lib/docker/cli-plugins/docker-compose \
      "https://github.com/docker/compose/releases/download/v${COMPOSE_VERSION}/docker-compose-linux-${compose_arch}" \
 && chmod 0755 /usr/local/lib/docker/cli-plugins/docker-compose \
 && mkdir -p /etc/docker /var/lib/docker \
 && docker compose version && docker buildx version

COPY --from=credhelper /out/docker-credential-gha /usr/local/bin/docker-credential-runbox
COPY image/entrypoint.sh /usr/local/bin/runbox-entrypoint
COPY image/job-started.sh /usr/local/bin/runbox-job-started.sh
COPY image/runbox-registries.sh /usr/local/bin/runbox-registries
# The CI agent's job identity for the job-started hook (rfc GHA-038; GHA-023:
# per-agent, the hook itself stays CI-neutral).
COPY image/agent/github/job-identity /usr/local/lib/runbox-agent/job-identity
# The 0.2x names stay as symlinks through 1.x (rfc RBX-001): workflows run
# `sudo gha-registries off` and read /etc/gha-scaleset/buildkitd.toml.
RUN chmod 0755 /usr/local/bin/runbox-entrypoint /usr/local/bin/runbox-job-started.sh /usr/local/bin/runbox-registries \
      /usr/local/lib/runbox-agent/job-identity \
 && ln -s runbox-entrypoint /usr/local/bin/gha-entrypoint \
 && ln -s runbox-job-started.sh /usr/local/bin/gha-job-started.sh \
 && ln -s runbox-registries /usr/local/bin/gha-registries \
 && ln -s docker-credential-runbox /usr/local/bin/docker-credential-gha \
 && install -d -m 0755 /etc/runbox && ln -s runbox /etc/gha-scaleset
# Waits for the per-job volumes (attached from the host on JobStarted).
# The runner only accepts hook paths ending in .sh, .ps1 or .js and fails every
# job otherwise ("... is not a valid path to a script").
ENV ACTIONS_RUNNER_HOOK_JOB_STARTED=/usr/local/bin/runbox-job-started.sh

# Runner-image contract: which CI driver this image serves, and which runner
# runtimes it supports (rfc GHA-017: runc needs the confined entrypoint
# steps); both checked by the daemon at preflight. Also under the 0.2x label
# names, which daemons up to 0.23.0 read.
LABEL io.github.bigbadbyte.runbox.contract="github/v1" io.bbb.gha-scaleset.contract="github/v1"
LABEL io.github.bigbadbyte.runbox.runtimes="sysbox-runc,runc,host" io.bbb.gha-scaleset.runtimes="sysbox-runc,runc,host"

# Which build this is (VERSION and the git commit; passed
# by make image and the release/PR workflows; "dev" otherwise). Readable in
# the container (/etc/gha-runner-version, RUNBOX_RUNNER_VERSION and the 0.2x
# GHA_RUNNER_VERSION; the entrypoint logs it first) and on the host (labels;
# the daemon logs it per runner).
ARG GHA_RUNNER_VERSION=dev
ARG GHA_RUNNER_REVISION=unknown
RUN printf 'version=%s\nrevision=%s\n' "$GHA_RUNNER_VERSION" "$GHA_RUNNER_REVISION" >/etc/gha-runner-version \
 && chmod 0644 /etc/gha-runner-version
ENV RUNBOX_RUNNER_VERSION=${GHA_RUNNER_VERSION} GHA_RUNNER_VERSION=${GHA_RUNNER_VERSION}
LABEL io.github.bigbadbyte.runbox.runner-version="${GHA_RUNNER_VERSION}" io.bbb.gha-scaleset.runner-version="${GHA_RUNNER_VERSION}"
LABEL io.github.bigbadbyte.runbox.runner-revision="${GHA_RUNNER_REVISION}" io.bbb.gha-scaleset.runner-revision="${GHA_RUNNER_REVISION}"

# Entrypoint starts as root (inside the Sysbox user namespace root maps to an
# unprivileged host UID), starts dockerd, then drops to the 'runner' user.
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/runbox-entrypoint"]
