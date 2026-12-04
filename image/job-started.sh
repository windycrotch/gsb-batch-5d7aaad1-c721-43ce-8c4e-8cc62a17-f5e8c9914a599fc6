#!/bin/bash
# ACTIONS_RUNNER_HOOK_JOB_STARTED: runs before the job's first step.
#
# Per-job volumes (repo, workflow) are attached by runbox from the host
# when GitHub reports the job as started, which races with this hook. Wait until
# every one shows up, so no step ever writes into an empty placeholder.
# RUNBOX_JOB_MOUNTS (GHA_SCALESET_JOB_MOUNTS from a daemon up to 0.23.0) is a
# ':'-separated list of their mount points.
set -euo pipefail

# prep metrics (see runbox-entrypoint): the job reached its runner. Best effort
# and silent: the file is prepared by the entrypoint; when it isn't there or
# writable the job must not see an error about it. The braces matter: a
# failing redirect reports its error before `2>/dev/null` of the same
# command applies.
phases=${GHA_PHASES_TEST:-/run/runbox-phases} # tests: elsewhere
mark() { { printf '%s %s\n' "$1" "$(date +%s.%N)" >>"$phases"; } 2>/dev/null || true; }
mark job_hook

# Job identity for an early repo-volume attach (rfc GHA-038). The hook stays
# CI-neutral: the CI agent's directory provides a script printing
# "<owner>/<repo> <run id>" (for the actions runner: GITHUB_REPOSITORY and
# GITHUB_RUN_ID, which a workflow cannot override). It runs before any job
# step. The daemon checks the claim against the jobs it accepted and attaches
# the repo volume it would attach anyway; the CI's own start message still
# confirms it. No script or unusable output: no claim, the daemon waits for that
# message as before.
identity=${GHA_IDENTITY_TEST:-/usr/local/lib/runbox-agent/job-identity}
if [[ -x "$identity" ]]; then
  claim=$("$identity" 2>/dev/null | head -n1) || claim=
  if [[ "$claim" =~ ^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9._-]+\ [0-9]+$ ]]; then
    { printf 'job_claim %s %s\n' "$(date +%s.%N)" "$claim" >>"$phases"; } 2>/dev/null || true
  fi
fi

job_mounts=${RUNBOX_JOB_MOUNTS:-${GHA_SCALESET_JOB_MOUNTS:-}}
[[ -n "$job_mounts" ]] || { mark job_ready; exit 0; }
timeout=${RUNNER_VOLUME_WAIT_SECONDS:-${RUNNER_REPO_WAIT_SECONDS:-60}}
IFS=: read -r -a mounts <<<"$job_mounts"

mountinfo=${GHA_MOUNTINFO_TEST:-/proc/self/mountinfo} # tests: a fake

attached() {
  # The placeholder is itself a bind mount; the volume is mounted on top of it,
  # so the mountpoint count rises from 1 to 2.
  [[ $(awk -v p="$1" '$5 == p' "$mountinfo" | wc -l) -ge 2 ]]
}

# Poll fast at first (the daemon usually attaches within a second once it
# processes the job's start) then back off, so the hook notices within tens
# of ms instead of rounding up to the slow poll (rfc GHA-035).
deadline=$((SECONDS + timeout))
i=0
while ((SECONDS <= deadline)); do
  missing=()
  for m in "${mounts[@]}"; do
    attached "$m" || missing+=("$m")
  done
  if ((${#missing[@]} == 0)); then
    echo "job volumes ready: ${mounts[*]}"
    mark job_ready
    exit 0
  fi
  if ((i < 40)); then
    sleep 0.05 # first ~2s: tight spin
  else
    sleep 0.5
  fi
  i=$((i + 1)) # not ((i++)): it is false when i is 0, and set -e then exits 1
done

echo "::error title=runbox::job volume(s) not attached within ${timeout}s: ${missing[*]}; failing the job instead of running without them (see gha-scaleset logs on the runner host)"
exit 1
