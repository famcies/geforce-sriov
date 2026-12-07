package driver

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// PrepareOptions configures the unified Go driver build and install pipeline.
type PrepareOptions struct {
	Config            config.Config
	Cards             []CardInfo
	Kernel            string // target kernel release; defaults to h.KernelRelease()
	DriverVersion     string // host driver version; auto-detected from /usr/src/nvidia-* if empty
	HostRunPath       string // optional *-vgpu-kvm.run installer when host driver is not yet installed
	LinuxGuestRunPath string // optional *-grid.run installer for display/host-CUDA companion modules
	LinuxGuestVersion string // Linux guest driver version (for client-accept.patch & BuildRecord)
	NVKMSSourcePath   string // optional open-gpu-kernel-modules tarball or directory (display builds)
	NVKMSVersion      string // open-gpu-kernel-modules version tag (for BuildRecord)
	Patcher           Patcher
	SourcePatchReader SourcePatchReader // optional override for embedded driver-patches/* (defaults to embedded FS)
	Force             bool              // allow future non-admitted majors
	Rebuild           bool              // force rebuild even if already prepared
	DryRun            bool
	SkipActiveVFCheck bool // true only for offline/next-boot-only kernel builds when explicitly requested
}

// PrepareResult reports the outcome of Prepare.
type PrepareResult struct {
	Kernel             string
	DriverVersion      string
	AlreadyPrepared    bool
	InstalledPath      string
	Record             config.BuildRecord
	Plugin             *PluginResult
	Modprobe           *ModprobeResult
	Peermem            *PeermemResult
	RemovedHostModules []string
	Notes              []string
	Warnings           []string
}

var (
	ModuleSearchDirs = []string{"updates/dkms", "extra", "updates", "kernel/drivers/video"}
	ModuleExtensions = []string{".ko", ".ko.zst", ".ko.xz", ".ko.gz"}
)

// HeaderPackageName returns the distro-appropriate kernel headers package hint
// for kernel release kver.
func HeaderPackageName(kver string) string {
	switch {
	case strings.Contains(kver, "-pve"):
		return "pve-headers-" + kver
	case strings.Contains(kver, ".fc") || strings.Contains(kver, ".el"):
		return "kernel-devel-" + kver
	case strings.Contains(kver, "-cachyos-lts"):
		return "linux-cachyos-lts-headers"
	case strings.Contains(kver, "cachyos"):
		return "linux-cachyos-headers"
	case strings.Contains(kver, "-arch"):
		return "linux-headers"
	case strings.Contains(kver, "-zen"):
		return "linux-zen-headers"
	case strings.Contains(kver, "-hardened"):
		return "linux-hardened-headers"
	case strings.HasSuffix(kver, "-lts"):
		return "linux-lts-headers"
	default:
		return "linux-headers-" + kver
	}
}

// InstalledKernel summarizes one kernel release found under /lib/modules/.
type InstalledKernel struct {
	Release       string
	HasHeaders    bool
	ModulePath    string
	RecordMatches bool
}

// ListInstalledKernels scans /lib/modules/* and returns each installed kernel
// release sorted by name, along with header availability and nvidia.ko build status.
func ListInstalledKernels(h sys.Host) []InstalledKernel {
	modRoot := h.RootPath("lib", "modules")
	entries, err := h.ReadDir(modRoot)
	if err != nil {
		return nil
	}
	var names []string
	for _, de := range entries {
		if !de.IsDir() || strings.HasPrefix(de.Name(), ".") {
			continue
		}
		names = append(names, de.Name())
	}
	sort.Strings(names)

	out := make([]InstalledKernel, 0, len(names))
	for _, kver := range names {
		_, hasBuild := h.Stat(h.RootPath("lib", "modules", kver, "build", "Makefile"))
		if hasBuild != nil {
			if fi, err := h.Stat(h.RootPath("lib", "modules", kver, "build")); err == nil && fi.IsDir() {
				hasBuild = nil
			}
		}
		modPath, _ := FindInstalledModule(h, kver, "nvidia")
		recOK := false
		if modPath != "" {
			if rec, ok := loadBuildRecordForKernel(h, kver); ok && rec.ModuleSHA256 != "" {
				if sha, err := sys.FileSHA256(h, modPath); err == nil && sha == rec.ModuleSHA256 {
					recOK = true
				}
			}
		}
		out = append(out, InstalledKernel{
			Release:       kver,
			HasHeaders:    hasBuild == nil,
			ModulePath:    modPath,
			RecordMatches: recOK,
		})
	}
	return out
}

// FormatInstalledKernels formats a compact single-line summary of installed kernels
// noting [headers ok] or [no headers] for each entry.
func FormatInstalledKernels(kernels []InstalledKernel) string {
	if len(kernels) == 0 {
		return ""
	}
	parts := make([]string, len(kernels))
	for i, k := range kernels {
		tag := "no headers"
		if k.HasHeaders {
			tag = "headers ok"
		}
		parts[i] = fmt.Sprintf("%s [%s]", k.Release, tag)
	}
	return strings.Join(parts, ", ")
}

// Preflight enforces only the safety-critical refusals before building or
// replacing NVIDIA kernel modules:
//   - missing kernel headers for targetKernel
//   - nouveau / nova_core / nova loaded in /proc/modules
//   - open kernel module flavor ("Dual MIT/GPL") installed
//   - active SR-IOV VFs (sriov_numvfs > 0) when targeting the running kernel
func Preflight(ctx context.Context, h sys.Host, targetKernel string, checkActiveVFs bool) error {
	if targetKernel == "" {
		return fmt.Errorf("target kernel release is empty")
	}

	// 1. Kernel headers must exist.
	makefilePath := h.RootPath("lib", "modules", targetKernel, "build", "Makefile")
	if _, err := h.Stat(makefilePath); err != nil {
		pkg := HeaderPackageName(targetKernel)
		extra := ""
		if installed := ListInstalledKernels(h); len(installed) > 0 {
			extra = fmt.Sprintf("; installed kernels under /lib/modules: %s", FormatInstalledKernels(installed))
		}
		return fmt.Errorf("kernel headers for %s are missing (%s); install %s first%s", targetKernel, makefilePath, pkg, extra)
	}

	// 2. Refuse if nouveau / nova_core / nova is loaded.
	if modData, err := h.ReadFile(h.ProcPath("modules")); err == nil {
		for _, raw := range strings.Split(string(modData), "\n") {
			fields := strings.Fields(raw)
			if len(fields) == 0 {
				continue
			}
			switch fields[0] {
			case "nouveau", "nova_core", "nova":
				return fmt.Errorf("kernel module %s is loaded; blacklist %s and reboot before installing NVIDIA's vGPU host driver", fields[0], fields[0])
			}
		}
	}

	// 3. Refuse open kernel module flavor (Dual MIT/GPL).
	if res, err := h.Run(ctx, "modinfo", "-k", targetKernel, "-F", "license", "nvidia"); err == nil && res.ExitCode == 0 {
		lic := strings.TrimSpace(res.Stdout)
		if strings.Contains(lic, "Dual MIT/GPL") || strings.Contains(lic, "GPL") {
			return fmt.Errorf("installed nvidia module for %s is the open flavor (license %q); geforce-sriov requires the proprietary CPU-RM vGPU host driver", targetKernel, lic)
		}
	}

	// 4. Refuse unload/install while any GPU has active SR-IOV VFs.
	if checkActiveVFs {
		if activeBDF, count := findActiveVFs(h); count > 0 {
			return fmt.Errorf("refusing driver install/replace while %s has %d active VF(s); shut down VMs and disable VFs first", activeBDF, count)
		}
	}

	return nil
}

func findActiveVFs(h sys.Host) (string, int) {
	pciDevs := h.SysfsPath("bus", "pci", "devices")
	entries, err := h.ReadDir(pciDevs)
	if err != nil {
		return "", 0
	}
	for _, de := range entries {
		numvfsPath := filepath.Join(pciDevs, de.Name(), "sriov_numvfs")
		val, err := sys.ReadTrimmed(h, numvfsPath)
		if err != nil {
			continue
		}
		if n, err := strconv.Atoi(val); err == nil && n > 0 {
			return de.Name(), n
		}
	}
	return "", 0
}

// missingDriverSourceFiles returns the required kbuild/patch files missing from srcDir.
func missingDriverSourceFiles(h sys.Host, srcDir string) []string {
	required := []string{
		"Makefile",
		"Kbuild",
		filepath.Join("nvidia", "nv-kernel.o_binary"),
	}
	var missing []string
	for _, rel := range required {
		fi, err := h.Stat(filepath.Join(srcDir, rel))
		if err != nil || !fi.Mode().IsRegular() {
			missing = append(missing, rel)
		}
	}
	return missing
}

// HasCompleteDriverSource reports whether srcDir contains the core regular files
// required to patch and build NVIDIA's proprietary vGPU kernel module
// (Makefile, Kbuild, and nvidia/nv-kernel.o_binary). Stale partial directories
// left behind after NVIDIA's .run uninstaller deletes Makefile/Kbuild return false.
func HasCompleteDriverSource(h sys.Host, srcDir string) bool {
	return len(missingDriverSourceFiles(h, srcDir)) == 0
}

// isHostDriverInstalled reports whether driverVer has both a complete DKMS
// source tree under /usr/src/nvidia-<ver> and a matching installed host vGPU
// plugin that is not superseded by a different active host plugin version.
func isHostDriverInstalled(h sys.Host, driverVer string) bool {
	if driverVer == "" {
		return false
	}
	srcDir := h.RootPath("usr", "src", "nvidia-"+driverVer)
	if !HasCompleteDriverSource(h, srcDir) {
		return false
	}
	if _, _, err := FindPlugin(h, driverVer); err != nil {
		return false
	}
	if activeVer := activePluginVersion(h); activeVer != "" && activeVer != driverVer {
		if _, _, err := FindPlugin(h, activeVer); err == nil {
			return false
		}
	}
	return true
}

// DetectInstalledDriverVersion locates the installed NVIDIA DKMS source version
// under /usr/src/nvidia-<ver>, ignoring incomplete/stale directories and
// preferring the version matching the installed host userspace vGPU plugin.
func DetectInstalledDriverVersion(h sys.Host) (string, error) {
	usrSrc := h.RootPath("usr", "src")
	entries, err := h.ReadDir(usrSrc)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", usrSrc, err)
	}
	var complete []string
	for _, de := range entries {
		name := de.Name()
		if !strings.HasPrefix(name, "nvidia-") {
			continue
		}
		ver := strings.TrimPrefix(name, "nvidia-")
		if devices.VersionMajor(ver) == 0 {
			continue
		}
		if HasCompleteDriverSource(h, filepath.Join(usrSrc, name)) {
			complete = append(complete, ver)
		}
	}
	if len(complete) == 0 {
		return "", fmt.Errorf("no NVIDIA proprietary driver source tree found under /usr/src/nvidia-*")
	}
	sort.Strings(complete)

	var withPlugin []string
	for _, ver := range complete {
		if _, _, err := FindPlugin(h, ver); err == nil {
			withPlugin = append(withPlugin, ver)
		}
	}
	if len(withPlugin) > 0 {
		if activeVer := activePluginVersion(h); activeVer != "" {
			for _, ver := range withPlugin {
				if ver == activeVer {
					return ver, nil
				}
			}
		}
		return withPlugin[len(withPlugin)-1], nil
	}

	if hasAnyInstalledPlugin(h) {
		return "", fmt.Errorf("no NVIDIA proprietary driver source tree matching installed host plugin found under /usr/src/nvidia-*")
	}

	return complete[len(complete)-1], nil
}

// EnsurePaholeExecutable sets mode 0755 on <srcDir>/pahole.sh if present (D170).
func EnsurePaholeExecutable(h sys.Host, srcDir string) error {
	pahole := filepath.Join(srcDir, "pahole.sh")
	fi, err := h.Stat(pahole)
	if err != nil || !fi.Mode().IsRegular() {
		return nil
	}
	if fi.Mode().Perm()&0o111 == 0o111 {
		return nil
	}
	if err := h.Chmod(pahole, 0o755); err != nil {
		return fmt.Errorf("chmod 0755 %s: %w", pahole, err)
	}
	return nil
}

// Prepare executes the unified Go driver build, verification, plugin sync, and
// modprobe sync pipeline.
func Prepare(ctx context.Context, h sys.Host, opts PrepareOptions) (*PrepareResult, error) {
	runningKernel, _ := h.KernelRelease()
	targetKernel := opts.Kernel
	if targetKernel == "" {
		targetKernel = runningKernel
	}
	if targetKernel == "" {
		return nil, fmt.Errorf("cannot determine target kernel release")
	}

	if err := Preflight(ctx, h, targetKernel, false); err != nil {
		return nil, err
	}

	// Determine driver version and install host .run if requested and absent.
	driverVer := opts.DriverVersion
	if driverVer == "" {
		if detected, err := DetectInstalledDriverVersion(h); err == nil {
			driverVer = detected
		}
	}
	if driverVer != "" {
		if !isHostDriverInstalled(h, driverVer) && opts.HostRunPath != "" {
			// Running the NVIDIA .run installer replaces live driver/userspace files,
			// so refuse while any GPU has active SR-IOV VFs on the running kernel.
			checkActiveVFs := !opts.SkipActiveVFCheck && (runningKernel == "" || targetKernel == runningKernel)
			if checkActiveVFs {
				if activeBDF, count := findActiveVFs(h); count > 0 {
					return nil, fmt.Errorf("refusing driver install/replace while %s has %d active VF(s); shut down VMs and disable VFs first", activeBDF, count)
				}
			}
			if !opts.DryRun {
				kdir := h.RootPath("lib", "modules", targetKernel, "build")
				tc := DetectKernelToolchain(h, kdir)
				runArgs := []string{
					opts.HostRunPath,
					"--silent", "--dkms", "--skip-module-load",
					"--kernel-module-type=proprietary", "--no-x-check",
				}
				var runRes sys.ExecResult
				var runErr error
				if envVars := tc.EnvVars(); len(envVars) > 0 {
					runRes, runErr = h.RunWithEnv(ctx, MergeEnv(os.Environ(), envVars), "", "sh", runArgs...)
				} else {
					runRes, runErr = h.Run(ctx, "sh", runArgs...)
				}
				if runErr != nil || runRes.ExitCode != 0 {
					return nil, fmt.Errorf("NVIDIA host installer failed: %v (%s)", runErr, strings.TrimSpace(runRes.Stderr))
				}
			}
		}
	}
	if driverVer == "" {
		var err error
		driverVer, err = DetectInstalledDriverVersion(h)
		if err != nil {
			return nil, err
		}
	}

	major := devices.VersionMajor(driverVer)
	if major == 0 {
		return nil, fmt.Errorf("invalid host driver version %q", driverVer)
	}
	var warnings []string
	if !devices.IsAdmittedMajor(major) {
		if !opts.Force {
			return nil, fmt.Errorf("host driver %s (major %d) is outside admitted majors %v (pass --force to try it)",
				driverVer, major, devices.AdmittedMajors)
		}
		warnings = append(warnings, fmt.Sprintf("host driver %s is outside admitted majors; continuing with --force", driverVer))
	}

	srcDir := h.RootPath("usr", "src", "nvidia-"+driverVer)
	if !(opts.DryRun && opts.HostRunPath != "") {
		if missing := missingDriverSourceFiles(h, srcDir); len(missing) > 0 {
			return nil, fmt.Errorf("NVIDIA driver source tree %s is incomplete (missing %s)", srcDir, strings.Join(missing, ", "))
		}
	}

	// D170: ensure pahole.sh is executable on BTF kernels.
	if !opts.DryRun {
		if err := EnsurePaholeExecutable(h, srcDir); err != nil {
			return nil, err
		}
	}

	plan := BuildPatchPlan(major, opts.Cards, opts.Config)
	if plan.P2P != config.P2POff && major < 620 {
		return nil, fmt.Errorf("--p2p %s currently requires host driver R620+ (620.x); installed driver is %s (upgrade to an R620+ bundle or pass --p2p off)", plan.P2P, driverVer)
	}
	if major < 620 && opts.Config.P2PMode() == config.P2POn {
		warnings = append(warnings, "R580 host driver does not include R620 Type 2 BAR1 P2P rows; skipping P2P kernel edits on R580")
	}
	warnings = append(warnings, VFCountClampWarnings(opts.Cards, opts.Config)...)
	wantRows := TypeTableRowsForMajor(major)
	wantedMods := wantedKernelModules(opts.Config)
	installedPath, installedExt := FindInstalledModule(h, targetKernel, "nvidia")
	modprobeCfg := opts.Config
	modprobeCfg.P2P = plan.P2P

	res := &PrepareResult{
		Kernel:        targetKernel,
		DriverVersion: driverVer,
		InstalledPath: installedPath,
		Warnings:      warnings,
	}

	wantPatchSpecHash := ComputePatchSpecHash(plan)

	// Fast-path check: if already prepared with matching build record, module hash,
	// patch spec hash, embedded source patch digest, and all requested companion
	// modules present, skip rebuild, but ALWAYS run SyncModprobe (Obs #1!) and SyncPlugin!
	if !opts.Rebuild {
		if existing, ok := loadBuildRecordForKernel(h, targetKernel); ok {
			fastGuestVer := opts.LinuxGuestVersion
			if fastGuestVer == "" {
				fastGuestVer = existing.LinuxPkgVersion
			}
			wantClientAccept := (opts.Config.KeepBootDisplay() || opts.Config.HostCUDA) &&
				fastGuestVer != "" && fastGuestVer != driverVer
			if existing.ClientAcceptSkipped && !existing.ClientAccept && fastGuestVer == existing.LinuxPkgVersion {
				wantClientAccept = false
			}
			wantSrcHash := computeSourcePatchesHashFor(opts.Config.KeepBootDisplay(), wantClientAccept, opts.Config.OpenCScheduler, true, true, true, fastGuestVer, opts.SourcePatchReader)
			if buildRecordMatches(h, existing, targetKernel, driverVer, plan, wantRows, wantedMods, wantSrcHash, wantPatchSpecHash, installedPath) {
				res.AlreadyPrepared = true
				res.Record = existing

				if !opts.DryRun {
					// Prune any geforce-sriov-installed host-only modules no longer
					// requested by opts.Config (for example --host-cuda off on fast-path).
					if hmRes, err := PruneHostModules(ctx, h, targetKernel, opts.Config, true); err == nil {
						res.RemovedHostModules = append(res.RemovedHostModules, hmRes.Removed...)
						res.Warnings = append(res.Warnings, hmRes.Warnings...)
					} else {
						res.Warnings = append(res.Warnings, fmt.Sprintf("host module prune warning: %v", err))
					}

					// Obs #1 fix: ALWAYS verify/write modprobe.d even on fast-path!
					mpRes, err := SyncModprobe(h, modprobeCfg, opts.Cards...)
					if err != nil {
						return nil, err
					}
					res.Modprobe = mpRes
					res.Warnings = append(res.Warnings, mpRes.Warnings...)

					if plugRes, err := SyncPlugin(h, opts.Patcher, driverVer); err == nil {
						res.Plugin = plugRes
						res.Warnings = append(res.Warnings, plugRes.Warnings...)
					} else {
						res.Warnings = append(res.Warnings, fmt.Sprintf("plugin check warning: %v", err))
					}
				}
				return res, nil
			}
		}
	}

	if opts.DryRun {
		return res, nil
	}
	if opts.Patcher == nil {
		return nil, fmt.Errorf("patcher is required to build patched nvidia.ko")
	}

	// Build in an isolated scratch directory under /var/lib/geforce-sriov/build/.
	scratchDir := h.RootPath(strings.TrimPrefix(config.StateDir, "/"), "build", targetKernel+".work")
	_ = h.RemoveAll(scratchDir)
	if err := copyTree(h, srcDir, scratchDir); err != nil {
		return nil, fmt.Errorf("stage source copy %s -> %s: %w", srcDir, scratchDir, err)
	}
	defer func() { _ = h.RemoveAll(scratchDir) }()

	if err := EnsurePaholeExecutable(h, scratchDir); err != nil {
		return nil, err
	}

	// 1. Apply binary ELF patches in-memory to nv-kernel.o_binary.
	objPath := filepath.Join(scratchDir, "nvidia", "nv-kernel.o_binary")
	objData, err := h.ReadFile(objPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", objPath, err)
	}
	patchRes, err := opts.Patcher.PatchObject(objData, plan)
	if err != nil {
		return nil, fmt.Errorf("patch nv-kernel.o_binary: %w", err)
	}
	if err := opts.Patcher.CompareText(objData, patchRes.Data, patchRes.Sites); err != nil {
		return nil, fmt.Errorf(".text verification failed for nv-kernel.o_binary: %w", err)
	}
	if err := h.AtomicWriteFile(objPath, patchRes.Data, 0o644); err != nil {
		return nil, fmt.Errorf("write patched nv-kernel.o_binary: %w", err)
	}

	// 2. Stage companion kernel modules (nvidia-uvm, nvidia-modeset, nvidia-drm)
	//    when HostCUDA or KeepBootDisplay is enabled, then apply source patches.
	compRes, err := stageCompanionModules(ctx, h, scratchDir, targetKernel, driverVer, opts)
	if err != nil {
		return nil, err
	}
	res.Warnings = append(res.Warnings, compRes.Warnings...)

	linuxGuestRunPath := compRes.LinuxGuestRunPath
	if linuxGuestRunPath == "" {
		linuxGuestRunPath = opts.LinuxGuestRunPath
	}
	linuxGuestVer := compRes.LinuxGuestVersion
	if linuxGuestVer == "" {
		linuxGuestVer = opts.LinuxGuestVersion
	}
	nvkmsSourcePath := compRes.NVKMSSourcePath
	if nvkmsSourcePath == "" {
		nvkmsSourcePath = opts.NVKMSSourcePath
	}
	nvkmsVer := compRes.NVKMSVersion
	if nvkmsVer == "" {
		nvkmsVer = opts.NVKMSVersion
	}

	applyNamedPatch := func(name string, repl map[string]string) error {
		if opts.SourcePatchReader != nil {
			raw, rerr := opts.SourcePatchReader(name)
			if rerr != nil {
				return fmt.Errorf("read source patch %s: %w", name, rerr)
			}
			return ApplySourcePatch(h, scratchDir, raw, repl)
		}
		return ApplyEmbeddedPatch(h, scratchDir, name, repl)
	}

	if opts.Config.KeepBootDisplay() {
		if err := applyNamedPatch("gpu-allow.patch", nil); err != nil {
			return nil, fmt.Errorf("apply gpu-allow.patch: %w", err)
		}
	}

	clientAcceptApplied := false
	clientAcceptSkipped := false
	if (opts.Config.KeepBootDisplay() || opts.Config.HostCUDA) &&
		linuxGuestVer != "" && linuxGuestVer != driverVer {
		if err := applyNamedPatch("client-accept.patch", map[string]string{
			"@GS_CLIENT_ACCEPT@": linuxGuestVer,
		}); err != nil {
			// D132: warn-only if client-accept hunk does not match.
			res.Warnings = append(res.Warnings, fmt.Sprintf("client-accept.patch did not match (%v); continuing without relaxed client accept", err))
			clientAcceptSkipped = true
		} else {
			clientAcceptApplied = true
		}
	}

	openCSchedApplied := false
	if opts.Config.OpenCScheduler {
		var openCRaw []byte
		var rerr error
		if opts.SourcePatchReader != nil {
			openCRaw, rerr = opts.SourcePatchReader("cprm-nostall-nvc.patch")
		} else {
			openCRaw, rerr = defaultSourcePatchReader("cprm-nostall-nvc.patch")
		}
		if rerr != nil {
			return nil, fmt.Errorf("read source patch cprm-nostall-nvc.patch: %w", rerr)
		}
		if err := ApplySourcePatch(h, scratchDir, openCRaw, nil); err != nil {
			// When client-accept.patch already modified the default: ioctl arm in
			// nvidia/nv.c, adapt that exact 2-line context before retrying.
			if clientAcceptApplied {
				adapted := strings.Replace(
					string(openCRaw),
					"             status = ((rmStatus == NV_OK) ? 0 : -EINVAL);\n+            if (NV_IS_CTL_DEVICE(nv))",
					"             status = ((rmStatus == NV_OK) ? 0 : -EINVAL);\n             if (rmStatus == NV_OK && (nvlfp->gs_client_accept || !nvlfp->gs_host_checked))\n                 status = gs_rewrite_build_version(arg_cmd, arg_copy, arg_size);\n+            if (NV_IS_CTL_DEVICE(nv))",
					1,
				)
				if err2 := ApplySourcePatch(h, scratchDir, []byte(adapted), nil); err2 != nil {
					return nil, fmt.Errorf("apply cprm-nostall-nvc.patch: %w", err2)
				}
			} else {
				return nil, fmt.Errorf("apply cprm-nostall-nvc.patch: %w", err)
			}
		}
		openCSchedApplied = true
	}

	hagsGFXPWFIApplied := false
	if err := applyNamedPatch("hags-gb20x-gfxp-wfi.patch", nil); err != nil {
		return nil, fmt.Errorf("apply hags-gb20x-gfxp-wfi.patch: %w", err)
	}
	hagsGFXPWFIApplied = true

	osFreeMemGuardApplied := false
	if err := applyNamedPatch("os-free-mem-vmalloc-guard.patch", nil); err != nil {
		return nil, fmt.Errorf("apply os-free-mem-vmalloc-guard.patch: %w", err)
	}
	osFreeMemGuardApplied = true

	if err := ApplyVirtfnPMShutdownGuard(h, scratchDir); err != nil {
		return nil, fmt.Errorf("apply virtfn PM/shutdown guard: %w", err)
	}

	if err := applyNamedPatch("vgpu-vfio-default-params.patch", nil); err != nil {
		return nil, fmt.Errorf("apply vgpu-vfio-default-params.patch: %w", err)
	}

	if err := applyNamedPatch("vgpu-vfio-mig-state.patch", nil); err != nil {
		return nil, fmt.Errorf("apply vgpu-vfio-mig-state.patch: %w", err)
	}

	// 3. Build kernel modules via kbuild.
	jobs := runtime.NumCPU()
	if jobs < 1 {
		jobs = 1
	}
	sysSrc := h.RootPath("lib", "modules", targetKernel, "build")
	tc := DetectKernelToolchain(h, sysSrc)
	makeArgs := []string{
		fmt.Sprintf("-j%d", jobs),
		"SYSSRC=" + sysSrc,
		"NV_KERNEL_MODULES=" + strings.Join(wantedMods, " "),
	}
	makeArgs = append(makeArgs, tc.MakeArgs()...)
	makeArgs = append(makeArgs, "modules")
	mkRes, err := h.RunWithEnv(ctx, nil, scratchDir, "make", makeArgs...)
	if err != nil || mkRes.ExitCode != 0 {
		return nil, fmt.Errorf("kbuild failed for %s: %v (%s)", targetKernel, err, strings.TrimSpace(mkRes.Stderr))
	}

	builtCoreKO := filepath.Join(scratchDir, "nvidia.ko")
	builtCoreBytes, err := h.ReadFile(builtCoreKO)
	if err != nil {
		return nil, fmt.Errorf("built module %s missing after make: %w", builtCoreKO, err)
	}

	// 4. Verify .text diff against stock nvidia.ko (when no nv.c source patch changed .text size) & run ABICheck.
	existingRec, hasExistingRec := loadBuildRecordForKernel(h, targetKernel)
	stockLookup, err := resolveStockForBuild(ctx, h, targetKernel, driverVer, installedPath, installedExt, existingRec, hasExistingRec)
	if err != nil {
		return nil, err
	}
	res.Warnings = append(res.Warnings, stockLookup.warnings...)
	stockRawKO := stockLookup.rawKO
	stockSHA := stockLookup.sha256

	if !clientAcceptApplied && !openCSchedApplied && !hagsGFXPWFIApplied && !osFreeMemGuardApplied && len(stockRawKO) > 0 {
		if err := opts.Patcher.CompareText(stockRawKO, builtCoreBytes, patchRes.Sites); err != nil {
			return nil, fmt.Errorf(".text verification failed for nvidia.ko: %w", err)
		}
	}

	builtModPaths := make([]string, 0, len(wantedMods))
	for _, m := range wantedMods {
		p := filepath.Join(scratchDir, m+".ko")
		if _, err := h.Stat(p); err != nil {
			return nil, fmt.Errorf("built module %s missing after make: %w", p, err)
		}
		builtModPaths = append(builtModPaths, p)
	}
	symversPath := filepath.Join(sysSrc, "Module.symvers")
	if err := opts.Patcher.ABICheck(builtCoreKO, builtModPaths, symversPath, targetKernel); err != nil {
		return nil, fmt.Errorf("module ABI check failed for %s: %w", targetKernel, err)
	}

	// 5. Back up stock nvidia.ko and stock nvidia-vgpu-vfio.ko (keyed by kernel + driver version, preserving original stock).
	if err := saveStockBackup(h, targetKernel, driverVer, stockLookup); err != nil {
		return nil, err
	}
	if err := saveCompanionStockBackup(ctx, h, targetKernel, driverVer, "nvidia-vgpu-vfio", []byte("default_vgpu_params")); err != nil {
		return nil, err
	}

	// 6. Atomically install built modules preserving existing compression (.ko / .ko.zst / .ko.xz / .ko.gz).
	destDir := h.RootPath("lib", "modules", targetKernel, "updates", "dkms")
	if installedPath != "" {
		destDir = filepath.Dir(installedPath)
	}
	if err := h.MkdirAll(destDir, 0o755); err != nil {
		return nil, fmt.Errorf("create module destination %s: %w", destDir, err)
	}
	destExt := installedExt
	if destExt == "" {
		destExt = ".ko"
	}

	var installedCorePath string
	var installedCoreSHA string
	for _, mod := range wantedMods {
		modDestDir := destDir
		modDestExt := destExt
		preExisting := false
		if mod != "nvidia" {
			if existingModPath, existingModExt := FindInstalledModule(h, targetKernel, mod); existingModPath != "" {
				preExisting = true
				modDestDir = filepath.Dir(existingModPath)
				if existingModExt != "" {
					modDestExt = existingModExt
				}
			}
		}
		if err := h.MkdirAll(modDestDir, 0o755); err != nil {
			return nil, fmt.Errorf("create module destination %s: %w", modDestDir, err)
		}
		builtPath := filepath.Join(scratchDir, mod+".ko")
		payload, err := CompressModuleForExt(ctx, h, builtPath, modDestExt)
		if err != nil {
			return nil, fmt.Errorf("prepare %s%s: %w", mod, modDestExt, err)
		}
		dst := filepath.Join(modDestDir, mod+modDestExt)
		if !preExisting {
			if _, statErr := h.Lstat(dst); statErr == nil {
				preExisting = true
			}
		}
		if err := h.AtomicWriteFile(dst, payload, 0o644); err != nil {
			return nil, fmt.Errorf("install %s: %w", dst, err)
		}
		if isHostOnlyModule(mod) {
			if err := recordInstalledHostModule(h, targetKernel, mod, dst, payload, preExisting); err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("record host module %s: %v", mod, err))
			}
		}
		for _, otherExt := range ModuleExtensions {
			if otherExt == modDestExt {
				continue
			}
			stale := filepath.Join(modDestDir, mod+otherExt)
			if _, err := h.Lstat(stale); err == nil {
				_ = h.Remove(stale)
			}
		}
		if mod == "nvidia" {
			installedCorePath = dst
			installedCoreSHA = sha256Hex(payload)
		}
	}

	// 6b. Optional standalone open-source nvidia-peermem.ko build alongside D1 (DCUnlocks).
	if opts.Config.DCUnlocks {
		pmRes := BuildAndInstallPeermem(ctx, h, PeermemOptions{
			DCUnlocks:         true,
			TargetKernel:      targetKernel,
			DriverVersion:     driverVer,
			ScratchDir:        scratchDir,
			DestDir:           destDir,
			DestExt:           destExt,
			LinuxGuestRunPath: linuxGuestRunPath,
			NVKMSSourcePath:   nvkmsSourcePath,
			RunDepmod:         false, // step 7 runs depmod -a for all installed modules
		})
		res.Peermem = pmRes
		if pmRes.Message != "" {
			if pmRes.SkipReason == "build_failed" {
				res.Warnings = append(res.Warnings, pmRes.Message)
			} else {
				res.Notes = append(res.Notes, pmRes.Message)
			}
		}
	}

	// 6c. Prune any geforce-sriov-installed host-only modules no longer requested by config
	//     (for example nvidia-uvm after --host-cuda off, or nvidia-modeset/drm after --host-display off)
	//     before step 7 runs depmod -a <targetKernel>.
	if hmRes, err := PruneHostModules(ctx, h, targetKernel, opts.Config, false); err == nil {
		res.RemovedHostModules = append(res.RemovedHostModules, hmRes.Removed...)
		res.Warnings = append(res.Warnings, hmRes.Warnings...)
	} else {
		res.Warnings = append(res.Warnings, fmt.Sprintf("host module prune warning: %v", err))
	}

	// 7. Run depmod -a <targetKernel>.
	if depRes, err := h.Run(ctx, "depmod", "-a", targetKernel); err != nil || depRes.ExitCode != 0 {
		return nil, fmt.Errorf("depmod -a %s failed: %v (%s)", targetKernel, err, strings.TrimSpace(depRes.Stderr))
	}

	// 8. Sync plugin (R580/R620 patched copy vs stock for non-gr-caps majors).
	plugRes, err := SyncPlugin(h, opts.Patcher, driverVer)
	if err != nil {
		return nil, err
	}
	res.Plugin = plugRes
	res.Warnings = append(res.Warnings, plugRes.Warnings...)

	// 9. Sync modprobe.d configs (ALWAYS runs!).
	mpRes, err := SyncModprobe(h, modprobeCfg, opts.Cards...)
	if err != nil {
		return nil, err
	}
	res.Modprobe = mpRes
	res.Warnings = append(res.Warnings, mpRes.Warnings...)

	// 10. Write config.BuildRecord.
	srcPatchHash := computeSourcePatchesHashFor(opts.Config.KeepBootDisplay(), clientAcceptApplied, openCSchedApplied, hagsGFXPWFIApplied, osFreeMemGuardApplied, true, linuxGuestVer, opts.SourcePatchReader)
	combinedPatchsetHash := CombinePatchsetHash(patchRes.PatchsetHash, srcPatchHash)
	buildID := readModuleBuildID(ctx, h, builtCoreBytes, builtCoreKO)
	rec := config.BuildRecord{
		Kernel:              targetKernel,
		DriverVersion:       driverVer,
		ModuleSHA256:        installedCoreSHA,
		ModuleBuildID:       buildID,
		StockSHA256:         stockSHA,
		AdaPlacement:        true,
		AdaSlot:             true,
		VFCount:             plan.NeedVFCount,
		VFCountCfg:          plan.VFCountCfg,
		DisplayIdx39:        plan.KeepBootDisplay,
		LiveMigration:       plan.LiveMigration,
		DCUnlocks:           plan.DCUnlocks,
		BlackwellMIG:        plan.BlackwellMIG,
		HetShortfall:        plan.HetShortfall,
		OpenCScheduler:      openCSchedApplied,
		P2P:                 plan.P2P,
		GrCaps:              plugRes.GrCapsApplied,
		TypeTableRows:       wantRows,
		PatchsetSHA256:      combinedPatchsetHash,
		PatchSpecHash:       wantPatchSpecHash,
		SourcePatchesSHA256: srcPatchHash,
		ClientAccept:        clientAcceptApplied,
		ClientAcceptSkipped: clientAcceptSkipped,
		PluginPath:          plugRes.Path,
		PluginSHA256:        plugRes.SHA256,
		PluginStockSHA:      plugRes.StockSHA256,
		NVKMSVersion:        nvkmsVer,
		NVKMSPath:           nvkmsSourcePath,
		LinuxPkgVersion:     linuxGuestVer,
		LinuxPkgPath:        linuxGuestRunPath,
	}

	if err := saveBuildRecord(h, rec, runningKernel); err != nil {
		return nil, err
	}

	res.InstalledPath = installedCorePath
	res.Record = rec
	return res, nil
}

// FindInstalledModule searches ModuleSearchDirs under /lib/modules/<kernel> for
// modName with any extension in ModuleExtensions and returns its full path and
// matched extension, or ("", "") if not found.
func FindInstalledModule(h sys.Host, kernel, modName string) (path string, ext string) {
	for _, dir := range ModuleSearchDirs {
		for _, e := range ModuleExtensions {
			cand := h.RootPath("lib", "modules", kernel, dir, modName+e)
			if fi, err := h.Stat(cand); err == nil && fi.Mode().IsRegular() {
				return cand, e
			}
		}
	}
	return "", ""
}

func readModuleBuildID(ctx context.Context, h sys.Host, rawELF []byte, rawKOPath string) string {
	if id := ReadModuleBuildIDFromELF(rawELF); id != "" {
		return id
	}
	if rawKOPath == "" {
		return ""
	}
	if idRes, err := h.Run(ctx, "readelf", "-n", rawKOPath); err == nil && idRes.ExitCode == 0 {
		for _, line := range strings.Split(idRes.Stdout, "\n") {
			if _, after, ok := strings.Cut(line, "Build ID:"); ok {
				return strings.TrimSpace(after)
			}
		}
	}
	return ""
}

func loadBuildRecordForKernel(h sys.Host, kernel string) (config.BuildRecord, bool) {
	pubPath := h.RootPath(strings.TrimPrefix(config.DriverBuildPath, "/"))
	if data, err := h.ReadFile(pubPath); err == nil {
		if rec, err := config.ParseBuildRecord(data); err == nil && rec.Kernel == kernel {
			return rec, true
		}
	}
	perKPath := h.RootPath(strings.TrimPrefix(config.DriverBuildPathForKernel(kernel), "/"))
	if data, err := h.ReadFile(perKPath); err == nil {
		if rec, err := config.ParseBuildRecord(data); err == nil && rec.Kernel == kernel {
			return rec, true
		}
	}
	return config.BuildRecord{}, false
}

func wantedKernelModules(cfg config.Config) []string {
	mods := []string{"nvidia", "nvidia-vgpu-vfio"}
	if cfg.KeepBootDisplay() {
		mods = append(mods, "nvidia-modeset", "nvidia-drm")
	}
	if cfg.HostCUDA {
		mods = append(mods, "nvidia-uvm")
	}
	return mods
}

// PatchSpecVersion is bumped whenever the tool adds or modifies ELF binary
// patch rows or payloads so existing driver-build caches automatically rebuild
// on upgrade.
const PatchSpecVersion = "v0.6.3-r1"

// PlannedPatchSpecRows returns the exact ordered list of ELF binary patch row
// names covered by ComputePatchSpecHash for plan (mirroring elfpatch.PlanRows
// plus plugin-gr-caps when applicable).
func PlannedPatchSpecRows(plan PatchPlan) []string {
	p2pMode := plan.P2P
	if p2pMode == "" {
		p2pMode = config.P2POff
	}
	rows := make([]string, 0, 32)
	if !plan.SkipBinaryScheduler {
		rows = append(rows, "scheduler")
	}
	rows = append(rows, "module-gate")
	if plan.VFCountCfg {
		rows = append(rows, "vf-count-cfg")
	} else if plan.NeedVFCount {
		rows = append(rows, "vf-count")
	}
	rows = append(rows, "ada-placement", "ada-slot", "type-table-accept")
	if plan.Major >= 620 {
		rows = append(rows, "config-accept")
	}
	if plan.KeepBootDisplay {
		rows = append(rows, "display-idx39")
	}
	if plan.LiveMigration {
		rows = append(rows, "vgpu-live-migration")
	}
	if plan.DCUnlocks {
		rows = append(rows,
			"dc-info-tesla",
			"dc-bw-atomics",
			"dc-bw-cto",
			"dc-brand-quadro",
			"dc-gr-ws-caps",
			"dc-w2-present-pace",
			"dc-nvenc-unlimited",
			"dc-cuda-p0-clocks",
		)
	}
	if plan.BlackwellMIG {
		if plan.Major >= 620 {
			rows = append(rows,
				"mig-gpu-prop",
				"mig-validate",
				"mig-skyline",
				"mig-gb206-table",
				"mig-ugpu-mask",
				"mig-swizzid-skip",
				"mig-smc-devid",
				"mig-gi-create",
				"mig-gi-delete",
				"mig-vf-gi-fallback",
				"mig-rollback-status",
			)
		} else {
			rows = append(rows, "mig-gpu-prop", "mig-validate", "mig-skyline")
		}
	}
	if plan.HetShortfall {
		rows = append(rows, "het-shortfall")
	}
	switch p2pMode {
	case config.P2POn:
		rows = append(rows, "p2p-kbus-mask", "p2p-kbus-disp", "p2p-vma-mask", "p2p-vgx-bar1", "p2p-status-clean", "p2p-cap-allow", "p2p-cpu-allow", "p2p-hshub-ada", "p2p-sriov-gfid")
	case config.P2PCross:
		rows = append(rows, "p2p-kbus-mask", "p2p-kbus-disp", "p2p-vma-mask", "p2p-vgx-bar1", "p2p-status-clean", "p2p-cap-allow", "p2p-cross-gen", "p2p-cpu-allow", "p2p-hshub-ada", "p2p-sriov-gfid")
	}
	if devices.NeedsGrCapsMajor(plan.Major) {
		rows = append(rows, "plugin-gr-caps")
	}
	return rows
}

// ComputePatchSpecHash returns a deterministic SHA-256 hex digest covering
// PatchSpecVersion and the exact ordered list of ELF binary patch row names
// planned for plan.
func ComputePatchSpecHash(plan PatchPlan) string {
	rows := PlannedPatchSpecRows(plan)
	var b strings.Builder
	fmt.Fprintf(&b, "spec=%s\nmajor=%d\nrows=%s\n", PatchSpecVersion, plan.Major, strings.Join(rows, ","))
	return sha256Hex([]byte(b.String()))
}

func buildRecordMatches(h sys.Host, rec config.BuildRecord, kernel, driverVer string, plan PatchPlan, wantRows, wantedMods []string, wantSrcHash, wantPatchSpecHash, installedPath string) bool {
	if rec.Kernel != kernel || rec.DriverVersion != driverVer {
		return false
	}
	if rec.PatchSpecHash != "" && rec.PatchSpecHash != wantPatchSpecHash {
		return false
	}
	recP2P := rec.P2P
	if recP2P == "" {
		recP2P = config.P2POff
	}
	planP2P := plan.P2P
	if planP2P == "" {
		planP2P = config.P2POff
	}
	if !rec.AdaSlot ||
		!rec.AdaPlacement ||
		rec.VFCount != plan.NeedVFCount ||
		rec.VFCountCfg != plan.VFCountCfg ||
		rec.DisplayIdx39 != plan.KeepBootDisplay ||
		rec.LiveMigration != plan.LiveMigration ||
		rec.DCUnlocks != plan.DCUnlocks ||
		rec.BlackwellMIG != plan.BlackwellMIG ||
		rec.HetShortfall != plan.HetShortfall ||
		rec.OpenCScheduler != plan.SkipBinaryScheduler ||
		recP2P != planP2P ||
		rec.GrCaps != devices.NeedsGrCaps(driverVer) ||
		rec.SourcePatchesSHA256 != wantSrcHash {
		return false
	}
	for _, row := range wantRows {
		if !rec.HasTypeTableRow(row) {
			return false
		}
	}
	for _, mod := range wantedMods {
		if mod == "nvidia" {
			continue
		}
		if p, _ := FindInstalledModule(h, kernel, mod); p == "" {
			return false
		}
	}
	if installedPath == "" || rec.ModuleSHA256 == "" {
		return false
	}
	curSHA, err := sys.FileSHA256(h, installedPath)
	if err != nil || curSHA != rec.ModuleSHA256 {
		return false
	}
	return true
}

func saveBuildRecord(h sys.Host, rec config.BuildRecord, runningKernel string) error {
	formatted := config.FormatBuildRecord(rec)

	perKPath := h.RootPath(strings.TrimPrefix(config.DriverBuildPathForKernel(rec.Kernel), "/"))
	if err := h.MkdirAll(filepath.Dir(perKPath), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(perKPath), err)
	}
	if err := h.AtomicWriteFile(perKPath, formatted, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", perKPath, err)
	}

	pubPath := h.RootPath(strings.TrimPrefix(config.DriverBuildPath, "/"))
	// If building for a non-running kernel and the published record already describes
	// the running kernel, keep the published record pointing at the running kernel.
	if runningKernel != "" && rec.Kernel != runningKernel {
		if curData, err := h.ReadFile(pubPath); err == nil {
			if curRec, err := config.ParseBuildRecord(curData); err == nil && curRec.Kernel == runningKernel {
				return nil
			}
		}
	}

	if err := h.MkdirAll(filepath.Dir(pubPath), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(pubPath), err)
	}
	return h.AtomicWriteFile(pubPath, formatted, 0o644)
}

func copyTree(h sys.Host, srcDir, dstDir string) error {
	if err := h.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	entries, err := h.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, de := range entries {
		src := filepath.Join(srcDir, de.Name())
		dst := filepath.Join(dstDir, de.Name())
		lfi, err := h.Lstat(src)
		if err != nil {
			return err
		}
		if lfi.Mode()&fs.ModeSymlink != 0 {
			target, err := h.Readlink(src)
			if err != nil {
				return err
			}
			if err := h.Symlink(target, dst); err != nil {
				return err
			}
			continue
		}
		if lfi.IsDir() {
			if err := copyTree(h, src, dst); err != nil {
				return err
			}
			continue
		}
		data, err := h.ReadFile(src)
		if err != nil {
			return err
		}
		perm := lfi.Mode().Perm()
		if perm == 0 {
			perm = 0o644
		}
		if err := h.WriteFile(dst, data, perm); err != nil {
			return err
		}
	}
	return nil
}
