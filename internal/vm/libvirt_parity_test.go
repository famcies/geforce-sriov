// SPDX-License-Identifier: MIT

package vm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestParseLibvirtDomainXML_ParityAndRichFields(t *testing.T) {
	h := sys.NewFakeHost()
	mdevUUID := "11223344-5566-7788-99aa-bbccddeeff00"
	vfMdev := "0000:2b:00.3"
	realMdevDir := "/sys/devices/pci0000:00/0000:00:01.0/" + vfMdev + "/" + mdevUUID
	h.AddSymlink("/sys/bus/mdev/devices/"+mdevUUID, "../../../devices/pci0000:00/0000:00:01.0/"+vfMdev+"/"+mdevUUID)
	h.AddSymlink(realMdevDir+"/mdev_type", "../mdev_supported_types/nvidia-1521")

	raw := `<domain type='kvm'>
  <name>win11-workstation</name>
  <metadata>
    <geforce-sriov:vgpus xmlns:geforce-sriov="https://github.com/noon-at-cgn/geforce-sriov/ns/1">
      <geforce-sriov:vgpu vf="0000:2b:00.2" type="1519"/>
    </geforce-sriov:vgpus>
  </metadata>
  <os firmware='efi'>
    <type arch='x86_64' machine='pc-q35-9.1'>hvm</type>
  </os>
  <features>
    <hyperv mode='custom'>
      <relaxed state='on'/>
    </hyperv>
    <kvm>
      <hidden state='on'/>
    </kvm>
  </features>
  <sysinfo type='fwcfg'>
    <entry name='opt/ovmf/X-PciMmio64Mb'>65536</entry>
  </sysinfo>
  <clock offset='localtime'/>
  <devices>
    <hostdev mode='subsystem' type='pci' managed='no'>
      <source>
        <address domain='0x0000' bus='0x2b' slot='0x00' function='0x2'/>
      </source>
      <alias name='hostdev0'/>
    </hostdev>
    <hostdev mode='subsystem' type='mdev' model='vfio-pci'>
      <source>
        <address uuid='11223344-5566-7788-99aa-bbccddeeff00'/>
      </source>
      <alias name='hostdev1'/>
    </hostdev>
    <video>
      <model type='qxl' ram='65536'/>
    </video>
    <shmem name='looking-glass'>
      <size unit='M'>64</size>
    </shmem>
    <channel type='unix'>
      <target type='virtio' name='org.qemu.guest_agent.0'/>
    </channel>
  </devices>
</domain>`

	d, err := ParseLibvirtDomainXMLWithHost(h, "fallback", raw)
	if err != nil {
		t.Fatalf("ParseLibvirtDomainXMLWithHost: %v", err)
	}
	if d.BIOS != "ovmf" || !IsOVMFBIOS(d.BIOS) {
		t.Errorf("expected firmware='efi' to set BIOS=ovmf, got %q", d.BIOS)
	}
	if !d.HasHyperV || !d.IsWindows {
		t.Errorf("expected <hyperv> to set HasHyperV=true and IsWindows=true, got hyperv=%v win=%v", d.HasHyperV, d.IsWindows)
	}
	if !d.KVMHidden {
		t.Errorf("expected KVMHidden=true")
	}
	if !d.HasOVMFMMIO64 {
		t.Errorf("expected <sysinfo type='fwcfg'> X-PciMmio64Mb to set HasOVMFMMIO64=true")
	}
	if d.VideoModel != "qxl" {
		t.Errorf("expected VideoModel=qxl, got %q", d.VideoModel)
	}
	if d.Shmem != "looking-glass:64M" {
		t.Errorf("expected Shmem=looking-glass:64M, got %q", d.Shmem)
	}
	if !d.HasQGA {
		t.Errorf("expected HasQGA=true")
	}
	if len(d.HostPCIs) != 2 {
		t.Fatalf("expected 2 hostdevs (pci + mdev), got %d: %+v", len(d.HostPCIs), d.HostPCIs)
	}

	pciAtt := d.HostPCIs[0]
	if pciAtt.VF.String() != "0000:2b:00.2" || pciAtt.Managed == nil || pciAtt.IsManaged() || pciAtt.PersistedType != 1519 || pciAtt.ViaMdev {
		t.Errorf("unexpected PCI hostdev attachment: %+v", pciAtt)
	}
	mdevAtt := d.HostPCIs[1]
	if !mdevAtt.ViaMdev || mdevAtt.MdevUUID != mdevUUID || mdevAtt.VF.String() != vfMdev || mdevAtt.MdevType != 1521 || mdevAtt.PersistedType != 1521 || mdevAtt.Managed != nil {
		t.Errorf("unexpected mdev hostdev attachment: %+v", mdevAtt)
	}
}

func TestParseProxmoxConfig_ParityFields(t *testing.T) {
	raw := strings.Join([]string{
		"name: win11-pve",
		"machine: q35",
		"bios: ovmf",
		"ostype: win11",
		"vga: qxl,memory=32",
		"agent: enabled=1,fstrim_cloned_disks=1",
		"cpu: host,hidden=1,flags=+pcid",
		"args: -device ivshmem-plain,memdev=ivshmem,bus=pcie.0 -object memory-backend-file,id=ivshmem,share=on,mem-path=/dev/shm/looking-glass,size=64M",
		"hostpci0: 0000:01:00.4,pcie=1,mdev=nvidia-1519",
	}, "\n") + "\n"

	d := ParseProxmoxConfig("101", raw)
	if d.VideoModel != "qxl" {
		t.Errorf("expected VideoModel=qxl, got %q", d.VideoModel)
	}
	if !d.HasQGA {
		t.Errorf("expected HasQGA=true")
	}
	if !d.HasHyperV || !d.KVMHidden {
		t.Errorf("expected HasHyperV=true KVMHidden=true, got %v/%v", d.HasHyperV, d.KVMHidden)
	}
	if d.Shmem != "looking-glass:64M" {
		t.Errorf("expected Shmem=looking-glass:64M, got %q", d.Shmem)
	}
	if len(d.HostPCIs) != 1 || d.HostPCIs[0].Managed != nil || d.HostPCIs[0].PersistedType != 1519 {
		t.Errorf("unexpected Proxmox hostpci attachment: %+v", d.HostPCIs)
	}

	// Verify agent: 0 sets HasQGA=false.
	d2 := ParseProxmoxConfig("102", "agent: 0\nostype: l26\nvga: virtio\n")
	if d2.HasQGA || d2.VideoModel != "virtio" {
		t.Errorf("unexpected d2 fields: qga=%v video=%q", d2.HasQGA, d2.VideoModel)
	}
}

func TestLibvirtAttachISO_UpdateVsInsertAndQ35SATAAndI440FX(t *testing.T) {
	ctx := context.Background()

	t.Run("empty-cdrom-uses-insert", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["virsh"] = "/usr/bin/virsh"
		var gotArgs []string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "virsh" && args[0] == "dumpxml" {
				return sys.ExecResult{Stdout: `<domain type='kvm'><name>vm1</name><os><type machine='pc-q35-9.0'>hvm</type></os><devices><disk type='file' device='cdrom'><target dev='sda' bus='sata'/></disk></devices></domain>`}, nil
			}
			if name == "virsh" && args[0] == "change-media" {
				gotArgs = append([]string(nil), args...)
				return sys.ExecResult{}, nil
			}
			return sys.ExecResult{}, nil
		}
		b := NewLibvirtBackend(h)
		res, err := b.AttachISO(ctx, "vm1", DefaultGuestISOPath)
		if err != nil || !res.Changed || res.Slot != "sda" {
			t.Fatalf("AttachISO empty cdrom: res=%+v err=%v", res, err)
		}
		if !strings.Contains(strings.Join(gotArgs, " "), "--insert") || strings.Contains(strings.Join(gotArgs, " "), "--update") {
			t.Fatalf("expected --insert for empty cdrom, got %v", gotArgs)
		}
	})

	t.Run("occupied-guest-tools-cdrom-uses-update", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["virsh"] = "/usr/bin/virsh"
		var gotArgs []string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "virsh" && args[0] == "dumpxml" {
				return sys.ExecResult{Stdout: `<domain type='kvm'><name>vm1</name><os><type machine='pc-q35-9.0'>hvm</type></os><devices><disk type='file' device='cdrom'><source file='/old/geforce-sriov-guest-tools.iso'/><target dev='sdb' bus='sata'/></disk></devices></domain>`}, nil
			}
			if name == "virsh" && args[0] == "change-media" {
				gotArgs = append([]string(nil), args...)
				return sys.ExecResult{}, nil
			}
			return sys.ExecResult{}, nil
		}
		b := NewLibvirtBackend(h)
		res, err := b.AttachISO(ctx, "vm1", DefaultGuestISOPath)
		if err != nil || !res.Changed || res.Slot != "sdb" {
			t.Fatalf("AttachISO occupied cdrom: res=%+v err=%v", res, err)
		}
		if !strings.Contains(strings.Join(gotArgs, " "), "--update") || strings.Contains(strings.Join(gotArgs, " "), "--insert") {
			t.Fatalf("expected --update for occupied cdrom, got %v", gotArgs)
		}
	})

	t.Run("q35-picks-sata-sda-to-sdf-never-sdz", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["virsh"] = "/usr/bin/virsh"
		var gotArgs []string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "virsh" && args[0] == "dumpxml" {
				return sys.ExecResult{Stdout: `<domain type='kvm'><name>q35vm</name><os><type machine='pc-q35-9.0'>hvm</type></os><devices><disk type='file' device='disk'><target dev='sda' bus='sata'/></disk><disk type='file' device='disk'><target dev='sdb' bus='sata'/></disk></devices></domain>`}, nil
			}
			if name == "virsh" && args[0] == "attach-disk" {
				gotArgs = append([]string(nil), args...)
				return sys.ExecResult{}, nil
			}
			return sys.ExecResult{}, nil
		}
		b := NewLibvirtBackend(h)
		res, err := b.AttachISO(ctx, "q35vm", DefaultGuestISOPath)
		if err != nil || !res.Changed || res.Slot != "sdc" {
			t.Fatalf("AttachISO q35: res=%+v err=%v", res, err)
		}
		joined := strings.Join(gotArgs, " ")
		if !strings.Contains(joined, "sdc") || !strings.Contains(joined, "--targetbus sata") || strings.Contains(joined, "sdz") {
			t.Fatalf("expected sdc with --targetbus sata, got %q", joined)
		}
	})

	t.Run("q35-all-6-sata-occupied-errors", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["virsh"] = "/usr/bin/virsh"
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "virsh" && args[0] == "dumpxml" {
				return sys.ExecResult{Stdout: `<domain type='kvm'><name>q35full</name><os><type machine='pc-q35-9.0'>hvm</type></os><devices>` +
					`<disk type='file' device='disk'><target dev='sda' bus='sata'/></disk>` +
					`<disk type='file' device='disk'><target dev='sdb' bus='sata'/></disk>` +
					`<disk type='file' device='disk'><target dev='sdc' bus='sata'/></disk>` +
					`<disk type='file' device='disk'><target dev='sdd' bus='sata'/></disk>` +
					`<disk type='file' device='disk'><target dev='sde' bus='sata'/></disk>` +
					`<disk type='file' device='disk'><target dev='sdf' bus='sata'/></disk>` +
					`</devices></domain>`}, nil
			}
			return sys.ExecResult{}, nil
		}
		b := NewLibvirtBackend(h)
		if _, err := b.AttachISO(ctx, "q35full", DefaultGuestISOPath); err == nil {
			t.Fatal("expected error when all 6 Q35 SATA ports are occupied")
		}
	})

	t.Run("i440fx-uses-ide-hdc-hdd", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["virsh"] = "/usr/bin/virsh"
		var gotArgs []string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "virsh" && args[0] == "dumpxml" {
				return sys.ExecResult{Stdout: `<domain type='kvm'><name>pcvm</name><os><type machine='pc-i440fx-8.2'>hvm</type></os><devices><disk type='file' device='cdrom'><source file='/isos/win.iso'/><target dev='hdc' bus='ide'/></disk></devices></domain>`}, nil
			}
			if name == "virsh" && args[0] == "attach-disk" {
				gotArgs = append([]string(nil), args...)
				return sys.ExecResult{}, nil
			}
			return sys.ExecResult{}, nil
		}
		b := NewLibvirtBackend(h)
		res, err := b.AttachISO(ctx, "pcvm", DefaultGuestISOPath)
		if err != nil || !res.Changed || res.Slot != "hdd" {
			t.Fatalf("AttachISO i440fx: res=%+v err=%v", res, err)
		}
		joined := strings.Join(gotArgs, " ")
		if !strings.Contains(joined, "hdd") || !strings.Contains(joined, "--targetbus ide") {
			t.Fatalf("expected hdd with --targetbus ide, got %q", joined)
		}
	})
}

func TestLibvirtAttachVF_AutoISOMetadataLocaltimeAndDetachEjectISO(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.LookPaths["virsh"] = "/usr/bin/virsh"

	pf := mustBDF(t, "0000:2b:00.0")
	vf0 := mustBDF(t, "0000:2b:00.2")
	vf1 := mustBDF(t, "0000:2b:00.3")
	setupCardSysfs(h, pf.String(), "0x2d04", []string{vf0.String(), vf1.String()})
	h.AddFile(DefaultGuestISOPath, "fake-iso-bytes")

	curXML := `<domain type='kvm'>
  <name>win11-kv</name>
  <os firmware='efi'>
    <type arch='x86_64' machine='pc-q35-9.0'>hvm</type>
  </os>
  <features><hyperv/></features>
  <clock offset='utc'/>
  <devices>
    <disk type='file' device='disk'><source file='/var/lib/libvirt/images/win11.qcow2'/><target dev='vda' bus='virtio'/></disk>
  </devices>
</domain>`

	var metadataCalls [][]string
	var attachDiskCalls [][]string
	var changeMediaCalls [][]string

	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name != "virsh" {
			return sys.ExecResult{ExitCode: 1}, nil
		}
		switch args[0] {
		case "list":
			return sys.ExecResult{Stdout: " Id   Name       State\n-------------------------\n -    win11-kv   shut off\n"}, nil
		case "domstate":
			return sys.ExecResult{Stdout: "shut off\n"}, nil
		case "dumpxml":
			return sys.ExecResult{Stdout: curXML}, nil
		case "attach-device":
			data, _ := h.ReadFile(args[2])
			curXML = strings.Replace(curXML, "</devices>", string(data)+"\n  </devices>", 1)
			return sys.ExecResult{}, nil
		case "detach-device":
			data, _ := h.ReadFile(args[2])
			// Remove matching hostdev block coarsely for test simulation.
			if strings.Contains(string(data), "function='0x2'") {
				idx := strings.Index(curXML, "<hostdev")
				end := strings.Index(curXML[idx:], "</hostdev>")
				if idx >= 0 && end >= 0 {
					curXML = curXML[:idx] + curXML[idx+end+len("</hostdev>"):]
				}
			} else if strings.Contains(string(data), "function='0x3'") {
				idx := strings.LastIndex(curXML, "<hostdev")
				end := strings.Index(curXML[idx:], "</hostdev>")
				if idx >= 0 && end >= 0 {
					curXML = curXML[:idx] + curXML[idx+end+len("</hostdev>"):]
				}
			}
			return sys.ExecResult{}, nil
		case "define":
			data, _ := h.ReadFile(args[1])
			curXML = string(data)
			return sys.ExecResult{}, nil
		case "metadata":
			metadataCalls = append(metadataCalls, append([]string(nil), args...))
			if idx := strings.Index(curXML, "<metadata>"); idx >= 0 {
				if end := strings.Index(curXML, "</metadata>"); end >= 0 {
					curXML = curXML[:idx] + curXML[end+len("</metadata>"):]
				}
			}
			for i := 0; i < len(args); i++ {
				if args[i] == "--set" && i+1 < len(args) {
					payload := args[i+1]
					payload = strings.Replace(payload, "<vgpus>", "<geforce-sriov:vgpus xmlns:geforce-sriov='"+LibvirtMetadataURI+"'>", 1)
					payload = strings.Replace(payload, "</vgpus>", "</geforce-sriov:vgpus>", 1)
					if !strings.Contains(payload, "geforce-sriov:vgpus") {
						payload = strings.Replace(payload, "<vgpu ", "<geforce-sriov:vgpu xmlns:geforce-sriov='"+LibvirtMetadataURI+"' ", 1)
					} else {
						payload = strings.ReplaceAll(payload, "<vgpu ", "<geforce-sriov:vgpu ")
					}
					curXML = strings.Replace(curXML, "</name>", "</name>\n  <metadata>"+payload+"</metadata>", 1)
				}
			}
			return sys.ExecResult{}, nil
		case "attach-disk":
			attachDiskCalls = append(attachDiskCalls, append([]string(nil), args...))
			curXML = strings.Replace(curXML, "</devices>",
				"<disk type='file' device='cdrom'><source file='"+args[2]+"'/><target dev='"+args[3]+"' bus='sata'/></disk>\n  </devices>", 1)
			return sys.ExecResult{}, nil
		case "change-media":
			changeMediaCalls = append(changeMediaCalls, append([]string(nil), args...))
			return sys.ExecResult{}, nil
		}
		return sys.ExecResult{}, nil
	}

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pf}
	cfg.TypePerCard[pf] = 1519
	cfg.GuestTools = true

	// 1. CLI `vm attach win11-kv --localtime` on libvirt auto-attaches ISO, persists metadata, and sets localtime!
	var out, errBuf bytes.Buffer
	rc := RunCommand(ctx, h, cfg, []string{"attach", "win11-kv", "--vf", vf0.String(), "--type", "1519", "--localtime"}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("vm attach failed: rc=%d out=%s err=%s", rc, out.String(), errBuf.String())
	}
	if len(attachDiskCalls) != 1 || !strings.Contains(strings.Join(attachDiskCalls[0], " "), DefaultGuestISOPath) {
		t.Fatalf("expected auto-ISO attach on libvirt, got %v", attachDiskCalls)
	}
	if len(metadataCalls) != 1 || !strings.Contains(strings.Join(metadataCalls[0], " "), `<vgpu vf="0000:2b:00.2" type="1519"/>`) {
		t.Fatalf("expected persisted metadata call, got %v", metadataCalls)
	}
	parsed, err := ParseLibvirtDomainXML("win11-kv", curXML)
	if err != nil {
		t.Fatalf("ParseLibvirtDomainXML after attach: %v", err)
	}
	if parsed.Localtime == nil || !*parsed.Localtime {
		t.Fatalf("expected <clock offset='localtime'/> after --localtime, xml=%s", curXML)
	}
	if !parsed.ISOAttached {
		t.Fatalf("expected guest-tools ISO attached")
	}

	// 2. Attach second VF -> metadata should contain <vgpus> with both VFs!
	out.Reset()
	errBuf.Reset()
	rc = RunCommand(ctx, h, cfg, []string{"attach", "win11-kv", "--vf", vf1.String(), "--type", "1521", "--no-iso"}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("second vm attach failed: rc=%d err=%s", rc, errBuf.String())
	}
	if len(metadataCalls) != 2 {
		t.Fatalf("expected 2nd metadata call, got %v", metadataCalls)
	}
	m2 := strings.Join(metadataCalls[1], " ")
	if !strings.Contains(m2, "<vgpus>") || !strings.Contains(m2, `vf="0000:2b:00.2" type="1519"`) || !strings.Contains(m2, `vf="0000:2b:00.3" type="1521"`) {
		t.Fatalf("expected multi-VF <vgpus> metadata, got %q", m2)
	}

	// 3. Detach vf0 -> metadata keeps only vf1 (ISO NOT ejected yet because vf1 remains).
	b := NewLibvirtBackend(h)
	det1, err := b.DetachVF(ctx, "win11-kv", DetachOpts{VF: &vf0, EjectISO: true})
	if err != nil || !det1.Changed {
		t.Fatalf("DetachVF vf0 failed: %+v err=%v", det1, err)
	}
	if len(changeMediaCalls) != 0 {
		t.Fatalf("expected ISO NOT ejected while vf1 remains, got %v", changeMediaCalls)
	}
	m3 := strings.Join(metadataCalls[2], " ")
	if !strings.Contains(m3, `vf="0000:2b:00.3" type="1521"`) || strings.Contains(m3, "0000:2b:00.2") {
		t.Fatalf("expected vf0 removed from metadata, got %q", m3)
	}

	// 4. Detach last VF (vf1) with EjectISO -> removes metadata AND ejects guest-tools CD-ROM!
	det2, err := b.DetachVF(ctx, "win11-kv", DetachOpts{VF: &vf1, EjectISO: true})
	if err != nil || !det2.Changed {
		t.Fatalf("DetachVF vf1 failed: %+v err=%v", det2, err)
	}
	m4 := strings.Join(metadataCalls[3], " ")
	if !strings.Contains(m4, "--remove") {
		t.Fatalf("expected metadata --remove when last VF detached, got %q", m4)
	}
	if len(changeMediaCalls) != 1 || !strings.Contains(strings.Join(changeMediaCalls[0], " "), "--eject") {
		t.Fatalf("expected guest-tools ISO eject on last VF detach, got %v", changeMediaCalls)
	}
}

func TestBuildGuestISO_PermissionsAndSELinuxChcon(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.LookPaths["xorriso"] = "/usr/bin/xorriso"
	h.LookPaths["chcon"] = "/usr/bin/chcon"
	h.AddFile("/sys/fs/selinux/enforce", "1\n")
	h.AddFile("/usr/local/share/geforce-sriov/guest-tools/install.sh", "#!/bin/sh\n")

	var chconCalls [][]string
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "xorriso" {
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "-o" {
					_ = h.WriteFile(args[i+1], []byte("iso-data"), 0o600)
				}
			}
			return sys.ExecResult{}, nil
		}
		if name == "chcon" {
			chconCalls = append(chconCalls, append([]string(nil), args...))
			return sys.ExecResult{}, nil
		}
		return sys.ExecResult{}, nil
	}

	res, err := BuildGuestISO(ctx, h, config.Default(), BuildISOOpts{
		GuestToolsDir: "/usr/local/share/geforce-sriov/guest-tools",
	})
	if err != nil {
		t.Fatalf("BuildGuestISO: %v", err)
	}
	if h.Modes[res.Location.Path] != 0o644 {
		t.Errorf("expected ISO mode 0644, got %o", h.Modes[res.Location.Path])
	}
	if h.Dirs["/var/lib/geforce-sriov"] != 0o755 {
		t.Errorf("expected /var/lib/geforce-sriov mode 0755, got %o", h.Dirs["/var/lib/geforce-sriov"])
	}
	if len(chconCalls) != 1 || strings.Join(chconCalls[0], " ") != "-t virt_content_t "+res.Location.Path {
		t.Errorf("expected chcon -t virt_content_t on SELinux enforcing host, got %v", chconCalls)
	}
}

func TestVMPrepareLibvirt_HookHelper(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	pf := mustBDF(t, "0000:2b:00.0")
	vf := mustBDF(t, "0000:2b:00.2")
	setupCardSysfs(h, pf.String(), "0x2d04", []string{vf.String()})
	h.AddFile("/sys/bus/pci/devices/"+vf.String()+"/power/control", "auto\n")
	h.AddFile("/sys/bus/pci/devices/"+vf.String()+"/nvidia/vgpu_params", "\n")

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pf}
	cfg.FRLPerCard[pf] = config.FRLOff

	// 1. Non-vGPU domain on stdin -> strict no-op (exit 0, VF stays type 0 & power=auto).
	nonVGPUXML := `<domain type='kvm'><name>plain-vm</name><devices/></domain>`
	var out, errBuf bytes.Buffer
	rc := RunCommandWithStdin(ctx, h, cfg, []string{"prepare-libvirt", "plain-vm"}, strings.NewReader(nonVGPUXML), &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("prepare-libvirt non-vGPU failed: rc=%d err=%s", rc, errBuf.String())
	}
	if ReadVFCurrentType(h, vf) != 0 || ReadVFPowerControl(h, vf) != "auto" {
		t.Fatalf("non-vGPU prepare-libvirt modified VF unexpectedly")
	}

	// 2. Missing domain XML file with empty stdin -> strict no-op (exit 0).
	rc = RunCommandWithStdin(ctx, h, cfg, []string{"prepare-libvirt", "nonexistent"}, nil, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("prepare-libvirt missing XML expected exit 0, got %d", rc)
	}

	// 3. Domain XML on stdin with <geforce-sriov:vgpu> -> sets power=on, type=1519, and vgpu_params!
	vgpuXML := `<domain type='kvm'><name>win11</name><metadata><geforce-sriov:vgpu xmlns:geforce-sriov="https://github.com/noon-at-cgn/geforce-sriov/ns/1" vf="0000:2b:00.2" type="1519"/></metadata></domain>`
	out.Reset()
	errBuf.Reset()
	rc = RunCommandWithStdin(ctx, h, cfg, []string{"prepare-libvirt", "win11"}, strings.NewReader(vgpuXML), &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("prepare-libvirt stdin failed: rc=%d err=%s", rc, errBuf.String())
	}
	if ReadVFCurrentType(h, vf) != 1519 {
		t.Fatalf("expected VF type 1519, got %d", ReadVFCurrentType(h, vf))
	}
	if ReadVFPowerControl(h, vf) != "on" {
		t.Fatalf("expected VF power/control=on, got %q", ReadVFPowerControl(h, vf))
	}
	if got := ReadVFParams(h, vf); !strings.Contains(got, "frame_rate_limiter=0") {
		t.Fatalf("expected vgpu_params applied, got %q", got)
	}

	// 4. Fallback to /etc/libvirt/qemu/<domain>.xml switches existing type 1519 -> 1521!
	fallbackXML := `<domain type='kvm'><name>win11-alt</name><metadata><geforce-sriov:vgpu xmlns:geforce-sriov="https://github.com/noon-at-cgn/geforce-sriov/ns/1" vf="0000:2b:00.2" type="1521"/></metadata></domain>`
	h.AddFile("/etc/libvirt/qemu/win11-alt.xml", fallbackXML)
	out.Reset()
	errBuf.Reset()
	rc = RunCommandWithStdin(ctx, h, cfg, []string{"prepare-libvirt", "win11-alt"}, nil, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("prepare-libvirt file fallback failed: rc=%d err=%s", rc, errBuf.String())
	}
	if ReadVFCurrentType(h, vf) != 1521 {
		t.Fatalf("expected VF switched to 1521, got %d", ReadVFCurrentType(h, vf))
	}
}

func TestVMCheck_ExpandedChecks(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.LookPaths["virsh"] = "/usr/bin/virsh"
	h.UnitsActive["nvidia-vgpu-mgr.service"] = true

	pf := mustBDF(t, "0000:2b:00.0")
	vf0 := mustBDF(t, "0000:2b:00.2")
	vf1 := mustBDF(t, "0000:2b:00.3")
	setupCardSysfs(h, pf.String(), "0x2d04", []string{vf0.String(), vf1.String()})
	// Make vf0 unbound (remove driver symlink) and vf1 orphaned vfio-pci with mismatched type.
	_ = h.Remove("/sys/bus/pci/devices/" + vf0.String() + "/driver")
	_ = h.Remove("/sys/bus/pci/devices/" + vf1.String() + "/driver")
	h.AddSymlink("/sys/bus/pci/devices/"+vf1.String()+"/driver", "../../../bus/pci/drivers/vfio-pci")
	h.AddFile("/sys/bus/pci/devices/"+vf1.String()+"/nvidia/current_vgpu_type", "1519\n")
	h.AddFile("/sys/bus/pci/devices/"+vf1.String()+"/nvidia/vgpu_params", "\n")

	domXML := `<domain type='kvm'>
  <name>win-check</name>
  <metadata>
    <libosinfo:libosinfo xmlns:libosinfo="http://libosinfo.org/xmlns/libvirt/domain/1.0"><libosinfo:os id="http://microsoft.com/win/11"/></libosinfo:libosinfo>
    <geforce-sriov:vgpus xmlns:geforce-sriov="https://github.com/noon-at-cgn/geforce-sriov/ns/1">
      <geforce-sriov:vgpu vf="0000:2b:00.2" type="1519"/>
      <geforce-sriov:vgpu vf="0000:2b:00.3" type="1521"/>
    </geforce-sriov:vgpus>
  </metadata>
  <os firmware='efi'><type machine='pc-q35-9.0'>hvm</type></os>
  <clock offset='localtime'/>
  <devices>
    <hostdev mode='subsystem' type='pci' managed='no'><source><address domain='0x0000' bus='0x2b' slot='0x00' function='0x2'/></source></hostdev>
    <hostdev mode='subsystem' type='pci' managed='no'><source><address domain='0x0000' bus='0x2b' slot='0x00' function='0x3'/></source></hostdev>
    <video><model type='qxl'/></video>
    <shmem name='looking-glass'><size unit='M'>64</size></shmem>
    <channel type='unix'><target type='virtio' name='org.qemu.guest_agent.0'/></channel>
  </devices>
</domain>`

	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "virsh" {
			switch args[0] {
			case "list":
				return sys.ExecResult{Stdout: " Id Name State\n - win-check shut off\n"}, nil
			case "dumpxml":
				return sys.ExecResult{Stdout: domXML}, nil
			case "domstate":
				return sys.ExecResult{Stdout: "shut off\n"}, nil
			}
		}
		return sys.ExecResult{}, nil
	}

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pf}
	cfg.FRLPerCard[pf] = config.FRLOff

	var out, errBuf bytes.Buffer
	rc := RunCommand(ctx, h, cfg, []string{"check", "win-check"}, &out, &errBuf)
	if rc != ExitFail {
		t.Fatalf("expected ExitFail on unbound/untyped VF, got %d:\n%s", rc, out.String())
	}
	text := out.String()
	for _, want := range []string{
		"ERROR VF 0000:2b:00.2 has no kernel driver bound",
		"ERROR VF 0000:2b:00.2 current_vgpu_type is 0 in sysfs",
		"sudo geforce-sriov retype 0000:2b:00.2",
		"WARN  VF 0000:2b:00.3 is bound to vfio-pci while VM 'win-check' is stopped",
		"WARN  VF 0000:2b:00.3 current_vgpu_type is 1519 in sysfs, differs from persisted domain metadata type 1521",
		"WARN  VF 0000:2b:00.3 nvidia/vgpu_params is missing configured frame_rate_limiter=0",
		"WARN  Windows VM uses 'qxl' video model",
		"WARN  Windows libvirt domain lacks <hyperv> enlightenments",
		"INFO  VM win-check: video=qxl qga=yes shmem=looking-glass:64M",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("vm check missing %q:\n%s", want, text)
		}
	}
	// Modern <os firmware='efi'> must NOT trigger false-positive OVMF warning!
	if strings.Contains(text, "firmware is not OVMF/UEFI") {
		t.Errorf("false-positive OVMF warning on <os firmware='efi'>:\n%s", text)
	}
}

func TestLibvirtGuestAgent_ExecPollBase64AndTimeout(t *testing.T) {
	ctx := context.Background()

	t.Run("poll-and-base64-decode", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["virsh"] = "/usr/bin/virsh"
		pollCount := 0
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name != "virsh" || len(args) < 3 || args[0] != "qemu-agent-command" || args[1] != "win11" {
				return sys.ExecResult{ExitCode: 1, Stderr: "bad args"}, nil
			}
			var req map[string]any
			if err := json.Unmarshal([]byte(args[2]), &req); err != nil {
				t.Fatalf("invalid JSON sent to virsh qemu-agent-command: %v (%s)", err, args[2])
			}
			switch req["execute"] {
			case "guest-exec":
				return sys.ExecResult{Stdout: `{"return":{"pid":4242}}`}, nil
			case "guest-exec-status":
				pollCount++
				if pollCount == 1 {
					return sys.ExecResult{Stdout: `{"return":{"exited":false}}`}, nil
				}
				outB64 := base64.StdEncoding.EncodeToString([]byte("HwSchMode=2\n"))
				errB64 := base64.StdEncoding.EncodeToString([]byte("minor warn\n"))
				return sys.ExecResult{Stdout: `{"return":{"exited":true,"exitcode":0,"out-data":"` + outB64 + `","err-data":"` + errB64 + `"}}`}, nil
			}
			return sys.ExecResult{ExitCode: 1}, nil
		}

		agent, err := DetectGuestAgent(h, "")
		if err != nil || agent.Kind() != HypervisorLibvirt {
			t.Fatalf("DetectGuestAgent expected libvirt, got %v err=%v", agent, err)
		}
		res, err := agent.Exec(ctx, "win11", 3*time.Second, "powershell.exe", "-Command", "echo hi")
		if err != nil {
			t.Fatalf("Exec failed: %v", err)
		}
		if res.ExitCode != 0 || res.Stdout != "HwSchMode=2\n" || res.Stderr != "minor warn\n" || pollCount != 2 {
			t.Fatalf("unexpected guest exec result: %+v pollCount=%d", res, pollCount)
		}
	})

	t.Run("timeout-returns-deadline-exceeded", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["virsh"] = "/usr/bin/virsh"
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			var req map[string]any
			_ = json.Unmarshal([]byte(args[2]), &req)
			if req["execute"] == "guest-exec" {
				return sys.ExecResult{Stdout: `{"return":{"pid":99}}`}, nil
			}
			return sys.ExecResult{Stdout: `{"return":{"exited":false}}`}, nil
		}
		agent := NewLibvirtGuestAgent(h)
		_, err := agent.Exec(ctx, "stuck-vm", 500*time.Millisecond, "/bin/sh", "-c", "sleep 60")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
	})
}
