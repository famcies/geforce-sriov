package setup

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"debug/elf"
	"encoding/binary"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/bundle"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// fakePatcher implements driver.Patcher cleanly for in-memory setup tests.
type fakePatcher struct {
	patchCalls  int
	grCapsCalls int
	lastPlan    driver.PatchPlan
}

func (p *fakePatcher) PatchObject(data []byte, plan driver.PatchPlan) (*driver.PatchResult, error) {
	p.patchCalls++
	p.lastPlan = plan
	out := append([]byte("PATCHED:"), data...)
	return &driver.PatchResult{
		Data:         out,
		PatchsetHash: "deadbeef0123456789abcdef0123456789abcdef0123456789abcdef01234567",
	}, nil
}

func (p *fakePatcher) PatchGrCaps(data []byte) ([]byte, string, error) {
	p.grCapsCalls++
	return append([]byte("GRCAPS:"), data...), "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", nil
}

func (p *fakePatcher) CompareText(_, _ []byte, _ []driver.PatchSite) error { return nil }
func (p *fakePatcher) ABICheck(_ string, _ []string, _, _ string) error    { return nil }

func makeZipBundleBytes(t *testing.T, hostVer, linuxVer, winVer string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	files := map[string]string{
		fmt.Sprintf("Host_Drivers/NVIDIA-Linux-x86_64-%s-vgpu-kvm.run", hostVer):         "#!/bin/sh\n# host vgpu-kvm " + hostVer + "\n",
		fmt.Sprintf("Guest_Drivers/NVIDIA-Linux-x86_64-%s-grid.run", linuxVer):           "#!/bin/sh\n# grid " + linuxVer + "\n",
		fmt.Sprintf("Guest_Drivers/%s_grid_win10_win11_64bit_international.exe", winVer): "MZ-win-" + winVer,
	}
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func addFakeGPU(h *sys.FakeHost, bdf string, devID uint16, bootVGA bool, sriovTotal int) {
	devDir := "/sys/bus/pci/devices/" + bdf
	bridgeDir := "/sys/devices/pci0000:00/0000:00:01.0"
	realDev := bridgeDir + "/" + bdf
	bus := bdf[:7]

	h.AddFile(realDev+"/vendor", "0x10de\n")
	h.AddFile(realDev+"/device", fmt.Sprintf("0x%04x\n", devID))
	h.AddFile(realDev+"/subsystem_vendor", "0x10de\n")
	h.AddFile(realDev+"/subsystem_device", "0x1234\n")
	h.AddFile(realDev+"/class", "0x030000\n")
	if bootVGA {
		h.AddFile(realDev+"/boot_vga", "1\n")
	} else {
		h.AddFile(realDev+"/boot_vga", "0\n")
	}
	if sriovTotal > 0 {
		h.AddFile(realDev+"/sriov_totalvfs", fmt.Sprintf("%d\n", sriovTotal))
		h.AddFile(realDev+"/sriov_numvfs", "0\n")
		h.AddFile(realDev+"/sriov_offset", "4\n")
		h.AddFile(realDev+"/sriov_stride", "1\n")
	}
	// BAR0 + VF BARs assigned.
	resLines := "0x00000000f6000000 0x00000000f6ffffff 0x0000000000040200\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x00000000f7000000 0x00000000f7ffffff 0x0000000000040200\n"
	h.AddFile(realDev+"/resource", resLines)
	h.AddFile(bridgeDir+"/pci_bus/"+bus+"/rescan", "")
	h.AddFile(bridgeDir+"/power/control", "auto\n")
	h.AddSymlink(devDir, realDev)
}

func makeFakeNVKMSTarGz(t *testing.T, ver string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	files := map[string]string{
		"open-gpu-kernel-modules-" + ver + "/version.mk":                  "NVIDIA_VERSION = " + ver + "\n",
		"open-gpu-kernel-modules-" + ver + "/src/nvidia-modeset/Makefile": "all:\n",
	}
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(body)),
		}); err != nil {
			t.Fatalf("tar header %s: %v", name, err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatalf("tar write %s: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

const fakeHostNVLinuxH = "" +
	"typedef struct\n" +
	"{\n" +
	"    nv_file_private_t nvfp;\n" +
	"    int open_rc;\n" +
	"    NV_STATUS adapter_status;\n" +
	"\n" +
	"    struct list_head entry;\n" +
	"} nv_linux_file_private_t;\n"

const fakeHostOSInterfaceC = `void NV_API_CALL os_free_mem(void *address)
{
    NvU64 size;

    NV_MEM_TRACKING_RETRIEVE_SIZE(address, size);

    if (size & VMALLOC_ALLOCATION_SIZE_FLAG)
    {
        size &= ~VMALLOC_ALLOCATION_SIZE_FLAG;
        nv_vfree(address, size);
    }
    else
        NV_KFREE(address, size);
}


`

const fakeHostVGPUVFIOC = `#if defined(NV_VGPU_KVM_BUILD)
NvBool is_driver_vm;

#define IS_NV_VFIO_DEVICE_STATE_MIGRATION_STOPNCOPY(state)                  \
            ((state == NV_VFIO_DEVICE_STATE_MIGRATION_STOPNCOPY_ACTIVE) ||  \
             (state == NV_VFIO_DEVICE_STATE_MIGRATION_STOPNCOPY_WARM))

int nv_vgpu_vfio_create(vgpu_dev_t *vgpu_dev, struct pci_dev *pdev, NvU32 vgpu_type_id)
{
    vgpu_dev->phys_mappings.bar1_vma = NULL;
    vgpu_dev->gpu_instance_id = gpu_instance_id;
    vgpu_dev->placement_id = placement_id;

    INIT_LIST_HEAD(&vgpu_dev->next);
    INIT_LIST_HEAD(&vgpu_dev->file_private_list);
    init_waitqueue_head(&vgpu_dev->wait_queue);
    return 0;
}
#endif
`

const fakeHostVGPUVFIOPciCoreC = `int nv_vfio_pci_get_device_state(struct vfio_device *core_vdev,
                             enum vfio_device_mig_state *curr_state)
{
    vgpu_dev_t *vgpu_dev = nv_vfio_pci_get_vgpu(core_vdev);
    if (!vgpu_dev)
        return -EINVAL;

    *curr_state = vgpu_dev->migration_info.vfio_device_state;

    return 0;
}
`

const fakeHostNVC = "" +
	"\n" +
	"static irqreturn_t   nvidia_isr_common_bh   (void *);\n" +
	"static void          nvidia_isr_bh_unlocked (void *);\n" +
	"static int           nvidia_ctl_open        (struct inode *, struct file *);\n" +
	"static int           nvidia_ctl_close       (struct inode *, struct file *);\n" +
	"\n" +
	"static void __exit nvidia_exit_module(void)\n" +
	"{\n" +
	"\n" +
	"    nv_drivers_exit();\n" +
	"\n" +
	"    nv_module_exit(sp);\n" +
	"\n" +
	"    nv_caps_imex_exit();\n" +
	"}\n" +
	"\n" +
	"int\n" +
	"nvidia_ioctl(\n" +
	"    struct inode *inode,\n" +
	"    struct file *file,\n" +
	"    unsigned int cmd,\n" +
	"    unsigned long i_arg)\n" +
	"{\n" +
	"        goto done;\n" +
	"    }\n" +
	"\n" +
	"    switch (arg_cmd)\n" +
	"    {\n" +
	"        case NV_ESC_QUERY_DEVICE_INTR:\n" +
	"        case NV_ESC_CHECK_VERSION_STR:\n" +
	"        {\n" +
	"            NV_CTL_DEVICE_ONLY(nv);\n" +
	"\n" +
	"            rmStatus = rm_perform_version_check(sp, arg_copy, arg_size);\n" +
	"            status = ((rmStatus == NV_OK) ? 0 : -EINVAL);\n" +
	"            break;\n" +
	"        }\n" +
	"        default:\n" +
	"            rmStatus = rm_ioctl(sp, nv, &nvlfp->nvfp, arg_cmd, arg_copy, arg_size);\n" +
	"            status = ((rmStatus == NV_OK) ? 0 : -EINVAL);\n" +
	"            break;\n" +
	"    }\n" +
	"\n" +
	"    return ret;\n" +
	"}\n" +
	"\n" +
	"static irqreturn_t\n" +
	"nvidia_isr_common_bh(\n" +
	"    void *data\n" +
	")\n" +
	"{\n" +
	"    else\n" +
	"    {\n" +
	"        rm_isr_bh(sp, nv);\n" +
	"    }\n" +
	"\n" +
	"    return IRQ_HANDLED;\n" +
	"}\n" +
	"\n" +
	"static void nvidia_rc_timer_callback(void)\n" +
	"{\n" +
	"\n" +
	"    if (rm_run_rc_callback(sp, nv) == NV_OK)\n" +
	"    {\n" +
	"        // set another timeout 1 sec in the future:\n" +
	"        mod_timer(&nvl->rc_timer.kernel_timer, jiffies + HZ);\n" +
	"    }\n" +
	"}\n" +
	"\n" +
	"static NV_STATUS\n" +
	"nvidia_suspend(\n" +
	"    struct device *dev,\n" +
	"    nv_pm_action_t pm_action,\n" +
	"    NvBool is_procfs_suspend\n" +
	")\n" +
	"{\n" +
	"    return NV_OK;\n" +
	"}\n" +
	"\n" +
	"static NV_STATUS\n" +
	"nvidia_resume(\n" +
	"    struct device *dev,\n" +
	"    nv_pm_action_t pm_action\n" +
	")\n" +
	"{\n" +
	"    return NV_OK;\n" +
	"}\n" +
	"\n" +
	"int nv_pmops_runtime_suspend(\n" +
	"    struct device *dev\n" +
	")\n" +
	"{\n" +
	"    int err = 0;\n" +
	"    return err;\n" +
	"}\n" +
	"\n" +
	"int nv_pmops_runtime_resume(\n" +
	"    struct device *dev\n" +
	")\n" +
	"{\n" +
	"    int err = 0;\n" +
	"    return err;\n" +
	"}\n"

const fakeHostNVPciC = "" +
	"static void\n" +
	"nv_pci_shutdown(struct pci_dev *pci_dev)\n" +
	"{\n" +
	"    nv_linux_state_t *nvl = pci_get_drvdata(pci_dev);\n" +
	"    if (!nvl || (nvl->pci_dev != pci_dev))\n" +
	"        return;\n" +
	"}\n"

const fakeGuestDRMC = "" +
	"#include <linux/pci.h>\n" +
	"#include <linux/workqueue.h>\n" +
	"#include <linux/sort.h>\n" +
	"\n" +
	"/*\n" +
	" * Commit fcd70cd36b9b (\"drm: Split out drm_probe_helper.h\")\n" +
	" */\n" +
	"\n\n\n" +
	"/*\n" +
	" * Helper function for allocate/register DRM device for given NVIDIA GPU ID.\n" +
	" */\n" +
	"void nv_drm_register_drm_device(const struct NvKmsKapiGpuInfo *gpu_info)\n" +
	"{\n" +
	"    struct device *device = gpu_info->gpuInfo.os_device_ptr;\n" +
	"    bool bus_is_pci;\n" +
	"\n" +
	"    DRM_DEBUG(\n" +
	"        \"Registering device for NVIDIA GPU ID 0x08%x\",\n" +
	"        gpu_info->gpuInfo.gpu_id);\n" +
	"}\n"

const fakeGuestModesetC = "" +
	"MODULE_PARM_DESC(debug, \"Enable debug logging\");\n" +
	"static int debug = 0;\n" +
	"module_param_named(debug, debug, int, 0644);\n" +
	"\n" +
	"#if NVKMS_CONFIG_FILE_SUPPORTED\n" +
	"/* This parameter is used to find the dpy override conf file */\n" +
	"#define NVKMS_CONF_FILE_SPECIFIED (nvkms_conf != NULL)\n" +
	"#endif\n" +
	"\n" +
	"NvBool nvkms_open_gpu(NvU32 gpuId, NvBool reset_aware)\n" +
	"{\n" +
	"    nvidia_modeset_stack_ptr stack = NULL;\n" +
	"    NvBool ret;\n" +
	"\n" +
	"    if (__rm_ops.alloc_stack(&stack) != 0) {\n" +
	"        return NV_FALSE;\n" +
	"    }\n" +
	"    return ret;\n" +
	"}\n"

func populateFakeGridExtract(h *sys.FakeHost, targetDir, guestVer string) {
	kdir := filepath.Join(targetDir, "kernel")
	h.AddFile(filepath.Join(kdir, "Kbuild"), fmt.Sprintf("ccflags-y += -DNV_VERSION_STRING=\\\"%s\\\"\n", guestVer))
	h.AddFile(filepath.Join(kdir, "common", "inc", "nv_common_utils.h"), "/* common */\n")
	h.AddFile(filepath.Join(kdir, "nvidia-uvm", "nvidia-uvm.Kbuild"), "obj-m += nvidia-uvm.o\n")
	h.AddFile(filepath.Join(kdir, "nvidia-modeset", "nvidia-modeset.Kbuild"), "obj-m += nvidia-modeset.o\n")
	h.AddFile(filepath.Join(kdir, "nvidia-modeset", "nvidia-modeset-linux.c"), fakeGuestModesetC)
	h.AddFile(filepath.Join(kdir, "nvidia-modeset", "nv-modeset-kernel.o_binary"), "GUEST-NVKMS-"+guestVer)
	h.AddFile(filepath.Join(kdir, "nvidia-drm", "nvidia-drm.Kbuild"), "obj-m += nvidia-drm.o\n")
	h.AddFile(filepath.Join(kdir, "nvidia-drm", "nvidia-drm-drv.c"), fakeGuestDRMC)

	h.AddFile(filepath.Join(targetDir, "libcuda.so."+guestVer), "LIBCUDA-"+guestVer)
	h.AddFile(filepath.Join(targetDir, "libnvidia-ptxjitcompiler.so."+guestVer), "PTX-"+guestVer)
	h.AddFile(filepath.Join(targetDir, "libnvidia-nvvm.so."+guestVer), "NVVM-"+guestVer)
	h.AddFile(filepath.Join(targetDir, "libnvidia-gpucomp.so."+guestVer), "GPUCOMP-"+guestVer)
	h.AddFile(filepath.Join(targetDir, "libGLX_nvidia.so."+guestVer), "GLX-"+guestVer)
	h.AddFile(filepath.Join(targetDir, "libEGL_nvidia.so."+guestVer), "EGL-"+guestVer)
	h.AddFile(filepath.Join(targetDir, "libnvidia-allocator.so."+guestVer), "ALLOC-"+guestVer)
	h.AddFile(filepath.Join(targetDir, "nvidia_drv.so"), "XORG-DRV-"+guestVer)
	h.AddFile(filepath.Join(targetDir, "libglxserver_nvidia.so."+guestVer), "XORG-GLX-"+guestVer)
	h.AddFile(filepath.Join(targetDir, "10_nvidia.json"), `{"file_format_version":"1.0.0"}`)
	h.AddFile(filepath.Join(targetDir, "nvidia-drm-outputclass.conf"), "Section \"OutputClass\"\n    Identifier \"nvidia\"\nEndSection\n")
}

func setupDriverBuildHost(h *sys.FakeHost, kernel, driverVer string) {
	h.Kernel = kernel
	h.AddFile("/lib/modules/"+kernel+"/build/Makefile", "all:\n")
	h.AddFile("/lib/modules/"+kernel+"/build/Module.symvers", "")
	h.AddFile("/lib/modules/"+kernel+"/updates/dkms/nvidia.ko", "STOCK_KO")
	h.AddFile("/lib/modules/"+kernel+"/updates/dkms/nvidia-vgpu-vfio.ko", "STOCK_VFIO_KO")
	h.AddFile("/usr/src/nvidia-"+driverVer+"/nvidia/nv-kernel.o_binary", "FAKE_NV_KERNEL_OBJ")
	h.AddFile("/usr/src/nvidia-"+driverVer+"/common/inc/nv-linux.h", fakeHostNVLinuxH)
	h.AddFile("/usr/src/nvidia-"+driverVer+"/nvidia/nv.c", fakeHostNVC)
	h.AddFile("/usr/src/nvidia-"+driverVer+"/nvidia/nv-pci.c", fakeHostNVPciC)
	h.AddFile("/usr/src/nvidia-"+driverVer+"/nvidia/os-interface.c", fakeHostOSInterfaceC)
	h.AddFile("/usr/src/nvidia-"+driverVer+"/nvidia-vgpu-vfio/nvidia-vgpu-vfio.c", fakeHostVGPUVFIOC)
	h.AddFile("/usr/src/nvidia-"+driverVer+"/nvidia-vgpu-vfio/vgpu-vfio-pci-core.c", fakeHostVGPUVFIOPciCoreC)
	h.AddFile("/usr/src/nvidia-"+driverVer+"/Makefile", "modules:\n")
	h.AddFile("/usr/src/nvidia-"+driverVer+"/Kbuild", "obj-m := nvidia.o\n")
	h.AddFile("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so."+driverVer, "STOCK_PLUGIN")
	h.AddSymlink("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so", "libnvidia-vgpu.so."+driverVer)
	h.AddFile("/etc/kernel/postinst.d/.keep", "")
	h.AddFile("/etc/kernel/header_postinst.d/.keep", "")
	h.AddFile("/etc/apt/apt.conf.d/.keep", "")
}

func newDriverExecHandler(h *sys.FakeHost, driverVer string) func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
	return func(_ []string, dir, name string, args []string) (sys.ExecResult, error) {
		switch name {
		case "sh":
			// Simulate NVIDIA host .run creating /usr/src/nvidia-<ver> and plugin.
			if len(args) > 0 && strings.Contains(args[0], "-vgpu-kvm.run") {
				h.AddFile("/usr/src/nvidia-"+driverVer+"/nvidia/nv-kernel.o_binary", "FAKE_NV_KERNEL_OBJ_"+driverVer)
				h.AddFile("/usr/src/nvidia-"+driverVer+"/common/inc/nv-linux.h", fakeHostNVLinuxH)
				h.AddFile("/usr/src/nvidia-"+driverVer+"/nvidia/nv.c", fakeHostNVC)
				h.AddFile("/usr/src/nvidia-"+driverVer+"/nvidia/nv-pci.c", fakeHostNVPciC)
				h.AddFile("/usr/src/nvidia-"+driverVer+"/nvidia/os-interface.c", fakeHostOSInterfaceC)
				h.AddFile("/usr/src/nvidia-"+driverVer+"/nvidia-vgpu-vfio/nvidia-vgpu-vfio.c", fakeHostVGPUVFIOC)
				h.AddFile("/usr/src/nvidia-"+driverVer+"/nvidia-vgpu-vfio/vgpu-vfio-pci-core.c", fakeHostVGPUVFIOPciCoreC)
				h.AddFile("/usr/src/nvidia-"+driverVer+"/Makefile", "modules:\n")
				h.AddFile("/usr/src/nvidia-"+driverVer+"/Kbuild", "obj-m := nvidia.o\n")
				h.AddFile("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so."+driverVer, "STOCK_PLUGIN_"+driverVer)
				h.AddSymlink("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so", "libnvidia-vgpu.so."+driverVer)
			}
			// Simulate Linux guest *-grid.run --extract-only --target <dir>.
			if len(args) >= 4 && strings.Contains(args[0], "-grid.run") && args[1] == "--extract-only" && args[2] == "--target" {
				guestVer := driver.ParseGridRunVersion(args[0])
				if guestVer == "" {
					guestVer = driverVer
				}
				populateFakeGridExtract(h, args[3], guestVer)
			}
			return sys.ExecResult{ExitCode: 0}, nil
		case "make":
			if strings.HasSuffix(dir, "/src/nvidia-modeset") {
				h.AddFile(filepath.Join(dir, "_out", "Linux_x86_64", "nv-modeset-kernel.o"), "OPEN_NVKMS_OBJ")
				return sys.ExecResult{ExitCode: 0}, nil
			}
			if dir != "" {
				h.AddFile(filepath.Join(dir, "nvidia.ko"), "BUILT_NVIDIA_KO_"+driverVer)
				h.AddFile(filepath.Join(dir, "nvidia-vgpu-vfio.ko"), "BUILT_VFIO_KO_"+driverVer)
				h.AddFile(filepath.Join(dir, "nvidia-modeset.ko"), "BUILT_MODESET")
				h.AddFile(filepath.Join(dir, "nvidia-drm.ko"), "BUILT_DRM")
				h.AddFile(filepath.Join(dir, "nvidia-uvm.ko"), "BUILT_UVM")
			}
			return sys.ExecResult{ExitCode: 0}, nil
		case "modinfo":
			for _, a := range args {
				if a == "license" {
					return sys.ExecResult{Stdout: "NVIDIA\n"}, nil
				}
			}
			return sys.ExecResult{Stdout: "vermagic: " + h.Kernel + "\n"}, nil
		case "depmod", "systemctl", "dkms", "ldconfig":
			return sys.ExecResult{ExitCode: 0}, nil
		case "xorriso":
			for i, a := range args {
				if a == "-o" && i+1 < len(args) {
					h.AddFile(args[i+1], "FAKE_ISO_IMAGE")
				}
			}
			return sys.ExecResult{ExitCode: 0}, nil
		case "dpkg-query":
			return sys.ExecResult{Stdout: "install ok installed\n"}, nil
		default:
			return sys.ExecResult{ExitCode: 0}, nil
		}
	}
}

func TestParseFlags_FlexibleOrderRelativePathsAndBareFRL(t *testing.T) {
	h := sys.NewFakeHost()
	h.Env["PWD"] = "/home/admin"
	h.AddFile("/home/admin/downloads/vgpu.zip", "zip")
	h.AddFile("/home/admin/nvkms/620.73.04.tar.gz", "tar")

	args := []string{
		"-y",
		"--bundle", "'./downloads/vgpu.zip'",
		"--gpu", "0000:01:00.0",
		"--vfs", "0000:01:00.0=4",
		"--nvkms-source=\"nvkms/620.73.04.tar.gz\"",
		"--fps-cap=off",
		"--scheduler", "best-effort",
		"--host-display", "desktop",
		"--host-cuda", "on",
		"--guest-tools=on",
		"--storage", "iso-store",
		"--download=off",
		"--mechanisms", "0000:01:00.0=livepatch,identity",
		"--accept-nvidia-license",
		"--stop-display-manager",
		"--dry-run",
	}

	f, err := ParseFlags(h, args)
	if err != nil {
		t.Fatalf("ParseFlags error: %v", err)
	}
	if !f.Yes {
		t.Fatalf("Yes = false, want true")
	}
	// UX10: relative & quoted paths resolved cleanly.
	if f.VGPUBundle != "/home/admin/downloads/vgpu.zip" {
		t.Fatalf("VGPUBundle = %q, want /home/admin/downloads/vgpu.zip", f.VGPUBundle)
	}
	if f.NVKMSSource != "/home/admin/nvkms/620.73.04.tar.gz" {
		t.Fatalf("NVKMSSource = %q, want /home/admin/nvkms/620.73.04.tar.gz", f.NVKMSSource)
	}
	// UX-D3: bare --fps-cap=off sets FRLGlobal.
	if f.FRLGlobal != config.FRLOff {
		t.Fatalf("FRLGlobal = %q, want off", f.FRLGlobal)
	}
	if f.HostDisplay == nil || *f.HostDisplay != config.HostDisplayDesktop {
		t.Fatalf("HostDisplay = %v, want desktop", f.HostDisplay)
	}
	if f.Storage != "iso-store" {
		t.Fatalf("Storage = %q, want iso-store", f.Storage)
	}
	if f.Download == nil || *f.Download {
		t.Fatalf("Download = %v, want false", f.Download)
	}
	bdf, _ := devices.ParsePF("0000:01:00.0")
	if f.ForceMechPerCard[bdf] != (devices.MechLivepatch | devices.MechIdentity) {
		t.Fatalf("ForceMech = %v, want livepatch,identity", f.ForceMechPerCard[bdf])
	}

	// Verify every removed legacy CLI flag is rejected (zero legacy aliases).
	removedFlags := [][]string{
		{"--vgpu-bundle", "/tmp/a.zip"},
		{"--no-prompt"},
		{"--frame-rate-cap=off"},
		{"--force-mech", "0000:01:00.0=identity"},
		{"--host-desktop=on"},
		{"--device", "0000:01:00.0"},
		{"--host-display=on"},
		{"--host-display=boot-gpu"},
	}
	for _, bad := range removedFlags {
		if _, err := ParseFlags(h, bad); err == nil {
			t.Errorf("removed legacy flag %v should be rejected", bad)
		}
	}
}

func TestUXD3_BareFPSCapAppliesToAllSelectedGPUs(t *testing.T) {
	h := sys.NewFakeHost()
	h.UID = 0
	addFakeGPU(h, "0000:01:00.0", 0x2684, true, 4)  // RTX 4090 (Ada)
	addFakeGPU(h, "0000:02:00.0", 0x2b85, false, 1) // RTX 5090 (Blackwell)
	// Existing config with per-card default override that bare --fps-cap=off must supersede.
	h.AddFile(config.DefaultConfigPath, "bdfs=0000:01:00.0,0000:02:00.0\nframe_rate_cap.0000:01:00.0=default\n")

	var out, errOut bytes.Buffer
	code := Run(context.Background(), h, &fakePatcher{}, []string{
		"--yes", "--dry-run", "--skip-driver", "--fps-cap=off",
	}, nil, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("exit code = %d, stderr=%s", code, errOut.String())
	}

	// Verify both GPUs show FRL cap = off in plan and reproducible command includes --fps-cap off.
	txt := out.String()
	if !strings.Contains(txt, "--fps-cap off") {
		t.Fatalf("expected reproducible command to include '--fps-cap off'; got:\n%s", txt)
	}
	flags, _ := ParseFlags(h, []string{"--fps-cap=off", "--skip-driver"})
	snap := detectHost(context.Background(), h, flags)
	plan, err := buildInitialPlan(h, snap, flags)
	if err != nil {
		t.Fatalf("buildInitialPlan: %v", err)
	}
	for _, bdf := range plan.Config.BDFs {
		if got := plan.Config.FRLFor(bdf); got != config.FRLOff {
			t.Fatalf("FRLFor(%s) = %q, want off", bdf, got)
		}
	}
}

func TestWizardTranscript_UX1_UX2_UX11_UX22(t *testing.T) {
	h := sys.NewFakeHost()
	h.TTY = true
	h.UID = 0
	h.Kernel = "6.8.12-4-pve"
	addFakeGPU(h, "0000:01:00.0", 0x2684, true, 4) // Ada RTX 4090
	// Installed host -> 4-item confirmation menu (exercises UX1 & UX11 & UX22).
	h.AddFile(config.DefaultConfigPath, "bdfs=0000:01:00.0\nvfs=4\nhost_display=console\n")
	h.AddFile("/usr/src/nvidia-620.70.04/Makefile", "modules:\n")
	h.AddFile("/usr/src/nvidia-620.70.04/Kbuild", "obj-m := nvidia.o\n")
	h.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv-kernel.o_binary", "OBJ")

	// Scripted transcript:
	// 1. "9" -> invalid input on 4-item menu -> UX1 must print "Please answer 1 to 4."
	// 2. "customise" -> UK spelling alias -> UX22 enters Customize!
	// 3. "" (keep VFs 4), "" (keep type auto), "" (keep scheduler best-effort), "n" (FRL cap stays default)
	// 4. "2" (3-state host display menu: Console only), "n" (CUDA off), "" (keep P2P default on)
	// 5. "y" (guest tools on)
	// 6. "" (Download? UX2 must show [y/N] because --download=off was passed! Enter keeps false)
	// 7. "" (local NVKMS path empty -> skip)
	// 8. "4" (Cancel cleanly without mutating)
	script := strings.Join([]string{
		"9",
		"customise",
		"",
		"",
		"",
		"n",
		"2",
		"n",
		"",
		"y",
		"",
		"",
		"4",
	}, "\n") + "\n"

	var out, errOut bytes.Buffer
	code := Run(context.Background(), h, &fakePatcher{}, []string{"--download=off", "--dry-run"}, strings.NewReader(script), &out, &errOut)
	if code != ExitOK {
		t.Fatalf("exit code = %d, stdout=%s, stderr=%s", code, out.String(), errOut.String())
	}

	txt := out.String()

	// UX1: 4-item menu invalid input says "1 to 4", NEVER "1, 2 or 4".
	if !strings.Contains(txt, "Please answer 1 to 4.") {
		t.Fatalf("UX1 failed: expected 'Please answer 1 to 4.' in output:\n%s", txt)
	}
	if strings.Contains(txt, "1, 2 or 4") {
		t.Fatalf("UX1 regression: found '1, 2 or 4' in output:\n%s", txt)
	}

	// UX2: --download=off must render dynamic [y/N] bracket (NOT hardcoded [Y/n]).
	if !strings.Contains(txt, "Download matching open-gpu-kernel-modules source if needed? [y/N]:") {
		t.Fatalf("UX2 failed: expected dynamic '[y/N]' prompt when --download=off; got:\n%s", txt)
	}

	// UX11: Before the first menu prompt, the GPU address must appear ONCE in the Your GPUs table (no duplicate pre-table loop).
	firstScreen, _, _ := strings.Cut(txt, "What would you like to do?")
	tablePart, _, _ := strings.Cut(firstScreen, "Hypervisor:")
	if count := strings.Count(tablePart, "0000:01:00.0"); count != 1 {
		t.Fatalf("UX11 failed: expected 0000:01:00.0 once in GPU table, got %d times:\n%s", count, tablePart)
	}

	// UX22: typing "customise" entered Customize (verified by reaching the VF count prompt).
	if !strings.Contains(txt, "VF count for 0000:01:00.0") {
		t.Fatalf("UX22 failed: 'customise' did not enter Customize flow:\n%s", txt)
	}
}

func TestWizardTranscript_UX3_UX4_UX10_RelativeQuotedBundleAndLicense(t *testing.T) {
	h := sys.NewFakeHost()
	h.TTY = true
	h.UID = 0
	h.Env["PWD"] = "/home/lab"
	addFakeGPU(h, "0000:01:00.0", 0x2b85, false, 1) // Blackwell RTX 5090

	// Put a 620 bundle at a relative path under /home/lab/dl/ (NOT auto-discovered by shallow scan).
	zipBytes := makeZipBundleBytes(t, "620.70.04", "620.73.04", "621.40")
	h.AddFileBytes("/home/lab/dl/NVIDIA-vGPU-21.1-KVM-620.70.04.zip", zipBytes, 0o644)

	// Scripted transcript on fresh host (no /var/lib/geforce-sriov/nvidia/LICENSE yet!):
	// 1. "1" (Apply this plan) -> prompts for missing bundle (UX3!)
	// 2. "'./dl/NVIDIA-vGPU-21.1-KVM-620.70.04.zip'" (UX10: relative path with drag-and-drop quotes!)
	// 3. "yes" (UX4: accepts NVIDIA license after seeing non-extracted instructions!)
	script := strings.Join([]string{
		"1",
		"'./dl/NVIDIA-vGPU-21.1-KVM-620.70.04.zip'",
		"yes",
	}, "\n") + "\n"

	var out, errOut bytes.Buffer
	code := Run(context.Background(), h, &fakePatcher{}, []string{"--dry-run"}, strings.NewReader(script), &out, &errOut)
	if code != ExitOK {
		t.Fatalf("exit code = %d, stdout=%s, stderr=%s", code, out.String(), errOut.String())
	}

	txt := out.String()
	// UX3: both vGPU 21.1 (both naming patterns) and 19.5 listed.
	for _, want := range []string{
		"NVIDIA-vGPU-21.1-KVM-620.70.04.zip",
		"NVIDIA-GRID-Linux-KVM-620.70.04-620.73.04-621.40.zip",
		"NVIDIA-GRID-Linux-KVM-580.159.01-580.159.03-582.53.zip",
	} {
		if !strings.Contains(txt, want) {
			t.Fatalf("UX3 failed: missing %q in output:\n%s", want, txt)
		}
	}

	// UX4: fresh host without LICENSE must NOT tell user LICENSE is at /var/lib/geforce-sriov/nvidia/LICENSE.
	if strings.Contains(txt, "/var/lib/geforce-sriov/nvidia/LICENSE") {
		t.Fatalf("UX4 failed: cited unextracted /var/lib/geforce-sriov/nvidia/LICENSE on fresh host:\n%s", txt)
	}
	if !strings.Contains(txt, "--extract-only") {
		t.Fatalf("UX4 failed: expected --extract-only hint when LICENSE is not yet extracted:\n%s", txt)
	}

	// UX10: relative quoted path resolved to canonical path and inspected cleanly.
	if !strings.Contains(txt, "/home/lab/dl/NVIDIA-vGPU-21.1-KVM-620.70.04.zip") {
		t.Fatalf("UX10 failed: relative quoted bundle path was not resolved:\n%s", txt)
	}

	// UX4 part 2: when /var/lib/geforce-sriov/nvidia/LICENSE DOES exist, cite it directly.
	h.AddFile("/var/lib/geforce-sriov/nvidia/LICENSE", "NVIDIA EULA")
	out.Reset()
	errOut.Reset()
	code = Run(context.Background(), h, &fakePatcher{}, []string{"--dry-run"}, strings.NewReader(script), &out, &errOut)
	if code != ExitOK {
		t.Fatalf("exit code (extracted license) = %d, stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "/var/lib/geforce-sriov/nvidia/LICENSE") {
		t.Fatalf("UX4 failed: expected /var/lib/geforce-sriov/nvidia/LICENSE when file exists:\n%s", out.String())
	}
}

func TestB1_620BundleNVKMSMatchingIgnoresKept580(t *testing.T) {
	var requestedPaths []string
	fakeTar := makeFakeNVKMSTarGz(t, "620.73.04")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestedPaths = append(requestedPaths, r.URL.Path)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(fakeTar)
	}))
	defer srv.Close()

	h := sys.NewFakeHost()
	h.UID = 0
	setupDriverBuildHost(h, "6.8.12-4-pve", "580.159.01")
	addFakeGPU(h, "0000:01:00.0", 0x2684, true, 4) // Ada boot GPU
	// Simulate an existing 580->620 upgrade with a kept 580.159.03 NVKMS tarball!
	h.AddFile("/var/lib/geforce-sriov/inputs/open-gpu-kernel-modules-580.159.03.tar.gz", "OLD_580")
	h.AddFile("/var/lib/geforce-sriov/inputs/index",
		"nvkms=/var/lib/geforce-sriov/inputs/open-gpu-kernel-modules-580.159.03.tar.gz\nnvkms_version=580.159.03\n")
	// Existing nvidia loaded so apply finishes cleanly at reboot-needed boundary.
	h.AddFile("/proc/modules", "nvidia 12345 0 - Live 0x0\n")

	bundlePath := "/root/NVIDIA-vGPU-21.1-KVM-620.70.04.zip"
	h.AddFileBytes(bundlePath, makeZipBundleBytes(t, "620.70.04", "620.73.04", "621.40"), 0o644)
	h.ExecEnvHandler = newDriverExecHandler(h, "620.70.04")

	patcher := &fakePatcher{}
	var out, errOut bytes.Buffer
	code := runWithOpts(context.Background(), h, patcher, []string{
		"--yes",
		"--bundle", bundlePath,
		"--host-display", "console",
		"--guest-tools", "off",
		"--accept-nvidia-license",
	}, nil, &out, &errOut, runtimeOpts{
		downloadOpts: bundle.DownloadOptions{
			Client:  srv.Client(),
			BaseURL: srv.URL,
		},
	})
	if code != ExitOK {
		t.Fatalf("exit code = %d, stdout=%s, stderr=%s", code, out.String(), errOut.String())
	}

	// B1 assertion: MUST have downloaded 620.73.04.tar.gz and NEVER 580.159.03!
	if len(requestedPaths) != 1 || requestedPaths[0] != "/620.73.04.tar.gz" {
		t.Fatalf("B1 failed: requested NVKMS paths = %v, want [/620.73.04.tar.gz]", requestedPaths)
	}
	kept, err := bundle.ReadKeptInputs(h, "")
	if err != nil {
		t.Fatalf("ReadKeptInputs: %v", err)
	}
	if kept.NVKMSVersion != "620.73.04" {
		t.Fatalf("kept NVKMSVersion = %q, want 620.73.04", kept.NVKMSVersion)
	}
	// Verify BuildRecord recorded 620.73.04 NVKMS version too.
	recData, err := h.ReadFile(config.DriverBuildPath)
	if err != nil {
		t.Fatalf("missing driver-build record: %v", err)
	}
	rec, err := config.ParseBuildRecord(recData)
	if err != nil {
		t.Fatalf("ParseBuildRecord: %v", err)
	}
	if rec.NVKMSVersion != "620.73.04" || rec.DriverVersion != "620.70.04" {
		t.Fatalf("BuildRecord = (driver=%s, nvkms=%s), want (620.70.04, 620.73.04)", rec.DriverVersion, rec.NVKMSVersion)
	}
}

func TestUX5_InPlaceUpgradeWithBackupAndPVESRIOVWarningOnReboot(t *testing.T) {
	h := sys.NewFakeHost()
	h.UID = 0
	h.LookPaths["qm"] = "/usr/sbin/qm"
	h.LookPaths["dpkg-query"] = "/usr/bin/dpkg-query"
	setupDriverBuildHost(h, "6.8.12-4-pve", "580.159.01")
	addFakeGPU(h, "0000:01:00.0", 0x2684, true, 4)

	// Older 0.5.1/580 installation with hand-edited config (whitespace + comment) + enabled pve-nvidia-sriov@.
	handEdited := "# my homelab notes\nbdfs = 0000:01:00.0\nvfs = 2\n"
	h.AddFile(config.DefaultConfigPath, handEdited)
	h.AddFile(config.DriverBuildPath, "kernel=6.8.12-4-pve\ndriver_version=580.159.01\n")
	h.AddFile("/proc/modules", "nvidia 12345 0 - Live 0x0\n")
	h.UnitsEnabled["pve-nvidia-sriov@0000:01:00.0.service"] = true

	bundlePath := "/root/NVIDIA-vGPU-21.1-KVM-620.70.04.zip"
	h.AddFileBytes(bundlePath, makeZipBundleBytes(t, "620.70.04", "620.73.04", "621.40"), 0o644)
	h.ExecEnvHandler = newDriverExecHandler(h, "620.70.04")

	var out, errOut bytes.Buffer
	code := Run(context.Background(), h, &fakePatcher{}, []string{
		"--yes",
		"--bundle", bundlePath,
		"--vfs", "4",
		"--guest-tools", "off",
		"--accept-nvidia-license",
	}, nil, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("in-place upgrade failed (exit %d): stderr=%s\nstdout=%s", code, errOut.String(), out.String())
	}

	// D192: hand-edited config backed up to .bak and replaced with canonical hook-compatible config.
	bak, err := h.ReadFile(config.DefaultConfigPath + ".bak")
	if err != nil {
		t.Fatalf("expected backup %s.bak: %v", config.DefaultConfigPath, err)
	}
	if string(bak) != handEdited {
		t.Fatalf("backup content mismatch: got %q, want %q", string(bak), handEdited)
	}
	newCfg, err := h.ReadFile(config.DefaultConfigPath)
	if err != nil {
		t.Fatalf("read written config: %v", err)
	}
	if !strings.Contains(string(newCfg), "bdfs=0000:01:00.0\n") || !strings.Contains(string(newCfg), "vfs=4\n") {
		t.Fatalf("written config not canonical:\n%s", string(newCfg))
	}

	// Systemd units installed.
	for _, unit := range []string{
		"/etc/systemd/system/geforce-sriov-livepatch.service",
		"/etc/systemd/system/geforce-sriov-activate.service",
		"/etc/systemd/system/geforce-sriov-activate-finish.service",
		"/etc/systemd/system/nvidia-vgpud.service.d/geforce-sriov.conf",
		"/etc/systemd/system/pve-guests.service.d/geforce-sriov.conf",
	} {
		if _, err := h.Stat(unit); err != nil {
			t.Fatalf("expected systemd unit %s: %v", unit, err)
		}
	}

	// UX5: reboot-needed exit MUST STILL print pve-nvidia-sriov@ warning and next steps!
	txt := out.String()
	if !strings.Contains(txt, "Reboot required before activation") {
		t.Fatalf("expected reboot notice when nvidia was already loaded:\n%s", txt)
	}
	if !strings.Contains(txt, "pve-nvidia-sriov@0000:01:00.0.service") ||
		!strings.Contains(txt, "systemctl disable --now pve-nvidia-sriov@0000:01:00.0.service") {
		t.Fatalf("UX5 failed: missing pve-nvidia-sriov@ warning on reboot-needed exit:\n%s", txt)
	}
	if !strings.Contains(txt, "q35/OVMF") || !strings.Contains(txt, "geforce-sriov vm attach") {
		t.Fatalf("UX5 failed: missing VM next steps on reboot-needed exit:\n%s", txt)
	}
}

func TestApplyImmediateActivationInProcess(t *testing.T) {
	h := sys.NewFakeHost()
	h.UID = 0
	h.LookPaths["virsh"] = "/usr/bin/virsh"
	h.LookPaths["xorriso"] = "/usr/bin/xorriso"
	h.LookPaths["dkms"] = "/usr/sbin/dkms"
	h.UnitsActive["nvidia-vgpud.service"] = true
	h.UnitsActive["nvidia-vgpu-mgr.service"] = true

	setupDriverBuildHost(h, "6.12.0-generic", "620.70.04")
	// Already has 4 VFs visible on Blackwell with ARI so no PCI remove/rescan needed.
	addFakeGPU(h, "0000:01:00.0", 0x2b85, false, 4)
	h.AddFile("/sys/bus/pci/devices/0000:01:00.0/ari_enabled", "1\n")
	// Add guest-tools source dir + kernel livepatch dir.
	h.AddFile("/usr/local/share/geforce-sriov/guest-tools/README.txt", "readme\n")
	h.AddFile("/usr/local/share/geforce-sriov/kernel/geforce_sriov.c", "/* lp */")
	h.AddFile("/usr/local/share/geforce-sriov/kernel/Kbuild", "obj-m := geforce_sriov.o\n")
	h.AddFile("/usr/local/share/geforce-sriov/kernel/Makefile", "all:\n")
	h.AddFile("/usr/local/share/geforce-sriov/kernel/dkms.conf", "PACKAGE_VERSION=@VERSION@\n")
	h.AddFile("/usr/local/share/geforce-sriov/include/gs_devices.h", "/* hdr */")

	// nvidia NOT loaded -> immediate in-process activate.Run!
	h.AddFile("/proc/modules", "")
	h.AddFile("/sys/devices/pci0000:00/0000:00:01.0/0000:01:00.0/driver_override", "\n")
	h.AddFile("/sys/bus/pci/drivers/nvidia/bind", "")
	h.AddFile("/sys/bus/pci/drivers/nvidia/unbind", "")
	h.WriteHook = func(resolvedPath string, data []byte) error {
		val := strings.TrimSpace(string(data))
		if strings.HasPrefix(resolvedPath, "/sys/bus/pci/drivers/") && strings.HasSuffix(resolvedPath, "/unbind") {
			if real, err := h.Realpath("/sys/bus/pci/devices/" + val); err == nil {
				_ = h.Remove(filepath.Join(real, "driver"))
			}
			return nil
		}
		if strings.HasPrefix(resolvedPath, "/sys/bus/pci/drivers/") && strings.HasSuffix(resolvedPath, "/bind") {
			drv := filepath.Base(filepath.Dir(resolvedPath))
			if real, err := h.Realpath("/sys/bus/pci/devices/" + val); err == nil {
				h.AddSymlink(filepath.Join(real, "driver"), "/sys/bus/pci/drivers/"+drv)
			}
			return nil
		}
		if resolvedPath == "/sys/bus/pci/drivers_probe" {
			if real, err := h.Realpath("/sys/bus/pci/devices/" + val); err == nil {
				if ov, err := sys.ReadTrimmed(h, filepath.Join(real, "driver_override")); err == nil && ov != "" {
					h.AddSymlink(filepath.Join(real, "driver"), "/sys/bus/pci/drivers/"+ov)
				}
			}
			return nil
		}
		if strings.HasSuffix(resolvedPath, "/sriov_numvfs") && val == "4" {
			pfReal := "/sys/devices/pci0000:00/0000:00:01.0/0000:01:00.0"
			h.AddFile(pfReal+"/nvidia/creatable_vgpu_types", "ID Type\n1001 NVIDIA-B-4Q\n")
			for i := 0; i < 4; i++ {
				vfBDF := fmt.Sprintf("0000:01:00.%d", i+4)
				vfDir := "/sys/bus/pci/devices/" + vfBDF
				h.AddFile(vfDir+"/vendor", "0x10de\n")
				h.AddFile(vfDir+"/driver_override", "\n")
				h.AddFile(vfDir+"/power/control", "auto\n")
				h.AddFile(vfDir+"/power/runtime_status", "active\n")
				h.AddFile(vfDir+"/nvidia/current_vgpu_type", "0\n")
				h.AddSymlink(vfDir+"/physfn", pfReal)
				h.AddSymlink(pfReal+fmt.Sprintf("/virtfn%d", i), vfDir)
			}
		}
		return nil
	}

	baseExec := newDriverExecHandler(h, "620.70.04")
	h.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
		if name == "modprobe" {
			if len(args) > 0 && args[0] == "pci-pf-stub" {
				h.AddFile("/sys/bus/pci/drivers/pci-pf-stub/bind", "")
				h.AddFile("/sys/bus/pci/drivers/pci-pf-stub/unbind", "")
			}
			if len(args) > 0 && args[0] == "nvidia" {
				pfReal := "/sys/devices/pci0000:00/0000:00:01.0/0000:01:00.0"
				h.AddSymlink(pfReal+"/driver", "/sys/bus/pci/drivers/nvidia")
				h.AddFile("/proc/modules", "nvidia 12345 0 - Live 0x0\n")
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}
		return baseExec(env, dir, name, args)
	}

	var out, errOut bytes.Buffer
	code := Run(context.Background(), h, &fakePatcher{}, []string{
		"--yes",
		"--vfs", "4",
		"--fps-cap=off",
	}, nil, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("immediate activation failed (exit %d): stderr=%s\nstdout=%s", code, errOut.String(), out.String())
	}

	txt := out.String()
	if !strings.Contains(txt, "Setup complete: SR-IOV vGPU is active.") {
		t.Fatalf("expected active completion message:\n%s", txt)
	}
	if !strings.Contains(txt, "Built combined guest-tools ISO at /var/lib/geforce-sriov/guest-tools.iso.") {
		t.Fatalf("expected non-Proxmox guest-tools ISO path in output:\n%s", txt)
	}
	// Verify retype units are NOT installed on type=auto cards even with --fps-cap=off,
	// because default_vgpu_params in nvidia-vgpu-vfio.ko injects frame_rate_limiter=0 and override_bar1_size=1 at VF creation!
	if _, err := h.Stat("/etc/systemd/system/geforce-sriov-retype.path"); err == nil {
		t.Fatalf("unexpected retype.path on type=auto card with --fps-cap=off")
	}
	nvConf, err := h.ReadFile(driver.ModprobeNvidiaPath)
	if err != nil || !strings.Contains(string(nvConf), `options nvidia_vgpu_vfio default_vgpu_params="0000:01:00.0=frame_rate_limiter=0,linux_interrupt_optimization=1,override_bar1_size=1"`) {
		t.Fatalf("expected default_vgpu_params in modprobe conf, got %q (err=%v)", string(nvConf), err)
	}
	// Verify VFs have power/control=on set by in-process activate.Run!
	if pwr, err := sys.ReadTrimmed(h, "/sys/bus/pci/devices/0000:01:00.4/power/control"); err != nil || pwr != "on" {
		t.Fatalf("VF0 power/control = %q (err=%v), want on", pwr, err)
	}
}

func TestRollingHeadersMetaHint(t *testing.T) {
	cases := []struct {
		name      string
		setupHost func(h *sys.FakeHost)
		installed bool
		wantPkg   string
		wantCmd   string
	}{
		{
			name: "Proxmox missing proxmox-default-headers",
			setupHost: func(h *sys.FakeHost) {
				h.Kernel = "6.8.12-4-pve"
				h.LookPaths["qm"] = "/usr/sbin/qm"
				h.LookPaths["dpkg-query"] = "/usr/bin/dpkg-query"
			},
			installed: false,
			wantPkg:   "proxmox-default-headers",
			wantCmd:   "apt install proxmox-default-headers",
		},
		{
			name: "Proxmox installed proxmox-default-headers",
			setupHost: func(h *sys.FakeHost) {
				h.Kernel = "6.8.12-4-pve"
				h.LookPaths["qm"] = "/usr/sbin/qm"
				h.LookPaths["dpkg-query"] = "/usr/bin/dpkg-query"
			},
			installed: true,
		},
		{
			name: "Debian missing linux-headers-amd64",
			setupHost: func(h *sys.FakeHost) {
				h.Kernel = "6.12.0-amd64"
				h.AddFile("/etc/os-release", "ID=debian\n")
				h.LookPaths["dpkg-query"] = "/usr/bin/dpkg-query"
			},
			installed: false,
			wantPkg:   "linux-headers-amd64",
			wantCmd:   "apt install linux-headers-amd64",
		},
		{
			name: "Ubuntu missing linux-headers-generic",
			setupHost: func(h *sys.FakeHost) {
				h.Kernel = "6.8.0-generic"
				h.AddFile("/etc/os-release", "ID=\"ubuntu\"\n")
				h.LookPaths["dpkg-query"] = "/usr/bin/dpkg-query"
			},
			installed: false,
			wantPkg:   "linux-headers-generic",
			wantCmd:   "apt install linux-headers-generic",
		},
		{
			name: "Fedora missing kernel-devel",
			setupHost: func(h *sys.FakeHost) {
				h.Kernel = "6.12.0-fc41"
				h.AddFile("/etc/os-release", "ID=fedora\n")
				h.LookPaths["rpm"] = "/usr/bin/rpm"
			},
			installed: false,
			wantPkg:   "kernel-devel",
			wantCmd:   "dnf install kernel-devel",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := sys.NewFakeHost()
			addFakeGPU(h, "0000:01:00.0", 0x2684, false, 4)
			tc.setupHost(h)
			h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
				if tc.installed {
					if name == "dpkg-query" {
						return sys.ExecResult{Stdout: "install ok installed\n", ExitCode: 0}, nil
					}
					return sys.ExecResult{ExitCode: 0}, nil
				}
				return sys.ExecResult{ExitCode: 1, Stderr: "not installed"}, fs.ErrNotExist
			}

			var out, errOut bytes.Buffer
			code := Run(context.Background(), h, &fakePatcher{}, []string{
				"--yes", "--dry-run", "--skip-driver",
			}, nil, &out, &errOut)
			if code != ExitOK {
				t.Fatalf("exit code = %d, stderr=%s", code, errOut.String())
			}

			txt := out.String()
			if tc.installed {
				if strings.Contains(txt, "Tip: install ") {
					t.Fatalf("unexpected headers tip when package is installed:\n%s", txt)
				}
			} else {
				if !strings.Contains(txt, tc.wantPkg) || !strings.Contains(txt, tc.wantCmd) {
					t.Fatalf("expected rolling headers tip mentioning %q and %q; got:\n%s", tc.wantPkg, tc.wantCmd, txt)
				}
			}
		})
	}
}

func TestUnlistedD193GPUWarningAndNonTTYRefusal(t *testing.T) {
	h := sys.NewFakeHost()
	h.TTY = false
	// Unlisted Blackwell PCI ID inside D193 range (0x2b00..0x2fff).
	addFakeGPU(h, "0000:03:00.0", 0x2bff, false, 1)

	var out, errOut bytes.Buffer
	code := Run(context.Background(), h, &fakePatcher{}, []string{"--skip-driver"}, nil, &out, &errOut)
	if code != ExitRefused {
		t.Fatalf("non-TTY without --yes: exit code = %d, want %d", code, ExitRefused)
	}
	if !strings.Contains(out.String(), "0000:03:00.0") || !strings.Contains(out.String(), "unlisted") {
		t.Fatalf("expected unlisted D193 GPU in table with warning:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "sudo geforce-sriov setup --yes") {
		t.Fatalf("expected reproducible command on non-TTY exit:\n%s", out.String())
	}
	if _, err := h.Stat(config.DefaultConfigPath); err == nil {
		t.Fatalf("non-TTY refusal must not write %s", config.DefaultConfigPath)
	}
}

func TestHelpUsageAndRootRefusal(t *testing.T) {
	h := sys.NewFakeHost()
	h.UID = 1000
	addFakeGPU(h, "0000:01:00.0", 0x2684, false, 4)

	var out, errOut bytes.Buffer
	if code := Run(context.Background(), h, &fakePatcher{}, []string{"--help"}, nil, &out, &errOut); code != ExitOK {
		t.Fatalf("--help exit = %d, want 0", code)
	}
	if !strings.Contains(out.String(), "--fps-cap") || !strings.Contains(out.String(), "ADDRESS=default follows the host scheduler again") {
		t.Fatalf("--help output missing expected options:\n%s", out.String())
	}

	out.Reset()
	errOut.Reset()
	if code := Run(context.Background(), h, &fakePatcher{}, []string{"--bogus-flag"}, nil, &out, &errOut); code != ExitUsage {
		t.Fatalf("unknown flag exit = %d, want %d", code, ExitUsage)
	}

	out.Reset()
	errOut.Reset()
	if code := Run(context.Background(), h, &fakePatcher{}, []string{"--yes", "--skip-driver"}, nil, &out, &errOut); code != ExitRefused {
		t.Fatalf("non-root exit = %d, want %d (stderr=%s)", code, ExitRefused, errOut.String())
	}
}

func TestCustomizeConvenienceFeatures(t *testing.T) {
	h := sys.NewFakeHost()
	h.TTY = true
	h.UID = 0
	h.Kernel = "6.8.12-4-pve"
	h.LookPaths["qm"] = "/usr/sbin/qm"
	h.Env["HOME"] = "/root"
	addFakeGPU(h, "0000:01:00.0", 0x2684, true, 4) // Ada RTX 4090

	// Provide /etc/geforce-sriov/vgpuConfig.xml so Customize shows inline Available types.
	h.AddFile("/etc/geforce-sriov/vgpuConfig.xml", `<vgpuconfig>
  <vgpuTypes>
    <vgpuType id="943" name="NVIDIA RTX6000Ada-4Q"><profileSize>0x100000000</profileSize></vgpuType>
  </vgpuTypes>
  <pgpus>
    <pgpu>
      <devId deviceId="0x26B1" subsystemId="0x100C"/>
      <supportedVgpu vgpuId="943"><maxVgpus>3</maxVgpus></supportedVgpu>
    </pgpu>
  </pgpus>
</vgpuconfig>`)

	// Provide Proxmox ISO storages via storage.cfg.
	h.AddFile("/etc/pve/storage.cfg", "dir: local\n\tcontent iso\nnfs: nas-iso\n\tcontent iso\n")

	// Provide TWO discoverable bundles in /root/Downloads so bundle picker appears in Customize!
	h.AddFileBytes("/root/Downloads/NVIDIA-GRID-Linux-KVM-580.159.01-580.159.03-582.53.zip", makeZipBundleBytes(t, "580.159.01", "580.159.03", "582.53"), 0o644)
	h.AddFileBytes("/root/Downloads/NVIDIA-vGPU-21.1-KVM-620.70.04.zip", makeZipBundleBytes(t, "620.70.04", "620.73.04", "621.40"), 0o644)

	// Script:
	// 1. "2" (Customize)
	// 2. "" (VFs), "" (type), "" (scheduler), "n" (FRL)
	// 3. "3" (Desktop 3-state host_display)
	// 4. "n" (CUDA), "" (keep P2P default on)
	// 5. "y" (guest tools), "2" (pick nas-iso from auto-detected Proxmox ISO storages)
	// 6. "2" (pick second bundle from discovered bundles)
	// 7. "y" (download NVKMS)
	// 8. "3" (Cancel cleanly)
	script := strings.Join([]string{
		"2",
		"",
		"",
		"",
		"n",
		"3",
		"n",
		"",
		"y",
		"2",
		"2",
		"y",
		"3",
	}, "\n") + "\n"

	var out, errOut bytes.Buffer
	code := Run(context.Background(), h, &fakePatcher{}, nil, strings.NewReader(script), &out, &errOut)
	if code != ExitOK {
		t.Fatalf("Customize convenience flow failed: code=%d stdout=%s stderr=%s", code, out.String(), errOut.String())
	}
	txt := out.String()
	for _, want := range []string{
		"Available types: 943 (4 GiB *)",
		"Off (dedicated vGPU host)",
		"Console only (TTY / framebuffer on boot GPU)",
		"Desktop (X11 / Wayland / OpenGL / Vulkan on boot GPU)",
		"Proxmox ISO storage:",
		"nas-iso",
		"NVIDIA vGPU software bundle:",
		"--host-display desktop",
		"--storage nas-iso",
	} {
		if !strings.Contains(txt, want) {
			t.Fatalf("Customize output missing %q:\n%s", want, txt)
		}
	}
}

func TestSetup_HostCUDAOnlySkipsNVKMSDownload(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	h := sys.NewFakeHost()
	h.UID = 0
	setupDriverBuildHost(h, "7.0.14-16-pve", "620.70.04")
	addFakeGPU(h, "0000:04:00.0", 0x2d04, false, 1) // Blackwell RTX 5060 Ti
	h.AddFile("/proc/modules", "nvidia 12345 0 - Live 0x0\n")

	bundlePath := "/root/NVIDIA-vGPU-21.1-KVM-620.70.04.zip"
	h.AddFileBytes(bundlePath, makeZipBundleBytes(t, "620.70.04", "620.73.04", "621.40"), 0o644)
	h.ExecEnvHandler = newDriverExecHandler(h, "620.70.04")

	var out, errOut bytes.Buffer
	code := runWithOpts(context.Background(), h, &fakePatcher{}, []string{
		"--yes",
		"--bundle", bundlePath,
		"--host-display", "off",
		"--host-cuda", "on",
		"--guest-tools", "off",
		"--accept-nvidia-license",
	}, nil, &out, &errOut, runtimeOpts{
		downloadOpts: bundle.DownloadOptions{
			Client:  srv.Client(),
			BaseURL: srv.URL,
		},
	})
	if code != ExitOK {
		t.Fatalf("HostCUDA-only setup failed (exit %d): stderr=%s\nstdout=%s", code, errOut.String(), out.String())
	}
	if hits != 0 {
		t.Fatalf("HostCUDA-only setup must NOT attempt NVKMS download; got %d HTTP hits", hits)
	}
	if _, err := h.Stat("/lib/modules/7.0.14-16-pve/updates/dkms/nvidia-uvm.ko"); err != nil {
		t.Fatalf("expected nvidia-uvm.ko installed: %v", err)
	}
	if _, err := h.Stat("/usr/lib/x86_64-linux-gnu/libcuda.so.620.73.04"); err != nil {
		t.Fatalf("expected libcuda.so.620.73.04 installed: %v", err)
	}
	recData, err := h.ReadFile(config.DriverBuildPath)
	if err != nil {
		t.Fatalf("read BuildRecord: %v", err)
	}
	rec, err := config.ParseBuildRecord(recData)
	if err != nil {
		t.Fatalf("parse BuildRecord: %v", err)
	}
	if !rec.ClientAccept {
		t.Fatalf("expected ClientAccept=true for HostCUDA-only build with 620.73.04 guest")
	}
}

func TestSetup_R620DisplayFallbackWhenGitHubNVKMS404(t *testing.T) {
	var requestedPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestedPaths = append(requestedPaths, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	h := sys.NewFakeHost()
	h.UID = 0
	setupDriverBuildHost(h, "7.0.14-16-pve", "620.70.04")
	addFakeGPU(h, "0000:03:00.0", 0x2704, true, 4) // Ada boot GPU
	h.AddFile("/proc/modules", "nvidia 12345 0 - Live 0x0\n")

	bundlePath := "/root/NVIDIA-vGPU-21.1-KVM-620.70.04.zip"
	h.AddFileBytes(bundlePath, makeZipBundleBytes(t, "620.70.04", "620.73.04", "621.40"), 0o644)
	h.ExecEnvHandler = newDriverExecHandler(h, "620.70.04")

	var out, errOut bytes.Buffer
	code := runWithOpts(context.Background(), h, &fakePatcher{}, []string{
		"--yes",
		"--bundle", bundlePath,
		"--host-display", "desktop",
		"--host-cuda", "on",
		"--guest-tools", "off",
		"--accept-nvidia-license",
	}, nil, &out, &errOut, runtimeOpts{
		downloadOpts: bundle.DownloadOptions{
			Client:  srv.Client(),
			BaseURL: srv.URL,
		},
	})
	if code != ExitOK {
		t.Fatalf("R620 display fallback failed (exit %d): stderr=%s\nstdout=%s", code, errOut.String(), out.String())
	}
	if len(requestedPaths) != 1 || requestedPaths[0] != "/620.73.04.tar.gz" {
		t.Fatalf("expected 1 attempt for /620.73.04.tar.gz, got %v", requestedPaths)
	}
	if !strings.Contains(out.String(), "using matching nvidia-modeset and nvidia-drm from the Linux guest driver package") {
		t.Fatalf("expected graceful fallback info message in stdout:\n%s", out.String())
	}
	for _, ko := range []string{"nvidia.ko", "nvidia-modeset.ko", "nvidia-drm.ko", "nvidia-uvm.ko"} {
		if _, err := h.Stat("/lib/modules/7.0.14-16-pve/updates/dkms/" + ko); err != nil {
			t.Fatalf("expected %s installed: %v", ko, err)
		}
	}
	if _, err := h.Stat("/usr/lib/xorg/modules/drivers/nvidia_drv.so"); err != nil {
		t.Fatalf("expected nvidia_drv.so installed for host desktop: %v", err)
	}
	if _, err := h.Stat("/usr/share/X11/xorg.conf.d/nvidia-drm-outputclass.conf"); err != nil {
		t.Fatalf("expected nvidia-drm-outputclass.conf installed for host desktop: %v", err)
	}
}

func TestSetup_DisplayOfflineFallbackWithBundle(t *testing.T) {
	h := sys.NewFakeHost()
	h.UID = 0
	setupDriverBuildHost(h, "7.0.14-16-pve", "620.70.04")
	addFakeGPU(h, "0000:03:00.0", 0x2704, true, 4)
	h.AddFile("/proc/modules", "nvidia 12345 0 - Live 0x0\n")

	bundlePath := "/root/NVIDIA-vGPU-21.1-KVM-620.70.04.zip"
	h.AddFileBytes(bundlePath, makeZipBundleBytes(t, "620.70.04", "620.73.04", "621.40"), 0o644)
	h.ExecEnvHandler = newDriverExecHandler(h, "620.70.04")

	var out, errOut bytes.Buffer
	code := Run(context.Background(), h, &fakePatcher{}, []string{
		"--yes",
		"--bundle", bundlePath,
		"--host-display", "console",
		"--download", "off",
		"--guest-tools", "off",
		"--accept-nvidia-license",
	}, nil, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("offline display setup with bundle failed (exit %d): stderr=%s\nstdout=%s", code, errOut.String(), out.String())
	}
	for _, ko := range []string{"nvidia.ko", "nvidia-modeset.ko", "nvidia-drm.ko"} {
		if _, err := h.Stat("/lib/modules/7.0.14-16-pve/updates/dkms/" + ko); err != nil {
			t.Fatalf("expected %s installed: %v", ko, err)
		}
	}
}

func TestSetup_SchedulerHostUseWarning(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	bwBDF, _ := devices.ParsePF("0000:04:00.0")

	makeHost := func() *sys.FakeHost {
		h := sys.NewFakeHost()
		h.UID = 0
		addFakeGPU(h, adaBDF.String(), 0x2704, false, 4)
		addFakeGPU(h, bwBDF.String(), 0x2d04, true, 32)
		return h
	}

	// 1. HostCUDA=on + equal-share on 04:00.0 emits warning for 04:00.0 only (not best-effort 03:00.0).
	h1 := makeHost()
	flags1, err := ParseFlags(h1, []string{
		"--yes", "--skip-driver", "--guest-tools", "off",
		"--host-cuda", "on",
		"--scheduler", "0000:03:00.0=best-effort",
		"--scheduler", "0000:04:00.0=equal-share",
	})
	if err != nil {
		t.Fatalf("ParseFlags: %v", err)
	}
	snap1 := detectHost(context.Background(), h1, flags1)
	plan1, err := buildInitialPlan(h1, snap1, flags1)
	if err != nil {
		t.Fatalf("buildInitialPlan: %v", err)
	}
	wantBW := "GPU 0000:04:00.0 uses equal-share scheduler; NVIDIA's host driver refuses host CUDA and host display contexts (error 401) under equal-share/fixed-share. Use --scheduler 0000:04:00.0=best-effort on GPUs that run host CUDA or display."
	var planBuf bytes.Buffer
	printPlan(&planBuf, snap1, plan1)
	if !strings.Contains(planBuf.String(), wantBW) {
		t.Fatalf("expected equal-share host CUDA warning in printPlan:\n%s", planBuf.String())
	}
	if strings.Contains(planBuf.String(), "GPU 0000:03:00.0 uses") {
		t.Fatalf("unexpected scheduler warning for best-effort GPU 0000:03:00.0:\n%s", planBuf.String())
	}

	// 2. Switching 04:00.0 back to best-effort clears the warning on re-render.
	plan1.Config.SchedulerPerCard[bwBDF] = config.SchedBestEffort
	planBuf.Reset()
	printPlan(&planBuf, snap1, plan1)
	if strings.Contains(planBuf.String(), schedulerHostUseWarnMarker) {
		t.Fatalf("expected scheduler warning cleared after switching to best-effort:\n%s", planBuf.String())
	}

	// 3. HostDisplay=console + fixed-share on boot GPU (04:00.0) is refused (D177) unless --force.
	h2 := makeHost()
	var out, errOut bytes.Buffer
	code := Run(context.Background(), h2, &fakePatcher{}, []string{
		"--yes", "--dry-run", "--skip-driver", "--guest-tools", "off",
		"--host-display", "console",
		"--scheduler", "0000:04:00.0=fixed-share",
	}, nil, &out, &errOut)
	if code != ExitRefused {
		t.Fatalf("expected ExitRefused for D177 boot display + fixed-share, got exit %d: stderr=%s\nstdout=%s", code, errOut.String(), out.String())
	}
	if !strings.Contains(errOut.String(), "Refusing fixed-share scheduler on boot display GPU 0000:04:00.0") {
		t.Fatalf("expected D177 refusal message, got stderr:\n%s", errOut.String())
	}

	// 3b. With --force, D177 refusal is overridden and the warning is printed in plan + closing.
	out.Reset()
	errOut.Reset()
	code = Run(context.Background(), h2, &fakePatcher{}, []string{
		"--yes", "--dry-run", "--force", "--skip-driver", "--guest-tools", "off",
		"--host-display", "console",
		"--scheduler", "0000:04:00.0=fixed-share",
	}, nil, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("dry-run with --force failed (exit %d): stderr=%s\nstdout=%s", code, errOut.String(), out.String())
	}
	wantFixed := "GPU 0000:04:00.0 uses fixed-share scheduler; NVIDIA's host driver refuses host CUDA and host display contexts (error 401) under equal-share/fixed-share. Use --scheduler 0000:04:00.0=best-effort on GPUs that run host CUDA or display."
	if !strings.Contains(out.String(), wantFixed) {
		t.Fatalf("expected fixed-share host display warning in Run output:\n%s", out.String())
	}

	// 3c. Per-card scoping: HostDisplay=desktop + HostCUDA=off + equal-share on NON-boot GPU (03:00.0)
	// must NOT refuse and must NOT emit a false-positive warning!
	h2b := makeHost()
	out.Reset()
	errOut.Reset()
	code = Run(context.Background(), h2b, &fakePatcher{}, []string{
		"--yes", "--dry-run", "--skip-driver", "--guest-tools", "off",
		"--host-display", "desktop",
		"--host-cuda", "off",
		"--scheduler", "0000:03:00.0=equal-share",
		"--scheduler", "0000:04:00.0=best-effort",
	}, nil, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("expected ExitOK for non-boot GPU equal-share under desktop display, got %d: stderr=%s", code, errOut.String())
	}
	if strings.Contains(out.String(), schedulerHostUseWarnMarker) {
		t.Fatalf("false-positive scheduler warning on non-boot GPU when HostCUDA=off:\n%s", out.String())
	}

	// 4. Neither HostCUDA nor HostDisplay enabled: no warning even with equal-share.
	h3 := makeHost()
	out.Reset()
	errOut.Reset()
	code = Run(context.Background(), h3, &fakePatcher{}, []string{
		"--yes", "--dry-run", "--skip-driver", "--guest-tools", "off",
		"--host-cuda", "off",
		"--host-display", "off",
		"--scheduler", "0000:04:00.0=equal-share",
	}, nil, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("dry-run (no host GPU use) failed (exit %d): %s", code, errOut.String())
	}
	if strings.Contains(out.String(), schedulerHostUseWarnMarker) {
		t.Fatalf("unexpected scheduler warning when host CUDA and display are off:\n%s", out.String())
	}
}

func TestSetup_GlobalSchedulerClearsPerCardOverrides(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	bwBDF, _ := devices.ParsePF("0000:04:00.0")

	makeHostWithConfig := func() *sys.FakeHost {
		h := sys.NewFakeHost()
		h.UID = 0
		addFakeGPU(h, adaBDF.String(), 0x2783, false, 4)
		addFakeGPU(h, bwBDF.String(), 0x2d04, true, 32)
		h.AddFile(config.DefaultConfigPath,
			"bdfs=0000:03:00.0,0000:04:00.0\n"+
				"scheduler.0000:04:00.0=equal-share\n")
		return h
	}

	// 1. Bare --scheduler best-effort clears existing per-card override for selected GPUs.
	h1 := makeHostWithConfig()
	flags1, err := ParseFlags(h1, []string{"--yes", "--skip-driver", "--scheduler", "best-effort"})
	if err != nil {
		t.Fatalf("ParseFlags: %v", err)
	}
	snap1 := detectHost(context.Background(), h1, flags1)
	plan1, err := buildInitialPlan(h1, snap1, flags1)
	if err != nil {
		t.Fatalf("buildInitialPlan: %v", err)
	}
	if _, stillSet := plan1.Config.SchedulerPerCard[bwBDF]; stillSet {
		t.Fatalf("expected global --scheduler best-effort to clear scheduler.%s, got %+v", bwBDF, plan1.Config.SchedulerPerCard)
	}
	if got := plan1.Config.SchedulerFor(bwBDF); got != config.SchedBestEffort {
		t.Fatalf("SchedulerFor(%s) = %s, want best-effort", bwBDF, got)
	}

	// 2. Passing both global --scheduler best-effort and explicit per-card override preserves the override.
	h2 := makeHostWithConfig()
	flags2, err := ParseFlags(h2, []string{
		"--yes", "--skip-driver",
		"--scheduler", "best-effort",
		"--scheduler", "0000:04:00.0=equal-share",
	})
	if err != nil {
		t.Fatalf("ParseFlags: %v", err)
	}
	snap2 := detectHost(context.Background(), h2, flags2)
	plan2, err := buildInitialPlan(h2, snap2, flags2)
	if err != nil {
		t.Fatalf("buildInitialPlan: %v", err)
	}
	if got := plan2.Config.SchedulerPerCard[bwBDF]; got != config.SchedEqualShare {
		t.Fatalf("expected explicit per-card override preserved, got %q (map=%+v)", got, plan2.Config.SchedulerPerCard)
	}
	if _, hasAda := plan2.Config.SchedulerPerCard[adaBDF]; hasAda {
		t.Fatalf("unexpected per-card override for %s: %+v", adaBDF, plan2.Config.SchedulerPerCard)
	}
}

func TestSetup_ForcePropagatesRebuildToDriverPrepare(t *testing.T) {
	kver := "7.0.14-16-pve"
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	h := sys.NewFakeHost()
	h.UID = 0
	h.Kernel = kver
	addFakeGPU(h, adaBDF.String(), 0x2783, false, 4)
	h.AddFile("/lib/modules/"+kver+"/build/Makefile", "all:\n")
	h.AddFile("/lib/modules/"+kver+"/build/Module.symvers", "")
	h.AddFile("/proc/modules", "nvidia 100 0 - Live 0x0\n")
	h.AddFile("/usr/src/nvidia-620.70.04/Makefile", "modules:\n")
	h.AddFile("/usr/src/nvidia-620.70.04/Kbuild", "obj-m := nvidia.o\n")
	h.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv-kernel.o_binary", "STOCK-OBJ")
	h.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv.c", fakeHostNVC)
	h.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv-pci.c", fakeHostNVPciC)
	h.AddFile("/usr/src/nvidia-620.70.04/nvidia/os-interface.c", fakeHostOSInterfaceC)
	h.AddFile("/usr/src/nvidia-620.70.04/nvidia-vgpu-vfio/nvidia-vgpu-vfio.c", fakeHostVGPUVFIOC)
	h.AddFile("/usr/src/nvidia-620.70.04/nvidia-vgpu-vfio/vgpu-vfio-pci-core.c", fakeHostVGPUVFIOPciCoreC)
	h.AddFileBytes("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so.620.70.04", []byte("STOCK-PLUGIN"), 0o755)
	h.AddSymlink("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so", "libnvidia-vgpu.so.620.70.04")
	h.AddFile("/lib/modules/"+kver+"/updates/dkms/nvidia.ko", "EXISTING-PATCHED-KO")
	h.AddFile("/lib/modules/"+kver+"/updates/dkms/nvidia-vgpu-vfio.ko", "EXISTING-PATCHED-VFIO-KO")
	existingSHA, _ := sys.FileSHA256(h, "/lib/modules/"+kver+"/updates/dkms/nvidia.ko")
	rec := config.BuildRecord{
		Kernel:              kver,
		DriverVersion:       "620.70.04",
		ModuleSHA256:        existingSHA,
		AdaPlacement:        true,
		AdaSlot:             true,
		VFCount:             false,
		VFCountCfg:          true,
		LiveMigration:       true,
		DCUnlocks:           true,
		HetShortfall:        true,
		OpenCScheduler:      false,
		GrCaps:              true,
		SourcePatchesSHA256: driver.ComputeSourcePatchesHash(config.Default(), "620.70.04", "", nil),
		P2P:                 config.P2POn,
		TypeTableRows:       driver.TypeTableRowsForMajor(620),
	}
	h.AddFileBytes(config.DriverBuildPath, config.FormatBuildRecord(rec), 0o644)
	h.AddFileBytes(config.DriverBuildPathForKernel(kver), config.FormatBuildRecord(rec), 0o644)
	h.AddFile(config.DefaultConfigPath, "bdfs=0000:03:00.0\nvfs=4\nguest_tools=off\n")
	h.LookPaths["dkms"] = "/usr/sbin/dkms"
	// Pre-populate matching livepatch sources in both share dir and /usr/src/geforce-sriov-<ver>.
	srcDir := "/usr/local/share/geforce-sriov"
	dstDir := "/usr/src/geforce-sriov-" + devices.Version
	h.AddFile(srcDir+"/kernel/geforce_sriov.c", "/* lp */\n")
	h.AddFile(srcDir+"/kernel/Kbuild", "obj-m := geforce_sriov.o\n")
	h.AddFile(srcDir+"/kernel/Makefile", "all:\n")
	h.AddFile(srcDir+"/kernel/dkms.conf", "PACKAGE_VERSION=\"@VERSION@\"\n")
	h.AddFile(srcDir+"/include/gs_devices.h", "/* hdr */\n")
	h.AddFile(dstDir+"/geforce_sriov.c", "/* lp */\n")
	h.AddFile(dstDir+"/Kbuild", "obj-m := geforce_sriov.o\n")
	h.AddFile(dstDir+"/Makefile", "all:\n")
	h.AddFile(dstDir+"/dkms.conf", fmt.Sprintf("PACKAGE_VERSION=\"%s\"\n", devices.Version))
	h.AddFile(dstDir+"/gs_devices.h", "/* hdr */\n")

	h.ExecEnvHandler = func(_ []string, dir, name string, args []string) (sys.ExecResult, error) {
		switch name {
		case "modinfo":
			return sys.ExecResult{Stdout: "NVIDIA\n"}, nil
		case "make":
			h.AddFile(filepath.Join(dir, "nvidia.ko"), "REBUILT-PATCHED-KO")
			h.AddFile(filepath.Join(dir, "nvidia-vgpu-vfio.ko"), "REBUILT-PATCHED-VFIO-KO")
			return sys.ExecResult{}, nil
		case "readelf":
			return sys.ExecResult{Stdout: "Build ID: deadbeef\n"}, nil
		default:
			return sys.ExecResult{}, nil
		}
	}

	hasDKMSForce := func(calls []sys.ExecCall, subcmd string) bool {
		for _, c := range calls {
			if c.Name == "dkms" && len(c.Args) > 0 && c.Args[0] == subcmd {
				for _, a := range c.Args {
					if a == "--force" {
						return true
					}
				}
			}
		}
		return false
	}

	// Without --force, setup hits the fast-path (PatchObject NOT called, DKMS not forced).
	p1 := &fakePatcher{}
	h.Calls = nil
	var out, errOut bytes.Buffer
	code := Run(context.Background(), h, p1, []string{"--yes", "--guest-tools", "off"}, nil, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("setup without --force failed (exit %d): stderr=%s", code, errOut.String())
	}
	if p1.patchCalls != 0 || !strings.Contains(out.String(), "already prepared") {
		t.Fatalf("expected fast-path without --force, got calls=%d stdout=%s", p1.patchCalls, out.String())
	}
	if hasDKMSForce(h.Calls, "build") || hasDKMSForce(h.Calls, "install") {
		t.Fatalf("unexpected --force on dkms without setup --force: calls=%+v", h.Calls)
	}

	// With --force, setup passes Rebuild: true and rebuilds nvidia.ko AND forces DKMS livepatch rebuild/install.
	p2 := &fakePatcher{}
	h.Calls = nil
	out.Reset()
	errOut.Reset()
	code = Run(context.Background(), h, p2, []string{"--yes", "--force", "--guest-tools", "off"}, nil, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("setup --force failed (exit %d): stderr=%s", code, errOut.String())
	}
	if p2.patchCalls != 1 {
		t.Fatalf("expected setup --force to rebuild (PatchObject calls=1), got %d (stdout=%s)", p2.patchCalls, out.String())
	}
	if !hasDKMSForce(h.Calls, "build") || !hasDKMSForce(h.Calls, "install") {
		t.Fatalf("expected setup --force to pass --force to dkms build and install, got calls=%+v", h.Calls)
	}
}

func TestSetup_MixedTU102VFCountClampWarning(t *testing.T) {
	geforceAdaBDF, _ := devices.ParsePF("0000:03:00.0")
	secondBDF, _ := devices.ParsePF("0000:04:00.0")

	makeMixedHost := func(secondDevID uint16, secondTotal int) *sys.FakeHost {
		h := sys.NewFakeHost()
		h.UID = 0
		addFakeGPU(h, geforceAdaBDF.String(), 0x2704, false, 1) // GeForce RTX 4080 (Ada, hw=1)
		addFakeGPU(h, secondBDF.String(), secondDevID, false, secondTotal)
		return h
	}

	// 1. Mixed GeForce Ada (hw=1, want=4) + Pro Ada (RTX 5000 Ada 0x26b2, hw=16, want=8)
	// with legacy --ari off emits warning (with --ari on, 1-byte vf-count-cfg avoids the 4-VF clamp).
	h1 := makeMixedHost(0x26b2, 16)
	flags1ARIOn, err := ParseFlags(h1, []string{
		"--yes", "--skip-driver", "--guest-tools", "off",
		"--vfs", "0000:03:00.0=4",
		"--vfs", "0000:04:00.0=8",
	})
	if err != nil {
		t.Fatalf("ParseFlags (ARI on): %v", err)
	}
	snap1ARIOn := detectHost(context.Background(), h1, flags1ARIOn)
	plan1ARIOn, err := buildInitialPlan(h1, snap1ARIOn, flags1ARIOn)
	if err != nil {
		t.Fatalf("buildInitialPlan (ARI on): %v", err)
	}
	var ariOnBuf bytes.Buffer
	printPlan(&ariOnBuf, snap1ARIOn, plan1ARIOn)
	if strings.Contains(ariOnBuf.String(), driver.VFCountClampWarnMarker) {
		t.Fatalf("unexpected legacy vf-count clamp warning when ARI=on (vf-count-cfg):\n%s", ariOnBuf.String())
	}

	flags1, err := ParseFlags(h1, []string{
		"--yes", "--skip-driver", "--guest-tools", "off",
		"--ari", "off",
		"--vfs", "0000:03:00.0=4",
		"--vfs", "0000:04:00.0=8",
	})
	if err != nil {
		t.Fatalf("ParseFlags: %v", err)
	}
	snap1 := detectHost(context.Background(), h1, flags1)
	plan1, err := buildInitialPlan(h1, snap1, flags1)
	if err != nil {
		t.Fatalf("buildInitialPlan: %v", err)
	}
	var planBuf bytes.Buffer
	printPlan(&planBuf, snap1, plan1)
	wantSub := "GPU 0000:04:00.0 requests 8 VFs, but 0000:03:00.0 requires the vf-count driver patch, which clamps TU102-HAL cards (Ampere/Ada) to 4 VFs in nvidia.ko; 0000:04:00.0 cannot exceed 4 VFs while paired with 0000:03:00.0 on the same host driver."
	if !strings.Contains(planBuf.String(), wantSub) {
		t.Fatalf("expected mixed TU102 vf-count warning in printPlan:\n%s", planBuf.String())
	}

	// 2. Lowering Pro Ada to 4 VFs clears the warning on re-render.
	plan1.Config.VFsPerCard[secondBDF] = 4
	planBuf.Reset()
	printPlan(&planBuf, snap1, plan1)
	if strings.Contains(planBuf.String(), driver.VFCountClampWarnMarker) {
		t.Fatalf("expected vf-count warning cleared when Pro Ada asks <= 4 VFs:\n%s", planBuf.String())
	}

	// 3. Lowering GeForce Ada to 1 VF (no vf-count patch needed) allows Pro Ada > 4 VFs without warning.
	plan1.Config.VFsPerCard[geforceAdaBDF] = 1
	plan1.Config.VFsPerCard[secondBDF] = 8
	planBuf.Reset()
	printPlan(&planBuf, snap1, plan1)
	if strings.Contains(planBuf.String(), driver.VFCountClampWarnMarker) {
		t.Fatalf("expected no vf-count warning when GeForce Ada asks 1 VF (vf-count not applied):\n%s", planBuf.String())
	}

	// 4. Mixed GeForce Ada (hw=1, want=4) + Pro Ampere (RTX A6000 0x2230, hw=16, want=8) emits warning with --ari off.
	h2 := makeMixedHost(0x2230, 16)
	var out, errOut bytes.Buffer
	code := Run(context.Background(), h2, &fakePatcher{}, []string{
		"--yes", "--dry-run", "--skip-driver", "--guest-tools", "off",
		"--ari", "off",
		"--vfs", "0000:03:00.0=4",
		"--vfs", "0000:04:00.0=8",
	}, nil, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("mixed GeForce Ada + Pro Ampere dry-run failed (exit %d): stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), driver.VFCountClampWarnMarker) {
		t.Fatalf("expected mixed GeForce Ada + Pro Ampere vf-count warning in Run output:\n%s", out.String())
	}

	// 5. Selecting only Pro Ada (--gpu 0000:04:00.0 --vfs 0000:04:00.0=8) emits NO warning.
	h3 := makeMixedHost(0x26b2, 16)
	out.Reset()
	errOut.Reset()
	code = Run(context.Background(), h3, &fakePatcher{}, []string{
		"--yes", "--dry-run", "--skip-driver", "--guest-tools", "off",
		"--gpu", "0000:04:00.0",
		"--vfs", "0000:04:00.0=8",
	}, nil, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("Pro Ada only dry-run failed (exit %d): stderr=%s", code, errOut.String())
	}
	if strings.Contains(out.String(), driver.VFCountClampWarnMarker) {
		t.Fatalf("unexpected vf-count warning when GeForce Ada is not selected:\n%s", out.String())
	}

	// 6. Mixed GeForce Ada (hw=1, want=4) + Blackwell (0x2d04, want=8) emits NO warning (Blackwell is not TU102-HAL).
	h4 := makeMixedHost(0x2d04, 32)
	out.Reset()
	errOut.Reset()
	code = Run(context.Background(), h4, &fakePatcher{}, []string{
		"--yes", "--dry-run", "--skip-driver", "--guest-tools", "off",
		"--vfs", "0000:03:00.0=4",
		"--vfs", "0000:04:00.0=8",
	}, nil, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("GeForce Ada + Blackwell dry-run failed (exit %d): stderr=%s", code, errOut.String())
	}
	if strings.Contains(out.String(), driver.VFCountClampWarnMarker) {
		t.Fatalf("unexpected vf-count warning for Blackwell paired with GeForce Ada:\n%s", out.String())
	}
}

func TestParseELFBuildIDNoteAndCheckRebootNeeded(t *testing.T) {
	// Real Linux /sys/module/nvidia/notes/.note.gnu.build-id raw ELF note bytes:
	// namesz=4, descsz=20, type=3 (NT_GNU_BUILD_ID), name="GNU\0", 20-byte SHA-1 desc.
	rawNote := []byte{
		0x04, 0x00, 0x00, 0x00,
		0x14, 0x00, 0x00, 0x00,
		0x03, 0x00, 0x00, 0x00,
		0x47, 0x4e, 0x55, 0x00,
		0x32, 0x49, 0x17, 0xee, 0xe9, 0xd1, 0x9d, 0x11, 0x38, 0x18,
		0x78, 0x9a, 0xa1, 0x6c, 0x6e, 0x85, 0x79, 0x9b, 0x6d, 0x25,
	}
	const wantID = "324917eee9d19d113818789aa16c6e85799b6d25"

	if got := parseELFBuildIDNote(rawNote); got != wantID {
		t.Fatalf("parseELFBuildIDNote(raw ELF note) = %q, want %q", got, wantID)
	}
	if got := parseELFBuildIDNote([]byte(strings.ToUpper(wantID) + "\n")); got != wantID {
		t.Fatalf("parseELFBuildIDNote(plain hex fallback) = %q, want %q", got, wantID)
	}
	if got := parseELFBuildIDNote([]byte{0x04, 0x00, 0x00, 0x00, 0x14, 0x00}); got != "" {
		t.Fatalf("parseELFBuildIDNote(truncated binary) = %q, want empty", got)
	}

	// Matching live ELF note vs BuildRecord.ModuleBuildID -> NO false reboot mismatch.
	fh := sys.NewFakeHost()
	fh.AddFile("/proc/modules", "nvidia 12345 0 - Live 0x0\n")
	fh.AddFileBytes("/sys/module/nvidia/notes/.note.gnu.build-id", rawNote, 0o444)
	prepMatch := &driver.PrepareResult{
		AlreadyPrepared: true,
		Record:          config.BuildRecord{ModuleBuildID: wantID},
	}
	if reboot, reason := checkRebootNeeded(fh, activate.LivepatchPlan{}, prepMatch, nil); reboot {
		t.Fatalf("expected no reboot when live ELF build-id matches record, got reboot=true (%s)", reason)
	}

	// Differing live ELF note vs BuildRecord.ModuleBuildID -> reboot required.
	prepDiff := &driver.PrepareResult{
		AlreadyPrepared: true,
		Record:          config.BuildRecord{ModuleBuildID: "dc4a6624d78e8a9a0ecc42dca30b6084c69e3799"},
	}
	if reboot, reason := checkRebootNeeded(fh, activate.LivepatchPlan{}, prepDiff, nil); !reboot || !strings.Contains(reason, "build-id differs") {
		t.Fatalf("expected build-id mismatch reboot, got reboot=%v reason=%q", reboot, reason)
	}
}

func makePCIACSConfig(capOff int, acsCtl uint16) []byte {
	cfg := make([]byte, 0x200)
	if capOff != 0x100 {
		// Standard extended cap at 0x100 (e.g. AER 0x0001, ver 1) linking to capOff.
		hdr := uint32(0x0001) | (1 << 16) | (uint32(capOff&0xffc) << 20)
		cfg[0x100] = byte(hdr)
		cfg[0x101] = byte(hdr >> 8)
		cfg[0x102] = byte(hdr >> 16)
		cfg[0x103] = byte(hdr >> 24)
	}
	// PCIe extended capability header at capOff: ID=0x000d (ACS), version=1, next=0
	cfg[capOff] = 0x0d
	cfg[capOff+1] = 0x00
	cfg[capOff+2] = 0x01
	cfg[capOff+3] = 0x00
	// ACSCtl at capOff+6 (little-endian uint16)
	cfg[capOff+6] = byte(acsCtl & 0xff)
	cfg[capOff+7] = byte(acsCtl >> 8)
	return cfg
}

func TestSetupP2PFlagsWarningsAndReproducibleCmd(t *testing.T) {
	fh := sys.NewFakeHost()
	// Parse valid and invalid --p2p flags.
	for _, mode := range []string{"off", "on", "cross"} {
		f, err := ParseFlags(fh, []string{"--p2p", mode})
		if err != nil || f.P2P == nil || *f.P2P != mode {
			t.Fatalf("ParseFlags(--p2p %s) = (%+v, %v)", mode, f.P2P, err)
		}
	}
	if _, err := ParseFlags(fh, []string{"--p2p", "bogus"}); err == nil {
		t.Fatalf("expected error for --p2p bogus")
	}

	// Build a 1-GPU host with 256 MiB BAR1 (ReBAR off) behind a bridge with ACS ReqRedir+CmpltRedir+UpstreamFwd at 0x110.
	h := sys.NewFakeHost()
	h.Kernel = "7.0.14-16-pve"
	bridgeDir := "/sys/devices/pci0000:00/0000:00:02.0"
	devDir := bridgeDir + "/0000:03:00.0"
	h.AddFileBytes(bridgeDir+"/config", makePCIACSConfig(0x110, 0x001d), 0o444)
	h.AddFile(devDir+"/vendor", "0x10de\n")
	h.AddFile(devDir+"/device", "0x2783\n")
	h.AddFile(devDir+"/class", "0x030000\n")
	// Line 0 = 16 MiB BAR0, Line 1 = 256 MiB BAR1 (ReBAR off!)
	h.AddFile(devDir+"/resource",
		"0x00000000f6000000 0x00000000f6ffffff 0x0000000000040200\n"+
			"0x00000000e0000000 0x00000000efffffff 0x000000000014220c\n")
	h.AddSymlink("/sys/bus/pci/devices/0000:03:00.0", devDir)

	var out, errOut bytes.Buffer
	code := Run(context.Background(), h, &fakePatcher{}, []string{"--yes", "--dry-run", "--skip-driver", "--p2p", "cross"}, nil, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("setup --p2p cross --dry-run failed: code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
	txt := out.String()
	for _, want := range []string{
		"P2P=cross",
		"only 1 GPU is selected",
		"BAR1 256 MiB (< 1 GiB)",
		"Note: upstream PCIe bridge 0000:00:02.0 (for GPU 0000:03:00.0) has ACS enabled (ReqRedir+CmpltRedir+UpstreamFwd)",
		"Type-2 BAR1 P2P works via the root complex with ACS enabled; disabling ACS in BIOS is optional for direct switch routing.",
		"--p2p cross",
		"Would patch host libcuda.so.*",
	} {
		if !strings.Contains(txt, want) {
			t.Fatalf("expected %q in setup --p2p cross output:\n%s", want, txt)
		}
	}
	if strings.Contains(txt, "Warning: [p2p] upstream PCIe bridge") || strings.Contains(txt, "disable ACS in BIOS or run") {
		t.Fatalf("unexpected loud ACS warning in setup --p2p cross output:\n%s", txt)
	}

	// Under D-DEFAULT-DC-WS, default p2p=on on a 1-GPU host omits --p2p from reproducible
	// command and suppresses noisy 1-GPU [p2p] warnings.
	out.Reset()
	errOut.Reset()
	code = Run(context.Background(), h, &fakePatcher{}, []string{"--yes", "--dry-run", "--skip-driver"}, nil, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("setup default p2p=on --dry-run failed: code=%d err=%s", code, errOut.String())
	}
	if strings.Contains(out.String(), "--p2p ") || strings.Contains(out.String(), "[p2p]") {
		t.Fatalf("expected default 1-GPU p2p=on to omit --p2p flag and suppress noisy [p2p] warnings:\n%s", out.String())
	}

	// Explicit --p2p on on a 1-GPU host DOES warn.
	out.Reset()
	errOut.Reset()
	code = Run(context.Background(), h, &fakePatcher{}, []string{"--yes", "--dry-run", "--skip-driver", "--p2p", "on"}, nil, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("setup explicit --p2p on --dry-run failed: code=%d err=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "only 1 GPU is selected") {
		t.Fatalf("expected 1-GPU P2P warning when --p2p on is passed explicitly:\n%s", out.String())
	}

	// When --p2p off, reproducible command emits --p2p off (since on is default) and zero [p2p] warnings.
	out.Reset()
	errOut.Reset()
	code = Run(context.Background(), h, &fakePatcher{}, []string{"--yes", "--dry-run", "--skip-driver", "--p2p", "off"}, nil, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("setup --p2p off --dry-run failed: code=%d err=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "--p2p off") {
		t.Fatalf("expected reproducible command to include '--p2p off' when overriding default p2p=on:\n%s", out.String())
	}
	if strings.Contains(out.String(), "[p2p]") {
		t.Fatalf("expected zero [p2p] warnings when p2p=off:\n%s", out.String())
	}
}

// TestSetupDryRunRejectsP2POnR580BundleAndInstalledHost detects the UX bug
// where setup --p2p on|cross --dry-run exited 0 on an R580 bundle or R580 host
// instead of rejecting R580 P2P up front with ExitRefused (3).
func TestSetupDryRunRejectsP2POnR580BundleAndInstalledHost(t *testing.T) {
	newTwoGPUHost := func() *sys.FakeHost {
		h := sys.NewFakeHost()
		h.Kernel = "7.0.14-16-pve"
		addFakeGPU(h, "0000:03:00.0", 0x2704, false, 4)
		addFakeGPU(h, "0000:04:00.0", 0x2b85, false, 4)
		return h
	}

	t.Run("r580-bundle-dry-run-refused", func(t *testing.T) {
		h := newTwoGPUHost()
		bundlePath := "/root/NVIDIA-GRID-Linux-KVM-580.159.01-580.159.03-582.53.zip"
		h.AddFileBytes(bundlePath, makeZipBundleBytes(t, "580.159.01", "580.159.03", "582.53"), 0o644)

		var out, errOut bytes.Buffer
		code := Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--p2p", "on", "--bundle", bundlePath, "--accept-nvidia-license", "--dry-run",
		}, nil, &out, &errOut)
		if code != ExitRefused {
			t.Fatalf("expected ExitRefused (3) for --p2p on with R580 bundle --dry-run, got %d (out=%s err=%s)",
				code, out.String(), errOut.String())
		}
		if !strings.Contains(errOut.String(), "R620+") || !strings.Contains(errOut.String(), "580.159.01") {
			t.Fatalf("expected R620+ error mentioning 580.159.01, got stderr=%q", errOut.String())
		}
		if _, err := h.Stat(config.DefaultConfigPath); err == nil {
			t.Fatalf("dry-run refusal must not write config")
		}
	})

	t.Run("r580-installed-host-dry-run-refused", func(t *testing.T) {
		h := newTwoGPUHost()
		setupDriverBuildHost(h, "7.0.14-16-pve", "580.159.01")

		var out, errOut bytes.Buffer
		code := Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--p2p", "cross", "--dry-run",
		}, nil, &out, &errOut)
		if code != ExitRefused {
			t.Fatalf("expected ExitRefused (3) for --p2p cross on installed R580 --dry-run, got %d (out=%s err=%s)",
				code, out.String(), errOut.String())
		}
		if !strings.Contains(errOut.String(), "R620+") || !strings.Contains(errOut.String(), "580.159.01") {
			t.Fatalf("expected R620+ error mentioning 580.159.01, got stderr=%q", errOut.String())
		}
	})

	t.Run("r620-bundle-dry-run-allowed", func(t *testing.T) {
		h := newTwoGPUHost()
		// Even when R580 is currently installed, switching to an R620 bundle with --p2p on is allowed.
		setupDriverBuildHost(h, "7.0.14-16-pve", "580.159.01")
		bundlePath := "/root/NVIDIA-vGPU-21.1-KVM-620.70.04.zip"
		h.AddFileBytes(bundlePath, makeZipBundleBytes(t, "620.70.04", "620.73.04", "621.40"), 0o644)

		var out, errOut bytes.Buffer
		code := Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--p2p", "on", "--bundle", bundlePath, "--accept-nvidia-license", "--dry-run",
		}, nil, &out, &errOut)
		if code != ExitOK {
			t.Fatalf("expected ExitOK (0) for --p2p on with R620 bundle --dry-run, got %d (out=%s err=%s)",
				code, out.String(), errOut.String())
		}
	})
}

func TestCheckRebootNeededModuleBlacklist(t *testing.T) {
	cases := []struct {
		name       string
		cmdline    string
		wantReboot bool
	}{
		{
			name:       "single-nvidia",
			cmdline:    "BOOT_IMAGE=/vmlinuz root=ZFS=rpool/ROOT/pve-1 module_blacklist=nvidia quiet",
			wantReboot: true,
		},
		{
			name:       "comma-list-with-nvidia",
			cmdline:    "BOOT_IMAGE=/vmlinuz module_blacklist=nouveau,nvidia,nvidia_drm quiet",
			wantReboot: true,
		},
		{
			name:       "pve-staging-blacklist-list",
			cmdline:    "BOOT_IMAGE=/vmlinuz module_blacklist=nvidia,nvidia_drm,nvidia_modeset,nvidia_uvm,nvidia_vgpu_vfio",
			wantReboot: true,
		},
		{
			name:       "multiple-module-blacklist-tokens",
			cmdline:    "BOOT_IMAGE=/vmlinuz module_blacklist=nouveau quiet module_blacklist=nvidia_drm,nvidia",
			wantReboot: true,
		},
		{
			name:       "hyphen-normalized-param-key",
			cmdline:    "BOOT_IMAGE=/vmlinuz module-blacklist=nouveau,nvidia quiet",
			wantReboot: true,
		},
		{
			name:       "quoted-module-blacklist",
			cmdline:    "BOOT_IMAGE=/vmlinuz module_blacklist=\"nouveau,nvidia,nvidia_drm\"",
			wantReboot: true,
		},
		{
			name:       "nouveau-and-nvidia-drm-only",
			cmdline:    "BOOT_IMAGE=/vmlinuz module_blacklist=nouveau,nvidia_drm quiet",
			wantReboot: false,
		},
		{
			name:       "nouveau-only",
			cmdline:    "BOOT_IMAGE=/vmlinuz module_blacklist=nouveau quiet",
			wantReboot: false,
		},
		{
			name:       "substring-non-matches",
			cmdline:    "BOOT_IMAGE=/vmlinuz module_blacklist=my_nvidia,nvidia_drm,nvidia-drm,nvidia2 foo_module_blacklist=nvidia",
			wantReboot: false,
		},
		{
			name:       "clean-cmdline",
			cmdline:    "BOOT_IMAGE=/vmlinuz root=ZFS=rpool/ROOT/pve-1 quiet intel_iommu=on iommu=pt",
			wantReboot: false,
		},
		{
			name:       "empty-cmdline",
			cmdline:    "",
			wantReboot: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/via-ProcCmdline", func(t *testing.T) {
			fh := sys.NewFakeHost()
			fh.ProcCmdline = tc.cmdline
			reboot, reason := checkRebootNeeded(fh, activate.LivepatchPlan{}, nil, nil)
			if reboot != tc.wantReboot {
				t.Fatalf("checkRebootNeeded(%q) = (%v, %q), want reboot=%v", tc.cmdline, reboot, reason, tc.wantReboot)
			}
			if tc.wantReboot && (!strings.Contains(reason, "nvidia") || !strings.Contains(reason, "module_blacklist")) {
				t.Fatalf("unexpected reboot reason %q for %q", reason, tc.cmdline)
			}
		})

		t.Run(tc.name+"/via-proc-cmdline-file", func(t *testing.T) {
			fh := sys.NewFakeHost()
			if tc.cmdline != "" {
				fh.AddFile("/proc/cmdline", tc.cmdline+"\n")
			}
			reboot, reason := checkRebootNeeded(fh, activate.LivepatchPlan{}, nil, nil)
			if reboot != tc.wantReboot {
				t.Fatalf("checkRebootNeeded(file %q) = (%v, %q), want reboot=%v", tc.cmdline, reboot, reason, tc.wantReboot)
			}
			if tc.wantReboot && (!strings.Contains(reason, "nvidia") || !strings.Contains(reason, "module_blacklist")) {
				t.Fatalf("unexpected reboot reason %q for file %q", reason, tc.cmdline)
			}
		})
	}
}

func TestSetupSkipsActivateWhenNvidiaBlacklistedInCmdline(t *testing.T) {
	h := sys.NewFakeHost()
	h.UID = 0
	h.ProcCmdline = "BOOT_IMAGE=/vmlinuz root=ZFS=rpool/ROOT/pve-1 module_blacklist=nvidia,nvidia_drm,nvidia_modeset,nvidia_uvm,nvidia_vgpu_vfio quiet"
	setupDriverBuildHost(h, "6.12.0-generic", "620.70.04")
	addFakeGPU(h, "0000:01:00.0", 0x2b85, false, 4)
	h.AddFile("/sys/bus/pci/devices/0000:01:00.0/ari_enabled", "1\n")
	h.AddFile("/proc/modules", "")

	baseExec := newDriverExecHandler(h, "620.70.04")
	modprobeCalled := false
	h.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
		if name == "modprobe" {
			modprobeCalled = true
			return sys.ExecResult{
				Stderr:   "modprobe: ERROR: could not insert 'nvidia': Operation not permitted\n",
				ExitCode: 1,
			}, fmt.Errorf("exit status 1")
		}
		return baseExec(env, dir, name, args)
	}

	var out, errOut bytes.Buffer
	code := Run(context.Background(), h, &fakePatcher{}, []string{
		"--yes",
		"--vfs", "4",
	}, nil, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("expected ExitOK (0) when nvidia is blacklisted in /proc/cmdline, got %d (stderr=%s\nstdout=%s)",
			code, errOut.String(), out.String())
	}
	if modprobeCalled {
		t.Fatalf("expected setup to skip live activation (modprobe) when nvidia is blacklisted in /proc/cmdline")
	}
	txt := out.String()
	if !strings.Contains(txt, "Reboot required before activation: the nvidia module is blacklisted in /proc/cmdline (module_blacklist)") {
		t.Fatalf("expected clear reboot-required notice in stdout:\n%s", txt)
	}
}

// TestSetup_BootDisplayOffWarning detects silent loss of local monitor output
// when a selected GPU has boot_vga=1 and host_display remains off (default).
func TestSetup_BootDisplayOffWarning(t *testing.T) {
	h := sys.NewFakeHost()
	h.Kernel = "7.0.14-16-pve"
	addFakeGPU(h, "0000:03:00.0", 0x2783, false, 4)
	addFakeGPU(h, "0000:04:00.0", 0x2d04, true, 4)

	// 1. Both GPUs selected with default host_display=off -> must warn for boot GPU 04:00.0 only.
	var out, errOut bytes.Buffer
	code := Run(context.Background(), h, &fakePatcher{}, []string{"--yes", "--dry-run", "--skip-driver"}, nil, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("setup --dry-run failed: code=%d err=%s", code, errOut.String())
	}
	txt := out.String()
	wantMsg := "GPU 0000:04:00.0 is the host boot display GPU, and host display is off; the local monitor will go blank after activation."
	if !strings.Contains(txt, wantMsg) {
		t.Fatalf("expected boot display off warning for 0000:04:00.0:\n%s", txt)
	}
	if !strings.Contains(txt, "--host-display console or --host-display desktop") {
		t.Fatalf("expected remediation hint in boot display off warning:\n%s", txt)
	}
	if strings.Contains(txt, "GPU 0000:03:00.0 is the host boot display GPU") {
		t.Fatalf("unexpected boot display off warning for non-boot GPU 0000:03:00.0:\n%s", txt)
	}

	// 2. Selecting only the non-boot GPU (03:00.0) with host_display=off -> no boot display warning.
	out.Reset()
	errOut.Reset()
	code = Run(context.Background(), h, &fakePatcher{}, []string{"--yes", "--dry-run", "--skip-driver", "--gpu", "0000:03:00.0"}, nil, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("setup --gpu 0000:03:00.0 failed: code=%d err=%s", code, errOut.String())
	}
	if strings.Contains(out.String(), bootDisplayOffWarnMarker) {
		t.Fatalf("unexpected boot display off warning when boot GPU is not selected:\n%s", out.String())
	}

	// 3. Enabling --host-display console or desktop clears the warning.
	for _, mode := range []string{"console", "desktop"} {
		out.Reset()
		errOut.Reset()
		code = Run(context.Background(), h, &fakePatcher{}, []string{"--yes", "--dry-run", "--skip-driver", "--host-display", mode}, nil, &out, &errOut)
		if code != ExitOK {
			t.Fatalf("setup --host-display %s failed: code=%d err=%s", mode, code, errOut.String())
		}
		if strings.Contains(out.String(), bootDisplayOffWarnMarker) {
			t.Fatalf("unexpected boot display off warning with --host-display %s:\n%s", mode, out.String())
		}
	}

	// 4. Plan output (printPlan) emits the warning once when host_display=off;
	// printClosing does NOT duplicate plan warnings (UX P0-1).
	if count := strings.Count(txt, wantMsg); count != 1 {
		t.Fatalf("expected boot display off warning exactly once in --yes --dry-run output, got %d:\n%s", count, txt)
	}
	snap := detectHost(context.Background(), h, Flags{SkipDriver: true, Yes: true})
	plan, err := buildInitialPlan(h, snap, Flags{SkipDriver: true, Yes: true})
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}
	var planBuf bytes.Buffer
	printPlan(&planBuf, snap, plan)
	if !strings.Contains(planBuf.String(), wantMsg) {
		t.Fatalf("expected boot display off warning in printPlan:\n%s", planBuf.String())
	}
	var closing bytes.Buffer
	printClosing(&closing, snap, plan, nil, true)
	if strings.Contains(closing.String(), bootDisplayOffWarnMarker) {
		t.Fatalf("printClosing should not duplicate boot display off warning already shown in printPlan:\n%s", closing.String())
	}

	// Toggle host display to console and re-sync warnings: warning clears in plan.
	plan.Config.HostDisplay = config.HostDisplayConsole
	syncBootDisplayOffWarnings(snap, plan)
	for _, w := range plan.Warnings {
		if strings.Contains(w, bootDisplayOffWarnMarker) {
			t.Fatalf("expected syncBootDisplayOffWarnings to clear warning when host_display=console, got %q", w)
		}
	}
	planBuf.Reset()
	printPlan(&planBuf, snap, plan)
	if strings.Contains(planBuf.String(), bootDisplayOffWarnMarker) {
		t.Fatalf("unexpected boot display off warning in printPlan with host_display=console:\n%s", planBuf.String())
	}
}

func TestSetupV060FlagsParseAndReproducibleRoundTrip(t *testing.T) {
	h := sys.NewFakeHost()
	addFakeGPU(h, "0000:03:00.0", 0x2783, false, 4)
	addFakeGPU(h, "0000:04:00.0", 0x2d04, false, 4)

	args := []string{
		"--yes", "--dry-run", "--skip-driver",
		"--ari", "off",
		"--vf-bar1", "off",
		"--vf-bar1", "0000:03:00.0=4g",
		"--vf-bar1", "0000:04:00.0=512m",
		"--live-migration", "off",
		"--dc-unlocks", "off",
		"--tensor-fp32", "off",
		"--mig", "off",
		"--openc-scheduler", "on",
		"--p2p", "cross",
	}
	f, err := ParseFlags(h, args)
	if err != nil {
		t.Fatalf("ParseFlags error: %v", err)
	}
	if !f.ARISet || f.ARI {
		t.Fatalf("ARI = (%v, set=%v), want (false, true)", f.ARI, f.ARISet)
	}
	if !f.VFBAR1Set || f.VFBAR1 != "off" {
		t.Fatalf("VFBAR1 = (%q, set=%v), want (off, true)", f.VFBAR1, f.VFBAR1Set)
	}
	b3, _ := devices.ParsePF("0000:03:00.0")
	b4, _ := devices.ParsePF("0000:04:00.0")
	if f.VFBAR1PerCard[b3] != "4g" || f.VFBAR1PerCard[b4] != "512m" {
		t.Fatalf("VFBAR1PerCard = %+v, want 03=4g, 04=512m", f.VFBAR1PerCard)
	}
	if !f.LiveMigrationSet || f.LiveMigration {
		t.Fatalf("LiveMigration = (%v, set=%v), want (false, true)", f.LiveMigration, f.LiveMigrationSet)
	}
	if !f.DCUnlocksSet || f.DCUnlocks {
		t.Fatalf("DCUnlocks = (%v, set=%v), want (false, true)", f.DCUnlocks, f.DCUnlocksSet)
	}
	if !f.TensorFP32Set || f.TensorFP32 {
		t.Fatalf("TensorFP32 = (%v, set=%v), want (false, true)", f.TensorFP32, f.TensorFP32Set)
	}
	if !f.MIGSet || f.MIG {
		t.Fatalf("MIG = (%v, set=%v), want (false, true)", f.MIG, f.MIGSet)
	}
	if !f.OpenCSchedulerSet || !f.OpenCScheduler {
		t.Fatalf("OpenCScheduler = (%v, set=%v), want (true, true)", f.OpenCScheduler, f.OpenCSchedulerSet)
	}
	if !f.P2PSet || f.P2P == nil || *f.P2P != config.P2PCross {
		t.Fatalf("P2P = (%v, set=%v), want (cross, true)", f.P2P, f.P2PSet)
	}

	snap := detectHost(context.Background(), h, f)
	plan, err := buildInitialPlan(h, snap, f)
	if err != nil {
		t.Fatalf("buildInitialPlan: %v", err)
	}
	cmd := FormatReproducibleCommand(plan)
	for _, want := range []string{
		"--ari off",
		"--vf-bar1 off",
		"--vf-bar1 0000:03:00.0=4g",
		"--vf-bar1 0000:04:00.0=512m",
		"--live-migration off",
		"--p2p cross",
		"--dc-unlocks off",
		"--tensor-fp32 off",
		"--mig off",
		"--openc-scheduler on",
	} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("reproducible command missing %q: %s", want, cmd)
		}
	}

	// Re-parse the emitted command flags and verify identical config round-trip!
	tokens := strings.Fields(cmd)[3:] // strip "sudo geforce-sriov setup"
	f2, err := ParseFlags(h, tokens)
	if err != nil {
		t.Fatalf("round-trip ParseFlags(%v): %v", tokens, err)
	}
	plan2, err := buildInitialPlan(h, snap, f2)
	if err != nil {
		t.Fatalf("round-trip buildInitialPlan: %v", err)
	}
	if plan2.Config.ARI != false || plan2.Config.VFBAR1 != "off" ||
		plan2.Config.VFBAR1For(b3) != "4g" || plan2.Config.VFBAR1For(b4) != "512m" ||
		plan2.Config.LiveMigration != false || plan2.Config.DCUnlocks != false ||
		plan2.Config.TensorFP32 != false ||
		plan2.Config.BlackwellMIG != false || !plan2.Config.OpenCScheduler || plan2.Config.P2PMode() != config.P2PCross {
		t.Fatalf("round-trip config mismatch: %+v", plan2.Config)
	}

	// Defaults omit all v0.6.0 override flags cleanly.
	fDef, err := ParseFlags(h, []string{"--yes", "--skip-driver"})
	if err != nil {
		t.Fatalf("default ParseFlags: %v", err)
	}
	planDef, err := buildInitialPlan(h, snap, fDef)
	if err != nil {
		t.Fatalf("default buildInitialPlan: %v", err)
	}
	cmdDef := FormatReproducibleCommand(planDef)
	for _, omit := range []string{"--ari", "--vf-bar1", "--live-migration", "--p2p", "--dc-unlocks", "--tensor-fp32", "--mig", "--openc-scheduler"} {
		if strings.Contains(cmdDef, omit) {
			t.Fatalf("default reproducible command should omit %q, got: %s", omit, cmdDef)
		}
	}

	// Invalid flag values rejected.
	for _, bad := range [][]string{
		{"--ari", "maybe"},
		{"--vf-bar1", "3g"},
		{"--vf-bar1", "0000:03:00.0=100m"},
		{"--live-migration", "yes"},
		{"--dc-unlocks", "1"},
		{"--tensor-fp32", "enabled"},
		{"--mig", "enabled"},
	} {
		if _, err := ParseFlags(h, bad); err == nil {
			t.Errorf("expected error for invalid flag %v", bad)
		}
	}
}

func TestSetupR580DefaultP2PGracefulSkipVsExplicitRefusal(t *testing.T) {
	newR580Host := func() (*sys.FakeHost, string) {
		h := sys.NewFakeHost()
		h.Kernel = "7.0.14-16-pve"
		addFakeGPU(h, "0000:03:00.0", 0x2704, false, 4)
		addFakeGPU(h, "0000:04:00.0", 0x2b85, false, 4)
		bundlePath := "/root/NVIDIA-GRID-Linux-KVM-580.159.01-580.159.03-582.53.zip"
		h.AddFileBytes(bundlePath, makeZipBundleBytes(t, "580.159.01", "580.159.03", "582.53"), 0o644)
		return h, bundlePath
	}

	t.Run("default-p2p-on-degrades-gracefully-on-r580", func(t *testing.T) {
		h, bundlePath := newR580Host()
		var out, errOut bytes.Buffer
		code := Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--bundle", bundlePath, "--accept-nvidia-license", "--dry-run",
		}, nil, &out, &errOut)
		if code != ExitOK {
			t.Fatalf("expected ExitOK for default P2P on R580, got %d (out=%s err=%s)", code, out.String(), errOut.String())
		}
		if !strings.Contains(out.String(), "disabling default P2P") {
			t.Fatalf("expected graceful R580 P2P disable note in stdout:\n%s", out.String())
		}
		if !strings.Contains(out.String(), "--p2p off") {
			t.Fatalf("expected closing reproducible command to reflect disabled --p2p off:\n%s", out.String())
		}
	})

	t.Run("explicit-p2p-cross-refused-on-r580", func(t *testing.T) {
		h, bundlePath := newR580Host()
		var out, errOut bytes.Buffer
		code := Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--p2p", "cross", "--bundle", bundlePath, "--accept-nvidia-license", "--dry-run",
		}, nil, &out, &errOut)
		if code != ExitRefused {
			t.Fatalf("expected ExitRefused for explicit --p2p cross on R580, got %d (err=%s)", code, errOut.String())
		}
		if !strings.Contains(errOut.String(), "R620+") {
			t.Fatalf("expected R620+ explanation in stderr:\n%s", errOut.String())
		}
	})
}

func TestSetupGap4ValidateForHostAndMixedSolver(t *testing.T) {
	t.Run("1-gpu-boot-display-plus-vf-types-refused", func(t *testing.T) {
		h := sys.NewFakeHost()
		addFakeGPU(h, "0000:03:00.0", 0x2704, true, 4)
		var out, errOut bytes.Buffer
		code := Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--dry-run", "--skip-driver",
			"--host-display", "console",
			"--vf-types", "0000:03:00.0=943,942",
		}, nil, &out, &errOut)
		if code != ExitRefused {
			t.Fatalf("expected ExitRefused for 1-GPU boot display + vf-types, got %d (err=%s)", code, errOut.String())
		}
		if !strings.Contains(errOut.String(), "CHID 0") {
			t.Fatalf("expected CHID 0 explanation, got stderr=%q", errOut.String())
		}
	})

	t.Run("2-gpu-boot-display-on-A-plus-vf-types-on-B-allowed", func(t *testing.T) {
		h := sys.NewFakeHost()
		addFakeGPU(h, "0000:03:00.0", 0x2704, true, 4)  // GPU A = boot GPU
		addFakeGPU(h, "0000:04:00.0", 0x2d04, false, 4) // GPU B = dedicated VM GPU
		var out, errOut bytes.Buffer
		code := Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--dry-run", "--skip-driver",
			"--host-display", "desktop",
			"--vf-types", "0000:04:00.0=1519,1518",
		}, nil, &out, &errOut)
		if code != ExitOK {
			t.Fatalf("expected ExitOK for 2-GPU boot display on A + vf-types on B, got %d (err=%s)", code, errOut.String())
		}
	})

	t.Run("2-gpu-boot-display-on-A-plus-vf-types-on-A-refused", func(t *testing.T) {
		h := sys.NewFakeHost()
		addFakeGPU(h, "0000:03:00.0", 0x2704, true, 4)  // GPU A = boot GPU
		addFakeGPU(h, "0000:04:00.0", 0x2d04, false, 4) // GPU B = non-boot
		var out, errOut bytes.Buffer
		code := Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--dry-run", "--skip-driver",
			"--host-display", "console",
			"--vf-types", "0000:03:00.0=943,942",
		}, nil, &out, &errOut)
		if code != ExitRefused {
			t.Fatalf("expected ExitRefused for vf-types on boot GPU A, got %d (err=%s)", code, errOut.String())
		}
	})

	t.Run("mixed-size-solver-fails-fast-when-xml-and-vram-available", func(t *testing.T) {
		h := sys.NewFakeHost()
		addFakeGPU(h, "0000:03:00.0", 0x2783, false, 4) // Ada 12 GiB
		h.AddFile(config.TypeTableRecordPath, "driver_version=620.70.04\nmemory_gib.0000:03:00.0=12\n")
		h.AddFile(config.StockVGPUConfigXML, `<?xml version="1.0" encoding="utf-8"?>
<vgpuconfig>
  <vgpuTypes>
    <vgpuType id="944" name="NVIDIA RTX6000Ada-8Q"><profileSize>0x200000000</profileSize><framebuffer>0x1e0000000</framebuffer><fbReservation>0x20000000</fbReservation></vgpuType>
    <vgpuType id="943" name="NVIDIA RTX6000Ada-4Q"><profileSize>0x100000000</profileSize><framebuffer>0xec000000</framebuffer><fbReservation>0x14000000</fbReservation></vgpuType>
    <vgpuType id="945" name="NVIDIA RTX6000Ada-12Q"><profileSize>0x300000000</profileSize><framebuffer>0x2d0000000</framebuffer><fbReservation>0x30000000</fbReservation></vgpuType>
  </vgpuTypes>
  <pgpus>
    <pgpu>
      <devId deviceId="0x26b1" subsystemId="0x0"/>
      <supportedVgpu vgpuId="944"><maxVgpus>6</maxVgpus></supportedVgpu>
      <supportedVgpu vgpuId="943"><maxVgpus>12</maxVgpus></supportedVgpu>
      <supportedVgpu vgpuId="945"><maxVgpus>4</maxVgpus></supportedVgpu>
    </pgpu>
  </pgpus>
</vgpuconfig>`)

		// Unpackable 16 GiB > 12 GiB -> fails fast via ValidateAndSolveMixedTypes.
		var out, errOut bytes.Buffer
		code := Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--dry-run", "--skip-driver",
			"--vf-types", "0000:03:00.0=944,944",
		}, nil, &out, &errOut)
		if code != ExitRefused {
			t.Fatalf("expected ExitRefused on infeasible mixed vf-types, got %d (out=%s err=%s)", code, out.String(), errOut.String())
		}
		if !strings.Contains(errOut.String(), "exceeding placement region 12 GiB") {
			t.Fatalf("expected actionable placement region error, got stderr=%q", errOut.String())
		}

		// Packable 8Q + 4Q on 12 GiB -> succeeds!
		out.Reset()
		errOut.Reset()
		code = Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--dry-run", "--skip-driver",
			"--vf-types", "0000:03:00.0=944,943",
		}, nil, &out, &errOut)
		if code != ExitOK {
			t.Fatalf("expected ExitOK for packable 8Q+4Q on 12 GiB, got %d (err=%s)", code, errOut.String())
		}
	})
}

func TestInstallSystemdUnits_RetypeInstalledOnlyForExplicitVFTypes(t *testing.T) {
	ctx := context.Background()
	bdf, _ := devices.ParsePF("0000:03:00.0")

	t.Run("type-auto-with-vfbar1-auto-does-not-install-retype", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.AddFile("/etc/systemd/system/geforce-sriov-retype.path", "stale")
		h.AddFile("/etc/systemd/system/geforce-sriov-retype.service", "stale")
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{bdf}
		cfg.FRL = config.FRLOff
		cfg.VFBAR1 = config.VFBAR1Auto

		var out bytes.Buffer
		if err := installSystemdUnits(ctx, h, HostSnapshot{}, cfg, activate.LivepatchPlan{}, "/usr/local/bin", defaultHookPath, &out); err != nil {
			t.Fatalf("installSystemdUnits: %v", err)
		}
		for _, u := range []string{
			"/etc/systemd/system/geforce-sriov-retype.path",
			"/etc/systemd/system/geforce-sriov-retype.service",
		} {
			if _, err := h.Stat(u); err == nil {
				t.Fatalf("expected %s removed on type=auto card (handled by nvidia-vgpu-vfio default_vgpu_params)", u)
			}
		}
	})

	t.Run("explicit-type-installs-retype", func(t *testing.T) {
		h := sys.NewFakeHost()
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{bdf}
		cfg.TypePerCard[bdf] = 943

		var out bytes.Buffer
		if err := installSystemdUnits(ctx, h, HostSnapshot{}, cfg, activate.LivepatchPlan{}, "/usr/local/bin", defaultHookPath, &out); err != nil {
			t.Fatalf("installSystemdUnits: %v", err)
		}
		for _, u := range []string{
			"/etc/systemd/system/geforce-sriov-retype.path",
			"/etc/systemd/system/geforce-sriov-retype.service",
		} {
			if _, err := h.Stat(u); err != nil {
				t.Fatalf("expected %s installed when explicit type is configured: %v", u, err)
			}
		}
	})
}

func TestCheckRebootNeeded_PCIBusSetOpsNoActiveVFsVsActiveVFs(t *testing.T) {
	bdf, _ := devices.ParsePF("0000:03:00.0")
	makeHost := func(numVFs string) (*sys.FakeHost, activate.LivepatchPlan) {
		h := sys.NewFakeHost()
		addFakeGPU(h, bdf.String(), 0x2783, false, 4)
		h.AddFile("/sys/devices/pci0000:00/0000:00:01.0/0000:03:00.0/sriov_numvfs", numVFs+"\n")
		h.AddFile("/proc/modules", "geforce_sriov 16384 0 - Live 0x0\n")
		// Mismatched live params: loaded with vfs=2, plan wants vfs=4.
		h.AddFile("/sys/module/geforce_sriov/parameters/bdfs", "0000:03:00.0\n")
		h.AddFile("/sys/module/geforce_sriov/parameters/vfs", "2\n")
		h.AddFile("/sys/module/geforce_sriov/parameters/ari", "Y\n")
		h.AddFile("/sys/module/geforce_sriov/parameters/msix", "Y\n")
		lpPlan := activate.LivepatchPlan{
			BDFs:         []devices.BDF{bdf},
			VFs:          4,
			ARI:          true,
			MSIX:         true,
			AnyLivepatch: true,
			CardPlans:    map[devices.BDF]devices.MechPlan{bdf: {UseLivepatch: true, LivepatchVFs: 4}},
		}
		return h, lpPlan
	}

	// sriov_numvfs == 0: clean modprobe -r + reload possible -> NO reboot required!
	h0, lp0 := makeHost("0")
	if reboot, reason := checkRebootNeeded(h0, lp0, nil, nil); reboot {
		t.Fatalf("expected NO reboot when sriov_numvfs==0 despite mismatched geforce_sriov params, got reboot=true (%s)", reason)
	}

	// sriov_numvfs > 0: active VFs present -> reboot required!
	h2, lp2 := makeHost("2")
	if reboot, reason := checkRebootNeeded(h2, lp2, nil, nil); !reboot || !strings.Contains(reason, "2 active VF") {
		t.Fatalf("expected reboot when sriov_numvfs==2 with mismatched geforce_sriov params, got reboot=%v reason=%q", reboot, reason)
	}
}

func TestWizardCustomizeAdvancedFeaturesTranscript(t *testing.T) {
	h := sys.NewFakeHost()
	h.TTY = true
	h.UID = 0
	addFakeGPU(h, "0000:03:00.0", 0x2783, false, 4) // Ada
	addFakeGPU(h, "0000:04:00.0", 0x2d04, false, 4) // Blackwell

	// Transcript:
	// 1. "2" (Customize)
	// 2. "y", "y" (keep both GPUs selected)
	// 3. GPU 1 (Ada): "", "", "", "n"
	// 4. GPU 2 (Blackwell): "", "", "", "n"
	// 5. Host display: "1" (Off), Host CUDA: "n"
	// 6. P2P (multi-GPU direct prompt, default is On [2]): "3" (Cross)
	// 7. Customize advanced features? "y"
	// 8. ARI: "n" (off), VF BAR1: "4g", LiveMig: "n" (off), DC unlocks: "n" (off), Tensor-FP32: "n" (off), Blackwell MIG: "n" (off)
	// 9. Guest tools: "n"
	// 10. Cancel: "3"
	script := strings.Join([]string{
		"2",
		"y", "y",
		"", "", "", "n",
		"", "", "", "n",
		"1", "n",
		"3",
		"y",
		"n", "4g", "n", "n", "n", "n",
		"n",
		"3",
	}, "\n") + "\n"

	var out, errOut bytes.Buffer
	code := Run(context.Background(), h, &fakePatcher{}, []string{"--skip-driver"}, strings.NewReader(script), &out, &errOut)
	if code != ExitOK {
		t.Fatalf("advanced customize transcript failed: code=%d stdout=%s stderr=%s", code, out.String(), errOut.String())
	}
	txt := out.String()
	for _, want := range []string{
		"On (default, same-generation Type 2 BAR1 P2P kernel patches)",
		"Features: ARI=off, VF-BAR1=4g, LiveMig=off, P2P=cross, DC-unlocks=off, Tensor-FP32=off, MIG=off",
		"--ari off",
		"--vf-bar1 4g",
		"--live-migration off",
		"--p2p cross",
		"--dc-unlocks off",
		"--tensor-fp32 off",
		"--mig off",
	} {
		if !strings.Contains(txt, want) {
			t.Fatalf("advanced customize output missing %q:\n%s", want, txt)
		}
	}
}

func TestInstallSystemdUnits_StopRetypeDisableLivepatchAndReportedUnits(t *testing.T) {
	ctx := context.Background()
	bdf, _ := devices.ParsePF("0000:03:00.0")

	t.Run("no-vf-params-stops-retype-before-remove-and-disables-livepatch", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.AddFile("/etc/systemd/system/geforce-sriov-retype.path", "stale")
		h.AddFile("/etc/systemd/system/geforce-sriov-retype.service", "stale")
		var cmds []string
		var retypeExistsAtStop bool
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			cmd := name + " " + strings.Join(args, " ")
			cmds = append(cmds, cmd)
			if name == "systemctl" && len(args) == 2 && args[0] == "stop" && args[1] == "geforce-sriov-retype.path" {
				_, err := h.Stat("/etc/systemd/system/geforce-sriov-retype.path")
				retypeExistsAtStop = (err == nil)
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{bdf}
		cfg.FRL = config.FRLDefault
		cfg.VFBAR1 = config.VFBAR1Off

		var out bytes.Buffer
		if err := installSystemdUnits(ctx, h, HostSnapshot{}, cfg, activate.LivepatchPlan{AnyLivepatch: false}, "/usr/local/bin", defaultHookPath, &out); err != nil {
			t.Fatalf("installSystemdUnits: %v", err)
		}
		if !retypeExistsAtStop {
			t.Fatalf("expected systemctl stop geforce-sriov-retype.path BEFORE removing unit file; cmds=%v", cmds)
		}
		foundDisable := false
		for _, c := range cmds {
			if c == "systemctl disable geforce-sriov-livepatch.service" {
				foundDisable = true
			}
		}
		if !foundDisable {
			t.Fatalf("expected systemctl disable geforce-sriov-livepatch.service when !AnyLivepatch; cmds=%v", cmds)
		}
		if strings.Contains(out.String(), "geforce-sriov-retype.path") {
			t.Fatalf("unexpected retype.path in installed units output when !HasAnyVFParams:\n%s", out.String())
		}
	})

	t.Run("explicit-vf-types-reports-retype-path-and-renders-updated-unit-descriptions", func(t *testing.T) {
		h := sys.NewFakeHost()
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{bdf}
		cfg.VFBAR1 = config.VFBAR1Auto
		cfg.TypePerCard[bdf] = 943

		var out bytes.Buffer
		if err := installSystemdUnits(ctx, h, HostSnapshot{}, cfg, activate.LivepatchPlan{AnyLivepatch: true}, "/usr/local/bin", defaultHookPath, &out); err != nil {
			t.Fatalf("installSystemdUnits: %v", err)
		}
		if !strings.Contains(out.String(), "geforce-sriov-retype.path") {
			t.Fatalf("expected geforce-sriov-retype.path in output:\n%s", out.String())
		}
		lpUnit, err := h.ReadFile("/etc/systemd/system/geforce-sriov-livepatch.service")
		if err != nil {
			t.Fatalf("read livepatch unit: %v", err)
		}
		if !strings.Contains(string(lpUnit), "load the SR-IOV PCI helper before udev") {
			t.Fatalf("expected updated PCI helper description in livepatch unit:\n%s", string(lpUnit))
		}
		retypePath, err := h.ReadFile("/etc/systemd/system/geforce-sriov-retype.path")
		if err != nil {
			t.Fatalf("read retype.path: %v", err)
		}
		if !strings.Contains(string(retypePath), "VF-BAR1") || !strings.Contains(string(retypePath), "override_bar1_size=1") {
			t.Fatalf("expected VF-BAR1 description in retype.path:\n%s", string(retypePath))
		}
		retypeSvc, err := h.ReadFile("/etc/systemd/system/geforce-sriov-retype.service")
		if err != nil {
			t.Fatalf("read retype.service: %v", err)
		}
		if !strings.Contains(string(retypeSvc), "VF-BAR1") || !strings.Contains(string(retypeSvc), "frame-rate cap") {
			t.Fatalf("expected VF-BAR1 and frame-rate cap in retype.service:\n%s", string(retypeSvc))
		}
	})
}

func TestSetup_NoDuplicateWarningsOrReproducibleCommand(t *testing.T) {
	h := sys.NewFakeHost()
	h.Kernel = "7.0.14-16-pve"
	addFakeGPU(h, "0000:03:00.0", 0x2783, true, 4)
	addFakeGPU(h, "0000:04:00.0", 0x2d04, false, 4)
	h.LookPaths["qm"] = "/usr/sbin/qm"
	h.AddSymlink("/etc/systemd/system/multi-user.target.wants/pve-nvidia-sriov@0000:03:00.0.service", "/usr/lib/systemd/system/pve-nvidia-sriov@.service")

	var out, errOut bytes.Buffer
	code := Run(context.Background(), h, &fakePatcher{}, []string{"--yes", "--dry-run", "--skip-driver"}, nil, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("setup --yes --dry-run failed: code=%d err=%s", code, errOut.String())
	}
	txt := out.String()
	if strings.Contains(txt, "Non-interactive command:") {
		t.Fatalf("expected Non-interactive command omitted when --yes/--dry-run:\n%s", txt)
	}
	if n := strings.Count(txt, "Reproducible command:"); n != 1 {
		t.Fatalf("expected Reproducible command exactly once, got %d:\n%s", n, txt)
	}
	if n := strings.Count(txt, bootDisplayOffWarnMarker); n != 1 {
		t.Fatalf("expected boot display off warning exactly once, got %d:\n%s", n, txt)
	}
	if !strings.Contains(txt, "WARN Proxmox unit pve-nvidia-sriov@0000:03:00.0.service") {
		t.Fatalf("expected post-apply pve-nvidia-sriov@ warning preserved in closing:\n%s", txt)
	}
}

func TestEnsureBooterFirmware_PlainLanguageFallbackAndFailClosed(t *testing.T) {
	h := sys.NewFakeHost()
	h.RootDir = t.TempDir()
	addFakeGPU(h, "0000:03:00.0", 0x2783, false, 4) // Ada
	// Supply a bogus local NVKMS source dir: booter.Extract must fail closed without failing setup.
	badSrc := t.TempDir()
	snap := detectHost(context.Background(), h, Flags{SkipDriver: true, NVKMSSource: badSrc})
	plan, err := buildInitialPlan(h, snap, Flags{SkipDriver: true, NVKMSSource: badSrc})
	if err != nil {
		t.Fatalf("buildInitialPlan: %v", err)
	}
	var out bytes.Buffer
	ensureBooterFirmware(h, snap, plan, "", &out)
	txt := out.String()
	if strings.Contains(txt, "pure-Go") {
		t.Fatalf("booter note must not contain developer jargon 'pure-Go':\n%s", txt)
	}
	for _, want := range []string{
		"Ada ARI booter firmware is not installed in /lib/firmware/geforce-sriov/booter",
		"fall back cleanly to 4 VFs",
		"--nvkms-source",
	} {
		if !strings.Contains(txt, want) {
			t.Fatalf("booter note missing %q:\n%s", want, txt)
		}
	}
}

func TestWizardPolish_PromptGatingDefaultsValidationLoopAndR580Hint(t *testing.T) {
	t.Run("blackwell-only-gates-ari-tensor-p2p-and-hostcuda-gates-nvkms", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.TTY = true
		h.UID = 0
		addFakeGPU(h, "0000:04:00.0", 0x2d04, false, 4) // 1x Blackwell
		// Customize:
		// 1. "2" (Customize)
		// 2. GPU 04:00.0: "99" (exceeds maxVFs -> rejected!), "4" (accepted), "", "1" (best-effort -> deletes per-card), "n" (FRL default -> deletes per-card)
		// 3. Host display: "1" (Off), Host CUDA: "y" (On — must NOT trigger NVKMS download prompt!)
		// 4. Advance features? "y" (must NOT mention ARI, Tensor-FP32, or P2P!)
		//    VF BAR1: "", LiveMig: "y", DC unlocks: "y", Blackwell MIG: "n"
		// 5. Guest tools: "n"
		// 6. Cancel: "3"
		script := strings.Join([]string{
			"2",
			"99", "4", "", "1", "n",
			"1", "y",
			"y",
			"", "y", "y", "n",
			"n",
			"3",
		}, "\n") + "\n"

		var out, errOut bytes.Buffer
		code := Run(context.Background(), h, &fakePatcher{}, nil, strings.NewReader(script), &out, &errOut)
		if code != ExitOK {
			t.Fatalf("blackwell customize failed: code=%d out=%s err=%s", code, out.String(), errOut.String())
		}
		txt := out.String()
		for _, want := range []string{
			"Invalid VF count:",
			"Customize advanced workstation/DC features (VF ReBAR, Live Migration, DC unlocks, Blackwell MIG)?",
			"Enable Blackwell Universal MIG",
		} {
			if !strings.Contains(txt, want) {
				t.Fatalf("expected %q in output:\n%s", want, txt)
			}
		}
		for _, forbid := range []string{
			"Enable PCIe ARI",
			"Unlock 2x FP32-accumulate",
			"Host GPU-to-GPU BAR1 P2P",
			"Download matching open-gpu-kernel-modules",
			"--scheduler 0000:04:00.0=best-effort",
			"--fps-cap 0000:04:00.0=default",
		} {
			if strings.Contains(txt, forbid) {
				t.Fatalf("unexpected prompt/flag %q in Blackwell-only HostCUDA transcript:\n%s", forbid, txt)
			}
		}
	})

	t.Run("all-gpus-deselected-prints-notice-and-validation-conflict-returns-to-menu", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.TTY = true
		h.UID = 0
		addFakeGPU(h, "0000:03:00.0", 0x2783, true, 4)  // Ada boot GPU
		addFakeGPU(h, "0000:04:00.0", 0x2d04, false, 4) // Blackwell

		// Transcript:
		// 1. "2" (Customize)
		// 2. Deselect both GPUs ("n", "n") -> must print notice and keep previous selection!
		// 3. GPU 1 (03:00.0 boot): "", "", "2" (equal-share -> conflicts with host_display=console!)
		// 4. GPU 2 (04:00.0): "", "", "1", "n"
		// 5. Host display: "2" (console), Host CUDA: "n", P2P: "2" (on), Adv: "n", Guest tools: "n"
		// 6. "1" (Apply) -> validation conflict MUST return to menu (NOT exit!)
		// 7. "3" (Cancel cleanly from menu!)
		script := strings.Join([]string{
			"2",
			"n", "n",
			"", "", "2",
			"", "", "1", "n",
			"2", "n", "2", "n", "n",
			"1",
			"3",
		}, "\n") + "\n"

		var out, errOut bytes.Buffer
		code := Run(context.Background(), h, &fakePatcher{}, []string{"--skip-driver"}, strings.NewReader(script), &out, &errOut)
		if code != ExitOK {
			t.Fatalf("expected ExitOK after conflict returned to menu and user canceled, got %d (out=%s err=%s)", code, out.String(), errOut.String())
		}
		txt := out.String()
		for _, want := range []string{
			"At least one GPU must stay selected; keeping previous selection.",
			"Cannot apply yet:",
			"Choose Customize to fix this setting, or Cancel to exit.",
			"Setup canceled; nothing changed.",
		} {
			if !strings.Contains(txt, want) {
				t.Fatalf("expected %q in output:\n%s", want, txt)
			}
		}
	})

	t.Run("r580-p2p-cross-refusal-hint-and-flags-help", func(t *testing.T) {
		h := sys.NewFakeHost()
		addFakeGPU(h, "0000:03:00.0", 0x2704, false, 4)
		addFakeGPU(h, "0000:04:00.0", 0x2b85, false, 4)
		bundlePath := "/root/NVIDIA-GRID-Linux-KVM-580.159.01-580.159.03-582.53.zip"
		h.AddFileBytes(bundlePath, makeZipBundleBytes(t, "580.159.01", "580.159.03", "582.53"), 0o644)

		var out, errOut bytes.Buffer
		code := Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--p2p", "cross", "--bundle", bundlePath, "--accept-nvidia-license", "--dry-run",
		}, nil, &out, &errOut)
		if code != ExitRefused {
			t.Fatalf("expected ExitRefused, got %d", code)
		}
		if !strings.Contains(errOut.String(), "(upgrade to an R620+ bundle or pass --p2p off)") {
			t.Fatalf("expected R620+/--p2p off hint in stderr:\n%s", errOut.String())
		}

		var helpBuf bytes.Buffer
		PrintHelp(&helpBuf)
		if !strings.Contains(helpBuf.String(), "(default or ADDR=default restores automatic choice)") {
			t.Fatalf("expected bare default mention in --type help:\n%s", helpBuf.String())
		}
	})
}

func buildSyntheticSetupLibCUDA(t *testing.T) []byte {
	t.Helper()
	const (
		ehdrSize  = 64
		phdrSize  = 56
		shdrSize  = 64
		textOff   = 0x1000
		gotOff    = 0x2000
		dynsymOff = 0x2100
		dynstrOff = 0x2200
		shstrOff  = 0x2300
		shoff     = 0x2400
		totalSz   = 0x2800
	)
	img := make([]byte, totalSz)
	le := binary.LittleEndian
	stubCanVA := uint64(textOff + 0x000)
	stubEnVA := uint64(textOff + 0x020)
	bCanVA := uint64(textOff + 0x040)
	bEnVA := uint64(textOff + 0x080)
	predVA := uint64(textOff + 0x100)

	le.PutUint64(img[gotOff:gotOff+8], bCanVA)
	le.PutUint64(img[gotOff+8:gotOff+16], bEnVA)

	writeStub := func(va, got uint64) {
		img[va] = 0xff
		img[va+1] = 0x15
		le.PutUint32(img[va+2:va+6], uint32(int32(got-(va+6))))
		img[va+6] = 0xc3
	}
	writeStub(stubCanVA, gotOff)
	writeStub(stubEnVA, gotOff+8)

	emitCall := func(at, target uint64) {
		img[at] = 0xe8
		le.PutUint32(img[at+1:at+5], uint32(int32(target-(at+5))))
		img[at+5] = 0xc3
	}
	emitCall(bCanVA, predVA)
	emitCall(bEnVA, predVA)

	pred := []byte{
		0xf3, 0x0f, 0x1e, 0xfa,
		0x49, 0x8b, 0x84, 0x24, 0x50, 0x0c, 0x00, 0x00,
		0x49, 0x8b, 0x95, 0x50, 0x0c, 0x00, 0x00,
		0x48, 0x39, 0xd0,
		0x74, 0x58,
		0x48, 0x81, 0xfa, 0xc8, 0x00, 0x00, 0x00, 0x75, 0x08,
		0x48, 0x3d, 0xc0, 0x00, 0x00, 0x00, 0x74, 0x47,
		0x48, 0x3d, 0xc8, 0x00, 0x00, 0x00, 0x75, 0x09,
		0x48, 0x81, 0xfa, 0xc0, 0x00, 0x00, 0x00, 0x74, 0x36,
		0x83, 0xe0, 0xf0,
		0x48, 0x3d, 0xf0, 0x00, 0x00, 0x00, 0x75, 0x13,
		0x83, 0xe2, 0xf0,
		0x48, 0x81, 0xfa, 0xf0, 0x00, 0x00, 0x00, 0x74, 0x1f,
		0xc3,
	}
	copy(img[predVA:], pred)

	var dynstr bytes.Buffer
	dynstr.WriteByte(0)
	canOff := uint32(dynstr.Len())
	dynstr.WriteString("cuDeviceCanAccessPeer\x00")
	enOff := uint32(dynstr.Len())
	dynstr.WriteString("cuCtxEnablePeerAccess\x00")
	copy(img[dynstrOff:], dynstr.Bytes())

	writeSym := func(idx int, nameOff uint32, val uint64) {
		off := dynsymOff + idx*24
		le.PutUint32(img[off:off+4], nameOff)
		img[off+4] = elf.ST_INFO(elf.STB_GLOBAL, elf.STT_FUNC)
		le.PutUint16(img[off+6:off+8], 1)
		le.PutUint64(img[off+8:off+16], val)
		le.PutUint64(img[off+16:off+24], 7)
	}
	writeSym(1, canOff, stubCanVA)
	writeSym(2, enOff, stubEnVA)

	var shstr bytes.Buffer
	shstr.WriteByte(0)
	addSh := func(s string) uint32 {
		o := uint32(shstr.Len())
		shstr.WriteString(s)
		shstr.WriteByte(0)
		return o
	}
	nText := addSh(".text")
	nGot := addSh(".got")
	nDynsym := addSh(".dynsym")
	nDynstr := addSh(".dynstr")
	nShstr := addSh(".shstrtab")
	copy(img[shstrOff:], shstr.Bytes())

	copy(img[0:4], []byte{0x7f, 'E', 'L', 'F'})
	img[4] = byte(elf.ELFCLASS64)
	img[5] = byte(elf.ELFDATA2LSB)
	img[6] = byte(elf.EV_CURRENT)
	le.PutUint16(img[16:18], uint16(elf.ET_DYN))
	le.PutUint16(img[18:20], uint16(elf.EM_X86_64))
	le.PutUint32(img[20:24], uint32(elf.EV_CURRENT))
	le.PutUint64(img[32:40], ehdrSize)
	le.PutUint64(img[40:48], shoff)
	le.PutUint16(img[52:54], ehdrSize)
	le.PutUint16(img[54:56], phdrSize)
	le.PutUint16(img[56:58], 1)
	le.PutUint16(img[58:60], shdrSize)
	le.PutUint16(img[60:62], 6)
	le.PutUint16(img[62:64], 5)

	ph := ehdrSize
	le.PutUint32(img[ph:ph+4], uint32(elf.PT_LOAD))
	le.PutUint32(img[ph+4:ph+8], uint32(elf.PF_R|elf.PF_X|elf.PF_W))
	le.PutUint64(img[ph+32:ph+40], totalSz)
	le.PutUint64(img[ph+40:ph+48], totalSz)
	le.PutUint64(img[ph+48:ph+56], 0x1000)

	writeShdr := func(idx int, name uint32, typ elf.SectionType, flags elf.SectionFlag, addr, off, size uint64, link, info uint32, entsz uint64) {
		base := shoff + idx*shdrSize
		le.PutUint32(img[base:base+4], name)
		le.PutUint32(img[base+4:base+8], uint32(typ))
		le.PutUint64(img[base+8:base+16], uint64(flags))
		le.PutUint64(img[base+16:base+24], addr)
		le.PutUint64(img[base+24:base+32], off)
		le.PutUint64(img[base+32:base+40], size)
		le.PutUint32(img[base+40:base+44], link)
		le.PutUint32(img[base+44:base+48], info)
		le.PutUint64(img[base+48:base+56], 8)
		le.PutUint64(img[base+56:base+64], entsz)
	}
	writeShdr(1, nText, elf.SHT_PROGBITS, elf.SHF_ALLOC|elf.SHF_EXECINSTR, textOff, textOff, 0x1000, 0, 0, 0)
	writeShdr(2, nGot, elf.SHT_PROGBITS, elf.SHF_ALLOC|elf.SHF_WRITE, gotOff, gotOff, 0x100, 0, 0, 8)
	writeShdr(3, nDynsym, elf.SHT_DYNSYM, elf.SHF_ALLOC, dynsymOff, dynsymOff, 3*24, 4, 1, 24)
	writeShdr(4, nDynstr, elf.SHT_STRTAB, elf.SHF_ALLOC, dynstrOff, dynstrOff, uint64(dynstr.Len()), 0, 0, 0)
	writeShdr(5, nShstr, elf.SHT_STRTAB, 0, 0, shstrOff, uint64(shstr.Len()), 0, 0, 0)
	return img
}

func TestSetup_HostCUDAOffWithCrossP2PAndHostModulesTransition(t *testing.T) {
	libCUDAELF := buildSyntheticSetupLibCUDA(t)

	newHost := func() (*sys.FakeHost, string) {
		h := sys.NewFakeHost()
		h.UID = 0
		setupDriverBuildHost(h, "7.0.14-16-pve", "620.70.04")
		addFakeGPU(h, "0000:03:00.0", 0x2704, true, 4)
		addFakeGPU(h, "0000:04:00.0", 0x2d04, false, 4)
		h.AddFile("/proc/modules", "nvidia 12345 0 - Live 0x0\n")

		bundlePath := "/root/NVIDIA-vGPU-21.1-KVM-620.70.04.zip"
		h.AddFileBytes(bundlePath, makeZipBundleBytes(t, "620.70.04", "620.73.04", "621.40"), 0o644)

		baseHandler := newDriverExecHandler(h, "620.70.04")
		h.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
			res, err := baseHandler(env, dir, name, args)
			if name == "sh" && len(args) >= 4 && strings.Contains(args[0], "-grid.run") && args[1] == "--extract-only" && args[2] == "--target" {
				// Replace placeholder libcuda.so with valid ELF matching LocateLibCUDACrossP2P.
				h.AddFileBytes(filepath.Join(args[3], "libcuda.so.620.73.04"), libCUDAELF, 0o755)
			}
			return res, err
		}
		return h, bundlePath
	}

	t.Run("host_cuda_on_p2p_cross_to_off_no_spurious_warning_and_cleans_modules", func(t *testing.T) {
		h, bundlePath := newHost()

		// Step 1: Enable host-cuda, host-display desktop, and p2p cross.
		var out1, err1 bytes.Buffer
		rc1 := Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--bundle", bundlePath, "--accept-nvidia-license",
			"--download", "off",
			"--host-cuda", "on", "--host-display", "desktop", "--p2p", "cross",
			"--guest-tools", "off",
		}, nil, &out1, &err1)
		if rc1 != ExitOK {
			t.Fatalf("setup ON failed (rc=%d): stderr=%s\nstdout=%s", rc1, err1.String(), out1.String())
		}
		libPath := "/usr/lib/x86_64-linux-gnu/libcuda.so.620.73.04"
		if !driver.HasActiveLibCUDACrossP2PBackup(h, "") {
			t.Fatalf("expected active libcuda cross-gen P2P backup after --p2p cross")
		}
		for _, ko := range []string{"nvidia-uvm.ko", "nvidia-modeset.ko", "nvidia-drm.ko"} {
			if _, err := h.Stat("/lib/modules/7.0.14-16-pve/updates/dkms/" + ko); err != nil {
				t.Fatalf("expected %s installed: %v", ko, err)
			}
		}

		// Step 2: Transition to --host-cuda off --host-display off --p2p off.
		var out2, err2 bytes.Buffer
		rc2 := Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--bundle", bundlePath, "--accept-nvidia-license",
			"--host-cuda", "off", "--host-display", "off", "--p2p", "off",
			"--guest-tools", "off",
		}, nil, &out2, &err2)
		if rc2 != ExitOK {
			t.Fatalf("setup OFF failed (rc=%d): stderr=%s\nstdout=%s", rc2, err2.String(), out2.String())
		}
		if strings.Contains(out2.String(), "changed since install") || strings.Contains(err2.String(), "changed since install") {
			t.Fatalf("spurious 'changed since install' warning emitted when reverting geforce-sriov-managed libcuda.so:\nstdout:\n%s\nstderr:\n%s",
				out2.String(), err2.String())
		}
		if _, err := h.Stat(libPath); err == nil {
			t.Fatalf("expected %s cleanly removed on --host-cuda off", libPath)
		}
		if driver.HasActiveLibCUDACrossP2PBackup(h, "") {
			t.Fatalf("expected libcuda cross-gen P2P backup cleared on --p2p off")
		}
		for _, ko := range []string{"nvidia-uvm.ko", "nvidia-modeset.ko", "nvidia-drm.ko"} {
			if _, err := h.Stat("/lib/modules/7.0.14-16-pve/updates/dkms/" + ko); err == nil {
				t.Fatalf("expected geforce-sriov-installed %s removed on --host-cuda off --host-display off", ko)
			}
		}
	})

	t.Run("genuinely_user_modified_libcuda_still_protected_on_host_cuda_off", func(t *testing.T) {
		h, bundlePath := newHost()

		var out1, err1 bytes.Buffer
		rc1 := Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--bundle", bundlePath, "--accept-nvidia-license",
			"--host-cuda", "on", "--host-display", "off", "--p2p", "off",
			"--guest-tools", "off",
		}, nil, &out1, &err1)
		if rc1 != ExitOK {
			t.Fatalf("setup ON failed (rc=%d): stderr=%s\nstdout=%s", rc1, err1.String(), out1.String())
		}

		// User replaces libcuda.so with their own custom build.
		libPath := "/usr/lib/x86_64-linux-gnu/libcuda.so.620.73.04"
		h.AddFile(libPath, "USER-CUSTOM-LIBCUDA-BINARY")

		var out2, err2 bytes.Buffer
		rc2 := Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--bundle", bundlePath, "--accept-nvidia-license",
			"--host-cuda", "off", "--host-display", "off", "--p2p", "off",
			"--guest-tools", "off",
		}, nil, &out2, &err2)
		if rc2 != ExitOK {
			t.Fatalf("setup OFF failed (rc=%d): stderr=%s\nstdout=%s", rc2, err2.String(), out2.String())
		}
		if _, err := h.Stat(libPath); err != nil {
			t.Fatalf("genuinely user-modified %s must be preserved!", libPath)
		}
		if !strings.Contains(out2.String(), "kept "+libPath+" (changed since install)") {
			t.Fatalf("expected 'changed since install' warning for genuinely user-modified libcuda.so, got:\n%s", out2.String())
		}
	})
}

func TestSetupStaleARIOffAutoOverrideAndExplicitRefusal(t *testing.T) {
	adaBDF := "0000:03:00.0"

	t.Run("inherited_ari_off_auto_flips_on_vfs_gt_4", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.UID = 0
		addFakeGPU(h, adaBDF, 0x2783, false, 1) // GeForce RTX 4070 SUPER (Ada, hwTotalVFs=1)
		h.AddFile(config.DefaultConfigPath, "bdfs=0000:03:00.0\nvfs=4\nari=off\n")

		var out, errOut bytes.Buffer
		rc := Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--dry-run", "--skip-driver", "--guest-tools", "off",
			"--vfs", "8",
		}, nil, &out, &errOut)
		if rc != ExitOK {
			t.Fatalf("expected ExitOK when inherited ari=off auto-flips for --vfs 8, got rc=%d stderr=%s", rc, errOut.String())
		}
		txt := out.String()
		if !strings.Contains(txt, "Features: ARI=on") {
			t.Fatalf("expected ARI=on in plan summary after auto-override, got:\n%s", txt)
		}
		if !strings.Contains(txt, "existing config had ari=off; automatically enabling ari=on") {
			t.Fatalf("expected auto-override notice in output, got:\n%s", txt)
		}
	})

	t.Run("explicit_ari_off_with_vfs_gt_4_returns_ExitRefused", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.UID = 0
		addFakeGPU(h, adaBDF, 0x2783, false, 1) // GeForce RTX 4070 SUPER (Ada, hwTotalVFs=1)

		var out, errOut bytes.Buffer
		rc := Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--dry-run", "--skip-driver", "--guest-tools", "off",
			"--ari", "off", "--vfs", "8",
		}, nil, &out, &errOut)
		if rc != ExitRefused {
			t.Fatalf("expected ExitRefused (%d) for explicit --ari off --vfs 8, got rc=%d stdout=%s stderr=%s", ExitRefused, rc, out.String(), errOut.String())
		}
		if !strings.Contains(errOut.String(), "--ari off cannot be combined with >4 VFs") {
			t.Fatalf("expected clear refusal reason in stderr, got:\n%s", errOut.String())
		}
	})
}
