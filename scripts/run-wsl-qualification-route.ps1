param(
    [Parameter(Mandatory)][ValidateSet('dedicated','existing','fresh')][string]$Route,
    [Parameter(Mandatory)][string]$Commit,
    [Parameter(Mandatory)][string]$Artifacts,
    [Parameter(Mandatory)][string]$Evidence,
    [switch]$RailpackDiagnostic,
    [switch]$OverlayFS,
    [switch]$SQLiteDiagnostic,
    [switch]$CheckSQLite,
    [switch]$FiveCycles,
    [ValidateSet('native','overlayfs')][string]$ExpectedSnapshotter = 'native',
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

if ($RailpackDiagnostic -and ($Route -ne 'fresh' -or $GuestId)) {
    throw 'Railpack diagnostics require a fresh GitHub-hosted Windows Server runner.'
}
if ($OverlayFS -and !$RailpackDiagnostic) { throw 'OverlayFS requires the Railpack diagnostic.' }
if ($SQLiteDiagnostic -and ($Route -ne 'existing' -or $GuestId)) {
    throw 'The SQLite diagnostic requires the hosted existing route.'
}
if ($CheckSQLite -and ($Route -eq 'fresh' -or $GuestId)) {
    throw 'SQLite qualification checkpoints require a hosted populated route.'
}
if ($FiveCycles -and ($Route -ne 'existing' -or $GuestId -or $SQLiteDiagnostic -or $RailpackDiagnostic)) {
    throw 'Five-cycle diagnostics require the hosted existing route.'
}
$env:ATL_WINDOWS_SQLITE_CHECKPOINTS = if ($CheckSQLite -or $SQLiteDiagnostic -or $FiveCycles) { '1' } else { '' }
$env:ATL_WINDOWS_EXPECTED_SNAPSHOTTER = $ExpectedSnapshotter
$env:ATL_WINDOWS_OVERLAYFS_DIAGNOSTIC = if ($OverlayFS) { '1' } else { '' }
$env:ATL_WINDOWS_SQLITE_DIAGNOSTIC = if ($SQLiteDiagnostic) { '1' } else { '' }
$env:ATL_WINDOWS_RAILPACK_DIAGNOSTIC = if ($RailpackDiagnostic) { '1' } else { '' }
$started = [Diagnostics.Stopwatch]::StartNew()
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
    if ($Route -eq 'fresh') { $env:ATL_WINDOWS_TEST_FRESH = '1' }
    $env:ATL_WINDOWS_TEST_DISTRO = $distro
    $env:ATL_WINDOWS_TEST_EVIDENCE = $Evidence
    $env:GITHUB_SHA = $Commit
    $env:GITHUB_WORKSPACE = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
    $env:ATL_WINDOWS_TEST_VERSION = (Get-Content (Join-Path $env:GITHUB_WORKSPACE 'VERSION') -Raw).Trim()
    Write-Redacted (Join-Path $Evidence 'host.txt') "$($os.Caption) build $($os.BuildNumber) $($env:PROCESSOR_ARCHITECTURE) route=$Route commit=$Commit"
    $raw = Join-Path $env:TEMP ("atl-qualification-" + [guid]::NewGuid().ToString('N') + '.txt')

    $stage = 'wsl2-boot'
    Write-Host "ATL_WSL_STAGE $stage"
    if ($GuestId) {
        Invoke-Checked wsl.exe @('--version')
        Invoke-Checked wsl.exe @('--install','--web-download','--distribution','Ubuntu-24.04','--name',$distro,'--no-launch')
        $kernel = Invoke-Checked wsl.exe @('-d',$distro,'-u','root','--exec','uname','-r')
        if ("$kernel" -notmatch '(?i)microsoft.*WSL2') { throw 'The guest did not boot a WSL2 kernel.' }
        Add-Content (Join-Path $Evidence 'host.txt') "WSL2 kernel $kernel"
    } else {
        & (Join-Path $PSScriptRoot 'check-wsl2-host.ps1') -DistroName $distro
    }
    $provisionSeconds = $started.Elapsed.TotalSeconds
    $stage = 'route-provision'
    Write-Host "ATL_WSL_STAGE $stage"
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
    Write-Host "ATL_WSL_STAGE $stage"
    $wslVersion = @(Invoke-Checked wsl.exe @('--version'))[0]
    $observedVersion = [regex]::Match($wslVersion, '\d+\.\d+(?:\.\d+)*').Value
    if (-not $observedVersion) { throw 'WSL did not report a version.' }
    @{ caption = $os.Caption; build = "$($os.BuildNumber)"; architecture = $env:PROCESSOR_ARCHITECTURE; wsl_version = $observedVersion
        runner_image = $env:ImageVersion; runner_class = 'windows-2025'; host_disk_backing = 'unavailable'
        sentinel_provision_seconds = $provisionSeconds } |
        ConvertTo-Json | Set-Content (Join-Path $Evidence 'host.json')
    $archives = @(Get-ChildItem (Join-Path $Artifacts 'candidate') -Filter '*.zip' -File)
    if ($archives.Count -ne 1) { throw 'Expected one raw rollout candidate ZIP.' }
    $candidate = $archives[0].FullName
    $fixtures = Join-Path $Artifacts 'cache'
    $receiptTool = Join-Path $PSScriptRoot 'windows_qualification.py'
    $fixtureArgs = @()
    if ($Route -ne 'fresh') { $fixtureArgs = @('--fixtures', $fixtures) }
    Invoke-Checked python (@($receiptTool, 'compare', $candidate) + $fixtureArgs) | Out-Null
    $extract = Join-Path $env:TEMP ("ATL packages " + [guid]::NewGuid().ToString('N'))
    Expand-Archive -LiteralPath $candidate -DestinationPath (Join-Path $extract 'candidate')
    $launchers = @(Get-ChildItem (Join-Path $extract 'candidate') -Recurse -Filter 'Start AI Lab.exe' -File)
    if ($launchers.Count -ne 1) { throw 'Expected exactly one normal candidate launcher.' }
    $env:ATL_WINDOWS_ROLLOUT_CANDIDATE = $launchers[0].FullName
    if ($Route -eq 'fresh' -and !$RailpackDiagnostic) {
        $testOnlyArchives = @(Get-ChildItem (Join-Path $Artifacts 'test-only') -Filter '*.zip' -File)
        if ($testOnlyArchives.Count -ne 1) { throw 'Expected one test-only refusal fixture.' }
        if ($env:ATL_QUALIFICATION_BUILD) {
            $fixtureArgs = @('--test-only', $testOnlyArchives[0].FullName)
            Invoke-Checked python (@($receiptTool, 'compare', $candidate) + $fixtureArgs) | Out-Null
        }
        Expand-Archive -LiteralPath $testOnlyArchives[0].FullName -DestinationPath (Join-Path $extract 'test-only')
        $testOnlyLaunchers = @(Get-ChildItem (Join-Path $extract 'test-only') -Recurse -Filter 'Start AI Lab.exe' -File)
        if ($testOnlyLaunchers.Count -ne 1) { throw 'Expected one test-only launcher.' }
        $env:ATL_WINDOWS_TEST_ONLY_PACKAGE = $testOnlyLaunchers[0].FullName
    } elseif ($Route -ne 'fresh') {
        $packages = foreach ($variant in 1..3) {
            $archives = @(Get-ChildItem (Join-Path $fixtures "variant-$variant") -Filter '*.zip' -File)
            if ($archives.Count -ne 1) { throw "Expected exactly one fixture archive for $variant." }
            $destination = Join-Path $extract "fixture-$variant"
            Expand-Archive -LiteralPath $archives[0].FullName -DestinationPath $destination
            $launchers = @(Get-ChildItem $destination -Recurse -Filter 'Start AI Lab.exe' -File)
            if ($launchers.Count -ne 1) { throw "Expected exactly one fixture launcher for $variant." }
            $launchers[0].FullName
        }
        $env:ATL_WINDOWS_CACHE_QUALIFICATION_PACKAGES = $packages -join ';'
    }
    $stage = 'lifecycle'
    Write-Host "ATL_WSL_STAGE $stage"
    $status = 'fail'
    Push-Location $env:GITHUB_WORKSPACE
    try {
        $go = Get-Command go.exe -CommandType Application -TotalCount 1 -ErrorAction Stop
        $phases = Join-Path $Evidence 'wsl-phases.jsonl'
        $testName = if ($FiveCycles) { 'TestPackagedWSLExistingFiveCycles' } elseif ($RailpackDiagnostic) { 'TestPackagedWSLRailpackDiagnostic' } elseif ($Route -eq 'fresh') { 'TestPackagedWSLFreshCandidate' } else { 'TestPackagedWSLActivation' }
        $testTimeout = if ($FiveCycles) { '-timeout=20m' } elseif ($OverlayFS) { '-timeout=34m' } else { '-timeout=125m' }
        $testArgs = 'test', '-count=1', $testTimeout, '-v', './cmd/ailab-win', '-run', ('^' + $testName + '$')
        $originalPreference = $ErrorActionPreference
        try {
            $ErrorActionPreference = 'Continue'
            & $go.Source @testArgs 2>&1 | ForEach-Object { "$_" } | Tee-Object -FilePath $raw | ForEach-Object {
                if ($_ -cmatch '^ATL_WSL_TIMING (\{"event":"(?:start|finish)","phase":"[a-z0-9-]{1,72}","cycle":(?:[0-9]|10),"elapsed_ms":[0-9]{1,9},"utc":"[0-9TZ:.\-]{20,30}"\})$') {
                    # Publish each safe record as it arrives. Cancellation may skip finally.
                    [IO.File]::AppendAllText($phases, $Matches[1] + "`n")
                    Write-Host $_
                } elseif ($_ -match '^ATL_(?:BUILD_WORKER |SQLITE_CHECKPOINT )' -or $_ -match '^ATL_RAILPACK_(PHASE \{|BUILDKIT |NPM_PROXY )' -or
                    $_ -match '^/operations/op_[a-f0-9]+ [a-z_]+(?: [a-z0-9_ ]{1,80})?$' -or
                    $_ -match '^(Shared webSpell, relay and SearXNG host readiness passed|(?:dockerfile|railpack|image) acquisition, runtime approval and functional verification passed)$') {
                    Write-Host $_
                }
            }
            $testExit = $LASTEXITCODE
        } finally {
            $ErrorActionPreference = $originalPreference
        }
    } finally {
        Pop-Location
    }
    if ($testExit -ne 0 -or (Get-Content $raw -Raw) -notmatch ("(?m)^--- PASS: " + $testName + " ")) {
        throw 'The packaged lifecycle suite failed or skipped. See lifecycle.txt.'
    }
    if ($RailpackDiagnostic -and (Get-Content $raw -Raw) -notmatch '(?m)^ATL_RAILPACK_PHASE .*"event":"windows_feature_pass"') {
        throw 'The Railpack diagnostic did not record a successful Windows feature response.'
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
    $result = @{ route = $Route; status = $status; stage = $stage; commit = $Commit }
    if ($RailpackDiagnostic) {
        $result.mode = if ($OverlayFS) { 'overlayfs-railpack' } else { 'railpack-diagnostic' }
        $result.expected_snapshotter = $ExpectedSnapshotter
        $result.clock = 'job elapsed stopwatch; phase timestamps in railpack-phases.jsonl'
        $result.route_elapsed_seconds = $started.Elapsed.TotalSeconds
        $result.candidate = ($env:ATL_QUALIFICATION_BUILD | ConvertFrom-Json).candidate
        $result.artifact_id = $env:ATL_QUALIFICATION_ARTIFACT
    }
    if ($SQLiteDiagnostic) {
        $result.mode = 'sqlite-diagnostic'
        $result.expected_snapshotter = 'native'
        $result.build = $env:ATL_QUALIFICATION_BUILD | ConvertFrom-Json
        $result.artifact_id = $env:ATL_QUALIFICATION_ARTIFACT
        $result.fixtures_artifact_id = $env:ATL_QUALIFICATION_FIXTURES_ARTIFACT
    }
    if ($FiveCycles) {
        $result.mode = 'existing-five-cycles'
        $result.requested_cycles = 5
        $result.build = $env:ATL_QUALIFICATION_BUILD | ConvertFrom-Json
        $result.artifact_id = $env:ATL_QUALIFICATION_ARTIFACT
        $result.fixtures_artifact_id = $env:ATL_QUALIFICATION_FIXTURES_ARTIFACT
    }
    if ($RailpackDiagnostic -or $SQLiteDiagnostic -or $FiveCycles) {
        $result.run_id = $env:GITHUB_RUN_ID
        $result.run_attempt = $env:GITHUB_RUN_ATTEMPT
        $result.job = $env:GITHUB_JOB
    }
    $result | ConvertTo-Json -Depth 10 | Set-Content (Join-Path $Evidence 'result.json')
    if (!$RailpackDiagnostic -and !$SQLiteDiagnostic -and !$FiveCycles -and $candidate -and $receiptTool -and $env:ATL_QUALIFICATION_BUILD) {
        Invoke-Checked python (@($receiptTool, 'route', $candidate, $Route, $Evidence) + $fixtureArgs) | Out-Null
    }
}
