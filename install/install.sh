#!/bin/sh
# Install imece on macOS (Apple Silicon) or Linux (x86-64) from a GitHub release.
#
#   curl -fsSL https://github.com/c1982/imece/releases/latest/download/install.sh | sh
#
# It downloads imece-<target>.tar.gz, checks its sha256, and puts imece and its
# stoolap library together in one directory, then links imece into a directory
# on PATH. Nothing needs root.
#
# Environment:
#   IMECE_VERSION      a release tag, for example v1.6.0 (default: the latest)
#   IMECE_INSTALL_DIR  where the files go (default: $HOME/.imece/bin)
#   IMECE_LINK_DIR     where the imece link goes (default: $HOME/.local/bin)
#   IMECE_REPO         owner/name on GitHub (default: c1982/imece)
#   IMECE_BASE_URL     download from here instead of GitHub (for tests)
#   IMECE_NO_OPEN      set to anything: do not open the page when it is done
#
# At the end it starts \`imece app\` as a service of this user (a LaunchAgent on
# macOS, a systemd user service on Linux) and opens its web page.
set -eu

repo=${IMECE_REPO:-c1982/imece}
dir=${IMECE_INSTALL_DIR:-$HOME/.imece/bin}
linkdir=${IMECE_LINK_DIR:-$HOME/.local/bin}

die() {
	echo "imece install: $*" >&2
	exit 1
}

case "$(uname -s)/$(uname -m)" in
Darwin/arm64) target=darwin-arm64 ;;
Darwin/x86_64) die "macOS on Intel is not supported" ;;
Linux/x86_64 | Linux/amd64) target=linux-amd64 ;;
*) die "no release for $(uname -s) $(uname -m)" ;;
esac

if [ -n "${IMECE_BASE_URL:-}" ]; then
	base=$IMECE_BASE_URL
elif [ -n "${IMECE_VERSION:-}" ]; then
	base=https://github.com/$repo/releases/download/$IMECE_VERSION
else
	base=https://github.com/$repo/releases/latest/download
fi

if command -v curl >/dev/null 2>&1; then
	fetch() { curl -fsSL -o "$2" "$1"; }
elif command -v wget >/dev/null 2>&1; then
	fetch() { wget -q -O "$2" "$1"; }
else
	die "curl or wget is needed"
fi

if command -v sha256sum >/dev/null 2>&1; then
	sha256() { sha256sum "$1" | cut -d ' ' -f 1; }
elif command -v shasum >/dev/null 2>&1; then
	sha256() { shasum -a 256 "$1" | cut -d ' ' -f 1; }
else
	die "sha256sum or shasum is needed"
fi

name=imece-$target
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT INT TERM

echo "Downloading $name from $base"
fetch "$base/$name.tar.gz" "$tmp/$name.tar.gz" || die "cannot download $base/$name.tar.gz"
fetch "$base/$name.tar.gz.sha256" "$tmp/$name.tar.gz.sha256" || die "cannot download the checksum"

want=$(cut -d ' ' -f 1 "$tmp/$name.tar.gz.sha256")
got=$(sha256 "$tmp/$name.tar.gz")
[ -n "$want" ] && [ "$want" = "$got" ] || die "the checksum does not match; nothing was installed"

tar -xzf "$tmp/$name.tar.gz" -C "$tmp"
src=$tmp/$name
[ -x "$src/imece" ] || die "the archive has no imece"

mkdir -p "$dir" "$linkdir"
# Replace each file by name: a running imece keeps its old file until it stops.
for f in "$src"/*; do
	b=$(basename "$f")
	cp "$f" "$dir/.$b.new"
	mv -f "$dir/.$b.new" "$dir/$b"
done
chmod 755 "$dir/imece"

if [ "$(uname -s)" = Darwin ]; then
	xattr -dr com.apple.quarantine "$dir" 2>/dev/null || true
fi

ln -sf "$dir/imece" "$linkdir/imece"

echo "Installed: $dir/imece"

case ":$PATH:" in
*":$linkdir:"*) ;;
*)
	echo
	echo "$linkdir is not on your PATH. Add this line to your shell profile:"
	echo "  export PATH=\"$linkdir:\$PATH\""
	;;
esac

exe=$dir/imece

# An update brings new texts for the agents: write again the /imece-todo,
# /imece-project and /imece-report commands where an earlier imece wrote them. A first install
# has none, and this does nothing.
"$exe" agent --refresh || echo "Could not update the agent commands; run: imece agent claude"

# The service: imece app runs in the background from login on, starts the node
# when this machine has one, and opens no browser by itself. It is a service of
# this user (no root). To stop it: launchctl bootout gui/$(id -u)/com.imece.app
# (macOS), systemctl --user stop imece (Linux).
case "$(uname -s)" in
Darwin)
	agents=$HOME/Library/LaunchAgents
	logs=$HOME/Library/Logs/imece
	plist=$agents/com.imece.app.plist
	mkdir -p "$agents" "$logs"
	umask_old=$(umask)
	umask 077 # the log holds the page address, token included
	cat >"$plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>com.imece.app</string>
	<key>ProgramArguments</key>
	<array><string>$exe</string><string>app</string><string>--no-open</string><string>--start</string></array>
	<key>RunAtLoad</key><true/>
	<!-- Come back after a crash, not after a stop. -->
	<key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
	<key>StandardOutPath</key><string>$logs/app.log</string>
	<key>StandardErrorPath</key><string>$logs/app.log</string>
</dict>
</plist>
EOF
	umask "$umask_old"
	uid=$(id -u)
	# bootout returns before the old service is gone, and a bootstrap in that
	# moment fails with an I/O error: wait until it is gone, and try again.
	if launchctl print "gui/$uid/com.imece.app" >/dev/null 2>&1; then
		launchctl bootout "gui/$uid/com.imece.app" >/dev/null 2>&1 || true
		i=0
		while launchctl print "gui/$uid/com.imece.app" >/dev/null 2>&1 && [ $i -lt 30 ]; do
			sleep 0.5
			i=$((i + 1))
		done
	fi
	tries=0
	until launchctl bootstrap "gui/$uid" "$plist"; do
		tries=$((tries + 1))
		[ $tries -lt 5 ] || die "launchctl could not start the service; try: launchctl bootstrap gui/$uid $plist"
		sleep 1
	done
	service="a LaunchAgent (com.imece.app); log: $logs/app.log"
	;;
Linux)
	if command -v systemctl >/dev/null 2>&1 && systemctl --user show-environment >/dev/null 2>&1; then
		unitdir=${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user
		mkdir -p "$unitdir"
		cat >"$unitdir/imece.service" <<EOF
[Unit]
Description=imece app

[Service]
ExecStart=$exe app --no-open --start
# Come back after a crash, not after a stop.
Restart=on-failure
RestartSec=5

[Install]
WantedBy=default.target
EOF
		systemctl --user daemon-reload
		systemctl --user enable imece.service >/dev/null 2>&1 || true
		systemctl --user restart imece.service || die "systemd could not start imece.service"
		service="a systemd user service (imece.service); log: journalctl --user -u imece"
		if command -v loginctl >/dev/null 2>&1 && [ "$(loginctl show-user "$(id -un)" -p Linger --value 2>/dev/null)" != yes ]; then
			echo "Note: the service runs while you are logged in. To keep it running after logout:"
			echo "  sudo loginctl enable-linger $(id -un)"
		fi
	else
		# No systemd for this user (a container, WSL1, ...): run it once, now.
		mkdir -p "$HOME/.imece"
		nohup "$exe" app --no-open --start >>"$HOME/.imece/app.log" 2>&1 </dev/null &
		service="a background process (no systemd); it does not come back after a reboot; log: $HOME/.imece/app.log"
	fi
	;;
esac

# The shortcut: a way to open the page again after the browser is closed. The
# page needs a token, so the shortcut runs imece app --attach, which opens it.
# Both are in the home directory of this user (no root).
case "$(uname -s)" in
Darwin)
	appdir=$HOME/Applications/imece.app
	mkdir -p "$appdir/Contents/MacOS"
	cat >"$appdir/Contents/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleName</key><string>imece</string>
	<key>CFBundleIdentifier</key><string>com.imece.open</string>
	<key>CFBundleExecutable</key><string>imece-open</string>
	<key>CFBundlePackageType</key><string>APPL</string>
	<key>LSUIElement</key><true/>
</dict>
</plist>
EOF
	cat >"$appdir/Contents/MacOS/imece-open" <<EOF
#!/bin/sh
exec "$exe" app --attach
EOF
	chmod 755 "$appdir/Contents/MacOS/imece-open"
	shortcut="$appdir (find it in Spotlight: imece)"
	;;
Linux)
	appsdir=${XDG_DATA_HOME:-$HOME/.local/share}/applications
	mkdir -p "$appsdir"
	cat >"$appsdir/imece.desktop" <<EOF
[Desktop Entry]
Type=Application
Name=imece
Comment=Open the imece page
Exec="$exe" app --attach
Terminal=false
Categories=Network;
EOF
	shortcut="$appsdir/imece.desktop (find it in your application menu: imece)"
	;;
esac

echo "imece runs in the background as $service"

[ -z "${shortcut:-}" ] || echo "To open the page again, use the shortcut: $shortcut"

# Open the setup page of the running service.
if [ -n "${IMECE_NO_OPEN:-}" ]; then
	echo "Open the page with: imece app --attach"
elif ! "$exe" app --attach; then
	echo "The page did not open. Try: imece app --attach"
fi

echo
echo "The page: http://127.0.0.1:7810/ (it needs a token: open it with imece app --attach)"
echo "From a terminal: imece status, imece peers, imece agent claude"
