#!/bin/sh
# Build imece from this work tree and put it in the install directory, as
# install/install.sh does, then restart the service. For testing a build the way
# production runs it, without an uninstall each time. Run install/install.sh once
# first: this script only replaces the files and restarts what is installed.
#
# Usage: tools/dev-install.sh
#
# Environment (the same as install.sh):
#   IMECE_INSTALL_DIR  where the files are (default: $HOME/.imece/bin)
set -eu

dir=${IMECE_INSTALL_DIR:-$HOME/.imece/bin}
root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"

case "$(uname -s)/$(uname -m)" in
Darwin/arm64) goos=darwin goarch=arm64 lib=libstoolap.dylib ;;
Linux/x86_64 | Linux/amd64) goos=linux goarch=amd64 lib=libstoolap.so ;;
*) echo "dev-install: no build for $(uname -s) $(uname -m)" >&2; exit 1 ;;
esac

[ -d "$dir" ] || { echo "dev-install: $dir does not exist; run install/install.sh first" >&2; exit 1; }

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT INT TERM

# The same flags as tools/build-release.sh.
CGO_ENABLED=0 GOOS=$goos GOARCH=$goarch go build -trimpath -ldflags "-s -w" -o "$tmp/imece" ./cmd/imece
libdir=$(go list -m -f '{{.Dir}}' "github.com/stoolap/stoolap-go/lib/${goos}_${goarch}")
cp "$libdir/$lib" "$tmp/$lib"
chmod 644 "$tmp/$lib"
chmod 755 "$tmp/imece"

# Replace each file by name: a running imece keeps its old file until it stops.
for f in imece "$lib"; do
	cp "$tmp/$f" "$dir/.$f.new"
	mv -f "$dir/.$f.new" "$dir/$f"
done
if [ "$(uname -s)" = Darwin ]; then
	xattr -dr com.apple.quarantine "$dir" 2>/dev/null || true
fi
echo "Installed: $dir/imece ($(git rev-parse --short HEAD)$([ -n "$(git status --porcelain)" ] && echo -dirty))"

# The agent commands carry the texts of this build.
"$dir/imece" agent --refresh || echo "Could not update the agent commands; run: $dir/imece agent claude"

# Restart the service, if one is installed.
case "$(uname -s)" in
Darwin)
	if launchctl print "gui/$(id -u)/com.imece.app" >/dev/null 2>&1; then
		launchctl kickstart -k "gui/$(id -u)/com.imece.app"
		echo "Restarted the service (com.imece.app)"
	else
		echo "No service is installed; run install/install.sh, or start it: $dir/imece app"
	fi
	;;
Linux)
	if systemctl --user is-enabled imece.service >/dev/null 2>&1; then
		systemctl --user restart imece.service
		echo "Restarted the service (imece.service)"
	else
		echo "No service is installed; run install/install.sh, or start it: $dir/imece app"
	fi
	;;
esac
