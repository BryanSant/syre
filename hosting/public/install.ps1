# Syre installer for Windows (SYR-7QD5Z, SYR-G6163). Windows PowerShell 5.1 and PowerShell 7.
#
#   irm https://syre.dev/install.ps1 | iex
#
# To pass arguments to `syre setup`:
#
#   & ([scriptblock]::Create((irm https://syre.dev/install.ps1))) --no-open
#
# It reads the signed latest-release pointer, downloads that release's SHA256SUMS and
# checks its signature against JumpKick's release key ($ReleaseRsaModulus below), checks
# the zip for this CPU against SHA256SUMS, and only then runs `syre setup` from it, which
# installs syre.exe and syred.exe in %LOCALAPPDATA%\Programs\Syre (added to your Path),
# starts the hub and this machine's syred at logon, and adds a Start menu entry. Run it
# again to upgrade: it stops the running hub and syred first so their files can be
# replaced. It needs no admin rights, and piping into iex works when the ExecutionPolicy
# is Restricted.
#
# Environment:
#   SYRE_VERSION=1.2.3     install that release instead of the latest
#   SYRE_NO_SETUP=1        only install the binaries, don't run `syre setup`
#   SYRE_INSTALL_DIR=dir   with SYRE_NO_SETUP=1: install the binaries there instead of
#                          %LOCALAPPDATA%\Programs\Syre
#   SYRE_SITE=url          the site whose /releases to read (default https://syre.dev,
#                          falling back to https://syre.web.app when syre.dev is unreachable)
#   SYRE_DOWNLOAD_URL=url  the releases directory itself (a mirror, or a local test
#                          server); default $SYRE_SITE/releases. https:// only, except
#                          http:// on loopback
#
# The whole script is one function, called on the last line, so a download cut off
# part-way runs nothing. It never calls exit (that would close the window it was piped
# into); errors are thrown.

function Install-Syre {
    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue'

    # JumpKick's release key, the one jk's and smaq's installers trust: SHA256SUMS and the
    # latest-release pointer are signed with it (RSA-3072, SHA-256, PKCS#1 v1.5).
    # RELEASE_RSA_SPKI in install.sh is the same key.
    $ReleaseRsaModulus = '2t27ZGJXSS9btuDOBzZN04fq8qcp9Ej/tNbmCpCo10Y6wjcQQY8sJfva4zqvhdZNZz/OEYvwePuZIkTVwmrCOU5jKHeHpP/9m9gYTx7DKr7o5koU/26UOi8kII2LfgU7J5iaYkVR3jUX54lGfXJbNJo2VY7aFRPojW+aCBAI7O0GbQ2h60HK12ltdIk3yomWbBpEYs7XTCScU+jAz2RKpznX966Ue9Obhw5r1/hDITBLbCSEChjsVXwx1343k17xXVgreO8X+gwrwBDw9MwSIpGg5LwJ7enLpW6ua8sfLRnjhyyeBJ+RMrc30KVHfPsgYuSvlF1iCcokM8JJBOK7XGKQSszUn2D/fPC5xjOmDT/4K6c0GnSmybSfzL6zUa5ShIkuiq4eix+WfJ7PGl77vqxQUT4/nURMsFVQJ+Qe9+7pegXbW9/oLZ01/+6AKuZaf7qyMN89p3nGJiOTgACOygY8YEc/Xl3Ue4zxgbu/dR+S3P8dATD2iBhGs6AHR8OP'
    $ReleaseRsaExponent = 'AQAB'
    # The release this installer ships with. A signed pointer naming anything older is a
    # rollback and is refused; SYRE_VERSION installs an older release on purpose.
    $ReleaseFloor = "0.5.0"

    function Say([string]$msg) { [Console]::Error.WriteLine("syre-install: $msg") }
    function Fail([string]$msg) { throw "syre-install: error: $msg" }

    if ($ExecutionContext.SessionState.LanguageMode -ne 'FullLanguage') {
        Fail ("PowerShell runs in $($ExecutionContext.SessionState.LanguageMode) mode here (an " +
            'application control policy), which this installer cannot run in. Download ' +
            'syre_<version>_windows_<arch>.zip, SHA256SUMS and SHA256SUMS.sig from ' +
            'https://github.com/BryanSant/syre/releases, check them, unpack the zip and run syre.exe setup.')
    }
    if ($PSVersionTable.PSVersion.Major -lt 5) {
        Fail "needs PowerShell 5.1 or later (this is $($PSVersionTable.PSVersion))"
    }
    if ($PSVersionTable.PSEdition -ne 'Core' -or $IsWindows) {
        # Windows PowerShell or pwsh on Windows.
    } else {
        Fail 'this installer is for Windows; on Linux and macOS use install.sh'
    }
    # Windows PowerShell 5.1 defaults to TLS 1.0/1.1, which the site refuses.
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

    $fallback = $null
    if ($env:SYRE_DOWNLOAD_URL) {
        $base = $env:SYRE_DOWNLOAD_URL.TrimEnd('/')
    } elseif ($env:SYRE_SITE) {
        $base = $env:SYRE_SITE.TrimEnd('/') + '/releases'
    } else {
        $base = 'https://syre.dev/releases'
        $fallback = 'https://syre.web.app/releases'
    }

    # https://, or http:// to this machine (a local test server).
    function Test-AllowedUri([Uri]$u) {
        if ($u.Scheme -ceq 'https') { return $true }
        return ($u.Scheme -ceq 'http' -and $u.IsLoopback)
    }

    # Downloads $Url to $OutFile, following redirects one hop at a time and refusing a hop
    # to anything Test-AllowedUri refuses (Windows PowerShell 5.1's Invoke-WebRequest would
    # follow https to http by itself). Returns 0, or the HTTP status of a refusal, or -1
    # when the server could not be reached at all.
    function Save-Url([string]$Url, [string]$OutFile) {
        $uri = $null
        if (-not [Uri]::TryCreate($Url, [UriKind]::Absolute, [ref]$uri) -or -not (Test-AllowedUri $uri)) {
            Fail "the release URL must be https:// (http:// only on loopback): $Url"
        }
        for ($hop = 0; ; $hop++) {
            $request = [Net.HttpWebRequest]::Create($uri)
            $request.AllowAutoRedirect = $false
            $request.UserAgent = 'syre-installer'
            # Up to the response headers; an unreachable site shouldn't take the default 100 s.
            $request.Timeout = 15000
            $response = $null
            try {
                $response = $request.GetResponse()
            } catch {
                $cause = $_.Exception
                while ($cause -and $cause -isnot [Net.WebException]) { $cause = $cause.InnerException }
                if ($cause -and $cause.Response) {
                    $response = $cause.Response
                } else {
                    return -1
                }
            }
            try {
                $status = [int]$response.StatusCode
                if ($status -ge 200 -and $status -lt 300) {
                    $body = $response.GetResponseStream()
                    $file = [IO.File]::Create($OutFile)
                    try { $body.CopyTo($file) } finally { $file.Dispose(); $body.Dispose() }
                    return 0
                }
                $location = $response.Headers['Location']
                if ($status -lt 300 -or $status -ge 400 -or -not $location) { return $status }
                if ($hop -ge 10) { Fail "$Url redirects more than 10 times" }
                $next = New-Object -TypeName Uri -ArgumentList @($uri, $location)
                if (-not (Test-AllowedUri $next)) { Fail "$uri redirects to $next, which is not HTTPS" }
                $uri = $next
            } finally {
                $response.Dispose()
            }
        }
    }

    # Get-First PATH FILE: $base/PATH, moving to the fallback site when the default one
    # can't be reached at all (before syre.dev's DNS is live).
    function Get-First([string]$path, [string]$out) {
        $r = Save-Url "$($st.base)/$path" $out
        if ($r -eq -1 -and $st.fallback) {
            Say "$($st.base) is unreachable; trying $($st.fallback)"
            $st.base = $st.fallback
            $r = Save-Url "$($st.base)/$path" $out
        }
        $st.fallback = $null
        return $r
    }
    $st = @{ base = $base; fallback = $fallback }

    # Checks the release key's signature (base64 text in $sigText) over the exact $signed bytes.
    function Assert-Signature([byte[]]$signed, [string]$sigText, [string]$what) {
        if ($sigText -cnotmatch '^[A-Za-z0-9+/]+={0,2}\r?\n?\z') { Fail "the $what signature is malformed; refusing the download" }
        try {
            $sig = [Convert]::FromBase64String($sigText.TrimEnd([char[]]"`r`n"))
        } catch {
            Fail "the $what signature is not valid base64"
        }
        $p = New-Object System.Security.Cryptography.RSAParameters
        $p.Modulus = [Convert]::FromBase64String($ReleaseRsaModulus)
        $p.Exponent = [Convert]::FromBase64String($ReleaseRsaExponent)
        if ($sig.Length -ne $p.Modulus.Length) { Fail "the $what signature has the wrong RSA length" }
        $rsa = [Security.Cryptography.RSA]::Create()
        try {
            $rsa.ImportParameters($p)
            $ok = $rsa.VerifyData($signed, $sig, [Security.Cryptography.HashAlgorithmName]::SHA256,
                [Security.Cryptography.RSASignaturePadding]::Pkcs1)
        } finally {
            $rsa.Dispose()
        }
        if (-not $ok) {
            Fail ("the $what signature does not verify against Syre's release key: the download " +
                'is corrupt or was tampered with; nothing was installed')
        }
    }

    # The one exact SHA256SUMS entry for $name; fails on a malformed or duplicated file.
    function Get-SumsEntry([byte[]]$bytes, [string]$name) {
        try {
            $text = (New-Object -TypeName Text.UTF8Encoding -ArgumentList @($false, $true)).GetString($bytes)
        } catch {
            Fail 'the release SHA256SUMS is not valid UTF-8'
        }
        $lines = $text.Split([char]10)
        $seen = @{}
        $found = $null
        for ($i = 0; $i -lt $lines.Length; $i++) {
            $line = $lines[$i]
            if ($line.Length -eq 0 -and $i -eq ($lines.Length - 1)) { continue }
            if ($line -cnotmatch '^([0-9A-Fa-f]{64})  ([A-Za-z0-9][A-Za-z0-9._-]*)$') { Fail 'the release SHA256SUMS has a malformed entry' }
            if ($seen.ContainsKey($Matches[2])) { Fail "the release SHA256SUMS names $($Matches[2]) twice" }
            $seen[$Matches[2]] = $true
            if ($Matches[2] -ceq $name) { $found = $Matches[1].ToLowerInvariant() }
        }
        if (-not $found) { Fail "the release SHA256SUMS has no entry for $name" }
        return $found
    }

    # True when version $a is older than $b; a pre-release (0.6.0-rc1) is below its release.
    function Test-Older([string]$a, [string]$b) {
        $ca = [version]($a -replace '^([0-9]+\.[0-9]+\.[0-9]+).*', '$1')
        $cb = [version]($b -replace '^([0-9]+\.[0-9]+\.[0-9]+).*', '$1')
        $pre = '^[0-9]+\.[0-9]+\.[0-9]+-'
        return ($ca -lt $cb) -or ($ca -eq $cb -and $a -cmatch $pre -and $b -cnotmatch $pre)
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

    $tmp = Join-Path $env:TEMP ('syre-install.' + [Guid]::NewGuid().ToString('N').Substring(0, 8))
    New-Item -ItemType Directory -Path $tmp | Out-Null
    try {
        $version = $env:SYRE_VERSION
        if ($version) { $version = $version.TrimStart('v') }
        if (-not $version) {
            Say "reading the latest release from $($st.base)/latest/LATEST"
            $pointer = Join-Path $tmp 'LATEST'
            $r = Get-First 'latest/LATEST' $pointer
            if ($r -eq 404 -or $r -eq 403) {
                Fail ("no Syre release has been published at $($st.base) yet (there is no latest/LATEST), " +
                    'so there is nothing to install. Watch https://github.com/BryanSant/syre for the first ' +
                    'release, or build from source (make all).')
            }
            if ($r -eq -1) { Fail "cannot reach $($st.base)/latest/LATEST" }
            if ($r -ne 0) { Fail "cannot read $($st.base)/latest/LATEST (HTTP $r)" }

            # Exactly three LF-terminated lines: version, issued, and the signature over the
            # exact bytes of the first two.
            $bytes = [IO.File]::ReadAllBytes($pointer)
            foreach ($b in $bytes) { if ($b -gt 127) { Fail 'the latest-release pointer is not ASCII; refusing' } }
            $text = [Text.Encoding]::ASCII.GetString($bytes)
            if ($text -cnotmatch '^version ([0-9]+\.[0-9]+\.[0-9]+(?:[-.][A-Za-z0-9]+)*)\nissued ([0-9]{1,18})\nsignature ([A-Za-z0-9+/]+={0,2})\n\z') {
                Fail "the latest-release pointer at $($st.base) is malformed; refusing"
            }
            $version = $Matches[1]
            $sigText = $Matches[3]
            $signed = [Text.Encoding]::ASCII.GetBytes("version $($Matches[1])`nissued $($Matches[2])`n")
            Assert-Signature $signed $sigText 'latest-release pointer'
            if (Test-Older $version $ReleaseFloor) {
                Fail ("the latest-release pointer names $version, older than the $ReleaseFloor this installer " +
                    'ships with; refusing a rolled-back pointer (set SYRE_VERSION to install an older release on purpose)')
            }
        }
        if ($version -cnotmatch '^[A-Za-z0-9._-]+$') { Fail "invalid release version: $version" }

        $sums = Join-Path $tmp 'SHA256SUMS'
        $r = Get-First "$version/SHA256SUMS" $sums
        if ($r -ne 0) { Fail "cannot download $($st.base)/$version/SHA256SUMS (status $r): is $version a Syre release?" }
        $rel = "$($st.base)/$version"
        $sigFile = Join-Path $tmp 'SHA256SUMS.sig'
        $r = Save-Url "$rel/SHA256SUMS.sig" $sigFile
        if ($r -ne 0) { Fail "cannot download $rel/SHA256SUMS.sig (status $r)" }
        $sumsBytes = [IO.File]::ReadAllBytes($sums)
        Assert-Signature $sumsBytes ([Text.Encoding]::ASCII.GetString([IO.File]::ReadAllBytes($sigFile))) 'release'
        Say "verified the signature of Syre $version's SHA256SUMS"

        $archive = "syre_$($version)_windows_$arch.zip"
        $want = Get-SumsEntry $sumsBytes $archive
        Say "downloading $archive"
        $zip = Join-Path $tmp $archive
        $r = Save-Url "$rel/$archive" $zip
        if ($r -ne 0) { Fail "cannot download $rel/$archive (status $r)" }
        $have = Get-Sha256 $zip
        if ($have -ne $want) {
            Fail ("checksum mismatch for $($archive): expected $want, got $have. The download " +
                'is corrupt or was tampered with; nothing was installed')
        }
        Say "verified SHA-256 of $archive"

        $x = Join-Path $tmp 'x'
        Add-Type -AssemblyName System.IO.Compression.FileSystem
        [IO.Compression.ZipFile]::ExtractToDirectory($zip, $x)
        $new = @{}
        foreach ($f in 'syre.exe', 'syred.exe') {
            $p = Join-Path $x $f
            if (-not (Test-Path -LiteralPath $p -PathType Leaf)) { Fail "$archive has no $f" }
            # Only now that the signature and checksum matched: drop the Mark-of-the-Web, if any.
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
                    try { $p = [IO.Path]::GetFullPath($p) } catch { Write-Verbose "comparing $p as spelled: $_" }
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
