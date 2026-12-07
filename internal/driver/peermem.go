package driver

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// PeermemOptions configures the optional standalone open-source nvidia-peermem.ko
// build and installation alongside D1 (DCUnlocks).
type PeermemOptions struct {
	DCUnlocks         bool   // only build when DC unlocks (D1) are enabled
	TargetKernel      string // target kernel release (e.g. "7.0.14-16-pve")
	DriverVersion     string // host NVIDIA driver version (e.g. "620.70.04")
	ScratchDir        string // isolated kbuild scratch dir containing built nvidia.ko and Module.symvers
	DestDir           string // module install dir; defaults to /lib/modules/<TargetKernel>/updates/dkms
	DestExt           string // module extension (.ko, .ko.zst, .ko.xz, .ko.gz); defaults to ".ko"
	LinuxGuestRunPath string // optional *-grid.run archive or extracted Linux driver tree
	NVKMSSourcePath   string // optional open-gpu-kernel-modules tarball or directory
	RunDepmod         bool   // run depmod -a <TargetKernel> after install
}

// PeermemResult reports the outcome of BuildAndInstallPeermem.
type PeermemResult struct {
	Built         bool   // true when nvidia-peermem.ko was built and installed
	Skipped       bool   // true when cleanly skipped or non-fatal failure occurred
	SkipReason    string // "dc_unlocks_off", "rdma_headers_absent", "source_absent", or "build_failed"
	SourceDir     string // resolved nvidia-peermem source directory when found
	HeaderPath    string // resolved RDMA/InfiniBand peer-memory header path when found
	SymversPath   string // KBUILD_EXTRA_SYMBOLS value passed to kbuild when built
	InstalledPath string // final installed nvidia-peermem.ko* path when Built
	Message       string // concise status or non-fatal info note
}

var peermemHeaderNames = []string{
	filepath.Join("include", "rdma", "peer_mem.h"),
	filepath.Join("include", "rdma", "ib_peer_mem.h"),
}

// DetectPeermemRDMAHeaders searches KDIR, the matching kernel source tree, and
// MOFED/OFA kernel directories (/usr/src/ofa_kernel, /var/lib/dkms/mlnx-ofed-kernel)
// for Linux RDMA/InfiniBand peer-memory headers (include/rdma/peer_mem.h or
// include/rdma/ib_peer_mem.h). When found under an OFA/MOFED tree that also
// carries Module.symvers, mofedSymvers is returned for KBUILD_EXTRA_SYMBOLS.
func DetectPeermemRDMAHeaders(h sys.Host, kdir, targetKernel string) (headerPath string, mofedSymvers string) {
	checkDir := func(base string, checkSymvers bool) (string, string) {
		if base == "" {
			return "", ""
		}
		for _, rel := range peermemHeaderNames {
			cand := filepath.Join(base, rel)
			if fi, err := h.Stat(cand); err == nil && fi.Mode().IsRegular() {
				sym := ""
				if checkSymvers {
					sCand := filepath.Join(base, "Module.symvers")
					if sfi, serr := h.Stat(sCand); serr == nil && sfi.Mode().IsRegular() {
						sym = sCand
					}
				}
				return cand, sym
			}
		}
		return "", ""
	}

	// 1. Target kernel build/source tree (KDIR).
	if p, _ := checkDir(kdir, false); p != "" {
		return p, ""
	}
	if targetKernel != "" {
		ksrc := h.RootPath("lib", "modules", targetKernel, "source")
		if ksrc != kdir {
			if p, _ := checkDir(ksrc, false); p != "" {
				return p, ""
			}
		}
	}

	// 2. MOFED / OFA kernel header trees (matching nvidia-peermem.Kbuild candidates).
	ofaArch := "x86_64"
	if runtime.GOARCH == "arm64" {
		ofaArch = "aarch64"
	}
	ofaBase := h.RootPath("usr", "src", "ofa_kernel")
	var ofaCandidates []string
	if targetKernel != "" {
		ofaCandidates = append(ofaCandidates,
			filepath.Join(ofaBase, ofaArch, targetKernel),
			filepath.Join(ofaBase, targetKernel),
		)
	}
	ofaCandidates = append(ofaCandidates,
		filepath.Join(ofaBase, "default"),
		ofaBase,
		h.RootPath("var", "lib", "dkms", "mlnx-ofed-kernel"),
	)
	for _, dir := range ofaCandidates {
		if p, sym := checkDir(dir, true); p != "" {
			return p, sym
		}
	}

	return "", ""
}

func isPeermemSourceDir(h sys.Host, dir string) bool {
	if dir == "" {
		return false
	}
	fi, err := h.Stat(filepath.Join(dir, "nvidia-peermem.c"))
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	for _, buildFile := range []string{"nvidia-peermem.Kbuild", "Kbuild", "Makefile"} {
		if bfi, berr := h.Stat(filepath.Join(dir, buildFile)); berr == nil && bfi.Mode().IsRegular() {
			return true
		}
	}
	return false
}

func findPeermemSourceInTree(h sys.Host, root string) string {
	if root == "" {
		return ""
	}
	candidates := []string{
		root,
		filepath.Join(root, "nvidia-peermem"),
		filepath.Join(root, "kernel", "nvidia-peermem"),
		filepath.Join(root, "kernel-open", "nvidia-peermem"),
	}
	for _, c := range candidates {
		if isPeermemSourceDir(h, c) {
			return c
		}
	}
	// Extracted tarballs commonly wrap contents in one top-level directory.
	entries, err := h.ReadDir(root)
	if err != nil {
		return ""
	}
	for _, de := range entries {
		if !de.IsDir() || strings.HasPrefix(de.Name(), ".") {
			continue
		}
		sub := filepath.Join(root, de.Name())
		for _, c := range []string{
			filepath.Join(sub, "nvidia-peermem"),
			filepath.Join(sub, "kernel", "nvidia-peermem"),
			filepath.Join(sub, "kernel-open", "nvidia-peermem"),
		} {
			if isPeermemSourceDir(h, c) {
				return c
			}
		}
	}
	return ""
}

func resolvePeermemSource(ctx context.Context, h sys.Host, opts PeermemOptions) (srcDir string, cleanup func()) {
	// 1. Already present inside the extracted driver build tree.
	if found := findPeermemSourceInTree(h, opts.ScratchDir); found != "" {
		return found, nil
	}

	major := devices.VersionMajor(opts.DriverVersion)

	// 2. Companion Linux driver tree (*-grid.run or extracted directory).
	guestPath := opts.LinuxGuestRunPath
	if guestPath == "" && major > 0 {
		guestPath, _ = DiscoverLinuxGuestRun(h, major)
	}
	if guestPath != "" {
		if fi, serr := h.Stat(guestPath); serr == nil {
			if fi.IsDir() {
				if found := findPeermemSourceInTree(h, guestPath); found != "" {
					return found, nil
				}
			} else {
				guestKernelDir, gCleanup, gErr := resolveGuestKernelDir(ctx, h, guestPath, opts.TargetKernel)
				if gErr == nil {
					if found := findPeermemSourceInTree(h, guestKernelDir); found != "" {
						return found, gCleanup
					}
					if gCleanup != nil {
						gCleanup()
					}
				}
			}
		}
	}

	// 3. Open-gpu-kernel-modules source directory or tarball when present.
	nvkmsPath := opts.NVKMSSourcePath
	if nvkmsPath == "" && major > 0 {
		nvkmsPath, _ = DiscoverNVKMSSource(h, major)
	}
	if nvkmsPath != "" {
		if fi, serr := h.Stat(nvkmsPath); serr == nil {
			if fi.IsDir() {
				if found := findPeermemSourceInTree(h, nvkmsPath); found != "" {
					return found, nil
				}
			} else {
				workDir := h.RootPath(strings.TrimPrefix(config.StateDir, "/"), "build", opts.TargetKernel+".peermem-src")
				_ = h.RemoveAll(workDir)
				if mkErr := h.MkdirAll(workDir, 0o755); mkErr == nil {
					if extErr := extractNVKMSTarball(ctx, h, nvkmsPath, workDir); extErr == nil {
						if found := findPeermemSourceInTree(h, workDir); found != "" {
							return found, func() { _ = h.RemoveAll(workDir) }
						}
					}
					_ = h.RemoveAll(workDir)
				}
			}
		}
	}

	return "", nil
}

// BuildAndInstallPeermem optionally builds and installs open-source nvidia-peermem.ko
// linked against the built nvidia.ko Module.symvers when DCUnlocks is enabled and
// both nvidia-peermem source and InfiniBand/RDMA peer-memory headers are present.
// Missing source, missing RDMA headers, or non-fatal build failures never fail
// driver preparation or setup.
func BuildAndInstallPeermem(ctx context.Context, h sys.Host, opts PeermemOptions) *PeermemResult {
	if !opts.DCUnlocks {
		return &PeermemResult{
			Skipped:    true,
			SkipReason: "dc_unlocks_off",
			Message:    "nvidia-peermem.ko skipped: dc_unlocks is disabled",
		}
	}

	kdir := h.RootPath("lib", "modules", opts.TargetKernel, "build")
	headerPath, mofedSymvers := DetectPeermemRDMAHeaders(h, kdir, opts.TargetKernel)
	if headerPath == "" {
		return &PeermemResult{
			Skipped:    true,
			SkipReason: "rdma_headers_absent",
			Message:    "nvidia-peermem.ko skipped: InfiniBand/RDMA peer-memory headers (include/rdma/peer_mem.h or ib_peer_mem.h) not found",
		}
	}

	srcDir, cleanup := resolvePeermemSource(ctx, h, opts)
	if cleanup != nil {
		defer cleanup()
	}
	if srcDir == "" {
		return &PeermemResult{
			Skipped:    true,
			SkipReason: "source_absent",
			HeaderPath: headerPath,
			Message:    "nvidia-peermem.ko skipped: nvidia-peermem source not found in driver or companion source tree",
		}
	}

	scratchDir := opts.ScratchDir
	if scratchDir == "" {
		scratchDir = h.RootPath(strings.TrimPrefix(config.StateDir, "/"), "build", opts.TargetKernel+".peermem-work")
		_ = h.RemoveAll(scratchDir)
		if err := h.MkdirAll(scratchDir, 0o755); err != nil {
			return &PeermemResult{
				Skipped:    true,
				SkipReason: "build_failed",
				SourceDir:  srcDir,
				HeaderPath: headerPath,
				Message:    fmt.Sprintf("nvidia-peermem.ko build skipped (non-fatal): create scratch dir: %v", err),
			}
		}
		defer func() { _ = h.RemoveAll(scratchDir) }()
	}

	stagedDir := filepath.Join(scratchDir, "nvidia-peermem")
	if filepath.Clean(srcDir) != filepath.Clean(stagedDir) {
		_ = h.RemoveAll(stagedDir)
		if err := copyTree(h, srcDir, stagedDir); err != nil {
			return &PeermemResult{
				Skipped:    true,
				SkipReason: "build_failed",
				SourceDir:  srcDir,
				HeaderPath: headerPath,
				Message:    fmt.Sprintf("nvidia-peermem.ko build skipped (non-fatal): stage source: %v", err),
			}
		}
	}

	// Copy nvidia.ko's Module.symvers into a dedicated subdirectory so kbuild
	// does not clobber its own KBUILD_EXTRA_SYMBOLS input while writing
	// scratchDir/Module.symvers during modpost.
	nvidiaSymvers := filepath.Join(scratchDir, "Module.symvers")
	extraSymversPath := nvidiaSymvers
	if symData, err := h.ReadFile(nvidiaSymvers); err == nil {
		snapDir := filepath.Join(scratchDir, "peermem-symvers")
		if mkErr := h.MkdirAll(snapDir, 0o755); mkErr == nil {
			snapFile := filepath.Join(snapDir, "Module.symvers")
			if wErr := h.WriteFile(snapFile, symData, 0o644); wErr == nil {
				extraSymversPath = snapFile
			}
		}
	}
	extraSymvers := extraSymversPath
	if mofedSymvers != "" {
		extraSymvers = extraSymvers + " " + mofedSymvers
	}

	jobs := runtime.NumCPU()
	if jobs < 1 {
		jobs = 1
	}

	var mkRes sys.ExecResult
	var mkErr error
	tc := DetectKernelToolchain(h, kdir)
	_, hasKbuildFrag := h.Stat(filepath.Join(stagedDir, "nvidia-peermem.Kbuild"))
	_, hasTopMakefile := h.Stat(filepath.Join(scratchDir, "Makefile"))
	if hasKbuildFrag == nil && hasTopMakefile == nil {
		makeArgs := []string{
			fmt.Sprintf("-j%d", jobs),
			"SYSSRC=" + kdir,
			"NV_KERNEL_MODULES=nvidia-peermem",
			"KBUILD_EXTRA_SYMBOLS=" + extraSymvers,
		}
		makeArgs = append(makeArgs, tc.MakeArgs()...)
		makeArgs = append(makeArgs, "modules")
		mkRes, mkErr = h.RunWithEnv(ctx, nil, scratchDir, "make", makeArgs...)
	} else {
		makeArgs := []string{
			fmt.Sprintf("-j%d", jobs),
			"KDIR=" + kdir,
			"SYSSRC=" + kdir,
			"KBUILD_EXTRA_SYMBOLS=" + extraSymvers,
		}
		makeArgs = append(makeArgs, tc.MakeArgs()...)
		makeArgs = append(makeArgs, "modules")
		mkRes, mkErr = h.RunWithEnv(ctx, nil, stagedDir, "make", makeArgs...)
	}
	if mkErr != nil || mkRes.ExitCode != 0 {
		return &PeermemResult{
			Skipped:     true,
			SkipReason:  "build_failed",
			SourceDir:   srcDir,
			HeaderPath:  headerPath,
			SymversPath: extraSymvers,
			Message:     fmt.Sprintf("nvidia-peermem.ko build skipped (non-fatal): kbuild failed: %v (%s)", mkErr, strings.TrimSpace(mkRes.Stderr)),
		}
	}

	builtKO := filepath.Join(scratchDir, "nvidia-peermem.ko")
	if _, err := h.Stat(builtKO); err != nil {
		altKO := filepath.Join(stagedDir, "nvidia-peermem.ko")
		if _, err2 := h.Stat(altKO); err2 != nil {
			return &PeermemResult{
				Skipped:     true,
				SkipReason:  "build_failed",
				SourceDir:   srcDir,
				HeaderPath:  headerPath,
				SymversPath: extraSymvers,
				Message:     fmt.Sprintf("nvidia-peermem.ko build skipped (non-fatal): built module missing (%s)", builtKO),
			}
		}
		builtKO = altKO
	}

	destDir := opts.DestDir
	if destDir == "" {
		destDir = h.RootPath("lib", "modules", opts.TargetKernel, "updates", "dkms")
	}
	if err := h.MkdirAll(destDir, 0o755); err != nil {
		return &PeermemResult{
			Skipped:     true,
			SkipReason:  "build_failed",
			SourceDir:   srcDir,
			HeaderPath:  headerPath,
			SymversPath: extraSymvers,
			Message:     fmt.Sprintf("nvidia-peermem.ko build skipped (non-fatal): create %s: %v", destDir, err),
		}
	}
	destExt := opts.DestExt
	if destExt == "" {
		destExt = ".ko"
	}

	payload, err := CompressModuleForExt(ctx, h, builtKO, destExt)
	if err != nil {
		return &PeermemResult{
			Skipped:     true,
			SkipReason:  "build_failed",
			SourceDir:   srcDir,
			HeaderPath:  headerPath,
			SymversPath: extraSymvers,
			Message:     fmt.Sprintf("nvidia-peermem.ko build skipped (non-fatal): prepare nvidia-peermem%s: %v", destExt, err),
		}
	}

	dst := filepath.Join(destDir, "nvidia-peermem"+destExt)
	preExisting := false
	if existingPath, _ := FindInstalledModule(h, opts.TargetKernel, "nvidia-peermem"); existingPath != "" {
		preExisting = true
	} else if _, statErr := h.Lstat(dst); statErr == nil {
		preExisting = true
	}
	if err := h.AtomicWriteFile(dst, payload, 0o644); err != nil {
		return &PeermemResult{
			Skipped:     true,
			SkipReason:  "build_failed",
			SourceDir:   srcDir,
			HeaderPath:  headerPath,
			SymversPath: extraSymvers,
			Message:     fmt.Sprintf("nvidia-peermem.ko build skipped (non-fatal): install %s: %v", dst, err),
		}
	}
	_ = recordInstalledHostModule(h, opts.TargetKernel, "nvidia-peermem", dst, payload, preExisting)
	for _, otherExt := range ModuleExtensions {
		if otherExt == destExt {
			continue
		}
		stale := filepath.Join(destDir, "nvidia-peermem"+otherExt)
		if _, err := h.Lstat(stale); err == nil {
			_ = h.Remove(stale)
		}
	}

	if opts.RunDepmod {
		if depRes, depErr := h.Run(ctx, "depmod", "-a", opts.TargetKernel); depErr != nil || depRes.ExitCode != 0 {
			return &PeermemResult{
				Skipped:     true,
				SkipReason:  "build_failed",
				SourceDir:   srcDir,
				HeaderPath:  headerPath,
				SymversPath: extraSymvers,
				Message:     fmt.Sprintf("nvidia-peermem.ko build skipped (non-fatal): depmod -a %s failed: %v (%s)", opts.TargetKernel, depErr, strings.TrimSpace(depRes.Stderr)),
			}
		}
	}

	return &PeermemResult{
		Built:         true,
		SourceDir:     srcDir,
		HeaderPath:    headerPath,
		SymversPath:   extraSymvers,
		InstalledPath: dst,
		Message:       fmt.Sprintf("built and installed nvidia-peermem.ko (%s) for GPUDirect RDMA", dst),
	}
}
