# Syre installer for Windows (SYR-7QD5Z). Windows PowerShell 5.1 and PowerShell 7.
#
#   irm https://github.com/BryanSant/syre/releases/latest/download/install.ps1 | iex
#
# To pass arguments to `syre setup`:
#
#   & ([scriptblock]::Create((irm https://github.com/BryanSant/syre/releases/latest/download/install.ps1))) --no-open
#
# It downloads the release zip for this CPU, checks its SHA-256 against the release's
# checksums.txt, and runs `syre setup` from it, which installs syre.exe and syred.exe in
# %LOCALAPPDATA%\Programs\Syre (added to your Path), starts the hub and this machine's
# syred at logon, and adds a Start menu entry. Run it again to upgrade: it stops the
# running hub and syred first so their files can be replaced. It needs no admin rights,
# and piping into iex works when the ExecutionPolicy is Restricted.
#
# Environment:
#   SYRE_VERSION=v1.2.3   install that release instead of the latest
#   SYRE_NO_SETUP=1       only install the binaries, don't run `syre setup`
#   SYRE_INSTALL_DIR=dir  with SYRE_NO_SETUP=1: install the binaries there instead of
#                         %LOCALAPPDATA%\Programs\Syre
#   SYRE_DOWNLOAD_URL=url fetch the release files from url/ (a mirror, or a local
#                         snapshot release in tests) instead of GitHub
#
# The whole script is one function, called on the last line, so a download cut off
# part-way runs nothing. It never calls exit (that would close the window it was piped
# into); errors are thrown.

function Install-Syre {
    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue' # Invoke-WebRequest's progress bar is slow in 5.1
    $repo = 'BryanSant/syre'

    function Say([string]$msg) { [Console]::Error.WriteLine("syre-install: $msg") }
    function Fail([string]$msg) { throw "syre-install: error: $msg" }

    if ($ExecutionContext.SessionState.LanguageMode -ne 'FullLanguage') {
        Fail ("PowerShell runs in $($ExecutionContext.SessionState.LanguageMode) mode here (an " +
            'application control policy), which this installer cannot run in. Download the ' +
            "syre_<version>_windows_<arch>.zip from https://github.com/$repo/releases, check it " +
            'against checksums.txt, unpack it and run syre.exe setup.')
    }
    if ($PSVersionTable.PSVersion.Major -lt 5) {
        Fail "needs PowerShell 5.1 or later (this is $($PSVersionTable.PSVersion))"
    }
    if ($PSVersionTable.PSEdition -ne 'Core' -or $IsWindows) {
        # Windows PowerShell or pwsh on Windows.
    } else {
        Fail 'this installer is for Windows; on Linux and macOS use install.sh'
    }
    # Windows PowerShell 5.1 defaults to TLS 1.0/1.1, which GitHub refuses.
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

    $cpu = $env:PROCESSOR_ARCHITEW6432 # set in a 32-bit PowerShell on 64-bit Windows
    if (-not $cpu) { $cpu = $env:PROCESSOR_ARCHITECTURE }
    switch ($cpu) {
        'AMD64' { $arch = 'amd64' }
        'ARM64' { $arch = 'arm64' }
        default { Fail "unsupported CPU $($cpu): Syre is built for amd64 and arm64" }
    }

    $noSetup = $env:SYRE_NO_SETUP -and @('0', 'false', 'no') -notcontains $env:SYRE_NO_SETUP
    if ($env:SYRE_INSTALL_DIR -and -not $noSetup) {
        Fail 'SYRE_INSTALL_DIR works only with SYRE_NO_SETUP=1: syre setup installs into its own per-user place'
    }
    $defaultDir = Join-Path $env:LOCALAPPDATA 'Programs\Syre'
    $dir = if ($env:SYRE_INSTALL_DIR) { $env:SYRE_INSTALL_DIR } else { $defaultDir }

    $version = $env:SYRE_VERSION
    if ($env:SYRE_DOWNLOAD_URL) {
        $base = $env:SYRE_DOWNLOAD_URL.TrimEnd('/')
    } elseif ($version) {
        if (-not $version.StartsWith('v')) { $version = "v$version" }
        $base = "https://github.com/$repo/releases/download/$version"
    } else {
        $base = "https://github.com/$repo/releases/latest/download"
    }

    # Run a native command with its stderr dropped. Windows PowerShell 5.1 turns
    # redirected native stderr into errors, which 'Stop' would throw on.
    function Invoke-Quiet([string]$exe) {
        $ErrorActionPreference = 'Continue'
        & $exe @args 2>$null
    }

    # SHA-256 and unzip through .NET rather than Get-FileHash and Expand-Archive: under
    # a Restricted ExecutionPolicy PowerShell 7 cannot load the script module that has
    # Expand-Archive, and piping into iex must work there.
    function Get-Sha256([string]$path) {
        $sha = [Security.Cryptography.SHA256]::Create()
        $f = [IO.File]::OpenRead($path)
        try {
            return ([BitConverter]::ToString($sha.ComputeHash($f)) -replace '-', '').ToLowerInvariant()
        } finally {
            $f.Dispose()
            $sha.Dispose()
        }
    }

    function Get-File([string]$url, [string]$out) {
        try {
            Invoke-WebRequest -UseBasicParsing -Uri $url -OutFile $out
        } catch {
            Fail "cannot download $($url): $($_.Exception.Message)"
        }
    }

    $tmp = Join-Path $env:TEMP ('syre-install.' + [Guid]::NewGuid().ToString('N').Substring(0, 8))
    New-Item -ItemType Directory -Path $tmp | Out-Null
    try {
        Say "fetching $base/checksums.txt"
        Get-File "$base/checksums.txt" (Join-Path $tmp 'checksums.txt')

        # The release's zip for this CPU, named in checksums.txt: syre_<ver>_windows_<arch>.zip
        # (so the latest release needs no API call to find its version).
        $line = Get-Content (Join-Path $tmp 'checksums.txt') |
            Where-Object { $_ -match "^[0-9a-f]{64}  syre_[^_ ]+_windows_$arch\.zip$" } |
            Select-Object -First 1
        if (-not $line) { Fail "the release at $base has no archive for windows/$arch" }
        $want, $archive = $line -split '  ', 2

        Say "downloading $archive"
        $zip = Join-Path $tmp $archive
        Get-File "$base/$archive" $zip
        $have = Get-Sha256 $zip
        if ($have -ne $want) {
            Fail ("checksum mismatch for $($archive): expected $want, got $have. The download " +
                'is corrupt or was tampered with; nothing was installed')
        }
        Say "verified SHA-256 of $archive"

        # Authenticode check goes here once releases are signed (SYR-T4J5Y): require
        # Get-AuthenticodeSignature to be Valid for syre.exe and syred.exe, with our
        # publisher, before unblocking or running them.

        $x = Join-Path $tmp 'x'
        Add-Type -AssemblyName System.IO.Compression.FileSystem
        [IO.Compression.ZipFile]::ExtractToDirectory($zip, $x)
        $new = @{}
        foreach ($f in 'syre.exe', 'syred.exe') {
            $p = Join-Path $x $f
            if (-not (Test-Path -LiteralPath $p -PathType Leaf)) { Fail "$archive has no $f" }
            # Only now that the checksum matched: drop the Mark-of-the-Web, if any.
            Unblock-File -LiteralPath $p
            $new[$f] = $p
        }

        # An upgrade replaces running exes: stop the hub and syred first when the
        # installed ones differ. Their logon tasks run the binaries in the default place
        # only, so a SYRE_INSTALL_DIR install leaves them alone.
        $changed = $false
        foreach ($f in $new.Keys) {
            $old = Join-Path $dir $f
            if (-not (Test-Path -LiteralPath $old) -or
                (Get-Sha256 $old) -ne (Get-Sha256 $new[$f])) {
                $changed = $true
            }
        }
        $stoppedTasks = @()
        if ($changed -and (Test-Path -LiteralPath $dir)) {
            if ($dir -eq $defaultDir) {
                foreach ($task in '\syre-hub', '\syred') {
                    Invoke-Quiet schtasks.exe /Query /TN $task | Out-Null
                    if ($LASTEXITCODE -eq 0) {
                        Invoke-Quiet schtasks.exe /End /TN $task | Out-Null
                        $stoppedTasks += $task
                    }
                }
            }
            # A process's Path is spelled the way it was started, which can use 8.3
            # short names (C:\Users\RUNNER~1\...); GetFullPath expands them, so both
            # sides go through it before they are compared.
            $full = [IO.Path]::GetFullPath($dir).TrimEnd('\') + '\'
            Get-Process -Name syre, syred -ErrorAction SilentlyContinue |
                Where-Object {
                    $p = $_.Path
                    if (-not $p) { return $false }
                    try { $p = [IO.Path]::GetFullPath($p) } catch { }
                    $p.StartsWith($full, [StringComparison]::OrdinalIgnoreCase)
                } |
                ForEach-Object {
                    Say "stopping $($_.Name) (pid $($_.Id)) to upgrade it"
                    Stop-Process -Id $_.Id -Force -ErrorAction SilentlyContinue
                    $_.WaitForExit(10000) | Out-Null
                }
        }

        if (-not $noSetup) {
            # setup copies syre.exe and syred.exe from here to their place and restarts
            # the hub and syred on them: that is the upgrade.
            Say "running syre setup $args"
            & $new['syre.exe'] setup @args
            if ($LASTEXITCODE -ne 0) { Fail "syre setup failed (exit $LASTEXITCODE)" }
            return
        }

        New-Item -ItemType Directory -Force -Path $dir | Out-Null
        foreach ($f in $new.Keys) {
            $to = Join-Path $dir $f
            $part = "$to.install-tmp"
            Copy-Item -LiteralPath $new[$f] -Destination $part -Force
            if (Test-Path -LiteralPath $to) {
                # A still-running exe can't be overwritten but can be renamed.
                $old = "$to.old"
                Remove-Item -LiteralPath $old -Force -ErrorAction SilentlyContinue
                Move-Item -LiteralPath $to -Destination $old -Force
                Remove-Item -LiteralPath $old -Force -ErrorAction SilentlyContinue
            }
            Move-Item -LiteralPath $part -Destination $to -Force
        }
        foreach ($task in $stoppedTasks) {
            Invoke-Quiet schtasks.exe /Run /TN $task | Out-Null
        }
        $ver = (Invoke-Quiet (Join-Path $dir 'syre.exe') --version | Select-Object -First 1)
        Say "installed syre.exe and syred.exe ($ver) in $dir"
        $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
        if (-not (($userPath -split ';') -contains $dir) -and -not (($env:Path -split ';') -contains $dir)) {
            Say "note: $dir is not on your Path"
        }
        Say "run `"$(Join-Path $dir 'syre.exe') setup`" to start them at logon"
    } finally {
        Remove-Item -LiteralPath $tmp -Recurse -Force -ErrorAction SilentlyContinue
    }
}

Install-Syre @args
