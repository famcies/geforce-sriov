# install.ps1: the one Windows guest step (install.cmd runs it as administrator). It runs once and leaves nothing running:
# no service, scheduled task or startup entry of its own.
#   powershell -ExecutionPolicy Bypass -File install.ps1 [-Yes] [-Existing patch|replace] [-AllowDriverUpdates] [-ForcePatch]
#   powershell -ExecutionPolicy Bypass -File install.ps1 -Uninstall [-Yes] [-KeepDriver]
# It asks before each step ([y]es / [n]o / [a]ll); -Yes asks nothing, applies every step and prints the same explanations as a log.
# Install:
#  1. NVIDIA's guest driver. The source is the disc's ..\nvidia\windows\<version>_grid_win*.exe when ..\nvidia\MANIFEST names it
#     with a matching SHA-256; the tools look nowhere else. No driver installed: the source is installed (asked; -Yes installs
#     it). A driver
#     installed: [r]eplace (default when the versions differ), [p]atch it (default when they are equal; no question when it is
#     already patched) or [s]kip; -Existing chooses without a question. Replace puts the saved original files back, removes the
#     installed driver and installs the source. NVIDIA's self-extracting package is extracted silently (-y -gm2 -nr
#     -InstallPath=...) under %SystemRoot%\Temp, then its setup.exe runs with -s -n -noeula -nofinish and the temp folder is removed.
#  2. Every driver file is checked against driver-rows.tsv before anything changes: when one does not match, nothing changes.
#  3. The driver setting (registry; every NVIDIA display class key, present or not, and the nvlddmkm service key). Before it,
#     on a Blackwell vGPU bound to NVIDIA's 21.x vGPU driver (standard and MIG-backed profiles alike): hardware-accelerated
#     GPU scheduling on (HwSchMode=2) and the CPU-serviced scheduling flag (RmDisableVgpuHwsBypass=1); the values found are
#     saved once, then both are read back.
#     On an Ampere-only guest (unless -ForcePatch is set), NVIDIA's stock driver needs no guest patches, so steps 3 and 4 are
#     skipped while Fast Startup disable and the Windows Update driver-install block still run.
#  4. The driver files, one question for the set (skipped on Ampere-only unless -ForcePatch).
#  5. Windows Fast Startup off (`powercfg /h off`), once, when hibernation and Fast Startup are both on (registry: Power's
#     HibernateEnabled, else HibernateEnabledDefault, and Session Manager\Power's HiberbootEnabled are 1): the Proxmox VE wiki
#     lists a blue screen and a disabled vGPU on the boot after a Fast Startup shutdown. It turns hibernation off too. Otherwise
#     Fast Startup cannot act, and the step and its summary line are left out.
#  6. Driver installs for the NVIDIA vGPU device blocked (Windows' device installation restriction by hardware ID), so Windows
#     Update cannot replace NVIDIA's guest driver; asked (default yes), -Yes applies it, -AllowDriverUpdates leaves it out and
#     lifts a block of the tools. The tools lift their block before they install or replace the driver and when a present
#     NVIDIA device has no driver (a new PCI layout), and set it again in this step.
# -Uninstall: removes NVIDIA's guest driver unless -KeepDriver (asked without -Yes), lifts the tools' block on driver installs,
# puts the saved driver files back, offers to remove the driver setting, puts back the scheduling values the tools set (each
# unless changed since) and turns hibernation (and so Fast Startup) on again when the tools turned it off.
# Exit: 0 done (or nothing to do, also when the guest tools do not recognize the driver version and have nothing to apply), 1 failed;
# NVIDIA's installer's exit code when it fails.
# NVIDIA documents only the interactive installer: the switches -y -gm2 -nr -InstallPath=... (self-extractor),
# -s -n -noeula -nofinish (setup.exe), -silent (uninstall) and the exit codes used here (0, 1, 3010) are the ones
# NVIDIA's installer takes, not cited from NVIDIA.
param(
	[switch]$Yes,
	[switch]$Uninstall,
	[switch]$KeepDriver,
	[switch]$AllowDriverUpdates,
	[switch]$ForcePatch,
	[ValidateSet('patch', 'replace')][string]$Existing
)
$ErrorActionPreference = 'Stop'
$doYes = $Yes; $doUninstall = $Uninstall; $doKeep = $KeepDriver; $doExisting = $Existing; $doAllowUpdates = $AllowDriverUpdates; $doForcePatch = $ForcePatch
$INSTALL_DIR = Split-Path -Parent $MyInvocation.MyCommand.Path
$DISC_DIR = if ($env:GS_DISC_DIR) { $env:GS_DISC_DIR } else { Join-Path (Split-Path -Parent $INSTALL_DIR) 'nvidia' }
. (Join-Path $INSTALL_DIR 'driver-files.ps1')   # first: its dot-sourced driver-file.ps1 has a $Name parameter, driver-setting.ps1 sets $NAME
. (Join-Path $INSTALL_DIR 'driver-setting.ps1')

function Read-Answer($prompt) { Read-Host $prompt }
function Confirm-Step($lost) {   # $true for yes and all; end of input counts as no
	if ($script:all) { return $true }
	$verb = 'Apply'; if ($doUninstall) { $verb = 'Undo' }
	while ($true) {
		$a = Read-Answer "$verb this step? [y]es / [n]o / [a]ll"
		if ($null -eq $a) { $a = 'n' }
		switch -Regex ($a.Trim()) {
			'^(y|yes)$' { return $true }
			'^(a|all)$' { $script:all = $true; return $true }
			'^(n|no)$' { Write-Host "Skipped. $lost"; return $false }
			default { Write-Host 'Answer y, n, or a.' }
		}
	}
}
function Read-YesNo($prompt) {   # Enter or y: $true; -Yes answers yes; end of input counts as no
	if ($doYes) { Write-Host "$prompt [Y/n] yes (/yes)"; return $true }
	$a = Read-Answer "$prompt [Y/n]"
	$null -ne $a -and $a.Trim() -match '^(|y|yes)$'
}
function Test-NvidiaDriver { [bool](Get-Service -Name $SERVICE -ErrorAction SilentlyContinue) }   # NVIDIA's display driver installs this service
function Get-InstalledVersion { $p = Get-ActivePackage; if ($p) { Get-NvidiaVersion $p.Version } }
function Get-DiscDriver {   # the disc's Windows driver when ..\nvidia\MANIFEST names it and its SHA-256 matches, else $null
	$m = Join-Path $DISC_DIR 'MANIFEST'
	if (-not (Test-Path -LiteralPath $m -PathType Leaf)) { return $null }
	$line = @(Get-Content -LiteralPath $m | Where-Object { $_ -like "windows`t*" }) | Select-Object -First 1
	if (-not $line) { return $null }
	$c = $line -split "`t"
	$f = @(Get-ChildItem -LiteralPath (Join-Path $DISC_DIR 'windows') -Filter "$($c[1])_grid_win*.exe" -File -ErrorAction SilentlyContinue)
	if ($f.Count -ne 1) { Write-Host "$m names driver $($c[1]), which is not on the disc."; return $null }
	if ((Get-Sha256 $f[0].FullName) -ine $c[2]) { Write-Host "$($f[0].FullName) does not match the SHA-256 in $m; it is not used."; return $null }
	[pscustomobject]@{ Path = $f[0].FullName; Version = $c[1] }
}
function Start-Program($file, $argv) { (Start-Process -FilePath $file -ArgumentList $argv -Wait -PassThru).ExitCode }
function Install-NvidiaDriver($src) {   # $true when NVIDIA's installer succeeded ($script:rc holds its exit code otherwise)
	# NVIDIA's grid_*.exe is a custom 7zSfxMod (PackageLauncher.exe) whose embedded config sets GUIMode="0" and BeginPrompt.
	# Extract silently into a fresh subfolder under %SystemRoot%\Temp (required by its native VerifyExtractionPath check in
	# silent mode; backslashes are doubled because 7zSfxMod unescapes config overrides, and the subfolder must not pre-exist),
	# then run the extracted setup.exe directly with silent flags and always remove the temporary folder.
	$sysRoot = if ($env:SystemRoot) { $env:SystemRoot } else { 'C:\Windows' }
	$sysTemp = Join-Path $sysRoot 'Temp'
	New-Item -ItemType Directory -Force -Path $sysTemp | Out-Null
	$extractDir = Join-Path $sysTemp "gs-nv-$([guid]::NewGuid().ToString('N'))"
	$escapedDir = $extractDir.Replace('\', '\\')
	$sfxArgs = @('-y', '-gm2', '-nr', "-InstallPath=`"$escapedDir`"")
	try {
		Write-Host "Extracting NVIDIA's installer: `"$($src.Path)`" $($sfxArgs -join ' ')"
		$er = Start-Program $src.Path $sfxArgs
		if ($er -ne 0) { Write-Host "Extracting NVIDIA's installer failed (exit $er)."; $script:rc = $er; return $false }
		$setupExe = Join-Path $extractDir 'setup.exe'
		if (-not (Test-Path -LiteralPath $setupExe -PathType Leaf)) {
			Write-Host "NVIDIA's installer extracted without setup.exe at $setupExe."
			$script:rc = 1; return $false
		}
		$setupArgs = @('-s', '-n', '-noeula', '-nofinish')
		Write-Host "Running NVIDIA's installer: `"$setupExe`" $($setupArgs -join ' ')"
		$r = Start-Program $setupExe $setupArgs
		if ($r -notin 0, 1, 3010) { Write-Host "NVIDIA's installer failed (exit $r)."; $script:rc = $r; return $false }
		$script:installedVersion = $src.Version
		$script:setupRebootPending = ($r -in 1, 3010)
		if ($script:setupRebootPending) { Write-Host "NVIDIA's installer asks for a restart: restart Windows after this run." }
		$script:done += "NVIDIA's guest driver $($src.Version) installed from $($src.Path)"
		$script:restart = $true
		$true
	} finally { Remove-Item -LiteralPath $extractDir -Recurse -Force -ErrorAction SilentlyContinue }
}
function Get-DriverUninstallString {   # the UninstallString of NVIDIA's display driver entry in Programs and Features
	$root = 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall'
	foreach ($k in @(Get-ChildItem -LiteralPath $root -ErrorAction SilentlyContinue | Where-Object { $_.PSChildName -like '*_Display.Driver' })) {
		$s = (Get-ItemProperty -LiteralPath $k.PSPath -Name UninstallString -ErrorAction SilentlyContinue).UninstallString
		if ($s) { return $s }
	}
}
function Remove-NvidiaDriver {   # $true when the driver was removed; NVIDIA's uninstaller first, else pnputil on the driver's INF
	$u = Get-DriverUninstallString
	if ($u) {
		if ($u -match '^\s*"([^"]+)"\s*(.*)$' -or $u -match '^\s*(\S+)\s*(.*)$') { $file = $Matches[1]; $rest = $Matches[2] }
		Write-Host "Running NVIDIA's uninstaller: $u -silent"
		$r = Start-Program $file "$rest -silent".Trim()
	} else {
		$pkg = Get-ActivePackage
		if (-not $pkg -or -not $pkg.Inf) { Write-Host "Neither NVIDIA's uninstaller nor the driver's INF was found."; return $false }
		Write-Host "Running: pnputil /delete-driver $($pkg.Inf) /uninstall /force"
		$r = Start-Program 'pnputil.exe' @('/delete-driver', $pkg.Inf, '/uninstall', '/force')
	}
	if ($r -notin 0, 1, 3010) { Write-Host "Removing the driver failed (exit $r)."; return $false }   # 1 and 3010: done, a restart is needed
	$script:restart = $true
	$true
}
# Fast Startup needs hibernation, so `powercfg /h off` turns both off. It acts only while hibernation is on (Power's
# HibernateEnabled, else HibernateEnabledDefault) and Fast Startup is on (Session Manager\Power's HiberbootEnabled); a missing
# value counts as off. The registry reads the same on every Windows language. The record of a change by the tools is what
# uninstall reverts.
$POWER = 'HKLM:\SYSTEM\CurrentControlSet\Control\Power'
$HIBERBOOT = 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Power'
$FAST_STARTUP_RECORD = Join-Path (Split-Path -Parent $DATA) 'fast-startup-off'
function Test-FastStartupOn {
	$h = Get-RegVal $POWER 'HibernateEnabled'
	if ($null -eq $h) { $h = Get-RegVal $POWER 'HibernateEnabledDefault' }
	$h -eq 1 -and (Get-RegVal $HIBERBOOT 'HiberbootEnabled') -eq 1
}
function Set-Hibernation($on) { $state = if ($on) { 'on' } else { 'off' }; Start-Program 'powercfg.exe' @('/h', $state) }
function Invoke-FastStartupStep {
	$on = Test-FastStartupOn
	if (-not $on -and -not (Test-Path -LiteralPath $FAST_STARTUP_RECORD)) { return }
	Write-Host ''
	Write-Host 'Step: Windows Fast Startup'
	if (-not $on) { Write-Host 'Already off (hibernation is off).'; $script:kept += 'Windows Fast Startup off'; return }
	Write-Host 'Changes: runs powercfg /h off, which turns off hibernation and with it Fast Startup.'
	Write-Host 'Solves: the Proxmox VE wiki lists a blue screen and a disabled vGPU on the start after a Fast Startup shutdown.'
	Write-Host 'Restore: uninstall runs powercfg /h on.'
	if (-not (Confirm-Step 'Fast Startup stays on.')) { $script:skipped += 'Windows Fast Startup (it stays on)'; return }
	if ((Set-Hibernation $false) -ne 0) { $script:rc = 1; $script:skipped += 'Windows Fast Startup (powercfg /h off failed)'; return }
	New-Item -ItemType Directory -Force -Path (Split-Path -Parent $FAST_STARTUP_RECORD) | Out-Null
	Set-Content -LiteralPath $FAST_STARTUP_RECORD -Value 'hibernation was on'
	$script:done += 'Windows Fast Startup turned off (powercfg /h off; hibernation is off too)'
}
function Invoke-FastStartupUndo {   # only what the tools turned off
	if (-not (Test-Path -LiteralPath $FAST_STARTUP_RECORD)) { return }
	Write-Host ''
	Write-Host 'Step: Windows Fast Startup'
	Write-Host 'Changes: runs powercfg /h on, which the tools turned off, so hibernation and Fast Startup are as before.'
	if (-not (Confirm-Step 'Hibernation and Fast Startup stay off.')) { $script:skipped += 'Windows Fast Startup (it stays off)'; return }
	if ((Set-Hibernation $true) -ne 0) { $script:rc = 1; $script:skipped += 'Windows Fast Startup (powercfg /h on failed)'; return }
	Remove-Item -LiteralPath $FAST_STARTUP_RECORD -Force
	$script:done += 'Windows Fast Startup on again (powercfg /h on)'
}
# Windows Update can replace NVIDIA's guest driver with another build, which undoes the tools' changes. Microsoft's device
# installation restriction ("Prevent installation of devices that match any of these device IDs", DeviceInstall_IDs_Deny) blocks
# driver installs for the vGPU device by its hardware IDs: DenyDeviceIDs=1, DenyDeviceIDsRetroactive=0 (installed drivers stay;
# an existing DenyDeviceIDsRetroactive=1 would remove them, so the tools then set no block), and the IDs as values 1, 2... of the
# DenyDeviceIDs subkey. The record names each value the tools added, each policy value they set with its earlier value and
# each policy key they created, so lifting the block removes only what the tools added and still holds, then the keys the tools
# created once they are empty (a key the owner had stays, also when empty). The block also stops
# NVIDIA's own installer and Windows installing the driver on a new device instance, so the tools lift it before they install or
# replace the driver, and when a present NVIDIA device has no driver (a new PCI layout), and set it again at the end of the run; a
# run that ends before then says the block is lifted.
$DEVINST_ROOT = 'HKLM:\SOFTWARE\Policies\Microsoft\Windows\DeviceInstall'
$DEVINST = "$DEVINST_ROOT\Restrictions"
$DEVINST_LIST = "$DEVINST\DenyDeviceIDs"
$DRIVER_BLOCK_RECORD = Join-Path (Split-Path -Parent $DATA) 'driver-install-block'
$BLOCK_VALUES = [ordered]@{ DenyDeviceIDs = 1; DenyDeviceIDsRetroactive = 0 }   # the policy values the block sets
function Test-RegKey($path) { Test-Path -LiteralPath $path }
function Remove-RegKey($path) { if (Test-Path -LiteralPath $path) { Remove-Item -LiteralPath $path } }
function Get-RegValueNames($path) { $k = Get-Item -LiteralPath $path -ErrorAction SilentlyContinue; if ($k) { @($k.Property) } }
function Get-NvHardwareIds {   # the hardware IDs of the present NVIDIA vGPU devices with a driver, most specific first, each once
	$seen = @{}
	foreach ($d in @(Get-NvDisplayDevices)) {
		foreach ($id in @((Get-PnpDeviceProperty -InstanceId $d.InstanceId -KeyName DEVPKEY_Device_HardwareIds -ErrorAction SilentlyContinue).Data)) {
			if ($id -and -not $seen.ContainsKey($id)) { $seen[$id] = $true; $id }
		}
	}
}
function Test-NvDeviceWithoutDriver {   # a present NVIDIA PCI device that Windows did not install (Code 28)
	[bool]@(Get-PnpDevice -PresentOnly -ErrorAction SilentlyContinue | Where-Object { $_.InstanceId -like 'PCI\VEN_10DE*' -and $_.ConfigManagerErrorCode -eq 28 }).Count
}
function Invoke-DeviceScan { Start-Program 'pnputil.exe' @('/scan-devices') }
function Get-DriverBlockRecord {   # the record's lines as objects: Kind (id, set or key), Name, Data
	if (-not (Test-Path -LiteralPath $DRIVER_BLOCK_RECORD)) { return }
	foreach ($l in @(Get-Content -LiteralPath $DRIVER_BLOCK_RECORD)) {
		$c = $l -split "`t", 3
		if ($c.Count -eq 3) { [pscustomobject]@{ Kind = $c[0]; Name = $c[1]; Data = $c[2] } }
	}
}
function Remove-DriverBlock {   # removes what the record names, then the policy keys the tools created once empty, then the record
	$rec = @(Get-DriverBlockRecord)
	foreach ($r in $rec) {
		if ($r.Kind -eq 'key') { continue }
		if ($r.Kind -eq 'id') { if ("$(Get-RegVal $DEVINST_LIST $r.Name)" -eq $r.Data) { Remove-RegVal $DEVINST_LIST $r.Name } }
		elseif ((Get-RegVal $DEVINST $r.Name) -ne $BLOCK_VALUES[$r.Name]) { continue }   # changed since: the owner's value stays
		elseif ($r.Data -eq 'none') { Remove-RegVal $DEVINST $r.Name }
		else { Set-RegVal $DEVINST $r.Name ([int]$r.Data) DWord }
	}
	$created = @($rec | Where-Object { $_.Kind -eq 'key' } | ForEach-Object { $_.Name })
	foreach ($k in $DEVINST_LIST, $DEVINST, $DEVINST_ROOT) {   # deepest first; a key the owner had stays, also when empty
		if ($created -notcontains $k -or @(Get-RegValueNames $k).Count -or @(Get-RegSubkeys $k).Count) { continue }
		Remove-RegKey $k
	}
	Remove-Item -LiteralPath $DRIVER_BLOCK_RECORD -Force
}
function Add-DriverBlock($ids) {   # adds the IDs the list lacks and turns the policy on; every change goes into the record
	$rec = @(Get-DriverBlockRecord | ForEach-Object { "$($_.Kind)`t$($_.Name)`t$($_.Data)" })
	foreach ($k in $DEVINST_ROOT, $DEVINST, $DEVINST_LIST) { if (-not (Test-RegKey $k)) { $rec += "key`t$k`tcreated" } }
	$names = @(Get-RegValueNames $DEVINST_LIST)
	$have = @($names | ForEach-Object { "$(Get-RegVal $DEVINST_LIST $_)" })
	$n = 0
	foreach ($id in $ids) {
		if ($have -contains $id) { continue }
		do { $n++ } while ($names -contains "$n")
		Set-RegVal $DEVINST_LIST "$n" $id String; $rec += "id`t$n`t$id"
	}
	foreach ($v in $BLOCK_VALUES.GetEnumerator()) {
		$cur = Get-RegVal $DEVINST $v.Key
		if ($v.Key -eq 'DenyDeviceIDs' -and $cur -eq 1) { continue }
		if ($v.Key -eq 'DenyDeviceIDsRetroactive' -and $null -ne $cur) { continue }   # the owner's own 0 stays (1 skips the step)
		Set-RegVal $DEVINST $v.Key $v.Value DWord; $rec += "set`t$($v.Key)`t$(if ($null -eq $cur) { 'none' } else { $cur })"
	}
	New-Item -ItemType Directory -Force -Path (Split-Path -Parent $DRIVER_BLOCK_RECORD) | Out-Null
	Set-Content -LiteralPath $DRIVER_BLOCK_RECORD -Value $rec
}
function Invoke-DriverBlockLift($why) {   # lifts the tools' block for an install of the driver; $true when there was one
	if (-not (Test-Path -LiteralPath $DRIVER_BLOCK_RECORD)) { return $false }
	Remove-DriverBlock
	Write-Host "Lifted the tools' block on driver installs for the NVIDIA vGPU device $why."
	$true
}
function Invoke-DriverBlockStep {
	$script:lifted = $false
	Write-Host ''
	Write-Host 'Step: driver installs for the NVIDIA vGPU device'
	if ($doAllowUpdates) {
		if (Invoke-DriverBlockLift '(/allowdriverupdates)') { $script:done += 'driver installs for the NVIDIA vGPU device allowed again' }
		else { Write-Host '/allowdriverupdates: Windows may install other drivers for the NVIDIA vGPU device.' }
		return
	}
	$ids = @(Get-NvHardwareIds)
	if (-not $ids.Count) { Write-Host 'No NVIDIA vGPU device with a driver was found.'; return }
	if ((Get-RegVal $DEVINST 'DenyDeviceIDsRetroactive') -eq 1) {   # the owner's own: it also applies to installed devices
		$null = Invoke-DriverBlockLift '(DenyDeviceIDsRetroactive is 1)'
		Write-Host "DenyDeviceIDsRetroactive is 1 in ${DEVINST}: an existing retroactive restriction would remove the installed driver from the NVIDIA vGPU device, so the block is skipped."
		$script:skipped += 'the block on driver installs for the NVIDIA vGPU device (DenyDeviceIDsRetroactive is 1, which would remove the installed driver)'
		return
	}
	$rec = @(Get-DriverBlockRecord)
	if ($rec.Count) {
		$listed = @(Get-RegValueNames $DEVINST_LIST | ForEach-Object { "$(Get-RegVal $DEVINST_LIST $_)" })
		if (-not @($ids | Where-Object { $listed -notcontains $_ }).Count) { $script:kept += 'driver installs for the NVIDIA vGPU device blocked'; return }
		Add-DriverBlock $ids; $script:done += 'driver installs for the NVIDIA vGPU device blocked (its new hardware IDs added)'; return
	}
	Write-Host "Changes: Windows' device installation restriction (DenyDeviceIDs under $DEVINST) for these hardware IDs of the NVIDIA vGPU device:"
	$ids | ForEach-Object { Write-Host "  $_" }
	Write-Host "Solves: Windows Update cannot replace NVIDIA's guest driver, which would undo the changes of the tools. Other devices are not affected."
	Write-Host 'Restore: install.cmd lifts it before it installs or replaces the driver, uninstall removes it, and install.cmd /allowdriverupdates removes it.'
	$q = 'Block driver installs for the NVIDIA vGPU device?'
	if ($script:all -and -not $doYes) { Write-Host "$q [Y/n] yes (a)"; $ok = $true } else { $ok = Read-YesNo $q }
	if (-not $ok) { $script:skipped += 'the block on driver installs for the NVIDIA vGPU device (Windows Update may replace the driver)'; return }
	Add-DriverBlock $ids
	$script:done += 'driver installs for the NVIDIA vGPU device blocked'
}
function Add-AppliedSetting($entry) {
	if ($script:appliedSettings -notcontains $entry) { $script:appliedSettings += $entry }
}
function Write-Summary {
	if ($script:lifted) { $script:skipped += 'the block on driver installs is lifted; run install.cmd again' }
	Write-Host ''
	Write-Host 'Summary'
	if ($script:done.Count) { Write-Host 'Done:'; $script:done | ForEach-Object { Write-Host "  - $_" } }
	if ($script:kept.Count) { Write-Host 'Already in place:'; $script:kept | ForEach-Object { Write-Host "  - $_" } }
	if ($script:skipped.Count) { Write-Host 'Skipped:'; $script:skipped | ForEach-Object { Write-Host "  - $_" } }
	if (-not ($script:done.Count + $script:kept.Count + $script:skipped.Count)) { Write-Host 'Nothing to do.' }
	if (-not $doUninstall -and $script:appliedSettings.Count) {
		Write-Host "Applied registry settings: $($script:appliedSettings -join ', ')"
	}
	if ($script:restart) { Write-Host 'Restart Windows to finish.' } else { Write-Host 'No VM restart is needed unless a message above asked for one.' }
	if (-not $doUninstall -and ($script:done.Count -or $script:kept.Count)) {
		Write-Host 'Verify after restart: powershell -ExecutionPolicy Bypass -File windows\driver-setting.ps1 status  and  nvidia-smi'
	}
	Write-Host 'The tools do not modify the guest kernel driver, and nothing of theirs keeps running.'
}
function Select-ExistingAction($cur, $src, $plan) {   # r, p or s for an installed driver
	$canR = [bool]$src
	$def = 'p'; if ($canR -and $src.Version -ne $cur) { $def = 'r' }
	if ($canR) { Write-Host "NVIDIA driver $cur is installed; this disc carries $($src.Version)." }
	else { Write-Host "NVIDIA driver $cur is installed." }
	if ($doExisting) {
		if ($doExisting -eq 'replace' -and -not $canR) { Write-Host '/existing:replace: no NVIDIA driver to replace it with is on this disc; nothing was changed.'; return $null }
		Write-Host "/existing:$doExisting chooses: $doExisting."
		return $doExisting.Substring(0, 1)
	}
	if (-not $canR -or ($def -eq 'p' -and $plan.Rc -eq 0 -and -not $plan.Items.Count)) { return 'p' }   # the file step asks, or nothing to do
	if ($doYes) { if ($def -eq 'r') { Write-Host '/yes chooses replace (the versions differ).' } else { Write-Host '/yes chooses patch.' }; return $def }
	Write-Host "  [r] replace: put the saved original files back, remove driver $cur, install $($src.Version), then make the changes"
	Write-Host "  [p] patch: change the installed driver's files, all or nothing"
	Write-Host '  [s] skip: leave the installed driver as it is'
	$opts = if ($def -eq 'r') { 'R/p/s' } else { 'r/P/s' }
	while ($true) {
		$a = Read-Answer "What should the tools do with the installed driver? [$opts]"
		if ($null -eq $a) { return 's' }
		switch -Regex ($a.Trim()) {
			'^$' { return $def }
			'^[rR]$' { return 'r' }
			'^[pP]$' { return 'p' }
			'^[sS]$' { return 's' }
		}
	}
}
function Invoke-HagsStep([switch]$Undo) {   # guest-wide: one pair of values and one record, however many adapters qualify
	$devs = @(Get-NvDisplayDevices)
	$expectedVer = if ($script:setupRebootPending -and $script:installedVersion) { $script:installedVersion } else { '' }
	$hagsCache = @{}
	$needed = -not $Undo -and (Test-HagsNeeded $devs -ExpectedVersion $expectedVer -Cache $hagsCache)
	if (-not $needed -and -not $Undo) {
		$bwDevs = @($devs | Where-Object { Test-BlackwellDevice $_ })
		if ($bwDevs.Count -gt 0) {
			$reason = Get-HagsSkipReason $bwDevs -ExpectedVersion $expectedVer -Cache $hagsCache
			Write-Host "WARNING: Skipping Blackwell HAGS settings (HwSchMode=2, RmDisableVgpuHwsBypass=1): $reason."
			$script:skipped += "Blackwell GPU scheduling settings (HwSchMode=2, RmDisableVgpuHwsBypass=1): $reason"
		}
		return
	}
	$record = Get-HagsRecord
	$recorded = Test-Path -LiteralPath $record
	$action = Get-HagsAction $needed $Undo $recorded $(if ($needed) { Get-HagsCurrent }) $HAGS_VALUES
	$on = 'Blackwell GPU scheduling settings (HwSchMode=2, RmDisableVgpuHwsBypass=1)'
	if (-not $action) {
		if ($needed) {
			$script:kept += $on
			Add-AppliedSetting 'HwSchMode=2'
			Add-AppliedSetting 'RmDisableVgpuHwsBypass=1'
		}
		return
	}
	Write-Host ''
	Write-Host 'Step: GPU scheduling for the Blackwell vGPU'
	if ($action -eq 'apply') {
		Write-Host 'Changes: sets HwSchMode=2 (hardware-accelerated GPU scheduling on) in HKLM\SYSTEM\CurrentControlSet\Control\GraphicsDrivers and RmDisableVgpuHwsBypass=1 in HKLM\SYSTEM\CurrentControlSet\Services\nvlddmkm\Parameters, after saving the values found.'
		Write-Host 'Solves: on a Blackwell vGPU with the 21.x driver (standard or MIG) and a host with the GB20x GFXP-to-WFI guard, keeping hardware-accelerated GPU scheduling on enables DLSS Frame Generation and stable Windows 11 desktop rendering while RmDisableVgpuHwsBypass=1 routes compute scheduling through the host''s CPU vGPU plugin.'
		Write-Host 'HwSchMode applies to the whole guest, every adapter included. Restart Windows to apply it. Uninstall puts the previous values back.'
		$lost = 'Scheduling is left as it is. 3D workloads, DLSS Frame Generation, or CUDA may fail on this Blackwell vGPU.'
	} else {
		Write-Host 'Changes: puts back the HwSchMode and RmDisableVgpuHwsBypass values found before install (removes a value that was absent), each unless it has been changed since.'
		$lost = 'The previous scheduling values are not restored.'
	}
	if (-not (Confirm-Step $lost)) { $script:skipped += $lost; return }
	if ($action -eq 'restore') {
		$r = Invoke-HagsRestore $record
		foreach ($n in $r.Restored) { $script:done += "previous $n value restored" }
		foreach ($n in $r.Kept) { $script:kept += "$n as it is (changed since install)" }
		if ($r.Failed.Count) {
			Write-Host "$($r.Failed -join ' and ') did not read back as the previous value; the saved values are kept for another uninstall."
			$script:rc = 1; $script:skipped += "previous $($r.Failed -join ', ') (it did not read back, see above)"
		}
		if ($r.Restored.Count) { $script:restart = $true }
		return
	}
	# Read again after the prompt, so the saved originals are what the registry holds now.
	$current = Get-HagsCurrent
	if (Test-HagsSet $current $HAGS_VALUES) {
		$script:kept += $on
		Add-AppliedSetting 'HwSchMode=2'
		Add-AppliedSetting 'RmDisableVgpuHwsBypass=1'
		return
	}
	$failed = @(Invoke-HagsApply $record $recorded $current $HAGS_VALUES)
	if ($failed.Count) {
		Write-Host "$($failed -join ' and ') did not read back as set, so scheduling is not configured. Run install.cmd again; uninstall puts the previous values back."
		$script:rc = 1; $script:skipped += "GPU scheduling ($($failed -join ', ') did not read back, see above)"
		return
	}
	Write-Host $HAGS_SENTENCE
	Write-Host 'Restart Windows to apply it.'
	$script:restart = $true
	$script:done += $on
	Add-AppliedSetting 'HwSchMode=2'
	Add-AppliedSetting 'RmDisableVgpuHwsBypass=1'
}
function Invoke-SettingStep {
	$devs = @(Get-NvDisplayDevices)
	if (-not $doForcePatch -and (Test-AmpereOnlyDevices $devs)) {
		Write-Host ''
		Write-Host 'Step: the driver setting'
		Write-Host "Ampere-only NVIDIA GPU detected: NVIDIA's stock guest driver needs no guest patches on Ampere. Skipping $NAME (pass -ForcePatch to apply it anyway)."
		$script:skipped += 'driver setting (Ampere-only guest: stock driver needs no guest patches; use -ForcePatch to override)'
		return
	}
	Invoke-HagsStep
	Write-Host ''
	Write-Host 'Step: the driver setting'
	if (-not (Test-GspNeeded)) {
		Write-Host 'Already set.'
		$script:kept += "driver setting ($NAME=0)"
		Add-AppliedSetting "$NAME=0"
		return
	}
	Write-Host "Changes: sets $NAME=0 in the registry keys of every NVIDIA display adapter Windows knows (also those not present now) and of the nvlddmkm service, then restarts the present adapters."
	Write-Host 'Solves: without it the adapter shows Code 43 and the GPU does not work.'
	Write-Host "Needed here because this host runs NVIDIA's driver with its resource manager on the host CPU."
	if (Confirm-Step 'Without this setting the GPU will not work in this guest.') {
		if ((Invoke-GspApply -ForcePatch:$doForcePatch -SkipHags) -eq 0) {
			$script:done += "driver setting ($NAME=0)"
			Add-AppliedSetting "$NAME=0"
		} else { $script:rc = 1; $script:skipped += 'driver setting (it failed, see above)' }
	} else { $script:skipped += 'driver setting (the GPU will not work in this guest)' }
}
function Test-GspNeeded {   # any key that does not hold every DWORD of the step (see driver-setting.ps1)
	$devs = @(Get-NvDisplayDevices)
	if (-not $devs.Count) { return $true }
	Test-GuestDwordsNeeded $devs
}
function Invoke-FilesStep($items) {   # one question for the set
	if (-not $items.Count) { return }
	Write-Host ''
	Write-Host 'Step: the driver files'
	if ($doUninstall) {
		Write-Host 'Changes: puts the saved originals of these NVIDIA user-space files back:'
		$items | ForEach-Object { Write-Host "  $($_.Name)" }
		$lost = 'The files keep the patch.'
	} else {
		Write-Host 'Changes: patches a few bytes of each of these NVIDIA user-space files; the originals are saved first:'
		$items | ForEach-Object { Write-Host "  $($_.Name)" }
		Write-Host "Solves: lets the guest's NVIDIA components work with this host's configuration record."
		Write-Host 'Your NVIDIA license is still required and still checked.'
		Write-Host 'Restore: uninstall puts the originals back.'
		$lost = "The driver files stay as NVIDIA shipped them, without the fix for this host's configuration record."
	}
	if ($doUninstall -and $script:removeDriver) { Write-Host "Needed before the driver is removed, so NVIDIA's uninstaller finds its own files." }
	elseif (-not (Confirm-Step $lost)) { $script:skipped += $lost; return }
	foreach ($i in $items) {
		if ($doUninstall) { $r = Invoke-Revert $i.Name; $verb = 'restored' } else { $r = Invoke-Replace $i.Name $i.Out; $verb = 'patched' }
		if ($r -eq 0) { $script:done += "$($i.Name) $verb" } else { $script:rc = 1; $script:skipped += "$($i.Name) (it failed, see above)"; return }
	}
}
function Invoke-Uninstall {
	$script:removeDriver = $false
	if (-not $doKeep -and (Test-NvidiaDriver)) {
		Write-Host ''
		Write-Host "Step: NVIDIA's guest driver"
		if ($doYes) { Write-Host "/yes removes NVIDIA's guest driver too (/keepdriver keeps it)."; $script:removeDriver = $true }
		else {
			Write-Host 'Yes removes the driver, also when you installed it yourself. No keeps it as NVIDIA shipped it, and the GPU'
			Write-Host 'stops working in this VM until you run install.cmd again.'
			$script:removeDriver = Read-YesNo "Remove NVIDIA's guest driver too?"
		}
	}
	if (Test-Path -LiteralPath $DRIVER_BLOCK_RECORD) {
		Write-Host ''
		Write-Host 'Step: driver installs for the NVIDIA vGPU device'
		$null = Invoke-DriverBlockLift '(uninstall)'
		$script:done += 'driver installs for the NVIDIA vGPU device allowed again'
	}
	Invoke-FilesStep @(Get-SavedDriverFiles | ForEach-Object { [pscustomobject]@{ Name = $_; Out = $null } })
	if (Test-GspPresent) {
		Write-Host ''
		Write-Host 'Step: the driver setting'
		Write-Host "Changes: removes $NAME from every NVIDIA display class key and from the nvlddmkm service key."
		Write-Host 'After this, the adapter shows Code 43 until you run install.cmd again.'
		if (Confirm-Step 'The setting stays; the GPU keeps working.') { $null = Invoke-GspRemove; $script:done += 'driver setting removed' }
		else { $script:skipped += 'driver setting (it stays)' }
	}
	Invoke-HagsStep -Undo
	Invoke-FastStartupUndo
	if ($script:removeDriver) {
		Write-Host ''
		Write-Host "Step: removing NVIDIA's guest driver"
		if ($script:rc -ne 0) { $script:skipped += "NVIDIA's guest driver (the driver files were not put back, see above)" }
		elseif (Remove-NvidiaDriver) { $script:done += "NVIDIA's guest driver removed" }
		else { $script:rc = 1; $script:skipped += "NVIDIA's guest driver (its removal failed, see above)" }
	}
	Write-Summary
}
function Invoke-Install {
	$script:all = $doYes; $script:restart = $false; $script:lifted = $false
	$script:installedVersion = $null; $script:setupRebootPending = $false; $script:appliedSettings = @()
	$script:done = @(); $script:kept = @(); $script:skipped = @(); $script:rc = 0
	if ($doUninstall) { Write-Host "geforce-sriov guest tools: this removes files and settings in the guest." }
	else { Write-Host "geforce-sriov guest tools: this installs NVIDIA's guest driver when needed and changes files and settings in the guest." }
	Write-Host 'The guest kernel driver is not modified. The tools run once and leave nothing running.'
	if ($doUninstall) { Invoke-Uninstall; return }
	$tmp = New-TempDir
	try {
		$src = Get-DiscDriver
		Write-Host ''
		Write-Host "Step: NVIDIA's guest driver"
		if ((Test-Path -LiteralPath $DRIVER_BLOCK_RECORD) -and (Test-NvDeviceWithoutDriver)) {   # a new device instance the block kept without a driver
			$script:lifted = Invoke-DriverBlockLift 'so that Windows installs the driver on a new NVIDIA device'
			$r = Invoke-DeviceScan
			if ($r -eq 0) { Write-Host 'Scanned for devices (pnputil /scan-devices): Windows installs the driver from its driver store.' }
			else { Write-Host "pnputil /scan-devices failed (exit $r): restart Windows, then run install.cmd again." }
		}
		$action = 'p'; $plan = $null
		if (-not (Test-NvidiaDriver)) {
			$action = $null
			if (-not $src) {
				Write-Host 'No NVIDIA driver is installed, and this disc carries no NVIDIA guest driver.'
				Write-Host "Install NVIDIA's vGPU guest driver, then run this again."
			} else {
				Write-Host "No NVIDIA driver is installed. This disc carries NVIDIA's guest driver $($src.Version)."
				if (Read-YesNo "Install NVIDIA's guest driver $($src.Version) from this disc now?") { $action = 'i' }
			}
			if ($src -and -not $action) { $script:skipped += "NVIDIA's guest driver (the other steps need it)" }
		} else {
			$cur = Get-InstalledVersion
			$ampereOnly = -not $doForcePatch -and (Test-AmpereOnlyDevices @(Get-NvDisplayDevices))
			if ($ampereOnly) {
				$plan = [pscustomobject]@{ Rc = 0; Version = $cur; Items = @(); Already = @(); Skipped = @(); Unchanged = @(); Mismatch = @(); Unrecognized = $false }
			} else {
				$plan = Get-DriversPlan $tmp
			}
			$action = Select-ExistingAction $cur $src $plan
			if (-not $action) { $script:rc = 1; Write-Summary; return }
			if ($action -eq 's') { $script:skipped += "NVIDIA driver $cur is left as it is (no driver file is changed)" }
		}
		if ($action -eq 'r') {
			$saved = @(Get-SavedDriverFiles)
			if ($saved.Count -and (Invoke-DriversRevert) -ne 0) { $script:rc = 1; $script:skipped += 'the driver replacement (the original files could not be put back)'; Write-Summary; return }
			if (-not (Remove-NvidiaDriver)) { $script:rc = 1; $script:skipped += "the driver replacement (removing driver $cur failed)"; Write-Summary; return }
			$script:done += "NVIDIA driver $cur removed"
		}
		if ($action -in 'i', 'r') {
			if (Invoke-DriverBlockLift 'so that NVIDIA''s installer can install the driver') { $script:lifted = $true }
			if (-not (Install-NvidiaDriver $src)) { Write-Summary; return }
			$plan = $null
		}
		if (-not (Test-NvidiaDriver)) {
			if ($action -in 'i', 'r') { Write-Host 'The driver is not active yet: restart Windows, then run install.cmd again.' }
			$script:skipped += "the driver setting and the driver files (NVIDIA's guest driver is not installed)"
			$script:rc = 1; Write-Summary; return
		}
		$ampereOnly = -not $doForcePatch -and (Test-AmpereOnlyDevices @(Get-NvDisplayDevices))
		$planDeferred = $false
		if ($action -ne 's' -and -not $ampereOnly) {
			if (-not $plan) { $plan = Get-DriversPlan $tmp }
			$stalePreReboot = ($script:setupRebootPending -and $script:installedVersion -and $plan.Rc -eq 0 -and $plan.Version -and ($plan.Version -ne $script:installedVersion))
			if ($stalePreReboot -or ($plan.Rc -ne 0 -and $script:setupRebootPending -and -not $plan.Mismatch.Count)) {
				$planDeferred = $true
				Write-Host ''
				Write-Host 'Step: the driver files'
				if ("$script:installedVersion" -match '^62\d\.') {
					Write-Host "Driver $script:installedVersion needs no driver file patches and is pending a restart. All required registry settings are still applied now; a single reboot completes installation."
					$script:kept += "driver files (driver $script:installedVersion needs no file patches; single reboot completes installation)"
				} else {
					Write-Host "Driver $script:installedVersion is pending a restart so its files cannot be inspected yet. Registry settings are still applied now; restart Windows and re-run install.cmd once so driver file patching finishes."
					$script:skipped += "driver files (reboot pending after installing $script:installedVersion; restart Windows and re-run install.cmd once so file patching finishes)"
				}
			} elseif ($plan.Rc -ne 0) {
				Write-Host ''
				Write-Host 'Step: the driver files'
				if ($plan.Mismatch.Count) {
					Write-Host "These files of driver $($plan.Version) do not match what this guest-tools release expects, so nothing was changed:"
					$plan.Mismatch | ForEach-Object { Write-Host "  - $($_.Name): $($_.Reason)" }
					Write-Host 'Replace the driver with the one on this disc instead (/existing:replace) when it carries one.'
					$script:skipped += 'every step (the driver files do not match; nothing was changed)'
				} else { $script:skipped += 'every step (the driver files could not be checked; nothing was changed)' }
				$script:rc = 1; Write-Summary; return
			} else {
				if ($plan.Unrecognized) { $script:skipped += 'driver files (this NVIDIA driver version is not recognized; the guest tools have nothing to apply)' }
				foreach ($n in $plan.Already) { $script:kept += "$n already patched" }
				foreach ($s in $plan.Skipped) { $script:skipped += "$($s.Name) (does not match the expected binary pattern for driver $($plan.Version) ($($s.Reason)); left unchanged)" }
				foreach ($n in $plan.Unchanged) { $script:kept += "$n needs no change on driver $($plan.Version)" }
			}
		}
		Invoke-SettingStep
		if ($ampereOnly) {
			if ($action -ne 's') {
				Write-Host ''
				Write-Host 'Step: the driver files'
				Write-Host "Ampere-only NVIDIA GPU detected: NVIDIA's stock guest driver needs no driver file patches on Ampere. Pass -ForcePatch to apply them anyway."
				$script:skipped += 'driver files (Ampere-only guest: stock driver needs no guest patches; use -ForcePatch to override)'
			}
		} elseif ($action -ne 's' -and -not $planDeferred) {
			Invoke-FilesStep @($plan.Items)
		}
		Invoke-FastStartupStep
		Invoke-DriverBlockStep
		Write-Summary
	} finally { Remove-Item -LiteralPath $tmp -Recurse -Force -ErrorAction SilentlyContinue }
}
if ($MyInvocation.InvocationName -ne '.') {   # dot-sourced (the tests do), only the functions are defined
	try { Invoke-Install; exit $script:rc } catch { Write-Host "install: $_"; exit 1 }
}
