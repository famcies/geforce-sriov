#!/bin/sh
# SPDX-License-Identifier: MIT
# The Windows guest tools: the RMSetVgpuGspPluginOffloadMode step. The script runs under PowerShell 7 on
# Linux (pwsh) against in-memory stand-ins for the registry, the PnP cmdlets and pnputil.
# Designed to detect "Code 43 after any device-instance change": the DWORD lives in the class key of one
# device instance, so a new instance needs it again. The class key must be resolved from the device at run
# time, every NVIDIA display class key Windows knows (also of devices not present) must get the value, only present
# devices are restarted, a second run must change nothing, and the removal clears every key it wrote. The scheduling
# values (HwSchMode, RmDisableVgpuHwsBypass) are chosen by the bound driver, saved once, read back and restored.
# GS_PWSH names another pwsh binary.
set -u
here=$(CDPATH="" cd -- "$(dirname -- "$0")" && pwd)
dir=$here/../../guest-tools/windows
pwsh=${GS_PWSH:-pwsh}
command -v "$pwsh" >/dev/null 2>&1 || { echo "windows tools: FAILED, needs pwsh (PowerShell 7) to run the Windows scripts; set GS_PWSH"; exit 1; }
t=$(mktemp -d) || exit 1
trap 'rm -rf "$t"' EXIT INT TERM
bad=0
export GS_DIR=$dir

# The guest setting.
cat >"$t/gsp.ps1" <<'EOF'
. (Join-Path $env:GS_DIR 'driver-setting.ps1')
$fail = 0
function Check($ok, $what) { if (-not $ok) { Write-Host "gsp: $what"; $script:fail = 1 } }
$CLS = 'HKLM:\SYSTEM\CurrentControlSet\Control\Class\{4d36e968-e325-11ce-bfc1-08002be10318}'
$global:reg = @{}; $global:writes = 0; $global:restarts = 0; $global:instance = '0007'; $global:status = 'Error'
function Get-RegVal($p, $n) { $global:reg["$p|$n"] }
function Set-RegVal($p, $n, $v, $type) { $global:reg["$p|$n"] = $v; $global:writes++ }
function Get-PnpDevice { [pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_26B1&SUBSYS_00000000&REV_A1\3&0'; FriendlyName = 'NVIDIA RTX6000-Ada-2Q'; Status = $global:status }
	[pscustomobject]@{ InstanceId = 'ROOT\BASICDISPLAY\0000'; FriendlyName = 'Microsoft Basic Display Adapter'; Status = 'OK' } }
function Get-PnpDeviceProperty { [pscustomobject]@{ Data = '{4d36e968-e325-11ce-bfc1-08002be10318}\' + $global:instance } }
function Restart-NvDevice($id) { $global:restarts++; $global:status = 'OK' }
function Quiet($sb) { & $sb 6>$null }
function Key($n) { "$CLS\$n" }

# Code 43 device: the class key comes from the device, both keys get 0, the device is restarted.
$rc = Quiet { Invoke-GspApply }
Check ($rc -eq 0) 'apply on a Code 43 device did not succeed'
Check ($global:reg["$(Key '0007')|$NAME"] -eq 0) 'the DWORD is not in the class key resolved from the device'
Check ($global:reg["$SVC|$NAME"] -eq 0) 'the DWORD is not in the nvlddmkm service key'
Check (-not ($global:reg.Keys | Where-Object { $_ -like '*BASICDISPLAY*' -or $_ -like '*\0000|*' })) 'a non-NVIDIA display device was changed'
Check ($global:restarts -eq 1) 'the device was not restarted once'
Check (-not $global:reg.ContainsKey("$SVC|Rm4598628") -and -not $global:reg.ContainsKey("$(Key '0007')|Rm4598628")) 'an Ada device got Rm4598628'

# Second run: idempotent. Nothing written, nothing restarted.
$global:writes = 0
$rc = Quiet { Invoke-GspApply }
Check ($rc -eq 0 -and $global:writes -eq 0 -and $global:restarts -eq 1) 'a second apply changed something'

# New device instance (Code 43 again): the new class key gets the DWORD, the service key is left alone.
$global:instance = '0008'; $global:status = 'Error'; $global:writes = 0
$rc = Quiet { Invoke-GspApply }
Check ($global:reg["$(Key '0008')|$NAME"] -eq 0) 'the class key of the new device instance did not get the DWORD'
Check ($global:restarts -eq 2) 'the new device instance was not restarted'
Check ($global:writes -eq 1) 'apply for a new instance wrote more than the new key'

# A class key that holds another value gets 0.
$global:reg = @{}; $global:instance = '0009'; $global:status = 'OK'
$global:reg["$(Key '0009')|$NAME"] = 1
$rc = Quiet { Invoke-GspApply }
Check ($global:reg["$(Key '0009')|$NAME"] -eq 0) 'a class key holding 1 was not set to 0'

# A Blackwell vGPU (DEV_2BB5 or any 2B00..2FFF Blackwell ID) gets only RMSetVgpuGspPluginOffloadMode=0, never Rm4598628 (Linux-only).
function Get-PnpDevice { [pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE&REV_A1\3&0'; FriendlyName = 'NVIDIA RTX PRO 6000 Blackwell'; Status = 'OK' } }
$global:reg = @{}; $global:instance = '0010'; $global:writes = 0
$rc = Quiet { Invoke-GspApply }
Check ($rc -eq 0 -and $global:writes -eq 2) 'a Blackwell device did not write only RMSetVgpuGspPluginOffloadMode=0 in both keys'
Check (-not $global:reg.ContainsKey("$SVC|Rm4598628") -and -not $global:reg.ContainsKey("$(Key '0010')|Rm4598628")) 'a Blackwell Windows device got Linux-only Rm4598628'
Check ($global:reg["$SVC|$NAME"] -eq 0 -and $global:reg["$(Key '0010')|$NAME"] -eq 0) 'the GSP DWORD was not set to 0 on a Blackwell device'
$global:writes = 0
$rc = Quiet { Invoke-GspApply }
Check ($rc -eq 0 -and $global:writes -eq 0) 'a second apply on a Blackwell device changed something'

# Test-BlackwellDevice still identifies Blackwell IDs in 2B00..2FFF (for HAGS gating) while Get-GuestDwords never emits Rm4598628.
foreach ($bwId in '2BB5', '2BB1', '2C34') {
	$d = [pscustomobject]@{ InstanceId = "PCI\VEN_10DE&DEV_$bwId&SUBSYS_123410DE\0" }
	Check (Test-BlackwellDevice $d) "Test-BlackwellDevice missed Blackwell DEV_$bwId"
	$dwords = @(Get-GuestDwords @($d))
	Check ($dwords.Count -eq 1 -and $dwords[0].Name -eq $NAME -and $dwords[0].Value -eq 0) "Get-GuestDwords did not return only $NAME=0 for DEV_$bwId"
}
foreach ($nonBwId in '26B1', '2204', '2AFF', '3000') {
	$d = [pscustomobject]@{ InstanceId = "PCI\VEN_10DE&DEV_$nonBwId&SUBSYS_123410DE\0" }
	Check (-not (Test-BlackwellDevice $d)) "Test-BlackwellDevice matched non-Blackwell DEV_$nonBwId"
}

# Every NVIDIA display class key gets the values, present or not (MatchingDeviceId pci\ven_10de*); another vendor's key and
# the Properties subkey are left alone; only the present device is restarted, and a second run writes nothing.
function Get-PnpDevice { [pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_26B1&SUBSYS_00000000&REV_A1\3&0'; FriendlyName = 'NVIDIA RTX6000-Ada-2Q'; Status = 'OK' } }
function Get-RegSubkeys($p) { if ($p -eq $CLS) { '0003'; '0004'; '0007'; 'Properties' } }
$global:reg = @{ "$(Key '0003')|MatchingDeviceId" = 'pci\ven_10de&dev_26b1&subsys_00000000'; "$(Key '0004')|MatchingDeviceId" = 'pci\ven_1234&dev_1111'
	"$(Key '0007')|MatchingDeviceId" = 'pci\ven_10de&dev_26b1&subsys_00000000' }
$global:instance = '0007'; $global:writes = 0; $global:restarts = 0
$rc = Quiet { Invoke-GspApply }
Check ($rc -eq 0 -and $global:reg["$(Key '0003')|$NAME"] -eq 0 -and $global:reg["$(Key '0007')|$NAME"] -eq 0) 'a class key of a device that is not present did not get the value'
Check ($null -eq $global:reg["$(Key '0004')|$NAME"] -and -not ($global:reg.Keys | Where-Object { $_ -like '*Properties*' })) 'another vendor key or Properties was changed'
Check ($global:writes -eq 3 -and $global:restarts -eq 1) "not one write per key (service, 0003, 0007) and one restart: writes=$($global:writes) restarts=$($global:restarts)"
$global:writes = 0
$rc = Quiet { Invoke-GspApply }
Check ($rc -eq 0 -and $global:writes -eq 0 -and $global:restarts -eq 1) 'a second apply over every key changed something'
# a value written only to a key of a device that is not present restarts no present device
$global:reg.Remove("$(Key '0003')|$NAME")
$rc = Quiet { Invoke-GspApply }
Check ($global:reg["$(Key '0003')|$NAME"] -eq 0 -and $global:restarts -eq 1) 'a write to a non-present key restarted the present device'

# Removal (uninstall.cmd offers it): every key apply writes loses $NAME (and any legacy Rm4598628); nothing else changes.
function Remove-RegVal($p, $n) { $global:reg.Remove("$p|$n") }
$global:reg["$SVC|Rm4598628"] = -1084560954
Check (Test-GspPresent) 'the value was not seen before the removal'
$null = Quiet { Invoke-GspRemove }
Check (-not (Test-GspPresent) -and -not ($global:reg.Keys | Where-Object { $_ -like "*|$NAME" -or $_ -like '*|Rm4598628' }) -and $global:reg["$(Key '0004')|MatchingDeviceId"]) 'the removal left a value or changed another one'

# No NVIDIA adapter: a plain failure, nothing written.
function Get-PnpDevice { [pscustomobject]@{ InstanceId = 'ROOT\BASICDISPLAY\0000'; FriendlyName = 'Microsoft Basic Display Adapter'; Status = 'OK' } }
$global:reg = @{}; $global:writes = 0
$rc = Quiet { Invoke-GspApply }
Check ($rc -eq 1 -and $global:writes -eq 0) 'no NVIDIA adapter was not a plain failure'

# Scheduling eligibility follows the driver bound to each present Blackwell adapter (also with Code 43): its 21.x version and
# NVIDIA's vGPU INF (nvgridsw.inf), not the device ID.
function Get-WindowsDriver {
	param([switch]$Online)
	[pscustomobject]@{ Driver = 'oem18.inf'; OriginalFileName = 'C:\Windows\System32\DriverStore\FileRepository\nvgridsw.inf_amd64_x\nvgridsw.inf' }
	[pscustomobject]@{ Driver = 'oem19.inf'; OriginalFileName = 'C:\Windows\System32\DriverStore\FileRepository\nv_dispi.inf_amd64_x\nv_dispi.inf' }
}
function Needed($devs) { Test-HagsNeeded $devs 3>$null }
$bw = [pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE\0'; ClassKey = (Key '0010'); Status = 'Error' }
$ada = [pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_26B1\0'; ClassKey = (Key '0011') }
$amp = [pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2204\0'; ClassKey = (Key '0012') }
$bwVer = "$($bw.ClassKey)|DriverVersion"
$bwInf = "$($bw.ClassKey)|InfPath"
foreach ($d in $ada, $amp) { $global:reg["$($d.ClassKey)|DriverVersion"] = '32.0.16.2140'; $global:reg["$($d.ClassKey)|InfPath"] = 'oem18.inf' }
$global:reg[$bwInf] = 'oem18.inf'
Check (-not (Needed @($bw, $ada, $amp))) 'an unknown Blackwell driver inherited another adapter''s 21.x version'
$global:reg[$bwVer] = '32.0.15.8253'
Check (-not (Needed @($bw, $ada, $amp))) '19.x Blackwell, 21.x Ada or 21.x Ampere was selected'
foreach ($version in '32.0.16.2114', '32.0.16.2140') {
	$global:reg[$bwVer] = $version
	Check (Needed @($ada, $bw)) "Blackwell $version was not selected"
}
$global:reg[$bwInf] = 'oem19.inf'
Check (-not (Needed @($bw))) 'the vGPU ID with a driver that is not the vGPU package was selected'
$global:reg.Remove($bwInf)
Check (-not (Needed @($bw))) 'an adapter without a known driver package was selected'
$global:reg[$bwInf] = 'oem18.inf'

# The same vGPU can keep its real GeForce ID. A consumer driver with the same version is not a vGPU driver.
$native = [pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2D04&SUBSYS_218B10DE\0'; ClassKey = (Key '0013'); Status = 'Error' }
$nativeVer = "$($native.ClassKey)|DriverVersion"
$nativeInf = "$($native.ClassKey)|InfPath"
$global:reg[$nativeVer] = '32.0.16.2140'
$global:reg[$nativeInf] = 'oem19.inf'
Check (-not (Needed @($native))) 'raw 2D04 with a consumer driver was selected'
$global:reg[$nativeInf] = 'oem18.inf'
$global:reg[$bwVer] = '32.0.15.8253'
Check (Needed @($ada, $bw, $native)) 'raw 2D04 with a 21.x vGPU driver was missed after other adapters'
$global:reg[$nativeVer] = '32.0.15.8253'
Check (-not (Needed @($ada, $bw, $native))) 'raw 2D04 with a 19.x vGPU driver was selected'
# A DISM failure in Get-WindowsDriver warns and returns $false rather than aborting Invoke-GspApply (B7b).
$global:reg[$bwVer] = '32.0.16.2140'
$savedGwd = (Get-Item Function:Get-WindowsDriver).ScriptBlock
function Get-WindowsDriver { param([switch]$Online) throw 'DISM unavailable' }
$out = @(Test-HagsNeeded @($bw) 3>&1)
$res = @($out | Where-Object { $_ -is [bool] })
$warns = @($out | Where-Object { $_ -is [System.Management.Automation.WarningRecord] })
Check ($res.Count -eq 1 -and -not $res[0] -and $warns.Count -ge 1) "Get-WindowsDriver failure was not caught with a warning: $out"
Set-Item Function:Get-WindowsDriver -Value $savedGwd
$global:reg[$bwVer] = '32.0.15.8253'

# Apply and undo: the two values in a typed stand-in registry, the record as a real file. $global:stuck names a value whose
# writes do not land, so it does not read back.
$record = Join-Path $PSScriptRoot 'data/hags.xml'
function Get-HagsRecord { $record }
$MODE = $HAGS_VALUES | Where-Object Name -eq 'HwSchMode'
$BYPASS = $HAGS_VALUES | Where-Object Name -eq 'RmDisableVgpuHwsBypass'
Check ($MODE.Key -eq 'HKLM:\SYSTEM\CurrentControlSet\Control\GraphicsDrivers' -and $MODE.Value -eq 2) 'HwSchMode is not DWORD 2 in GraphicsDrivers'
Check ($BYPASS.Key -eq 'HKLM:\SYSTEM\CurrentControlSet\Services\nvlddmkm\Parameters' -and $BYPASS.Value -eq 1) 'RmDisableVgpuHwsBypass is not DWORD 1 in nvlddmkm\Parameters'
$global:typed = @{}; $global:writes = 0; $global:stuck = $null
function Get-RegTyped($p, $n) { $global:typed["$p|$n"] }
function Set-RegVal($p, $n, $v, $type) { $global:writes++; if ($n -ne $global:stuck) { $global:typed["$p|$n"] = [pscustomobject]@{ Kind = "$type"; Value = $v } } }
function Remove-RegVal($p, $n) { $global:writes++; if ($n -ne $global:stuck) { $global:typed.Remove("$p|$n") } }
function Val($v) { $global:typed["$($v.Key)|$($v.Name)"] }
function Put($v, $kind, $value) { if ($kind) { $global:typed["$($v.Key)|$($v.Name)"] = [pscustomobject]@{ Kind = $kind; Value = $value } } else { $global:typed.Remove("$($v.Key)|$($v.Name)") } }
function Both { (Test-HagsValue $MODE (Val $MODE)) -and (Test-HagsValue $BYPASS (Val $BYPASS)) }
function Apply($needed) {   # as install.ps1: the action taken; $global:failed names the values that did not read back
	$global:failed = @()
	$recorded = Test-Path -LiteralPath $record
	$a = Get-HagsAction $needed $false $recorded (Get-HagsCurrent)
	if ($a -eq 'apply') { $global:failed = @(Invoke-HagsApply $record $recorded (Get-HagsCurrent)) }
	$a
}
function Undo { if (Get-HagsAction $false $true (Test-Path -LiteralPath $record) $null) { Invoke-HagsRestore $record } }
function Saved { Get-Content -LiteralPath $record -Raw }

# Both absent: both written once and read back, the record saved; a second run writes nothing and keeps the record.
Check ((Apply $true) -eq 'apply' -and (Both) -and $global:writes -eq 2 -and -not $global:failed.Count -and (Test-Path -LiteralPath $record)) 'applying over absent values did not set both'
$first = Saved
Check (-not (Apply $true) -and $global:writes -eq 2 -and (Saved) -eq $first) 'a second install touched the values or the record'
$s = @(Get-HagsStatus)
Check ($s.Count -eq 3 -and $s[0] -like 'HwSchMode: DWORD 2; set by the tools*' -and $s[1] -like 'RmDisableVgpuHwsBypass: DWORD 1; set by the tools*' -and $s[2] -eq $HAGS_SENTENCE) "status does not show both values and the sentence: $s"
$r = Undo
Check ("$($r.Restored)" -eq 'HwSchMode RmDisableVgpuHwsBypass' -and -not $global:typed.Count -and -not (Test-Path -LiteralPath $record)) 'undo did not remove both absent values and the record'
$global:writes = 0
Check (-not (Undo) -and $global:writes -eq 0) 'a second undo touched the values'
$s = @(Get-HagsStatus)
Check ($s.Count -eq 2 -and $s[0] -like '*absent*not managed by the tools' -and $s -notcontains $HAGS_SENTENCE) "status of an unmanaged guest: $s"

# Values of the user's own, of another type: replaced, then put back with their types.
Put $MODE 'DWord' 1; Put $BYPASS 'String' '0'
Check ((Apply $true) -eq 'apply' -and (Both)) 'existing values other than the targets were not replaced'
$r = Undo
Check ((Val $MODE).Kind -eq 'DWord' -and (Val $MODE).Value -eq 1 -and (Val $BYPASS).Kind -eq 'String' -and (Val $BYPASS).Value -ceq '0' -and -not $r.Failed.Count) 'undo did not restore the previous values and types'

# Test-HagsValue handles $null safely even under strict mode (B7c).
Check (-not (Test-HagsValue $MODE $null)) 'Test-HagsValue did not return false for null'

# One value already as needed: only the other is written, and undo skips rewriting the already-equal value (B7a).
$global:typed = @{}; Put $MODE 'DWord' 2; $global:writes = 0
Check ((Apply $true) -eq 'apply' -and (Both) -and $global:writes -eq 1) 'a value that already held its target was written'
$global:writes = 0
$r = Undo
Check ((Val $MODE).Value -eq 2 -and $null -eq (Val $BYPASS) -and $global:writes -eq 1 -and "$($r.Restored)" -eq 'RmDisableVgpuHwsBypass' -and -not $r.Kept.Count) 'undo rewrote or misreported a value that was already equal to saved original'

# An ineligible guest keeps its own values, and both values set by the user before install are not taken over.
$global:typed = @{}; Put $MODE 'DWord' 1; $global:writes = 0
Check (-not (Apply $false) -and (Val $MODE).Value -eq 1 -and $global:writes -eq 0 -and -not (Test-Path -LiteralPath $record)) 'an ineligible guest had its own setting changed'
Put $MODE 'DWord' 2; Put $BYPASS 'DWord' 1
Check (-not (Apply $true) -and -not (Test-Path -LiteralPath $record)) 'values the user had set were taken over'
Check (-not (Undo) -and (Both)) 'unmanaged values were removed'

# A value the user changes after install is the user's: status reflects it (B7d) and undo leaves it while restoring the other.
$global:typed = @{}
$null = Apply $true
Put $MODE 'DWord' 1
$s = @(Get-HagsStatus)
Check ($s.Count -eq 2 -and $s[0] -eq 'HwSchMode: DWORD 1; changed since install, previous value saved' -and $s[1] -eq 'RmDisableVgpuHwsBypass: DWORD 1; set by the tools, previous value saved') "status did not distinguish a user-changed value: $s"
$r = Undo
Check ("$($r.Kept)" -eq 'HwSchMode' -and "$($r.Restored)" -eq 'RmDisableVgpuHwsBypass' -and (Val $MODE).Value -eq 1 -and $null -eq (Val $BYPASS) -and -not (Test-Path -LiteralPath $record)) 'undo overwrote a later user change'

# A rerun after such a change sets the value again but keeps the originals saved by the first run.
$global:typed = @{}
$null = Apply $true
$first = Saved
Put $MODE 'DWord' 1
Check ((Apply $true) -eq 'apply' -and (Both) -and (Saved) -eq $first) 'a rerun did not set the value again or overwrote the saved originals'
$null = Undo
Check (-not $global:typed.Count) 'undo after a rerun did not restore the first originals'

# A downgrade to 19.x leaves the values and the record alone; undo still restores.
$null = Apply $true
Check (-not (Apply (Needed @($bw, $ada, $amp))) -and (Both) -and (Test-Path -LiteralPath $record)) 'an install on 19.x touched the managed values'
$null = Undo
Check (-not $global:typed.Count -and -not (Test-Path -LiteralPath $record)) 'undo after a downgrade did not restore absence'

# A value that does not read back is reported; the next run completes it with the originals of the first.
$global:stuck = 'RmDisableVgpuHwsBypass'
Check ((Apply $true) -eq 'apply' -and "$global:failed" -eq 'RmDisableVgpuHwsBypass' -and (Test-HagsValue $MODE (Val $MODE))) 'a value that did not read back was not reported'
$global:stuck = $null
Check ((Apply $true) -eq 'apply' -and -not $global:failed.Count -and (Both)) 'a rerun did not complete the values'
# An undo that does not read back keeps the record, so another undo can finish.
$global:stuck = 'HwSchMode'
$r = Undo
Check ("$($r.Failed)" -eq 'HwSchMode' -and (Test-Path -LiteralPath $record)) 'a restore that did not read back was not reported or lost the record'
$global:stuck = $null
$null = Undo
Check (-not $global:typed.Count -and -not (Test-Path -LiteralPath $record)) 'a second undo did not finish the restore'

# End-to-end Blackwell 58x vs 62x matrix:
# - 58x Blackwell: RMSetVgpuGspPluginOffloadMode=0 only (no HAGS, no Rm4598628)
# - 62x Blackwell (standard and MIG): RMSetVgpuGspPluginOffloadMode=0 + HwSchMode=2 + RmDisableVgpuHwsBypass=1 (no Rm4598628)
function Get-PnpDevice { [pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE&REV_A1\3&0'; FriendlyName = 'NVIDIA RTX PRO 6000 Blackwell'; Status = 'OK' } }
function Get-RegSubkeys($p) { @() }
function Get-RegVal($p, $n) { $v = $global:typed["$p|$n"]; if ($v) { $v.Value } }
$global:instance = '0010'

# 58x Blackwell
$global:typed = @{}; $global:writes = 0
Put ([pscustomobject]@{ Key = (Key '0010'); Name = 'DriverVersion' }) 'String' '32.0.15.8253'
Put ([pscustomobject]@{ Key = (Key '0010'); Name = 'InfPath' }) 'String' 'oem18.inf'
$rc = Quiet { Invoke-GspApply }
$hags58x = Apply (Needed @(Get-NvDisplayDevices))
Check ($rc -eq 0 -and -not $hags58x -and (Get-RegVal $SVC $NAME) -eq 0 -and (Get-RegVal (Key '0010') $NAME) -eq 0) 'Blackwell 58x did not write RMSetVgpuGspPluginOffloadMode=0 without HAGS'
Check (-not $global:typed.ContainsKey("$SVC|Rm4598628") -and -not $global:typed.ContainsKey("$(Key '0010')|Rm4598628") -and $null -eq (Val $MODE) -and $null -eq (Val $BYPASS)) 'Blackwell 58x wrote Rm4598628 or HAGS values'

# 62x Blackwell (standard): Invoke-GspApply automatically applies HwSchMode=2 + RmDisableVgpuHwsBypass=1 and prints reboot reminder (idempotent; -SkipHags opts out)
$global:typed = @{}; $global:writes = 0
Put ([pscustomobject]@{ Key = (Key '0010'); Name = 'DriverVersion' }) 'String' '32.0.16.2140'
Put ([pscustomobject]@{ Key = (Key '0010'); Name = 'InfPath' }) 'String' 'oem18.inf'
$out62 = @(Invoke-GspApply 6>&1)
$rc = $out62[-1]
$txt62 = ($out62 | Out-String)
Check ($rc -eq 0 -and (Get-RegVal $SVC $NAME) -eq 0 -and (Get-RegVal (Key '0010') $NAME) -eq 0 -and (Both) -and (Test-Path -LiteralPath $record) -and $txt62 -like '*Restart Windows to apply HwSchMode=2 and RmDisableVgpuHwsBypass=1*') 'Blackwell 62x Invoke-GspApply did not write RMSetVgpuGspPluginOffloadMode=0 + HwSchMode=2 + RmDisableVgpuHwsBypass=1 with reboot reminder'
Check (-not $global:typed.ContainsKey("$SVC|Rm4598628") -and -not $global:typed.ContainsKey("$(Key '0010')|Rm4598628")) 'Blackwell 62x wrote Linux-only Rm4598628'
$firstRec = Saved; $global:writes = 0
$rc2 = Quiet { Invoke-GspApply }
Check ($rc2 -eq 0 -and $global:writes -eq 0 -and (Saved) -eq $firstRec) 'second Invoke-GspApply on Blackwell 62x was not idempotent'
$null = Undo
Check ($null -eq (Val $MODE) -and $null -eq (Val $BYPASS) -and -not (Test-Path -LiteralPath $record)) 'undo after Invoke-GspApply on Blackwell 62x did not restore original HAGS state'

# -SkipHags opts out of HAGS in Invoke-GspApply
$global:typed = @{}; $global:writes = 0
Put ([pscustomobject]@{ Key = (Key '0010'); Name = 'DriverVersion' }) 'String' '32.0.16.2140'
Put ([pscustomobject]@{ Key = (Key '0010'); Name = 'InfPath' }) 'String' 'oem18.inf'
$rc = Quiet { Invoke-GspApply -SkipHags }
Check ($rc -eq 0 -and (Get-RegVal $SVC $NAME) -eq 0 -and (Get-RegVal (Key '0010') $NAME) -eq 0 -and $null -eq (Val $MODE) -and $null -eq (Val $BYPASS) -and -not (Test-Path -LiteralPath $record)) 'Invoke-GspApply -SkipHags still wrote HAGS values'

# 62x Blackwell (MIG): Invoke-GspApply applies RMSetVgpuGspPluginOffloadMode=0 + HwSchMode=2 + RmDisableVgpuHwsBypass=1
function Get-PnpDevice { [pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE&REV_A1\3&0'; FriendlyName = 'NVIDIA RTX Pro 6000 Blackwell DC-4-4Q'; Status = 'OK' } }
$global:typed = @{}; $global:writes = 0
Put ([pscustomobject]@{ Key = (Key '0010'); Name = 'DriverVersion' }) 'String' '32.0.16.2140'
Put ([pscustomobject]@{ Key = (Key '0010'); Name = 'InfPath' }) 'String' 'oem18.inf'
$rc = Quiet { Invoke-GspApply }
Check ($rc -eq 0 -and (Get-RegVal $SVC $NAME) -eq 0 -and (Get-RegVal (Key '0010') $NAME) -eq 0 -and (Both) -and (Test-Path -LiteralPath $record)) 'Blackwell 62x MIG Invoke-GspApply did not write RMSetVgpuGspPluginOffloadMode=0 + HwSchMode=2 + RmDisableVgpuHwsBypass=1'
Check (-not $global:typed.ContainsKey("$SVC|Rm4598628") -and -not $global:typed.ContainsKey("$(Key '0010')|Rm4598628")) 'Blackwell 62x MIG wrote Linux-only Rm4598628'
$null = Undo

# ---- Zero-DISM Test-GridInfPackage (Primary: direct INF & DriverStore; Secondary: locale-independent pnputil; Fallback: DISM) & -ExpectedVersion ----
$savedSysRoot = $env:SystemRoot
$savedGwd2 = (Get-Item Function:Get-WindowsDriver).ScriptBlock
function Get-WindowsDriver { param([switch]$Online) throw 'DISM must not be called when primary/secondary succeeds' }

# Primary 1a: direct %SystemRoot%\INF\$infName scan (nvgridsw.cat / nvgridsw.inf case-insensitive; rejects nv_dispi.cat)
$infRoot = Join-Path $PSScriptRoot 'sysroot'
$infDir = Join-Path $infRoot 'INF'
New-Item -ItemType Directory -Path $infDir -Force | Out-Null
$env:SystemRoot = $infRoot
[IO.File]::WriteAllText((Join-Path $infDir 'oem42.inf'), "[Version]`r`nSignature='$WINDOWS NT$'`r`nCatalogFile=NvGridSw.CAT`r`n")
[IO.File]::WriteAllText((Join-Path $infDir 'oem43.inf'), "[Version]`r`nSignature='$WINDOWS NT$'`r`nCatalogFile=nv_dispi.cat`r`n")
[IO.File]::WriteAllText((Join-Path $infDir 'oem44.inf'), "; original nvgridsw.inf package`r`n[Version]`r`n")
Check (Test-GridInfPackage 'oem42.inf' (Key '0010')) 'Test-GridInfPackage missed direct INF with NvGridSw.CAT (without DISM)'
Check (-not (Test-GridInfPackage 'oem43.inf' (Key '0010'))) 'Test-GridInfPackage matched direct consumer INF nv_dispi.cat'
Check (Test-GridInfPackage 'oem44.inf' (Key '0010')) 'Test-GridInfPackage missed direct INF mentioning nvgridsw.inf'

# Primary 1b: registry DriverStore path (FileRepository\nvgridsw.inf_ vs FileRepository\nv_dispi.inf_) when INF file is absent
$global:typed = @{}
Put ([pscustomobject]@{ Key = (Key '0020'); Name = 'InstalledDisplayDrivers' }) 'MultiString' @('C:\Windows\System32\DriverStore\FileRepository\nvgridsw.inf_amd64_deadbeef\nvldumdx.dll')
Put ([pscustomobject]@{ Key = (Key '0021'); Name = 'InstalledDisplayDrivers' }) 'MultiString' @('C:\Windows\System32\DriverStore\FileRepository\nv_dispi.inf_amd64_deadbeef\nvldumdx.dll')
Check (Test-GridInfPackage 'oem99.inf' (Key '0020')) 'Test-GridInfPackage missed registry FileRepository\nvgridsw.inf_ (without DISM)'
Check (-not (Test-GridInfPackage 'oem99.inf' (Key '0021'))) 'Test-GridInfPackage matched registry FileRepository\nv_dispi.inf_'

# Secondary 2: locale-independent pnputil /enum-drivers blank-line stanza matching (German labels, no English header words!)
$savedPnp = (Get-Item Function:Invoke-PnpUtilEnumDrivers).ScriptBlock
function Invoke-PnpUtilEnumDrivers {
	@(
		'Veröffentlichter Name:     oem51.inf'
		'Originalname:              nv_dispi.inf'
		'Anbietername:              NVIDIA'
		''
		'Veröffentlichter Name:     oem52.inf'
		'Originalname:              nvgridsw.inf'
		'Anbietername:              NVIDIA'
	)
}
Check (Test-GridInfPackage 'oem52.inf' (Key '0099')) 'Test-GridInfPackage missed locale-independent pnputil stanza for nvgridsw.inf (without DISM)'
Check (-not (Test-GridInfPackage 'oem51.inf' (Key '0099'))) 'Test-GridInfPackage matched consumer INF via pnputil stanza'
Check (-not (Test-GridInfPackage 'oem53.inf' (Key '0099'))) 'Test-GridInfPackage matched absent INF via pnputil'

# Restore pnputil / DISM / SystemRoot
Set-Item Function:Invoke-PnpUtilEnumDrivers -Value $savedPnp
Set-Item Function:Get-WindowsDriver -Value $savedGwd2
$env:SystemRoot = $savedSysRoot

# -ExpectedVersion: Blackwell adapter with old 582.53 or empty DriverVersion/InfPath still qualifies when ExpectedVersion is 62x
$global:typed = @{}
Put ([pscustomobject]@{ Key = $bw.ClassKey; Name = 'DriverVersion' }) 'String' '32.0.15.8253'
Check (-not (Test-HagsNeeded @($bw))) 'Blackwell 582.53 without ExpectedVersion should not qualify'
Check (Test-HagsNeeded @($bw) -ExpectedVersion '621.40') 'Blackwell with stale 582.53 DriverVersion did not qualify with -ExpectedVersion 621.40'
$global:typed = @{}
Check (Test-HagsNeeded @($bw) -ExpectedVersion '621.40') 'Blackwell with empty DriverVersion/InfPath did not qualify with -ExpectedVersion 621.40'
Check (-not (Test-HagsNeeded @($ada, $amp) -ExpectedVersion '621.40')) 'Ada/Ampere should not qualify even with -ExpectedVersion 621.40'
Check (-not (Test-HagsNeeded @($bw) -ExpectedVersion '582.53')) 'Blackwell with empty DriverVersion should not qualify with -ExpectedVersion 582.53'
# Test-AmpereOnlyDevices and Invoke-GspApply Ampere-only skip + -ForcePatch override:
$amp1 = [pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2204&SUBSYS_000010DE\0'; FriendlyName = 'NVIDIA RTX A6000'; Status = 'OK' }
$amp2 = [pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_25B6&SUBSYS_000010DE\1'; FriendlyName = 'NVIDIA A16'; Status = 'OK' }
$ampA100 = [pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_20B2&SUBSYS_000010DE\0'; FriendlyName = 'NVIDIA A100'; Status = 'OK' }
$ada1 = [pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_26B1&SUBSYS_000010DE\0'; FriendlyName = 'NVIDIA RTX6000-Ada-2Q'; Status = 'OK' }
$bw1 = [pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE\0'; FriendlyName = 'NVIDIA RTX PRO 6000 Blackwell'; Status = 'OK' }
Check (Test-AmpereOnlyDevices @($amp1)) 'Test-AmpereOnlyDevices missed single GA10x Ampere device'
Check (Test-AmpereOnlyDevices @($amp1, $amp2, $ampA100)) 'Test-AmpereOnlyDevices missed multi-Ampere (GA10x + GA100)'
Check (-not (Test-AmpereOnlyDevices @())) 'Test-AmpereOnlyDevices matched empty device list'
Check (-not (Test-AmpereOnlyDevices @($ada1))) 'Test-AmpereOnlyDevices matched Ada device'
Check (-not (Test-AmpereOnlyDevices @($bw1))) 'Test-AmpereOnlyDevices matched Blackwell device'
Check (-not (Test-AmpereOnlyDevices @($amp1, $bw1))) 'Test-AmpereOnlyDevices matched mixed Ampere + Blackwell'
Check (-not (Test-AmpereOnlyDevices @($amp1, $ada1))) 'Test-AmpereOnlyDevices matched mixed Ampere + Ada'

# Invoke-GspApply on Ampere-only: skips writing RMSetVgpuGspPluginOffloadMode=0 and returns 0; -ForcePatch overrides
function Get-PnpDevice { [pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2204&SUBSYS_000010DE&REV_A1\3&0'; FriendlyName = 'NVIDIA RTX A6000'; Status = 'OK' } }
$global:typed = @{}; $global:writes = 0; $global:restarts = 0; $global:instance = '0011'
$out = @(Invoke-GspApply 6>&1)
$rc = $out[-1]
$txt = ($out | Out-String)
Check ($rc -eq 0 -and $global:writes -eq 0 -and $global:restarts -eq 0 -and $txt -like '*Ampere-only NVIDIA GPU detected*') "Invoke-GspApply did not skip Ampere-only cleanly: rc=$rc writes=$($global:writes)"
$rc = Quiet { Invoke-GspApply -ForcePatch }
Check ($rc -eq 0 -and $global:writes -eq 2 -and (Get-RegVal $SVC $NAME) -eq 0 -and (Get-RegVal (Key '0011') $NAME) -eq 0) 'Invoke-GspApply -ForcePatch did not write RMSetVgpuGspPluginOffloadMode=0 on Ampere-only'

# ---- Upgrade compatibility: existing hags.xml saved with Target=1 (0.6.0) updates cleanly to HwSchMode=2 (0.6.1 standard and MIG) and still restores original Absent ----
$global:typed = @{}
$oldValues = @(
	[pscustomobject]@{ Key = 'HKLM:\SYSTEM\CurrentControlSet\Control\GraphicsDrivers'; Name = 'HwSchMode'; Value = 1 }
	[pscustomobject]@{ Key = "$SVC\Parameters"; Name = 'RmDisableVgpuHwsBypass'; Value = 1 }
)
$null = Invoke-HagsApply $record $false (Get-HagsCurrent) $oldValues
Check ((Val $MODE).Value -eq 1 -and (Val $BYPASS).Value -eq 1) 'legacy Target=1 setup failed before upgrade check'
$sLegacy = @(Get-HagsStatus)
Check ($sLegacy.Count -eq 3 -and $sLegacy[0] -like 'HwSchMode: DWORD 1; set by the tools*' -and $sLegacy[2] -eq $HAGS_OFF_SENTENCE) "status of legacy Target=1 record failed: $sLegacy"
$a = Get-HagsAction $true $false (Test-Path -LiteralPath $record) (Get-HagsCurrent) $HAGS_VALUES
Check ($a -eq 'apply') 'upgrade from legacy HwSchMode=1 did not request apply'
$failed = @(Invoke-HagsApply $record $true (Get-HagsCurrent) $HAGS_VALUES)
Check (-not $failed.Count -and (Val $MODE).Value -eq 2 -and (Val $BYPASS).Value -eq 1) 'upgrade from legacy HwSchMode=1 did not write HwSchMode=2 + RmDisableVgpuHwsBypass=1'
$r = Undo
Check ("$($r.Restored)" -eq 'HwSchMode RmDisableVgpuHwsBypass' -and -not $global:typed.Count -and -not (Test-Path -LiteralPath $record)) 'undo after legacy Target=1 -> 2 upgrade did not restore original Absent'
# Direct undo of an older hags.xml with Target=1 (without re-running install first) still restores original Absent
$global:typed = @{}
$null = Invoke-HagsApply $record $false (Get-HagsCurrent) $oldValues
$r = Undo
Check ("$($r.Restored)" -eq 'HwSchMode RmDisableVgpuHwsBypass' -and -not $global:typed.Count -and -not (Test-Path -LiteralPath $record)) 'direct undo of legacy Target=1 record did not restore original Absent'

exit $fail
EOF
"$pwsh" -NoProfile -File "$t/gsp.ps1" || { echo "guest setting step failed"; bad=1; }

# Nothing of ours keeps running in the guest: the scripts create no scheduled task, service or startup entry.
if grep -Eqi 'Register-ScheduledTask|schtasks|New-Service|sc\.exe +create|CurrentVersion\\Run' "$dir"/*.ps1 "$here/../../guest-tools/install.cmd"; then echo "the Windows tools create something that runs later"; bad=1; fi

# The driver file servicing step: the package folder comes from the device, the original is saved once, the
# hash of the file on disk decides, and a failed replace puts the original back.
cat >"$t/drv.ps1" <<'EOF2'
$root = $env:GS_TMP
$sep = [IO.Path]::DirectorySeparatorChar
$env:ProgramData = Join-Path $root 'pd'
$env:SystemRoot = Join-Path $root 'win'
. (Join-Path $env:GS_DIR 'driver-file.ps1')
$fail = 0
function Check($ok, $what) { if (-not $ok) { Write-Host "driver-file: $what"; $script:fail = 1 } }
function Quiet($sb) { & $sb 6>$null }
$global:log = @(); $global:corrupt = $false
function Stop-NvService { $global:log += 'stop' }
function Start-NvService { $global:log += 'start' }
function Grant-FileAccess($p) { $global:log += 'grant' }
# a copy that writes the wrong bytes: the on-disk hash then differs from the source
function Copy-Item { param($LiteralPath, $Destination, [switch]$Force)
	if ($global:corrupt -and $LiteralPath -like '*src*') { [IO.File]::WriteAllText($Destination, 'garbage') } else { [IO.File]::Copy($LiteralPath, $Destination, $true) } }

# Device lookup: the DriverStore folder the NVIDIA adapter's drivers load from; a non-NVIDIA display adapter is ignored.
$pkgDir = Join-Path $STORE 'nv_dispi.inf_amd64_abc'
New-Item -ItemType Directory -Path $pkgDir -Force | Out-Null
function Get-CimInstance { [pscustomobject]@{ Name = 'Basic'; PNPDeviceID = 'ROOT\BASICDISPLAY\0000'; DriverVersion = '10.0.26100.1'; InstalledDisplayDrivers = $null }
	[pscustomobject]@{ Name = 'NVIDIA RTX6000-Ada-2Q'; PNPDeviceID = 'PCI\VEN_10DE&DEV_26B1\3&0'; DriverVersion = '32.0.15.6094'
		InstalledDisplayDrivers = 'C:\WINDOWS\System32\DriverStore\FileRepository\nv_dispi.inf_amd64_abc\nvldumdx.dll' } }
$pkg = Get-ActivePackage

# Replace / revert against real files.
$dll = Join-Path $pkgDir 'nvwgf2umx.dll'; $src1 = Join-Path $root 'src1'; $src2 = Join-Path $root 'src2'; $absent = Join-Path $root 'absent'
[IO.File]::WriteAllText($dll, 'original')
[IO.File]::WriteAllText($src1, 'replacement one')
[IO.File]::WriteAllText($src2, 'replacement two')
$h1 = Get-Sha256 $src1; $h0 = Get-Sha256 $dll
$saved = Join-Path (Join-Path $DATA '32.0.15.6094') 'nvwgf2umx.dll'

$rc = Quiet { Invoke-Replace 'nvwgf2umx.dll' $src1 }
Check ($rc -eq 0) 'replace did not succeed'
Check ((Get-Sha256 $dll) -eq $h1) 'the package file is not the source'
Check ((Get-Sha256 $saved) -eq $h0 -and (Read-SavedHash $saved) -eq $h0) 'the original was not saved with its SHA-256'
Check (($global:log -join ',') -eq 'stop,grant,grant,start') "service not stopped around the write, or access not granted to the file and its folder: $($global:log -join ',')"
Check ((@(Get-DriverFileStatus) -join "`n") -like '*nvwgf2umx.dll replaced*') 'status does not say replaced'

# A second replace keeps the first original.
$rc = Quiet { Invoke-Replace 'nvwgf2umx.dll' $src2 }
Check ($rc -eq 0 -and (Get-Sha256 $saved) -eq $h0) 'a second replace overwrote the saved original'

# A copy that does not verify: the original comes back, exit 1, service started again.
$global:corrupt = $true; $global:log = @()
$rc = Quiet { Invoke-Replace 'nvwgf2umx.dll' $src1 }
$global:corrupt = $false
Check ($rc -eq 1) 'a hash mismatch did not fail'
Check ((Get-Sha256 $dll) -eq $h0) 'a hash mismatch did not restore the original'
Check ($global:log[-1] -eq 'start') 'the service was not started after a failed replace'

# Revert from the replaced state.
[IO.File]::WriteAllText($dll, 'replacement one')
$rc = Quiet { Invoke-Revert 'nvwgf2umx.dll' }
Check ($rc -eq 0 -and (Get-Sha256 $dll) -eq $h0) 'revert did not restore the original'
Check ((@(Get-DriverFileStatus) -join "`n") -like '*nvwgf2umx.dll original*') 'status does not say original after revert'

# A mismatch on the very first replace restores the original.
Remove-Item -Recurse -Force $DATA
$global:corrupt = $true
$rc = Quiet { Invoke-Replace 'nvwgf2umx.dll' $src1 }
$global:corrupt = $false
Check ($rc -eq 1 -and (Get-Sha256 $dll) -eq $h0) 'a first replace that failed did not restore the original'

# Errors: unknown file, missing source, nothing saved, a path as -Name, a corrupted saved original.
Check ((Quiet { Invoke-Replace 'nope.dll' $src1 }) -eq 1) 'a file that is not in the package was not a failure'
Check ((Quiet { Invoke-Replace 'nvwgf2umx.dll' $absent }) -eq 1) 'a missing source was not a failure'
Remove-Item -Recurse -Force $DATA
Check ((Quiet { Invoke-Revert 'nvwgf2umx.dll' }) -eq 1) 'revert with nothing saved was not a failure'
$threw = $false; try { Test-FileName '..\x.dll' } catch { $threw = $true }
Check $threw 'a -Name with a folder was accepted'
Quiet { Invoke-Replace 'nvwgf2umx.dll' $src1 } | Out-Null
[IO.File]::WriteAllText($saved, 'tampered')
Check ((Quiet { Invoke-Revert 'nvwgf2umx.dll' }) -eq 1) 'a saved original that does not match its hash was used'

# A file that already is the source: nothing to do, and it is never saved as the original.
Remove-Item -Recurse -Force $DATA
[IO.File]::WriteAllText($dll, 'replacement one')
Check ((Quiet { Invoke-Replace 'nvwgf2umx.dll' $src1 }) -eq 0 -and -not (Test-Path -LiteralPath $saved)) 'a file that already is the source was saved as the original'
exit $fail
EOF2
GS_TMP=$t/drvroot
export GS_TMP
mkdir -p "$GS_TMP"
"$pwsh" -NoProfile -File "$t/drv.ps1" || { echo "driver file step failed"; bad=1; }

[ "$bad" = 0 ] || { echo "windows tools: FAILED"; exit 1; }
echo "windows tools: the guest setting is resolved per device, written to every NVIDIA class key, idempotent and removable; the driver file is replaced, verified and reverted"
