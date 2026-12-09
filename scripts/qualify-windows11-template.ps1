# Build a throwaway disk from owner-selected Windows media. No physical disk
# is selected by name, drive letter, size or enumeration order.
function Assert-QualificationDisk($Attachment, $Disk, [string]$ExpectedPath) {
    if (@($Disk).Count -ne 1 -or $null -eq $Disk.Number -or
        $Attachment.Path -ne $ExpectedPath -or $Attachment.DiskNumber -ne $Disk.Number -or
        $Disk.IsSystem -or $Disk.IsBoot -or $Disk.PartitionStyle -ne 'RAW') {
        throw 'Could not verify the newly created blank virtual disk.'
    }
}

function New-QualificationTemplate([string]$Directory, [pscredential]$Credential) {
    Add-Type -AssemblyName System.Windows.Forms
    $picker = New-Object Windows.Forms.OpenFileDialog
    $picker.Title = 'Select official Windows 11 x64 installation media for the disposable guests'
    $picker.Filter = 'Windows installation ISO (*.iso)|*.iso'
    try {
        if ($picker.ShowDialog() -ne 'OK') { throw 'Windows media selection cancelled.' }
        $iso = $picker.FileName
    } finally { $picker.Dispose() }
    if ([Windows.Forms.MessageBox]::Show('Use this Windows installation media under its license terms to create two disposable qualification guests?',
            'ATL qualification','YesNo') -ne 'Yes') { throw 'Guest installation was declined.' }

    $vhd = Join-Path $Directory 'template.vhdx'
    $mountedVhd = $false
    $mountedISO = $false
    try {
        $image = Get-DiskImage -ImagePath $iso
        if (-not $image.Attached) {
            $image = Mount-DiskImage -ImagePath $iso -Access ReadOnly -PassThru
            $mountedISO = $true
        }
        $media = ($image | Get-Volume).DriveLetter + ':\sources'
        $wim = Join-Path $media 'install.wim'
        if (-not (Test-Path -LiteralPath $wim)) { $wim = Join-Path $media 'install.esd' }
        $edition = Get-WindowsImage -ImagePath $wim | Where-Object {
            $_.ImageName -match '^Windows 11 (Pro|Enterprise)( Evaluation)?$'
        } | Select-Object -First 1
        if (-not $edition) { throw 'Select x64 Windows 11 Pro or Enterprise installation media.' }
        $details = Get-WindowsImage -ImagePath $wim -Index $edition.ImageIndex
        if ($details.Architecture -notin 9,'x64','amd64') { throw 'Windows media must be x64.' }

        New-VHD -Path $vhd -Dynamic -SizeBytes 96GB | Out-Null
        $attached = Mount-VHD -Path $vhd -NoDriveLetter -PassThru
        $mountedVhd = $true
        $disk = $attached | Get-Disk
        Assert-QualificationDisk $attached $disk $vhd
        $disk | Initialize-Disk -PartitionStyle GPT
        $efi = New-Partition -DiskNumber $disk.Number -Size 260MB -GptType '{c12a7328-f81f-11d2-ba4b-00a0c93ec93b}' -AssignDriveLetter
        $efi | Format-Volume -FileSystem FAT32 -Confirm:$false | Out-Null
        New-Partition -DiskNumber $disk.Number -Size 16MB -GptType '{e3c9e316-0b5c-4db8-817d-f92df00215ae}' | Out-Null
        $os = New-Partition -DiskNumber $disk.Number -UseMaximumSize -AssignDriveLetter
        $os | Format-Volume -FileSystem NTFS -Confirm:$false | Out-Null
        foreach ($part in $efi,$os) {
            if (-not $part.DriveLetter -or (Get-Partition -DriveLetter $part.DriveLetter).DiskNumber -ne $disk.Number) {
                throw 'Could not bind both target volumes to the new virtual disk.'
            }
        }
        $volume = "$($os.DriveLetter):\"
        Expand-WindowsImage -ImagePath $wim -Index $edition.ImageIndex -ApplyPath $volume -CheckIntegrity | Out-Null
        & bcdboot.exe (Join-Path $volume 'Windows') /s "$($efi.DriveLetter):" /f UEFI
        if ($LASTEXITCODE) { throw 'Failed to prepare guest UEFI boot files.' }
        Enable-WindowsOptionalFeature -Path $volume -FeatureName VirtualMachinePlatform,Microsoft-Windows-Subsystem-Linux -All -NoRestart | Out-Null

        $tools = New-Item -ItemType Directory -Path (Join-Path $volume 'ATL-Tools')
        $downloads = @(
            @('https://go.dev/dl/go1.24.13.windows-amd64.zip','go.zip','40b16bc8f00540a2cb02dff4de72b73e966fdd8d65f95e33d8e4080b48a2459a'),
            @('https://github.com/microsoft/WSL/releases/download/2.5.9/wsl.2.5.9.0.x64.msi','wsl.msi','ffc88065b767806451b2eadb92c3ad3d4031f2d34b5c93e84250b17cc00dbbf7')
        )
        foreach ($item in $downloads) {
            $file = Join-Path $tools.FullName $item[1]
            Invoke-WebRequest -UseBasicParsing -Uri $item[0] -OutFile $file
            if ((Get-FileHash -LiteralPath $file).Hash -ne $item[2]) { throw 'Guest tool checksum mismatch.' }
        }
        Expand-Archive (Join-Path $tools.FullName 'go.zip') -DestinationPath $tools.FullName
        Remove-Item -LiteralPath (Join-Path $tools.FullName 'go.zip')
        $password = [Security.SecurityElement]::Escape($Credential.GetNetworkCredential().Password)
        $answer = @"
<unattend xmlns="urn:schemas-microsoft-com:unattend" xmlns:wcm="http://schemas.microsoft.com/WMIConfig/2002/State">
 <settings pass="specialize">
  <component name="Microsoft-Windows-SecureStartup-FilterDriver" processorArchitecture="amd64" publicKeyToken="31bf3856ad364e35" language="neutral" versionScope="nonSxS"><PreventDeviceEncryption>true</PreventDeviceEncryption></component>
 </settings>
 <settings pass="oobeSystem">
  <component name="Microsoft-Windows-International-Core" processorArchitecture="amd64" publicKeyToken="31bf3856ad364e35" language="neutral" versionScope="nonSxS"><InputLocale>en-US</InputLocale><SystemLocale>en-US</SystemLocale><UILanguage>en-US</UILanguage><UserLocale>en-US</UserLocale></component>
  <component name="Microsoft-Windows-Shell-Setup" processorArchitecture="amd64" publicKeyToken="31bf3856ad364e35" language="neutral" versionScope="nonSxS">
   <OOBE><HideEULAPage>true</HideEULAPage><HideOnlineAccountScreens>true</HideOnlineAccountScreens><HideWirelessSetupInOOBE>true</HideWirelessSetupInOOBE><ProtectYourPC>3</ProtectYourPC></OOBE>
   <UserAccounts><LocalAccounts><LocalAccount wcm:action="add"><Name>ATLGuest</Name><Group>Administrators</Group><Password><Value>$password</Value><PlainText>true</PlainText></Password></LocalAccount></LocalAccounts></UserAccounts>
  </component>
 </settings>
</unattend>
"@
        $panther = New-Item -ItemType Directory -Force -Path (Join-Path $volume 'Windows\Panther')
        Set-Content -LiteralPath (Join-Path $panther.FullName 'Unattend.xml') -Value $answer -Encoding UTF8
    } finally {
        try { if ($mountedVhd) { Dismount-VHD -Path $vhd } }
        finally { if ($mountedISO) { Dismount-DiskImage -ImagePath $iso | Out-Null } }
    }
}
