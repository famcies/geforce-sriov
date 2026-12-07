package activate

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const (
	retypePath = "geforce-sriov-retype.path"
)

type heterogeneousMode int

const (
	hetUnknown heterogeneousMode = iota
	hetNotSupported
	hetDisabled
	hetEnabled
)

func (m heterogeneousMode) String() string {
	switch m {
	case hetNotSupported:
		return "Not Supported"
	case hetDisabled:
		return "Disabled"
	case hetEnabled:
		return "Enabled"
	default:
		return "Unknown"
	}
}

// VFParam aliases config.VFParam so activate and modprobe share one
// single definition and formatter with zero drift.
type VFParam = config.VFParam

// ListVFs returns all virtual function BDFs currently attached to pf via virtfn* symlinks,
// ordered by virtfn index (0, 1, ...).
func ListVFs(host sys.Host, pf devices.BDF) []devices.BDF {
	devDir := host.SysfsPath("bus", "pci", "devices", pf.String())
	entries, err := host.ReadDir(devDir)
	if err != nil {
		return nil
	}
	type indexedVF struct {
		idx int
		bdf devices.BDF
	}
	var found []indexedVF
	for _, de := range entries {
		name := de.Name()
		if !strings.HasPrefix(name, "virtfn") {
			continue
		}
		idx, err := strconv.Atoi(strings.TrimPrefix(name, "virtfn"))
		if err != nil || idx < 0 {
			continue
		}
		target, err := host.Readlink(filepath.Join(devDir, name))
		if err != nil {
			continue
		}
		bdf, err := devices.ParseBDF(filepath.Base(target))
		if err != nil {
			continue
		}
		found = append(found, indexedVF{idx: idx, bdf: bdf})
	}
	sort.Slice(found, func(i, j int) bool { return found[i].idx < found[j].idx })
	out := make([]devices.BDF, len(found))
	for i, f := range found {
		out[i] = f.bdf
	}
	return out
}

// IsVFActiveInVM enforces Hard Safety Refusal #3: detects whether vf is currently bound to
// vfio-pci or held by a live QEMU process (matching full BDF, short BDF, or any child mdev
// UUID in /proc/*/cmdline). Never reset or retype an active VF!
func IsVFActiveInVM(host sys.Host, vf devices.BDF) (bool, string) {
	vfStr := vf.String()
	vfShort := fmt.Sprintf("%02x:%02x.%x", vf.Bus, vf.Slot, vf.Func)
	devDir := host.SysfsPath("bus", "pci", "devices", vfStr)
	if drv := readDriverName(host, devDir); drv == "vfio-pci" {
		return true, fmt.Sprintf("VF %s is bound to vfio-pci (active VM)", vfStr)
	}

	childMdevs := listVFChildMdevUUIDs(host, devDir)

	// Check live QEMU command lines under /proc/<pid>/cmdline.
	if procs, err := host.ReadDir(host.ProcPath()); err == nil {
		for _, de := range procs {
			if _, err := strconv.Atoi(de.Name()); err != nil {
				continue
			}
			raw, err := host.ReadFile(host.ProcPath(de.Name(), "cmdline"))
			if err != nil || len(raw) == 0 {
				continue
			}
			cmd := strings.ReplaceAll(string(raw), "\x00", " ")
			if !strings.Contains(cmd, "qemu") {
				continue
			}
			if cmdlineMatchesBDF(cmd, vfStr, vfShort, vf.Domain) {
				return true, fmt.Sprintf("VF %s is held by running QEMU process pid %s", vfStr, de.Name())
			}
			for _, uuid := range childMdevs {
				if strings.Contains(cmd, uuid) {
					return true, fmt.Sprintf("VF %s (mdev %s) is held by running QEMU process pid %s", vfStr, uuid, de.Name())
				}
			}
		}
	}
	return false, ""
}

// cmdlineMatchesBDF reports whether cmd contains fullBDF (e.g. "0000:2b:00.2") or,
// for domain 0, an unambiguous short BDF (e.g. "host=2b:00.2") that is not part of a
// different PCI domain like "0001:2b:00.2".
func cmdlineMatchesBDF(cmd, fullBDF, shortBDF string, domain uint32) bool {
	if strings.Contains(cmd, fullBDF) {
		return true
	}
	if domain != 0 {
		return false
	}
	for start := 0; start < len(cmd); {
		idx := strings.Index(cmd[start:], shortBDF)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(shortBDF)
		prevOK := pos == 0 || isShortBDFPrevDelimiter(cmd[pos-1])
		nextOK := end == len(cmd) || isShortBDFNextDelimiter(cmd[end])
		if prevOK && nextOK {
			return true
		}
		start = pos + 1
	}
	return false
}

func isShortBDFPrevDelimiter(c byte) bool {
	// Deliberately excludes ':' and hex digits so "0001:2b:00.2" cannot match "0000:2b:00.2".
	return c == ' ' || c == '\t' || c == '=' || c == ',' || c == '/'
}

func isShortBDFNextDelimiter(c byte) bool {
	return c == ' ' || c == '\t' || c == ',' || c == '/' || c == '\n' || c == '\r'
}

// listVFChildMdevUUIDs discovers active mediated device UUIDs attached to a VF via
// `<vf>/mdev_supported_types/*/devices/<uuid>` and direct `<vf>/<uuid>` entries.
func listVFChildMdevUUIDs(host sys.Host, devDir string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(name string) {
		if isUUIDString(name) && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}

	typesDir := filepath.Join(devDir, "mdev_supported_types")
	if typeEntries, err := host.ReadDir(typesDir); err == nil {
		for _, te := range typeEntries {
			devEntries, err := host.ReadDir(filepath.Join(typesDir, te.Name(), "devices"))
			if err != nil {
				continue
			}
			for _, de := range devEntries {
				add(de.Name())
			}
		}
	}

	if vfEntries, err := host.ReadDir(devDir); err == nil {
		for _, e := range vfEntries {
			add(e.Name())
		}
	}
	return out
}

func isUUIDString(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		c := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// isPVEReserved reports whether Proxmox has reserved vf in pci-id-reservations.
func isPVEReserved(host sys.Host, vf devices.BDF) bool {
	vfStr := vf.String()
	for _, rel := range []string{"/run/qemu-server/pci-id-reservations", "/var/run/qemu-server/pci-id-reservations"} {
		data, err := host.ReadFile(rootRel(host, rel))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, vfStr+" ") || strings.TrimSpace(line) == vfStr {
				return true
			}
		}
	}
	return false
}

// enableCardsVFs enables SR-IOV VFs for every selected card with sriov_numvfs == 0
// (never runs sriov-manage -d!) and loads nvidia_vgpu_vfio.
func enableCardsVFs(ctx context.Context, host sys.Host, cfg config.Config, cards []CardInfo, lp LivepatchPlan, opts Options) error {
	for i := range cards {
		c := &cards[i]
		want := cfg.VFsFor(c.BDF)
		if mp, ok := lp.CardPlans[c.BDF]; ok && mp.MaxVFs > 0 && want > mp.MaxVFs {
			opts.warnf("%s: configured %d VFs exceeds hardware ceiling %d; clamping to %d", c.BDF, want, mp.MaxVFs, mp.MaxVFs)
			want = mp.MaxVFs
		}
		if err := enableCardVFs(ctx, host, cfg, c, want, opts); err != nil {
			return err
		}
	}
	return loadKernelModule(ctx, host, "nvidia_vgpu_vfio", nil, opts)
}

func useCustomSRIOVManage(cfg config.Config) bool {
	return cfg.SRIOVManage != "" && cfg.SRIOVManage != config.DefaultSRIOVTool
}

func enableCardVFs(ctx context.Context, host sys.Host, cfg config.Config, card *CardInfo, wantVFs int, opts Options) error {
	if card.NumVFs > 0 {
		opts.logf("%s: %d VF(s) already enabled; skipping VF enable", card.BDF, card.NumVFs)
		if opts.DryRun {
			return nil
		}
		if !useCustomSRIOVManage(cfg) {
			if err := ensureCardAndVFsBoundToNvidia(host, card, opts); err != nil {
				return err
			}
		}
		reprobeCompanions(host, *card, opts)
		return nil
	}
	if opts.DryRun {
		if useCustomSRIOVManage(cfg) {
			opts.logf("[dry-run] %s: would enable %d VF(s) via %s -e %s", card.BDF, wantVFs, cfg.SRIOVManage, card.BDF)
		} else {
			opts.logf("[dry-run] %s: would enable %d VF(s) natively via pci-pf-stub", card.BDF, wantVFs)
		}
		return nil
	}

	extendTimeout(host, opts.EnableRetryWait+opts.VFBindWait)

	if useCustomSRIOVManage(cfg) {
		if card.Driver != "nvidia" {
			return exitErr(ExitRefused, "%s: bound to %q, not nvidia (load NVIDIA host driver first)", card.BDF, card.Driver)
		}
		if err := enableCardVFsExternal(ctx, host, cfg.SRIOVManage, card, wantVFs, opts); err != nil {
			return err
		}
	} else {
		if err := enableCardVFsNative(ctx, host, card, wantVFs, opts); err != nil {
			return err
		}
	}

	// Verify VFs appeared and are bound to nvidia.
	deadline := host.Now().Add(opts.VFBindWait)
	for {
		*card = InspectCard(host, card.BDF)
		if card.NumVFs > 0 && card.Driver == "nvidia" && allVFsBoundToNvidia(host, card.BDF, card.NumVFs) {
			break
		}
		if !host.Now().Before(deadline) {
			return exitErr(ExitFail, "%s: VFs did not come up on nvidia (sriov_numvfs=%d of %d, driver=%q)",
				card.BDF, card.NumVFs, card.TotalVFs, card.Driver)
		}
		host.Sleep(opts.PollInterval)
	}

	reprobeCompanions(host, *card, opts)
	opts.logf("%s: %d VF(s) enabled and bound to nvidia", card.BDF, card.NumVFs)
	return nil
}

func enableCardVFsExternal(ctx context.Context, host sys.Host, tool string, card *CardInfo, wantVFs int, opts Options) error {
	_, toolErr := host.Stat(rootRel(host, tool))
	if toolErr == nil {
		// Explicit custom sriov_manage override with bounded retry on unbindLock contention.
		deadline := host.Now().Add(opts.EnableRetryWait)
		for tries := 1; ; tries++ {
			opts.logf("%s -e %s", tool, card.BDF)
			res, err := host.Run(ctx, tool, "-e", card.BDF.String())
			*card = InspectCard(host, card.BDF)
			if err == nil && res.ExitCode == 0 {
				return nil
			}
			if card.NumVFs > 0 || card.Driver != "nvidia" {
				return nil
			}
			if !host.Now().Before(deadline) {
				return exitErr(ExitFail, "%s: %s -e failed after %d attempt(s): %s",
					card.BDF, tool, tries, strings.TrimSpace(res.Stderr))
			}
			host.Sleep(opts.PollInterval)
		}
	}

	// Fallback if custom sriov_manage path is absent: write sriov_numvfs directly.
	n := resolveEnableVFCount(host, card, wantVFs)
	numvfsPath := host.SysfsPath("bus", "pci", "devices", card.BDF.String(), "sriov_numvfs")
	opts.logf("%s: %s not found; writing %d to sriov_numvfs", card.BDF, tool, n)
	if err := host.WriteFile(numvfsPath, []byte(strconv.Itoa(n)), 0o644); err != nil {
		return exitErr(ExitFail, "%s: writing sriov_numvfs=%d failed: %v", card.BDF, n, err)
	}
	return nil
}

func resolveEnableVFCount(host sys.Host, card *CardInfo, wantVFs int) int {
	pfDir := host.SysfsPath("bus", "pci", "devices", card.BDF.String())
	totalVFs := card.TotalVFs
	if v, ok := readUintAttr(host, pfDir, "sriov_totalvfs"); ok && v > 0 {
		totalVFs = int(v)
	}
	if totalVFs > 0 {
		if wantVFs > 0 && wantVFs < totalVFs {
			return wantVFs
		}
		return totalVFs
	}
	return wantVFs
}

// enableCardVFsNative enables SR-IOV VFs directly through pci-pf-stub and sysfs
// without invoking NVIDIA's sriov-manage shell script, so sibling companion
// functions (such as .1 HDMI audio) are never unbound or raced during enable.
func enableCardVFsNative(ctx context.Context, host sys.Host, card *CardInfo, wantVFs int, opts Options) error {
	pfStr := card.BDF.String()
	pfDir := host.SysfsPath("bus", "pci", "devices", pfStr)
	pfStubDir := host.SysfsPath("bus", "pci", "drivers", "pci-pf-stub")
	nvidiaDrvDir := host.SysfsPath("bus", "pci", "drivers", "nvidia")

	if card.Driver != "" && card.Driver != "nvidia" && card.Driver != "pci-pf-stub" {
		return exitErr(ExitRefused, "%s: bound to %q, not nvidia (load NVIDIA host driver first)", card.BDF, card.Driver)
	}
	if card.Driver == "" {
		if _, err := host.Stat(nvidiaDrvDir); err != nil {
			return exitErr(ExitRefused, "%s: bound to %q, not nvidia (load NVIDIA host driver first)", card.BDF, card.Driver)
		}
	}

	// 2. Ensure pci-pf-stub driver is available.
	if _, err := host.Stat(pfStubDir); err != nil {
		res, merr := host.Run(ctx, "modprobe", "pci-pf-stub")
		if merr != nil || res.ExitCode != 0 {
			return exitErr(ExitFail, "%s: modprobe pci-pf-stub failed: %v (%s)", card.BDF, merr, strings.TrimSpace(res.Stderr))
		}
		if _, err := host.Stat(pfStubDir); err != nil {
			return exitErr(ExitFail, "%s: pci-pf-stub driver sysfs path %s missing after modprobe", card.BDF, pfStubDir)
		}
	}

	// 3. If PF is bound to nvidia: pause nvidia-xid-logd if active, acquire unbindLock, unbind PF.
	stoppedXidLogd := false
	restartXidLogd := func() {
		if stoppedXidLogd {
			stoppedXidLogd = false
			_, _ = host.Run(ctx, "systemctl", "start", "nvidia-xid-logd.service")
		}
	}
	defer restartXidLogd()

	if readDriverName(host, pfDir) == "nvidia" {
		if active, err := host.IsUnitActive(ctx, "nvidia-xid-logd.service"); err == nil && active {
			if res, err := host.Run(ctx, "systemctl", "stop", "nvidia-xid-logd.service"); err == nil && res.ExitCode == 0 {
				stoppedXidLogd = true
			}
		}

		unbindLockPath := host.ProcPath("driver", "nvidia", "gpus", pfStr, "unbindLock")
		if _, err := host.Stat(unbindLockPath); err == nil {
			deadline := host.Now().Add(opts.EnableRetryWait)
			locked := false
			var lastVal string
			var lastErr error
			for {
				lastErr = host.WriteFile(unbindLockPath, []byte("1"), 0o644)
				if lastErr == nil {
					if val, rerr := sys.ReadTrimmed(host, unbindLockPath); rerr == nil && val == "1" {
						locked = true
						break
					} else {
						lastVal = val
						lastErr = rerr
					}
				}
				if !host.Now().Before(deadline) {
					break
				}
				host.Sleep(opts.PollInterval)
			}
			if !locked {
				return exitErr(ExitFail, "%s: failed to acquire nvidia unbindLock (%s readback=%q, err=%v)",
					card.BDF, unbindLockPath, lastVal, lastErr)
			}
		}

		if err := host.WriteFile(filepath.Join(nvidiaDrvDir, "unbind"), []byte(pfStr), 0o644); err != nil {
			return exitErr(ExitFail, "%s: failed to unbind PF from nvidia: %v", card.BDF, err)
		}
	}

	// 4. Bind PF to pci-pf-stub via driver_override (falling back to new_id).
	overridePath := filepath.Join(pfDir, "driver_override")
	clearOverride := func() {
		if _, err := host.Stat(overridePath); err == nil {
			_ = host.WriteFile(overridePath, []byte("\n"), 0o644)
		}
	}
	usedNewID := false
	idPair := fmt.Sprintf("%04x %04x", card.Vendor, card.DeviceID)
	cleanupPFStub := func() {
		if readDriverName(host, pfDir) == "pci-pf-stub" {
			_ = host.WriteFile(filepath.Join(pfStubDir, "unbind"), []byte(pfStr), 0o644)
		}
		clearOverride()
		if usedNewID {
			usedNewID = false
			_ = host.WriteFile(filepath.Join(pfStubDir, "remove_id"), []byte(idPair), 0o644)
		}
	}

	if readDriverName(host, pfDir) != "pci-pf-stub" {
		if _, err := host.Stat(overridePath); err == nil {
			if err := host.WriteFile(overridePath, []byte("pci-pf-stub\n"), 0o644); err == nil {
				_ = host.WriteFile(host.SysfsPath("bus", "pci", "drivers_probe"), []byte(pfStr), 0o644)
				if readDriverName(host, pfDir) != "pci-pf-stub" {
					_ = host.WriteFile(filepath.Join(pfStubDir, "bind"), []byte(pfStr), 0o644)
				}
			}
		}
		if readDriverName(host, pfDir) != "pci-pf-stub" {
			clearOverride()
			if err := host.WriteFile(filepath.Join(pfStubDir, "new_id"), []byte(idPair), 0o644); err == nil {
				usedNewID = true
			}
			if readDriverName(host, pfDir) != "pci-pf-stub" {
				_ = host.WriteFile(filepath.Join(pfStubDir, "bind"), []byte(pfStr), 0o644)
			}
		}
		if readDriverName(host, pfDir) != "pci-pf-stub" {
			cleanupPFStub()
			_ = bindPCIDeviceToDriver(host, card.BDF, "nvidia")
			return exitErr(ExitFail, "%s: failed to bind PF to pci-pf-stub (driver=%q)", card.BDF, readDriverName(host, pfDir))
		}
	}

	// 5. Brief settle, then write sriov_numvfs.
	if opts.VFSettleWait > 0 {
		host.Sleep(opts.VFSettleWait)
	}
	n := resolveEnableVFCount(host, card, wantVFs)
	if n <= 0 {
		cleanupPFStub()
		_ = bindPCIDeviceToDriver(host, card.BDF, "nvidia")
		return exitErr(ExitFail, "%s: cannot enable %d VFs (sriov_totalvfs=%d)", card.BDF, n, card.TotalVFs)
	}
	opts.logf("%s: enabling %d VF(s) natively via pci-pf-stub", card.BDF, n)
	if err := host.WriteFile(filepath.Join(pfDir, "sriov_numvfs"), []byte(strconv.Itoa(n)), 0o644); err != nil {
		cleanupPFStub()
		_ = bindPCIDeviceToDriver(host, card.BDF, "nvidia")
		return exitErr(ExitFail, "%s: writing sriov_numvfs=%d failed: %v", card.BDF, n, err)
	}

	// 6. Unbind PF from pci-pf-stub, clear driver_override, and restore remove_id if used.
	if readDriverName(host, pfDir) == "pci-pf-stub" {
		if err := host.WriteFile(filepath.Join(pfStubDir, "unbind"), []byte(pfStr), 0o644); err != nil {
			clearOverride()
			if usedNewID {
				_ = host.WriteFile(filepath.Join(pfStubDir, "remove_id"), []byte(idPair), 0o644)
			}
			return exitErr(ExitFail, "%s: failed to unbind PF from pci-pf-stub: %v", card.BDF, err)
		}
	}
	clearOverride()
	if usedNewID {
		usedNewID = false
		_ = host.WriteFile(filepath.Join(pfStubDir, "remove_id"), []byte(idPair), 0o644)
	}

	// 7. Bind ONLY virtfn* VFs to nvidia; never touch .1 HDMI audio or any sibling function.
	for _, vf := range ListVFs(host, card.BDF) {
		if err := ensureDeviceBoundToNvidia(host, vf); err != nil {
			return exitErr(ExitFail, "%s: bind VF %s to nvidia failed: %v", card.BDF, vf, err)
		}
	}

	// 8. Bind PF back to nvidia.
	if err := bindPCIDeviceToDriver(host, card.BDF, "nvidia"); err != nil {
		return exitErr(ExitFail, "%s: failed to bind PF back to nvidia: %v", card.BDF, err)
	}

	// 9. Best-effort persistence mode and restore nvidia-xid-logd if we stopped it.
	if _, err := host.LookPath("nvidia-smi"); err == nil {
		_, _ = host.Run(ctx, "nvidia-smi", "-pm", "1")
	}
	restartXidLogd()
	return nil
}

func ensureCardAndVFsBoundToNvidia(host sys.Host, card *CardInfo, opts Options) error {
	for _, vf := range ListVFs(host, card.BDF) {
		if active, _ := IsVFActiveInVM(host, vf); active {
			continue
		}
		if err := ensureDeviceBoundToNvidia(host, vf); err != nil {
			return exitErr(ExitFail, "%s: bind VF %s to nvidia failed: %v", card.BDF, vf, err)
		}
	}
	if err := ensureDeviceBoundToNvidia(host, card.BDF); err != nil {
		return exitErr(ExitFail, "%s: bind PF to nvidia failed: %v", card.BDF, err)
	}
	*card = InspectCard(host, card.BDF)
	return nil
}

func ensureDeviceBoundToNvidia(host sys.Host, bdf devices.BDF) error {
	bdfStr := bdf.String()
	devDir := host.SysfsPath("bus", "pci", "devices", bdfStr)
	drv := readDriverName(host, devDir)
	if drv == "nvidia" {
		return nil
	}
	if drv != "" {
		if err := host.WriteFile(host.SysfsPath("bus", "pci", "drivers", drv, "unbind"), []byte(bdfStr), 0o644); err != nil {
			return err
		}
	}
	return bindPCIDeviceToDriver(host, bdf, "nvidia")
}

func bindPCIDeviceToDriver(host sys.Host, bdf devices.BDF, drv string) error {
	bdfStr := bdf.String()
	devDir := host.SysfsPath("bus", "pci", "devices", bdfStr)
	if readDriverName(host, devDir) == drv {
		return nil
	}
	overridePath := filepath.Join(devDir, "driver_override")
	if _, err := host.Stat(overridePath); err == nil {
		if err := host.WriteFile(overridePath, []byte(drv+"\n"), 0o644); err == nil {
			_ = host.WriteFile(host.SysfsPath("bus", "pci", "drivers_probe"), []byte(bdfStr), 0o644)
			_ = host.WriteFile(overridePath, []byte("\n"), 0o644)
			if readDriverName(host, devDir) == drv {
				return nil
			}
		} else {
			_ = host.WriteFile(overridePath, []byte("\n"), 0o644)
		}
	}
	bindPath := host.SysfsPath("bus", "pci", "drivers", drv, "bind")
	if err := host.WriteFile(bindPath, []byte(bdfStr), 0o644); err != nil {
		if readDriverName(host, devDir) == drv {
			return nil
		}
		return err
	}
	if _, err := host.Stat(overridePath); err == nil {
		_ = host.WriteFile(overridePath, []byte("\n"), 0o644)
	}
	return nil
}

func allVFsBoundToNvidia(host sys.Host, pf devices.BDF, want int) bool {
	vfs := ListVFs(host, pf)
	if len(vfs) < want {
		return false
	}
	for _, vf := range vfs {
		drv := readDriverName(host, host.SysfsPath("bus", "pci", "devices", vf.String()))
		if drv != "nvidia" {
			return false
		}
	}
	return true
}

// configureCardsVFs runs post-daemon VF configuration: live default_vgpu_params
// sync, power gate, type readiness, live scheduler, mixed-size mode, type
// assignment, vgpu_params, and Proxmox keeper watch.
func configureCardsVFs(ctx context.Context, host sys.Host, cfg config.Config, cards []CardInfo, opts Options) error {
	syncDefaultVGPUParams(host, cfg, opts)
	libvirtTypes := scanLibvirtVFTypes(host)

	for _, c := range cards {
		vfTypes := cfg.VFTypesFor(c.BDF)
		wantMixed := len(vfTypes) > 0

		// Hard-refuse host-use CHID-0 conflict in mixed-size mode (NV_ERR_NO_MEMORY 0x51).
		if wantMixed && cfg.HostUseOn(c.BDF, c.BootVGA) {
			return exitErr(ExitRefused, "%s: refusing mixed-size mode on a GPU with host display or host CUDA (CHID-0 0x51 conflict); re-run with --host-cuda off, --host-display off, or --vf-types %s=default", c.BDF, c.BDF)
		}

		vfs := ListVFs(host, c.BDF)
		if len(vfs) == 0 {
			if opts.DryRun {
				opts.logf("[dry-run] %s: would configure VFs (power/control=on, types, scheduler, vgpu_params)", c.BDF)
				continue
			}
			opts.warnf("%s: no VFs present to configure", c.BDF)
			continue
		}

		cardParams := vfParamsForCard(cfg, c.BDF)

		// Check active-VM protection before touching any VF (Hard Safety Refusal #3).
		for idx, vf := range vfs {
			if active, reason := IsVFActiveInVM(host, vf); active {
				wantType := expectedVFType(cfg, c.BDF, idx)
				if wantType != 0 || cfg.FRLFor(c.BDF) == config.FRLOff || cfg.VFBAR1Enabled(c.BDF) {
					return exitErr(ExitRefused, "%s: refusing to modify VF while active: %s", vf, reason)
				}
				opts.logf("%s: skipping active VM VF (%s)", vf, reason)
				continue
			}
			// Mandatory VF power gate on every idle VF before assigning types.
			if err := powerOnVF(host, vf, opts); err != nil {
				return err
			}
			if err := waitVFTypeReady(host, vf, opts); err != nil {
				return err
			}
		}

		// Live scheduler update via nvidia-smi when card has no typed VFs.
		applyLiveScheduler(ctx, host, cfg, c.BDF, vfs, opts)

		// Gap #3 safe -shm 0 / -shm 1 state machine.
		if err := reconcileHeterogeneousMode(ctx, host, c.BDF, vfs, wantMixed, opts); err != nil {
			return err
		}

		// Assign configured per-VF mixed-size or uniform per-card types and apply vgpu_params.
		if wantMixed {
			if err := assignMixedSizeVFs(ctx, host, cfg, c, vfs, vfTypes, cardParams, opts); err != nil {
				return err
			}
		} else {
			for idx, vf := range vfs {
				if active, _ := IsVFActiveInVM(host, vf); active {
					continue
				}
				wantType := expectedVFType(cfg, c.BDF, idx)
				if wantType == 0 {
					if lt := libvirtTypes[vf]; lt > 0 {
						wantType = lt
					}
				}
				if wantType == 0 {
					// Even if type is unset (e.g. Proxmox sets at VM start), apply vgpu_params if already typed.
					if len(cardParams) > 0 && readVFCurrentType(host, vf) > 0 {
						if err := writeVFParams(host, vf, cardParams, opts); err != nil {
							return err
						}
					}
					continue
				}
				if err := assignVFType(host, cfg, c.BDF, vf, wantType, opts); err != nil {
					return err
				}
			}
		}
	}

	syncKeeperWatch(ctx, host, cfg, opts)
	return nil
}

func expectedVFType(cfg config.Config, pf devices.BDF, vfIdx int) int {
	if vt := cfg.VFTypesFor(pf); len(vt) > 0 {
		if vfIdx < len(vt) {
			return vt[vfIdx]
		}
		return 0
	}
	return cfg.TypeFor(pf)
}

func readVFCurrentType(host sys.Host, vf devices.BDF) int {
	s, err := sys.ReadTrimmed(host, host.SysfsPath("bus", "pci", "devices", vf.String(), "nvidia", "current_vgpu_type"))
	if err != nil {
		return 0
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0
	}
	return v
}

func powerOnVF(host sys.Host, vf devices.BDF, opts Options) error {
	ctlPath := host.SysfsPath("bus", "pci", "devices", vf.String(), "power", "control")
	statusPath := host.SysfsPath("bus", "pci", "devices", vf.String(), "power", "runtime_status")
	if opts.DryRun {
		opts.logf("[dry-run] %s: would write on > power/control", vf)
		return nil
	}
	if cur, err := sys.ReadTrimmed(host, ctlPath); err != nil || cur != "on" {
		if err := host.WriteFile(ctlPath, []byte("on"), 0o644); err != nil {
			return exitErr(ExitFail, "%s: writing power/control=on failed: %v", vf, err)
		}
	}
	// If runtime_status exists, wait briefly for it to report active.
	if _, err := host.Stat(statusPath); err == nil {
		deadline := host.Now().Add(opts.VFActiveWait)
		for {
			st, err := sys.ReadTrimmed(host, statusPath)
			if err == nil && st == "active" {
				break
			}
			if !host.Now().Before(deadline) {
				return exitErr(ExitFail, "%s: power/runtime_status is %q after setting power/control=on (expected active)", vf, st)
			}
			host.Sleep(opts.PollInterval)
		}
	}
	return nil
}

func waitVFTypeReady(host sys.Host, vf devices.BDF, opts Options) error {
	if opts.DryRun {
		return nil
	}
	curPath := host.SysfsPath("bus", "pci", "devices", vf.String(), "nvidia", "current_vgpu_type")
	deadline := host.Now().Add(opts.VFTypesWait)
	for {
		if _, err := host.Stat(curPath); err == nil {
			return nil
		}
		if !host.Now().Before(deadline) {
			return exitErr(ExitFail, "%s: nvidia/current_vgpu_type did not appear within %s (are nvidia-vgpud and nvidia-vgpu-mgr running?)", vf, opts.VFTypesWait)
		}
		host.Sleep(opts.PollInterval)
	}
}

func assignVFType(host sys.Host, cfg config.Config, pf, vf devices.BDF, wantType int, opts Options) error {
	if active, reason := IsVFActiveInVM(host, vf); active {
		return exitErr(ExitRefused, "%s: refusing to change vGPU type while active: %s", vf, reason)
	}
	params := vfParamsForCard(cfg, pf)
	if opts.DryRun {
		if payload := formatVFParams(params); payload != "" {
			opts.logf("[dry-run] %s: would set current_vgpu_type=%d (vgpu_params=%s)", vf, wantType, payload)
		} else {
			opts.logf("[dry-run] %s: would set current_vgpu_type=%d", vf, wantType)
		}
		return nil
	}

	curPath := host.SysfsPath("bus", "pci", "devices", vf.String(), "nvidia", "current_vgpu_type")
	cur := readVFCurrentType(host, vf)
	if cur != wantType {
		if cur != 0 {
			if err := host.WriteFile(curPath, []byte("0"), 0o644); err != nil {
				return exitErr(ExitFail, "%s: resetting current_vgpu_type to 0 failed: %v", vf, err)
			}
		}
		if err := host.WriteFile(curPath, []byte(strconv.Itoa(wantType)), 0o644); err != nil {
			return exitErr(ExitFail, "%s: setting current_vgpu_type=%d failed: %v", vf, wantType, err)
		}
		if got := readVFCurrentType(host, vf); got != wantType {
			return exitErr(ExitFail, "%s: current_vgpu_type reads %d after writing %d", vf, got, wantType)
		}
		opts.logf("%s: set vGPU type %d", vf, wantType)
	}

	if len(params) > 0 {
		return writeVFParams(host, vf, params, opts)
	}
	return nil
}

// vfParamsForCard returns the deterministic, key-sorted list of nvidia/vgpu_params
// entries configured for card pf (delegating to config.Config.VFParamsForCard so
// modprobe and activate share one single source of truth).
func vfParamsForCard(cfg config.Config, pf devices.BDF) []VFParam {
	return cfg.VFParamsForCard(pf)
}

// formatVFParams composes params in deterministic key order as "k1=v1,k2=v2"
// without a trailing newline, or "" if params contains no valid entries.
func formatVFParams(params []VFParam) string {
	return config.FormatVFParams(params)
}

// syncDefaultVGPUParams updates nvidia_vgpu_vfio's live default_vgpu_params
// sysfs parameter when present so config changes take effect immediately
// without unloading modules or rebooting. Silently skips if the parameter
// sysfs node does not exist (for example when stock nvidia-vgpu-vfio.ko is loaded).
func syncDefaultVGPUParams(host sys.Host, cfg config.Config, opts Options) {
	paramPath := host.SysfsPath("module", "nvidia_vgpu_vfio", "parameters", "default_vgpu_params")
	if _, err := host.Stat(paramPath); err != nil {
		return
	}
	want := cfg.FormatDefaultVGPUParams()
	if opts.DryRun {
		opts.logf("[dry-run] would write %q > %s", want, paramPath)
		return
	}
	if cur, err := sys.ReadTrimmed(host, paramPath); err == nil && cur == want {
		return
	}
	if err := host.WriteFile(paramPath, []byte(want+"\n"), 0o644); err != nil {
		opts.warnf("writing %q to %s failed: %v", want, paramPath, err)
		return
	}
	if got, err := sys.ReadTrimmed(host, paramPath); err != nil || got != want {
		opts.warnf("%s reads %q after writing %q", paramPath, got, want)
		return
	}
	opts.logf("synced nvidia_vgpu_vfio default_vgpu_params=%q", want)
}

// writeVFParams composes params deterministically by key and writes them with a
// mandatory trailing newline to nvidia/vgpu_params, then verifies readback.
// nvidia-vgpu-vfio.c truncates the last byte via snprintf(config_params, count, "%s", buf),
// so every write must end with '\n'. Empty params performs no sysfs write.
func writeVFParams(host sys.Host, vf devices.BDF, params []VFParam, opts Options) error {
	payload := formatVFParams(params)
	if payload == "" {
		return nil
	}
	if active, reason := IsVFActiveInVM(host, vf); active {
		return exitErr(ExitRefused, "%s: refusing to write vgpu_params while active: %s", vf, reason)
	}
	paramsPath := host.SysfsPath("bus", "pci", "devices", vf.String(), "nvidia", "vgpu_params")
	if opts.DryRun {
		opts.logf("[dry-run] %s: would write %s > nvidia/vgpu_params", vf, payload)
		return nil
	}
	if cur, err := sys.ReadTrimmed(host, paramsPath); err == nil && cur == payload {
		return nil
	}
	if err := host.WriteFile(paramsPath, []byte(payload+"\n"), 0o644); err != nil {
		opts.warnf("%s: writing %s to nvidia/vgpu_params failed: %v", vf, payload, err)
		return nil
	}
	if got, err := sys.ReadTrimmed(host, paramsPath); err != nil || got != payload {
		opts.warnf("%s: nvidia/vgpu_params reads %q after writing %s", vf, got, payload)
		return nil
	}
	opts.logf("%s: set %s", vf, payload)
	return nil
}

func applyLiveScheduler(ctx context.Context, host sys.Host, cfg config.Config, pf devices.BDF, vfs []devices.BDF, opts Options) {
	want := cfg.SchedulerFor(pf)
	wantNV, wantNum := schedulerNVIDIA(want)

	if opts.DryRun {
		opts.logf("[dry-run] %s: would ensure scheduler=%s", pf, want)
		return
	}

	// Query current scheduler policy from nvidia-smi (read-only).
	res, err := host.Run(ctx, "nvidia-smi", "vgpu", "-i", pf.String(), "-ss")
	if err != nil || res.ExitCode != 0 {
		return
	}
	cur := parseSchedulerPolicy(res.Stdout)
	if cur == "" || strings.EqualFold(cur, wantNV) {
		return
	}

	// NVIDIA refuses live scheduler changes while any VF carries a type.
	for _, vf := range vfs {
		if readVFCurrentType(host, vf) != 0 {
			opts.logf("%s: scheduler %s takes effect at the next boot (VF %s already has a vGPU type; current=%s)",
				pf, want, vf, cur)
			return
		}
	}

	setRes, err := host.Run(ctx, "nvidia-smi", "vgpu", "set-scheduler-state", "-i", pf.String(), "-p", strconv.Itoa(wantNum))
	if err != nil || setRes.ExitCode != 0 {
		opts.logf("%s: scheduler %s takes effect at the next boot (set-scheduler-state refused it)", pf, want)
		return
	}
	checkRes, err := host.Run(ctx, "nvidia-smi", "vgpu", "-i", pf.String(), "-ss")
	if err == nil && checkRes.ExitCode == 0 && strings.EqualFold(parseSchedulerPolicy(checkRes.Stdout), wantNV) {
		opts.logf("%s: scheduler set to %s now", pf, want)
	} else {
		opts.logf("%s: scheduler %s takes effect at the next boot", pf, want)
	}
}

func schedulerNVIDIA(p config.SchedulerPolicy) (name string, num int) {
	switch p {
	case config.SchedEqualShare:
		return "Equal Share", 2
	case config.SchedFixedShare:
		return "Fixed Share", 3
	default:
		return "Best Effort", 1
	}
}

func parseSchedulerPolicy(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if idx := strings.Index(line, "Scheduler Policy"); idx >= 0 {
			if _, val, ok := strings.Cut(line[idx:], ":"); ok {
				return strings.TrimSpace(val)
			}
		}
	}
	return ""
}

// queryHeterogeneousMode queries the live mixed-size mode of pf via
// `nvidia-smi -q -i <bdf>` FIRST (parsing `vGPU Heterogeneous Mode` and
// `Heterogeneous Time-Slice Sizes`), falling back to
// `nvidia-smi vgpu -i <bdf> -ghm` only when `-q` contains neither field.
// On non-MIG GPUs under R620, `-ghm` prints "No MIG-supported devices found.",
// which is ignored cleanly.
func queryHeterogeneousMode(ctx context.Context, host sys.Host, pf devices.BDF) heterogeneousMode {
	if res, err := host.Run(ctx, "nvidia-smi", "-q", "-i", pf.String()); err == nil && res.ExitCode == 0 {
		if m := parseHeterogeneousModeFromQuery(res.Stdout); m != hetUnknown {
			return m
		}
	}
	if res, err := host.Run(ctx, "nvidia-smi", "vgpu", "-i", pf.String(), "-ghm"); err == nil {
		if m := parseHeterogeneousModeFromGHM(res.Stdout + "\n" + res.Stderr); m != hetUnknown {
			return m
		}
	}
	return hetUnknown
}

func parseHeterogeneousModeFromQuery(out string) heterogeneousMode {
	mode := hetUnknown
	capState := hetUnknown
	for _, line := range strings.Split(out, "\n") {
		lower := strings.ToLower(line)
		if !strings.Contains(lower, "heterogeneous") {
			continue
		}
		key, val, hasColon := strings.Cut(lower, ":")
		if !hasColon {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		if strings.Contains(key, "time-slice") || strings.Contains(key, "timeslice") {
			if strings.Contains(val, "not supported") || strings.Contains(val, "unsupported") {
				capState = hetNotSupported
			}
			continue
		}
		if strings.Contains(key, "mode") {
			switch {
			case strings.Contains(val, "enabled"), val == "1", val == "on", val == "true":
				mode = hetEnabled
			case strings.Contains(val, "not supported"), strings.Contains(val, "unsupported"), val == "n/a":
				mode = hetNotSupported
			case strings.Contains(val, "disabled"), val == "0", val == "off", val == "false":
				mode = hetDisabled
			}
		}
	}
	if mode == hetEnabled {
		return hetEnabled
	}
	if capState == hetNotSupported {
		return hetNotSupported
	}
	return mode
}

func parseHeterogeneousModeFromGHM(out string) heterogeneousMode {
	if m := parseHeterogeneousModeFromQuery(out); m != hetUnknown {
		return m
	}
	lower := strings.ToLower(out)
	if strings.Contains(lower, "no mig-supported devices") {
		return hetUnknown
	}
	if strings.Contains(lower, "not supported") || strings.Contains(lower, "unsupported") {
		return hetNotSupported
	}
	return hetUnknown
}

func zeroVFType(host sys.Host, vf devices.BDF, opts Options) error {
	cur := readVFCurrentType(host, vf)
	if cur == 0 {
		return nil
	}
	curPath := host.SysfsPath("bus", "pci", "devices", vf.String(), "nvidia", "current_vgpu_type")
	if opts.DryRun {
		opts.logf("[dry-run] %s: would reset current_vgpu_type %d -> 0", vf, cur)
		return nil
	}
	if err := host.WriteFile(curPath, []byte("0"), 0o644); err != nil {
		return exitErr(ExitFail, "%s: resetting current_vgpu_type to 0 failed: %v", vf, err)
	}
	if got := readVFCurrentType(host, vf); got != 0 {
		return exitErr(ExitFail, "%s: current_vgpu_type reads %d after resetting to 0", vf, got)
	}
	opts.logf("%s: reset current_vgpu_type %d -> 0", vf, cur)
	return nil
}

// reconcileHeterogeneousMode implements the Gap #3 safe -shm 0 / -shm 1 state machine:
// queries live -ghm, refuses transitions if any VF is active in a VM, zeroes all idle
// typed VFs before switching so RM numCreatedVgpu == 0, invokes -shm, and verifies -ghm readback.
func reconcileHeterogeneousMode(ctx context.Context, host sys.Host, pf devices.BDF, vfs []devices.BDF, wantMixed bool, opts Options) error {
	if opts.DryRun {
		if wantMixed {
			opts.logf("[dry-run] %s: would ensure heterogeneous mode enabled via nvidia-smi vgpu -i %s -shm 1", pf, pf)
		}
		return nil
	}

	cur := queryHeterogeneousMode(ctx, host, pf)
	if wantMixed && cur == hetNotSupported {
		return exitErr(ExitFail, "%s: GPU reports Heterogeneous Time-Slice Sizes: Not Supported (is het-shortfall patch applied?)", pf)
	}

	needTransition := (wantMixed && cur != hetEnabled) || (!wantMixed && cur == hetEnabled)
	if !needTransition {
		return nil
	}

	// Step 1: Hard Safety Refusal #3 — refuse mode transition while ANY VF is active in a VM.
	for _, vf := range vfs {
		if active, reason := IsVFActiveInVM(host, vf); active {
			return exitErr(ExitRefused, "%s: cannot change mixed-size mode while VF %s is active (%s)", pf, vf, reason)
		}
	}

	// Step 2: Zero ALL idle typed VFs (current_vgpu_type -> "0" with readback) so RM numCreatedVgpu == 0.
	for _, vf := range vfs {
		if err := zeroVFType(host, vf, opts); err != nil {
			return err
		}
	}

	// Step 3: Run nvidia-smi vgpu -i <bdf> -shm <0|1>.
	skippedNotSupported, err := applyMixedSizeMode(ctx, host, pf, wantMixed, opts)
	if err != nil {
		return err
	}
	if skippedNotSupported {
		return nil
	}

	// Step 4: Re-query -ghm to verify the transition took effect.
	after := queryHeterogeneousMode(ctx, host, pf)
	if wantMixed && after != hetEnabled {
		return exitErr(ExitFail, "%s: heterogeneous mode did not become Enabled after -shm 1 (got %s)", pf, after)
	}
	if !wantMixed && after == hetEnabled {
		return exitErr(ExitFail, "%s: heterogeneous mode remained Enabled after -shm 0", pf)
	}
	return nil
}

func applyMixedSizeMode(ctx context.Context, host sys.Host, pf devices.BDF, enable bool, opts Options) (skippedNotSupported bool, err error) {
	val := "0"
	if enable {
		val = "1"
	}
	if opts.DryRun {
		opts.logf("[dry-run] %s: nvidia-smi vgpu -i %s -shm %s", pf, pf, val)
		return false, nil
	}
	res, runErr := host.Run(ctx, "nvidia-smi", "vgpu", "-i", pf.String(), "-shm", val)
	if runErr != nil || res.ExitCode != 0 {
		combined := strings.TrimSpace(strings.TrimSpace(res.Stderr) + " " + strings.TrimSpace(res.Stdout))
		if !enable && strings.Contains(strings.ToLower(combined), "not supported") {
			opts.logf("%s: heterogeneous mode not supported on this GPU; skipping -shm 0", pf)
			return true, nil
		}
		if runErr != nil && combined == "" {
			combined = runErr.Error()
		}
		return false, exitErr(ExitFail, "%s: nvidia-smi vgpu -i %s -shm %s failed (exit %d): %s",
			pf, pf, val, res.ExitCode, combined)
	}
	opts.logf("%s: set heterogeneous mode -shm %s", pf, val)
	return false, nil
}

func assignMixedSizeVFs(ctx context.Context, host sys.Host, cfg config.Config, c CardInfo, vfs []devices.BDF, vfTypes []int, cardParams []VFParam, opts Options) error {
	fit, err := solveMixedPlacementForCard(ctx, host, c, len(vfs), vfTypes, opts.DryRun)
	if err != nil {
		return err
	}

	if fit == nil {
		// Fallback when /var/lib/geforce-sriov/vgpuConfig.xml is absent (e.g. isolated unit tests).
		for idx, vf := range vfs {
			if active, _ := IsVFActiveInVM(host, vf); active {
				continue
			}
			wantType := expectedVFType(cfg, c.BDF, idx)
			if wantType == 0 {
				if len(cardParams) > 0 && readVFCurrentType(host, vf) > 0 {
					if err := writeVFParams(host, vf, cardParams, opts); err != nil {
						return err
					}
				}
				continue
			}
			if err := assignVFType(host, cfg, c.BDF, vf, wantType, opts); err != nil {
				return err
			}
		}
		return nil
	}

	// If any idle VF already holds a type/placement that conflicts with the solved plan,
	// clear all idle typed VFs first so descending-order placement starts cleanly.
	if !opts.DryRun && mixedPlanNeedsReset(host, vfs, vfTypes, fit) {
		for _, vf := range vfs {
			if active, reason := IsVFActiveInVM(host, vf); active {
				return exitErr(ExitRefused, "%s: refusing to reset VF for mixed-size layout while active: %s", vf, reason)
			}
		}
		for _, vf := range vfs {
			if err := zeroVFType(host, vf, opts); err != nil {
				return err
			}
		}
	}

	// Assign VFs strictly in fit.AssignOrder (descending profileSize order).
	for _, idx := range fit.AssignOrder {
		if idx < 0 || idx >= len(vfs) {
			continue
		}
		vf := vfs[idx]
		if active, _ := IsVFActiveInVM(host, vf); active {
			continue
		}
		if err := assignVFType(host, cfg, c.BDF, vf, vfTypes[idx], opts); err != nil {
			return err
		}
		if err := writeVFPlacementID(host, vf, fit.PlacementIDStrings[idx], opts); err != nil {
			return err
		}
	}

	// Handle any trailing VFs beyond len(vfTypes).
	for idx := len(vfTypes); idx < len(vfs); idx++ {
		vf := vfs[idx]
		if active, _ := IsVFActiveInVM(host, vf); active {
			continue
		}
		if len(cardParams) > 0 && readVFCurrentType(host, vf) > 0 {
			if err := writeVFParams(host, vf, cardParams, opts); err != nil {
				return err
			}
		}
	}
	return nil
}

func mixedPlanNeedsReset(host sys.Host, vfs []devices.BDF, vfTypes []int, fit *driver.MixedFitResult) bool {
	anyTyped := false
	mismatch := false
	for idx, vf := range vfs {
		curType := readVFCurrentType(host, vf)
		if curType != 0 {
			anyTyped = true
		}
		if idx >= len(vfTypes) {
			if curType != 0 {
				mismatch = true
			}
			continue
		}
		if curType != vfTypes[idx] {
			mismatch = true
			continue
		}
		pidPath := host.SysfsPath("bus", "pci", "devices", vf.String(), "nvidia", "placement_id")
		if curPID, err := sys.ReadTrimmed(host, pidPath); err == nil && curPID != "" && curPID != fit.PlacementIDStrings[idx] {
			mismatch = true
		}
	}
	return anyTyped && mismatch
}

func solveMixedPlacementForCard(ctx context.Context, host sys.Host, c CardInfo, numVFs int, vfTypes []int, dryRun bool) (*driver.MixedFitResult, error) {
	xmlData, err := host.ReadFile(rootRel(host, config.TypeTableXMLPath))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, exitErr(ExitFail, "%s: failed to read %s: %v", c.BDF, config.TypeTableXMLPath, err)
	}

	fbMiB := resolveCardFBTotalMiB(ctx, host, c.BDF, dryRun)
	if fbMiB <= 0 {
		return nil, exitErr(ExitFail, "%s: cannot determine GPU framebuffer size for mixed-size placement solver", c.BDF)
	}

	drvCard := driver.CardInfo{
		BDF:        c.BDF,
		Device:     c.Device,
		IsBootGPU:  c.BootVGA,
		FBTotalMiB: fbMiB,
		BAR1Size:   c.BAR1Size,
		HWTotalVFs: c.HWTotalVFs,
	}
	tableOpts, err := driver.ParseScaledCardOptions(xmlData, drvCard)
	if err != nil {
		return nil, exitErr(ExitFail, "%s: failed to parse scaled vgpuConfig.xml options: %v", c.BDF, err)
	}

	fit, err := driver.ValidateAndSolveMixedTypes(drvCard, numVFs, vfTypes, tableOpts)
	if err != nil {
		return nil, exitErr(ExitRefused, "%v", err)
	}
	return fit, nil
}

func resolveCardFBTotalMiB(ctx context.Context, host sys.Host, bdf devices.BDF, dryRun bool) int {
	if !dryRun {
		if res, err := host.Run(ctx, "nvidia-smi", "--query-gpu=pci.bus_id,memory.total", "--format=csv,noheader,nounits"); err == nil && res.ExitCode == 0 {
			if mib := driver.ParseNvidiaSMIMemory(res.Stdout)[bdf]; mib > 0 {
				return mib
			}
		}
	}
	if ttData, err := host.ReadFile(rootRel(host, config.TypeTableRecordPath)); err == nil {
		if rec, err := config.ParseTypeTableRecord(ttData); err == nil {
			if gib := rec.CardMemoryGiB[bdf]; gib > 0 {
				return gib * 1024
			}
		}
	}
	if envData, err := host.ReadFile(rootRel(host, config.VGPUDEnvPath)); err == nil {
		wantKey := "GEFORCE_SRIOV_SUBSYSTEM_" + bdf.EnvSuffix() + "="
		for _, line := range strings.Split(string(envData), "\n") {
			if strings.HasPrefix(line, wantKey) {
				vStr := strings.TrimSpace(strings.TrimPrefix(line, wantKey))
				if sub, err := strconv.ParseUint(vStr, 0, 16); err == nil && sub > devices.PresentedSubBase {
					return int(sub-devices.PresentedSubBase) * 1024
				}
			}
		}
	}
	return 0
}

// writeVFPlacementID writes a sysfs-safe ASCII decimal placement ID to
// nvidia/placement_id strictly WITHOUT a trailing newline (<= 4 bytes,
// matching nvidia-vgpu-vfio.c:312) and verifies readback.
func writeVFPlacementID(host sys.Host, vf devices.BDF, pidStr string, opts Options) error {
	pidInt, err := strconv.Atoi(pidStr)
	if err != nil {
		return exitErr(ExitFail, "%s: invalid placement_id %q: %v", vf, pidStr, err)
	}
	canonical, err := driver.FormatPlacementID(pidInt)
	if err != nil {
		return exitErr(ExitFail, "%s: %v", vf, err)
	}
	if active, reason := IsVFActiveInVM(host, vf); active {
		return exitErr(ExitRefused, "%s: refusing to write placement_id while active: %s", vf, reason)
	}
	pidPath := host.SysfsPath("bus", "pci", "devices", vf.String(), "nvidia", "placement_id")
	if _, err := host.Stat(pidPath); err != nil {
		return nil // placement_id sysfs attribute absent
	}
	if opts.DryRun {
		opts.logf("[dry-run] %s: would write %q > nvidia/placement_id", vf, canonical)
		return nil
	}
	if cur, err := sys.ReadTrimmed(host, pidPath); err == nil && cur == canonical {
		return nil
	}
	if err := host.WriteFile(pidPath, []byte(canonical), 0o644); err != nil {
		return exitErr(ExitFail, "%s: writing placement_id=%s failed: %v", vf, canonical, err)
	}
	if got, err := sys.ReadTrimmed(host, pidPath); err != nil || got != canonical {
		return exitErr(ExitFail, "%s: nvidia/placement_id reads %q after writing %q", vf, got, canonical)
	}
	opts.logf("%s: set placement_id %s", vf, canonical)
	return nil
}

func syncKeeperWatch(ctx context.Context, host sys.Host, cfg config.Config, opts Options) {
	unitFile := rootRel(host, "/etc/systemd/system/"+retypePath)
	if _, err := host.Stat(unitFile); err != nil {
		return
	}
	action := "stop"
	if cfg.HasAnyExplicitVFTypes() {
		action = "start"
	}
	if opts.DryRun {
		opts.logf("[dry-run] systemctl %s --no-block %s", action, retypePath)
		return
	}
	if res, err := host.Run(ctx, "systemctl", action, "--no-block", retypePath); err != nil || res.ExitCode != 0 {
		opts.warnf("systemctl %s --no-block %s failed (exit %d, err=%v): %s",
			action, retypePath, res.ExitCode, err, strings.TrimSpace(res.Stderr))
	}
}
