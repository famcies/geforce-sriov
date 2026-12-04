package activate

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const nvidiaUVMDisableHMMParam = "uvm_disable_hmm=1"

// RMGPUID computes NVIDIA's 32-bit RM GPU ID (gpuGenerate32BitId) used by the
// gpu_allow parameter of nvidia_modeset and nvidia_drm.
func RMGPUID(pf devices.BDF) uint32 {
	return ((pf.Domain & 0xffff) << 16) | (uint32(pf.Bus) << 8) | uint32(pf.Slot)
}

// BuildGPUAllow returns a comma-separated list of RM GPU IDs for selected boot-VGA
// cards when cfg.KeepBootDisplay() is true (empty string otherwise).
func BuildGPUAllow(cfg config.Config, cards []CardInfo) string {
	if !cfg.KeepBootDisplay() {
		return ""
	}
	var ids []string
	for _, c := range cards {
		if c.BootVGA {
			ids = append(ids, fmt.Sprintf("0x%x", RMGPUID(c.BDF)))
		}
	}
	return strings.Join(ids, ",")
}

// loadDriverForActivation stops the display manager (only if permitted), loads nvidia,
// and loads nvidia_modeset/nvidia_drm with gpu_allow when host_display is console or desktop.
func loadDriverForActivation(ctx context.Context, host sys.Host, cfg config.Config, cards []CardInfo, opts Options) (dmStopped bool, err error) {
	if cfg.KeepBootDisplay() {
		for _, c := range cards {
			if c.BootVGA {
				_ = handoffFirmwareFB(host, cfg, c, opts)
			}
		}
		dmStopped, err = stopDisplayManagerIfNeeded(ctx, host, opts)
		if err != nil {
			return false, err
		}
	} else {
		// D152: If a boot GPU still has a firmware framebuffer bound when host_display=off
		// (for example when no PCI remove/rescan ran before driver load), leave a final notice
		// on /dev/tty0 before loading nvidia freezes or blanks the monitor.
		for _, c := range cards {
			if c.BootVGA && len(boundFirmwareFBs(host, c)) > 0 {
				writeBootDisplayOffScreenNote(host, c, opts)
			}
		}
	}

	if err := loadKernelModule(ctx, host, "nvidia", nil, opts); err != nil {
		return dmStopped, err
	}
	if err := checkGSPOff(host); err != nil {
		return dmStopped, err
	}

	// Re-inspect cards now that nvidia may have bound them.
	if !opts.DryRun {
		for i := range cards {
			cards[i] = InspectCard(host, cards[i].BDF)
		}
	}
	return dmStopped, nil
}

// finishDisplayAndCUDA loads nvidia_uvm (if host_cuda=on), loads nvidia_modeset/nvidia_drm
// with gpu_allow (if host_display is console or desktop), and restarts display-manager if activation stopped it.
func finishDisplayAndCUDA(ctx context.Context, host sys.Host, cfg config.Config, cards []CardInfo, dmStopped bool, opts Options) error {
	if cfg.HostCUDA {
		if err := loadKernelModule(ctx, host, "nvidia_uvm", []string{nvidiaUVMDisableHMMParam}, opts); err != nil {
			return err
		}
	}

	if cfg.KeepBootDisplay() {
		allow := BuildGPUAllow(cfg, cards)
		if allow == "" {
			opts.warnf("host_display=%s is configured, but no selected GPU has boot_vga=1; skipping display modules", cfg.HostDisplay)
		} else {
			if err := loadDisplayModules(ctx, host, allow, cfg.HostDisplay == config.HostDisplayConsole, opts); err != nil {
				return err
			}
		}
	}

	ensureDeviceNodes(ctx, host, cfg, opts)

	if dmStopped {
		if opts.DryRun {
			opts.logf("[dry-run] systemctl start display-manager.service")
		} else {
			opts.logf("restarting display-manager.service")
			_, _ = host.Run(ctx, "systemctl", "start", "display-manager.service")
		}
	}
	return nil
}

func stopDisplayManagerIfNeeded(ctx context.Context, host sys.Host, opts Options) (bool, error) {
	active, err := host.IsUnitActive(ctx, "display-manager.service")
	if err != nil || !active {
		return false, nil
	}
	if !opts.StopDM {
		return false, exitErr(ExitRefused,
			"display-manager.service is active; re-run with --stop-display-manager to stop it during activation")
	}
	if opts.DryRun {
		opts.logf("[dry-run] systemctl stop display-manager.service")
		return true, nil
	}
	opts.logf("stopping display-manager.service")
	res, err := host.Run(ctx, "systemctl", "stop", "display-manager.service")
	if err != nil || res.ExitCode != 0 {
		return false, exitErr(ExitFail, "failed to stop display-manager.service (exit %d): %s",
			res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return true, nil
}

func loadDisplayModules(ctx context.Context, host sys.Host, gpuAllow string, fbdev bool, opts Options) error {
	if gpuAllow == "" {
		return exitErr(ExitRefused, "refusing to load nvidia_modeset/nvidia_drm with empty gpu_allow")
	}
	if err := loadKernelModule(ctx, host, "nvidia_modeset", []string{"gpu_allow=" + gpuAllow}, opts); err != nil {
		return err
	}
	// Desktop mode uses fbdev=0: nvidia-drm's fbdev console is known to hang
	// VT switches / Xorg on some kernels, and the desktop itself provides the
	// display. Console mode keeps fbdev=1 so the text TTY stays visible.
	fbdevArg := "fbdev=0"
	if fbdev {
		fbdevArg = "fbdev=1"
	}
	return loadKernelModule(ctx, host, "nvidia_drm", []string{"modeset=1", fbdevArg, "gpu_allow=" + gpuAllow}, opts)
}

// ensureDeviceNodes creates missing /dev/nvidia* device nodes (including
// /dev/nvidia-uvm, /dev/nvidia-uvm-tools, and /dev/nvidia-modeset) using
// NVIDIA's nvidia-modprobe. Kernel modules do not create class devices for
// UVM or modeset, so running nvidia-modprobe after loading them ensures host
// CUDA and containers find the nodes on boot. Non-fatal on failure.
func ensureDeviceNodes(ctx context.Context, host sys.Host, cfg config.Config, opts Options) {
	if !cfg.HostCUDA && !cfg.KeepBootDisplay() {
		return
	}
	if opts.DryRun {
		if cfg.KeepBootDisplay() {
			opts.logf("[dry-run] nvidia-modprobe -c 255 -m")
		}
		if cfg.HostCUDA {
			opts.logf("[dry-run] nvidia-modprobe -u -c 0")
		}
		return
	}

	nodeMissing := func(logical string) bool {
		_, err := host.Stat(rootRel(host, logical))
		return err != nil
	}

	var coreArgs []string
	if moduleLoaded(host, "nvidia") && nodeMissing("/dev/nvidiactl") {
		coreArgs = append(coreArgs, "-c", "255")
	}
	if cfg.KeepBootDisplay() && moduleLoaded(host, "nvidia_modeset") && nodeMissing("/dev/nvidia-modeset") {
		coreArgs = append(coreArgs, "-m")
	}
	if len(coreArgs) > 0 {
		if _, err := host.LookPath("nvidia-modprobe"); err == nil {
			res, err := host.Run(ctx, "nvidia-modprobe", coreArgs...)
			if err != nil || res.ExitCode != 0 {
				opts.warnf("nvidia-modprobe %s failed (exit %d): %s",
					strings.Join(coreArgs, " "), res.ExitCode, strings.TrimSpace(res.Stderr))
			}
		}
	}

	if cfg.HostCUDA && (nodeMissing("/dev/nvidia-uvm") || nodeMissing("/dev/nvidia-uvm-tools")) {
		if _, err := host.LookPath("nvidia-modprobe"); err == nil {
			res, err := host.Run(ctx, "nvidia-modprobe", "-u", "-c", "0")
			if err != nil || res.ExitCode != 0 {
				opts.warnf("nvidia-modprobe -u -c 0 failed (exit %d): %s",
					res.ExitCode, strings.TrimSpace(res.Stderr))
			}
		} else {
			opts.warnf("nvidia-modprobe not found; /dev/nvidia-uvm was not created automatically")
		}
	}
}

func isProxmoxHost(host sys.Host) bool {
	if _, err := host.Stat(rootRel(host, "/usr/share/perl5/PVE/QemuServer.pm")); err == nil {
		return true
	}
	if _, err := host.Stat(rootRel(host, "/etc/pve/qemu-server")); err == nil {
		return true
	}
	return false
}

// writeBootDisplayOffScreenNote writes the final notice to /dev/tty0 before a boot GPU's
// firmware framebuffer is released or taken over with host_display=off (D152).
// Best effort: missing or unwritable /dev/tty0 never aborts activation or creates a bogus file.
func writeBootDisplayOffScreenNote(host sys.Host, card CardInfo, opts Options) {
	reach := "Reach this host over SSH."
	if isProxmoxHost(host) {
		reach = "Reach this host over SSH or the Proxmox VE web interface (https://<this host's address>:8006)."
	}
	note := fmt.Sprintf(
		"\n\ngeforce-sriov: GPU %s now runs virtual machines, so the host display is off.\n%s\nTo keep the screen on this GPU: sudo geforce-sriov setup --host-display console (or desktop).\n",
		card.BDF, reach,
	)
	if opts.DryRun {
		opts.logf("[dry-run] %s: would write host-display-off notice to /dev/tty0 before releasing framebuffer", card.BDF)
		return
	}
	tty0 := rootRel(host, "/dev/tty0")
	if _, err := host.Stat(tty0); err != nil {
		opts.logf("%s: skipping /dev/tty0 screen notice (%v); activation continues", card.BDF, err)
		return
	}
	if err := host.WriteFile(tty0, []byte(note), 0o600); err != nil {
		opts.warnf("%s: could not write host-display-off notice to /dev/tty0 (%v); activation continues", card.BDF, err)
	}
}

// boundFirmwareFBs returns bound simple-framebuffer.* / efi-framebuffer.* platform device names
// attached directly to card's PCI device, or nil if nvidia-drm already owns fb0 or none are bound.
func boundFirmwareFBs(host sys.Host, card CardInfo) []string {
	if name, err := sys.ReadTrimmed(host, host.SysfsPath("class", "graphics", "fb0", "name")); err == nil {
		if strings.HasPrefix(name, "nvidia-drmdrmfb") {
			return nil // nvidia-drm already owns fb0
		}
	}

	pfReal, err := host.Realpath(host.SysfsPath("bus", "pci", "devices", card.BDF.String()))
	if err != nil {
		return nil
	}
	platDir := host.SysfsPath("bus", "platform", "devices")
	entries, err := host.ReadDir(platDir)
	if err != nil {
		return nil
	}
	var out []string
	for _, de := range entries {
		name := de.Name()
		if !strings.HasPrefix(name, "simple-framebuffer.") && !strings.HasPrefix(name, "efi-framebuffer.") {
			continue
		}
		real, err := host.Realpath(filepath.Join(platDir, name))
		if err != nil || filepath.Dir(real) != pfReal {
			continue
		}
		drvLink := filepath.Join(platDir, name, "driver")
		if _, err := host.Readlink(drvLink); err != nil {
			continue // already unbound
		}
		out = append(out, name)
	}
	return out
}

// handoffFirmwareFB releases a simple-framebuffer platform device bound to card's PCI device
// before removing/rescanning the boot display GPU. When host_display=off, it writes a final
// notice to /dev/tty0 first so the frozen monitor explains how to reach the host (D152).
func handoffFirmwareFB(host sys.Host, cfg config.Config, card CardInfo, opts Options) error {
	fbs := boundFirmwareFBs(host, card)
	if len(fbs) == 0 {
		return nil
	}
	if !cfg.KeepBootDisplay() {
		writeBootDisplayOffScreenNote(host, card, opts)
	}
	platDir := host.SysfsPath("bus", "platform", "devices")
	for _, name := range fbs {
		if opts.DryRun {
			opts.logf("[dry-run] %s: would release firmware framebuffer %s", card.BDF, name)
			return nil
		}
		unbind := filepath.Join(platDir, name, "driver", "unbind")
		opts.logf("%s: releasing firmware framebuffer %s", card.BDF, name)
		if err := host.WriteFile(unbind, []byte(name), 0o644); err != nil {
			opts.warnf("%s: releasing firmware framebuffer %s failed: %v", card.BDF, name, err)
		}
	}
	return nil
}
