param([switch]$SnapshotBenchmark, [switch]$OverlayFS)

$ErrorActionPreference = 'Stop'
$env:WSL_UTF8 = '1'
$env:WSLENV = ''
$os = Get-CimInstance Win32_OperatingSystem
if ($env:RUNNER_ENVIRONMENT -ne 'github-hosted' -or $env:RUNNER_OS -ne 'Windows' -or
    $env:RUNNER_ARCH -ne 'X64' -or $os.ProductType -ne 3) {
    throw 'The worker probe requires disposable GitHub-hosted x64 Windows Server.'
}
. (Join-Path $PSScriptRoot 'check-wsl2-host.ps1')
function Invoke-Wsl([string[]]$Arguments) {
    wsl.exe --distribution $distro --user root --exec @Arguments
    if ($LASTEXITCODE -ne 0) { throw "WSL command exited with code $LASTEXITCODE." }
}
Invoke-Wsl @('apt-get', 'update', '-qq')
Invoke-Wsl @('env', 'DEBIAN_FRONTEND=noninteractive', 'apt-get', 'install', '-y', '-qq', 'docker.io', 'python3')
Invoke-Wsl @('systemctl', 'start', 'docker')
$linuxScripts = (Invoke-Wsl @('wslpath', '-u', $PSScriptRoot) | Select-Object -Last 1).Trim()
$probe = @('bash', "$linuxScripts/check-pinned-buildkit-worker.sh", '--github-wsl')
if ($SnapshotBenchmark -and $OverlayFS) { throw 'Choose one worker probe mode.' }
if ($SnapshotBenchmark) { $probe += '--snapshot-benchmark-pair' }
if ($OverlayFS) { $probe += '--overlayfs' }
Invoke-Wsl $probe
