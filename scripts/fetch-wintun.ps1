# Downloads Wintun (the virtual network adapter driver from the WireGuard
# project, https://www.wintun.net) and puts wintun.dll next to lanlink.exe.
# The archive is checked against a pinned SHA-256 before anything is extracted.
#   ./scripts/fetch-wintun.ps1                      # amd64 into dist/windows
#   ./scripts/fetch-wintun.ps1 -Arch arm64 -Dest X  # other CPU / folder
param(
    [ValidateSet("amd64", "arm64", "x86", "arm")] [string]$Arch = "amd64",
    [string]$Dest = "dist/windows"
)
$ErrorActionPreference = "Stop"
$ProgressPreference = "SilentlyContinue"
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
Set-Location (Split-Path $PSScriptRoot -Parent)

$url    = "https://www.wintun.net/builds/wintun-0.14.1.zip"
$sha256 = "07C256185D6EE3652E09FA55C0B673E2624B565E02C4B9091C79CA7D2F24EF51"

$tmp = Join-Path ([IO.Path]::GetTempPath()) ("wintun-" + [guid]::NewGuid())
New-Item -ItemType Directory $tmp | Out-Null
try {
    $zip = Join-Path $tmp "wintun.zip"
    Invoke-WebRequest -Uri $url -OutFile $zip -UseBasicParsing
    $got = (Get-FileHash $zip -Algorithm SHA256).Hash
    if ($got -ne $sha256) {
        throw "Checksum mismatch for wintun.zip (got $got). Not installing it."
    }
    Expand-Archive $zip -DestinationPath $tmp
    New-Item -ItemType Directory -Force $Dest | Out-Null
    Copy-Item (Join-Path $tmp "wintun/bin/$Arch/wintun.dll") $Dest -Force
    Copy-Item (Join-Path $tmp "wintun/LICENSE.txt") (Join-Path $Dest "wintun-LICENSE.txt") -Force
    Write-Host "wintun.dll ($Arch) installed in $Dest"
} finally {
    Remove-Item -Recurse -Force $tmp
}
