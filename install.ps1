# Chewe installer for Windows (PowerShell 5.1 or later).
#
#   irm https://raw.githubusercontent.com/ngandugilbert/chewe/main/install.ps1 | iex
#
# Environment variables, set before running:
#   CHEWE_VERSION          install that release, e.g. v0.1.0 (default: the latest;
#                          a pre-release when there is no stable release yet)
#   CHEWE_INSTALL_DIR      where to put chewe.exe (default: %LOCALAPPDATA%\Programs\chewe)
#   CHEWE_NO_MODIFY_PATH   set to 1 to leave your PATH alone

[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

function Install-Chewe {
    # Scoped to this function, so running through `irm | iex` leaves your session as it was.
    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue' # Invoke-WebRequest is much faster without the progress bar
    $repo = 'ngandugilbert/chewe'

    switch ($env:PROCESSOR_ARCHITECTURE) {
        'AMD64' { $arch = 'amd64' }
        'ARM64' { $arch = 'arm64' }
        default {
            if ($env:PROCESSOR_ARCHITEW6432 -eq 'AMD64') { $arch = 'amd64' }
            else { throw "Unsupported processor $($env:PROCESSOR_ARCHITECTURE): Chewe is built for amd64 and arm64." }
        }
    }

    $version = $env:CHEWE_VERSION
    if (-not $version) {
        $headers = @{ 'User-Agent' = 'chewe-installer' }
        try {
            $version = (Invoke-RestMethod -Headers $headers "https://api.github.com/repos/$repo/releases/latest").tag_name
        } catch {
            # No stable release yet: take the newest pre-release.
            $releases = Invoke-RestMethod -Headers $headers "https://api.github.com/repos/$repo/releases?per_page=1"
            if ($releases) { $version = @($releases)[0].tag_name }
        }
        if (-not $version) { throw "Couldn't find a release of $repo. Set CHEWE_VERSION, e.g. v0.1.0." }
    }
    if (-not $version.StartsWith('v')) { $version = "v$version" }
    $num = $version.Substring(1)
    $asset = "chewe_${num}_windows_${arch}.zip"
    $base = "https://github.com/$repo/releases/download/$version"

    $tmp = Join-Path ([IO.Path]::GetTempPath()) ("chewe-" + [Guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Path $tmp | Out-Null
    try {
        Write-Host "==> Downloading Chewe $version for windows/$arch" -ForegroundColor Green
        $zip = Join-Path $tmp $asset
        Invoke-WebRequest -UseBasicParsing -Uri "$base/$asset" -OutFile $zip
        $sums = (Invoke-WebRequest -UseBasicParsing -Uri "$base/checksums.txt").Content
        if ($sums -is [byte[]]) { $sums = [Text.Encoding]::UTF8.GetString($sums) }

        $want = $null
        foreach ($line in ($sums -split "`n")) {
            $parts = $line.Trim() -split '\s+'
            if ($parts.Count -eq 2 -and $parts[1] -eq $asset) { $want = $parts[0].ToLower() }
        }
        if (-not $want) { throw "$asset is not listed in checksums.txt" }
        $got = (Get-FileHash -Algorithm SHA256 -Path $zip).Hash.ToLower()
        if ($got -ne $want) { throw "Checksum mismatch for ${asset}: the download is corrupt or was tampered with." }
        Write-Host '==> Checksum verified' -ForegroundColor Green

        $dir = $env:CHEWE_INSTALL_DIR
        if (-not $dir) { $dir = Join-Path $env:LOCALAPPDATA 'Programs\chewe' }
        $unpacked = Join-Path $tmp 'pkg'
        Expand-Archive -Path $zip -DestinationPath $unpacked -Force
        $exe = Join-Path $unpacked 'chewe.exe'
        if (-not (Test-Path $exe)) { throw 'The archive has no chewe.exe.' }

        New-Item -ItemType Directory -Force -Path $dir | Out-Null
        $target = Join-Path $dir 'chewe.exe'
        if (Test-Path $target) {
            # A running chewe.exe can't be overwritten, but it can be renamed.
            $old = "$target.old"
            Remove-Item $old -Force -ErrorAction SilentlyContinue
            try { Rename-Item $target 'chewe.exe.old' -Force } catch { throw "Couldn't replace $target. Close Chewe and try again." }
        }
        Copy-Item $exe $target -Force
        Remove-Item "$target.old" -Force -ErrorAction SilentlyContinue # stays only while the old one is still running
        foreach ($doc in 'README.md', 'IMPLEMENTATION.md', 'chewe.example.yaml') {
            $src = Join-Path $unpacked $doc
            if (Test-Path $src) { Copy-Item $src $dir -Force }
        }
        Write-Host "==> Installed $target" -ForegroundColor Green

        if ($env:CHEWE_NO_MODIFY_PATH -ne '1') {
            $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
            if (-not $userPath) { $userPath = '' }
            $entries = $userPath -split ';' | Where-Object { $_ -ne '' }
            if (-not ($entries | Where-Object { $_.TrimEnd('\') -ieq $dir.TrimEnd('\') })) {
                $newPath = (@($entries) + $dir) -join ';'
                [Environment]::SetEnvironmentVariable('Path', $newPath, 'User')
                Write-Host "==> Added $dir to your PATH" -ForegroundColor Green
            }
            if (-not (($env:Path -split ';') | Where-Object { $_.TrimEnd('\') -ieq $dir.TrimEnd('\') })) {
                $env:Path = "$env:Path;$dir" # this window too
            }
        }

        $v = & $target version
        Write-Host "==> $v is ready" -ForegroundColor Green
        Write-Host ''
        Write-Host 'Start with:  chewe chat'
        Write-Host '(Other terminals that were already open need restarting to find it.)'
    } finally {
        Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
    }
}

Install-Chewe
