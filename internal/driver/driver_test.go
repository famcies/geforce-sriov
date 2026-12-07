package driver

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

type fakePatcher struct {
	patchObjCalls int
	lastPlan      PatchPlan
	grCapsCalls   int
	compareCalls  int
	abiCalls      int
	lastABIMods   []string
	failCompare   error
	failABI       error
}

func (f *fakePatcher) PatchObject(data []byte, plan PatchPlan) (*PatchResult, error) {
	f.patchObjCalls++
	f.lastPlan = plan
	patched := append([]byte("PATCHED:"), data...)
	return &PatchResult{
		Data: patched,
		Sites: []PatchSite{
			{Name: "scheduler", FileOffset: 0x10, TextOffset: 0x10, Width: 6, Patched: true},
		},
		PatchsetHash: "deadbeef0123456789",
	}, nil
}

func (f *fakePatcher) PatchGrCaps(data []byte) ([]byte, string, error) {
	f.grCapsCalls++
	out := append([]byte("GRCAPS:"), data...)
	return out, sha256Hex(out), nil
}

func (f *fakePatcher) CompareText(_, _ []byte, _ []PatchSite) error {
	f.compareCalls++
	return f.failCompare
}

func (f *fakePatcher) ABICheck(_ string, mods []string, _, _ string) error {
	f.abiCalls++
	f.lastABIMods = append([]string(nil), mods...)
	return f.failABI
}

func setupFakeDriverHost(t *testing.T, kernel, driverVer, modExt string) *sys.FakeHost {
	t.Helper()
	fh := sys.NewFakeHost()
	fh.Kernel = kernel
	fh.AddFile("/lib/modules/"+kernel+"/build/Makefile", "all:\n")
	fh.AddFile("/lib/modules/"+kernel+"/build/Module.symvers", "")
	fh.AddFile("/proc/modules", "ext4 100 1 - Live 0x0\n")

	srcBase := "/usr/src/nvidia-" + driverVer
	fh.AddFile(srcBase+"/Makefile", "modules:\n")
	fh.AddFile(srcBase+"/Kbuild", "obj-m := nvidia.o\n")
	fh.AddFile(srcBase+"/nvidia/nv-kernel.o_binary", "STOCK-OBJ-BYTES")
	fh.AddFile(srcBase+"/nvidia/nv.c", sampleNVC)
	fh.AddFile(srcBase+"/nvidia/nv-pci.c", sampleNVPciC)
	fh.AddFile(srcBase+"/nvidia/os-interface.c", sampleOSInterfaceC)
	fh.AddFile(srcBase+"/nvidia-vgpu-vfio/nvidia-vgpu-vfio.c", sampleVGPUVFIOC)
	fh.AddFile(srcBase+"/nvidia-vgpu-vfio/vgpu-vfio-pci-core.c", sampleVGPUVFIOPciCoreC)
	fh.AddFileBytes(srcBase+"/pahole.sh", []byte("#!/bin/sh\nexit 0\n"), 0o644)

	stockModPath := "/lib/modules/" + kernel + "/updates/dkms/nvidia" + modExt
	fh.AddFile(stockModPath, "STOCK-KO-PAYLOAD")
	fh.AddFile("/lib/modules/"+kernel+"/updates/dkms/nvidia-vgpu-vfio"+modExt, "STOCK-VFIO-KO-PAYLOAD")

	pluginPath := "/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so." + driverVer
	fh.AddFileBytes(pluginPath, []byte("STOCK-PLUGIN-"+driverVer), 0o755)
	fh.AddSymlink("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so", "libnvidia-vgpu.so."+driverVer)

	fh.ExecEnvHandler = func(_ []string, dir, name string, args []string) (sys.ExecResult, error) {
		switch name {
		case "modinfo":
			return sys.ExecResult{Stdout: "NVIDIA\n"}, nil
		case "make":
			// Simulate kbuild outputting every module requested in NV_KERNEL_MODULES.
			mods := []string{"nvidia"}
			for _, a := range args {
				if strings.HasPrefix(a, "NV_KERNEL_MODULES=") {
					mods = strings.Fields(strings.TrimPrefix(a, "NV_KERNEL_MODULES="))
				}
			}
			for _, m := range mods {
				fh.AddFile(filepath.Join(dir, m+".ko"), "BUILT-PATCHED-"+m+"-KO")
			}
			return sys.ExecResult{}, nil
		case "zstd":
			outPath := ""
			decompress := false
			for i := 0; i < len(args); i++ {
				if args[i] == "-d" {
					decompress = true
				}
				if args[i] == "-o" && i+1 < len(args) {
					outPath = args[i+1]
				}
			}
			payload := "ZSTD-COMPRESSED-BUILT-KO"
			if decompress {
				payload = "DECOMPRESSED-STOCK-KO"
			}
			if outPath != "" {
				fh.AddFile(outPath, payload)
				return sys.ExecResult{}, nil
			}
			return sys.ExecResult{Stdout: payload}, nil
		case "xz":
			decompress := false
			var target string
			for _, a := range args {
				if a == "-d" {
					decompress = true
				} else if !strings.HasPrefix(a, "-") {
					target = a
				}
			}
			if target != "" {
				if decompress {
					fh.AddFile(strings.TrimSuffix(target, ".xz"), "DECOMPRESSED-XZ-STOCK-KO")
					_ = fh.Remove(target)
				} else {
					fh.AddFile(target+".xz", "XZ-COMPRESSED-BUILT-KO")
					_ = fh.Remove(target)
				}
			}
			return sys.ExecResult{}, nil
		case "depmod", "readelf":
			return sys.ExecResult{Stdout: "Build ID: abcdef123456\n"}, nil
		default:
			return sys.ExecResult{}, nil
		}
	}
	return fh
}

func TestB8_PluginR620StockVsR580PatchedAndStrayWarning(t *testing.T) {
	// 1. R580: creates .geforce-sriov copy, points symlink to it, warns on stray plugin.
	fh580 := sys.NewFakeHost()
	fh580.AddFileBytes("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so.580.159.01", []byte("stock-580"), 0o755)
	fh580.AddFileBytes("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so.550.54.14", []byte("stray-550"), 0o755)
	fh580.AddSymlink("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so", "libnvidia-vgpu.so.580.159.01")

	p580 := &fakePatcher{}
	res580, err := SyncPlugin(fh580, p580, "580.159.01")
	if err != nil {
		t.Fatalf("SyncPlugin R580: %v", err)
	}
	if !res580.GrCapsApplied || p580.grCapsCalls != 1 {
		t.Fatalf("expected R580 PatchGrCaps applied once, got applied=%v calls=%d", res580.GrCapsApplied, p580.grCapsCalls)
	}
	if !strings.HasSuffix(res580.Path, "libnvidia-vgpu.so.580.159.01.geforce-sriov") {
		t.Fatalf("unexpected R580 plugin path: %q", res580.Path)
	}
	target580, err := fh580.Readlink("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so")
	if err != nil || target580 != "libnvidia-vgpu.so.580.159.01.geforce-sriov" {
		t.Fatalf("R580 symlink = %q (err=%v)", target580, err)
	}
	if len(res580.Warnings) != 1 || !strings.Contains(res580.Warnings[0], "patched plugin copy") {
		t.Fatalf("expected R580 stray warning naming patched plugin copy, got %v", res580.Warnings)
	}

	// 2. R620: also patches plugin-gr-caps (.geforce-sriov copy), removes leftover
	//    R580 .geforce-sriov copy, points symlink to R620 patched copy, and warns
	//    on stray plugin naming the patched plugin copy.
	fh620 := sys.NewFakeHost()
	fh620.AddFileBytes("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so.620.70.04", []byte("stock-620"), 0o755)
	fh620.AddFileBytes("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so.580.159.01.geforce-sriov", []byte("old-580-copy"), 0o755)
	fh620.AddFileBytes("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so.580.159.01", []byte("stray-580"), 0o755)
	fh620.AddSymlink("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so", "libnvidia-vgpu.so.580.159.01.geforce-sriov")

	p620 := &fakePatcher{}
	res620, err := SyncPlugin(fh620, p620, "620.70.04")
	if err != nil {
		t.Fatalf("SyncPlugin R620: %v", err)
	}
	if !res620.GrCapsApplied || p620.grCapsCalls != 1 {
		t.Fatalf("expected R620 PatchGrCaps applied once, got applied=%v calls=%d", res620.GrCapsApplied, p620.grCapsCalls)
	}
	if res620.Path != "/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so.620.70.04.geforce-sriov" {
		t.Fatalf("unexpected R620 plugin path: %q", res620.Path)
	}
	if _, err := fh620.Stat("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so.580.159.01.geforce-sriov"); err == nil {
		t.Fatalf("expected leftover 580 .geforce-sriov copy to be removed on R620")
	}
	target620, err := fh620.Readlink("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so")
	if err != nil || target620 != "libnvidia-vgpu.so.620.70.04.geforce-sriov" {
		t.Fatalf("R620 symlink = %q (err=%v), want patched copy", target620, err)
	}
	if len(res620.Warnings) != 1 || !strings.Contains(res620.Warnings[0], "patched plugin copy") {
		t.Fatalf("expected R620 stray warning naming patched plugin copy, got %v", res620.Warnings)
	}

	// 3. Non-gr-caps major (e.g. future 660.x): keeps stock untouched, removes
	//    leftover .geforce-sriov copy, and stray warning names NVIDIA's stock plugin (B8!).
	fh660 := sys.NewFakeHost()
	fh660.AddFileBytes("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so.660.10.01", []byte("stock-660"), 0o755)
	fh660.AddFileBytes("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so.620.70.04.geforce-sriov", []byte("old-620-copy"), 0o755)
	fh660.AddFileBytes("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so.620.70.04", []byte("stray-620"), 0o755)
	fh660.AddSymlink("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so", "libnvidia-vgpu.so.620.70.04.geforce-sriov")

	p660 := &fakePatcher{}
	res660, err := SyncPlugin(fh660, p660, "660.10.01")
	if err != nil {
		t.Fatalf("SyncPlugin non-gr-caps: %v", err)
	}
	if res660.GrCapsApplied || p660.grCapsCalls != 0 {
		t.Fatalf("non-gr-caps major must NOT run PatchGrCaps, got applied=%v calls=%d", res660.GrCapsApplied, p660.grCapsCalls)
	}
	if res660.Path != "/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so.660.10.01" {
		t.Fatalf("unexpected non-gr-caps plugin path: %q", res660.Path)
	}
	if _, err := fh660.Stat("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so.620.70.04.geforce-sriov"); err == nil {
		t.Fatalf("expected leftover 620 .geforce-sriov copy to be removed on non-gr-caps major")
	}
	target660, err := fh660.Readlink("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so")
	if err != nil || target660 != "libnvidia-vgpu.so.660.10.01" {
		t.Fatalf("non-gr-caps symlink = %q (err=%v), want stock", target660, err)
	}
	if len(res660.Warnings) != 1 || strings.Contains(res660.Warnings[0], "patched plugin copy") || !strings.Contains(res660.Warnings[0], "NVIDIA's stock plugin") {
		t.Fatalf("B8 violation: non-gr-caps stray warning must name stock plugin, got %v", res660.Warnings)
	}
}

func TestObs1_FastPathAlwaysRepairsMissingModprobe(t *testing.T) {
	fh := setupFakeDriverHost(t, "7.0.14-16-pve", "620.70.04", ".ko")
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	bwBDF, _ := devices.ParsePF("0000:04:00.0")

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF, bwBDF}
	cfg.VFsPerCard[bwBDF] = 4
	cfg.SchedulerPerCard[adaBDF] = config.SchedEqualShare

	cards := []CardInfo{
		{BDF: adaBDF, Device: devices.Entry(0x2704), FBTotalMiB: 12282},
		{BDF: bwBDF, Device: devices.Entry(0x2d04), FBTotalMiB: 16303},
	}

	patcher := &fakePatcher{}
	res1, err := Prepare(context.Background(), fh, PrepareOptions{
		Config:  cfg,
		Cards:   cards,
		Patcher: patcher,
	})
	if err != nil {
		t.Fatalf("initial Prepare failed: %v", err)
	}
	if res1.AlreadyPrepared {
		t.Fatalf("initial Prepare should have built module")
	}
	if patcher.patchObjCalls != 1 || patcher.compareCalls != 1 || patcher.abiCalls != 1 {
		t.Fatalf("expected 1 patch, 1 compare (pre-link nv-kernel.o_binary; open-C guards skip post-link nvidia.ko), 1 abi call, got %+v", patcher)
	}

	// Verify modprobe.d files created on first run (D-DEFAULT-DC-WS defaults dc_unlocks=on, p2p=on, vf_bar1=auto).
	wantNVConf := NvidiaCPUModprobeLine + NvidiaResizableBarLine + NvidiaUnprivilegedProfilingLine + NvidiaUVMDisableHMMLine +
		"options nvidia_vgpu_vfio default_vgpu_params=\"0000:03:00.0=linux_interrupt_optimization=1,override_bar1_size=1;0000:04:00.0=linux_interrupt_optimization=1,override_bar1_size=1\"\n"
	nvConf, err := fh.ReadFile(ModprobeNvidiaPath)
	if err != nil || string(nvConf) != wantNVConf {
		t.Fatalf("geforce-sriov-nvidia.conf = %q (err=%v)", string(nvConf), err)
	}
	regConf, err := fh.ReadFile(ModprobeRegistryPath)
	if err != nil || !strings.Contains(string(regConf), BlackwellRegistryDword) || !strings.Contains(string(regConf), "pci=0000:03:00.0;RmPVMRL=0x00000001") {
		t.Fatalf("geforce-sriov-registry.conf = %q (err=%v)", string(regConf), err)
	}
	if _, err := fh.ReadFile(ModprobeAutoloadPath); err != nil {
		t.Fatalf("geforce-sriov-autoload.conf missing: %v", err)
	}

	// Simulate Obs #1: delete geforce-sriov-nvidia.conf after initial prepare.
	if err := fh.Remove(ModprobeNvidiaPath); err != nil {
		t.Fatalf("remove modprobe file: %v", err)
	}

	// Second Prepare must take fast-path (no rebuild) YET recreate missing modprobe.d!
	res2, err := Prepare(context.Background(), fh, PrepareOptions{
		Config:  cfg,
		Cards:   cards,
		Patcher: patcher,
	})
	if err != nil {
		t.Fatalf("fast-path Prepare failed: %v", err)
	}
	if !res2.AlreadyPrepared {
		t.Fatalf("second Prepare should have taken fast-path (AlreadyPrepared=true)")
	}
	if patcher.patchObjCalls != 1 {
		t.Fatalf("fast-path must not re-run PatchObject; got %d calls", patcher.patchObjCalls)
	}
	nvConf2, err := fh.ReadFile(ModprobeNvidiaPath)
	if err != nil || string(nvConf2) != wantNVConf {
		t.Fatalf("Obs #1 regression: fast-path did not restore %s: got %q (err=%v)", ModprobeNvidiaPath, string(nvConf2), err)
	}
}

func TestD171_D183_TypeTableScalingAndDefaultType(t *testing.T) {
	const stockXML = `<?xml version="1.0" encoding="utf-8"?>
<vgpuconfig>
  <pgpus>
    <pgpu>
      <devId vendorId="0x10DE" deviceId="0x26B1" subsystemVendorId="0x10DE" subsystemId="0x0"/>
      <supportedVgpu vgpuId="943"><maxVgpus>48</maxVgpus></supportedVgpu>
      <supportedVgpu vgpuId="944"><maxVgpus>24</maxVgpus></supportedVgpu>
      <supportedVgpu vgpuId="945"><maxVgpus>12</maxVgpus></supportedVgpu>
      <supportedVgpu vgpuId="946"><maxVgpus>4</maxVgpus></supportedVgpu>
      <supportedVgpu vgpuId="947"><maxVgpus>2</maxVgpus></supportedVgpu>
      <supportedVgpu vgpuId="948"><maxVgpus>1</maxVgpus></supportedVgpu>
      <supportedVgpu vgpuId="949"><maxVgpus>12</maxVgpus></supportedVgpu>
    </pgpu>
    <pgpu>
      <devId vendorId="0x10DE" deviceId="0x2BB5" subsystemVendorId="0x10DE" subsystemId="0x204E"/>
      <supportedVgpu vgpuId="1519"><maxVgpus>48</maxVgpus></supportedVgpu>
      <supportedVgpu vgpuId="1520"><maxVgpus>24</maxVgpus></supportedVgpu>
      <supportedVgpu vgpuId="1521"><maxVgpus>6</maxVgpus></supportedVgpu>
      <supportedVgpu vgpuId="1522"><maxVgpus>2</maxVgpus></supportedVgpu>
    </pgpu>
  </pgpus>
  <vgpuTypes>
    <vgpuType id="943" name="NVIDIA RTX6000Ada-1Q">
      <profileSize>0x40000000</profileSize>
      <framebuffer>0x40000000</framebuffer>
      <fbReservation>0x0</fbReservation>
      <gspHeapSize>0x2000000</gspHeapSize>
    </vgpuType>
    <vgpuType id="944" name="NVIDIA RTX6000Ada-2Q">
      <profileSize>0x80000000</profileSize>
      <framebuffer>0x70000000</framebuffer>
      <fbReservation>0x10000000</fbReservation>
      <gspHeapSize>0x0</gspHeapSize>
    </vgpuType>
    <vgpuType id="945" name="NVIDIA RTX6000Ada-4Q">
      <profileSize>0x100000000</profileSize>
      <framebuffer>0xE0000000</framebuffer>
      <fbReservation>0x20000000</fbReservation>
      <gspHeapSize>0x0</gspHeapSize>
    </vgpuType>
    <vgpuType id="946" name="NVIDIA RTX6000Ada-12Q">
      <profileSize>0x300000000</profileSize>
      <framebuffer>0x2E0000000</framebuffer>
      <fbReservation>0x20000000</fbReservation>
      <gspHeapSize>0x0</gspHeapSize>
    </vgpuType>
    <vgpuType id="947" name="NVIDIA RTX6000Ada-24Q">
      <profileSize>0x600000000</profileSize>
      <framebuffer>0x5E0000000</framebuffer>
      <fbReservation>0x20000000</fbReservation>
      <gspHeapSize>0x0</gspHeapSize>
    </vgpuType>
    <vgpuType id="948" name="NVIDIA RTX6000Ada-48Q">
      <profileSize>0xC00000000</profileSize>
      <framebuffer>0xBE0000000</framebuffer>
      <fbReservation>0x20000000</fbReservation>
      <gspHeapSize>0x0</gspHeapSize>
    </vgpuType>
    <vgpuType id="949" name="NVIDIA RTX6000Ada-1-2Q">
      <profileSize>0x80000000</profileSize>
      <framebuffer>0x70000000</framebuffer>
      <fbReservation>0x10000000</fbReservation>
      <gspHeapSize>0x0</gspHeapSize>
    </vgpuType>
    <vgpuType id="1519" name="NVIDIA RTXPRO6000-2Q">
      <profileSize>0x80000000</profileSize>
      <framebuffer>0x70000000</framebuffer>
      <fbReservation>0x10000000</fbReservation>
      <gspHeapSize>0x0</gspHeapSize>
    </vgpuType>
    <vgpuType id="1520" name="NVIDIA RTXPRO6000-4Q">
      <profileSize>0x100000000</profileSize>
      <framebuffer>0xE0000000</framebuffer>
      <fbReservation>0x20000000</fbReservation>
      <gspHeapSize>0x0</gspHeapSize>
    </vgpuType>
    <vgpuType id="1521" name="NVIDIA RTXPRO6000-16Q">
      <profileSize>0x400000000</profileSize>
      <framebuffer>0x3E0000000</framebuffer>
      <fbReservation>0x20000000</fbReservation>
      <gspHeapSize>0x0</gspHeapSize>
    </vgpuType>
    <vgpuType id="1522" name="NVIDIA RTXPRO6000-48Q">
      <profileSize>0xC00000000</profileSize>
      <framebuffer>0xBE0000000</framebuffer>
      <fbReservation>0x20000000</fbReservation>
      <gspHeapSize>0x0</gspHeapSize>
    </vgpuType>
  </vgpuTypes>
</vgpuconfig>
`

	fh := sys.NewFakeHost()
	fh.AddFile(config.StockVGPUConfigXML, stockXML)
	fh.ExecHandler = func(name string, _ []string) (sys.ExecResult, error) {
		if name == "nvidia-smi" {
			return sys.ExecResult{
				Stdout: "00000000:03:00.0, 12282\n00000000:04:00.0, 16303\n",
			}, nil
		}
		return sys.ExecResult{}, nil
	}

	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF, bwBDF}

	cards := []CardInfo{
		{BDF: adaBDF, Device: devices.Entry(0x2704)}, // 12 GiB Ada (queried via nvidia-smi)
		{BDF: bwBDF, Device: devices.Entry(0x2d04)},  // 16 GiB Blackwell (queried via nvidia-smi)
	}

	ttRes, err := GenerateTypeTable(context.Background(), fh, cfg, cards, "620.70.04")
	if err != nil {
		t.Fatalf("GenerateTypeTable: %v", err)
	}

	// D171 subsystem IDs: 0x1000 + 12 = 0x100C, 0x1000 + 16 = 0x1010.
	if got := ttRes.Scaled.CardSubsystems[adaBDF]; got != 0x100c {
		t.Fatalf("Ada subsystem = 0x%04x, want 0x100c", got)
	}
	if got := ttRes.Scaled.CardSubsystems[bwBDF]; got != 0x1010 {
		t.Fatalf("Blackwell subsystem = 0x%04x, want 0x1010", got)
	}

	// Verify D183 scaling on 12 GiB Ada: 1Q has 1024 + 0 + 32 = 1056 MiB => floor(12288 / 1056) = 11!
	adaOpts := ttRes.Scaled.CardOptions[adaBDF]
	optByID := make(map[int]VGPUOption)
	for _, o := range adaOpts {
		optByID[o.ID] = o
	}
	if optByID[943].Instances != 11 {
		t.Fatalf("Ada 1Q scaled instances = %d, want 11 (floor(12288 / (1024+32)))", optByID[943].Instances)
	}
	if optByID[944].Instances != 6 || optByID[945].Instances != 3 || optByID[946].Instances != 1 {
		t.Fatalf("unexpected Ada scaled counts: 2Q=%d 4Q=%d 12Q=%d", optByID[944].Instances, optByID[945].Instances, optByID[946].Instances)
	}
	if _, exists := optByID[947]; exists {
		t.Fatalf("Ada 24Q should have been dropped on 12 GiB card")
	}
	if _, exists := optByID[948]; exists {
		t.Fatalf("Ada 48Q should have been dropped on 12 GiB card")
	}
	if optByID[949].IsQType {
		t.Fatalf("MIG profile NVIDIA RTX6000Ada-1-2Q must not be classified as Q type")
	}

	// Verify D167 DefaultTypeFor: 4 VFs on 12 GiB Ada -> largest Q with >= 4 instances is 2Q (944).
	adaCardWithMem := CardInfo{BDF: adaBDF, Device: devices.Entry(0x2704), FBTotalMiB: 12282}
	if defID := DefaultTypeFor(adaCardWithMem, 4, adaOpts); defID != 944 {
		t.Fatalf("DefaultTypeFor(12GiB Ada, 4 VFs) = %d, want 944 (2Q)", defID)
	}
	// 3 VFs -> 4Q (945) has 3 instances.
	if defID := DefaultTypeFor(adaCardWithMem, 3, adaOpts); defID != 945 {
		t.Fatalf("DefaultTypeFor(12GiB Ada, 3 VFs) = %d, want 945 (4Q)", defID)
	}

	// Verify vgpud-type-table.env contains NV_VGPU_CFG_FILE + GEFORCE_SRIOV_SUBSYSTEM_*.
	envData, err := fh.ReadFile(config.VGPUDEnvPath)
	if err != nil {
		t.Fatalf("read vgpud-type-table.env: %v", err)
	}
	envStr := string(envData)
	for _, want := range []string{
		"NV_VGPU_CFG_FILE=/var/lib/geforce-sriov/vgpuConfig.xml",
		"GEFORCE_SRIOV_SUBSYSTEM_0000_03_00_0=0x100C",
		"GEFORCE_SRIOV_SUBSYSTEM_0000_04_00_0=0x1010",
	} {
		if !strings.Contains(envStr, want) {
			t.Fatalf("vgpud-type-table.env missing %q:\n%s", want, envStr)
		}
	}

	// Verify output XML carries rewritten subsystemId and scaled maxVgpus, and keeps vgpuTypes.
	xmlOut, err := fh.ReadFile(config.TypeTableXMLPath)
	if err != nil {
		t.Fatalf("read scaled xml: %v", err)
	}
	xmlStr := string(xmlOut)
	if !strings.Contains(xmlStr, `subsystemId="0x100C"`) || !strings.Contains(xmlStr, `subsystemId="0x1010"`) {
		t.Fatalf("scaled XML missing rewritten subsystemIds:\n%s", xmlStr)
	}
	if !strings.Contains(xmlStr, "<maxVgpus>11</maxVgpus>") {
		t.Fatalf("scaled XML missing 1Q count 11:\n%s", xmlStr)
	}
	if !strings.Contains(xmlStr, `id="948" name="NVIDIA RTX6000Ada-48Q"`) {
		t.Fatalf("scaled XML must preserve all <vgpuType> definitions")
	}
}

func TestPipeline_Pahole_ZstdInstall_AndPreflightRefusals(t *testing.T) {
	// 1. Successful build preserving .ko.zst compression + pahole.sh chmod 0755 + stock backup + companion staging.
	fh := setupFakeDriverHost(t, "6.14.0-1-pve", "620.70.04", ".ko.zst")
	guestDir := "/var/lib/geforce-sriov/nvidia/extracted-620.73.04"
	addFakeGuestKernelTree(fh, guestDir, "620.73.04", true)
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF}
	cfg.HostDisplay = config.HostDisplayConsole
	cards := []CardInfo{{BDF: adaBDF, Device: devices.Entry(0x2704), IsBootGPU: true, FBTotalMiB: 12282}}

	p := &fakePatcher{}
	res, err := Prepare(context.Background(), fh, PrepareOptions{
		Config:            cfg,
		Cards:             cards,
		LinuxGuestRunPath: guestDir,
		LinuxGuestVersion: "620.73.04",
		Patcher:           p,
	})
	if err != nil {
		t.Fatalf("Prepare .ko.zst failed: %v", err)
	}
	if !strings.HasSuffix(res.InstalledPath, "/nvidia.ko.zst") {
		t.Fatalf("expected .ko.zst compression preserved, got %q", res.InstalledPath)
	}
	for _, comp := range []string{"nvidia-modeset.ko.zst", "nvidia-drm.ko.zst"} {
		if _, err := fh.Stat("/lib/modules/6.14.0-1-pve/updates/dkms/" + comp); err != nil {
			t.Fatalf("expected companion %s installed with .ko.zst compression: %v", comp, err)
		}
	}
	if !p.lastPlan.VFCountCfg || p.lastPlan.NeedVFCount || !p.lastPlan.KeepBootDisplay {
		t.Fatalf("expected VFCountCfg+KeepBootDisplay (NeedVFCount=false), got %+v", p.lastPlan)
	}
	fi, err := fh.Stat("/usr/src/nvidia-620.70.04/pahole.sh")
	if err != nil || fi.Mode().Perm()&0o111 != 0o111 {
		t.Fatalf("D170: expected pahole.sh executable (0755), got mode %o err=%v", fi.Mode().Perm(), err)
	}
	if _, err := fh.Stat("/var/lib/geforce-sriov/stock/6.14.0-1-pve/nvidia.ko"); err != nil {
		t.Fatalf("expected stock backup written: %v", err)
	}

	// 2. Safety-critical preflight refusals:
	t.Run("refuse_active_VFs", func(t *testing.T) {
		h := setupFakeDriverHost(t, "7.0.14-16-pve", "620.70.04", ".ko")
		h.AddFile("/sys/bus/pci/devices/0000:03:00.0/sriov_numvfs", "4\n")
		err := Preflight(context.Background(), h, "7.0.14-16-pve", true)
		if err == nil || !strings.Contains(err.Error(), "active VF") {
			t.Fatalf("expected active-VF refusal, got %v", err)
		}
	})

	t.Run("refuse_open_module", func(t *testing.T) {
		h := setupFakeDriverHost(t, "7.0.14-16-pve", "620.70.04", ".ko")
		h.ExecEnvHandler = nil
		h.ExecHandler = func(name string, _ []string) (sys.ExecResult, error) {
			if name == "modinfo" {
				return sys.ExecResult{Stdout: "Dual MIT/GPL\n"}, nil
			}
			return sys.ExecResult{}, nil
		}
		err := Preflight(context.Background(), h, "7.0.14-16-pve", true)
		if err == nil || !strings.Contains(err.Error(), "Dual MIT/GPL") {
			t.Fatalf("expected open-module refusal, got %v", err)
		}
	})

	t.Run("refuse_nouveau_or_nova_core", func(t *testing.T) {
		h := setupFakeDriverHost(t, "7.0.14-16-pve", "620.70.04", ".ko")
		h.AddFile("/proc/modules", "nova_core 12345 0 - Live 0x0\n")
		err := Preflight(context.Background(), h, "7.0.14-16-pve", true)
		if err == nil || !strings.Contains(err.Error(), "nova_core") {
			t.Fatalf("expected nova_core refusal, got %v", err)
		}
	})

	t.Run("refuse_missing_headers_pve", func(t *testing.T) {
		h := sys.NewFakeHost()
		err := Preflight(context.Background(), h, "7.0.14-16-pve", false)
		if err == nil || !strings.Contains(err.Error(), "pve-headers-7.0.14-16-pve") {
			t.Fatalf("expected pve-headers refusal, got %v", err)
		}
	})

	t.Run("refuse_missing_headers_fedora_rhel", func(t *testing.T) {
		h := sys.NewFakeHost()
		err := Preflight(context.Background(), h, "7.3.6-200.fc44.x86_64", false)
		if err == nil || !strings.Contains(err.Error(), "kernel-devel-7.3.6-200.fc44.x86_64") {
			t.Fatalf("expected Fedora kernel-devel refusal, got %v", err)
		}
		err = Preflight(context.Background(), h, "5.14.0-427.el9.x86_64", false)
		if err == nil || !strings.Contains(err.Error(), "kernel-devel-5.14.0-427.el9.x86_64") {
			t.Fatalf("expected RHEL kernel-devel refusal, got %v", err)
		}
		err = Preflight(context.Background(), h, "6.12.0-amd64", false)
		if err == nil || !strings.Contains(err.Error(), "linux-headers-6.12.0-amd64") {
			t.Fatalf("expected Debian linux-headers refusal, got %v", err)
		}
	})
}

func TestSourcePatch_EmbeddedClientAccept(t *testing.T) {
	fh := sys.NewFakeHost()
	tree := "/tmp/tree"
	fh.AddFile(tree+"/common/inc/nv-linux.h", sampleNVLinuxH)
	fh.AddFile(tree+"/nvidia/nv.c", sampleNVC)

	if err := ApplyEmbeddedPatch(fh, tree, "client-accept.patch", map[string]string{
		"@GS_CLIENT_ACCEPT@": "620.73.04",
	}); err != nil {
		t.Fatalf("ApplyEmbeddedPatch(client-accept.patch): %v", err)
	}
	patched, err := fh.ReadFile(tree + "/nvidia/nv.c")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(patched), `#define GS_CLIENT_ACCEPT "620.73.04"`) ||
		!strings.Contains(string(patched), "NV_RM_API_VERSION_CMD_RELAXED") ||
		!strings.Contains(string(patched), "nvlfp->gs_client_accept = NV_TRUE;") ||
		!strings.Contains(string(patched), "nvlfp->gs_host_checked = NV_TRUE;") ||
		!strings.Contains(string(patched), "nvlfp->gs_client_accept || !nvlfp->gs_host_checked") ||
		!strings.Contains(string(patched), "gs_rewrite_build_version(arg_cmd, arg_copy, arg_size)") {
		t.Fatalf("client-accept.patch did not apply cleanly to nv.c:\n%s", string(patched))
	}
	patchedHdr, err := fh.ReadFile(tree + "/common/inc/nv-linux.h")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(patchedHdr), "NvBool gs_client_accept;") ||
		!strings.Contains(string(patchedHdr), "NvBool gs_host_checked;") {
		t.Fatalf("client-accept.patch did not add gs_client_accept and gs_host_checked to nv-linux.h:\n%s", string(patchedHdr))
	}

	// Second apply must fail cleanly because anchor no longer matches uniquely.
	if err := ApplyEmbeddedPatch(fh, tree, "client-accept.patch", map[string]string{
		"@GS_CLIENT_ACCEPT@": "620.73.04",
	}); err == nil {
		t.Fatalf("expected duplicate apply of client-accept.patch to fail")
	}
}

func TestNVLibs_InstallRenderOutputClassAndRestore(t *testing.T) {
	// 1. RenderOutputClassConf injects ProbeAllGpus false.
	inConf := "Section \"OutputClass\"\n    Identifier \"nvidia\"\n    Driver \"nvidia\"\nEndSection\n"
	outConf, err := RenderOutputClassConf([]byte(inConf))
	if err != nil {
		t.Fatalf("RenderOutputClassConf: %v", err)
	}
	if !strings.Contains(string(outConf), `Option         "ProbeAllGpus" "false"`) {
		t.Fatalf("missing ProbeAllGpus false:\n%s", string(outConf))
	}

	// 2. SyncHostLibs installs CUDA + desktop, skips protected libnvidia-ml.so, backs up existing file, and restores cleanly.
	fh := sys.NewFakeHost()
	fh.MkdirAll("/usr/lib/x86_64-linux-gnu", 0o755)
	fh.AddFile("/usr/lib/x86_64-linux-gnu/libcuda.so.620.73.04", "preexisting-unowned-libcuda")

	extDir := "/tmp/extracted-grid"
	fh.AddFile(extDir+"/libcuda.so.620.73.04", "new-libcuda")
	fh.AddFile(extDir+"/libnvidia-ptxjitcompiler.so.620.73.04", "new-ptx")
	fh.AddFile(extDir+"/libnvidia-nvvm.so.620.73.04", "new-nvvm")
	fh.AddFile(extDir+"/libnvidia-gpucomp.so.620.73.04", "new-gpucomp")
	fh.AddFile(extDir+"/libnvidia-ml.so.620.73.04", "must-never-overwrite")
	fh.AddFile(extDir+"/libEGL_nvidia.so.620.73.04", "new-egl")
	fh.AddFile(extDir+"/libGLX_nvidia.so.620.73.04", "new-glx")
	fh.AddFile(extDir+"/libGLESv2_nvidia.so.620.73.04", "new-gles2")
	fh.AddFile(extDir+"/libnvidia-allocator.so.620.73.04", "new-alloc")
	fh.AddFile(extDir+"/nvidia_drv.so", "new-xorg-drv")
	fh.AddFile(extDir+"/libglxserver_nvidia.so.620.73.04", "new-xorg-glx")
	fh.AddFile(extDir+"/10_nvidia.json", `{"file_format_version":"1.0.0"}`)
	fh.AddFile(extDir+"/nvidia-drm-outputclass.conf", inConf)

	res, err := SyncHostLibs(context.Background(), fh, NVLibsOptions{
		HostCUDA:      true,
		HostDesktop:   true,
		ExtractedDir:  extDir,
		DriverVersion: "620.73.04",
	})
	if err != nil {
		t.Fatalf("SyncHostLibs: %v", err)
	}
	if len(res.Installed) == 0 {
		t.Fatalf("expected installed files")
	}
	for _, wantLink := range []struct{ path, target string }{
		{"/usr/lib/x86_64-linux-gnu/libcuda.so.1", "libcuda.so.620.73.04"},
		{"/usr/lib/x86_64-linux-gnu/libcuda.so", "libcuda.so.1"},
		{"/usr/lib/x86_64-linux-gnu/libnvidia-ptxjitcompiler.so.1", "libnvidia-ptxjitcompiler.so.620.73.04"},
		{"/usr/lib/x86_64-linux-gnu/libnvidia-nvvm.so.4", "libnvidia-nvvm.so.620.73.04"},
		{"/usr/lib/x86_64-linux-gnu/libGLX_nvidia.so.0", "libGLX_nvidia.so.620.73.04"},
		{"/usr/lib/x86_64-linux-gnu/libEGL_nvidia.so.0", "libEGL_nvidia.so.620.73.04"},
		{"/usr/lib/x86_64-linux-gnu/libGLESv2_nvidia.so.2", "libGLESv2_nvidia.so.620.73.04"},
		{"/usr/lib/xorg/modules/extensions/libglxserver_nvidia.so", "libglxserver_nvidia.so.620.73.04"},
	} {
		got, err := fh.Readlink(wantLink.path)
		if err != nil || got != wantLink.target {
			t.Fatalf("symlink %s = %q (err=%v), want %q", wantLink.path, got, err, wantLink.target)
		}
	}
	if _, err := fh.Stat("/usr/lib/xorg/modules/drivers/nvidia_drv.so"); err != nil {
		t.Fatalf("expected nvidia_drv.so installed: %v", err)
	}
	if _, err := fh.Stat("/usr/lib/x86_64-linux-gnu/libnvidia-ml.so.620.73.04"); err == nil {
		t.Fatalf("libnvidia-ml.so must never be installed/overwritten by SyncHostLibs")
	}
	if _, err := fh.Stat("/var/lib/geforce-sriov/backup/usr/lib/x86_64-linux-gnu/libcuda.so.620.73.04"); err != nil {
		t.Fatalf("expected preexisting libcuda backed up: %v", err)
	}
	if confData, err := fh.ReadFile("/usr/share/X11/xorg.conf.d/nvidia-drm-outputclass.conf"); err != nil ||
		!strings.Contains(string(confData), `"ProbeAllGpus" "false"`) {
		t.Fatalf("outputclass conf not installed cleanly: %q err=%v", string(confData), err)
	}

	// Rollback when turning both off restores original libcuda!
	offRes, err := SyncHostLibs(context.Background(), fh, NVLibsOptions{
		HostCUDA:    false,
		HostDesktop: false,
	})
	if err != nil {
		t.Fatalf("SyncHostLibs rollback: %v", err)
	}
	if len(offRes.Restored) == 0 {
		t.Fatalf("expected restored files on rollback")
	}
	origBack, err := fh.ReadFile("/usr/lib/x86_64-linux-gnu/libcuda.so.620.73.04")
	if err != nil || string(origBack) != "preexisting-unowned-libcuda" {
		t.Fatalf("rollback did not restore backed-up libcuda: %q err=%v", string(origBack), err)
	}
}

func TestNVLibs_ParityEntries_Wayland2_VulkanLayers_OptiX_CUDAUtils(t *testing.T) {
	// 1. Present in R620 archive: all 3 parity groups installed, tracked in nvlibs-manifest,
	//    protected host-owned binaries skipped, and cleanly rolled back when disabled.
	fh := sys.NewFakeHost()
	fh.MkdirAll("/usr/lib/x86_64-linux-gnu", 0o755)
	// Pre-populate host-owned binaries to verify they are NEVER overwritten.
	fh.AddFile("/usr/bin/nvidia-smi", "host-nvidia-smi")
	fh.AddFile("/usr/bin/nvidia-vgpud", "host-nvidia-vgpud")
	fh.AddFile("/usr/bin/nvidia-vgpu-mgr", "host-nvidia-vgpu-mgr")
	fh.AddFile("/usr/lib/x86_64-linux-gnu/libnvidia-ml.so.620.70.04", "host-nvml")

	extDir := "/tmp/extracted-grid-620"
	// GAP-3: Wayland2 EGL library + 09_nvidia_wayland2.json
	fh.AddFile(extDir+"/libnvidia-egl-wayland2.so.1.0.2", "wayland2-lib")
	fh.AddFile(extDir+"/09_nvidia_wayland2.json", `{"file_format_version":"1.0.0","ICD":{"library_path":"libnvidia-egl-wayland2.so.1"}}`)
	// GAP-4: Vulkan ICD + implicit layer JSON + libnvidia-present
	fh.AddFile(extDir+"/nvidia_icd.json", `{"ICD":{"library_path":"libGLX_nvidia.so.0"}}`)
	fh.AddFile(extDir+"/nvidia_layers.json", `{"layer":{"name":"VK_LAYER_NV_present"}}`)
	fh.AddFile(extDir+"/libnvidia-present.so.620.73.04", "vk-present-lib")
	// GAP-5: OptiX data + CUDA MPS + nvidia-persistenced
	fh.AddFile(extDir+"/libnvoptix.so.620.73.04", "optix-lib")
	fh.AddFile(extDir+"/nvoptix.bin", "optix-binary-blob")
	fh.AddFile(extDir+"/nvidia-cuda-mps-control", "mps-ctrl-bin")
	fh.AddFile(extDir+"/nvidia-cuda-mps-server", "mps-srv-bin")
	fh.AddFile(extDir+"/nvidia-persistenced", "persistenced-bin")
	// Host-owned files present in guest .run must never overwrite host copies.
	fh.AddFile(extDir+"/nvidia-smi", "guest-nvidia-smi")
	fh.AddFile(extDir+"/nvidia-vgpud", "guest-nvidia-vgpud")
	fh.AddFile(extDir+"/nvidia-vgpu-mgr", "guest-nvidia-vgpu-mgr")
	fh.AddFile(extDir+"/libnvidia-ml.so.620.73.04", "guest-nvml")

	res, err := SyncHostLibs(context.Background(), fh, NVLibsOptions{
		HostCUDA:      true,
		HostDesktop:   true,
		ExtractedDir:  extDir,
		DriverVersion: "620.73.04",
	})
	if err != nil {
		t.Fatalf("SyncHostLibs parity install: %v", err)
	}
	if len(res.Warnings) > 0 {
		t.Fatalf("unexpected warnings: %v", res.Warnings)
	}

	wantInstalled := []struct {
		path string
		body string
		exec bool
	}{
		{"/usr/share/egl/egl_external_platform.d/09_nvidia_wayland2.json", `{"file_format_version":"1.0.0","ICD":{"library_path":"libnvidia-egl-wayland2.so.1"}}`, false},
		{"/etc/vulkan/icd.d/nvidia_icd.json", `{"ICD":{"library_path":"libGLX_nvidia.so.0"}}`, false},
		{"/etc/vulkan/implicit_layer.d/nvidia_layers.json", `{"layer":{"name":"VK_LAYER_NV_present"}}`, false},
		{"/usr/share/nvidia/nvoptix.bin", "optix-binary-blob", false},
		{"/usr/bin/nvidia-cuda-mps-control", "mps-ctrl-bin", true},
		{"/usr/bin/nvidia-cuda-mps-server", "mps-srv-bin", true},
		{"/usr/bin/nvidia-persistenced", "persistenced-bin", true},
	}
	manifestBytes, err := fh.ReadFile(nvlibsManifestPath)
	if err != nil {
		t.Fatalf("read nvlibs-manifest: %v", err)
	}
	manifestText := string(manifestBytes)
	for _, w := range wantInstalled {
		got, err := fh.ReadFile(w.path)
		if err != nil || string(got) != w.body {
			t.Fatalf("parity file %s = %q (err=%v), want %q", w.path, string(got), err, w.body)
		}
		fi, err := fh.Stat(w.path)
		if err != nil {
			t.Fatalf("stat %s: %v", w.path, err)
		}
		if w.exec && fi.Mode().Perm()&0o111 == 0 {
			t.Fatalf("utility %s expected executable perm, got %o", w.path, fi.Mode().Perm())
		}
		if !strings.Contains(manifestText, " "+w.path+"\n") {
			t.Fatalf("nvlibs-manifest missing %s:\n%s", w.path, manifestText)
		}
	}

	// Host-owned files MUST remain untouched.
	for path, wantBody := range map[string]string{
		"/usr/bin/nvidia-smi":                                 "host-nvidia-smi",
		"/usr/bin/nvidia-vgpud":                               "host-nvidia-vgpud",
		"/usr/bin/nvidia-vgpu-mgr":                            "host-nvidia-vgpu-mgr",
		"/usr/lib/x86_64-linux-gnu/libnvidia-ml.so.620.70.04": "host-nvml",
	} {
		got, err := fh.ReadFile(path)
		if err != nil || string(got) != wantBody {
			t.Fatalf("host-owned %s was modified: got %q (err=%v), want %q", path, string(got), err, wantBody)
		}
	}
	if _, err := fh.Stat("/usr/lib/x86_64-linux-gnu/libnvidia-ml.so.620.73.04"); err == nil {
		t.Fatalf("guest libnvidia-ml.so must never be installed")
	}

	// Clean rollback removes all parity entries and clears nvlibs-manifest.
	offRes, err := SyncHostLibs(context.Background(), fh, NVLibsOptions{
		HostCUDA:    false,
		HostDesktop: false,
	})
	if err != nil {
		t.Fatalf("SyncHostLibs parity rollback: %v", err)
	}
	if len(offRes.Warnings) > 0 {
		t.Fatalf("unexpected rollback warnings: %v", offRes.Warnings)
	}
	for _, w := range wantInstalled {
		if _, err := fh.Stat(w.path); err == nil {
			t.Fatalf("rollback left parity file behind: %s", w.path)
		}
	}
	if _, err := fh.Stat(nvlibsManifestPath); err == nil {
		t.Fatalf("expected empty nvlibs-manifest to be removed after full rollback")
	}

	// 2. Absent in older .run archive (e.g. R580 without 09_nvidia_wayland2.json or utilities):
	//    harmlessly skipped with zero errors and zero warnings.
	fhOld := sys.NewFakeHost()
	fhOld.MkdirAll("/usr/lib/x86_64-linux-gnu", 0o755)
	oldDir := "/tmp/extracted-grid-580"
	fhOld.AddFile(oldDir+"/libcuda.so.580.159.03", "cuda-580")
	fhOld.AddFile(oldDir+"/10_nvidia.json", `{"file_format_version":"1.0.0"}`)
	oldRes, err := SyncHostLibs(context.Background(), fhOld, NVLibsOptions{
		HostCUDA:      true,
		HostDesktop:   true,
		ExtractedDir:  oldDir,
		DriverVersion: "580.159.03",
	})
	if err != nil {
		t.Fatalf("SyncHostLibs older archive: %v", err)
	}
	if len(oldRes.Warnings) > 0 {
		t.Fatalf("unexpected warnings when optional parity files absent: %v", oldRes.Warnings)
	}
	for _, absent := range []string{
		"/usr/share/egl/egl_external_platform.d/09_nvidia_wayland2.json",
		"/etc/vulkan/implicit_layer.d/nvidia_layers.json",
		"/usr/share/nvidia/nvoptix.bin",
		"/usr/bin/nvidia-cuda-mps-control",
		"/usr/bin/nvidia-cuda-mps-server",
		"/usr/bin/nvidia-persistenced",
	} {
		if _, err := fhOld.Stat(absent); err == nil {
			t.Fatalf("absent file %s should not have been created", absent)
		}
	}
}

func TestKernelHooks_MultiDistroAndDKMS(t *testing.T) {
	// 1. DKMS livepatch install.
	fh := sys.NewFakeHost()
	fh.LookPaths["dkms"] = "/usr/sbin/dkms"
	src := "/src/repo"
	fh.AddFile(src+"/kernel/geforce_sriov.c", "// livepatch")
	fh.AddFile(src+"/kernel/Kbuild", "obj-m := geforce_sriov.o\n")
	fh.AddFile(src+"/kernel/Makefile", "all:\n")
	fh.AddFile(src+"/kernel/dkms.conf", "PACKAGE_VERSION=\"@VERSION@\"\n")
	fh.AddFile(src+"/include/gs_devices.h", "// devices")

	if err := InstallDKMSLivepatch(context.Background(), fh, src, "7.0.14-16-pve", false); err != nil {
		t.Fatalf("InstallDKMSLivepatch: %v", err)
	}
	dkmsConf, err := fh.ReadFile("/usr/src/geforce-sriov-" + devices.Version + "/dkms.conf")
	if err != nil || !strings.Contains(string(dkmsConf), fmt.Sprintf(`PACKAGE_VERSION="%s"`, devices.Version)) {
		t.Fatalf("dkms.conf version not substituted: %q err=%v", string(dkmsConf), err)
	}

	// 2. Debian/Proxmox hooks.
	fhDeb := sys.NewFakeHost()
	fhDeb.MkdirAll("/etc/kernel/postinst.d", 0o755)
	fhDeb.MkdirAll("/etc/kernel/header_postinst.d", 0o755)
	fhDeb.MkdirAll("/etc/apt/apt.conf.d", 0o755)
	debRes, err := InstallKernelHooks(fhDeb, "/usr/local/bin")
	if err != nil {
		t.Fatalf("InstallKernelHooks Debian: %v", err)
	}
	if len(debRes.Installed) != 4 {
		t.Fatalf("expected 4 Debian hook files, got %v", debRes.Installed)
	}

	// 3. Fedora/Arch hooks (with postinst.d ALSO present + legacy 90-geforce-sriov.install cleanup).
	if KernelInstallHook != "/etc/kernel/install.d/45-geforce-sriov.install" {
		t.Fatalf("KernelInstallHook = %q, want 45-geforce-sriov.install", KernelInstallHook)
	}
	fhFedArch := sys.NewFakeHost()
	fhFedArch.MkdirAll("/etc/kernel/postinst.d", 0o755)
	fhFedArch.MkdirAll("/etc/kernel/install.d", 0o755)
	fhFedArch.AddFile(LegacyKernelInstallHook, "#!/bin/sh\n# legacy 0.6.1 hook\n")
	fhFedArch.MkdirAll("/etc/pacman.d", 0o755)
	faRes, err := InstallKernelHooks(fhFedArch, "/usr/local/bin")
	if err != nil {
		t.Fatalf("InstallKernelHooks Fedora/Arch: %v", err)
	}
	if _, err := fhFedArch.Stat(KernelInstallHook); err != nil {
		t.Fatalf("missing 45-geforce-sriov.install kernel-install hook when postinst.d also exists: %v", err)
	}
	if _, err := fhFedArch.Lstat(LegacyKernelInstallHook); err == nil {
		t.Fatalf("expected legacy %s removed on upgrade", LegacyKernelInstallHook)
	}
	if _, err := fhFedArch.Stat(PacmanHookPath); err != nil {
		t.Fatalf("missing pacman hook: %v", err)
	}
	if len(faRes.Installed) != 4 {
		t.Fatalf("expected 4 hook files (helper, postinst, kernel-install, pacman), got %v", faRes.Installed)
	}
}

func TestInstallDKMSLivepatch_ForceOnSourceChangeOrFlag(t *testing.T) {
	ctx := context.Background()
	kver := "7.0.14-16-pve"
	src := "/src/repo"
	ver := devices.Version

	newHost := func() *sys.FakeHost {
		fh := sys.NewFakeHost()
		fh.LookPaths["dkms"] = "/usr/sbin/dkms"
		fh.AddFile(src+"/kernel/geforce_sriov.c", "// livepatch v1\n")
		fh.AddFile(src+"/kernel/Kbuild", "obj-m := geforce_sriov.o\n")
		fh.AddFile(src+"/kernel/Makefile", "all:\n")
		fh.AddFile(src+"/kernel/dkms.conf", "PACKAGE_VERSION=\"@VERSION@\"\n")
		fh.AddFile(src+"/include/gs_devices.h", "// devices v1\n")
		return fh
	}

	findDKMSCall := func(t *testing.T, calls []sys.ExecCall, subcmd string) []string {
		t.Helper()
		for _, c := range calls {
			if c.Name == "dkms" && len(c.Args) > 0 && c.Args[0] == subcmd {
				return c.Args
			}
		}
		t.Fatalf("expected dkms %s call, got calls=%+v", subcmd, calls)
		return nil
	}

	hasArg := func(args []string, want string) bool {
		for _, a := range args {
			if a == want {
				return true
			}
		}
		return false
	}

	// Simulate an already-registered DKMS tree where `dkms add` exits 3 with "already".
	alreadyAddedExec := func(name string, args []string) (sys.ExecResult, error) {
		if name == "dkms" && len(args) > 0 && args[0] == "add" {
			return sys.ExecResult{
				ExitCode: 3,
				Stderr:   fmt.Sprintf("Error! DKMS tree already contains: %s-%s\n", DKMSModuleName, ver),
			}, fmt.Errorf("exit status 3")
		}
		return sys.ExecResult{ExitCode: 0}, nil
	}

	// 1. First install stages new files (changed=true) -> passes --force even with force=false.
	fh := newHost()
	if err := InstallDKMSLivepatch(ctx, fh, src, kver, false); err != nil {
		t.Fatalf("initial InstallDKMSLivepatch: %v", err)
	}
	if args := findDKMSCall(t, fh.Calls, "build"); !hasArg(args, "--force") {
		t.Fatalf("expected --force on initial dkms build (files newly staged), got %v", args)
	}
	if args := findDKMSCall(t, fh.Calls, "install"); !hasArg(args, "--force") {
		t.Fatalf("expected --force on initial dkms install (files newly staged), got %v", args)
	}

	// 2. Unchanged sources + force=false + existing DKMS tree -> NO --force on build or install.
	fh.Calls = nil
	fh.ExecHandler = alreadyAddedExec
	if err := InstallDKMSLivepatch(ctx, fh, src, kver, false); err != nil {
		t.Fatalf("idempotent InstallDKMSLivepatch: %v", err)
	}
	if args := findDKMSCall(t, fh.Calls, "build"); hasArg(args, "--force") {
		t.Fatalf("unexpected --force on unchanged dkms build with force=false: %v", args)
	}
	if args := findDKMSCall(t, fh.Calls, "install"); hasArg(args, "--force") {
		t.Fatalf("unexpected --force on unchanged dkms install with force=false: %v", args)
	}

	// 3. geforce_sriov.c bytes change + force=false + existing DKMS tree -> passes --force to build and install.
	fh.Calls = nil
	fh.AddFile(src+"/kernel/geforce_sriov.c", "// livepatch v2: updated fix\n")
	if err := InstallDKMSLivepatch(ctx, fh, src, kver, false); err != nil {
		t.Fatalf("source-changed InstallDKMSLivepatch: %v", err)
	}
	if args := findDKMSCall(t, fh.Calls, "build"); !hasArg(args, "--force") {
		t.Fatalf("expected --force on dkms build after geforce_sriov.c changed, got %v", args)
	}
	if args := findDKMSCall(t, fh.Calls, "install"); !hasArg(args, "--force") {
		t.Fatalf("expected --force on dkms install after geforce_sriov.c changed, got %v", args)
	}
	stagedC, err := fh.ReadFile("/usr/src/" + DKMSModuleName + "-" + ver + "/geforce_sriov.c")
	if err != nil || string(stagedC) != "// livepatch v2: updated fix\n" {
		t.Fatalf("expected updated geforce_sriov.c staged, got %q err=%v", string(stagedC), err)
	}

	// 4. Unchanged sources + force=true + existing DKMS tree -> passes --force to build and install.
	fh.Calls = nil
	if err := InstallDKMSLivepatch(ctx, fh, src, kver, true); err != nil {
		t.Fatalf("force=true InstallDKMSLivepatch: %v", err)
	}
	if args := findDKMSCall(t, fh.Calls, "build"); !hasArg(args, "--force") {
		t.Fatalf("expected --force on dkms build when force=true, got %v", args)
	}
	if args := findDKMSCall(t, fh.Calls, "install"); !hasArg(args, "--force") {
		t.Fatalf("expected --force on dkms install when force=true, got %v", args)
	}

	// 5. Real (non-"already") dkms add failure returns an error.
	fh.Calls = nil
	fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "dkms" && len(args) > 0 && args[0] == "add" {
			return sys.ExecResult{ExitCode: 1, Stderr: "Error! dkms.conf syntax error\n"}, nil
		}
		return sys.ExecResult{ExitCode: 0}, nil
	}
	if err := InstallDKMSLivepatch(ctx, fh, src, kver, false); err == nil {
		t.Fatalf("expected error on non-already dkms add failure")
	}
}

func TestPrepare_ActiveVFsAllowsDiskRebuildRefusesHostRunInstaller(t *testing.T) {
	ctx := context.Background()
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	cards := []CardInfo{{BDF: adaBDF, Device: devices.Entry(0x2783), FBTotalMiB: 12282}}
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF}

	// 1. Existing /usr/src/nvidia-620.70.04 with active VFs -> on-disk rebuild succeeds without touching live module.
	fh := setupFakeDriverHost(t, "7.0.14-16-pve", "620.70.04", ".ko")
	fh.AddFile("/sys/bus/pci/devices/0000:03:00.0/sriov_numvfs", "4\n")
	p := &fakePatcher{}
	res, err := Prepare(ctx, fh, PrepareOptions{
		Config:        cfg,
		Cards:         cards,
		DriverVersion: "620.70.04",
		HostRunPath:   "/var/lib/geforce-sriov/nvidia/NVIDIA-Linux-x86_64-620.70.04-vgpu-kvm.run",
		Patcher:       p,
		Rebuild:       true,
	})
	if err != nil {
		t.Fatalf("expected on-disk rebuild with existing DKMS source to succeed while VFs active, got: %v", err)
	}
	if res.AlreadyPrepared {
		t.Fatalf("expected Rebuild=true to perform rebuild")
	}

	// 2. Missing /usr/src/nvidia-620.70.04 with HostRunPath and active VFs -> refuses .run installer!
	fh2 := setupFakeDriverHost(t, "7.0.14-16-pve", "620.70.04", ".ko")
	fh2.AddFile("/sys/bus/pci/devices/0000:03:00.0/sriov_numvfs", "4\n")
	_, err = Prepare(ctx, fh2, PrepareOptions{
		Config:        cfg,
		Cards:         cards,
		DriverVersion: "620.99.01",
		HostRunPath:   "/tmp/NVIDIA-Linux-x86_64-620.99.01-vgpu-kvm.run",
		Patcher:       p,
	})
	if err == nil || !strings.Contains(err.Error(), "active VF") {
		t.Fatalf("expected active-VF refusal when HostRunPath would execute, got: %v", err)
	}
}

const sampleNVLinuxH = "" +
	"typedef struct\n" +
	"{\n" +
	"    nv_file_private_t nvfp;\n" +
	"    int open_rc;\n" +
	"    NV_STATUS adapter_status;\n" +
	"\n" +
	"    struct list_head entry;\n" +
	"} nv_linux_file_private_t;\n"

const sampleNVC = "" +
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
	"    struct pci_dev *pci_dev = to_pci_dev(dev);\n" +
	"    nv_linux_state_t *nvl = pci_get_drvdata(pci_dev);\n" +
	"    nv_state_t *nv = NV_STATE_PTR(nvl);\n" +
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

const sampleNVPciC = "" +
	"static void\n" +
	"nv_pci_shutdown(struct pci_dev *pci_dev)\n" +
	"{\n" +
	"    nv_linux_state_t *nvl = pci_get_drvdata(pci_dev);\n" +
	"    if (!nvl || (nvl->pci_dev != pci_dev))\n" +
	"        return;\n" +
	"}\n"

const sampleDRMC = "" +
	"#include <linux/pci.h>\n" +
	"#include <linux/workqueue.h>\n" +
	"#include <linux/sort.h>\n" +
	"\n" +
	"/*\n" +
	" * Commit fcd70cd36b9b (\"drm: Split out drm_probe_helper.h\")\n" +
	" */\n" +
	"\n\n\n" +
	"/*\n" +
	" * Helper function for allocate/register DRM device for given NVIDIA GPU ID.\n" +
	" */\n" +
	"void nv_drm_register_drm_device(const struct NvKmsKapiGpuInfo *gpu_info)\n" +
	"{\n" +
	"    struct device *device = gpu_info->gpuInfo.os_device_ptr;\n" +
	"    bool bus_is_pci;\n" +
	"\n" +
	"    DRM_DEBUG(\n" +
	"        \"Registering device for NVIDIA GPU ID 0x08%x\",\n" +
	"        gpu_info->gpuInfo.gpu_id);\n" +
	"}\n"

func sampleModesetC(is620 bool) string {
	perm := "0600"
	sig := "NvBool nvkms_open_gpu(NvU32 gpuId)"
	extra := ""
	if is620 {
		perm = "0644"
		sig = "NvBool nvkms_open_gpu(NvU32 gpuId, NvBool reset_aware)"
		extra = "\n#if IS_ENABLED(CONFIG_EXTCON_DISP_CABLE_STATE)\n#endif\n"
	}
	return fmt.Sprintf(`MODULE_PARM_DESC(debug, "Enable debug logging");
static int debug = 0;
module_param_named(debug, debug, int, %s);
%s
#if NVKMS_CONFIG_FILE_SUPPORTED
/* This parameter is used to find the dpy override conf file */
#define NVKMS_CONF_FILE_SPECIFIED (nvkms_conf != NULL)
#endif

%s
{
    nvidia_modeset_stack_ptr stack = NULL;
    NvBool ret;

    if (__rm_ops.alloc_stack(&stack) != 0) {
        return NV_FALSE;
    }
    return ret;
}
`, perm, extra, sig)
}

func addFakeGuestKernelTree(fh *sys.FakeHost, root, guestVer string, is620 bool) {
	kdir := filepath.Join(root, "kernel")
	fh.AddFile(filepath.Join(kdir, "Kbuild"), fmt.Sprintf("ccflags-y += -DNV_VERSION_STRING=\\\"%s\\\"\n", guestVer))
	fh.AddFile(filepath.Join(kdir, "common", "inc", "nvUnixVersion.h"), fmt.Sprintf("#define NV_VERSION_STRING %q\n", guestVer))
	fh.AddFile(filepath.Join(kdir, "common", "inc", "nv_common_utils.h"), "/* guest-only header */\n")
	fh.AddFile(filepath.Join(kdir, "header-presence-tests.mk"), "NV_HEADER_PRESENCE_TESTS = \\\n  drm/drm_client_setup.h \\\n  drm/clients/drm_fbdev_helper.h \\\n")
	fh.AddFile(filepath.Join(kdir, "conftest.sh"), "#!/bin/sh\nGRID_BUILD=1\n# vma_is_hugetlb\n")
	fh.AddFile(filepath.Join(kdir, "nvidia-uvm", "nvidia-uvm.Kbuild"), "obj-m += nvidia-uvm.o\n")
	fh.AddFile(filepath.Join(kdir, "nvidia-modeset", "nvidia-modeset.Kbuild"), "obj-m += nvidia-modeset.o\n")
	fh.AddFile(filepath.Join(kdir, "nvidia-modeset", "nvidia-modeset-linux.c"), sampleModesetC(is620))
	fh.AddFile(filepath.Join(kdir, "nvidia-modeset", "nv-modeset-kernel.o_binary"), "GUEST-NVKMS-CORE-"+guestVer)
	fh.AddFile(filepath.Join(kdir, "nvidia-drm", "nvidia-drm.Kbuild"), "obj-m += nvidia-drm.o\n")
	fh.AddFile(filepath.Join(kdir, "nvidia-drm", "nvidia-drm-drv.c"), sampleDRMC)
}

func makeFakeNVKMSTarGz(t *testing.T, ver string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	files := map[string]string{
		"open-gpu-kernel-modules-" + ver + "/version.mk":                  "NVIDIA_VERSION = " + ver + "\n",
		"open-gpu-kernel-modules-" + ver + "/src/nvidia-modeset/Makefile": "all:\n",
		"open-gpu-kernel-modules-" + ver + "/src/nvidia-modeset/pb.h":     "#define NVKMS_PB_MODE 0\n",
	}
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(body)),
		}); err != nil {
			t.Fatalf("tar header %s: %v", name, err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatalf("tar write %s: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestCompanionStaging_HostCUDA_ClientAccept_AndRebuildDiscovery(t *testing.T) {
	ctx := context.Background()
	fh := setupFakeDriverHost(t, "7.0.14-16-pve", "620.70.04", ".ko")
	srcBase := "/usr/src/nvidia-620.70.04"
	fh.AddFile(srcBase+"/common/inc/nv-linux.h", sampleNVLinuxH)
	fh.AddFile(srcBase+"/nvidia/nv.c", sampleNVC)
	fh.AddFile(srcBase+"/common/inc/nvUnixVersion.h", "#define NV_VERSION_STRING \"620.70.04\"\n")
	fh.AddFile(srcBase+"/header-presence-tests.mk", "NV_HEADER_PRESENCE_TESTS = \\\n  drm/drm_client_setup.h \\\n")
	fh.AddFile(srcBase+"/conftest.sh", "#!/bin/sh\nVGX_KVM_BUILD=1\n")

	guestRun := "/var/lib/geforce-sriov/nvidia/NVIDIA-Linux-x86_64-620.73.04-grid.run"
	fh.AddFileBytes(guestRun, []byte("#!/bin/sh\n"), 0o755)

	var seenUVM, seenGuestCommon, seenHostVerKept, seenClientAccept, seenConftestVGX, seenConftestNoGrid bool
	baseExec := fh.ExecEnvHandler
	fh.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
		if name == "sh" && len(args) >= 4 && args[0] == guestRun && args[1] == "--extract-only" && args[2] == "--target" {
			addFakeGuestKernelTree(fh, args[3], "620.73.04", true)
			return sys.ExecResult{}, nil
		}
		if name == "make" {
			if _, err := fh.Stat(filepath.Join(dir, "nvidia-uvm", "nvidia-uvm.Kbuild")); err == nil {
				seenUVM = true
			}
			if _, err := fh.Stat(filepath.Join(dir, "common", "inc", "nv_common_utils.h")); err == nil {
				seenGuestCommon = true
			}
			if b, err := fh.ReadFile(filepath.Join(dir, "common", "inc", "nvUnixVersion.h")); err == nil && strings.Contains(string(b), "620.70.04") {
				seenHostVerKept = true
			}
			if b, err := fh.ReadFile(filepath.Join(dir, "nvidia", "nv.c")); err == nil && strings.Contains(string(b), `#define GS_CLIENT_ACCEPT "620.73.04"`) {
				seenClientAccept = true
			}
			if b, err := fh.ReadFile(filepath.Join(dir, "conftest.sh")); err == nil {
				seenConftestVGX = strings.Contains(string(b), "VGX_KVM_BUILD=1") && strings.Contains(string(b), "vma_is_hugetlb")
				seenConftestNoGrid = !strings.Contains(string(b), "GRID_BUILD=1")
			}
		}
		return baseExec(env, dir, name, args)
	}

	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{bwBDF}
	cfg.HostCUDA = true
	cfg.HostDisplay = config.HostDisplayOff
	cards := []CardInfo{{BDF: bwBDF, Device: devices.Entry(0x2d04), FBTotalMiB: 16303}}

	patcher := &fakePatcher{}
	res, err := Prepare(ctx, fh, PrepareOptions{
		Config:            cfg,
		Cards:             cards,
		LinuxGuestRunPath: guestRun,
		LinuxGuestVersion: "620.73.04",
		Patcher:           patcher,
	})
	if err != nil {
		t.Fatalf("Prepare HostCUDA failed: %v", err)
	}
	if !seenUVM || !seenGuestCommon || !seenHostVerKept {
		t.Fatalf("companion staging flags: uvm=%v guestCommon=%v hostVerKept=%v", seenUVM, seenGuestCommon, seenHostVerKept)
	}
	if !seenConftestVGX || !seenConftestNoGrid {
		t.Fatalf("conftest merge flags: vgx+vma=%v noGrid=%v", seenConftestVGX, seenConftestNoGrid)
	}
	if !seenClientAccept || !res.Record.ClientAccept {
		t.Fatalf("expected client-accept.patch applied for HostCUDA-only build (seen=%v rec=%v)", seenClientAccept, res.Record.ClientAccept)
	}
	if len(patcher.lastABIMods) != 3 {
		t.Fatalf("expected ABICheck across nvidia + nvidia-vgpu-vfio + nvidia-uvm, got %v", patcher.lastABIMods)
	}
	if _, err := fh.Stat("/lib/modules/7.0.14-16-pve/updates/dkms/nvidia-uvm.ko"); err != nil {
		t.Fatalf("expected nvidia-uvm.ko installed: %v", err)
	}
	if res.Record.LinuxPkgPath != guestRun || res.Record.LinuxPkgVersion != "620.73.04" {
		t.Fatalf("BuildRecord LinuxPkg = (%q, %q), want (%q, 620.73.04)", res.Record.LinuxPkgPath, res.Record.LinuxPkgVersion, guestRun)
	}

	// Simulate future kernel update: rebuild without passing LinuxGuestRunPath or LinuxGuestVersion!
	newKver := "7.0.14-20-pve"
	fh.AddFile("/lib/modules/"+newKver+"/build/Makefile", "all:\n")
	fh.AddFile("/lib/modules/"+newKver+"/build/Module.symvers", "")
	seenUVM, seenClientAccept = false, false
	res2, err := Prepare(ctx, fh, PrepareOptions{
		Config:  cfg,
		Cards:   cards,
		Kernel:  newKver,
		Patcher: patcher,
		Rebuild: true,
	})
	if err != nil {
		t.Fatalf("rebuild for new kernel failed: %v", err)
	}
	if !seenUVM || !seenClientAccept || !res2.Record.ClientAccept {
		t.Fatalf("rebuild auto-discovery failed: uvm=%v clientAccept=%v rec=%v", seenUVM, seenClientAccept, res2.Record.ClientAccept)
	}
	if _, err := fh.Stat("/lib/modules/" + newKver + "/updates/dkms/nvidia-uvm.ko"); err != nil {
		t.Fatalf("expected nvidia-uvm.ko installed for new kernel %s: %v", newKver, err)
	}
}

func TestCompanionStaging_Display_R580OpenNVKMS_And_R620DirectGuest(t *testing.T) {
	ctx := context.Background()

	t.Run("R580_OpenNVKMS", func(t *testing.T) {
		fh := setupFakeDriverHost(t, "6.8.12-4-pve", "580.159.01", ".ko")
		fh.AddFile("/usr/src/nvidia-580.159.01/common/inc/nv-linux.h", sampleNVLinuxH)
		fh.AddFile("/usr/src/nvidia-580.159.01/nvidia/nv.c", sampleNVC)
		guestDir := "/tmp/guest-580"
		addFakeGuestKernelTree(fh, guestDir, "580.159.03", false)
		nvkmsTar := "/var/lib/geforce-sriov/inputs/open-gpu-kernel-modules-580.159.03.tar.gz"
		fh.AddFileBytes(nvkmsTar, makeFakeNVKMSTarGz(t, "580.159.03"), 0o644)

		var builtOpenNVKMS, drmStamped, gpuAllowApplied, clientAcceptApplied bool
		baseExec := fh.ExecEnvHandler
		fh.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
			if name == "make" && strings.HasSuffix(dir, "/src/nvidia-modeset") {
				fh.AddFile(filepath.Join(dir, "_out", "Linux_x86_64", "nv-modeset-kernel.o"), "OPEN-NVKMS-580.159.03")
				return sys.ExecResult{}, nil
			}
			if name == "make" {
				if b, err := fh.ReadFile(filepath.Join(dir, "nvidia-modeset", "nv-modeset-kernel.o_binary")); err == nil && string(b) == "OPEN-NVKMS-580.159.03" {
					builtOpenNVKMS = true
				}
				if b, err := fh.ReadFile(filepath.Join(dir, "nvidia-drm", "nvidia-drm.Kbuild")); err == nil && strings.Contains(string(b), "NVIDIA_DRM_VERSION_STRING := 580.159.03") {
					drmStamped = true
				}
				drmB, _ := fh.ReadFile(filepath.Join(dir, "nvidia-drm", "nvidia-drm-drv.c"))
				msB, _ := fh.ReadFile(filepath.Join(dir, "nvidia-modeset", "nvidia-modeset-linux.c"))
				gpuAllowApplied = strings.Contains(string(drmB), "gs_gpu_allow") && strings.Contains(string(msB), "gs_gpu_allow")
				nvB, _ := fh.ReadFile(filepath.Join(dir, "nvidia", "nv.c"))
				clientAcceptApplied = strings.Contains(string(nvB), `#define GS_CLIENT_ACCEPT "580.159.03"`)
			}
			return baseExec(env, dir, name, args)
		}

		adaBDF, _ := devices.ParsePF("0000:03:00.0")
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.HostDisplay = config.HostDisplayDesktop
		cfg.P2P = config.P2POff
		cards := []CardInfo{{BDF: adaBDF, Device: devices.Entry(0x2704), IsBootGPU: true, FBTotalMiB: 12282}}

		p := &fakePatcher{}
		res, err := Prepare(ctx, fh, PrepareOptions{
			Config:            cfg,
			Cards:             cards,
			LinuxGuestRunPath: guestDir,
			LinuxGuestVersion: "580.159.03",
			NVKMSSourcePath:   nvkmsTar,
			NVKMSVersion:      "580.159.03",
			Patcher:           p,
		})
		if err != nil {
			t.Fatalf("Prepare R580 open NVKMS failed: %v", err)
		}
		if !builtOpenNVKMS || !drmStamped || !gpuAllowApplied || !clientAcceptApplied {
			t.Fatalf("R580 flags: openNVKMS=%v drmStamped=%v gpuAllow=%v clientAccept=%v",
				builtOpenNVKMS, drmStamped, gpuAllowApplied, clientAcceptApplied)
		}
		if len(p.lastABIMods) != 4 || res.Record.NVKMSPath != nvkmsTar {
			t.Fatalf("R580 ABI/record mismatch: mods=%v nvkmsPath=%q", p.lastABIMods, res.Record.NVKMSPath)
		}
		for _, m := range []string{"nvidia.ko", "nvidia-vgpu-vfio.ko", "nvidia-modeset.ko", "nvidia-drm.ko"} {
			if _, err := fh.Stat("/lib/modules/6.8.12-4-pve/updates/dkms/" + m); err != nil {
				t.Fatalf("missing installed %s: %v", m, err)
			}
		}
	})

	t.Run("R620_DirectGuest_DisplayAndCUDA", func(t *testing.T) {
		fh := setupFakeDriverHost(t, "7.0.14-16-pve", "620.70.04", ".ko")
		fh.AddFile("/usr/src/nvidia-620.70.04/common/inc/nv-linux.h", sampleNVLinuxH)
		fh.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv.c", sampleNVC)
		guestDir := "/tmp/guest-620"
		addFakeGuestKernelTree(fh, guestDir, "620.73.04", true)

		var keptGuestNVKMS, drmStamped, gpuAllowApplied bool
		baseExec := fh.ExecEnvHandler
		fh.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
			if name == "make" {
				if b, err := fh.ReadFile(filepath.Join(dir, "nvidia-modeset", "nv-modeset-kernel.o_binary")); err == nil && string(b) == "GUEST-NVKMS-CORE-620.73.04" {
					keptGuestNVKMS = true
				}
				if b, err := fh.ReadFile(filepath.Join(dir, "nvidia-drm", "nvidia-drm.Kbuild")); err == nil && strings.Contains(string(b), "NVIDIA_DRM_VERSION_STRING := 620.73.04") {
					drmStamped = true
				}
				drmB, _ := fh.ReadFile(filepath.Join(dir, "nvidia-drm", "nvidia-drm-drv.c"))
				msB, _ := fh.ReadFile(filepath.Join(dir, "nvidia-modeset", "nvidia-modeset-linux.c"))
				gpuAllowApplied = strings.Contains(string(drmB), "gs_gpu_allow") && strings.Contains(string(msB), "gs_gpu_allow")
			}
			return baseExec(env, dir, name, args)
		}

		adaBDF, _ := devices.ParsePF("0000:03:00.0")
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.HostDisplay = config.HostDisplayConsole
		cfg.HostCUDA = true
		cards := []CardInfo{{BDF: adaBDF, Device: devices.Entry(0x2704), IsBootGPU: true, FBTotalMiB: 12282}}

		p := &fakePatcher{}
		_, err := Prepare(ctx, fh, PrepareOptions{
			Config:            cfg,
			Cards:             cards,
			LinuxGuestRunPath: guestDir,
			LinuxGuestVersion: "620.73.04",
			Patcher:           p,
		})
		if err != nil {
			t.Fatalf("Prepare R620 direct guest failed: %v", err)
		}
		if !keptGuestNVKMS || !drmStamped || !gpuAllowApplied {
			t.Fatalf("R620 direct flags: keptGuestNVKMS=%v drmStamped=%v gpuAllow=%v", keptGuestNVKMS, drmStamped, gpuAllowApplied)
		}
		if len(p.lastABIMods) != 5 {
			t.Fatalf("expected 5 modules in ABICheck (nvidia, vgpu-vfio, modeset, drm, uvm), got %v", p.lastABIMods)
		}
		for _, m := range []string{"nvidia.ko", "nvidia-vgpu-vfio.ko", "nvidia-modeset.ko", "nvidia-drm.ko", "nvidia-uvm.ko"} {
			if _, err := fh.Stat("/lib/modules/7.0.14-16-pve/updates/dkms/" + m); err != nil {
				t.Fatalf("missing installed %s: %v", m, err)
			}
		}
	})
}

func TestBuildPatchPlan_AllGenDefaultAndNativeProVFCountGating(t *testing.T) {
	pf, _ := devices.ParsePF("0000:04:00.0")
	pf2, _ := devices.ParsePF("0000:03:00.0")

	// 1. Blackwell-only host (ARI=on default, HostCUDA=on or off): omits both VFCountCfg
	//    and NeedVFCount, keeps HetShortfall/LiveMigration/DCUnlocks/BlackwellMIG ON on R620+,
	//    gates BlackwellMIG off on R580 or opt-out, and tracks KeepBootDisplay with HostDisplay.
	bwCard := CardInfo{BDF: pf, Device: devices.Entry(0x2d04), IsBootGPU: true}
	cfgCUDA := config.Default()
	cfgCUDA.BDFs = []devices.BDF{pf}
	cfgCUDA.HostCUDA = true
	pCUDA := BuildPatchPlan(620, []CardInfo{bwCard}, cfgCUDA)
	if pCUDA.NeedVFCount || pCUDA.VFCountCfg || pCUDA.KeepBootDisplay || !pCUDA.HetShortfall || !pCUDA.LiveMigration || !pCUDA.DCUnlocks || !pCUDA.BlackwellMIG {
		t.Fatalf("Blackwell HostCUDA plan = %+v, want VFCountCfg=false NeedVFCount=false KeepBootDisplay=false HetShortfall/LiveMigration/DCUnlocks/BlackwellMIG=true", pCUDA)
	}
	// Changing a Blackwell GPU's VF count must produce the exact same PatchPlan (handled by PCI helper module, no nvidia.ko rebuild).
	cfgCUDA8 := cfgCUDA
	cfgCUDA8.VFs = 8
	pCUDA8 := BuildPatchPlan(620, []CardInfo{bwCard}, cfgCUDA8)
	if pCUDA8 != pCUDA {
		t.Fatalf("Blackwell VF count change altered PatchPlan: 4=%+v vs 8=%+v", pCUDA, pCUDA8)
	}
	// Opting out of cfg.BlackwellMIG or running R580 sets BlackwellMIG=false on a selected Blackwell host.
	cfgMIGOff := cfgCUDA
	cfgMIGOff.BlackwellMIG = false
	if pMIG := BuildPatchPlan(620, []CardInfo{bwCard}, cfgMIGOff); pMIG.BlackwellMIG {
		t.Fatalf("expected BlackwellMIG=false when cfg.BlackwellMIG=false, got %+v", pMIG)
	}
	if pMIG580 := BuildPatchPlan(580, []CardInfo{bwCard}, cfgCUDA); pMIG580.BlackwellMIG {
		t.Fatalf("expected BlackwellMIG=false on R580 even with cfg.BlackwellMIG=true, got %+v", pMIG580)
	}

	// 2. HostDisplay=console or desktop sets KeepBootDisplay=true regardless of boot GPU generation.
	for _, mode := range []config.HostDisplayMode{config.HostDisplayConsole, config.HostDisplayDesktop} {
		cfgDisp := config.Default()
		cfgDisp.BDFs = []devices.BDF{pf}
		cfgDisp.HostDisplay = mode
		pDisp := BuildPatchPlan(620, []CardInfo{bwCard}, cfgDisp)
		if pDisp.NeedVFCount || pDisp.VFCountCfg || !pDisp.KeepBootDisplay {
			t.Fatalf("Blackwell HostDisplay=%s plan = %+v, want VFCountCfg=false NeedVFCount=false KeepBootDisplay=true", mode, pDisp)
		}
	}

	// 3a. ARI=on (0.6.0 default): VFCountCfg replaces legacy 4-byte vf-count, NeedVFCount is always false.
	for _, tc := range []struct {
		name           string
		card           CardInfo
		wantVFs        int
		wantVFCountCfg bool
	}{
		{"GeForce Ada RTX 4070 SUPER (4 VFs)", CardInfo{BDF: pf, Device: devices.Entry(0x2783)}, 4, true},
		{"GeForce Ada RTX 4070 SUPER (1 VF, hw=1)", CardInfo{BDF: pf, Device: devices.Entry(0x2783)}, 1, true},
		{"Offline/mocked Ada TotalVFs=0", CardInfo{BDF: pf, Device: devices.Device{ID: 0x2699, Generation: devices.GenAda, TotalVFs: 0}}, 4, true},
		{"Pro Ada RTX 6000 Ada (26b1, 8 VFs <= 32)", CardInfo{BDF: pf, Device: devices.Entry(0x26b1)}, 8, false},
		{"Pro Ada L4 (27b8, 24 VFs > 16)", CardInfo{BDF: pf, Device: devices.Entry(0x27b8)}, 24, true},
		{"Pro Ampere RTX A6000 (2230, 16 VFs <= 16)", CardInfo{BDF: pf, Device: devices.Entry(0x2230)}, 16, false},
		{"GeForce Ampere RTX 3090 (2204, 4 VFs <= 16)", CardInfo{BDF: pf, Device: devices.Entry(0x2204)}, 4, false},
		{"GeForce Ampere RTX 3090 (2204, 16 VFs <= 16)", CardInfo{BDF: pf, Device: devices.Entry(0x2204)}, 16, false},
		{"GeForce Ampere RTX 3090 (2204, 24 VFs > 16)", CardInfo{BDF: pf, Device: devices.Entry(0x2204)}, 24, true},
		{"Blackwell RTX 5060 Ti (2d04, 8 VFs)", CardInfo{BDF: pf, Device: devices.Entry(0x2d04)}, 8, false},
	} {
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pf}
		cfg.VFs = tc.wantVFs
		got := BuildPatchPlan(620, []CardInfo{tc.card}, cfg)
		if got.VFCountCfg != tc.wantVFCountCfg || got.NeedVFCount {
			t.Errorf("%s (ARI=on): VFCountCfg=%v NeedVFCount=%v, want VFCountCfg=%v NeedVFCount=false (plan=%+v)",
				tc.name, got.VFCountCfg, got.NeedVFCount, tc.wantVFCountCfg, got)
		}
	}

	// 3b. Legacy non-ARI fallback (!cfg.ARI): NeedVFCount=true by default, VFCountCfg=false;
	//     NeedVFCount=false ONLY when a selected native Pro Ampere/Ada card (hwTotalVFs > 4 && !NeedsCapReveal)
	//     is present and no selected Ampere/Ada card needs vf-count.
	for _, tc := range []struct {
		name        string
		card        CardInfo
		wantVFCount bool
	}{
		{"GeForce Ada RTX 4070 SUPER", CardInfo{BDF: pf, Device: devices.Entry(0x2783)}, true},
		{"Offline/mocked Ada TotalVFs=0", CardInfo{BDF: pf, Device: devices.Device{ID: 0x2699, Generation: devices.GenAda, TotalVFs: 0}}, true},
		{"Pro Ada RTX 6000 Ada (26b1)", CardInfo{BDF: pf, Device: devices.Entry(0x26b1)}, false},
		{"Pro Ada L40 (26b5)", CardInfo{BDF: pf, Device: devices.Entry(0x26b5)}, false},
		{"Pro Ada L40S (26b9)", CardInfo{BDF: pf, Device: devices.Entry(0x26b9)}, false},
		{"Pro Ada L4 (27b8)", CardInfo{BDF: pf, Device: devices.Entry(0x27b8)}, false},
		{"Pro Ada RTX 2000 Ada (28b0)", CardInfo{BDF: pf, Device: devices.Entry(0x28b0)}, false},
		{"Pro Ada live HWTotalVFs=16", CardInfo{BDF: pf, Device: devices.Entry(0x27b1), HWTotalVFs: 16}, false},
		{"Pro Ampere RTX A6000 (2230)", CardInfo{BDF: pf, Device: devices.Entry(0x2230)}, false},
		{"Pro Ampere A40 (2235)", CardInfo{BDF: pf, Device: devices.Entry(0x2235)}, false},
		{"Pro Ampere A10 (2236)", CardInfo{BDF: pf, Device: devices.Entry(0x2236)}, false},
		{"GeForce Ampere RTX 3090 (2204, needs cap reveal)", CardInfo{BDF: pf, Device: devices.Entry(0x2204)}, true},
		{"Blackwell RTX 5060 Ti (2d04)", CardInfo{BDF: pf, Device: devices.Entry(0x2d04)}, true},
	} {
		cfg := config.Default()
		cfg.ARI = false
		cfg.BDFs = []devices.BDF{pf}
		cfg.VFs = 4
		got := BuildPatchPlan(620, []CardInfo{tc.card}, cfg)
		if got.NeedVFCount != tc.wantVFCount || got.VFCountCfg {
			t.Errorf("%s (ARI=off): NeedVFCount=%v VFCountCfg=%v, want NeedVFCount=%v VFCountCfg=false (plan=%+v)",
				tc.name, got.NeedVFCount, got.VFCountCfg, tc.wantVFCount, got)
		}
	}

	// 4. Mixed Pro Ada + GeForce Ada:
	//    - ARI=on: uses VFCountCfg=true, NeedVFCount=false, and emits ZERO VFCountClampWarnings!
	//    - ARI=off: uses NeedVFCount=true when GeForce Ada asks for 4 VFs (and emits clamp warning),
	//      or NeedVFCount=false when GeForce Ada asks for 1 VF.
	proAda := CardInfo{BDF: pf, Device: devices.Entry(0x26b1), HWTotalVFs: 32}
	gfAda := CardInfo{BDF: pf2, Device: devices.Entry(0x2783), HWTotalVFs: 1}
	cfgMix := config.Default()
	cfgMix.BDFs = []devices.BDF{pf, pf2}
	cfgMix.VFsPerCard[pf] = 8
	cfgMix.VFsPerCard[pf2] = 4
	if got := BuildPatchPlan(620, []CardInfo{proAda, gfAda}, cfgMix); !got.VFCountCfg || got.NeedVFCount {
		t.Fatalf("mixed Pro Ada + GeForce Ada (ARI=on): expected VFCountCfg=true NeedVFCount=false, got %+v", got)
	}
	if warns := VFCountClampWarnings([]CardInfo{proAda, gfAda}, cfgMix); len(warns) != 0 {
		t.Fatalf("expected zero VFCountClampWarnings when ARI=on (vf-count-cfg), got %v", warns)
	}

	cfgMixNoARI := cfgMix
	cfgMixNoARI.ARI = false
	if got := BuildPatchPlan(620, []CardInfo{proAda, gfAda}, cfgMixNoARI); !got.NeedVFCount || got.VFCountCfg {
		t.Fatalf("mixed Pro Ada + GeForce Ada (ARI=off, 4 VFs): expected NeedVFCount=true VFCountCfg=false, got %+v", got)
	}
	if warns := VFCountClampWarnings([]CardInfo{proAda, gfAda}, cfgMixNoARI); len(warns) == 0 {
		t.Fatalf("expected VFCountClampWarnings when ARI=off on mixed Pro Ada (8) + GeForce Ada (4)")
	}
	cfgMixNoARI.VFsPerCard = map[devices.BDF]int{pf: 8, pf2: 1}
	if got := BuildPatchPlan(620, []CardInfo{proAda, gfAda}, cfgMixNoARI); got.NeedVFCount || got.VFCountCfg {
		t.Fatalf("mixed Pro Ada + GeForce Ada (ARI=off, 1 VF): expected NeedVFCount=false VFCountCfg=false, got %+v", got)
	}

	// 5. SyncModprobe ALWAYS writes Rm4598628=0xbf5ae9c6 even on Ada/Ampere-only hosts.
	fh := sys.NewFakeHost()
	cfgAdaOnly := config.Default()
	cfgAdaOnly.BDFs = []devices.BDF{pf2}
	mpRes, err := SyncModprobe(fh, cfgAdaOnly)
	if err != nil {
		t.Fatalf("SyncModprobe Ada-only: %v", err)
	}
	if len(mpRes.Warnings) > 0 {
		t.Fatalf("unexpected modprobe warnings: %v", mpRes.Warnings)
	}
	regConf, err := fh.ReadFile(ModprobeRegistryPath)
	if err != nil || !strings.Contains(string(regConf), BlackwellRegistryDword) {
		t.Fatalf("SyncModprobe must always write %s on CPU-RM, got %q (err=%v)", BlackwellRegistryDword, string(regConf), err)
	}
}

func TestPatchsetHash_EmbeddedSourcePatchesInvalidateCache(t *testing.T) {
	ctx := context.Background()
	fh := setupFakeDriverHost(t, "7.0.14-16-pve", "620.70.04", ".ko")
	fh.AddFile("/usr/src/nvidia-620.70.04/common/inc/nv-linux.h", sampleNVLinuxH)
	fh.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv.c", sampleNVC)
	guestDir := "/tmp/guest-srcpatch"
	addFakeGuestKernelTree(fh, guestDir, "620.73.04", true)

	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{bwBDF}
	cfg.HostCUDA = true
	cfg.HostDisplay = config.HostDisplayConsole
	cards := []CardInfo{{BDF: bwBDF, Device: devices.Entry(0x2d04), IsBootGPU: true, FBTotalMiB: 16303}}

	// Unit test ComputeSourcePatchesHash + CombinePatchsetHash directly.
	clientPatchV1, err := defaultSourcePatchReader("client-accept.patch")
	if err != nil {
		t.Fatalf("read embedded client-accept.patch: %v", err)
	}
	gpuAllowPatchV1, err := defaultSourcePatchReader("gpu-allow.patch")
	if err != nil {
		t.Fatalf("read embedded gpu-allow.patch: %v", err)
	}

	openCPatchV1, err := defaultSourcePatchReader("cprm-nostall-nvc.patch")
	if err != nil {
		t.Fatalf("read embedded cprm-nostall-nvc.patch: %v", err)
	}
	hagsGFXPWFIPatchV1, err := defaultSourcePatchReader("hags-gb20x-gfxp-wfi.patch")
	if err != nil {
		t.Fatalf("read embedded hags-gb20x-gfxp-wfi.patch: %v", err)
	}
	osFreeMemPatchV1, err := defaultSourcePatchReader("os-free-mem-vmalloc-guard.patch")
	if err != nil {
		t.Fatalf("read embedded os-free-mem-vmalloc-guard.patch: %v", err)
	}
	vgpuVFIOPatchV1, err := defaultSourcePatchReader("vgpu-vfio-default-params.patch")
	if err != nil {
		t.Fatalf("read embedded vgpu-vfio-default-params.patch: %v", err)
	}
	vgpuVFIOMigStateV1, err := defaultSourcePatchReader("vgpu-vfio-mig-state.patch")
	if err != nil {
		t.Fatalf("read embedded vgpu-vfio-mig-state.patch: %v", err)
	}

	patches := map[string][]byte{
		"client-accept.patch":             clientPatchV1,
		"gpu-allow.patch":                 gpuAllowPatchV1,
		"cprm-nostall-nvc.patch":          openCPatchV1,
		"hags-gb20x-gfxp-wfi.patch":       hagsGFXPWFIPatchV1,
		"os-free-mem-vmalloc-guard.patch": osFreeMemPatchV1,
		"vgpu-vfio-default-params.patch":  vgpuVFIOPatchV1,
		"vgpu-vfio-mig-state.patch":       vgpuVFIOMigStateV1,
	}
	reader := func(name string) ([]byte, error) {
		return patches[name], nil
	}

	hBase := CombinePatchsetHash("binhash", ComputeSourcePatchesHash(cfg, "620.70.04", "620.73.04", reader))
	patches["client-accept.patch"] = append(append([]byte(nil), clientPatchV1...), []byte("\n")...)
	hClientChanged := CombinePatchsetHash("binhash", ComputeSourcePatchesHash(cfg, "620.70.04", "620.73.04", reader))
	if hClientChanged == hBase {
		t.Fatalf("changing client-accept.patch did not change patchset_sha256")
	}
	patches["client-accept.patch"] = clientPatchV1
	patches["gpu-allow.patch"] = append(append([]byte(nil), gpuAllowPatchV1...), []byte("\n")...)
	hGPUAllowChanged := CombinePatchsetHash("binhash", ComputeSourcePatchesHash(cfg, "620.70.04", "620.73.04", reader))
	if hGPUAllowChanged == hBase {
		t.Fatalf("changing gpu-allow.patch did not change patchset_sha256")
	}
	patches["gpu-allow.patch"] = gpuAllowPatchV1
	patches["hags-gb20x-gfxp-wfi.patch"] = append(append([]byte(nil), hagsGFXPWFIPatchV1...), []byte("\n")...)
	hHagsGFXPChanged := CombinePatchsetHash("binhash", ComputeSourcePatchesHash(cfg, "620.70.04", "620.73.04", reader))
	if hHagsGFXPChanged == hBase {
		t.Fatalf("changing hags-gb20x-gfxp-wfi.patch did not change patchset_sha256")
	}
	patches["hags-gb20x-gfxp-wfi.patch"] = hagsGFXPWFIPatchV1
	patches["os-free-mem-vmalloc-guard.patch"] = append(append([]byte(nil), osFreeMemPatchV1...), []byte("\n")...)
	hOSFreeMemChanged := CombinePatchsetHash("binhash", ComputeSourcePatchesHash(cfg, "620.70.04", "620.73.04", reader))
	if hOSFreeMemChanged == hBase {
		t.Fatalf("changing os-free-mem-vmalloc-guard.patch did not change patchset_sha256")
	}
	patches["os-free-mem-vmalloc-guard.patch"] = osFreeMemPatchV1
	patches["vgpu-vfio-default-params.patch"] = append(append([]byte(nil), vgpuVFIOPatchV1...), []byte("\n")...)
	hVFIOChanged := CombinePatchsetHash("binhash", ComputeSourcePatchesHash(cfg, "620.70.04", "620.73.04", reader))
	if hVFIOChanged == hBase {
		t.Fatalf("changing vgpu-vfio-default-params.patch did not change patchset_sha256")
	}
	patches["vgpu-vfio-default-params.patch"] = vgpuVFIOPatchV1
	patches["vgpu-vfio-mig-state.patch"] = append(append([]byte(nil), vgpuVFIOMigStateV1...), []byte("\n")...)
	hVFIOMigChanged := CombinePatchsetHash("binhash", ComputeSourcePatchesHash(cfg, "620.70.04", "620.73.04", reader))
	if hVFIOMigChanged == hBase {
		t.Fatalf("changing vgpu-vfio-mig-state.patch did not change patchset_sha256")
	}
	patches["vgpu-vfio-mig-state.patch"] = vgpuVFIOMigStateV1

	// End-to-end Prepare fast-path cache invalidation when client-accept.patch changes.
	p := &fakePatcher{}
	res1, err := Prepare(ctx, fh, PrepareOptions{
		Config:            cfg,
		Cards:             cards,
		LinuxGuestRunPath: guestDir,
		LinuxGuestVersion: "620.73.04",
		Patcher:           p,
		SourcePatchReader: reader,
	})
	if err != nil {
		t.Fatalf("Prepare #1 failed: %v", err)
	}
	if res1.Record.SourcePatchesSHA256 == "" || res1.Record.PatchsetSHA256 == "deadbeef0123456789" {
		t.Fatalf("expected source patch hash folded into BuildRecord, got %+v", res1.Record)
	}

	// Same patches -> fast-path hit.
	res2, err := Prepare(ctx, fh, PrepareOptions{
		Config:            cfg,
		Cards:             cards,
		LinuxGuestRunPath: guestDir,
		LinuxGuestVersion: "620.73.04",
		Patcher:           p,
		SourcePatchReader: reader,
	})
	if err != nil || !res2.AlreadyPrepared || p.patchObjCalls != 1 {
		t.Fatalf("expected fast-path hit with unchanged patches, got already=%v calls=%d err=%v", res2.AlreadyPrepared, p.patchObjCalls, err)
	}

	// Updated client-accept.patch -> cache invalidated, automatic rebuild with new patchset_sha256.
	patches["client-accept.patch"] = append([]byte("# updated client-accept\n"), clientPatchV1...)
	res3, err := Prepare(ctx, fh, PrepareOptions{
		Config:            cfg,
		Cards:             cards,
		LinuxGuestRunPath: guestDir,
		LinuxGuestVersion: "620.73.04",
		Patcher:           p,
		SourcePatchReader: reader,
	})
	if err != nil || res3.AlreadyPrepared || p.patchObjCalls != 2 {
		t.Fatalf("expected automatic rebuild after client-accept.patch change, got already=%v calls=%d err=%v", res3.AlreadyPrepared, p.patchObjCalls, err)
	}
	if res3.Record.PatchsetSHA256 == res1.Record.PatchsetSHA256 {
		t.Fatalf("expected patchset_sha256 to change after client-accept.patch edit")
	}
}

func TestCompareText_UnconditionalOnNVKernelObj(t *testing.T) {
	ctx := context.Background()
	fh := setupFakeDriverHost(t, "7.0.14-16-pve", "620.70.04", ".ko")
	fh.AddFile("/usr/src/nvidia-620.70.04/common/inc/nv-linux.h", sampleNVLinuxH)
	fh.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv.c", sampleNVC)
	// Remove pre-existing stock nvidia.ko so ONLY the pre-kbuild nv-kernel.o_binary CompareText runs.
	_ = fh.Remove("/lib/modules/7.0.14-16-pve/updates/dkms/nvidia.ko")
	guestDir := "/tmp/guest-cmptext"
	addFakeGuestKernelTree(fh, guestDir, "620.73.04", true)

	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{bwBDF}
	cfg.HostCUDA = true
	cards := []CardInfo{{BDF: bwBDF, Device: devices.Entry(0x2d04), FBTotalMiB: 16303}}

	// 1. Even with clientAcceptApplied=true and no prior stock nvidia.ko, CompareText MUST run on nv-kernel.o_binary.
	p := &fakePatcher{}
	res, err := Prepare(ctx, fh, PrepareOptions{
		Config:            cfg,
		Cards:             cards,
		LinuxGuestRunPath: guestDir,
		LinuxGuestVersion: "620.73.04",
		Patcher:           p,
	})
	if err != nil {
		t.Fatalf("Prepare failed: %v", err)
	}
	if !res.Record.ClientAccept || p.compareCalls != 1 {
		t.Fatalf("expected CompareText called once on nv-kernel.o_binary even with clientAcceptApplied=true, got clientAccept=%v compareCalls=%d",
			res.Record.ClientAccept, p.compareCalls)
	}

	// 2. If CompareText fails on nv-kernel.o_binary, Prepare aborts before kbuild.
	makeCalled := false
	baseExec := fh.ExecEnvHandler
	fh.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
		if name == "make" {
			makeCalled = true
		}
		return baseExec(env, dir, name, args)
	}
	pFail := &fakePatcher{failCompare: fmt.Errorf("unexpected .text byte")}
	_, err = Prepare(ctx, fh, PrepareOptions{
		Config:            cfg,
		Cards:             cards,
		LinuxGuestRunPath: guestDir,
		LinuxGuestVersion: "620.73.04",
		Patcher:           pFail,
		Rebuild:           true,
	})
	if err == nil || !strings.Contains(err.Error(), "nv-kernel.o_binary") {
		t.Fatalf("expected nv-kernel.o_binary CompareText failure, got %v", err)
	}
	if makeCalled {
		t.Fatalf("kbuild make must not run when nv-kernel.o_binary CompareText fails")
	}
}

func TestScaleVGPUConfigXML_DropsOrphanedMIGProfiles(t *testing.T) {
	// Realistic R620 Blackwell XML containing 96Q (maxInstancePerGI=1, id=1544 -> group 0),
	// orphaned MIG DC-1-2Q (gpuInstanceSize=1, maxInstancePerGI=12, id=1540 -> group 0),
	// and non-MIG Q profiles 2Q/3Q/4Q/6Q/8Q/12Q (gpuInstanceSize=0).
	stockXML := `<?xml version="1.0" encoding="utf-8"?>
<vgpuconfig>
  <vgpuType id="1518" name="NVIDIA RTX PRO 6000 Blackwell-2Q"><profileSize>0x80000000</profileSize><framebuffer>0x74000000</framebuffer><fbReservation>0xc000000</fbReservation><gpuInstanceSize>0</gpuInstanceSize><maxInstancePerGI>0</maxInstancePerGI></vgpuType>
  <vgpuType id="1519" name="NVIDIA RTX PRO 6000 Blackwell-3Q"><profileSize>0xc0000000</profileSize><framebuffer>0xb0000000</framebuffer><fbReservation>0x10000000</fbReservation><gpuInstanceSize>0</gpuInstanceSize><maxInstancePerGI>0</maxInstancePerGI></vgpuType>
  <vgpuType id="1520" name="NVIDIA RTX PRO 6000 Blackwell-4Q"><profileSize>0x100000000</profileSize><framebuffer>0xec000000</framebuffer><fbReservation>0x14000000</fbReservation><gpuInstanceSize>0</gpuInstanceSize><maxInstancePerGI>0</maxInstancePerGI></vgpuType>
  <vgpuType id="1521" name="NVIDIA RTX PRO 6000 Blackwell-6Q"><profileSize>0x180000000</profileSize><framebuffer>0x164000000</framebuffer><fbReservation>0x1c000000</fbReservation><gpuInstanceSize>0</gpuInstanceSize><maxInstancePerGI>0</maxInstancePerGI></vgpuType>
  <vgpuType id="1522" name="NVIDIA RTX PRO 6000 Blackwell-8Q"><profileSize>0x200000000</profileSize><framebuffer>0x1dc000000</framebuffer><fbReservation>0x24000000</fbReservation><gpuInstanceSize>0</gpuInstanceSize><maxInstancePerGI>0</maxInstancePerGI></vgpuType>
  <vgpuType id="1523" name="NVIDIA RTX PRO 6000 Blackwell-12Q"><profileSize>0x300000000</profileSize><framebuffer>0x2cc000000</framebuffer><fbReservation>0x34000000</fbReservation><gpuInstanceSize>0</gpuInstanceSize><maxInstancePerGI>0</maxInstancePerGI></vgpuType>
  <vgpuType id="1540" name="NVIDIA RTX PRO 6000 Blackwell-DC-1-2Q"><profileSize>0x80000000</profileSize><framebuffer>0x74000000</framebuffer><fbReservation>0xc000000</fbReservation><gpuInstanceSize>1</gpuInstanceSize><maxInstancePerGI>12</maxInstancePerGI></vgpuType>
  <vgpuType id="1544" name="NVIDIA RTX PRO 6000 Blackwell-96Q"><profileSize>0x1800000000</profileSize><framebuffer>0x1700000000</framebuffer><fbReservation>0x100000000</fbReservation><gpuInstanceSize>0</gpuInstanceSize><maxInstancePerGI>1</maxInstancePerGI></vgpuType>
  <pgpu fractionalMultiVgpu="1" hostVgpuMode="sriov">
    <devId vendorId="0x10DE" deviceId="0x2BB5" subsystemVendorId="0x10DE" subsystemId="0x204E"/>
    <supportedVgpu vgpuId="1518"><maxVgpus>32</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="1519"><maxVgpus>32</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="1520"><maxVgpus>24</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="1521"><maxVgpus>16</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="1522"><maxVgpus>12</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="1523"><maxVgpus>8</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="1540"><maxVgpus>12</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="1544"><maxVgpus>1</maxVgpus></supportedVgpu>
  </pgpu>
</vgpuconfig>`

	pf, _ := devices.ParsePF("0000:04:00.0")
	// 16 GiB card (RTX 5060 Ti): 96Q is dropped by VRAM -> orphaned DC-1-2Q (1540) MUST be dropped;
	// all 6 non-MIG Q profiles (1518..1523) MUST be preserved!
	card16 := CardInfo{BDF: pf, Device: devices.Entry(0x2d04), FBTotalMiB: 16303}
	res16, err := ScaleVGPUConfigXML([]byte(stockXML), []CardInfo{card16})
	if err != nil {
		t.Fatalf("ScaleVGPUConfigXML 16GiB failed: %v", err)
	}
	xml16 := string(res16.XML)
	if strings.Contains(xml16, `vgpuId="1540"`) {
		t.Fatalf("expected orphaned MIG profile DC-1-2Q (1540) dropped on 16 GiB card:\n%s", xml16)
	}
	if strings.Contains(xml16, `vgpuId="1544"`) {
		t.Fatalf("expected 96Q (1544) dropped on 16 GiB card:\n%s", xml16)
	}
	for _, wantID := range []string{"1518", "1519", "1520", "1521", "1522", "1523"} {
		if !strings.Contains(xml16, `vgpuId="`+wantID+`"`) {
			t.Fatalf("expected non-MIG Q profile %s preserved on 16 GiB card:\n%s", wantID, xml16)
		}
	}
	if res16.Sections[0].Kept != 6 || res16.Sections[0].Dropped != 2 {
		t.Fatalf("16 GiB section counts = kept %d dropped %d, want kept 6 dropped 2",
			res16.Sections[0].Kept, res16.Sections[0].Dropped)
	}

	// 96 GiB card: 96Q (maxInstancePerGI=1, group 0) survives -> DC-1-2Q (1540) is NOT orphaned and is kept.
	card96 := CardInfo{BDF: pf, Device: devices.Entry(0x2bb5), FBTotalMiB: 98304}
	res96, err := ScaleVGPUConfigXML([]byte(stockXML), []CardInfo{card96})
	if err != nil {
		t.Fatalf("ScaleVGPUConfigXML 96GiB failed: %v", err)
	}
	if !strings.Contains(string(res96.XML), `vgpuId="1540"`) || !strings.Contains(string(res96.XML), `vgpuId="1544"`) {
		t.Fatalf("expected MIG profile 1540 preserved when group anchor 1544 survives on 96 GiB card:\n%s", string(res96.XML))
	}
}

func TestP2PModprobeMergeAndPrepareGating(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	bwBDF, _ := devices.ParsePF("0000:04:00.0")

	adaCard := CardInfo{
		BDF:        adaBDF,
		Device:     devices.Entry(0x2783), // RTX 4070 SUPER 12 GiB
		FBTotalMiB: 12282,
		BAR1Size:   uint64(16) << 30, // 16 GiB BAR1 > 12 GiB VRAM -> AUTO fits
	}
	bwCard := CardInfo{
		BDF:        bwBDF,
		Device:     devices.Entry(0x2d04), // RTX 5060 Ti 16 GiB
		FBTotalMiB: 16311,
		BAR1Size:   uint64(16) << 30, // 16 GiB BAR1 == 16 GiB VRAM -> needs 113 MiB bump
	}

	// 1. ComputeStaticBar1RsvdMB math.
	if r := ComputeStaticBar1RsvdMB(adaCard.BAR1Size, adaCard.FBTotalMiB); r != 0 {
		t.Fatalf("AD104 16G BAR1 / 12G VRAM rsvd = %d, want 0", r)
	}
	if r := ComputeStaticBar1RsvdMB(bwCard.BAR1Size, bwCard.FBTotalMiB); r != 113 {
		t.Fatalf("GB206 16G BAR1 / 16G VRAM rsvd = %d, want 113", r)
	}
	if r := ComputeStaticBar1RsvdMB(uint64(16)<<30, 16384); r != 113 {
		t.Fatalf("16G BAR1 / nominal 16384 MiB VRAM rsvd = %d, want 113", r)
	}
	if r := ComputeStaticBar1RsvdMB(uint64(256)<<20, 16311); r != 0 {
		t.Fatalf("256 MiB BAR1 (ReBAR off) rsvd = %d, want 0", r)
	}

	// 2. p2p=off emits zero P2P registry dwords and zero ForceP2P.
	fhOff := sys.NewFakeHost()
	cfgOff := config.Default()
	cfgOff.BDFs = []devices.BDF{adaBDF, bwBDF}
	cfgOff.P2P = config.P2POff
	if _, err := SyncModprobe(fhOff, cfgOff, adaCard, bwCard); err != nil {
		t.Fatalf("SyncModprobe(off): %v", err)
	}
	regOff, _ := fhOff.ReadFile(ModprobeRegistryPath)
	if strings.Contains(string(regOff), "RMPcieP2PType") || strings.Contains(string(regOff), "RMForceStaticBar1") || strings.Contains(string(regOff), "ForceP2P") {
		t.Fatalf("p2p=off must not emit P2P dwords, got:\n%s", string(regOff))
	}

	// 3. p2p=cross + per-device equal-share scheduler on 04:00.0 merges RmPVMRL AND static-BAR1
	// onto a SINGLE pci=0000:04:00.0 clause (zero duplicate pci= entries, zero ForceP2P=0x211!).
	fhOn := sys.NewFakeHost()
	fhOn.AddFile("/etc/modprobe.d/zz-user.conf", "options nvidia NVreg_RegistryDwordsPerDevice=\"pci=0000:04:00.0;ForceP2P=0x211\"\n")
	cfgCross := config.Default()
	cfgCross.BDFs = []devices.BDF{adaBDF, bwBDF}
	cfgCross.P2P = config.P2PCross
	cfgCross.SchedulerPerCard[bwBDF] = config.SchedEqualShare
	mpRes, err := SyncModprobe(fhOn, cfgCross, adaCard, bwCard)
	if err != nil {
		t.Fatalf("SyncModprobe(cross): %v", err)
	}
	regCrossBytes, _ := fhOn.ReadFile(ModprobeRegistryPath)
	regCross := string(regCrossBytes)
	wantGlobal := `options nvidia NVreg_RegistryDwords="Rm4598628=0xbf5ae9c6;RMPcieP2PType=1;RMForceStaticBar1=1"`
	if !strings.Contains(regCross, wantGlobal) {
		t.Fatalf("missing global P2P dwords %q in:\n%s", wantGlobal, regCross)
	}
	if strings.Contains(regCross, "ForceP2P=") {
		t.Fatalf("geforce-sriov-registry.conf must NEVER emit ForceP2P=, got:\n%s", regCross)
	}
	wantPerDev := `options nvidia NVreg_RegistryDwordsPerDevice="pci=0000:04:00.0;RmPVMRL=0x00000001;RMForceStaticBar1=1;RMIncreaseRsvdMemorySizeMB=113;RMPcieP2PType=1"`
	if !strings.Contains(regCross, wantPerDev) {
		t.Fatalf("expected merged per-device line %q, got:\n%s", wantPerDev, regCross)
	}
	if strings.Count(regCross, "pci=0000:04:00.0") != 1 {
		t.Fatalf("duplicate pci=0000:04:00.0 clause in:\n%s", regCross)
	}
	foundForceWarn := false
	for _, w := range mpRes.Warnings {
		if strings.Contains(w, "ForceP2P=") {
			foundForceWarn = true
		}
	}
	if !foundForceWarn {
		t.Fatalf("expected warning for external ForceP2P= file, got %v", mpRes.Warnings)
	}

	// 4. Prepare on R580:
	//    - p2p=cross refuses cleanly (cross-gen P2P requires R620+).
	//    - p2p=on (D-DEFAULT-DC-WS default) gracefully skips R620 P2P kernel edits with a clear warning
	//      and does not emit R620 P2P modprobe dwords.
	//    On R620, p2p=on succeeds, records p2p in BuildRecord, and invalidates fast-path on on->cross.
	fh580 := setupFakeDriverHost(t, "6.8.12-pve", "580.159.01", ".ko")
	cfg580Cross := config.Default()
	cfg580Cross.BDFs = []devices.BDF{adaBDF, bwBDF}
	cfg580Cross.P2P = config.P2PCross
	if _, err := Prepare(context.Background(), fh580, PrepareOptions{
		Config:  cfg580Cross,
		Cards:   []CardInfo{adaCard, bwCard},
		Patcher: &fakePatcher{},
	}); err == nil || !strings.Contains(err.Error(), "R620+") {
		t.Fatalf("Prepare(580, p2p=cross) err = %v, want explicit R620+ refusal", err)
	}

	fp580 := &fakePatcher{}
	cfg580On := config.Default()
	cfg580On.BDFs = []devices.BDF{adaBDF, bwBDF}
	cfg580On.P2P = config.P2POn
	res580, err := Prepare(context.Background(), fh580, PrepareOptions{
		Config:  cfg580On,
		Cards:   []CardInfo{adaCard, bwCard},
		Patcher: fp580,
	})
	if err != nil {
		t.Fatalf("Prepare(580, p2p=on) should gracefully skip P2P on R580, got err=%v", err)
	}
	if fp580.lastPlan.P2P != config.P2POff || res580.Record.P2P != config.P2POff {
		t.Fatalf("Prepare(580, p2p=on) plan.P2P=%q rec.P2P=%q, want %q", fp580.lastPlan.P2P, res580.Record.P2P, config.P2POff)
	}
	sawR580P2PWarn := false
	for _, w := range res580.Warnings {
		if strings.Contains(w, "skipping P2P kernel edits on R580") {
			sawR580P2PWarn = true
		}
	}
	if !sawR580P2PWarn {
		t.Fatalf("Prepare(580, p2p=on) expected R580 P2P skip warning, got %v", res580.Warnings)
	}
	reg580, _ := fh580.ReadFile(ModprobeRegistryPath)
	if strings.Contains(string(reg580), "RMPcieP2PType") || strings.Contains(string(reg580), "RMIncreaseRsvdMemorySizeMB") {
		t.Fatalf("Prepare(580, p2p=on) must not emit R620 P2P dwords, got:\n%s", string(reg580))
	}

	fh620 := setupFakeDriverHost(t, "7.0.14-16-pve", "620.70.04", ".ko")
	fp := &fakePatcher{}
	cfg620 := config.Default()
	cfg620.BDFs = []devices.BDF{adaBDF, bwBDF}
	cfg620.P2P = config.P2POn
	res1, err := Prepare(context.Background(), fh620, PrepareOptions{
		Config:  cfg620,
		Cards:   []CardInfo{adaCard, bwCard},
		Patcher: fp,
	})
	if err != nil {
		t.Fatalf("Prepare(620, p2p=on): %v", err)
	}
	if res1.Record.P2P != config.P2POn || fp.lastPlan.P2P != config.P2POn {
		t.Fatalf("expected p2p=on in record (%q) and plan (%q)", res1.Record.P2P, fp.lastPlan.P2P)
	}

	// Fast-path hits when p2p stays "on".
	res2, err := Prepare(context.Background(), fh620, PrepareOptions{
		Config:  cfg620,
		Cards:   []CardInfo{adaCard, bwCard},
		Patcher: fp,
	})
	if err != nil || !res2.AlreadyPrepared {
		t.Fatalf("expected fast-path when p2p unchanged, got res=%+v err=%v", res2, err)
	}

	// Switching p2p=on -> p2p=cross triggers rebuild.
	cfg620.P2P = config.P2PCross
	res3, err := Prepare(context.Background(), fh620, PrepareOptions{
		Config:  cfg620,
		Cards:   []CardInfo{adaCard, bwCard},
		Patcher: fp,
	})
	if err != nil || res3.AlreadyPrepared || res3.Record.P2P != config.P2PCross {
		t.Fatalf("expected rebuild on p2p=on->cross, got res=%+v err=%v", res3, err)
	}
}

// TestStalePartialDriverSource_DetectIgnoresAndPrepareEnforcesGuardAndRunsInstaller
// detects the Window C staging bug where uninstalling 620.70.04 left a partial
// /usr/src/nvidia-620.70.04/ (nvidia/nv-kernel.o_binary only, no Makefile/Kbuild),
// tricking DetectInstalledDriverVersion and Prepare into bypassing the active-VF
// guard and skipping the .run installer before crashing in `make modules`.
func TestStalePartialDriverSource_DetectIgnoresAndPrepareEnforcesGuardAndRunsInstaller(t *testing.T) {
	ctx := context.Background()
	const kernel = "7.0.14-16-pve"
	const ver580 = "580.159.01"
	const ver620 = "620.70.04"
	const run620 = "/var/lib/geforce-sriov/nvidia/NVIDIA-Linux-x86_64-620.70.04-vgpu-kvm.run"

	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	cards := []CardInfo{{BDF: adaBDF, Device: devices.Entry(0x2783), FBTotalMiB: 12282}}
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF}

	t.Run("detect_ignores_partial_trees_and_prefers_installed_userspace", func(t *testing.T) {
		// Partial 620 directory alone (only nv-kernel.o_binary, missing Makefile and Kbuild).
		fh := sys.NewFakeHost()
		fh.AddFile("/usr/src/nvidia-"+ver620+"/nvidia/nv-kernel.o_binary", "STALE-OBJ")
		if ver, err := DetectInstalledDriverVersion(fh); err == nil {
			t.Fatalf("expected DetectInstalledDriverVersion to ignore partial %s dir, got %q", ver620, ver)
		}

		// Missing Kbuild only -> still incomplete.
		fh.AddFile("/usr/src/nvidia-"+ver620+"/Makefile", "modules:\n")
		if ver, err := DetectInstalledDriverVersion(fh); err == nil {
			t.Fatalf("expected DetectInstalledDriverVersion to ignore dir missing Kbuild, got %q", ver)
		}

		// Missing Makefile only -> still incomplete.
		_ = fh.Remove("/usr/src/nvidia-" + ver620 + "/Makefile")
		fh.AddFile("/usr/src/nvidia-"+ver620+"/Kbuild", "obj-m := nvidia.o\n")
		if ver, err := DetectInstalledDriverVersion(fh); err == nil {
			t.Fatalf("expected DetectInstalledDriverVersion to ignore dir missing Makefile, got %q", ver)
		}

		// Complete 580 beside partial 620 -> detects 580.159.01, never stale 620.70.04.
		fh580 := setupFakeDriverHost(t, kernel, ver580, ".ko")
		fh580.AddFile("/usr/src/nvidia-"+ver620+"/nvidia/nv-kernel.o_binary", "STALE-620-OBJ")
		got, err := DetectInstalledDriverVersion(fh580)
		if err != nil || got != ver580 {
			t.Fatalf("DetectInstalledDriverVersion = (%q, %v), want (%q, nil)", got, err, ver580)
		}

		// Complete 620 source beside complete 580, while only 580 plugin is installed -> still detects 580.
		fh580.AddFile("/usr/src/nvidia-"+ver620+"/Makefile", "modules:\n")
		fh580.AddFile("/usr/src/nvidia-"+ver620+"/Kbuild", "obj-m := nvidia.o\n")
		got, err = DetectInstalledDriverVersion(fh580)
		if err != nil || got != ver580 {
			t.Fatalf("DetectInstalledDriverVersion with unmatched 620 source = (%q, %v), want (%q, nil)", got, err, ver580)
		}
	})

	t.Run("prepare_refuses_active_vfs_on_partial_tree_instead_of_bypassing_guard", func(t *testing.T) {
		fh := setupFakeDriverHost(t, kernel, ver580, ".ko")
		// Leave stale partial /usr/src/nvidia-620.70.04/ (nv-kernel.o_binary only).
		fh.AddFile("/usr/src/nvidia-"+ver620+"/nvidia/nv-kernel.o_binary", "STALE-620-OBJ")
		fh.AddFile("/sys/bus/pci/devices/0000:03:00.0/sriov_numvfs", "4\n")

		var sawSh, sawMake bool
		baseExec := fh.ExecEnvHandler
		fh.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
			if name == "sh" {
				sawSh = true
			}
			if name == "make" {
				sawMake = true
			}
			return baseExec(env, dir, name, args)
		}

		_, err := Prepare(ctx, fh, PrepareOptions{
			Config:        cfg,
			Cards:         cards,
			DriverVersion: ver620,
			HostRunPath:   run620,
			Patcher:       &fakePatcher{},
		})
		if err == nil || !strings.Contains(err.Error(), "active VF") {
			t.Fatalf("expected active-VF refusal when partial %s dir needs .run installer, got: %v", ver620, err)
		}
		if sawSh || sawMake {
			t.Fatalf("must not invoke .run installer or make when active VFs block install (sh=%v make=%v)", sawSh, sawMake)
		}
	})

	t.Run("prepare_runs_installer_when_vf_free_on_partial_tree", func(t *testing.T) {
		fh := setupFakeDriverHost(t, kernel, ver580, ".ko")
		fh.AddFile("/usr/src/nvidia-"+ver620+"/nvidia/nv-kernel.o_binary", "STALE-620-OBJ")
		fh.AddFile("/sys/bus/pci/devices/0000:03:00.0/sriov_numvfs", "0\n")

		var installerArgs []string
		baseExec := fh.ExecEnvHandler
		fh.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
			if name == "sh" && len(args) > 0 && args[0] == run620 {
				installerArgs = append([]string(nil), args...)
				// Simulate .run installer writing a complete 620.70.04 source tree and plugin.
				fh.AddFile("/usr/src/nvidia-"+ver620+"/Makefile", "modules:\n")
				fh.AddFile("/usr/src/nvidia-"+ver620+"/Kbuild", "obj-m := nvidia.o\n")
				fh.AddFile("/usr/src/nvidia-"+ver620+"/nvidia/nv-kernel.o_binary", "FRESH-620-OBJ")
				fh.AddFile("/usr/src/nvidia-"+ver620+"/nvidia/nv.c", sampleNVC)
				fh.AddFile("/usr/src/nvidia-"+ver620+"/nvidia/nv-pci.c", sampleNVPciC)
				fh.AddFile("/usr/src/nvidia-"+ver620+"/nvidia/os-interface.c", sampleOSInterfaceC)
				fh.AddFile("/usr/src/nvidia-"+ver620+"/nvidia-vgpu-vfio/nvidia-vgpu-vfio.c", sampleVGPUVFIOC)
				fh.AddFile("/usr/src/nvidia-"+ver620+"/nvidia-vgpu-vfio/vgpu-vfio-pci-core.c", sampleVGPUVFIOPciCoreC)
				fh.AddFileBytes("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so."+ver620, []byte("STOCK-PLUGIN-"+ver620), 0o755)
				fh.AddSymlink("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so", "libnvidia-vgpu.so."+ver620)
				return sys.ExecResult{}, nil
			}
			return baseExec(env, dir, name, args)
		}

		res, err := Prepare(ctx, fh, PrepareOptions{
			Config:        cfg,
			Cards:         cards,
			DriverVersion: ver620,
			HostRunPath:   run620,
			Patcher:       &fakePatcher{},
		})
		if err != nil {
			t.Fatalf("Prepare VF-free switch over partial %s dir failed: %v", ver620, err)
		}
		if len(installerArgs) == 0 || installerArgs[0] != run620 {
			t.Fatalf("expected .run installer %s to execute, got %v", run620, installerArgs)
		}
		if res.DriverVersion != ver620 || res.AlreadyPrepared {
			t.Fatalf("unexpected Prepare result: %+v", res)
		}
	})

	t.Run("prepare_without_installer_fails_before_kbuild_on_partial_tree", func(t *testing.T) {
		fh := setupFakeDriverHost(t, kernel, ver580, ".ko")
		fh.AddFile("/usr/src/nvidia-"+ver620+"/nvidia/nv-kernel.o_binary", "STALE-620-OBJ")

		makeCalled := false
		baseExec := fh.ExecEnvHandler
		fh.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
			if name == "make" {
				makeCalled = true
			}
			return baseExec(env, dir, name, args)
		}

		_, err := Prepare(ctx, fh, PrepareOptions{
			Config:        cfg,
			Cards:         cards,
			DriverVersion: ver620,
			Patcher:       &fakePatcher{},
		})
		if err == nil || !strings.Contains(err.Error(), "Makefile") || !strings.Contains(err.Error(), "Kbuild") {
			t.Fatalf("expected incomplete source tree error naming Makefile and Kbuild, got: %v", err)
		}
		if makeCalled {
			t.Fatalf("kbuild make must not run against a partial source tree")
		}
	})

	t.Run("prepare_enforces_guard_when_source_complete_but_different_userspace_active", func(t *testing.T) {
		fh := setupFakeDriverHost(t, kernel, ver580, ".ko")
		// Even if /usr/src/nvidia-620.70.04 has all files, userspace is still 580.159.01.
		fh.AddFile("/usr/src/nvidia-"+ver620+"/Makefile", "modules:\n")
		fh.AddFile("/usr/src/nvidia-"+ver620+"/Kbuild", "obj-m := nvidia.o\n")
		fh.AddFile("/usr/src/nvidia-"+ver620+"/nvidia/nv-kernel.o_binary", "COMPLETE-620-OBJ")
		fh.AddFile("/sys/bus/pci/devices/0000:03:00.0/sriov_numvfs", "2\n")

		_, err := Prepare(ctx, fh, PrepareOptions{
			Config:        cfg,
			Cards:         cards,
			DriverVersion: ver620,
			HostRunPath:   run620,
			Patcher:       &fakePatcher{},
		})
		if err == nil || !strings.Contains(err.Error(), "active VF") {
			t.Fatalf("expected active-VF refusal when host userspace is %s instead of %s, got: %v", ver580, ver620, err)
		}
	})
}

func TestSyncModprobeUVMDisableHMM(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")

	t.Run("host_cuda_off_and_display_off_omits_uvm_line", func(t *testing.T) {
		fh := sys.NewFakeHost()
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.P2P = config.P2POff
		cfg.DCUnlocks = false
		cfg.VFBAR1 = config.VFBAR1Off
		if _, err := SyncModprobe(fh, cfg); err != nil {
			t.Fatalf("SyncModprobe: %v", err)
		}
		got, err := fh.ReadFile(ModprobeNvidiaPath)
		want := NvidiaCPUModprobeLine + "options nvidia_vgpu_vfio default_vgpu_params=\"0000:03:00.0=linux_interrupt_optimization=1\"\n"
		if err != nil || string(got) != want {
			t.Fatalf("got %q (err=%v), want %q", string(got), err, want)
		}
		if !HasGPUGSPDisabled(fh) {
			t.Fatalf("expected HasGPUGSPDisabled=true")
		}
	})

	t.Run("host_cuda_on_emits_uvm_disable_hmm", func(t *testing.T) {
		fh := sys.NewFakeHost()
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.HostCUDA = true
		cfg.P2P = config.P2POff
		cfg.DCUnlocks = false
		cfg.VFBAR1 = config.VFBAR1Off
		if _, err := SyncModprobe(fh, cfg); err != nil {
			t.Fatalf("SyncModprobe: %v", err)
		}
		got, err := fh.ReadFile(ModprobeNvidiaPath)
		want := NvidiaCPUModprobeLine + NvidiaUnprivilegedProfilingLine + NvidiaUVMDisableHMMLine +
			"options nvidia_vgpu_vfio default_vgpu_params=\"0000:03:00.0=linux_interrupt_optimization=1\"\n"
		if err != nil || string(got) != want {
			t.Fatalf("got %q (err=%v), want %q", string(got), err, want)
		}
		if !HasGPUGSPDisabled(fh) {
			t.Fatalf("expected HasGPUGSPDisabled=true with multi-line nvidia.conf")
		}
	})

	t.Run("host_display_active_emits_uvm_disable_hmm", func(t *testing.T) {
		fh := sys.NewFakeHost()
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.HostDisplay = config.HostDisplayDesktop
		cfg.P2P = config.P2POff
		cfg.DCUnlocks = false
		cfg.VFBAR1 = config.VFBAR1Off
		if _, err := SyncModprobe(fh, cfg); err != nil {
			t.Fatalf("SyncModprobe: %v", err)
		}
		got, err := fh.ReadFile(ModprobeNvidiaPath)
		want := NvidiaCPUModprobeLine + NvidiaUVMDisableHMMLine +
			"options nvidia_vgpu_vfio default_vgpu_params=\"0000:03:00.0=linux_interrupt_optimization=1\"\n"
		if err != nil || string(got) != want {
			t.Fatalf("got %q (err=%v), want %q", string(got), err, want)
		}
	})

	t.Run("p2p_enabled_single_gpu_omits_uvm_disable_hmm_and_p2p_dwords", func(t *testing.T) {
		fh := sys.NewFakeHost()
		bwBDF, _ := devices.ParsePF("0000:04:00.0")
		bwCard := CardInfo{
			BDF:        bwBDF,
			Device:     devices.Entry(0x2d04),
			FBTotalMiB: 16311,
			BAR1Size:   uint64(16) << 30,
		}
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{bwBDF}
		cfg.P2P = config.P2POn
		cfg.DCUnlocks = false
		cfg.VFBAR1 = config.VFBAR1Off
		if _, err := SyncModprobe(fh, cfg, bwCard); err != nil {
			t.Fatalf("SyncModprobe: %v", err)
		}
		got, err := fh.ReadFile(ModprobeNvidiaPath)
		want := NvidiaCPUModprobeLine + "options nvidia_vgpu_vfio default_vgpu_params=\"0000:04:00.0=linux_interrupt_optimization=1\"\n"
		if err != nil || string(got) != want {
			t.Fatalf("single-GPU P2P nvidia.conf = %q (err=%v), want %q", string(got), err, want)
		}
		reg, err := fh.ReadFile(ModprobeRegistryPath)
		if err != nil {
			t.Fatalf("read registry conf: %v", err)
		}
		if strings.Contains(string(reg), "RMPcieP2PType") || strings.Contains(string(reg), "RMForceStaticBar1") || strings.Contains(string(reg), "RMIncreaseRsvdMemorySizeMB") {
			t.Fatalf("single-GPU host must not emit P2P dwords or 113 MiB reservation, got:\n%s", string(reg))
		}
	})

	t.Run("p2p_enabled_multi_gpu_emits_uvm_disable_hmm_and_p2p_dwords", func(t *testing.T) {
		fh := sys.NewFakeHost()
		bwBDF, _ := devices.ParsePF("0000:04:00.0")
		bwCard := CardInfo{
			BDF:        bwBDF,
			Device:     devices.Entry(0x2d04),
			FBTotalMiB: 16311,
			BAR1Size:   uint64(16) << 30,
		}
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF, bwBDF}
		cfg.P2P = config.P2POn
		cfg.DCUnlocks = false
		cfg.VFBAR1 = config.VFBAR1Off
		if _, err := SyncModprobe(fh, cfg, bwCard); err != nil {
			t.Fatalf("SyncModprobe: %v", err)
		}
		got, err := fh.ReadFile(ModprobeNvidiaPath)
		want := NvidiaCPUModprobeLine + NvidiaResizableBarLine + NvidiaUVMDisableHMMLine +
			"options nvidia_vgpu_vfio default_vgpu_params=\"0000:03:00.0=linux_interrupt_optimization=1;0000:04:00.0=linux_interrupt_optimization=1\"\n"
		if err != nil || string(got) != want {
			t.Fatalf("multi-GPU P2P nvidia.conf = %q (err=%v), want %q", string(got), err, want)
		}
		reg, err := fh.ReadFile(ModprobeRegistryPath)
		if err != nil {
			t.Fatalf("read registry conf: %v", err)
		}
		if !strings.Contains(string(reg), P2PRegistryDwords) || !strings.Contains(string(reg), "RMIncreaseRsvdMemorySizeMB=113") {
			t.Fatalf("multi-GPU P2P registry.conf missing P2P dwords or 113 MiB reservation:\n%s", string(reg))
		}
	})
}

func TestSyncModprobe_ResizableBarAndUnprivilegedProfiling(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	bwBDF, _ := devices.ParsePF("0000:04:00.0")

	cases := []struct {
		name      string
		bdfs      []devices.BDF
		dcUnlocks bool
		hostCUDA  bool
		p2p       string
		want      string
	}{
		{
			name:      "all_off_single_gpu",
			bdfs:      []devices.BDF{adaBDF},
			dcUnlocks: false,
			hostCUDA:  false,
			p2p:       config.P2POff,
			want:      NvidiaCPUModprobeLine + "options nvidia_vgpu_vfio default_vgpu_params=\"0000:03:00.0=linux_interrupt_optimization=1\"\n",
		},
		{
			name:      "dc_unlocks_only_single_gpu",
			bdfs:      []devices.BDF{adaBDF},
			dcUnlocks: true,
			hostCUDA:  false,
			p2p:       config.P2POff,
			want:      NvidiaCPUModprobeLine + NvidiaResizableBarLine + NvidiaUnprivilegedProfilingLine + "options nvidia_vgpu_vfio default_vgpu_params=\"0000:03:00.0=linux_interrupt_optimization=1\"\n",
		},
		{
			name:      "host_cuda_only_single_gpu",
			bdfs:      []devices.BDF{adaBDF},
			dcUnlocks: false,
			hostCUDA:  true,
			p2p:       config.P2POff,
			want:      NvidiaCPUModprobeLine + NvidiaUnprivilegedProfilingLine + NvidiaUVMDisableHMMLine + "options nvidia_vgpu_vfio default_vgpu_params=\"0000:03:00.0=linux_interrupt_optimization=1\"\n",
		},
		{
			name:      "p2p_on_single_gpu_dc_off",
			bdfs:      []devices.BDF{adaBDF},
			dcUnlocks: false,
			hostCUDA:  false,
			p2p:       config.P2POn,
			want:      NvidiaCPUModprobeLine + "options nvidia_vgpu_vfio default_vgpu_params=\"0000:03:00.0=linux_interrupt_optimization=1\"\n",
		},
		{
			name:      "p2p_on_multi_gpu_dc_off",
			bdfs:      []devices.BDF{adaBDF, bwBDF},
			dcUnlocks: false,
			hostCUDA:  false,
			p2p:       config.P2POn,
			want:      NvidiaCPUModprobeLine + NvidiaResizableBarLine + NvidiaUVMDisableHMMLine + "options nvidia_vgpu_vfio default_vgpu_params=\"0000:03:00.0=linux_interrupt_optimization=1;0000:04:00.0=linux_interrupt_optimization=1\"\n",
		},
		{
			name:      "p2p_cross_multi_gpu_host_cuda_and_dc_on",
			bdfs:      []devices.BDF{adaBDF, bwBDF},
			dcUnlocks: true,
			hostCUDA:  true,
			p2p:       config.P2PCross,
			want:      NvidiaCPUModprobeLine + NvidiaResizableBarLine + NvidiaUnprivilegedProfilingLine + NvidiaUVMDisableHMMLine + "options nvidia_vgpu_vfio default_vgpu_params=\"0000:03:00.0=linux_interrupt_optimization=1;0000:04:00.0=linux_interrupt_optimization=1\"\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fh := sys.NewFakeHost()
			cfg := config.Default()
			cfg.BDFs = tc.bdfs
			cfg.DCUnlocks = tc.dcUnlocks
			cfg.HostCUDA = tc.hostCUDA
			cfg.P2P = tc.p2p
			cfg.VFBAR1 = config.VFBAR1Off

			res1, err := SyncModprobe(fh, cfg)
			if err != nil {
				t.Fatalf("SyncModprobe #1: %v", err)
			}
			got, err := fh.ReadFile(ModprobeNvidiaPath)
			if err != nil || string(got) != tc.want {
				t.Fatalf("geforce-sriov-nvidia.conf = %q (err=%v), want %q", string(got), err, tc.want)
			}
			if !HasGPUGSPDisabled(fh) {
				t.Fatalf("expected HasGPUGSPDisabled=true")
			}

			// Verify idempotency: second call reports zero changes.
			res2, err := SyncModprobe(fh, cfg)
			if err != nil {
				t.Fatalf("SyncModprobe #2: %v", err)
			}
			if len(res2.Changed) != 0 || len(res2.Removed) != 0 {
				t.Fatalf("SyncModprobe not idempotent: first=%+v second=%+v", res1, res2)
			}
		})
	}
}

const sampleNVCWithOpenCSchedAnchors = sampleNVC

func TestBuildPatchPlan_V060FeaturesAndMatrix(t *testing.T) {
	ampBDF, _ := devices.ParsePF("0000:01:00.0")
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	bwBDF, _ := devices.ParsePF("0000:04:00.0")

	ampCard := CardInfo{BDF: ampBDF, Device: devices.Entry(0x2204)}
	adaCard := CardInfo{BDF: adaBDF, Device: devices.Entry(0x2783)}
	bwCard := CardInfo{BDF: bwBDF, Device: devices.Entry(0x2d04)}

	// 1. Mixed Ada + Blackwell with defaults: VFCountCfg=true, NeedVFCount=false,
	//    HetShortfall=true, LiveMigration=true, DCUnlocks=true,
	//    SkipBinaryScheduler=false (default zero-timer binary scheduler / nopmudis);
	//    BlackwellMIG=true and P2P=on on R620, BlackwellMIG=false and P2P=off on R580.
	cfgMix := config.Default()
	cfgMix.BDFs = []devices.BDF{adaBDF, bwBDF}
	p620 := BuildPatchPlan(620, []CardInfo{adaCard, bwCard}, cfgMix)
	if !p620.VFCountCfg || p620.NeedVFCount || !p620.HetShortfall || !p620.LiveMigration || !p620.DCUnlocks ||
		!p620.BlackwellMIG || p620.SkipBinaryScheduler || p620.P2P != config.P2POn {
		t.Fatalf("mixed Ada+Blackwell R620 plan = %+v", p620)
	}
	p580 := BuildPatchPlan(580, []CardInfo{adaCard, bwCard}, cfgMix)
	if !p580.VFCountCfg || p580.NeedVFCount || !p580.HetShortfall || !p580.LiveMigration || !p580.DCUnlocks ||
		p580.BlackwellMIG || p580.SkipBinaryScheduler || p580.P2P != config.P2POff {
		t.Fatalf("mixed Ada+Blackwell R580 plan = %+v (expected P2P=off and BlackwellMIG=false on R580)", p580)
	}

	// R580 p2p=cross stays "cross" in PatchPlan so Prepare refuses it explicitly.
	cfgCross := cfgMix
	cfgCross.P2P = config.P2PCross
	if p580Cross := BuildPatchPlan(580, []CardInfo{adaCard, bwCard}, cfgCross); p580Cross.P2P != config.P2PCross {
		t.Fatalf("R580 p2p=cross plan.P2P = %q, want %q", p580Cross.P2P, config.P2PCross)
	}
	if p620Cross := BuildPatchPlan(620, []CardInfo{adaCard, bwCard}, cfgCross); p620Cross.P2P != config.P2PCross {
		t.Fatalf("R620 p2p=cross plan.P2P = %q, want %q", p620Cross.P2P, config.P2PCross)
	}

	// 2. BlackwellMIG is strictly gated on cfg.BlackwellMIG && major >= 620 && selected Blackwell GPU.
	cfgMIGOn := config.Default()
	cfgMIGOn.BlackwellMIG = true
	// Ada-only host with BlackwellMIG=true -> MUST stay false.
	cfgMIGOn.BDFs = []devices.BDF{adaBDF}
	if p := BuildPatchPlan(620, []CardInfo{adaCard, bwCard}, cfgMIGOn); p.BlackwellMIG {
		t.Fatalf("unselected Blackwell must not enable BlackwellMIG: %+v", p)
	}
	// Ampere-only host with BlackwellMIG=true -> MUST stay false.
	cfgMIGOn.BDFs = []devices.BDF{ampBDF}
	if p := BuildPatchPlan(620, []CardInfo{ampCard}, cfgMIGOn); p.BlackwellMIG {
		t.Fatalf("Ampere-only host must not enable BlackwellMIG: %+v", p)
	}
	// Mixed Ada+Blackwell on R580 with BlackwellMIG=true -> MUST stay false.
	cfgMIGOn.BDFs = []devices.BDF{adaBDF, bwBDF}
	if p := BuildPatchPlan(580, []CardInfo{adaCard, bwCard}, cfgMIGOn); p.BlackwellMIG {
		t.Fatalf("R580 host must not enable BlackwellMIG: %+v", p)
	}
	// Mixed Ada+Blackwell on R620 with both selected -> BlackwellMIG=true.
	if p := BuildPatchPlan(620, []CardInfo{adaCard, bwCard}, cfgMIGOn); !p.BlackwellMIG {
		t.Fatalf("mixed Ada+Blackwell R620 with cfg.BlackwellMIG=true must enable BlackwellMIG: %+v", p)
	}
	// Explicit opt-out on R620 Blackwell -> BlackwellMIG=false.
	cfgMIGOff := cfgMIGOn
	cfgMIGOff.BlackwellMIG = false
	if p := BuildPatchPlan(620, []CardInfo{adaCard, bwCard}, cfgMIGOff); p.BlackwellMIG {
		t.Fatalf("cfg.BlackwellMIG=false must disable BlackwellMIG: %+v", p)
	}

	// 3. Opt-out flags (LiveMigration=false, DCUnlocks=false, OpenCScheduler=false fallback to binary scheduler).
	cfgOpts := config.Default()
	cfgOpts.BDFs = []devices.BDF{adaBDF}
	cfgOpts.LiveMigration = false
	cfgOpts.DCUnlocks = false
	cfgOpts.OpenCScheduler = false
	pOpts := BuildPatchPlan(620, []CardInfo{adaCard}, cfgOpts)
	if pOpts.LiveMigration || pOpts.DCUnlocks || pOpts.SkipBinaryScheduler || !pOpts.HetShortfall {
		t.Fatalf("opt-out plan = %+v, want LiveMigration=false DCUnlocks=false SkipBinaryScheduler=false HetShortfall=true", pOpts)
	}
	// Explicit OpenCScheduler=true sets SkipBinaryScheduler=true.
	cfgOpts.OpenCScheduler = true
	if pOpenC := BuildPatchPlan(620, []CardInfo{adaCard}, cfgOpts); !pOpenC.SkipBinaryScheduler {
		t.Fatalf("OpenCScheduler=true plan = %+v, want SkipBinaryScheduler=true", pOpenC)
	}
}

func TestSyncModprobe_LiveMigrationDwordAndR580Gating(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	bwCard := CardInfo{
		BDF:        bwBDF,
		Device:     devices.Entry(0x2d04),
		FBTotalMiB: 16311,
		BAR1Size:   uint64(16) << 30,
	}

	// 1. LiveMigration=true (default) omits RmEnableKvmVgpuMigration=0.
	fh := sys.NewFakeHost()
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF}
	if _, err := SyncModprobe(fh, cfg); err != nil {
		t.Fatalf("SyncModprobe(LiveMigration=true): %v", err)
	}
	regOn, _ := fh.ReadFile(ModprobeRegistryPath)
	if strings.Contains(string(regOn), LiveMigrationDisableDword) {
		t.Fatalf("LiveMigration=true must not emit %s, got:\n%s", LiveMigrationDisableDword, string(regOn))
	}

	// 2. LiveMigration=false emits RmEnableKvmVgpuMigration=0.
	cfg.LiveMigration = false
	if _, err := SyncModprobe(fh, cfg); err != nil {
		t.Fatalf("SyncModprobe(LiveMigration=false): %v", err)
	}
	regOff, _ := fh.ReadFile(ModprobeRegistryPath)
	wantOff := `options nvidia NVreg_RegistryDwords="Rm4598628=0xbf5ae9c6;RmEnableKvmVgpuMigration=0"`
	if !strings.Contains(string(regOff), wantOff) {
		t.Fatalf("LiveMigration=false registry.conf = %q, want %q", string(regOff), wantOff)
	}

	// 3. External modprobe file missing RmEnableKvmVgpuMigration=0 triggers warning when LiveMigration=false.
	fhExt := sys.NewFakeHost()
	fhExt.AddFile("/etc/modprobe.d/zz-custom.conf", `options nvidia NVreg_RegistryDwords="Rm4598628=0xbf5ae9c6"`+"\n")
	mpExt, err := SyncModprobe(fhExt, cfg)
	if err != nil {
		t.Fatalf("SyncModprobe external conflict: %v", err)
	}
	foundWarn := false
	for _, w := range mpExt.Warnings {
		if strings.Contains(w, LiveMigrationDisableDword) {
			foundWarn = true
		}
	}
	if !foundWarn {
		t.Fatalf("expected warning mentioning %s for external modprobe file, got %v", LiveMigrationDisableDword, mpExt.Warnings)
	}

	// 4. External modprobe file containing both BlackwellRegistryDword and LiveMigrationDisableDword covers global dwords cleanly.
	fhExtOK := sys.NewFakeHost()
	fhExtOK.AddFile("/etc/modprobe.d/zz-custom.conf", `options nvidia NVreg_RegistryDwords="Rm4598628=0xbf5ae9c6;RmEnableKvmVgpuMigration=0"`+"\n")
	mpExtOK, err := SyncModprobe(fhExtOK, cfg)
	if err != nil {
		t.Fatalf("SyncModprobe external covered: %v", err)
	}
	if len(mpExtOK.Warnings) != 0 {
		t.Fatalf("unexpected warnings when external modprobe covers all dwords: %v", mpExtOK.Warnings)
	}

	// 5. Multi-GPU host with R580 installed skips R620 P2P dwords and 113 MiB reservation.
	fh580 := setupFakeDriverHost(t, "6.8.12-pve", "580.159.01", ".ko")
	cfg580 := config.Default()
	cfg580.BDFs = []devices.BDF{adaBDF, bwBDF}
	cfg580.P2P = config.P2POn
	if _, err := SyncModprobe(fh580, cfg580, bwCard); err != nil {
		t.Fatalf("SyncModprobe R580 multi-GPU: %v", err)
	}
	reg580, _ := fh580.ReadFile(ModprobeRegistryPath)
	if strings.Contains(string(reg580), "RMPcieP2PType") || strings.Contains(string(reg580), "RMIncreaseRsvdMemorySizeMB") {
		t.Fatalf("R580 SyncModprobe must skip R620 P2P dwords, got:\n%s", string(reg580))
	}
	nv580, _ := fh580.ReadFile(ModprobeNvidiaPath)
	wantNV580 := NvidiaCPUModprobeLine + NvidiaResizableBarLine + NvidiaUnprivilegedProfilingLine +
		"options nvidia_vgpu_vfio default_vgpu_params=\"0000:03:00.0=linux_interrupt_optimization=1,override_bar1_size=1;0000:04:00.0=linux_interrupt_optimization=1,override_bar1_size=1\"\n"
	if string(nv580) != wantNV580 {
		t.Fatalf("R580 SyncModprobe without host CUDA/display must omit uvm_disable_hmm=1, got %q want %q", string(nv580), wantNV580)
	}

	// 6. R580 multi-GPU with dc_unlocks=off and p2p=on must NOT emit NVreg_EnableResizableBar=1.
	cfg580NoDC := cfg580
	cfg580NoDC.DCUnlocks = false
	cfg580NoDC.VFBAR1 = config.VFBAR1Off
	if _, err := SyncModprobe(fh580, cfg580NoDC, bwCard); err != nil {
		t.Fatalf("SyncModprobe R580 dc_unlocks=off p2p=on: %v", err)
	}
	nv580NoDC, _ := fh580.ReadFile(ModprobeNvidiaPath)
	wantNV580NoDC := NvidiaCPUModprobeLine +
		"options nvidia_vgpu_vfio default_vgpu_params=\"0000:03:00.0=linux_interrupt_optimization=1;0000:04:00.0=linux_interrupt_optimization=1\"\n"
	if string(nv580NoDC) != wantNV580NoDC {
		t.Fatalf("R580 dc_unlocks=off + p2p=on must omit NVreg_EnableResizableBar=1, got %q want %q", string(nv580NoDC), wantNV580NoDC)
	}
}

func TestPrepare_BuildRecordFastPathInvalidation_V060FlagsAndOpenCScheduler(t *testing.T) {
	ctx := context.Background()
	fh := setupFakeDriverHost(t, "7.0.14-16-pve", "620.70.04", ".ko")
	fh.AddFile("/usr/src/nvidia-620.70.04/common/inc/nv-linux.h", sampleNVLinuxH)
	fh.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv.c", sampleNVCWithOpenCSchedAnchors)

	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	cards := []CardInfo{
		{BDF: adaBDF, Device: devices.Entry(0x2783), FBTotalMiB: 12282},
		{BDF: bwBDF, Device: devices.Entry(0x2d04), FBTotalMiB: 16303},
	}

	var sawOpenCSchedInNVC bool
	baseExec := fh.ExecEnvHandler
	fh.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
		if name == "make" {
			if b, err := fh.ReadFile(filepath.Join(dir, "nvidia", "nv.c")); err == nil {
				sawOpenCSchedInNVC = strings.Contains(string(b), "nv_clear_runlist_sched_disable_ctl") &&
					strings.Contains(string(b), "nv_clear_runlist_sched_disable_rc")
			}
		}
		return baseExec(env, dir, name, args)
	}

	openCPatchV1, err := defaultSourcePatchReader("cprm-nostall-nvc.patch")
	if err != nil {
		t.Fatalf("read embedded cprm-nostall-nvc.patch: %v", err)
	}
	clientPatchV1, err := defaultSourcePatchReader("client-accept.patch")
	if err != nil {
		t.Fatalf("read embedded client-accept.patch: %v", err)
	}
	patches := map[string][]byte{
		"cprm-nostall-nvc.patch": openCPatchV1,
		"client-accept.patch":    clientPatchV1,
	}
	reader := func(name string) ([]byte, error) {
		if raw, ok := patches[name]; ok {
			return raw, nil
		}
		return defaultSourcePatchReader(name)
	}

	p := &fakePatcher{}
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF, bwBDF}

	// 1. Baseline build persists all new BuildRecord flags (including OpenCScheduler=false default -> binary scheduler).
	res, err := Prepare(ctx, fh, PrepareOptions{Config: cfg, Cards: cards, Patcher: p, SourcePatchReader: reader})
	if err != nil || res.AlreadyPrepared {
		t.Fatalf("baseline Prepare failed: res=%+v err=%v", res, err)
	}
	if !res.Record.VFCountCfg || res.Record.VFCount || !res.Record.LiveMigration || !res.Record.DCUnlocks ||
		!res.Record.BlackwellMIG || !res.Record.HetShortfall || res.Record.OpenCScheduler ||
		p.lastPlan.SkipBinaryScheduler || res.Record.SourcePatchesSHA256 == "" || sawOpenCSchedInNVC {
		t.Fatalf("unexpected baseline BuildRecord flags: rec=%+v plan=%+v sawOpenC=%v", res.Record, p.lastPlan, sawOpenCSchedInNVC)
	}
	if p.compareCalls != 1 {
		t.Fatalf("baseline OpenCScheduler=false expected 1 CompareText call (pre-link obj only), got %d", p.compareCalls)
	}
	wantCalls := 1

	// Same config hits fast-path.
	if resHit, err := Prepare(ctx, fh, PrepareOptions{Config: cfg, Cards: cards, Patcher: p, SourcePatchReader: reader}); err != nil || !resHit.AlreadyPrepared || p.patchObjCalls != wantCalls {
		t.Fatalf("expected fast-path hit, got already=%v calls=%d err=%v", resHit.AlreadyPrepared, p.patchObjCalls, err)
	}

	// 2. Each new feature flag flip invalidates fast-path and rebuilds!
	steps := []struct {
		name   string
		mutate func(c *config.Config)
		check  func(r config.BuildRecord, plan PatchPlan) error
	}{
		{
			name:   "LiveMigration_off",
			mutate: func(c *config.Config) { c.LiveMigration = false },
			check: func(r config.BuildRecord, plan PatchPlan) error {
				if r.LiveMigration || plan.LiveMigration {
					return fmt.Errorf("expected LiveMigration=false")
				}
				return nil
			},
		},
		{
			name:   "DCUnlocks_off",
			mutate: func(c *config.Config) { c.DCUnlocks = false },
			check: func(r config.BuildRecord, plan PatchPlan) error {
				if r.DCUnlocks || plan.DCUnlocks {
					return fmt.Errorf("expected DCUnlocks=false")
				}
				return nil
			},
		},
		{
			name:   "BlackwellMIG_off",
			mutate: func(c *config.Config) { c.BlackwellMIG = false },
			check: func(r config.BuildRecord, plan PatchPlan) error {
				if r.BlackwellMIG || plan.BlackwellMIG {
					return fmt.Errorf("expected BlackwellMIG=false")
				}
				return nil
			},
		},
		{
			name:   "ARI_off_switches_VFCountCfg_to_VFCount",
			mutate: func(c *config.Config) { c.ARI = false },
			check: func(r config.BuildRecord, plan PatchPlan) error {
				if r.VFCountCfg || !r.VFCount || plan.VFCountCfg || !plan.NeedVFCount {
					return fmt.Errorf("expected VFCountCfg=false VFCount=true, got rec=(%v,%v) plan=(%v,%v)", r.VFCountCfg, r.VFCount, plan.VFCountCfg, plan.NeedVFCount)
				}
				return nil
			},
		},
		{
			name:   "OpenCScheduler_on",
			mutate: func(c *config.Config) { c.OpenCScheduler = true },
			check: func(r config.BuildRecord, plan PatchPlan) error {
				if !r.OpenCScheduler || !plan.SkipBinaryScheduler || r.SourcePatchesSHA256 == "" {
					return fmt.Errorf("expected OpenCScheduler=true SkipBinaryScheduler=true non-empty SourcePatchesSHA256, got rec=%+v plan=%+v", r, plan)
				}
				if !sawOpenCSchedInNVC {
					return fmt.Errorf("cprm-nostall-nvc.patch was not applied to nvidia/nv.c")
				}
				return nil
			},
		},
		{
			name:   "OpenCScheduler_off_fallback_to_binary_scheduler",
			mutate: func(c *config.Config) { c.OpenCScheduler = false },
			check: func(r config.BuildRecord, plan PatchPlan) error {
				if r.OpenCScheduler || plan.SkipBinaryScheduler || r.SourcePatchesSHA256 == "" {
					return fmt.Errorf("expected OpenCScheduler=false SkipBinaryScheduler=false non-empty SourcePatchesSHA256 (vgpu-vfio patch), got rec=%+v plan=%+v", r, plan)
				}
				if sawOpenCSchedInNVC {
					return fmt.Errorf("cprm-nostall-nvc.patch must not be applied when OpenCScheduler=false")
				}
				return nil
			},
		},
		{
			name:   "OpenCScheduler_re_enabled",
			mutate: func(c *config.Config) { c.OpenCScheduler = true },
			check: func(r config.BuildRecord, plan PatchPlan) error {
				if !r.OpenCScheduler || !plan.SkipBinaryScheduler || !sawOpenCSchedInNVC {
					return fmt.Errorf("expected OpenCScheduler=true SkipBinaryScheduler=true sawOpenC=true, got rec=%+v plan=%+v saw=%v", r, plan, sawOpenCSchedInNVC)
				}
				return nil
			},
		},
	}

	for _, st := range steps {
		st.mutate(&cfg)
		sawOpenCSchedInNVC = false
		beforeCompare := p.compareCalls
		r, err := Prepare(ctx, fh, PrepareOptions{Config: cfg, Cards: cards, Patcher: p, SourcePatchReader: reader})
		if err != nil {
			t.Fatalf("step %s Prepare failed: %v", st.name, err)
		}
		wantCalls++
		if r.AlreadyPrepared || p.patchObjCalls != wantCalls {
			t.Fatalf("step %s failed to invalidate fast-path: already=%v calls=%d want=%d", st.name, r.AlreadyPrepared, p.patchObjCalls, wantCalls)
		}
		if err := st.check(r.Record, p.lastPlan); err != nil {
			t.Fatalf("step %s check failed: %v", st.name, err)
		}
		// Pre-link nv-kernel.o_binary CompareText runs unconditionally (+1); post-link
		// nvidia.ko CompareText is skipped because os-free-mem-vmalloc-guard.patch edits nvidia/os-interface.c.
		if (st.name == "OpenCScheduler_off_fallback_to_binary_scheduler" || st.name == "OpenCScheduler_on") && p.compareCalls-beforeCompare != 1 {
			t.Fatalf("%s expected exactly 1 CompareText call (pre-link obj only), got %d", st.name, p.compareCalls-beforeCompare)
		}
	}

	// 3. Updating cprm-nostall-nvc.patch bytes invalidates fast-path.
	patches["cprm-nostall-nvc.patch"] = append([]byte("# revised cprm-nostall\n"), openCPatchV1...)
	rEdit, err := Prepare(ctx, fh, PrepareOptions{Config: cfg, Cards: cards, Patcher: p, SourcePatchReader: reader})
	if err != nil || rEdit.AlreadyPrepared || p.patchObjCalls != wantCalls+1 {
		t.Fatalf("editing cprm-nostall-nvc.patch failed to invalidate cache: already=%v calls=%d err=%v", rEdit.AlreadyPrepared, p.patchObjCalls, err)
	}

	// 4. OpenCScheduler + HostCUDA (both client-accept.patch AND cprm-nostall-nvc.patch on nvidia/nv.c) compose cleanly!
	guestDir := "/tmp/guest-openc-cuda"
	addFakeGuestKernelTree(fh, guestDir, "620.73.04", true)
	cfg.HostCUDA = true
	sawOpenCSchedInNVC = false
	var sawClientAcceptInNVC bool
	prevExec := fh.ExecEnvHandler
	fh.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
		if name == "make" {
			if b, err := fh.ReadFile(filepath.Join(dir, "nvidia", "nv.c")); err == nil {
				sawClientAcceptInNVC = strings.Contains(string(b), `#define GS_CLIENT_ACCEPT "620.73.04"`) &&
					strings.Contains(string(b), "gs_rewrite_build_version(arg_cmd, arg_copy, arg_size)")
			}
		}
		return prevExec(env, dir, name, args)
	}
	rBoth, err := Prepare(ctx, fh, PrepareOptions{
		Config:            cfg,
		Cards:             cards,
		LinuxGuestRunPath: guestDir,
		LinuxGuestVersion: "620.73.04",
		Patcher:           p,
		SourcePatchReader: reader,
		Rebuild:           true,
	})
	if err != nil {
		t.Fatalf("Prepare with BOTH client-accept.patch and cprm-nostall-nvc.patch failed: %v", err)
	}
	if !rBoth.Record.ClientAccept || !rBoth.Record.OpenCScheduler || !sawClientAcceptInNVC || !sawOpenCSchedInNVC {
		t.Fatalf("expected both client-accept and cprm-nostall-nvc applied cleanly: rec=(%v,%v) seen=(%v,%v)",
			rBoth.Record.ClientAccept, rBoth.Record.OpenCScheduler, sawClientAcceptInNVC, sawOpenCSchedInNVC)
	}
}

func TestPrepare_PatchSpecHashInvalidationAndClientAcceptWarnSkip(t *testing.T) {
	ctx := context.Background()
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	cards := []CardInfo{{BDF: adaBDF, Device: devices.Entry(0x2783), FBTotalMiB: 12282}}

	// 1. PatchSpecHash mismatch invalidates fast-path and rebuilds cleanly.
	fh := setupFakeDriverHost(t, "7.0.14-16-pve", "620.70.04", ".ko")
	fh.AddFile("/usr/src/nvidia-620.70.04/common/inc/nv-linux.h", sampleNVLinuxH)
	fh.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv.c", sampleNVCWithOpenCSchedAnchors)
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF}
	p := &fakePatcher{}

	res1, err := Prepare(ctx, fh, PrepareOptions{Config: cfg, Cards: cards, Patcher: p})
	if err != nil {
		t.Fatalf("Prepare #1 failed: %v", err)
	}
	if res1.Record.PatchSpecHash == "" || !res1.Record.GrCaps {
		t.Fatalf("expected PatchSpecHash populated and GrCaps=true on R620 build, got hash=%q grcaps=%v", res1.Record.PatchSpecHash, res1.Record.GrCaps)
	}

	// Fast-path hit when PatchSpecHash matches.
	res2, err := Prepare(ctx, fh, PrepareOptions{Config: cfg, Cards: cards, Patcher: p})
	if err != nil || !res2.AlreadyPrepared || p.patchObjCalls != 1 {
		t.Fatalf("expected fast-path hit, got already=%v calls=%d err=%v", res2.AlreadyPrepared, p.patchObjCalls, err)
	}

	// Simulate older/different tool PatchSpecHash on disk -> invalidates fast-path!
	staleRec := res1.Record
	staleRec.PatchSpecHash = "0000000000000000000000000000000000000000000000000000000000000000"
	fh.AddFileBytes(config.DriverBuildPath, config.FormatBuildRecord(staleRec), 0o644)
	fh.AddFileBytes(config.DriverBuildPathForKernel("7.0.14-16-pve"), config.FormatBuildRecord(staleRec), 0o644)

	res3, err := Prepare(ctx, fh, PrepareOptions{Config: cfg, Cards: cards, Patcher: p})
	if err != nil || res3.AlreadyPrepared || p.patchObjCalls != 2 {
		t.Fatalf("expected PatchSpecHash drift to trigger rebuild, got already=%v calls=%d err=%v", res3.AlreadyPrepared, p.patchObjCalls, err)
	}
	if res3.Record.PatchSpecHash != ComputePatchSpecHash(p.lastPlan) {
		t.Fatalf("rebuilt PatchSpecHash = %q, want %q", res3.Record.PatchSpecHash, ComputePatchSpecHash(p.lastPlan))
	}

	// Simulate pre-v0.6.0-r3 R620 build record (GrCaps=false) -> invalidates fast-path and patches plugin!
	legacyGrCapsRec := res3.Record
	legacyGrCapsRec.GrCaps = false
	fh.AddFileBytes(config.DriverBuildPath, config.FormatBuildRecord(legacyGrCapsRec), 0o644)
	fh.AddFileBytes(config.DriverBuildPathForKernel("7.0.14-16-pve"), config.FormatBuildRecord(legacyGrCapsRec), 0o644)

	res4, err := Prepare(ctx, fh, PrepareOptions{Config: cfg, Cards: cards, Patcher: p})
	if err != nil || res4.AlreadyPrepared || !res4.Record.GrCaps || res4.Plugin == nil || !res4.Plugin.GrCapsApplied {
		t.Fatalf("expected GrCaps=false R620 record to invalidate fast-path and apply plugin-gr-caps, got already=%v rec.GrCaps=%v plugin=%+v err=%v",
			res4.AlreadyPrepared, res4.Record.GrCaps, res4.Plugin, err)
	}

	// 2. Warn-only client-accept.patch skip records ClientAcceptSkipped=true and does NOT force endless rebuilds.
	fhSkip := setupFakeDriverHost(t, "7.0.14-16-pve", "620.70.04", ".ko")
	fhSkip.AddFile("/usr/src/nvidia-620.70.04/common/inc/nv-linux.h", "/* mismatched nv-linux.h */\n")
	fhSkip.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv.c", sampleNVCWithOpenCSchedAnchors)
	guestDir := "/tmp/guest-skip-test"
	addFakeGuestKernelTree(fhSkip, guestDir, "620.73.04", true)

	cfgCUDA := config.Default()
	cfgCUDA.BDFs = []devices.BDF{adaBDF}
	cfgCUDA.HostCUDA = true
	pSkip := &fakePatcher{}

	rSkip1, err := Prepare(ctx, fhSkip, PrepareOptions{
		Config:            cfgCUDA,
		Cards:             cards,
		LinuxGuestRunPath: guestDir,
		LinuxGuestVersion: "620.73.04",
		Patcher:           pSkip,
	})
	if err != nil {
		t.Fatalf("Prepare with warn-skip client-accept failed: %v", err)
	}
	if rSkip1.Record.ClientAccept || !rSkip1.Record.ClientAcceptSkipped {
		t.Fatalf("expected ClientAccept=false ClientAcceptSkipped=true, got %+v", rSkip1.Record)
	}

	// Second Prepare with same guest version must hit fast-path (no endless rebuild!).
	rSkip2, err := Prepare(ctx, fhSkip, PrepareOptions{
		Config:            cfgCUDA,
		Cards:             cards,
		LinuxGuestRunPath: guestDir,
		LinuxGuestVersion: "620.73.04",
		Patcher:           pSkip,
	})
	if err != nil || !rSkip2.AlreadyPrepared || pSkip.patchObjCalls != 1 {
		t.Fatalf("warn-skipped client-accept caused endless rebuild: already=%v calls=%d err=%v", rSkip2.AlreadyPrepared, pSkip.patchObjCalls, err)
	}

	// 3. R580 --p2p cross refusal includes actionable hint.
	fh580 := setupFakeDriverHost(t, "6.8.12-pve", "580.159.01", ".ko")
	cfgCross := config.Default()
	cfgCross.BDFs = []devices.BDF{adaBDF}
	cfgCross.P2P = config.P2PCross
	_, err = Prepare(ctx, fh580, PrepareOptions{Config: cfgCross, Cards: cards, Patcher: &fakePatcher{}})
	if err == nil || !strings.Contains(err.Error(), "upgrade to an R620+ bundle or pass --p2p off") {
		t.Fatalf("expected actionable R580 --p2p cross refusal, got: %v", err)
	}
}

const sampleOSInterfaceC = `void NV_API_CALL os_free_mem(void *address)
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

const sampleVGPUVFIOC = `#if defined(NV_VGPU_KVM_BUILD)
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

const sampleVGPUVFIOPciCoreC = `int nv_vfio_pci_get_device_state(struct vfio_device *core_vdev,
                             enum vfio_device_mig_state *curr_state)
{
    vgpu_dev_t *vgpu_dev = nv_vfio_pci_get_vgpu(core_vdev);
    if (!vgpu_dev)
        return -EINVAL;

    *curr_state = vgpu_dev->migration_info.vfio_device_state;

    return 0;
}
`

func TestSyncModprobe_DefaultVGPUParamsAndStockVFIOBackup(t *testing.T) {
	ctx := context.Background()
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	bwBDF, _ := devices.ParsePF("0000:04:00.0")

	// 1. Modprobe emits options nvidia_vgpu_vfio default_vgpu_params="..." with exact per-PF clauses.
	fh := sys.NewFakeHost()
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF, bwBDF}
	cfg.DCUnlocks = false
	cfg.P2P = config.P2POff
	cfg.VFBAR1 = config.VFBAR1Auto
	cfg.FRLPerCard[bwBDF] = config.FRLOff

	if _, err := SyncModprobe(fh, cfg); err != nil {
		t.Fatalf("SyncModprobe: %v", err)
	}
	nvConf, err := fh.ReadFile(ModprobeNvidiaPath)
	if err != nil {
		t.Fatalf("read %s: %v", ModprobeNvidiaPath, err)
	}
	wantLine := `options nvidia_vgpu_vfio default_vgpu_params="0000:03:00.0=linux_interrupt_optimization=1,override_bar1_size=1;0000:04:00.0=frame_rate_limiter=0,linux_interrupt_optimization=1,override_bar1_size=1"`
	if !strings.Contains(string(nvConf), wantLine) {
		t.Fatalf("geforce-sriov-nvidia.conf missing default_vgpu_params line %q:\n%s", wantLine, string(nvConf))
	}

	// 2. Prepare applies vgpu-vfio-default-params.patch, backs up stock nvidia-vgpu-vfio.ko,
	//    and never overwrites the stock backup on subsequent rebuilds!
	fhBuild := setupFakeDriverHost(t, "7.0.14-16-pve", "620.70.04", ".ko")
	var sawPatchedVFIO, sawPatchedVFIOMigState, sawOSFreeMemGuard bool
	baseExec := fhBuild.ExecEnvHandler
	fhBuild.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
		if name == "make" {
			if b, err := fhBuild.ReadFile(filepath.Join(dir, "nvidia-vgpu-vfio", "nvidia-vgpu-vfio.c")); err == nil {
				sawPatchedVFIO = strings.Contains(string(b), "gs_apply_default_vgpu_params(vgpu_dev, parent_device);") &&
					strings.Contains(string(b), "module_param_cb(default_vgpu_params")
			}
			if b, err := fhBuild.ReadFile(filepath.Join(dir, "nvidia-vgpu-vfio", "vgpu-vfio-pci-core.c")); err == nil {
				sawPatchedVFIOMigState = strings.Contains(string(b), "*curr_state = vgpu_dev->migration_info.vfio_state;") &&
					!strings.Contains(string(b), "vfio_device_state")
			}
			if b, err := fhBuild.ReadFile(filepath.Join(dir, "nvidia", "os-interface.c")); err == nil {
				sawOSFreeMemGuard = strings.Contains(string(b), "if (unlikely(is_vmalloc_addr(address)))") &&
					strings.Contains(string(b), "WARN_ON_ONCE(1);")
			}
			// Simulate built nvidia-vgpu-vfio.ko containing the default_vgpu_params symbol marker.
			res, err := baseExec(env, dir, name, args)
			fhBuild.AddFile(filepath.Join(dir, "nvidia-vgpu-vfio.ko"), "BUILT-PATCHED-VFIO-default_vgpu_params")
			return res, err
		}
		return baseExec(env, dir, name, args)
	}

	cards := []CardInfo{
		{BDF: adaBDF, Device: devices.Entry(0x2783), FBTotalMiB: 12282},
		{BDF: bwBDF, Device: devices.Entry(0x2d04), FBTotalMiB: 16303},
	}
	p := &fakePatcher{}
	if _, err := Prepare(ctx, fhBuild, PrepareOptions{Config: cfg, Cards: cards, Patcher: p}); err != nil {
		t.Fatalf("Prepare #1 failed: %v", err)
	}
	if !sawPatchedVFIO {
		t.Fatalf("expected vgpu-vfio-default-params.patch applied to nvidia-vgpu-vfio/nvidia-vgpu-vfio.c before kbuild")
	}
	if !sawPatchedVFIOMigState {
		t.Fatalf("expected vgpu-vfio-mig-state.patch applied to nvidia-vgpu-vfio/vgpu-vfio-pci-core.c before kbuild")
	}
	if !sawOSFreeMemGuard {
		t.Fatalf("expected os-free-mem-vmalloc-guard.patch applied to nvidia/os-interface.c before kbuild")
	}
	stockVFIO, err := fhBuild.ReadFile(StockModuleBackupPath(fhBuild, "7.0.14-16-pve", "620.70.04", "nvidia-vgpu-vfio"))
	if err != nil || string(stockVFIO) != "STOCK-VFIO-KO-PAYLOAD" {
		t.Fatalf("stock nvidia-vgpu-vfio.ko backup = %q (err=%v), want STOCK-VFIO-KO-PAYLOAD", string(stockVFIO), err)
	}
	installedVFIO, err := fhBuild.ReadFile("/lib/modules/7.0.14-16-pve/updates/dkms/nvidia-vgpu-vfio.ko")
	if err != nil || string(installedVFIO) != "BUILT-PATCHED-VFIO-default_vgpu_params" {
		t.Fatalf("installed nvidia-vgpu-vfio.ko = %q (err=%v)", string(installedVFIO), err)
	}

	// Rebuild with --rebuild: stock backup must remain original stock, never overwritten!
	if _, err := Prepare(ctx, fhBuild, PrepareOptions{Config: cfg, Cards: cards, Patcher: p, Rebuild: true}); err != nil {
		t.Fatalf("Prepare #2 (rebuild) failed: %v", err)
	}
	stockVFIO2, err := fhBuild.ReadFile(StockModuleBackupPath(fhBuild, "7.0.14-16-pve", "620.70.04", "nvidia-vgpu-vfio"))
	if err != nil || string(stockVFIO2) != "STOCK-VFIO-KO-PAYLOAD" {
		t.Fatalf("stock nvidia-vgpu-vfio.ko backup clobbered on rebuild: %q (err=%v)", string(stockVFIO2), err)
	}

	// Even if stock backup is deleted, a rebuild must NOT back up the already-patched module carrying default_vgpu_params.
	_ = fhBuild.Remove(StockModuleBackupPath(fhBuild, "7.0.14-16-pve", "620.70.04", "nvidia-vgpu-vfio"))
	if _, err := Prepare(ctx, fhBuild, PrepareOptions{Config: cfg, Cards: cards, Patcher: p, Rebuild: true}); err != nil {
		t.Fatalf("Prepare #3 (rebuild without backup) failed: %v", err)
	}
	if _, err := fhBuild.Stat(StockModuleBackupPath(fhBuild, "7.0.14-16-pve", "620.70.04", "nvidia-vgpu-vfio")); err == nil {
		t.Fatalf("must not back up already-patched nvidia-vgpu-vfio.ko containing default_vgpu_params as stock")
	}
}

func TestPrepare_BuildIDFromELFOnCompressedXZInstall(t *testing.T) {
	fh := setupFakeDriverHost(t, "7.3.6-200.fc44.x86_64", "620.70.04", ".ko.xz")

	rawNote := []byte{
		0x04, 0x00, 0x00, 0x00,
		0x14, 0x00, 0x00, 0x00,
		0x03, 0x00, 0x00, 0x00,
		0x47, 0x4e, 0x55, 0x00,
		0xaa, 0xbb, 0xcc, 0xdd, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66,
		0x77, 0x88, 0x99, 0x00, 0xfe, 0xed, 0xfa, 0xce, 0xbe, 0xef,
	}
	const wantBuildID = "aabbccdd11223344556677889900feedfacebeef"
	builtELF := buildMinimalELFWithBuildIDNote(rawNote)

	baseExec := fh.ExecEnvHandler
	readelfCalled := false
	fh.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
		if name == "make" {
			res, err := baseExec(env, dir, name, args)
			fh.AddFileBytes(filepath.Join(dir, "nvidia.ko"), builtELF, 0o644)
			return res, err
		}
		if name == "readelf" {
			readelfCalled = true
			return sys.ExecResult{ExitCode: 1, Stderr: "readelf: Error: Not an ELF file"}, fmt.Errorf("readelf failed")
		}
		return baseExec(env, dir, name, args)
	}

	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF}
	cards := []CardInfo{{BDF: adaBDF, Device: devices.Entry(0x2704), FBTotalMiB: 12282}}

	res, err := Prepare(context.Background(), fh, PrepareOptions{
		Config:  cfg,
		Cards:   cards,
		Patcher: &fakePatcher{},
	})
	if err != nil {
		t.Fatalf("Prepare .ko.xz failed: %v", err)
	}
	if !strings.HasSuffix(res.InstalledPath, "/nvidia.ko.xz") {
		t.Fatalf("expected .ko.xz install path, got %q", res.InstalledPath)
	}
	if res.Record.ModuleBuildID != wantBuildID {
		t.Fatalf("BuildRecord.ModuleBuildID = %q, want %q", res.Record.ModuleBuildID, wantBuildID)
	}
	if readelfCalled {
		t.Fatalf("expected pure-Go ELF build-ID parsing without shelling out to readelf")
	}
}

type exdevRenameHost struct {
	*sys.FakeHost
}

func (e *exdevRenameHost) Rename(oldpath, newpath string) error {
	return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
}

func TestNVLibs_FedoraLib64XorgModulesAndEXDEVFallback(t *testing.T) {
	inConf := "Section \"OutputClass\"\n    Identifier \"nvidia\"\n    Driver \"nvidia\"\nEndSection\n"

	// 1. Fedora /usr/lib64 host places Xorg modules under /usr/lib64/xorg/modules,
	//    and cross-filesystem EXDEV on Rename falls back cleanly for both files and symlinks.
	base := sys.NewFakeHost()
	base.MkdirAll("/usr/lib64", 0o755)
	base.AddFile("/usr/lib64/libcuda.so.620.73.04", "preexisting-fedora-libcuda")
	base.AddSymlink("/usr/lib64/libcuda.so.1", "libcuda.so.old")

	extDir := "/tmp/extracted-grid-fedora"
	base.AddFile(extDir+"/libcuda.so.620.73.04", "new-libcuda")
	base.AddFile(extDir+"/nvidia_drv.so", "new-xorg-drv")
	base.AddFile(extDir+"/libglxserver_nvidia.so.620.73.04", "new-xorg-glx")
	base.AddFile(extDir+"/nvidia-drm-outputclass.conf", inConf)

	h := &exdevRenameHost{FakeHost: base}

	if got := DetectXorgModulesDir(h, "/usr/lib64"); got != "/usr/lib64/xorg/modules" {
		t.Fatalf("DetectXorgModulesDir(/usr/lib64) = %q, want /usr/lib64/xorg/modules", got)
	}
	if got := DetectXorgModulesDir(h, "/usr/lib/x86_64-linux-gnu"); got != "/usr/lib/xorg/modules" {
		t.Fatalf("DetectXorgModulesDir(/usr/lib/x86_64-linux-gnu) = %q, want /usr/lib/xorg/modules", got)
	}

	res, err := SyncHostLibs(context.Background(), h, NVLibsOptions{
		HostCUDA:      true,
		HostDesktop:   true,
		ExtractedDir:  extDir,
		DriverVersion: "620.73.04",
	})
	if err != nil {
		t.Fatalf("SyncHostLibs Fedora EXDEV: %v", err)
	}
	if len(res.Warnings) != 0 {
		t.Fatalf("unexpected warnings under EXDEV: %v", res.Warnings)
	}

	// Fedora Xorg modules landed in /usr/lib64/xorg/modules, not /usr/lib/xorg/modules.
	if _, err := h.Stat("/usr/lib64/xorg/modules/drivers/nvidia_drv.so"); err != nil {
		t.Fatalf("expected Fedora /usr/lib64/xorg/modules/drivers/nvidia_drv.so: %v", err)
	}
	if got, err := h.Readlink("/usr/lib64/xorg/modules/extensions/libglxserver_nvidia.so"); err != nil || got != "libglxserver_nvidia.so.620.73.04" {
		t.Fatalf("Fedora libglxserver_nvidia.so symlink = %q (err=%v)", got, err)
	}
	if _, err := h.Stat("/usr/lib/xorg/modules/drivers/nvidia_drv.so"); err == nil {
		t.Fatalf("should not install Xorg driver into /usr/lib/xorg/modules on Fedora /usr/lib64 host")
	}

	// Preexisting regular file and symlink were both backed up across EXDEV.
	if b, err := h.ReadFile("/var/lib/geforce-sriov/backup/usr/lib64/libcuda.so.620.73.04"); err != nil || string(b) != "preexisting-fedora-libcuda" {
		t.Fatalf("EXDEV regular-file backup = %q (err=%v)", string(b), err)
	}
	if tgt, err := h.Readlink("/var/lib/geforce-sriov/backup/usr/lib64/libcuda.so.1"); err != nil || tgt != "libcuda.so.old" {
		t.Fatalf("EXDEV symlink backup = %q (err=%v)", tgt, err)
	}

	// Rollback restores both regular file and symlink cleanly across EXDEV and removes /usr/lib64/xorg/modules files.
	offRes, err := SyncHostLibs(context.Background(), h, NVLibsOptions{
		HostCUDA:    false,
		HostDesktop: false,
	})
	if err != nil {
		t.Fatalf("SyncHostLibs rollback EXDEV: %v", err)
	}
	if len(offRes.Warnings) != 0 {
		t.Fatalf("unexpected rollback warnings under EXDEV: %v", offRes.Warnings)
	}
	if b, err := h.ReadFile("/usr/lib64/libcuda.so.620.73.04"); err != nil || string(b) != "preexisting-fedora-libcuda" {
		t.Fatalf("EXDEV rollback regular file = %q (err=%v)", string(b), err)
	}
	if tgt, err := h.Readlink("/usr/lib64/libcuda.so.1"); err != nil || tgt != "libcuda.so.old" {
		t.Fatalf("EXDEV rollback symlink = %q (err=%v)", tgt, err)
	}
	if _, err := h.Stat("/usr/lib64/xorg/modules/drivers/nvidia_drv.so"); err == nil {
		t.Fatalf("expected Fedora Xorg driver removed on rollback")
	}
}
