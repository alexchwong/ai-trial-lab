# Check the disk selection barrier without mounting or changing any disks.
$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'qualify-windows11-template.ps1')
$attachment = @{Path = 'fixture.vhdx'; DiskNumber = 7}
$blank = @{Number = 7; IsSystem = $false; IsBoot = $false; PartitionStyle = 'RAW'}
Assert-QualificationDisk $attachment $blank 'fixture.vhdx'
foreach ($change in @(@{Number=0}, @{IsSystem=$true}, @{IsBoot=$true}, @{PartitionStyle='GPT'})) {
    $other = $blank.Clone()
    foreach ($key in $change.Keys) { $other[$key] = $change[$key] }
    $refused = $false
    try { Assert-QualificationDisk $attachment $other 'fixture.vhdx' } catch { $refused = $true }
    if (-not $refused) { throw 'Accepted a disk other than the newly attached blank VHD.' }
}
