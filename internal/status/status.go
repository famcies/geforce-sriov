// SPDX-License-Identifier: MIT

// Package status implements the read-only diagnostics (`status`, `check`,
// `report`) and manifest-owned `uninstall` commands for geforce-sriov.
package status

import (
	"context"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

// CLI exit codes shared across status, check, report, and uninstall.
const (
	ExitOK        = 0
	ExitFail      = 1
	ExitUsage     = 2
	ExitRefused   = 3
	ExitBusy      = 4
	ExitColdCycle = 5
)

// Guest-wide HAGS explanation sentences reported by status --windows-vm.
const (
	windowsHAGSOnGuestWideSentence  = "The tools turned hardware-accelerated GPU scheduling on (HwSchMode=2) and set RmDisableVgpuHwsBypass=1 because a Blackwell vGPU with a 21.x driver is present; this guest-wide setting affects every adapter."
	windowsHAGSOffGuestWideSentence = "The tools turned hardware-accelerated GPU scheduling off (HwSchMode=1) and set RmDisableVgpuHwsBypass=1 because a Blackwell vGPU with a 21.x driver is present; this guest-wide setting affects every adapter."
)

var reBlackwellMIGProfile = regexp.MustCompile(`(?i)(?:-\d+-\d+[A-Za-z]\b|\b\d+g\.\d+gb\b|\bMIG\b)`)

// Runtime state file written by activate recording per-BDF Ampere/Ada Tensor-FP32 status:
// `<bdf>=active|skipped:<reason>|off`.
const tensorFP32StatePath = activate.TensorFP32StatePath

// StatusOptions configures RunStatus.
type StatusOptions struct {
	Verbose    bool
	WindowsVM  string
	GPU        string
	ConfigPath string
	Version    string
}

// RunStatusArgs parses CLI flags for `geforce-sriov status` and executes RunStatus.
func RunStatusArgs(ctx context.Context, h sys.Host, version string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts StatusOptions
	opts.Version = version
	fs.BoolVar(&opts.Verbose, "verbose", false, "show patch details, per-GPU mechanisms, and full host checks")
	fs.BoolVar(&opts.Verbose, "v", false, "shorthand for --verbose")
	fs.StringVar(&opts.WindowsVM, "windows-vm", "", "query Windows guest HAGS/bypass settings via QEMU guest agent (Proxmox VMID or libvirt domain)")
	fs.StringVar(&opts.GPU, "gpu", "", "limit status output to one GPU PCI address")
	fs.StringVar(&opts.ConfigPath, "config", "", "override config file path")

	if err := fs.Parse(reorderFlags(args, map[string]bool{
		"--windows-vm": true,
		"--gpu":        true,
		"--config":     true,
	})); err != nil {
		if err == flag.ErrHelp {
			return ExitOK
		}
		return ExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "geforce-sriov status: unexpected argument %q\n", fs.Arg(0))
		fmt.Fprintln(stderr, "Usage: geforce-sriov status [--verbose|-v] [--windows-vm ID|NAME] [--gpu ADDR]")
		return ExitUsage
	}
	return RunStatus(ctx, h, opts, stdout, stderr)
}

// RunStatus prints concise default host status (~20 lines on a healthy 2-GPU host, UX-D1),
// or full patch/mechanism/hostcheck details with --verbose.
func RunStatus(ctx context.Context, h sys.Host, opts StatusOptions, stdout, stderr io.Writer) int {
	ver := opts.Version
	if ver == "" {
		ver = devices.Version
	}

	var filterBDF *devices.BDF
	if opts.GPU != "" {
		b, err := devices.ParseBDF(opts.GPU)
		if err != nil {
			fmt.Fprintf(stderr, "geforce-sriov status: invalid --gpu %q: %v\n", opts.GPU, err)
			return ExitUsage
		}
		filterBDF = &b
	}

	kver, _ := h.KernelRelease()
	if kver == "" {
		kver = "unknown"
	}

	cfg, hasCfg, cfgWarns, cfgErr := loadConfig(h, opts.ConfigPath)
	rec, hasRec := loadBuildRecord(h, kver)

	driverVer := detectDriverVersion(h, rec, hasRec)
	nvidiaLoaded, gspOff, gspRaw := readGSPState(h)
	lpLoaded := moduleLoaded(h, "geforce_sriov")
	vgpudActive := isVGPUDaemonHealthy(ctx, h, "nvidia-vgpud.service")
	mgrActive, _ := h.IsUnitActive(ctx, "nvidia-vgpu-mgr.service")
	skipBoot := hasKernelSkip(h)
	activating := pathExists(h, rootRel(h, config.ActivatingPath))
	attemptActive, attemptReason := sameBootPrepareAttempt(h)

	// Header: concise 2-line summary of host version, kernel, driver, CPU-RM, and activation state.
	driverDesc := "not installed"
	if driverVer != "" {
		switch {
		case nvidiaLoaded && gspOff:
			driverDesc = driverVer + " (CPU-RM)"
		case nvidiaLoaded && !gspOff:
			driverDesc = fmt.Sprintf("%s (GSP ON: EnableGpuFirmware=%s)", driverVer, gspRaw)
		case gspOff:
			driverDesc = driverVer + " (CPU-RM configured, module not loaded)"
		default:
			driverDesc = driverVer + " (module not loaded, NVreg_EnableGpuFirmware=0 not set)"
		}
	}
	fmt.Fprintf(stdout, "geforce-sriov %s | kernel %s | driver %s\n", ver, kver, driverDesc)

	// Collect GPUs early so the header feature badges reflect detected hardware
	// (e.g. showing MIG=on only when a Blackwell GPU is present, Tensor-FP32
	// only when Ampere/Ada is present, and P2P only on multi-GPU or p2p=cross).
	cards := collectStatusCards(h, cfg, filterBDF)
	lpPlan := activate.PlanLivepatch(cfg, selectedCardsOnly(cfg, cards))
	tensorState := readTensorFP32State(h)
	hasBlackwell := false
	var ampereAdaBDFs []devices.BDF
	for _, c := range cards {
		if hasCfg && !cfg.HasCard(c.BDF) {
			continue
		}
		switch c.Device.Generation {
		case devices.GenBlackwell:
			hasBlackwell = true
		case devices.GenAmpere, devices.GenAda:
			ampereAdaBDFs = append(ampereAdaBDFs, c.BDF)
		}
	}

	stateDesc := describeHostState(skipBoot, attemptActive, activating, lpLoaded, lpPlan.AnyLivepatch, vgpudActive, mgrActive, hasCfg)
	fmt.Fprintf(stdout, "State: %s\n", stateDesc)
	if hasCfg {
		if feats := formatStateFeatureBadges(cfg, len(cfg.BDFs), ampereAdaBDFs, hasBlackwell, tensorState); feats != "" {
			fmt.Fprintf(stdout, "Features: %s\n", feats)
		}
	}

	var warnings []string
	var nextCmd string
	setNext := func(cmd string) {
		if nextCmd == "" && cmd != "" {
			nextCmd = cmd
		}
	}

	if cfgErr != nil {
		warnings = append(warnings, fmt.Sprintf("config error: %v", cfgErr))
		setNext("sudo geforce-sriov setup")
	}
	for _, w := range cfgWarns {
		warnings = append(warnings, "config: "+w)
	}
	if skipBoot {
		warnings = append(warnings, "geforce_sriov.skip is set on the kernel command line; reboot without it to activate vGPUs")
	}
	if attemptActive {
		warnings = append(warnings, fmt.Sprintf("activation lock %s is set from this boot (%s)", config.PrepareAttemptPath, attemptReason))
		setNext("sudo geforce-sriov activate --clear-lock")
	}
	if activating {
		warnings = append(warnings, fmt.Sprintf("activation marker %s is present (activation running or did not finish)", config.ActivatingPath))
		setNext("sudo geforce-sriov activate")
	}
	if nvidiaLoaded && !gspOff {
		warnings = append(warnings, "NVIDIA GSP firmware is enabled; CPU-RM requires NVreg_EnableGpuFirmware=0")
		setNext("sudo geforce-sriov rebuild")
	}
	if drifted, driftReason := detectModuleDrift(h, kver, rec, hasRec); drifted {
		warnings = append(warnings, driftReason)
		setNext("sudo geforce-sriov rebuild")
	}
	if nvidiaLoaded && hasRec && rec.ModuleBuildID != "" {
		if liveID := driver.ReadLiveModuleBuildID(h, "nvidia"); liveID != "" && !strings.EqualFold(liveID, rec.ModuleBuildID) {
			warnings = append(warnings, "loaded nvidia.ko build-id differs from the installed patched driver; reboot required before activation")
			setNext("sudo reboot")
		}
	}
	if failedHooks := listFailedKernelHooks(h); len(failedHooks) > 0 {
		for _, fh := range failedHooks {
			warnings = append(warnings, fmt.Sprintf("kernel hook failed for %s: %s", fh.kernel, fh.reason))
			setNext("sudo geforce-sriov rebuild --kernel " + fh.kernel)
		}
	}
	if pveUnits := listEnabledPVESRIOVUnits(ctx, h); len(pveUnits) > 0 {
		warnings = append(warnings, fmt.Sprintf("conflicting Proxmox unit enabled (%s); disable it with: sudo systemctl disable %s",
			strings.Join(pveUnits, ", "), strings.Join(pveUnits, " ")))
	}

	selectedCount := 0
	readyCount := 0
	var unsupportedNotes []string

	fmt.Fprintln(stdout)
	if len(cards) == 0 {
		if filterBDF != nil {
			fmt.Fprintf(stdout, "No device found at %s.\n", filterBDF.String())
		} else {
			fmt.Fprintln(stdout, "Your GPUs: none detected")
		}
	} else {
		fmt.Fprintln(stdout, "Your GPUs:")
		tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ADDRESS\tMODEL\tSTATE\tVFS\tTYPE\tSCHEDULER\tROLE")
		for _, c := range cards {
			sel := hasCfg && cfg.HasCard(c.BDF)
			if sel {
				selectedCount++
			}
			row, ready, note, cardWarn, cardNext := formatCardTableRow(h, cfg, c, sel, lpPlan)
			if sel && ready {
				readyCount++
			}
			if note != "" {
				unsupportedNotes = append(unsupportedNotes, note)
			}
			if cardWarn != "" {
				warnings = append(warnings, cardWarn)
			}
			setNext(cardNext)
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				row.addr, row.model, row.state, row.vfs, row.vgpuType, row.sched, row.role)
		}
		_ = tw.Flush()
	}

	for _, note := range unsupportedNotes {
		fmt.Fprintln(stdout, note)
	}

	if opts.Verbose {
		printVerboseDetails(ctx, h, opts, cfg, hasCfg, rec, hasRec, kver, nvidiaLoaded, cards, lpPlan, tensorState, stdout)
	}

	// Optional --windows-vm query (O1 hardened: qm check, 15s timeout, per-value status, §4 sentence, MIG check).
	if opts.WindowsVM != "" {
		fmt.Fprintln(stdout)
		warnings = append(warnings, printWindowsVMStatus(ctx, h, opts.WindowsVM, stdout)...)
	}

	// Warnings & summary footer.
	if len(warnings) > 0 {
		fmt.Fprintln(stdout)
		for _, w := range warnings {
			fmt.Fprintf(stdout, "Warning: %s\n", w)
		}
	}

	fmt.Fprintln(stdout)
	switch {
	case !hasCfg:
		fmt.Fprintln(stdout, "Not configured yet.")
		setNext("sudo geforce-sriov setup")
	case selectedCount == 0:
		fmt.Fprintln(stdout, "0 GPUs selected.")
		setNext("sudo geforce-sriov setup")
	default:
		fmt.Fprintf(stdout, "%d of %d selected GPUs ready.\n", readyCount, selectedCount)
		if readyCount < selectedCount {
			setNext("sudo geforce-sriov activate")
		}
	}

	if nextCmd != "" {
		fmt.Fprintf(stdout, "Next: %s\n", nextCmd)
	}
	if !opts.Verbose && len(warnings) == 0 && selectedCount > 0 && readyCount == selectedCount {
		fmt.Fprintln(stdout, "Run 'geforce-sriov status --verbose' for patch details and full host checks.")
	}

	if cfgErr != nil {
		return ExitRefused
	}
	return ExitOK
}

type cardTableRow struct {
	addr     string
	model    string
	state    string
	vfs      string
	vgpuType string
	sched    string
	role     string
}

func isSupportedNVIDIAGPU(c activate.CardInfo) bool {
	if c.Vendor != devices.VendorNVIDIA {
		return false
	}
	if _, listed := devices.Lookup(c.DeviceID); listed {
		return true
	}
	return devices.InRange(c.DeviceID)
}

func formatCardTableRow(
	h sys.Host,
	cfg config.Config,
	c activate.CardInfo,
	selected bool,
	lpPlan activate.LivepatchPlan,
) (row cardTableRow, ready bool, unsupportedNote string, warn string, nextCmd string) {
	row.addr = c.BDF.String()

	if !c.Present {
		row.model = "missing"
		row.state = "missing"
		row.vfs = "-"
		row.vgpuType = "-"
		row.sched = "-"
		row.role = "-"
		if selected {
			warn = fmt.Sprintf("%s is listed in config but not present in sysfs", c.BDF)
		}
		return
	}

	// UX8: distinguish unsupported NVIDIA GPU generation vs non-NVIDIA device.
	if c.Vendor != devices.VendorNVIDIA {
		row.model = fmt.Sprintf("%04x:%04x", c.Vendor, c.DeviceID)
		row.state = "unsupported"
		row.vfs = "-"
		row.vgpuType = "-"
		row.sched = "-"
		row.role = "-"
		unsupportedNote = fmt.Sprintf("  %s (%04x:%04x): not supported (it is not an NVIDIA GPU)", c.BDF, c.Vendor, c.DeviceID)
		return
	}

	if !isSupportedNVIDIAGPU(c) {
		row.model = fmt.Sprintf("10de:%04x", c.DeviceID)
		row.state = "unsupported"
		row.vfs = "-"
		row.vgpuType = "-"
		row.sched = "-"
		row.role = "-"
		unsupportedNote = fmt.Sprintf("  %s (10de:%04x): not supported (this NVIDIA GPU generation is not supported; run 'geforce-sriov devices --supported')", c.BDF, c.DeviceID)
		return
	}

	row.model = fmt.Sprintf("%s (%s)", c.Device.Name, c.Device.Generation)
	row.role = cardRole(cfg, c, selected)

	if !selected {
		row.state = "unselected"
		row.vfs = fmt.Sprintf("%d", c.NumVFs)
		row.vgpuType = "-"
		row.sched = "-"
		return
	}

	want := cfg.VFsFor(c.BDF)
	sched := cfg.SchedulerFor(c.BDF)
	frl := cfg.FRLFor(c.BDF)

	row.sched = string(sched)
	if sched == config.SchedBestEffort && frl == config.FRLOff {
		row.sched = "best-effort (FRL off)"
	}

	// Type column.
	if mixed := cfg.VFTypesFor(c.BDF); len(mixed) > 0 {
		row.vgpuType = fmt.Sprintf("mixed(%d)", len(mixed))
	} else if t := cfg.TypeFor(c.BDF); t > 0 {
		row.vgpuType = strconv.Itoa(t)
	} else if liveT := firstActiveVFType(h, c.BDF); liveT > 0 {
		row.vgpuType = strconv.Itoa(liveT)
	} else {
		row.vgpuType = "auto"
	}

	// VFs column & Obs #2 fix: before activate runs on Blackwell (or any inactive card),
	// never contradict configured VFs with "presents 1".
	vfs := activate.ListVFs(h, c.BDF)
	activeVFs := c.NumVFs
	if activeVFs == 0 && len(vfs) > 0 {
		activeVFs = len(vfs)
	}

	if activeVFs == 0 {
		if c.Device.Generation == devices.GenBlackwell || !c.HasSRIOV || c.TotalVFs < want {
			row.vfs = fmt.Sprintf("0/%d (pending)", want)
		} else {
			row.vfs = fmt.Sprintf("0/%d", want)
		}
		row.state = "not activated"
		nextCmd = "sudo geforce-sriov activate"
		return
	}

	row.vfs = fmt.Sprintf("%d/%d", activeVFs, want)
	allOK, vfReason := checkCardVFsQuick(h, cfg, c, vfs)
	if allOK && activeVFs >= want {
		row.state = "ready"
		ready = true
	} else {
		row.state = "not ready"
		if vfReason != "" {
			warn = fmt.Sprintf("%s: %s", c.BDF, vfReason)
		}
		nextCmd = "geforce-sriov check"
	}
	_ = lpPlan
	return
}

func cardRole(cfg config.Config, c activate.CardInfo, selected bool) string {
	if !selected {
		if c.BootVGA {
			return "boot display"
		}
		return "host only"
	}
	var extras []string
	if cfg.KeepBootDisplay() && c.BootVGA {
		if cfg.WantHostDesktop() {
			extras = append(extras, "host desktop")
		} else {
			extras = append(extras, "boot console")
		}
	}
	if cfg.HostCUDA {
		extras = append(extras, "host CUDA")
	}
	if len(extras) == 0 {
		return "vGPU"
	}
	return "vGPU + " + strings.Join(extras, ", ")
}

func firstActiveVFType(h sys.Host, pf devices.BDF) int {
	for _, vf := range activate.ListVFs(h, pf) {
		if t := vm.ReadVFCurrentType(h, vf); t > 0 {
			return t
		}
	}
	return 0
}

func checkCardVFsQuick(h sys.Host, cfg config.Config, c activate.CardInfo, vfs []devices.BDF) (bool, string) {
	if len(vfs) == 0 {
		return false, "no VFs present in sysfs"
	}
	for _, vf := range vfs {
		drv := vm.ReadVFDriver(h, vf)
		if drv != "nvidia" {
			return false, fmt.Sprintf("VF %s driver is %q (expected nvidia)", vf, drv)
		}
		if pwr := vm.ReadVFPowerControl(h, vf); pwr != "" && pwr != "on" {
			return false, fmt.Sprintf("VF %s power/control is %q (expected on)", vf, pwr)
		}
		if rt := readVFRuntimeStatus(h, vf); rt != "" && rt != "active" {
			return false, fmt.Sprintf("VF %s runtime_status is %q (expected active)", vf, rt)
		}
	}
	return true, ""
}

func printVerboseDetails(
	ctx context.Context,
	h sys.Host,
	opts StatusOptions,
	cfg config.Config,
	hasCfg bool,
	rec config.BuildRecord,
	hasRec bool,
	kver string,
	nvidiaLoaded bool,
	cards []activate.CardInfo,
	lpPlan activate.LivepatchPlan,
	tensorState map[devices.BDF]string,
	stdout io.Writer,
) {
	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "Build record:")
	if !hasRec {
		fmt.Fprintln(stdout, "  none recorded")
	} else {
		fmt.Fprintf(stdout, "  kernel:            %s\n", rec.Kernel)
		fmt.Fprintf(stdout, "  driver_version:    %s\n", rec.DriverVersion)
		if rec.ModuleSHA256 != "" {
			fmt.Fprintf(stdout, "  module_sha256:     %s\n", rec.ModuleSHA256)
		}
		if rec.PatchsetSHA256 != "" {
			fmt.Fprintf(stdout, "  patchset_sha256:   %s\n", rec.PatchsetSHA256)
		}
		if len(rec.TypeTableRows) > 0 {
			fmt.Fprintf(stdout, "  type_table_rows:   %s\n", strings.Join(rec.TypeTableRows, ", "))
		}
		fmt.Fprintf(stdout, "  ada_slot:          %t\n", rec.AdaSlot)
		fmt.Fprintf(stdout, "  ada_placement:     %t\n", rec.AdaPlacement)
		fmt.Fprintf(stdout, "  vf_count_cfg:      %t\n", rec.VFCountCfg)
		fmt.Fprintf(stdout, "  display_idx39:     %t\n", rec.DisplayIdx39)
		fmt.Fprintf(stdout, "  live_migration:    %t\n", rec.LiveMigration)
		fmt.Fprintf(stdout, "  dc_unlocks:        %t\n", rec.DCUnlocks)
		fmt.Fprintf(stdout, "  blackwell_mig:     %t\n", rec.BlackwellMIG)
		fmt.Fprintf(stdout, "  het_shortfall:     %t\n", rec.HetShortfall)
		fmt.Fprintf(stdout, "  openc_scheduler:   %t\n", rec.OpenCScheduler)
		recP2P := rec.P2P
		if recP2P == "" {
			recP2P = config.P2POff
		}
		fmt.Fprintf(stdout, "  p2p:               %s\n", recP2P)
		fmt.Fprintf(stdout, "  gr_caps:           %t\n", rec.GrCaps)
		if rec.PluginPath != "" {
			fmt.Fprintf(stdout, "  plugin_path:       %s\n", rec.PluginPath)
		}
	}

	hwTotalVFsMap := readModuleHWTotalVFs(h)

	if len(cards) > 0 {
		fmt.Fprintln(stdout)
		fmt.Fprintln(stdout, "GPU details:")
		for _, c := range cards {
			sel := hasCfg && cfg.HasCard(c.BDF)
			fmt.Fprintf(stdout, "  %s (%04x:%04x", c.BDF, c.Vendor, c.DeviceID)
			if c.Vendor == devices.VendorNVIDIA && isSupportedNVIDIAGPU(c) {
				fmt.Fprintf(stdout, ", %s, %s", c.Device.Name, c.Device.Generation)
			}
			fmt.Fprintln(stdout, "):")
			if !c.Present {
				fmt.Fprintln(stdout, "    device not present in sysfs")
				continue
			}
			if c.Vendor != devices.VendorNVIDIA {
				fmt.Fprintln(stdout, "    geforce-sriov does not support this device (it is not an NVIDIA GPU)")
				continue
			}
			if !isSupportedNVIDIAGPU(c) {
				fmt.Fprintln(stdout, "    geforce-sriov does not support this device (this NVIDIA GPU generation is not supported; run 'geforce-sriov devices --supported')")
				continue
			}
			if !c.Device.Listed {
				fmt.Fprintf(stdout, "    note: %s\n", devices.UnlistedWarning(c.DeviceID))
			}
			if !sel {
				fmt.Fprintln(stdout, "    selection: unselected")
				continue
			}

			want := cfg.VFsFor(c.BDF)
			force := cfg.ForceFor(c.BDF)
			mp, ok := lpPlan.CardPlans[c.BDF]
			if !ok {
				mp = devices.PlanMechs(c.CardCaps(), want, force)
			}

			// Obs #2: accurate pre-activation Blackwell VF phrasing.
			if c.NumVFs == 0 && (c.Device.Generation == devices.GenBlackwell || !c.HasSRIOV || c.TotalVFs < want) {
				fmt.Fprintf(stdout, "    VFs: configured for %d (active after activate/reboot; max %d)\n", want, mp.MaxVFs)
			} else {
				fmt.Fprintf(stdout, "    VFs: %d active / %d configured (max %d)\n", c.NumVFs, want, mp.MaxVFs)
			}
			if hwTotal, ok := hwTotalVFsMap[c.BDF]; ok {
				fmt.Fprintf(stdout, "    sriov_totalvfs: %d (hw_totalvfs: %d)\n", c.TotalVFs, hwTotal)
			} else if c.HasSRIOV {
				if c.HWTotalVFs > 0 {
					fmt.Fprintf(stdout, "    sriov_totalvfs: %d (hw_totalvfs: %d)\n", c.TotalVFs, c.HWTotalVFs)
				} else {
					fmt.Fprintf(stdout, "    sriov_totalvfs: %d\n", c.TotalVFs)
				}
			}

			// ARI, VF ReBAR, Live Migration, Mixed-size (-ghm), GPM v3, MIG.
			if c.ARIEnabled {
				fmt.Fprintln(stdout, "    ARI: enabled (8-bit)")
			} else {
				fmt.Fprintln(stdout, "    ARI: legacy 3-bit")
			}
			if c.BAR1Known && c.BAR1Size > 0 {
				fmt.Fprintf(stdout, "    PF BAR1: %s | VF ReBAR: %s\n", formatByteSize(c.BAR1Size), cfg.VFBAR1For(c.BDF))
			} else {
				fmt.Fprintf(stdout, "    VF ReBAR: %s\n", cfg.VFBAR1For(c.BDF))
			}
			if c.Device.Generation == devices.GenBlackwell {
				fmt.Fprintln(stdout, "    Tensor-FP32: not applicable (Blackwell)")
			} else if !cfg.TensorFP32 {
				fmt.Fprintln(stdout, "    Tensor-FP32: off")
			} else {
				fmt.Fprintf(stdout, "    Tensor-FP32: %s\n", formatTensorFP32GPUDetail(tensorState[c.BDF]))
			}

			migKillState := "on"
			if !cfg.LiveMigration {
				migKillState = "off"
			}
			if nvidiaLoaded {
				if liveMig, ok := readLiveMigrationSupport(ctx, h, c.BDF); ok {
					fmt.Fprintf(stdout, "    Live Migration: %s (config: %s)\n", liveMig, migKillState)
				} else {
					fmt.Fprintf(stdout, "    Live Migration: unavailable (config: %s)\n", migKillState)
				}
				if ghm, ok := readLiveHeterogeneousMode(ctx, h, c.BDF); ok {
					fmt.Fprintf(stdout, "    Mixed-size (-ghm): %s\n", ghm)
				} else {
					fmt.Fprintln(stdout, "    Mixed-size (-ghm): unavailable")
				}
			} else {
				fmt.Fprintf(stdout, "    Live Migration: driver not loaded (config: %s)\n", migKillState)
				fmt.Fprintln(stdout, "    Mixed-size (-ghm): driver not loaded")
			}

			if c.Device.Generation == devices.GenBlackwell {
				fmt.Fprintln(stdout, "    GPM v3: supported (0-patch CPU-RM)")
				migCfg := "off"
				if cfg.BlackwellMIG {
					migCfg = "on"
				}
				migBuild := "false"
				if hasRec && rec.BlackwellMIG {
					migBuild = "true"
				}
				liveMIG := "driver not loaded"
				if nvidiaLoaded {
					if m, ok := readLiveMIGMode(ctx, h, c.BDF); ok {
						liveMIG = m
					} else {
						liveMIG = "unavailable"
					}
				}
				fmt.Fprintf(stdout, "    MIG: %s (config: %s, build: %s)\n", liveMIG, migCfg, migBuild)
			} else {
				fmt.Fprintln(stdout, "    GPM v3: not supported on hardware")
				fmt.Fprintln(stdout, "    MIG: not supported (1-GR; use MPS / Green Contexts)")
			}

			// D194 mechanisms (UX17: always print actual BDF, never literal "<address>").
			fmt.Fprintf(stdout, "    mechanisms:\n")
			fmt.Fprintf(stdout, "      pci-helper: %s\n", formatMechState(mp.UseLivepatch, force.Has(devices.MechLivepatch), c.BDF, "livepatch", ""))
			target := c.Device.Generation.Target()
			idExtra := fmt.Sprintf("presents as %s (10de:%04x)", target.Name, target.Device)
			fmt.Fprintf(stdout, "      identity:   %s\n", formatMechState(mp.UseIdentity, force.Has(devices.MechIdentity), c.BDF, "identity", idExtra))
			vfExtra := fmt.Sprintf("raises TotalVFs to %d", mp.LivepatchVFs)
			fmt.Fprintf(stdout, "      vfcount:    %s\n", formatMechState(mp.UseVFCount, force.Has(devices.MechVFCount), c.BDF, "vfcount", vfExtra))

			sched := cfg.SchedulerFor(c.BDF)
			frl := cfg.FRLFor(c.BDF)
			fmt.Fprintf(stdout, "    scheduler: %s\n", sched)
			// UX9 fix: equal-share and fixed-share have no frame-rate cap; never suggest setup can turn it off.
			if sched != config.SchedBestEffort {
				fmt.Fprintln(stdout, "    frame-rate cap: none (equal-share/fixed-share has no frame-rate cap)")
			} else if frl == config.FRLOff {
				fmt.Fprintln(stdout, "    frame-rate cap: off")
			} else {
				fmt.Fprintf(stdout, "    frame-rate cap: default (60 FPS under best-effort; 'sudo geforce-sriov setup --fps-cap=%s=off' turns it off)\n", c.BDF)
			}
		}
	}

	if hasCfg && cfg.P2PEnabled() {
		fmt.Fprintln(stdout)
		libStatus := "stock"
		if driver.HasActiveLibCUDACrossP2PBackup(h, "") {
			libStatus = "patched (backup saved)"
		}
		fmt.Fprintf(stdout, "P2P: mode=%s, host libcuda=%s\n", cfg.P2PMode(), libStatus)
		var acsBridges []string
		seenBridge := make(map[devices.BDF]bool)
		for _, c := range cards {
			if !cfg.HasCard(c.BDF) || !c.Present {
				continue
			}
			for _, acs := range c.ACSBridges {
				if !seenBridge[acs.BDF] {
					seenBridge[acs.BDF] = true
					acsBridges = append(acsBridges, fmt.Sprintf("%s (%s)", acs.BDF, acs.RedirectFlags()))
				}
			}
		}
		if len(acsBridges) > 0 {
			fmt.Fprintf(stdout, "  Note: upstream PCIe bridge(s) %s have ACS enabled; Type-2 BAR1 P2P works via the root complex with ACS enabled; disabling ACS in BIOS is optional for direct switch routing.\n",
				strings.Join(acsBridges, ", "))
		}
	}

	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "Modprobe:")
	for _, p := range []string{driver.ModprobeNvidiaPath, driver.ModprobeRegistryPath, driver.ModprobeAutoloadPath} {
		if data, err := h.ReadFile(rootRel(h, p)); err == nil {
			first := firstNonEmptyLine(string(data))
			fmt.Fprintf(stdout, "  %s: present (%s)\n", p, first)
		} else {
			fmt.Fprintf(stdout, "  %s: absent\n", p)
		}
	}

	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "Host checks:")
	chk := EvaluateCheck(ctx, h, CheckOptions{ConfigPath: opts.ConfigPath, GPU: opts.GPU})
	for _, item := range chk.Items {
		tag := "OK  "
		if !item.OK {
			if item.Warn {
				tag = "WARN"
			} else {
				tag = "FAIL"
			}
		}
		fmt.Fprintf(stdout, "  [%s] %s: %s\n", tag, item.Subject, item.Detail)
		if item.Fix != "" && !item.OK {
			fmt.Fprintf(stdout, "         Fix: %s\n", item.Fix)
		}
	}
	_ = kver
}

func formatMechState(active, forced bool, bdf devices.BDF, mechName, extra string) string {
	if !active {
		return "not needed"
	}
	var parts []string
	parts = append(parts, "active")
	if forced {
		parts = append(parts, fmt.Sprintf("forced by force.%s=%s", bdf, mechName))
	}
	if extra != "" {
		parts = append(parts, extra)
	}
	return strings.Join(parts, " - ")
}

// --- O1 hardened --windows-vm query ---

const windowsHAGSQueryPS = `$ErrorActionPreference='SilentlyContinue';` +
	`$g=Get-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Control\GraphicsDrivers' -Name 'HwSchMode';` +
	`$n=Get-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Services\nvlddmkm\Parameters' -Name 'RmDisableVgpuHwsBypass';` +
	`$bPath=Join-Path $env:ProgramData 'geforce-sriov\hags.xml';` +
	`$bk=$null; if (Test-Path $bPath) { $bk=Import-Clixml $bPath };` +
	`$hwVal=if($null -ne $g -and $null -ne $g.HwSchMode){[string]$g.HwSchMode}else{'absent'};` +
	`$byVal=if($null -ne $n -and $null -ne $n.RmDisableVgpuHwsBypass){[string]$n.RmDisableVgpuHwsBypass}else{'absent'};` +
	`$hwM=0; $byM=0; $hwT='';` +
	`if ($null -ne $bk) { foreach ($e in @($bk)) { if ($e.Name -eq 'HwSchMode') { $hwM=1; if ($e.PSObject.Properties['Target'] -and $null -ne $e.Target) { $hwT=[string]$e.Target } }; if ($e.Name -eq 'RmDisableVgpuHwsBypass') { $byM=1 } } };` +
	`$bw=0; $mig=0; $ad=''; $migRe='(?:-\d+-\d+[A-Za-z]\b|\b\d+g\.\d+gb\b|\bMIG\b)';` +
	`foreach ($d in @(Get-PnpDevice -Class Display -PresentOnly | Where-Object { $_.InstanceId -match '^PCI\\VEN_10DE&DEV_2[B-F][0-9A-F]{2}(?:&|\\|$)' })) {` +
	` $bw=1;` +
	` if (-not $ad -and $d.FriendlyName) { $ad=[string]$d.FriendlyName };` +
	` if ($d.FriendlyName -match $migRe) { $mig=1; $ad=[string]$d.FriendlyName }` +
	`};` +
	`"HwSchMode=$hwVal"; "HwSchModeManaged=$hwM"; "HwSchModeTarget=$hwT"; "RmDisableVgpuHwsBypass=$byVal"; "RmDisableVgpuHwsBypassManaged=$byM"; "Blackwell=$bw"; "BlackwellMig=$mig"; "AdapterName=$ad"`

func isBlackwellMIGProfileName(name string) bool {
	return name != "" && reBlackwellMIGProfile.MatchString(name)
}

func printWindowsVMStatus(ctx context.Context, h sys.Host, vmID string, stdout io.Writer) []string {
	fmt.Fprintf(stdout, "Windows guest HAGS (VM %s):\n", vmID)
	agent, err := vm.DetectGuestAgent(h, "")
	if err != nil {
		fmt.Fprintln(stdout, "  --windows-vm uses Proxmox qm guest exec or libvirt virsh qemu-agent-command; inside Windows run driver-setting.ps1 status")
		return nil
	}

	execRes, err := agent.Exec(ctx, vmID, 15*time.Second,
		"powershell.exe", "-NoProfile", "-NonInteractive", "-Command", windowsHAGSQueryPS)
	if err != nil {
		fmt.Fprintf(stdout, "  could not query VM %s via QEMU guest agent: %s\n", vmID, err)
		fmt.Fprintln(stdout, "  inside Windows, run: driver-setting.ps1 status")
		return nil
	}
	if execRes.ExitCode != 0 && execRes.Stdout == "" {
		fmt.Fprintf(stdout, "  guest PowerShell exited %d: %s\n", execRes.ExitCode, strings.TrimSpace(execRes.Stderr))
		return nil
	}

	kv := parseSimpleKV(execRes.Stdout)
	hwVal := kv["HwSchMode"]
	if hwVal == "" {
		hwVal = "absent"
	}
	hwManaged := kv["HwSchModeManaged"] == "1" || strings.EqualFold(kv["HwSchModeManaged"], "true")

	byVal := kv["RmDisableVgpuHwsBypass"]
	if byVal == "" {
		byVal = "absent"
	}
	byManaged := kv["RmDisableVgpuHwsBypassManaged"] == "1" || strings.EqualFold(kv["RmDisableVgpuHwsBypassManaged"], "true")

	adapterName := kv["AdapterName"]
	bwRaw, hasBWKey := kv["Blackwell"]
	isMig := kv["BlackwellMig"] == "1" ||
		strings.EqualFold(kv["BlackwellMig"], "true") ||
		isBlackwellMIGProfileName(adapterName)
	isBlackwell := bwRaw == "1" ||
		strings.EqualFold(bwRaw, "true") ||
		isMig ||
		adapterName != ""
	checkBlackwell := isBlackwell || hwManaged || byManaged || !hasBWKey

	if adapterName != "" {
		if isMig {
			fmt.Fprintf(stdout, "  Adapter:                 %s (Blackwell MIG)\n", adapterName)
		} else if isBlackwell {
			fmt.Fprintf(stdout, "  Adapter:                 %s (Blackwell)\n", adapterName)
		} else {
			fmt.Fprintf(stdout, "  Adapter:                 %s\n", adapterName)
		}
	}

	hwTarget := kv["HwSchModeTarget"]
	if hwTarget == "" {
		if hwVal == "1" || hwVal == "2" {
			hwTarget = hwVal
		} else {
			hwTarget = "2"
		}
	}
	hostGuardActive, hostGuardExplicitOff := readHostGB20xGFXPWFIState(h)
	hwState := formatWindowsValueState(hwVal, hwTarget, hwManaged)
	fmt.Fprintf(stdout, "  HwSchMode:               %s (%s)\n", hwVal, hwState)
	fmt.Fprintf(stdout, "  RmDisableVgpuHwsBypass:  %s (%s)\n", byVal, formatWindowsValueState(byVal, "1", byManaged))
	if (hwManaged || byManaged) && byVal == "1" {
		switch hwVal {
		case "2":
			fmt.Fprintf(stdout, "  %s\n", windowsHAGSOnGuestWideSentence)
		case "1":
			fmt.Fprintf(stdout, "  %s\n", windowsHAGSOffGuestWideSentence)
		}
	}

	var vmWarnings []string
	if checkBlackwell {
		switch hwVal {
		case "2":
			if hostGuardExplicitOff {
				vmWarnings = append(vmWarnings, fmt.Sprintf("Windows VM %s has HwSchMode=2 (HAGS on) while host nvidia.gs_gb20x_gfxp_wfi=0; enable gs_gb20x_gfxp_wfi=1 on the host or set HwSchMode=1 in the guest", vmID))
			} else if !hostGuardActive && moduleLoaded(h, "nvidia") {
				vmWarnings = append(vmWarnings, fmt.Sprintf("Windows VM %s has HwSchMode=2 (HAGS on) without host gs_gb20x_gfxp_wfi=1 active; upgrade/rebuild the host driver to 0.6.1+ or set HwSchMode=1 in the guest", vmID))
			}
		case "1":
			// Accepted cleanly (HAGS off is safe on both 0.6.0 and 0.6.1+ hosts, standard and MIG).
		default:
			vmWarnings = append(vmWarnings, fmt.Sprintf("Windows VM %s has HwSchMode=%s (expected 2 with host gs_gb20x_gfxp_wfi=1 active, or 1) on Blackwell; run install.cmd and restart Windows", vmID, hwVal))
		}
		if byVal != "1" {
			vmWarnings = append(vmWarnings, fmt.Sprintf("Windows VM %s does not have RmDisableVgpuHwsBypass=1 (CUDA error 999 risk); run install.cmd and restart Windows", vmID))
		}
	}
	return vmWarnings
}

func readHostGB20xGFXPWFIState(h sys.Host) (active bool, explicitOff bool) {
	val, err := sys.ReadTrimmed(h, h.SysfsPath("module", "nvidia", "parameters", "gs_gb20x_gfxp_wfi"))
	if err != nil || val == "" {
		return false, false
	}
	if val == "0" || strings.EqualFold(val, "N") || strings.EqualFold(val, "false") {
		return false, true
	}
	return true, false
}

func formatWindowsValueState(actual, expected string, managed bool) string {
	if !managed {
		return "not managed"
	}
	if actual == expected {
		return "set by the tools, previous value saved"
	}
	return "changed since install, previous value saved"
}

func parseSimpleKV(s string) map[string]string {
	m := make(map[string]string)
	for _, raw := range strings.Split(s, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if k, v, ok := strings.Cut(line, "="); ok {
			m[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return m
}

// --- Shared internal helpers across package status ---

func rootRel(h sys.Host, absPath string) string {
	trimmed := strings.TrimPrefix(absPath, "/")
	if trimmed == "" {
		return h.RootPath()
	}
	return h.RootPath(trimmed)
}

func pathExists(h sys.Host, p string) bool {
	_, err := h.Lstat(p)
	return err == nil
}

func hasKernelSkip(h sys.Host) bool {
	cmdline, err := h.Cmdline()
	if err != nil {
		return false
	}
	for _, tok := range strings.Fields(cmdline) {
		if tok == "geforce_sriov.skip" || strings.HasPrefix(tok, "geforce_sriov.skip=") {
			return true
		}
	}
	return false
}

func moduleLoaded(h sys.Host, name string) bool {
	_, err := h.Stat(h.SysfsPath("module", name))
	return err == nil
}

func readGSPState(h sys.Host) (loaded bool, gspOff bool, raw string) {
	if data, err := h.ReadFile(h.ProcPath("driver", "nvidia", "params")); err == nil {
		loaded = true
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "EnableGpuFirmware:") {
				val := strings.TrimSpace(strings.TrimPrefix(line, "EnableGpuFirmware:"))
				return true, val == "0", val
			}
		}
	}
	if val, err := sys.ReadTrimmed(h, h.SysfsPath("module", "nvidia", "parameters", "NVreg_EnableGpuFirmware")); err == nil && val != "" {
		return true, val == "0", val
	}
	loaded = moduleLoaded(h, "nvidia")
	if driver.HasGPUGSPDisabled(h) {
		return loaded, true, "0"
	}
	return loaded, false, ""
}

func readVFRuntimeStatus(h sys.Host, vf devices.BDF) string {
	v, err := sys.ReadTrimmed(h, h.SysfsPath("bus", "pci", "devices", vf.String(), "power", "runtime_status"))
	if err != nil {
		return ""
	}
	return v
}

func resolveConfigPath(h sys.Host, override string) string {
	if override != "" {
		return override
	}
	if env := h.Getenv(config.EnvConfigPath); env != "" {
		return env
	}
	return rootRel(h, config.DefaultConfigPath)
}

func loadConfig(h sys.Host, override string) (cfg config.Config, exists bool, warns []string, err error) {
	p := resolveConfigPath(h, override)
	data, rerr := h.ReadFile(p)
	if rerr != nil {
		return config.Default(), false, nil, nil
	}
	res, perr := config.Parse(data)
	if perr != nil {
		return config.Default(), true, nil, fmt.Errorf("%s: %w", p, perr)
	}
	bootBDFs := make(map[devices.BDF]bool)
	for _, pf := range res.Config.BDFs {
		if card := activate.InspectCard(h, pf); card.Present && card.BootVGA {
			bootBDFs[pf] = true
		}
	}
	if verr := res.Config.ValidateForHost(bootBDFs); verr != nil {
		return res.Config, true, res.Warnings, fmt.Errorf("%s: %w", p, verr)
	}
	return res.Config, true, res.Warnings, nil
}

func loadBuildRecord(h sys.Host, kver string) (config.BuildRecord, bool) {
	if kver != "" && kver != "unknown" {
		if data, err := h.ReadFile(rootRel(h, config.DriverBuildPathForKernel(kver))); err == nil {
			if rec, err := config.ParseBuildRecord(data); err == nil {
				return rec, true
			}
		}
	}
	if data, err := h.ReadFile(rootRel(h, config.DriverBuildPath)); err == nil {
		if rec, err := config.ParseBuildRecord(data); err == nil {
			return rec, true
		}
	}
	return config.BuildRecord{}, false
}

func detectDriverVersion(h sys.Host, rec config.BuildRecord, hasRec bool) string {
	if v, err := sys.ReadTrimmed(h, h.SysfsPath("module", "nvidia", "version")); err == nil && v != "" {
		return v
	}
	if hasRec && rec.DriverVersion != "" {
		return rec.DriverVersion
	}
	if v, err := driver.DetectInstalledDriverVersion(h); err == nil {
		return v
	}
	return ""
}

func detectModuleDrift(h sys.Host, kver string, rec config.BuildRecord, hasRec bool) (bool, string) {
	if !hasRec || kver == "" || kver == "unknown" {
		return false, ""
	}
	if rec.Kernel != "" && rec.Kernel != kver {
		return true, fmt.Sprintf("driver-build record is for kernel %s, but running kernel is %s (run 'sudo geforce-sriov rebuild')", rec.Kernel, kver)
	}
	if rec.ModuleSHA256 == "" {
		return false, ""
	}
	modPath, _ := driver.FindInstalledModule(h, kver, "nvidia")
	if modPath == "" {
		return true, fmt.Sprintf("nvidia kernel module is missing for kernel %s (run 'sudo geforce-sriov rebuild')", kver)
	}
	gotSHA, err := sys.FileSHA256(h, modPath)
	if err != nil {
		return true, fmt.Sprintf("cannot read %s to verify build digest: %v", modPath, err)
	}
	if gotSHA != rec.ModuleSHA256 {
		return true, fmt.Sprintf("installed %s SHA-256 differs from recorded build (may have been overwritten by dkms autoinstall; run 'sudo geforce-sriov rebuild')", modPath)
	}
	return false, ""
}

func sameBootPrepareAttempt(h sys.Host) (bool, string) {
	data, err := h.ReadFile(rootRel(h, config.PrepareAttemptPath))
	if err != nil {
		return false, ""
	}
	rec := config.ParsePrepareAttempt(data)
	curBoot, bootErr := h.BootID()
	if bootErr == nil && rec.BootID != "" && rec.BootID != curBoot {
		return false, ""
	}
	reason := rec.Reason
	if reason == "" {
		reason = "interrupted PCI rescan"
	}
	return true, reason
}

type failedHook struct {
	kernel string
	reason string
}

func listFailedKernelHooks(h sys.Host) []failedHook {
	dir := rootRel(h, filepath.Join(config.StateDir, "kernel-hook-failed"))
	entries, err := h.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []failedHook
	for _, de := range entries {
		if de.IsDir() || strings.HasPrefix(de.Name(), ".") {
			continue
		}
		reason, _ := sys.ReadTrimmed(h, filepath.Join(dir, de.Name()))
		out = append(out, failedHook{kernel: de.Name(), reason: reason})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].kernel < out[j].kernel })
	return out
}

func listEnabledPVESRIOVUnits(ctx context.Context, h sys.Host) []string {
	etcSys := rootRel(h, "/etc/systemd/system/multi-user.target.wants")
	entries, err := h.ReadDir(etcSys)
	if err != nil {
		return nil
	}
	var found []string
	for _, de := range entries {
		if strings.HasPrefix(de.Name(), "pve-nvidia-sriov@") && strings.HasSuffix(de.Name(), ".service") {
			found = append(found, de.Name())
		}
	}
	sort.Strings(found)
	_ = ctx
	return found
}

func collectStatusCards(h sys.Host, cfg config.Config, filterBDF *devices.BDF) []activate.CardInfo {
	if filterBDF != nil {
		return []activate.CardInfo{activate.InspectCard(h, *filterBDF)}
	}
	byBDF := make(map[devices.BDF]activate.CardInfo)
	for _, c := range activate.ScanNVIDIAGPUs(h) {
		byBDF[c.BDF] = c
	}
	for _, bdf := range cfg.BDFs {
		if _, ok := byBDF[bdf]; !ok {
			byBDF[bdf] = activate.InspectCard(h, bdf)
		}
	}
	out := make([]activate.CardInfo, 0, len(byBDF))
	for _, c := range byBDF {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].BDF.Compare(out[j].BDF) < 0 })
	return out
}

func selectedCardsOnly(cfg config.Config, cards []activate.CardInfo) []activate.CardInfo {
	var out []activate.CardInfo
	for _, c := range cards {
		if cfg.HasCard(c.BDF) {
			out = append(out, c)
		}
	}
	return out
}

// isVGPUDaemonHealthy returns true if unit is active, or (for Type=oneshot units
// such as nvidia-vgpud.service without RemainAfterExit=yes) if it has run since
// boot and exited cleanly (Result=success, ExecMainStatus=0).
func isVGPUDaemonHealthy(ctx context.Context, h sys.Host, unit string) bool {
	if active, _ := h.IsUnitActive(ctx, unit); active {
		return true
	}
	res, err := h.Run(ctx, "systemctl", "show",
		"-p", "ActiveState,SubState,Type,Result,ExecMainStatus,ExecMainStartTimestampMonotonic",
		unit)
	if err != nil || res.ExitCode != 0 {
		return false
	}
	props := make(map[string]string)
	for _, raw := range strings.Split(res.Stdout, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(raw), "=")
		if ok {
			props[k] = v
		}
	}
	if props["ActiveState"] == "active" {
		return true
	}
	return props["Type"] == "oneshot" &&
		props["Result"] == "success" &&
		props["ExecMainStatus"] == "0" &&
		props["ExecMainStartTimestampMonotonic"] != "" &&
		props["ExecMainStartTimestampMonotonic"] != "0"
}

func formatStateFeatureBadges(cfg config.Config, selectedCount int, ampereAdaBDFs []devices.BDF, hasBlackwell bool, tensorState map[devices.BDF]string) string {
	var feats []string
	if cfg.P2PEnabled() && (selectedCount >= 2 || cfg.P2PMode() == config.P2PCross) {
		feats = append(feats, fmt.Sprintf("P2P=%s", cfg.P2PMode()))
	}
	if vb := summarizeVFBAR1Badge(cfg); vb != "" {
		feats = append(feats, "VF-BAR1="+vb)
	}
	if cfg.LiveMigration {
		feats = append(feats, "LiveMig=on")
	}
	if cfg.DCUnlocks {
		feats = append(feats, "DC=on")
	}
	if cfg.TensorFP32 && len(ampereAdaBDFs) > 0 {
		if badge := summarizeTensorFP32Badge(ampereAdaBDFs, tensorState); badge != "" {
			feats = append(feats, "Tensor-FP32="+badge)
		}
	}
	if cfg.BlackwellMIG && hasBlackwell {
		feats = append(feats, "MIG=on")
	}
	return strings.Join(feats, ", ")
}

func readTensorFP32State(h sys.Host) map[devices.BDF]string {
	data, err := h.ReadFile(rootRel(h, tensorFP32StatePath))
	if err != nil || len(data) == 0 {
		return nil
	}
	out := make(map[devices.BDF]string)
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		bdf, err := devices.ParsePF(strings.TrimSpace(k))
		if err != nil {
			continue
		}
		out[bdf] = strings.TrimSpace(v)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func formatTensorFP32GPUDetail(raw string) string {
	st := strings.TrimSpace(raw)
	switch {
	case st == "active":
		return "active (2x FP32-acc unlocked)"
	case st == "skipped":
		return "skipped"
	case strings.HasPrefix(st, "skipped:"):
		reason := strings.TrimSpace(strings.TrimPrefix(st, "skipped:"))
		if reason == "" {
			return "skipped"
		}
		return fmt.Sprintf("skipped (%s)", reason)
	default:
		return "configured (pending activation)"
	}
}

func summarizeTensorFP32Badge(bdfs []devices.BDF, tensorState map[devices.BDF]string) string {
	if len(bdfs) == 0 {
		return ""
	}
	var activeCount, skippedCount, pendingCount int
	for _, bdf := range bdfs {
		st := strings.TrimSpace(tensorState[bdf])
		switch {
		case st == "active":
			activeCount++
		case st == "skipped" || strings.HasPrefix(st, "skipped:"):
			skippedCount++
		default:
			pendingCount++
		}
	}
	switch {
	case activeCount == len(bdfs):
		return "active"
	case skippedCount == len(bdfs):
		return "skipped"
	case pendingCount == len(bdfs):
		return "pending"
	case activeCount > 0:
		return "partial"
	case skippedCount > 0:
		return "skipped"
	default:
		return "pending"
	}
}

func formatByteSize(b uint64) string {
	const (
		mib = uint64(1) << 20
		gib = uint64(1) << 30
	)
	if b >= gib && b%gib == 0 {
		return fmt.Sprintf("%d GiB", b/gib)
	}
	if b >= mib && b%mib == 0 {
		return fmt.Sprintf("%d MiB", b/mib)
	}
	if b >= gib {
		return fmt.Sprintf("%.1f GiB", float64(b)/float64(gib))
	}
	return fmt.Sprintf("%d MiB", b/mib)
}

func summarizeVFBAR1Badge(cfg config.Config) string {
	if len(cfg.BDFs) == 0 {
		if norm, _, err := config.NormalizeVFBAR1(cfg.VFBAR1); err == nil && norm != config.VFBAR1Off {
			return norm
		}
		return ""
	}
	anyEnabled := false
	first := ""
	mixed := false
	for _, bdf := range cfg.BDFs {
		v := cfg.VFBAR1For(bdf)
		if v != config.VFBAR1Off {
			anyEnabled = true
		}
		if first == "" {
			first = v
		} else if v != first {
			mixed = true
		}
	}
	if !anyEnabled {
		return ""
	}
	if mixed {
		return "custom"
	}
	return first
}

// readModuleHWTotalVFs reads /sys/module/geforce_sriov/parameters/hw_totalvfs
// directly (format: "bdf=N,bdf2=M") and returns the parsed per-PF map.
func readModuleHWTotalVFs(h sys.Host) map[devices.BDF]int {
	raw, err := sys.ReadTrimmed(h, h.SysfsPath("module", "geforce_sriov", "parameters", "hw_totalvfs"))
	if err != nil || raw == "" {
		return nil
	}
	out := make(map[devices.BDF]int)
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		lhs, rhs, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		bdf, err := devices.ParsePF(strings.TrimSpace(lhs))
		if err != nil {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(rhs))
		if err != nil || n < 0 {
			continue
		}
		out[bdf] = n
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func readLiveMigrationSupport(ctx context.Context, h sys.Host, pf devices.BDF) (string, bool) {
	res, err := h.Run(ctx, "nvidia-smi", "vgpu", "-i", pf.String(), "-m")
	if err != nil || res.ExitCode != 0 {
		return "", false
	}
	for _, raw := range strings.Split(res.Stdout, "\n") {
		line := strings.TrimSpace(raw)
		if !strings.Contains(strings.ToLower(line), "migration") {
			continue
		}
		if _, rhs, ok := strings.Cut(line, ":"); ok {
			if v := strings.TrimSpace(rhs); v != "" {
				return v, true
			}
		}
	}
	return "", false
}

// readLiveHeterogeneousMode queries the GPU's live mixed-size mode via
// `nvidia-smi -q -i <bdf>` FIRST (parsing `vGPU Heterogeneous Mode` and
// `Heterogeneous Time-Slice Sizes`), falling back to
// `nvidia-smi vgpu -i <bdf> -ghm` only when `-q` contains neither field.
// On non-MIG GPUs under R620, `-ghm` prints "No MIG-supported devices found.",
// which is ignored cleanly.
func readLiveHeterogeneousMode(ctx context.Context, h sys.Host, pf devices.BDF) (string, bool) {
	qCap := ""
	if res, err := h.Run(ctx, "nvidia-smi", "-q", "-i", pf.String()); err == nil && res.ExitCode == 0 {
		mode, capVal := parseHeterogeneousFields(res.Stdout)
		if strings.EqualFold(mode, "Enabled") {
			return mode, true
		}
		if strings.Contains(strings.ToLower(capVal), "not supported") {
			return "Not Supported", true
		}
		if mode != "" {
			return mode, true
		}
		qCap = capVal
	}

	if res, err := h.Run(ctx, "nvidia-smi", "vgpu", "-i", pf.String(), "-ghm"); err == nil && res.ExitCode == 0 {
		if !strings.Contains(strings.ToLower(res.Stdout), "no mig-supported devices") {
			mode, capVal := parseHeterogeneousFields(res.Stdout)
			if strings.EqualFold(mode, "Enabled") {
				return mode, true
			}
			if strings.Contains(strings.ToLower(capVal), "not supported") {
				return "Not Supported", true
			}
			if mode != "" {
				return mode, true
			}
			if capVal != "" {
				return capVal, true
			}
		}
	}

	if qCap != "" {
		return qCap, true
	}
	return "", false
}

func parseHeterogeneousFields(out string) (mode string, capability string) {
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(raw)
		lower := strings.ToLower(line)
		if !strings.Contains(lower, "heterogeneous") {
			continue
		}
		key, rhs, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		val := strings.TrimSpace(rhs)
		if val == "" {
			continue
		}
		keyLower := strings.ToLower(strings.TrimSpace(key))
		switch {
		case strings.Contains(keyLower, "time-slice") || strings.Contains(keyLower, "timeslice"):
			capability = val
		case strings.Contains(keyLower, "mode"):
			mode = val
		}
	}
	return mode, capability
}

func readLiveMIGMode(ctx context.Context, h sys.Host, pf devices.BDF) (string, bool) {
	res, err := h.Run(ctx, "nvidia-smi", "--query-gpu=mig.mode.current", "--format=csv,noheader", "-i", pf.String())
	if err != nil || res.ExitCode != 0 {
		return "", false
	}
	for _, raw := range strings.Split(res.Stdout, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		low := strings.ToLower(line)
		if strings.HasPrefix(low, "failed") || strings.HasPrefix(low, "unable") || strings.Contains(low, "nvidia-smi has failed") {
			return "", false
		}
		return line, true
	}
	return "", false
}

func describeHostState(skipBoot, attemptActive, activating, lpLoaded, lpNeeded, vgpudActive, mgrActive, hasCfg bool) string {
	switch {
	case skipBoot:
		return "skipped (geforce_sriov.skip on kernel command line)"
	case attemptActive:
		return "blocked (prepare-attempt lock from this boot)"
	case activating:
		return "activating"
	case !hasCfg:
		return "unconfigured"
	}
	var parts []string
	switch {
	case lpLoaded:
		parts = append(parts, "PCI helper loaded")
	case !lpNeeded:
		parts = append(parts, "PCI helper not needed")
	default:
		parts = append(parts, "PCI helper not loaded")
	}
	if vgpudActive && mgrActive {
		parts = append(parts, "vGPU daemons active")
	} else if vgpudActive || mgrActive {
		parts = append(parts, "vGPU daemons partial")
	} else {
		parts = append(parts, "vGPU daemons stopped")
	}
	return strings.Join(parts, ", ")
}

func firstNonEmptyLine(s string) string {
	for _, raw := range strings.Split(s, "\n") {
		line := strings.TrimSpace(raw)
		if line != "" && !strings.HasPrefix(line, "#") {
			return line
		}
	}
	return "empty"
}

// reorderFlags moves flags before positional arguments so standard Go flag.FlagSet
// accepts flags in any position (e.g. `status --verbose` or `check --daemon-ready`).
func reorderFlags(args []string, takesValue map[string]bool) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flags = append(flags, a)
			if !strings.Contains(a, "=") && takesValue[a] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		pos = append(pos, a)
	}
	return append(flags, pos...)
}
