# One-step LanLink setup for Windows. Run it via setup.cmd (double-click).
#  1. Makes sure Go is available; if not, downloads a private copy from go.dev
#     (checksum-verified, no admin, nothing added to PATH).
#  2. Builds lanlink.exe for this PC.
#  3. Downloads wintun.dll (the adapter driver, checksum-verified).
#  4. Installs to %LOCALAPPDATA%\Programs\LanLink, adds Start Menu and
#     Desktop shortcuts, and starts LanLink.
param([switch]$NoLaunch, [switch]$NoShortcuts, [string]$InstallDir = "")
$ErrorActionPreference = "Stop"
$ProgressPreference = "SilentlyContinue"   # makes downloads much faster on PowerShell 5
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

$root    = Split-Path $PSScriptRoot -Parent
$tools   = Join-Path $env:LOCALAPPDATA "LanLink\tools"
$install = if ($InstallDir) { $InstallDir } else { Join-Path $env:LOCALAPPDATA "Programs\LanLink" }
Set-Location $root

function Step($msg) { Write-Host ""; Write-Host "==> $msg" -ForegroundColor Cyan }
function Fail($msg) { Write-Host ""; Write-Host "Setup failed: $msg" -ForegroundColor Red; exit 1 }

trap { Fail $_.Exception.Message }

# --- 1. This PC -------------------------------------------------------------
Step "Checking this PC"
$cpu = $env:PROCESSOR_ARCHITEW6432; if (-not $cpu) { $cpu = $env:PROCESSOR_ARCHITECTURE }
switch ($cpu) {
    "AMD64" { $arch = "amd64" }
    "ARM64" { $arch = "arm64" }
    default { Fail "unsupported CPU '$cpu' (LanLink needs 64-bit Windows)" }
}
if ([Environment]::OSVersion.Version.Major -lt 10) { Fail "LanLink needs Windows 10 or 11" }
Write-Host "Windows $([Environment]::OSVersion.Version), $arch"

# --- 2. Go ------------------------------------------------------------------
$need = [version]((Select-String -Path go.mod -Pattern '^go (\S+)').Matches[0].Groups[1].Value)

function GoVersion($exe) {
    try { $out = & $exe version 2>$null } catch { return $null }
    if ($out -match 'go(\d+)\.(\d+)(?:\.(\d+))?') {
        $patch = if ($Matches[3]) { $Matches[3] } else { "0" }
        return [version]"$($Matches[1]).$($Matches[2]).$patch"
    }
    return $null
}

Step "Looking for Go $need or newer"
$go = $null
$candidates = @()
$sys = Get-Command go -ErrorAction SilentlyContinue
if ($sys) { $candidates += $sys.Source }
$candidates += (Join-Path $tools "go\bin\go.exe")
foreach ($c in $candidates) {
    if (-not (Test-Path $c)) { continue }
    $v = GoVersion $c
    if ($v -and $v -ge $need) { $go = $c; Write-Host "Using Go $v at $c"; break }
    if ($v) { Write-Host "Found Go $v at $c (too old)" }
}

if (-not $go) {
    Write-Host "Go not found; downloading a private copy (about 80 MB)..."
    $releases = Invoke-RestMethod -Uri "https://go.dev/dl/?mode=json" -UseBasicParsing
    $rel  = $releases | Where-Object { $_.stable } | Select-Object -First 1
    $file = $rel.files | Where-Object { $_.os -eq "windows" -and $_.arch -eq $arch -and $_.kind -eq "archive" } | Select-Object -First 1
    if (-not $file) { Fail "go.dev has no Windows/$arch download for $($rel.version)" }

    $tmp = Join-Path ([IO.Path]::GetTempPath()) ("lanlink-go-" + [guid]::NewGuid())
    New-Item -ItemType Directory $tmp | Out-Null
    try {
        $zip = Join-Path $tmp $file.filename
        Invoke-WebRequest -Uri "https://go.dev/dl/$($file.filename)" -OutFile $zip -UseBasicParsing
        $got = (Get-FileHash $zip -Algorithm SHA256).Hash
        if ($got -ne $file.sha256) { Fail "checksum mismatch for $($file.filename) (got $got, expected $($file.sha256))" }
        Write-Host "Checksum OK, unpacking..."
        if (Test-Path (Join-Path $tools "go")) { Remove-Item -Recurse -Force (Join-Path $tools "go") }
        New-Item -ItemType Directory -Force $tools | Out-Null
        $tar = Join-Path $env:SystemRoot "System32\tar.exe"
        if (Test-Path $tar) { & $tar -xf $zip -C $tools; if ($LASTEXITCODE) { Fail "could not unpack Go" } }
        else { Expand-Archive $zip -DestinationPath $tools }
    } finally {
        Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
    }
    $go = Join-Path $tools "go\bin\go.exe"
    Write-Host "Installed $($rel.version) in $tools\go"
}

# --- 3. Build ---------------------------------------------------------------
Step "Building LanLink (the first build downloads a few libraries)"
$version = "dev"
if (Get-Command git -ErrorAction SilentlyContinue) {
    try { $v = (git describe --tags --always --dirty 2>$null); if ($LASTEXITCODE -eq 0 -and $v) { $version = $v } } catch {}
}
$out = Join-Path $root "dist\windows"
New-Item -ItemType Directory -Force $out | Out-Null
$env:CGO_ENABLED = "0"; $env:GOOS = "windows"; $env:GOARCH = $arch
$env:GOTOOLCHAIN = "local"
$ld = "-s -w -X main.version=$version"
& $go build -trimpath -ldflags "$ld -H windowsgui" -o (Join-Path $out "lanlink.exe") ./cmd/lanlink
if ($LASTEXITCODE) { Fail "build failed (see the messages above)" }
& $go build -trimpath -ldflags "$ld" -o (Join-Path $out "lanlink-cli.exe") ./cmd/lanlink
if ($LASTEXITCODE) { Fail "build failed (see the messages above)" }
Remove-Item Env:GOOS, Env:GOARCH, Env:CGO_ENABLED, Env:GOTOOLCHAIN
Write-Host "Built LanLink $version"

# --- 4. Wintun --------------------------------------------------------------
Step "Getting the network adapter driver (wintun.dll)"
$marker = Join-Path $out "wintun.arch"
if ((Test-Path (Join-Path $out "wintun.dll")) -and (Test-Path $marker) -and ((Get-Content $marker) -eq $arch)) {
    Write-Host "Already present"
} else {
    & (Join-Path $PSScriptRoot "fetch-wintun.ps1") -Arch $arch -Dest $out
    Set-Content -Path $marker -Value $arch -Encoding ascii
}

# --- 5. Install -------------------------------------------------------------
Step "Installing to $install"
$running = Get-Process lanlink -ErrorAction SilentlyContinue
if ($running) {
    Write-Host "LanLink is running. Click Quit in the LanLink window, then press Enter here." -ForegroundColor Yellow
    [void](Read-Host)
    for ($i = 0; $i -lt 10 -and (Get-Process lanlink -ErrorAction SilentlyContinue); $i++) { Start-Sleep 1 }
    if (Get-Process lanlink -ErrorAction SilentlyContinue) { Fail "LanLink is still running; quit it and run setup again" }
}
New-Item -ItemType Directory -Force $install | Out-Null
foreach ($f in "lanlink.exe", "lanlink-cli.exe", "wintun.dll", "wintun-LICENSE.txt") {
    Copy-Item (Join-Path $out $f) $install -Force
}
$exe = Join-Path $install "lanlink.exe"

if (-not $NoShortcuts) {
    $shell = New-Object -ComObject WScript.Shell
    $places = @(
        (Join-Path ([Environment]::GetFolderPath("Programs")) "LanLink.lnk"),
        (Join-Path ([Environment]::GetFolderPath("Desktop")) "LanLink.lnk")
    )
    foreach ($p in $places) {
        $lnk = $shell.CreateShortcut($p)
        $lnk.TargetPath = $exe
        $lnk.WorkingDirectory = $install
        $lnk.Description = "LanLink - virtual LAN for gaming"
        $lnk.Save()
    }
    Write-Host "Added LanLink to the Start Menu and Desktop"
}

Step "Done"
Write-Host "LanLink is installed. It asks for admin rights when it starts (needed to create its network adapter)."
if (-not $NoLaunch) {
    Start-Process $exe
    Write-Host "Starting LanLink..."
}
