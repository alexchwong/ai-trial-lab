# Entry point for Explorer, including repositories opened through the WSL share.
$ErrorActionPreference = 'Stop'
$stage = 'elevation'
$root = Split-Path $PSScriptRoot
$principal = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
try {
    if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
        $child = Start-Process powershell.exe -Verb RunAs -Wait -PassThru -ArgumentList (
            '-NoProfile -STA -ExecutionPolicy Bypass -File "' + $PSCommandPath + '"')
        exit $child.ExitCode
    }
    $stage = 'Windows 11 x64 with Hyper-V is required'
    $os = Get-CimInstance Win32_OperatingSystem
    if ($os.Caption -notmatch 'Windows 11' -or $env:PROCESSOR_ARCHITECTURE -ne 'AMD64') { throw $stage }
    $feature = Get-WindowsOptionalFeature -Online -FeatureName Microsoft-Hyper-V-All
    if ($feature.State -ne 'Enabled') {
        Add-Type -AssemblyName System.Windows.Forms
        if ([Windows.Forms.MessageBox]::Show('Enable Hyper-V for disposable qualification guests? Windows may require a restart.',
                'ATL qualification','YesNo') -ne 'Yes') { throw 'Hyper-V was not enabled.' }
        $stage = 'enable Hyper-V and restart Windows'
        $featureResult = Enable-WindowsOptionalFeature -Online -FeatureName Microsoft-Hyper-V-All -All -NoRestart
        if ($featureResult.RestartNeeded) {
            $resume = 'powershell.exe -NoProfile -STA -ExecutionPolicy Bypass -File "' + $PSCommandPath + '"'
            New-ItemProperty 'HKCU:\Software\Microsoft\Windows\CurrentVersion\RunOnce' -Name ATLWindowsQualification -Value $resume -Force | Out-Null
            Write-Host 'Restart Windows and sign in to resume qualification.'
            throw 'Restart required.'
        }
    }

    $stage = 'start the repository WSL session (Git and Python 3 required)'
    if ($root -match '^\\\\(?:wsl\.localhost|wsl\$)\\([^\\]+)\\(.+)$') {
        $wslArgs = @('-d',$Matches[1],'--cd',('/' + $Matches[2].Replace('\','/')))
    } elseif ($root -match '^[A-Za-z]:\\') {
        $wslArgs = @('--cd',$root)
    } else { throw 'Open the checkout from a local drive or its WSL share.' }
    & wsl.exe @wslArgs --exec /bin/bash scripts/qualify-windows11.sh --automatic
    if ($LASTEXITCODE -eq 20) { exit 1 }
    if ($LASTEXITCODE -ne 0) {
        # The shell reports and reveals its own bundle after its EXIT trap is armed.
        throw 'Qualification failed. Inspect the diagnostics shown in Explorer.'
    }
} catch {
    # This fallback covers cancellation, absent host features and failures before Bash starts.
    $output = Join-Path ([Environment]::GetFolderPath('DesktopDirectory')) ('ATL-qualification-' + [guid]::NewGuid().ToString('N') + '.zip')
    Add-Type -AssemblyName System.IO.Compression.FileSystem
    $zip = [IO.Compression.ZipFile]::Open($output,'Create')
    try {
        $writer = New-Object IO.StreamWriter($zip.CreateEntry('host-error.txt').Open())
        try { $writer.WriteLine("Blocked at $stage. HRESULT: $($_.Exception.HResult)") } finally { $writer.Dispose() }
    } finally { $zip.Dispose() }
    Write-Host "Host diagnostics: $output"
    Start-Process explorer.exe -ArgumentList ('/select,"' + $output + '"')
    exit 1
}
