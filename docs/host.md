# Host options

Use the same GPU on your Linux host for a console, graphical desktop, or CUDA/NVENC while VMs run on its VFs. NVIDIA does not officially support host display or host CUDA on a vGPU card; both are optional and off by default.

## Contents

- [Host display modes](#host-display-modes)
- [Host CUDA and NVENC](#host-cuda-and-nvenc)
- [Host CUDA in a container](#host-cuda-in-a-container)
- [Datacenter features and unlocks](#datacenter-features-and-unlocks)
- [Host GPU-to-GPU P2P](#host-gpu-to-gpu-p2p)
- [Unselected NVIDIA GPUs](#unselected-nvidia-gpus)

## Host display modes

One 3-state setting controls host monitor output on the boot display GPU (`boot_vga=1`): `--host-display=off|console|desktop` (config key `host_display`). Other selected GPUs always serve VMs only because NVIDIA's display module hangs when attached to a non-boot vGPU card.

| Mode | What runs on the boot display GPU | Extra inputs needed |
|---|---|---|
| `off` (default) | Headless. `setup` warns when the boot GPU is selected, and `activate` writes a pre-handoff notice to `/dev/tty0` before the local monitor blanks or freezes on startup text. Reach the host over SSH or the Proxmox VE web UI. | None |
| `console` | Linux text console / TTY via `nvidia-modeset` and `nvidia-drm` (KMS). No host X11/Wayland libs. | Linux guest `.run` (from your vGPU zip) + matching `open-gpu-kernel-modules` source (auto-downloaded or `--nvkms-source`) |
| `desktop` | Console + NVIDIA Xorg, Wayland (EGL/Wayland2/GBM), GLX, and Vulkan (ICD + implicit layers) host libraries on the boot GPU. | Same as `console` |

```sh
# Keep Linux console on the boot GPU
sudo geforce-sriov setup --host-display=console

# Full X11 / Wayland desktop on the boot GPU
sudo geforce-sriov setup --host-display=desktop

# Switch back to headless
sudo geforce-sriov setup --host-display=off
```

### Important rules for host display

- **Power cycle on console toggle:** Switching between `off` and `console`/`desktop` on a selected boot display GPU rebuilds NVIDIA's modules. Power the machine fully **off and on** afterwards (not just a reboot). Switching between `console` and `desktop` only adds or removes user-space libraries and needs no reboot (just restart `display-manager`).
- **DRM framebuffer mode:** `console` loads `nvidia_drm` with `modeset=1 fbdev=1` to keep the kernel text TTY active, while `desktop` loads `nvidia_drm` with `modeset=1 fbdev=0` to avoid `fbcon`/`nvkms` VT-switch hangs (text VTs remain blank when the display manager is stopped, while Xorg and Wayland remain fully GPU-accelerated).
- **Scheduler constraint:** Host display only runs under the `best-effort` scheduler (NVIDIA's default). `equal-share` and `fixed-share` starve the host display server and are refused on the boot display GPU.
- **VRAM usage:** A host desktop consumes several hundred MiB of VRAM. If a VM with a large vGPU profile fails to start with `Failed to alloc guest FB memory`, stop the desktop (`sudo systemctl stop display-manager`), start the VM, then restart the desktop, or pick a smaller profile.
- **Dynamic VRAM placement:** Every patched `nvidia.ko` includes the `ada-placement` patch by default so Ada and Blackwell VMs allocate from contiguous free VRAM instead of colliding with host display or host CUDA reservations ([Ada support](ada.md#vm-video-memory)).
- **Existing files:** Any distro package file in the path of NVIDIA's host libraries is diverted via `dpkg-divert` (or backed up to `/var/lib/geforce-sriov/backup/`) and restored when you turn the feature off or uninstall.
- **Display manager during activation:** If a graphical session holds the GPU, `setup` and `activate` prompt to stop it (or pass `--stop-display-manager`).

## Host CUDA and NVENC

`host_cuda` is independent of `host_display` and works on headless (`off`), `console`, and `desktop` hosts alike:

```sh
sudo geforce-sriov setup --host-cuda=on
```

What `--host-cuda=on` installs (from the Linux guest `.run` inside your vGPU zip):

- Builds and loads `nvidia-uvm.ko` (with `uvm_disable_hmm=1` and `NVreg_RestrictProfilingToAdminUsers=0` configured automatically so non-root profiling tools can access GPU performance counters).
- Installs CUDA (`libcuda`), NVENC (`libnvidia-encode`), NVDEC (`libnvcuvid`), OptiX (`libnvoptix`, `libnvidia-rtcore`, `nvoptix.bin`), OpenCL (`libnvidia-opencl`), and the CUDA utilities `nvidia-cuda-mps-control`, `nvidia-cuda-mps-server`, and `nvidia-persistenced` (left stopped).
- Supports H.264 and HEVC encode/decode on Ada and Blackwell, plus AV1 encode/decode on Blackwell.
- Applies the `client_accept` source patch so the vGPU host kernel module accepts the matching Linux companion user-space libraries.

Notes:
- Host CUDA runs on GPUs using `best-effort`. GPUs set to `equal-share` or `fixed-share` serve VMs only.
- On NVIDIA's vGPU host driver, `nvidia-smi` lists vGPU VM processes (not host CUDA PIDs), though host allocations still appear in `memory.used`.
- Turn off anytime with `sudo geforce-sriov setup --host-cuda=off` (rebuilds without `nvidia-uvm` and restores diverted files).

## Host CUDA in a container

LXC/Docker containers on the host can use host CUDA and NVENC by passing through the GPU device nodes and installing matching user-space libraries (`--no-kernel-modules`):

1. Find your card's minor number: `grep 'Device Minor' /proc/driver/nvidia/gpus/<BDF>/information`.
2. Pass the device nodes into the container:
   - Always: `/dev/nvidia<N>`, `/dev/nvidiactl`, `/dev/nvidia-uvm`, `/dev/nvidia-uvm-tools`
   - For NVENC/NVDEC (when using minor != 0): also `/dev/nvidia0`
   - For host graphics (`host_display=console|desktop` only): `/dev/nvidia-modeset`
3. Install the matching Linux companion `.run` (kept in `/var/lib/geforce-sriov/inputs/`) inside the container with `--no-kernel-modules`.

Example for a privileged Proxmox VE container (CT 200) on GPU minor `1` (R620 `620.73.04`):

```sh
pct set 200 \
  --dev0 /dev/nvidia1,mode=0666 \
  --dev1 /dev/nvidiactl,mode=0666 \
  --dev2 /dev/nvidia-uvm,mode=0666 \
  --dev3 /dev/nvidia-uvm-tools,mode=0666
pct push 200 NVIDIA-Linux-x86_64-620.73.04-grid.run /root/nvidia.run
pct exec 200 -- sh /root/nvidia.run --no-kernel-modules --silent
```

## Datacenter features and unlocks

Several datacenter and workstation capabilities work on the host with zero extra patches, and `geforce-sriov` enables a small set of surgical datacenter unlocks by default (`--dc-unlocks on`, opt out with `--dc-unlocks off`).

### Zero-patch features (always available)

- **Blackwell GPM v3:** All 15/15 NVML GPU Performance Monitoring metrics on Blackwell.
- **Management and scheduling tools:** CUDA compute modes (`nvidia-smi -c`), locked graphics and memory clocks (`-lgc` / `-lmc`), persistence mode (`-pm`), process accounting (`-am`), CUDA MPS, CUDA Green Contexts, and Windows C-series TCC/MCDM mode in guests.

### Surgical unlocks (`--dc-unlocks on`, default)

| Capability | Details |
|---|---|
| **GPUDirect RDMA, GDS, and GDRCopy** | Enables bare-metal peer memory access for RDMA NICs, GPUDirect Storage, and GDRCopy. When `nvidia-peermem` source and Linux InfiniBand/RDMA peer-memory headers (`include/rdma/peer_mem.h` or `ib_peer_mem.h` under `KDIR` or `/usr/src/ofa_kernel`) are present, `geforce-sriov` automatically builds and installs open-source `nvidia-peermem.ko` linked against `nvidia.ko`'s `Module.symvers` (skipped cleanly on standard hosts without IB/RDMA headers). |
| **Unlimited concurrent NVENC sessions** | Removes NVIDIA's 8-session consumer NVENC cap. |
| **NVML applications clocks** | Unlocks `nvidia-smi -ac` / NVML applications clocks queries and control. |
| **Quadro brand and bare-metal Workstation OpenGL caps** | Exposes Quadro brand capability (`dc-brand-quadro`) and unlocks bare-metal host `OBJGR` Workstation OpenGL `MAXCLIPS=8` and workstation GR cap preservation (`dc-gr-ws-caps`, across all admitted R580 and R620+ builds). |
| **Blackwell PCIe outbound atomics and CTO widening** | Enables Blackwell PCIe outbound atomic operations (`dc-bw-atomics`) and widens PCIe completion timeout to `260-900 ms` (`dc-bw-cto`, auto-applied on `580.178+` and mandatory on `R620+`). |

> [!NOTE]
> **Kernel GPL symbol rules (`dma-buf` and GDS `nvidia-fs.ko`):** Linux exports `dma_buf_export` as `EXPORT_SYMBOL_GPL` only, so `dma-buf` (`attr 124`) requires NVIDIA's `Dual MIT/GPL` open kernel modules on all kernels. Starting with Linux 6.6, the kernel also blocks `nvidia-fs.ko` (GPUDirect Storage, installed separately via NVIDIA's CUDA `nvidia-gds` package) from loading against proprietary `nvidia.ko`. On closed `nvidia.ko`, GPUDirect RDMA (`nvidia-peermem.ko`) and GDRCopy work across kernels, while kernel-mode GDS (`nvidia-fs.ko`) requires either a Linux kernel older than 6.6 or an open kernel module.

To disable all surgical datacenter unlocks and return to stock behavior:

```sh
sudo geforce-sriov setup --dc-unlocks off
```

### Blackwell Universal MIG (`--mig`)

`--mig on` (default on R620+ Blackwell hosts; opt out with `--mig off`) enables Universal MIG on **Blackwell (`GB202..GB207`) only** using 256 bytes across 11 rows (`mig-gpu-prop`, `mig-validate`, `mig-skyline`, `mig-gb206-table`, `mig-ugpu-mask`, `mig-swizzid-skip`, `mig-smc-devid`, `mig-gi-create`, `mig-gi-delete`, `mig-vf-gi-fallback`, and `mig-rollback-status`), supporting resetless `nvidia-smi -mig 1`/`-mig 0` toggling, `+gfx` GPU Instances, MIG vGPU VF attachment, and VRAM-scaled Universal MIG profiles in `vgpuConfig.xml`. On a GPU that also drives `--host-display`, release the display manager, `vtcon` framebuffer console, and `nvidia_drm`/`nvidia_modeset` before enabling MIG ([Enabling MIG on a GPU also serving host display](blackwell.md#enabling-mig-on-a-gpu-also-serving-host-display)). Zero MIG rows are applied on R580 hosts or Ampere/Ada-only hosts. Ampere and Ada are single-GR architectures; use CUDA MPS or CUDA Green Contexts to partition compute on Ampere and Ada GPUs.

## Host GPU-to-GPU P2P

Host Type 2 BAR1 peer-to-peer (P2P) lets multi-GPU hosts transfer data directly between GPUs over PCIe BAR1 without host-memory bounce copies. It defaults to **`on` on R620 (`620.x`+)** and degrades automatically to `off` on R580 (`580.x`).

| Mode | Flag / config | What it enables |
|---|---|---|
| `on` (default on R620+) | `--p2p on` (`p2p=on`) | Same-generation Type 2 BAR1 P2P kernel rows (`E1`-`E6`, `E8`-`E10`, including `p2p-sriov-gfid`) and `RMPcieP2PType=1;RMForceStaticBar1=1`. Requires zero `libcuda` changes. Degrades to `off` on R580. |
| `cross` | `--p2p cross` (`p2p=cross`) | Adds cross-generation kernel rows (`p2p-cross-gen`, `E7a`/`E7b`) plus a pattern-located 1-byte host `libcuda.so` silicon-class patch with automatic backup and verified SHA-256 revert (R620+ only). |
| `off` | `--p2p off` (`p2p=off`) | Stock behavior: zero P2P kernel patches, zero P2P modprobe keys, stock `libcuda.so`. |

```sh
# Use cross-generation host BAR1 P2P (for example Ada + Blackwell on R620+)
sudo geforce-sriov setup --p2p cross --host-cuda on

# Opt out of P2P and restore any patched host libcuda.so from backup
sudo geforce-sriov setup --p2p off
```

### P2P prerequisites

- **At least two GPUs selected:** Single-GPU hosts do not need P2P (`setup` and `check` warn if fewer than 2 GPUs are configured).
- **Resizable BAR (ReBAR) and Above 4G Decoding enabled in BIOS:** Every participating GPU needs a BAR1 aperture of at least 1 GiB (full VRAM BAR1). When `dc_unlocks=on` or multi-GPU P2P is active, `geforce-sriov` emits `NVreg_EnableResizableBar=1` in `/etc/modprobe.d/geforce-sriov-nvidia.conf` and runs its integrated runtime-derived two-tier host PF BAR1 resize before `nvidia.ko` binds (a strict no-op whenever PF BAR1 already covers live VRAM; Tier 1 native `resource1_resize` for ReBAR-capable cards left at 256 MiB by firmware; Tier 2 `S1`-`S6`-gated `0x610` override on Ampere and Ada for early 256 MiB vBIOS or VRAM-modded cards after checking multi-hop 64-bit prefetchable bridge-window headroom). On cards where physical BAR1 equals total VRAM (for example 16 GiB BAR1 on a 16 GiB RTX 5060 Ti), `geforce-sriov` automatically adds a per-device `RMForceStaticBar1=1;RMIncreaseRsvdMemorySizeMB=<MB>;RMPcieP2PType=1` clause in `/etc/modprobe.d/geforce-sriov-registry.conf` (merged with any per-device `RmPVMRL` scheduler setting).
- **PCIe ACS (optional):** Type-2 BAR1 P2P works with stock BIOS ACS enabled via the root complex. Disabling ACS in BIOS (or clearing ACS redirect bits on an upstream switch or root port) is optional and only needed for direct switch or peer routing without traversing the root complex.
- **Never set `ForceP2P=0x211`:** `p2p-status-clean` initializes `p2pOverride` to `0xffffffff` so RM computes P2P status accurately without `ForceP2P`.
- **Safe `libcuda` backup and revert (`--p2p cross`):** Before modifying host `libcuda.so.*`, `geforce-sriov` saves an exact backup and SHA-256 metadata in `/var/lib/geforce-sriov/libcuda-p2p-backup`. Switching back to `--p2p off`/`--p2p on` or running `geforce-sriov uninstall` restores the exact original stock file and verifies its SHA-256.

## Unselected NVIDIA GPUs

`geforce-sriov-activate` loads `nvidia` after udev settles. Any NVIDIA GPU not listed in `bdfs` is left untouched by SR-IOV activation:

- **Keep an unselected GPU for full PCIe passthrough:** bind it to `vfio-pci` via a per-BDF udev `driver_override` rule (preferred when two cards share a PCI ID) or `vfio-pci.ids=` (only if no selected GPU shares that ID).
- **Incompatible unselected GPU:** if `nvidia` binds an older/unsupported NVIDIA card outside the device table and `RmInitAdapter` fails, `activate` unbinds it and sets `driver_override=geforce-sriov-released` until next reboot so it does not spam the kernel log. Undo manually with:
  ```sh
  echo > /sys/bus/pci/devices/<BDF>/driver_override
  echo <BDF> > /sys/bus/pci/drivers_probe
  ```
- Never list `nvidia` in `/etc/modules`, `/etc/modules-load.d/`, or the initramfs; it must load after `geforce_sriov.ko`.
