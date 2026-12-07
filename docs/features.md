# Features

Complete feature reference for `geforce-sriov`, ordered by impact for homelab and workstation deployments. Workstation and datacenter features default on with opt-out flags, while host display and host CUDA default off and can be enabled independently.

## Contents

- [Feature summary](#feature-summary)
- [Multi-VM SR-IOV vGPU and PCIe ARI](#multi-vm-sr-iov-vgpu-and-pcie-ari)
- [Secure Boot and signed guest drivers](#secure-boot-and-signed-guest-drivers)
- [Flexible VRAM profiles, mixed sizes, and multi-vGPU](#flexible-vram-profiles-mixed-sizes-and-multi-vgpu)
- [Host display, host CUDA, and LXC containers](#host-display-host-cuda-and-lxc-containers)
- [vGPU live migration and checkpoint/resume](#vgpu-live-migration-and-checkpointresume)
- [Full Resizable BAR for host and VMs](#full-resizable-bar-for-host-and-vms)
- [2x FP32-accumulate Tensor Cores](#2x-fp32-accumulate-tensor-cores)
- [Host BAR1 P2P and cross-generation P2P](#host-bar1-p2p-and-cross-generation-p2p)
- [Workstation and datacenter unlocks](#workstation-and-datacenter-unlocks)
- [R620+ Blackwell Universal MIG](#r620-blackwell-universal-mig)
- [Architecture and maintainability](#architecture-and-maintainability)

## Feature summary

| Feature | Default | Flag | Supported generations | Details |
|---|---|---|---|---|
| Multi-VM SR-IOV vGPU and PCIe ARI | `on` | `--vfs`, `--ari on\|off` | Ampere, Ada, Blackwell | [Multi-VM SR-IOV vGPU and PCIe ARI](#multi-vm-sr-iov-vgpu-and-pcie-ari) |
| Secure Boot and signed guest drivers | Always on | None (automatic) | Ampere, Ada, Blackwell | [Secure Boot and signed guest drivers](#secure-boot-and-signed-guest-drivers) |
| VRAM-scaled profiles, mixed sizes, multi-vGPU | Auto / `best-effort` | `--type`, `--vf-types`, `--scheduler`, `--fps-cap` | Ampere, Ada, Blackwell | [Flexible VRAM profiles, mixed sizes, and multi-vGPU](#flexible-vram-profiles-mixed-sizes-and-multi-vgpu) |
| Host display, host CUDA, and LXC containers | `off` / `off` | `--host-display=off\|console\|desktop`, `--host-cuda=on\|off` | Ampere, Ada, Blackwell | [Host display, host CUDA, and LXC containers](#host-display-host-cuda-and-lxc-containers) |
| vGPU live migration and checkpoint/resume | `on` | `--live-migration on\|off` | Ampere, Ada, Blackwell | [vGPU live migration and checkpoint/resume](#vgpu-live-migration-and-checkpointresume) |
| VF Resizable BAR and two-tier host PF BAR1 resize | `auto` (VF) / Automatic (PF) | `--vf-bar1 auto\|off\|64m..32g` | Ampere, Ada, Blackwell (PF Tier 2: Ampere, Ada) | [Full Resizable BAR for host and VMs](#full-resizable-bar-for-host-and-vms) |
| 2x FP32-accumulate Tensor Cores | `on` | `--tensor-fp32 on\|off` | Ampere (`GA10x`), Ada (`AD10x`) | [2x FP32-accumulate Tensor Cores](#2x-fp32-accumulate-tensor-cores) |
| Host BAR1 P2P and cross-generation P2P | `on` (R620+), `off` (R580) | `--p2p on\|cross\|off` | Ampere, Ada, Blackwell (R620+) | [Host BAR1 P2P and cross-generation P2P](#host-bar1-p2p-and-cross-generation-p2p) |
| Workstation and datacenter unlocks | `on` | `--dc-unlocks on\|off` | Ampere, Ada, Blackwell | [Workstation and datacenter unlocks](#workstation-and-datacenter-unlocks) |
| Blackwell Universal MIG | `on` (R620+ Blackwell) | `--mig on\|off` | Blackwell (`GB202..GB207`, R620+) | [R620+ Blackwell Universal MIG](#r620-blackwell-universal-mig) |
| Livepatch-free helper, zero-timer scheduler, auto-rebuild | Active as needed | `--mechanisms`, `setup`, `uninstall` | Ampere, Ada, Blackwell | [Architecture and maintainability](#architecture-and-maintainability) |

## Multi-VM SR-IOV vGPU and PCIe ARI

**What it solves:** Stock NVIDIA vGPU host drivers reject consumer GeForce and non-datacenter workstation GPUs, and Ampere and Ada cards restrict SR-IOV without hardware PCIe ARI routing to at most 4 VFs.

**Use case:** Run multiple concurrent Linux and Windows KVM virtual machines on a single physical GPU for remote workstations, cloud gaming, 3D/CAD applications, or AI development using stock guest drivers on closed CPU-RM.

- **VF scaling by generation:**
  - **Ampere (`GA10x`):** Up to 16 native VFs with PCIe ARI enabled (zero helper module needed), or up to 32 VFs with `geforce_sriov.ko`. Falls back to 4 VFs in legacy non-ARI mode (`--ari off`).
  - **Ada (`AD10x`):** Up to 32 VFs with PCIe ARI enabled (`--ari on`, default) using the 1-byte `vf-count-cfg` RM patch and `geforce_sriov.ko`. Falls back to 4 VFs in legacy non-ARI mode (`--ari off`).
  - **Blackwell (`GB20x`):** Native PCIe ARI and SR-IOV capability chains, scaling up to 32 VFs.
- **PCIe ARI unlock (`--ari on`, default):** On Ampere and Ada, `internal/booter` verifies and runs SEC2 booter firmware extracted locally from official MIT/GPL `open-gpu-kernel-modules` source to unlock hardware SR-IOV and 8-bit ARI function routing (`0x0008871C`). If `--ari off` is set or booter firmware is absent, `activate` falls back cleanly to legacy 4-VF hidden-capability synthesis without failing boot.
- **Stock Linux and Windows guests:** Runs stock NVIDIA vGPU guest drivers (any minor release in R580 or R620, no guest kernel driver edits):
  - **Linux X11 and R620 Wayland:** X11 works on both R580 and R620 Linux guests. On R620 (`620.x`) Linux guests, GPU-accelerated Wayland compositors (DRM/GBM with atomic modesetting and explicit sync) work out of the box with `nvidia-drm` `modeset=1` (requires a standard Linux kernel with `CONFIG_DRM` enabled, `vga: none`, and a `>= 2 GiB` vGPU profile).
  - **Windows guests and Blackwell HAGS:** Full Windows 10 and 11 support, including automatic R620 Blackwell HAGS handling (`HwSchMode=2` and `RmDisableVgpuHwsBypass=1` with host `gs_gb20x_gfxp_wfi=1`) across standard time-sliced and MIG-backed profiles, enabling HAGS and DLSS Frame Generation / Multi Frame Generation alongside CUDA on CPU-RM hosts.
  - **Smooth guest OpenGL:** `plugin-gr-caps` applies a trampoline in `libnvidia-vgpu.so` on both R580 and R620 to clear the guest cap bit that otherwise causes ~300 ms guest OpenGL pauses, while keeping bare-metal host Workstation OpenGL caps intact.

See [VMs and guests](vms.md), [VF counts, types, and mixed sizes](configuration.md#vf-counts-types-and-mixed-sizes), [Ampere](ampere.md), [Ada](ada.md), and [Blackwell](blackwell.md).

## Secure Boot and signed guest drivers

**What it solves:** Approaches that patch Windows or Linux guest kernel drivers invalidate vendor digital signatures, forcing users to disable Secure Boot, enable Windows Test Signing Mode, or bypass driver signature enforcement inside every VM. `geforce-sriov` never patches guest kernel drivers, keeping original NVIDIA signatures intact inside every VM.

**Use case:** Run Windows 10 and 11 VMs with Secure Boot and Driver Signature Enforcement enabled (including BitLocker, Windows Hello, and stock enterprise or personal templates) and Linux VMs with standard unmodified guest kernel drivers.

- **Windows R620 (`621.x`) guests:** Zero guest driver files are modified. Every `.sys` and `.dll` retains its original NVIDIA WHQL/EV digital signature, requiring only reversible registry settings from `install.cmd`.
- **Windows R580 (`582.x`) guests:** The Windows kernel driver (`nvlddmkm.sys`) is never modified and retains its original NVIDIA WHQL signature intact.
- **Linux guests (R580 and R620):** The guest kernel module (`nvidia.ko`) is built unmodified by NVIDIA's standard DKMS installer and works normally with guest Secure Boot MOK signing when enabled.
- **Update protection:** On Windows guests, `install.cmd` prevents Windows Update from silently replacing the vGPU driver with an incompatible consumer package, and `uninstall.cmd` restores all prior settings cleanly.

See [VMs and guests](vms.md#guest-tools-iso).

## Flexible VRAM profiles, mixed sizes, and multi-vGPU

**What it solves:** Stock NVIDIA `vgpuConfig.xml` tables assume 48 GB (Ampere/Ada) or 96 GB (Blackwell) datacenter cards, enforce uniform VF profile sizes by default, and cap guest frame rates at 45 or 60 FPS.

**Use case:** Carve a GPU of any VRAM capacity into exact-fit or mixed-size VMs (such as one heavy LLM or rendering VM alongside smaller desktop VMs), attach multiple vGPUs to one compute-heavy guest, or lift frame-rate caps for high-refresh remote desktops and game streaming.

- **Automatic `vgpuConfig.xml` scaling:** Builds `/var/lib/geforce-sriov/vgpuConfig.xml` scaled to each card's real VRAM, dropping oversized profiles, scaling simultaneous instance counts, adding odd-VRAM 1:1 anchors (`10G`, `20G`, `32G`, `48G`, `64G`, `96G`), and emitting scaled Blackwell Universal MIG (`+gfx`) profiles.
- **Mixed-size vGPUs (`--vf-types <BDF>=...` / `vf_types.<BDF>`):** Assign different vGPU profile sizes to individual VFs on the same card across Ampere, Ada, and Blackwell, including odd-VRAM cards. `activate` solves heterogeneous placement slots automatically, assigns types in descending size order, and switches NVIDIA's `-shm 0`/`-shm 1` mode only while zero VFs hold a type. Mixed sizes cannot be combined with `host_cuda=on`, `host_display=console|desktop` on the same boot GPU, or `scheduler=fixed-share`.
- **Multi-vGPU VMs:** Attach up to 16 Q-series vGPUs to a single VM (`sudo geforce-sriov vm attach <VM> --vf <FREE_VF>`).
- **Per-GPU schedulers (`--scheduler`):** Select `best-effort` (default; unused cycles go to active VMs), `equal-share`, or `fixed-share` globally or per GPU via NVIDIA's `RmPVMRL` registry key.
- **Frame-rate cap removal (`--fps-cap off`):** Disable the default 60 FPS (Q/A-series) or 45 FPS (B-series) frame-rate limiter under `best-effort` globally or per GPU. `geforce-sriov-retype.path` restores `frame_rate_limiter=0` automatically across Proxmox VE VM stop/start cycles.

See [VF counts, types, and mixed sizes](configuration.md#vf-counts-types-and-mixed-sizes), [Schedulers and FPS cap](configuration.md#schedulers-and-fps-cap), and [Multi-vGPU and choosing types](vms.md#multi-vgpu-and-choosing-types).

## Host display, host CUDA, and LXC containers

**What it solves:** Stock NVIDIA vGPU host drivers disable local display output and bare-metal CUDA on the hypervisor, forcing the entire GPU to be dedicated exclusively to virtual machines.

**Use case:** Run a local Linux desktop, bare-metal CUDA workloads, or Proxmox VE LXC and Docker media or AI inference containers directly on the hypervisor alongside active vGPU VMs.

- **Host display (`--host-display=off|console|desktop`, requires `best-effort`):**
  - `off` (default): Headless operation with a pre-handoff notice written to `/dev/tty0` before the local monitor blanks.
  - `console`: Enables Linux TTY/KMS output on the boot display GPU (`boot_vga=1`) via `nvidia-modeset` and `nvidia-drm` (scoped to the boot GPU with `gpu_allow`, plus `display-idx39` on Ada/Ampere and `ada-placement` dynamic VRAM allocation).
  - `desktop`: Adds host Xorg, Wayland (EGL/Wayland2/GBM), GLX, and Vulkan ICD/layer libraries on the boot GPU, diverting any conflicting distro files cleanly for later restoration.
- **Host CUDA and NVENC (`--host-cuda=on`, default `off`, requires `best-effort`):** Independent of `--host-display` (works headless or with display). Builds and loads `nvidia-uvm.ko` (with `uvm_disable_hmm=1` and `NVreg_RestrictProfilingToAdminUsers=0`), applies the `client-accept` patch, and installs matching CUDA (`libcuda`), NVENC, NVDEC, OptiX, OpenCL, CUDA MPS, and `nvidia-persistenced` user-space libraries from your vGPU bundle's Linux guest `.run`. Supports H.264/HEVC encode and decode on Ada and Blackwell, plus AV1 encode and decode on Blackwell.
- **LXC and Docker containers:** Share host CUDA and NVENC directly with privileged containers (such as Proxmox VE LXC media or inference containers) by passing `/dev/nvidia<N>`, `/dev/nvidiactl`, `/dev/nvidia-uvm`, `/dev/nvidia-uvm-tools` (plus `/dev/nvidia0` for NVENC/NVDEC when minor != 0 and `/dev/nvidia-modeset` when host display is active) and installing the matching companion `.run` with `--no-kernel-modules`.

See [Host display modes](host.md#host-display-modes), [Host CUDA and NVENC](host.md#host-cuda-and-nvenc), and [Host CUDA in a container](host.md#host-cuda-in-a-container).

## vGPU live migration and checkpoint/resume

**What it solves:** Stock NVIDIA vGPU drivers gate KVM vGPU live migration and live state saving behind datacenter SKU checks, forcing full VM shutdowns for host maintenance.

**Use case:** Evacuate running GPU-accelerated VMs to another compatible node during hypervisor updates or capture live QMP checkpoints without terminating active workloads.

- **Enabled by default (`--live-migration on`):** Unlocks native hardware VAB pre-copy live migration across Ampere, Ada, and Blackwell (`vgpu-live-migration` 2-byte patch anchored on `0x2080400a`).
- **Cleaner shutdown logs:** Enabling the migration patch also eliminates harmless `-EIO` log noise during plain VM shutdown.
- **Runtime opt-out:** Pass `--live-migration off` (`live_migration=off`) to write `RmEnableKvmVgpuMigration=0` to `/etc/modprobe.d/geforce-sriov-registry.conf`.
- **Checkpointing:** Supports QMP live checkpoint save and restore while the VM is running (`running` to `postmigrate`).

See [Live migration and checkpointing](vms.md#live-migration-and-checkpointing) and [VF Resizable BAR, live migration, and datacenter unlocks](configuration.md#vf-resizable-bar-live-migration-and-datacenter-unlocks).

## Full Resizable BAR for host and VMs

**What it solves:** Stock vGPU VFs expose only a 256 MiB BAR1 aperture, and many motherboard firmwares, early vBIOS images, or VRAM-modded GPUs leave the host PF BAR1 capped at 256 MiB instead of exposing full VRAM.

**Use case:** Eliminate BAR1 staging bottlenecks for host and guest gaming, large texture streaming, 3D rendering, GPUDirect, and full-VRAM host BAR1 P2P transfers on both stock and VRAM-modded GPUs.

- **Zero-patch VF Resizable BAR (`--vf-bar1 auto|off|64m..32g`, default `auto`):**
  - Expands each VF's BAR1 aperture without kernel RM patches: `64 MiB` to `16 GiB` on Blackwell via PCIe extended capability `0x0024`, and `64 MiB` to `32 GiB` on Ada and Ampere via BAR0 `0x00088CE0` (once ARI PLM is unlocked).
  - In `auto` mode, sizes each VF cleanly within the upstream root-port prefetchable budget and writes `override_bar1_size=1` to each VF's `nvidia/vgpu_params` (persisted across Proxmox VE VM restarts by `geforce-sriov-retype.path`).
  - Set `--vf-bar1 off` to keep stock 256 MiB VF BAR1. For 16 GiB+ VF BAR1 or multi-vGPU VMs, configure OVMF `X-PciMmio64Mb=65536`.
- **Automatic two-tier host PF BAR1 resize:** Runs automatically during `activate` before `nvidia.ko` binds (no separate flag needed; paired with `NVreg_EnableResizableBar=1` when `dc_unlocks=on` or multi-GPU P2P is active):
  - **Strict no-op when already full:** Leaves PCI configuration untouched whenever PF BAR1 already covers live VRAM.
  - **Multi-hop bridge headroom check:** Walks the full upstream PCIe bridge chain to verify 64-bit prefetchable window space before resizing.
  - **Tier 1 (native `resource1_resize`):** Resizes ReBAR-capable Ampere, Ada, and Blackwell GPUs left at 256 MiB by host firmware via Linux sysfs `resource1_resize`.
  - **Tier 2 (`S1`-`S6`-gated `0x610` override on Ampere and Ada):** For early 256 MiB-only vBIOS boards or VRAM-modded Ampere and Ada GPUs (such as 20 GB RTX 3080 or 48 GB RTX 4090) whose native ReBAR capability caps below live VRAM, enforces six safety gates (`S1`-`S6`) before programming the volatile PCI config override at `0x610` and resizing via `resource1_resize`. Never flashes vBIOS and resets automatically on power-off.

See [VF Resizable BAR](vms.md#vf-resizable-bar), [VF Resizable BAR, live migration, and datacenter unlocks](configuration.md#vf-resizable-bar-live-migration-and-datacenter-unlocks), and [PCI bus-ops helper and ARI booter](technical-reference.md#pci-bus-ops-helper-and-ari-booter).

## 2x FP32-accumulate Tensor Cores

**What it solves:** Consumer Ampere (`GA10x`) and Ada (`AD10x`) GeForce firmware cuts FP32-accumulate Tensor Core throughput in half compared to workstation cards built on the same silicon.

**Use case:** Recover full 2x FP32-accumulate Tensor Core compute speed for mixed-precision AI training, PyTorch and CUDA inference, and scientific matrix workloads on both the Linux host and every vGPU VM.

- **Enabled by default (`--tensor-fp32 on`, opt out with `--tensor-fp32 off`):** Uses the 4-slot SEC2 Level-3 PLM unlock table (`FEAT_OVR_PLM` `0x00823804`) during pre-driver activation to program `0x0082381c` and `0x00823820` and verify full-rate status at `0x00823818`.
- **Host plus every vGPU VM with zero RM edits:** Requires zero binary patches to `nvidia.ko`, survives PF FLR without extra PCI rescans, and applies automatically to host CUDA and all vGPU VMs on the card.
- **Safe fallback and scope:** Logs a non-fatal warning and continues activation if `FEAT_OVR_PLM` is locked; no effect on Blackwell GPUs.

See [VF Resizable BAR, live migration, and datacenter unlocks](configuration.md#vf-resizable-bar-live-migration-and-datacenter-unlocks) and [Pure-Go booter extraction, ARI unlock, and 2x FP32 Tensor Core unlock](technical-reference.md#pure-go-booter-extraction-ari-unlock-and-2x-fp32-tensor-core-unlock-internalbooter).

## Host BAR1 P2P and cross-generation P2P

**What it solves:** Stock consumer GeForce drivers disable PCIe peer-to-peer (P2P) memory access on the host and block direct transfers between GPUs of different generations, forcing multi-GPU traffic to bounce through host system RAM.

**Use case:** Accelerate multi-GPU LLM tensor parallelism, distributed training, and NCCL or CUDA collective operations on multi-card R620+ servers, including mixed-generation rigs such as Ada paired with Blackwell.

- **Same-generation P2P (`--p2p on`, default on R620+):** Applies Type 2 BAR1 P2P kernel rows (`E1`-`E6`, `E8`-`E10`, including `p2p-sriov-gfid`) and configures `RMPcieP2PType=1;RMForceStaticBar1=1` (plus automatic per-device `RMIncreaseRsvdMemorySizeMB` when physical BAR1 equals total VRAM). Requires zero `libcuda` edits and works with stock BIOS PCIe ACS enabled through the root complex (disabling ACS is optional). Automatically degrades to `off` on R580 hosts.
- **Cross-generation P2P (`--p2p cross`, R620+):** Adds cross-generation kernel support (`p2p-cross-gen`, for example Ada paired with Blackwell) plus a caller-anchored 1-byte host `libcuda.so` silicon-class edit. Saves an exact backup and SHA-256 checksum in `/var/lib/geforce-sriov/libcuda-p2p-backup`, restoring and verifying the stock file on `--p2p off`, `--p2p on`, or `uninstall`.
- **Opt-out (`--p2p off`):** Restores stock behavior with zero P2P kernel rows, zero P2P modprobe keys, and stock `libcuda.so`.

See [Host GPU-to-GPU P2P](host.md#host-gpu-to-gpu-p2p) and [Summary of all host patches](technical-reference.md#summary-of-all-host-patches).

## Workstation and datacenter unlocks

**What it solves:** Consumer GeForce drivers artificially cap concurrent NVENC streams at 8, downclock memory to P2 during CUDA workloads, hide Quadro workstation OpenGL capabilities and NVML application clock controls, and restrict GPUDirect RDMA/Storage and Blackwell PCIe outbound atomics.

**Use case:** Run high-concurrency media transcoding servers (Plex, Jellyfin, FFmpeg), workstation CAD and OpenGL viewports, deterministic-clock benchmarks, or high-throughput RDMA and NVMe-to-GPU storage pipelines on consumer hardware.

- **Zero-patch capabilities (always available):** Blackwell GPM v3 (all 15/15 NVML GPU Performance Monitoring metrics), CUDA compute modes (`nvidia-smi -c`), locked graphics and memory clocks (`-lgc`/`-lmc`), persistence mode (`-pm`), process accounting (`-am`), CUDA MPS, CUDA Green Contexts, and Windows C-series TCC/MCDM mode in guests.
- **Surgical unlocks (`--dc-unlocks on`, default; opt out with `--dc-unlocks off`):**
  - **Unlimited concurrent NVENC sessions:** Removes the 8-session consumer NVENC cap.
  - **Full CUDA P0 memory clocks:** Removes the consumer CUDA P2 memory downclock while preserving idle P8 power states and thermal/power limits.
  - **Quadro brand and bare-metal Workstation OpenGL caps:** Exposes Quadro brand capability (`dc-brand-quadro`) and unlocks bare-metal host `OBJGR` Workstation OpenGL `MAXCLIPS=8` and workstation GR capability preservation (`dc-gr-ws-caps`) across admitted R580 and R620+ builds without mutating global `pGpu->bIsQuadro`.
  - **NVML applications clocks:** Unlocks `nvidia-smi -ac` and NVML applications clock control.
  - **GPUDirect RDMA, GDS, and GDRCopy:** Enables bare-metal peer memory access for RDMA NICs, GPUDirect Storage, and GDRCopy. Automatically builds and installs standalone open-source `nvidia-peermem.ko` linked against `nvidia.ko`'s `Module.symvers` whenever `nvidia-peermem` source and Linux InfiniBand/RDMA peer-memory headers are present (cleanly skipped on hosts without IB/RDMA headers). GPL-only `dma-buf` (`attr 124`) requires an open kernel module on all kernels, and on Linux 6.6+ kernels the separate `nvidia-fs.ko` (GDS) module also requires an open kernel module (`nvidia-fs.ko` on closed `nvidia.ko` requires a Linux kernel older than 6.6).
  - **Blackwell PCIe outbound atomics and CTO widening:** Enables Blackwell PCIe outbound atomic operations (`dc-bw-atomics`) and widens PCIe completion timeout (`DevCtl2[3:0]`) to `260-900 ms` (`dc-bw-cto`, auto-applied on `580.178+` and mandatory on `R620+`).

See [Datacenter features and unlocks](host.md#datacenter-features-and-unlocks) and [Summary of all host patches](technical-reference.md#summary-of-all-host-patches).

## R620+ Blackwell Universal MIG

**What it solves:** Stock R620+ drivers restrict Multi-Instance GPU (MIG) hardware partitioning to datacenter SKUs, forcing consumer Blackwell cards to rely solely on time-sliced sharing where noisy neighbors compete for SMs and memory bandwidth.

**Use case:** Carve a Blackwell GPU (`GB202..GB207`) into hardware-isolated compute and `+gfx` graphics instances with guaranteed SM and memory isolation for multi-tenant VMs, production inference endpoints, or predictable mixed compute and graphics workloads.

- **Enabled by default on R620+ Blackwell (`--mig on`, opt out with `--mig off`):** Supports resetless `nvidia-smi -mig 1`/`-mig 0` toggling, `+gfx` GPU Instances, CPU-RM MIG vGPU VF creation and teardown, stock unmodified guest GI/CI resolution, and clean rollback status preservation if a transition fails while the GPU is busy.
- **VRAM-scaled Universal MIG profiles:** `geforce-sriov` emits scaled Universal MIG (`+gfx`) profiles with `maxInstancePerGI=1` anchors per GI tier in `/var/lib/geforce-sriov/vgpuConfig.xml` so `creatable_vgpu_types` populates cleanly when `-mig 1` is active.
- **Host display coexistence:** When enabling MIG on a GPU that also drives `--host-display`, release the display manager, framebuffer console, and `nvidia_drm`/`nvidia_modeset` first before toggling `-mig 1`.
- **Architecture scope:** Strictly applied on R620+ hosts with a selected Blackwell GPU (`GB202..GB207`); zero MIG rows are applied on R580 or Ampere/Ada-only hosts. Ampere and Ada are single-GR architectures; use CUDA MPS or CUDA Green Contexts for compute partitioning on those GPUs.

See [Blackwell Universal MIG](host.md#blackwell-universal-mig---mig), [Attaching a Blackwell MIG vGPU to a VM](blackwell.md#attaching-a-blackwell-mig-vgpu-to-a-vm), and [Summary of all host patches](technical-reference.md#summary-of-all-host-patches).

## Architecture and maintainability

**What it solves:** Legacy vGPU unlock tools rely on `CONFIG_LIVEPATCH` (tainting the kernel and blocking module unload), hardcoded binary offsets that fail on every minor driver release, and manual patching that breaks after host kernel upgrades.

**Use case:** Maintain a production-grade homelab or workstation hypervisor that survives routine Linux kernel updates and R580/R620 minor driver upgrades cleanly, avoids livepatch kernel taints, and uninstalls back to stock NVIDIA drivers without leaving broken state behind.

- **Zero `CONFIG_LIVEPATCH` dependency:** `geforce_sriov.ko` uses Linux's public `pci_bus_set_ops()` API with zero `CONFIG_LIVEPATCH` or `ftrace` dependency, zero livepatch kernel taint (`K`), and clean `modprobe -r` unload without rebooting when `sriov_numvfs` is `0`. Works on Linux 5.15+ (`x86_64` and `arm64`, including `CONFIG_LTO_CLANG`), requiring only `CONFIG_PCI_IOV=y`.
- **Per-card mechanism skipping:** `geforce-sriov` probes each GPU's real hardware capabilities and skips unneeded mechanisms automatically. For example, Ampere hosts requesting 16 or fewer VFs with ARI active need no `geforce_sriov.ko` module at all, and cards already carrying their target PCI ID omit `LD_PRELOAD` from `nvidia-vgpud`.
- **Zero-timer CPU-RM scheduler patch:** Uses the surgical 2-byte (`R580`) / 6-byte (`R620`) binary `scheduler` (`nopmudis`) edit in `nv-kernel.o_binary` by default — zero timers, zero sleeps, zero polling, zero extra BAR0 MMIO reads, and zero interference with RM recovery or `/dev/nvidiactl` across Ampere, Ada, and Blackwell (with `--openc-scheduler on` / `openc_scheduler=on` available as an explicit opt-in to the open-C `cprm-nostall-nvc.patch` handler).
- **Version-independent binary patching:** Pure-Go masked instruction-window matching locates every patch site without hardcoded offsets across any R580 or R620 minor version, enforcing unique matches, unconditional post-patch `.text` diff verification, and `Module.symvers` ABI checks.
- **Single Go CLI and KVM integration:** Interactive `geforce-sriov setup` wizard, `geforce-sriov status` and `check` diagnostics, `geforce-sriov vm attach` for Proxmox VE, libvirt, and plain QEMU, unselected-GPU coexistence, automatic laptop D3cold protection, and a combined `GSRIOV_TOOLS` guest-tools ISO builder for Linux and Windows VMs.
- **Automatic kernel-update rebuilds and clean uninstall:** Distro upgrade hooks (Debian, Proxmox VE, Fedora, Arch) plus a boot-time self-heal guard rebuild `nvidia.ko` automatically across host kernel updates, and `sudo geforce-sriov uninstall` restores stock NVIDIA files cleanly.

See [Getting started](getting-started.md), [Configuration and CLI](configuration.md), [Upgrades and uninstall](upgrade-uninstall.md), and [Technical reference](technical-reference.md).
