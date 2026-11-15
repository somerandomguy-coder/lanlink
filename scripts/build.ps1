# Builds LanLink for Windows and Ubuntu into dist/.
#   dist/windows/lanlink.exe      the app (no console window)
#   dist/windows/lanlink-cli.exe  same program with a console, for `server` / `connect`
#   dist/linux/lanlink            the app for Ubuntu (amd64)
# Run scripts/fetch-wintun.ps1 once to add wintun.dll next to the Windows exe.
$ErrorActionPreference = "Stop"
Set-Location (Split-Path $PSScriptRoot -Parent)

$version = "dev"
try { $v = (git describe --tags --always --dirty 2>$null); if ($LASTEXITCODE -eq 0 -and $v) { $version = $v } } catch {}
$ld = "-s -w -X main.version=$version"

New-Item -ItemType Directory -Force dist/windows, dist/linux | Out-Null

$env:CGO_ENABLED = "0"
$env:GOOS = "windows"; $env:GOARCH = "amd64"
go build -trimpath -ldflags "$ld -H windowsgui" -o dist/windows/lanlink.exe ./cmd/lanlink
go build -trimpath -ldflags "$ld" -o dist/windows/lanlink-cli.exe ./cmd/lanlink

$env:GOOS = "linux"; $env:GOARCH = "amd64"
go build -trimpath -ldflags "$ld" -o dist/linux/lanlink ./cmd/lanlink
Copy-Item scripts/install-linux.sh dist/linux/install.sh

Remove-Item Env:GOOS, Env:GOARCH, Env:CGO_ENABLED
Write-Host "Built $version into dist/"
if (-not (Test-Path dist/windows/wintun.dll)) {
    Write-Host "Note: dist/windows/wintun.dll is missing - run scripts/fetch-wintun.ps1"
}
