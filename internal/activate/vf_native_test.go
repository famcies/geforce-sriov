package activate

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestEnableCardVFsNative_CreatesExactVFsAndNeverTouchesAudio(t *testing.T) {
	fh := sys.NewFakeHost()
	pfBDF, _ := devices.ParsePF("0000:01:00.0")
	audioBDF := "0000:01:00.1"

	addFakeCard(fh, fakeCardSpec{
		bdf:      pfBDF.String(),
		deviceID: 0x2f04, // RTX 5070 (GB205)
		hasSRIOV: true,
		totalVFs: 16,
		numVFs:   0,
		driver:   "nvidia",
		companions: []struct{ bdf, driver string }{
			{bdf: audioBDF, driver: "snd_hda_intel"},
		},
	})
	fh.AddFile("/proc/driver/nvidia/gpus/0000:01:00.0/unbindLock", "0\n")
	fh.AddFile(config.DefaultSRIOVTool, "#!/bin/sh\n")
	fh.UnitsActive["nvidia-xid-logd.service"] = true
	fh.LookPaths["nvidia-smi"] = "/usr/bin/nvidia-smi"

	vfMap := map[string][]string{
		"0000:01:00.0": {"0000:01:00.4", "0000:01:00.5", "0000:01:00.6", "0000:01:00.7"},
	}
	wireStandardExecHandler(fh, vfMap)
	baseHook := fh.WriteHook

	var writes []string
	var audioTouched []string
	var wroteNumVFs string
	fh.WriteHook = func(resolvedPath string, data []byte) error {
		val := strings.TrimSpace(string(data))
		writes = append(writes, resolvedPath+"="+val)
		if strings.Contains(resolvedPath, audioBDF) || val == audioBDF {
			audioTouched = append(audioTouched, resolvedPath+"="+val)
		}
		if strings.HasSuffix(resolvedPath, "/0000:01:00.0/sriov_numvfs") {
			wroteNumVFs = val
		}
		return baseHook(resolvedPath, data)
	}

	var out bytes.Buffer
	card := InspectCard(fh, pfBDF)
	opts := fastOpts(&out)
	if err := enableCardVFs(context.Background(), fh, config.Default(), &card, 4, opts); err != nil {
		t.Fatalf("enableCardVFs native failed: %v\nlog:\n%s", err, out.String())
	}

	if wroteNumVFs != "4" {
		t.Fatalf("sriov_numvfs written = %q, want %q (clamped to wantVFs, not totalVFs=16)", wroteNumVFs, "4")
	}
	if len(audioTouched) > 0 {
		t.Fatalf("native VF enable MUST NEVER touch .1 HDMI audio; got writes: %v", audioTouched)
	}
	if drv := readDriverName(fh, fh.SysfsPath("bus", "pci", "devices", audioBDF)); drv != "snd_hda_intel" {
		t.Fatalf("audio companion driver = %q, want snd_hda_intel", drv)
	}
	if card.NumVFs != 4 || card.Driver != "nvidia" {
		t.Fatalf("post-enable card state: numVFs=%d driver=%q", card.NumVFs, card.Driver)
	}
	for _, vf := range ListVFs(fh, pfBDF) {
		if drv := readDriverName(fh, fh.SysfsPath("bus", "pci", "devices", vf.String())); drv != "nvidia" {
			t.Fatalf("VF %s bound to %q, want nvidia", vf, drv)
		}
	}
	// Verify driver_override was cleared on PF.
	if ov, _ := sys.ReadTrimmed(fh, fh.SysfsPath("bus", "pci", "devices", pfBDF.String(), "driver_override")); ov != "" {
		t.Fatalf("PF driver_override not cleared: %q", ov)
	}
	// Verify external sriov-manage was never called, pci-pf-stub was loaded, nvidia-xid-logd restarted, nvidia-smi -pm 1 ran.
	var sawModprobePFStub, sawStopXid, sawStartXid, sawPM1 bool
	for _, c := range fh.Calls {
		if c.Name == config.DefaultSRIOVTool {
			t.Fatalf("native enable unexpectedly invoked %s", config.DefaultSRIOVTool)
		}
		joined := c.Name + " " + strings.Join(c.Args, " ")
		switch joined {
		case "modprobe pci-pf-stub":
			sawModprobePFStub = true
		case "systemctl stop nvidia-xid-logd.service":
			sawStopXid = true
		case "systemctl start nvidia-xid-logd.service":
			sawStartXid = true
		case "nvidia-smi -pm 1":
			sawPM1 = true
		}
	}
	if !sawModprobePFStub || !sawStopXid || !sawStartXid || !sawPM1 {
		t.Fatalf("missing expected lifecycle calls: modprobe=%v stopXid=%v startXid=%v pm1=%v (calls=%v)",
			sawModprobePFStub, sawStopXid, sawStartXid, sawPM1, fh.Calls)
	}
	if !fh.UnitsActive["nvidia-xid-logd.service"] {
		t.Fatalf("expected nvidia-xid-logd.service active again after enable")
	}
}

func TestEnableCardVFsNative_NewIDFallback(t *testing.T) {
	fh := sys.NewFakeHost()
	pfBDF, _ := devices.ParsePF("0000:01:00.0")
	addFakeCard(fh, fakeCardSpec{
		bdf:      pfBDF.String(),
		deviceID: 0x2f04,
		hasSRIOV: true,
		totalVFs: 4,
		numVFs:   0,
		driver:   "nvidia",
	})
	// Remove driver_override on PF to force new_id / remove_id fallback.
	pfReal, _ := fh.Realpath("/sys/bus/pci/devices/" + pfBDF.String())
	_ = fh.Remove(filepath.Join(pfReal, "driver_override"))

	wireStandardExecHandler(fh, map[string][]string{
		"0000:01:00.0": {"0000:01:00.4", "0000:01:00.5"},
	})
	baseHook := fh.WriteHook
	var sawNewID, sawRemoveID string
	fh.WriteHook = func(resolvedPath string, data []byte) error {
		val := strings.TrimSpace(string(data))
		switch resolvedPath {
		case "/sys/bus/pci/drivers/pci-pf-stub/new_id":
			sawNewID = val
			fh.AddSymlink(filepath.Join(pfReal, "driver"), "/sys/bus/pci/drivers/pci-pf-stub")
			return nil
		case "/sys/bus/pci/drivers/pci-pf-stub/remove_id":
			sawRemoveID = val
			return nil
		}
		return baseHook(resolvedPath, data)
	}

	var out bytes.Buffer
	card := InspectCard(fh, pfBDF)
	if err := enableCardVFs(context.Background(), fh, config.Default(), &card, 2, fastOpts(&out)); err != nil {
		t.Fatalf("enableCardVFs new_id fallback failed: %v", err)
	}
	if sawNewID != "10de 2f04" || sawRemoveID != "10de 2f04" {
		t.Fatalf("expected new_id and remove_id = '10de 2f04', got new_id=%q remove_id=%q", sawNewID, sawRemoveID)
	}
	if card.NumVFs != 2 || card.Driver != "nvidia" {
		t.Fatalf("post-enable card state: numVFs=%d driver=%q", card.NumVFs, card.Driver)
	}
}

func TestEnableCardVFsNative_IdempotentWhenAlreadyEnabled(t *testing.T) {
	fh := sys.NewFakeHost()
	pfBDF, _ := devices.ParsePF("0000:01:00.0")
	addFakeCard(fh, fakeCardSpec{
		bdf:      pfBDF.String(),
		deviceID: 0x2f04,
		hasSRIOV: true,
		totalVFs: 4,
		numVFs:   2,
		driver:   "", // PF temporarily unbound
	})
	fh.AddFile("/sys/bus/pci/drivers/nvidia/bind", "")
	fh.AddFile("/sys/bus/pci/drivers/nvidia/unbind", "")
	// VF0 unbound (should be bound to nvidia); VF1 bound to vfio-pci (active VM: must NOT be touched!).
	addFakeVFs(fh, pfBDF.String(), []string{"0000:01:00.4", "0000:01:00.5"}, "", 0)
	vf1Real, _ := fh.Realpath("/sys/bus/pci/devices/0000:01:00.5")
	fh.AddSymlink(filepath.Join(vf1Real, "driver"), "/sys/bus/pci/drivers/vfio-pci")

	wireStandardExecHandler(fh, nil)
	baseHook := fh.WriteHook
	var rewroteNumVFs bool
	fh.WriteHook = func(resolvedPath string, data []byte) error {
		if strings.HasSuffix(resolvedPath, "/sriov_numvfs") {
			rewroteNumVFs = true
		}
		return baseHook(resolvedPath, data)
	}

	var out bytes.Buffer
	card := InspectCard(fh, pfBDF)
	if err := enableCardVFs(context.Background(), fh, config.Default(), &card, 2, fastOpts(&out)); err != nil {
		t.Fatalf("idempotent enableCardVFs failed: %v", err)
	}
	if rewroteNumVFs {
		t.Fatalf("idempotent path unexpectedly rewrote sriov_numvfs")
	}
	if drv := readDriverName(fh, fh.SysfsPath("bus", "pci", "devices", "0000:01:00.4")); drv != "nvidia" {
		t.Fatalf("unbound VF0 driver = %q, want nvidia", drv)
	}
	if drv := readDriverName(fh, fh.SysfsPath("bus", "pci", "devices", "0000:01:00.5")); drv != "vfio-pci" {
		t.Fatalf("active VM VF1 driver = %q, must stay vfio-pci", drv)
	}
	if drv := readDriverName(fh, fh.SysfsPath("bus", "pci", "devices", pfBDF.String())); drv != "nvidia" {
		t.Fatalf("PF driver = %q, want nvidia", drv)
	}
}

func TestEnableCardVFsNative_ErrorHandling(t *testing.T) {
	t.Run("pci_pf_stub_modprobe_failure", func(t *testing.T) {
		fh := sys.NewFakeHost()
		pfBDF, _ := devices.ParsePF("0000:01:00.0")
		addFakeCard(fh, fakeCardSpec{
			bdf: pfBDF.String(), deviceID: 0x2f04, hasSRIOV: true, totalVFs: 4, driver: "nvidia",
		})
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "modprobe" && len(args) > 0 && args[0] == "pci-pf-stub" {
				return sys.ExecResult{ExitCode: 1, Stderr: "modprobe: FATAL: Module pci-pf-stub not found"}, errors.New("exit status 1")
			}
			return sys.ExecResult{}, nil
		}

		var out bytes.Buffer
		card := InspectCard(fh, pfBDF)
		err := enableCardVFs(context.Background(), fh, config.Default(), &card, 4, fastOpts(&out))
		assertExitCode(t, err, ExitFail)
		if !strings.Contains(err.Error(), "pci-pf-stub") {
			t.Fatalf("expected pci-pf-stub error, got %v", err)
		}
	})

	t.Run("unbind_lock_failure_preserves_pf_and_restarts_xid_logd", func(t *testing.T) {
		fh := sys.NewFakeHost()
		pfBDF, _ := devices.ParsePF("0000:01:00.0")
		addFakeCard(fh, fakeCardSpec{
			bdf: pfBDF.String(), deviceID: 0x2f04, hasSRIOV: true, totalVFs: 4, driver: "nvidia",
		})
		fh.AddFile("/sys/bus/pci/drivers/pci-pf-stub/bind", "")
		fh.AddFile("/proc/driver/nvidia/gpus/0000:01:00.0/unbindLock", "0\n")
		fh.UnitsActive["nvidia-xid-logd.service"] = true
		wireStandardExecHandler(fh, nil)
		baseHook := fh.WriteHook
		var sawPFUnbind bool
		fh.WriteHook = func(resolvedPath string, data []byte) error {
			if resolvedPath == "/proc/driver/nvidia/gpus/0000:01:00.0/unbindLock" {
				// Simulate contention: kernel refuses to flip unbindLock to 1.
				fh.AddFile(resolvedPath, "0\n")
				return nil
			}
			if resolvedPath == "/sys/bus/pci/drivers/nvidia/unbind" {
				sawPFUnbind = true
			}
			return baseHook(resolvedPath, data)
		}

		var out bytes.Buffer
		card := InspectCard(fh, pfBDF)
		err := enableCardVFs(context.Background(), fh, config.Default(), &card, 4, fastOpts(&out))
		assertExitCode(t, err, ExitFail)
		if !strings.Contains(err.Error(), "unbindLock") {
			t.Fatalf("expected unbindLock error, got %v", err)
		}
		if sawPFUnbind {
			t.Fatalf("PF must NOT be unbound from nvidia when unbindLock fails")
		}
		if !fh.UnitsActive["nvidia-xid-logd.service"] {
			t.Fatalf("nvidia-xid-logd.service must be restarted on unbindLock failure")
		}
	})
}

func TestEnableCardVFs_CustomSRIOVManageDelegates(t *testing.T) {
	fh := sys.NewFakeHost()
	pfBDF, _ := devices.ParsePF("0000:01:00.0")
	addFakeCard(fh, fakeCardSpec{
		bdf: pfBDF.String(), deviceID: 0x2f04, hasSRIOV: true, totalVFs: 4, driver: "nvidia",
	})
	customTool := "/opt/custom/sriov-manage"
	fh.AddFile(customTool, "#!/bin/sh\n")

	var calledCustom bool
	fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == customTool && len(args) == 2 && args[0] == "-e" && args[1] == pfBDF.String() {
			calledCustom = true
			addFakeVFs(fh, pfBDF.String(), []string{"0000:01:00.4", "0000:01:00.5"}, "nvidia", 0)
			return sys.ExecResult{}, nil
		}
		return sys.ExecResult{}, nil
	}

	cfg := config.Default()
	cfg.SRIOVManage = customTool
	var out bytes.Buffer
	card := InspectCard(fh, pfBDF)
	if err := enableCardVFs(context.Background(), fh, cfg, &card, 2, fastOpts(&out)); err != nil {
		t.Fatalf("custom sriov_manage delegation failed: %v", err)
	}
	if !calledCustom {
		t.Fatalf("expected explicit custom %s -e %s to be called", customTool, pfBDF)
	}
}

func TestRescanCardDoesNotReprobeCompanionsPrematurely(t *testing.T) {
	fh := sys.NewFakeHost()
	pfBDF, _ := devices.ParsePF("0000:03:00.0")
	audioBDF := "0000:03:00.1"
	addFakeCard(fh, fakeCardSpec{
		bdf:      pfBDF.String(),
		deviceID: 0x2786,
		hasSRIOV: false,
		driver:   "",
		companions: []struct{ bdf, driver string }{
			{bdf: audioBDF, driver: "snd_hda_intel"},
		},
	})
	var probed []string
	fh.WriteHook = func(resolvedPath string, data []byte) error {
		if resolvedPath == "/sys/bus/pci/drivers_probe" {
			probed = append(probed, strings.TrimSpace(string(data)))
		}
		if strings.HasSuffix(resolvedPath, "/unbind") {
			val := strings.TrimSpace(string(data))
			if real, err := fh.Realpath("/sys/bus/pci/devices/" + val); err == nil {
				_ = fh.Remove(filepath.Join(real, "driver"))
			}
		}
		return nil
	}

	var out bytes.Buffer
	card := InspectCard(fh, pfBDF)
	if err := rescanCard(context.Background(), fh, config.Default(), &card, fastOpts(&out)); err != nil {
		t.Fatalf("rescanCard failed: %v", err)
	}
	if len(probed) != 0 {
		t.Fatalf("rescanCard must NOT reprobe companions prematurely before VF enable; probed=%v", probed)
	}
}
