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
wsl.exe --version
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
