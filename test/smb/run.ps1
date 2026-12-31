# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

#Requires -Version 7.4
<#
.SYNOPSIS
Runs the node plugin against real SMB shares and across a node reboot, using Docker. See README.md.
.PARAMETER OS
System of the node: linux or windows. Defaults to the system of this machine.
.PARAMETER DriverRepo
Checkout to build the node plugin from. Defaults to this repository.
.PARAMETER UpgradeFromRepo
Checkout to build the plugin used before the reboot from. Defaults to DriverRepo.
.PARAMETER WindowsApi
How the plugin manages SMB mappings on Windows: cim (the default of the plugin) or powershell.
.PARAMETER KnownIssues
Also run the scenarios that are known to fail today.
.PARAMETER Keep
Leave the containers running for debugging.
#>
param(
    [ValidateSet('linux', 'windows')][string]$OS = $IsWindows ? 'windows' : 'linux',
    [string]$DriverRepo = (Resolve-Path "$PSScriptRoot/../..").Path,
    [string]$UpgradeFromRepo = $DriverRepo,
    [ValidateSet('cim', 'powershell')][string]$WindowsApi = 'cim',
    [string]$WindowsImage = 'mcr.microsoft.com/windows/servercore:ltsc2022',
    [string]$WindowsContext = 'desktop-windows',
    [string]$LinuxContext = $IsWindows ? 'desktop-linux' : (docker context show),
    [switch]$KnownIssues,
    [switch]$Keep
)
$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $true

$nodeIsWindows = $OS -eq 'windows'
$testRepo = (Resolve-Path "$PSScriptRoot/../..").Path
$runName = "azsmb-$([guid]::NewGuid().ToString('N').Substring(0, 6))"
$nodeContainer = "$runName-node"
$servers = "$runName-a", "$runName-b"
$sambaContainers = $servers | ForEach-Object { "$_-samba" }
# The node container sees this directory as its harness directory: binaries go in, plugin logs come out.
$sharedDirectory = Join-Path ([IO.Path]::GetTempPath()) $runName
$smbUser = 'smbuser'
$smbPassword = [guid]::NewGuid().ToString('N')
# Replaces the password of the second SMB user during the outage.
$rotatedSmbPassword = [guid]::NewGuid().ToString('N')
$sambaCredentialArgs = '-e', "SMB_USER=$smbUser", '-e', "SMB_PASSWORD=$smbPassword"
$pluginBeforeReboot = 'plugin-before-reboot' + ($nodeIsWindows ? '.exe' : '')
$pluginAfterReboot = 'plugin-after-reboot' + ($nodeIsWindows ? '.exe' : '')
$testBinary = 'smb.test' + ($nodeIsWindows ? '.exe' : '')
New-Item -ItemType Directory $sharedDirectory | Out-Null

# Runs docker in the Linux engine, where the SMB servers are.
function Invoke-LinuxDocker { docker --context $LinuxContext @args }
# Runs docker in the Windows engine.
function Invoke-WindowsDocker { docker --context $WindowsContext @args }
# Runs docker in the engine of the node container.
function Invoke-NodeDocker { docker --context ($nodeIsWindows ? $WindowsContext : $LinuxContext) @args }

# Runs a go command of a checkout that writes a binary for the node to the shared directory.
function Build-NodeBinary([string]$Path, [string]$Output, [string[]]$GoArgs) {
    Push-Location $Path
    try {
        $env:CGO_ENABLED = '0'; $env:GOOS = $OS; $env:GOARCH = 'amd64'
        go $GoArgs[0] -mod=vendor -o (Join-Path $sharedDirectory $Output) $GoArgs[1..$GoArgs.Count]
    }
    finally {
        Pop-Location
        Remove-Item Env:CGO_ENABLED, Env:GOOS, Env:GOARCH
    }
}

# Starts the SMB servers and the node in one network.
function Start-LinuxNode {
    Invoke-LinuxDocker build -q -t azurefile-csi-test-node "$PSScriptRoot/node" | Out-Null
    Invoke-LinuxDocker network create $runName | Out-Null
    foreach ($server in $servers) {
        Invoke-LinuxDocker run -d --name "$server-samba" --network $runName --network-alias $server -e "SERVER_ID=$server" @sambaCredentialArgs azurefile-csi-test-samba | Out-Null
    }
    Invoke-LinuxDocker run -d --init --privileged --name $nodeContainer --network $runName -v "${sharedDirectory}:/harness" -v /lib/modules:/lib/modules:ro azurefile-csi-test-node | Out-Null
}

# Starts the SMB servers, their port forwarders and the node.
# The SMB server does not start in Windows containers, so Samba serves the
# shares and one Windows container per server forwards port 445 to it.
function Start-WindowsNode {
    $hostAddress = Invoke-WindowsDocker network inspect nat --format '{{(index .IPAM.Config 0).Gateway}}'
    foreach ($server in $servers) {
        Invoke-LinuxDocker run -d --name "$server-samba" -p "${hostAddress}::445" -e "SERVER_ID=$server" @sambaCredentialArgs azurefile-csi-test-samba | Out-Null
        $sambaPort = ((Invoke-LinuxDocker port "$server-samba" 445/tcp) -split ':')[-1]
        Invoke-WindowsDocker run -d --name $server --hostname $server --network nat --isolation hyperv --user ContainerAdministrator `
            $WindowsImage cmd /c "sc config iphlpsvc start= auto & net start iphlpsvc & netsh interface portproxy add v4tov4 listenport=445 listenaddress=0.0.0.0 connectport=$sambaPort connectaddress=$hostAddress & ping -t localhost >nul" | Out-Null
    }
    # Hyper-V isolation gives the node its own kernel, so a restart is a boot.
    Invoke-WindowsDocker run -d --name $nodeContainer --network nat --isolation hyperv -m 2g -v "${sharedDirectory}:C:\harness" $WindowsImage ping -t localhost | Out-Null
    foreach ($server in $servers) {
        Invoke-WindowsDocker exec $nodeContainer powershell -NoProfile -Command "for (`$i = 0; `$i -lt 30; `$i++) { try { [Net.Sockets.TcpClient]::new('$server', 445).Close(); exit 0 } catch { Start-Sleep 1 } }; exit 1"
    }
}

# Returns when the kernel of the node container booted.
function Get-WindowsBootTime {
    Invoke-WindowsDocker exec $nodeContainer powershell -NoProfile -Command '(Get-CimInstance Win32_OperatingSystem).LastBootUpTime.Ticks'
}

# Reboots the node. On Linux a restart drops every mount and keeps the directories, as a reboot does.
function Restart-Node {
    if ($nodeIsWindows) { $previousBootTime = Get-WindowsBootTime }
    Invoke-NodeDocker stop -t 5 $nodeContainer | Out-Null
    Invoke-NodeDocker start $nodeContainer | Out-Null
    if ($nodeIsWindows -and (Get-WindowsBootTime) -eq $previousBootTime) { throw 'Windows did not reboot, the results would be meaningless' }
}

# Runs the tests of a phase in the node. Returns $true if all of them passed.
function Invoke-Phase([string]$PhaseName, [string]$PluginBinary) {
    Write-Host "=== Phase: $PhaseName"
    $PSNativeCommandUseErrorActionPreference = $false
    $harnessPath = $nodeIsWindows ? 'C:\harness\' : '/harness/'
    $testVariables = @{
        PLUGIN_EXE = "$harnessPath$PluginBinary"; PLUGIN_LOG = "${harnessPath}plugin-$PhaseName.log"
        SMB_SERVER_A = $servers[0]; SMB_SERVER_B = $servers[1]
        SMB_USER = $smbUser; SMB_PASSWORD = $smbPassword; SMB_NEW_PASSWORD = $rotatedSmbPassword
        KNOWN_ISSUES = $KnownIssues; USE_CIM = $WindowsApi -eq 'cim'
    }
    $testVariableArgs = $testVariables.GetEnumerator() | ForEach-Object { '-e', "$($_.Key)=$($_.Value)" }
    Invoke-NodeDocker exec --user ($nodeIsWindows ? 'NT AUTHORITY\SYSTEM' : 'root') @testVariableArgs `
        $nodeContainer "$harnessPath$testBinary" '-test.v' "-test.run=^Test$PhaseName" '-test.timeout=5m' | Out-Host
    return $LASTEXITCODE -eq 0
}

try {
    Write-Host "Building into $sharedDirectory"
    Build-NodeBinary $DriverRepo $pluginAfterReboot 'build', './pkg/azurefileplugin'
    if ($UpgradeFromRepo -eq $DriverRepo) { Copy-Item "$sharedDirectory/$pluginAfterReboot" "$sharedDirectory/$pluginBeforeReboot" }
    else { Build-NodeBinary $UpgradeFromRepo $pluginBeforeReboot 'build', './pkg/azurefileplugin' }
    Build-NodeBinary $testRepo $testBinary 'test', '-c', '-tags=smbtest', './test/smb'
    Invoke-LinuxDocker build -q -t azurefile-csi-test-samba "$PSScriptRoot/samba" | Out-Null

    if ($nodeIsWindows) { Start-WindowsNode } else { Start-LinuxNode }
    foreach ($sambaContainer in $sambaContainers) { Invoke-LinuxDocker exec $sambaContainer timeout 30 sh -c 'until nc -z 127.0.0.1 445; do sleep 0.2; done' }

    $phaseResults = @(Invoke-Phase 'Before' $pluginBeforeReboot)

    # Outage: stop the SMB servers and change a password while they are down.
    foreach ($sambaContainer in $sambaContainers) {
        Invoke-LinuxDocker exec $sambaContainer sh -c "touch /tmp/down && pkill -9 smbd && printf '%s\n%s\n' $rotatedSmbPassword $rotatedSmbPassword | smbpasswd -s rotated"
    }
    $phaseResults += Invoke-Phase 'Outage' $pluginBeforeReboot

    foreach ($sambaContainer in $sambaContainers) { Invoke-LinuxDocker exec $sambaContainer rm /tmp/down }
    $phaseResults += Invoke-Phase 'Recovery' $pluginBeforeReboot

    Restart-Node
    $phaseResults += Invoke-Phase 'After' $pluginAfterReboot

    Write-Host "Plugin logs: $sharedDirectory"
    if ($phaseResults -contains $false) { Write-Host 'FAILED'; exit 1 }
    Write-Host 'PASSED'
}
finally {
    if (-not $Keep) {
        $PSNativeCommandUseErrorActionPreference = $false
        Invoke-NodeDocker rm -f $nodeContainer 2>&1 | Out-Null
        if ($nodeIsWindows) { Invoke-WindowsDocker rm -f @servers 2>&1 | Out-Null }
        Invoke-LinuxDocker rm -f @sambaContainers 2>&1 | Out-Null
        if (-not $nodeIsWindows) { Invoke-LinuxDocker network rm $runName 2>&1 | Out-Null }
    }
}
