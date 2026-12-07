// SPDX-License-Identifier: MIT

package status

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/booter"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

// UninstallOptions configures RunUninstall.
type UninstallOptions struct {
	Unload             bool
	StopDisplayManager bool
	DryRun             bool
	ConfigPath         string
}

var systemdUnitsToRemove = []string{
	"geforce-sriov-retype.path",
	"geforce-sriov-retype.service",
	"geforce-sriov-activate-finish.service",
	"geforce-sriov-activate.service",
	"geforce-sriov-livepatch.service",
}

var systemdDropInsToRemove = []string{
	"/etc/systemd/system/nvidia-vgpud.service.d/geforce-sriov.conf",
	"/etc/systemd/system/nvidia-vgpu-mgr.service.d/geforce-sriov.conf",
	"/etc/systemd/system/nvidia-xid-logd.service.d/geforce-sriov.conf",
	"/etc/systemd/system/display-manager.service.d/geforce-sriov.conf",
	"/etc/systemd/system/pve-guests.service.d/geforce-sriov.conf",
	"/etc/systemd/system/libvirt-guests.service.d/geforce-sriov.conf",
}

var kernelHooksToRemove = []string{
	"/usr/local/bin/" + driver.KernelHookBinName,
	driver.PostinstHookPath,
	driver.HeaderPostinstPath,
	driver.AptConfHookPath,
	driver.KernelInstallHook,
	driver.LegacyKernelInstallHook,
	driver.PacmanHookPath,
}

var cliAliasNames = []string{"gs", "gsriov"}

// RunUninstallArgs parses CLI flags for `geforce-sriov uninstall` and runs RunUninstall.
func RunUninstallArgs(ctx context.Context, h sys.Host, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts UninstallOptions
	fs.BoolVar(&opts.Unload, "unload", false, "unload geforce_sriov and geforce_sriov_plm helpers cleanly when sriov_numvfs=0 (never tears down active VFs live; reboot if VFs exist)")
	fs.BoolVar(&opts.StopDisplayManager, "stop-display-manager", false, "stop display-manager.service before unloading (requires --unload)")
	fs.BoolVar(&opts.DryRun, "dry-run", false, "print what uninstall would remove without changing the host")
	fs.StringVar(&opts.ConfigPath, "config", "", "override config file path")

	if err := fs.Parse(reorderFlags(args, map[string]bool{
		"--config": true,
	})); err != nil {
		if err == flag.ErrHelp {
			return ExitOK
		}
		return ExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "geforce-sriov uninstall: unexpected argument %q\n", fs.Arg(0))
		fmt.Fprintln(stderr, "Usage: sudo geforce-sriov uninstall [--unload [--stop-display-manager]]")
		return ExitUsage
	}
	return RunUninstall(ctx, h, opts, stdout, stderr)
}

// RunUninstall removes geforce-sriov cleanly: optional live unload, ISO eject,
// stock nvidia.ko & plugin restore, modprobe/systemd/DKMS/hook removal, host
// CUDA/desktop rollback, and manifest-owned file cleanup.
func RunUninstall(ctx context.Context, h sys.Host, opts UninstallOptions, stdout, stderr io.Writer) int {
	// UX15 fix: reject --stop-display-manager without --unload.
	if opts.StopDisplayManager && !opts.Unload {
		fmt.Fprintln(stderr, "geforce-sriov uninstall: --stop-display-manager only applies with --unload")
		return ExitUsage
	}

	if !opts.DryRun && h.Geteuid() != 0 {
		fmt.Fprintln(stderr, "geforce-sriov uninstall: root privileges required (run with sudo)")
		return ExitRefused
	}

	if !opts.DryRun {
		release, err := sys.RunLock(h)
		if err != nil {
			if errors.Is(err, sys.ErrBusy) {
				fmt.Fprintln(stderr, "geforce-sriov uninstall: another geforce-sriov process is running")
				return ExitBusy
			}
			fmt.Fprintf(stderr, "geforce-sriov uninstall: failed to acquire lock: %v\n", err)
			return ExitFail
		}
		defer release()
	}

	cfg, _, _, _ := loadConfig(h, opts.ConfigPath)
	kver, _ := h.KernelRelease()
	rec, hasRec := loadBuildRecord(h, kver)

	// 1. Optional live unload (--unload): refuse if ANY running VM holds a VF.
	deferredUnload := false
	probeFailedUnload := false
	if opts.Unload {
		var rc int
		rc, deferredUnload, probeFailedUnload = unloadLiveSRIOV(ctx, h, cfg, opts, stdout, stderr)
		if rc != ExitOK {
			return rc
		}
	}

	// 2. Eject guest-tools ISOs from all VMs, then remove unreferenced ISO files and record.
	var vmBackend vm.Backend
	if b, err := vm.DetectBackend(h, ""); err == nil {
		vmBackend = b
		if b.Kind() != vm.HypervisorGenericKVM {
			if opts.DryRun {
				fmt.Fprintf(stdout, "[dry-run] would eject guest-tools ISO from %s VMs\n", b.Kind())
			} else {
				ejected, warns := vm.EjectAllGuestToolsISOs(ctx, b)
				if ejected > 0 {
					fmt.Fprintf(stdout, "Ejected guest-tools ISO from %d VM(s).\n", ejected)
				}
				for _, w := range warns {
					fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: %s\n", w)
				}
			}
		}
	}
	removeGuestToolsISOAndRecord(ctx, h, vmBackend, opts.DryRun, stdout, stderr)

	// 3. Restore stock nvidia.ko for every recorded kernel.
	driverVer := detectDriverVersion(h, rec, hasRec)
	restoredKernels, stockErr := restoreStockModules(ctx, h, driverVer, opts.DryRun, stdout, stderr)
	if stockErr != nil {
		fmt.Fprintf(stderr, "geforce-sriov uninstall: %v\n", stockErr)
		return ExitFail
	}

	// 3b. Remove geforce-sriov-installed host-only kernel modules (nvidia-uvm,
	//     nvidia-modeset, nvidia-drm, nvidia-peermem). Pre-existing/stock and
	//     externally modified modules are never deleted.
	var removedHostModKernels []string
	if hmRes, hmErr := driver.RemoveInstalledHostModules(ctx, h, opts.DryRun); hmErr != nil {
		fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: remove host-only kernel modules: %v\n", hmErr)
	} else if hmRes != nil {
		removedHostModKernels = hmRes.Kernels
		for _, w := range hmRes.Warnings {
			fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: %s\n", w)
		}
		if opts.DryRun {
			for _, p := range hmRes.Removed {
				fmt.Fprintf(stdout, "[dry-run] would remove host-only kernel module %s\n", p)
			}
		} else if len(hmRes.Removed) > 0 {
			fmt.Fprintf(stdout, "Removed %d geforce-sriov host-only kernel module(s).\n", len(hmRes.Removed))
		}
	}

	// 4. Restore stock libnvidia-vgpu.so symlink and remove .geforce-sriov copy.
	if opts.DryRun {
		fmt.Fprintln(stdout, "[dry-run] would restore stock libnvidia-vgpu.so and remove .geforce-sriov copies")
	} else {
		_ = driver.RestorePlugin(h, driverVer)
	}

	// 5. Remove geforce-sriov-*.conf modprobe files.
	for _, p := range []string{driver.ModprobeNvidiaPath, driver.ModprobeRegistryPath, driver.ModprobeAutoloadPath} {
		removeIfPresent(h, rootRel(h, p), opts.DryRun, stdout)
	}

	// 6. Stop, disable, and remove systemd units & drop-ins.
	for _, unit := range systemdUnitsToRemove {
		unitFile := rootRel(h, filepath.Join("/etc/systemd/system", unit))
		if opts.DryRun {
			if pathExists(h, unitFile) {
				fmt.Fprintf(stdout, "[dry-run] would stop, disable, and remove %s\n", unit)
			}
			continue
		}
		_, _ = h.Run(ctx, "systemctl", "stop", unit)
		_, _ = h.Run(ctx, "systemctl", "disable", unit)
		_ = h.Remove(unitFile)
	}
	for _, dropIn := range systemdDropInsToRemove {
		removeIfPresent(h, rootRel(h, dropIn), opts.DryRun, stdout)
	}

	// 7. Remove DKMS PCI helper and SEC2 PLM helper modules and /usr/src trees.
	dkmsVer := devices.Version
	if opts.DryRun {
		fmt.Fprintf(stdout, "[dry-run] would run dkms remove %s/%s --all\n", driver.DKMSModuleName, dkmsVer)
		fmt.Fprintf(stdout, "[dry-run] would run dkms remove %s/%s --all\n", driver.DKMSPLMModuleName, dkmsVer)
	} else {
		if _, err := h.LookPath("dkms"); err == nil {
			_, _ = h.Run(ctx, "dkms", "remove", driver.DKMSModuleName+"/"+dkmsVer, "--all")
		}
		_ = h.RemoveAll(rootRel(h, filepath.Join("/usr/src", driver.DKMSModuleName+"-"+dkmsVer)))
		_ = driver.RemoveDKMSPLMHelper(ctx, h)
	}

	// 7b. Remove derived ARI booter firmware directory if present.
	booterDir := rootRel(h, booter.FirmwareDir)
	if pathExists(h, booterDir) {
		if opts.DryRun {
			fmt.Fprintf(stdout, "[dry-run] would remove %s\n", booter.FirmwareDir)
		} else {
			if err := h.RemoveAll(booterDir); err != nil {
				fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: remove %s: %v\n", booter.FirmwareDir, err)
			}
		}
	}

	// 8. Remove kernel hooks and managed libvirt QEMU hooks.
	for _, hp := range kernelHooksToRemove {
		removeIfPresent(h, rootRel(h, hp), opts.DryRun, stdout)
	}
	removeManagedLibvirtHooks(h, opts.DryRun, stdout, stderr)

	// 8b. Revert any active host libcuda cross-generation P2P patch BEFORE restoring host libs
	// so RestoreHostLibs sees the original stock SHA-256 cleanly.
	if driver.HasActiveLibCUDACrossP2PBackup(h, "") {
		if opts.DryRun {
			fmt.Fprintln(stdout, "[dry-run] would revert host libcuda.so.* cross-generation P2P patch from backup")
		} else {
			revRes, revErr := driver.RevertLibCUDACrossP2P(h, "")
			if revErr != nil {
				fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: revert host libcuda P2P patch: %v\n", revErr)
			} else if revRes.Changed {
				fmt.Fprintf(stdout, "Reverted host %s to stock SHA-256 %s.\n", revRes.TargetPath, revRes.OriginalSHA256)
			}
		}
	}

	// 9. Restore host CUDA/desktop diversions and backups.
	if opts.DryRun {
		fmt.Fprintln(stdout, "[dry-run] would restore host CUDA/desktop library diversions and backups")
	} else {
		var nvRes driver.NVLibsResult
		if err := driver.RestoreHostLibs(ctx, h, &nvRes); err != nil {
			fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: restore host libs: %v\n", err)
		}
		for _, w := range nvRes.Warnings {
			fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: %s\n", w)
		}
		if len(nvRes.Restored) > 0 {
			fmt.Fprintf(stdout, "Restored %d host library entry/entries.\n", len(nvRes.Restored))
		}
	}

	// 10. Delete unchanged manifest-owned files (/var/lib/geforce-sriov/installed-files).
	removeManifestOwnedFiles(h, opts.DryRun, stdout, stderr)

	// 10b. Remove CLI alias symlinks (gs, gsriov) only when they point to geforce-sriov.
	removeCLIAliasSymlinks(h, opts.DryRun, stdout, stderr)

	// 11. Remove runtime and transient state files (preserving vm-backups, nvidia, inputs).
	transientState := []string{
		config.DriverBuildPath,
		config.DriverBuildsDir,
		config.TypeTableXMLPath,
		config.TypeTableRecordPath,
		config.VGPUDEnvPath,
		config.InstalledFilesPath,
		config.ActivatingPath,
		config.PrepareAttemptPath,
		config.TypeTableBootPath,
		activate.TensorFP32StatePath,
		config.KernelHookLogsDir,
		filepath.Join(config.StateDir, "kernel-hook-failed"),
	}
	for _, p := range transientState {
		if opts.DryRun {
			continue
		}
		_ = h.RemoveAll(rootRel(h, p))
	}

	// 12. Refresh module deps, initramfs, dynamic linker cache, and systemd daemon.
	depmodKernels := mergeUniqueSortedStrings(restoredKernels, removedHostModKernels)
	initramfsKernels := mergeUniqueSortedStrings(depmodKernels, nonEmptySlice(kver))
	if !opts.DryRun {
		if len(depmodKernels) == 0 {
			_, _ = h.Run(ctx, "depmod", "-a")
		} else {
			for _, rk := range depmodKernels {
				_, _ = h.Run(ctx, "depmod", "-a", rk)
			}
			_, _ = h.Run(ctx, "depmod", "-a")
		}
	}
	refreshInitramfs(ctx, h, initramfsKernels, opts.DryRun, stdout, stderr)
	if !opts.DryRun {
		_, _ = h.Run(ctx, "ldconfig")
		_, _ = h.Run(ctx, "systemctl", "daemon-reload")
	}

	fmt.Fprintln(stdout, "Uninstall complete.")
	if !opts.DryRun && probeFailedUnload {
		fmt.Fprintln(stdout, "Note: a GPU failed probe-time initialization (RmInitAdapter/-EIO) on this boot; live module unload was skipped to prevent a kernel Oops. Perform a cold reboot to finish returning to the stock driver.")
	} else if !opts.DryRun && (!opts.Unload || deferredUnload) && (moduleLoaded(h, "nvidia") || moduleLoaded(h, "geforce_sriov")) {
		fmt.Fprintln(stdout, "Note: nvidia is still loaded; run 'sudo reboot' to finish returning to the stock driver.")
	}
	fmt.Fprintf(stdout, "Preserved %s, %s, and %s.\n",
		config.VMBackupsDir, filepath.Join(config.StateDir, "nvidia"), config.InputsDir)
	fmt.Fprintf(stdout, "To remove preserved state and config too, run: sudo rm -r %s %s\n",
		config.StateDir, filepath.Dir(config.DefaultConfigPath))
	return ExitOK
}

// DetectFailedNVIDIAProbe inspects the current boot's kernel ring buffer (dmesg)
// for probe-time RmInitAdapter or -EIO GPU initialization failures while nvidia
// is loaded. Unloading nvidia after a failed probe dereferences unmapped adapter
// memory inside nv_shutdown_adapter and triggers a kernel page-fault Oops.
func DetectFailedNVIDIAProbe(ctx context.Context, h sys.Host) (bool, string) {
	if !moduleLoaded(h, "nvidia") {
		return false, ""
	}
	res, err := h.Run(ctx, "dmesg")
	if err != nil || res.ExitCode != 0 || strings.TrimSpace(res.Stdout) == "" {
		return false, ""
	}
	for _, raw := range strings.Split(res.Stdout, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if strings.Contains(line, "RmInitAdapter failed") ||
			strings.Contains(line, "open returning -EIO") ||
			strings.Contains(line, "GPU failed probe-time init") {
			return true, line
		}
	}
	return false, ""
}

func unloadLiveSRIOV(ctx context.Context, h sys.Host, cfg config.Config, opts UninstallOptions, stdout, stderr io.Writer) (int, bool, bool) {
	// Collect every PF with active VFs (selected or discovered).
	pfsMap := make(map[devices.BDF]bool)
	for _, b := range cfg.BDFs {
		pfsMap[b] = true
	}
	for _, c := range activate.ScanNVIDIAGPUs(h) {
		if c.NumVFs > 0 {
			pfsMap[c.BDF] = true
		}
	}
	var pfs []devices.BDF
	for b := range pfsMap {
		pfs = append(pfs, b)
	}
	sort.Slice(pfs, func(i, j int) bool { return pfs[i].Compare(pfs[j]) < 0 })

	// Safety check: refuse if ANY running VM holds a VF.
	for _, pf := range pfs {
		for _, vf := range activate.ListVFs(h, pf) {
			if active, reason := activate.IsVFActiveInVM(h, vf); active {
				fmt.Fprintf(stderr, "geforce-sriov uninstall: refused (--unload): %s; stop running VMs first\n", reason)
				return ExitRefused, false, false
			}
		}
	}

	// Safety check: if any bound GPU failed probe-time RmInitAdapter (-EIO) on
	// this boot, refuse live module unload to avoid a kernel Oops in
	// nv_shutdown_adapter, complete safe on-disk restore, and prompt a cold reboot.
	if !opts.DryRun {
		if failed, detail := DetectFailedNVIDIAProbe(ctx, h); failed {
			fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: detected failed NVIDIA GPU probe on this boot (%s); refusing live rmmod/modprobe -r to prevent a kernel Oops (completing safe on-disk restore; cold reboot required)\n", detail)
			return ExitOK, true, true
		}
	}

	if opts.StopDisplayManager {
		if opts.DryRun {
			fmt.Fprintln(stdout, "[dry-run] would stop display-manager.service")
		} else if active, _ := h.IsUnitActive(ctx, "display-manager.service"); active {
			_, _ = h.Run(ctx, "systemctl", "stop", "display-manager.service")
		}
	}

	// Never lower sriov_numvfs (never run sriov-manage -d) while nvidia.ko is
	// bound: lowering sriov_numvfs without .sriov_configure is a known kernel
	// crash path. Only unload geforce_sriov live when every PF already has zero VFs.
	var activeVFPFs []string
	for _, pf := range pfs {
		card := activate.InspectCard(h, pf)
		vfs := activate.ListVFs(h, pf)
		if card.NumVFs > 0 || len(vfs) > 0 {
			count := card.NumVFs
			if len(vfs) > count {
				count = len(vfs)
			}
			activeVFPFs = append(activeVFPFs, fmt.Sprintf("%s (%d VF(s))", pf, count))
		}
	}

	deferredUnload := false
	if len(activeVFPFs) > 0 {
		deferredUnload = true
		if opts.DryRun {
			fmt.Fprintf(stdout, "[dry-run] active SR-IOV VFs present on %s; would NOT tear down VFs live or unload geforce_sriov (reboot required to complete unloading)\n",
				strings.Join(activeVFPFs, ", "))
		} else {
			fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: active SR-IOV VFs present on %s; VFs cannot be torn down live while nvidia is bound (skipping geforce_sriov unload; reboot is required to complete unloading)\n",
				strings.Join(activeVFPFs, ", "))
		}
	} else if moduleLoaded(h, "geforce_sriov") {
		if opts.DryRun {
			fmt.Fprintln(stdout, "[dry-run] would unload geforce_sriov PCI helper module cleanly (sriov_numvfs=0)")
		} else {
			// geforce_sriov uses pci_bus_set_ops() and unloads cleanly without a reboot
			// once all selected PFs have sriov_numvfs == 0.
			if res, err := h.Run(ctx, "modprobe", "-r", "geforce_sriov"); err != nil || res.ExitCode != 0 {
				fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: could not unload geforce_sriov (ensure all VFs are disabled with sriov_numvfs=0, or reboot): %s\n",
					strings.TrimSpace(res.Stderr))
			}
		}
	}
	if moduleLoaded(h, "geforce_sriov_plm") {
		if opts.DryRun {
			fmt.Fprintln(stdout, "[dry-run] would unload geforce_sriov_plm SEC2 PLM helper module")
		} else {
			if res, err := h.Run(ctx, "modprobe", "-r", "geforce_sriov_plm"); err != nil || res.ExitCode != 0 {
				fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: could not unload geforce_sriov_plm: %s\n",
					strings.TrimSpace(res.Stderr))
			}
		}
	}
	return ExitOK, deferredUnload, false
}

func nonEmptySlice(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return []string{strings.TrimSpace(s)}
}

func mergeUniqueSortedStrings(lists ...[]string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, list := range lists {
		for _, item := range list {
			item = strings.TrimSpace(item)
			if item == "" || seen[item] {
				continue
			}
			seen[item] = true
			out = append(out, item)
		}
	}
	sort.Strings(out)
	return out
}

func refreshInitramfs(ctx context.Context, h sys.Host, kernels []string, dryRun bool, stdout, stderr io.Writer) {
	if _, err := h.LookPath("update-initramfs"); err == nil {
		if len(kernels) == 0 {
			if dryRun {
				fmt.Fprintln(stdout, "[dry-run] would run update-initramfs -u")
				return
			}
			if res, rerr := h.Run(ctx, "update-initramfs", "-u"); rerr != nil || res.ExitCode != 0 {
				fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: update-initramfs -u failed: %v (%s)\n", rerr, strings.TrimSpace(res.Stderr))
			} else {
				fmt.Fprintln(stdout, "Refreshed initramfs (update-initramfs -u).")
			}
			return
		}
		for _, k := range kernels {
			if dryRun {
				fmt.Fprintf(stdout, "[dry-run] would run update-initramfs -u -k %s\n", k)
				continue
			}
			if res, rerr := h.Run(ctx, "update-initramfs", "-u", "-k", k); rerr != nil || res.ExitCode != 0 {
				fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: update-initramfs -u -k %s failed: %v (%s)\n", k, rerr, strings.TrimSpace(res.Stderr))
			} else {
				fmt.Fprintf(stdout, "Refreshed initramfs for kernel %s.\n", k)
			}
		}
		return
	}

	if _, err := h.LookPath("dracut"); err == nil {
		if dryRun {
			fmt.Fprintln(stdout, "[dry-run] would run dracut --regenerate-all --force")
			return
		}
		if res, rerr := h.Run(ctx, "dracut", "--regenerate-all", "--force"); rerr != nil || res.ExitCode != 0 {
			fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: dracut --regenerate-all --force failed: %v (%s)\n", rerr, strings.TrimSpace(res.Stderr))
		} else {
			fmt.Fprintln(stdout, "Refreshed initramfs (dracut --regenerate-all --force).")
		}
		return
	}

	if _, err := h.LookPath("limine-mkinitcpio"); err == nil {
		if dryRun {
			fmt.Fprintln(stdout, "[dry-run] would run limine-mkinitcpio")
			return
		}
		if res, rerr := h.Run(ctx, "limine-mkinitcpio"); rerr != nil || res.ExitCode != 0 {
			fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: limine-mkinitcpio failed: %v (%s)\n", rerr, strings.TrimSpace(res.Stderr))
		} else {
			fmt.Fprintln(stdout, "Refreshed initramfs (limine-mkinitcpio).")
		}
		return
	}

	if _, err := h.LookPath("mkinitcpio"); err == nil {
		if dryRun {
			fmt.Fprintln(stdout, "[dry-run] would run mkinitcpio -P")
			return
		}
		if res, rerr := h.Run(ctx, "mkinitcpio", "-P"); rerr != nil || res.ExitCode != 0 {
			fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: mkinitcpio -P failed: %v (%s)\n", rerr, strings.TrimSpace(res.Stderr))
		} else {
			fmt.Fprintln(stdout, "Refreshed initramfs (mkinitcpio -P).")
		}
	}
}

func restoreStockModules(ctx context.Context, h sys.Host, defaultDriverVer string, dryRun bool, stdout, stderr io.Writer) ([]string, error) {
	stockRoot := rootRel(h, config.StockDir)
	entries, err := h.ReadDir(stockRoot)
	if err != nil {
		return nil, nil
	}

	var restored []string
	for _, de := range entries {
		if !de.IsDir() || strings.HasPrefix(de.Name(), ".") {
			continue
		}
		kver := de.Name()
		wantDriverVer := defaultDriverVer
		if kRec, hasKRec := loadBuildRecord(h, kver); hasKRec && kRec.Kernel == kver && kRec.DriverVersion != "" {
			wantDriverVer = kRec.DriverVersion
		}

		kStockDir := filepath.Join(stockRoot, kver)
		kernelRestored := false
		hadMismatch := false

		backupPath, mismatchVer := selectStockModuleBackupForKernel(h, kStockDir, wantDriverVer, "nvidia")
		installedPath, ext := driver.FindInstalledModule(h, kver, "nvidia")
		if installedPath == "" {
			installedPath = h.RootPath("lib", "modules", kver, "updates", "dkms", "nvidia.ko")
			ext = ".ko"
		}
		if backupPath != "" {
			if dryRun {
				fmt.Fprintf(stdout, "[dry-run] would restore stock nvidia.ko for kernel %s -> %s\n", kver, installedPath)
				kernelRestored = true
			} else {
				payload, err := driver.CompressModuleForExt(ctx, h, backupPath, ext)
				if err != nil {
					return restored, fmt.Errorf("prepare stock nvidia.ko for %s: %w", kver, err)
				}
				if err := h.MkdirAll(filepath.Dir(installedPath), 0o755); err != nil {
					return restored, fmt.Errorf("create dir for %s: %w", installedPath, err)
				}
				if err := h.AtomicWriteFile(installedPath, payload, 0o644); err != nil {
					return restored, fmt.Errorf("restore stock module %s: %w", installedPath, err)
				}
				fmt.Fprintf(stdout, "Restored stock nvidia module for kernel %s (%s).\n", kver, installedPath)
				kernelRestored = true
			}
		} else if mismatchVer != "" {
			hadMismatch = true
			fmt.Fprintf(stderr,
				"geforce-sriov uninstall: warning: stock backup for kernel %s belongs to driver %s, not %s; skipping nvidia.ko restore (reinstall the host driver or run 'dkms autoinstall' to restore the stock module)\n",
				kver, mismatchVer, wantDriverVer)
		}

		// Also restore stock nvidia-vgpu-vfio.ko when backed up for this kernel/driver.
		vfioBackup, vfioMismatch := selectStockModuleBackupForKernel(h, kStockDir, wantDriverVer, "nvidia-vgpu-vfio")
		if vfioBackup != "" {
			vfioInstalled, vfioExt := driver.FindInstalledModule(h, kver, "nvidia-vgpu-vfio")
			if vfioInstalled == "" {
				vfioInstalled = filepath.Join(filepath.Dir(installedPath), "nvidia-vgpu-vfio"+ext)
				vfioExt = ext
			}
			if dryRun {
				fmt.Fprintf(stdout, "[dry-run] would restore stock nvidia-vgpu-vfio.ko for kernel %s -> %s\n", kver, vfioInstalled)
				kernelRestored = true
			} else {
				payload, err := driver.CompressModuleForExt(ctx, h, vfioBackup, vfioExt)
				if err != nil {
					return restored, fmt.Errorf("prepare stock nvidia-vgpu-vfio.ko for %s: %w", kver, err)
				}
				if err := h.MkdirAll(filepath.Dir(vfioInstalled), 0o755); err != nil {
					return restored, fmt.Errorf("create dir for %s: %w", vfioInstalled, err)
				}
				if err := h.AtomicWriteFile(vfioInstalled, payload, 0o644); err != nil {
					return restored, fmt.Errorf("restore stock module %s: %w", vfioInstalled, err)
				}
				fmt.Fprintf(stdout, "Restored stock nvidia-vgpu-vfio module for kernel %s (%s).\n", kver, vfioInstalled)
				kernelRestored = true
			}
		} else if vfioMismatch != "" {
			hadMismatch = true
			fmt.Fprintf(stderr,
				"geforce-sriov uninstall: warning: stock nvidia-vgpu-vfio backup for kernel %s belongs to driver %s, not %s; skipping nvidia-vgpu-vfio.ko restore\n",
				kver, vfioMismatch, wantDriverVer)
		}

		if (kernelRestored || hadMismatch) && !dryRun {
			_ = h.RemoveAll(kStockDir)
		}
		if kernelRestored {
			restored = append(restored, kver)
		}
	}
	return restored, nil
}

// selectStockBackupForKernel resolves the stock nvidia.ko backup inside
// stock/<kernel>/ for wantDriverVer, handling both versioned
// (<driverVer>/nvidia.ko) and legacy unversioned (nvidia.ko) layouts while
// refusing to restore a backup whose driver version conflicts with wantDriverVer.
func selectStockBackupForKernel(h sys.Host, kernelStockDir, wantDriverVer string) (backupPath, mismatchVer string) {
	return selectStockModuleBackupForKernel(h, kernelStockDir, wantDriverVer, "nvidia")
}

func selectStockModuleBackupForKernel(h sys.Host, kernelStockDir, wantDriverVer, modName string) (backupPath, mismatchVer string) {
	fileName := modName + ".ko"

	// 1. Exact versioned backup: stock/<kernel>/<driverVer>/<modName>.ko.
	if wantDriverVer != "" {
		cand := filepath.Join(kernelStockDir, wantDriverVer, fileName)
		if pathExists(h, cand) {
			return cand, ""
		}
	}

	// 2. Kernel-level path: stock/<kernel>/<modName>.ko (symlink or legacy regular file).
	legacyPath := filepath.Join(kernelStockDir, fileName)
	if pathExists(h, legacyPath) {
		if wantDriverVer != "" {
			if target, err := h.Readlink(legacyPath); err == nil {
				linkedVer := filepath.Dir(target)
				if linkedVer != "" && linkedVer != "." && linkedVer != wantDriverVer {
					return "", linkedVer
				}
			} else if raw, err := h.ReadFile(legacyPath); err == nil {
				if modVer := driver.ReadModuleVersionFromELF(raw); modVer != "" && modVer != wantDriverVer {
					return "", modVer
				}
			}
		}
		return legacyPath, ""
	}

	// 3. Versioned subdirectories without a symlink.
	subEntries, err := h.ReadDir(kernelStockDir)
	if err != nil {
		return "", ""
	}
	var versioned []struct {
		ver  string
		path string
	}
	for _, sub := range subEntries {
		if !sub.IsDir() || strings.HasPrefix(sub.Name(), ".") {
			continue
		}
		cand := filepath.Join(kernelStockDir, sub.Name(), fileName)
		if pathExists(h, cand) {
			versioned = append(versioned, struct {
				ver  string
				path string
			}{ver: sub.Name(), path: cand})
		}
	}
	if len(versioned) == 0 {
		return "", ""
	}
	if wantDriverVer == "" {
		if len(versioned) == 1 {
			return versioned[0].path, ""
		}
		return "", ""
	}
	return "", versioned[0].ver
}

func removeManifestOwnedFiles(h sys.Host, dryRun bool, stdout, stderr io.Writer) {
	mPath := rootRel(h, config.InstalledFilesPath)
	data, err := h.ReadFile(mPath)
	if err != nil {
		return
	}
	m, err := config.ParseManifest(data)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: could not parse %s: %v\n", config.InstalledFilesPath, err)
		return
	}
	for _, entry := range m.Entries {
		full := rootRel(h, entry.Path)
		if !pathExists(h, full) {
			continue
		}
		sum, err := sys.FileSHA256(h, full)
		if err != nil {
			continue
		}
		if sum != entry.SHA256 {
			fmt.Fprintf(stdout, "Kept %s (modified since install).\n", entry.Path)
			continue
		}
		if dryRun {
			fmt.Fprintf(stdout, "[dry-run] would remove %s\n", entry.Path)
			continue
		}
		if err := h.Remove(full); err != nil {
			fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: remove %s: %v\n", entry.Path, err)
		}
	}
}

func removeCLIAliasSymlinks(h sys.Host, dryRun bool, stdout, stderr io.Writer) {
	var dirs []string
	seen := make(map[string]bool)
	addDir := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" {
			return
		}
		d = filepath.Clean(d)
		if !seen[d] {
			seen[d] = true
			dirs = append(dirs, d)
		}
	}
	addDir(h.Getenv("GEFORCE_SRIOV_BINDIR"))
	addDir("/usr/local/bin")
	addDir("/usr/bin")

	for _, dir := range dirs {
		for _, alias := range cliAliasNames {
			aliasPath := filepath.Join(dir, alias)
			fullPath := rootRel(h, aliasPath)
			fi, err := h.Lstat(fullPath)
			if err != nil || fi.Mode()&fs.ModeSymlink == 0 {
				continue
			}
			target, err := h.Readlink(fullPath)
			if err != nil || filepath.Base(target) != "geforce-sriov" {
				continue
			}
			if dryRun {
				fmt.Fprintf(stdout, "[dry-run] would remove %s\n", fullPath)
				continue
			}
			if err := h.Remove(fullPath); err != nil {
				fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: remove %s: %v\n", aliasPath, err)
			}
		}
	}
}

func removeIfPresent(h sys.Host, fullPath string, dryRun bool, stdout io.Writer) {
	if !pathExists(h, fullPath) {
		return
	}
	if dryRun {
		fmt.Fprintf(stdout, "[dry-run] would remove %s\n", fullPath)
		return
	}
	_ = h.Remove(fullPath)
}

func removeManagedLibvirtHooks(h sys.Host, dryRun bool, stdout, stderr io.Writer) {
	for _, hookPath := range []string{vm.LibvirtHookDropIn, vm.LibvirtHookMainPath} {
		fullPath := rootRel(h, hookPath)
		data, err := h.ReadFile(fullPath)
		if err != nil {
			continue
		}
		if !strings.Contains(string(data), vm.LibvirtHookMarker) {
			continue
		}
		if dryRun {
			fmt.Fprintf(stdout, "[dry-run] would remove %s\n", fullPath)
			continue
		}
		if err := h.Remove(fullPath); err != nil {
			fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: remove %s: %v\n", hookPath, err)
		}
	}
}

func removeGuestToolsISOAndRecord(ctx context.Context, h sys.Host, backend vm.Backend, dryRun bool, stdout, stderr io.Writer) {
	type isoTarget struct {
		volID string
		path  string
	}
	var targets []isoTarget
	recVolID, recISOPath, hasRec := vm.ReadGuestToolsRecord(h)
	if hasRec && recISOPath != "" {
		targets = append(targets, isoTarget{volID: recVolID, path: recISOPath})
	}
	if recISOPath != vm.DefaultGuestISOPath {
		targets = append(targets, isoTarget{path: vm.DefaultGuestISOPath})
	}

	for _, t := range targets {
		fullPath := rootRel(h, t.path)
		if !pathExists(h, fullPath) {
			continue
		}
		if dryRun {
			fmt.Fprintf(stdout, "[dry-run] would remove %s\n", fullPath)
			continue
		}
		if refVM := findVMReferencingISO(ctx, h, backend, t.volID, t.path); refVM != "" {
			fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: keeping guest-tools ISO %s (still referenced by VM %s)\n", t.path, refVM)
			continue
		}
		if err := h.Remove(fullPath); err != nil {
			fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: remove %s: %v\n", t.path, err)
		}
	}

	removeIfPresent(h, rootRel(h, vm.GuestToolsRecordFile), dryRun, stdout)
}

func findVMReferencingISO(ctx context.Context, h sys.Host, backend vm.Backend, volID, isoPath string) string {
	if backend != nil {
		if vms, err := backend.ListVMs(ctx); err == nil {
			for _, v := range vms {
				if v.ISOAttached && isoRefMatches(v.ISOPath, volID, isoPath) {
					return v.ID
				}
			}
		}
	}

	// Also inspect Proxmox VM configs directly on disk so an un-ejected or
	// pending config reference (or a Proxmox host without qm on PATH) never
	// loses its backing ISO file.
	pveConfDir := h.RootPath("etc", "pve", "qemu-server")
	if entries, err := h.ReadDir(pveConfDir); err == nil {
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, de := range entries {
			name := de.Name()
			if !strings.HasSuffix(name, ".conf") {
				continue
			}
			vmid := strings.TrimSuffix(name, ".conf")
			raw, err := h.ReadFile(filepath.Join(pveConfDir, name))
			if err != nil {
				continue
			}
			text := string(raw)
			if detail := vm.ParseProxmoxConfig(vmid, text); detail.ISOAttached && isoRefMatches(detail.ISOPath, volID, isoPath) {
				return vmid
			}
			if (volID != "" && strings.Contains(text, volID)) || (isoPath != "" && strings.Contains(text, isoPath)) {
				return vmid
			}
		}
	}

	// Inspect libvirt XML definitions on disk for direct ISO path references.
	libvirtDir := h.RootPath("etc", "libvirt", "qemu")
	if entries, err := h.ReadDir(libvirtDir); err == nil && isoPath != "" {
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, de := range entries {
			name := de.Name()
			if !strings.HasSuffix(name, ".xml") {
				continue
			}
			raw, err := h.ReadFile(filepath.Join(libvirtDir, name))
			if err != nil {
				continue
			}
			if strings.Contains(string(raw), isoPath) {
				return strings.TrimSuffix(name, ".xml")
			}
		}
	}

	return ""
}

func isoRefMatches(vmISOPath, volID, isoPath string) bool {
	ref := strings.TrimSpace(vmISOPath)
	if ref == "" {
		return false
	}
	if volID != "" && ref == volID {
		return true
	}
	if isoPath != "" && ref == isoPath {
		return true
	}
	if isoPath != "" && vm.IsGuestToolsISO(ref) {
		base := filepath.Base(isoPath)
		if ref == base || strings.HasSuffix(ref, "/"+base) || strings.HasSuffix(ref, ":"+base) {
			return true
		}
	}
	return false
}
