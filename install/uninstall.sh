#!/bin/sh
# Remove imece from macOS or Linux: the background service, the installed
# files and the link on PATH. By default your network and node key stay.
#
#   sh uninstall.sh            remove the program, keep the network and the key
#   sh uninstall.sh --purge    also delete the network, the node key, the MCP token and the
#                              files of tasks (asks first; --yes skips the question)
#
# Environment (the same as install.sh):
#   IMECE_INSTALL_DIR  where the files are (default: $HOME/.imece/bin)
#   IMECE_LINK_DIR     where the imece link is (default: $HOME/.local/bin)
set -eu

dir=${IMECE_INSTALL_DIR:-$HOME/.imece/bin}
linkdir=${IMECE_LINK_DIR:-$HOME/.local/bin}
purge=no
yes=no
for a in "$@"; do
	case $a in
	--purge) purge=yes ;;
	--yes | -y) yes=yes ;;
	-h | --help)
		sed -n '2,10p' "$0" | sed 's/^# \{0,1\}//'
		exit 0
		;;
	*)
		echo "uninstall: unknown option $a" >&2
		exit 2
		;;
	esac
done

# The node lives in $HOME/.imece/default.
data=
[ -d "$HOME/.imece/default" ] && data="$HOME/.imece"

if [ "$purge" = yes ] && [ "$yes" != yes ]; then
	echo "This deletes $data: your network secret, your node key and your task files."
	printf "Type yes to go on: "
	read -r answer </dev/tty || answer=
	[ "$answer" = yes ] || { echo "Nothing was removed."; exit 1; }
fi

# 1. the service
case "$(uname -s)" in
Darwin)
	plist=$HOME/Library/LaunchAgents/com.imece.app.plist
	launchctl bootout "gui/$(id -u)/com.imece.app" >/dev/null 2>&1 || true
	i=0
	while launchctl print "gui/$(id -u)/com.imece.app" >/dev/null 2>&1 && [ $i -lt 30 ]; do
		sleep 0.5
		i=$((i + 1))
	done
	rm -f "$plist"
	rm -rf "$HOME/Library/Logs/imece"
	;;
Linux)
	if command -v systemctl >/dev/null 2>&1; then
		systemctl --user disable --now imece.service >/dev/null 2>&1 || true
	fi
	rm -f "${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user/imece.service"
	if command -v systemctl >/dev/null 2>&1; then
		systemctl --user daemon-reload >/dev/null 2>&1 || true
	fi
	;;
esac

# 1b. the shortcut
rm -rf "$HOME/Applications/imece.app"
rm -f "${XDG_DATA_HOME:-$HOME/.local/share}/applications/imece.desktop"

# 2. a process left from a start without the service
if command -v pgrep >/dev/null 2>&1; then
	for pid in $(pgrep -f "$dir/imece" 2>/dev/null || true); do
		[ "$pid" = "$$" ] || kill "$pid" 2>/dev/null || true
	done
	sleep 1
fi

# 3. the link, only if it points into the install directory
if [ -L "$linkdir/imece" ]; then
	case "$(readlink "$linkdir/imece")" in
	"$dir"/*) rm -f "$linkdir/imece" ;;
	esac
fi

# 4. the files
rm -rf "$dir"
rmdir "$(dirname "$dir")" 2>/dev/null || true # $HOME/.imece, when nothing else is in it
rm -f "$HOME/.imece/app.log"
rmdir "$HOME/.imece" 2>/dev/null || true

# 5. the data, only on request
if [ "$purge" = yes ]; then
	rm -rf "$HOME/.imece"
	echo "Removed ${data:-nothing: there was no node}"
elif [ -n "$data" ]; then
	echo "Kept your network and node key in: $data"
	echo "Delete them too with: sh uninstall.sh --purge"
fi

echo "imece is removed."
