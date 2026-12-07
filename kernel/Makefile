# SPDX-License-Identifier: GPL-2.0-only OR MIT
# Out-of-tree build of geforce_sriov; the object list is in Kbuild.
# KVER selects an installed kernel, KDIR any prepared kernel build tree.
KVER ?= $(shell uname -r)
KDIR ?= /lib/modules/$(KVER)/build

# Detect kernel toolchain from .config, auto.conf, or autoconf.h.
# Clang + LLD uses LLVM=1; Clang with GNU ld uses CC=clang only.
KCFG := $(firstword $(wildcard $(KDIR)/.config $(KDIR)/include/config/auto.conf $(KDIR)/include/generated/autoconf.h))
IS_CLANG := $(if $(KCFG),$(shell grep -Eq '^(CONFIG_CC_IS_CLANG=y|#define[[:space:]]+CONFIG_CC_IS_CLANG[[:space:]]+1)$$' "$(KCFG)" 2>/dev/null && echo y))
IS_LLD := $(if $(KCFG),$(shell grep -Eq '^(CONFIG_LD_IS_LLD=y|#define[[:space:]]+CONFIG_LD_IS_LLD[[:space:]]+1)$$' "$(KCFG)" 2>/dev/null && echo y))
LLVM_ARG := $(if $(IS_CLANG),$(if $(IS_LLD),LLVM=1,CC=clang))

.PHONY: all modules clean
all: modules
modules clean:
	$(MAKE) -C "$(KDIR)" M="$(CURDIR)" $(LLVM_ARG) $@
