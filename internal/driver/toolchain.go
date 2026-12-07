package driver

import (
	"path/filepath"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// KernelToolchain describes the compiler/linker toolchain recorded by a target
// Linux kernel build directory (for example Clang + LLD on CachyOS or custom
// LLVM-built kernels vs. default GCC kernels).
type KernelToolchain struct {
	Clang          bool
	LLD            bool
	HasLLVMObjdump bool
}

// MakeArgs returns the extra kbuild make variable assignments required to build
// out-of-tree modules against this kernel. GCC kernels return nil (zero change).
func (t KernelToolchain) MakeArgs() []string {
	if !t.Clang {
		return nil
	}
	if !t.LLD {
		return []string{"CC=clang"}
	}
	args := []string{"LLVM=1", "CC=clang", "LD=ld.lld"}
	if t.HasLLVMObjdump {
		args = append(args, "OBJDUMP=llvm-objdump")
	}
	return args
}

// EnvVars returns the environment variable assignments matching MakeArgs for
// installers or hooks (such as NVIDIA's .run --dkms invocation). GCC kernels
// return nil.
func (t KernelToolchain) EnvVars() []string {
	return t.MakeArgs()
}

// DetectKernelToolchain inspects kdir for kernel toolchain configuration in
// order: .config, include/config/auto.conf, include/generated/autoconf.h.
// CONFIG_CC_IS_CLANG and CONFIG_LD_IS_LLD are evaluated independently so
// Clang + GNU ld kernels only set CC=clang while Clang + LLD kernels set
// LLVM=1 CC=clang LD=ld.lld (plus OBJDUMP=llvm-objdump when llvm-objdump is
// present in PATH). GCC kernels return the zero value.
func DetectKernelToolchain(h sys.Host, kdir string) KernelToolchain {
	if h == nil || kdir == "" {
		return KernelToolchain{}
	}
	candidates := []string{
		filepath.Join(kdir, ".config"),
		filepath.Join(kdir, "include", "config", "auto.conf"),
		filepath.Join(kdir, "include", "generated", "autoconf.h"),
	}
	for _, p := range candidates {
		data, err := h.ReadFile(p)
		if err != nil {
			continue
		}
		return parseKernelToolchainConfig(h, string(data))
	}
	return KernelToolchain{}
}

func parseKernelToolchainConfig(h sys.Host, content string) KernelToolchain {
	var isClang, isLLD bool
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if line == "CONFIG_CC_IS_CLANG=y" || isAutoconfDefineOne(line, "CONFIG_CC_IS_CLANG") {
			isClang = true
			continue
		}
		if line == "CONFIG_LD_IS_LLD=y" || isAutoconfDefineOne(line, "CONFIG_LD_IS_LLD") {
			isLLD = true
			continue
		}
	}
	if !isClang {
		return KernelToolchain{}
	}
	tc := KernelToolchain{
		Clang: true,
		LLD:   isLLD,
	}
	if isLLD {
		if _, err := h.LookPath("llvm-objdump"); err == nil {
			tc.HasLLVMObjdump = true
		}
	}
	return tc
}

func isAutoconfDefineOne(line, sym string) bool {
	if !strings.HasPrefix(line, "#define") {
		return false
	}
	fields := strings.Fields(line)
	return len(fields) >= 3 && fields[0] == "#define" && fields[1] == sym && fields[2] == "1"
}

// MergeEnv merges base (typically os.Environ()) with overrides (KEY=VAL pairs),
// preserving all unrelated entries (such as PATH) while deduplicating any keys
// replaced by overrides.
func MergeEnv(base, overrides []string) []string {
	if len(overrides) == 0 {
		return append([]string(nil), base...)
	}
	overKeys := make(map[string]struct{}, len(overrides))
	for _, kv := range overrides {
		if k, _, ok := strings.Cut(kv, "="); ok && k != "" {
			overKeys[k] = struct{}{}
		}
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		if k, _, ok := strings.Cut(kv, "="); ok {
			if _, replaced := overKeys[k]; replaced {
				continue
			}
		}
		out = append(out, kv)
	}
	out = append(out, overrides...)
	return out
}
