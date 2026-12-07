// SPDX-License-Identifier: MIT

package driver

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func setupHostModsBuildHost(h *sys.FakeHost, kver, hostVer, guestVer string) {
	h.Kernel = kver
	h.AddFile("/lib/modules/"+kver+"/build/Makefile", "all:\n")
	h.AddFile("/lib/modules/"+kver+"/build/Module.symvers", "")
	h.AddFile("/lib/modules/"+kver+"/updates/dkms/nvidia.ko", "STOCK-NVIDIA-KO")
	h.AddFile("/lib/modules/"+kver+"/updates/dkms/nvidia-vgpu-vfio.ko", "STOCK-VFIO-KO")
	h.AddFile("/usr/src/nvidia-"+hostVer+"/Makefile", "modules:\n")
	h.AddFile("/usr/src/nvidia-"+hostVer+"/Kbuild", "obj-m := nvidia.o\n")
	h.AddFile("/usr/src/nvidia-"+hostVer+"/nvidia/nv-kernel.o_binary", "FAKE-NV-OBJ")
	h.AddFile("/usr/src/nvidia-"+hostVer+"/nvidia/nv.c", sampleNVC)
	h.AddFile("/usr/src/nvidia-"+hostVer+"/nvidia/nv-pci.c", sampleNVPciC)
	h.AddFile("/usr/src/nvidia-"+hostVer+"/dummy.txt", "line1\n")
	h.AddFile("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so."+hostVer, "STOCK-PLUGIN")
	h.AddSymlink("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so", "libnvidia-vgpu.so."+hostVer)

	// Extracted Linux guest directory supplying nvidia-uvm, nvidia-modeset, nvidia-drm.
	guestDir := "/opt/guest-" + guestVer
	h.AddFile(guestDir+"/kernel/Kbuild", "ccflags-y += -DNV_VERSION_STRING=\\\""+guestVer+"\\\"\n")
	h.AddFile(guestDir+"/kernel/nvidia-uvm/nvidia-uvm.Kbuild", "obj-m += nvidia-uvm.o\n")
	h.AddFile(guestDir+"/kernel/nvidia-modeset/nvidia-modeset.Kbuild", "obj-m += nvidia-modeset.o\n")
	h.AddFile(guestDir+"/kernel/nvidia-drm/nvidia-drm.Kbuild", "obj-m += nvidia-drm.o\n")
}

func makeHostModsExecHandler(h *sys.FakeHost, depmodCalls *[]string) func([]string, string, string, []string) (sys.ExecResult, error) {
	return func(_ []string, dir, name string, args []string) (sys.ExecResult, error) {
		switch name {
		case "make":
			if dir != "" {
				h.AddFile(filepath.Join(dir, "nvidia.ko"), "BUILT-NVIDIA-KO")
				h.AddFile(filepath.Join(dir, "nvidia-vgpu-vfio.ko"), "BUILT-VFIO-KO")
				h.AddFile(filepath.Join(dir, "nvidia-uvm.ko"), "BUILT-UVM-KO")
				h.AddFile(filepath.Join(dir, "nvidia-modeset.ko"), "BUILT-MODESET-KO")
				h.AddFile(filepath.Join(dir, "nvidia-drm.ko"), "BUILT-DRM-KO")
			}
			return sys.ExecResult{ExitCode: 0}, nil
		case "depmod":
			if depmodCalls != nil {
				*depmodCalls = append(*depmodCalls, name+" "+strings.Join(args, " "))
			}
			return sys.ExecResult{ExitCode: 0}, nil
		case "modinfo":
			return sys.ExecResult{Stdout: "NVIDIA\n"}, nil
		default:
			return sys.ExecResult{ExitCode: 0}, nil
		}
	}
}

func TestHostModulesLifecycle_InstallTransitionAndPreExistingProtection(t *testing.T) {
	ctx := context.Background()
	const kver = "7.0.14-16-pve"
	const hostVer = "620.70.04"
	const guestVer = "620.70.04"

	uvmPath := "/lib/modules/" + kver + "/updates/dkms/nvidia-uvm.ko"
	modesetPath := "/lib/modules/" + kver + "/updates/dkms/nvidia-modeset.ko"
	drmPath := "/lib/modules/" + kver + "/updates/dkms/nvidia-drm.ko"

	noOpSrcReader := func(name string) ([]byte, error) {
		return []byte("--- a/dummy.txt\n+++ b/dummy.txt\n@@ -1 +1 @@\n line1\n"), nil
	}

	t.Run("full_build_and_partial_and_full_opt_out_prunes_tracked_modules", func(t *testing.T) {
		h := sys.NewFakeHost()
		setupHostModsBuildHost(h, kver, hostVer, guestVer)
		var depmods []string
		h.ExecEnvHandler = makeHostModsExecHandler(h, &depmods)

		// 1. Install with HostCUDA=true + HostDisplay=desktop.
		cfg := config.Default()
		cfg.HostCUDA = true
		cfg.HostDisplay = config.HostDisplayDesktop
		cfg.OpenCScheduler = false

		res, err := Prepare(ctx, h, PrepareOptions{
			Config:            cfg,
			Kernel:            kver,
			DriverVersion:     hostVer,
			LinuxGuestRunPath: "/opt/guest-" + guestVer,
			LinuxGuestVersion: guestVer,
			Patcher:           &fakePatcher{},
			SourcePatchReader: noOpSrcReader,
		})
		if err != nil {
			t.Fatalf("Prepare(cuda+desktop) failed: %v", err)
		}
		if len(res.RemovedHostModules) != 0 {
			t.Fatalf("expected 0 removed modules on initial install, got %v", res.RemovedHostModules)
		}
		for _, p := range []string{uvmPath, modesetPath, drmPath} {
			if _, err := h.Stat(p); err != nil {
				t.Fatalf("expected %s installed: %v", p, err)
			}
		}

		// 2. Fast-path transition: HostCUDA=false, HostDisplay=desktop (only nvidia-uvm should be pruned!).
		depmods = nil
		cfg.HostCUDA = false
		res2, err := Prepare(ctx, h, PrepareOptions{
			Config:            cfg,
			Kernel:            kver,
			DriverVersion:     hostVer,
			LinuxGuestRunPath: "/opt/guest-" + guestVer,
			LinuxGuestVersion: guestVer,
			Patcher:           &fakePatcher{},
			SourcePatchReader: noOpSrcReader,
		})
		if err != nil {
			t.Fatalf("Prepare(cuda=off, desktop=on) failed: %v", err)
		}
		if !res2.AlreadyPrepared {
			t.Fatalf("expected fast-path AlreadyPrepared=true when only HostCUDA toggled with matching version")
		}
		if len(res2.RemovedHostModules) != 1 || res2.RemovedHostModules[0] != uvmPath {
			t.Fatalf("expected only %s pruned on fast-path, got %v", uvmPath, res2.RemovedHostModules)
		}
		if _, err := h.Stat(uvmPath); err == nil {
			t.Fatalf("expected %s deleted after --host-cuda off", uvmPath)
		}
		for _, p := range []string{modesetPath, drmPath} {
			if _, err := h.Stat(p); err != nil {
				t.Fatalf("expected %s kept while HostDisplay=desktop: %v", p, err)
			}
		}
		if !strings.Contains(strings.Join(depmods, "\n"), "depmod -a "+kver) {
			t.Fatalf("expected depmod -a %s after fast-path module prune, got %v", kver, depmods)
		}

		// 3. Full transition: HostDisplay=off -> rebuild removes nvidia-modeset and nvidia-drm too.
		depmods = nil
		cfg.HostDisplay = config.HostDisplayOff
		res3, err := Prepare(ctx, h, PrepareOptions{
			Config:            cfg,
			Kernel:            kver,
			DriverVersion:     hostVer,
			LinuxGuestRunPath: "/opt/guest-" + guestVer,
			LinuxGuestVersion: guestVer,
			Patcher:           &fakePatcher{},
			SourcePatchReader: noOpSrcReader,
		})
		if err != nil {
			t.Fatalf("Prepare(cuda=off, desktop=off) failed: %v", err)
		}
		if len(res3.RemovedHostModules) != 2 {
			t.Fatalf("expected 2 display modules removed, got %v", res3.RemovedHostModules)
		}
		for _, p := range []string{modesetPath, drmPath} {
			if _, err := h.Stat(p); err == nil {
				t.Fatalf("expected %s deleted after --host-display off", p)
			}
		}
		if _, err := h.Stat(config.HostModulesManifestPath); err == nil {
			t.Fatalf("expected empty host-modules-manifest removed")
		}
		if !strings.Contains(strings.Join(depmods, "\n"), "depmod -a "+kver) {
			t.Fatalf("expected depmod -a %s after rebuild+prune, got %v", kver, depmods)
		}
	})

	t.Run("preexisting_stock_host_module_is_never_tracked_or_deleted", func(t *testing.T) {
		h := sys.NewFakeHost()
		setupHostModsBuildHost(h, kver, hostVer, guestVer)
		// Pre-existing stock nvidia-uvm.ko present BEFORE geforce-sriov runs!
		h.AddFile(uvmPath, "PREEXISTING-STOCK-UVM")
		h.ExecEnvHandler = makeHostModsExecHandler(h, nil)

		cfg := config.Default()
		cfg.HostCUDA = true
		cfg.HostDisplay = config.HostDisplayDesktop
		cfg.OpenCScheduler = false

		if _, err := Prepare(ctx, h, PrepareOptions{
			Config:            cfg,
			Kernel:            kver,
			DriverVersion:     hostVer,
			LinuxGuestRunPath: "/opt/guest-" + guestVer,
			LinuxGuestVersion: guestVer,
			Patcher:           &fakePatcher{},
			SourcePatchReader: noOpSrcReader,
		}); err != nil {
			t.Fatalf("Prepare failed: %v", err)
		}

		// Transition both off -> nvidia-modeset and nvidia-drm (created by geforce-sriov) are removed,
		// while pre-existing nvidia-uvm.ko MUST remain untouched!
		cfg.HostCUDA = false
		cfg.HostDisplay = config.HostDisplayOff
		if _, err := Prepare(ctx, h, PrepareOptions{
			Config:            cfg,
			Kernel:            kver,
			DriverVersion:     hostVer,
			LinuxGuestRunPath: "/opt/guest-" + guestVer,
			LinuxGuestVersion: guestVer,
			Patcher:           &fakePatcher{},
			SourcePatchReader: noOpSrcReader,
		}); err != nil {
			t.Fatalf("Prepare(off) failed: %v", err)
		}

		if _, err := h.Stat(uvmPath); err != nil {
			t.Fatalf("pre-existing %s must NEVER be deleted on opt-out", uvmPath)
		}
		for _, p := range []string{modesetPath, drmPath} {
			if _, err := h.Stat(p); err == nil {
				t.Fatalf("expected geforce-sriov-created %s deleted", p)
			}
		}

		// Even RemoveInstalledHostModules (uninstall) must never delete pre-existing nvidia-uvm.ko.
		if _, err := RemoveInstalledHostModules(ctx, h, false); err != nil {
			t.Fatalf("RemoveInstalledHostModules failed: %v", err)
		}
		if _, err := h.Stat(uvmPath); err != nil {
			t.Fatalf("pre-existing %s must NEVER be deleted on uninstall", uvmPath)
		}
	})

	t.Run("externally_modified_tracked_module_is_kept_with_warning", func(t *testing.T) {
		h := sys.NewFakeHost()
		setupHostModsBuildHost(h, kver, hostVer, guestVer)
		h.ExecEnvHandler = makeHostModsExecHandler(h, nil)

		cfg := config.Default()
		cfg.HostCUDA = true
		cfg.HostDisplay = config.HostDisplayOff
		cfg.OpenCScheduler = false

		if _, err := Prepare(ctx, h, PrepareOptions{
			Config:            cfg,
			Kernel:            kver,
			DriverVersion:     hostVer,
			LinuxGuestRunPath: "/opt/guest-" + guestVer,
			LinuxGuestVersion: guestVer,
			Patcher:           &fakePatcher{},
			SourcePatchReader: noOpSrcReader,
		}); err != nil {
			t.Fatalf("Prepare failed: %v", err)
		}

		// User replaces nvidia-uvm.ko externally.
		h.AddFile(uvmPath, "USER-CUSTOM-UVM")

		cfg.HostCUDA = false
		res, err := Prepare(ctx, h, PrepareOptions{
			Config:            cfg,
			Kernel:            kver,
			DriverVersion:     hostVer,
			LinuxGuestRunPath: "/opt/guest-" + guestVer,
			LinuxGuestVersion: guestVer,
			Patcher:           &fakePatcher{},
			SourcePatchReader: noOpSrcReader,
		})
		if err != nil {
			t.Fatalf("Prepare(off) failed: %v", err)
		}
		if _, err := h.Stat(uvmPath); err != nil {
			t.Fatalf("externally modified %s must be preserved", uvmPath)
		}
		joinedWarn := strings.Join(res.Warnings, "\n")
		if !strings.Contains(joinedWarn, "kept "+uvmPath+" (changed since install)") {
			t.Fatalf("expected warning for modified module, got warnings: %q", joinedWarn)
		}
	})

	t.Run("peermem_tracked_pruned_on_dc_unlocks_off_and_preexisting_protected", func(t *testing.T) {
		h := sys.NewFakeHost()
		setupHostModsBuildHost(h, kver, hostVer, guestVer)
		h.AddFile("/lib/modules/"+kver+"/build/include/rdma/peer_mem.h", "/* rdma */\n")
		h.AddFile("/opt/guest-"+guestVer+"/kernel/nvidia-peermem/nvidia-peermem.c", "/* peermem */\n")
		h.AddFile("/opt/guest-"+guestVer+"/kernel/nvidia-peermem/nvidia-peermem.Kbuild", "obj-m += nvidia-peermem.o\n")
		peermemPath := "/lib/modules/" + kver + "/updates/dkms/nvidia-peermem.ko"

		h.ExecEnvHandler = func(_ []string, dir, name string, args []string) (sys.ExecResult, error) {
			if name == "make" && dir != "" {
				h.AddFile(filepath.Join(dir, "nvidia-peermem.ko"), "BUILT-PEERMEM-KO")
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}

		res := BuildAndInstallPeermem(ctx, h, PeermemOptions{
			DCUnlocks:         true,
			TargetKernel:      kver,
			DriverVersion:     hostVer,
			LinuxGuestRunPath: "/opt/guest-" + guestVer,
		})
		if !res.Built {
			t.Fatalf("expected nvidia-peermem built, got %+v", res)
		}
		if _, err := h.Stat(peermemPath); err != nil {
			t.Fatalf("expected %s installed: %v", peermemPath, err)
		}

		cfg := config.Default()
		cfg.DCUnlocks = false
		pRes, err := PruneHostModules(ctx, h, kver, cfg, true)
		if err != nil {
			t.Fatalf("PruneHostModules failed: %v", err)
		}
		if len(pRes.Removed) != 1 || pRes.Removed[0] != peermemPath {
			t.Fatalf("expected %s pruned when DCUnlocks=false, got %+v", peermemPath, pRes)
		}
		if _, err := h.Stat(peermemPath); err == nil {
			t.Fatalf("expected %s removed", peermemPath)
		}

		// Pre-existing nvidia-peermem.ko must NEVER be deleted.
		h.AddFile(peermemPath, "PREEXISTING-PEERMEM")
		res2 := BuildAndInstallPeermem(ctx, h, PeermemOptions{
			DCUnlocks:         true,
			TargetKernel:      kver,
			DriverVersion:     hostVer,
			LinuxGuestRunPath: "/opt/guest-" + guestVer,
		})
		if !res2.Built {
			t.Fatalf("expected rebuild over pre-existing peermem ok, got %+v", res2)
		}
		pRes2, err := PruneHostModules(ctx, h, kver, cfg, false)
		if err != nil {
			t.Fatalf("PruneHostModules(pre-existing) failed: %v", err)
		}
		if len(pRes2.Removed) != 0 {
			t.Fatalf("pre-existing peermem must not be pruned, got %+v", pRes2)
		}
		if _, err := h.Stat(peermemPath); err != nil {
			t.Fatalf("pre-existing %s must remain intact", peermemPath)
		}
	})
}

func TestRestoreHostLibs_ManagedLibCUDAP2PNoSpuriousWarningVsUserModified(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.AddFile("/usr/lib/x86_64-linux-gnu/.keep", "")
	extractDir := "/tmp/guest-extract"
	libImg := buildSyntheticLibCUDA(t, 1)
	h.AddFileBytes(filepath.Join(extractDir, "libcuda.so.620.73.04"), libImg, 0o755)

	// 1. Install host CUDA lib via SyncHostLibs.
	if _, err := SyncHostLibs(ctx, h, NVLibsOptions{
		HostCUDA:      true,
		ExtractedDir:  extractDir,
		DriverVersion: "620.73.04",
	}); err != nil {
		t.Fatalf("SyncHostLibs install failed: %v", err)
	}
	libPath := "/usr/lib/x86_64-linux-gnu/libcuda.so.620.73.04"

	// 2. Patch libcuda.so.620.73.04 with geforce-sriov cross-gen P2P patch.
	pRes, err := PatchLibCUDAForCrossP2P(h, libPath, "")
	if err != nil || !pRes.Changed {
		t.Fatalf("PatchLibCUDAForCrossP2P failed: res=%+v err=%v", pRes, err)
	}

	// 3. Direct RestoreHostLibs call (without pre-revert) recognizes the managed P2P patch
	//    and removes libcuda.so.620.73.04 cleanly with ZERO "changed since install" warning!
	var res NVLibsResult
	if err := RestoreHostLibs(ctx, h, &res); err != nil {
		t.Fatalf("RestoreHostLibs failed: %v", err)
	}
	if len(res.Warnings) != 0 {
		t.Fatalf("expected ZERO warnings when removing geforce-sriov P2P-patched libcuda.so, got: %v", res.Warnings)
	}
	if _, err := h.Stat(libPath); err == nil {
		t.Fatalf("expected %s removed cleanly", libPath)
	}
	if HasActiveLibCUDACrossP2PBackup(h, "") {
		t.Fatalf("expected libcuda-p2p-backup cleaned up after removing target library")
	}

	// 4. Genuine user modification MUST still be protected with the "changed since install" warning!
	if _, err := SyncHostLibs(ctx, h, NVLibsOptions{
		HostCUDA:      true,
		ExtractedDir:  extractDir,
		DriverVersion: "620.73.04",
	}); err != nil {
		t.Fatalf("SyncHostLibs reinstall failed: %v", err)
	}
	h.AddFile(libPath, "USER-MODIFIED-LIBCUDA")
	var resUser NVLibsResult
	if err := RestoreHostLibs(ctx, h, &resUser); err != nil {
		t.Fatalf("RestoreHostLibs(user-modified) failed: %v", err)
	}
	if _, err := h.Stat(libPath); err != nil {
		t.Fatalf("user-modified %s must be preserved!", libPath)
	}
	if !strings.Contains(strings.Join(resUser.Warnings, "\n"), "kept "+libPath+" (changed since install)") {
		t.Fatalf("expected 'changed since install' warning for genuinely user-modified libcuda.so, got: %v", resUser.Warnings)
	}
}
