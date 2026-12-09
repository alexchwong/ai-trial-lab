param([string]$DistroName)

# GitHub discards this hosted VM at job exit, including the test distro.
$ErrorActionPreference = 'Stop'
if ($env:RUNNER_ENVIRONMENT -ne 'github-hosted' -or $env:RUNNER_OS -ne 'Windows') {
    throw 'This provisioning check requires a disposable GitHub-hosted Windows runner.'
}
$os = Get-CimInstance Win32_OperatingSystem
Write-Output "$($os.Caption) build $($os.BuildNumber), $env:RUNNER_ARCH, image $env:ImageVersion"
foreach ($feature in 'VirtualMachinePlatform','Microsoft-Windows-Subsystem-Linux') {
    Get-WindowsOptionalFeature -Online -FeatureName $feature | Select-Object FeatureName,State
}

# Use a fresh named distro, then invoke Linux itself. Installed components and
# the default WSL version cannot establish that this VM supports nested guests.
$distro = "ATL-CI-$env:GITHUB_RUN_ID-$env:GITHUB_RUN_ATTEMPT"
if ($DistroName -eq 'ailab' -and $env:ATL_WINDOWS_TEST_ROUTE -eq 'existing') { $distro = $DistroName }
$env:WSL_UTF8 = '1'
wsl.exe --version
if ($LASTEXITCODE -ne 0) {
    # Microsoft/WSL 3.0.5 signed release assets. The hosted Arm image can
    # have both optional features enabled with only the inbox WSL stub.
    $hashes = @{
        ARM64 = '0596d4e3f4df1d7c78eed39ac83576863a9fd663c90fac35f76ba7d2c8d79157'
        X64   = '2313efc5873e3f8552f42e77f950fabd913c0289078fa89d2100f3421a525eaa'
    }
    $arch = $env:RUNNER_ARCH.ToLowerInvariant()
    $msi = Join-Path $env:RUNNER_TEMP "wsl.3.0.5.0.$arch.msi"
    Invoke-WebRequest "https://github.com/microsoft/WSL/releases/download/3.0.5/wsl.3.0.5.0.$arch.msi" -OutFile $msi
    if ((Get-FileHash $msi).Hash -ne $hashes[$arch]) { throw 'WSL installer digest mismatch.' }
    $install = Start-Process msiexec.exe -ArgumentList "/i `"$msi`" /qn /norestart" -Wait -PassThru
    if ($install.ExitCode -ne 0) { throw "WSL installer returned $($install.ExitCode)." }
    wsl.exe --version
    if ($LASTEXITCODE -ne 0) { throw 'Installed WSL runtime is unavailable.' }
}
wsl.exe --set-default-version 2
if ($LASTEXITCODE -ne 0) { throw "Could not select WSL2 (exit $LASTEXITCODE)." }
wsl.exe --install --web-download --distribution Ubuntu-24.04 --name $distro --no-launch
if ($LASTEXITCODE -ne 0) { throw "Could not provision the test distro (exit $LASTEXITCODE)." }
$kernel = wsl.exe --distribution $distro --user root --exec uname -r
if ($LASTEXITCODE -ne 0 -or "$kernel" -notmatch '(?i)microsoft.*WSL2') {
    throw "The provisioned distro did not report a running WSL2 kernel: $kernel"
}
Write-Output "Booted $distro on kernel $kernel."
"Verified a WSL2 kernel on $($os.Caption) $($env:RUNNER_ARCH): $kernel. ATL lifecycle qualification is a separate test." >> $env:GITHUB_STEP_SUMMARY
