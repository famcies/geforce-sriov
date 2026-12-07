# Configuration and CLI

Reference for `/etc/geforce-sriov/config`, all `geforce-sriov` commands, `setup` flags, schedulers, FPS cap, and systemd units.

## Contents

- [CLI commands and exit codes](#cli-commands-and-exit-codes)
- [Setup flags](#setup-flags)
- [Configuration file](#configuration-file)
- [VF counts, types, and mixed sizes](#vf-counts-types-and-mixed-sizes)
- [VF Resizable BAR, live migration, and datacenter unlocks](#vf-resizable-bar-live-migration-and-datacenter-unlocks)
- [Schedulers and FPS cap](#schedulers-and-fps-cap)
- [Mechanisms per GPU](#mechanisms-per-gpu)
- [Systemd units and modprobe files](#systemd-units-and-modprobe-files)

## CLI commands and exit codes

All host, VM, rebuild, and patch operations live in one static Go binary: `geforce-sriov`. `make install` also creates the `gsriov` symlink (and `gs` when no existing `gs` binary such as Ghostscript is present).

### Main commands (`geforce-sriov --help`)

| Command | Root? | What it does |
|---|---|---|
| `geforce-sriov setup [opts]` | Yes | Interactive wizard or non-interactive host configuration and driver build |
| `geforce-sriov status [-v] [--windows-vm ID] [--gpu ADDR]` | Optional | Short host/GPU/VF status (`-v` adds patch rows, D194 mechanisms, full checks) |
| `geforce-sriov check [--gpu ADDR] [--daemon-ready]` | Optional | Read-only readiness check before starting VMs |
| `geforce-sriov activate [opts]` | Yes | Load PCI helper/driver, enable VFs, configure types, VF BAR1, FPS cap, scheduler, display |
| `geforce-sriov rebuild [--all \| --kernel REL] [--force] [--dry-run]` | Yes | Rebuild patched `nvidia.ko` for the running kernel, a named kernel, or all installed kernels with headers |
| `geforce-sriov vm <list\|check\|attach\|detach\|iso\|types>` | Varies | Manage VM VF attachments, vGPU types, and guest-tools ISOs ([VMs](vms.md)) |
| `geforce-sriov report [--out FILE] [--windows-vm ID]` | Recommended | Sanitized diagnostic block for bug and compatibility reports |
| `geforce-sriov devices [--supported]` | No | List installed NVIDIA GPUs (`--supported` prints the 217-GPU catalog and D193 ID ranges) |
| `geforce-sriov uninstall [--unload [--stop-display-manager]] [--dry-run]` | Yes | Restore stock driver/plugin and remove geforce-sriov |

### Advanced commands (`geforce-sriov --help-all`)

| Command | Root? | What it does |
|---|---|---|
| `geforce-sriov livepatch [--load-driver] [--dry-run]` | Yes | Load the `geforce_sriov` PCI bus-ops helper (`pci_bus_set_ops()`, no `CONFIG_LIVEPATCH`; with `--load-driver`, runs boot auto-rebuild guard first) |
| `geforce-sriov retype [VF_ADDR]` (alias: `capkeeper`) | Yes | Reset one idle VF or run the Proxmox FRL and VF-BAR1 `vgpu_params` capkeeper |
| `geforce-sriov patch <inspect\|apply\|revert\|ada\|p2p\|abi-check>` | No | Standalone ELF binary patcher and module ABI verifier ([Technical reference](technical-reference.md)) |
| `geforce-sriov version` (`--version`, `-V`) | No | Print installed version |

Global read-only inspection flags: `--sysfs-root PATH`, `--root-dir PATH`. Override config path with `GEFORCE_SRIOV_CONFIG=/path/to/config` (ignored by boot units).

### Exit codes

| Code | Meaning |
|---|---|
| `0` | Success / host ready |
| `1` | Failure or not ready (`check` / `status` warning or error) |
| `2` | Invalid command or CLI flag usage |
| `3` | Refused before changing anything (precondition failed, config error, non-TTY without `--yes`) |
| `4` | Busy (another `geforce-sriov` process holds `/run/geforce-sriov/lock`) |
| `5` | Activation lock set or cold power cycle required ([Recovery](recovery.md)) |

## Setup flags

Run `sudo geforce-sriov setup` again at any time to change settings, switch driver versions, or add/remove GPUs. Relative paths work for `--bundle` and `--nvkms-source`.

| Flag | Values | Purpose |
|---|---|---|
| `--bundle PATH` | `.zip` or folder | NVIDIA vGPU software download (auto-searched in `.`, `~`, `~/Downloads`) |
| `--nvkms-source PATH` | `.tar.gz` or folder | Local `open-gpu-kernel-modules` source (for `--host-display=console\|desktop`) |
| `--gpu ADDR` | `0000:bb:ss.0` (repeatable or comma-separated) | Select specific GPU(s) instead of all detected GPUs |
| `--vfs N\|ADDR=N` | `1..32` | VF count globally or per GPU (up to 32 on Blackwell and ARI-unlocked Ada/Ampere; 16 native on ARI-unlocked Ampere; 4 in legacy non-ARI mode) |
| `--type ID\|ADDR=ID\|default` | Type ID or `default` | vGPU type globally or per GPU (`ADDR=default` restores auto choice) |
| `--vf-types ADDR=ID,ID,...` | Comma-separated IDs or `ADDR=default` | Mixed vGPU type IDs per VF on one GPU |
| `--scheduler P\|ADDR=P\|default` | `best-effort`, `equal-share`, `fixed-share` | Scheduler globally or per GPU (`ADDR=default` follows global setting) |
| `--fps-cap M\|ADDR=M` | `default` or `off` | Frame-rate cap under `best-effort` (bare `default\|off` applies to all selected GPUs) |
| `--host-display MODE` | `off` (default), `console`, or `desktop` | `off` = headless; `console` = TTY/KMS on boot GPU; `desktop` = console + host X11/Wayland/Vulkan libs |
| `--host-cuda on\|off` | `on` or `off` (default) | Build `nvidia-uvm` and install host CUDA/NVENC/NVDEC libraries (orthogonal to `--host-display`) |
| `--ari on\|off` | `on` (default) or `off` | PCIe ARI 8-bit function routing for >4 VFs on Ada and Ampere (`off` forces legacy 4-VF mode) |
| `--vf-bar1 MODE\|ADDR=MODE` | `auto` (default), `off`, or `64m..32g` | Zero-patch VF Resizable BAR aperture globally or per GPU (`ADDR=default` clears per-card override) |
| `--live-migration on\|off` | `on` (default) or `off` | vGPU live migration and checkpoint/resume (`off` sets `RmEnableKvmVgpuMigration=0`) |
| `--p2p off\|on\|cross` | `on` (default on R620+), `cross`, or `off` | Host Type 2 BAR1 peer-to-peer on R620+ (`on` = same-gen, degrades to `off` on R580; `cross` = cross-gen + host `libcuda` patch with backup) |
| `--dc-unlocks on\|off` | `on` (default) or `off` | Bare-metal datacenter and workstation unlocks (GPUDirect RDMA/GDS/GDRCopy plus optional `nvidia-peermem.ko` when IB/RDMA headers are present, unlimited NVENC, NVML `-ac`, Quadro brand, bare-metal host Workstation OpenGL caps, Blackwell outbound atomics, and Blackwell PCIe completion timeout widening) |
| `--tensor-fp32 on\|off` | `on` (default) or `off` | Pre-driver 2x FP32-accumulate Tensor Core unlock on Ampere (`GA10x`) and Ada (`AD10x`), surviving PF FLR across host and all vGPU VMs with zero RM edits (no effect on Blackwell) |
| `--mig on\|off` | `on` (default on R620+ Blackwell) or `off` | Blackwell Universal MIG (`GB202..GB207`, R620+ only; zero MIG rows on R580 or Ampere/Ada) |
| `--guest-tools on\|off` | `on` (default) or `off` | Build and install the combined guest-tools ISO |
| `--storage NAME` | Proxmox storage ID (default `local`) | Target Proxmox ISO storage for guest-tools ISO |
| `--download on\|off` | `on` (default) or `off` | Allow downloading matching `open-gpu-kernel-modules` tarball over HTTPS |
| `--mechanisms ADDR=MECHS` | `livepatch,identity,vfcount` or `none` | Force D194 per-card mechanisms even when hardware skips them |
| `-y`, `--yes` | flag | Run non-interactively (required when stdin is not a terminal) |
| `--dry-run` | flag | Print the plan without changing the host |
| `--accept-nvidia-license` | flag | Accept NVIDIA's driver license non-interactively |
| `--skip-driver` | flag | Update config, units, and activation without rebuilding the host driver |
| `--stop-display-manager` | flag | Stop `display-manager.service` during driver install/activation |
| `--force` | flag | Allow non-admitted future driver majors or override non-fatal checks |

## Configuration file

`/etc/geforce-sriov/config` uses strict `key=value` lines (no spaces, no tabs, no duplicate keys, `#` comments only at column 0, max 64 KiB) as required by the C identity hook. The Go CLI normalizes whitespace on write and warns on unknown keys.

| Key | Default | Values & meaning |
|---|---|---|
| `bdfs` | *(required)* | Comma-separated PF addresses (`0000:01:00.0,0000:02:00.0`, max 32) |
| `vfs` / `vfs.<BDF>` | `4` (or max that fits VRAM) | VF count `1..32` globally or per GPU (`vfs.<BDF>` wins) |
| `type` / `type.<BDF>` | auto (largest Q type fitting all VFs) | vGPU type ID globally or per GPU |
| `vf_types.<BDF>` | *(unset)* | Per-VF mixed type IDs, e.g. `vf_types.0000:01:00.0=1519,1519,1521,1521` |
| `scheduler` / `scheduler.<BDF>` | `best-effort` | `best-effort`, `equal-share`, or `fixed-share` |
| `frame_rate_cap` / `frame_rate_cap.<BDF>` | `default` | `default` (60 FPS Q/A, 45 FPS B) or `off` (best-effort only) |
| `host_display` | `off` | `off` (headless), `console` (boot GPU TTY/KMS), or `desktop` (console + X11/Wayland/Vulkan libs) |
| `host_cuda` | `off` | `on` or `off` (builds `nvidia-uvm`, installs CUDA/NVENC/NVDEC; works with any `host_display` mode) |
| `ari` | `on` | `on` or `off` (PCIe ARI 8-bit function routing for >4 VFs on Ada/Ampere; native on Blackwell) |
| `vf_bar1` / `vf_bar1.<BDF>` | `auto` | `auto` (sizes VF BAR1 up to root-port budget and sets `override_bar1_size=1`), `off` (stock 256M), or power-of-two `64m..32g` |
| `live_migration` | `on` | `on` or `off` (vGPU live migration; `off` writes `RmEnableKvmVgpuMigration=0`) |
| `p2p` | `on` | `on` (same-gen Type 2 BAR1 P2P on R620+; degrades to `off` on R580), `cross` (cross-gen BAR1 P2P + host `libcuda` patch on R620+), or `off` |
| `dc_unlocks` | `on` | `on` or `off` (datacenter and workstation RM unlocks: RDMA/GDS/GDRCopy + optional `nvidia-peermem.ko`, unlimited NVENC, NVML `-ac`, Quadro brand, bare-metal Workstation OpenGL caps, Blackwell atomics, and Blackwell PCIe completion timeout widening) |
| `tensor_fp32` | `on` | `on` or `off` (Ampere `GA10x` / Ada `AD10x` pre-driver 2x FP32-accumulate Tensor Core unlock via `0x0082381c`/`0x00823820`; survives PF FLR across host and all vGPU VMs; no effect on Blackwell) |
| `mig` | `on` | `on` or `off` (Blackwell `GB202..GB207` Universal MIG on R620+; zero MIG rows on R580 or Ampere/Ada) |
| `openc_scheduler` | `off` | `off` (default zero-timer binary `scheduler` / `nopmudis` patch in `nv-kernel.o_binary`) or `on` (opt-in open-C `cprm-nostall-nvc.patch` handler via `--openc-scheduler on`) |
| `msix` | `on` | `on` or `off` (Ampere/Ada hidden MSI-X reveal; no effect on Blackwell) |
| `force.<BDF>` | *(unset)* | Comma-separated D194 overrides: `livepatch`, `identity`, `vfcount` |
| `guest_tools` | `on` | `on` or `off` (install/auto-mount guest-tools ISO) |
| `guest_tools_storage` | `local` | Proxmox ISO storage name |
| `sriov_manage` | `/usr/lib/nvidia/sriov-manage` | Path to NVIDIA's SR-IOV enable helper |

> [!NOTE]
> Laptop D3cold protection is applied automatically by `activate` for listed laptops without requiring a config flag (`d3cold=off` can still force it for unlisted laptops).

## VF counts, types, and mixed sizes

### VF count limits

Each GPU's usable VF count is the minimum of:

1. **Architecture limit:** Up to 32 VFs on Blackwell (native ARI), up to 32 RM VFs on Ada with ARI enabled, and up to 16 native VFs on Ampere with ARI enabled (up to 32 with `geforce_sriov.ko`). With `--ari off` (or if Ada/Ampere booter firmware is unavailable), Ampere and Ada fall back to 4 VFs (functions `4..7`).
2. **VRAM limit:** Never more VFs than the card's VRAM can hold of its smallest offered vGPU type (or its configured type), so all VFs can run simultaneously.
3. **PCIe topology and BAR window:** Free bus functions behind the root port and available MMIO window above the card. `geforce-sriov status` reports which limit applies.

> [!NOTE]
> Changing `vfs` takes effect on the next reboot. On Blackwell, and on ARI-unlocked Ada and Ampere cards using `vf-count-cfg`, changing the VF count updates `geforce_sriov.ko` parameters without rebuilding `nvidia.ko`. Ampere hosts requesting 16 or fewer VFs with ARI active need no `geforce_sriov.ko` helper module at all.

### Scaled vGPU type table

NVIDIA's stock `vgpuConfig.xml` assumes 48 GB (RTX A6000 / RTX 6000 Ada) or 96 GB (RTX PRO 6000 Blackwell) cards. `geforce-sriov` generates a VRAM-scaled copy at `/var/lib/geforce-sriov/vgpuConfig.xml` that drops profiles larger than your card's VRAM, adds odd-VRAM 1:1 anchors (`10G`, `20G`, `32G`, `48G`, `64G`, `96G`), scales non-MIG instance counts to fit, and emits scaled Blackwell Universal MIG (`+gfx`) profiles with `maxInstancePerGI=1` anchors per GI tier so `creatable_vgpu_types` populates cleanly when `-mig 1` is active. Run `geforce-sriov vm types` to see the exact list for your GPUs.

### Mixed sizes

Assign different vGPU profiles to individual VFs on one card across Ampere, Ada, and Blackwell, including odd-VRAM cards (`10G`, `20G`, `32G`, `48G`, `64G`, `96G`):

```sh
sudo geforce-sriov setup --vf-types 0000:01:00.0=1519,1519,1521,1521
```

`activate` solves heterogeneous placement slots automatically, assigns profiles in descending profile-size order, and switches NVIDIA's `-shm 0` / `-shm 1` heterogeneous mode safely only while zero VFs hold a type. Clear mixed sizes with `--vf-types <BDF>=default`.

Mixed-size mode is refused when combined with any of the following:
- `host_cuda=on` (host CUDA allocates CHID 0 and collides with mixed-size placement 0).
- `host_display=console` or `desktop` on the same boot GPU (same CHID 0 collision; on a multi-GPU host, another VM-only GPU can still use `vf_types`).
- `scheduler=fixed-share` (NVIDIA R580 and R620 forbid `fixed-share` in heterogeneous mode; use `best-effort` or `equal-share`).

## VF Resizable BAR, live migration, and datacenter unlocks

Workstation and datacenter features default ON in `0.6.0` with opt-out flags, while consumer host features (`--host-display`, `--host-cuda`) default OFF:

- **Zero-patch VF Resizable BAR (`--vf-bar1 auto|off|<size>`) and two-tier host PF BAR1 resize:** VF BAR1 defaults to `auto`, sizing each VF from `64 MiB` to `16 GiB` on Blackwell (PCIe extended capability `0x0024`) and `64 MiB` to `32 GiB` on Ada and Ampere, writing `override_bar1_size=1` to each VF's `vgpu_params` (persisted across VM stop/start by `geforce-sriov-retype.path`). Set `--vf-bar1 off` to keep NVIDIA's stock 256 MiB VF BAR1. For 16 GiB+ VF BAR1 or multi-vGPU VMs, see the OVMF `X-PciMmio64Mb` note in [VMs and guests](vms.md#vf-resizable-bar). For host PF BAR1, `activate` runs a runtime-derived two-tier resize before `nvidia.ko` binds (strict no-op when BAR1 already covers live VRAM; Tier 1 native `resource1_resize`; Tier 2 `S1`-`S6`-gated `0x610` on Ampere and Ada for early 256 MiB vBIOS or VRAM-modded cards, with multi-hop 64-bit prefetchable bridge-window verification).
- **vGPU live migration (`--live-migration on|off`):** Defaults to `on` across Ampere, Ada, and Blackwell with native hardware VAB pre-copy. Opt out with `--live-migration off` (writes `RmEnableKvmVgpuMigration=0`). See [Live migration and checkpointing](vms.md#live-migration-and-checkpointing).
- **Datacenter and workstation unlocks (`--dc-unlocks on|off`):** Defaults to `on`, enabling GPUDirect RDMA/GDS/GDRCopy (with automatic standalone `nvidia-peermem.ko` build when source and InfiniBand/RDMA headers are present), unlimited concurrent NVENC sessions (>8), NVML applications clocks (`-ac`), Quadro brand capability, bare-metal host Workstation OpenGL caps (`dc-gr-ws-caps`, `MAXCLIPS=8`), Blackwell PCIe outbound atomics (`dc-bw-atomics`), and Blackwell PCIe completion timeout widening (`dc-bw-cto`, `260-900 ms` on `580.178+` and `R620+`). Opt out with `--dc-unlocks off`. See [Datacenter features and unlocks](host.md#datacenter-features-and-unlocks).
- **2x FP32-accumulate Tensor Core unlock (`--tensor-fp32 on|off`):** Defaults to `on` on Ampere (`GA10x`) and Ada (`AD10x`), unlocking full-rate FP32-accumulate Tensor Core throughput before `nvidia.ko` loads. The register writes survive PF FLR and apply to both the host and every vGPU VM with zero RM edits. Opt out with `--tensor-fp32 off` (`tensor_fp32=off`). No effect on Blackwell.
- **Host BAR1 P2P (`--p2p on|cross|off`):** Defaults to `on` on R620+ (automatically degrades to `off` on R580). Opt out with `--p2p off`. See [Host GPU-to-GPU P2P](host.md#host-gpu-to-gpu-p2p).
- **Blackwell Universal MIG (`--mig on|off`):** Defaults to `on` on R620+ hosts with a selected Blackwell GPU (`GB202..GB207`), applying 183 bytes across 10 rows (`M1`-`M4`, `M5v2`, `M6` `mig-swizzid-skip`, `M7` `mig-smc-devid`, `M8` `mig-gi-create`/`mig-gi-delete`, and `M9` `mig-vf-gi-fallback`) for resetless `-mig 1`/`-mig 0` toggling, CPU-RM MIG vGPU VF creation, and stock unmodified guest MIG GI/CI resolution alongside VRAM-scaled Universal MIG profiles in `vgpuConfig.xml`. Opt out with `--mig off` (`mig=off`); skipped on R580. Ampere and Ada are single-GR architectures and receive zero MIG patches; use CUDA MPS or CUDA Green Contexts for compute partitioning on those GPUs.

## Schedulers and FPS cap

| Scheduler | How GPU time is shared | FPS cap | Host display / CUDA allowed? |
|---|---|---|---|
| `best-effort` (default) | Idle time goes to busy VMs; one VM can use 100% | `default` (60 FPS Q/A, 45 FPS B) or `off` | Yes |
| `equal-share` | Equal time slice across running VMs | Always off | No (VMs only) |
| `fixed-share` | Fixed slice based on vGPU profile size | Always off | No (VMs only) |

Examples:

```sh
# Remove the 60 FPS cap on all selected best-effort GPUs
sudo geforce-sriov setup --fps-cap=off

# Remove the cap on one GPU only
sudo geforce-sriov setup --fps-cap=0000:01:00.0=off

# Use equal-share on a VM-only second GPU
sudo geforce-sriov setup --scheduler 0000:02:00.0=equal-share
```

Non-default schedulers are written via NVIDIA's `RmPVMRL` registry key in `/etc/modprobe.d/geforce-sriov-registry.conf`. Host display and host CUDA require `best-effort` on that GPU.

## Mechanisms per GPU

`geforce-sriov` probes each GPU's real hardware capabilities and skips mechanisms a card does not need (D194):

| Mechanism | Automatically applied when | Skipped when |
|---|---|---|
| `livepatch` | Legacy non-ARI Ampere/Ada card hides SR-IOV/ARI/MSI-X from standard PCI chain | Card exposes SR-IOV in its standard PCI capability chain (Blackwell, Pro cards, or ARI-unlocked Ampere/Ada) |
| `identity` | Card's PCI device ID differs from its generation's vGPU target | Card already has its generation's vGPU target PCI ID |
| `vfcount` | Standard-chain SR-IOV card (Blackwell, ARI-unlocked Ada, or ARI-unlocked Ampere >16 VFs) reports fewer `TotalVFs` than requested | Hardware `TotalVFs` already meets or exceeds requested VF count (for example Ampere `<= 16` VFs with ARI active) |

Run `geforce-sriov status --verbose` to see each mechanism (`active`, `not needed`, or `active - forced by force.<BDF>=<mech>`) per GPU. Override with `--mechanisms <BDF>=livepatch,identity,vfcount` (or `force.<BDF>=...` in config).

## Systemd units and modprobe files

| Unit / file | Role |
|---|---|
| `geforce-sriov-livepatch.service` | Runs `geforce-sriov livepatch` early at boot before udev (loads `geforce_sriov.ko` via `pci_bus_set_ops()` only when a selected card needs it) |
| `geforce-sriov-activate.service` | Boot phase 1 (`--before-daemons`): ARI/VF-BAR1 pre-load setup, PCI rescan, boot self-heal rebuild guard, `modprobe nvidia`, VFs enabled, scaled `vgpuConfig.xml` written |
| `geforce-sriov-activate-finish.service` | Boot phase 2 (`--after-daemons`): VF power gate, mixed-size `-shm`/placement, sysfs types, `vgpu_params` (FRL + `override_bar1_size=1`), scheduler, host display/UVM |
| `geforce-sriov-retype.path` & `.service` | Proxmox capkeeper: restores VF type and configured `vgpu_params` (`frame_rate_limiter=0`, `override_bar1_size=1`) when a VM stops |
| `nvidia-vgpud.service.d/geforce-sriov.conf` | Sets the skip guard, `ExecStartPre=geforce-sriov check --daemon-ready`, type-table env, and `LD_PRELOAD=/usr/local/lib/geforce-sriov/libgeforce_sriov.so` (omitted when no card needs identity rewriting) |
| `pve-guests.service.d/` & `libvirt-guests.service.d/` | Orders VM autostart after activation finishes (never blocks boot on failure) |
| `/etc/modprobe.d/geforce-sriov-*.conf` | Sets `NVreg_EnableGpuFirmware=0` (CPU-RM), `NVreg_EnableResizableBar=1` when `dc_unlocks=on` or multi-GPU P2P is active, `NVreg_RestrictProfilingToAdminUsers=0` when `host_cuda=on` or `dc_unlocks=on`, `uvm_disable_hmm=1` when `nvidia_uvm` is active, blocks early udev auto-load of `nvidia`, sets `Rm4598628=0xbf5ae9c6`, sets `RMPcieP2PType=1;RMForceStaticBar1=1` (and per-device static-BAR1 reservation when BAR1 <= VRAM) on multi-GPU R620+ P2P hosts, sets `RmEnableKvmVgpuMigration=0` when `live_migration=off`, and sets `RmPVMRL` (schedulers) |
