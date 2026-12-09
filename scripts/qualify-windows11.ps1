param(
    [Parameter(Mandatory)][string]$InputRoot,
    [Parameter(Mandatory)][string]$Commit,
    [Parameter(Mandatory,ParameterSetName="Template")][string]$BaseDisk,
    [Parameter(Mandatory,ParameterSetName="Template")][string]$GuestCredential,
    [Parameter(Mandatory,ParameterSetName="Automatic")][switch]$Automatic
)
$ErrorActionPreference = 'Stop'
$run = [guid]::NewGuid().ToString('N')
$work = $null
$preserveWork = $false
$evidence = Join-Path $InputRoot 'evidence'
New-Item -ItemType Directory -Path $evidence -Force | Out-Null

try {
    $windows = Get-CimInstance Win32_OperatingSystem
    if ($windows.Caption -notmatch '\bWindows 11\b' -or $windows.ProductType -ne 1 -or [int]$windows.BuildNumber -lt 22000 -or
        $env:PROCESSOR_ARCHITECTURE -ne 'AMD64') { throw 'A Windows 11 x64 host is required.' }
    $principal = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
    if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
        throw 'Run from an elevated WSL terminal. Hyper-V administration requires elevation.'
    }
    Import-Module Hyper-V
    $switch = Get-VMSwitch -Name 'Default Switch'
    if ($switch.SwitchType -ne 'Internal') { throw 'Expected the Hyper-V Default Switch.' }
    $work = (New-Item -ItemType Directory -Path (Join-Path $env:TEMP "atl-win11-$run")).FullName
    if ($Automatic) {
        . (Join-Path $PSScriptRoot 'qualify-windows11-template.ps1')
        $random = [byte[]]::new(32)
        $rng = [Security.Cryptography.RandomNumberGenerator]::Create()
        try { $rng.GetBytes($random) } finally { $rng.Dispose() }
        $secure = ConvertTo-SecureString ('aA1!' + [Convert]::ToBase64String($random)) -AsPlainText -Force
        $credential = [pscredential]::new('ATLGuest',$secure)
        New-QualificationTemplate $work $credential
        $BaseDisk = Join-Path $work 'template.vhdx'
    }
    $base = Get-Item -LiteralPath $BaseDisk
    if ($base.PSIsContainer -or $base.Extension -ne '.vhdx' -or $base.FullName -notmatch '^[A-Z]:\\' -or
        ($base.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        throw 'Use a local, offline Windows 11 template VHDX.'
    }
    $disk = Get-VHD -Path $base.FullName
    if ($disk.Attached -or $disk.VhdType -eq 'Differencing') { throw 'The template disk must be standalone and offline.' }
    if (-not $Automatic) { $credential = Import-Clixml -LiteralPath $GuestCredential }
    if ($credential -isnot [pscredential] -or $credential.UserName -notmatch '^(?:\.\\)?[A-Za-z0-9_-]+$') {
        throw 'Use an Export-Clixml PSCredential for the disposable guest local admin.'
    }

    Copy-Item -LiteralPath (Join-Path $InputRoot 'source.zip') -Destination $work
    Copy-Item -LiteralPath (Join-Path $InputRoot 'artifacts') -Destination $work -Recurse

    $failures = 0
    foreach ($route in 'dedicated','existing') {
        $guestId = [guid]::NewGuid().ToString('N')
        $routeDir = Join-Path $evidence $route
        New-Item -ItemType Directory -Path $routeDir | Out-Null
        $vm = $null
        $session = $null
        $phase = 'create-disposable-guest'
        $runtime = $null
        try {
            $child = Join-Path $work "$guestId.vhdx"
            New-VHD -Path $child -ParentPath $base.FullName -Differencing | Out-Null
            $settings = @{
                Name = "ATL-Qualification-$guestId"; Generation = 2; MemoryStartupBytes = 8GB
                VHDPath = $child; Path = $work; SwitchName = $switch.Name
            }
            $vm = New-VM @settings
            Set-VM -VM $vm -AutomaticCheckpointsEnabled $false -AutomaticStartAction Nothing -AutomaticStopAction TurnOff
            Set-VMProcessor -VM $vm -Count 4 -ExposeVirtualizationExtensions $true
            Set-VMFirmware -VM $vm -EnableSecureBoot On
            Set-VMKeyProtector -VMName $vm.Name -NewLocalKeyProtector
            Enable-VMTPM -VMName $vm.Name
            Start-VM -VM $vm | Out-Null
            $phase = 'connect-powershell-direct'
            $deadline = (Get-Date).AddMinutes(20)
            do {
                try {
                    $session = New-PSSession -VMId $vm.Id -Credential $credential -ErrorAction Stop
                } catch {
                    Start-Sleep -Seconds 5
                }
            } until ($session -or (Get-Date) -gt $deadline)
            if (-not $session) { throw 'The guest did not accept PowerShell Direct within twenty minutes.' }
            if ($Automatic) {
                $phase = 'prepare-guest-tools'
                Invoke-Command -Session $session -ScriptBlock {
                    $ErrorActionPreference = 'Stop'
                    $env:Path = "C:\ATL-Tools\go\bin;$env:Path"
                    $msi = Start-Process msiexec.exe -ArgumentList '/i C:\ATL-Tools\wsl.msi /quiet /norestart' -Wait -PassThru
                    if ($msi.ExitCode -ne 0) { throw "WSL installer exited $($msi.ExitCode)." }
                    & go.exe version
                    if ($LASTEXITCODE) { throw 'Guest Go toolchain unavailable.' }
                }
            }
            $phase = 'stage-exact-inputs'
            $runtime = Invoke-Command -Session $session -ScriptBlock {
                $path = Join-Path $env:TEMP ("atl-test-" + [guid]::NewGuid().ToString('N'))
                (New-Item -ItemType Directory -Path $path).FullName
            }
            Copy-Item -ToSession $session -LiteralPath (Join-Path $work 'source.zip') -Destination $runtime
            Copy-Item -ToSession $session -LiteralPath (Join-Path $work 'artifacts') -Destination $runtime -Recurse
            $phase = 'run-qualification'
            Invoke-Command -Session $session -ArgumentList $runtime,$route,$Commit,$guestId -ScriptBlock {
                param($Root,$Route,$Commit,$GuestId)
                $ErrorActionPreference = 'Stop'
                $src = Join-Path $Root 'source'
                Expand-Archive -LiteralPath (Join-Path $Root 'source.zip') -DestinationPath $src
                $argsForRoute = @('-NoProfile','-NonInteractive','-ExecutionPolicy','Bypass',
                    '-File',(Join-Path $src 'scripts/run-wsl-qualification-route.ps1'),
                    '-Route',$Route,'-Commit',$Commit,'-GuestId',$GuestId,
                    '-Artifacts',(Join-Path $Root 'artifacts'),'-Evidence',(Join-Path $Root 'evidence'))
                & powershell.exe @argsForRoute
                if ($LASTEXITCODE -ne 0) { throw "Guest qualification exited $LASTEXITCODE." }
            }
            $phase = 'collect-evidence'
        } catch {
            $failures++
            $message = $_.Exception.Message -replace '(?i)([A-Z]:\\|\\\\)[^\r\n]+', '[path redacted]'
            Set-Content (Join-Path $routeDir 'host-error.txt') "$phase failed. $message"
        } finally {
            if ($session) {
                if ($runtime) {
                    try {
                        Copy-Item -FromSession $session -LiteralPath (Join-Path $runtime 'evidence') -Destination $routeDir -Recurse
                    } catch {
                        Set-Content (Join-Path $routeDir 'collection-error.txt') 'The guest did not return its diagnostic directory.'
                    }
                }
                Remove-PSSession $session
            }
            if ($vm) {
                try {
                    if ((Get-VM -Id $vm.Id).State -ne 'Off') { Stop-VM -VM $vm -TurnOff -Force }
                    Remove-VM -VM $vm -Force
                    Remove-Item -LiteralPath $child
                } catch {
                    Set-Content (Join-Path $routeDir 'cleanup-error.txt') "Could not clean up disposable guest $($vm.Id)."
                    $failures++
                    $preserveWork = $true
                }
            }
        }
        if ($phase -eq 'collect-evidence') {
            $receipt = Join-Path $routeDir 'evidence/result.json'
            if (-not (Test-Path -LiteralPath $receipt) -or (Get-Content -LiteralPath $receipt -Raw | ConvertFrom-Json).status -ne 'pass') {
                $failures++
            }
        }
    }
    if ($failures) { exit 1 }
} catch {
    $message = $_.Exception.Message -replace '(?i)([A-Z]:\\|\\\\)[^\r\n]+', '[path redacted]'
    Set-Content (Join-Path $evidence 'host-error.txt') $message
    exit 1
} finally {
    if ($work -and -not $preserveWork) { Remove-Item -LiteralPath $work -Recurse -Force }
}
