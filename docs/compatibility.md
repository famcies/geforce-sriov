# Compatibility reports

Share whether `geforce-sriov` works on your hardware using one command. Reports of broken or partial setups are just as helpful as working ones.

## How to submit

1. After rebooting and running a VM (or hitting a failure), generate a sanitized report on the host:
   ```sh
   sudo geforce-sriov report
   # Or save to a file:
   sudo geforce-sriov report --out report.txt
   # Include a running Windows VM's HAGS registry state (Proxmox VMID or libvirt domain):
   sudo geforce-sriov report --windows-vm <ID|NAME>
   # Control guest-agent diagnostics without prompting:
   sudo geforce-sriov report --probe-guests
   sudo geforce-sriov report --no-guest-probe
   ```
2. Copy the output block from `~~~text` to `~~~`.
3. Open a [compatibility report](https://github.com/noon-at-cgn/geforce-sriov/issues/new?template=compatibility-report.yml), paste the block, and add a line describing your guest OS, vGPU profile, and whether guest tools succeeded.

> [!NOTE]
> For software bugs unrelated to specific hardware (CLI errors, bad messages, doc typos), use a [bug report](https://github.com/noon-at-cgn/geforce-sriov/issues/new?template=bug-report.yml) instead.

## What `report` includes and strips

`geforce-sriov report` is read-only and never modifies the host or any guest VM.

| Included | Automatically redacted |
|---|---|
| Host OS, kernel, hypervisor, CPU/board, IOMMU, cmdline, Secure Boot, `CONFIG_MODVERSIONS` | IP and MAC addresses |
| GPU PCI IDs, VRAM, BARs, PCIe link speed, Above 4G state | Hardware serial numbers |
| Driver version, build IDs, live sysfs module parameters, config diffs, `status` output | GPU UUIDs |
| Kernel GPU logs (`geforce_sriov`, `NVRM`, `AER`, up to 120 lines; repetitive `gs_gb20x_gfxp_wfi` lines collapsed) | Hostname and usernames |
| Active vGPUs, last 16 vGPU starts, vGPU manager errors (up to 30) | All NVIDIA licensing lines |
| Anonymized Proxmox VE and libvirt VM summaries (`ostype`, `machine`, `localtime`, `hostpci`, live `vgpu_type`, `video`, `shmem`, `hyperv`, `qga`, `mmio64`) | VM names, disks, networks, descriptions |

### Optional permission-gated guest diagnostics

When running vGPU VMs are detected on Proxmox VE or libvirt, `geforce-sriov report` asks for explicit permission (`[y/N]`, defaulting to No) before querying any VM through the QEMU guest agent (3-second timeout per VM). Non-interactive invocations skip guest probing unless `--probe-guests` is passed; pass `--no-guest-probe` to skip without prompting.

- **Read-only Windows fields:** OS build, display adapters (model, PCI ID, status, error code, driver version, INF), `RMSetVgpuGspPluginOffloadMode`, `HwSchMode`, `RmDisableVgpuHwsBypass`, Fast Startup (`HiberbootEnabled`), and recent `nvlddmkm`/`Display`/`dxgkrnl` Event IDs.
- **Read-only Linux fields:** kernel release, distro ID, NVIDIA driver version, `nvidia_drm` (`modeset`/`fbdev`), `drm_display_helper` and `/dev/dri/card*`, non-license `NVreg_RegistryDwords`, session type (`wayland`/`x11`/`tty`), and recent guest `NVRM`/`Xid` kernel log lines.
- **Never collected:** license files, tokens, license server URLs, usernames, hostnames, IPs, MACs, or user files. All guest output passes through the same sanitizer as host logs.

Review the output before posting; do not paste passwords, keys, or license details into GitHub issues.

## Verified desktop and Clang/LLD host notes

- **GeForce RTX 5070 (`10de:2f04`, `GB205`) on CachyOS (Clang/LLD):** Verified in [Issue #13](https://github.com/noon-at-cgn/geforce-sriov/issues/13) with an integrated GPU driving the host desktop and the discrete Blackwell GPU running host CUDA alongside vGPU VMs.
- **Clang and LLD kernels (CachyOS, custom LLVM builds):** `geforce-sriov` detects `CONFIG_CC_IS_CLANG` and `CONFIG_LD_IS_LLD` automatically from the target kernel headers and passes the matching `LLVM=1 CC=clang LD=ld.lld` (or `CC=clang`) toolchain flags to kbuild, DKMS, and helper modules.
- **Dual-GPU hosts with an iGPU driving the host desktop:** Pass `--host-display off --host-cuda on` during `setup` so the iGPU owns the display manager and desktop compositor while the NVIDIA GPU remains available for both host CUDA workloads and vGPU guests.

See [Community reports](community-reports.md) for the full list of setups verified by users.
