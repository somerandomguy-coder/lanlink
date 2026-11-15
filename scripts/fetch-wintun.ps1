# Downloads Wintun (the virtual network adapter driver from the WireGuard
# project, https://www.wintun.net) and puts wintun.dll next to lanlink.exe.
# The archive is checked against a pinned SHA-256 before anything is extracted.
$ErrorActionPreference = "Stop"
Set-Location (Split-Path $PSScriptRoot -Parent)

$url    = "https://www.wintun.net/builds/wintun-0.14.1.zip"
$sha256 = "07C256185D6EE3652E09FA55C0B673E2624B565E02C4B9091C79CA7D2F24EF51"
$dest   = "dist/windows"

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
    New-Item -ItemType Directory -Force $dest | Out-Null
    Copy-Item (Join-Path $tmp "wintun/bin/amd64/wintun.dll") $dest -Force
    Copy-Item (Join-Path $tmp "wintun/LICENSE.txt") (Join-Path $dest "wintun-LICENSE.txt") -Force
    Write-Host "wintun.dll installed in $dest"
} finally {
    Remove-Item -Recurse -Force $tmp
}
