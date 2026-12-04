#!/bin/sh
# The executable of imece.app. Finder starts it with no arguments. It starts
# `imece app` on its own and returns at once, so every click runs it again:
# `imece app` opens the page of the launcher that already runs, or starts one.
# The launcher keeps running after this script ends; end it from Activity Monitor
# (imece), or with `pkill -f "imece app"`.
dir=$(cd "$(dirname "$0")" && pwd)
umask 077 # the log holds the page address, token included
logs="$HOME/Library/Logs/imece"
mkdir -p "$logs"
nohup "$dir/imece" app >>"$logs/app.log" 2>&1 </dev/null &
exit 0
