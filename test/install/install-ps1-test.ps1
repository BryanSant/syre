# Runs install.ps1 against the fake releases from make_releases.py. Windows PowerShell
# 5.1 and PowerShell 7.
#
#   install-ps1-test.ps1 -Base http://127.0.0.1:18765 [-BinariesOnly] [-SetupArgs --no-service,--no-open]
#
# Base serves make_releases.py's OUT (v1/, v2/, bad/, badsig/, old/, empty/). -BinariesOnly runs only the
# SYRE_NO_SETUP=1 cases, into a throwaway directory, so it is safe on a machine with a
# real Syre setup; without it the test also runs `syre setup` for this user (CI).
param(
    [Parameter(Mandatory = $true)][string]$Base,
    [switch]$BinariesOnly,
    [string[]]$SetupArgs = @('--no-service', '--no-open')
)
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'

function Pass([string]$m) { Write-Host "PASS: $m" }
function Fail([string]$m) { throw "FAIL: $m" }
function Sha([string]$p) { (Get-FileHash -Algorithm SHA256 -LiteralPath $p).Hash }

# Runs the release's install.ps1 the way the README says to pass arguments: as a script
# block made from the downloaded text. $vars are set as environment variables meanwhile.
function Invoke-Installer([string]$rel, [hashtable]$vars, [string[]]$a) {
    $vars = @{ SYRE_DOWNLOAD_URL = "$Base/$rel" } + $vars
    $saved = @{}
    foreach ($k in $vars.Keys) {
        $saved[$k] = [Environment]::GetEnvironmentVariable($k)
        [Environment]::SetEnvironmentVariable($k, $vars[$k])
    }
    try {
        $script = Invoke-RestMethod -UseBasicParsing -Uri "$Base/$rel/install.ps1"
        & ([scriptblock]::Create($script)) @a
    } finally {
        foreach ($k in $saved.Keys) { [Environment]::SetEnvironmentVariable($k, $saved[$k]) }
    }
}

$scratch = Join-Path $env:TEMP ('syre-install-test.' + [Guid]::NewGuid().ToString('N').Substring(0, 8))
New-Item -ItemType Directory -Path $scratch | Out-Null
$dir = Join-Path $scratch 'bin'
$running = $null
try {
    Write-Host "== PowerShell $($PSVersionTable.PSVersion) ($($PSVersionTable.PSEdition)), $env:PROCESSOR_ARCHITECTURE"

    # 1. A checksum mismatch aborts before anything is installed.
    $failed = $false
    try {
        Invoke-Installer 'bad' @{ SYRE_NO_SETUP = '1'; SYRE_INSTALL_DIR = $dir }
    } catch {
        $failed = $true
        Write-Host $_.Exception.Message
        if ($_.Exception.Message -notmatch 'checksum mismatch') { Fail "no clear checksum mismatch message: $($_.Exception.Message)" }
    }
    if (-not $failed) { Fail 'install with a bad checksum succeeded' }
    if (Test-Path -LiteralPath $dir) { Fail "a bad checksum still created $dir" }
    Pass 'checksum mismatch aborts and installs nothing'

    # 1b. SHA256SUMS signed by another key, a pointer below the installer's floor, and a
    #     site with nothing published yet.
    foreach ($case in @(
            @('badsig', "signature does not verify against Syre's release key", 'a bad SHA256SUMS signature'),
            @('old', 'older than the', 'a rolled-back pointer'),
            @('empty', 'no Syre release has been published', 'a site with no release'))) {
        $failed = $false
        try {
            Invoke-Installer $case[0] @{ SYRE_NO_SETUP = '1'; SYRE_INSTALL_DIR = $dir }
        } catch {
            $failed = $true
            Write-Host $_.Exception.Message
            if ($_.Exception.Message -notmatch [regex]::Escape($case[1])) { Fail "no clear message for $($case[2]): $($_.Exception.Message)" }
        }
        if (-not $failed) { Fail "install from $($case[0]) succeeded" }
        if (Test-Path -LiteralPath $dir) { Fail "$($case[2]) still created $dir" }
        Pass "$($case[2]) aborts and installs nothing"
    }

    # 2. SYRE_INSTALL_DIR needs SYRE_NO_SETUP.
    $failed = $false
    try { Invoke-Installer 'v1' @{ SYRE_INSTALL_DIR = $dir } } catch {
        $failed = $true
        if ($_.Exception.Message -notmatch 'SYRE_NO_SETUP') { Fail "no clear SYRE_INSTALL_DIR message: $($_.Exception.Message)" }
    }
    if (-not $failed) { Fail 'SYRE_INSTALL_DIR without SYRE_NO_SETUP was accepted' }
    Pass 'SYRE_INSTALL_DIR without SYRE_NO_SETUP is refused'

    # 3. SYRE_NO_SETUP=1 installs the binaries only.
    Invoke-Installer 'v1' @{ SYRE_NO_SETUP = '1'; SYRE_INSTALL_DIR = $dir }
    foreach ($f in 'syre.exe', 'syred.exe') {
        $p = Join-Path $dir $f
        & $p --version
        if ($LASTEXITCODE -ne 0) { Fail "$p --version failed" }
        if (Get-Item -LiteralPath $p -Stream Zone.Identifier -ErrorAction SilentlyContinue) { Fail "$p still has the Mark-of-the-Web" }
    }
    Pass 'SYRE_NO_SETUP=1 installs syre.exe and syred.exe only'

    # 4. Upgrading replaces a running syred.exe: stand one in (a copy of ping, which
    #    runs for a minute under that name) and install v2 over it.
    $syred = Join-Path $dir 'syred.exe'
    Copy-Item -LiteralPath (Join-Path $env:SystemRoot 'System32\PING.EXE') -Destination $syred -Force
    $running = Start-Process -FilePath $syred -ArgumentList '-n', '60', '127.0.0.1' -WindowStyle Hidden -PassThru
    Start-Sleep -Seconds 1
    if ($running.HasExited) { Fail 'the stand-in syred.exe did not start' }
    Invoke-Installer 'v2' @{ SYRE_NO_SETUP = '1'; SYRE_INSTALL_DIR = $dir }
    if (-not $running.HasExited) { Fail 'the running syred.exe was not stopped' }
    & $syred --version
    if ($LASTEXITCODE -ne 0) { Fail 'syred.exe is not the new one' }
    Pass 'an upgrade stops a running syred.exe and replaces it'

    if ($BinariesOnly) { return }

    # 5. The real thing: install and set up v1 for this user.
    $bin = Join-Path $env:LOCALAPPDATA 'Programs\Syre'
    $log = Invoke-Installer 'v1' @{} $SetupArgs | Out-String
    Write-Host $log
    if ($log -notmatch 'Syre is set up') { Fail 'setup did not finish' }
    foreach ($f in 'syre.exe', 'syred.exe') {
        if (-not (Test-Path -LiteralPath (Join-Path $bin $f))) { Fail "no $f in $bin" }
    }
    & (Join-Path $bin 'syre.exe') setup --status @SetupArgs
    Pass 'install.ps1 sets Syre up'

    # 6. Running it again changes nothing.
    $log = Invoke-Installer 'v1' @{} $SetupArgs | Out-String
    Write-Host $log
    if ($log -notmatch 'Everything is already set up') { Fail 'a second run changed something' }
    Pass 'a second run is a no-op'

    # 7. A newer release upgrades in place.
    $before = Sha (Join-Path $bin 'syre.exe')
    $log = Invoke-Installer 'v2' @{} $SetupArgs | Out-String
    Write-Host $log
    if ($log -notmatch 'update\s+binaries') { Fail 'the upgrade did not update the binaries' }
    if ((Sha (Join-Path $bin 'syre.exe')) -eq $before) { Fail 'syre.exe is unchanged after the upgrade' }
    Pass 'a newer release upgrades in place'

    # 8. Clean up after ourselves.
    & (Join-Path $bin 'syre.exe') uninstall --purge
    if ($LASTEXITCODE -ne 0) { Fail 'uninstall --purge failed' }
    Pass 'uninstall --purge removes it'
} finally {
    if ($running -and -not $running.HasExited) { Stop-Process -Id $running.Id -Force -ErrorAction SilentlyContinue }
    Start-Sleep -Milliseconds 500
    Remove-Item -LiteralPath $scratch -Recurse -Force -ErrorAction SilentlyContinue
}
