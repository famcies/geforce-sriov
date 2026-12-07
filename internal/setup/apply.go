package setup

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	geforcesriov "github.com/noon-at-cgn/geforce-sriov"
	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/booter"
	"github.com/noon-at-cgn/geforce-sriov/internal/bundle"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

const (
	defaultBinDir   = "/usr/local/bin"
	defaultHookPath = "/usr/local/lib/geforce-sriov/libgeforce_sriov.so"
	systemdDir      = "/etc/systemd/system"
)

type runtimeOpts struct {
	downloadOpts bundle.DownloadOptions
	binDir       string
	hookPath     string
	srcRoot      string
}

// Run executes `geforce-sriov setup [args...]`.
// Returns CLI exit code (0=ok, 1=failed, 2=usage, 3=refused/precondition, 4=busy, 5=cold-cycle-needed).
func Run(ctx context.Context, h sys.Host, patcher driver.Patcher, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return runWithOpts(ctx, h, patcher, args, stdin, stdout, stderr, runtimeOpts{})
}

func runWithOpts(ctx context.Context, h sys.Host, patcher driver.Patcher, args []string, stdin io.Reader, stdout, stderr io.Writer, rt runtimeOpts) int {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = stdout
	}

	flags, err := ParseFlags(h, args)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov setup: %v\n", err)
		return ExitUsage
	}
	if flags.Help {
		PrintHelp(stdout)
		return ExitOK
	}

	snap := detectHost(ctx, h, flags)
	plan, err := buildInitialPlan(h, snap, flags)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov setup: %v\n", err)
		return ExitRefused
	}

	interactive := !plan.Yes
	if interactive {
		if !h.IsTTY(0) {
			printPlan(stdout, snap, plan)
			fmt.Fprintln(stdout)
			fmt.Fprintln(stderr, "Not running on an interactive terminal; nothing changed. Re-run with --yes (-y) to apply.")
			return ExitRefused
		}
		if stdin == nil {
			fmt.Fprintln(stderr, "No interactive input stream available; re-run with --yes (-y).")
			return ExitRefused
		}
		reader := bufio.NewReader(stdin)
		proceed, code := runInteractiveWizard(h, snap, plan, reader, stdout, stderr)
		if !proceed {
			return code
		}
	} else {
		printPlan(stdout, snap, plan)
		fmt.Fprintln(stdout)
		proceed, code := finalizePreApplySteps(h, snap, plan, nil, stdout, stderr)
		if !proceed {
			return code
		}
	}

	return applyPlan(ctx, h, patcher, snap, plan, stdout, stderr, rt)
}

func resolveRuntimePaths(h sys.Host, rt runtimeOpts) (binDir, hookPath, srcRoot string) {
	binDir = rt.binDir
	if binDir == "" {
		binDir = h.Getenv("GEFORCE_SRIOV_BINDIR")
	}
	if binDir == "" {
		binDir = defaultBinDir
	}

	hookPath = rt.hookPath
	if hookPath == "" {
		hookPath = h.Getenv("GEFORCE_SRIOV_HOOK")
	}
	if hookPath == "" {
		hookPath = defaultHookPath
	}

	srcRoot = rt.srcRoot
	if srcRoot == "" {
		srcRoot = h.Getenv("GEFORCE_SRIOV_SRC_ROOT")
	}
	if srcRoot == "" {
		srcRoot = vm.FindShareDir(h)
	}
	return binDir, hookPath, srcRoot
}

func applyPlan(ctx context.Context, h sys.Host, patcher driver.Patcher, snap HostSnapshot, plan *SetupPlan, stdout, stderr io.Writer, rt runtimeOpts) int {
	binDir, hookPath, srcRoot := resolveRuntimePaths(h, rt)
	driverCards := toDriverCards(snap, plan.Config)

	// Dry-run path: show every action including major-matched NVKMS resolution without mutating.
	if plan.DryRun {
		return runDryPlan(ctx, h, snap, plan, stdout, stderr, binDir)
	}

	// Hard safety refusal: mutating setup requires root.
	if h.Geteuid() != 0 {
		fmt.Fprintln(stderr, "geforce-sriov setup requires root privileges (run with sudo).")
		return ExitRefused
	}

	// 1. Write /etc/geforce-sriov/config atomically (backing up modified existing config to .bak).
	if err := writeConfigWithBackup(h, snap, plan.Config, stdout); err != nil {
		fmt.Fprintf(stderr, "geforce-sriov setup: write config failed: %v\n", err)
		return ExitFail
	}

	// 2. Compute D194 livepatch/identity plan and install systemd units (+ libvirt hook if present).
	selectedCards := selectedActivateCards(snap, plan.Config)
	lpPlan := activate.PlanLivepatch(plan.Config, selectedCards)
	if err := installSystemdUnits(ctx, h, snap, plan.Config, lpPlan, binDir, hookPath, stdout); err != nil {
		fmt.Fprintf(stderr, "geforce-sriov setup: install systemd units failed: %v\n", err)
		return ExitFail
	}
	if err := installLibvirtQEMUHook(h, binDir, stdout); err != nil {
		fmt.Fprintf(stderr, "geforce-sriov setup: install libvirt QEMU hook failed: %v\n", err)
		return ExitFail
	}

	var prepRes *driver.PrepareResult
	var modprobeChanged []string
	var isoLoc *vm.GuestISOLocation
	targetDriverVer := snap.InstalledDriver
	var extractedLinuxRun string
	var extractedWinExe string
	var linuxGuestVer string
	var nvkmsPath string

	// 3. Driver preparation, NVKMS resolution, DKMS livepatch, hooks, host libs, guest ISO.
	if !plan.SkipDriver {
		var hostRunPath string
		if plan.Bundle != nil {
			targetDriverVer = plan.Bundle.Host.Version
			linuxGuestVer = plan.Bundle.LinuxGuest.Version
			extractDir := hostPath(h, filepath.Join(config.StateDir, "nvidia"))

			if plan.NeedsHostInstall {
				hostRunPath = filepath.Join(extractDir, plan.Bundle.Host.BaseName())
				if err := bundle.ExtractMember(h, plan.Bundle, bundle.PartHost, hostRunPath); err != nil {
					fmt.Fprintf(stderr, "geforce-sriov setup: extract host driver failed: %v\n", err)
					return ExitFail
				}
				_ = h.Chmod(hostRunPath, 0o755)
			}

			needLinuxGuest := plan.Config.KeepBootDisplay() ||
				plan.Config.HostCUDA || plan.Config.GuestTools
			if needLinuxGuest {
				extractedLinuxRun = filepath.Join(extractDir, plan.Bundle.LinuxGuest.BaseName())
				if err := bundle.ExtractMember(h, plan.Bundle, bundle.PartLinuxGuest, extractedLinuxRun); err != nil {
					fmt.Fprintf(stderr, "geforce-sriov setup: extract Linux guest driver failed: %v\n", err)
					return ExitFail
				}
				_ = h.Chmod(extractedLinuxRun, 0o755)
				kept, _ := bundle.ReadKeptInputs(h, "")
				kept.CompanionPath = extractedLinuxRun
				kept.CompanionVersion = linuxGuestVer
				_ = bundle.WriteKeptInputs(h, "", kept)
			}

			if plan.Config.GuestTools {
				extractedWinExe = filepath.Join(extractDir, plan.Bundle.WindowsGuest.BaseName())
				if err := bundle.ExtractMember(h, plan.Bundle, bundle.PartWindowsGuest, extractedWinExe); err != nil {
					fmt.Fprintf(stderr, "geforce-sriov setup: extract Windows guest driver failed: %v\n", err)
					return ExitFail
				}
			}
		}

		// B1-safe major-matched NVKMS resolution ONLY when host display is enabled
		// (Host CUDA only needs nvidia-uvm from extractedLinuxRun, never open-gpu-kernel-modules).
		var nvkmsVer string
		if plan.Config.KeepBootDisplay() {
			hasLinuxGuest := extractedLinuxRun != ""
			if !hasLinuxGuest && targetDriverVer != "" {
				if p, _ := driver.DiscoverLinuxGuestRun(h, devices.VersionMajor(targetDriverVer)); p != "" {
					hasLinuxGuest = true
				}
			}
			var code int
			nvkmsPath, nvkmsVer, code = resolveNVKMSSource(ctx, h, plan, targetDriverVer, linuxGuestVer, hasLinuxGuest, stdout, stderr, rt.downloadOpts)
			if code != ExitOK {
				return code
			}
		}

		prepOpts := driver.PrepareOptions{
			Config:            plan.Config,
			Cards:             driverCards,
			Kernel:            snap.KernelRelease,
			DriverVersion:     targetDriverVer,
			HostRunPath:       hostRunPath,
			LinuxGuestRunPath: extractedLinuxRun,
			LinuxGuestVersion: linuxGuestVer,
			NVKMSSourcePath:   nvkmsPath,
			NVKMSVersion:      nvkmsVer,
			Patcher:           patcher,
			Force:             plan.Force,
			Rebuild:           plan.Force,
		}
		var err error
		prepRes, err = driver.Prepare(ctx, h, prepOpts)
		if err != nil {
			fmt.Fprintf(stderr, "geforce-sriov setup: driver preparation failed: %v\n", err)
			return classifyDriverError(err)
		}
		targetDriverVer = prepRes.DriverVersion
		if prepRes.AlreadyPrepared {
			fmt.Fprintf(stdout, "Host driver %s for kernel %s is already prepared.\n", prepRes.DriverVersion, prepRes.Kernel)
		} else {
			fmt.Fprintf(stdout, "Prepared patched host driver %s for kernel %s.\n", prepRes.DriverVersion, prepRes.Kernel)
		}
		for _, w := range prepRes.Warnings {
			fmt.Fprintf(stdout, "Warning: %s\n", w)
		}
		if len(prepRes.RemovedHostModules) > 0 {
			fmt.Fprintf(stdout, "Removed %d unneeded host-only kernel module(s).\n", len(prepRes.RemovedHostModules))
		}
		if prepRes.Modprobe != nil {
			modprobeChanged = append(modprobeChanged, prepRes.Modprobe.Changed...)
		}

		// Install DKMS PCI helper and (when Ampere/Ada needs ARI or Tensor-FP32) SEC2 PLM helper.
		if srcRoot != "" {
			if _, statErr := h.Stat(filepath.Join(srcRoot, "kernel", "geforce_sriov.c")); statErr == nil {
				if err := driver.InstallDKMSLivepatch(ctx, h, srcRoot, snap.KernelRelease, plan.Force); err != nil {
					fmt.Fprintf(stderr, "geforce-sriov setup: DKMS PCI helper install failed: %v\n", err)
					return ExitFail
				}
				fmt.Fprintf(stdout, "Installed geforce_sriov DKMS PCI helper for kernel %s.\n", snap.KernelRelease)
			}
			if needsPLMHelper(selectedCards, plan.Config) {
				if _, statErr := h.Stat(filepath.Join(srcRoot, "kernel-plm", "main.c")); statErr == nil {
					if err := driver.InstallDKMSPLMHelper(ctx, h, srcRoot, snap.KernelRelease, plan.Force); err != nil {
						fmt.Fprintf(stderr, "geforce-sriov setup: DKMS SEC2 PLM helper install failed: %v\n", err)
						return ExitFail
					}
					fmt.Fprintf(stdout, "Installed geforce_sriov_plm DKMS SEC2 PLM helper for kernel %s.\n", snap.KernelRelease)
				}
			}
		}

		// Install multi-distro kernel update hooks.
		if khRes, err := driver.InstallKernelHooks(h, binDir); err != nil {
			fmt.Fprintf(stderr, "geforce-sriov setup: kernel hook install failed: %v\n", err)
			return ExitFail
		} else if len(khRes.Installed) > 0 {
			fmt.Fprintf(stdout, "Installed kernel upgrade hooks (%d files).\n", len(khRes.Installed))
		}

		// Revert any active host libcuda cross-generation P2P patch BEFORE syncing/restoring
		// host libraries when cross-gen P2P or host CUDA is disabled so RestoreHostLibs sees
		// the original stock SHA-256 cleanly without a spurious "changed since install" warning.
		if driver.HasActiveLibCUDACrossP2PBackup(h, "") &&
			(plan.Config.P2PMode() != config.P2PCross || !plan.Config.HostCUDA) {
			revertLibCUDACrossP2P(h, stdout)
		}

		// Sync host CUDA / desktop libraries (or restore if previously installed and now disabled).
		if plan.Config.HostCUDA || plan.Config.WantHostDesktop() || hasNVLibsManifest(h) {
			libsLinuxRun := extractedLinuxRun
			libsLinuxVer := linuxGuestVer
			if libsLinuxRun == "" && prepRes != nil {
				libsLinuxRun = prepRes.Record.LinuxPkgPath
				if libsLinuxVer == "" {
					libsLinuxVer = prepRes.Record.LinuxPkgVersion
				}
			}
			nvRes, err := driver.SyncHostLibs(ctx, h, driver.NVLibsOptions{
				HostCUDA:      plan.Config.HostCUDA,
				HostDesktop:   plan.Config.WantHostDesktop(),
				LinuxGuestRun: libsLinuxRun,
				DriverVersion: libsLinuxVer,
			})
			if err != nil {
				fmt.Fprintf(stderr, "geforce-sriov setup: host library sync failed: %v\n", err)
				return ExitFail
			}
			for _, w := range nvRes.Warnings {
				fmt.Fprintf(stdout, "Warning: %s\n", w)
			}
			if len(nvRes.Installed) > 0 {
				fmt.Fprintf(stdout, "Installed %d host CUDA/desktop library file(s).\n", len(nvRes.Installed))
			} else if len(nvRes.Restored) > 0 {
				fmt.Fprintf(stdout, "Restored %d host library file(s).\n", len(nvRes.Restored))
			}
		}

		// Sync host libcuda cross-gen P2P patch (or revert if disabled/same-gen).
		if rc := syncLibCUDACrossP2P(ctx, h, plan.Config, stdout, stderr); rc != ExitOK {
			return rc
		}

		// Build combined guest-tools ISO when enabled and guest-tools source directory is available.
		if plan.Config.GuestTools {
			isoLoc = tryBuildGuestISO(ctx, h, snap, plan, srcRoot, extractedLinuxRun, linuxGuestVer, extractedWinExe, stdout)
		}
	} else {
		// Even with --skip-driver, always keep modprobe.d consistent with config!
		mpRes, err := driver.SyncModprobe(h, plan.Config, driverCards...)
		if err != nil {
			fmt.Fprintf(stderr, "geforce-sriov setup: modprobe sync failed: %v\n", err)
			return ExitFail
		}
		modprobeChanged = append(modprobeChanged, mpRes.Changed...)
		for _, w := range mpRes.Warnings {
			fmt.Fprintf(stdout, "Warning: %s\n", w)
		}
		if rc := syncLibCUDACrossP2P(ctx, h, plan.Config, stdout, stderr); rc != ExitOK {
			return rc
		}
		if plan.Config.GuestTools {
			if plan.Bundle != nil {
				extractDir := hostPath(h, filepath.Join(config.StateDir, "nvidia"))
				if plan.Bundle.LinuxGuest.Name != "" {
					extractedLinuxRun = filepath.Join(extractDir, plan.Bundle.LinuxGuest.BaseName())
					if err := bundle.ExtractMember(h, plan.Bundle, bundle.PartLinuxGuest, extractedLinuxRun); err != nil {
						fmt.Fprintf(stderr, "geforce-sriov setup: extract Linux guest driver failed: %v\n", err)
						return ExitFail
					}
					_ = h.Chmod(extractedLinuxRun, 0o755)
					linuxGuestVer = plan.Bundle.LinuxGuest.Version
				}
				if plan.Bundle.WindowsGuest.Name != "" {
					extractedWinExe = filepath.Join(extractDir, plan.Bundle.WindowsGuest.BaseName())
					if err := bundle.ExtractMember(h, plan.Bundle, bundle.PartWindowsGuest, extractedWinExe); err != nil {
						fmt.Fprintf(stderr, "geforce-sriov setup: extract Windows guest driver failed: %v\n", err)
						return ExitFail
					}
				}
			}
			isoLoc = tryBuildGuestISO(ctx, h, snap, plan, srcRoot, extractedLinuxRun, linuxGuestVer, extractedWinExe, stdout)
		}
	}

	// 3b. Extract or hint ARI booter firmware for Ada/Ampere when ARI is enabled.
	ensureBooterFirmware(h, snap, plan, nvkmsPath, stdout)

	// 4. Determine whether a reboot is needed before activating.
	rebootNeeded, rebootReason := checkRebootNeeded(h, lpPlan, prepRes, modprobeChanged)
	if rebootNeeded {
		// Best-effort scaled type table generation if stock XML is present and nvidia is loaded.
		if _, err := h.Stat(hostPath(h, config.StockVGPUConfigXML)); err == nil {
			_, _ = driver.GenerateTypeTable(ctx, h, plan.Config, driverCards, targetDriverVer)
		}

		fmt.Fprintln(stdout)
		fmt.Fprintf(stdout, "Reboot required before activation: %s\n", rebootReason)
		// UX5: ALWAYS print closing warnings (including pve-nvidia-sriov@ warning!) and next steps on reboot exit.
		printClosing(stdout, snap, plan, isoLoc, true)
		return ExitOK
	}

	// 5. Activate directly in-process (zero self-exec!).
	actOpts := activate.Options{
		Force:    plan.Force,
		Stage:    activate.StageFull,
		StopDM:   plan.StopDM,
		Out:      stdout,
		ErrOut:   stderr,
		BinDir:   binDir,
		HookPath: hookPath,
	}
	if _, err := h.Stat(hostPath(h, config.StockVGPUConfigXML)); err == nil {
		actOpts.GenerateTypeTable = func(tctx context.Context) error {
			_, err := driver.GenerateTypeTable(tctx, h, plan.Config, driverCards, targetDriverVer)
			return err
		}
	}

	if err := activate.Run(ctx, h, plan.Config, actOpts); err != nil {
		var exitErr *activate.ExitError
		if errors.As(err, &exitErr) {
			fmt.Fprintf(stderr, "geforce-sriov setup: %v\n", exitErr)
			return exitErr.Code
		}
		fmt.Fprintf(stderr, "geforce-sriov setup: activation failed: %v\n", err)
		return ExitFail
	}

	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "Setup complete: SR-IOV vGPU is active.")
	printClosing(stdout, snap, plan, isoLoc, false)
	return ExitOK
}

func runDryPlan(ctx context.Context, h sys.Host, snap HostSnapshot, plan *SetupPlan, stdout, stderr io.Writer, binDir string) int {
	fmt.Fprintln(stdout, "[dry-run] No files or host state will be modified.")
	if snap.ExistingConfig {
		fmt.Fprintf(stdout, "[dry-run] Would back up existing %s to %s.bak (if changed) and write updated config.\n",
			config.DefaultConfigPath, config.DefaultConfigPath)
	} else {
		fmt.Fprintf(stdout, "[dry-run] Would write %s.\n", config.DefaultConfigPath)
	}
	fmt.Fprintf(stdout, "[dry-run] Would install and enable systemd units in %s (binary dir %s).\n", systemdDir, binDir)
	if fi, err := h.Stat(hostPath(h, "/etc/libvirt")); err == nil && fi.IsDir() {
		fmt.Fprintln(stdout, "[dry-run] Would install managed libvirt QEMU prepare hook under /etc/libvirt/hooks (preserving any custom user hook).")
	}

	if !plan.SkipDriver {
		hostVer := snap.InstalledDriver
		linuxVer := ""
		if plan.Bundle != nil {
			hostVer = plan.Bundle.Host.Version
			linuxVer = plan.Bundle.LinuxGuest.Version
			fmt.Fprintf(stdout, "[dry-run] Would prepare host driver %s from bundle %s.\n", hostVer, plan.Bundle.Path)
		} else if hostVer != "" {
			fmt.Fprintf(stdout, "[dry-run] Would prepare installed host driver %s.\n", hostVer)
		}
		if plan.Config.KeepBootDisplay() && hostVer != "" {
			if plan.NVKMSSource != "" {
				fmt.Fprintf(stdout, "[dry-run] Would use local NVKMS source %s.\n", plan.NVKMSSource)
			} else if keptPath, ok := bundle.HasKeptNVKMS(h, devices.VersionMajor(hostVer)); ok {
				fmt.Fprintf(stdout, "[dry-run] Would reuse kept major-matched NVKMS source %s.\n", keptPath)
			} else if urlStr, err := bundle.ResolveNVKMSURL(hostVer, linuxVer); err == nil {
				hasGuest := plan.Bundle != nil
				if !hasGuest {
					if p, _ := driver.DiscoverLinuxGuestRun(h, devices.VersionMajor(hostVer)); p != "" {
						hasGuest = true
					}
				}
				if plan.Download {
					fmt.Fprintf(stdout, "[dry-run] Would resolve major-matched NVKMS source from %s (falling back to Linux guest package if unavailable).\n", urlStr)
				} else if hasGuest {
					fmt.Fprintln(stdout, "[dry-run] Download is off; would use nvidia-modeset and nvidia-drm from the Linux guest driver package.")
				} else {
					fmt.Fprintf(stderr, "[dry-run] Would require --nvkms-source or --bundle (download is off; matching URL: %s).\n", urlStr)
					return ExitRefused
				}
			}
		}
	} else {
		fmt.Fprintln(stdout, "[dry-run] Driver preparation skipped (--skip-driver); would sync /etc/modprobe.d.")
	}

	if plan.Config.P2PMode() == config.P2PCross {
		fmt.Fprintln(stdout, "[dry-run] Would patch host libcuda.so.* for cross-generation P2P (with verified backup).")
	} else if driver.HasActiveLibCUDACrossP2PBackup(h, "") {
		fmt.Fprintln(stdout, "[dry-run] Would revert active host libcuda.so.* cross-generation P2P patch from backup.")
	}

	if plan.Config.GuestTools {
		storageOverride := ""
		if snap.Hypervisor == vm.HypervisorProxmox {
			storageOverride = plan.Config.GuestToolsStorage
		}
		if loc, err := vm.LocateGuestISO(ctx, h, plan.Config, storageOverride); err == nil {
			if shouldPreserveExistingGuestISO(h, plan, loc.Path) {
				fmt.Fprintf(stdout, "[dry-run] Would keep existing guest-tools ISO at %s (--skip-driver without --bundle).\n", loc.Path)
			} else {
				fmt.Fprintf(stdout, "[dry-run] Would build combined guest-tools ISO at %s.\n", loc.Path)
			}
		}
	}
	fmt.Fprintln(stdout, "[dry-run] Would activate SR-IOV VFs (or prompt for reboot if nvidia is already loaded).")
	printClosing(stdout, snap, plan, nil, false)
	return ExitOK
}

// writeConfigWithBackup writes /etc/geforce-sriov/config atomically.
// D192 / Bloat #3: never refuses on hand-edited configs; saves .bak before overwriting.
func writeConfigWithBackup(h sys.Host, snap HostSnapshot, cfg config.Config, stdout io.Writer) error {
	formatted, err := config.Format(cfg)
	if err != nil {
		return err
	}
	cfgPath := hostPath(h, config.DefaultConfigPath)
	if err := h.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(cfgPath), err)
	}

	if snap.ExistingConfig && !bytes.Equal(snap.ExistingCfgRaw, formatted) {
		bakPath := cfgPath + ".bak"
		if err := h.AtomicWriteFile(bakPath, snap.ExistingCfgRaw, 0o644); err != nil {
			return fmt.Errorf("write backup %s: %w", bakPath, err)
		}
		fmt.Fprintf(stdout, "Saved previous config to %s.bak.\n", config.DefaultConfigPath)
	}

	if err := h.AtomicWriteFile(cfgPath, formatted, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", cfgPath, err)
	}
	fmt.Fprintf(stdout, "Wrote %s.\n", config.DefaultConfigPath)
	return nil
}

// installSystemdUnits renders and installs all embedded systemd units and drop-ins,
// reloads systemd, and enables boot activation units.
func installSystemdUnits(ctx context.Context, h sys.Host, snap HostSnapshot, cfg config.Config, lpPlan activate.LivepatchPlan, binDir, hookPath string, stdout io.Writer) error {
	startTimeout := 900
	if calc := 300 + len(cfg.BDFs)*180; calc > startTimeout {
		startTimeout = calc
	}
	repl := strings.NewReplacer(
		"@VERSION@", devices.Version,
		"@BINDIR@", binDir,
		"@HOOK@", hookPath,
		"@STATE@", config.StateDir,
		"@START_TIMEOUT@", strconv.Itoa(startTimeout),
	)

	installTemplate := func(tmplPath, destLogical string) error {
		raw, err := geforcesriov.SystemdUnits.ReadFile(tmplPath)
		if err != nil {
			return fmt.Errorf("read embedded template %s: %w", tmplPath, err)
		}
		rendered := []byte(repl.Replace(string(raw)))
		destFull := hostPath(h, destLogical)
		if err := h.MkdirAll(filepath.Dir(destFull), 0o755); err != nil {
			return fmt.Errorf("create dir for %s: %w", destLogical, err)
		}
		if err := h.AtomicWriteFile(destFull, rendered, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", destLogical, err)
		}
		return nil
	}

	removeIfPresent := func(destLogical string) {
		destFull := hostPath(h, destLogical)
		if _, err := h.Lstat(destFull); err == nil {
			_ = h.Remove(destFull)
		}
	}

	// Core boot units.
	coreUnits := []struct {
		tmpl string
		dest string
	}{
		{"systemd/geforce-sriov-livepatch.service.in", systemdDir + "/geforce-sriov-livepatch.service"},
		{"systemd/geforce-sriov-activate.service.in", systemdDir + "/geforce-sriov-activate.service"},
		{"systemd/geforce-sriov-activate-finish.service.in", systemdDir + "/geforce-sriov-activate-finish.service"},
	}
	for _, u := range coreUnits {
		if err := installTemplate(u.tmpl, u.dest); err != nil {
			return err
		}
	}

	// Retype/capkeeper units only when explicit VF types are configured
	// (type=<id> or vf_types.<bdf>=...). Per-PF default vgpu_params are
	// injected directly by nvidia-vgpu-vfio.ko at VF creation for type=auto cards.
	if cfg.HasAnyExplicitVFTypes() {
		if err := installTemplate("systemd/geforce-sriov-retype.path.in", systemdDir+"/geforce-sriov-retype.path"); err != nil {
			return err
		}
		if err := installTemplate("systemd/geforce-sriov-retype.service.in", systemdDir+"/geforce-sriov-retype.service"); err != nil {
			return err
		}
	} else {
		_, _ = h.Run(ctx, "systemctl", "stop", "geforce-sriov-retype.path")
		removeIfPresent(systemdDir + "/geforce-sriov-retype.path")
		removeIfPresent(systemdDir + "/geforce-sriov-retype.service")
	}

	// Display-manager drop-in when host display on boot GPU is enabled.
	dmDropIn := systemdDir + "/display-manager.service.d/geforce-sriov.conf"
	if cfg.KeepBootDisplay() {
		if err := installTemplate("systemd/geforce-sriov-display-manager.conf.in", dmDropIn); err != nil {
			return err
		}
	} else {
		removeIfPresent(dmDropIn)
	}

	// VM autostart check drop-ins for Proxmox / libvirt.
	if snap.Hypervisor == vm.HypervisorProxmox {
		if err := installTemplate("systemd/geforce-sriov-vm-autostart.conf.in", systemdDir+"/pve-guests.service.d/geforce-sriov.conf"); err != nil {
			return err
		}
	}
	if snap.Hypervisor == vm.HypervisorLibvirt {
		if err := installTemplate("systemd/geforce-sriov-vm-autostart.conf.in", systemdDir+"/libvirt-guests.service.d/geforce-sriov.conf"); err != nil {
			return err
		}
	}

	// nvidia-vgpud drop-in: always installed when GPUs are selected; LD_PRELOAD only when needed (D194).
	if err := activate.InstallVGPUDDropIn(ctx, h, len(cfg.BDFs) > 0, lpPlan.AnyIdentity, activate.Options{
		BinDir:   binDir,
		HookPath: hookPath,
		Out:      stdout,
	}); err != nil {
		return err
	}

	if res, err := h.Run(ctx, "systemctl", "daemon-reload"); err != nil || res.ExitCode != 0 {
		return fmt.Errorf("systemctl daemon-reload failed: %v (%s)", err, strings.TrimSpace(res.Stderr))
	}

	enableUnits := []string{"geforce-sriov-activate.service"}
	if lpPlan.AnyLivepatch {
		enableUnits = append([]string{"geforce-sriov-livepatch.service"}, enableUnits...)
	} else {
		_, _ = h.Run(ctx, "systemctl", "disable", "geforce-sriov-livepatch.service")
	}
	for _, unit := range enableUnits {
		if res, err := h.Run(ctx, "systemctl", "enable", unit); err != nil || res.ExitCode != 0 {
			return fmt.Errorf("systemctl enable %s failed: %v (%s)", unit, err, strings.TrimSpace(res.Stderr))
		}
	}

	fmt.Fprintf(stdout, "Installed and enabled systemd units (%s).\n", strings.Join(enableUnits, ", "))
	if cfg.HasAnyExplicitVFTypes() {
		fmt.Fprintln(stdout, "Installed static watch unit geforce-sriov-retype.path (started by activation).")
	}
	return nil
}

// installLibvirtQEMUHook installs a managed libvirt QEMU prepare hook when /etc/libvirt
// is present so libvirt domains with <geforce-sriov:vgpu> metadata have their VF types
// applied automatically before QEMU starts. Never clobbers an existing custom user hook.
func installLibvirtQEMUHook(h sys.Host, binDir string, stdout io.Writer) error {
	etcLibvirt := hostPath(h, "/etc/libvirt")
	fi, err := h.Stat(etcLibvirt)
	if err != nil || !fi.IsDir() {
		return nil
	}

	content := []byte(vm.RenderLibvirtQEMUHook(binDir))
	binPath := filepath.Join(binDir, "geforce-sriov")
	if strings.TrimSpace(binDir) == "" {
		binPath = "/usr/local/bin/geforce-sriov"
	}

	dropInDir := hostPath(h, vm.LibvirtHookDropInDir)
	if dfi, err := h.Stat(dropInDir); err == nil && dfi.IsDir() {
		dest := hostPath(h, vm.LibvirtHookDropIn)
		if err := h.AtomicWriteFile(dest, content, 0o755); err != nil {
			return fmt.Errorf("write %s: %w", vm.LibvirtHookDropIn, err)
		}
		_ = h.Chmod(dest, 0o755)
		fmt.Fprintf(stdout, "Installed libvirt QEMU prepare hook at %s.\n", vm.LibvirtHookDropIn)
		return nil
	}

	mainHook := hostPath(h, vm.LibvirtHookMainPath)
	if existing, err := h.ReadFile(mainHook); err == nil {
		if !strings.Contains(string(existing), vm.LibvirtHookMarker) {
			fmt.Fprintf(stdout, "Note: custom %s exists and was not modified; add: [ \"$2\" = \"prepare\" ] && [ \"$3\" = \"begin\" ] && %s vm prepare-libvirt \"$1\"\n",
				vm.LibvirtHookMainPath, binPath)
			return nil
		}
		if err := h.AtomicWriteFile(mainHook, content, 0o755); err != nil {
			return fmt.Errorf("update %s: %w", vm.LibvirtHookMainPath, err)
		}
		_ = h.Chmod(mainHook, 0o755)
		fmt.Fprintf(stdout, "Updated libvirt QEMU prepare hook at %s.\n", vm.LibvirtHookMainPath)
		return nil
	}

	if err := h.MkdirAll(filepath.Dir(mainHook), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(vm.LibvirtHookMainPath), err)
	}
	if err := h.AtomicWriteFile(mainHook, content, 0o755); err != nil {
		return fmt.Errorf("write %s: %w", vm.LibvirtHookMainPath, err)
	}
	_ = h.Chmod(mainHook, 0o755)
	fmt.Fprintf(stdout, "Installed libvirt QEMU prepare hook at %s.\n", vm.LibvirtHookMainPath)
	return nil
}

// resolveNVKMSSource resolves a major-matched open-gpu-kernel-modules source (B1-safe).
// Never reuses a kept tarball from a different major and never falls back to rows[0].
// When open-gpu-kernel-modules is unavailable (e.g. R620 or --download=off) and a
// Linux guest driver package is available, falls back cleanly to using the guest
// package's matching nvidia-modeset and nvidia-drm modules directly.
func resolveNVKMSSource(ctx context.Context, h sys.Host, plan *SetupPlan, hostVer, linuxGuestVer string, hasLinuxGuest bool, stdout, stderr io.Writer, dlOpts bundle.DownloadOptions) (path string, ver string, exitCode int) {
	if hostVer == "" {
		return "", "", ExitOK
	}
	targetMajor := devices.VersionMajor(hostVer)
	wantVer, err := bundle.ResolveNVKMSVersion(hostVer, linuxGuestVer)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov setup: %v\n", err)
		return "", "", ExitRefused
	}

	if plan.NVKMSSource != "" {
		if _, statErr := h.Stat(plan.NVKMSSource); statErr != nil {
			fmt.Fprintf(stderr, "geforce-sriov setup: --nvkms-source %s cannot be read: %v\n", plan.NVKMSSource, statErr)
			return "", "", ExitRefused
		}
		return plan.NVKMSSource, wantVer, ExitOK
	}

	// B1 invariant: HasKeptNVKMS ignores any kept source whose major != targetMajor.
	if keptPath, ok := bundle.HasKeptNVKMS(h, targetMajor); ok {
		kept, _ := bundle.ReadKeptInputs(h, "")
		fmt.Fprintf(stdout, "Reusing kept open-gpu-kernel-modules %s (%s).\n", kept.NVKMSVersion, keptPath)
		return keptPath, kept.NVKMSVersion, ExitOK
	}

	wantURL, err := bundle.ResolveNVKMSURL(hostVer, linuxGuestVer)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov setup: %v\n", err)
		return "", "", ExitRefused
	}

	if !plan.Download {
		if hasLinuxGuest {
			fmt.Fprintln(stdout, "Download is off; using matching nvidia-modeset and nvidia-drm from the Linux guest driver package.")
			return "", "", ExitOK
		}
		fmt.Fprintf(stderr, "Host display requires open-gpu-kernel-modules %s or a Linux guest driver bundle, but --download=off is set.\n", wantVer)
		fmt.Fprintf(stderr, "Download it from %s and re-run with --nvkms-source PATH, or pass --bundle PATH.\n", wantURL)
		return "", "", ExitRefused
	}

	destPath := hostPath(h, filepath.Join(config.InputsDir, "open-gpu-kernel-modules-"+wantVer+".tar.gz"))
	fmt.Fprintf(stdout, "Downloading open-gpu-kernel-modules %s (%s)...\n", wantVer, wantURL)
	_, gotVer, err := bundle.DownloadNVKMS(ctx, h, hostVer, linuxGuestVer, destPath, dlOpts)
	if err != nil {
		if hasLinuxGuest {
			fmt.Fprintf(stdout, "Note: open-gpu-kernel-modules %s is not available (%v); using matching nvidia-modeset and nvidia-drm from the Linux guest driver package.\n", wantVer, err)
			return "", "", ExitOK
		}
		fmt.Fprintf(stderr, "geforce-sriov setup: download NVKMS source failed: %v\n", err)
		return "", "", ExitFail
	}

	kept, _ := bundle.ReadKeptInputs(h, "")
	kept.NVKMSPath = destPath
	kept.NVKMSVersion = gotVer
	_ = bundle.WriteKeptInputs(h, "", kept)

	return destPath, gotVer, ExitOK
}

// shouldPreserveExistingGuestISO reports whether setup should keep an existing
// guest-tools ISO untouched rather than overwriting a combined driver+tools ISO
// with a driverless base ISO when --skip-driver is passed without --bundle.
func shouldPreserveExistingGuestISO(h sys.Host, plan *SetupPlan, isoPath string) bool {
	if !plan.SkipDriver || plan.Bundle != nil || plan.BundlePath != "" {
		return false
	}
	fi, err := h.Stat(isoPath)
	return err == nil && !fi.IsDir() && fi.Size() > 0
}

func tryBuildGuestISO(ctx context.Context, h sys.Host, snap HostSnapshot, plan *SetupPlan, srcRoot, linuxRun, linuxVer, winExe string, stdout io.Writer) *vm.GuestISOLocation {
	storageOverride := ""
	if snap.Hypervisor == vm.HypervisorProxmox {
		storageOverride = plan.Config.GuestToolsStorage
	}

	if plan.SkipDriver && plan.Bundle == nil && plan.BundlePath == "" {
		if loc, err := vm.LocateGuestISO(ctx, h, plan.Config, storageOverride); err == nil && shouldPreserveExistingGuestISO(h, plan, loc.Path) {
			fmt.Fprintf(stdout, "Kept existing guest-tools ISO at %s (--skip-driver without --bundle).\n", loc.Path)
			return &loc
		}
	}

	gtDir := ""
	if srcRoot != "" {
		cand := filepath.Join(srcRoot, "guest-tools")
		if fi, err := h.Stat(cand); err == nil && fi.IsDir() {
			gtDir = cand
		}
	}
	if gtDir == "" {
		gtDir = vm.FindGuestToolsDir(h)
	}
	if gtDir == "" {
		return nil
	}

	opts := vm.BuildISOOpts{
		GuestToolsDir: gtDir,
		Storage:       storageOverride,
	}
	if linuxRun != "" {
		opts.LinuxDriver = &vm.GuestDriverFile{Path: linuxRun, Version: linuxVer}
	}
	if winExe != "" {
		ver := ""
		if plan.Bundle != nil {
			ver = plan.Bundle.WindowsGuest.Version
		}
		opts.WindowsDriver = &vm.GuestDriverFile{Path: winExe, Version: ver}
	}

	res, err := vm.BuildGuestISO(ctx, h, plan.Config, opts)
	if err != nil {
		fmt.Fprintf(stdout, "Warning: skipped guest-tools ISO build: %v\n", err)
		return nil
	}
	fmt.Fprintf(stdout, "Built combined guest-tools ISO at %s.\n", res.Location.Path)
	return &res.Location
}

// checkRebootNeeded reports whether the host must reboot before activation can run safely.
func checkRebootNeeded(h sys.Host, lpPlan activate.LivepatchPlan, prepRes *driver.PrepareResult, modprobeChanged []string) (bool, string) {
	nvidiaLoaded := isModuleLoaded(h, "nvidia")
	if nvidiaLoaded {
		if prepRes != nil && !prepRes.AlreadyPrepared {
			return true, "nvidia.ko is already loaded and a newly patched driver was installed"
		}
		if prepRes != nil && len(prepRes.RemovedHostModules) > 0 {
			return true, "nvidia.ko is already loaded and host-only kernel modules were removed"
		}
		for _, p := range modprobeChanged {
			if p == driver.ModprobeNvidiaPath || p == driver.ModprobeRegistryPath {
				return true, fmt.Sprintf("nvidia.ko is already loaded and %s changed", p)
			}
		}
		if prepRes != nil && prepRes.Record.ModuleBuildID != "" {
			if liveID := driver.ReadLiveModuleBuildID(h, "nvidia"); liveID != "" && !strings.EqualFold(liveID, prepRes.Record.ModuleBuildID) {
				return true, "the loaded nvidia.ko build-id differs from the installed driver"
			}
		}
	}

	if isModuleLoaded(h, "geforce_sriov") {
		if ok, reason := activate.VerifyLivepatchParams(h, lpPlan); !ok {
			if hasVFs, bdf, n := anySelectedPFHasActiveVFs(h, lpPlan); hasVFs {
				return true, fmt.Sprintf("geforce_sriov PCI helper is loaded with different parameters (%s) and %s has %d active VF(s)", reason, bdf, n)
			}
		}
	}

	if isModuleBlacklistedInCmdline(h, "nvidia") {
		return true, "the nvidia module is blacklisted in /proc/cmdline (module_blacklist)"
	}

	return false, ""
}

func anySelectedPFHasActiveVFs(h sys.Host, lpPlan activate.LivepatchPlan) (bool, devices.BDF, int) {
	seen := make(map[devices.BDF]bool)
	var bdfs []devices.BDF
	addBDF := func(b devices.BDF) {
		if !seen[b] {
			seen[b] = true
			bdfs = append(bdfs, b)
		}
	}
	for b := range lpPlan.CardPlans {
		addBDF(b)
	}
	for _, b := range lpPlan.BDFs {
		addBDF(b)
	}
	for _, b := range lpPlan.BlackwellBDFs {
		addBDF(b)
	}
	sort.Slice(bdfs, func(i, j int) bool { return bdfs[i].Compare(bdfs[j]) < 0 })
	for _, b := range bdfs {
		raw, err := sys.ReadTrimmed(h, h.SysfsPath("bus", "pci", "devices", b.String(), "sriov_numvfs"))
		if err != nil {
			continue
		}
		if n, convErr := strconv.Atoi(raw); convErr == nil && n > 0 {
			return true, b, n
		}
	}
	return false, devices.BDF{}, 0
}

func ensureBooterFirmware(h sys.Host, snap HostSnapshot, plan *SetupPlan, nvkmsPath string, stdout io.Writer) {
	if !plan.Config.ARI {
		return
	}
	fwDir := hostPath(h, booter.FirmwareDir)

	var candidates []string
	seenCand := make(map[string]bool)
	addCand := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || seenCand[p] {
			return
		}
		seenCand[p] = true
		candidates = append(candidates, p)
	}
	addCand(nvkmsPath)
	addCand(plan.NVKMSSource)
	if kept, err := bundle.ReadKeptInputs(h, ""); err == nil {
		addCand(kept.NVKMSPath)
	}
	addCand(hostPath(h, filepath.Join(config.InputsDir, booter.PinnedTarballName)))

	checked := make(map[booter.ChipFamily]bool)
	for _, bdf := range plan.Config.BDFs {
		c, ok := snap.CardsByBDF[bdf]
		if !ok {
			continue
		}
		fam, needed := booter.ChipFamilyForGeneration(c.Device.Generation)
		if !needed || checked[fam] {
			continue
		}
		checked[fam] = true
		if err := booter.VerifyInstalled(fwDir, fam); err == nil {
			continue
		}

		extracted := false
		for _, cand := range candidates {
			assets, err := booter.Extract(cand, fwDir, fam)
			if err == nil {
				fmt.Fprintf(stdout, "Installed %s ARI booter firmware (%d files) into %s from %s.\n",
					c.Device.Generation, len(assets), booter.FirmwareDir, cand)
				extracted = true
				break
			}
		}
		if !extracted {
			fmt.Fprintf(stdout,
				"Note: %s ARI booter firmware is not installed in %s. %s cards fall back cleanly to 4 VFs until compatible booter firmware (%s / %s) is installed into %s (for example, by passing --nvkms-source PATH to setup).\n",
				c.Device.Generation, booter.FirmwareDir, c.Device.Generation,
				booter.PinnedSourceVersion, booter.PinnedTarballName, booter.FirmwareDir)
		}
	}
}

func readKernelCmdline(h sys.Host) string {
	if cmdline, err := h.Cmdline(); err == nil && strings.TrimSpace(cmdline) != "" {
		return cmdline
	}
	if raw, err := h.ReadFile(h.ProcPath("cmdline")); err == nil {
		return strings.TrimSpace(string(raw))
	}
	return ""
}

func normalizeModuleName(name string) string {
	return strings.ReplaceAll(strings.TrimSpace(name), "-", "_")
}

// isModuleBlacklistedInCmdline reports whether mod appears in any
// module_blacklist=... kernel command-line parameter in /proc/cmdline.
func isModuleBlacklistedInCmdline(h sys.Host, mod string) bool {
	target := normalizeModuleName(mod)
	if target == "" {
		return false
	}
	cmdline := readKernelCmdline(h)
	if cmdline == "" {
		return false
	}
	for _, tok := range strings.Fields(cmdline) {
		key, val, ok := strings.Cut(tok, "=")
		if !ok {
			continue
		}
		if normalizeModuleName(key) != "module_blacklist" {
			continue
		}
		val = strings.Trim(val, "\"'")
		for _, entry := range strings.Split(val, ",") {
			if normalizeModuleName(entry) == target {
				return true
			}
		}
	}
	return false
}

func parseELFBuildIDNote(raw []byte) string {
	return driver.ParseELFBuildIDNote(raw)
}

// printClosing prints post-setup warnings (including UX5 pve-nvidia-sriov@ check
// on BOTH reboot-needed and immediate-activation paths!), next steps, and
// the reproducible non-interactive command.
func printClosing(w io.Writer, snap HostSnapshot, plan *SetupPlan, isoLoc *vm.GuestISOLocation, rebootNeeded bool) {
	// UX5: Warn about enabled pve-nvidia-sriov@ units BEFORE rebooting so they do not break next boot!
	if len(snap.PVESRIOVUnits) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintf(w, "WARN Proxmox unit %s is enabled and conflicts with geforce-sriov boot activation.\n",
			strings.Join(snap.PVESRIOVUnits, ", "))
		fmt.Fprintf(w, "Disable it before rebooting:\n  sudo systemctl disable --now %s\n",
			strings.Join(snap.PVESRIOVUnits, " "))
	}

	fmt.Fprintln(w)
	fmt.Fprintln(w, "Next steps:")
	step := 1
	if rebootNeeded {
		fmt.Fprintf(w, "  %d. Reboot the host: sudo reboot\n", step)
		step++
		fmt.Fprintf(w, "  %d. Verify SR-IOV status after boot: geforce-sriov status\n", step)
		step++
	} else {
		fmt.Fprintf(w, "  %d. Verify SR-IOV status: geforce-sriov status\n", step)
		step++
	}

	switch snap.Hypervisor {
	case vm.HypervisorProxmox:
		fmt.Fprintf(w, "  %d. Attach a vGPU VF to a stopped q35/OVMF VM: sudo geforce-sriov vm attach <VMID>\n", step)
	case vm.HypervisorLibvirt:
		fmt.Fprintf(w, "  %d. Attach a vGPU VF to a stopped q35/OVMF domain: sudo geforce-sriov vm attach <DOMAIN>\n", step)
	default:
		fmt.Fprintf(w, "  %d. Print the QEMU VF snippet for a q35/OVMF VM: geforce-sriov vm attach --print\n", step)
	}
	step++

	if isoLoc != nil {
		fmt.Fprintf(w, "  %d. Mount guest-tools ISO (%s) inside each VM and run the Linux or Windows installer.\n", step, isoLoc.VMRef())
	} else if plan.Config.GuestTools {
		fmt.Fprintf(w, "  %d. Attach the guest-tools ISO to each VM with: sudo geforce-sriov vm iso <VM>\n", step)
	}

	fmt.Fprintln(w)
	fmt.Fprintln(w, "Reproducible command:")
	fmt.Fprintf(w, "  %s\n", FormatReproducibleCommand(plan))
}

func isModuleLoaded(h sys.Host, name string) bool {
	data, err := h.ReadFile(h.ProcPath("modules"))
	if err != nil {
		return false
	}
	for _, raw := range strings.Split(string(data), "\n") {
		fields := strings.Fields(raw)
		if len(fields) > 0 && fields[0] == name {
			return true
		}
	}
	return false
}

func hasNVLibsManifest(h sys.Host) bool {
	_, err := h.Stat(hostPath(h, "/var/lib/geforce-sriov/nvlibs-manifest"))
	return err == nil
}

func selectedActivateCards(snap HostSnapshot, cfg config.Config) []activate.CardInfo {
	out := make([]activate.CardInfo, 0, len(cfg.BDFs))
	for _, bdf := range cfg.BDFs {
		if c, ok := snap.CardsByBDF[bdf]; ok {
			out = append(out, c)
		}
	}
	return out
}

func needsPLMHelper(selectedCards []activate.CardInfo, cfg config.Config) bool {
	if !cfg.ARI && !cfg.TensorFP32 {
		return false
	}
	for _, c := range selectedCards {
		if c.Device.Generation == devices.GenAmpere || c.Device.Generation == devices.GenAda {
			return true
		}
	}
	return false
}

func toDriverCards(snap HostSnapshot, cfg config.Config) []driver.CardInfo {
	out := make([]driver.CardInfo, 0, len(snap.Cards))
	for _, c := range snap.Cards {
		hwTotal := c.HWTotalVFs
		if hwTotal == 0 && c.HasSRIOV && !c.Device.Generation.HiddenCaps() {
			hwTotal = c.TotalVFs
		}
		out = append(out, driver.CardInfo{
			BDF:        c.BDF,
			Device:     c.Device,
			IsBootGPU:  c.BootVGA,
			FBTotalMiB: snap.CardFBTotalMiB[c.BDF],
			BAR1Size:   c.BAR1Size,
			HWTotalVFs: hwTotal,
		})
	}
	return out
}

func syncLibCUDACrossP2P(ctx context.Context, h sys.Host, cfg config.Config, stdout, stderr io.Writer) int {
	if cfg.P2PMode() == config.P2PCross {
		libPath, err := driver.FindHostLibCUDA(ctx, h)
		if err != nil {
			fmt.Fprintf(stdout, "Warning: p2p=cross: host libcuda.so was not found (%v); enable --host-cuda on or install host CUDA libraries for cross-generation CUDA P2P.\n", err)
			return ExitOK
		}
		res, err := driver.PatchLibCUDAForCrossP2P(h, libPath, "")
		if err != nil {
			fmt.Fprintf(stderr, "geforce-sriov setup: patch host libcuda for cross-generation P2P failed: %v\n", err)
			return ExitFail
		}
		if res.Changed {
			fmt.Fprintf(stdout, "Patched %s for cross-generation P2P (backup saved at %s).\n", res.TargetPath, res.BackupPath)
		} else if res.AlreadyPatched {
			fmt.Fprintf(stdout, "Host %s is already patched for cross-generation P2P.\n", res.TargetPath)
		}
		return ExitOK
	}

	if driver.HasActiveLibCUDACrossP2PBackup(h, "") {
		revertLibCUDACrossP2P(h, stdout)
	}
	return ExitOK
}

func revertLibCUDACrossP2P(h sys.Host, stdout io.Writer) {
	res, err := driver.RevertLibCUDACrossP2P(h, "")
	if err != nil {
		fmt.Fprintf(stdout, "Warning: could not revert host libcuda cross-generation P2P patch: %v\n", err)
		return
	}
	if res.Changed {
		fmt.Fprintf(stdout, "Reverted host %s to stock SHA-256 %s.\n", res.TargetPath, res.OriginalSHA256)
	}
}

func classifyDriverError(err error) int {
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "headers") ||
		strings.Contains(msg, "nouveau") ||
		strings.Contains(msg, "nova") ||
		strings.Contains(msg, "open flavor") ||
		strings.Contains(msg, "active vf") ||
		strings.Contains(msg, "outside admitted majors") ||
		strings.Contains(msg, "requires host driver r620+") {
		return ExitRefused
	}
	return ExitFail
}
