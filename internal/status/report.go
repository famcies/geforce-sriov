// SPDX-License-Identifier: MIT

package status

import (
	"bufio"
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

const (
	guestProbeTimeout = 3 * time.Second
	maxGuestProbeVMs  = 8
	wfiDowngradeToken = "gs_gb20x_gfxp_wfi: downgraded"
)

// ReportOptions configures RunReport.
type ReportOptions struct {
	OutFile      string
	WindowsVM    string
	ProbeGuests  bool
	NoGuestProbe bool
	ConfigPath   string
	Version      string
	Stdin        io.Reader
}

var (
	reLicenLine = regexp.MustCompile(`(?i)licen`)
	reUUID      = regexp.MustCompile(`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`)
	reMAC       = regexp.MustCompile(`\b(?:[0-9a-fA-F]{2}:){5}[0-9a-fA-F]{2}\b`)
	reIPv4      = regexp.MustCompile(`\b(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(?:\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)){3}\b`)
	// Match full 8-group IPv6 or compressed :: IPv6; never matches 4-field PCI BDFs like 0000:03:00.0.
	reIPv6Full  = regexp.MustCompile(`\b(?:[0-9a-fA-F]{1,4}:){7}[0-9a-fA-F]{1,4}\b`)
	reIPv6Short = regexp.MustCompile(`(?:\b[0-9a-fA-F]{1,4}(?::[0-9a-fA-F]{1,4})*::(?:[0-9a-fA-F]{1,4}(?::[0-9a-fA-F]{1,4})*)?\b|::[0-9a-fA-F]{1,4}(?::[0-9a-fA-F]{1,4})*\b)`)
	reHomeUser  = regexp.MustCompile(`/home/[A-Za-z0-9._-]+`)
)

// Sanitize redacts identifying host metadata (IPv4/IPv6, MACs, UUIDs, hostname,
// usernames) and removes every line matching (?i)licen (strict public boundary).
func Sanitize(text string, secrets ...string) string {
	lines := strings.Split(text, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if reLicenLine.MatchString(line) {
			continue
		}
		line = reUUID.ReplaceAllString(line, "<uuid>")
		line = reMAC.ReplaceAllString(line, "<mac>")
		line = reIPv6Full.ReplaceAllString(line, "<ipv6>")
		line = reIPv6Short.ReplaceAllString(line, "<ipv6>")
		line = reIPv4.ReplaceAllString(line, "<ip>")
		line = reHomeUser.ReplaceAllString(line, "/home/<user>")
		kept = append(kept, line)
	}
	out := strings.Join(kept, "\n")
	for _, s := range secrets {
		s = strings.TrimSpace(s)
		if len(s) < 3 || s == "root" || s == "localhost" {
			continue
		}
		out = strings.ReplaceAll(out, s, "<redacted>")
	}
	return out
}

// RunReportArgs parses CLI flags for `geforce-sriov report` and executes RunReport.
func RunReportArgs(ctx context.Context, h sys.Host, version string, args []string, stdout, stderr io.Writer) int {
	return RunReportArgsWithStdin(ctx, h, version, args, nil, stdout, stderr)
}

// RunReportArgsWithStdin parses CLI flags for `geforce-sriov report` with an interactive stdin
// stream for the guest-probing permission prompt.
func RunReportArgsWithStdin(ctx context.Context, h sys.Host, version string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts ReportOptions
	opts.Version = version
	opts.Stdin = stdin
	fs.StringVar(&opts.OutFile, "out", "", "write sanitized report to FILE instead of stdout")
	fs.StringVar(&opts.WindowsVM, "windows-vm", "", "include Windows guest HAGS status for Proxmox VMID or libvirt domain")
	fs.BoolVar(&opts.ProbeGuests, "probe-guests", false, "probe running vGPU VMs via QEMU guest agent without prompting")
	fs.BoolVar(&opts.NoGuestProbe, "no-guest-probe", false, "skip probing running vGPU VMs via QEMU guest agent")
	fs.StringVar(&opts.ConfigPath, "config", "", "override config file path")

	if err := fs.Parse(reorderFlags(args, map[string]bool{
		"--out":        true,
		"--windows-vm": true,
		"--config":     true,
	})); err != nil {
		if err == flag.ErrHelp {
			return ExitOK
		}
		return ExitUsage
	}
	if opts.ProbeGuests && opts.NoGuestProbe {
		fmt.Fprintln(stderr, "geforce-sriov report: --probe-guests and --no-guest-probe cannot be used together")
		return ExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "geforce-sriov report: unexpected argument %q\n", fs.Arg(0))
		fmt.Fprintln(stderr, "Usage: geforce-sriov report [--out FILE] [--windows-vm ID|NAME] [--probe-guests | --no-guest-probe]")
		return ExitUsage
	}
	return RunReport(ctx, h, opts, stdout, stderr)
}

type reportVMTarget struct {
	anonLabel string
	info      vm.VMInfo
}

// RunReport gathers host diagnostics, sanitizes them, and writes to stdout or --out.
func RunReport(ctx context.Context, h sys.Host, opts ReportOptions, stdout, stderr io.Writer) int {
	ver := opts.Version
	if ver == "" {
		ver = devices.Version
	}

	// Gather secrets to redact early (hostname, current user, sudo user) so guest probes
	// and final output are sanitized consistently.
	secrets := collectHostSecrets(h)

	var buf bytes.Buffer
	writeSection := func(title string) {
		fmt.Fprintf(&buf, "\n=== %s ===\n", title)
	}

	kver, _ := h.KernelRelease()
	osName := readOSPrettyName(h)
	fmt.Fprintf(&buf, "geforce-sriov diagnostic report\n")
	fmt.Fprintf(&buf, "version: %s\n", ver)
	fmt.Fprintf(&buf, "date:    %s\n", h.Now().UTC().Format("2006-01-02T15:04:05Z"))
	fmt.Fprintf(&buf, "os:      %s\n", osName)
	fmt.Fprintf(&buf, "kernel:  %s\n", kver)

	// 1. status --verbose (including optional --windows-vm).
	writeSection("status --verbose")
	var statusErr bytes.Buffer
	RunStatus(ctx, h, StatusOptions{
		Verbose:    true,
		WindowsVM:  opts.WindowsVM,
		ConfigPath: opts.ConfigPath,
		Version:    ver,
	}, &buf, &statusErr)
	if statusErr.Len() > 0 {
		buf.Write(statusErr.Bytes())
	}

	// 2. check.
	writeSection("check")
	var chkErr bytes.Buffer
	RunCheck(ctx, h, CheckOptions{ConfigPath: opts.ConfigPath}, &buf, &chkErr)
	if chkErr.Len() > 0 {
		buf.Write(chkErr.Bytes())
	}

	// 3. Module parameters & host environment (pure sysfs/boot-config snapshot).
	writeSection("module parameters & host environment")
	writeModuleParamsAndHostEnv(h, kver, &buf)

	// 4. lspci -nnD.
	writeSection("lspci -nnD")
	if res, err := h.Run(ctx, "lspci", "-nnD"); err == nil && res.ExitCode == 0 {
		buf.WriteString(boundLines(res.Stdout, 200))
	} else {
		buf.WriteString("(lspci unavailable)\n")
	}

	// 5. nvidia-smi vgpu -q (stripping VM Name and VM UUID lines).
	writeSection("nvidia-smi vgpu -q")
	if res, err := h.Run(ctx, "nvidia-smi", "vgpu", "-q"); err == nil && res.ExitCode == 0 {
		buf.WriteString(stripNvidiaSMIVMIdentity(boundLines(res.Stdout, 300)))
	} else {
		buf.WriteString("(nvidia-smi vgpu -q unavailable)\n")
	}

	// 6. VM summary (reusing internal/vm backend, strictly anonymized).
	writeSection("vms")
	runningVMs := writeVMSummary(ctx, h, &buf)

	// 7. Guest health (strict permission gate, 3s timeout per VM, max 8 VMs, sanitized).
	writeSection("guest health")
	writeGuestHealthSection(ctx, h, opts, runningVMs, secrets, &buf, stderr)

	// 8. Bounded kernel / daemon logs (with gs_gb20x_gfxp_wfi collapsing).
	writeSection("dmesg (filtered)")
	if res, err := h.Run(ctx, "dmesg", "--ctime"); err == nil && res.ExitCode == 0 {
		buf.WriteString(filterRelevantLogs(res.Stdout, 150))
	} else if res, err := h.Run(ctx, "dmesg"); err == nil && res.ExitCode == 0 {
		buf.WriteString(filterRelevantLogs(res.Stdout, 150))
	} else {
		buf.WriteString("(dmesg unavailable)\n")
	}

	writeSection("journalctl (vGPU units)")
	if res, err := h.Run(ctx, "journalctl", "-b", "--no-pager", "-n", "120",
		"-u", "geforce-sriov-livepatch.service",
		"-u", "geforce-sriov-activate.service",
		"-u", "geforce-sriov-activate-finish.service",
		"-u", "nvidia-vgpud.service",
		"-u", "nvidia-vgpu-mgr.service"); err == nil && res.ExitCode == 0 {
		buf.WriteString(boundLines(res.Stdout, 150))
	} else {
		buf.WriteString("(journalctl unavailable)\n")
	}

	sanitized := Sanitize(buf.String(), secrets...)

	if opts.OutFile != "" {
		if err := h.MkdirAll(filepath.Dir(opts.OutFile), 0o755); err != nil {
			fmt.Fprintf(stderr, "geforce-sriov report: create dir for %s: %v\n", opts.OutFile, err)
			return ExitFail
		}
		if err := h.AtomicWriteFile(opts.OutFile, []byte(sanitized), 0o644); err != nil {
			fmt.Fprintf(stderr, "geforce-sriov report: write %s: %v\n", opts.OutFile, err)
			return ExitFail
		}
		fmt.Fprintf(stdout, "Wrote sanitized diagnostic report to %s\n", opts.OutFile)
		return ExitOK
	}

	_, _ = io.WriteString(stdout, sanitized)
	return ExitOK
}

func collectHostSecrets(h sys.Host) []string {
	var secrets []string
	if hostName, err := h.Hostname(); err == nil && hostName != "" {
		secrets = append(secrets, hostName)
		if short, _, ok := strings.Cut(hostName, "."); ok && short != "" {
			secrets = append(secrets, short)
		}
	}
	for _, envKey := range []string{"SUDO_USER", "USER", "LOGNAME"} {
		if u := h.Getenv(envKey); u != "" {
			secrets = append(secrets, u)
		}
	}
	return secrets
}

func readOSPrettyName(h sys.Host) string {
	data, err := h.ReadFile(rootRel(h, "/etc/os-release"))
	if err != nil {
		return "unknown"
	}
	for _, raw := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(raw, "PRETTY_NAME=") {
			return strings.Trim(strings.TrimPrefix(raw, "PRETTY_NAME="), "\"'")
		}
	}
	return "Linux"
}

func stripNvidiaSMIVMIdentity(raw string) string {
	var b strings.Builder
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "VM Name") || strings.HasPrefix(trimmed, "VM UUID") {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

type moduleParamSpec struct {
	module string
	params []string
}

var reportModuleParamSpecs = []moduleParamSpec{
	{
		module: "nvidia",
		params: []string{
			"gs_gb20x_gfxp_wfi",
			"NVreg_EnableGpuFirmware",
			"NVreg_EnableResizableBar",
			"NVreg_RegistryDwords",
			"NVreg_RegistryDwordsPerDevice",
		},
	},
	{
		module: "nvidia_vgpu_vfio",
		params: []string{"default_vgpu_params"},
	},
	{
		module: "nvidia_drm",
		params: []string{"modeset", "fbdev", "gpu_allow"},
	},
	{
		module: "nvidia_modeset",
		params: []string{"gpu_allow"},
	},
	{
		module: "nvidia_uvm",
		params: []string{"uvm_disable_hmm"},
	},
	{
		module: "geforce_sriov",
		params: []string{"hw_totalvfs"},
	},
}

func writeModuleParamsAndHostEnv(h sys.Host, kver string, out *bytes.Buffer) {
	fmt.Fprintf(out, "host_secure_boot=%s\n", readHostSecureBootState(h))
	fmt.Fprintf(out, "kernel_modversions=%s\n", readKernelModversionsState(h, kver))

	anyMod := false
	for _, spec := range reportModuleParamSpecs {
		loaded := moduleLoaded(h, spec.module)
		var vals []string
		for _, param := range spec.params {
			p := h.SysfsPath("module", spec.module, "parameters", param)
			if _, err := h.Stat(p); err != nil {
				continue
			}
			v, err := sys.ReadTrimmed(h, p)
			if err != nil {
				continue
			}
			vals = append(vals, fmt.Sprintf("%s=%s", param, v))
		}
		if !loaded && len(vals) == 0 {
			continue
		}
		anyMod = true
		if len(vals) == 0 {
			fmt.Fprintf(out, "%s: (loaded)\n", spec.module)
		} else {
			fmt.Fprintf(out, "%s: %s\n", spec.module, strings.Join(vals, " "))
		}
	}
	if !anyMod {
		out.WriteString("(no tracked kernel modules loaded)\n")
	}
}

func readHostSecureBootState(h sys.Host) string {
	matches, err := h.Glob(h.SysfsPath("firmware", "efi", "efivars", "SecureBoot-*"))
	if err != nil || len(matches) == 0 {
		return "unknown"
	}
	sort.Strings(matches)
	for _, p := range matches {
		data, err := h.ReadFile(p)
		if err != nil || len(data) < 5 {
			continue
		}
		switch data[len(data)-1] {
		case 1:
			return "on"
		case 0:
			return "off"
		}
	}
	return "unknown"
}

func readKernelModversionsState(h sys.Host, kver string) string {
	if kver != "" && kver != "unknown" {
		for _, cfgPath := range []string{
			rootRel(h, filepath.Join("/boot", "config-"+kver)),
			rootRel(h, filepath.Join("/lib/modules", kver, "build", ".config")),
		} {
			data, err := h.ReadFile(cfgPath)
			if err != nil {
				continue
			}
			for _, raw := range strings.Split(string(data), "\n") {
				line := strings.TrimSpace(raw)
				if line == "CONFIG_MODVERSIONS=y" {
					return "on"
				}
				if line == "# CONFIG_MODVERSIONS is not set" || line == "CONFIG_MODVERSIONS=n" {
					return "off"
				}
			}
		}
		if fi, err := h.Stat(rootRel(h, filepath.Join("/lib/modules", kver, "build", "Module.symvers"))); err == nil && fi.Size() > 0 {
			return "on"
		}
	}
	if data, err := h.ReadFile(h.ProcPath("kallsyms")); err == nil && len(data) > 0 {
		s := string(data)
		if strings.Contains(s, " __crc_") || strings.Contains(s, " check_version") {
			return "on"
		}
	}
	return "unknown"
}

func writeVMSummary(ctx context.Context, h sys.Host, out *bytes.Buffer) []reportVMTarget {
	backend, err := vm.DetectBackend(h, "")
	if err != nil {
		fmt.Fprintf(out, "hypervisor: unknown (%v)\n", err)
		return nil
	}
	fmt.Fprintf(out, "hypervisor: %s\n", backend.Kind())
	vms, err := backend.ListVMs(ctx)
	if err != nil {
		fmt.Fprintf(out, "(could not list VMs: %v)\n", err)
		return nil
	}

	var runningVGPUVMs []reportVMTarget
	attached := 0
	for _, v := range vms {
		if len(v.HostPCIs) == 0 && !v.ISOAttached {
			continue
		}
		attached++
		anonLabel := fmt.Sprintf("vm#%d", attached)
		state := "stopped"
		if v.Running {
			state = "running"
		}
		if v.Running && len(v.HostPCIs) > 0 {
			runningVGPUVMs = append(runningVGPUVMs, reportVMTarget{
				anonLabel: anonLabel,
				info:      v,
			})
		}
		osLabel := v.OSType
		if osLabel == "" {
			if v.IsWindows {
				osLabel = "windows"
			} else {
				osLabel = "unknown"
			}
		}
		videoLabel := v.VideoModel
		if videoLabel == "" {
			videoLabel = "unset"
		}
		shmemLabel := v.Shmem
		if shmemLabel == "" {
			shmemLabel = "none"
		}

		var pcis []string
		for _, a := range v.HostPCIs {
			vgpuType := vm.ReadVFCurrentType(h, a.VF)
			if vgpuType == 0 {
				vgpuType = a.PersistedType
			}
			if vgpuType == 0 {
				vgpuType = a.MdevType
			}
			drv := vm.ReadVFDriver(h, a.VF)
			if drv == "" {
				drv = "none"
			}
			attrs := []string{
				fmt.Sprintf("vgpu_type=%d", vgpuType),
				"drv=" + drv,
			}
			if pwr := vm.ReadVFPowerControl(h, a.VF); pwr != "" {
				attrs = append(attrs, "power="+pwr)
			}
			if bar1 := vm.ReadVFBAR1Size(h, a.VF); bar1 > 0 {
				attrs = append(attrs, "bar1="+formatByteSize(bar1))
			}
			if params := vm.ReadVFParams(h, a.VF); params != "" {
				attrs = append(attrs, "vgpu_params="+params)
			}
			attrs = append(attrs, fmt.Sprintf("pcie=%t", a.PCIe))
			if a.Managed != nil {
				attrs = append(attrs, fmt.Sprintf("managed=%t", *a.Managed))
			}
			if a.ViaMdev {
				attrs = append(attrs, "via_mdev=true")
			}
			pcis = append(pcis, fmt.Sprintf("%s=%s(%s)", a.Slot, a.VF, strings.Join(attrs, ",")))
		}
		fmt.Fprintf(out, "  %s: state=%s os=%s machine=%s bios=%s video=%s shmem=%s hyperv=%t kvm_hidden=%t qga=%t mmio64=%t iso=%t pcis=[%s]\n",
			anonLabel, state, osLabel, v.Machine, v.BIOS, videoLabel, shmemLabel,
			v.HasHyperV, v.KVMHidden, v.HasQGA, v.HasOVMFMMIO64, v.ISOAttached, strings.Join(pcis, ", "))
	}
	if attached == 0 {
		out.WriteString("  (no VMs with vGPU VFs or guest-tools ISO)\n")
	}
	return runningVGPUVMs
}

// --- Guest health probing (strict user permission gate, read-only, 3s/VM, sanitized) ---

const reportWindowsProbePS = `$ErrorActionPreference='SilentlyContinue';` +
	`$cv=Get-ItemProperty -Path 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion' -Name 'CurrentBuild','UBR';` +
	`$build=if($cv){"$($cv.CurrentBuild).$($cv.UBR)"}else{'unknown'};` +
	`$g=Get-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Control\GraphicsDrivers' -Name 'HwSchMode';` +
	`$n=Get-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Services\nvlddmkm\Parameters' -Name 'RmDisableVgpuHwsBypass','RMSetVgpuGspPluginOffloadMode';` +
	`$p=Get-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Power' -Name 'HiberbootEnabled';` +
	`$hwVal=if($null -ne $g -and $null -ne $g.HwSchMode){[string]$g.HwSchMode}else{'absent'};` +
	`$byVal=if($null -ne $n -and $null -ne $n.RmDisableVgpuHwsBypass){[string]$n.RmDisableVgpuHwsBypass}else{'absent'};` +
	`$offVal=if($null -ne $n -and $null -ne $n.RMSetVgpuGspPluginOffloadMode){[string]$n.RMSetVgpuGspPluginOffloadMode}else{'absent'};` +
	`$hibVal=if($null -ne $p -and $null -ne $p.HiberbootEnabled){[string]$p.HiberbootEnabled}else{'absent'};` +
	`$hagsXml=Test-Path (Join-Path $env:ProgramData 'geforce-sriov\hags.xml');` +
	`"guest_os=windows"; "os_build=$build"; "HwSchMode=$hwVal"; "RmDisableVgpuHwsBypass=$byVal"; "service_RMSetVgpuGspPluginOffloadMode=$offVal"; "hags_xml=$hagsXml"; "HiberbootEnabled=$hibVal";` +
	`foreach ($k in @(Get-ChildItem 'HKLM:\SYSTEM\CurrentControlSet\Control\Class\{4d36e968-e325-11ce-bfc1-08002be10318}' | Where-Object { $_.PSChildName -match '^\d{4}$' })) {` +
	` $pr=Get-ItemProperty $k.PSPath;` +
	` if ($pr.MatchingDeviceId -match 'ven_10de' -or $pr.ProviderName -match 'NVIDIA') {` +
	`  $co=if($null -ne $pr.RMSetVgpuGspPluginOffloadMode){[string]$pr.RMSetVgpuGspPluginOffloadMode}else{'absent'};` +
	`  "class_$($k.PSChildName)_RMSetVgpuGspPluginOffloadMode=$co"` +
	` }` +
	`};` +
	`$drvMap=@{}; foreach ($sd in @(Get-CimInstance Win32_PnPSignedDriver -Filter "DeviceClass='DISPLAY'")) { if ($sd.DeviceID) { $drvMap[$sd.DeviceID]=$sd } };` +
	`foreach ($d in @(Get-PnpDevice -Class Display -PresentOnly)) {` +
	` $pci=if($d.InstanceId -match '(VEN_[0-9A-Fa-f]{4}&DEV_[0-9A-Fa-f]{4})'){$Matches[1].ToUpper()}else{'NON_PCI'};` +
	` $sd=$drvMap[$d.InstanceId];` +
	` $dv=if($sd -and $sd.DriverVersion){[string]$sd.DriverVersion}else{'unknown'};` +
	` $inf=if($sd -and $sd.InfName){[string]$sd.InfName}else{'unknown'};` +
	` "adapter=$($d.FriendlyName) | pci=$pci | status=$($d.Status) | err=$($d.ConfigManagerErrorCode) | drv=$dv | inf=$inf"` +
	`};` +
	`foreach ($ev in @(Get-WinEvent -FilterHashtable @{LogName='System'; ProviderName=@('nvlddmkm','Display','dxgkrnl')} -MaxEvents 10)) {` +
	` "event=$($ev.TimeCreated.ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')) | provider=$($ev.ProviderName) | id=$($ev.Id) | level=$($ev.LevelDisplayName)"` +
	`}`

const reportLinuxProbeSH = `echo "guest_os=linux";` +
	`echo "kernel=$(uname -r 2>/dev/null || echo unknown)";` +
	`distro_id=unknown; distro_ver=unknown;` +
	`if [ -r /etc/os-release ]; then distro_id=$(grep -m1 '^ID=' /etc/os-release | cut -d= -f2- | tr -d '"'); distro_ver=$(grep -m1 '^VERSION_ID=' /etc/os-release | cut -d= -f2- | tr -d '"'); fi;` +
	`echo "distro=${distro_id}:${distro_ver}";` +
	`echo "nvidia_version=$(cat /sys/module/nvidia/version 2>/dev/null || echo unloaded)";` +
	`echo "nvidia_drm_modeset=$(cat /sys/module/nvidia_drm/parameters/modeset 2>/dev/null || echo absent)";` +
	`echo "nvidia_drm_fbdev=$(cat /sys/module/nvidia_drm/parameters/fbdev 2>/dev/null || echo absent)";` +
	`if [ -d /sys/module/drm_display_helper ]; then echo "drm_display_helper=yes"; else echo "drm_display_helper=no"; fi;` +
	`cards=$(ls /dev/dri/card* 2>/dev/null | tr '\n' ',' | sed 's/,$//'); echo "dri_cards=${cards:-none}";` +
	`if [ -r /proc/driver/nvidia/params ]; then grep -i '^RegistryDwords' /proc/driver/nvidia/params 2>/dev/null | grep -vi 'licen' | head -n 4 | sed 's/^/nv_param=/'; fi;` +
	`if command -v nvidia-smi >/dev/null 2>&1; then nvidia-smi --query-gpu=name,driver_version --format=csv,noheader 2>/dev/null | head -n 4 | sed 's/^/gpu=/'; fi;` +
	`sess=tty;` +
	`if command -v loginctl >/dev/null 2>&1; then for sid in $(loginctl list-sessions --no-legend 2>/dev/null | awk '{print $1}'); do t=$(loginctl show-session "$sid" -p Type --value 2>/dev/null); if [ "$t" = "wayland" ] || [ "$t" = "x11" ]; then sess="$t"; break; fi; done; fi;` +
	`if [ "$sess" = "tty" ]; then if ls /run/user/*/wayland-* >/dev/null 2>&1; then sess=wayland; elif ls /tmp/.X11-unix/X* >/dev/null 2>&1; then sess=x11; fi; fi;` +
	`echo "session_type=$sess";` +
	`dmesg 2>/dev/null | grep -Ei 'NVRM|Xid|nvidia-drm' | grep -vi 'licen' | tail -n 10 | sed 's/^/dmesg=/'`

func writeGuestHealthSection(
	ctx context.Context,
	h sys.Host,
	opts ReportOptions,
	runningVMs []reportVMTarget,
	secrets []string,
	out *bytes.Buffer,
	stderr io.Writer,
) {
	if len(runningVMs) == 0 {
		out.WriteString("  (no running vGPU VMs)\n")
		return
	}
	if opts.NoGuestProbe {
		out.WriteString("  skipped (--no-guest-probe)\n")
		return
	}

	probeCount := len(runningVMs)
	if probeCount > maxGuestProbeVMs {
		probeCount = maxGuestProbeVMs
	}

	if !opts.ProbeGuests {
		if !h.IsTTY(0) || opts.Stdin == nil {
			out.WriteString("  skipped (non-interactive; pass --probe-guests to include guest diagnostics)\n")
			return
		}
		if !promptGuestProbePermission(probeCount, opts.Stdin, stderr) {
			out.WriteString("  skipped (declined by user)\n")
			return
		}
	}

	agent, err := vm.DetectGuestAgent(h, "")
	if err != nil {
		out.WriteString("  (QEMU guest agent CLI unavailable)\n")
		return
	}

	for i := 0; i < probeCount; i++ {
		target := runningVMs[i]
		lines, ok := probeSingleGuest(ctx, agent, target.info, secrets)
		if !ok {
			fmt.Fprintf(out, "  %s: (guest agent unreachable or timed out)\n", target.anonLabel)
			continue
		}
		fmt.Fprintf(out, "  %s:\n", target.anonLabel)
		for _, line := range lines {
			fmt.Fprintf(out, "    %s\n", line)
		}
	}
	if len(runningVMs) > maxGuestProbeVMs {
		fmt.Fprintf(out, "  (capped at %d of %d running vGPU VMs)\n", maxGuestProbeVMs, len(runningVMs))
	}
}

func promptGuestProbePermission(vmCount int, stdin io.Reader, stderr io.Writer) bool {
	if stderr == nil {
		stderr = io.Discard
	}
	fmt.Fprintf(stderr, "geforce-sriov report: found %d running vGPU VM(s) eligible for read-only QEMU guest agent diagnostics (3s timeout per VM).\n", vmCount)
	fmt.Fprintln(stderr, "What will be read:")
	fmt.Fprintln(stderr, "  - Windows: OS build, display adapters (model/PCI ID/status/error code/driver version/INF), RMSetVgpuGspPluginOffloadMode, HwSchMode, RmDisableVgpuHwsBypass, Fast Startup (HiberbootEnabled), and recent nvlddmkm/Display/dxgkrnl Event IDs.")
	fmt.Fprintln(stderr, "  - Linux: kernel release, distro ID, nvidia driver version, nvidia_drm (modeset/fbdev), drm_display_helper & /dev/dri/card*, non-license NVreg_RegistryDwords, session type (wayland/x11/tty), and recent guest NVRM/Xid dmesg lines.")
	fmt.Fprintln(stderr, "Never collected: license files, tokens, license server URLs, usernames, hostnames, IPs, MACs, or user files (all output is sanitized).")
	fmt.Fprintf(stderr, "Probe %d running vGPU VM(s) via QEMU guest agent for read-only driver diagnostics? [y/N]: ", vmCount)

	reader := bufio.NewReader(stdin)
	line, err := reader.ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		return false
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	return ans == "y" || ans == "yes"
}

func probeSingleGuest(ctx context.Context, agent vm.GuestAgent, info vm.VMInfo, secrets []string) ([]string, bool) {
	tryWindows := func() (vm.GuestExecResult, error) {
		return agent.Exec(ctx, info.ID, guestProbeTimeout,
			"powershell.exe", "-NoProfile", "-NonInteractive", "-Command", reportWindowsProbePS)
	}
	tryLinux := func() (vm.GuestExecResult, error) {
		return agent.Exec(ctx, info.ID, guestProbeTimeout,
			"/bin/sh", "-c", reportLinuxProbeSH)
	}

	var res vm.GuestExecResult
	var err error
	if info.IsWindows {
		res, err = tryWindows()
		if err != nil || strings.TrimSpace(res.Stdout) == "" {
			if lres, lerr := tryLinux(); lerr == nil && strings.TrimSpace(lres.Stdout) != "" {
				res, err = lres, nil
			}
		}
	} else {
		res, err = tryLinux()
		if err != nil || strings.TrimSpace(res.Stdout) == "" {
			if wres, werr := tryWindows(); werr == nil && strings.TrimSpace(wres.Stdout) != "" {
				res, err = wres, nil
			}
		}
	}
	if err != nil || strings.TrimSpace(res.Stdout) == "" {
		return nil, false
	}

	var out []string
	for _, rawLine := range strings.Split(res.Stdout, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if line == "" {
			continue
		}
		clean := Sanitize(line, secrets...)
		if clean == "" {
			continue
		}
		out = append(out, clean)
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

var relevantLogTokens = []string{
	"geforce_sriov",
	"NVRM",
	"nvidia",
	"vgpu",
	"AER",
	"DMAR",
	"vfio",
	"Xid",
}

func filterRelevantLogs(raw string, maxLines int) string {
	var matched []string
	for _, line := range strings.Split(raw, "\n") {
		for _, tok := range relevantLogTokens {
			if strings.Contains(line, tok) {
				matched = append(matched, line)
				break
			}
		}
	}
	if len(matched) == 0 {
		return "(no matching lines)\n"
	}
	matched = collapseWFIDowngradeLines(matched)
	if len(matched) > maxLines {
		matched = matched[len(matched)-maxLines:]
	}
	return strings.Join(matched, "\n") + "\n"
}

// collapseWFIDowngradeLines deduplicates repetitive `gs_gb20x_gfxp_wfi: downgraded` lines
// when they exceed 8 occurrences, keeping the first 3, one summary line, and the last 5.
func collapseWFIDowngradeLines(lines []string) []string {
	var wfiIdx []int
	for i, line := range lines {
		if strings.Contains(line, wfiDowngradeToken) {
			wfiIdx = append(wfiIdx, i)
		}
	}
	total := len(wfiIdx)
	if total <= 8 {
		return lines
	}

	omitCount := total - 8
	firstOmitted := wfiIdx[3]
	dropSet := make(map[int]bool, omitCount)
	for _, idx := range wfiIdx[3 : total-5] {
		dropSet[idx] = true
	}

	out := make([]string, 0, len(lines)-omitCount+1)
	for i, line := range lines {
		if i == firstOmitted {
			out = append(out, fmt.Sprintf("[... omitted %d repetitive gs_gb20x_gfxp_wfi downgrade lines (total %d) ...]", omitCount, total))
			continue
		}
		if dropSet[i] {
			continue
		}
		out = append(out, line)
	}
	return out
}

func boundLines(raw string, maxLines int) string {
	lines := strings.Split(strings.TrimRight(raw, "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return "(empty)\n"
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return strings.Join(lines, "\n") + "\n"
}
