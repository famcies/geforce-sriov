# Community reports

Hardware setups verified by users through [compatibility reports](compatibility.md). Each issue link holds the full attached host output.

| Issue | GPU | Host | Kernel | geforce-sriov | Result |
|---|---|---|---|---|---|
| [#1](https://github.com/noon-at-cgn/geforce-sriov/issues/1) | RTX 4070 Ti SUPER 16 GB (`10de:2705`, Ada) | Unraid 7.1.4 | `6.12.24-Unraid` | `0.2.0` | Works (boot GPU, 2 VFs, Win 11 `6Q`) |
| [#2](https://github.com/noon-at-cgn/geforce-sriov/issues/2) | RTX 3080 20 GB (`10de:2206`, Ampere) | Proxmox VE 9.2 | `7.0.14-28-pve` | `0.2.1` | Works (4 VFs, after clean proprietary reinstall) |
| [#4](https://github.com/noon-at-cgn/geforce-sriov/issues/4) | RTX 3090 24 GB (`10de:2204`, Ampere) | Proxmox VE 9.0 | `7.0.14-28-pve` | `0.2.1` | Works (1 VF, Win 11 `8Q`) |
| [#5](https://github.com/noon-at-cgn/geforce-sriov/issues/5) | RTX 3080 20 GB (`10de:2206`, Ampere) | Proxmox VE 9.2 | `7.0.14-22-pve` | `0.4.3` | Works (Dell PowerEdge T440, 4 VFs `2Q`) |
| [#13](https://github.com/noon-at-cgn/geforce-sriov/issues/13) | RTX 5070 12 GB (`10de:2f04`, `GB205`, Blackwell) | CachyOS (Clang/LLD) | CachyOS LLVM kernel | `0.6.3` | Works (iGPU host display, `--host-display off --host-cuda on`) |

## Notes from community reports

- **Proprietary host module required:** Reports #2 and #4 caught NVIDIA's installer defaulting to the open kernel module; `geforce-sriov` now forces `--kernel-module-type=proprietary` automatically.
- **Unraid works with a custom boot script:** Report #1 built `geforce_sriov.ko` in a container and ran activation from Unraid's boot script, with full Windows 11 CUDA/graphics and VM restart isolation.
- **Clang/LLD kernels and iGPU host desktops:** Report #13 verified GeForce RTX 5070 (`GB205`) on CachyOS with a Clang/LLD kernel and an integrated GPU driving the desktop; `geforce-sriov` auto-detects Clang/LLD kernel toolchains and recommends `--host-display off --host-cuda on` when an iGPU drives the host display.

Want to add your hardware? Run `sudo geforce-sriov report` and open a [compatibility report](compatibility.md).
