#Requires -Version 7
param([string]$Go = 'go')

$ErrorActionPreference = 'Stop'
# 保留同一进程内的百轮验证，不切分轮数。两个独立进程使用各自的测试临时目录。
$gates = @(
    @{ Name = 'race'; Arguments = @('test', '-race', './...', '-count=1') }
    @{ Name = 'repeat'; Arguments = @('test', './internal/protocol', './internal/lock', './internal/state', './internal/process', '-count=100') }
)
$jobs = foreach ($gate in $gates) {
    Start-Job -Name $gate.Name -WorkingDirectory $PWD.Path -ArgumentList $Go,$gate -ScriptBlock {
        param($exe, $gate)
        $ErrorActionPreference = 'Stop'
        $name = $gate.Name
        $options = $gate.Arguments
        $timer = [Diagnostics.Stopwatch]::StartNew()
        Write-Host "[$name] go $($options -join ' ')"
        & $exe @options 2>&1 | ForEach-Object { Write-Host "[$name] $_" }
        $code = $LASTEXITCODE
        Write-Host "[$name] exit=$code elapsed=$([math]::Round($timer.Elapsed.TotalSeconds, 2))s"
        if ($code -ne 0) { throw "$name failed with exit code $code" }
    }
}

# 收齐两个结果，避免第二项成功掩盖第一项的失败。
$jobs | Receive-Job -Wait -ErrorAction Continue
$failed = @($jobs | Where-Object State -ne 'Completed')
if ($failed -or $jobs.Count -ne $gates.Count) {
    throw "Windows verification failed: $($failed.Name -join ', ')"
}
