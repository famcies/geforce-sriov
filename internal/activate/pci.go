package activate

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const (
	pciClassVGA         = 0x0300
	pciClass3D          = 0x0302
	pciClassBridgeOther = 0x0680
	extCapIDACS         = 0x000d
	acsP2PRedirectMask  = 0x001c // ReqRedir (0x04) | CmpltRedir (0x08) | UpstreamFwd (0x10)
)

// ACSBridgeInfo describes an upstream PCIe root port or switch with ACS
// P2P-redirect bits enabled in its ACS Control register (CapOffset + 6).
type ACSBridgeInfo struct {
	BDF       devices.BDF
	CapOffset int
	ACSCtl    uint16
}

// RedirectFlags returns the human-readable names of active P2P-blocking ACS bits.
func (a ACSBridgeInfo) RedirectFlags() string {
	var flags []string
	if a.ACSCtl&0x0004 != 0 {
		flags = append(flags, "ReqRedir")
	}
	if a.ACSCtl&0x0008 != 0 {
		flags = append(flags, "CmpltRedir")
	}
	if a.ACSCtl&0x0010 != 0 {
		flags = append(flags, "UpstreamFwd")
	}
	return strings.Join(flags, "+")
}

// FuncInfo describes one PCI function sharing a PF's slot or bus.
type FuncInfo struct {
	BDF       devices.BDF
	Vendor    uint16
	DeviceID  uint16
	ClassCode uint32
	IsVF      bool
	Driver    string
}

// CardInfo summarizes the live sysfs state of one PCI GPU physical function.
type CardInfo struct {
	BDF       devices.BDF
	Present   bool
	Vendor    uint16
	DeviceID  uint16
	SubVendor uint16
	SubDevice uint16
	ClassCode uint32
	IsVF      bool
	Driver    string
	BootVGA   bool
	Device    devices.Device

	HasSRIOV           bool
	TotalVFs           int
	NumVFs             int
	HWTotalVFs         int
	LegacyHiddenSplice bool
	SRIOVOffset        int
	SRIOVStride        int

	BAR0Assigned   bool
	BAR0Known      bool
	BAR1Known      bool
	BAR1Size       uint64
	VFBarsAssigned bool
	VFBarsKnown    bool

	FBTotalMiB       int    // Runtime-derived live VRAM in MiB (BAR0 or caller fallback)
	PFBAR1TargetMiB  uint64 // Target PF BAR1 size in MiB (nextPow2MiB of live VRAM)
	PFBAR1Armed0x610 bool   // True if Tier 2 0x610 FB_SIZE_OVERRIDE was armed on this PF

	ARIEnabled  bool
	ARICapable  bool
	ARIUnlocked bool

	BridgeDir        string
	BridgeRescanPath string
	ACSBridges       []ACSBridgeInfo

	Companions      []FuncInfo // Non-VF functions on PF's own slot (fn != 0)
	OtherBusDevices []FuncInfo // Non-VF devices on OTHER slots of PF's bus
	OccupiedFns     devices.FnMask
}

// CardCaps converts live sysfs observations into devices.CardCaps for PlanMechs.
func (c CardInfo) CardCaps() devices.CardCaps {
	chain := c.HWTotalVFs
	if c.LegacyHiddenSplice && !c.ARIUnlocked {
		// geforce_sriov spliced the hidden SR-IOV capability into the PCIe
		// extended capability chain via bdfs=; do not treat hw_totalvfs or
		// spliced config reads as a native standard-chain SR-IOV capability.
		chain = 0
	} else if chain == 0 && !c.Device.Generation.HiddenCaps() && c.HasSRIOV {
		chain = c.TotalVFs
	}
	return devices.CardCaps{
		Device:        c.Device,
		ChainTotalVFs: chain,
		LiveTotalVFs:  c.TotalVFs,
		ARICapable:    c.ARICapable,
		ARIUnlocked:   c.ARIUnlocked,
		SRIOVOffset:   c.SRIOVOffset,
		SRIOVStride:   c.SRIOVStride,
		OccupiedFns:   [4]uint64(c.OccupiedFns),
	}
}

// InspectCard reads live sysfs state for a PCI function at bdf.
func InspectCard(host sys.Host, bdf devices.BDF) CardInfo {
	c := CardInfo{BDF: bdf}
	devDir := host.SysfsPath("bus", "pci", "devices", bdf.String())
	realDir, err := host.Realpath(devDir)
	if err != nil {
		if _, serr := host.Stat(devDir); serr != nil {
			return c
		}
		realDir = devDir
	}
	c.Present = true
	c.Vendor = uint16(readHexAttr(host, devDir, "vendor"))
	c.DeviceID = uint16(readHexAttr(host, devDir, "device"))
	c.SubVendor = uint16(readHexAttr(host, devDir, "subsystem_vendor"))
	c.SubDevice = uint16(readHexAttr(host, devDir, "subsystem_device"))
	c.ClassCode = uint32(readHexAttr(host, devDir, "class"))
	c.Driver = readDriverName(host, devDir)
	if _, err := host.Stat(filepath.Join(devDir, "physfn")); err == nil {
		c.IsVF = true
	}
	if c.Vendor == devices.VendorNVIDIA && !c.IsVF {
		c.Device = devices.Entry(c.DeviceID)
	}
	if v, ok := readUintAttr(host, devDir, "boot_vga"); ok {
		c.BootVGA = v != 0
	}
	if v, ok := readUintAttr(host, devDir, "sriov_totalvfs"); ok {
		c.HasSRIOV = true
		c.TotalVFs = int(v)
		if nv, ok := readUintAttr(host, devDir, "sriov_numvfs"); ok {
			c.NumVFs = int(nv)
		}
	}
	if v, ok := readUintAttr(host, devDir, "sriov_offset"); ok {
		c.SRIOVOffset = int(v)
	}
	if v, ok := readUintAttr(host, devDir, "sriov_stride"); ok {
		c.SRIOVStride = int(v)
	}
	if v, ok := readUintAttr(host, devDir, "ari_enabled"); ok {
		c.ARIEnabled = v != 0
	}
	if hwMap := readModuleHWTotalVFs(host); len(hwMap) > 0 {
		if hw, ok := hwMap[bdf]; ok {
			c.HWTotalVFs = hw
		} else {
			c.HWTotalVFs = readSRIOVHWTotalVFs(host, devDir)
		}
	} else {
		c.HWTotalVFs = readSRIOVHWTotalVFs(host, devDir)
	}
	c.LegacyHiddenSplice = readModuleLegacyBDFs(host)[bdf]
	readPCIResources(host, devDir, &c)

	// Upstream PCI bridge & rescan path.
	parentDir := filepath.Dir(realDir)
	if _, err := devices.ParseBDF(filepath.Base(parentDir)); err == nil {
		c.BridgeDir = parentDir
		rescan := filepath.Join(parentDir, "pci_bus", bdf.BusString(), "rescan")
		if _, err := host.Stat(rescan); err == nil {
			c.BridgeRescanPath = rescan
		} else {
			// Fallback to /sys/class/pci_bus/<bus>/rescan if present.
			alt := host.SysfsPath("class", "pci_bus", bdf.BusString(), "rescan")
			if _, err := host.Stat(alt); err == nil {
				c.BridgeRescanPath = alt
			}
		}
		if bridgeARIForwarding(host, parentDir) {
			c.ARICapable = true
		}
		c.ACSBridges = readUpstreamACSBridges(host, parentDir)
	}
	if c.ARIEnabled {
		c.ARICapable = true
	}

	// Scan sibling functions on the same PCI domain:bus.
	c.OccupiedFns.Set(int(bdf.Func))
	entries, err := host.ReadDir(host.SysfsPath("bus", "pci", "devices"))
	if err == nil {
		for _, de := range entries {
			other, err := devices.ParseBDF(de.Name())
			if err != nil || other.Domain != bdf.Domain || other.Bus != bdf.Bus || other == bdf {
				continue
			}
			odir := host.SysfsPath("bus", "pci", "devices", other.String())
			fn := FuncInfo{
				BDF:       other,
				Vendor:    uint16(readHexAttr(host, odir, "vendor")),
				DeviceID:  uint16(readHexAttr(host, odir, "device")),
				ClassCode: uint32(readHexAttr(host, odir, "class")),
				Driver:    readDriverName(host, odir),
			}
			if _, err := host.Stat(filepath.Join(odir, "physfn")); err == nil {
				fn.IsVF = true
			}
			if !fn.IsVF {
				c.OccupiedFns.Set(int(other.DevFn()))
			}
			if other.Slot == bdf.Slot && !fn.IsVF {
				c.Companions = append(c.Companions, fn)
			} else if other.Slot != bdf.Slot && !fn.IsVF {
				c.OtherBusDevices = append(c.OtherBusDevices, fn)
			}
		}
	}
	sort.Slice(c.Companions, func(i, j int) bool { return c.Companions[i].BDF.Compare(c.Companions[j].BDF) < 0 })
	sort.Slice(c.OtherBusDevices, func(i, j int) bool { return c.OtherBusDevices[i].BDF.Compare(c.OtherBusDevices[j].BDF) < 0 })
	return c
}

// ScanNVIDIAGPUs returns all NVIDIA physical GPU functions visible in sysfs, sorted by BDF.
func ScanNVIDIAGPUs(host sys.Host) []CardInfo {
	entries, err := host.ReadDir(host.SysfsPath("bus", "pci", "devices"))
	if err != nil {
		return nil
	}
	var out []CardInfo
	for _, de := range entries {
		bdf, err := devices.ParseBDF(de.Name())
		if err != nil {
			continue
		}
		c := InspectCard(host, bdf)
		if !c.Present || c.Vendor != devices.VendorNVIDIA || c.IsVF || !isNVIDIAGPUClass(c.ClassCode) {
			continue
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].BDF.Compare(out[j].BDF) < 0 })
	return out
}

func isNVIDIAGPUClass(classCode uint32) bool {
	c := classCode >> 8
	return c == pciClassVGA || c == pciClass3D || c == pciClassBridgeOther
}

// CheckRootPortSafety enforces Hard Safety Refusal #2: never remove a PF if its parent bus
// holds any non-companion device (different slot) or lacks a bridge rescan path.
func CheckRootPortSafety(card CardInfo) error {
	if len(card.OtherBusDevices) > 0 {
		others := make([]string, len(card.OtherBusDevices))
		for i, o := range card.OtherBusDevices {
			others[i] = fmt.Sprintf("%s (%04x:%04x)", o.BDF, o.Vendor, o.DeviceID)
		}
		return exitErr(ExitRefused,
			"%s: refusing PCI remove/rescan because bus %s is shared with non-companion device(s): %s; move the GPU to a dedicated PCIe slot/root port or exclude it with --gpu",
			card.BDF, card.BDF.BusString(), strings.Join(others, ", "))
	}
	if card.BridgeRescanPath == "" {
		return exitErr(ExitRefused,
			"%s: refusing PCI remove/rescan because no upstream PCI bridge rescan path was found",
			card.BDF)
	}
	return nil
}

// CheckBAR0Assigned enforces Hard Safety Refusal #5 for the physical function's BAR0.
func CheckBAR0Assigned(card CardInfo) error {
	if card.BAR0Known && !card.BAR0Assigned {
		return exitErr(ExitRefused,
			"%s: BAR0 is unassigned (0x0); enable Above 4G Decoding & ReBAR / SR-IOV in BIOS",
			card.BDF)
	}
	return nil
}

// CheckVFBarsAssigned enforces Hard Safety Refusal #5 for SR-IOV VF BARs after rescan.
func CheckVFBarsAssigned(card CardInfo) error {
	if card.HasSRIOV && card.VFBarsKnown && !card.VFBarsAssigned {
		return exitErr(ExitRefused,
			"%s: VF BAR0 is unassigned (0x0) after rescan; enable Above 4G Decoding & ReBAR / SR-IOV in BIOS, add pci=realloc, or lower vfs",
			card.BDF)
	}
	return nil
}

func prepareCardsPCI(ctx context.Context, host sys.Host, cfg config.Config, cards []CardInfo, lp LivepatchPlan, opts Options) error {
	return prepareCardsPCIWithRescan(ctx, host, cfg, cards, lp, nil, opts)
}

func prepareCardsPCIWithRescan(ctx context.Context, host sys.Host, cfg config.Config, cards []CardInfo, lp LivepatchPlan, forceRescan map[devices.BDF]bool, opts Options) error {
	for i := range cards {
		c := &cards[i]
		if err := CheckBAR0Assigned(*c); err != nil {
			return err
		}

		// Bloat #22 fix: automatically guard laptop GPUs against D3cold instead of refusing.
		ensureLaptopD3ColdGuard(host, cfg, *c, opts)

		mp := lp.CardPlans[c.BDF]
		needsRescan := c.NumVFs == 0 && (forceRescan[c.BDF] || !c.HasSRIOV ||
			(mp.UseVFCount && c.TotalVFs < mp.LivepatchVFs) ||
			(c.VFBarsKnown && !c.VFBarsAssigned))

		if needsRescan {
			if err := rescanCard(ctx, host, cfg, c, opts); err != nil {
				return err
			}
			// Re-apply D3cold guard after rescan: PCI remove/rescan recreates the PF's
			// struct pci_dev in Linux, resetting d3cold_allowed and power/control.
			ensureLaptopD3ColdGuard(host, cfg, *c, opts)
			// Verify PF BAR1 survived Arm B rescan; re-apply resource1_resize if the
			// rescan reverted BAR1 back to firmware default before nvidia.ko binds.
			if err := verifyPFBAR1AfterRescan(defaultPCIAccessor, host, cfg, c, opts); err != nil {
				return err
			}
		}

		if err := CheckBAR0Assigned(*c); err != nil {
			return err
		}
		if err := CheckVFBarsAssigned(*c); err != nil {
			return err
		}
	}
	return nil
}

type pciPMBackup struct {
	path string
	prev string
}

// pciAncestorBridges walks the resolved sysfs device path of bdf and returns
// every upstream PCIe bridge directory in top-down order (root port first,
// immediate parent bridge last). On minimal FakeHost trees where the device
// entry is not a deep symlink, falls back to fallbackBridgeDir if non-empty.
func pciAncestorBridges(host sys.Host, bdf devices.BDF, fallbackBridgeDir string) []string {
	devDir := host.SysfsPath("bus", "pci", "devices", bdf.String())
	var bottomUp []string
	if realDir, err := host.Realpath(devDir); err == nil {
		dir := filepath.Dir(realDir)
		for depth := 0; depth < 16 && dir != "" && dir != "/" && dir != "."; depth++ {
			if _, err := devices.ParseBDF(filepath.Base(dir)); err != nil {
				break
			}
			bottomUp = append(bottomUp, dir)
			next := filepath.Dir(dir)
			if next == dir {
				break
			}
			dir = next
		}
	}
	if len(bottomUp) == 0 && fallbackBridgeDir != "" {
		return []string{fallbackBridgeDir}
	}
	for i, j := 0, len(bottomUp)-1; i < j; i, j = i+1, j-1 {
		bottomUp[i], bottomUp[j] = bottomUp[j], bottomUp[i]
	}
	return bottomUp
}

// wakePCIAncestors walks every PCIe ancestor bridge of bdf top-down and writes
// "on" to each bridge's power/control file so intermediate switch downstream
// ports (PLX/Broadcom) cannot sit in D3hot during BAR0 or PCI rescan operations.
// Returns a callback that restores any modified power/control values bottom-up.
func wakePCIAncestors(host sys.Host, bdf devices.BDF) func() {
	return wakePCIAncestorsWithFallback(host, bdf, "")
}

func wakePCIAncestorsWithFallback(host sys.Host, bdf devices.BDF, fallbackBridgeDir string) func() {
	bridges := pciAncestorBridges(host, bdf, fallbackBridgeDir)
	var saved []pciPMBackup
	for _, dir := range bridges {
		pmPath := filepath.Join(dir, "power", "control")
		if v, err := sys.ReadTrimmed(host, pmPath); err == nil {
			if v != "on" {
				saved = append(saved, pciPMBackup{path: pmPath, prev: v})
				_ = host.WriteFile(pmPath, []byte("on"), 0o644)
			}
		} else if _, serr := host.Stat(pmPath); serr == nil {
			_ = host.WriteFile(pmPath, []byte("on"), 0o644)
		}
	}
	return func() {
		for i := len(saved) - 1; i >= 0; i-- {
			_ = host.WriteFile(saved[i].path, []byte(saved[i].prev), 0o644)
		}
	}
}

// findBusForeignDevices inspects the sysfs vendor file of every peer PCI
// function sharing pf's secondary bus (0000:<bus>:*), returning sorted
// descriptions of any peer whose present vendor ID is not NVIDIA (0x10de).
func findBusForeignDevices(host sys.Host, pf devices.BDF) []string {
	entries, err := host.ReadDir(host.SysfsPath("bus", "pci", "devices"))
	if err != nil {
		return nil
	}
	var foreign []string
	for _, de := range entries {
		other, err := devices.ParseBDF(de.Name())
		if err != nil || other.Domain != pf.Domain || other.Bus != pf.Bus || other == pf {
			continue
		}
		rawVendor, err := sys.ReadTrimmed(host, host.SysfsPath("bus", "pci", "devices", other.String(), "vendor"))
		if err != nil || rawVendor == "" {
			// Absent vendor file on synthetic test peers is not treated as a foreign device.
			continue
		}
		v, err := strconv.ParseUint(rawVendor, 0, 16)
		if err != nil || uint16(v) != devices.VendorNVIDIA {
			foreign = append(foreign, fmt.Sprintf("%s (vendor=%s)", other, rawVendor))
		}
	}
	sort.Strings(foreign)
	return foreign
}

// checkBusForeignDevices inspects the sysfs vendor file of every peer PCI
// function sharing pf's secondary bus (0000:<bus>:*). It refuses with
// ExitRefused if any peer has a present vendor ID other than NVIDIA (0x10de)
// so remove/rescan can never yank an NVMe, NIC, or USB controller sharing the bus.
func checkBusForeignDevices(host sys.Host, pf devices.BDF) error {
	if foreign := findBusForeignDevices(host, pf); len(foreign) > 0 {
		return exitErr(ExitRefused,
			"%s: refusing PCI remove/rescan because secondary bus %s has non-NVIDIA device(s): %s; move the GPU to a dedicated PCIe slot/root port or exclude it with --gpu",
			pf, pf.BusString(), strings.Join(foreign, ", "))
	}
	return nil
}

func disableDirD3Cold(host sys.Host, dir string) {
	if dir == "" {
		return
	}
	if _, err := host.Stat(filepath.Join(dir, "d3cold_allowed")); err == nil {
		_ = host.WriteFile(filepath.Join(dir, "d3cold_allowed"), []byte("0"), 0o644)
	}
	if _, err := host.Stat(filepath.Join(dir, "power", "control")); err == nil {
		_ = host.WriteFile(filepath.Join(dir, "power", "control"), []byte("on"), 0o644)
	}
}

func ensureLaptopD3ColdGuard(host sys.Host, cfg config.Config, card CardInfo, opts Options) {
	if !card.Device.Laptop && !cfg.D3ColdOff {
		return
	}
	devDir := host.SysfsPath("bus", "pci", "devices", card.BDF.String())
	if card.Device.Laptop {
		opts.logf("%s: laptop GPU (%s) detected; setting d3cold_allowed=0 and power/control=on on GPU and parent bridge automatically",
			card.BDF, card.Device.Name)
	}
	if opts.DryRun {
		opts.logf("[dry-run] %s: would write d3cold_allowed=0 and power/control=on on GPU and parent bridge", card.BDF)
		return
	}
	disableDirD3Cold(host, devDir)
	for _, bridgeDir := range pciAncestorBridges(host, card.BDF, card.BridgeDir) {
		disableDirD3Cold(host, bridgeDir)
	}
}

// rescanCard performs a single empty-bus remove + upstream bridge rescan for one GPU slot.
func rescanCard(ctx context.Context, host sys.Host, cfg config.Config, card *CardInfo, opts Options) error {
	if err := CheckRootPortSafety(*card); err != nil {
		return err
	}
	if err := checkBusForeignDevices(host, card.BDF); err != nil {
		return err
	}
	if opts.DryRun {
		opts.logf("[dry-run] %s: would unbind %d companion(s), remove PF, and rescan %s",
			card.BDF, len(card.Companions), card.BridgeRescanPath)
		return nil
	}

	// Release firmware framebuffer on boot GPU before removing the PF.
	if card.BootVGA {
		if err := handoffFirmwareFB(host, cfg, *card, opts); err != nil {
			return err
		}
	}

	// Hold every upstream PCIe ancestor bridge awake (top-down) during remove/rescan so the PF returns cleanly.
	restoreAncestors := wakePCIAncestorsWithFallback(host, card.BDF, card.BridgeDir)
	restoreBridgePM := func() {
		if card.Device.Laptop || cfg.D3ColdOff {
			return
		}
		restoreAncestors()
	}

	// Bloat #19 fix: unbind ALL companion functions on the PF's PCI slot (HDMI audio, USB-C, UCSI).
	for _, comp := range card.Companions {
		if comp.Driver == "" {
			continue
		}
		unbind := host.SysfsPath("bus", "pci", "devices", comp.BDF.String(), "driver", "unbind")
		opts.logf("%s: unbinding companion %s from %s", card.BDF, comp.BDF, comp.Driver)
		if err := host.WriteFile(unbind, []byte(comp.BDF.String()), 0o644); err != nil {
			opts.warnf("%s: unbind companion %s failed: %v", card.BDF, comp.BDF, err)
		}
	}

	// Unbind PF itself if bound to a driver before removal.
	if card.Driver != "" {
		unbind := host.SysfsPath("bus", "pci", "devices", card.BDF.String(), "driver", "unbind")
		_ = host.WriteFile(unbind, []byte(card.BDF.String()), 0o644)
	}

	// Write prepare-attempt guard before removing the PF.
	attemptPath := rootRel(host, config.PrepareAttemptPath)
	bootID, _ := host.BootID()
	_ = host.MkdirAll(filepath.Dir(attemptPath), 0o755)
	_ = host.AtomicWriteFile(attemptPath, config.FormatPrepareAttempt(config.PrepareAttempt{
		BootID: bootID,
		Reason: "remove-rescan:" + card.BDF.String(),
	}), 0o644)

	extendTimeout(host, opts.RescanWait)
	for _, comp := range card.Companions {
		_ = host.WriteFile(host.SysfsPath("bus", "pci", "devices", comp.BDF.String(), "remove"), []byte("1"), 0o644)
	}
	opts.logf("%s: removing PF and triggering single rescan via %s", card.BDF, card.BridgeRescanPath)
	if err := host.WriteFile(host.SysfsPath("bus", "pci", "devices", card.BDF.String(), "remove"), []byte("1"), 0o644); err != nil {
		restoreBridgePM()
		return exitErr(ExitFail, "%s: failed to write PCI remove: %v", card.BDF, err)
	}
	if err := host.WriteFile(card.BridgeRescanPath, []byte("1"), 0o644); err != nil {
		restoreBridgePM()
		return exitErr(ExitColdCycle, "%s: bridge rescan write failed: %v", card.BDF, err)
	}

	// Wait for the PF to reappear in sysfs.
	pfDir := host.SysfsPath("bus", "pci", "devices", card.BDF.String())
	deadline := host.Now().Add(opts.RescanWait)
	returned := false
	for {
		if _, err := host.Stat(pfDir); err == nil {
			returned = true
			break
		}
		if !host.Now().Before(deadline) {
			break
		}
		host.Sleep(opts.PollInterval)
	}
	restoreBridgePM()

	if !returned {
		return exitErr(ExitColdCycle,
			"%s: PF did not return within %s after bus rescan; cold power cycle required",
			card.BDF, opts.RescanWait)
	}
	_ = host.Remove(attemptPath)

	wasARIUnlocked := card.ARIUnlocked
	savedFBTotalMiB := card.FBTotalMiB
	savedPFBAR1TargetMiB := card.PFBAR1TargetMiB
	savedPFBAR1Armed0x610 := card.PFBAR1Armed0x610
	*card = InspectCard(host, card.BDF)
	if wasARIUnlocked {
		card.ARIUnlocked = true
	}
	if savedFBTotalMiB > 0 {
		card.FBTotalMiB = savedFBTotalMiB
	}
	card.PFBAR1TargetMiB = savedPFBAR1TargetMiB
	card.PFBAR1Armed0x610 = savedPFBAR1Armed0x610
	return nil
}

func reprobeCompanions(host sys.Host, card CardInfo, opts Options) {
	if opts.DryRun {
		return
	}
	probePath := host.SysfsPath("bus", "pci", "drivers_probe")
	for _, comp := range card.Companions {
		if comp.Driver == "" {
			_ = host.WriteFile(probePath, []byte(comp.BDF.String()), 0o644)
		}
	}
}

func readDriverName(host sys.Host, devDir string) string {
	target, err := host.Readlink(filepath.Join(devDir, "driver"))
	if err != nil || target == "" {
		return ""
	}
	return filepath.Base(target)
}

func readHexAttr(host sys.Host, dir, name string) uint64 {
	s, err := sys.ReadTrimmed(host, filepath.Join(dir, name))
	if err != nil || s == "" {
		return 0
	}
	v, err := strconv.ParseUint(s, 0, 64)
	if err != nil {
		return 0
	}
	return v
}

func readUintAttr(host sys.Host, dir, name string) (uint64, bool) {
	s, err := sys.ReadTrimmed(host, filepath.Join(dir, name))
	if err != nil || s == "" {
		return 0, false
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// readPCIResources parses <pf>/resource: line 0 = BAR0, lines 7..12 = SR-IOV VF BARs.
func readPCIResources(host sys.Host, devDir string, card *CardInfo) {
	data, err := host.ReadFile(filepath.Join(devDir, "resource"))
	if err != nil {
		return
	}
	vfAssigned := false
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	for i, line := range lines {
		if i > 12 {
			break
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			break
		}
		start, err1 := strconv.ParseUint(fields[0], 0, 64)
		end, err2 := strconv.ParseUint(fields[1], 0, 64)
		if err1 != nil || err2 != nil {
			break
		}
		assigned := start != 0 || end != 0
		if i == 0 {
			card.BAR0Known = true
			card.BAR0Assigned = assigned
		} else if i == 1 {
			card.BAR1Known = true
			if assigned && end >= start {
				card.BAR1Size = end - start + 1
			}
		} else if i >= 7 {
			vfAssigned = vfAssigned || assigned
		}
		if i == 12 {
			card.VFBarsKnown = true
			card.VFBarsAssigned = vfAssigned
		}
	}
}

// readModuleHWTotalVFs parses /sys/module/geforce_sriov/parameters/hw_totalvfs
// ("address=N,...") recorded by the pci_bus_set_ops helper before intercepting
// PCI config space reads.
func readModuleHWTotalVFs(host sys.Host) map[devices.BDF]int {
	if !moduleLoaded(host, "geforce_sriov") {
		return nil
	}
	raw, err := sys.ReadTrimmed(host, host.SysfsPath("module", "geforce_sriov", "parameters", "hw_totalvfs"))
	if err != nil || raw == "" {
		return nil
	}
	out := make(map[devices.BDF]int)
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		addrStr, valStr, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		bdf, err := devices.ParseBDF(strings.TrimSpace(addrStr))
		if err != nil {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(valStr))
		if err != nil || n < 0 {
			continue
		}
		out[bdf] = n
	}
	return out
}

// readModuleLegacyBDFs parses /sys/module/geforce_sriov/parameters/bdfs
// (comma-separated BDF list) for PFs whose hidden SR-IOV capability is being
// spliced into the PCIe extended capability chain by geforce_sriov.
func readModuleLegacyBDFs(host sys.Host) map[devices.BDF]bool {
	out := make(map[devices.BDF]bool)
	if !moduleLoaded(host, "geforce_sriov") {
		return out
	}
	raw, err := sys.ReadTrimmed(host, host.SysfsPath("module", "geforce_sriov", "parameters", "bdfs"))
	if err != nil || raw == "" {
		return out
	}
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		bdf, err := devices.ParseBDF(entry)
		if err != nil {
			continue
		}
		out[bdf] = true
	}
	return out
}

// readSRIOVHWTotalVFs walks the standard PCIe extended capability chain (0x100+) for SR-IOV (0x0010).
func readSRIOVHWTotalVFs(host sys.Host, devDir string) int {
	cfg, err := host.ReadFile(filepath.Join(devDir, "config"))
	if err != nil || len(cfg) < 0x104 {
		return 0
	}
	pos := 0x100
	for guard := 0; guard < 96 && pos >= 0x100 && pos+4 <= len(cfg); guard++ {
		hdr := uint32(cfg[pos]) | uint32(cfg[pos+1])<<8 | uint32(cfg[pos+2])<<16 | uint32(cfg[pos+3])<<24
		if hdr == 0 || hdr == 0xffffffff {
			return 0
		}
		if (hdr & 0xffff) == devices.ExtCapIDSRIOV {
			if pos+0x10 <= len(cfg) {
				return int(uint16(cfg[pos+0x0e]) | uint16(cfg[pos+0x0f])<<8)
			}
			return 0
		}
		pos = int((hdr >> 20) & 0xffc)
	}
	return 0
}

// bridgeARIForwarding inspects PCIe DevCap2 bit 5 (ARI Forwarding Supported) on the upstream bridge.
func bridgeARIForwarding(host sys.Host, bridgeDir string) bool {
	cfg, err := host.ReadFile(filepath.Join(bridgeDir, "config"))
	if err != nil || len(cfg) < 256 || (cfg[0x06]&0x10) == 0 {
		return false
	}
	pos := int(cfg[0x34] & 0xfc)
	for guard := 0; guard < 48 && pos >= 0x40 && pos+0x28 <= len(cfg); guard++ {
		if cfg[pos] == 0x10 {
			devcap2 := uint32(cfg[pos+0x24]) | uint32(cfg[pos+0x25])<<8 | uint32(cfg[pos+0x26])<<16 | uint32(cfg[pos+0x27])<<24
			return ((devcap2 >> 5) & 1) != 0
		}
		pos = int(cfg[pos+1] & 0xfc)
	}
	return false
}

// readUpstreamACSBridges walks upstream PCI bridges from startBridgeDir and
// reports every bridge whose PCIe ACS extended capability (0x000d) has any
// P2P-redirect bit (ReqRedir/CmpltRedir/UpstreamFwd) enabled.
func readUpstreamACSBridges(host sys.Host, startBridgeDir string) []ACSBridgeInfo {
	var out []ACSBridgeInfo
	dir := startBridgeDir
	for depth := 0; depth < 8 && dir != "" && dir != "/" && dir != "."; depth++ {
		bdf, err := devices.ParseBDF(filepath.Base(dir))
		if err != nil {
			break
		}
		if capOff, ctl, ok := readBridgeACSCtl(host, dir); ok && ctl&acsP2PRedirectMask != 0 {
			out = append(out, ACSBridgeInfo{
				BDF:       bdf,
				CapOffset: capOff,
				ACSCtl:    ctl,
			})
		}
		next := filepath.Dir(dir)
		if next == dir {
			break
		}
		dir = next
	}
	return out
}

func readBridgeACSCtl(host sys.Host, bridgeDir string) (capOff int, acsCtl uint16, ok bool) {
	cfg, err := host.ReadFile(filepath.Join(bridgeDir, "config"))
	if err != nil || len(cfg) < 0x108 {
		return 0, 0, false
	}
	pos := 0x100
	for guard := 0; guard < 96 && pos >= 0x100 && pos+8 <= len(cfg); guard++ {
		hdr := uint32(cfg[pos]) | uint32(cfg[pos+1])<<8 | uint32(cfg[pos+2])<<16 | uint32(cfg[pos+3])<<24
		if hdr == 0 || hdr == 0xffffffff {
			return 0, 0, false
		}
		if (hdr & 0xffff) == extCapIDACS {
			ctl := uint16(cfg[pos+6]) | uint16(cfg[pos+7])<<8
			return pos, ctl, true
		}
		pos = int((hdr >> 20) & 0xffc)
	}
	return 0, 0, false
}
