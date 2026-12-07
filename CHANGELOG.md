# Changelog

## [0.6.3] - 2026-12-07

Fixes CPU-RM guest slowdowns under concurrent host desktop and Looking Glass loads, hardens desktop Linux, Clang/LLD, and CachyOS host support, brings libvirt KVM to full parity with Proxmox VE, and improves `report` and guest tools; existing `0.6.x` hosts upgrade in place (`sudo make install && sudo geforce-sriov setup`).

### Highlights

- **Zero-timer CPU-RM scheduler default (Issue #12, thanks to @RibShark):** Switches the default CPU-RM scheduler to the zero-timer binary patch (`openc_scheduler=off`), eliminating guest stalls under concurrent host desktop, Looking Glass, and NVML workloads across Ampere, Ada, and Blackwell. An improved deadlock-free open-C scheduler remains available via `--openc-scheduler on`.
- **Full libvirt and Linux KVM parity:** Persists libvirt VF vGPU types in domain metadata with boot-time auto-typing and a managed QEMU `prepare` hook (`vm prepare-libvirt`), and brings libvirt `vm attach`, `detach`, `iso`, and `check` to full Proxmox VE parity.
- **Desktop Linux, Clang/LLD, and CachyOS host fixes (Issue #13, thanks to @Henri-J-Norden):** Guards idle SR-IOV VFs against runtime-PM, suspend, and shutdown crashes across R580 and R620, enables VFs natively via `pci-pf-stub` without unbinding `.1` HDMI audio, and auto-detects `CONFIG_CC_IS_CLANG` and `CONFIG_LD_IS_LLD` (`LLVM=1 CC=clang LD=ld.lld`) across driver builds and kernel upgrade hooks.
- **Host desktop `nvidia_drm` `fbdev=0` (PR #10, thanks to @GustavoBorges13):** Loads `nvidia_drm` with `fbdev=0` under `host_display=desktop` while keeping `fbdev=1` for `host_display=console`, fixing SDDM, Xorg, and VT-switch hangs on desktop hosts.
- **Hardened `report` and unified guest agent:** Shares one guest agent across Proxmox VE and libvirt (`--windows-vm` works on both), and adds permission-gated guest diagnostics (`--probe-guests` / `--no-guest-probe`), live module parameters, and cleaner anonymized VM summaries to `geforce-sriov report`.

### Fixes and polish

- **Windows and Linux guest-tools reliability:** Removes fragile DISM checks and fixes the exit `3010` pending-reboot race so Blackwell Windows HAGS settings apply cleanly on fresh and upgraded VMs; on Linux guests, auto-installs `linux-modules-extra` on Ubuntu cloud kernels (Issue #9), guards optional Arch `[multilib]` and openSUSE `dkms` packages, and rebuilds all kernels with `dracut --regenerate-all --force`.
- **VFIO migration state and Looking Glass B7 note:** Fixes `nvidia-vgpu-vfio` Migration v2 device-state queries across R580 and R620; for Windows VMs using Looking Glass B7 `D12` with live migration enabled, set `[d12] indirectCopy=yes` or `capture=DXGI`.
- **CachyOS, Arch, and Limine polish:** Prefers `limine-mkinitcpio` during `uninstall`, adds Arch and CachyOS kernel header hints, orders activation finish before `sddm`/`gdm`/`gdm3`/`lightdm`, and adds verified GeForce RTX 5070 (`GB205`) guidance to `docs/compatibility.md`.
- **Clearer software and license notice (Issue #11, thanks to @Am0rphous):** Highlights in `README.md` that NVIDIA vGPU software and licenses are not included and are the user's responsibility.

---

## [0.6.2] - 2026-12-04

Adds support for kernels built without `CONFIG_MODVERSIONS` (such as Fedora 44), fixes silent 4 MiB truncation on compressed NVIDIA kernel modules (`.ko.xz`, `.ko.zst`, `.ko.gz`), and fixes Fedora and Arch host integration paths; existing `0.6.x` hosts upgrade in place (`sudo make install && sudo geforce-sriov setup`).

### Highlights

- **Kernels without `CONFIG_MODVERSIONS` (Issue #8, thanks to @RibShark):** Automatically detects whether the target kernel enables `CONFIG_MODVERSIONS` from module vermagic and ELF version sections, validates symbol exports without requiring `__kcrctab*`, accepts `0x00000000` `Module.symvers` entries cleanly, and extracts unresolved module imports directly from allocated `SHT_RELA` sections while keeping `vermagic`, unresolved-symbol, GPL-only, and `depends=` checks enforced in both modes.
- **File-based compressed module handling (`.ko.xz`, `.ko.zst`, `.ko.gz`):** Replaces stdout-captured decompression and compression (which silently truncated `nvidia.ko` at 4 MiB during install and uninstall) with pure-Go `compress/gzip` and temporary file-to-file `xz` and `zstd` I/O shared across driver build, stock backup, and `uninstall`.
- **Direct ELF build-ID extraction on compressed installs:** Parses `.note.gnu.build-id` directly from the uncompressed built `nvidia.ko` bytes in pure Go instead of invoking `readelf` on compressed installed `.ko.xz`/`.ko.zst`/`.ko.gz` files.

### Fixes and polish

- **Fedora `kernel-install` hook priority and gating:** Moves the systemd `kernel-install` plugin to `/etc/kernel/install.d/45-geforce-sriov.install` (running after `40-dkms.install` and before `50-dracut.install`), installs it whenever `/etc/kernel/install.d` is present regardless of `/etc/kernel/postinst.d`, and cleans up legacy `/etc/kernel/install.d/90-geforce-sriov.install` on upgrade and `uninstall`.
- **Fedora Xorg modules path and cross-filesystem backups:** Installs host desktop Xorg modules into `/usr/lib64/xorg/modules` on `/usr/lib64` systems, adds `kernel/drivers/video` to the shared installed-module search paths, and falls back to atomic copy-and-remove when moving host library backups across filesystems (`EXDEV`).
- **Distro-aware package hints:** Suggests `kernel-devel-<release>` on Fedora and RHEL kernels (`.fc`/`.el`) instead of `linux-headers-`, and lists `apt`, `dnf`, and `pacman` when `xorriso` or `genisoimage` is missing.

---

## [0.6.1] - 2026-12-03

Fixes Blackwell Windows HAGS and DLSS Frame Generation on CPU-RM hosts, adds bare-metal NVENC/CUDA P0/workstation OpenGL unlocks, improves Linux guest frame pacing and multi-kernel DKMS handling, pre-builds the static host binary in release tarballs, and hardens host recovery; existing 0.6.0 hosts upgrade in place (`sudo make install && sudo geforce-sriov setup`).

### Highlights

- **Blackwell Windows HAGS and DLSS Frame Generation:** Host-side preemption guard (`nvidia.gs_gb20x_gfxp_wfi=1`) fixes Blackwell Windows 21.x desktop and 3D faults on CPU-RM hosts with zero guest registry workarounds. All Blackwell Windows 21.x guests (standard and MIG-backed) now enable Hardware-Accelerated GPU Scheduling (`HwSchMode=2`) out of the box, restoring DLSS Frame Generation and Multi Frame Generation alongside `RmDisableVgpuHwsBypass=1`.
- **Pre-built static host binary in release tarballs:** Release tarballs now ship a pre-built static `linux/amd64` `geforce-sriov` binary built by GitHub Actions with SLSA build provenance, so `sudo make install` no longer requires installing Go 1.23+ on the host (rebuilding from source with `make clean && make` remains supported).
- **Unlimited host NVENC, full CUDA P0 clocks, and workstation OpenGL:** Expands `--dc-unlocks on` with cross-version host unlocks lifting the concurrent NVENC/Vulkan Video session cap, removing the CUDA P2 memory downclock while preserving idle P8 and thermal/power limits, and completing bare-metal workstation OpenGL acceleration.
- **Linux guest frame pacing and multi-kernel DKMS:** Enables `linux_interrupt_optimization=1` by default on vGPU guests to cut windowed X11 OpenGL p99 frame time by more than half (safe no-op on Windows), and updates Linux guest tools to install headers and build NVIDIA DKMS modules for both running and staged kernels under `/boot/vmlinuz-*`.

### Fixes and polish

- **Pre-unload failed-probe guard:** `geforce-sriov uninstall --unload` checks current-boot kernel logs for failed `nvidia` adapter initialization before unloading modules, preventing a kernel Oops and guiding a safe cold reboot instead.
- **Complete `geforce_sriov.skip` rescue boot coverage:** Installs `ConditionKernelCommandLine=!geforce_sriov.skip` drop-ins on `nvidia-vgpu-mgr.service` and `nvidia-xid-logd.service` alongside `nvidia-vgpud.service`.
- **Automatic ARI upgrade on `>4` VFs:** `setup` automatically upgrades inherited `ari=off` settings to `ari=on` with a clear notice when configuring more than 4 VFs on an ARI-capable card, and refuses explicit `--ari off --vfs >4`.
- **Blackwell `status --windows-vm` updates:** Accepts `HwSchMode=2` cleanly across both standard and MIG-backed Blackwell guests when host `gs_gb20x_gfxp_wfi=1` is active, as well as `HwSchMode=1`, with zero false warnings.

---

## [0.6.0] - 2026-12-02

Rewrites the host toolset into a single static Go binary (`geforce-sriov`) and adds PCIe ARI (>4 VFs) for Ampere and Ada, NVIDIA R620 (vGPU 21.x) support, Resizable BAR, vGPU live migration, R620 Linux Wayland, Blackwell Universal MIG, and datacenter unlocks; see [Features](docs/features.md) and [Technical reference](docs/technical-reference.md) for details.

### Highlights

- **PCIe ARI for Ampere and Ada (>4 VFs):** Up to 32 VFs on Ada and 16 native VFs on Ampere (up to 32 with the PCI helper; no helper module needed on Ampere for 16 or fewer VFs).
- **NVIDIA R620 (vGPU 21.x) support:** Full support for any R620 (`620.x`) or R580 (`580.x`) driver across Ampere, Ada, and Blackwell, with stock Windows R620 guest drivers needing zero binary edits.
- **Zero-patch VF Resizable BAR and host PF BAR1 resize:** Automatic `64 MiB` to `32 GiB` VF BAR1 sizing and runtime two-tier host PF BAR1 resize, including early 256 MiB vBIOS and VRAM-modded cards.
- **vGPU live migration and checkpoint/resume:** Enabled by default across Ampere, Ada, and Blackwell with native hardware pre-copy.
- **R620 Linux guest hardware Wayland (DRM/GBM):** Out-of-the-box GPU-accelerated Wayland compositors on R620 Linux guests (standard `CONFIG_DRM` kernel and `vga: none`), alongside X11.
- **Blackwell Universal MIG (R620+):** Resetless `-mig 1`/`-mig 0` toggling with VRAM-scaled Universal MIG profiles for stock Linux and Windows guests.
- **2x FP32-accumulate Tensor Cores (Ampere and Ada):** Pre-driver unlock enabled by default for the host and all vGPU VMs (credit: [Zagitta/gpu-unlock](https://github.com/Zagitta/gpu-unlock) and upstream booter PLM lineage).
- **Host BAR1 P2P (R620+) and workstation/datacenter unlocks:** Same-generation and cross-generation BAR1 P2P, unlimited NVENC sessions, Quadro/workstation OpenGL capabilities, GPUDirect RDMA/GDRCopy (with automatic `nvidia-peermem.ko` build when headers are present), and Blackwell atomics/CTO.
- **Mixed-size vGPUs across all generations:** Automatic descending placement solver supporting odd-VRAM cards (`10G` to `96G`) and up to 32 VFs per card.
- **Single static Go binary and self-healing kernel updates:** Replaced 0.5.x C and shell tools with one Go binary, retired the `CONFIG_LIVEPATCH` dependency, switched to an open-C scheduler, added boot-time kernel-update self-healing, and expanded the catalog to 217 GPUs with unlisted-ID inference.

### Upgrade and breaking changes

- **Upgrading from 0.5.x:** Uninstall 0.5.x (`sudo geforce-sriov uninstall`), reboot, then build and install 0.6.0 (`make && sudo make install && sudo geforce-sriov setup`); future 0.6.x updates upgrade in place.
- **Workstation and datacenter features default on:** `--ari on`, `--vf-bar1 auto`, `--live-migration on`, `--p2p on` (R620+), `--dc-unlocks on`, `--tensor-fp32 on`, and `--mig on` (R620+ Blackwell) now default ON with opt-out flags, while `--host-display=off` and `--host-cuda=off` remain OFF by default.
- **Unified host display mode:** Collapsed legacy display flags into `--host-display=off|console|desktop` (removing `--host-desktop`), with a pre-handoff console notice when `off` is chosen on the boot GPU.
- **Streamlined CLI and compact `status`:** Unified flags (`--gpu`, `--bundle`, `-y`/`--yes`, `--fps-cap`, `vm iso`), added `gsriov`/`gs` aliases and `vm list`/`rebuild --all` helpers, and shortened default `status` output (`-v`/`--verbose` for full details).
- **Automatic laptop D3cold protection:** Removed `--disable-d3cold` and the manual consent refusal; `activate` now disables D3cold automatically on listed laptop GPUs.

### Fixes and polish

- **Windows R620 Blackwell HAGS stability:** Guest tools disable hardware-accelerated GPU scheduling (`HwSchMode=1`) and set `RmDisableVgpuHwsBypass=1` on Blackwell 21.x guests (reverted on uninstall), and `status`/`report` add `--windows-vm VMID`.
- **Stock NVIDIA `620.x` MIG rollback and teardown hardening:** Hardened MIG instance creation/teardown fallback handling and scoped per-generation guest-tools overrides cleanly across Ampere, Ada, and Blackwell.
- **Versioned per-driver backups and driver-tree checks:** Stored stock `nvidia.ko` backups per `<kernel>/<driverVersion>`, validated complete `/usr/src/nvidia-<ver>` trees before kbuild, and detected blacklisted `nvidia` boot parameters during `setup`.
- **Safer `uninstall` and artifact cleanup:** Refreshes initramfs, removes only `geforce-sriov`-owned symlinks and host modules, and cleans up recorded Proxmox guest-tools ISOs after ejecting them from VMs.

---

## [0.5.1] - 2026-11-30

### Fixed

- **Windows VM clock and license stability:** Stopped setting `localtime: 0` in `vm attach` so Windows guests keep Proxmox's localtime default (and updated libvirt/QEMU examples to localtime), preventing Windows Time clock windback and NVIDIA 20-minute license drops. For VMs attached by 0.5.0, remove `localtime: 0` with `qm set <ID> --delete localtime` and restart the VM.
- **Immediate live settings updates:** Settings changes such as `--frame-rate-cap ADDRESS=off` now apply immediately via `activate` on hosts whose VFs are already up (including starting the cap keeper), while module-affecting changes still wait for reboot.
- **Setup and build polish:** Fixed repeated `--frame-rate-cap ADDRESS=default` command output, clarified pre-install host-check `WARN` counts, and normalized release tarball file modes independent of build umask.

### Changed

- **Expanded `geforce-sriov report`:** Added running vGPU types and FPS limits, recent vGPU starts and manager errors, Proxmox VM config lines, module build IDs, guest-tools ISO status, display `gpu_allow`, active plugin, and `nvidia-modeset`/`nvidia-vgpu-vfio` kernel logs while stripping all NVIDIA licensing lines (see [Compatibility reports](docs/compatibility.md#what-report-includes-and-strips)).

## [0.5.0] - 2026-11-28

Adds Blackwell GPU support, the `vm` helper commands, the combined Linux/Windows guest-tools ISO, and a unified whole-host `setup` plan.

### Added

- **Blackwell GPU support:** Added GeForce RTX 50 series and Blackwell RTX PRO GPUs with up to 16 VFs per card ([Blackwell](docs/blackwell.md)).
- **Single NVIDIA vGPU bundle and broad R580 support:** `setup` extracts host and guest drivers from one NVIDIA vGPU `.zip` archive (`--vgpu-bundle`) and accepts any compatible 580.x build.
- **Linux and Windows guest-tools ISO:** Builds a guest-tools disc containing both guest drivers, driver settings, and minimal guest file patches; disables Windows Fast Startup and vGPU driver auto-updates (reversible on uninstall) and keeps Linux DKMS builds working on newer guest kernels ([Guest tools](docs/vms.md#guest-tools-iso)).
- **VM helper commands (`vm attach`, `detach`, `check`, `list`, `guest-tools`):** Automates VF and guest-tools attachment for Proxmox VE and libvirt, and prints QEMU flags with `--print` ([VM helpers](docs/vms.md#vm-command-reference)).
- **VRAM-scaled vGPU profiles, mixed sizes, schedulers, and FPS cap:** Scales `vgpuConfig.xml` per card VRAM, supports mixed vGPU sizes on host-free cards, adds per-card `best-effort`/`equal-share`/`fixed-share` schedulers, and adds a per-card 60 FPS cap toggle with a Proxmox cap keeper ([Configuration](docs/configuration.md#vf-counts-types-and-mixed-sizes)).
- **Host CUDA/desktop packages and guest OpenGL fix:** Host CUDA installs NVENC, NVDEC, OptiX, and OpenCL with container support ([Host CUDA in a container](docs/host.md#host-cuda-in-a-container)); fixed periodic guest OpenGL pauses; refused install while `nova`/`nova_core` is loaded.

### Breaking and visible changes

- **Headless host default and stricter display options:** Defaulted host display to `off` (requiring `display=boot-gpu` for console and `host_desktop=on` for desktop, dropping `auto`/`on`/`boot`) and required uninstall + reboot when changing versions.
- **R580 Ada guests and Proxmox `mdev=`:** Moved Ada guests to R580 alongside Ampere and Blackwell; required `mdev=` on Proxmox VF attachments; replaced legacy per-driver flags and `type_<gen>` keys with `--vgpu-bundle` and `setup --type`.
- **Two-stage boot activation and BTF/reliability fixes:** Split boot activation around NVIDIA daemons to prevent failed boot units, fixed early-boot GPU clients, firmware framebuffer release, HDMI audio retention, plugin symlink conflicts, and kernel BTF DKMS builds.

## [0.4.4] - 2026-11-22

- **Fixed:** Tolerate newer kernel `.text` layout differences (such as Proxmox 7.0 kernels) during stock vs. patched module verification without manual table edits.

## [0.4.3] - 2026-11-17

- **Added:** `geforce-sriov report` sanitized diagnostic generator for compatibility reports, offered at the end of `setup` ([Compatibility reports](docs/compatibility.md)).

## [0.4.2] - 2026-11-15

- **Fixed:** Clean removal of empty config and state directories on `uninstall` (preserving user-edited files), and clean exit `0` from `setup` when leaving an active display manager running.

## [0.4.1] - 2026-11-13

- **Added:** Automatic release of unselected incompatible NVIDIA GPUs, unselected-GPU reporting in `status`, and `display=boot` to restrict display modules to the boot GPU ([Unselected NVIDIA GPUs](docs/host.md#unselected-nvidia-gpus)).
- **Changed & Fixed:** Ordered NVIDIA module load after user driver rules, preserved running-kernel build records during cross-kernel builds, and hardened the apt DKMS rebuild hook with timeouts and vermagic checks.

## [0.4.0] - 2026-11-13

- **Added:** Dynamic Ada VRAM allocation from free memory (including 1 GiB profiles, replacing 0.3.0 slot reservations), host X11 desktop support, automatic kernel-update rebuild hooks, `install --dry-run`, and up to 32 selected GPUs (up from 8).
- **Changed:** Standardized clean uninstall + power-cycle upgrades, folded `doctor` into `status`/`install --dry-run`, scaled activation timeouts to card/VF count, and made `uninstall` module restoration safer.

## [0.3.0] - 2026-11-12

- **Added:** Boot display GPU console sharing with VFs, host CUDA support, `rebuild` for kernel updates, `check --daemon-ready`, and guest autostart ordering drop-ins.
- **Breaking changes:** Replaced `prepare` with `activate`, renamed `--clear-guard` to `--clear-lock`, replaced console-release flags with `--display`/`--no-display`, and required D3cold consent on laptop GPUs.

## [0.2.2] - 2026-11-10

- **Added & Changed:** Enforced NVIDIA's proprietary kernel module flavor (`--kernel-module-type=proprietary`, thanks to @Neko-0v0, PR #3) and refused open-flavor modules with clear guidance.

## [0.2.1] - 2026-11-08

- **Added & Changed:** Support for 60 Ampere and Ada laptop GPUs with D3cold power guards ([Laptop support](docs/laptops.md)), prompted module-hold notice in `setup`, cleaner DKMS version replacement, and safer `uninstall`.

## [0.2.0] - 2026-11-07

- **Added:** Ada GPU support at parity with Ampere ([Ada](docs/ada.md)), guided `setup`, boot-time `activate`/`check` units, automated NVIDIA vGPU host driver install/patching, offline `geforce-sriov-patch ada`, and compatibility issue forms.
- **Changed & Removed:** Unified per-generation vGPU targets, exposed MSI-X on Ada, removed `enable` and experimental Blackwell IDs.

## [0.1.0]

- **Initial release:** `geforce-sriov` CLI, kernel livepatch module, `nvidia-vgpud` identity hook, and offline scheduler patcher supporting 38 Ampere, Ada, and Blackwell GeForce IDs (default 4 VFs, optional boot console release).
