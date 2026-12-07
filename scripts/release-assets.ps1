#Requires -Version 7.0
param(
    [Parameter(Mandatory)][string]$Directory,
    [Parameter(Mandatory)][string]$WindowsBinary,
    [Parameter(Mandatory)][ValidatePattern('^v[A-Za-z0-9._-]+$')][string]$Tag,
    [switch]$Write
)
$ErrorActionPreference = 'Stop'
$names = @($WindowsBinary, "auto-mas-runtime_${Tag}_linux_amd64", "auto-mas-runtime_${Tag}_linux_arm64")
$expected = @($names) + 'SHA256SUMS.txt'
$actual = @(Get-ChildItem -LiteralPath $Directory -Force | ForEach-Object {
    if ($_.PSIsContainer -or $_.LinkType) { throw "invalid release entry: $_" }
    $_.Name
})
if (@(Compare-Object $expected $actual -CaseSensitive).Count -ne 0) { throw 'unexpected release asset set' }
$manifest = Join-Path $Directory 'SHA256SUMS.txt'
$lines = @($names | ForEach-Object {
    $hash = (Get-FileHash -LiteralPath (Join-Path $Directory $_) -Algorithm SHA256).Hash.ToLowerInvariant()
    "$hash  $_"
})
if ($Write) {
    # 首先核对签名构建阶段带来的 Windows 摘要，再扩展为三目标清单。
    if ((Get-Content -LiteralPath $manifest -Raw).TrimEnd("`r", "`n") -cne $lines[0]) {
        throw 'signed package checksum mismatch'
    }
    $lines | Set-Content -LiteralPath $manifest -Encoding ascii
} elseif ((Get-Content -LiteralPath $manifest -Raw).TrimEnd("`r", "`n").Replace("`r`n", "`n") -cne ($lines -join "`n")) {
    throw 'release checksum mismatch'
}
