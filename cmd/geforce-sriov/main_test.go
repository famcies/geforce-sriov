// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/status"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

type stubPatcher struct {
	patchCalls int
}

func (s *stubPatcher) PatchObject(data []byte, plan driver.PatchPlan) (*driver.PatchResult, error) {
	s.patchCalls++
	out := append([]byte(nil), data...)
	out = append(out, []byte("-patched")...)
	return &driver.PatchResult{
		Data:         out,
		PatchsetHash: "deadbeef",
	}, nil
}

func (s *stubPatcher) PatchGrCaps(data []byte) ([]byte, string, error) {
	sum := sha256.Sum256(data)
	return data, hex.EncodeToString(sum[:]), nil
}

func (s *stubPatcher) CompareText(stockKO, patchedKO []byte, sites []driver.PatchSite) error {
	return nil
}

func (s *stubPatcher) ABICheck(coreKO string, modules []string, symversPath, wantVermagic string) error {
	return nil
}

func sha256Str(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestCLIVersionHelpAndDevices(t *testing.T) {
	h := sys.NewFakeHost()
	p := newELFPatcher()

	// UX14: version / --version / -V.
	for _, flag := range []string{"version", "--version", "-V"} {
		var out, errBuf bytes.Buffer
		rc := run(context.Background(), h, p, []string{flag}, strings.NewReader(""), &out, &errBuf)
		if rc != status.ExitOK {
			t.Fatalf("%s rc=%d stderr=%s", flag, rc, errBuf.String())
		}
		if !strings.Contains(out.String(), "geforce-sriov "+version) {
			t.Errorf("%s output = %q", flag, out.String())
		}
	}

	// UX14 & 9-command default --help vs --help-all.
	var out, errBuf bytes.Buffer
	if rc := run(context.Background(), h, p, []string{"--help"}, strings.NewReader(""), &out, &errBuf); rc != status.ExitOK {
		t.Fatalf("--help rc=%d", rc)
	}
	helpOut := out.String()
	if !strings.Contains(helpOut, "--version") {
		t.Errorf("UX14: --help missing --version:\n%s", helpOut)
	}
	if !strings.Contains(helpOut, "Run 'geforce-sriov --help-all' for internal and advanced commands") {
		t.Errorf("--help missing --help-all hint:\n%s", helpOut)
	}
	for _, hidden := range []string{"  livepatch", "  retype", "  patch"} {
		if strings.Contains(helpOut, hidden) {
			t.Errorf("default --help should hide %q:\n%s", hidden, helpOut)
		}
	}
	out.Reset()
	if rc := run(context.Background(), h, p, []string{"--help-all"}, strings.NewReader(""), &out, &errBuf); rc != status.ExitOK {
		t.Fatalf("--help-all rc=%d", rc)
	}
	for _, adv := range []string{"  livepatch", "  retype", "  patch"} {
		if !strings.Contains(out.String(), adv) {
			t.Errorf("--help-all missing %q:\n%s", adv, out.String())
		}
	}

	// livepatch --help notes pci_bus_set_ops PCI helper without CONFIG_LIVEPATCH.
	out.Reset()
	if rc := run(context.Background(), h, p, []string{"livepatch", "--help"}, strings.NewReader(""), &out, &errBuf); rc != status.ExitOK {
		t.Fatalf("livepatch --help rc=%d", rc)
	}
	for _, want := range []string{"pci_bus_set_ops", "CONFIG_LIVEPATCH"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("livepatch --help missing %q:\n%s", want, out.String())
		}
	}

	// UX12 & UX13: setup --help has plain "Advanced:" header and documents --scheduler ADDRESS=default + v0.6.0 flags.
	out.Reset()
	if rc := run(context.Background(), h, p, []string{"setup", "--help"}, strings.NewReader(""), &out, &errBuf); rc != status.ExitOK {
		t.Fatalf("setup --help rc=%d", rc)
	}
	if strings.Contains(out.String(), "Advanced (geforce-sriov --help-all)") {
		t.Errorf("UX12: setup --help has stale Advanced header:\n%s", out.String())
	}
	for _, want := range []string{
		"ADDRESS=default follows the host scheduler again",
		"--ari",
		"--vf-bar1",
		"--live-migration",
		"--dc-unlocks",
		"--tensor-fp32",
		"--mig",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("setup --help missing %q:\n%s", want, out.String())
		}
	}

	// O1: status --help and report --help both document [--windows-vm ID|NAME].
	for _, cmd := range []string{"status", "report"} {
		out.Reset()
		if rc := run(context.Background(), h, p, []string{cmd, "--help"}, strings.NewReader(""), &out, &errBuf); rc != status.ExitOK {
			t.Fatalf("%s --help rc=%d", cmd, rc)
		}
		if !strings.Contains(out.String(), "[--windows-vm ID|NAME]") {
			t.Errorf("O1: %s --help missing [--windows-vm ID|NAME]:\n%s", cmd, out.String())
		}
	}

	// Default `devices` with 0 installed GPUs prints clear message + hints `--supported`.
	out.Reset()
	if rc := run(context.Background(), h, p, []string{"devices"}, strings.NewReader(""), &out, &errBuf); rc != status.ExitOK {
		t.Fatalf("devices (empty) rc=%d", rc)
	}
	if !strings.Contains(out.String(), "No NVIDIA GPUs detected") || !strings.Contains(out.String(), "devices --supported") {
		t.Errorf("devices (empty) output unexpected:\n%s", out.String())
	}

	// Default `devices` with installed GPUs prints crisp hardware table + `--gpu` hint.
	h.AddFile("/sys/bus/pci/devices/0000:01:00.0/vendor", "0x10de\n")
	h.AddFile("/sys/bus/pci/devices/0000:01:00.0/device", "0x2684\n")
	h.AddFile("/sys/bus/pci/devices/0000:01:00.0/class", "0x030000\n")
	h.AddFile("/sys/bus/pci/devices/0000:01:00.0/boot_vga", "1\n")
	h.AddSymlink("/sys/bus/pci/devices/0000:01:00.0/driver", "/sys/bus/pci/drivers/nvidia")
	h.AddFile("/etc/geforce-sriov/config", "bdfs=0000:01:00.0\n")
	out.Reset()
	if rc := run(context.Background(), h, p, []string{"devices"}, strings.NewReader(""), &out, &errBuf); rc != status.ExitOK {
		t.Fatalf("devices (installed) rc=%d", rc)
	}
	for _, want := range []string{"ADDRESS", "PCI ID", "MAX VFS", "0000:01:00.0", "10de:2684", "RTX 4090", "Ada", "yes", "nvidia", "selected", "Use --gpu <ADDRESS>", "devices --supported"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("devices (installed) output missing %q:\n%s", want, out.String())
		}
	}

	// `devices --supported` lists all 217 devices and D193 ID ranges.
	out.Reset()
	if rc := run(context.Background(), h, p, []string{"devices", "--supported"}, strings.NewReader(""), &out, &errBuf); rc != status.ExitOK {
		t.Fatalf("devices --supported rc=%d", rc)
	}
	if !strings.Contains(out.String(), "217 listed devices") || !strings.Contains(out.String(), "10de:2b00..10de:2fff") {
		t.Errorf("devices --supported output incomplete:\n%s", out.String())
	}

	// patch ada list dispatches cleanly.
	out.Reset()
	if rc := run(context.Background(), h, p, []string{"patch", "ada", "list"}, strings.NewReader(""), &out, &errBuf); rc != status.ExitOK {
		t.Fatalf("patch ada list rc=%d stderr=%s", rc, errBuf.String())
	}
	if !strings.Contains(out.String(), "config-accept:") {
		t.Errorf("patch ada list missing config-accept:\n%s", out.String())
	}
}

func TestBootHealGuard(t *testing.T) {
	setupHost := func(kver string) *sys.FakeHost {
		h := sys.NewFakeHost()
		h.Kernel = kver
		h.AddFile("/etc/geforce-sriov/config", "bdfs=0000:03:00.0\nvfs=4\n")
		h.AddFile("/sys/bus/pci/devices/0000:03:00.0/vendor", "0x10de\n")
		h.AddFile("/sys/bus/pci/devices/0000:03:00.0/device", "0x2684\n")
		h.AddFile("/sys/bus/pci/devices/0000:03:00.0/class", "0x030000\n")
		h.AddFile("/sys/bus/pci/devices/0000:03:00.0/boot_vga", "0\n")

		rec := config.BuildRecord{
			Kernel:        kver,
			DriverVersion: "620.70.04",
			ModuleSHA256:  sha256Str("expected-patched-ko"),
		}
		h.AddFileBytes(config.DriverBuildPath, config.FormatBuildRecord(rec), 0o644)
		h.AddFileBytes(config.DriverBuildPathForKernel(kver), config.FormatBuildRecord(rec), 0o644)
		return h
	}

	t.Run("fast-path-matching-sha", func(t *testing.T) {
		h := setupHost("7.0.14-16-pve")
		h.AddFile("/lib/modules/7.0.14-16-pve/updates/dkms/nvidia.ko", "expected-patched-ko")
		cfg, _ := loadConfigOptional(h, "")
		sp := &stubPatcher{}
		var out, errBuf bytes.Buffer
		rebuilt, err := bootHealIfNeeded(context.Background(), h, cfg, sp, &out, &errBuf)
		if err != nil || rebuilt || sp.patchCalls != 0 {
			t.Fatalf("expected no-op fast path, got rebuilt=%t err=%v calls=%d", rebuilt, err, sp.patchCalls)
		}
	})

	t.Run("missing-headers-logs-exact-package", func(t *testing.T) {
		h := setupHost("7.0.14-16-pve")
		// Module overwritten by dkms autoinstall, but kernel headers missing.
		h.AddFile("/lib/modules/7.0.14-16-pve/updates/dkms/nvidia.ko", "stock-overwritten")
		cfg, _ := loadConfigOptional(h, "")
		sp := &stubPatcher{}
		var out, errBuf bytes.Buffer
		rebuilt, err := bootHealIfNeeded(context.Background(), h, cfg, sp, &out, &errBuf)
		if err != nil || rebuilt {
			t.Fatalf("expected clean skip without error, got rebuilt=%t err=%v", rebuilt, err)
		}
		if !strings.Contains(errBuf.String(), "pve-headers-7.0.14-16-pve") {
			t.Errorf("expected exact header package name in log, got %q", errBuf.String())
		}
	})

	t.Run("auto-rebuilds-before-modprobe-nvidia", func(t *testing.T) {
		h := setupHost("7.0.14-16-pve")
		// Simulate dkms autoinstall overwriting nvidia.ko with stock.
		h.AddFile("/lib/modules/7.0.14-16-pve/updates/dkms/nvidia.ko", "stock-overwritten")
		h.AddFile("/lib/modules/7.0.14-16-pve/build/Makefile", "all:\n")
		h.AddFile("/usr/src/nvidia-620.70.04/Makefile", "modules:\n")
		h.AddFile("/usr/src/nvidia-620.70.04/Kbuild", "obj-m := nvidia.o\n")
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv-kernel.o_binary", "fake-elf-object")
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv.c", fakeMainNVC)
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv-pci.c", fakeMainNVPciC)
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia/os-interface.c", fakeMainOSInterfaceC)
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia-vgpu-vfio/nvidia-vgpu-vfio.c", fakeMainVGPUVFIOC)
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia-vgpu-vfio/vgpu-vfio-pci-core.c", fakeMainVGPUVFIOPciCoreC)
		h.AddFile("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so.620.70.04", "stock-plugin")
		h.AddFile("/proc/modules", "")

		var order []string
		h.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
			if name == "make" {
				order = append(order, "make")
				h.AddFile(filepath.Join(dir, "nvidia.ko"), "newly-rebuilt-patched-ko")
				h.AddFile(filepath.Join(dir, "nvidia-vgpu-vfio.ko"), "newly-rebuilt-patched-vfio-ko")
				return sys.ExecResult{ExitCode: 0}, nil
			}
			order = append(order, name+" "+strings.Join(args, " "))
			if name == "modinfo" {
				return sys.ExecResult{Stdout: "NVIDIA\n"}, nil
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}

		// Invoke via `livepatch --load-driver` to verify rebuild runs BEFORE `modprobe nvidia`.
		h.AddFile("/etc/modprobe.d/geforce-sriov-nvidia.conf", driver.NvidiaCPUModprobeLine)
		h.AddFile("/sys/module/geforce_sriov/refcnt", "0\n")
		h.AddFile("/sys/module/geforce_sriov/parameters/bdfs", "0000:03:00.0\n")
		h.AddFile("/sys/module/geforce_sriov/parameters/vfs", "4\n")
		h.AddFile("/sys/module/geforce_sriov/parameters/ari", "Y\n")
		h.AddFile("/sys/module/geforce_sriov/parameters/msix", "Y\n")
		h.AddFile("/sys/module/geforce_sriov/parameters/blackwell_bdfs", "\n")
		h.AddFile("/sys/module/geforce_sriov/parameters/pf_vfs", "\n")

		sp := &stubPatcher{}
		var out, errBuf bytes.Buffer
		rc := run(context.Background(), h, sp, []string{"livepatch", "--load-driver"}, strings.NewReader(""), &out, &errBuf)
		if rc != status.ExitOK {
			t.Fatalf("livepatch --load-driver rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
		}
		if sp.patchCalls != 1 {
			t.Fatalf("expected bootHeal to rebuild via PatchObject once, got %d", sp.patchCalls)
		}
		if len(h.NotifyStates) == 0 || !strings.HasPrefix(h.NotifyStates[0], "EXTEND_TIMEOUT_USEC=") {
			t.Errorf("expected EXTEND_TIMEOUT_USEC systemd notification, got %v", h.NotifyStates)
		}

		// Verify `make` ran BEFORE `modprobe nvidia`.
		makeIdx, modprobeIdx := -1, -1
		for i, c := range order {
			if c == "make" && makeIdx < 0 {
				makeIdx = i
			}
			if c == "modprobe nvidia" && modprobeIdx < 0 {
				modprobeIdx = i
			}
		}
		if makeIdx < 0 || modprobeIdx < 0 || makeIdx > modprobeIdx {
			t.Errorf("expected kbuild make before modprobe nvidia; order=%v", order)
		}

		gotKO, err := h.ReadFile("/lib/modules/7.0.14-16-pve/updates/dkms/nvidia.ko")
		if err != nil || string(gotKO) != "newly-rebuilt-patched-ko" {
			t.Errorf("expected rebuilt nvidia.ko installed, got %q err=%v", string(gotKO), err)
		}
	})

	t.Run("activate_before_daemons_boot_heals_before_modprobe", func(t *testing.T) {
		h := setupHost("7.0.14-16-pve")
		h.AddFile("/lib/modules/7.0.14-16-pve/updates/dkms/nvidia.ko", "stock-overwritten")
		h.AddFile("/lib/modules/7.0.14-16-pve/build/Makefile", "all:\n")
		h.AddFile("/usr/src/nvidia-620.70.04/Makefile", "modules:\n")
		h.AddFile("/usr/src/nvidia-620.70.04/Kbuild", "obj-m := nvidia.o\n")
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv-kernel.o_binary", "fake-elf-object")
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv.c", fakeMainNVC)
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv-pci.c", fakeMainNVPciC)
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia/os-interface.c", fakeMainOSInterfaceC)
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia-vgpu-vfio/nvidia-vgpu-vfio.c", fakeMainVGPUVFIOC)
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia-vgpu-vfio/vgpu-vfio-pci-core.c", fakeMainVGPUVFIOPciCoreC)
		h.AddFile("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so.620.70.04", "stock-plugin")
		h.AddFile("/proc/modules", "")
		h.AddFile("/etc/modprobe.d/geforce-sriov-nvidia.conf", driver.NvidiaCPUModprobeLine)
		h.AddFile("/usr/lib/nvidia/sriov-manage", "#!/bin/sh\n")
		h.AddFile(config.StockVGPUConfigXML, `<?xml version="1.0" encoding="utf-8"?>
<vgpuconfig>
  <vgpuType id="943" name="NVIDIA RTX6000Ada-4Q"><profileSize>0x100000000</profileSize><framebuffer>0xec000000</framebuffer><fbReservation>0x14000000</fbReservation></vgpuType>
  <pgpu fractionalMultiVgpu="1" hostVgpuMode="sriov">
    <devId vendorId="0x10de" deviceId="0x26b1" subsystemVendorId="0x10de" subsystemId="0x0"/>
    <supportedVgpu vgpuId="943"><maxVgpus>12</maxVgpus></supportedVgpu>
  </pgpu>
</vgpuconfig>`)
		h.AddFile("/sys/bus/pci/devices/0000:03:00.0/sriov_totalvfs", "4\n")
		h.AddFile("/sys/bus/pci/devices/0000:03:00.0/sriov_numvfs", "0\n")
		h.AddFile("/sys/bus/pci/devices/0000:03:00.0/driver_override", "\n")
		h.AddFile("/sys/bus/pci/drivers/nvidia/bind", "")
		h.AddFile("/sys/bus/pci/drivers/nvidia/unbind", "")
		h.WriteHook = func(resolvedPath string, data []byte) error {
			val := strings.TrimSpace(string(data))
			if strings.HasPrefix(resolvedPath, "/sys/bus/pci/drivers/") && strings.HasSuffix(resolvedPath, "/unbind") {
				if real, err := h.Realpath("/sys/bus/pci/devices/" + val); err == nil {
					_ = h.Remove(filepath.Join(real, "driver"))
				}
				return nil
			}
			if strings.HasPrefix(resolvedPath, "/sys/bus/pci/drivers/") && strings.HasSuffix(resolvedPath, "/bind") {
				drv := filepath.Base(filepath.Dir(resolvedPath))
				if real, err := h.Realpath("/sys/bus/pci/devices/" + val); err == nil {
					h.AddSymlink(filepath.Join(real, "driver"), "/sys/bus/pci/drivers/"+drv)
				}
				return nil
			}
			if resolvedPath == "/sys/bus/pci/drivers_probe" {
				if real, err := h.Realpath("/sys/bus/pci/devices/" + val); err == nil {
					if ov, err := sys.ReadTrimmed(h, filepath.Join(real, "driver_override")); err == nil && ov != "" {
						h.AddSymlink(filepath.Join(real, "driver"), "/sys/bus/pci/drivers/"+ov)
					}
				}
				return nil
			}
			if strings.HasSuffix(resolvedPath, "/sriov_numvfs") && val == "4" {
				for i, vf := range []string{"0000:03:00.4", "0000:03:00.5", "0000:03:00.6", "0000:03:00.7"} {
					h.AddFile("/sys/bus/pci/devices/"+vf+"/vendor", "0x10de\n")
					h.AddFile("/sys/bus/pci/devices/"+vf+"/device", "0x2684\n")
					h.AddFile("/sys/bus/pci/devices/"+vf+"/driver_override", "\n")
					h.AddSymlink("/sys/bus/pci/devices/"+vf+"/physfn", "/sys/bus/pci/devices/0000:03:00.0")
					h.AddSymlink("/sys/bus/pci/devices/0000:03:00.0/virtfn"+string(rune('0'+i)), "/sys/bus/pci/devices/"+vf)
				}
			}
			return nil
		}
		h.AddFile("/sys/module/geforce_sriov/refcnt", "0\n")
		h.AddFile("/sys/module/geforce_sriov/parameters/bdfs", "0000:03:00.0\n")
		h.AddFile("/sys/module/geforce_sriov/parameters/vfs", "4\n")
		h.AddFile("/sys/module/geforce_sriov/parameters/ari", "Y\n")
		h.AddFile("/sys/module/geforce_sriov/parameters/msix", "Y\n")
		h.AddFile("/sys/module/geforce_sriov/parameters/blackwell_bdfs", "\n")
		h.AddFile("/sys/module/geforce_sriov/parameters/pf_vfs", "\n")

		var order []string
		h.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
			if name == "make" {
				order = append(order, "make")
				h.AddFile(filepath.Join(dir, "nvidia.ko"), "newly-rebuilt-patched-ko")
				h.AddFile(filepath.Join(dir, "nvidia-vgpu-vfio.ko"), "newly-rebuilt-patched-vfio-ko")
				return sys.ExecResult{ExitCode: 0}, nil
			}
			order = append(order, name+" "+strings.Join(args, " "))
			switch name {
			case "modinfo":
				return sys.ExecResult{Stdout: "NVIDIA\n"}, nil
			case "nvidia-smi":
				return sys.ExecResult{Stdout: "00000000:03:00.0, 24576\n"}, nil
			case "modprobe":
				if len(args) > 0 {
					h.AddFile("/sys/module/"+args[0]+"/refcnt", "0\n")
					if args[0] == "pci-pf-stub" {
						h.AddFile("/sys/bus/pci/drivers/pci-pf-stub/bind", "")
						h.AddFile("/sys/bus/pci/drivers/pci-pf-stub/unbind", "")
					}
					if args[0] == "nvidia" {
						h.AddSymlink("/sys/bus/pci/devices/0000:03:00.0/driver", "/sys/bus/pci/drivers/nvidia")
					}
				}
			case "/usr/lib/nvidia/sriov-manage":
				h.AddFile("/sys/bus/pci/devices/0000:03:00.0/sriov_numvfs", "4\n")
				for i, vf := range []string{"0000:03:00.4", "0000:03:00.5", "0000:03:00.6", "0000:03:00.7"} {
					h.AddFile("/sys/bus/pci/devices/"+vf+"/vendor", "0x10de\n")
					h.AddFile("/sys/bus/pci/devices/"+vf+"/device", "0x2684\n")
					h.AddSymlink("/sys/bus/pci/devices/"+vf+"/physfn", "/sys/bus/pci/devices/0000:03:00.0")
					h.AddSymlink("/sys/bus/pci/devices/"+vf+"/driver", "/sys/bus/pci/drivers/nvidia")
					h.AddSymlink("/sys/bus/pci/devices/0000:03:00.0/virtfn"+string(rune('0'+i)), "/sys/bus/pci/devices/"+vf)
				}
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}

		sp := &stubPatcher{}
		var out, errBuf bytes.Buffer
		rc := run(context.Background(), h, sp, []string{"activate", "--before-daemons"}, strings.NewReader(""), &out, &errBuf)
		if rc != status.ExitOK {
			t.Fatalf("activate --before-daemons rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
		}
		if sp.patchCalls != 1 {
			t.Fatalf("expected bootHeal to rebuild via PatchObject once during activate --before-daemons, got %d", sp.patchCalls)
		}
		makeIdx, modprobeIdx := -1, -1
		for i, c := range order {
			if c == "make" && makeIdx < 0 {
				makeIdx = i
			}
			if c == "modprobe nvidia" && modprobeIdx < 0 {
				modprobeIdx = i
			}
		}
		if makeIdx < 0 || modprobeIdx < 0 || makeIdx > modprobeIdx {
			t.Errorf("expected kbuild make before modprobe nvidia in activate --before-daemons; order=%v", order)
		}
	})
}

func TestRebuildCommandAndLockBusy(t *testing.T) {
	h := sys.NewFakeHost()
	h.Kernel = "6.8.12-test"
	h.Locks[h.RootPath("run", "geforce-sriov", "lock")] = true

	var out, errBuf bytes.Buffer
	rc := run(context.Background(), h, &stubPatcher{}, []string{"rebuild"}, strings.NewReader(""), &out, &errBuf)
	if rc != status.ExitBusy {
		t.Fatalf("expected ExitBusy (4) when lock held, got %d (stderr=%s)", rc, errBuf.String())
	}
	_ = devices.Version
}

const fakeMainOSInterfaceC = `void NV_API_CALL os_free_mem(void *address)
{
    NvU64 size;

    NV_MEM_TRACKING_RETRIEVE_SIZE(address, size);

    if (size & VMALLOC_ALLOCATION_SIZE_FLAG)
    {
        size &= ~VMALLOC_ALLOCATION_SIZE_FLAG;
        nv_vfree(address, size);
    }
    else
        NV_KFREE(address, size);
}


`

const fakeMainVGPUVFIOC = `#if defined(NV_VGPU_KVM_BUILD)
NvBool is_driver_vm;

#define IS_NV_VFIO_DEVICE_STATE_MIGRATION_STOPNCOPY(state)                  \
            ((state == NV_VFIO_DEVICE_STATE_MIGRATION_STOPNCOPY_ACTIVE) ||  \
             (state == NV_VFIO_DEVICE_STATE_MIGRATION_STOPNCOPY_WARM))

int nv_vgpu_vfio_create(vgpu_dev_t *vgpu_dev, struct pci_dev *pdev, NvU32 vgpu_type_id)
{
    vgpu_dev->phys_mappings.bar1_vma = NULL;
    vgpu_dev->gpu_instance_id = gpu_instance_id;
    vgpu_dev->placement_id = placement_id;

    INIT_LIST_HEAD(&vgpu_dev->next);
    INIT_LIST_HEAD(&vgpu_dev->file_private_list);
    init_waitqueue_head(&vgpu_dev->wait_queue);
    return 0;
}
#endif
`

const fakeMainVGPUVFIOPciCoreC = `int nv_vfio_pci_get_device_state(struct vfio_device *core_vdev,
                             enum vfio_device_mig_state *curr_state)
{
    vgpu_dev_t *vgpu_dev = nv_vfio_pci_get_vgpu(core_vdev);
    if (!vgpu_dev)
        return -EINVAL;

    *curr_state = vgpu_dev->migration_info.vfio_device_state;

    return 0;
}
`

const fakeMainNVC = "" +
	"\n" +
	"static irqreturn_t   nvidia_isr_common_bh   (void *);\n" +
	"static void          nvidia_isr_bh_unlocked (void *);\n" +
	"static int           nvidia_ctl_open        (struct inode *, struct file *);\n" +
	"static int           nvidia_ctl_close       (struct inode *, struct file *);\n" +
	"\n" +
	"static void __exit nvidia_exit_module(void)\n" +
	"{\n" +
	"\n" +
	"    nv_drivers_exit();\n" +
	"\n" +
	"    nv_module_exit(sp);\n" +
	"\n" +
	"    nv_caps_imex_exit();\n" +
	"}\n" +
	"\n" +
	"int\n" +
	"nvidia_ioctl(\n" +
	"    struct inode *inode,\n" +
	"    struct file *file,\n" +
	"    unsigned int cmd,\n" +
	"    unsigned long i_arg)\n" +
	"{\n" +
	"        goto done;\n" +
	"    }\n" +
	"\n" +
	"    switch (arg_cmd)\n" +
	"    {\n" +
	"        case NV_ESC_QUERY_DEVICE_INTR:\n" +
	"        case NV_ESC_CHECK_VERSION_STR:\n" +
	"        {\n" +
	"            NV_CTL_DEVICE_ONLY(nv);\n" +
	"\n" +
	"            rmStatus = rm_perform_version_check(sp, arg_copy, arg_size);\n" +
	"            status = ((rmStatus == NV_OK) ? 0 : -EINVAL);\n" +
	"            break;\n" +
	"        }\n" +
	"        default:\n" +
	"            rmStatus = rm_ioctl(sp, nv, &nvlfp->nvfp, arg_cmd, arg_copy, arg_size);\n" +
	"            status = ((rmStatus == NV_OK) ? 0 : -EINVAL);\n" +
	"            break;\n" +
	"    }\n" +
	"\n" +
	"    return ret;\n" +
	"}\n" +
	"\n" +
	"static irqreturn_t\n" +
	"nvidia_isr_common_bh(\n" +
	"    void *data\n" +
	")\n" +
	"{\n" +
	"    else\n" +
	"    {\n" +
	"        rm_isr_bh(sp, nv);\n" +
	"    }\n" +
	"\n" +
	"    return IRQ_HANDLED;\n" +
	"}\n" +
	"\n" +
	"static void nvidia_rc_timer_callback(void)\n" +
	"{\n" +
	"\n" +
	"    if (rm_run_rc_callback(sp, nv) == NV_OK)\n" +
	"    {\n" +
	"        // set another timeout 1 sec in the future:\n" +
	"        mod_timer(&nvl->rc_timer.kernel_timer, jiffies + HZ);\n" +
	"    }\n" +
	"}\n" +
	"\n" +
	"static NV_STATUS\n" +
	"nvidia_suspend(\n" +
	"    struct device *dev,\n" +
	"    nv_pm_action_t pm_action,\n" +
	"    NvBool is_procfs_suspend\n" +
	")\n" +
	"{\n" +
	"    return NV_OK;\n" +
	"}\n" +
	"\n" +
	"static NV_STATUS\n" +
	"nvidia_resume(\n" +
	"    struct device *dev,\n" +
	"    nv_pm_action_t pm_action\n" +
	")\n" +
	"{\n" +
	"    return NV_OK;\n" +
	"}\n" +
	"\n" +
	"int nv_pmops_runtime_suspend(\n" +
	"    struct device *dev\n" +
	")\n" +
	"{\n" +
	"    int err = 0;\n" +
	"    return err;\n" +
	"}\n" +
	"\n" +
	"int nv_pmops_runtime_resume(\n" +
	"    struct device *dev\n" +
	")\n" +
	"{\n" +
	"    int err = 0;\n" +
	"    return err;\n" +
	"}\n"

const fakeMainNVPciC = "" +
	"static void\n" +
	"nv_pci_shutdown(struct pci_dev *pci_dev)\n" +
	"{\n" +
	"    nv_linux_state_t *nvl = pci_get_drvdata(pci_dev);\n" +
	"    if (!nvl || (nvl->pci_dev != pci_dev))\n" +
	"        return;\n" +
	"}\n"

func TestRebuildAllAndMissingKernelList(t *testing.T) {
	h := sys.NewFakeHost()
	h.Kernel = "7.0.14-16-pve"
	h.AddFile("/etc/geforce-sriov/config", "bdfs=0000:03:00.0\nvfs=4\n")
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/vendor", "0x10de\n")
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/device", "0x2684\n")
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/class", "0x030000\n")
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/boot_vga", "0\n")
	h.AddFile("/usr/src/nvidia-620.70.04/Makefile", "modules:\n")
	h.AddFile("/usr/src/nvidia-620.70.04/Kbuild", "obj-m := nvidia.o\n")
	h.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv-kernel.o_binary", "fake-elf")
	h.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv.c", fakeMainNVC)
	h.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv-pci.c", fakeMainNVPciC)
	h.AddFile("/usr/src/nvidia-620.70.04/nvidia/os-interface.c", fakeMainOSInterfaceC)
	h.AddFile("/usr/src/nvidia-620.70.04/nvidia-vgpu-vfio/nvidia-vgpu-vfio.c", fakeMainVGPUVFIOC)
	h.AddFile("/usr/src/nvidia-620.70.04/nvidia-vgpu-vfio/vgpu-vfio-pci-core.c", fakeMainVGPUVFIOPciCoreC)
	h.AddFile("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so.620.70.04", "stock-plugin")
	h.AddFile("/proc/modules", "")

	// Three installed kernels under /lib/modules:
	// 1. 7.0.14-16-pve: headers ok, already built and matching build record -> skipped unless --force
	// 2. 7.0.15-1-pve: headers ok, missing nvidia.ko -> rebuilt
	// 3. 7.0.16-1-pve: no headers -> skipped with [skip]
	h.AddFile("/lib/modules/7.0.14-16-pve/build/Makefile", "all:\n")
	h.AddFile("/lib/modules/7.0.14-16-pve/updates/dkms/nvidia.ko", "already-built-ko")
	h.AddFile("/lib/modules/7.0.14-16-pve/updates/dkms/nvidia-vgpu-vfio.ko", "already-built-vfio-ko")
	rec14 := config.BuildRecord{
		Kernel:              "7.0.14-16-pve",
		DriverVersion:       "620.70.04",
		ModuleSHA256:        sha256Str("already-built-ko"),
		AdaPlacement:        true,
		AdaSlot:             true,
		VFCount:             false,
		VFCountCfg:          true,
		LiveMigration:       true,
		DCUnlocks:           true,
		HetShortfall:        true,
		OpenCScheduler:      false,
		GrCaps:              true,
		SourcePatchesSHA256: driver.ComputeSourcePatchesHash(config.Default(), "620.70.04", "", nil),
		P2P:                 config.P2POn,
		TypeTableRows:       driver.TypeTableRowsForMajor(620),
	}
	h.AddFileBytes(config.DriverBuildPath, config.FormatBuildRecord(rec14), 0o644)
	h.AddFileBytes(config.DriverBuildPathForKernel("7.0.14-16-pve"), config.FormatBuildRecord(rec14), 0o644)

	h.AddFile("/lib/modules/7.0.15-1-pve/build/Makefile", "all:\n")
	h.AddFile("/lib/modules/7.0.16-1-pve/modules.dep", "")

	h.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
		if name == "make" {
			h.AddFile(filepath.Join(dir, "nvidia.ko"), "fresh-built-ko")
			h.AddFile(filepath.Join(dir, "nvidia-vgpu-vfio.ko"), "fresh-built-vfio-ko")
			return sys.ExecResult{ExitCode: 0}, nil
		}
		if name == "modinfo" {
			return sys.ExecResult{Stdout: "NVIDIA\n"}, nil
		}
		return sys.ExecResult{ExitCode: 0}, nil
	}

	// 1. `rebuild --all` skips 7.0.14 (up to date), rebuilds 7.0.15, skips 7.0.16 (no headers).
	sp := &stubPatcher{}
	var out, errBuf bytes.Buffer
	rc := run(context.Background(), h, sp, []string{"rebuild", "--all"}, strings.NewReader(""), &out, &errBuf)
	if rc != status.ExitOK {
		t.Fatalf("rebuild --all rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
	}
	if sp.patchCalls != 1 {
		t.Fatalf("expected exactly 1 rebuild call (7.0.15), got %d", sp.patchCalls)
	}
	for _, want := range []string{
		"[ok]     7.0.14-16-pve (NVIDIA 620.70.04 already up to date)",
		"[rebuilt] 7.0.15-1-pve",
		"[skip]   7.0.16-1-pve (no headers)",
		"Summary: 1 rebuilt, 1 up to date, 0 failed",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("rebuild --all output missing %q:\n%s", want, out.String())
		}
	}

	// 2. `rebuild --all --force` rebuilds BOTH kernels with headers.
	sp2 := &stubPatcher{}
	out.Reset()
	errBuf.Reset()
	rc = run(context.Background(), h, sp2, []string{"rebuild", "--all", "--force"}, strings.NewReader(""), &out, &errBuf)
	if rc != status.ExitOK || sp2.patchCalls != 2 {
		t.Fatalf("rebuild --all --force expected 2 rebuilds and ExitOK, got rc=%d calls=%d stderr=%s", rc, sp2.patchCalls, errBuf.String())
	}

	// 3. `rebuild --kernel <missing>` lists installed kernels with [headers ok] / [no headers].
	out.Reset()
	errBuf.Reset()
	rc = run(context.Background(), h, &stubPatcher{}, []string{"rebuild", "--kernel", "9.9.9-missing"}, strings.NewReader(""), &out, &errBuf)
	if rc == status.ExitOK {
		t.Fatalf("expected non-zero exit for missing kernel")
	}
	for _, want := range []string{"7.0.14-16-pve [headers ok]", "7.0.15-1-pve [headers ok]", "7.0.16-1-pve [no headers]"} {
		if !strings.Contains(errBuf.String(), want) {
			t.Errorf("rebuild --kernel missing error should list %q:\n%s", want, errBuf.String())
		}
	}
}

func TestCLIAliasSymlinkInvocation(t *testing.T) {
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "geforce-sriov")
	buildCmd := exec.Command("go", "build", "-o", binPath, ".")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, string(out))
	}

	for _, alias := range []string{"gs", "gsriov"} {
		linkPath := filepath.Join(tmp, alias)
		if err := os.Symlink("geforce-sriov", linkPath); err != nil {
			t.Fatalf("symlink %s: %v", alias, err)
		}

		verOut, err := exec.Command(linkPath, "--version").CombinedOutput()
		if err != nil {
			t.Fatalf("%s --version failed: %v\n%s", alias, err, string(verOut))
		}
		if !strings.Contains(string(verOut), "geforce-sriov "+version) {
			t.Errorf("%s --version output = %q", alias, string(verOut))
		}

		helpOut, err := exec.Command(linkPath, "--help").CombinedOutput()
		if err != nil {
			t.Fatalf("%s --help failed: %v\n%s", alias, err, string(helpOut))
		}
		if !strings.Contains(string(helpOut), "Usage: geforce-sriov <command> [options]") {
			t.Errorf("%s --help missing usage:\n%s", alias, string(helpOut))
		}

		devOut, err := exec.Command(linkPath, "devices", "--supported").CombinedOutput()
		if err != nil {
			t.Fatalf("%s devices --supported failed: %v\n%s", alias, err, string(devOut))
		}
		if !strings.Contains(string(devOut), "217 listed devices") {
			t.Errorf("%s devices --supported incomplete:\n%s", alias, string(devOut))
		}
	}
}

func TestInstallCLIAliasesScript(t *testing.T) {
	scriptPath, err := filepath.Abs(filepath.Join("..", "..", "scripts", "install-cli-aliases.sh"))
	if err != nil {
		t.Fatalf("resolve script path: %v", err)
	}

	runScript := func(t *testing.T, extraEnv []string, args ...string) string {
		t.Helper()
		cmd := exec.Command("sh", append([]string{scriptPath}, args...)...)
		overrideKeys := make(map[string]bool, len(extraEnv))
		for _, kv := range extraEnv {
			if k, _, ok := strings.Cut(kv, "="); ok {
				overrideKeys[k] = true
			}
		}
		var env []string
		for _, kv := range os.Environ() {
			if k, _, ok := strings.Cut(kv, "="); ok && overrideKeys[k] {
				continue
			}
			env = append(env, kv)
		}
		cmd.Env = append(env, extraEnv...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("install-cli-aliases.sh %v failed: %v\n%s", args, err, string(out))
		}
		return string(out)
	}

	makeCleanTools := func(t *testing.T, dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, tool := range []string{"mkdir", "ln", "rm", "readlink", "basename"} {
			if p, err := exec.LookPath(tool); err == nil {
				_ = os.Symlink(p, filepath.Join(dir, tool))
			}
		}
	}

	assertSymlinkTarget := func(t *testing.T, path, wantTarget string) {
		t.Helper()
		got, err := os.Readlink(path)
		if err != nil {
			t.Fatalf("expected symlink at %s: %v", path, err)
		}
		if got != wantTarget {
			t.Errorf("symlink %s -> %q, want %q", path, got, wantTarget)
		}
	}

	assertNotExists := func(t *testing.T, path string) {
		t.Helper()
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("expected %s not to exist, got err=%v", path, err)
		}
	}

	t.Run("clean_live_host_installs_gs_and_gsriov_and_uninstalls_both", func(t *testing.T) {
		tmp := t.TempDir()
		binDir := filepath.Join(tmp, "usr", "local", "bin")
		sysUsrBin := filepath.Join(tmp, "sys", "usr", "bin")
		sysBin := filepath.Join(tmp, "sys", "bin")
		cleanTools := filepath.Join(tmp, "tools")
		for _, d := range []string{binDir, sysUsrBin, sysBin} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		makeCleanTools(t, cleanTools)
		if err := os.WriteFile(filepath.Join(binDir, "geforce-sriov"), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		env := []string{
			"GEFORCE_SRIOV_ALIAS_SYSDIRS=" + sysUsrBin + ":" + sysBin,
			"PATH=" + binDir + ":" + sysUsrBin + ":" + sysBin + ":" + cleanTools,
		}

		out := runScript(t, env, "install", "", binDir)
		if strings.TrimSpace(out) != "" {
			t.Errorf("unexpected notice on clean host: %q", out)
		}
		assertSymlinkTarget(t, filepath.Join(binDir, "gs"), "geforce-sriov")
		assertSymlinkTarget(t, filepath.Join(binDir, "gsriov"), "geforce-sriov")

		// Idempotent second install succeeds without spurious collision warning.
		out = runScript(t, env, "install", "", binDir)
		if strings.TrimSpace(out) != "" {
			t.Errorf("unexpected notice on idempotent reinstall: %q", out)
		}
		assertSymlinkTarget(t, filepath.Join(binDir, "gs"), "geforce-sriov")
		assertSymlinkTarget(t, filepath.Join(binDir, "gsriov"), "geforce-sriov")

		// Uninstall removes both symlinks cleanly.
		runScript(t, env, "uninstall", "", binDir)
		assertNotExists(t, filepath.Join(binDir, "gs"))
		assertNotExists(t, filepath.Join(binDir, "gsriov"))
	})

	t.Run("live_host_with_ghostscript_skips_gs_and_installs_gsriov", func(t *testing.T) {
		tmp := t.TempDir()
		binDir := filepath.Join(tmp, "usr", "local", "bin")
		sysUsrBin := filepath.Join(tmp, "sys", "usr", "bin")
		sysBin := filepath.Join(tmp, "sys", "bin")
		cleanTools := filepath.Join(tmp, "tools")
		for _, d := range []string{binDir, sysUsrBin, sysBin} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		makeCleanTools(t, cleanTools)
		ghostscriptPath := filepath.Join(sysUsrBin, "gs")
		if err := os.WriteFile(ghostscriptPath, []byte("#!/bin/sh\necho Ghostscript\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		env := []string{
			"GEFORCE_SRIOV_ALIAS_SYSDIRS=" + sysUsrBin + ":" + sysBin,
			"PATH=" + binDir + ":" + sysUsrBin + ":" + sysBin + ":" + cleanTools,
		}
		out := runScript(t, env, "install", "", binDir)
		if !strings.Contains(out, "Ghostscript") || !strings.Contains(out, "gsriov") {
			t.Errorf("expected clear Ghostscript + gsriov notice, got: %q", out)
		}
		assertNotExists(t, filepath.Join(binDir, "gs"))
		assertSymlinkTarget(t, filepath.Join(binDir, "gsriov"), "geforce-sriov")

		// Ghostscript binary itself must remain untouched.
		got, err := os.ReadFile(ghostscriptPath)
		if err != nil || !strings.Contains(string(got), "Ghostscript") {
			t.Errorf("Ghostscript binary altered or missing: %q err=%v", string(got), err)
		}
	})

	t.Run("live_host_with_foreign_gs_on_path_skips_gs_and_installs_gsriov", func(t *testing.T) {
		tmp := t.TempDir()
		binDir := filepath.Join(tmp, "usr", "local", "bin")
		sysUsrBin := filepath.Join(tmp, "sys", "usr", "bin")
		otherBin := filepath.Join(tmp, "opt", "other", "bin")
		cleanTools := filepath.Join(tmp, "tools")
		for _, d := range []string{binDir, sysUsrBin, otherBin} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		makeCleanTools(t, cleanTools)
		if err := os.WriteFile(filepath.Join(otherBin, "gs"), []byte("#!/bin/sh\necho other-gs\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		env := []string{
			"GEFORCE_SRIOV_ALIAS_SYSDIRS=" + sysUsrBin,
			"PATH=" + binDir + ":" + otherBin + ":" + cleanTools,
		}
		out := runScript(t, env, "install", "", binDir)
		if !strings.Contains(out, filepath.Join(otherBin, "gs")) || !strings.Contains(out, "gsriov") {
			t.Errorf("expected notice naming foreign PATH gs and gsriov, got: %q", out)
		}
		assertNotExists(t, filepath.Join(binDir, "gs"))
		assertSymlinkTarget(t, filepath.Join(binDir, "gsriov"), "geforce-sriov")
	})

	t.Run("foreign_gs_at_target_never_overwritten_or_deleted_by_uninstall", func(t *testing.T) {
		tmp := t.TempDir()
		binDir := filepath.Join(tmp, "usr", "local", "bin")
		sysUsrBin := filepath.Join(tmp, "sys", "usr", "bin")
		cleanTools := filepath.Join(tmp, "tools")
		for _, d := range []string{binDir, sysUsrBin} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		makeCleanTools(t, cleanTools)

		foreignGS := filepath.Join(binDir, "gs")
		if err := os.WriteFile(foreignGS, []byte("#!/bin/sh\necho foreign-gs\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		env := []string{
			"GEFORCE_SRIOV_ALIAS_SYSDIRS=" + sysUsrBin,
			"PATH=" + binDir + ":" + cleanTools,
		}
		out := runScript(t, env, "install", "", binDir)
		if !strings.Contains(out, "gsriov") {
			t.Errorf("expected notice mentioning gsriov, got: %q", out)
		}
		assertSymlinkTarget(t, filepath.Join(binDir, "gsriov"), "geforce-sriov")

		// Uninstall removes gsriov but NEVER touches the foreign gs binary.
		runScript(t, env, "uninstall", "", binDir)
		assertNotExists(t, filepath.Join(binDir, "gsriov"))
		got, err := os.ReadFile(foreignGS)
		if err != nil || !strings.Contains(string(got), "foreign-gs") {
			t.Fatalf("foreign gs file must never be removed or altered: %q err=%v", string(got), err)
		}

		// Also verify a foreign symlink gs -> ghostscript is never deleted by uninstall.
		if err := os.Remove(foreignGS); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/usr/bin/ghostscript", foreignGS); err != nil {
			t.Fatal(err)
		}
		runScript(t, env, "uninstall", "", binDir)
		assertSymlinkTarget(t, foreignGS, "/usr/bin/ghostscript")
	})

	t.Run("staged_destdir_is_deterministic_and_ignores_host_ghostscript", func(t *testing.T) {
		tmp := t.TempDir()
		stage := filepath.Join(tmp, "stage")
		hostSysBin := filepath.Join(tmp, "host-usr-bin")
		cleanTools := filepath.Join(tmp, "tools")
		if err := os.MkdirAll(hostSysBin, 0o755); err != nil {
			t.Fatal(err)
		}
		makeCleanTools(t, cleanTools)
		// Put a fake Ghostscript binary on the host's sysdirs and PATH.
		if err := os.WriteFile(filepath.Join(hostSysBin, "gs"), []byte("#!/bin/sh\necho host-gs\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		env := []string{
			"GEFORCE_SRIOV_ALIAS_SYSDIRS=" + hostSysBin,
			"PATH=" + hostSysBin + ":" + cleanTools,
		}
		out := runScript(t, env, "install", stage, "/usr/bin")
		if strings.TrimSpace(out) != "" {
			t.Errorf("staged DESTDIR install must ignore host gs, got output: %q", out)
		}
		assertSymlinkTarget(t, filepath.Join(stage, "usr", "bin", "gs"), "geforce-sriov")
		assertSymlinkTarget(t, filepath.Join(stage, "usr", "bin", "gsriov"), "geforce-sriov")

		// Uninstall against DESTDIR removes both symlinks inside DESTDIR only.
		runScript(t, env, "uninstall", stage, "/usr/bin")
		assertNotExists(t, filepath.Join(stage, "usr", "bin", "gs"))
		assertNotExists(t, filepath.Join(stage, "usr", "bin", "gsriov"))
		if _, err := os.Stat(filepath.Join(hostSysBin, "gs")); err != nil {
			t.Errorf("host gs should remain untouched: %v", err)
		}

		// If DESTDIR itself already contains a foreign /usr/bin/gs, staged install respects it.
		if err := os.MkdirAll(filepath.Join(stage, "usr", "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		stagedForeign := filepath.Join(stage, "usr", "bin", "gs")
		if err := os.WriteFile(stagedForeign, []byte("#!/bin/sh\necho staged-gs\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		out = runScript(t, env, "install", stage, "/usr/local/bin")
		if !strings.Contains(out, "gsriov") {
			t.Errorf("expected notice when DESTDIR/usr/bin/gs is foreign, got: %q", out)
		}
		assertNotExists(t, filepath.Join(stage, "usr", "local", "bin", "gs"))
		assertSymlinkTarget(t, filepath.Join(stage, "usr", "local", "bin", "gsriov"), "geforce-sriov")
	})
}

func TestToDriverCardsReadsModuleHWTotalVFs(t *testing.T) {
	h := sys.NewFakeHost()
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/vendor", "0x10de\n")
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/device", "0x2783\n")
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/class", "0x030000\n")
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/sriov_totalvfs", "16\n")
	h.AddFile("/sys/module/geforce_sriov/parameters/hw_totalvfs", "0000:03:00.0=1\n")

	actCards := activate.ScanNVIDIAGPUs(h)
	drvCards := toDriverCards(h, actCards)
	if len(drvCards) != 1 {
		t.Fatalf("expected 1 card, got %d", len(drvCards))
	}
	if drvCards[0].HWTotalVFs != 1 {
		t.Fatalf("HWTotalVFs = %d, want 1 (from /sys/module/geforce_sriov/parameters/hw_totalvfs)", drvCards[0].HWTotalVFs)
	}
}

func TestLoadConfigRequired_ValidateForHostOneDGPUPlusIGPU(t *testing.T) {
	// 1-dGPU (boot_vga=0; iGPU is boot VGA) with host_display=console + vf_types MUST be accepted.
	h := sys.NewFakeHost()
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/vendor", "0x10de\n")
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/device", "0x2783\n")
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/class", "0x030000\n")
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/boot_vga", "0\n")
	h.AddFile("/etc/geforce-sriov/config", "bdfs=0000:03:00.0\nvfs=2\nhost_display=console\nvf_types.0000:03:00.0=943,943\n")

	cfg, err := loadConfigRequired(h, "")
	if err != nil {
		t.Fatalf("expected loadConfigRequired to accept 1-dGPU(boot_vga=0)+iGPU with vf_types+host_display=console, got err: %v", err)
	}
	if len(cfg.BDFs) != 1 {
		t.Fatalf("expected 1 BDF, got %d", len(cfg.BDFs))
	}

	// Flip dGPU to boot_vga=1 -> MUST refuse with CHID 0 error.
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/boot_vga", "1\n")
	if _, err := loadConfigRequired(h, ""); err == nil || !strings.Contains(err.Error(), "CHID 0") {
		t.Fatalf("expected CHID 0 validation error when boot_vga=1, got: %v", err)
	}
}

func TestCLIHelpPolish_SetupShortLineAndActivatePCIHelper(t *testing.T) {
	h := sys.NewFakeHost()
	p := newELFPatcher()

	var out, errBuf bytes.Buffer
	if rc := run(context.Background(), h, p, []string{"--help"}, strings.NewReader(""), &out, &errBuf); rc != status.ExitOK {
		t.Fatalf("--help rc=%d", rc)
	}
	if !strings.Contains(out.String(), "Interactive setup wizard or non-interactive host configuration ('setup --help' for options)") {
		t.Errorf("expected shortened setup line in main --help:\n%s", out.String())
	}

	out.Reset()
	if rc := run(context.Background(), h, p, []string{"activate", "--help"}, strings.NewReader(""), &out, &errBuf); rc != status.ExitOK {
		t.Fatalf("activate --help rc=%d", rc)
	}
	if !strings.Contains(out.String(), "Run boot phase 1 (PCI helper, PCI, driver, VFs, type table)") {
		t.Errorf("expected PCI helper phrasing in activate --help:\n%s", out.String())
	}
}
