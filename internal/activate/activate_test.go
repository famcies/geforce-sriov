package activate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	geforcesriov "github.com/noon-at-cgn/geforce-sriov"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// --- FakeHost PCI / NVIDIA test helpers ---

const (
	resourceBothAssigned = "" +
		"0x00000000fb000000 0x00000000fbffffff 0x0000000000040200\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x00000000fc000000 0x00000000fcffffff 0x0000000000040200\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n"

	resourceVFBarsUnassigned = "" +
		"0x00000000fb000000 0x00000000fbffffff 0x0000000000040200\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n"

	resourceBAR0Unassigned = "" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n" +
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n"
)

type fakeCardSpec struct {
	bdf         string
	bridgeBDF   string
	deviceID    uint16
	bootVGA     bool
	hasSRIOV    bool
	totalVFs    int
	numVFs      int
	hwTotalVFs  int
	ariCapable  bool
	driver      string
	resource    string
	companions  []struct{ bdf, driver string }
	sriovOffset int
	sriovStride int
}

func makeConfigWithSRIOV(hwTotalVFs uint16) []byte {
	cfg := make([]byte, 0x200)
	if hwTotalVFs > 0 {
		// Extended capability at 0x100: ID=0x0010 (SR-IOV), next=0
		cfg[0x100] = 0x10
		cfg[0x101] = 0x00
		cfg[0x10e] = byte(hwTotalVFs & 0xff)
		cfg[0x10f] = byte(hwTotalVFs >> 8)
	}
	return cfg
}

func makeBridgeConfig(ariFwd bool) []byte {
	cfg := make([]byte, 256)
	cfg[0x06] = 0x10 // Status: Capabilities List
	cfg[0x34] = 0x40 // Cap pointer
	cfg[0x40] = 0x10 // PCIe capability
	if ariFwd {
		cfg[0x40+0x24] = 1 << 5 // DevCap2 ARI Forwarding Supported
	}
	return cfg
}

func addFakeCard(fh *sys.FakeHost, s fakeCardSpec) {
	bdf, err := devices.ParseBDF(s.bdf)
	if err != nil {
		panic(err)
	}
	bridge := s.bridgeBDF
	if bridge == "" {
		bridge = fmt.Sprintf("0000:00:%02x.0", bdf.Bus)
	}
	bridgeDir := fmt.Sprintf("/sys/devices/pci0000:00/%s", bridge)
	realDevDir := fmt.Sprintf("%s/%s", bridgeDir, s.bdf)
	devLink := fmt.Sprintf("/sys/bus/pci/devices/%s", s.bdf)

	fh.AddFileBytes(filepath.Join(bridgeDir, "config"), makeBridgeConfig(s.ariCapable), 0o644)
	fh.AddFile(filepath.Join(bridgeDir, "power", "control"), "auto\n")
	fh.AddFile(filepath.Join(bridgeDir, "pci_bus", bdf.BusString(), "rescan"), "")

	fh.AddSymlink(devLink, realDevDir)
	fh.AddFile(filepath.Join(realDevDir, "vendor"), "0x10de\n")
	fh.AddFile(filepath.Join(realDevDir, "device"), fmt.Sprintf("0x%04x\n", s.deviceID))
	fh.AddFile(filepath.Join(realDevDir, "class"), "0x030000\n")
	fh.AddFile(filepath.Join(realDevDir, "d3cold_allowed"), "1\n")
	fh.AddFile(filepath.Join(realDevDir, "power", "control"), "auto\n")
	fh.AddFile(filepath.Join(realDevDir, "driver_override"), "\n")
	fh.AddFile(filepath.Join(realDevDir, "remove"), "")
	if s.bootVGA {
		fh.AddFile(filepath.Join(realDevDir, "boot_vga"), "1\n")
	} else {
		fh.AddFile(filepath.Join(realDevDir, "boot_vga"), "0\n")
	}
	res := s.resource
	if res == "" {
		res = resourceBothAssigned
	}
	fh.AddFile(filepath.Join(realDevDir, "resource"), res)
	fh.AddFileBytes(filepath.Join(realDevDir, "config"), makeConfigWithSRIOV(uint16(s.hwTotalVFs)), 0o644)

	if s.hasSRIOV {
		fh.AddFile(filepath.Join(realDevDir, "sriov_totalvfs"), fmt.Sprintf("%d\n", s.totalVFs))
		fh.AddFile(filepath.Join(realDevDir, "sriov_numvfs"), fmt.Sprintf("%d\n", s.numVFs))
		off := s.sriovOffset
		if off == 0 {
			off = 4
		}
		stride := s.sriovStride
		if stride == 0 {
			stride = 1
		}
		fh.AddFile(filepath.Join(realDevDir, "sriov_offset"), fmt.Sprintf("%d\n", off))
		fh.AddFile(filepath.Join(realDevDir, "sriov_stride"), fmt.Sprintf("%d\n", stride))
	}
	if s.ariCapable {
		fh.AddFile(filepath.Join(realDevDir, "ari_enabled"), "1\n")
	}
	if s.driver != "" {
		fh.AddSymlink(filepath.Join(realDevDir, "driver"), "/sys/bus/pci/drivers/"+s.driver)
		fh.AddFile(fmt.Sprintf("/sys/bus/pci/drivers/%s/unbind", s.driver), "")
		fh.AddFile(fmt.Sprintf("/sys/bus/pci/drivers/%s/bind", s.driver), "")
	}

	for _, comp := range s.companions {
		cReal := fmt.Sprintf("%s/%s", bridgeDir, comp.bdf)
		fh.AddSymlink(fmt.Sprintf("/sys/bus/pci/devices/%s", comp.bdf), cReal)
		fh.AddFile(filepath.Join(cReal, "vendor"), "0x10de\n")
		fh.AddFile(filepath.Join(cReal, "device"), "0x22bc\n")
		fh.AddFile(filepath.Join(cReal, "class"), "0x040300\n")
		fh.AddFile(filepath.Join(cReal, "remove"), "")
		if comp.driver != "" {
			fh.AddSymlink(filepath.Join(cReal, "driver"), "/sys/bus/pci/drivers/"+comp.driver)
			fh.AddFile(fmt.Sprintf("/sys/bus/pci/drivers/%s/unbind", comp.driver), "")
		}
	}
}

func addFakeVFs(fh *sys.FakeHost, pfStr string, vfBDFs []string, driver string, curType int) {
	pfReal, err := fh.Realpath("/sys/bus/pci/devices/" + pfStr)
	if err != nil {
		panic(err)
	}
	fh.AddFile(filepath.Join(pfReal, "sriov_numvfs"), fmt.Sprintf("%d\n", len(vfBDFs)))
	for i, vfStr := range vfBDFs {
		vfReal := filepath.Join(filepath.Dir(pfReal), vfStr)
		fh.AddSymlink(fmt.Sprintf("/sys/bus/pci/devices/%s", vfStr), vfReal)
		fh.AddSymlink(filepath.Join(pfReal, fmt.Sprintf("virtfn%d", i)), "../"+vfStr)
		fh.AddSymlink(filepath.Join(vfReal, "physfn"), "../"+pfStr)
		fh.AddFile(filepath.Join(vfReal, "vendor"), "0x10de\n")
		fh.AddFile(filepath.Join(vfReal, "device"), "0x2786\n")
		fh.AddFile(filepath.Join(vfReal, "class"), "0x030000\n")
		fh.AddFile(filepath.Join(vfReal, "driver_override"), "\n")
		fh.AddFile(filepath.Join(vfReal, "power", "control"), "auto\n")
		fh.AddFile(filepath.Join(vfReal, "power", "runtime_status"), "active\n")
		if driver != "" {
			fh.AddSymlink(filepath.Join(vfReal, "driver"), "/sys/bus/pci/drivers/"+driver)
		}
		if driver == "nvidia" {
			fh.AddFile(filepath.Join(vfReal, "nvidia", "current_vgpu_type"), fmt.Sprintf("%d\n", curType))
			fh.AddFile(filepath.Join(vfReal, "nvidia", "creatable_vgpu_types"), "943 : NVIDIA RTX6000-Ada-3Q\n1521 : NVIDIA RTX-PRO-6000-4Q\n")
			fh.AddFile(filepath.Join(vfReal, "nvidia", "vgpu_params"), "\n")
		}
	}
}

func wireFakePCISysfs(fh *sys.FakeHost, vfMap map[string][]string) {
	fh.WriteHook = func(resolvedPath string, data []byte) error {
		val := strings.TrimSpace(string(data))
		// /sys/bus/pci/drivers/<drv>/unbind
		if strings.HasPrefix(resolvedPath, "/sys/bus/pci/drivers/") && strings.HasSuffix(resolvedPath, "/unbind") {
			if real, err := fh.Realpath("/sys/bus/pci/devices/" + val); err == nil {
				_ = fh.Remove(filepath.Join(real, "driver"))
			}
			return nil
		}
		// /sys/bus/pci/drivers/<drv>/bind
		if strings.HasPrefix(resolvedPath, "/sys/bus/pci/drivers/") && strings.HasSuffix(resolvedPath, "/bind") {
			drv := filepath.Base(filepath.Dir(resolvedPath))
			if real, err := fh.Realpath("/sys/bus/pci/devices/" + val); err == nil {
				fh.AddSymlink(filepath.Join(real, "driver"), "/sys/bus/pci/drivers/"+drv)
				ensureFakeVFNvidiaAttrs(fh, real, drv)
			}
			return nil
		}
		// /sys/bus/pci/drivers_probe
		if resolvedPath == "/sys/bus/pci/drivers_probe" {
			if real, err := fh.Realpath("/sys/bus/pci/devices/" + val); err == nil {
				if ov, err := sys.ReadTrimmed(fh, filepath.Join(real, "driver_override")); err == nil && ov != "" {
					fh.AddSymlink(filepath.Join(real, "driver"), "/sys/bus/pci/drivers/"+ov)
					ensureFakeVFNvidiaAttrs(fh, real, ov)
				}
			}
			return nil
		}
		// .../sriov_numvfs
		if filepath.Base(resolvedPath) == "sriov_numvfs" {
			n, err := strconv.Atoi(val)
			if err == nil && n > 0 {
				pfStr := filepath.Base(filepath.Dir(resolvedPath))
				vfs := vfMap[pfStr]
				if len(vfs) == 0 {
					if pfBDF, perr := devices.ParseBDF(pfStr); perr == nil {
						for i := 0; i < n; i++ {
							vfs = append(vfs, fmt.Sprintf("%04x:%02x:%02x.%x", pfBDF.Domain, pfBDF.Bus, pfBDF.Slot, i+4))
						}
					}
				} else if len(vfs) > n {
					vfs = vfs[:n]
				}
				if len(vfs) > 0 {
					addFakeVFs(fh, pfStr, vfs, "", 0)
				}
			}
		}
		return nil
	}
}

func ensureFakeVFNvidiaAttrs(fh *sys.FakeHost, devRealDir, drv string) {
	if drv != "nvidia" {
		return
	}
	if _, err := fh.Lstat(filepath.Join(devRealDir, "physfn")); err != nil {
		return
	}
	if _, err := fh.Stat(filepath.Join(devRealDir, "nvidia", "current_vgpu_type")); err != nil {
		fh.AddFile(filepath.Join(devRealDir, "nvidia", "current_vgpu_type"), "0\n")
		fh.AddFile(filepath.Join(devRealDir, "nvidia", "creatable_vgpu_types"), "943 : NVIDIA RTX6000-Ada-3Q\n1521 : NVIDIA RTX-PRO-6000-4Q\n")
		fh.AddFile(filepath.Join(devRealDir, "nvidia", "vgpu_params"), "\n")
	}
}

func wireStandardExecHandler(fh *sys.FakeHost, vfMap map[string][]string) {
	fh.AddFile(config.DefaultSRIOVTool, "#!/bin/sh\n")
	wireFakePCISysfs(fh, vfMap)
	fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		switch name {
		case "modprobe":
			if len(args) == 0 {
				return sys.ExecResult{ExitCode: 1}, nil
			}
			if args[0] == "-r" && len(args) >= 2 {
				mod := args[1]
				_ = fh.RemoveAll(fmt.Sprintf("/sys/module/%s", mod))
				return sys.ExecResult{}, nil
			}
			mod := args[0]
			fh.AddFile(fmt.Sprintf("/sys/module/%s/refcnt", mod), "0\n")
			if mod == "geforce_sriov" {
				// Record pci_bus_set_ops / livepatch parameters & transition=0.
				params := map[string]string{
					"bdfs": "", "vfs": "4", "ari": "Y", "msix": "Y",
					"vfcount_bdfs": "", "vfcount_vfs": "0",
					"blackwell_bdfs": "", "blackwell_vfs": "0", "pf_vfs": "",
				}
				for _, a := range args[1:] {
					k, v, ok := strings.Cut(a, "=")
					if !ok {
						continue
					}
					if k == "ari" || k == "msix" {
						if v == "1" {
							v = "Y"
						} else {
							v = "N"
						}
					}
					params[k] = v
				}
				for k, v := range params {
					fh.AddFile(fmt.Sprintf("/sys/module/geforce_sriov/parameters/%s", k), v+"\n")
				}
				fh.AddFile("/sys/kernel/livepatch/geforce_sriov/transition", "0\n")
				// Simulate helper revealing SR-IOV on listed cards after rescan.
				if b := params["bdfs"]; b != "" {
					for _, bdf := range strings.Split(b, ",") {
						if real, err := fh.Realpath("/sys/bus/pci/devices/" + bdf); err == nil {
							fh.AddFile(filepath.Join(real, "sriov_totalvfs"), params["vfs"]+"\n")
							fh.AddFile(filepath.Join(real, "sriov_numvfs"), "0\n")
						}
					}
				}
				stdB := params["vfcount_bdfs"]
				stdV := params["vfcount_vfs"]
				if stdB == "" {
					stdB = params["blackwell_bdfs"]
					stdV = params["blackwell_vfs"]
				}
				if stdB != "" {
					for _, bdf := range strings.Split(stdB, ",") {
						if real, err := fh.Realpath("/sys/bus/pci/devices/" + bdf); err == nil {
							fh.AddFile(filepath.Join(real, "sriov_totalvfs"), stdV+"\n")
							fh.AddFile(filepath.Join(real, "sriov_numvfs"), "0\n")
						}
					}
				}
			}
			if mod == "pci-pf-stub" {
				fh.AddFile("/sys/bus/pci/drivers/pci-pf-stub/bind", "")
				fh.AddFile("/sys/bus/pci/drivers/pci-pf-stub/unbind", "")
				fh.AddFile("/sys/bus/pci/drivers/pci-pf-stub/new_id", "")
				fh.AddFile("/sys/bus/pci/drivers/pci-pf-stub/remove_id", "")
			}
			if mod == "nvidia" {
				fh.AddFile("/proc/driver/nvidia/params", "EnableGpuFirmware: 0\n")
				fh.AddFile("/sys/bus/pci/drivers/nvidia/bind", "")
				fh.AddFile("/sys/bus/pci/drivers/nvidia/unbind", "")
				// Bind PFs to nvidia.
				for pf := range vfMap {
					if real, err := fh.Realpath("/sys/bus/pci/devices/" + pf); err == nil {
						fh.AddSymlink(filepath.Join(real, "driver"), "/sys/bus/pci/drivers/nvidia")
					}
				}
			}
			return sys.ExecResult{}, nil

		case config.DefaultSRIOVTool:
			if len(args) >= 2 && args[0] == "-e" {
				pf := args[1]
				if vfs, ok := vfMap[pf]; ok {
					addFakeVFs(fh, pf, vfs, "nvidia", 0)
				}
				return sys.ExecResult{}, nil
			}
			return sys.ExecResult{ExitCode: 1, Stderr: "unexpected sriov-manage args"}, nil

		case "systemctl":
			if len(args) >= 2 && args[0] == "start" {
				unit := args[len(args)-1]
				fh.UnitsActive[unit] = true
			}
			if len(args) >= 2 && args[0] == "stop" {
				unit := args[len(args)-1]
				fh.UnitsActive[unit] = false
			}
			return sys.ExecResult{}, nil

		case "nvidia-smi":
			return sys.ExecResult{Stdout: "Scheduler Policy : Best Effort\n"}, nil
		}
		return sys.ExecResult{}, nil
	}
}

func fastOpts(buf *bytes.Buffer) Options {
	return Options{
		Out:             buf,
		ErrOut:          buf,
		PollInterval:    time.Millisecond,
		TransitionWait:  50 * time.Millisecond,
		RescanWait:      50 * time.Millisecond,
		EnableRetryWait: 50 * time.Millisecond,
		VFSettleWait:    time.Millisecond,
		VFBindWait:      50 * time.Millisecond,
		VFTypesWait:     50 * time.Millisecond,
		VFActiveWait:    50 * time.Millisecond,
	}
}

func assertExitCode(t *testing.T, err error, want int) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected ExitError(%d), got nil", want)
	}
	var ee *ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("expected *ExitError(%d), got %T: %v", want, err, err)
	}
	if ee.Code != want {
		t.Fatalf("expected exit code %d, got %d (%v)", want, ee.Code, ee)
	}
}

// --- Tests ---

func TestAdaAndBlackwellFullActivation(t *testing.T) {
	fh := sys.NewFakeHost()
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	bwBDF, _ := devices.ParsePF("0000:04:00.0")

	// Ada RTX 4070 (0x2786): hidden SR-IOV + HDMI audio + USB-C companion (Bloat #19).
	addFakeCard(fh, fakeCardSpec{
		bdf:      "0000:03:00.0",
		deviceID: 0x2786,
		hasSRIOV: false,
		companions: []struct{ bdf, driver string }{
			{bdf: "0000:03:00.1", driver: "snd_hda_intel"},
			{bdf: "0000:03:00.2", driver: "xhci_hcd"},
		},
	})
	// Blackwell RTX 5060 Ti (0x2d04): standard-chain TotalVFs=1, ARI capable, wants 4 VFs.
	addFakeCard(fh, fakeCardSpec{
		bdf:         "0000:04:00.0",
		deviceID:    0x2d04,
		hasSRIOV:    true,
		totalVFs:    1,
		hwTotalVFs:  1,
		ariCapable:  true,
		sriovOffset: 2,
		sriovStride: 1,
	})
	fh.AddFile("/etc/systemd/system/geforce-sriov-retype.path", "[Unit]\n")

	vfMap := map[string][]string{
		"0000:03:00.0": {"0000:03:00.4", "0000:03:00.5", "0000:03:00.6", "0000:03:00.7"},
		"0000:04:00.0": {"0000:04:00.2", "0000:04:00.3", "0000:04:00.4", "0000:04:00.5"},
	}
	wireStandardExecHandler(fh, vfMap)

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF, bwBDF}
	cfg.VFs = 4
	cfg.TypePerCard[adaBDF] = 943
	cfg.TypePerCard[bwBDF] = 1521
	cfg.FRLPerCard[bwBDF] = config.FRLOff

	var out bytes.Buffer
	typeTableCalled := false
	opts := fastOpts(&out)
	opts.GenerateTypeTable = func(_ context.Context) error {
		typeTableCalled = true
		return nil
	}

	if err := Run(context.Background(), fh, cfg, opts); err != nil {
		t.Fatalf("Run failed: %v\nlog:\n%s", err, out.String())
	}

	// Verify helper loaded with Ada bdfs and Blackwell vfcount_bdfs (never dual blackwell_*).
	var sawLP, sawVFIOLoad, sawSRIOVDisable bool
	for _, call := range fh.Calls {
		if call.Name == "modprobe" && len(call.Args) > 0 && call.Args[0] == "geforce_sriov" {
			joined := strings.Join(call.Args, " ")
			if !strings.Contains(joined, "bdfs=0000:03:00.0") ||
				!strings.Contains(joined, "vfs=4") ||
				!strings.Contains(joined, "vfcount_bdfs=0000:04:00.0") ||
				!strings.Contains(joined, "vfcount_vfs=4") ||
				!strings.Contains(joined, "ari=1") ||
				!strings.Contains(joined, "msix=1") ||
				strings.Contains(joined, "blackwell_bdfs=") ||
				strings.Contains(joined, "blackwell_vfs=") {
				t.Fatalf("unexpected helper modprobe args: %s", joined)
			}
			sawLP = true
		}
		if call.Name == "modprobe" && len(call.Args) > 0 && call.Args[0] == "nvidia_vgpu_vfio" {
			sawVFIOLoad = true
		}
		if call.Name == config.DefaultSRIOVTool && len(call.Args) > 0 && call.Args[0] == "-d" {
			sawSRIOVDisable = true
		}
	}
	if !sawLP {
		t.Fatalf("expected modprobe geforce_sriov call")
	}
	if !sawVFIOLoad {
		t.Fatalf("expected modprobe nvidia_vgpu_vfio call")
	}
	if sawSRIOVDisable {
		t.Fatalf("activation must NEVER invoke sriov-manage -d")
	}
	if !typeTableCalled {
		t.Fatalf("expected GenerateTypeTable callback to run")
	}

	// Verify Bloat #19: BOTH HDMI audio AND USB-C companions were unbound.
	if v, _ := sys.ReadTrimmed(fh, "/sys/bus/pci/drivers/snd_hda_intel/unbind"); v != "0000:03:00.1" {
		t.Fatalf("expected HDMI audio companion unbind, got %q", v)
	}
	if v, _ := sys.ReadTrimmed(fh, "/sys/bus/pci/drivers/xhci_hcd/unbind"); v != "0000:03:00.2" {
		t.Fatalf("expected USB-C companion unbind, got %q", v)
	}

	// Verify LD_PRELOAD drop-in installed and points to libgeforce_sriov.so + vgpud-type-table.env.
	dropIn, err := fh.ReadFile(vgpudDropInPath)
	if err != nil {
		t.Fatalf("expected nvidia-vgpud drop-in at %s: %v", vgpudDropInPath, err)
	}
	if !strings.Contains(string(dropIn), "LD_PRELOAD=/usr/local/lib/geforce-sriov/libgeforce_sriov.so") ||
		!strings.Contains(string(dropIn), "vgpud-type-table.env") {
		t.Fatalf("unexpected drop-in contents:\n%s", string(dropIn))
	}

	// Verify VFs power/control=on, types assigned, and Blackwell FRL off.
	for _, vf := range vfMap["0000:03:00.0"] {
		if v, _ := sys.ReadTrimmed(fh, "/sys/bus/pci/devices/"+vf+"/power/control"); v != "on" {
			t.Fatalf("%s: expected power/control=on, got %q", vf, v)
		}
		if v, _ := sys.ReadTrimmed(fh, "/sys/bus/pci/devices/"+vf+"/nvidia/current_vgpu_type"); v != "943" {
			t.Fatalf("%s: expected type 943, got %q", vf, v)
		}
	}
	for _, vf := range vfMap["0000:04:00.0"] {
		if v, _ := sys.ReadTrimmed(fh, "/sys/bus/pci/devices/"+vf+"/nvidia/current_vgpu_type"); v != "1521" {
			t.Fatalf("%s: expected type 1521, got %q", vf, v)
		}
		raw, err := fh.ReadFile("/sys/bus/pci/devices/" + vf + "/nvidia/vgpu_params")
		if err != nil || string(raw) != "frame_rate_limiter=0,linux_interrupt_optimization=1,override_bar1_size=1\n" {
			t.Fatalf("%s: expected frame_rate_limiter=0,linux_interrupt_optimization=1,override_bar1_size=1\\n, got %q (err=%v)", vf, string(raw), err)
		}
	}

	// Verify daemons active, activating marker cleared, EXTEND_TIMEOUT_USEC sent.
	if !fh.UnitsActive["nvidia-vgpud.service"] || !fh.UnitsActive["nvidia-vgpu-mgr.service"] {
		t.Fatalf("expected vGPU daemons active")
	}
	if !fh.UnitsActive[retypePath] {
		t.Fatalf("expected %s active for FRLOff card", retypePath)
	}
	if _, err := fh.Stat(config.ActivatingPath); err == nil {
		t.Fatalf("expected %s removed after full activation", config.ActivatingPath)
	}
	if len(fh.NotifyStates) == 0 || !strings.HasPrefix(fh.NotifyStates[0], "EXTEND_TIMEOUT_USEC=") {
		t.Fatalf("expected EXTEND_TIMEOUT_USEC systemd notify, got %v", fh.NotifyStates)
	}

	// Verify idempotency: a second Run does not call modprobe geforce_sriov or sriov-manage -e.
	prevCalls := len(fh.Calls)
	if err := Run(context.Background(), fh, cfg, fastOpts(&out)); err != nil {
		t.Fatalf("second idempotent Run failed: %v", err)
	}
	for _, call := range fh.Calls[prevCalls:] {
		if call.Name == config.DefaultSRIOVTool {
			t.Fatalf("second Run unexpectedly called sriov-manage: %+v", call)
		}
		if call.Name == "modprobe" && len(call.Args) > 0 && call.Args[0] == "geforce_sriov" {
			t.Fatalf("second Run unexpectedly reloaded geforce_sriov")
		}
	}
}

func TestSplitStagesBeforeAndAfterDaemons(t *testing.T) {
	fh := sys.NewFakeHost()
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	addFakeCard(fh, fakeCardSpec{bdf: "0000:03:00.0", deviceID: 0x2786, hasSRIOV: true, totalVFs: 4})
	vfMap := map[string][]string{"0000:03:00.0": {"0000:03:00.4", "0000:03:00.5"}}
	wireStandardExecHandler(fh, vfMap)

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF}
	cfg.VFs = 2
	cfg.TypePerCard[adaBDF] = 943

	var out bytes.Buffer
	opts := fastOpts(&out)
	opts.Stage = StageBeforeDaemons
	if err := Run(context.Background(), fh, cfg, opts); err != nil {
		t.Fatalf("StageBeforeDaemons failed: %v", err)
	}
	if _, err := fh.Stat(config.ActivatingPath); err != nil {
		t.Fatalf("expected %s to remain after --before-daemons", config.ActivatingPath)
	}
	if fh.UnitsActive["nvidia-vgpud.service"] {
		t.Fatalf("--before-daemons must not start nvidia-vgpud directly")
	}

	// Systemd starts daemons between stages.
	fh.UnitsActive["nvidia-vgpud.service"] = true
	fh.UnitsActive["nvidia-vgpu-mgr.service"] = true

	opts.Stage = StageAfterDaemons
	if err := Run(context.Background(), fh, cfg, opts); err != nil {
		t.Fatalf("StageAfterDaemons failed: %v", err)
	}
	if _, err := fh.Stat(config.ActivatingPath); err == nil {
		t.Fatalf("expected %s removed after --after-daemons", config.ActivatingPath)
	}
	if v, _ := sys.ReadTrimmed(fh, "/sys/bus/pci/devices/0000:03:00.4/nvidia/current_vgpu_type"); v != "943" {
		t.Fatalf("expected VF type 943 after --after-daemons, got %q", v)
	}
}

func TestDryRunMutatesZeroState(t *testing.T) {
	fh := sys.NewFakeHost()
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	addFakeCard(fh, fakeCardSpec{
		bdf:      "0000:03:00.0",
		deviceID: 0x2786,
		hasSRIOV: false,
		companions: []struct{ bdf, driver string }{
			{bdf: "0000:03:00.1", driver: "snd_hda_intel"},
		},
	})
	fh.AddFile("/etc/systemd/system/geforce-sriov-retype.path", "[Unit]\n")

	// Snapshot all FakeHost state before DryRun.
	origFiles := make(map[string]string, len(fh.Files))
	for k, v := range fh.Files {
		origFiles[k] = string(v)
	}
	origSymlinks := make(map[string]string, len(fh.Symlinks))
	for k, v := range fh.Symlinks {
		origSymlinks[k] = v
	}

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF}
	cfg.VFs = 4
	cfg.TypePerCard[adaBDF] = 943
	cfg.FRLPerCard[adaBDF] = config.FRLOff
	cfg.HostCUDA = true

	var out bytes.Buffer
	opts := fastOpts(&out)
	opts.DryRun = true
	opts.GenerateTypeTable = func(_ context.Context) error {
		t.Fatalf("GenerateTypeTable must not be called in DryRun")
		return nil
	}

	if err := Run(context.Background(), fh, cfg, opts); err != nil {
		t.Fatalf("DryRun failed: %v", err)
	}
	if len(fh.Calls) != 0 {
		t.Fatalf("DryRun executed %d subprocess call(s): %+v", len(fh.Calls), fh.Calls)
	}
	afterFiles := make(map[string]string, len(fh.Files))
	for k, v := range fh.Files {
		afterFiles[k] = string(v)
	}
	if !reflect.DeepEqual(origFiles, afterFiles) {
		t.Fatalf("DryRun mutated files!\nbefore=%v\nafter=%v", origFiles, afterFiles)
	}
	if !reflect.DeepEqual(origSymlinks, fh.Symlinks) {
		t.Fatalf("DryRun mutated symlinks!")
	}
}

func TestGSPRefusal(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF}

	t.Run("proc_driver_nvidia_params", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{bdf: "0000:03:00.0", deviceID: 0x2786, hasSRIOV: true, totalVFs: 4})
		fh.AddFile("/proc/driver/nvidia/params", "EnableGpuFirmware: 1\n")

		var out bytes.Buffer
		err := Run(context.Background(), fh, cfg, fastOpts(&out))
		assertExitCode(t, err, ExitRefused)
		if !strings.Contains(err.Error(), "NVreg_EnableGpuFirmware=0") {
			t.Fatalf("expected NVreg_EnableGpuFirmware=0 hint, got %v", err)
		}
	})

	t.Run("sys_module_nvidia_parameters", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{bdf: "0000:03:00.0", deviceID: 0x2786, hasSRIOV: true, totalVFs: 4})
		fh.AddFile("/sys/module/nvidia/parameters/NVreg_EnableGpuFirmware", "1\n")

		var out bytes.Buffer
		err := Run(context.Background(), fh, cfg, fastOpts(&out))
		assertExitCode(t, err, ExitRefused)
	})
}

func TestSharedBusRefusal(t *testing.T) {
	fh := sys.NewFakeHost()
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	addFakeCard(fh, fakeCardSpec{bdf: "0000:03:00.0", deviceID: 0x2786, hasSRIOV: false})

	// Add an unrelated NVMe device on another slot (03:01.0) of the SAME bus.
	nvmeDir := "/sys/devices/pci0000:00/0000:00:03.0/0000:03:01.0"
	fh.AddSymlink("/sys/bus/pci/devices/0000:03:01.0", nvmeDir)
	fh.AddFile(filepath.Join(nvmeDir, "vendor"), "0x144d\n")
	fh.AddFile(filepath.Join(nvmeDir, "device"), "0xa80a\n")
	fh.AddFile(filepath.Join(nvmeDir, "class"), "0x010802\n")

	wireStandardExecHandler(fh, nil)
	// Do NOT reveal SR-IOV automatically in modprobe so rescan is attempted.
	origExec := fh.ExecHandler
	fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "modprobe" && len(args) > 0 && args[0] == "geforce_sriov" {
			fh.AddFile("/sys/module/geforce_sriov/refcnt", "0\n")
			fh.AddFile("/sys/module/geforce_sriov/parameters/bdfs", "0000:03:00.0\n")
			fh.AddFile("/sys/module/geforce_sriov/parameters/vfs", "4\n")
			fh.AddFile("/sys/module/geforce_sriov/parameters/ari", "Y\n")
			fh.AddFile("/sys/module/geforce_sriov/parameters/msix", "Y\n")
			fh.AddFile("/sys/module/geforce_sriov/parameters/blackwell_bdfs", "\n")
			fh.AddFile("/sys/module/geforce_sriov/parameters/blackwell_vfs", "0\n")
			fh.AddFile("/sys/module/geforce_sriov/parameters/pf_vfs", "\n")
			fh.AddFile("/sys/kernel/livepatch/geforce_sriov/transition", "0\n")
			return sys.ExecResult{}, nil
		}
		return origExec(name, args)
	}

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF}

	var out bytes.Buffer
	err := Run(context.Background(), fh, cfg, fastOpts(&out))
	assertExitCode(t, err, ExitRefused)
	if !strings.Contains(err.Error(), "shared with non-companion") {
		t.Fatalf("expected shared-bus refusal message, got %v", err)
	}
	// Verify remove was NEVER written.
	if v, _ := sys.ReadTrimmed(fh, "/sys/bus/pci/devices/0000:03:00.0/remove"); v != "" {
		t.Fatalf("expected remove untouched on shared bus, got %q", v)
	}
}

func TestBAR0AndVFBarUnassignedRefusals(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF}

	t.Run("pf_bar0_unassigned", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf:      "0000:03:00.0",
			deviceID: 0x2786,
			hasSRIOV: true,
			totalVFs: 4,
			resource: resourceBAR0Unassigned,
		})
		wireStandardExecHandler(fh, nil)
		var out bytes.Buffer
		err := Run(context.Background(), fh, cfg, fastOpts(&out))
		assertExitCode(t, err, ExitRefused)
		if !strings.Contains(err.Error(), "Above 4G Decoding") {
			t.Fatalf("expected BIOS Above 4G Decoding hint, got %v", err)
		}
	})

	t.Run("vf_bar0_unassigned_after_rescan", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf:      "0000:03:00.0",
			deviceID: 0x2786,
			hasSRIOV: true,
			totalVFs: 4,
			resource: resourceVFBarsUnassigned,
		})
		wireStandardExecHandler(fh, nil)
		var out bytes.Buffer
		err := Run(context.Background(), fh, cfg, fastOpts(&out))
		assertExitCode(t, err, ExitRefused)
		if !strings.Contains(err.Error(), "Above 4G Decoding") {
			t.Fatalf("expected BIOS hint for unassigned VF BAR0, got %v", err)
		}
	})
}

func TestActiveVMVFProtection(t *testing.T) {
	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{bwBDF}
	cfg.VFs = 2
	cfg.TypePerCard[bwBDF] = 1521
	cfg.FRLPerCard[bwBDF] = config.FRLOff

	t.Run("vf_bound_to_vfio_pci_blocks_activate_and_retype", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:04:00.0", deviceID: 0x2d04, hasSRIOV: true, totalVFs: 2, numVFs: 2, hwTotalVFs: 2, driver: "nvidia",
		})
		addFakeVFs(fh, "0000:04:00.0", []string{"0000:04:00.2", "0000:04:00.3"}, "vfio-pci", 1521)
		fh.AddFile("/sys/module/nvidia/refcnt", "1\n")
		fh.AddFile("/sys/module/nvidia_vgpu_vfio/refcnt", "1\n")
		fh.AddFile("/proc/driver/nvidia/params", "EnableGpuFirmware: 0\n")
		fh.UnitsActive["nvidia-vgpud.service"] = true
		fh.UnitsActive["nvidia-vgpu-mgr.service"] = true

		var out bytes.Buffer
		err := Run(context.Background(), fh, cfg, fastOpts(&out))
		assertExitCode(t, err, ExitRefused)
		if !strings.Contains(err.Error(), "vfio-pci") {
			t.Fatalf("expected vfio-pci protection message, got %v", err)
		}

		err = RunRetype(context.Background(), fh, cfg, "0000:04:00.2", &out)
		assertExitCode(t, err, ExitRefused)
	})

	t.Run("vf_held_by_running_qemu_proc_blocks_retype", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:04:00.0", deviceID: 0x2d04, hasSRIOV: true, totalVFs: 1, numVFs: 1, hwTotalVFs: 1, driver: "nvidia",
		})
		addFakeVFs(fh, "0000:04:00.0", []string{"0000:04:00.2"}, "nvidia", 1521)
		fh.AddFile("/proc/4321/cmdline", "/usr/bin/qemu-system-x86_64\x00-device\x00vfio-pci,host=0000:04:00.2\x00")
		fh.UnitsActive["nvidia-vgpu-mgr.service"] = true

		var out bytes.Buffer
		err := RunRetype(context.Background(), fh, cfg, "0000:04:00.2", &out)
		assertExitCode(t, err, ExitRefused)
		// Verify current_vgpu_type was NOT reset.
		if v, _ := sys.ReadTrimmed(fh, "/sys/bus/pci/devices/0000:04:00.2/nvidia/current_vgpu_type"); v != "1521" {
			t.Fatalf("active VF type was modified: got %q", v)
		}
	})
}

func TestB2BlackwellVFsOne(t *testing.T) {
	fh := sys.NewFakeHost()
	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	addFakeCard(fh, fakeCardSpec{
		bdf: "0000:04:00.0", deviceID: 0x2d04, hasSRIOV: true, totalVFs: 1, hwTotalVFs: 1, ariCapable: true,
	})
	wireStandardExecHandler(fh, nil)

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{bwBDF}
	cfg.VFs = 1
	cfg.ForcePerCard[bwBDF] = devices.MechVFCount

	var out bytes.Buffer
	if err := RunLivepatch(context.Background(), fh, cfg, fastOpts(&out)); err != nil {
		t.Fatalf("RunLivepatch B2 blackwell_vfs=1 failed: %v", err)
	}

	found := false
	for _, call := range fh.Calls {
		if call.Name == "modprobe" && len(call.Args) > 0 && call.Args[0] == "geforce_sriov" {
			joined := strings.Join(call.Args, " ")
			if strings.Contains(joined, "vfcount_bdfs=0000:04:00.0") &&
				strings.Contains(joined, "vfcount_vfs=1") &&
				strings.Contains(joined, "ari=1") &&
				strings.Contains(joined, "msix=1") &&
				!strings.Contains(joined, "blackwell_") {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("expected modprobe geforce_sriov with vfcount_vfs=1, calls=%+v", fh.Calls)
	}
}

func TestD194LivepatchAndIdentitySkip(t *testing.T) {
	fh := sys.NewFakeHost()
	bwProBDF, _ := devices.ParsePF("0000:05:00.0")

	// RTX PRO 6000 BSE (0x2bb5 = target device ID!) with native standard-chain TotalVFs=8.
	// Neither livepatch nor identity rewrite is needed when wanting 4 VFs!
	addFakeCard(fh, fakeCardSpec{
		bdf:         "0000:05:00.0",
		deviceID:    0x2bb5,
		hasSRIOV:    true,
		totalVFs:    8,
		hwTotalVFs:  8,
		ariCapable:  true,
		sriovOffset: 2,
		sriovStride: 1,
	})
	// Pre-seed a stale drop-in to verify D194 removes it when zero cards need identity rewrite.
	fh.AddFile(vgpudDropInPath, "[Service]\nEnvironment=LD_PRELOAD=/old\n")

	vfMap := map[string][]string{
		"0000:05:00.0": {"0000:05:00.2", "0000:05:00.3", "0000:05:00.4", "0000:05:00.5"},
	}
	wireStandardExecHandler(fh, vfMap)

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{bwProBDF}
	cfg.VFs = 4

	var out bytes.Buffer
	if err := RunLivepatch(context.Background(), fh, cfg, fastOpts(&out)); err != nil {
		t.Fatalf("RunLivepatch failed: %v", err)
	}
	for _, call := range fh.Calls {
		if call.Name == "modprobe" && len(call.Args) > 0 && call.Args[0] == "geforce_sriov" {
			t.Fatalf("D194 violated: modprobe geforce_sriov should be skipped when no card needs it")
		}
	}

	if err := Run(context.Background(), fh, cfg, fastOpts(&out)); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	for _, call := range fh.Calls {
		if call.Name == "modprobe" && len(call.Args) > 0 && call.Args[0] == "geforce_sriov" {
			t.Fatalf("D194 violated: activation must skip geforce_sriov when no card needs livepatch/vfcount")
		}
	}
	// D194 + P0 #4: When no card needs identity rewrite, the drop-in MUST stay installed
	// (keeping ConditionKernelCommandLine, ExecStartPre, and EnvironmentFile) with ZERO LD_PRELOAD line.
	dropInBytes, err := fh.ReadFile(vgpudDropInPath)
	if err != nil {
		t.Fatalf("expected nvidia-vgpud drop-in retained when GPUs are selected (needIdentity=false): %v", err)
	}
	dropInText := string(dropInBytes)
	for _, want := range []string{
		"ConditionKernelCommandLine=!geforce_sriov.skip",
		"ExecStartPre=",
		"check --daemon-ready",
		"EnvironmentFile=-/var/lib/geforce-sriov/vgpud-type-table.env",
	} {
		if !strings.Contains(dropInText, want) {
			t.Fatalf("drop-in missing %q when needIdentity=false:\n%s", want, dropInText)
		}
	}
	if strings.Contains(dropInText, "LD_PRELOAD") {
		t.Fatalf("D194 violated: drop-in must omit LD_PRELOAD when needIdentity=false:\n%s", dropInText)
	}
	// Companion skip drop-in for nvidia-vgpu-mgr.service must always be installed alongside nvidia-vgpud.
	mgrDropInBytes, err := fh.ReadFile(vgpuMgrDropInPath)
	if err != nil {
		t.Fatalf("expected nvidia-vgpu-mgr skip drop-in installed: %v", err)
	}
	if !strings.Contains(string(mgrDropInBytes), "ConditionKernelCommandLine=!geforce_sriov.skip") {
		t.Fatalf("nvidia-vgpu-mgr drop-in missing ConditionKernelCommandLine:\n%s", string(mgrDropInBytes))
	}
	// nvidia-xid-logd drop-in is installed when nvidia-xid-logd.service unit exists.
	fh.AddFile("/usr/lib/systemd/system/nvidia-xid-logd.service", "[Unit]\nDescription=NVIDIA Xid Log Daemon\n")
	if err := InstallVGPUDDropIn(context.Background(), fh, true, false, fastOpts(&out)); err != nil {
		t.Fatalf("InstallVGPUDDropIn(with xid-logd) failed: %v", err)
	}
	xidDropInBytes, err := fh.ReadFile(xidLogdDropInPath)
	if err != nil || !strings.Contains(string(xidDropInBytes), "ConditionKernelCommandLine=!geforce_sriov.skip") {
		t.Fatalf("expected nvidia-xid-logd skip drop-in installed (err=%v): %s", err, string(xidDropInBytes))
	}

	// Only when zero GPUs are selected (hasSelectedCards=false) are the drop-ins removed.
	if err := InstallVGPUDDropIn(context.Background(), fh, false, false, fastOpts(&out)); err != nil {
		t.Fatalf("InstallVGPUDDropIn(hasSelectedCards=false) failed: %v", err)
	}
	for _, p := range []string{vgpudDropInPath, vgpuMgrDropInPath, xidLogdDropInPath} {
		if _, err := fh.Stat(p); err == nil {
			t.Fatalf("expected drop-in %s removed when hasSelectedCards=false", p)
		}
	}
}

func TestRetypeAndCapkeeperFRL(t *testing.T) {
	fh := sys.NewFakeHost()
	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	addFakeCard(fh, fakeCardSpec{
		bdf: "0000:04:00.0", deviceID: 0x2d04, hasSRIOV: true, totalVFs: 3, numVFs: 3, hwTotalVFs: 3, driver: "nvidia",
	})
	addFakeVFs(fh, "0000:04:00.0", []string{"0000:04:00.2", "0000:04:00.3", "0000:04:00.4"}, "nvidia", 0)
	// VF1 is bound to vfio-pci (active running VM): must be skipped!
	fh.AddSymlink("/sys/devices/pci0000:00/0000:00:04.0/0000:04:00.3/driver", "/sys/bus/pci/drivers/vfio-pci")
	// VF2 is reserved by Proxmox for a starting VM: must be skipped!
	fh.AddFile("/run/qemu-server/pci-id-reservations", "0000:04:00.4 102\n")
	// Proxmox VM 100 names VF0 with mdev=nvidia-1521.
	fh.AddFile("/etc/pve/qemu-server/100.conf", "machine: q35\nhostpci0: 0000:04:00.2,mdev=nvidia-1521,pcie=1\n")
	fh.AddFile("/etc/pve/qemu-server/102.conf", "machine: q35\nhostpci0: 0000:04:00.4,mdev=nvidia-1521,pcie=1\n")
	fh.UnitsActive["nvidia-vgpu-mgr.service"] = true

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{bwBDF}
	cfg.TypePerCard[bwBDF] = 1521
	cfg.FRLPerCard[bwBDF] = config.FRLOff

	// 1. Capkeeper mode (vfFilter == "") with explicit type=1521: restores VF0, skips VF1 (vfio-pci) and VF2 (reserved).
	var out bytes.Buffer
	if err := RunRetype(context.Background(), fh, cfg, "", &out); err != nil {
		t.Fatalf("capkeeper RunRetype failed: %v", err)
	}
	if v, _ := sys.ReadTrimmed(fh, "/sys/bus/pci/devices/0000:04:00.2/nvidia/current_vgpu_type"); v != "1521" {
		t.Fatalf("capkeeper expected VF0 type 1521, got %q", v)
	}
	if raw, _ := fh.ReadFile("/sys/bus/pci/devices/0000:04:00.2/nvidia/vgpu_params"); string(raw) != "frame_rate_limiter=0,linux_interrupt_optimization=1,override_bar1_size=1\n" {
		t.Fatalf("capkeeper expected VF0 frame_rate_limiter=0,linux_interrupt_optimization=1,override_bar1_size=1\\n, got %q", string(raw))
	}
	if v, _ := sys.ReadTrimmed(fh, "/sys/bus/pci/devices/0000:04:00.2/power/control"); v != "on" {
		t.Fatalf("capkeeper expected VF0 power/control=on, got %q", v)
	}
	if v, _ := sys.ReadTrimmed(fh, "/sys/bus/pci/devices/0000:04:00.4/nvidia/current_vgpu_type"); v != "0" {
		t.Fatalf("capkeeper must skip reserved VF2, got type %q", v)
	}

	// 2. Single-VF repair mode on type=auto still resolves Proxmox mdev=1521, repairs VF0, and re-applies FRL + override_bar1_size.
	delete(cfg.TypePerCard, bwBDF)
	fh.AddFile("/sys/devices/pci0000:00/0000:00:04.0/0000:04:00.2/nvidia/vgpu_params", "\n")
	if err := RunRetype(context.Background(), fh, cfg, "0000:04:00.2", &out); err != nil {
		t.Fatalf("single-VF RunRetype failed: %v", err)
	}
	if v, _ := sys.ReadTrimmed(fh, "/sys/bus/pci/devices/0000:04:00.2/nvidia/current_vgpu_type"); v != "1521" {
		t.Fatalf("single-VF retype expected type 1521, got %q", v)
	}
	if raw, _ := fh.ReadFile("/sys/bus/pci/devices/0000:04:00.2/nvidia/vgpu_params"); string(raw) != "frame_rate_limiter=0,linux_interrupt_optimization=1,override_bar1_size=1\n" {
		t.Fatalf("single-VF retype expected frame_rate_limiter=0,linux_interrupt_optimization=1,override_bar1_size=1\\n, got %q", string(raw))
	}
}

func TestSyncDefaultVGPUParamsAndKeeperWatchGating(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	paramPath := "/sys/module/nvidia_vgpu_vfio/parameters/default_vgpu_params"

	// 1. Live sync updates default_vgpu_params when sysfs node exists, and clears when all params disabled.
	fh := sys.NewFakeHost()
	fh.AddFile(paramPath, "\n")
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF, bwBDF}
	cfg.FRLPerCard[bwBDF] = config.FRLOff
	cfg.VFBAR1 = config.VFBAR1Auto

	var out bytes.Buffer
	syncDefaultVGPUParams(fh, cfg, fastOpts(&out))
	want := "0000:03:00.0=linux_interrupt_optimization=1,override_bar1_size=1;0000:04:00.0=frame_rate_limiter=0,linux_interrupt_optimization=1,override_bar1_size=1"
	if got, err := sys.ReadTrimmed(fh, paramPath); err != nil || got != want {
		t.Fatalf("default_vgpu_params = %q (err=%v), want %q", got, err, want)
	}

	// Clearing FRL and VFBAR1 keeps linux_interrupt_optimization=1; clearing BDFs clears live sysfs parameter cleanly.
	cfg.FRLPerCard = map[devices.BDF]config.FRLMode{}
	cfg.VFBAR1 = config.VFBAR1Off
	syncDefaultVGPUParams(fh, cfg, fastOpts(&out))
	wantIntOpt := "0000:03:00.0=linux_interrupt_optimization=1;0000:04:00.0=linux_interrupt_optimization=1"
	if got, err := sys.ReadTrimmed(fh, paramPath); err != nil || got != wantIntOpt {
		t.Fatalf("default_vgpu_params (vf_bar1=off) = %q (err=%v), want %q", got, err, wantIntOpt)
	}
	cfg.BDFs = nil
	syncDefaultVGPUParams(fh, cfg, fastOpts(&out))
	if got, err := sys.ReadTrimmed(fh, paramPath); err != nil || got != "" {
		t.Fatalf("cleared default_vgpu_params = %q (err=%v), want empty", got, err)
	}

	// Missing sysfs node (stock unpatched module): silent no-op.
	fhStock := sys.NewFakeHost()
	out.Reset()
	syncDefaultVGPUParams(fhStock, cfg, fastOpts(&out))
	if out.Len() != 0 {
		t.Fatalf("expected silent no-op when sysfs parameter absent, got %q", out.String())
	}

	// 2. syncKeeperWatch starts retype.path ONLY when explicit VF types are configured.
	fhWatch := sys.NewFakeHost()
	fhWatch.AddFile("/etc/systemd/system/"+retypePath, "[Unit]\n")
	var watchActions []string
	fhWatch.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "systemctl" && len(args) >= 3 && args[2] == retypePath {
			watchActions = append(watchActions, args[0])
		}
		return sys.ExecResult{}, nil
	}
	cfgAuto := config.Default()
	cfgAuto.BDFs = []devices.BDF{bwBDF}
	cfgAuto.VFBAR1 = config.VFBAR1Auto
	cfgAuto.FRL = config.FRLOff
	syncKeeperWatch(context.Background(), fhWatch, cfgAuto, fastOpts(&out))
	if len(watchActions) != 1 || watchActions[0] != "stop" {
		t.Fatalf("expected syncKeeperWatch to stop %s on type=auto, got %v", retypePath, watchActions)
	}

	cfgExplicit := cfgAuto
	cfgExplicit.TypePerCard = map[devices.BDF]int{bwBDF: 1525}
	syncKeeperWatch(context.Background(), fhWatch, cfgExplicit, fastOpts(&out))
	if len(watchActions) != 2 || watchActions[1] != "start" {
		t.Fatalf("expected syncKeeperWatch to start %s when explicit type set, got %v", retypePath, watchActions)
	}
}

func TestLaptopAutoD3ColdGuard(t *testing.T) {
	fh := sys.NewFakeHost()
	lapBDF, _ := devices.ParsePF("0000:01:00.0")
	// 0x28e0 = GeForce RTX 4060 Laptop GPU (Laptop == true).
	addFakeCard(fh, fakeCardSpec{
		bdf: "0000:01:00.0", deviceID: 0x28e0, hasSRIOV: true, totalVFs: 4,
	})
	vfMap := map[string][]string{"0000:01:00.0": {"0000:01:00.4", "0000:01:00.5"}}
	wireStandardExecHandler(fh, vfMap)

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{lapBDF}
	cfg.VFs = 2
	cfg.D3ColdOff = false // Bloat #22 fix: MUST NOT refuse for missing d3cold=off flag!

	var out bytes.Buffer
	if err := Run(context.Background(), fh, cfg, fastOpts(&out)); err != nil {
		t.Fatalf("laptop GPU should auto-guard D3cold instead of refusing: %v", err)
	}
	if v, _ := sys.ReadTrimmed(fh, "/sys/bus/pci/devices/0000:01:00.0/d3cold_allowed"); v != "0" {
		t.Fatalf("expected laptop d3cold_allowed=0, got %q", v)
	}
	if v, _ := sys.ReadTrimmed(fh, "/sys/bus/pci/devices/0000:01:00.0/power/control"); v != "on" {
		t.Fatalf("expected laptop power/control=on, got %q", v)
	}
	if !strings.Contains(out.String(), "laptop GPU") {
		t.Fatalf("expected info log about laptop GPU D3cold guard, got:\n%s", out.String())
	}
}

func TestDisplayBootGPUAndHostCUDA(t *testing.T) {
	fh := sys.NewFakeHost()
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	addFakeCard(fh, fakeCardSpec{
		bdf: "0000:03:00.0", deviceID: 0x2786, bootVGA: true, hasSRIOV: true, totalVFs: 4,
	})
	// Attach simple-framebuffer.0 under the PF's PCI device dir.
	fbReal := "/sys/devices/pci0000:00/0000:00:03.0/0000:03:00.0/simple-framebuffer.0"
	fh.AddSymlink("/sys/bus/platform/devices/simple-framebuffer.0", fbReal)
	fh.AddSymlink(filepath.Join(fbReal, "driver"), "/sys/bus/platform/drivers/simple-framebuffer")
	fh.AddFile("/sys/bus/platform/drivers/simple-framebuffer/unbind", "")
	fh.UnitsActive["display-manager.service"] = true

	vfMap := map[string][]string{"0000:03:00.0": {"0000:03:00.4"}}
	wireStandardExecHandler(fh, vfMap)

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF}
	cfg.VFs = 1
	cfg.HostDisplay = config.HostDisplayConsole
	cfg.HostCUDA = true

	// Without --stop-display-manager, refuses cleanly (exit 3).
	var out bytes.Buffer
	err := Run(context.Background(), fh, cfg, fastOpts(&out))
	assertExitCode(t, err, ExitRefused)

	// With StopDM=true, stops DM, hands off fb, loads nvidia_uvm + nvidia_modeset/drm with gpu_allow=0x300, restarts DM.
	opts := fastOpts(&out)
	opts.StopDM = true
	if err := Run(context.Background(), fh, cfg, opts); err != nil {
		t.Fatalf("host_display=console activation failed: %v\n%s", err, out.String())
	}
	if v, _ := sys.ReadTrimmed(fh, "/sys/bus/platform/drivers/simple-framebuffer/unbind"); v != "simple-framebuffer.0" {
		t.Fatalf("expected simple-framebuffer.0 unbound, got %q", v)
	}
	var sawUVM, sawModeset, sawDRM bool
	for _, call := range fh.Calls {
		if call.Name != "modprobe" || len(call.Args) == 0 {
			continue
		}
		joined := strings.Join(call.Args, " ")
		switch call.Args[0] {
		case "nvidia_uvm":
			sawUVM = true
		case "nvidia_modeset":
			if strings.Contains(joined, "gpu_allow=0x300") {
				sawModeset = true
			}
		case "nvidia_drm":
			if strings.Contains(joined, "modeset=1") && strings.Contains(joined, "fbdev=1") && strings.Contains(joined, "gpu_allow=0x300") && !strings.Contains(joined, "fbdev=0") {
				sawDRM = true
			}
		}
	}
	if !sawUVM || !sawModeset || !sawDRM {
		t.Fatalf("expected uvm=%v modeset=%v drm=%v (calls=%+v)", sawUVM, sawModeset, sawDRM, fh.Calls)
	}
	if !fh.UnitsActive["display-manager.service"] {
		t.Fatalf("expected display-manager.service restarted after activation")
	}
}

func TestHostDisplayNvidiaDRMFBDev(t *testing.T) {
	cases := []struct {
		name      string
		mode      config.HostDisplayMode
		wantFBDev string
		forbidArg string
	}{
		{
			name:      "console",
			mode:      config.HostDisplayConsole,
			wantFBDev: "fbdev=1",
			forbidArg: "fbdev=0",
		},
		{
			name:      "desktop",
			mode:      config.HostDisplayDesktop,
			wantFBDev: "fbdev=0",
			forbidArg: "fbdev=1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fh := sys.NewFakeHost()
			adaBDF, _ := devices.ParsePF("0000:03:00.0")
			addFakeCard(fh, fakeCardSpec{
				bdf: "0000:03:00.0", deviceID: 0x2786, bootVGA: true, hasSRIOV: true, totalVFs: 4,
			})
			vfMap := map[string][]string{"0000:03:00.0": {"0000:03:00.4"}}
			wireStandardExecHandler(fh, vfMap)

			cfg := config.Default()
			cfg.BDFs = []devices.BDF{adaBDF}
			cfg.VFs = 1
			cfg.HostDisplay = tc.mode

			var out bytes.Buffer
			if err := Run(context.Background(), fh, cfg, fastOpts(&out)); err != nil {
				t.Fatalf("host_display=%s activation failed: %v\n%s", tc.mode, err, out.String())
			}

			var drmArgs []string
			for _, call := range fh.Calls {
				if call.Name == "modprobe" && len(call.Args) > 0 && call.Args[0] == "nvidia_drm" {
					drmArgs = call.Args
					break
				}
			}
			if len(drmArgs) == 0 {
				t.Fatalf("expected modprobe nvidia_drm call for host_display=%s (calls=%+v)", tc.mode, fh.Calls)
			}
			joined := strings.Join(drmArgs, " ")
			for _, want := range []string{"modeset=1", tc.wantFBDev, "gpu_allow=0x300"} {
				if !strings.Contains(joined, want) {
					t.Fatalf("host_display=%s: expected %q in modprobe nvidia_drm args %q", tc.mode, want, joined)
				}
			}
			if strings.Contains(joined, tc.forbidArg) {
				t.Fatalf("host_display=%s: unexpected %q in modprobe nvidia_drm args %q", tc.mode, tc.forbidArg, joined)
			}
		})
	}
}

func TestKernelSkipBusyLockAndClearLock(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF}
	cfg.VFs = 1

	t.Run("kernel_skip", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.ProcCmdline = "BOOT_IMAGE=/vmlinuz geforce_sriov.skip quiet"
		var out bytes.Buffer
		if err := Run(context.Background(), fh, cfg, fastOpts(&out)); err != nil {
			t.Fatalf("expected nil on geforce_sriov.skip, got %v", err)
		}
		if len(fh.Calls) != 0 {
			t.Fatalf("expected zero calls on geforce_sriov.skip")
		}
	})

	t.Run("busy_lock_exit_4", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.Locks[config.LockPath] = true
		var out bytes.Buffer
		err := Run(context.Background(), fh, cfg, fastOpts(&out))
		assertExitCode(t, err, ExitBusy)
	})

	t.Run("prepare_attempt_same_boot_vs_clear_lock", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{bdf: "0000:03:00.0", deviceID: 0x2786, hasSRIOV: true, totalVFs: 1})
		vfMap := map[string][]string{"0000:03:00.0": {"0000:03:00.4"}}
		wireStandardExecHandler(fh, vfMap)
		fh.AddFileBytes(config.PrepareAttemptPath, config.FormatPrepareAttempt(config.PrepareAttempt{
			BootID: fh.Boot, Reason: "remove-rescan:0000:03:00.0",
		}), 0o644)

		var out bytes.Buffer
		err := Run(context.Background(), fh, cfg, fastOpts(&out))
		assertExitCode(t, err, ExitColdCycle)

		opts := fastOpts(&out)
		opts.ClearLock = true
		if err := Run(context.Background(), fh, cfg, opts); err != nil {
			t.Fatalf("expected --clear-lock to clear stale lock and succeed, got %v", err)
		}
	})
}

func TestLiveSchedulerAndLoadDriverAndNumVFsFallback(t *testing.T) {
	fh := sys.NewFakeHost()
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	addFakeCard(fh, fakeCardSpec{
		bdf: "0000:03:00.0", deviceID: 0x2786, hasSRIOV: true, totalVFs: 4, driver: "nvidia",
	})
	fh.AddFile("/proc/driver/nvidia/params", "EnableGpuFirmware: 0\n")

	// Exercise native VF enable + live scheduler without external sriov-manage.
	wireFakePCISysfs(fh, map[string][]string{"0000:03:00.0": {"0000:03:00.4", "0000:03:00.5"}})
	schedPolicy := "Best Effort"
	fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		switch name {
		case "modprobe":
			if len(args) > 0 {
				fh.AddFile(fmt.Sprintf("/sys/module/%s/refcnt", args[0]), "0\n")
				if args[0] == "pci-pf-stub" {
					fh.AddFile("/sys/bus/pci/drivers/pci-pf-stub/bind", "")
					fh.AddFile("/sys/bus/pci/drivers/pci-pf-stub/unbind", "")
					fh.AddFile("/sys/bus/pci/drivers/pci-pf-stub/new_id", "")
					fh.AddFile("/sys/bus/pci/drivers/pci-pf-stub/remove_id", "")
				}
				if args[0] == "geforce_sriov" {
					fh.AddFile("/sys/module/geforce_sriov/parameters/bdfs", "0000:03:00.0\n")
					fh.AddFile("/sys/module/geforce_sriov/parameters/vfs", "2\n")
					fh.AddFile("/sys/module/geforce_sriov/parameters/ari", "Y\n")
					fh.AddFile("/sys/module/geforce_sriov/parameters/msix", "Y\n")
					fh.AddFile("/sys/module/geforce_sriov/parameters/blackwell_bdfs", "\n")
					fh.AddFile("/sys/module/geforce_sriov/parameters/blackwell_vfs", "0\n")
					fh.AddFile("/sys/module/geforce_sriov/parameters/pf_vfs", "\n")
				}
			}
			return sys.ExecResult{}, nil
		case "nvidia-smi":
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "set-scheduler-state") && strings.Contains(joined, "-p 2") {
				schedPolicy = "Equal Share"
				return sys.ExecResult{}, nil
			}
			return sys.ExecResult{Stdout: "Scheduler Policy : " + schedPolicy + "\n"}, nil
		case "systemctl":
			if len(args) >= 2 && args[0] == "start" {
				fh.UnitsActive[args[len(args)-1]] = true
			}
			return sys.ExecResult{}, nil
		}
		return sys.ExecResult{}, nil
	}

	// Test RunLivepatch --load-driver with HostCUDA=true.
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF}
	cfg.VFs = 2
	cfg.HostCUDA = true
	cfg.SchedulerPerCard[adaBDF] = config.SchedEqualShare

	var out bytes.Buffer
	lpOpts := fastOpts(&out)
	lpOpts.LoadDriver = true
	if err := RunLivepatch(context.Background(), fh, cfg, lpOpts); err != nil {
		t.Fatalf("RunLivepatch --load-driver failed: %v", err)
	}
	if !moduleLoaded(fh, "nvidia") || !moduleLoaded(fh, "nvidia_vgpu_vfio") || !moduleLoaded(fh, "nvidia_uvm") {
		t.Fatalf("expected nvidia, nvidia_vgpu_vfio, nvidia_uvm loaded by RunLivepatch --load-driver")
	}

	// Simulate VFs appearing once sriov_numvfs is written: pre-create virtfn links for verification.
	addFakeVFs(fh, "0000:03:00.0", []string{"0000:03:00.4", "0000:03:00.5"}, "nvidia", 0)
	// Reset sriov_numvfs to 0 so fallback write path runs and sets it back to 2.
	pfReal, _ := fh.Realpath("/sys/bus/pci/devices/0000:03:00.0")
	fh.AddFile(filepath.Join(pfReal, "sriov_numvfs"), "0\n")

	if err := Run(context.Background(), fh, cfg, fastOpts(&out)); err != nil {
		t.Fatalf("Run with sriov_numvfs fallback + live scheduler failed: %v", err)
	}
	if v, _ := sys.ReadTrimmed(fh, filepath.Join(pfReal, "sriov_numvfs")); v != strconv.Itoa(2) {
		t.Fatalf("expected sriov_numvfs=2 via fallback, got %q", v)
	}
	if schedPolicy != "Equal Share" {
		t.Fatalf("expected live scheduler set to Equal Share, got %q", schedPolicy)
	}
}

// rescanResetHost wraps FakeHost to emulate Linux pci_device_add() resetting a PF's
// d3cold_allowed and power/control back to defaults when a PCI bus rescan occurs.
type rescanResetHost struct {
	*sys.FakeHost
	pfRealDir string
	rescanned bool
}

func (r *rescanResetHost) WriteFile(p string, data []byte, perm fs.FileMode) error {
	if err := r.FakeHost.WriteFile(p, data, perm); err != nil {
		return err
	}
	if strings.HasSuffix(p, "/rescan") {
		r.rescanned = true
		r.FakeHost.AddFile(filepath.Join(r.pfRealDir, "d3cold_allowed"), "1\n")
		r.FakeHost.AddFile(filepath.Join(r.pfRealDir, "power", "control"), "auto\n")
		r.FakeHost.AddFile(filepath.Join(r.pfRealDir, "sriov_totalvfs"), "4\n")
		r.FakeHost.AddFile(filepath.Join(r.pfRealDir, "sriov_numvfs"), "0\n")
	}
	return nil
}

func TestAmpereLivepatchAndLaptopD3ColdPostRescan(t *testing.T) {
	// 1. Ampere desktop RTX 3090 (0x2204): PlanLivepatch emits bdfs + vfs=4, no blackwell_bdfs.
	ampBDF, _ := devices.ParsePF("0000:01:00.0")
	cfgDesk := config.Default()
	cfgDesk.BDFs = []devices.BDF{ampBDF}
	lp := PlanLivepatch(cfgDesk, []CardInfo{{
		BDF:         ampBDF,
		Present:     true,
		Vendor:      devices.VendorNVIDIA,
		DeviceID:    0x2204,
		Device:      devices.Entry(0x2204),
		HWTotalVFs:  0,
		SRIOVOffset: 4,
		SRIOVStride: 1,
	}})
	wantArgs := []string{"geforce_sriov", "bdfs=0000:01:00.0", "vfs=4", "ari=1", "msix=1"}
	if !reflect.DeepEqual(lp.ModprobeArgs(), wantArgs) || !lp.AnyLivepatch || !lp.AnyIdentity || len(lp.BlackwellBDFs) != 0 {
		t.Fatalf("Ampere PlanLivepatch = %+v, args=%v, want %v", lp, lp.ModprobeArgs(), wantArgs)
	}

	// 2. Ampere laptop RTX 3060 Laptop GPU (0x2520) needing remove+rescan (hidden SR-IOV):
	// First verify prepareCardsPCI directly with rescanResetHost emulating Linux
	// pci_device_add() resetting PF d3cold_allowed=1 and power/control=auto on rescan.
	fh := sys.NewFakeHost()
	lapBDF, _ := devices.ParsePF("0000:02:00.0")
	addFakeCard(fh, fakeCardSpec{
		bdf: "0000:02:00.0", deviceID: 0x2520, hasSRIOV: false,
	})
	bridgeDir := "/sys/devices/pci0000:00/0000:00:02.0"
	pfReal := bridgeDir + "/0000:02:00.0"
	fh.AddFile(filepath.Join(bridgeDir, "d3cold_allowed"), "1\n")
	fh.AddFile(filepath.Join(bridgeDir, "power", "control"), "auto\n")

	wrapped := &rescanResetHost{FakeHost: fh, pfRealDir: pfReal}
	cfgLap := config.Default()
	cfgLap.BDFs = []devices.BDF{lapBDF}
	cfgLap.VFs = 4
	cfgLap.D3ColdOff = false // must auto-guard listed Ampere laptop

	var out bytes.Buffer
	lapCards := []CardInfo{InspectCard(wrapped, lapBDF)}
	lapLP := PlanLivepatch(cfgLap, lapCards)
	if err := prepareCardsPCI(context.Background(), wrapped, cfgLap, lapCards, lapLP, fastOpts(&out)); err != nil {
		t.Fatalf("Ampere laptop prepareCardsPCI failed: %v\nlog:\n%s", err, out.String())
	}
	if !wrapped.rescanned {
		t.Fatalf("expected PCI remove/rescan to execute for hidden-SRIOV Ampere laptop")
	}
	if v, _ := sys.ReadTrimmed(fh, filepath.Join(pfReal, "d3cold_allowed")); v != "0" {
		t.Fatalf("post-rescan PF d3cold_allowed = %q, want 0", v)
	}
	if v, _ := sys.ReadTrimmed(fh, filepath.Join(pfReal, "power", "control")); v != "on" {
		t.Fatalf("post-rescan PF power/control = %q, want on", v)
	}
	if v, _ := sys.ReadTrimmed(fh, filepath.Join(bridgeDir, "d3cold_allowed")); v != "0" {
		t.Fatalf("parent bridge d3cold_allowed = %q, want 0", v)
	}
	if v, _ := sys.ReadTrimmed(fh, filepath.Join(bridgeDir, "power", "control")); v != "on" {
		t.Fatalf("parent bridge power/control = %q, want on (must not revert to auto on laptop)", v)
	}

	// 2b. Full Run on Ampere laptop RTX 3060 Laptop GPU (0x2520) via FakeHost.
	fhFull := sys.NewFakeHost()
	addFakeCard(fhFull, fakeCardSpec{
		bdf: "0000:02:00.0", deviceID: 0x2520, hasSRIOV: false,
	})
	fhFull.AddFile(filepath.Join(bridgeDir, "d3cold_allowed"), "1\n")
	fhFull.AddFile(filepath.Join(bridgeDir, "power", "control"), "auto\n")
	vfMap := map[string][]string{
		"0000:02:00.0": {"0000:02:00.4", "0000:02:00.5", "0000:02:00.6", "0000:02:00.7"},
	}
	wireStandardExecHandler(fhFull, vfMap)
	out.Reset()
	if err := Run(context.Background(), fhFull, cfgLap, fastOpts(&out)); err != nil {
		t.Fatalf("Ampere laptop full activation failed: %v\nlog:\n%s", err, out.String())
	}
	if v, _ := sys.ReadTrimmed(fhFull, filepath.Join(bridgeDir, "power", "control")); v != "on" {
		t.Fatalf("full Run parent bridge power/control = %q, want on", v)
	}

	// 3. Root-port guard refuses shared bus on Ampere laptop (RTX 3070/3080 Mobile).
	fhShared := sys.NewFakeHost()
	addFakeCard(fhShared, fakeCardSpec{bdf: "0000:01:00.0", deviceID: 0x249d, hasSRIOV: false})
	otherReal := "/sys/devices/pci0000:00/0000:00:01.0/0000:01:01.0"
	fhShared.AddSymlink("/sys/bus/pci/devices/0000:01:01.0", otherReal)
	fhShared.AddFile(filepath.Join(otherReal, "vendor"), "0x8086\n")
	fhShared.AddFile(filepath.Join(otherReal, "device"), "0x1234\n")
	fhShared.AddFile(filepath.Join(otherReal, "class"), "0x020000\n")
	sharedCard := InspectCard(fhShared, ampBDF)
	if !sharedCard.Device.Laptop || sharedCard.Device.Generation != devices.GenAmpere {
		t.Fatalf("expected listed Ampere laptop 0x249d, got %+v", sharedCard.Device)
	}
	assertExitCode(t, CheckRootPortSafety(sharedCard), ExitRefused)
}

func TestEnsureDaemonsRestartsMgrWhenVFSysfsMissing(t *testing.T) {
	pfBDF, _ := devices.ParsePF("0000:03:00.0")
	vfBDF := "0000:03:00.4"

	// Case 1: nvidia-vgpu-mgr is already active, nvidia-vgpud is inactive (oneshot/skipped at boot),
	// and VF lacks nvidia/current_vgpu_type -> ensureDaemons must restart nvidia-vgpu-mgr.
	fh := sys.NewFakeHost()
	addFakeCard(fh, fakeCardSpec{bdf: pfBDF.String(), deviceID: 0x2783, hasSRIOV: true, totalVFs: 3})
	addFakeVFs(fh, pfBDF.String(), []string{vfBDF}, "nvidia", 0)
	vfReal, _ := fh.Realpath("/sys/bus/pci/devices/" + vfBDF)
	_ = fh.Remove(filepath.Join(vfReal, "nvidia", "current_vgpu_type"))
	fh.UnitsActive["nvidia-vgpu-mgr.service"] = true

	restartedMgr := false
	fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "systemctl" && len(args) >= 2 && args[0] == "restart" && args[1] == "nvidia-vgpu-mgr.service" {
			restartedMgr = true
			fh.AddFile(filepath.Join(vfReal, "nvidia", "current_vgpu_type"), "0\n")
		}
		return sys.ExecResult{ExitCode: 0}, nil
	}

	var out bytes.Buffer
	cards := []CardInfo{InspectCard(fh, pfBDF)}
	if err := ensureDaemons(context.Background(), fh, cards, fastOpts(&out)); err != nil {
		t.Fatalf("ensureDaemons (missing VF sysfs) failed: %v", err)
	}
	if !restartedMgr {
		t.Fatalf("expected systemctl restart nvidia-vgpu-mgr.service when VF sysfs missing, got log:\n%s", out.String())
	}

	// Case 2: VF already has nvidia/current_vgpu_type -> must NOT restart nvidia-vgpu-mgr (running VMs safe).
	restartedMgr = false
	out.Reset()
	if err := ensureDaemons(context.Background(), fh, cards, fastOpts(&out)); err != nil {
		t.Fatalf("ensureDaemons (present VF sysfs) failed: %v", err)
	}
	if restartedMgr {
		t.Fatalf("unexpected systemctl restart nvidia-vgpu-mgr.service when VF sysfs already exists:\n%s", out.String())
	}
}

func TestActivateServiceUnitHasNoPrematureLoadDriver(t *testing.T) {
	raw, err := geforcesriov.SystemdUnits.ReadFile("systemd/geforce-sriov-activate.service.in")
	if err != nil {
		t.Fatalf("read embedded geforce-sriov-activate.service.in: %v", err)
	}
	text := string(raw)
	if strings.Contains(text, "livepatch --load-driver") {
		t.Fatalf("geforce-sriov-activate.service.in must not run livepatch --load-driver before activate --before-daemons:\n%s", text)
	}
	if !strings.Contains(text, "ExecStart=@BINDIR@/geforce-sriov activate --before-daemons") {
		t.Fatalf("geforce-sriov-activate.service.in missing activate --before-daemons ExecStart:\n%s", text)
	}
}

type writeTrackHost struct {
	*sys.FakeHost
	writes []string
}

func (w *writeTrackHost) WriteFile(p string, data []byte, perm fs.FileMode) error {
	w.writes = append(w.writes, p)
	return w.FakeHost.WriteFile(p, data, perm)
}

func TestWriteVFParamsAndComposer(t *testing.T) {
	pfBDF, _ := devices.ParsePF("0000:04:00.0")
	vfBDF, _ := devices.ParseBDF("0000:04:00.2")
	paramsPath := "/sys/bus/pci/devices/0000:04:00.2/nvidia/vgpu_params"

	t.Run("single_param_trailing_newline", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:04:00.0", deviceID: 0x2d04, hasSRIOV: true, totalVFs: 2, numVFs: 1, hwTotalVFs: 2, driver: "nvidia",
		})
		addFakeVFs(fh, "0000:04:00.0", []string{"0000:04:00.2"}, "nvidia", 1521)

		var out bytes.Buffer
		params := []VFParam{{Key: "frame_rate_limiter", Value: "0"}}
		if err := writeVFParams(fh, vfBDF, params, fastOpts(&out)); err != nil {
			t.Fatalf("writeVFParams single failed: %v", err)
		}
		raw, err := fh.ReadFile(paramsPath)
		if err != nil {
			t.Fatalf("read vgpu_params: %v", err)
		}
		if string(raw) != "frame_rate_limiter=0\n" {
			t.Fatalf("got %q, want %q", string(raw), "frame_rate_limiter=0\n")
		}
	})

	t.Run("composed_multi_params_sorted_with_trailing_newline", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:04:00.0", deviceID: 0x2d04, hasSRIOV: true, totalVFs: 2, numVFs: 1, hwTotalVFs: 2, driver: "nvidia",
		})
		addFakeVFs(fh, "0000:04:00.0", []string{"0000:04:00.2"}, "nvidia", 1521)

		var out bytes.Buffer
		// Pass keys out of order to verify deterministic lexicographical sorting.
		params := []VFParam{
			{Key: "override_bar1_size", Value: "1"},
			{Key: "frame_rate_limiter", Value: "0"},
			{Key: "disable_vab", Value: "1"},
		}
		if err := writeVFParams(fh, vfBDF, params, fastOpts(&out)); err != nil {
			t.Fatalf("writeVFParams multi failed: %v", err)
		}
		raw, err := fh.ReadFile(paramsPath)
		if err != nil {
			t.Fatalf("read vgpu_params: %v", err)
		}
		want := "disable_vab=1,frame_rate_limiter=0,override_bar1_size=1\n"
		if string(raw) != want {
			t.Fatalf("got %q, want %q", string(raw), want)
		}
	})

	t.Run("empty_params_performs_no_sysfs_write", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:04:00.0", deviceID: 0x2d04, hasSRIOV: true, totalVFs: 2, numVFs: 1, hwTotalVFs: 2, driver: "nvidia",
		})
		addFakeVFs(fh, "0000:04:00.0", []string{"0000:04:00.2"}, "nvidia", 1521)
		tracked := &writeTrackHost{FakeHost: fh}

		var out bytes.Buffer
		if err := writeVFParams(tracked, vfBDF, nil, fastOpts(&out)); err != nil {
			t.Fatalf("writeVFParams(nil) failed: %v", err)
		}
		if err := writeVFParams(tracked, vfBDF, []VFParam{}, fastOpts(&out)); err != nil {
			t.Fatalf("writeVFParams(empty) failed: %v", err)
		}
		if len(tracked.writes) != 0 {
			t.Fatalf("expected zero sysfs writes for empty params, got %v", tracked.writes)
		}
	})

	t.Run("vfParamsForCard_and_HasAnyVFParams", func(t *testing.T) {
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pfBDF}
		// Default VFBAR1 is "auto" (D-DEFAULT-DC-WS), so linux_interrupt_optimization=1 and override_bar1_size=1 are emitted.
		wantDefault := []VFParam{
			{Key: "linux_interrupt_optimization", Value: "1"},
			{Key: "override_bar1_size", Value: "1"},
		}
		if got := vfParamsForCard(cfg, pfBDF); !reflect.DeepEqual(got, wantDefault) {
			t.Fatalf("expected linux_interrupt_optimization=1 + override_bar1_size=1 for default config, got %+v", got)
		}
		if !cfg.HasAnyVFParams() {
			t.Fatalf("expected HasAnyVFParams=true when VFBAR1 is auto")
		}

		cfg.VFBAR1 = config.VFBAR1Off
		wantIntOpt := []VFParam{{Key: "linux_interrupt_optimization", Value: "1"}}
		if got := vfParamsForCard(cfg, pfBDF); !reflect.DeepEqual(got, wantIntOpt) {
			t.Fatalf("expected linux_interrupt_optimization=1 when VFBAR1=off and FRL=default, got %+v", got)
		}
		if !cfg.HasAnyVFParams() {
			t.Fatalf("expected HasAnyVFParams=true when a card is selected")
		}

		cfg.FRLPerCard[pfBDF] = config.FRLOff
		wantFRL := []VFParam{
			{Key: "frame_rate_limiter", Value: "0"},
			{Key: "linux_interrupt_optimization", Value: "1"},
		}
		if got := vfParamsForCard(cfg, pfBDF); !reflect.DeepEqual(got, wantFRL) {
			t.Fatalf("vfParamsForCard(FRLOff, VFBAR1=off) = %+v, want %+v", got, wantFRL)
		}
		if !cfg.HasAnyVFParams() {
			t.Fatalf("expected HasAnyVFParams=true when FRLOff is configured")
		}

		cfg.VFBAR1PerCard[pfBDF] = "4g"
		wantBoth := []VFParam{
			{Key: "frame_rate_limiter", Value: "0"},
			{Key: "linux_interrupt_optimization", Value: "1"},
			{Key: "override_bar1_size", Value: "1"},
		}
		if got := vfParamsForCard(cfg, pfBDF); !reflect.DeepEqual(got, wantBoth) {
			t.Fatalf("vfParamsForCard(FRLOff, VFBAR1=4g) = %+v, want %+v", got, wantBoth)
		}
	})
}

func TestNvidiaUVMDisableHMMModprobeArgs(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	wantArgs := []string{"nvidia_uvm", "uvm_disable_hmm=1"}

	t.Run("activate_display_passes_uvm_disable_hmm", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{bdf: "0000:03:00.0", deviceID: 0x2786, hasSRIOV: true, totalVFs: 2})
		wireStandardExecHandler(fh, map[string][]string{"0000:03:00.0": {"0000:03:00.4"}})

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.VFs = 1
		cfg.HostCUDA = true

		var out bytes.Buffer
		if err := Run(context.Background(), fh, cfg, fastOpts(&out)); err != nil {
			t.Fatalf("Run failed: %v\n%s", err, out.String())
		}
		var gotArgs []string
		for _, call := range fh.Calls {
			if call.Name == "modprobe" && len(call.Args) > 0 && call.Args[0] == "nvidia_uvm" {
				gotArgs = call.Args
			}
		}
		if !reflect.DeepEqual(gotArgs, wantArgs) {
			t.Fatalf("activate modprobe nvidia_uvm args = %v, want %v", gotArgs, wantArgs)
		}
	})

	t.Run("livepatch_load_driver_passes_uvm_disable_hmm", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{bdf: "0000:03:00.0", deviceID: 0x2786, hasSRIOV: true, totalVFs: 2})
		wireStandardExecHandler(fh, nil)

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.VFs = 1
		cfg.HostCUDA = true

		var out bytes.Buffer
		opts := fastOpts(&out)
		opts.LoadDriver = true
		if err := RunLivepatch(context.Background(), fh, cfg, opts); err != nil {
			t.Fatalf("RunLivepatch --load-driver failed: %v", err)
		}
		var gotArgs []string
		for _, call := range fh.Calls {
			if call.Name == "modprobe" && len(call.Args) > 0 && call.Args[0] == "nvidia_uvm" {
				gotArgs = call.Args
			}
		}
		if !reflect.DeepEqual(gotArgs, wantArgs) {
			t.Fatalf("RunLivepatch modprobe nvidia_uvm args = %v, want %v", gotArgs, wantArgs)
		}
	})
}

// TestBootDisplayOffScreenNoteBeforeFreeze verifies D152: before releasing or handing off
// a boot GPU's firmware framebuffer with host_display=off, activation writes a final notice
// to /dev/tty0 so the frozen monitor explains how to reach the host and how to enable display.
func TestBootDisplayOffScreenNoteBeforeFreeze(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")

	setupBootFBHost := func(proxmox, hasTTY0 bool) *sys.FakeHost {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:03:00.0", deviceID: 0x2786, bootVGA: true, hasSRIOV: true, totalVFs: 4,
		})
		fbReal := "/sys/devices/pci0000:00/0000:00:03.0/0000:03:00.0/simple-framebuffer.0"
		fh.AddSymlink("/sys/bus/platform/devices/simple-framebuffer.0", fbReal)
		fh.AddSymlink(filepath.Join(fbReal, "driver"), "/sys/bus/platform/drivers/simple-framebuffer")
		fh.AddFile("/sys/bus/platform/drivers/simple-framebuffer/unbind", "")
		if hasTTY0 {
			fh.AddFile("/dev/tty0", "")
		}
		if proxmox {
			fh.AddFile("/usr/share/perl5/PVE/QemuServer.pm", "# pve\n")
		}
		vfMap := map[string][]string{"0000:03:00.0": {"0000:03:00.4"}}
		wireStandardExecHandler(fh, vfMap)
		return fh
	}

	t.Run("writes_tty0_notice_on_proxmox_when_host_display_off", func(t *testing.T) {
		fh := setupBootFBHost(true, true)
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.VFs = 1
		cfg.HostDisplay = config.HostDisplayOff

		var out bytes.Buffer
		if err := Run(context.Background(), fh, cfg, fastOpts(&out)); err != nil {
			t.Fatalf("activation failed: %v\n%s", err, out.String())
		}
		got, err := fh.ReadFile("/dev/tty0")
		if err != nil {
			t.Fatalf("read /dev/tty0: %v", err)
		}
		txt := string(got)
		for _, want := range []string{
			"geforce-sriov: GPU 0000:03:00.0 now runs virtual machines, so the host display is off.",
			"Proxmox VE web interface",
			"sudo geforce-sriov setup --host-display console (or desktop).",
		} {
			if !strings.Contains(txt, want) {
				t.Fatalf("expected %q in /dev/tty0 notice, got:\n%s", want, txt)
			}
		}
	})

	t.Run("writes_ssh_only_notice_on_non_proxmox", func(t *testing.T) {
		fh := setupBootFBHost(false, true)
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.VFs = 1
		cfg.HostDisplay = config.HostDisplayOff

		var out bytes.Buffer
		if err := Run(context.Background(), fh, cfg, fastOpts(&out)); err != nil {
			t.Fatalf("activation failed: %v\n%s", err, out.String())
		}
		got, err := fh.ReadFile("/dev/tty0")
		if err != nil {
			t.Fatalf("read /dev/tty0: %v", err)
		}
		txt := string(got)
		if !strings.Contains(txt, "Reach this host over SSH.") || strings.Contains(txt, "Proxmox VE") {
			t.Fatalf("expected SSH-only notice on non-Proxmox host, got:\n%s", txt)
		}
	})

	t.Run("skips_tty0_notice_when_host_display_console", func(t *testing.T) {
		fh := setupBootFBHost(true, true)
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.VFs = 1
		cfg.HostDisplay = config.HostDisplayConsole

		var out bytes.Buffer
		if err := Run(context.Background(), fh, cfg, fastOpts(&out)); err != nil {
			t.Fatalf("activation failed: %v\n%s", err, out.String())
		}
		got, err := fh.ReadFile("/dev/tty0")
		if err != nil {
			t.Fatalf("read /dev/tty0: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("expected /dev/tty0 untouched when host_display=console, got:\n%s", string(got))
		}
	})

	t.Run("missing_tty0_never_fails_or_creates_regular_file", func(t *testing.T) {
		fh := setupBootFBHost(false, false)
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.VFs = 1
		cfg.HostDisplay = config.HostDisplayOff

		var out bytes.Buffer
		if err := Run(context.Background(), fh, cfg, fastOpts(&out)); err != nil {
			t.Fatalf("activation failed when /dev/tty0 absent: %v\n%s", err, out.String())
		}
		if _, err := fh.Stat("/dev/tty0"); err == nil {
			t.Fatalf("expected activation not to create /dev/tty0 when absent")
		}
	})
}

func TestRunActivatingCleanupDMRestartAndKeeperWarn(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")

	t.Run("ExitRefused_cleans_up_activating_marker", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:03:00.0", deviceID: 0x2786, hasSRIOV: true, totalVFs: 4,
			resource: resourceBAR0Unassigned,
		})
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		var out bytes.Buffer
		err := Run(context.Background(), fh, cfg, fastOpts(&out))
		assertExitCode(t, err, ExitRefused)
		if _, serr := fh.Stat(config.ActivatingPath); serr == nil {
			t.Fatalf("ExitRefused left %s wedged on disk", config.ActivatingPath)
		}
	})

	t.Run("StageBeforeDaemons_preserves_activating_until_StageAfterDaemons_finishes_or_fails", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{bdf: "0000:03:00.0", deviceID: 0x2786, hasSRIOV: true, totalVFs: 4})
		wireStandardExecHandler(fh, map[string][]string{"0000:03:00.0": {"0000:03:00.4"}})

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.VFs = 1

		var out bytes.Buffer
		optsBefore := fastOpts(&out)
		optsBefore.Stage = StageBeforeDaemons
		if err := Run(context.Background(), fh, cfg, optsBefore); err != nil {
			t.Fatalf("StageBeforeDaemons failed: %v\n%s", err, out.String())
		}
		if _, serr := fh.Stat(config.ActivatingPath); serr != nil {
			t.Fatalf("clean StageBeforeDaemons must preserve %s for StageAfterDaemons, got: %v", config.ActivatingPath, serr)
		}

		// Now trigger ExitRefused during StageAfterDaemons (CHID-0 conflict) and confirm cleanup.
		cfgFail := cfg
		cfgFail.HostCUDA = true
		cfgFail.VFTypesPerCard[adaBDF] = []int{944}
		optsAfter := fastOpts(&out)
		optsAfter.Stage = StageAfterDaemons
		err := Run(context.Background(), fh, cfgFail, optsAfter)
		assertExitCode(t, err, ExitRefused)
		if !strings.Contains(err.Error(), "--host-cuda off") || !strings.Contains(err.Error(), "--vf-types 0000:03:00.0=default") {
			t.Fatalf("expected actionable flags in CHID-0 refusal, got: %v", err)
		}
		if _, serr := fh.Stat(config.ActivatingPath); serr == nil {
			t.Fatalf("StageAfterDaemons ExitRefused left %s wedged on disk", config.ActivatingPath)
		}
	})

	t.Run("dmStopped_restarts_display_manager_on_mid_run_error_unless_prepare_attempt_set", func(t *testing.T) {
		for _, withPrepareAttempt := range []bool{false, true} {
			name := "no_prepare_attempt_restarts_dm"
			if withPrepareAttempt {
				name = "prepare_attempt_skips_dm_restart"
			}
			t.Run(name, func(t *testing.T) {
				fh := sys.NewFakeHost()
				addFakeCard(fh, fakeCardSpec{bdf: "0000:03:00.0", deviceID: 0x2786, bootVGA: true, hasSRIOV: true, totalVFs: 4})
				wireStandardExecHandler(fh, map[string][]string{"0000:03:00.0": {"0000:03:00.4"}})
				fh.UnitsActive["display-manager.service"] = true

				var dmStopCount, dmStartCount int
				baseExec := fh.ExecHandler
				fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
					if name == "systemctl" && len(args) >= 2 && args[1] == "display-manager.service" {
						if args[0] == "stop" {
							dmStopCount++
							fh.UnitsActive["display-manager.service"] = false
							return sys.ExecResult{}, nil
						}
						if args[0] == "start" {
							dmStartCount++
							fh.UnitsActive["display-manager.service"] = true
							return sys.ExecResult{}, nil
						}
					}
					if name == "modprobe" && len(args) > 0 && args[0] == "nvidia" {
						if withPrepareAttempt {
							fh.AddFile(config.PrepareAttemptPath, "boot_id=test\nreason=wedged\n")
						}
						return sys.ExecResult{ExitCode: 1, Stderr: "modprobe failed"}, errors.New("exit 1")
					}
					return baseExec(name, args)
				}

				cfg := config.Default()
				cfg.BDFs = []devices.BDF{adaBDF}
				cfg.HostDisplay = config.HostDisplayDesktop

				var out bytes.Buffer
				opts := fastOpts(&out)
				opts.StopDM = true
				err := Run(context.Background(), fh, cfg, opts)
				if err == nil {
					t.Fatalf("expected modprobe failure")
				}
				if dmStopCount != 1 {
					t.Fatalf("expected display-manager.service stopped once before modprobe failure, got %d\nerr=%v\nlog:\n%s", dmStopCount, err, out.String())
				}
				if _, serr := fh.Stat(config.ActivatingPath); serr == nil {
					t.Fatalf("error path left %s on disk", config.ActivatingPath)
				}
				wantStart := 1
				if withPrepareAttempt {
					wantStart = 0
				}
				if dmStartCount != wantStart {
					t.Fatalf("display-manager.service start count=%d, want %d (prepareAttempt=%v)", dmStartCount, wantStart, withPrepareAttempt)
				}
				wantActive := !withPrepareAttempt
				if fh.UnitsActive["display-manager.service"] != wantActive {
					t.Fatalf("display-manager.service active=%v, want %v (prepareAttempt=%v)", fh.UnitsActive["display-manager.service"], wantActive, withPrepareAttempt)
				}
			})
		}
	})

	t.Run("syncKeeperWatch_logs_warning_on_systemctl_failure", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.AddFile("/etc/systemd/system/"+retypePath, "[Unit]\n")
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			return sys.ExecResult{ExitCode: 1, Stderr: "Failed to start unit"}, errors.New("exit 1")
		}
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		var out, errBuf bytes.Buffer
		opts := fastOpts(&out)
		opts.ErrOut = &errBuf
		syncKeeperWatch(context.Background(), fh, cfg, opts)
		if !strings.Contains(errBuf.String(), "warning:") || !strings.Contains(errBuf.String(), retypePath) {
			t.Fatalf("expected warning in ErrOut when systemctl fails, got %q", errBuf.String())
		}
	})
}
