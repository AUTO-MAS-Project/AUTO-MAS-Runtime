#Requires -Version 7.0
[CmdletBinding()]
param([Parameter(Mandatory)][ValidatePattern('^v[A-Za-z0-9._-]+$')][string]$Tag,
      [Parameter(Mandatory)][string]$AssetsDirectory)
Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
$expected = @("auto-mas-runtime-$Tag.exe")
foreach ($os in @('linux','darwin')) {
    foreach ($arch in @('amd64','arm64')) { $expected += "auto-mas-runtime_${Tag}_${os}_${arch}" }
}
$actual = @(Get-ChildItem -LiteralPath $AssetsDirectory -File | Where-Object Name -cne 'SHA256SUMS.txt')
if ($actual.Count -ne 5 -or @(Compare-Object -CaseSensitive ($expected | Sort-Object) ($actual.Name | Sort-Object)).Count -ne 0) {
    throw 'release must contain exactly the signed Windows executable and four POSIX binaries'
}
$darwinAssets = @("auto-mas-runtime_${Tag}_darwin_amd64", "auto-mas-runtime_${Tag}_darwin_arm64")
$darwinHashes = Join-Path $AssetsDirectory 'darwin-hashes'
$lines = foreach ($name in ($expected | Sort-Object)) {
    $path = Join-Path $AssetsDirectory $name
    if ((Get-Item -LiteralPath $path).Length -le 0) { throw "empty release asset: $name" }
    $hash = (Get-FileHash -LiteralPath $path -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($name -cin $darwinAssets) {
        $checksum = Join-Path $darwinHashes "$name.sha256"
        if (-not (Test-Path -LiteralPath $checksum -PathType Leaf)) { throw "missing macOS build checksum: $name" }
        $smokeHash = ([string](Get-Content -LiteralPath $checksum -Raw)).Trim()
        if ($smokeHash -cnotmatch '^[0-9a-f]{64}$') { throw "invalid macOS build checksum: $name" }
        if ($smokeHash -cne $hash) { throw "macOS release asset differs from smoke-verified build: $name" }
    }
    "$hash  $name"
}
$manifest = Join-Path $AssetsDirectory 'SHA256SUMS.txt'
[IO.File]::WriteAllText($manifest, ($lines -join "`n") + "`n", [Text.Encoding]::ASCII)
