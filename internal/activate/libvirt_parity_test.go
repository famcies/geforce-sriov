// SPDX-License-Identifier: MIT

package activate

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestIsVFActiveInVM_ShortBDFAndMdevUUID(t *testing.T) {
	vf, _ := devices.ParseBDF("0000:2b:00.2")

	t.Run("short-bdf-in-qemu-cmdline", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.AddSymlink("/sys/bus/pci/devices/0000:2b:00.2/driver", "../../../bus/pci/drivers/nvidia")
		h.AddFile("/proc/1234/cmdline", "/usr/bin/qemu-system-x86_64\x00-device\x00vfio-pci,host=2b:00.2,bus=rp0\x00")
		active, reason := IsVFActiveInVM(h, vf)
		if !active || !strings.Contains(reason, "pid 1234") {
			t.Fatalf("expected active for short BDF, got active=%v reason=%q", active, reason)
		}
	})

	t.Run("different-pci-domain-does-not-false-match", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.AddSymlink("/sys/bus/pci/devices/0000:2b:00.2/driver", "../../../bus/pci/drivers/nvidia")
		h.AddFile("/proc/1235/cmdline", "/usr/bin/qemu-system-x86_64\x00-device\x00vfio-pci,host=0001:2b:00.2\x00")
		active, reason := IsVFActiveInVM(h, vf)
		if active {
			t.Fatalf("different domain 0001:2b:00.2 must not match 0000:2b:00.2, got reason=%q", reason)
		}
	})

	t.Run("mdev-uuid-under-mdev_supported_types", func(t *testing.T) {
		h := sys.NewFakeHost()
		uuid := "12345678-1234-5678-9abc-def012345678"
		h.AddSymlink("/sys/bus/pci/devices/0000:2b:00.2/driver", "../../../bus/pci/drivers/nvidia")
		h.AddSymlink("/sys/bus/pci/devices/0000:2b:00.2/mdev_supported_types/nvidia-1519/devices/"+uuid, "../../../"+uuid)
		h.AddFile("/proc/2222/cmdline", "/usr/bin/qemu-system-x86_64\x00-device\x00vfio-pci,sysfsdev=/sys/bus/mdev/devices/"+uuid+"\x00")
		active, reason := IsVFActiveInVM(h, vf)
		if !active || !strings.Contains(reason, uuid) {
			t.Fatalf("expected active for child mdev UUID, got active=%v reason=%q", active, reason)
		}
	})

	t.Run("direct-child-mdev-uuid-under-vf", func(t *testing.T) {
		h := sys.NewFakeHost()
		uuid := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
		h.AddSymlink("/sys/bus/pci/devices/0000:2b:00.2/driver", "../../../bus/pci/drivers/nvidia")
		_ = h.MkdirAll("/sys/bus/pci/devices/0000:2b:00.2/"+uuid, 0o755)
		h.AddFile("/proc/3333/cmdline", "/usr/bin/qemu-system-x86_64\x00-device\x00vfio-pci,sysfsdev=/sys/bus/mdev/devices/"+uuid+"\x00")
		active, reason := IsVFActiveInVM(h, vf)
		if !active || !strings.Contains(reason, uuid) {
			t.Fatalf("expected active for direct child mdev UUID, got active=%v reason=%q", active, reason)
		}
	})
}

func TestScanLibvirtVFTypes_AndRetypeFallbackAndBootAutoTyping(t *testing.T) {
	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	vf0, _ := devices.ParseBDF("0000:04:00.2")
	vf1, _ := devices.ParseBDF("0000:04:00.3")

	rh := newCapkeeperTestHost("0000:04:00.0", []string{vf0.String(), vf1.String()}, 0)

	// Domain 1 pins vf0=1519 and vf1=1521.
	rh.AddFile("/etc/libvirt/qemu/win11.xml", `<domain type='kvm'><name>win11</name><metadata>`+
		`<geforce-sriov:vgpus xmlns:geforce-sriov="https://github.com/noon-at-cgn/geforce-sriov/ns/1">`+
		`<geforce-sriov:vgpu vf="0000:04:00.2" type="1519"/>`+
		`<geforce-sriov:vgpu vf="0000:04:00.3" type="1521"/>`+
		`</geforce-sriov:vgpus></metadata></domain>`)
	// Domain 2 shares vf1 with a DIFFERENT type (1525) -> conflict -> ambiguous!
	rh.AddFile("/etc/libvirt/qemu/linux-alt.xml", `<domain type='kvm'><name>linux-alt</name><metadata>`+
		`<geforce-sriov:vgpu xmlns:geforce-sriov="https://github.com/noon-at-cgn/geforce-sriov/ns/1" vf="0000:04:00.3" type="1525"/>`+
		`</metadata></domain>`)

	scanned := scanLibvirtVFTypes(rh)
	if scanned[vf0] != 1519 {
		t.Fatalf("expected unambiguous vf0=1519, got %d", scanned[vf0])
	}
	if scanned[vf1] != pveTypeAmbiguous {
		t.Fatalf("expected conflicting vf1=ambiguous (%d), got %d", pveTypeAmbiguous, scanned[vf1])
	}

	// 1. repairSingleVF (`geforce-sriov retype 0000:04:00.2`) uses libvirt metadata fallback on type=auto card.
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{bwBDF}
	var out bytes.Buffer
	if err := RunRetype(context.Background(), rh, cfg, vf0.String(), &out); err != nil {
		t.Fatalf("repairSingleVF with libvirt metadata failed: %v", err)
	}
	if got := readVFCurrentType(rh, vf0); got != 1519 {
		t.Fatalf("expected vf0 repaired to 1519 via libvirt metadata, got %d", got)
	}

	// Reset vf0 back to 0 and test configureCardsVFs boot auto-typing:
	// vf0 (unambiguous) gets typed to 1519; vf1 (conflicting) stays 0!
	_ = rh.WriteFile("/sys/bus/pci/devices/0000:04:00.2/nvidia/current_vgpu_type", []byte("0"), 0o644)
	cards := []CardInfo{InspectCard(rh, bwBDF)}
	out.Reset()
	opts := Options{Out: &out, ErrOut: &out}.withDefaults()
	if err := configureCardsVFs(context.Background(), rh, cfg, cards, opts); err != nil {
		t.Fatalf("configureCardsVFs failed: %v", err)
	}
	if got := readVFCurrentType(rh, vf0); got != 1519 {
		t.Fatalf("expected vf0 auto-typed to 1519 on boot, got %d", got)
	}
	if got := readVFCurrentType(rh, vf1); got != 0 {
		t.Fatalf("expected conflicting vf1 to remain type 0 on boot, got %d", got)
	}
}
