# FAQ

Short, direct answers to common questions.

## Contents

- [General](#general)
- [Security, signatures, and safety](#security-signatures-and-safety)
- [Hardware and drivers](#hardware-and-drivers)
- [VMs and performance](#vms-and-performance)
- [Host usage and maintenance](#host-usage-and-maintenance)

## General

### What does geforce-sriov do?
It lets multiple Linux KVM virtual machines share one NVIDIA Ampere, Ada, or Blackwell GPU via SR-IOV virtual functions (VFs) and NVIDIA's vGPU software, instead of dedicating the whole GPU to a single VM.

### How is this different from GPU passthrough or mdev?
- **Passthrough:** 1 GPU -> 1 VM (host cannot use it).
- **mdev:** NVIDIA's legacy mediated-device path for Maxwell, Pascal, and Turing.
- **geforce-sriov (SR-IOV):** 1 GPU -> up to 16 native VFs on Ampere (32 with PCI helper), up to 32 on Ada via ARI, and up to 32 on Blackwell (falling back to 4 VFs in legacy non-ARI mode). Proxmox's `mdev=nvidia-<id>` syntax on a VF selects the vGPU profile; the underlying transport is still SR-IOV.

### Does it bypass NVIDIA vGPU licensing?
No. You supply your own NVIDIA vGPU software download and license each guest through NVIDIA License System. The guest tools only adjust guest components so NVIDIA's driver works with a CPU-RM host.

## Security, signatures, and safety

### Do I have to disable Secure Boot?
- **Inside guest VMs (Windows and Linux): No.** `geforce-sriov` does not patch guest kernel drivers, so every guest keeps original NVIDIA digital signatures. Windows 10 and 11 VMs keep Secure Boot, BitLocker, and Windows Hello enabled, and Linux guests work normally with standard MOK-signed NVIDIA DKMS modules.
- **On the Linux host:** Only if you do not sign out-of-tree kernel modules yourself. Because `geforce-sriov` builds a patched `nvidia.ko` (and optional DKMS PCI helper) on the host, either disable **host** BIOS Secure Boot or enroll a Machine Owner Key (MOK) to sign host kernel modules.

### Do I have to turn off Driver Signature Enforcement or enable Test Signing Mode in Windows guests?
No. On Windows R620 (`621.x`) guests, no driver files are modified: every `.sys` and `.dll` keeps its original NVIDIA WHQL/EV signature, using only reversible registry settings from `install.cmd`. On Windows R580 (`582.x`) guests, `nvlddmkm.sys` is untouched and keeps its original WHQL signature. Test Signing Mode and `bcdedit` overrides are not required.

### Does it flash firmware, run background services, patch live memory, or install runtime kernel hooks?
- **No firmware flashing:** Everything is software-only. Pre-driver PCIe, Tensor, and Tier 2 BAR1 settings are written to volatile registers and reset on power-off; the GPU vBIOS is never modified.
- **No extra background services or polling loops:** VFs are configured once at boot by standard oneshot systemd units, and the default CPU-RM scheduler fix is a static 2-byte (`R580`) / 6-byte (`R620`) binary patch in `nv-kernel.o_binary` with zero timers, zero sleeps, and zero background workers. (On Proxmox VE, an event-driven systemd `.path` unit handles per-VF sysfs settings such as `--fps-cap=off` or `--vf-bar1` when a VM stops or starts.)
- **No live memory patching or runtime kernel hooks:** Host driver edits are applied once to `nv-kernel.o_binary` at install time before linking `nvidia.ko`. `CONFIG_LIVEPATCH`, `ftrace`, and `kprobes` are not used.
- **Reversible:** Stock NVIDIA files are backed up on the host and restored by `sudo geforce-sriov uninstall`.

### How do I verify that the pre-built release binary is safe?
Release tarballs are built on GitHub-hosted runners directly from the tagged commit. `go.mod` uses only the Go standard library (no third-party Go dependencies), and public releases are signed with GitHub SLSA Build Provenance. Verify any release tarball with `sha256sum -c SHA256SUMS` and:

```sh
gh attestation verify geforce-sriov-<version>.tar.gz -R noon-at-cgn/geforce-sriov
```

You can also ignore the pre-built binary and build from source with `make clean && make && sudo make install` (requires Go 1.23+).

## Hardware and drivers

### Which GPUs are supported?
All **Ampere** (RTX 30), **Ada** (RTX 40), and **Blackwell** (RTX 50) desktop, workstation, and laptop GPUs. 217 models are listed in the device table, and unlisted PCI IDs are inferred automatically by generation range ([Supported cards](devices.md)). Turing and older GPUs do not support SR-IOV (use [polloloco/vgpu-proxmox](https://gitlab.com/polloloco/vgpu-proxmox)). AMD GPUs are not supported.

### Which NVIDIA driver versions work?
Any minor version in **R580** (vGPU 19.x) or **R620** (vGPU 21.x). Recommended tested releases:
- **R620 (vGPU 21.1):** Host `620.70.04`, Linux guest `620.73.04`, Windows guest `621.40`.
- **R580 (vGPU 19.5):** Host `580.159.01`, Linux guest `580.159.03`, Windows guest `582.53`.

### Can I mix Ampere, Ada, and Blackwell cards in one server?
Yes. One patched host module serves all selected cards. Configure per-card counts or profiles with `--vfs <BDF>=N` and `--type <BDF>=ID`.

### Does this work on Windows hosts or Hyper-V?
No. The host must be Linux KVM (x86_64, kernel 5.15+ with `CONFIG_PCI_IOV`; `CONFIG_LIVEPATCH` is not required), such as Proxmox VE, Debian, Ubuntu, Fedora, or Arch. Windows runs as a guest VM.

## VMs and performance

### How many VMs can share one card?
With ARI enabled (default `--ari on`), up to **16 native** (32 with `geforce_sriov.ko`) on Ampere, up to **32** on Ada, and up to **32** on Blackwell, capped by your card's VRAM and PCIe BAR space. With `--ari off` (or if Ada/Ampere booter firmware is unavailable), Ampere and Ada fall back to 4 VFs. The sum of VRAM across simultaneously running VMs cannot exceed the card's physical VRAM.

### Is there a performance overhead?
Compute, AI (llama.cpp), OptiX, NVENC/NVDEC, and heavy 3D match bare metal (99% to 101% in Blackwell benchmarks). High-FPS graphics show no intrinsic millisecond vGPU present cost: uncomposited Xorg reaches 12,572 to 13,008 FPS in OpenGL and 5,755 to 6,376 FPS in Vulkan (within roughly 5% of bare metal), R620 Linux Wayland reaches 5,492.4 FPS, and Windows 11 Blackwell vGPU scales smoothly up to 360 FPS with D3D12 and DLSS Frame Generation. See [Performance](performance.md).

### Why is my VM capped at 60 FPS (or 45 FPS)?
NVIDIA's default `best-effort` scheduler enables a frame-rate limiter on OpenGL workloads (60 FPS on Q/A profiles, 45 FPS on B profiles). Remove it per card or globally with:

```sh
sudo geforce-sriov setup --fps-cap=off
```

### Does live migration or VF Resizable BAR work?
Yes. Both are enabled by default (`--live-migration on` with native hardware VAB pre-copy across Ampere, Ada, and Blackwell; `--vf-bar1 auto` for `64 MiB` to `16 GiB` on Blackwell and `64 MiB` to `32 GiB` on Ada and Ampere). For 16 GiB+ VF BAR1 or multi-vGPU VMs, set OVMF `X-PciMmio64Mb=65536`. For QMP checkpointing to disk, run `migrate "exec:cat > <file>"` while the VM is running; do not pause it first ([VMs and guests](vms.md#live-migration-and-checkpointing)).

### What about MIG?
`--mig on` defaults to **on** on R620+ hosts with a selected Blackwell (`GB202..GB207`) GPU (supporting resetless `-mig 1`/`-mig 0` toggling, `+gfx` GPU Instances, and VRAM-scaled Universal MIG profiles in `vgpuConfig.xml`; opt out with `--mig off`; skipped on R580). Ampere and Ada are single-GR architectures and do not use MIG; use CUDA MPS or CUDA Green Contexts for compute partitioning on those GPUs.

### Why does my Windows guest show Code 43?
Usually `RMSetVgpuGspPluginOffloadMode=0` is missing on the adapter's current PCI slot (common after adding/removing virtual hardware or switching VFs). Re-run `install.cmd` from the guest-tools CD and reboot Windows ([Recovery](recovery.md#symptoms-and-fixes)).

## Host usage and maintenance

### Can the host still use the GPU for a monitor, desktop, or CUDA?
Yes, optionally:
- **Console only:** `sudo geforce-sriov setup --host-display=console`
- **Full X11/Wayland desktop:** `sudo geforce-sriov setup --host-display=desktop`
- **Host CUDA + NVENC/NVDEC (also in LXC containers):** `sudo geforce-sriov setup --host-cuda=on`

All three require `best-effort` on that GPU. See [Host options](host.md).

### What happens when I update my host kernel?
Distro hooks automatically rebuild `nvidia.ko` when a new kernel or header package is installed, and a boot-time self-heal guard rebuilds automatically before `modprobe nvidia` if a kernel booted without a matching build. See [Upgrades and uninstall](upgrade-uninstall.md#host-kernel-updates).

### How do I uninstall?
Stop vGPU VMs, run `sudo geforce-sriov uninstall`, and reboot. See [Uninstalling geforce-sriov](upgrade-uninstall.md#uninstalling-geforce-sriov).
