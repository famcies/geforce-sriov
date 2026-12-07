# Technical reference

Architecture of `geforce-sriov 0.6.0` (single static Go binary plus minimal C PCI bus-ops helper and identity hook), host kernel, P2P, datacenter, live migration, MIG, and R580 plugin patches, boot sequence, standalone `geforce-sriov patch` CLI, and component internals.

## Contents

- [Go + Minimal C architecture](#go--minimal-c-architecture)
- [Host binary patches](#host-binary-patches)
- [Boot sequence and host files](#boot-sequence-and-host-files)
- [Standalone patch CLI](#standalone-patch-cli)
- [PCI bus-ops helper and ARI booter](#pci-bus-ops-helper-and-ari-booter)
- [Userspace identity hook](#userspace-identity-hook)
- [The vGPU type table](#the-vgpu-type-table)
- [Companion modules and host libraries](#companion-modules-and-host-libraries)
- [Guest-side components](#guest-side-components)

## Go + Minimal C architecture

`geforce-sriov 0.6.0` packs host setup, ELF patching, booter firmware extraction, driver builds, activation, diagnostics, and VM management into one static Go binary (`CGO_ENABLED=0`), with embedded `driver-patches/` and `systemd/` templates (`assets.go`). C is used only where the kernel or dynamic linker requires it.

```mermaid
flowchart TD
    subgraph GO["Single static Go binary (/usr/local/bin/geforce-sriov)"]
        SETUP["setup / rebuild<br/>bundle extract, booter verify, driver build, hooks, ISO"]
        ELF["internal/elfpatch<br/>pattern-based x86_64 ELF patcher + ABI verifier"]
        ACT["activate / livepatch / retype<br/>ARI/ReBAR, boot self-heal, PCI rescan, VF types, vgpu_params"]
        VM["vm<br/>Proxmox / libvirt / QEMU attach, detach, iso, types"]
        DIAG["status / check / report / uninstall"]
    end

    subgraph C["Minimal C components"]
        KMOD["kernel/geforce_sriov.c (DKMS PCI bus-ops helper)<br/>pci_bus_set_ops(), no CONFIG_LIVEPATCH"]
        HOOK["hook/libgeforce_sriov.so (LD_PRELOAD)<br/>rewrites PCI/subsystem IDs in nvidia-vgpud"]
    end

    ACT --> KMOD
    ACT --> HOOK
    SETUP --> ELF --> NV["Patched nvidia.ko + scaled vgpuConfig.xml"]
```

- **Go CLI (`/usr/local/bin/geforce-sriov`):** Owns configuration, NVIDIA bundle extraction, SHA-256 verification and pure-Go extraction of MIT/GPL `open-gpu-kernel-modules` booter firmware when supplied via `--nvkms-source` or staged locally in `/lib/firmware/geforce-sriov/booter/` (never bundled in the repository; Ada and Ampere fall back cleanly to 4-VF mode if absent), kbuild/companion compilation, pure-Go ELF patching, PCI rescan/activation, VF ReBAR sizing, mixed-size placement solving, VM management, and manifest-based uninstall.
- **PCI bus-ops helper (`kernel/geforce_sriov.c`):** Out-of-tree Linux kernel module (built via DKMS) using standard `pci_bus_set_ops()` with zero `CONFIG_LIVEPATCH` dependency and zero livepatch kernel taint. Raises `TotalVFs` (`1..32`) on standard-chain SR-IOV PFs (Blackwell, ARI-unlocked Ada, and ARI-unlocked Ampere above 16 VFs), or exposes hidden SR-IOV (`0xBCC`), ARI (`0xC14`), and MSI-X (`0xC8`) on legacy non-ARI Ampere/Ada cards. Unloads cleanly via `modprobe -r` when `sriov_numvfs == 0`. Ampere hosts requesting 16 or fewer VFs with ARI active need no helper module at all. See [PCI bus-ops helper and ARI booter](#pci-bus-ops-helper-and-ari-booter).
- **Identity hook (`hook/libgeforce_sriov.so`):** Minimal C11 shared library (`libc` + `libdl` only) preloaded exclusively into `nvidia-vgpud` to rewrite read-only PCI identity replies to the generation's vGPU target plus a per-VRAM subsystem ID. See [Userspace identity hook](#userspace-identity-hook).

Both C components share the 217-GPU catalog and validation helpers in `include/gs_devices.h`, mirrored in Go by `internal/devices` and checked by parity tests. Per-card mechanism skipping (D194) enables `livepatch`, `identity`, and `vfcount` only where live hardware probing requires them.

<details>
<summary>Go package layout (13 packages)</summary>

| Component | Ownership |
|---|---|
| `cmd/geforce-sriov` | CLI entrypoint, subcommand dispatch (`setup`, `status`, `check`, `activate`, `rebuild`, `vm`, `report`, `devices`, `uninstall`, `livepatch`, `retype`, `patch`), `--root-dir`/`--sysfs-root` test flags, `bootheal.go`, and `patcher_adapter.go`. |
| `assets.go` | Embeds `driver-patches/*.patch` (`DriverPatches`) and `systemd/*.in` + `systemd/*/*.in` (`SystemdUnits`) via `//go:embed`. |
| `internal/devices` | Shared 217-GPU catalog (`table.go`), canonical PCI BDF helpers (`bdf.go`), generation traits, VF geometry checks, and D194 mechanism planner (`mech.go`). |
| `internal/config` | `/etc/geforce-sriov/config` parser/writer (max 64 KiB, 128 keys) and state serializers (`driver-build`, `installed-files`, `type-table`, `prepare-attempt`). |
| `internal/sys` | `Host` OS abstraction for filesystem, atomic writes, `flock` (`/run/geforce-sriov/lock`), sysfs, procfs, systemd notifications, and subprocesses (`RealHost` / `FakeHost`). |
| `internal/bundle` | NVIDIA KVM vGPU `.zip` extraction, version parsing, input cache (`/var/lib/geforce-sriov/inputs/`), and optional `open-gpu-kernel-modules` NVKMS lookup. |
| `internal/booter` | Pure-Go SHA-256 verified extraction of Ada/Ampere booter firmware from official NVIDIA MIT/GPL kernel module sources (`extract.go`) and 3/4-slot SEC2 Level-3 PLM unlock, VF BAR1, and SM Speed-Select FP32 Tensor register helpers (`ari_plm.go`). |
| `internal/elfpatch` | Pure-Go x86_64 ELF64 `ET_REL`/`ET_DYN` pattern patcher (`elf.go`, `rows.go`, `v060_rows.go`, `p2p.go`, `scheduler.go`, `grcaps.go`), post-link `.text` diff & `modversions` ABI verifier (`modcheck.go`), and `geforce-sriov patch` CLI (`cli.go`). |
| `internal/driver` | Kbuild pipeline (`pipeline.go`), companion staging (`companion.go`), optional standalone `nvidia-peermem.ko` builder (`peermem.go`), exact source patcher (`srcpatch.go`), R580/R620 plugin sync (`plugin.go`), host library installer (`nvlibs.go`), `modprobe.d` (`modprobe.go`), scaled `vgpuConfig.xml` (`typetable.go`), mixed-size placement solver (`mixed_size.go`), and kernel hooks (`kernelhook.go`). |
| `internal/activate` | PCI helper parameter planner (`livepatch.go`), ARI/VF-ReBAR and two-tier PF BAR1 resize arming (`rebar.go`), PCI rescan / root-port / D3cold guards (`pci.go`), VF enable/type/mixed-size/`vgpu_params`/power (`vf.go`), Proxmox capkeeper (`capkeeper.go`), daemon drop-ins (`daemons.go`), and display/UVM load (`display.go`). |
| `internal/setup` | Interactive setup wizard (`wizard.go`), non-interactive CLI flags (`flags.go`), and end-to-end host provisioning (`apply.go`). |
| `internal/vm` | Proxmox (`proxmox.go`), libvirt (`libvirt.go`), and generic QEMU (`qemu.go`) attach/detach/type backends plus guest-tools ISO builder (`guestiso.go`). |
| `internal/status` | Read-only diagnostics (`status.go`), boot/daemon checks (`check.go`), sanitized reports (`report.go`), and manifest-driven restoration (`uninstall.go`). |

</details>

## Host binary patches

All binary patching runs in pure Go (`internal/elfpatch`) using masked x86_64 instruction windows, with no version pins or fixed offsets. Every locator requires a unique match across stock and patched states, followed by a post-link `.text` diff against stock `nvidia.ko` and an ELF `modversions` ABI check.

### Summary of all host patches

| Target | Patch | Applied when | Summary |
|---|---|---|---|
| `nv-kernel.o_binary` | `scheduler` (`nopmudis`) | Default (`openc_scheduler=off`) | NOPs the conditional `jne` that branches into the PMU-off `NV_RUNLIST_SCHED_DISABLE` disable path (2 bytes `75 76 -> 90 90` on R580; 6 bytes `0f 85 rel32 -> 90 x 6` on R620) — zero timers, zero sleeps, zero polling, zero extra BAR0 MMIO reads across Ampere, Ada, and Blackwell |
| `nvidia/nv.c` | `cprm-nostall-nvc.patch` | Opt-in (`openc_scheduler=on` / `--openc-scheduler on`) | Zero-polling open-C handler clearing a latched `NV_RUNLIST_SCHED_DISABLE` bit 0 (`NV_PTOP_DEVICE_INFO2` dynamic GR0 `runlistPriBase`, `+0x94` Ampere/Ada, `+0x10` Blackwell) at `nvidia_isr_common_bh`, `nvidia_ioctl`, and `nvidia_rc_timer_callback` boundaries via deduplicated per-GPU `delayed_work` |
| `nv-kernel.o_binary` | `module-gate` | Always | Replaces post-probe `jne` refusal branch with `90 90` so GeForce hardware binds in CPU-RM mode |
| `nv-kernel.o_binary` | `vf-count-cfg` / `vf-count` | `vf-count-cfg` (1 byte) when `ari=on` and an Ada/Ampere card needs VF raising; legacy 4-byte `vf-count` when `ari=off` | `vf-count-cfg` reads each PF's own PCI config space (up to 32 VFs; omitted on Ampere `<= 16` VFs, Pro Ada, and Blackwell-only hosts). Legacy `vf-count` replaces BAR0-mirrored `TotalVFs` with `4` |
| `nv-kernel.o_binary` | `type-table-accept` | Always | Replaces `test %eax,%eax` (`85 c0`) with `xor %eax,%eax` (`31 c0`) to accept VRAM-scaled counts |
| `nv-kernel.o_binary` | `config-accept` | R620 (`620.x`+) | Changes `je rel8` (`74`) to `jmp rel8` (`eb`) so mapped devices take the matched config path |
| `nv-kernel.o_binary` | `ada-slot` | Always | Forces the GSP FB slot branch (`e9 rel32 90`) and NOPs the 7-byte `gspHeapSize` subtraction |
| `nv-kernel.o_binary` | `ada-placement` | Always | Changes `homogeneousPlacementSupported` immediate `0x01` to `0x00` for dynamic placement |
| `nv-kernel.o_binary` | `het-shortfall` | Always | Fixes mixed-size heterogeneous VRAM shortfall checks across Ampere, Ada, and Blackwell |
| `nv-kernel.o_binary` | `vgpu-live-migration` | `live_migration=on` (default) | 2-byte `74 67 -> 90 90` unlock via `0x2080400a` enabling native hardware VAB live migration and eliminating plain VM shutdown `-EIO` log noise (`RmEnableKvmVgpuMigration=0` runtime kill-switch when off) |
| `nv-kernel.o_binary` | `dc-info-tesla`, `dc-bw-atomics`, `dc-bw-cto` (`580.178+` / `R620+`), `dc-brand-quadro`, `dc-gr-ws-caps` | `dc_unlocks=on` (default) | Bare-metal datacenter and workstation unlocks: GPUDirect RDMA/GDS/GDRCopy, unlimited concurrent NVENC sessions (>8), NVML `-ac`, Quadro brand capability, bare-metal host `OBJGR` Workstation OpenGL `MAXCLIPS=8` and GR cap preservation (`dc-gr-ws-caps`), Blackwell PCIe outbound atomics (`dc-bw-atomics`), and Blackwell PCIe completion timeout widening (`260-900 ms`, `dc-bw-cto`). Closed `nvidia.ko` excludes GPL-only `dma-buf` on all kernels and `nvidia-fs.ko` (GDS) on Linux 6.6+ kernels (kernel-mode GDS on closed `nvidia.ko` requires Linux `< 6.6`); optional standalone `nvidia-peermem.ko` builds automatically when source and IB/RDMA headers are present |
| `nv-kernel.o_binary` | `mig-gpu-prop`, `mig-validate`, `mig-skyline`, `mig-gb206-table`, `mig-ugpu-mask`, `mig-swizzid-skip`, `mig-smc-devid`, `mig-gi-create`, `mig-gi-delete`, `mig-vf-gi-fallback`, `mig-rollback-status` | `mig=on` (default) + R620 (`620.x`+) + selected Blackwell GPU | Blackwell-only (`GB202..GB207`) Universal MIG rows: 256 bytes across 11 rows on R620+ enabling resetless `-mig 1`/`-mig 0`, `+gfx` GPU Instances, CPU-RM MIG vGPU VF creation/teardown (`M7` + `M8`), stock-guest GI/CI fallback (`M9`), and `migmgrSetMIGState` rollback status preservation (`M10`, zeroing dead-stub `R_X86_64_PC32` relocations to `R_X86_64_NONE`); zero MIG patches applied on R580 or Ampere/Ada-only hosts |
| `nv-kernel.o_binary` | `display-idx39` | `host_display=console\|desktop` | Replaces display-check `call` with `31 c0 90 90 90` and sets `.rela.text` type to `R_X86_64_NONE` |
| `nv-kernel.o_binary` | `p2p-kbus-mask`, `p2p-kbus-disp`, `p2p-vma-mask`, `p2p-vgx-bar1`, `p2p-status-clean`, `p2p-cap-allow`, `p2p-cpu-allow`, `p2p-hshub-ada`, `p2p-sriov-gfid` | `p2p=on\|cross` (R620+, default `on`; degrades to `off` on R580) | Enables Type 2 BAR1 P2P on Ampere/Ada/Blackwell CPU-RM hosts (chip masks, Static BAR1 vGX gate, clean `0xffffffff` status, `0x20800ab8` capability allow, host CPU check, Ada `HSHUB` `0x3d` stub fix, and SR-IOV PF client-level `gfid=0` fallback); paired with `RMPcieP2PType=1;RMForceStaticBar1=1` |
| `nv-kernel.o_binary` | `p2p-cross-gen` | `p2p=cross` (R620+) | NOPs the arch and impl equality branches in `areGpusP2PCompatible` while keeping `IsMobile` checks intact |
| `libcuda.so.*` | `libcuda` cross-gen class predicate | `p2p=cross` (host only) | Caller-anchored (`cuDeviceCanAccessPeer` + `cuCtxEnablePeerAccess`) 1-byte `74 -> eb` edit on the silicon-class check with atomic backup and verified SHA-256 revert |
| `libnvidia-vgpu.so` | `plugin-gr-caps` | R580 (`580.x`) and R620 (`620.x`) | Trampoline in `.text` padding clears bit 2 of byte 1 in `grCapsBits`, preventing ~300 ms guest OpenGL pauses while keeping bare-metal `dc-gr-ws-caps` intact |
| `nvidia/os-interface.c` | `os-free-mem-vmalloc-guard.patch` | Always | Guards the `NV_KFREE` branch of `os_free_mem()` with `if (unlikely(is_vmalloc_addr(address))) { WARN_ON_ONCE(1); return; }` so an interior `vmalloc` pointer cannot fault inside `kfree()` |
| `nvidia-vgpu-vfio/nvidia-vgpu-vfio.c` | `vgpu-vfio-default-params.patch` | Always | Adds writable `default_vgpu_params` module parameter applied per PF inside `nv_vgpu_vfio_create()` |
| `nvidia-vgpu-vfio/vgpu-vfio-pci-core.c` | `vgpu-vfio-mig-state.patch` | Always | Reads live `migration_info.vfio_state` instead of stale `vfio_device_state` in `nv_vfio_pci_get_device_state()` for Linux 6.x/7.x VFIO Migration v2 |
| `common/inc/nv-linux.h`, `nvidia/nv.c` | `client-accept.patch` | Host display/CUDA + version diff | Relaxes `NV_ESC_CHECK_VERSION_STR` for the companion Linux guest library version and rewrites `GET_BUILD_VERSION` (`0x101`/`0x13e`) on non-host-checked / accepted fds |
| `nvidia-drm` / `modeset` | `gpu-allow.patch` | `host_display=console\|desktop` | Adds `gpu_allow` module parameter restricting host display modules to the boot GPU ID |

<details>
<summary>Patching pipeline &amp; verification (ELF validation, .text diff, ABI check)</summary>

- **Strict ELF validation (`openELFRel` / `openTextObj`):** Checks ELF64 little-endian x86_64 `ET_REL` headers, section bounds, `SHT_SYMTAB`, `SHT_RELA` (rejecting `SHT_REL`), executable file-backed `.text`, and `.rela.text`.
- **Masked instruction windows (`scanMasked` / `findWindow`):** Combines fixed opcode/register/immediate bytes (`0xff`) with wildcarded displacements (`0x00`), plus structural cross-checks (register matching, relocations, `.rodata` strings, control-flow targets). Enforces count `== 1`.
- **Two-phase atomic patching (`PatchObject`):** Phase 1 locates, validates, and checks non-overlap for every planned row; phase 2 applies edits to a fresh copy and computes a deterministic `PatchsetHash` (SHA-256 over plan flags and site metadata).
- **`.text` diff (`CompareText`):** Runs unconditionally on `nv-kernel.o_binary` before kbuild (verifying identical `.text` length, exact stock/patched bytes at every planned site, wildcarding stock bytes after byte 0 on relocation-zeroed sites such as `display-idx39`, `mig-gi-create`, `mig-gi-delete`, `mig-vf-gi-fallback`, and `mig-rollback-status` while verifying patched bytes strictly, and refusing any byte change outside planned sites), and resolves link-time shifts via unique `STT_FUNC` symbols when comparing stock vs rebuilt `nvidia.ko` with no `nvidia.ko` C source edits.
- **Module ABI verification (`ABICheck`):** Checks `nvidia.ko` and all companion modules against `Module.symvers` for matching `vermagic`, `module_layout`, zero unresolved symbols, exact 32-bit symbol CRCs (supporting both classic `__versions` and Linux 7 `__version_ext_*`), GPL compatibility for `EXPORT_SYMBOL_GPL` imports, and `depends=` entries for non-`vmlinux` providers.

</details>

<details>
<summary>Detailed breakdown: core nv-kernel.o_binary and scheduler patches</summary>

1. **`scheduler` (`nopmudis`, default) and optional open-C `cprm-nostall-nvc.patch`:**
   - **Why it is needed:** In CPU-RM mode, a vGPU host RM callback checks a PMU-off flag and branches into a runlist-disable path that leaves `NV_RUNLIST_SCHED_DISABLE` bit 0 latched, causing guest GPU stalls.
   - **What it changes (default, `openc_scheduler=off`):** `internal/elfpatch/scheduler.go` locates the unique conditional `jne` in the RM scheduler callback (`_nv052453rm+0x28` / 2 bytes `75 76 -> 90 90` on R580; `_nv047987rm+0x30` / 6 bytes `0f 85 rel32 -> 90 90 90 90 90 90` on R620) and replaces it with `NOP`s so the spurious disable path is never taken — zero timers, zero sleeps, zero polling, zero extra BAR0 MMIO reads, and zero interference with RM RC recovery or `/dev/nvidiactl` across Ampere, Ada, and Blackwell.
   - **Opt-in open-C mode (`openc_scheduler=on` / `--openc-scheduler on`):** Skips the binary `scheduler` row and applies `driver-patches/cprm-nostall-nvc.patch` in `nvidia/nv.c`, which discovers each GPU's GR0 `runlistPriBase` dynamically at runtime from hardware `NV_PTOP_DEVICE_INFO2` (`+0x94`/`+0x98` on Ampere `0x17` / Ada `0x19`, `+0x10`/`+0x14` on Blackwell `0x1b`, with architecture fallback), performs zero BAR0 MMIO reads when `sriov_numvfs == 0` (via cached non-GPL PCIe SR-IOV config space), respects in-flight hardware preemptions (`NV_RUNLIST_PREEMPT[21:20]`) and genuine per-GPU RC recovery (`NV_FLAG_IN_RECOVERY` / `rm_run_rc_callback != NV_OK`) without any global `/dev/nvidiactl` lockout, and offloads the `500..600 us` confirmation wait onto a deduplicated per-GPU `delayed_work` triggered at `nvidia_isr_common_bh`, `nvidia_ioctl`, and `nvidia_rc_timer_callback` boundaries.

2. **`module-gate`**
   - **Why it is needed:** During probe, `rm_is_supported_device()` calls `os_is_vgx_hyper()` and rejects consumer GeForce GPUs on CPU-RM hosts with `"vGPU host system is not supported by"`.
   - **What it changes:** Locates the `e8 rel32` call (`R_X86_64_PC32`) to `os_is_vgx_hyper` (or a 9-byte `endbr64; jmp` thunk), checks the following `test %al,%al; jne rel8` reaching the `.rodata` rejection string within `0x60` bytes, and replaces the 2-byte `jne` (`75 xx`) with `90 90`.
   - **When it applies:** Always.

3. **`vf-count-cfg` (ARI mode) and legacy `vf-count` (non-ARI fallback):**
   - **Why it is needed:** NVIDIA's host RM reads TU102-HAL (Ampere/Ada) `TotalVFs` from a BAR0 mirror rather than PCI config space, so cards whose hardware `TotalVFs` is below the requested count (such as GeForce Ada reporting `TotalVFs=1` or Ampere requesting >16 VFs) require RM to read the raised count.
   - **What it changes:** With `ari=on` (default), 1-byte `vf-count-cfg` shifts the `KernelBif` sibling vtable slot (`0x238 -> 0x270` / `0x210 -> 0x248`) so RM reads each PF's own PCI config space (up to 32 VFs) without clamping other cards; it is omitted entirely on Ampere-only (`<= 16` VFs), Pro Ada-only, and Blackwell-only hosts. With `ari=off`, legacy 4-byte `vf-count` replaces `0f b7 45 06` with `31 c0 b0 04` (`xor %eax,%eax; mov $4,%al`).

4. **`type-table-accept`**
   - **Why it is needed:** RM rejects VRAM-scaled `vgpuConfig.xml` entries whose `maxVgpus` counts differ from stock datacenter counts.
   - **What it changes:** Matches the 35-byte call window (`mov <slot>(%rbp),%rdi; mov $0x20,%edx; lea <slot+8>(%rbp),%rsi; call ...; test %eax,%eax; jne ...; mov <slot>(%rbp),%rdi; call ...`) with verified stack slots and replaces `85 c0` (`test %eax,%eax`) at `+18` with `31 c0` (`xor %eax,%eax`).
   - **When it applies:** Always.

5. **`config-accept`**
   - **Why it is needed:** R620 adds a device-configuration match check during type registration that rejects mapped consumer devices.
   - **What it changes:** Matches the 39-byte masked window comparing the device word and vendor `0x10de` (`66 3d de 10`) and replaces `je rel8` (`0x74`) at `+20` with `jmp rel8` (`0xeb`).
   - **When it applies:** Host driver R620 (`620.x`+).

6. **`ada-slot` and `ada-placement` and `het-shortfall`**
   - **Why they are needed:** Without GSP, Ada's CPU-RM path uses a non-datacenter framebuffer slot formula (`ada-slot`), fixed homogeneous placement collides with host display/CUDA (`ada-placement`), and mixed-size heterogeneous mode checks VRAM shortfall against stock sizes (`het-shortfall`).
   - **What they change:** `ada-slot` rewrites the 6-byte `jne rel32` into `e9 <rel+1> 90` and NOPs the 7-byte `gspHeapSize` subtraction while keeping `fbReservation` intact; `ada-placement` flips `homogeneousPlacementSupported` from `0x01` to `0x00`; `het-shortfall` relaxes the heterogeneous shortfall check.
   - **When they apply:** Always.

7. **`vgpu-live-migration`, datacenter/workstation unlocks (`dc-*`), and Blackwell MIG (`mig-*`):**
   - **`vgpu-live-migration` (`live_migration=on`, default):** 2-byte `74 67 -> 90 90` edit anchored on `0x2080400a` enabling native hardware VAB pre-copy migration and removing plain shutdown `-EIO` noise (`RmEnableKvmVgpuMigration=0` disables it at runtime).
   - **`dc-info-tesla` (`D1`), `dc-bw-atomics` (`D2`), `dc-bw-cto` (`D2b`), `dc-brand-quadro` (`D3`), `dc-gr-ws-caps` (`D4`) (`dc_unlocks=on`, default):** Surgical datacenter and workstation RM unlocks across R580 and R620+. `dc-info-tesla` unlocks GPUDirect RDMA/GDS/GDRCopy, unlimited concurrent NVENC sessions (>8), and NVML `-ac`. `dc-bw-atomics` enables Blackwell PCIe outbound atomics. `dc-bw-cto` (`D2b`) NOPs the 2-byte `gpuIsGeforceBranded` early-return branch (`75 <rel8> -> 90 90`) in `kbifUpdateCplToWar5656465_GB202` so Blackwell widens PCIe `DevCtl2[3:0]` completion timeout to `rangeC` (`260-900 ms`); it is auto-applied on `580.178+` (skipped cleanly on earlier R580 builds where WAR 5656465 did not exist) and mandatory on `R620+`. `dc-brand-quadro` exposes Quadro brand capability to userspace. `dc-gr-ws-caps` (`D4`) flips the 2-byte workstation `OBJGR` branch (`0f 85 -> 90 e9`) in `grStatePreInitLocked` across all admitted R580 and R620+ builds (`12/12` builds) so bare-metal host OpenGL receives `MAXCLIPS=8` and preserves workstation GR capabilities (bypassing GeForce `0x1e1e1e00`/`0x0c0c1838` cap masking) without mutating global `pGpu->bIsQuadro`.
   - **`mig-gpu-prop`, `mig-validate`, `mig-skyline`, `mig-gb206-table`, `mig-ugpu-mask`, `mig-swizzid-skip`, `mig-smc-devid`, `mig-gi-create`, `mig-gi-delete`, `mig-vf-gi-fallback`, `mig-rollback-status` (`mig=on`, default on for R620+ Blackwell):** Applied strictly when `mig=on`, host driver major is `>= 620`, and at least one Blackwell (`GB202..GB207`) card is selected: 256 bytes total across 11 rows (`M1`-`M4`, 1-byte `M5v2` `mig-ugpu-mask`, 4-byte `M6` `mig-swizzid-skip`, 2-byte `M7` `mig-smc-devid`, 28-byte `M8a` `mig-gi-create`, 11-byte `M8b` `mig-gi-delete`, 129-byte 4-site `M9` `mig-vf-gi-fallback`, and 73-byte 4-site `M10` `mig-rollback-status`). `mig-ugpu-mask` (`0xfa -> 0x02`) narrows the 4-uGPU chip bitmask so `GB202` retains 4 uGPUs while `GB205`/`GB206`/`GB207` route to the 2-uGPU HAL; `mig-swizzid-skip` completes resetless `-mig 1`/`-mig 0` toggling and `+gfx` GPU Instance creation; `mig-smc-devid` NOPs the enterprise-only PCI device ID check in `kvgpumgrGetCreatableVgpuTypes` while preserving partition-flag and `vgpuConfig.xml` checks; `mig-gi-create`/`mig-gi-delete` replace the dead CPU-RM `endbr64; ret` stub calls in GPU Instance creation and deletion (zeroing their `R_X86_64_PC32` relocations to `R_X86_64_NONE`) with calls to `kvgpuMgrReserveVgpuPlacementInfoPerGI` (filtered on `partitionFlag & 0xe0` so compute-only GIs are untouched) and `kvgpuMgrClearVgpuPlacementInfoPerGI`; `mig-vf-gi-fallback` reuses the 111-byte dead-assert tail in `kmigmgrGetInstanceRefFromDevice` (zeroing its 4 `R_X86_64_PC32` relocations to `R_X86_64_NONE`) so stock unmodified VF guests resolve their assigned MIG GI/CI via `pDevice->pKHVD->swizzId` while host clients keep original `NV_ERR_OBJECT_NOT_FOUND` behavior; and `mig-rollback-status` uses the unused `0x60(%rbp)` frame slot and two dead `endbr64; ret` stub blocks inside `migmgrSetMIGState` (zeroing their 2 `R_X86_64_PC32` relocations to `R_X86_64_NONE`) so a failed `bEnable=1` transition returns its non-zero error (such as `NV_ERR_STATE_IN_USE`) after rollback instead of overwriting `%r15d` with `0`. Zero MIG rows are applied on R580 or Ampere/Ada-only hosts (single-GR Ampere and Ada cards use MPS and CUDA Green Contexts).

8. **`display-idx39`**
   - **Why it is needed:** On vGPU hosts, NVIDIA's driver sets a display-engine register bit that stops Ada (and Ampere) display cores from fetching host frames. Blackwell drives host display normally either way.
   - **What it changes:** Locates the 20-byte window (`mov %eax,%r13d; test %eax,%eax; jne ...; call 0; test %al,%al; je ...`), verifies one overlapping `R_X86_64_PC32` reloc (`addend -4`) targeting an `.text` `STT_FUNC`, replaces the 5-byte `call` with `31 c0 90 90 90`, and sets the `.rela.text` reloc type to `R_X86_64_NONE`.
   - **When it applies:** Whenever `host_display=console|desktop` is enabled (regardless of the current boot GPU's generation).

</details>

<details>
<summary>Detailed breakdown: R580 and R620 libnvidia-vgpu.so trampoline (plugin-gr-caps)</summary>

- **Why it is needed:** Leaving bit 2 of byte 1 set in `pVSI->grCapsBits` inside `libnvidia-vgpu.so` causes periodic ~300 ms guest OpenGL pauses. With `dc-gr-ws-caps` enabled for bare-metal host OpenGL `MAXCLIPS=8`, host RM sets that bit on both R580 (`580.x`) and R620 (`620.x`), so `plugin-gr-caps` clears it in the guest vGPU plugin while keeping bare-metal host OpenGL intact.
- **Call-shape variant (12-byte trampoline):** Locates the 117-byte masked opcode skeleton (wildcarding struct-offset displacements while pinning both `0x17` size immediates and the trailing `0xe8` call opcode) that copies the 23-byte `grCapsBits` block, writes `push %rdi; call <orig>; pop %rdi; andb $0xfb, 1(%rdi); ret` into zero padding at the end of the `PF_X` read-only `PT_LOAD` segment, and redirects the call.
- **Inlined-vector variant (19-byte trampoline):** When the copy is inlined as an SSE `movdqu`/`movups` pair (`0xd68 -> 0x10264` or `0xd6a -> 0x1026c`), writes a 16-byte-aligned trampoline executing the original 7-byte `movups`, `andb $0xfb, <store+1>(%rdi)`, and `jmp rel32` back, replacing the original store with `e9 rel32; 66 90`.
- **Segment extension:** Verifies `p_memsz == p_filesz`, page-aligned `(p_offset - p_vaddr)`, all-zero padding, and no segment overlap, then extends `p_filesz`/`p_memsz` to the page boundary.
- **Install behavior:** `SyncPlugin()` installs `libnvidia-vgpu.so.<ver>.geforce-sriov`, removes any stale `.geforce-sriov` copy from an older driver version, and symlinks `libnvidia-vgpu.so` to the patched copy on both R580 (`580.x`) and R620 (`620.x`).

</details>

## Boot sequence and host files

```mermaid
flowchart LR
    U1["1. geforce-sriov-livepatch.service<br/>loads geforce_sriov.ko (if needed) before udev"] --> U2["2. geforce-sriov-activate.service<br/>ARI/ReBAR -> rescan -> bootheal -> modprobe nvidia -> VFs, vgpuConfig.xml"]
    U2 --> NV["3. nvidia-vgpud (LD_PRELOAD hook)<br/>& nvidia-vgpu-mgr"]
    NV --> U3["4. geforce-sriov-activate-finish.service<br/>VF power=on, -shm/types, vgpu_params, scheduler, display/UVM"]
    U3 --> VMS["5. display-manager / pve-guests / libvirt-guests<br/>+ geforce-sriov-retype.path (Proxmox FRL & VF-BAR1)"]
```

### Installed paths

| Path | Purpose |
|---|---|
| `/usr/local/bin/geforce-sriov` | Single static Go CLI binary (plus `gsriov` symlink and optional `gs` symlink when no foreign `gs` exists) |
| `/usr/local/bin/geforce-sriov-kernel-hook` | Distro kernel-upgrade rebuild helper (always exits `0`) |
| `/usr/local/lib/geforce-sriov/libgeforce_sriov.so` | C `LD_PRELOAD` identity hook for `nvidia-vgpud` |
| `/usr/local/share/geforce-sriov/` | PCI helper source, guest-tools sources, `config.example` |
| `/usr/src/geforce-sriov-0.6.0/` | DKMS source tree for `geforce_sriov.ko` |
| `/lib/firmware/geforce-sriov/booter/` | Locally staged or extracted, pinned SHA-256 verified Ada/Ampere booter firmware from official MIT/GPL `open-gpu-kernel-modules` source (never bundled in repository; absent falls back cleanly to 4-VF mode) |
| `/etc/geforce-sriov/config` | Host configuration (`key=value`, max 64 KiB) |
| `/etc/modprobe.d/geforce-sriov-*.conf` | CPU-RM (`NVreg_EnableGpuFirmware=0`), `uvm_disable_hmm=1`, udev load hold, `Rm4598628=0xbf5ae9c6`, P2P, `RmEnableKvmVgpuMigration=0` (when off), and scheduler registry options |
| `/etc/systemd/system/geforce-sriov-*.{service,path}` | PCI helper, activation, finish, and Proxmox `vgpu_params` capkeeper units |
| `/etc/systemd/system/nvidia-vgpud.service.d/geforce-sriov.conf` | `nvidia-vgpud` skip guard, readiness gate, `vgpud-type-table.env`, and `LD_PRELOAD` hook (omitted when no card needs identity rewriting) |
| `/var/lib/geforce-sriov/` | Build records (`driver-build`, `driver-builds/`), versioned stock backups (`stock/<kernel>/<driverVersion>/nvidia.ko` + `stock/<kernel>/nvidia.ko` symlink), scaled `vgpuConfig.xml`, `vgpud-type-table.env`, `installed-files`, `nvlibs-manifest`, `diverted/`, `backup/`, `libcuda-p2p-backup*`, `prepare-attempt`, `vm-backups/`, `inputs/`, `guest-tools.iso`, `guest-tools.rec`, `kernel-hook-logs/` |
| `/run/geforce-sriov/` | Process `flock` (`lock`), active flag (`activating`), boot type-table marker (`type-table-boot`) |

<details>
<summary>Systemd units, drop-ins, safety locks, boot self-heal, and kernel upgrade hooks</summary>

- **`geforce-sriov-livepatch.service`:** Runs with `DefaultDependencies=no`, `Before=systemd-udevd.service systemd-modules-load.service sysinit.target`. Paired with `/etc/modprobe.d/geforce-sriov-autoload.conf` (masking NVIDIA PCI class aliases `0300`/`0302`/`0680`), it prevents `udev` from autoloading `nvidia` before the PCI helper (when needed) is active.
- **`geforce-sriov-activate.service`:** Ordered `After=geforce-sriov-livepatch.service` and `Before=nvidia-vgpud.service nvidia-vgpu-mgr.service nvidia-persistenced.service`. Runs `ExecStart=geforce-sriov activate --before-daemons` (pre-load ARI and VF ReBAR arming, `/dev/tty0` pre-handoff notice on headless boot GPUs, PCI rescan on unbound PFs, boot auto-rebuild guard, `modprobe nvidia`, unselected GPU release, VF enable, and scaled `vgpuConfig.xml`).
- **`geforce-sriov-activate-finish.service`:** Runs `geforce-sriov activate --after-daemons` after NVIDIA's daemons start: sets VF `power/control=on`, reconciles mixed-size `-shm 0`/`-shm 1` mode and placement IDs, sets sysfs types and `vgpu_params` (`frame_rate_limiter=0`, `override_bar1_size=1`), loads `nvidia_uvm` (with `uvm_disable_hmm=1`) and `nvidia_modeset`/`nvidia_drm` with `gpu_allow`, runs `nvidia-modprobe`, and clears `/run/geforce-sriov/activating`.
- **`geforce-sriov-retype.path` + `.service`:** Installed on Proxmox VE hosts when any card configures `vgpu_params` (`frame_rate_cap.<BDF>=off` or `vf_bar1` override). Watches `/run/qemu-server` via inotify and restores VF types, `frame_rate_limiter=0`, and `override_bar1_size=1` after VM stop without touching running VMs or `pci-id-reservations`.
- **Consumer drop-ins:** `geforce-sriov-display-manager.conf` orders `display-manager.service` after activation, skips startup if `prepare-attempt` exists, and rate-limits restarts (`StartLimitIntervalSec=120`, `StartLimitBurst=5`). `geforce-sriov-vm-autostart.conf` adds non-blocking `ExecStartPre=-geforce-sriov check` to `pve-guests` / `libvirt-guests`.
- **Same-boot `prepare-attempt` lock:** Written with the current kernel boot identifier right before PCI remove/rescan and removed once the PF returns. If left behind on the same boot after a failed rescan, `activate` exits `5` (cold power cycle advised) unless `--clear-lock` or `--force` is passed; stale files from prior boots are cleared automatically.
- **Emergency kernel skip (`geforce_sriov.skip`):** Kernel command-line flag suppressing all `geforce-sriov` units and `nvidia-vgpud.service` via `ConditionKernelCommandLine=!geforce_sriov.skip`.
- **Pre-modprobe boot self-heal (`bootheal.go`):** Runs inside `activate --before-daemons` (and `livepatch --load-driver`) right before `modprobe nvidia`. If `nvidia.ko*` is missing or its SHA-256 differs from `driver-builds/<kver>` and headers + `/usr/src/nvidia-<ver>` are present, it extends systemd timeout by 300 s (`EXTEND_TIMEOUT_USEC=300000000`) and rebuilds before loading. Missing headers log the exact package name and never block boot.
- **Multi-distro kernel upgrade hooks (`kernelhook.go`):**
  - Debian / Proxmox: `/etc/kernel/{postinst.d,header_postinst.d}/geforce-sriov` and `/etc/apt/apt.conf.d/99geforce-sriov`.
  - Fedora / RHEL: `/etc/kernel/install.d/90-geforce-sriov.install`.
  - Arch Linux: `/etc/pacman.d/hooks/90-geforce-sriov.hook`.
  - Retries lock contention (`exit 4`) up to 5 times at 10 s intervals, logs to `kernel-hook-logs/<kver>.log`, records failures in `kernel-hook-failed/<kver>`, and always exits `0`.

</details>

## Standalone patch CLI

For offline inspection, auditing, or manual driver builds (`setup --skip-driver`):

```sh
# Inspect, apply, or verify-revert the scheduler patch on nv-kernel.o_binary
geforce-sriov patch inspect nv-kernel.o_binary
geforce-sriov patch apply nv-kernel.o_binary nv-kernel.o_binary.patched
geforce-sriov patch revert nv-kernel.o_binary.patched nv-kernel.o_binary nv-kernel.o_binary.reverted

# List, inspect, or apply named rows (including ada-slot and plugin-gr-caps)
geforce-sriov patch ada list
geforce-sriov patch ada inspect nv-kernel.o_binary --row type-table-accept
geforce-sriov patch ada apply nv-kernel.o_binary out.o --row ada-slot
geforce-sriov patch ada apply libnvidia-vgpu.so.580.159.01 libnvidia-vgpu.so.patched --row plugin-gr-caps

# List, inspect, or apply opt-in R620 Type 2 BAR1 P2P rows
geforce-sriov patch p2p list
geforce-sriov patch p2p inspect nv-kernel.o_binary --mode cross
geforce-sriov patch p2p apply nv-kernel.o_binary nv-kernel.p2p.o --mode cross

# Verify module vermagic, license/GPL compatibility, depends, and symbol CRCs
geforce-sriov patch abi-check --core nvidia.ko --module nvidia-vgpu-vfio.ko --kernel-symvers /lib/modules/$(uname -r)/build/Module.symvers
```

- **Safe outputs:** `patch apply` never modifies inputs in place; outputs are created with `O_CREAT|O_EXCL` (`0644`), fsynced with their parent directory, and refuse existing files or symlinks.
- **Structured output:** Prints `key=value` lines (`revision`, `patched`, `input_sha256`, `output_sha256`, `file_offset`, plus `function`/`function_offset`). Without `--row`, `patch ada` runs the 3-row chain (`module-gate`, `vf-count`, `ada-placement`); `abi-check` also accepts `--vermagic` and `--vermagic-only`.
- **Exit codes:** `0` success, `1` I/O or internal error, `2` CLI usage error, `3` pattern refusal, state mismatch, or ABI failure.

## PCI bus-ops helper and ARI booter

<a id="kernel-livepatch"></a>
<a id="the-kernel-module"></a>

`kernel/geforce_sriov.c` uses Linux's public `EXPORT_SYMBOL` `pci_bus_set_ops()` to wrap `bus->ops` on PCI buses carrying selected PFs, completely retiring `CONFIG_LIVEPATCH`.

- Zero `CONFIG_LIVEPATCH` or `ftrace` dependency and zero livepatch kernel taint (`K`).
- Works on Linux 5.15+ on x86_64 and arm64, including `CONFIG_LTO_CLANG`, and requires only `CONFIG_PCI_IOV=y`.
- Cleanly unloadable and reloadable via `modprobe -r geforce_sriov` without rebooting once `sriov_numvfs == 0` (restores original `bus->ops` and quiesces in-flight config readers via RCU + atomic refcount).
- Installs zero hooks into `nvidia.ko`, survives empty-bus endpoint remove/rescan, and carries no `MODULE_DEVICE_TABLE`.
- Exposes read-only `/sys/module/geforce_sriov/parameters/hw_totalvfs` (`address=N,...`) reporting each listed PF's true pre-hook hardware `TotalVFs`.

### Ampere/Ada vs Blackwell hardware differences

| Property | Ampere (`GA10x`) and Ada (`AD10x`) | Blackwell (`GB20x`) |
|---|---|---|
| Standard PCIe ext-cap chain | Unlocked via ARI booter into standard chain (`0xBB0 -> 0xBCC -> 0xC14 -> 0xC1C`); legacy non-ARI skips SR-IOV and ARI | SR-IOV, ARI, MSI-X, and VF ReBAR (`0x0024`) linked natively |
| SR-IOV / ARI offsets | `0xBCC` (offset `4`, stride `1`) / `0xC14` | Native (GB206 uses VF offset `2`, stride `1`) |
| MSI-X capability | At `0xC8`, relinked by clearing CYA `0x41C` bit 29 before rescan | Linked natively; untouched |
| Hardware `TotalVFs` | `16` on Ampere & AD107 `0x28b0`; `1` on GeForce Ada | `1` on consumer Blackwell |
| VF Resizable BAR | `64 MiB` to `32 GiB` via BAR0 `0x00088CE0` (once PLM unlocked) | `64 MiB` to `16 GiB` via PCIe ext cap `0x0024` |
| PCI function decoding | 8-bit ARI (`256` functions) once ARI booter unlocked; 3-bit (`0..7`) in legacy non-ARI fallback | 8-bit ARI (`2..255`) behind ARI-forwarding port |
| Maximum VFs presented | Ampere: `16` native (zero helper module needed), `32` with `geforce_sriov.ko`; Ada: `32` with `vf-count-cfg` + `geforce_sriov.ko`; `4` in legacy non-ARI fallback | `1..32` (capped by VRAM, free ARI functions, bridge aperture) |

### Pure-Go booter extraction, ARI unlock, and 2x FP32 Tensor Core unlock (`internal/booter`)

For Ampere (`GA102..GA107`) and Ada (`AD102..AD107`) GPUs with `--ari on` or `--tensor-fp32 on` (both default on):

- `internal/booter/extract.go` extracts `booter_load_<chip>.bin`, `gsp_boot_<chip>.bin`, and `gsp_boot_desc_<chip>.bin` locally into `/lib/firmware/geforce-sriov/booter/` when official MIT/GPL `open-gpu-kernel-modules` source is provided via `--nvkms-source` or staged locally (never downloaded automatically without source input).
- Every extracted and staged blob is verified against pinned byte lengths and SHA-256 digests. No NVIDIA firmware blob is ever bundled in the `geforce-sriov` repository.
- Before PCI rescan, `PLMSlotsForConfig(cfg.TensorFP32)` selects the SEC2 Level-3 PLM slot table: the 3-slot table (`WPR_CFG_PLM` `0x001FA7CC`, `XVE_PLM_SRIOV_ARI` `0x00088FEC`, `XVE_PLM_VF_BAR1` `0x00088FE8`) when `tensor_fp32=off`, or the 4-slot table adding `FEAT_OVR_PLM` (`0x00823804` = `0xffffffff`) when `tensor_fp32=on`.
- Once `XVE_PLM_SRIOV_ARI` and `XVE_PLM_VF_BAR1` read `0xffffffff`, host MMIO writes enable hardware SR-IOV/ARI (`0x0008871C`) and per-VF BAR1 sizing (`0x00088CE0`, `64 MiB` to `32 GiB`). Both PLMs survive PF FLR and PCI remove/rescan until cold power-off.
- When `tensor_fp32=on` (default) and `FEAT_OVR_PLM` (`0x00823804`) reads `0xffffffff`, `activate` reads `0x00823818` (`TensorFP32FullRate`: `(val & 0x07ffffff) == 0`), skips writes if already at full rate, otherwise writes `0x0082381c` = `0x88888888` (`SS0`) and `0x00823820` = `0x00000008` (`SS1`) and verifies `0x00823818`. If `0x00823804` is still locked, `activate` logs a non-fatal warning and continues without blocking ARI, VF ReBAR, or activation. These writes survive PF FLR, require no extra rescan on their own, and apply to both the host and all vGPU VMs with zero RM edits (no effect on Blackwell).
- If booter firmware is absent from `/lib/firmware/geforce-sriov/booter/` or `--ari off` is set, `activate` falls back cleanly to legacy 4-VF hidden-capability synthesis without failing boot.
- **Upstream attribution:** The standalone pre-driver GeForce FP32-accumulate Tensor Core unlock originates with [Zagitta/gpu-unlock](https://github.com/Zagitta/gpu-unlock) (`GPL-2.0-only`). The SEC2 booter PLM unlock lineage builds on work by Jon Pry ([Consensus-Protocol/cmp170hx](https://github.com/Consensus-Protocol/cmp170hx)), [amoghmunikote/cmpunlocker](https://github.com/amoghmunikote/cmpunlocker), [WildFlash1st/cmp90hx-unlock](https://github.com/WildFlash1st/cmp90hx-unlock), and [elias-gaeros/gpu-unlock](https://github.com/elias-gaeros/gpu-unlock) (AD102 sequence).

### Per-card mechanism skipping (D194)

`devices.PlanMechs()` probes each selected card and enables only the mechanisms it needs. If no card needs `livepatch` or `vfcount` (for example an Ampere host requesting 16 or fewer VFs with ARI active), `geforce_sriov.ko` is not loaded at all.

| Mechanism | Enabled automatically when | Override |
|---|---|---|
| `livepatch` | Legacy non-ARI Ampere/Ada card has `TotalVFs == 0` in the standard PCI chain | `force.<BDF>=livepatch` (forces legacy hidden-cap fallback) |
| `identity` | Card PCI device ID differs from its generation target (`0x2230`, `0x26b1`, or `0x2bb5`) | `force.<BDF>=identity` |
| `vfcount` | Standard-chain SR-IOV card (Blackwell, ARI-unlocked Ada, or ARI-unlocked Ampere >16 VFs) has hardware `TotalVFs` below requested count | `force.<BDF>=vfcount` |

<details>
<summary>Bus-ops hooks, MSI-X relinking, module parameters, VF ReBAR, and PCI rescan guards</summary>

**Bus-ops config read/write handlers (`gs_ops_read`, `gs_ops_write`):**

- Wrapped per hooked PCI bus via `pci_bus_set_ops()`, preserving `orig_ops->map_bus` and `orig_ops->add_bus` for ARM64/ECAM compatibility and never re-entering `pci_read_config_*` or sleeping under `pci_lock` / RCU.
- **Standard-chain VF-count PFs (`vfcount_bdfs` / `vfcount_vfs`, 1..32 VFs):** Raises `InitialVFs` and `TotalVFs` on 1, 2, or 4-byte reads overlapping `sriov_pos + PCI_SRIOV_INITIAL_VF` via `gs_vf_raise()` (never raising hardware `0` and never lowering hardware `TotalVFs`).
- **Legacy hidden-capability PFs (`bdfs` / `vfs`, 1..4 VFs):** Splices hidden SR-IOV (`0xBCC`) and hidden ARI (`0xC14`, when `ari=1` and usable) into the extended capability chain, caps `InitialVFs`/`TotalVFs` via `gs_vf_limit()`, and guards `First VF Offset` / `VF Stride` during pre-enable setup while `gs_ops_write()` tracks `NumVFs` writes.

**MSI-X relinking at module load (`msix=1`):**

- Under `device_lock(&pf->dev)`, clears `0x41C` bit 29 on unbound Ampere/Ada PFs with `pci_num_vf == 0` and verifies `pci_find_capability(pf, PCI_CAP_ID_MSIX) == 0xC8`. Natively linked MSI-X and Blackwell GPUs are left untouched.

**Module parameters** (read-only `0444`, fixed at load time):

| Parameter | Type | Default | Purpose |
|---|---|---|---|
| `vfcount_bdfs` | `charp` | `""` | Comma-separated standard-chain PFs (`dddd:bb:ss.0`, 1..32: Blackwell, ARI-unlocked Ada/Ampere) whose `TotalVFs`/`InitialVFs` are raised (legacy alias: `blackwell_bdfs`) |
| `vfcount_vfs` | `uint` | `0` | Default VF count (`1..32`) for `vfcount_bdfs` (legacy alias: `blackwell_vfs`) |
| `bdfs` | `charp` | `""` | Comma-separated legacy hidden-capability PFs (`dddd:bb:ss.0`, 1..32, disjoint from `vfcount_bdfs`) |
| `vfs` | `uint` | `4` | Default VF count (`1..4`) for legacy `bdfs` |
| `pf_vfs` | `charp` | `""` | Per-PF overrides `dddd:bb:ss.0=N` (`1..4` for `bdfs`, `1..32` for `vfcount_bdfs`) |
| `ari` | `bool` | `Y` | Present hidden ARI (`0xC14`) on legacy `bdfs` and allow pre-rescan ARI detection |
| `msix` | `bool` | `Y` | Clear `0x41C` bit 29 at load to relink hidden MSI-X (`0xC8`) on listed Ampere/Ada PFs |
| `hw_totalvfs` | read-only cb | *(runtime)* | Reports pre-hook hardware `TotalVFs` per configured PF (`address=N,...`) |

**Zero-patch VF Resizable BAR (`internal/activate/rebar.go`):**

- On Blackwell, reads and programs PCIe extended capability `0x0024` (`PCI_EXT_CAP_ID_VF_REBAR`) for `64 MiB` to `16 GiB` per VF.
- On Ada and Ampere (with ARI PLM open), programs BAR0 `0x00088CE0` (`NV_XVE_VF_BAR1_SIZE`, `64 MiB << n`, `n=0..9`) for `64 MiB` to `32 GiB` per VF.
- In `auto` mode, sizes each VF BAR1 cleanly up to the host root-port prefetchable budget (default 4 GiB per-VF auto cap inside a 32 GiB PF budget) and writes `override_bar1_size=1` to each VF's `nvidia/vgpu_params`.

**Integrated runtime-derived two-tier host PF BAR1 resize:**

- Evaluates each selected GPU before `nvidia.ko` binds and performs a strict no-op whenever the PF's current BAR1 aperture already covers its live VRAM size.
- Walks the full multi-hop upstream PCIe bridge chain and verifies that every 64-bit prefetchable bridge window has enough headroom for the target BAR1 size, preventing unsafe resizes behind PCIe switches.
- **Tier 1 (native `resource1_resize`):** When the card's PCIe Resizable BAR capability already advertises a covering size (for example a ReBAR-capable GPU left at 256 MiB by firmware), writes the target size index directly to `/sys/bus/pci/devices/<BDF>/resource1_resize` while unbound.
- **Tier 2 (`S1`-`S6`-gated `0x610` override on Ampere and Ada):** For early 256 MiB-only vBIOS cards or VRAM-modded Ampere and Ada boards whose ReBAR capability caps below live VRAM, enforces six safety gates (`S1`-`S6`: generation/device eligibility, unbound PF with zero active VFs, console/display safety, pre-write `0x610`/`0xbbc` validation, multi-hop 64-bit prefetchable bridge-window headroom check, and post-write capability/BAR1 verification) before programming the volatile PCI config override at `0x610` and resizing through `resource1_resize`. Never flashes vBIOS; resets automatically on power-off.

**PCI remove/rescan, root-port safety, and laptop D3cold guards (`internal/activate/pci.go`):**

- **Root-port safety (`CheckRootPortSafety`):** Refuses rescan if any non-companion PCI device shares the PF's bus or no upstream bridge rescan path exists. Never removes a root port; verifies `BAR0` and VF BARs (`resource` lines 7..12) are assigned.
- **Laptop D3cold guard (`ensureLaptopD3ColdGuard`):** Writes `d3cold_allowed=0` and `power/control=on` on the PF and parent bridge before rescan for catalog laptops (or `d3cold=off`), and re-applies immediately after rescan creates a new `struct pci_dev`.
- **Single-rescan sequence (`rescanCard`):** Releases boot firmware framebuffers (`simple-framebuffer.*`/`efi-framebuffer.*`, writing the `/dev/tty0` pre-handoff notice first when `host_display=off`), holds the upstream bridge at `power/control=on`, unbinds companions and PF, writes `prepare-attempt`, removes companions and PF, triggers bridge `rescan`, polls for PF return, removes `prepare-attempt`, and reprobes companions via `drivers_probe`.

</details>

## Userspace identity hook

`hook/libgeforce_sriov.so` is preloaded exclusively into `nvidia-vgpud.service` via `LD_PRELOAD` whenever at least one selected GPU needs identity rewriting (D194), so `nvidia-vgpud` publishes vGPU types for selected GeForce cards. When no selected card needs identity rewriting, the drop-in stays installed without `Environment=LD_PRELOAD=`.

- Rewrites only successful `NV_ESC_RM_CONTROL` (`0xc020462a`) replies for `NV2080_CTRL_CMD_BUS_GET_PCI_INFO` (`0x20801801`).
- Passes everything else through untouched: failed calls, revision ID, `pciExtDeviceId`, `NV0080_CTRL_CMD_GPU_GET_VIRTUALIZATION_MODE`, `SET_TYPES_INFO`, unselected GPUs, and all other processes (including `nvidia-vgpu-mgr`).

### Target PCI IDs and subsystem mapping

| Generation | Unlisted ID range | Target PCI ID | Presented board | Default subsystem (no env var) | With `vgpud-type-table.env` |
|---|---|---|---|---|---|
| Ampere | `2200`..`25ff` | `10de:2230` | RTX A6000 | Board's own subsystem kept | `10de:<0x1000 + GiB>` |
| Ada | `2600`..`28ff` | `10de:26b1` | RTX 6000 Ada | Board's own subsystem kept | `10de:<0x1000 + GiB>` |
| Blackwell | `2b00`..`2fff` | `10de:2bb5` | RTX PRO 6000 Blackwell SE | `10de:204e` (required by stock `<pgpu>`) | `10de:<0x1000 + GiB>` |

- **Fail-closed inactivity gates:** Active only when `/proc/self/comm == "nvidia-vgpud"`, `/etc/geforce-sriov/config` passes strict ownership/size/syntax checks with non-empty `bdfs`, `/proc/driver/nvidia/version` matches an admitted major (`580.x` or `620.x`), and listed PFs are unambiguous display-class (`0x03`) NVIDIA devices.
- **Per-call RM attribution (no handle caching):** Resolves the handle's `(domain, bus, slot)` on every reply via `NV2080_CTRL_CMD_GPU_GET_ID` (`0x20800142`) and `NV0000_CTRL_CMD_GPU_GET_PCI_INFO` (`0x0000021b`), including domains above `0xffff` (such as Intel VMD). A device-ID fallback runs only when startup and live sysfs scans agree every physical PF with that ID is selected and presents the same subsystem.
- **Per-card subsystem variable:** `GEFORCE_SRIOV_SUBSYSTEM_<domain>_<bus>_<slot>_<function>=0x<subsystem>` in `/var/lib/geforce-sriov/vgpud-type-table.env` (shared format in `include/gs_hook.h`). Cards whose real ID already matches the target skip the ID rewrite unless `force.<BDF>=identity` is set, while still presenting any valid subsystem variable.
- **Offline build and test harness:** Run `make -C hook` to build and `make -C hook check` to execute behavioral tests against a fake driver (no GPU, NVIDIA driver, or root needed).

<details>
<summary>Hook details: inactivity checks, attribution rules, subsystem env var, drop-in, logs, and test harness</summary>

**When the hook stays inactive** (decided once per process; any failure forwards all `ioctl` calls unchanged):

1. **Process:** `/proc/self/comm` must be `nvidia-vgpud`. Never preload system-wide or into `nvidia-vgpu-mgr`.
2. **Config:** `/etc/geforce-sriov/config` (or `GEFORCE_SRIOV_CONFIG` in test builds) must be a regular file owned by root or the current user, not group/world writable, at most `65536` bytes, valid `key=value` syntax (no whitespace, `\r`, or duplicate keys; unknown keys ignored), with 1..32 distinct canonical PFs in `bdfs` (4..8 hex-digit domains accepted).
3. **Driver build:** The `NVRM version:` line in `/proc/driver/nvidia/version` must match an admitted major in `GS_ADMITTED_MAJORS` (`include/gs_majors.h`: R580 `580.x` or R620 `620.x`; see [Supported versions](getting-started.md#supported-versions)).
4. **Cards:** Each listed PF must have vendor `10de`, not be a VF, have base class `0x03`, match the device table or generation ID range (logging `10de:XXXX is not in the tested list; it is treated as GENERATION` for unlisted cards), have no second NVIDIA display-class PF in the same `(domain, bus, slot)` (VFs and audio functions do not count), and have a valid subsystem variable if set. At least one card must remain.

**Per-call attribution and device-ID fallback:**

- **Attributed to a mapped card:** Rewrites `pciDeviceId` (and `pciSubDeviceId`) only if the reply's device word is that card's own `10de:<device>`; a different word is left unchanged and logged once.
- **Attributed to any other GPU:** Left unchanged (covers unselected identical cards, boot display GPUs, skipped cards, and GPUs in other domains).
- **Not attributable (query failure or out-of-range answer):** Falls back to device-ID matching only if both startup and live sysfs scans find that every NVIDIA PF with that device ID is mapped and all mapped cards of that device ID present the same subsystem; otherwise leaves the reply unchanged and logs the reason once.
- **No caching:** Handles can be freed and reused for another GPU, so the hook caches nothing (cost: 2 read-only RM controls per matching `GET_PCI_INFO` reply).

**Per-card subsystem variable (`include/gs_hook.h`: `GS_HOOK_ENV_SUBSYSTEM`, `gs_hook_subsystem_var()`):**

```text
GEFORCE_SRIOV_SUBSYSTEM_<domain>_<bus>_<slot>_<function>=0x<subsystem>
```

- Name uses lowercase hex with `:` and `.` replaced by `_` (for example `GEFORCE_SRIOV_SUBSYSTEM_0000_01_00_0`). Value must be `0x`/`0X` plus 1..4 non-zero hex digits.
- **Set and valid:** Writes `10de:<subsystem>` alongside the target device ID, overriding `gs_targets[]` (including Blackwell's default `10de:204e`).
- **Set and invalid:** Logs an error naming the variable and value, and skips the card.
- **Unset or empty:** Uses the table default (Blackwell `10de:204e`; Ampere/Ada keeps the board's own subsystem).
- **Mixed subsystems on identical device IDs:** Allowed per bus address; disables device-ID fallback for that device ID and logs once at startup.

**Systemd drop-in and post-rescan refresh (`/etc/systemd/system/nvidia-vgpud.service.d/geforce-sriov.conf`):**

```ini
[Unit]
ConditionKernelCommandLine=!geforce_sriov.skip
[Service]
ExecStartPre=/usr/local/bin/geforce-sriov check --daemon-ready
Environment=LD_PRELOAD=/usr/local/lib/geforce-sriov/libgeforce_sriov.so
EnvironmentFile=-/var/lib/geforce-sriov/vgpud-type-table.env
```

When at least one GPU is selected and none needs identity rewriting (D194), this drop-in remains installed with `ConditionKernelCommandLine`, `ExecStartPre`, and `EnvironmentFile`, omitting only the `Environment=LD_PRELOAD=` line.

`nvidia-vgpud` reads sysfs once at startup. After a PCI rescan, hot-plug, or bus renumbering: stop vGPU VMs, clear VF types to `0`, and run `sudo geforce-sriov activate` to restart `nvidia-vgpud`.

**Logs (`journalctl -t nvidia-vgpud`):**

- Sent to syslog (`LOG_DAEMON`) with prefix `geforce-sriov-hook:`.
- Startup logs: each mapped card (address, name, device ID, die, target, subsystem source), skipped cards (ambiguous slot, invalid subsystem var, or already-target ID skipped unless `force.<BDF>=identity`), unlisted-card warning, disabled-fallback reasons, and the first rewrite per card.
- Once-per-process anomaly logs (with outcome: unchanged, changed by device ID, or fallback refused): size mismatches, FINN-serialized calls, unknown device words, replies from unmapped GPUs, and unattributable replies.

**Build, tests, and provenance:**

```sh
make -C hook          # builds hook/libgeforce_sriov.so (C11 compiler, libc, libdl)
make -C hook check    # runs offline behavioral tests (no GPU, driver, or root)
```

- `make -C hook check` builds a test-only binary (`-DGS_HOOK_TEST_ENV`, logging to stderr) and runs a stand-in `nvidia-vgpud` against a fake driver.
- Scenarios cover mixed topologies, unselected identical cards, multi-domain/switch layouts, ambiguous slots, attribution failures, subsystem variable edge cases, handle reuse, 8 threads x 500 calls, virtualization-mode passthrough, and inactive gates.
- Struct layouts and RM command IDs in `include/gs_hook.h` come from NVIDIA's MIT-licensed [open-gpu-kernel-modules](https://github.com/NVIDIA/open-gpu-kernel-modules) headers (`nvos.h`, `ctrl2080bus.h`, `ctrl2080gpu.h`, `ctrl0000gpu.h`, `nv_escape.h`, `nv-ioctl-numbers.h`), pinned with `_Static_assert` across 580.159.03, 580.178.04, 595.91.07, and 620.70.06.
- Design adapted from [vgpu_unlock-rs](https://github.com/mbilker/vgpu_unlock-rs) 2.5.0 and [vgpu_unlock](https://github.com/DualCoder/vgpu_unlock); notices are kept in [LICENSE](../LICENSE).

</details>

## The vGPU type table

NVIDIA's stock `/usr/share/nvidia/vgpu/vgpuConfig.xml` defines profiles for 48 GB and 96 GB datacenter boards; on consumer cards (8 GB to 24 GB), stock instance counts overshoot physical VRAM and oversized profiles fail VM startup.

- **`/var/lib/geforce-sriov/vgpuConfig.xml`:** Generated before `nvidia-vgpud` starts, containing one `<pgpu>` section per unique `(generation, VRAM GiB)` class, dropping oversized profiles and scaling `<maxVgpus>` to physical memory.
- **`/var/lib/geforce-sriov/vgpud-type-table.env`:** Loaded by `nvidia-vgpud`'s drop-in; sets `NV_VGPU_CFG_FILE` and per-PF `GEFORCE_SRIOV_SUBSYSTEM_*` values (`0x1000 + GiB`) so mixed VRAM cards of the same generation match distinct `<pgpu>` sections.
- **RM acceptance:** On R580, `type-table-accept` allows scaled counts; on R620, `config-accept` works alongside `type-table-accept` to register every scaled section without `NV_ERR_INVALID_ARGUMENT`, while Blackwell sections replace oversized stock MIG profiles with VRAM-scaled Universal MIG (`+gfx`) profiles anchored at `maxInstancePerGI=1`.

<details>
<summary>Scaling formula, subsystem IDs, default profile selection, and generated artifacts</summary>

- **VRAM discovery:** Queries `nvidia-smi --query-gpu=pci.bus_id,memory.total --format=csv,noheader,nounits` and rounds up to whole GiB (`NominalMemGiB = (fbTotalMiB + 1023) / 1024`, `NominalMemMiB = NominalMemGiB * 1024`).
- **Synthetic subsystem ID:** Each `(generation, NominalMemGiB)` class gets `0x1000 + NominalMemGiB` (`PresentedSubsystem`), allowing cards such as a 12 GB RTX 4070 SUPER and a 24 GB RTX 4090 to coexist in one XML file.
- **Profile scaling (`FitCount`):** Parses `profileSize`, `framebuffer`, `fbReservation`, and `gspHeapSize` from stock `vgpuConfig.xml`, drops profiles where `maxVgpus == 0` or `profileSize > NominalMemMiB`, and rewrites `<maxVgpus>` and `<devId subsystemId>` while keeping all `<vgpuType>` definitions intact:

  ```text
  slot = max(profileSize, framebuffer + fbReservation + gspHeapSize)
  maxVgpus = min(32, floor(NominalMemMiB / slot))
  ```

- **Odd-VRAM anchors and mixed-size solver (`internal/driver/mixed_size.go`):** Generates 1:1 anchors for odd-VRAM cards (`10G`, `20G`, `32G`, `48G`, `64G`, `96G`), uses a 128-bit placement occupancy mask covering up to 128 GiB, assigns profiles in descending profile-size order, formats `nvidia/placement_id` strictly without a trailing newline (`<= 4` bytes), and switches `-shm 0`/`-shm 1` only while zero VFs hold a type. Refuses combinations with `host_cuda=on`, `host_display!=off` on the same boot GPU, or `scheduler=fixed-share`.
- **Scaled Blackwell Universal MIG profiles (`internal/driver/typetable.go`):** For each Blackwell `<pgpu>` section when stock `0x2BB5` Universal MIG templates are present, drops unscaled stock `gpuInstanceSize > 0` references and emits scaled `Q`-series profiles for every fitting GI tier (`FULL+gfx` `pflag=0x20`, `HALF+gfx` `pflag=0x45` when GI VRAM >= 2 GiB, and `QUARTER+gfx` `pflag=0x8e` when GI VRAM >= 2 GiB). Each emitted tier allocates distinct IDs from that `partitionFlag`'s stock `0x2BB5` `vgpuSmcTypeIdMappings[]` pool (zero extra RM table patches and zero collisions across mixed-VRAM Blackwell cards), always includes a unique `maxInstancePerGI=1` anchor at `P == giMemGiB` with 32 MiB-aligned `profileSize == framebuffer + fbReservation + gspHeapSize`, and sets `maxVgpus = min(divisor * maxInstancePerGI, 32)`. Non-MIG `DefaultTypeFor`, `ParseScaledCardOptions`, and mixed-size placement stay strictly filtered to `gpuInstanceSize == 0` profiles.
- **Default profile (`DefaultTypeFor`):** Picks the largest non-MIG Q-series profile whose scaled count is at least `vfCount`, falling back to the smallest fitting Q-series profile.
- **Written artifacts:** `/var/lib/geforce-sriov/vgpuConfig.xml`, `/var/lib/geforce-sriov/vgpud-type-table.env`, `/var/lib/geforce-sriov/type-table` (provenance record with driver version, SHA-256 digests, active rows, and per-card VRAM/subsystem), and `/run/geforce-sriov/type-table-boot` (current kernel boot stamp).

</details>

## Companion modules and host libraries

NVIDIA's host installer (`*-vgpu-kvm.run`) ships only `nvidia.ko` and `nvidia-vgpu-vfio.ko`. When `host_display=console|desktop` or `host_cuda=on` is enabled, `geforce-sriov` stages `nvidia-uvm`, `nvidia-modeset`, `nvidia-drm`, and curated userspace libraries from the matching-major Linux guest `.run` (`NVIDIA-Linux-x86_64-<ver>-grid.run`).

- **Companion kbuild staging (`internal/driver/companion.go`):** Merges guest companion modules and missing headers into the isolated build directory while preserving host `VGX_KVM_BUILD=1` flags, builds open NVKMS if supplied (or uses guest `nv-modeset-kernel.o_binary`), runs `ABICheck`, and preserves existing `.ko`/`.zst`/`.xz`/`.gz` compression.
- **Optional standalone `nvidia-peermem.ko` build (`internal/driver/peermem.go`):** NVIDIA's closed `*-vgpu-kvm.run` omits `nvidia-peermem.ko`. When `dc_unlocks=on` (`D1`) and both `nvidia-peermem` source (from the extracted build tree, companion Linux driver tree, or `open-gpu-kernel-modules` source) and Linux RDMA/InfiniBand peer-memory headers (`include/rdma/peer_mem.h` or `include/rdma/ib_peer_mem.h` under `KDIR` or `/usr/src/ofa_kernel`) are present, builds open-source `nvidia-peermem.ko` against `KDIR` with `KBUILD_EXTRA_SYMBOLS` pointing to the built `nvidia.ko` `Module.symvers` (plus MOFED `Module.symvers` when present) and installs it into `/lib/modules/<kver>/updates/dkms/` preserving module compression. When either source or IB/RDMA headers are absent (standard hosts without InfiniBand or RoCE), skips cleanly with a non-fatal info note and never fails `setup` or driver preparation.
- **Embedded source patches (`driver-patches/`):** `client-accept.patch` accepts exact-match companion guest library versions across point-release mismatches (for example `620.73.04` against host `620.70.04`); `gpu-allow.patch` adds `gpu_allow=<boot_gpu_id>` so `nvidia-modeset` and `nvidia-drm` bind only the boot display GPU.
- **Host userspace libraries (`internal/driver/nvlibs.go`):** Installs only curated CUDA/desktop libraries in X-safe phases, never overwrites host-owned binaries (`nvidia-smi`, `libnvidia-ml.so`), configures Xorg `ProbeAllGpus=false`, and records full SHA-256 manifests and `dpkg-divert` backups for clean rollback.

<details>
<summary>Companion staging, source patch mechanics, and library rollback details</summary>

- **Major-version & header merge:** Requires matching driver major (`580` with `580`, `620` with `620`). Copies guest companion directories into `/var/lib/geforce-sriov/build/<kver>.work/`, merges missing guest `common/` headers while keeping host headers authoritative, adopts newer guest `conftest.sh` / `header-presence-tests.mk` when needed, and strips guest-only `GRID_BUILD=1`.
- **NVKMS core (`nv-modeset-kernel.o`):** If an `open-gpu-kernel-modules` tarball/directory matching the major is provided, verifies `version.mk`, rejects experimental `NVKMS_PB_MODE != 0`, and compiles `src/nvidia-modeset`; otherwise uses guest `nv-modeset-kernel.o_binary`. Overrides `NVIDIA_DRM_VERSION_STRING` when DRM/NVKMS and host RM versions differ.
- **`driver-patches/client-accept.patch`:** Applied to `common/inc/nv-linux.h` and `nvidia/nv.c` with zero fuzz when companion and host versions differ. Temporarily switches `NV_ESC_CHECK_VERSION_STR` from `STRICT` to `RELAXED` only for an exact `GS_CLIENT_ACCEPT` match (recorded in `MODULE_INFO(gs_client_accept, ...)`) and marks `nvlfp->gs_client_accept`; host-package checks matching `NV_VERSION_STRING` mark `nvlfp->gs_host_checked`. On `NV0000_CTRL_CMD_SYSTEM_GET_BUILD_VERSION` (`0x101` and V2 `0x13e`), rewrites the returned driver version string to `GS_CLIENT_ACCEPT` when `nvlfp->gs_client_accept || !nvlfp->gs_host_checked`, so both `libcuda.so` (which queries `0x101` before any version check on R620) and `GS_CLIENT_ACCEPT` clients see `GS_CLIENT_ACCEPT` while host tools (`nvidia-smi`, `nvidia-vgpud`, `nvidia-vgpu-mgr`, `libnvidia-vgpu.so`) continue seeing the true host driver version.
- **`driver-patches/gpu-allow.patch`:** Applied to `nvidia-drm-drv.c` and `nvidia-modeset-linux.c` for `host_display=console|desktop`. Accepts hex 32-bit RM GPU IDs (`((domain & 0xffff) << 16) | (bus << 8) | slot`); activation loads both modules with `gpu_allow=<id>` and runs `nvidia-modprobe` (`-c 255 -m`, `-u -c 0`).
- **Curated host libraries (`SyncHostLibs`):** Extracts 15 CUDA libraries (`HostCUDALibs`), `nvidia.icd`, `/usr/share/nvidia/nvoptix.bin`, and optional utilities (`nvidia-cuda-mps-control`, `nvidia-cuda-mps-server`, `nvidia-persistenced`) under `host_cuda=on`, and/or 25 desktop libraries + Xorg modules, Vulkan ICD (`nvidia_icd.json`) and implicit layers (`nvidia_layers.json`), EGL/Wayland configs (including `09_nvidia_wayland2.json`), and GBM links under `host_display=desktop`, skipping `NeverOverwriteHostFiles` (`libnvidia-ml.so`, `nvidia-smi`, `nvidia-debugdump`, `nvidia-modprobe`, `nvidia-bug-report.sh`, `nvidia-vgpud`, `nvidia-vgpu-mgr`).
- **Xorg safety & reversible rollback (`RestoreHostLibs`):** Adds `Option "ProbeAllGpus" "false"` to `nvidia-drm-outputclass.conf`, installs in 3 X-safe phases (libs/Xorg/ICDs -> outputclass -> EGL/GBM), diverts package-owned files via `dpkg-divert` into `/var/lib/geforce-sriov/diverted/` (unpackaged files into `backup/`), preserves user edits on uninstall, and refreshes `ldconfig`.

</details>

## Guest-side components

Because the host runs NVIDIA's closed driver in CPU-RM mode (`NVreg_EnableGpuFirmware=0`), guests receive matching CPU-RM parameters and small userspace compatibility edits from a single combined guest-tools ISO (`GSRIOV_TOOLS`). No background agent or resident service runs inside any VM.

### Guest compatibility table (`guest-tools/driver-rows.tsv`)

Each row matches a masked x86_64/x86 pattern with an exact occurrence count (`1` or `2`); absent optional files are skipped.

| Target file | Platform | Driver 58x (`580` / `58x`) | Driver 62x (`620` / `62x`) | Purpose |
|---|---|---|---|---|
| `nvidia-gridd` | Linux | 2 patterns (1 site each) | 1 pattern (2 sites) | CPU-RM host configuration-record compatibility for the guest vGPU daemon |
| `libcuda.so.*` | Linux (64-bit & 32-bit) | 2 patterns per ABI | 2 patterns per ABI | CPU-RM compatibility for guest CUDA driver (resolved via `ldconfig -p`) |
| `libnvidia-opencl.so.*` | Linux (64-bit & 32-bit) | 2 patterns per ABI | 2 patterns per ABI | CPU-RM compatibility for guest OpenCL ICD (resolved via `ldconfig -p`) |
| `nvidia_drv.so` | Linux (Xorg) | 3 patterns (1 site each) | 3 patterns (1 site each) | Xorg DDX driver compatibility on CPU-RM vGPU hosts |
| `nvxdapix.dll` | Windows | 1 pattern (1 site) | None needed | 58x Windows CPU-RM compatibility; 62x Windows (`621.x`+) needs no binary edit |

<details>
<summary>Guest ISO layout, Linux install.sh, and Windows install.ps1 / HAGS details</summary>

**Combined guest-tools ISO (`internal/vm/guestiso.go`):**

- Built with `xorriso` (`-as mkisofs`) or `genisoimage` as ISO 9660 Level 3 + Rock Ridge + Joliet (volume ID `GSRIOV_TOOLS`).
- Contains `guest-tools/` (`install.cmd`, `uninstall.cmd`, `driver-rows.tsv`, `README.txt`, `linux/`, `windows/`), optional extracted guest installers under `nvidia/linux/` and `nvidia/windows/`, `nvidia/MANIFEST` (SHA-256 verified before execution), and `MANIFEST.txt`.
- Stored in Proxmox ISO storage (`<storage>:iso/geforce-sriov-guest-tools.iso`, recorded in `/var/lib/geforce-sriov/guest-tools.rec`) or `/var/lib/geforce-sriov/guest-tools.iso` on libvirt/QEMU.

**Linux guest (`guest-tools/linux/install.sh`):**

- Supports interactive mode, `--yes`, `--existing=patch|replace`, `--force-patch`, and reversible `uninstall.sh`.
- Installs missing prerequisites (`apt`/`dnf`/`zypper`/`pacman`), runs NVIDIA's guest `.run` with `--silent --kernel-module-type=proprietary` (open kernel modules cannot pair with a CPU-RM host), and sets `+x` on `/usr/src/nvidia-<ver>/pahole.sh`.
- Detects attached NVIDIA PCI generations: Ampere-only guests skip unnecessary offload modprobe overrides and binary patches; Ada-only guests write `RMSetVgpuGspPluginOffloadMode=0` and omit the Blackwell-only `Rm4598628` dword; Blackwell, mixed-generation, pre-attach template images, and `--force-patch` runs write `/etc/modprobe.d/nvidia-vgpu-guest.conf` with `NVreg_RegistryDwords="RMSetVgpuGspPluginOffloadMode=0;Rm4598628=0xbf5ae9c6"` and rebuild the initramfs. Verified on R580 and R620 (`GSP Firmware Version: N/A`).
- Applies `driver-rows.tsv` atomically via `driver-files.sh` + `pattern_apply.py` (saving originals under `/var/lib/geforce-sriov/driver-file/<ver>/`) and restarts `nvidia-gridd.service`.

**Windows guest (`guest-tools/install.cmd`, `install.ps1`, `driver-setting.ps1`):**

- Elevates via UAC; supports `/yes`, `/existing:patch|replace`, `/forcepatch`, `/allowdriverupdates`, and `uninstall.cmd` (with optional `/keepdriver`).
- Verifies and installs NVIDIA's Windows guest `.exe` (`-s -n`). On Ampere-only guests, skips unnecessary offload registry overrides and binary patches while keeping Fast Startup and Windows Update driver-block hygiene. On Ada, Blackwell, mixed, or `/forcepatch` guests, writes `RMSetVgpuGspPluginOffloadMode=0` (`Rm4598628` is Linux-only and not used by Windows `nvlddmkm.sys`) to `Services\nvlddmkm` and NVIDIA display class keys, and restarts present adapters via `pnputil /restart-device` (prevents Code 43).
- For Blackwell on 21.x (`62x`, `32.0.16.2xxx` via `nvgridsw.inf`, both standard and MIG-backed profiles), sets `GraphicsDrivers\HwSchMode = 2` (enables HAGS and DLSS Frame Generation when paired with host `nvidia.gs_gb20x_gfxp_wfi=1`) and `nvlddmkm\Parameters\RmDisableVgpuHwsBypass = 1` (routes compute scheduling through the host CPU plugin, avoiding CUDA error 999); originals are saved to `%ProgramData%\geforce-sriov\hags.xml` for rollback.
- Validates and applies `driver-rows.tsv` on 58x (`nvxdapix.dll`), disables Fast Startup via `powercfg /h off` when `HiberbootEnabled=1`, and optionally sets Windows Device Installation Restriction (`DenyDeviceIDs=1`, `DenyDeviceIDsRetroactive=0`) to block Windows Update driver overwrites (reversible on uninstall).

</details>
