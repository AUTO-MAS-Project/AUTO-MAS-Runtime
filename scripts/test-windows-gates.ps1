#Requires -Version 7
# 用只写入临时目录的命令替身检查两项验证是否重叠、参数是否完整和失败是否传播。
$ErrorActionPreference = 'Stop'
$entry = Join-Path $PSScriptRoot 'verify-windows-gates.ps1'
$fixture = [IO.Directory]::CreateTempSubdirectory('runtime-gates-').FullName
$go = Join-Path $fixture 'go.ps1'
@'
$ErrorActionPreference = 'Stop'
$command = $args -join ' '
switch -Exact ($command) {
    'test -race ./... -count=1' { $name = 'race'; $peer = 'repeat' }
    'test ./internal/protocol ./internal/lock ./internal/state ./internal/process -count=100' {
        $name = 'repeat'; $peer = 'race'
    }
    default { throw "unexpected command: $command" }
}
New-Item -ItemType File -Path $name | Out-Null
$deadline = [DateTime]::UtcNow.AddSeconds(10)
while (-not (Test-Path -LiteralPath $peer)) {
    if ([DateTime]::UtcNow -gt $deadline) { throw 'peer did not start' }
    Start-Sleep -Milliseconds 50
}
New-Item -ItemType File -Path "$name.done" | Out-Null
if ($env:FAIL_GATE -eq $name) { exit 7 }
exit 0
'@ | Set-Content -LiteralPath $go -Encoding utf8

foreach ($case in 'success', 'race', 'repeat') {
    $dir = [IO.Directory]::CreateDirectory((Join-Path $fixture $case)).FullName
    Push-Location -LiteralPath $dir
    try {
        $env:FAIL_GATE = $case
        $log = & pwsh -NoLogo -NoProfile -NonInteractive -File $entry -Go $go 2>&1
        $code = $LASTEXITCODE
        if (($code -eq 0) -ne ($case -eq 'success') -or
            -not (Test-Path -LiteralPath 'race.done') -or -not (Test-Path -LiteralPath 'repeat.done')) {
            throw "Unexpected result for $case ($code): $log"
        }
        Write-Host "Passed: $case"
    } finally {
        Pop-Location
    }
}
