package driver

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// makeSyntheticModuleELF builds a minimal valid ELF64 relocatable object with
// executable .text (of textLen bytes filled with fillByte) and .modinfo
// containing version=<driverVer>, vermagic=<kernel>, and license=NVIDIA.
func makeSyntheticModuleELF(t *testing.T, driverVer, kernel string, textLen int, fillByte byte) []byte {
	t.Helper()
	text := bytes.Repeat([]byte{fillByte}, textLen)
	modinfo := []byte(fmt.Sprintf("version=%s\x00vermagic=%s SMP preempt mod_unload modversions \x00license=NVIDIA\x00", driverVer, kernel))
	shstrtab := []byte("\x00.text\x00.modinfo\x00.shstrtab\x00")

	const ehdrSize = 64
	const shdrSize = 64
	const numShdrs = 4 // NULL, .text, .modinfo, .shstrtab

	textOff := uint64(ehdrSize)
	modinfoOff := textOff + uint64(len(text))
	shstrOff := modinfoOff + uint64(len(modinfo))
	shoff := (shstrOff + uint64(len(shstrtab)) + 7) &^ 7

	buf := make([]byte, shoff+uint64(numShdrs*shdrSize))
	le := binary.LittleEndian

	// ELF64 header
	copy(buf[0:4], "\x7fELF")
	buf[4] = byte(elf.ELFCLASS64)
	buf[5] = byte(elf.ELFDATA2LSB)
	buf[6] = byte(elf.EV_CURRENT)
	le.PutUint16(buf[16:18], uint16(elf.ET_REL))
	le.PutUint16(buf[18:20], uint16(elf.EM_X86_64))
	le.PutUint32(buf[20:24], uint32(elf.EV_CURRENT))
	le.PutUint64(buf[40:48], shoff)
	le.PutUint16(buf[52:54], ehdrSize)
	le.PutUint16(buf[58:60], shdrSize)
	le.PutUint16(buf[60:62], numShdrs)
	le.PutUint16(buf[62:64], 3) // e_shstrndx = .shstrtab

	copy(buf[textOff:], text)
	copy(buf[modinfoOff:], modinfo)
	copy(buf[shstrOff:], shstrtab)

	writeShdr := func(idx int, nameOff uint32, typ elf.SectionType, flags elf.SectionFlag, off, size uint64) {
		base := int(shoff) + idx*shdrSize
		le.PutUint32(buf[base+0:base+4], nameOff)
		le.PutUint32(buf[base+4:base+8], uint32(typ))
		le.PutUint64(buf[base+8:base+16], uint64(flags))
		le.PutUint64(buf[base+24:base+32], off)
		le.PutUint64(buf[base+32:base+40], size)
		le.PutUint64(buf[base+48:base+56], 1)
	}
	// Section 0: SHT_NULL (all zeroes)
	// Section 1: .text
	writeShdr(1, 1, elf.SHT_PROGBITS, elf.SHF_ALLOC|elf.SHF_EXECINSTR, textOff, uint64(len(text)))
	// Section 2: .modinfo
	writeShdr(2, 7, elf.SHT_PROGBITS, elf.SHF_ALLOC, modinfoOff, uint64(len(modinfo)))
	// Section 3: .shstrtab
	writeShdr(3, 16, elf.SHT_STRTAB, 0, shstrOff, uint64(len(shstrtab)))

	return buf
}

// strictTextLenPatcher checks .text length equality in CompareText just like
// elfpatch.CompareText, catching any cross-branch stock-vs-patched comparison.
type strictTextLenPatcher struct {
	compareInputs [][2]string // pairs of (stockModVer, patchedModVer) seen by CompareText
	compareCalls  int
	abiCalls      int
}

func (p *strictTextLenPatcher) PatchObject(data []byte, plan PatchPlan) (*PatchResult, error) {
	patched := append([]byte(nil), data...)
	return &PatchResult{
		Data:         patched,
		Sites:        []PatchSite{{Name: "scheduler", FileOffset: 0, TextOffset: 0, Width: 1, Patched: true}},
		PatchsetHash: fmt.Sprintf("hash-r%d-disp%v", plan.Major, plan.KeepBootDisplay),
	}, nil
}

func (p *strictTextLenPatcher) PatchGrCaps(data []byte) ([]byte, string, error) {
	out := append([]byte("GRCAPS:"), data...)
	return out, sha256Hex(out), nil
}

func (p *strictTextLenPatcher) CompareText(stockKO, patchedKO []byte, _ []PatchSite) error {
	p.compareCalls++
	sVer := ReadModuleVersionFromELF(stockKO)
	pVer := ReadModuleVersionFromELF(patchedKO)
	p.compareInputs = append(p.compareInputs, [2]string{sVer, pVer})

	sf, err := elf.NewFile(bytes.NewReader(stockKO))
	if err != nil {
		return fmt.Errorf("stock ELF: %w", err)
	}
	pf, err := elf.NewFile(bytes.NewReader(patchedKO))
	if err != nil {
		return fmt.Errorf("patched ELF: %w", err)
	}
	sText, err := sf.Section(".text").Data()
	if err != nil {
		return err
	}
	pText, err := pf.Section(".text").Data()
	if err != nil {
		return err
	}
	if len(sText) != len(pText) {
		return fmt.Errorf("module .text sizes differ (stock=%d patched=%d)", len(sText), len(pText))
	}
	return nil
}

func (p *strictTextLenPatcher) ABICheck(_ string, _ []string, _, _ string) error {
	p.abiCalls++
	return nil
}

// TestStockBackup_CrossBranchSwitchAndHostCUDAOffCompareText detects the
// Window B rollback bug where switching 620.70.04 -> 580.159.01 in place left
// stock/<kernel>/nvidia.ko holding 620.70.04, causing subsequent setup with
// host_cuda=off (client_accept=false) to fail CompareText against the stale
// 620.70.04 stock module.
func TestStockBackup_CrossBranchSwitchAndHostCUDAOffCompareText(t *testing.T) {
	const kernel = "7.0.14-16-pve"
	const ver620 = "620.70.04"
	const ver580 = "580.159.01"

	stock620KO := makeSyntheticModuleELF(t, ver620, kernel, 1024, 0x90)
	built620KO := makeSyntheticModuleELF(t, ver620, kernel, 1024, 0x90)
	stock580KO := makeSyntheticModuleELF(t, ver580, kernel, 2048, 0xcc)
	built580KO := makeSyntheticModuleELF(t, ver580, kernel, 2048, 0xcc)

	fh := sys.NewFakeHost()
	fh.Kernel = kernel
	fh.AddFile("/lib/modules/"+kernel+"/build/Makefile", "all:\n")
	fh.AddFile("/lib/modules/"+kernel+"/build/Module.symvers", "")
	fh.AddFile("/proc/modules", "ext4 100 1 - Live 0x0\n")

	// Stage 620.70.04 source, stock module, and plugin.
	fh.AddFile("/usr/src/nvidia-"+ver620+"/Makefile", "modules:\n")
	fh.AddFile("/usr/src/nvidia-"+ver620+"/Kbuild", "obj-m := nvidia.o\n")
	fh.AddFile("/usr/src/nvidia-"+ver620+"/nvidia/nv.c", sampleNVC)
	fh.AddFile("/usr/src/nvidia-"+ver620+"/nvidia/nv-pci.c", sampleNVPciC)
	fh.AddFile("/usr/src/nvidia-"+ver620+"/nvidia/os-interface.c", sampleOSInterfaceC)
	fh.AddFile("/usr/src/nvidia-"+ver620+"/nvidia-vgpu-vfio/nvidia-vgpu-vfio.c", sampleVGPUVFIOC)
	fh.AddFile("/usr/src/nvidia-"+ver620+"/nvidia-vgpu-vfio/vgpu-vfio-pci-core.c", sampleVGPUVFIOPciCoreC)
	fh.AddFileBytes("/usr/src/nvidia-"+ver620+"/nvidia/nv-kernel.o_binary", stock620KO, 0o644)
	fh.AddFileBytes("/lib/modules/"+kernel+"/updates/dkms/nvidia.ko", stock620KO, 0o644)
	fh.AddFileBytes("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so."+ver620, []byte("plugin-620"), 0o755)
	fh.AddSymlink("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so", "libnvidia-vgpu.so."+ver620)

	// Stage 580.159.03 guest kernel tree for host_cuda=on (triggers client-accept.patch).
	guest580Dir := "/var/lib/geforce-sriov/nvidia/extracted-580.159.03"
	addFakeGuestKernelTree(fh, guest580Dir, "580.159.03", false)
	fh.AddFile("/usr/src/nvidia-"+ver580+"/common/inc/nv-linux.h", sampleNVLinuxH)
	fh.AddFile("/usr/src/nvidia-"+ver580+"/nvidia/nv.c", sampleNVC)
	fh.AddFile("/usr/src/nvidia-"+ver580+"/nvidia/nv-pci.c", sampleNVPciC)
	fh.AddFile("/usr/src/nvidia-"+ver580+"/nvidia/os-interface.c", sampleOSInterfaceC)
	fh.AddFile("/usr/src/nvidia-"+ver580+"/nvidia-vgpu-vfio/nvidia-vgpu-vfio.c", sampleVGPUVFIOC)
	fh.AddFile("/usr/src/nvidia-"+ver580+"/nvidia-vgpu-vfio/vgpu-vfio-pci-core.c", sampleVGPUVFIOPciCoreC)
	fh.AddFile("/usr/src/nvidia-"+ver580+"/Makefile", "modules:\n")
	fh.AddFile("/usr/src/nvidia-"+ver580+"/Kbuild", "obj-m := nvidia.o\n")
	fh.AddFileBytes("/usr/src/nvidia-"+ver580+"/nvidia/nv-kernel.o_binary", stock580KO, 0o644)
	fh.AddFileBytes("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so."+ver580, []byte("plugin-580"), 0o755)

	activeBuildKO := built620KO
	fh.ExecEnvHandler = func(_ []string, dir, name string, args []string) (sys.ExecResult, error) {
		switch name {
		case "modinfo":
			return sys.ExecResult{Stdout: "NVIDIA\n"}, nil
		case "make":
			mods := []string{"nvidia"}
			for _, a := range args {
				if strings.HasPrefix(a, "NV_KERNEL_MODULES=") {
					mods = strings.Fields(strings.TrimPrefix(a, "NV_KERNEL_MODULES="))
				}
			}
			for _, m := range mods {
				if m == "nvidia" {
					fh.AddFileBytes(filepath.Join(dir, "nvidia.ko"), activeBuildKO, 0o644)
				} else {
					fh.AddFile(filepath.Join(dir, m+".ko"), "BUILT-"+m)
				}
			}
			return sys.ExecResult{}, nil
		case "depmod", "readelf":
			return sys.ExecResult{Stdout: "Build ID: 123456\n"}, nil
		default:
			return sys.ExecResult{}, nil
		}
	}

	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	cards := []CardInfo{{BDF: adaBDF, Device: devices.Entry(0x2704)}}
	p := &strictTextLenPatcher{}

	// 1. Window A: prepare 620.70.04 (host_cuda=off).
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF}
	resA, err := Prepare(context.Background(), fh, PrepareOptions{
		Config:        cfg,
		Cards:         cards,
		DriverVersion: ver620,
		Patcher:       p,
	})
	if err != nil {
		t.Fatalf("Window A (620.70.04) Prepare failed: %v", err)
	}
	if resA.Record.StockSHA256 != sha256Hex(stock620KO) {
		t.Fatalf("Window A stock_sha256 = %s, want %s", resA.Record.StockSHA256, sha256Hex(stock620KO))
	}
	if got, err := fh.ReadFile(StockBackupPath(fh, kernel, ver620)); err != nil || !bytes.Equal(got, stock620KO) {
		t.Fatalf("expected versioned 620 stock backup, err=%v", err)
	}
	if target, err := fh.Readlink(LegacyStockBackupPath(fh, kernel)); err != nil || target != filepath.Join(ver620, "nvidia.ko") {
		t.Fatalf("expected legacy symlink -> %s/nvidia.ko, got %q (err=%v)", ver620, target, err)
	}

	// 2. Window B install: simulate NVIDIA 580.159.01 .run installer replacing
	//    /lib/modules/.../nvidia.ko with stock 580.159.01, then Prepare with host_cuda=on.
	fh.AddFileBytes("/lib/modules/"+kernel+"/updates/dkms/nvidia.ko", stock580KO, 0o644)
	activeBuildKO = built580KO
	cfgCUDA := cfg
	cfgCUDA.HostCUDA = true
	cfgCUDA.P2P = config.P2POff
	resB, err := Prepare(context.Background(), fh, PrepareOptions{
		Config:            cfgCUDA,
		Cards:             cards,
		DriverVersion:     ver580,
		LinuxGuestRunPath: guest580Dir,
		LinuxGuestVersion: "580.159.03",
		Patcher:           p,
		Rebuild:           true,
	})
	if err != nil {
		t.Fatalf("Window B (580.159.01 host_cuda=on) Prepare failed: %v", err)
	}
	if !resB.Record.ClientAccept {
		t.Fatalf("expected client_accept=true on Window B host_cuda=on")
	}
	if resB.Record.StockSHA256 != sha256Hex(stock580KO) {
		t.Fatalf("Window B stock_sha256 = %s, want 580 stock %s (must not reuse 620 stock)", resB.Record.StockSHA256, sha256Hex(stock580KO))
	}
	// Both versioned backups must exist and active symlink must point to 580.159.01.
	if got, err := fh.ReadFile(StockBackupPath(fh, kernel, ver580)); err != nil || !bytes.Equal(got, stock580KO) {
		t.Fatalf("expected versioned 580 stock backup, err=%v", err)
	}
	if got, err := fh.ReadFile(StockBackupPath(fh, kernel, ver620)); err != nil || !bytes.Equal(got, stock620KO) {
		t.Fatalf("expected 620 stock backup preserved, err=%v", err)
	}
	if target, err := fh.Readlink(LegacyStockBackupPath(fh, kernel)); err != nil || target != filepath.Join(ver580, "nvidia.ko") {
		t.Fatalf("expected legacy symlink -> %s/nvidia.ko, got %q (err=%v)", ver580, target, err)
	}

	// 3. Window B rollback: host_display=off, host_cuda=off, openc_scheduler=off (no nv.c source patches).
	//    Post-link CompareText MUST run against 580.159.01 stock and succeed.
	p.compareInputs = nil
	cfgOff := cfg
	cfgOff.HostCUDA = false
	cfgOff.HostDisplay = config.HostDisplayOff
	cfgOff.P2P = config.P2POff
	cfgOff.OpenCScheduler = false
	resRollback, err := Prepare(context.Background(), fh, PrepareOptions{
		Config:        cfgOff,
		Cards:         cards,
		DriverVersion: ver580,
		Patcher:       p,
	})
	if err != nil {
		t.Fatalf("Window B rollback (580.159.01 host_cuda=off) Prepare failed: %v", err)
	}
	if resRollback.Record.ClientAccept {
		t.Fatalf("expected client_accept=false on rollback")
	}
	if len(p.compareInputs) != 1 {
		t.Fatalf("expected 1 CompareText call (pre-link obj; post-link ko skipped due to os-free-mem-vmalloc-guard.patch), got %d (%v)", len(p.compareInputs), p.compareInputs)
	}
	for i, pair := range p.compareInputs {
		if pair[0] != ver580 || pair[1] != ver580 {
			t.Fatalf("CompareText call #%d compared stock=%q vs patched=%q, want %q vs %q", i, pair[0], pair[1], ver580, ver580)
		}
	}
}

// TestStockBackup_LegacyStaleCrossBranchRecoveryOnHostCUDAOff reproduces the
// pre-fix broken host state (legacy regular file stock/<kernel>/nvidia.ko holds
// 620.70.04 while driver-build and the installed module are already patched
// 580.159.01) and verifies Prepare recovers cleanly when toggling host_cuda=off.
func TestStockBackup_LegacyStaleCrossBranchRecoveryOnHostCUDAOff(t *testing.T) {
	const kernel = "7.0.14-16-pve"
	const ver620 = "620.70.04"
	const ver580 = "580.159.01"

	stock620KO := makeSyntheticModuleELF(t, ver620, kernel, 1024, 0x90)
	obj580 := makeSyntheticModuleELF(t, ver580, kernel, 2048, 0xcc)
	patched580OldKO := makeSyntheticModuleELF(t, ver580, kernel, 2112, 0xdd) // simulates prior client_accept build
	built580NewKO := makeSyntheticModuleELF(t, ver580, kernel, 2048, 0xcc)

	fh := sys.NewFakeHost()
	fh.Kernel = kernel
	fh.AddFile("/lib/modules/"+kernel+"/build/Makefile", "all:\n")
	fh.AddFile("/lib/modules/"+kernel+"/build/Module.symvers", "")
	fh.AddFile("/proc/modules", "ext4 100 1 - Live 0x0\n")

	fh.AddFile("/usr/src/nvidia-"+ver580+"/Makefile", "modules:\n")
	fh.AddFile("/usr/src/nvidia-"+ver580+"/Kbuild", "obj-m := nvidia.o\n")
	fh.AddFile("/usr/src/nvidia-"+ver580+"/nvidia/nv.c", sampleNVC)
	fh.AddFile("/usr/src/nvidia-"+ver580+"/nvidia/nv-pci.c", sampleNVPciC)
	fh.AddFile("/usr/src/nvidia-"+ver580+"/nvidia/os-interface.c", sampleOSInterfaceC)
	fh.AddFile("/usr/src/nvidia-"+ver580+"/nvidia-vgpu-vfio/nvidia-vgpu-vfio.c", sampleVGPUVFIOC)
	fh.AddFile("/usr/src/nvidia-"+ver580+"/nvidia-vgpu-vfio/vgpu-vfio-pci-core.c", sampleVGPUVFIOPciCoreC)
	fh.AddFileBytes("/usr/src/nvidia-"+ver580+"/nvidia/nv-kernel.o_binary", obj580, 0o644)
	fh.AddFileBytes("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so."+ver580, []byte("plugin-580"), 0o755)
	fh.AddSymlink("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so", "libnvidia-vgpu.so."+ver580)

	// Pre-fix broken state: legacy unversioned stock/<kernel>/nvidia.ko is 620.70.04,
	// while installed nvidia.ko is ALREADY our patched 580.159.01 build.
	fh.AddFileBytes(LegacyStockBackupPath(fh, kernel), stock620KO, 0o644)
	fh.AddFileBytes("/lib/modules/"+kernel+"/updates/dkms/nvidia.ko", patched580OldKO, 0o644)

	priorRec := config.BuildRecord{
		Kernel:        kernel,
		DriverVersion: ver580,
		ModuleSHA256:  sha256Hex(patched580OldKO),
		StockSHA256:   sha256Hex(stock620KO),
		AdaPlacement:  true,
		AdaSlot:       true,
		VFCount:       true,
		GrCaps:        true,
		ClientAccept:  true,
	}
	fh.AddFileBytes(config.DriverBuildPath, config.FormatBuildRecord(priorRec), 0o644)
	fh.AddFileBytes(config.DriverBuildPathForKernel(kernel), config.FormatBuildRecord(priorRec), 0o644)

	fh.ExecEnvHandler = func(_ []string, dir, name string, args []string) (sys.ExecResult, error) {
		switch name {
		case "modinfo":
			return sys.ExecResult{Stdout: "NVIDIA\n"}, nil
		case "make":
			fh.AddFileBytes(filepath.Join(dir, "nvidia.ko"), built580NewKO, 0o644)
			fh.AddFile(filepath.Join(dir, "nvidia-vgpu-vfio.ko"), "BUILT-VFIO-580")
			return sys.ExecResult{}, nil
		case "depmod", "readelf":
			return sys.ExecResult{Stdout: "Build ID: 999999\n"}, nil
		default:
			return sys.ExecResult{}, nil
		}
	}

	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF}
	cfg.HostCUDA = false
	cfg.HostDisplay = config.HostDisplayOff
	cfg.P2P = config.P2POff
	cfg.OpenCScheduler = false

	p := &strictTextLenPatcher{}
	res, err := Prepare(context.Background(), fh, PrepareOptions{
		Config:        cfg,
		Cards:         []CardInfo{{BDF: adaBDF, Device: devices.Entry(0x2704)}},
		DriverVersion: ver580,
		Patcher:       p,
	})
	if err != nil {
		t.Fatalf("Prepare recovery on legacy cross-branch host failed: %v", err)
	}
	// Pre-link CompareText on nv-kernel.o_binary must still run once; post-link
	// CompareText must NOT have been invoked against stale 620 or already-patched 580.
	if p.compareCalls != 1 {
		t.Fatalf("expected exactly 1 CompareText call (pre-link obj only), got %d (%v)", p.compareCalls, p.compareInputs)
	}
	if p.abiCalls != 1 {
		t.Fatalf("expected ABICheck to run once, got %d", p.abiCalls)
	}
	if res.Record.StockSHA256 != "" {
		t.Fatalf("expected empty stock_sha256 when no matching stock backup exists, got %q", res.Record.StockSHA256)
	}
	// Stale 620 legacy file must be archived under 620.70.04 and unversioned path cleared.
	if got, err := fh.ReadFile(StockBackupPath(fh, kernel, ver620)); err != nil || !bytes.Equal(got, stock620KO) {
		t.Fatalf("expected stale legacy 620 backup archived at %s, err=%v", StockBackupPath(fh, kernel, ver620), err)
	}
	if _, err := fh.Lstat(LegacyStockBackupPath(fh, kernel)); err == nil {
		t.Fatalf("expected misleading unversioned stock/<kernel>/nvidia.ko removed when 580 stock is absent")
	}
	// Must never save the already-patched 580 module as stock!
	if _, err := fh.Stat(StockBackupPath(fh, kernel, ver580)); err == nil {
		t.Fatalf("must not save already-patched 580 module as stock backup")
	}
	var sawWarn bool
	for _, w := range res.Warnings {
		if strings.Contains(w, "no stock nvidia.ko backup found for driver "+ver580) {
			sawWarn = true
		}
	}
	if !sawWarn {
		t.Fatalf("expected clear warning about missing stock backup, got warnings=%v", res.Warnings)
	}
}

// TestStockBackup_LegacyMatchingMigratedAndMismatchedInstalledSkipped verifies:
//  1. A legacy regular file stock/<kernel>/nvidia.ko matching the active driver
//     is reused for CompareText and migrated to stock/<kernel>/<ver>/nvidia.ko + symlink.
//  2. An installed nvidia.ko carrying a different driver's .modinfo version is
//     neither compared against nor backed up as the target driver's stock.
func TestStockBackup_LegacyMatchingMigratedAndMismatchedInstalledSkipped(t *testing.T) {
	const kernel = "7.0.14-16-pve"

	t.Run("legacy-matching-migrated", func(t *testing.T) {
		const ver = "620.70.04"
		stockKO := makeSyntheticModuleELF(t, ver, kernel, 1024, 0x90)
		builtKO := makeSyntheticModuleELF(t, ver, kernel, 1024, 0x90)

		fh := sys.NewFakeHost()
		fh.Kernel = kernel
		fh.AddFile("/lib/modules/"+kernel+"/build/Makefile", "all:\n")
		fh.AddFile("/lib/modules/"+kernel+"/build/Module.symvers", "")
		fh.AddFile("/proc/modules", "ext4 100 1 - Live 0x0\n")
		fh.AddFile("/usr/src/nvidia-"+ver+"/Makefile", "modules:\n")
		fh.AddFile("/usr/src/nvidia-"+ver+"/Kbuild", "obj-m := nvidia.o\n")
		fh.AddFile("/usr/src/nvidia-"+ver+"/nvidia/nv.c", sampleNVC)
		fh.AddFile("/usr/src/nvidia-"+ver+"/nvidia/nv-pci.c", sampleNVPciC)
		fh.AddFile("/usr/src/nvidia-"+ver+"/nvidia/os-interface.c", sampleOSInterfaceC)
		fh.AddFile("/usr/src/nvidia-"+ver+"/nvidia-vgpu-vfio/nvidia-vgpu-vfio.c", sampleVGPUVFIOC)
		fh.AddFile("/usr/src/nvidia-"+ver+"/nvidia-vgpu-vfio/vgpu-vfio-pci-core.c", sampleVGPUVFIOPciCoreC)
		fh.AddFileBytes("/usr/src/nvidia-"+ver+"/nvidia/nv-kernel.o_binary", stockKO, 0o644)
		fh.AddFileBytes("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so."+ver, []byte("plugin-620"), 0o755)
		fh.AddSymlink("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so", "libnvidia-vgpu.so."+ver)

		// Legacy regular file matches 620.70.04; installed module is already patched.
		fh.AddFileBytes(LegacyStockBackupPath(fh, kernel), stockKO, 0o644)
		fh.AddFileBytes("/lib/modules/"+kernel+"/updates/dkms/nvidia.ko", builtKO, 0o644)

		fh.ExecEnvHandler = func(_ []string, dir, name string, _ []string) (sys.ExecResult, error) {
			switch name {
			case "modinfo":
				return sys.ExecResult{Stdout: "NVIDIA\n"}, nil
			case "make":
				fh.AddFileBytes(filepath.Join(dir, "nvidia.ko"), builtKO, 0o644)
				fh.AddFile(filepath.Join(dir, "nvidia-vgpu-vfio.ko"), "BUILT-VFIO-620")
				return sys.ExecResult{}, nil
			default:
				return sys.ExecResult{Stdout: "Build ID: abc\n"}, nil
			}
		}

		adaBDF, _ := devices.ParsePF("0000:03:00.0")
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.P2P = config.P2POff
		cfg.OpenCScheduler = false
		p := &strictTextLenPatcher{}
		if _, err := Prepare(context.Background(), fh, PrepareOptions{
			Config:        cfg,
			Cards:         []CardInfo{{BDF: adaBDF, Device: devices.Entry(0x2704)}},
			DriverVersion: ver,
			Patcher:       p,
		}); err != nil {
			t.Fatalf("Prepare with matching legacy backup failed: %v", err)
		}
		if p.compareCalls != 1 {
			t.Fatalf("expected 1 CompareText call (pre-link obj), got %d", p.compareCalls)
		}
		if got, err := fh.ReadFile(StockBackupPath(fh, kernel, ver)); err != nil || !bytes.Equal(got, stockKO) {
			t.Fatalf("expected migrated versioned backup, err=%v", err)
		}
		if target, err := fh.Readlink(LegacyStockBackupPath(fh, kernel)); err != nil || target != filepath.Join(ver, "nvidia.ko") {
			t.Fatalf("expected legacy path converted to symlink -> %s/nvidia.ko, got %q (err=%v)", ver, target, err)
		}
	})

	t.Run("mismatched-installed-module-skipped", func(t *testing.T) {
		const ver620 = "620.70.04"
		const ver580 = "580.159.01"
		installed620KO := makeSyntheticModuleELF(t, ver620, kernel, 1024, 0x90)
		obj580 := makeSyntheticModuleELF(t, ver580, kernel, 2048, 0xcc)
		built580KO := makeSyntheticModuleELF(t, ver580, kernel, 2048, 0xcc)

		fh := sys.NewFakeHost()
		fh.Kernel = kernel
		fh.AddFile("/lib/modules/"+kernel+"/build/Makefile", "all:\n")
		fh.AddFile("/lib/modules/"+kernel+"/build/Module.symvers", "")
		fh.AddFile("/proc/modules", "ext4 100 1 - Live 0x0\n")
		fh.AddFile("/usr/src/nvidia-"+ver580+"/Makefile", "modules:\n")
		fh.AddFile("/usr/src/nvidia-"+ver580+"/Kbuild", "obj-m := nvidia.o\n")
		fh.AddFile("/usr/src/nvidia-"+ver580+"/nvidia/nv.c", sampleNVC)
		fh.AddFile("/usr/src/nvidia-"+ver580+"/nvidia/nv-pci.c", sampleNVPciC)
		fh.AddFile("/usr/src/nvidia-"+ver580+"/nvidia/os-interface.c", sampleOSInterfaceC)
		fh.AddFile("/usr/src/nvidia-"+ver580+"/nvidia-vgpu-vfio/nvidia-vgpu-vfio.c", sampleVGPUVFIOC)
		fh.AddFile("/usr/src/nvidia-"+ver580+"/nvidia-vgpu-vfio/vgpu-vfio-pci-core.c", sampleVGPUVFIOPciCoreC)
		fh.AddFileBytes("/usr/src/nvidia-"+ver580+"/nvidia/nv-kernel.o_binary", obj580, 0o644)
		fh.AddFileBytes("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so."+ver580, []byte("plugin-580"), 0o755)
		fh.AddSymlink("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so", "libnvidia-vgpu.so."+ver580)
		// Installed nvidia.ko is still 620.70.04 while building 580.159.01.
		fh.AddFileBytes("/lib/modules/"+kernel+"/updates/dkms/nvidia.ko", installed620KO, 0o644)

		fh.ExecEnvHandler = func(_ []string, dir, name string, _ []string) (sys.ExecResult, error) {
			switch name {
			case "modinfo":
				return sys.ExecResult{Stdout: "NVIDIA\n"}, nil
			case "make":
				fh.AddFileBytes(filepath.Join(dir, "nvidia.ko"), built580KO, 0o644)
				fh.AddFile(filepath.Join(dir, "nvidia-vgpu-vfio.ko"), "BUILT-VFIO-580")
				return sys.ExecResult{}, nil
			default:
				return sys.ExecResult{Stdout: "Build ID: def\n"}, nil
			}
		}

		adaBDF, _ := devices.ParsePF("0000:03:00.0")
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.P2P = config.P2POff
		cfg.OpenCScheduler = false
		p := &strictTextLenPatcher{}
		res, err := Prepare(context.Background(), fh, PrepareOptions{
			Config:        cfg,
			Cards:         []CardInfo{{BDF: adaBDF, Device: devices.Entry(0x2704)}},
			DriverVersion: ver580,
			Patcher:       p,
		})
		if err != nil {
			t.Fatalf("Prepare with mismatched installed module failed: %v", err)
		}
		if p.compareCalls != 1 {
			t.Fatalf("expected only pre-link CompareText call (1), got %d", p.compareCalls)
		}
		if _, err := fh.Stat(StockBackupPath(fh, kernel, ver580)); err == nil {
			t.Fatalf("must not save 620.70.04 installed module as 580.159.01 stock backup")
		}
		if res.Record.StockSHA256 != "" {
			t.Fatalf("expected empty StockSHA256, got %q", res.Record.StockSHA256)
		}
	})
}
