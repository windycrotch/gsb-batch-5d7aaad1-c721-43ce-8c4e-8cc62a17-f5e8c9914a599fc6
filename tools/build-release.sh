#!/bin/sh
# Build a release of imece: the binary, the stoolap library it loads from
# beside itself, stoolap's licence and a short README, packed as
# dist/imece-<target>.tar.gz with a .sha256 next to it.
#
# Usage: tools/build-release.sh [darwin-arm64 | linux-amd64 | windows-amd64]
#        (default: darwin-arm64, macOS on Apple Silicon)
#
# Only these targets have a stoolap library to ship. macOS on Intel is not
# supported.
set -eu

target=${1:-darwin-arm64}
case $target in
darwin-arm64) goos=darwin goarch=arm64 lib=libstoolap.dylib exe=imece ;;
linux-amd64) goos=linux goarch=amd64 lib=libstoolap.so exe=imece ;;
windows-amd64) goos=windows goarch=amd64 lib=stoolap.dll exe=imece.exe ;;
*)
	echo "usage: $0 [darwin-arm64 | linux-amd64 | windows-amd64]" >&2
	exit 2
	;;
esac

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"

commit=$(git rev-parse --short HEAD)
if [ -n "$(git status --porcelain)" ]; then
	echo "warning: the work tree has uncommitted changes; the build is marked -dirty" >&2
	commit="$commit-dirty"
fi

name=imece-$target
out=dist/$name
rm -rf "$out" "dist/$name.tar.gz" "dist/$name.tar.gz.sha256"
mkdir -p "$out"

# -trimpath keeps this machine's paths out of the binary, and with them the
# fallback to the Go module cache: the release loads only the library beside it.
# Nothing may touch the binary after linking: on macOS that breaks its signature.
CGO_ENABLED=0 GOOS=$goos GOARCH=$goarch go build -trimpath -ldflags "-s -w" -o "$out/$exe" ./cmd/imece

libdir=$(go list -m -f '{{.Dir}}' "github.com/stoolap/stoolap-go/lib/${goos}_${goarch}")
cp "$libdir/$lib" "$out/$lib"
cp "$libdir/LICENSE" "$out/LICENSE-stoolap"
chmod 644 "$out/$lib" "$out/LICENSE-stoolap" # the module cache's copies are read-only

{
	echo "imece for $target, built from commit $commit."
	echo
	echo "Keep $exe and $lib in the same directory: imece loads the library from"
	echo "beside itself (or from STOOLAP_LIB, an absolute path) and from nowhere else."
	echo
	echo "Install"
	echo "  Copy $exe and $lib into one directory and put $exe on PATH (a symlink"
	echo "  to it works)."
	if [ "$goos" = darwin ]; then
		echo "  A file that came by AirDrop, a browser or a chat app is quarantined:"
		echo "    xattr -dr com.apple.quarantine <that directory>"
		echo "  macOS 13 or later."
	fi
	echo
	echo "Make a network, or join one"
	echo "  imece init --name <name>      # a new network; prints its secret"
	echo "  imece join --name <name>      # paste the secret another member gave you"
	echo "  imece node                    # keep it running; allow incoming connections if asked"
	echo
	echo "Members find each other through the public IPFS network and connect"
	echo "directly; no address or port forwarding is needed. Whoever holds the"
	echo "secret is a member: give it only over a channel you trust."
	echo "'imece secret' shows it; 'imece secret --new' makes a new one."
	echo
	echo "To give work from an agent: imece agent claude (or cursor, codex), then /imece-todo, /imece-project or /imece-report in it."
	echo "To take work: imece app, then start the agent on its Node page."
	echo
	echo "$lib is Stoolap (Apache License 2.0, see LICENSE-stoolap)."
} >"$out/README.txt"

if command -v xattr >/dev/null 2>&1; then
	xattr -c "$out"/* # no Finder or quarantine attributes in the archive
fi
if [ "$goos" = darwin ] && command -v codesign >/dev/null 2>&1; then
	codesign -v "$out/$exe" "$out/$lib"
fi

(cd dist && COPYFILE_DISABLE=1 tar -czf "$name.tar.gz" "$name")
if command -v shasum >/dev/null 2>&1; then
	(cd dist && shasum -a 256 "$name.tar.gz" >"$name.tar.gz.sha256")
else
	(cd dist && sha256sum "$name.tar.gz" >"$name.tar.gz.sha256")
fi

echo "dist/$name.tar.gz"
cat "dist/$name.tar.gz.sha256"
