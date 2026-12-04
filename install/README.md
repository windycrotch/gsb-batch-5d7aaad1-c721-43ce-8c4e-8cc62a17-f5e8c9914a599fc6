# Install imece

Releases are on GitHub. Each release has these files:

- `imece-darwin-arm64.tar.gz`, `imece-linux-amd64.tar.gz`, `imece-windows-amd64.tar.gz`, each with a `.sha256` file (made by `tools/build-release.sh <target>`)
- `install.sh` and `install.ps1` (from this directory)

macOS (Apple Silicon) and Linux (x86-64):

    curl -fsSL https://github.com/c1982/imece/releases/latest/download/install.sh | sh

Windows (x86-64), in PowerShell:

    irm https://github.com/c1982/imece/releases/latest/download/install.ps1 | iex

Both scripts add a shortcut named imece that opens the page again (`~/Applications/imece.app` on macOS, an application-menu entry on Linux, a Start-menu entry on Windows). They also start `imece app` as a background service of the user (a LaunchAgent on macOS, a systemd user service on Linux, a scheduled task at logon on Windows), so it comes back at every login and starts the node when the machine has one. When they are done they open the setup page in the browser (`imece app --attach`); set `IMECE_NO_OPEN=1` to skip that. To stop it: `launchctl bootout gui/$(id -u)/com.imece.app` (macOS), `systemctl --user stop imece` (Linux), `Stop-ScheduledTask -TaskName imece` (Windows).

To give work from your agent: `imece agent claude` (or `cursor`, `codex`). It prints the MCP address
(`http://127.0.0.1:7810/mcp`) and the token to add; the token is in `mcp.token` in the node directory. Run once: an
update (these scripts again, or `brew upgrade`) writes the commands again with the new texts (`imece agent --refresh`).

To take work: on the setup page, under **Agent**, press **Start the agent**. The app then runs a coding agent (Claude
Code, Cursor or Codex, which must be installed and logged in) for each task this machine takes; it needs no MCP setup. The service
starts the node at login, not the agent: start the agent again on the page after a login.

Both scripts check the sha256, keep `imece` and the stoolap library in one directory (`~/.imece/bin`; `IMECE_INSTALL_DIR` changes it), and put `imece` on PATH. Set `IMECE_VERSION` (a tag such as `v1.6.0`) to install a version that is not the latest. The other variables are at the top of each script.

To remove imece (macOS and Linux), run `sh install/uninstall.sh`: it stops the service and deletes the program and the link, and keeps your network and node key. `--purge` deletes those too (it asks first; `--yes` skips the question). The node lives in `~/.imece/default`.

The repository must be public, or the downloads fail without a login.

## Homebrew

`Formula/imece.rb` in this repository is a Homebrew formula for macOS on Apple Silicon. This repository is its tap:

    brew tap c1982/imece https://github.com/c1982/imece
    brew trust --formula c1982/imece/imece
    brew install imece

Homebrew refuses to load a formula from a third-party tap until you trust it ("Refusing to load formula ... from untrusted tap"). `brew trust --formula` trusts only the imece formula, not the whole tap.

For each release, change `url` and `sha256` in the formula to the new `imece-darwin-arm64.tar.gz` and the hash in its `.sha256` file.
