param(
    [Parameter(Mandatory)][ValidateSet('dedicated','existing')][string]$Route,
    [Parameter(Mandatory)][string]$Commit,
    [Parameter(Mandatory)][string]$Artifacts,
    [Parameter(Mandatory)][string]$Evidence,
    [string]$GuestId
)
$ErrorActionPreference = 'Stop'
$env:WSL_UTF8 = '1'
$env:WSLENV = ''

function Invoke-Checked([string]$Program, [string[]]$Arguments) {
    $ErrorActionPreference = 'Continue'
    $lines = & $Program @Arguments 2>&1 | ForEach-Object { "$_" }
    $code = $LASTEXITCODE
    if ($code -ne 0) {
        $hint = $lines | Select-Object -Last 8
        throw "$Program failed with exit code $code. $hint"
    }
    $lines
}

# Keep only selected diagnostic files and redact before writing shareable evidence.
function Write-Redacted([string]$Path, [string]$Text) {
    $Text = $Text -replace '(?im)^.*(?:authorization|password|passwd|api[_ -]?key|secret|bearer|csrf|cookie|(?:access|auth|refresh)[_ -]?token|challenge|\b(?:sk-or-v1-|sk-ant-|gh[pousr]_|github_pat_)\S+|private key).*$', '[redacted sensitive line]'
    $Text = $Text -replace '(?i)(https?://[^\s?#"<>]+)[?#][^\s"<>]+', '$1?[redacted]'
    $Text = $Text -replace '(?i)[A-Z]:[\\/]+Users[\\/]+[^\\/\s"]+', '[user-profile]'
    $Text = $Text -replace '(?i)/home/[^/\s"]+', '/home/[redacted]'
    [IO.File]::WriteAllText($Path, $Text)
}

$stage = 'host-preflight'
$status = 'blocked'
$raw = $null
New-Item -ItemType Directory -Path $Evidence -Force | Out-Null
$Evidence = (Resolve-Path -LiteralPath $Evidence).Path
try {
    $os = Get-CimInstance Win32_OperatingSystem
    if ($GuestId) {
        $system = Get-CimInstance Win32_ComputerSystem
        if ($GuestId -notmatch '^[0-9a-f]{32}$' -or $system.Model -ne 'Virtual Machine' -or
            $system.Manufacturer -ne 'Microsoft Corporation' -or $os.Caption -notmatch '\bWindows 11\b' -or $os.ProductType -ne 1 -or
            [int]$os.BuildNumber -lt 22000 -or $env:PROCESSOR_ARCHITECTURE -ne 'AMD64') {
            throw 'Expected a disposable Windows 11 x64 Hyper-V guest.'
        }
        $registrations = @(Get-ChildItem 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Lxss' -ErrorAction SilentlyContinue)
        if ($registrations.Count) { throw 'The guest account already has WSL registrations. Use a clean template.' }
        $distro = "ATL-VM-$GuestId"
    } else {
        if ($env:RUNNER_ENVIRONMENT -ne 'github-hosted' -or $env:RUNNER_OS -ne 'Windows') {
            throw 'Expected a disposable GitHub-hosted Windows runner.'
        }
        $distro = "ATL-CI-$env:GITHUB_RUN_ID-$env:GITHUB_RUN_ATTEMPT"
        if ($distro -notmatch '^ATL-CI-[0-9]+-[0-9]+$') { throw 'Invalid CI distro name.' }
    }
    if ($Route -eq 'existing') { $distro = 'ailab' }
    $env:ATL_WINDOWS_TEST_GUEST_ID = $GuestId
    $env:ATL_WINDOWS_TEST_ROUTE = $Route
    $env:ATL_WINDOWS_TEST_DISTRO = $distro
    $env:ATL_WINDOWS_TEST_EVIDENCE = $Evidence
    $env:GITHUB_SHA = $Commit
    $env:GITHUB_WORKSPACE = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
    $env:ATL_WINDOWS_TEST_VERSION = (Get-Content (Join-Path $env:GITHUB_WORKSPACE 'VERSION') -Raw).Trim()
    Write-Redacted (Join-Path $Evidence 'host.txt') "$($os.Caption) build $($os.BuildNumber) $($env:PROCESSOR_ARCHITECTURE) route=$Route commit=$Commit"
    $raw = Join-Path $env:TEMP ("atl-qualification-" + [guid]::NewGuid().ToString('N') + '.txt')

    $stage = 'wsl2-boot'
    if ($GuestId) {
        Invoke-Checked wsl.exe @('--version')
        Invoke-Checked wsl.exe @('--install','--web-download','--distribution','Ubuntu-24.04','--name',$distro,'--no-launch')
        $kernel = Invoke-Checked wsl.exe @('-d',$distro,'-u','root','--exec','uname','-r')
        if ("$kernel" -notmatch '(?i)microsoft.*WSL2') { throw 'The guest did not boot a WSL2 kernel.' }
        Add-Content (Join-Path $Evidence 'host.txt') "WSL2 kernel $kernel"
    } else {
        & (Join-Path $PSScriptRoot 'check-wsl2-host.ps1') -DistroName $distro
    }
    $stage = 'route-provision'
    $env:ATL_WINDOWS_TEST_SENTINEL = $distro
    if ($Route -eq 'existing') {
        if ($GuestId) { $sentinel = "ATL-VM-$GuestId-sentinel" }
        else { $sentinel = "ATL-CI-$env:GITHUB_RUN_ID-$env:GITHUB_RUN_ATTEMPT-sentinel" }
        $sentinelDir = (New-Item -ItemType Directory -Path (Join-Path $env:TEMP $sentinel)).FullName
        $seed = Join-Path $sentinelDir 'ubuntu.tar'
        Invoke-Checked wsl.exe @('--export',$distro,$seed)
        Invoke-Checked wsl.exe @('--import',$sentinel,(Join-Path $sentinelDir 'distro'),$seed,'--version','2')
        Remove-Item -LiteralPath $seed
        $env:ATL_WINDOWS_TEST_SENTINEL = $sentinel
        Invoke-Checked wsl.exe @('-d',$distro,'-u','root','--exec','/usr/bin/apt-get','update','-qq')
        Invoke-Checked wsl.exe @('-d',$distro,'-u','root','--exec','/usr/bin/env','DEBIAN_FRONTEND=noninteractive','/usr/bin/apt-get','install','-y','-qq','docker.io','docker-compose-v2')
        Invoke-Checked wsl.exe @('-d',$distro,'-u','root','--exec','/usr/sbin/useradd','--create-home','--shell','/bin/bash','--groups','docker','atl-ci')
        Invoke-Checked wsl.exe @('--manage',$distro,'--set-default-user','atl-ci')
        Invoke-Checked wsl.exe @('--terminate',$distro)
        Invoke-Checked wsl.exe @('-d',$distro,'-u','root','--exec','/usr/bin/systemctl','enable','--now','docker')
    }

    $stage = 'packages'
    $packages = @()
    $cachePackages = @()
    $archiveReceipts = @()
    $extract = Join-Path $env:TEMP ("atl-packages-" + [guid]::NewGuid().ToString('N'))
    foreach ($variant in 'wsl-activation-variant-1','wsl-activation-variant-2','wsl-activation-variant-3','candidate','legacy',
        'cache/variant-1','cache/variant-2','cache/variant-3') {
        $archives = @(Get-ChildItem (Join-Path $Artifacts $variant) -Filter '*.zip' -File)
        if ($archives.Count -ne 1) { throw "Expected one exact archive for $variant." }
        $destination = Join-Path $extract $variant
        Expand-Archive -LiteralPath $archives[0].FullName -DestinationPath $destination
        $launchers = @(Get-ChildItem $destination -Recurse -Filter 'Start AI Lab.exe' -File)
        if ($launchers.Count -ne 1) { throw "Expected one complete extracted launcher for $variant." }
        $archiveReceipts += [pscustomobject]@{
            name = $archives[0].Name
            fixture = $variant
            sha256 = (Get-FileHash -LiteralPath $archives[0].FullName).Hash.ToLowerInvariant()
            manifest = (Get-FileHash -LiteralPath (Join-Path $launchers[0].DirectoryName 'MANIFEST.json')).Hash.ToLowerInvariant()
        }
        if ($variant -eq 'candidate') {
            $env:ATL_WINDOWS_MIGRATION_CANDIDATE = $launchers[0].FullName
        } elseif ($variant -eq 'legacy') {
            $env:ATL_WINDOWS_LEGACY_PACKAGE = $launchers[0].FullName
        } elseif ($variant.StartsWith('cache/')) {
            $cachePackages += $launchers[0].FullName
        } else {
            $packages += $launchers[0].FullName
        }
    }
    $archiveReceipts | ConvertTo-Json | Set-Content (Join-Path $Evidence 'packages.json')
    $env:ATL_WINDOWS_TEST_PACKAGE = $packages -join ';'
    $env:ATL_WINDOWS_CACHE_QUALIFICATION_PACKAGES = $cachePackages -join ';'
    $stage = 'lifecycle'
    $status = 'fail'
    Push-Location $env:GITHUB_WORKSPACE
    try {
        $go = Get-Command go.exe -CommandType Application -TotalCount 1 -ErrorAction Stop
        $testArgs = 'test', '-count=1', '-timeout=35m', '-v', './cmd/ailab-win', '-run',
            'TestBootstrapCheckpoint|TestLauncherLogBoundsAndRedaction|TestWindowsLoopbackReadiness|TestSameGenerationReconnectAfterChildExit|^TestPackagedWSLActivation$'
        $originalPreference = $ErrorActionPreference
        try {
            $ErrorActionPreference = 'Continue'
            & $go.Source @testArgs 2>&1 | ForEach-Object { "$_" } | Set-Content -LiteralPath $raw
            $testExit = $LASTEXITCODE
        } finally {
            $ErrorActionPreference = $originalPreference
        }
    } finally {
        Pop-Location
    }
    if ($testExit -ne 0 -or (Get-Content $raw -Raw) -notmatch '(?m)^--- PASS: TestPackagedWSLActivation ') {
        throw 'The packaged lifecycle suite failed or skipped. See lifecycle.txt.'
    }
    $stage = 'lifecycle-scenarios-finished'
    $status = 'pass'
} catch {
    Write-Redacted (Join-Path $Evidence 'error.txt') $_.Exception.Message
    throw
} finally {
    if ($raw -and (Test-Path -LiteralPath $raw)) {
        $body = Get-Content -LiteralPath $raw -Raw
        Write-Redacted (Join-Path $Evidence 'lifecycle.txt') $body
        Get-Content (Join-Path $Evidence 'lifecycle.txt') | Write-Output
        Remove-Item -LiteralPath $raw
    }
    foreach ($name in 'launcher.log','launcher.log.1','launcher.log.2') {
        $path = Join-Path $Evidence "$name.raw"
        if (Test-Path -LiteralPath $path) {
            Write-Redacted (Join-Path $Evidence $name) (Get-Content -LiteralPath $path -Raw)
            Remove-Item -LiteralPath $path
        }
    }
    @{ route = $Route; status = $status; stage = $stage; commit = $Commit } |
        ConvertTo-Json | Set-Content (Join-Path $Evidence 'result.json')
}
