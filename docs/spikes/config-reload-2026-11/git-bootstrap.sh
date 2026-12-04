#!/bin/bash
# rfc GHA-029 phase 3 live check on bbb-invoices: bootstrap from git.
# No private config repository is available yet, so the document comes
# from a public repository whose file happens to be valid YAML for the
# loader's purpose: only the fetch path is checked here (fetch, mirror,
# .src, origins refusal, start fallback); the daemon itself is not started.
#   1. -print-config with config.src: fetched into -config (0600) + .src
#   2. origins: a source outside config.src.origins is refused at start
#   3. fallback: unreachable source + existing -config: WARN, continues
#   4. no copy + unreachable: refused with a clear error
# Prints "CHECK <name> ok|FAIL <detail>". Cleans up. Env: BIN, OUT.
set -u
BIN=${BIN:?}; OUT=${OUT:?}
W=/tmp/gha-gb
exec >>"$OUT" 2>&1
check() { echo "CHECK $1 $2 ${3:-}"; }
trap 'rm -rf "$W"' EXIT
mkdir -p "$W"
# a public repo with a YAML mapping at a known path (GitHub Actions' own)
URL=https://github.com/actions/checkout
SRC=(--config.src.type git --config.src.url "$URL" --config.src.ref v4.2.2 --config.src.path .github/dependabot.yml)

# 1. fetch + mirror (the document isn't a gha-scaleset config: the load
# after the fetch fails with "unknown field", which proves the fetched
# document reached the loader)
out=$("$BIN" -config "$W/c.yaml" "${SRC[@]}" -print-config 2>&1)
[ -s "$W/c.yaml" ] && [ "$(stat -c %a "$W/c.yaml")" = 600 ] && check 1:fetched-mirrored ok "$(wc -c <"$W/c.yaml") bytes, 0600" || check 1:fetched-mirrored FAIL "$(echo "$out" | tail -2)"
grep -q 'version:' "$W/c.yaml.src" && grep -q 'github.com/actions/checkout' "$W/c.yaml.src" && check 1:src-sidecar ok "$(grep version "$W/c.yaml.src")" || check 1:src-sidecar FAIL
echo "$out" | grep -q "config fetched" && check 1:logged ok || check 1:logged FAIL "$(echo "$out" | head -2)"
cmp -s "$W/c.yaml" <(curl -s https://raw.githubusercontent.com/actions/checkout/v4.2.2/.github/dependabot.yml) && check 1:content-matches-github ok || check 1:content-matches-github FAIL

# 2. origins refuse a URL outside them
out=$("$BIN" -config "$W/o.yaml" "${SRC[@]}" --config.src.origins 'https://github\.com/bigbadbyte/.*' -print-config 2>&1)
echo "$out" | grep -q "not allowed by the origins" && [ ! -e "$W/o.yaml" ] && check 2:origins-refused ok || check 2:origins-refused FAIL "$(echo "$out" | tail -1)"

# 3. fallback: unreachable ref, but -config exists
out=$("$BIN" -config "$W/c.yaml" --config.src.type git --config.src.url "$URL" --config.src.ref no-such-ref-zz --config.src.path .github/dependabot.yml -print-config 2>&1)
echo "$out" | grep -q "starting with the last fetched config" && check 3:fallback ok || check 3:fallback FAIL "$(echo "$out" | head -2)"

# 4. unreachable and no copy
out=$("$BIN" -config "$W/none.yaml" --config.src.type git --config.src.url "$URL" --config.src.ref no-such-ref-zz --config.src.path x.yml -print-config 2>&1)
echo "$out" | grep -q "no earlier copy" && check 4:no-copy-refused ok || check 4:no-copy-refused FAIL "$(echo "$out" | tail -1)"
echo DONE
