package setup

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/bundle"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

// HostSnapshot captures live host hardware, hypervisor, and installation state.
type HostSnapshot struct {
	Cards              []activate.CardInfo
	CardsByBDF         map[devices.BDF]activate.CardInfo
	CardFBTotalMiB     map[devices.BDF]int
	Hypervisor         vm.HypervisorKind
	HypervisorName     string
	KernelRelease      string
	ExistingConfig     bool
	ExistingCfgRaw     []byte
	ExistingCfg        config.Config
	ConfigWarnings     []string
	InstalledDriver    string
	ExistingBuild      *config.BuildRecord
	Discovered         []*bundle.Bundle
	PVESRIOVUnits      []string
	ProxmoxISOStorages []string
	RollingHeaderTip   string
}

// SetupPlan holds the validated target configuration and driver inputs for apply.
type SetupPlan struct {
	Config           config.Config
	BundlePath       string
	Bundle           *bundle.Bundle
	NVKMSSource      string
	Download         bool
	SkipDriver       bool
	DryRun           bool
	Force            bool
	AcceptLicense    bool
	StopDM           bool
	Yes              bool
	P2PExplicit      bool
	NeedsHostInstall bool
	InstalledHost    bool
	Warnings         []string
}

func detectHost(ctx context.Context, h sys.Host, flags Flags) HostSnapshot {
	snap := HostSnapshot{
		CardsByBDF:     make(map[devices.BDF]activate.CardInfo),
		CardFBTotalMiB: make(map[devices.BDF]int),
	}

	snap.KernelRelease, _ = h.KernelRelease()
	snap.Cards = activate.ScanNVIDIAGPUs(h)
	for _, c := range snap.Cards {
		snap.CardsByBDF[c.BDF] = c
	}

	// Best-effort VRAM sizing (live nvidia-smi, then persisted type-table record)
	// for BAR1 <= VRAM static-BAR1 reservation math when P2P is enabled.
	if ttData, err := h.ReadFile(hostPath(h, config.TypeTableRecordPath)); err == nil {
		if ttRec, err := config.ParseTypeTableRecord(ttData); err == nil {
			for bdf, gib := range ttRec.CardMemoryGiB {
				if gib > 0 {
					snap.CardFBTotalMiB[bdf] = gib * 1024
				}
			}
		}
	}
	if len(snap.Cards) > 0 {
		if res, err := h.Run(ctx, "nvidia-smi", "--query-gpu=pci.bus_id,memory.total", "--format=csv,noheader,nounits"); err == nil && res.ExitCode == 0 {
			for bdf, mib := range driver.ParseNvidiaSMIMemory(res.Stdout) {
				if mib > 0 {
					snap.CardFBTotalMiB[bdf] = mib
				}
			}
		}
	}

	if backend, err := vm.DetectBackend(h, ""); err == nil {
		snap.Hypervisor = backend.Kind()
		snap.HypervisorName = backend.Name()
	} else {
		snap.Hypervisor = vm.HypervisorGenericKVM
		snap.HypervisorName = "Generic KVM"
	}

	cfgPath := hostPath(h, config.DefaultConfigPath)
	if raw, err := h.ReadFile(cfgPath); err == nil {
		snap.ExistingConfig = true
		snap.ExistingCfgRaw = raw
		if parsed, perr := config.Parse(raw); perr == nil {
			snap.ExistingCfg = parsed.Config
			snap.ConfigWarnings = append(snap.ConfigWarnings, parsed.Warnings...)
		} else {
			snap.ExistingCfg = config.Default()
			snap.ConfigWarnings = append(snap.ConfigWarnings,
				fmt.Sprintf("existing %s has a syntax error (%v); setup will back it up to .bak and write a clean config", config.DefaultConfigPath, perr))
		}
	} else {
		snap.ExistingCfg = config.Default()
	}

	if ver, err := driver.DetectInstalledDriverVersion(h); err == nil {
		snap.InstalledDriver = ver
	}

	if bdata, err := h.ReadFile(hostPath(h, config.DriverBuildPath)); err == nil {
		if rec, rerr := config.ParseBuildRecord(bdata); rerr == nil {
			snap.ExistingBuild = &rec
		}
	}

	if !flags.SkipDriver && flags.VGPUBundle == "" {
		found, _ := bundle.DiscoverBundles(h)
		snap.Discovered = found
	}

	if snap.Hypervisor == vm.HypervisorProxmox {
		snap.PVESRIOVUnits = detectPVENvidiaSRIOVUnits(ctx, h, snap.Cards)
		snap.ProxmoxISOStorages = vm.ListProxmoxISOStorages(ctx, h)
	}

	snap.RollingHeaderTip = checkRollingHeadersMeta(ctx, h, snap.Hypervisor, snap.KernelRelease)

	return snap
}

// checkRollingHeadersMeta checks whether the host distro's rolling kernel headers
// meta-package is installed so future kernel upgrades keep building modules cleanly.
func checkRollingHeadersMeta(ctx context.Context, h sys.Host, hv vm.HypervisorKind, kernelRel string) string {
	type distroMeta struct {
		pkg        string
		installCmd string
		tool       string
		checkArgs  []string
		wantSubstr string
	}

	osID := ""
	if b, err := h.ReadFile(hostPath(h, "/etc/os-release")); err == nil {
		for _, raw := range strings.Split(string(b), "\n") {
			line := strings.TrimSpace(raw)
			if k, v, ok := strings.Cut(line, "="); ok && k == "ID" {
				osID = strings.ToLower(strings.Trim(strings.TrimSpace(v), `"'`))
				break
			}
		}
	}

	isPVE := hv == vm.HypervisorProxmox || strings.Contains(kernelRel, "-pve")
	if !isPVE {
		if _, err := h.Stat(hostPath(h, "/etc/pve")); err == nil {
			isPVE = true
		}
	}

	var target distroMeta
	switch {
	case isPVE:
		target = distroMeta{
			pkg:        "proxmox-default-headers",
			installCmd: "apt install proxmox-default-headers",
			tool:       "dpkg-query",
			checkArgs:  []string{"-W", "-f=${Status}", "proxmox-default-headers"},
			wantSubstr: "install ok installed",
		}
	case osID == "ubuntu":
		target = distroMeta{
			pkg:        "linux-headers-generic",
			installCmd: "apt install linux-headers-generic",
			tool:       "dpkg-query",
			checkArgs:  []string{"-W", "-f=${Status}", "linux-headers-generic"},
			wantSubstr: "install ok installed",
		}
	case osID == "debian":
		target = distroMeta{
			pkg:        "linux-headers-amd64",
			installCmd: "apt install linux-headers-amd64",
			tool:       "dpkg-query",
			checkArgs:  []string{"-W", "-f=${Status}", "linux-headers-amd64"},
			wantSubstr: "install ok installed",
		}
	case osID == "fedora":
		target = distroMeta{
			pkg:        "kernel-devel",
			installCmd: "dnf install kernel-devel",
			tool:       "rpm",
			checkArgs:  []string{"-q", "kernel-devel"},
		}
	case osID == "arch":
		target = distroMeta{
			pkg:        "linux-headers",
			installCmd: "pacman -S linux-headers",
			tool:       "pacman",
			checkArgs:  []string{"-Q", "linux-headers"},
		}
	default:
		if _, err := h.Stat(hostPath(h, "/etc/debian_version")); err == nil {
			target = distroMeta{
				pkg:        "linux-headers-amd64",
				installCmd: "apt install linux-headers-amd64",
				tool:       "dpkg-query",
				checkArgs:  []string{"-W", "-f=${Status}", "linux-headers-amd64"},
				wantSubstr: "install ok installed",
			}
		} else {
			return ""
		}
	}

	if _, err := h.LookPath(target.tool); err != nil {
		return ""
	}

	res, err := h.Run(ctx, target.tool, target.checkArgs...)
	installed := err == nil && res.ExitCode == 0
	if installed && target.wantSubstr != "" {
		installed = strings.Contains(res.Stdout, target.wantSubstr)
	}
	if installed {
		return ""
	}
	return fmt.Sprintf("Tip: install %s (%s) so future kernel updates keep matching headers.", target.pkg, target.installCmd)
}

func detectPVENvidiaSRIOVUnits(ctx context.Context, h sys.Host, cards []activate.CardInfo) []string {
	seen := make(map[string]bool)
	var enabled []string

	check := func(unit string) {
		if seen[unit] {
			return
		}
		if ok, err := h.IsUnitEnabled(ctx, unit); err == nil && ok {
			seen[unit] = true
			enabled = append(enabled, unit)
		}
	}

	for _, c := range cards {
		check("pve-nvidia-sriov@" + c.BDF.String() + ".service")
	}

	wantsDir := hostPath(h, "/etc/systemd/system/multi-user.target.wants")
	if entries, err := h.ReadDir(wantsDir); err == nil {
		for _, de := range entries {
			name := de.Name()
			if strings.HasPrefix(name, "pve-nvidia-sriov@") && strings.HasSuffix(name, ".service") {
				if !seen[name] {
					seen[name] = true
					enabled = append(enabled, name)
				}
			}
		}
	}
	return enabled
}

func buildInitialPlan(h sys.Host, snap HostSnapshot, flags Flags) (*SetupPlan, error) {
	cfg := cloneConfig(snap.ExistingCfg)
	if !snap.ExistingConfig {
		cfg = config.Default()
	}

	plan := &SetupPlan{
		Config:        cfg,
		BundlePath:    flags.VGPUBundle,
		NVKMSSource:   flags.NVKMSSource,
		Download:      true,
		SkipDriver:    flags.SkipDriver,
		DryRun:        flags.DryRun,
		Force:         flags.Force,
		AcceptLicense: flags.AcceptLicense,
		StopDM:        flags.StopDM,
		Yes:           flags.Yes,
		P2PExplicit:   flags.P2PSet,
		InstalledHost: snap.ExistingConfig || snap.ExistingBuild != nil,
	}
	if flags.Download != nil {
		plan.Download = *flags.Download
	}

	// Select GPUs.
	if flags.DevicesSet {
		for _, bdf := range flags.Devices {
			if _, ok := snap.CardsByBDF[bdf]; !ok {
				// Also probe directly in case of non-standard class or non-NVIDIA device.
				ci := activate.InspectCard(h, bdf)
				if !ci.Present {
					return nil, fmt.Errorf("GPU %s was not found in sysfs", bdf)
				}
				if ci.Vendor != devices.VendorNVIDIA {
					return nil, fmt.Errorf("device %s (vendor 0x%04x) is not an NVIDIA GPU", bdf, ci.Vendor)
				}
				if ci.IsVF {
					return nil, fmt.Errorf("device %s is a virtual function (VF); pass the physical GPU address instead", bdf)
				}
			}
		}
		plan.Config.BDFs = append([]devices.BDF(nil), flags.Devices...)
	} else if len(plan.Config.BDFs) == 0 {
		for _, c := range snap.Cards {
			plan.Config.BDFs = append(plan.Config.BDFs, c.BDF)
		}
	}

	// Default VF count per card on fresh installs: 4 (clamped to hardware max when < 4).
	if !snap.ExistingConfig && flags.VFsGlobal == 0 {
		for _, bdf := range plan.Config.BDFs {
			if c, ok := snap.CardsByBDF[bdf]; ok {
				mp := devices.PlanMechs(c.CardCaps(), devices.DefaultVFs, plan.Config.ForceFor(bdf))
				if mp.MaxVFs > 0 && mp.MaxVFs < devices.DefaultVFs {
					plan.Config.VFsPerCard[bdf] = mp.MaxVFs
				}
			}
		}
	}

	// Apply CLI flag overrides onto plan.Config.
	if flags.VFsGlobal > 0 {
		plan.Config.VFs = flags.VFsGlobal
	}
	for bdf, n := range flags.VFsPerCard {
		plan.Config.VFsPerCard[bdf] = n
	}

	if flags.TypeClear {
		plan.Config.Type = 0
	} else if flags.TypeGlobal > 0 {
		plan.Config.Type = flags.TypeGlobal
	}
	for bdf, id := range flags.TypePerCard {
		if id == 0 {
			delete(plan.Config.TypePerCard, bdf)
		} else {
			plan.Config.TypePerCard[bdf] = id
			delete(plan.Config.VFTypesPerCard, bdf)
		}
	}

	for bdf, ids := range flags.VFTypesPerCard {
		if len(ids) == 0 {
			delete(plan.Config.VFTypesPerCard, bdf)
		} else {
			cp := append([]int(nil), ids...)
			plan.Config.VFTypesPerCard[bdf] = cp
			plan.Config.VFsPerCard[bdf] = len(cp)
			delete(plan.Config.TypePerCard, bdf)
		}
	}

	if flags.SchedGlobal != "" {
		plan.Config.Scheduler = flags.SchedGlobal
		for _, bdf := range plan.Config.BDFs {
			delete(plan.Config.SchedulerPerCard, bdf)
		}
	}
	for bdf, pol := range flags.SchedPerCard {
		if pol == "" {
			delete(plan.Config.SchedulerPerCard, bdf)
		} else {
			plan.Config.SchedulerPerCard[bdf] = pol
		}
	}

	// UX-D3: bare --fps-cap=default|off applies to all selected GPUs.
	if flags.FRLGlobal != "" {
		plan.Config.FRL = flags.FRLGlobal
		for _, bdf := range plan.Config.BDFs {
			delete(plan.Config.FRLPerCard, bdf)
		}
	}
	for bdf, mode := range flags.FRLPerCard {
		effGlobal := plan.Config.FRL
		if effGlobal == "" {
			effGlobal = config.FRLDefault
		}
		if mode == effGlobal {
			delete(plan.Config.FRLPerCard, bdf)
		} else {
			plan.Config.FRLPerCard[bdf] = mode
		}
	}

	for bdf, mask := range flags.ForceMechPerCard {
		if mask == 0 {
			delete(plan.Config.ForcePerCard, bdf)
		} else {
			plan.Config.ForcePerCard[bdf] = mask
		}
	}

	if flags.HostDisplay != nil {
		plan.Config.HostDisplay = *flags.HostDisplay
	}
	if flags.HostCUDA != nil {
		plan.Config.HostCUDA = *flags.HostCUDA
	}
	if flags.P2P != nil {
		plan.Config.P2P = *flags.P2P
	}
	if flags.ARISet {
		plan.Config.ARI = flags.ARI
	}

	// If any selected card requesting >4 VFs requires ARI (non-Pro Ampere/Ada or
	// cards without >4 native hardware VFs), refuse an explicit --ari off and
	// auto-enable ari=on with a notice when ari=off was only inherited from an
	// existing config file.
	if !plan.Config.ARI {
		var needARICards []string
		for _, bdf := range plan.Config.BDFs {
			wantVFs := plan.Config.VFsFor(bdf)
			if wantVFs <= devices.VFsCeilingHidden {
				continue
			}
			needsARI := true
			if c, ok := snap.CardsByBDF[bdf]; ok {
				if !c.Device.Generation.HiddenCaps() || c.TotalVFs > devices.VFsCeilingHidden || int(c.Device.TotalVFs) > devices.VFsCeilingHidden {
					needsARI = false
				}
			}
			if needsARI {
				needARICards = append(needARICards, fmt.Sprintf("%s (%d VFs)", bdf, wantVFs))
			}
		}
		if len(needARICards) > 0 {
			if flags.ARISet && !flags.ARI {
				return nil, fmt.Errorf("--ari off cannot be combined with >4 VFs on %s; re-run with --ari on or request 4 VFs or fewer", strings.Join(needARICards, ", "))
			}
			plan.Config.ARI = true
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("existing config had ari=off; automatically enabling ari=on because %s requests more than 4 VFs", strings.Join(needARICards, ", ")))
		}
	}
	if flags.VFBAR1 != "" {
		plan.Config.VFBAR1 = flags.VFBAR1
		for _, bdf := range plan.Config.BDFs {
			delete(plan.Config.VFBAR1PerCard, bdf)
		}
	}
	for bdf, vb := range flags.VFBAR1PerCard {
		if vb == "" {
			delete(plan.Config.VFBAR1PerCard, bdf)
			continue
		}
		effGlobal := plan.Config.VFBAR1
		if effGlobal == "" {
			effGlobal = config.VFBAR1Auto
		}
		if vb == effGlobal {
			delete(plan.Config.VFBAR1PerCard, bdf)
		} else {
			plan.Config.VFBAR1PerCard[bdf] = vb
		}
	}
	if flags.LiveMigrationSet {
		plan.Config.LiveMigration = flags.LiveMigration
	}
	if flags.DCUnlocksSet {
		plan.Config.DCUnlocks = flags.DCUnlocks
	}
	if flags.TensorFP32Set {
		plan.Config.TensorFP32 = flags.TensorFP32
	}
	if flags.MIGSet {
		plan.Config.BlackwellMIG = flags.MIG
	}
	if flags.OpenCSchedulerSet {
		plan.Config.OpenCScheduler = flags.OpenCScheduler
	}
	if flags.GuestTools != nil {
		plan.Config.GuestTools = *flags.GuestTools
	}
	if flags.Storage != "" {
		plan.Config.GuestToolsStorage = flags.Storage
	}

	// Auto-select discovered bundle if user didn't pass one and host driver isn't installed.
	if !plan.SkipDriver && plan.BundlePath == "" && len(snap.Discovered) > 0 {
		plan.Bundle = snap.Discovered[0]
		plan.BundlePath = snap.Discovered[0].Path
	}

	// Inspect explicitly specified bundle right away so errors fail fast and summary is accurate.
	// Allow --bundle alongside --skip-driver when guest-tools ISO is enabled so callers can
	// rebuild the combined guest-tools ISO without touching the host driver.
	if (!plan.SkipDriver || plan.Config.GuestTools) && plan.BundlePath != "" && plan.Bundle == nil {
		b, err := bundle.InspectWithHost(h, plan.BundlePath, bundle.OpenOptions{Force: plan.Force})
		if err != nil {
			return nil, err
		}
		plan.Bundle = b
		plan.BundlePath = b.Path
		plan.Warnings = append(plan.Warnings, b.Warnings...)
	}

	// Determine whether host driver installation from bundle is required.
	updateHostInstallNeed(snap, plan)

	// Warn for unlisted / inferred GPUs (D193).
	for _, bdf := range plan.Config.BDFs {
		if c, ok := snap.CardsByBDF[bdf]; ok && !c.Device.Listed {
			if msg := devices.UnlistedWarning(c.DeviceID); msg != "" {
				plan.Warnings = append(plan.Warnings, fmt.Sprintf("%s: %s", bdf, msg))
			}
		}
	}

	// Warn when host CUDA or host display is enabled on a GPU using equal-share or fixed-share,
	// when a selected boot display GPU has host display off,
	// when a mixed TU102-HAL host triggers vf-count clamping on another card asking > 4 VFs,
	// or when P2P prerequisites (2+ GPUs, ReBAR >= 1 GiB) are not met.
	syncSchedulerWarnings(snap, plan)
	syncBootDisplayOffWarnings(snap, plan)
	syncVFCountWarnings(snap, plan)
	syncP2PWarnings(snap, plan)

	if err := plan.Config.ValidateForHost(bootBDFsForSnapshot(snap)); err != nil {
		return nil, err
	}

	return plan, nil
}

func bootBDFsForSnapshot(snap HostSnapshot) map[devices.BDF]bool {
	boot := make(map[devices.BDF]bool)
	for _, c := range snap.Cards {
		if c.BootVGA {
			boot[c.BDF] = true
		}
	}
	return boot
}

const schedulerHostUseWarnMarker = "refuses host CUDA and host display contexts (error 401)"

func schedulerHostUseWarnings(cfg config.Config, cardsByBDF map[devices.BDF]activate.CardInfo) []string {
	if !cfg.HostCUDA && !cfg.KeepBootDisplay() {
		return nil
	}
	var warns []string
	for _, bdf := range cfg.BDFs {
		card := cardsByBDF[bdf]
		if !cfg.HostUseOn(bdf, card.BootVGA) {
			continue
		}
		pol := cfg.SchedulerFor(bdf)
		if pol == config.SchedEqualShare || pol == config.SchedFixedShare {
			warns = append(warns, fmt.Sprintf(
				"GPU %s uses %s scheduler; NVIDIA's host driver refuses host CUDA and host display contexts (error 401) under equal-share/fixed-share. Use --scheduler %s=best-effort on GPUs that run host CUDA or display.",
				bdf, pol, bdf))
		}
	}
	return warns
}

func syncSchedulerWarnings(snap HostSnapshot, plan *SetupPlan) {
	kept := plan.Warnings[:0]
	for _, w := range plan.Warnings {
		if !strings.Contains(w, schedulerHostUseWarnMarker) {
			kept = append(kept, w)
		}
	}
	plan.Warnings = append(kept, schedulerHostUseWarnings(plan.Config, snap.CardsByBDF)...)
}

const bootDisplayOffWarnMarker = "is the host boot display GPU, and host display is off"

func bootDisplayOffWarnings(cfg config.Config, cardsByBDF map[devices.BDF]activate.CardInfo) []string {
	if cfg.KeepBootDisplay() {
		return nil
	}
	var warns []string
	for _, bdf := range cfg.BDFs {
		card, ok := cardsByBDF[bdf]
		if !ok || !card.BootVGA {
			continue
		}
		warns = append(warns, fmt.Sprintf(
			"GPU %s %s; the local monitor will go blank after activation. Keep SSH or web UI access ready, or pass --host-display console or --host-display desktop.",
			bdf, bootDisplayOffWarnMarker))
	}
	return warns
}

func syncBootDisplayOffWarnings(snap HostSnapshot, plan *SetupPlan) {
	kept := plan.Warnings[:0]
	for _, w := range plan.Warnings {
		if !strings.Contains(w, bootDisplayOffWarnMarker) {
			kept = append(kept, w)
		}
	}
	plan.Warnings = append(kept, bootDisplayOffWarnings(plan.Config, snap.CardsByBDF)...)
}

func syncVFCountWarnings(snap HostSnapshot, plan *SetupPlan) {
	kept := plan.Warnings[:0]
	for _, w := range plan.Warnings {
		if !strings.Contains(w, driver.VFCountClampWarnMarker) {
			kept = append(kept, w)
		}
	}
	plan.Warnings = append(kept, driver.VFCountClampWarnings(toDriverCards(snap, plan.Config), plan.Config)...)
}

const p2pWarnMarker = "[p2p]"

func p2pSetupWarnings(cfg config.Config, cardsByBDF map[devices.BDF]activate.CardInfo, p2pExplicit bool) []string {
	if !cfg.P2PEnabled() {
		return nil
	}
	var warns []string
	if len(cfg.BDFs) < 2 {
		// Under D-DEFAULT-DC-WS, default p2p=on on a 1-GPU host is silent; only
		// warn if the user explicitly passed --p2p on or chose --p2p cross.
		if cfg.P2PMode() == config.P2POn && !p2pExplicit {
			return nil
		}
		warns = append(warns, fmt.Sprintf(
			"%s p2p=%s is enabled, but only %d GPU is selected; P2P requires at least 2 GPUs.",
			p2pWarnMarker, cfg.P2PMode(), len(cfg.BDFs)))
	}
	for _, bdf := range cfg.BDFs {
		card, ok := cardsByBDF[bdf]
		if !ok || !card.Present {
			continue
		}
		if card.BAR1Known && card.BAR1Size < (uint64(1)<<30) {
			warns = append(warns, fmt.Sprintf(
				"%s GPU %s has BAR1 %d MiB (< 1 GiB); enable Resizable BAR (ReBAR) and Above 4G Decoding in BIOS for Type 2 BAR1 P2P.",
				p2pWarnMarker, bdf, card.BAR1Size/(1024*1024)))
		}
	}
	return warns
}

func p2pACSNotes(cfg config.Config, cardsByBDF map[devices.BDF]activate.CardInfo, p2pExplicit bool) []string {
	if !p2pExplicit || !cfg.P2PEnabled() {
		return nil
	}
	var notes []string
	seenBridge := make(map[devices.BDF]bool)
	for _, bdf := range cfg.BDFs {
		card, ok := cardsByBDF[bdf]
		if !ok || !card.Present {
			continue
		}
		for _, acs := range card.ACSBridges {
			if seenBridge[acs.BDF] {
				continue
			}
			seenBridge[acs.BDF] = true
			notes = append(notes, fmt.Sprintf(
				"upstream PCIe bridge %s (for GPU %s) has ACS enabled (%s); Type-2 BAR1 P2P works via the root complex with ACS enabled; disabling ACS in BIOS is optional for direct switch routing.",
				acs.BDF, bdf, acs.RedirectFlags()))
		}
	}
	return notes
}

func syncP2PWarnings(snap HostSnapshot, plan *SetupPlan) {
	kept := plan.Warnings[:0]
	for _, w := range plan.Warnings {
		if !strings.Contains(w, p2pWarnMarker) {
			kept = append(kept, w)
		}
	}
	plan.Warnings = append(kept, p2pSetupWarnings(plan.Config, snap.CardsByBDF, plan.P2PExplicit)...)
}

func updateHostInstallNeed(snap HostSnapshot, plan *SetupPlan) {
	if plan.SkipDriver {
		plan.NeedsHostInstall = false
		return
	}
	if snap.InstalledDriver == "" {
		plan.NeedsHostInstall = true
		return
	}
	if plan.Bundle != nil && plan.Bundle.Host.Version != snap.InstalledDriver {
		plan.NeedsHostInstall = true
		return
	}
	plan.NeedsHostInstall = false
}

func cloneConfig(src config.Config) config.Config {
	out := src
	out.BDFs = append([]devices.BDF(nil), src.BDFs...)
	out.VFsPerCard = make(map[devices.BDF]int, len(src.VFsPerCard))
	for k, v := range src.VFsPerCard {
		out.VFsPerCard[k] = v
	}
	out.TypePerCard = make(map[devices.BDF]int, len(src.TypePerCard))
	for k, v := range src.TypePerCard {
		out.TypePerCard[k] = v
	}
	out.VFTypesPerCard = make(map[devices.BDF][]int, len(src.VFTypesPerCard))
	for k, v := range src.VFTypesPerCard {
		out.VFTypesPerCard[k] = append([]int(nil), v...)
	}
	out.SchedulerPerCard = make(map[devices.BDF]config.SchedulerPolicy, len(src.SchedulerPerCard))
	for k, v := range src.SchedulerPerCard {
		out.SchedulerPerCard[k] = v
	}
	out.FRLPerCard = make(map[devices.BDF]config.FRLMode, len(src.FRLPerCard))
	for k, v := range src.FRLPerCard {
		out.FRLPerCard[k] = v
	}
	out.VFBAR1PerCard = make(map[devices.BDF]string, len(src.VFBAR1PerCard))
	for k, v := range src.VFBAR1PerCard {
		out.VFBAR1PerCard[k] = v
	}
	out.ForcePerCard = make(map[devices.BDF]devices.MechMask, len(src.ForcePerCard))
	for k, v := range src.ForcePerCard {
		out.ForcePerCard[k] = v
	}
	return out
}

// printPlan displays ONE clean, scannable GPU table (UX11: no duplicate pre-table loop),
// compact host settings summary, tips/warnings, and the exact reproducible CLI command.
func printPlan(w io.Writer, snap HostSnapshot, plan *SetupPlan) {
	syncSchedulerWarnings(snap, plan)
	syncBootDisplayOffWarnings(snap, plan)
	syncVFCountWarnings(snap, plan)
	syncP2PWarnings(snap, plan)
	fmt.Fprintln(w, "Your GPUs:")
	if len(snap.Cards) == 0 {
		fmt.Fprintln(w, "  (no NVIDIA GPUs detected in sysfs)")
	} else {
		fmt.Fprintf(w, "  %-14s  %-24s  %-10s  %-6s  %-10s  %-12s  %-10s  %s\n",
			"Address", "Model", "Gen", "VFs", "Type", "Scheduler", "FRL cap", "Notes")
		for _, c := range snap.Cards {
			selected := plan.Config.HasCard(c.BDF)
			model := c.Device.Name
			if model == "" {
				model = fmt.Sprintf("NVIDIA 0x%04x", c.DeviceID)
			}
			gen := c.Device.Generation.String()

			vfsStr := "skip"
			typeStr := "-"
			schedStr := "-"
			frlStr := "-"
			if selected {
				vfsStr = strconv.Itoa(plan.Config.VFsFor(c.BDF))
				if vt := plan.Config.VFTypesFor(c.BDF); len(vt) > 0 {
					typeStr = fmt.Sprintf("mixed(%d)", len(vt))
				} else if tid := plan.Config.TypeFor(c.BDF); tid > 0 {
					typeStr = fmt.Sprintf("nvidia-%d", tid)
				} else {
					typeStr = "auto (Q)"
				}
				pol := plan.Config.SchedulerFor(c.BDF)
				schedStr = string(pol)
				if pol != config.SchedBestEffort {
					frlStr = "none"
				} else {
					frlStr = string(plan.Config.FRLFor(c.BDF))
				}
			}

			var notes []string
			if !selected {
				notes = append(notes, "not selected")
			}
			if c.BootVGA {
				notes = append(notes, "boot GPU")
			}
			if c.Device.Laptop {
				notes = append(notes, "laptop")
			}
			if !c.Device.Listed {
				notes = append(notes, "unlisted")
			}
			fmt.Fprintf(w, "  %-14s  %-24s  %-10s  %-6s  %-10s  %-12s  %-10s  %s\n",
				c.BDF.String(), truncate(model, 24), gen, vfsStr, typeStr, schedStr, frlStr, strings.Join(notes, ", "))
		}
	}

	fmt.Fprintln(w)
	fmt.Fprintf(w, "Hypervisor: %s\n", snap.HypervisorName)
	hd := plan.Config.HostDisplay
	if hd == "" {
		hd = config.HostDisplayOff
	}
	fmt.Fprintf(w, "Host GPU use: display=%s, CUDA=%s\n",
		hd, onOffWord(plan.Config.HostCUDA))
	hasBlackwell := false
	for _, c := range snap.Cards {
		if plan.Config.HasCard(c.BDF) && c.Device.Generation == devices.GenBlackwell {
			hasBlackwell = true
			break
		}
	}
	fmt.Fprintf(w, "Features: %s\n", formatFeaturesSummary(plan.Config, hasBlackwell))

	switch {
	case plan.SkipDriver:
		fmt.Fprintln(w, "Driver: skipped (--skip-driver)")
	case plan.Bundle != nil:
		extra := ""
		if len(snap.Discovered) > 1 {
			extra = fmt.Sprintf(" (%d bundles found; choose Customize to pick another)", len(snap.Discovered))
		}
		fmt.Fprintf(w, "Driver: vGPU host %s (bundle %s)%s\n", plan.Bundle.Host.Version, plan.Bundle.Path, extra)
	case snap.InstalledDriver != "":
		fmt.Fprintf(w, "Driver: installed host %s\n", snap.InstalledDriver)
	default:
		fmt.Fprintln(w, "Driver: vGPU bundle required")
	}

	if plan.Config.GuestTools {
		if snap.Hypervisor == vm.HypervisorProxmox {
			fmt.Fprintf(w, "Guest tools ISO: on (Proxmox storage: %s)\n", plan.Config.GuestToolsStorage)
		} else {
			fmt.Fprintf(w, "Guest tools ISO: on (%s)\n", vm.DefaultGuestISOPath)
		}
	} else {
		fmt.Fprintln(w, "Guest tools ISO: off")
	}

	for _, warn := range snap.ConfigWarnings {
		fmt.Fprintf(w, "Warning: %s\n", warn)
	}
	for _, warn := range plan.Warnings {
		fmt.Fprintf(w, "Warning: %s\n", warn)
	}
	for _, note := range p2pACSNotes(plan.Config, snap.CardsByBDF, plan.P2PExplicit) {
		fmt.Fprintf(w, "Note: %s\n", note)
	}
	if snap.RollingHeaderTip != "" {
		fmt.Fprintln(w, snap.RollingHeaderTip)
	}

	if !plan.Yes && !plan.DryRun {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Non-interactive command:")
		fmt.Fprintf(w, "  %s\n", FormatReproducibleCommand(plan))
	}
}

func formatFeaturesSummary(cfg config.Config, hasBlackwell bool) string {
	vfbar1 := cfg.VFBAR1
	if vfbar1 == "" {
		vfbar1 = config.VFBAR1Auto
	}
	if len(cfg.VFBAR1PerCard) > 0 {
		parts := make([]string, 0, len(cfg.VFBAR1PerCard))
		for _, bdf := range sortedBDFKeys(cfg.VFBAR1PerCard) {
			parts = append(parts, fmt.Sprintf("%s=%s", bdf, cfg.VFBAR1For(bdf)))
		}
		vfbar1 = fmt.Sprintf("%s (%s)", vfbar1, strings.Join(parts, ", "))
	}
	summary := fmt.Sprintf("ARI=%s, VF-BAR1=%s, LiveMig=%s, P2P=%s, DC-unlocks=%s, Tensor-FP32=%s",
		onOffWord(cfg.ARI),
		vfbar1,
		onOffWord(cfg.LiveMigration),
		cfg.P2PMode(),
		onOffWord(cfg.DCUnlocks),
		onOffWord(cfg.TensorFP32),
	)
	if hasBlackwell {
		summary += ", MIG=" + onOffWord(cfg.BlackwellMIG)
	}
	return summary
}

func onOffWord(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if max <= 3 {
		return s[:max]
	}
	return s[:max-3] + "..."
}

// menuOption defines one choice in askMenu.
type menuOption struct {
	Label   string
	Aliases string // comma-separated lowercase keywords (UX22: "customize,customise,c")
}

// askMenu prompts the user to select 1..len(opts).
// UX1: error hint formats "1 or 2" for 2 options and "1 to N" for N >= 3.
// UX22: supports multiple aliases including US/UK spelling ("customize,customise,c").
func askMenu(in *bufio.Reader, out io.Writer, title string, opts []menuOption, defaultIdx int) (int, error) {
	if title != "" {
		fmt.Fprintln(out, title)
	}
	for i, opt := range opts {
		marker := ""
		if i == defaultIdx {
			marker = " [default]"
		}
		fmt.Fprintf(out, "  %d) %s%s\n", i+1, opt.Label, marker)
	}

	for {
		fmt.Fprintf(out, "Choose [%d]: ", defaultIdx+1)
		line, err := readLine(in)
		if err != nil {
			return -1, err
		}
		ans := strings.TrimSpace(line)
		if ans == "" {
			return defaultIdx, nil
		}
		if n, convErr := strconv.Atoi(ans); convErr == nil {
			if n >= 1 && n <= len(opts) {
				return n - 1, nil
			}
		}
		lower := strings.ToLower(ans)
		for i, opt := range opts {
			for _, alias := range strings.Split(opt.Aliases, ",") {
				a := strings.TrimSpace(alias)
				if a != "" && lower == a {
					return i, nil
				}
			}
		}
		if len(opts) == 2 {
			fmt.Fprintln(out, "Please answer 1 or 2.")
		} else {
			fmt.Fprintf(out, "Please answer 1 to %d.\n", len(opts))
		}
	}
}

// askBool prompts with dynamic [Y/n] or [y/N] brackets matching defaultVal (UX2).
func askBool(in *bufio.Reader, out io.Writer, prompt string, defaultVal bool) (bool, error) {
	bracket := "[y/N]"
	if defaultVal {
		bracket = "[Y/n]"
	}
	for {
		fmt.Fprintf(out, "%s %s: ", prompt, bracket)
		line, err := readLine(in)
		if err != nil {
			return defaultVal, err
		}
		ans := strings.ToLower(strings.TrimSpace(line))
		switch ans {
		case "":
			return defaultVal, nil
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		default:
			fmt.Fprintln(out, "Please answer y or n.")
		}
	}
}

// askPath prompts for a filesystem path, strips terminal drag-and-drop quotes,
// and resolves relative paths via bundle.ResolvePath (UX10).
func askPath(in *bufio.Reader, out io.Writer, h sys.Host, prompt string) (string, error) {
	for {
		fmt.Fprintf(out, "%s: ", prompt)
		line, err := readLine(in)
		if err != nil {
			return "", err
		}
		cleaned := bundle.CleanUserPath(line)
		if cleaned == "" {
			return "", nil
		}
		resolved, err := bundle.ResolvePath(h, cleaned)
		if err != nil {
			fmt.Fprintf(out, "Could not resolve path: %v\n", err)
			continue
		}
		return resolved, nil
	}
}

func readLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil && err != io.EOF {
		return "", err
	}
	if err == io.EOF && line == "" {
		return "", io.EOF
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// printPortalBundleHint prints both supported NVIDIA vGPU releases and both
// NVIDIA Licensing Portal filename conventions (UX3).
func printPortalBundleHint(w io.Writer) {
	fmt.Fprintln(w, "Download NVIDIA vGPU software for Linux KVM from the NVIDIA Licensing Portal:")
	fmt.Fprintln(w, "  vGPU 21.1 (recommended, 620):")
	fmt.Fprintln(w, "    NVIDIA-vGPU-21.1-KVM-620.70.04.zip")
	fmt.Fprintln(w, "    or NVIDIA-GRID-Linux-KVM-620.70.04-620.73.04-621.40.zip")
	fmt.Fprintln(w, "  vGPU 19.5 (580):")
	fmt.Fprintln(w, "    NVIDIA-GRID-Linux-KVM-580.159.01-580.159.03-582.53.zip")
}

// runInteractiveWizard walks the user through confirm -> optional customize ->
// bundle selection -> NVIDIA license confirmation. Returns (proceed, exitCode).
func runInteractiveWizard(h sys.Host, snap HostSnapshot, plan *SetupPlan, in *bufio.Reader, out, errOut io.Writer) (bool, int) {
	for {
		printPlan(out, snap, plan)
		fmt.Fprintln(out)

		var opts []menuOption
		if plan.InstalledHost {
			opts = []menuOption{
				{Label: "Apply current plan", Aliases: "apply,keep,a,k,yes,y"},
				{Label: "Customize settings", Aliases: "customize,customise,c"},
				{Label: "Edit one GPU (VFs, types, scheduler, frame-rate cap)", Aliases: "edit,gpu,card,e"},
				{Label: "Cancel", Aliases: "cancel,quit,q,no,n"},
			}
		} else {
			opts = []menuOption{
				{Label: "Apply this plan", Aliases: "apply,a,yes,y"},
				{Label: "Customize settings", Aliases: "customize,customise,c"},
				{Label: "Cancel", Aliases: "cancel,quit,q,no,n"},
			}
		}

		choice, err := askMenu(in, out, "What would you like to do?", opts, 0)
		if err != nil {
			fmt.Fprintln(errOut, "Setup canceled.")
			return false, ExitRefused
		}

		if plan.InstalledHost {
			switch choice {
			case 0:
				if err := validatePlanPreApply(h, snap, plan); err != nil {
					fmt.Fprintf(out, "\nCannot apply yet: %v\n", err)
					fmt.Fprintln(out, "Choose Customize or Edit one GPU to fix this setting, or Cancel to exit.")
					fmt.Fprintln(out)
					continue
				}
				return finalizePreApplySteps(h, snap, plan, in, out, errOut)
			case 1:
				if err := runCustomize(h, snap, plan, in, out); err != nil {
					fmt.Fprintln(errOut, "Setup canceled.")
					return false, ExitRefused
				}
			case 2:
				if err := runEditOneGPU(h, snap, plan, in, out); err != nil {
					fmt.Fprintln(errOut, "Setup canceled.")
					return false, ExitRefused
				}
			case 3:
				fmt.Fprintln(out, "Setup canceled; nothing changed.")
				return false, ExitOK
			}
		} else {
			switch choice {
			case 0:
				if err := validatePlanPreApply(h, snap, plan); err != nil {
					fmt.Fprintf(out, "\nCannot apply yet: %v\n", err)
					fmt.Fprintln(out, "Choose Customize to fix this setting, or Cancel to exit.")
					fmt.Fprintln(out)
					continue
				}
				return finalizePreApplySteps(h, snap, plan, in, out, errOut)
			case 1:
				if err := runCustomize(h, snap, plan, in, out); err != nil {
					fmt.Fprintln(errOut, "Setup canceled.")
					return false, ExitRefused
				}
			case 2:
				fmt.Fprintln(out, "Setup canceled; nothing changed.")
				return false, ExitOK
			}
		}
	}
}

func runCustomize(h sys.Host, snap HostSnapshot, plan *SetupPlan, in *bufio.Reader, out io.Writer) error {
	// 1. GPU selection if multiple GPUs exist.
	if len(snap.Cards) > 1 {
		var selected []devices.BDF
		for _, c := range snap.Cards {
			cur := plan.Config.HasCard(c.BDF)
			prompt := fmt.Sprintf("Enable SR-IOV vGPU on %s (%s)?", c.BDF, c.Device.Name)
			ok, err := askBool(in, out, prompt, cur)
			if err != nil {
				return err
			}
			if ok {
				selected = append(selected, c.BDF)
			}
		}
		if len(selected) > 0 {
			plan.Config.BDFs = selected
		} else {
			fmt.Fprintln(out, "At least one GPU must stay selected; keeping previous selection.")
		}
	}

	// 2. Per-GPU settings for each selected GPU.
	for _, bdf := range plan.Config.BDFs {
		if err := editGPUConfig(h, snap, plan, bdf, in, out); err != nil {
			return err
		}
	}

	// 3. Host GPU use (3-state host_display, plus orthogonal host_cuda).
	hdDefault := 0
	switch plan.Config.HostDisplay {
	case config.HostDisplayConsole:
		hdDefault = 1
	case config.HostDisplayDesktop:
		hdDefault = 2
	}
	hdChoice, err := askMenu(in, out, "Host display on boot GPU:", []menuOption{
		{Label: "Off (dedicated vGPU host)", Aliases: "off,o,none"},
		{Label: "Console only (TTY / framebuffer on boot GPU)", Aliases: "console,c,tty"},
		{Label: "Desktop (X11 / Wayland / OpenGL / Vulkan on boot GPU)", Aliases: "desktop,d,gui"},
	}, hdDefault)
	if err != nil {
		return err
	}
	plan.Config.HostDisplay = []config.HostDisplayMode{
		config.HostDisplayOff,
		config.HostDisplayConsole,
		config.HostDisplayDesktop,
	}[hdChoice]

	cudaOn, err := askBool(in, out, "Enable host CUDA (nvidia-uvm and CUDA libraries)?", plan.Config.HostCUDA)
	if err != nil {
		return err
	}
	plan.Config.HostCUDA = cudaOn

	// 3b. Host GPU-to-GPU BAR1 P2P (shown directly on multi-GPU hosts; default is On).
	promptP2P := func() error {
		oldP2P := plan.Config.P2PMode()
		p2pDefault := 1
		switch oldP2P {
		case config.P2POff:
			p2pDefault = 0
		case config.P2POn:
			p2pDefault = 1
		case config.P2PCross:
			p2pDefault = 2
		}
		p2pChoice, err := askMenu(in, out, "Host GPU-to-GPU BAR1 P2P (R620+, requires ReBAR):", []menuOption{
			{Label: "Off (stock behavior)", Aliases: "off,o,none"},
			{Label: "On (default, same-generation Type 2 BAR1 P2P kernel patches)", Aliases: "on,same,same-gen"},
			{Label: "Cross (cross-generation BAR1 P2P + host libcuda patch with backup)", Aliases: "cross,cross-gen,mixed"},
		}, p2pDefault)
		if err != nil {
			return err
		}
		newP2P := []string{config.P2POff, config.P2POn, config.P2PCross}[p2pChoice]
		plan.Config.P2P = newP2P
		if newP2P != oldP2P || newP2P == config.P2PCross {
			plan.P2PExplicit = true
		}
		return nil
	}

	if len(plan.Config.BDFs) >= 2 {
		if err := promptP2P(); err != nil {
			return err
		}
	}

	// 3c. Optional workstation/datacenter advanced features (ARI, VF ReBAR, Live Migration, DC unlocks, Tensor-FP32, MIG).
	hasBlackwell := false
	hasAmpereOrAda := false
	for _, bdf := range plan.Config.BDFs {
		if c, ok := snap.CardsByBDF[bdf]; ok {
			switch c.Device.Generation {
			case devices.GenBlackwell:
				hasBlackwell = true
			case devices.GenAmpere, devices.GenAda:
				hasAmpereOrAda = true
			}
		}
	}
	var advNames []string
	if hasAmpereOrAda {
		advNames = append(advNames, "ARI")
	}
	advNames = append(advNames, "VF ReBAR", "Live Migration", "DC unlocks")
	if hasAmpereOrAda {
		advNames = append(advNames, "Tensor-FP32")
	}
	if hasBlackwell {
		advNames = append(advNames, "Blackwell MIG")
	}
	advPrompt := fmt.Sprintf("Customize advanced workstation/DC features (%s)?", strings.Join(advNames, ", "))
	wantAdv, err := askBool(in, out, advPrompt, false)
	if err != nil {
		return err
	}
	if wantAdv {
		if hasAmpereOrAda {
			ariOn, err := askBool(in, out, "Enable PCIe ARI (8-bit routing for >4 VFs)?", plan.Config.ARI)
			if err != nil {
				return err
			}
			plan.Config.ARI = ariOn
		}

		curVB := plan.Config.VFBAR1
		if curVB == "" {
			curVB = config.VFBAR1Auto
		}
		for {
			fmt.Fprintf(out, "VF BAR1 ReBAR sizing (auto, off, or power-of-two 64m..32g) [%s]: ", curVB)
			line, err := readLine(in)
			if err != nil {
				return err
			}
			s := strings.TrimSpace(line)
			if s == "" {
				break
			}
			norm, _, err := config.NormalizeVFBAR1(s)
			if err != nil {
				fmt.Fprintf(out, "Invalid VF BAR1 value: %v\n", err)
				continue
			}
			plan.Config.VFBAR1 = norm
			for _, bdf := range plan.Config.BDFs {
				delete(plan.Config.VFBAR1PerCard, bdf)
			}
			break
		}

		migLiveOn, err := askBool(in, out, "Enable vGPU live migration support?", plan.Config.LiveMigration)
		if err != nil {
			return err
		}
		plan.Config.LiveMigration = migLiveOn

		dcOn, err := askBool(in, out, "Enable bare-metal DC unlocks (NVENC, RDMA, Green Contexts, MPS, Quadro brand)?", plan.Config.DCUnlocks)
		if err != nil {
			return err
		}
		plan.Config.DCUnlocks = dcOn

		if hasAmpereOrAda {
			tensorOn, err := askBool(in, out, "Unlock 2x FP32-accumulate Tensor Core rate on Ampere/Ada?", plan.Config.TensorFP32)
			if err != nil {
				return err
			}
			plan.Config.TensorFP32 = tensorOn
		}

		if hasBlackwell {
			bwMIGOn, err := askBool(in, out, "Enable Blackwell Universal MIG (R620+ Blackwell only)?", plan.Config.BlackwellMIG)
			if err != nil {
				return err
			}
			plan.Config.BlackwellMIG = bwMIGOn
		}
	}

	// 4. Guest tools ISO (with auto-detected Proxmox ISO storage picker).
	gtOn, err := askBool(in, out, "Build combined guest-tools ISO?", plan.Config.GuestTools)
	if err != nil {
		return err
	}
	plan.Config.GuestTools = gtOn
	if gtOn && snap.Hypervisor == vm.HypervisorProxmox {
		if len(snap.ProxmoxISOStorages) > 0 {
			opts := make([]menuOption, 0, len(snap.ProxmoxISOStorages)+1)
			defIdx := 0
			matchedCur := false
			for i, st := range snap.ProxmoxISOStorages {
				opts = append(opts, menuOption{Label: st, Aliases: strings.ToLower(st)})
				if st == plan.Config.GuestToolsStorage {
					defIdx = i
					matchedCur = true
				} else if !matchedCur && st == config.DefaultStorage {
					defIdx = i
				}
			}
			opts = append(opts, menuOption{Label: "Other (enter storage name)", Aliases: "other,custom"})
			pick, err := askMenu(in, out, "Proxmox ISO storage:", opts, defIdx)
			if err != nil {
				return err
			}
			if pick < len(snap.ProxmoxISOStorages) {
				plan.Config.GuestToolsStorage = snap.ProxmoxISOStorages[pick]
			} else {
				fmt.Fprintf(out, "Proxmox ISO storage [%s]: ", plan.Config.GuestToolsStorage)
				line, err := readLine(in)
				if err != nil {
					return err
				}
				if s := strings.TrimSpace(line); s != "" && !strings.ContainsAny(s, " \t/") {
					plan.Config.GuestToolsStorage = s
				}
			}
		} else {
			fmt.Fprintf(out, "Proxmox ISO storage [%s]: ", plan.Config.GuestToolsStorage)
			line, err := readLine(in)
			if err != nil {
				return err
			}
			if s := strings.TrimSpace(line); s != "" && !strings.ContainsAny(s, " \t/") {
				plan.Config.GuestToolsStorage = s
			}
		}
	}

	// 5. Bundle picker when multiple NVIDIA vGPU bundles were auto-discovered.
	if !plan.SkipDriver && len(snap.Discovered) > 1 {
		opts := make([]menuOption, 0, len(snap.Discovered)+1)
		defIdx := 0
		for i, b := range snap.Discovered {
			label := formatBundlePickerLabel(b)
			opts = append(opts, menuOption{Label: label})
			if plan.BundlePath == b.Path {
				defIdx = i
			}
		}
		opts = append(opts, menuOption{Label: "Other (enter custom bundle path)", Aliases: "other,custom"})
		pick, err := askMenu(in, out, "NVIDIA vGPU software bundle:", opts, defIdx)
		if err != nil {
			return err
		}
		if pick < len(snap.Discovered) {
			plan.Bundle = snap.Discovered[pick]
			plan.BundlePath = snap.Discovered[pick].Path
			updateHostInstallNeed(snap, plan)
		} else {
			p, err := askPath(in, out, h, "Path to NVIDIA vGPU bundle zip or folder (relative paths allowed)")
			if err != nil {
				return err
			}
			if p != "" {
				b, berr := bundle.InspectWithHost(h, p, bundle.OpenOptions{Force: plan.Force})
				if berr != nil {
					fmt.Fprintf(out, "Bundle check failed: %v (keeping current selection)\n", berr)
				} else {
					plan.Bundle = b
					plan.BundlePath = b.Path
					plan.Warnings = append(plan.Warnings, b.Warnings...)
					updateHostInstallNeed(snap, plan)
				}
			}
		}
	}

	// 6. NVKMS public source download toggle (UX2: dynamic [Y/n] vs [y/N]!).
	// Only needed when host display is enabled (Host CUDA only uses nvidia-uvm from the Linux guest package).
	if !plan.SkipDriver && plan.Config.KeepBootDisplay() {
		dlOn, err := askBool(in, out, "Download matching open-gpu-kernel-modules source if needed?", plan.Download)
		if err != nil {
			return err
		}
		plan.Download = dlOn
		if !dlOn && plan.NVKMSSource == "" {
			p, err := askPath(in, out, h, "Local open-gpu-kernel-modules tarball or folder (leave empty to skip)")
			if err != nil {
				return err
			}
			plan.NVKMSSource = p
		}
	}

	return nil
}

func formatBundlePickerLabel(b *bundle.Bundle) string {
	name := filepath.Base(b.Path)
	var vers []string
	if b.Host.Version != "" {
		vers = append(vers, "host "+b.Host.Version)
	}
	if b.LinuxGuest.Version != "" {
		vers = append(vers, "Linux "+b.LinuxGuest.Version)
	}
	if b.WindowsGuest.Version != "" {
		vers = append(vers, "Windows "+b.WindowsGuest.Version)
	}
	if len(vers) == 0 {
		return name
	}
	return fmt.Sprintf("%s (%s)", name, strings.Join(vers, ", "))
}

func runEditOneGPU(h sys.Host, snap HostSnapshot, plan *SetupPlan, in *bufio.Reader, out io.Writer) error {
	if len(plan.Config.BDFs) == 0 {
		return nil
	}
	target := plan.Config.BDFs[0]
	if len(plan.Config.BDFs) > 1 {
		opts := make([]menuOption, len(plan.Config.BDFs))
		for i, bdf := range plan.Config.BDFs {
			name := bdf.String()
			if c, ok := snap.CardsByBDF[bdf]; ok && c.Device.Name != "" {
				name = fmt.Sprintf("%s (%s)", bdf, c.Device.Name)
			}
			opts[i] = menuOption{Label: name, Aliases: bdf.String()}
		}
		idx, err := askMenu(in, out, "Select GPU to edit:", opts, 0)
		if err != nil {
			return err
		}
		target = plan.Config.BDFs[idx]
	}
	return editGPUConfig(h, snap, plan, target, in, out)
}

func editGPUConfig(h sys.Host, snap HostSnapshot, plan *SetupPlan, bdf devices.BDF, in *bufio.Reader, out io.Writer) error {
	label := bdf.String()
	maxVFs := devices.VFsMax
	var cardDev devices.Device
	if c, ok := snap.CardsByBDF[bdf]; ok {
		cardDev = c.Device
		if c.Device.Name != "" {
			label = fmt.Sprintf("%s (%s)", bdf, c.Device.Name)
		}
		mp := devices.PlanMechs(c.CardCaps(), plan.Config.VFsFor(bdf), plan.Config.ForceFor(bdf))
		if mp.MaxVFs > 0 {
			maxVFs = mp.MaxVFs
		}
	}

	curVFs := plan.Config.VFsFor(bdf)
	for {
		fmt.Fprintf(out, "VF count for %s (1..%d) [%d]: ", label, maxVFs, curVFs)
		line, err := readLine(in)
		if err != nil {
			return err
		}
		s := strings.TrimSpace(line)
		if s == "" {
			break
		}
		n, err := parseVFCount(s)
		if err != nil {
			fmt.Fprintf(out, "Invalid VF count: %v\n", err)
			continue
		}
		if n > maxVFs {
			fmt.Fprintf(out, "Invalid VF count: %d exceeds max %d for %s.\n", n, maxVFs, label)
			continue
		}
		plan.Config.VFsPerCard[bdf] = n
		break
	}

	// Inline vGPU type hints (from sysfs or vgpuConfig.xml fallback).
	offers := vm.ListOfferedTypes(h, plan.Config, vm.CardVFs{
		PF:     bdf,
		Device: cardDev,
		VFs:    activate.ListVFs(h, bdf),
	})
	if len(offers) > 0 {
		fmt.Fprintf(out, "Available types: %s\n", formatInlineTypeHints(offers))
	} else {
		fmt.Fprintln(out, "Tip: leave as 'auto' on first setup; run 'geforce-sriov vm types' after reboot to pick a specific type.")
	}

	// vGPU type (auto, single type ID, or comma-separated mixed VF type IDs).
	curTypeLabel := "auto"
	if vt := plan.Config.VFTypesFor(bdf); len(vt) > 0 {
		parts := make([]string, len(vt))
		for i, id := range vt {
			parts[i] = strconv.Itoa(id)
		}
		curTypeLabel = strings.Join(parts, ",")
	} else if tid := plan.Config.TypeFor(bdf); tid > 0 {
		curTypeLabel = strconv.Itoa(tid)
	}
	for {
		fmt.Fprintf(out, "vGPU type ID for %s (auto, ID, or ID,ID,... for mixed sizes) [%s]: ", label, curTypeLabel)
		line, err := readLine(in)
		if err != nil {
			return err
		}
		s := strings.TrimSpace(line)
		if s == "" {
			break
		}
		if strings.EqualFold(s, "auto") || strings.EqualFold(s, "default") {
			delete(plan.Config.TypePerCard, bdf)
			delete(plan.Config.VFTypesPerCard, bdf)
			break
		}
		if strings.Contains(s, ",") {
			parts := strings.Split(s, ",")
			if len(parts) > devices.VFsMax {
				fmt.Fprintf(out, "At most %d VF types are supported.\n", devices.VFsMax)
				continue
			}
			ids := make([]int, 0, len(parts))
			bad := false
			for _, p := range parts {
				id, err := parseTypeID(strings.TrimSpace(p))
				if err != nil {
					fmt.Fprintf(out, "Invalid type ID: %v\n", err)
					bad = true
					break
				}
				ids = append(ids, id)
			}
			if bad {
				continue
			}
			plan.Config.VFTypesPerCard[bdf] = ids
			plan.Config.VFsPerCard[bdf] = len(ids)
			delete(plan.Config.TypePerCard, bdf)
			break
		}
		id, err := parseTypeID(s)
		if err != nil {
			fmt.Fprintf(out, "Invalid type ID: %v\n", err)
			continue
		}
		plan.Config.TypePerCard[bdf] = id
		delete(plan.Config.VFTypesPerCard, bdf)
		break
	}

	// Scheduler policy.
	curPol := plan.Config.SchedulerFor(bdf)
	schedDefault := 0
	if curPol == config.SchedEqualShare {
		schedDefault = 1
	} else if curPol == config.SchedFixedShare {
		schedDefault = 2
	}
	schedIdx, err := askMenu(in, out, fmt.Sprintf("Scheduler for %s:", label), []menuOption{
		{Label: "best-effort", Aliases: "best-effort,best,b"},
		{Label: "equal-share", Aliases: "equal-share,equal,e"},
		{Label: "fixed-share", Aliases: "fixed-share,fixed,f"},
	}, schedDefault)
	if err != nil {
		return err
	}
	newPol := []config.SchedulerPolicy{config.SchedBestEffort, config.SchedEqualShare, config.SchedFixedShare}[schedIdx]
	effGlobalSched := plan.Config.Scheduler
	if effGlobalSched == "" {
		effGlobalSched = config.SchedBestEffort
	}
	if newPol == effGlobalSched {
		delete(plan.Config.SchedulerPerCard, bdf)
	} else {
		plan.Config.SchedulerPerCard[bdf] = newPol
	}

	// Frame-rate cap only applies to best-effort.
	if newPol == config.SchedBestEffort {
		frlOffDefault := plan.Config.FRLFor(bdf) == config.FRLOff
		turnOff, err := askBool(in, out, fmt.Sprintf("Turn off 60 FPS frame-rate cap on %s?", label), frlOffDefault)
		if err != nil {
			return err
		}
		effGlobalFRL := plan.Config.FRL
		if effGlobalFRL == "" {
			effGlobalFRL = config.FRLDefault
		}
		newFRL := config.FRLDefault
		if turnOff {
			newFRL = config.FRLOff
		}
		if newFRL == effGlobalFRL {
			delete(plan.Config.FRLPerCard, bdf)
		} else {
			plan.Config.FRLPerCard[bdf] = newFRL
		}
	} else {
		delete(plan.Config.FRLPerCard, bdf)
	}

	return nil
}

func formatInlineTypeHints(offers []vm.VGPUOffer) string {
	// Prefer Q-series types if present, falling back to all offers so the inline hint stays concise.
	filtered := make([]vm.VGPUOffer, 0, len(offers))
	for _, o := range offers {
		if strings.HasSuffix(o.Name, "Q") {
			filtered = append(filtered, o)
		}
	}
	if len(filtered) == 0 {
		filtered = offers
	}

	const maxInline = 8
	limit := len(filtered)
	more := 0
	if limit > maxInline {
		more = limit - maxInline
		limit = maxInline
	}
	parts := make([]string, 0, limit)
	for i := 0; i < limit; i++ {
		o := filtered[i]
		detail := o.Name
		if o.VRAMMiB > 0 {
			if o.VRAMMiB%1024 == 0 {
				detail = fmt.Sprintf("%d GiB", o.VRAMMiB/1024)
			} else {
				detail = fmt.Sprintf("%d MiB", o.VRAMMiB)
			}
		}
		star := ""
		if o.IsDefault {
			star = " *"
		}
		if detail != "" {
			parts = append(parts, fmt.Sprintf("%d (%s%s)", o.ID, detail, star))
		} else {
			parts = append(parts, fmt.Sprintf("%d%s", o.ID, star))
		}
	}
	s := strings.Join(parts, ", ")
	if more > 0 {
		s += fmt.Sprintf(", ... (+%d more; run 'geforce-sriov vm types')", more)
	}
	return s
}

// validatePlanPreApply checks config validity, mixed-size feasibility, and
// D177 boot-display scheduler rules before applying.
func validatePlanPreApply(h sys.Host, snap HostSnapshot, plan *SetupPlan) error {
	if len(plan.Config.BDFs) == 0 {
		return fmt.Errorf("no NVIDIA GPUs selected; pass --gpu ADDR or connect a supported GPU")
	}
	if err := plan.Config.ValidateForHost(bootBDFsForSnapshot(snap)); err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}
	if err := validateMixedTypesForPlan(h, snap, plan); err != nil {
		return err
	}
	// D177: refuse equal-share/fixed-share on the boot display GPU unless --force.
	if plan.Config.KeepBootDisplay() && !plan.Force {
		for _, bdf := range plan.Config.BDFs {
			c, ok := snap.CardsByBDF[bdf]
			if !ok || !c.BootVGA {
				continue
			}
			pol := plan.Config.SchedulerFor(bdf)
			if pol == config.SchedEqualShare || pol == config.SchedFixedShare {
				return fmt.Errorf(
					"Refusing %s scheduler on boot display GPU %s with host_display=%s (NVIDIA display channels fail to schedule under equal-share/fixed-share). Pass --scheduler %s=best-effort, or --force to override.",
					pol, bdf, plan.Config.HostDisplay, bdf)
			}
		}
	}
	return nil
}

// finalizePreApplySteps ensures bundle selection (UX3, UX10) and NVIDIA license
// confirmation (UX4) are satisfied before mutating the host.
func finalizePreApplySteps(h sys.Host, snap HostSnapshot, plan *SetupPlan, in *bufio.Reader, out, errOut io.Writer) (bool, int) {
	if err := validatePlanPreApply(h, snap, plan); err != nil {
		fmt.Fprintf(errOut, "geforce-sriov setup: %v\n", err)
		return false, ExitRefused
	}

	// Bundle resolution when host driver is needed (or display/CUDA/guest-tools needs companion files).
	needBundle := !plan.SkipDriver && (plan.NeedsHostInstall ||
		((plan.Config.KeepBootDisplay() || plan.Config.HostCUDA) && snap.InstalledDriver == ""))

	if !plan.SkipDriver && plan.Bundle == nil && needBundle {
		if plan.Yes {
			fmt.Fprintln(errOut, "No NVIDIA vGPU bundle found. Pass --bundle PATH.")
			printPortalBundleHint(errOut)
			return false, ExitRefused
		}

		printPortalBundleHint(out)
		for plan.Bundle == nil {
			p, err := askPath(in, out, h, "Path to NVIDIA vGPU bundle zip or folder (relative paths allowed)")
			if err != nil {
				fmt.Fprintln(errOut, "Setup canceled.")
				return false, ExitRefused
			}
			if p == "" {
				fmt.Fprintln(out, "Please enter a path to the NVIDIA vGPU zip or extracted folder.")
				continue
			}
			b, err := bundle.InspectWithHost(h, p, bundle.OpenOptions{Force: plan.Force})
			if err != nil {
				fmt.Fprintf(out, "Bundle check failed: %v\n", err)
				continue
			}
			plan.Bundle = b
			plan.BundlePath = b.Path
			plan.Warnings = append(plan.Warnings, b.Warnings...)
			updateHostInstallNeed(snap, plan)
		}
	}

	// Handle R580 + P2P: if user explicitly requested --p2p on|cross (or configured
	// p2p=cross), refuse cleanly explaining R620+ requirement; if it is merely the
	// D-DEFAULT-DC-WS default p2p=on, disable P2P automatically with an info note
	// so R580 setup works seamlessly out of the box.
	if !plan.SkipDriver && plan.Config.P2PEnabled() {
		targetVer := snap.InstalledDriver
		if plan.Bundle != nil && plan.Bundle.Host.Version != "" {
			targetVer = plan.Bundle.Host.Version
		}
		if major := devices.VersionMajor(targetVer); major > 0 && major < 620 {
			if plan.P2PExplicit || plan.Config.P2PMode() == config.P2PCross {
				fmt.Fprintf(errOut, "geforce-sriov setup: --p2p %s currently requires host driver R620+ (620.x); target driver is %s (upgrade to an R620+ bundle or pass --p2p off)\n",
					plan.Config.P2PMode(), targetVer)
				return false, ExitRefused
			}
			plan.Config.P2P = config.P2POff
			syncP2PWarnings(snap, plan)
			fmt.Fprintf(out, "Note: host driver %s is R580; disabling default P2P (P2P requires R620+).\n", targetVer)
		}
	}

	// NVIDIA software license acceptance (UX4).
	if !plan.SkipDriver && plan.NeedsHostInstall && !plan.AcceptLicense {
		if !confirmNvidiaLicense(h, plan, in, out, errOut) {
			return false, ExitRefused
		}
	}

	return true, ExitOK
}

// confirmNvidiaLicense checks whether /var/lib/geforce-sriov/nvidia/LICENSE
// already exists before citing it (UX4). If not yet extracted, explains how
// to view the license from the .run installer or NVIDIA's download page.
func confirmNvidiaLicense(h sys.Host, plan *SetupPlan, in *bufio.Reader, out, errOut io.Writer) bool {
	licenseFile := hostPath(h, filepath.Join(config.StateDir, "nvidia", "LICENSE"))
	_, statErr := h.Stat(licenseFile)
	hasExtracted := statErr == nil

	if hasExtracted {
		fmt.Fprintf(out, "Installing NVIDIA's driver requires accepting NVIDIA's software license (%s).\n",
			filepath.Join(config.StateDir, "nvidia", "LICENSE"))
	} else {
		installerHint := "NVIDIA-Linux-x86_64-<version>-vgpu-kvm.run"
		if plan.Bundle != nil && plan.Bundle.Host.BaseName() != "" {
			installerHint = plan.Bundle.Host.BaseName()
		}
		fmt.Fprintf(out, "Installing NVIDIA's driver requires accepting NVIDIA's software license.\n")
		fmt.Fprintf(out, "The license is not extracted yet; view it on NVIDIA's download page or extract the installer with:\n")
		fmt.Fprintf(out, "  sh %s --extract-only\n", installerHint)
	}

	if plan.Yes {
		fmt.Fprintln(errOut, "Pass --accept-nvidia-license after reviewing NVIDIA's software license.")
		return false
	}

	for {
		fmt.Fprint(out, "Type yes to accept NVIDIA's software license (or cancel): ")
		line, err := readLine(in)
		if err != nil {
			fmt.Fprintln(errOut, "License not accepted; setup canceled.")
			return false
		}
		ans := strings.ToLower(strings.TrimSpace(line))
		switch ans {
		case "yes":
			plan.AcceptLicense = true
			return true
		case "no", "n", "cancel", "quit", "q":
			fmt.Fprintln(out, "License not accepted; setup canceled.")
			return false
		default:
			fmt.Fprintln(out, "Please type yes to accept, or cancel to exit.")
		}
	}
}

func validateMixedTypesForPlan(h sys.Host, snap HostSnapshot, plan *SetupPlan) error {
	var mixedCards []driver.CardInfo
	drvByBDF := make(map[devices.BDF]driver.CardInfo)
	for _, dc := range toDriverCards(snap, plan.Config) {
		drvByBDF[dc.BDF] = dc
	}
	for _, bdf := range plan.Config.BDFs {
		if len(plan.Config.VFTypesFor(bdf)) == 0 {
			continue
		}
		dc, ok := drvByBDF[bdf]
		if !ok || dc.FBTotalMiB <= 0 {
			continue
		}
		mixedCards = append(mixedCards, dc)
	}
	if len(mixedCards) == 0 {
		return nil
	}

	var cardOpts map[devices.BDF][]driver.VGPUOption
	if stockData, err := h.ReadFile(hostPath(h, config.StockVGPUConfigXML)); err == nil && len(stockData) > 0 {
		if scaled, serr := driver.ScaleVGPUConfigXML(stockData, mixedCards); serr == nil {
			cardOpts = scaled.CardOptions
		}
	}
	if len(cardOpts) == 0 {
		if scaledData, err := h.ReadFile(hostPath(h, config.TypeTableXMLPath)); err == nil && len(scaledData) > 0 {
			cardOpts = loadCardOptionsFromScaledXML(scaledData, mixedCards)
		}
	}
	if len(cardOpts) == 0 {
		return nil
	}

	for _, dc := range mixedCards {
		opts := cardOpts[dc.BDF]
		if len(opts) == 0 {
			continue
		}
		if _, err := driver.ValidateAndSolveMixedTypes(dc, plan.Config.VFsFor(dc.BDF), plan.Config.VFTypesFor(dc.BDF), opts); err != nil {
			return err
		}
	}
	return nil
}

func loadCardOptionsFromScaledXML(xmlData []byte, cards []driver.CardInfo) map[devices.BDF][]driver.VGPUOption {
	profiles, err := driver.ParseVGPUProfiles(xmlData)
	if err != nil || len(profiles) == 0 {
		return nil
	}
	type pgpuKey struct {
		dev uint16
		sub uint16
	}
	byPGPU := make(map[pgpuKey][]driver.VGPUOption)

	dec := xml.NewDecoder(bytes.NewReader(xmlData))
	var (
		inPGPU     bool
		curDev     uint16
		curSub     uint16
		curOpts    []driver.VGPUOption
		curVGPUID  int
		inMaxVgpus bool
		textBuf    strings.Builder
	)
	parseHex16 := func(attrs []xml.Attr, name string) (uint16, bool) {
		for _, a := range attrs {
			if a.Name.Local == name {
				v, err := strconv.ParseUint(strings.TrimSpace(a.Value), 0, 32)
				if err == nil && v <= 0xffff {
					return uint16(v), true
				}
			}
		}
		return 0, false
	}

	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "pgpu":
				inPGPU = true
				curDev, curSub = 0, 0
				curOpts = nil
			case "devId":
				if inPGPU {
					if d, ok := parseHex16(t.Attr, "deviceId"); ok {
						curDev = d
					}
					if s, ok := parseHex16(t.Attr, "subsystemId"); ok {
						curSub = s
					}
				}
			case "supportedVgpu":
				if inPGPU {
					curVGPUID = 0
					for _, a := range t.Attr {
						if a.Name.Local == "vgpuId" {
							if id, convErr := strconv.Atoi(strings.TrimSpace(a.Value)); convErr == nil {
								curVGPUID = id
							}
						}
					}
				}
			case "maxVgpus":
				if inPGPU && curVGPUID > 0 {
					inMaxVgpus = true
					textBuf.Reset()
				}
			}
		case xml.CharData:
			if inMaxVgpus {
				textBuf.Write(t)
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "maxVgpus":
				if inMaxVgpus && curVGPUID > 0 {
					if n, convErr := strconv.Atoi(strings.TrimSpace(textBuf.String())); convErr == nil && n > 0 {
						if prof, ok := profiles[curVGPUID]; ok && prof.ProfileSizeMiB > 0 && prof.GPUInstanceSize == 0 {
							curOpts = append(curOpts, driver.VGPUOption{
								ID:             curVGPUID,
								Name:           prof.Name,
								ProfileSizeMiB: prof.ProfileSizeMiB,
								Instances:      n,
								IsQType:        prof.IsQType,
							})
						}
					}
					inMaxVgpus = false
				}
			case "supportedVgpu":
				curVGPUID = 0
			case "pgpu":
				if inPGPU && curDev != 0 && len(curOpts) > 0 {
					byPGPU[pgpuKey{dev: curDev, sub: curSub}] = curOpts
				}
				inPGPU = false
			}
		}
	}

	out := make(map[devices.BDF][]driver.VGPUOption, len(cards))
	for _, c := range cards {
		target := c.Device.Generation.Target()
		sub := driver.PresentedSubsystem(c.FBTotalMiB)
		if opts := byPGPU[pgpuKey{dev: target.Device, sub: sub}]; len(opts) > 0 {
			out[c.BDF] = opts
		}
	}
	return out
}

func hostPath(h sys.Host, logical string) string {
	return h.RootPath(strings.TrimPrefix(logical, "/"))
}
