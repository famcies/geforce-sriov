package driver

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestDetectKernelToolchain(t *testing.T) {
	t.Run("gcc_dot_config_is_noop", func(t *testing.T) {
		fh := sys.NewFakeHost()
		kdir := "/lib/modules/6.8.12-test/build"
		fh.AddFile(kdir+"/.config", "CONFIG_CC_IS_GCC=y\n# CONFIG_CC_IS_CLANG is not set\n# CONFIG_LD_IS_LLD is not set\n")
		fh.LookPaths["llvm-objdump"] = "/usr/bin/llvm-objdump"

		tc := DetectKernelToolchain(fh, kdir)
		if tc.Clang || tc.LLD || tc.HasLLVMObjdump {
			t.Fatalf("expected zero KernelToolchain on GCC kernel, got %+v", tc)
		}
		if len(tc.MakeArgs()) != 0 || len(tc.EnvVars()) != 0 {
			t.Fatalf("expected empty MakeArgs/EnvVars on GCC kernel, got args=%v env=%v", tc.MakeArgs(), tc.EnvVars())
		}
	})

	t.Run("clang_lld_with_llvm_objdump", func(t *testing.T) {
		fh := sys.NewFakeHost()
		kdir := "/lib/modules/6.14.4-2-cachyos/build"
		fh.AddFile(kdir+"/.config", "CONFIG_CC_IS_CLANG=y\nCONFIG_LD_IS_LLD=y\n")
		fh.LookPaths["llvm-objdump"] = "/usr/bin/llvm-objdump"

		tc := DetectKernelToolchain(fh, kdir)
		want := []string{"LLVM=1", "CC=clang", "LD=ld.lld", "OBJDUMP=llvm-objdump"}
		if !reflect.DeepEqual(tc.MakeArgs(), want) {
			t.Fatalf("MakeArgs() = %v, want %v", tc.MakeArgs(), want)
		}
		if !reflect.DeepEqual(tc.EnvVars(), want) {
			t.Fatalf("EnvVars() = %v, want %v", tc.EnvVars(), want)
		}
	})

	t.Run("clang_lld_without_llvm_objdump", func(t *testing.T) {
		fh := sys.NewFakeHost()
		kdir := "/lib/modules/6.14.4-2-cachyos/build"
		fh.AddFile(kdir+"/.config", "CONFIG_CC_IS_CLANG=y\nCONFIG_LD_IS_LLD=y\n")

		tc := DetectKernelToolchain(fh, kdir)
		want := []string{"LLVM=1", "CC=clang", "LD=ld.lld"}
		if !reflect.DeepEqual(tc.MakeArgs(), want) {
			t.Fatalf("MakeArgs() = %v, want %v", tc.MakeArgs(), want)
		}
	})

	t.Run("clang_bfd_gnu_ld_sets_cc_only", func(t *testing.T) {
		fh := sys.NewFakeHost()
		kdir := "/lib/modules/6.14.4-clang-bfd/build"
		fh.AddFile(kdir+"/.config", "CONFIG_CC_IS_CLANG=y\n# CONFIG_LD_IS_LLD is not set\nCONFIG_LD_IS_BFD=y\n")
		fh.LookPaths["llvm-objdump"] = "/usr/bin/llvm-objdump"

		tc := DetectKernelToolchain(fh, kdir)
		want := []string{"CC=clang"}
		if !reflect.DeepEqual(tc.MakeArgs(), want) {
			t.Fatalf("MakeArgs() = %v, want %v", tc.MakeArgs(), want)
		}
		if !reflect.DeepEqual(tc.EnvVars(), want) {
			t.Fatalf("EnvVars() = %v, want %v", tc.EnvVars(), want)
		}
	})

	t.Run("fallback_to_auto_conf", func(t *testing.T) {
		fh := sys.NewFakeHost()
		kdir := "/lib/modules/6.14.4-2-cachyos/build"
		fh.AddFile(kdir+"/include/config/auto.conf", "CONFIG_CC_IS_CLANG=y\nCONFIG_LD_IS_LLD=y\n")

		tc := DetectKernelToolchain(fh, kdir)
		want := []string{"LLVM=1", "CC=clang", "LD=ld.lld"}
		if !reflect.DeepEqual(tc.MakeArgs(), want) {
			t.Fatalf("auto.conf fallback MakeArgs() = %v, want %v", tc.MakeArgs(), want)
		}
	})

	t.Run("fallback_to_autoconf_h", func(t *testing.T) {
		fh := sys.NewFakeHost()
		kdir := "/lib/modules/6.14.4-2-cachyos/build"
		fh.AddFile(kdir+"/include/generated/autoconf.h", "#define CONFIG_CC_IS_CLANG 1\n#define CONFIG_LD_IS_LLD 1\n")
		fh.LookPaths["llvm-objdump"] = "/usr/bin/llvm-objdump"

		tc := DetectKernelToolchain(fh, kdir)
		want := []string{"LLVM=1", "CC=clang", "LD=ld.lld", "OBJDUMP=llvm-objdump"}
		if !reflect.DeepEqual(tc.MakeArgs(), want) {
			t.Fatalf("autoconf.h fallback MakeArgs() = %v, want %v", tc.MakeArgs(), want)
		}
	})
}

func TestMergeEnvPreservesPathAndDeduplicatesOverrides(t *testing.T) {
	base := []string{"PATH=/usr/local/bin:/usr/bin", "HOME=/root", "CC=gcc", "LANG=C"}
	overrides := []string{"LLVM=1", "CC=clang", "LD=ld.lld"}
	got := MergeEnv(base, overrides)

	has := func(kv string) bool {
		for _, e := range got {
			if e == kv {
				return true
			}
		}
		return false
	}
	if !has("PATH=/usr/local/bin:/usr/bin") || !has("HOME=/root") || !has("LANG=C") {
		t.Fatalf("MergeEnv dropped base env entries: %v", got)
	}
	if has("CC=gcc") {
		t.Fatalf("MergeEnv failed to deduplicate overridden CC=gcc: %v", got)
	}
	if !has("LLVM=1") || !has("CC=clang") || !has("LD=ld.lld") {
		t.Fatalf("MergeEnv missing overrides: %v", got)
	}
}

func TestPrepareAndPeermem_ClangLLDToolchainWiring(t *testing.T) {
	const kver = "6.14.4-2-cachyos"
	const driverVer = "620.70.04"
	fh := setupFakeDriverHost(t, kver, driverVer, ".ko.zst")

	// Remove preinstalled driver source & plugin so HostRunPath installer executes too.
	_ = fh.RemoveAll("/usr/src/nvidia-" + driverVer)
	_ = fh.Remove("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so." + driverVer)
	_ = fh.Remove("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so")

	// Mark kernel as Clang+LLD with llvm-objdump present and RDMA headers for peermem.
	kdir := "/lib/modules/" + kver + "/build"
	fh.AddFile(kdir+"/.config", "CONFIG_CC_IS_CLANG=y\nCONFIG_LD_IS_LLD=y\n")
	fh.AddFile(kdir+"/include/rdma/peer_mem.h", "/* rdma */\n")
	fh.LookPaths["llvm-objdump"] = "/usr/bin/llvm-objdump"
	fh.AddFile("/root/NVIDIA-Linux-x86_64-"+driverVer+"-vgpu-kvm.run", "#!/bin/sh\n")

	baseExec := fh.ExecEnvHandler
	var runEnv []string
	var mainMakeArgs []string
	var peermemMakeArgs []string

	fh.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
		switch name {
		case "sh":
			runEnv = append([]string(nil), env...)
			// Simulate .run installing /usr/src/nvidia-<ver> + plugin + peermem source.
			srcBase := "/usr/src/nvidia-" + driverVer
			fh.AddFile(srcBase+"/Makefile", "modules:\n")
			fh.AddFile(srcBase+"/Kbuild", "obj-m := nvidia.o\n")
			fh.AddFile(srcBase+"/nvidia/nv-kernel.o_binary", "STOCK-OBJ-BYTES")
			fh.AddFile(srcBase+"/nvidia/nv.c", sampleNVC)
			fh.AddFile(srcBase+"/nvidia/nv-pci.c", sampleNVPciC)
			fh.AddFile(srcBase+"/nvidia/os-interface.c", sampleOSInterfaceC)
			fh.AddFile(srcBase+"/nvidia-vgpu-vfio/nvidia-vgpu-vfio.c", sampleVGPUVFIOC)
			fh.AddFile(srcBase+"/nvidia-vgpu-vfio/vgpu-vfio-pci-core.c", sampleVGPUVFIOPciCoreC)
			fh.AddFile(srcBase+"/nvidia-peermem/nvidia-peermem.c", "/* peermem */\n")
			fh.AddFile(srcBase+"/nvidia-peermem/nvidia-peermem.Kbuild", "obj-m += nvidia-peermem.o\n")
			fh.AddFileBytes("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so."+driverVer, []byte("STOCK-PLUGIN-"+driverVer), 0o755)
			fh.AddSymlink("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so", "libnvidia-vgpu.so."+driverVer)
			return sys.ExecResult{}, nil
		case "make":
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "NV_KERNEL_MODULES=nvidia-peermem") {
				peermemMakeArgs = append([]string(nil), args...)
				fh.AddFile(filepath.Join(dir, "nvidia-peermem.ko"), "BUILT-PEERMEM-KO")
				return sys.ExecResult{}, nil
			}
			mainMakeArgs = append([]string(nil), args...)
			fh.AddFile(filepath.Join(dir, "Module.symvers"), "0x0\tnv_sym\tnvidia\n")
			return baseExec(env, dir, name, args)
		}
		return baseExec(env, dir, name, args)
	}

	cfg := config.Default()
	cfg.DCUnlocks = true
	res, err := Prepare(context.Background(), fh, PrepareOptions{
		Config:        cfg,
		DriverVersion: driverVer,
		HostRunPath:   "/root/NVIDIA-Linux-x86_64-" + driverVer + "-vgpu-kvm.run",
		Patcher:       &fakePatcher{},
	})
	if err != nil {
		t.Fatalf("Prepare on Clang/LLD kernel failed: %v", err)
	}
	if res.Peermem == nil || !res.Peermem.Built {
		t.Fatalf("expected nvidia-peermem built, got %+v", res.Peermem)
	}

	// Verify .run env preserved PATH and added LLVM/CC/LD/OBJDUMP.
	hasPath := false
	for _, kv := range runEnv {
		if strings.HasPrefix(kv, "PATH=") {
			hasPath = true
		}
	}
	if !hasPath {
		t.Fatalf(".run env lost PATH: %v", runEnv)
	}
	for _, want := range []string{"LLVM=1", "CC=clang", "LD=ld.lld", "OBJDUMP=llvm-objdump"} {
		if !strings.Contains(strings.Join(runEnv, "\n"), want) {
			t.Fatalf(".run env missing %s: %v", want, runEnv)
		}
		if !strings.Contains(strings.Join(mainMakeArgs, " "), want) {
			t.Fatalf("main make args missing %s: %v", want, mainMakeArgs)
		}
		if !strings.Contains(strings.Join(peermemMakeArgs, " "), want) {
			t.Fatalf("peermem make args missing %s: %v", want, peermemMakeArgs)
		}
	}
}

func TestHeaderPackageName(t *testing.T) {
	cases := []struct {
		kver string
		want string
	}{
		{"7.0.14-16-pve", "pve-headers-7.0.14-16-pve"},
		{"6.14.0-63.fc42.x86_64", "kernel-devel-6.14.0-63.fc42.x86_64"},
		{"5.14.0-427.el9.x86_64", "kernel-devel-5.14.0-427.el9.x86_64"},
		{"6.14.4-2-cachyos", "linux-cachyos-headers"},
		{"6.12.22-1-cachyos-lts", "linux-cachyos-lts-headers"},
		{"6.14.4-arch1-1", "linux-headers"},
		{"6.14.4-zen1-1-zen", "linux-zen-headers"},
		{"6.14.4-hardened1-1-hardened", "linux-hardened-headers"},
		{"6.12.22-1-lts", "linux-lts-headers"},
		{"6.8.0-45-generic", "linux-headers-6.8.0-45-generic"},
	}
	for _, tc := range cases {
		if got := HeaderPackageName(tc.kver); got != tc.want {
			t.Errorf("HeaderPackageName(%q) = %q, want %q", tc.kver, got, tc.want)
		}
	}
}
