# Install imece on Windows (x86-64) from a GitHub release.
#
#   irm https://github.com/c1982/imece/releases/latest/download/install.ps1 | iex
#
# It downloads imece-windows-amd64.tar.gz, checks its sha256, puts imece.exe and
# stoolap.dll together in one directory and adds that directory to the user's
# PATH. Nothing needs administrator rights.
#
# Environment:
#   IMECE_VERSION      a release tag, for example v1.6.0 (default: the latest)
#   IMECE_INSTALL_DIR  where the files go (default: %USERPROFILE%\.imece\bin)
#   IMECE_REPO         owner/name on GitHub (default: c1982/imece)
#   IMECE_BASE_URL     download from here instead of GitHub (for tests)
#   IMECE_NO_OPEN      set to anything: do not open the page when it is done
#
# At the end it registers \`imece app\` as a scheduled task that runs at logon,
# starts it, and opens its web page.
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'

function Fail($msg) { throw "imece install: $msg" }

if ($env:PROCESSOR_ARCHITECTURE -ne 'AMD64') { Fail "no release for $($env:PROCESSOR_ARCHITECTURE); only x86-64 Windows is supported" }
if (-not (Get-Command tar.exe -ErrorAction SilentlyContinue)) { Fail 'tar.exe is needed (Windows 10 version 1803 or later)' }

$repo = if ($env:IMECE_REPO) { $env:IMECE_REPO } else { 'c1982/imece' }
$dir = if ($env:IMECE_INSTALL_DIR) { $env:IMECE_INSTALL_DIR } else { Join-Path $HOME '.imece\bin' }
if ($env:IMECE_BASE_URL) { $base = $env:IMECE_BASE_URL }
elseif ($env:IMECE_VERSION) { $base = "https://github.com/$repo/releases/download/$($env:IMECE_VERSION)" }
else { $base = "https://github.com/$repo/releases/latest/download" }

[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

$name = 'imece-windows-amd64'
$tmp = Join-Path ([IO.Path]::GetTempPath()) ("imece-" + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $tmp | Out-Null
try {
    Write-Host "Downloading $name from $base"
    Invoke-WebRequest -UseBasicParsing "$base/$name.tar.gz" -OutFile "$tmp\$name.tar.gz"
    Invoke-WebRequest -UseBasicParsing "$base/$name.tar.gz.sha256" -OutFile "$tmp\$name.tar.gz.sha256"

    $want = ((Get-Content "$tmp\$name.tar.gz.sha256" -Raw).Trim() -split '\s+')[0].ToLower()
    $got = (Get-FileHash "$tmp\$name.tar.gz" -Algorithm SHA256).Hash.ToLower()
    if (-not $want -or $want -ne $got) { Fail 'the checksum does not match; nothing was installed' }

    tar.exe -xzf "$tmp\$name.tar.gz" -C $tmp
    if ($LASTEXITCODE -ne 0) { Fail 'cannot unpack the archive' }
    $src = Join-Path $tmp $name
    if (-not (Test-Path "$src\imece.exe")) { Fail 'the archive has no imece.exe' }

    # An update: stop the imece app that runs from this directory (the service,
    # and the node it runs). If it stays, the new imece app started below sees
    # it, says it is already open and exits, and the old version runs on until
    # logoff. Other imece processes (imece node, imece mcp of an agent) stay.
    $exePath = [IO.Path]::GetFullPath((Join-Path $dir 'imece.exe'))
    $running = @(Get-CimInstance Win32_Process -Filter "Name = 'imece.exe'" -ErrorAction SilentlyContinue |
        Where-Object { $_.ExecutablePath -and ($_.ExecutablePath -ieq $exePath) -and ($_.CommandLine -match '\sapp(\s|$)') })
    if ($running.Count -gt 0) {
        Write-Host 'Stopping the running imece app to update it'
        foreach ($p in $running) { Stop-Process -Id $p.ProcessId -Force -ErrorAction SilentlyContinue }
        foreach ($p in $running) { Wait-Process -Id $p.ProcessId -Timeout 15 -ErrorAction SilentlyContinue }
    }

    New-Item -ItemType Directory -Force -Path $dir | Out-Null
    foreach ($f in Get-ChildItem $src -File) {
        $dest = Join-Path $dir $f.Name
        # A running imece.exe cannot be overwritten, but it can be renamed.
        if (Test-Path $dest) { Move-Item -Force $dest "$dest.old" }
        Copy-Item $f.FullName $dest
        Remove-Item -Force "$dest.old" -ErrorAction SilentlyContinue
    }
} finally {
    Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
}

$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
if (-not (($userPath -split ';') -contains $dir)) {
    [Environment]::SetEnvironmentVariable('Path', (@($userPath, $dir) | Where-Object { $_ } | ForEach-Object { $_ }) -join ';', 'User')
    $env:Path = "$env:Path;$dir"
    Write-Host "Added $dir to your PATH; open a new terminal to use it there."
}

Write-Host "Installed: $dir\imece.exe"

# An update brings new texts for the agents: write again the /imece-todo,
# /imece-project and /imece-report commands where an earlier imece wrote them. A first install
# has none, and this does nothing.
& (Join-Path $dir 'imece.exe') agent --refresh
if ($LASTEXITCODE -ne 0) { Write-Host 'Could not update the agent commands; run: imece agent claude' }

# The service: imece app runs in the background from logon on, starts the node
# when this machine has one, and opens no browser by itself. It is a scheduled
# task of this user, started through wscript so no console window shows. To stop
# it: Stop-ScheduledTask -TaskName imece
#
# The .vbs files are UTF-16: Windows Script Host reads an ASCII file in the
# system code page, which breaks a path with letters outside it (a user name in
# Turkish or Chinese, say).
$exe = Join-Path $dir 'imece.exe'
$vbs = Join-Path $dir 'imece-service.vbs'
Set-Content -Path $vbs -Encoding Unicode -Value @(
    'CreateObject("WScript.Shell").Run """' + $exe + '"" app --no-open --start", 0, False'
)
$action = New-ScheduledTaskAction -Execute 'wscript.exe' -Argument "//B //Nologo `"$vbs`""
$trigger = New-ScheduledTaskTrigger -AtLogOn -User $env:USERNAME
$settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -ExecutionTimeLimit ([TimeSpan]::Zero) -MultipleInstances IgnoreNew
Register-ScheduledTask -TaskName 'imece' -Action $action -Trigger $trigger -Settings $settings -Description 'imece app' -Force | Out-Null
Start-ScheduledTask -TaskName 'imece'
Write-Host 'imece runs in the background as the scheduled task "imece".'

# The shortcut in the Start menu: a way to open the page again after the browser
# is closed. The page needs a token, so it runs imece app --attach. It goes
# through wscript so no console window shows.
$open = Join-Path $dir 'imece-open.vbs'
Set-Content -Path $open -Encoding Unicode -Value @(
    'CreateObject("WScript.Shell").Run """' + $exe + '"" app --attach", 0, False'
)
$lnk = Join-Path ([Environment]::GetFolderPath('Programs')) 'imece.lnk'
$sc = (New-Object -ComObject WScript.Shell).CreateShortcut($lnk)
$sc.TargetPath = 'wscript.exe'
$sc.Arguments = "//B //Nologo `"$open`""
$sc.IconLocation = $exe
$sc.Description = 'Open the imece page'
$sc.Save()
Write-Host 'To open the page again, search the Start menu for "imece".'

# Open the setup page of the running service.
if ($env:IMECE_NO_OPEN) {
    Write-Host 'Open the page with: imece app --attach'
} else {
    & $exe app --attach
    if ($LASTEXITCODE -ne 0) { Write-Host 'The page did not open. Try: imece app --attach' }
}

Write-Host ''
Write-Host 'The page: http://127.0.0.1:7810/ (it needs a token: open it with imece app --attach)'
Write-Host 'From a terminal: imece status, imece peers, imece agent claude'
