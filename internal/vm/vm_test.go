package vm

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func mustBDF(t *testing.T, s string) devices.BDF {
	t.Helper()
	b, err := devices.ParseBDF(s)
	if err != nil {
		t.Fatalf("ParseBDF(%q): %v", s, err)
	}
	return b
}

func setupCardSysfs(h *sys.FakeHost, pf string, devID string, vfs []string) {
	h.AddFile("/sys/bus/pci/devices/"+pf+"/vendor", "0x10de\n")
	h.AddFile("/sys/bus/pci/devices/"+pf+"/device", devID+"\n")
	for i, vf := range vfs {
		h.AddSymlink("/sys/bus/pci/devices/"+pf+"/virtfn"+strconv.Itoa(i), "../"+vf)
		h.AddSymlink("/sys/bus/pci/devices/"+vf+"/physfn", "../"+pf)
		h.AddSymlink("/sys/bus/pci/devices/"+vf+"/driver", "../../../bus/pci/drivers/nvidia")
		h.AddFile("/sys/bus/pci/devices/"+vf+"/power/control", "on\n")
		h.AddFile("/sys/bus/pci/devices/"+vf+"/nvidia/current_vgpu_type", "0\n")
	}
}

// --- 1. Backend Auto-Detection & Override ---

func TestDetectBackend(t *testing.T) {
	h := sys.NewFakeHost()

	// Fallback when neither qm nor virsh is present: GenericKVM (never fails with qm: not found).
	b, err := DetectBackend(h, "")
	if err != nil {
		t.Fatalf("DetectBackend fallback failed: %v", err)
	}
	if b.Kind() != HypervisorGenericKVM || b.Name() != "qemu" {
		t.Fatalf("expected qemu fallback, got %s/%s", b.Kind(), b.Name())
	}

	// Libvirt detected when virsh is present.
	h.LookPaths["virsh"] = "/usr/bin/virsh"
	b, err = DetectBackend(h, "")
	if err != nil || b.Kind() != HypervisorLibvirt {
		t.Fatalf("expected libvirt, got %v (err=%v)", b, err)
	}

	// Proxmox detected when qm is present.
	h.LookPaths["qm"] = "/usr/sbin/qm"
	b, err = DetectBackend(h, "")
	if err != nil || b.Kind() != HypervisorProxmox {
		t.Fatalf("expected proxmox, got %v (err=%v)", b, err)
	}

	// Explicit overrides work regardless of PATH.
	b, err = DetectBackend(h, "libvirt")
	if err != nil || b.Kind() != HypervisorLibvirt {
		t.Fatalf("override libvirt failed: %v %v", b, err)
	}
	b, err = DetectBackend(h, "qemu")
	if err != nil || b.Kind() != HypervisorGenericKVM {
		t.Fatalf("override qemu failed: %v %v", b, err)
	}
	if _, err := DetectBackend(h, "vmware"); err == nil {
		t.Fatal("expected error for unknown hypervisor")
	}
}

// --- 2. Proxmox Attach / Detach / Multi-vGPU / No-Duplicate / Digest / Backup / Localtime ---

func TestProxmoxAttachDetachMultiVGPUAndIdempotent(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.LookPaths["qm"] = "/usr/sbin/qm"

	pf := mustBDF(t, "0000:01:00.0")
	vf0 := mustBDF(t, "0000:01:00.4")
	vf1 := mustBDF(t, "0000:01:00.5")
	setupCardSysfs(h, pf.String(), "0x2684", []string{vf0.String(), vf1.String()})

	vmConfigs := map[string]string{
		"101": "name: win-gpu\nmachine: q35\nbios: ovmf\nostype: win11\nscsi0: local-lvm:vm-101-disk-0,size=64G\ndigest: deadbeef0123456789abcdef0123456789abcdef\n",
	}
	var setCalls [][]string

	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name != "qm" {
			return sys.ExecResult{ExitCode: 1}, nil
		}
		switch args[0] {
		case "list":
			return sys.ExecResult{Stdout: "VMID NAME STATUS MEM(MB) BOOTDISK(GB) PID\n101 win-gpu stopped 8192 64.00 0\n"}, nil
		case "config":
			if cfg, ok := vmConfigs[args[1]]; ok {
				return sys.ExecResult{Stdout: cfg}, nil
			}
			return sys.ExecResult{ExitCode: 2, Stderr: "Configuration file does not exist"}, nil
		case "status":
			return sys.ExecResult{Stdout: "status: stopped\n"}, nil
		case "set":
			setCalls = append(setCalls, append([]string(nil), args...))
			// Simulate Proxmox updating config + digest.
			vmid := args[1]
			cur := vmConfigs[vmid]
			for i := 2; i < len(args); i++ {
				if args[i] == "--delete" && i+1 < len(args) {
					for _, slot := range strings.Split(args[i+1], ",") {
						cur = removeConfKey(cur, slot)
					}
					i++
				} else if strings.HasPrefix(args[i], "--") && args[i] != "--digest" && i+1 < len(args) {
					k := strings.TrimPrefix(args[i], "--")
					cur = setConfKey(cur, k, args[i+1])
					i++
				} else if args[i] == "--digest" {
					i++
				}
			}
			vmConfigs[vmid] = cur
			return sys.ExecResult{}, nil
		}
		return sys.ExecResult{ExitCode: 1}, nil
	}

	b := NewProxmoxBackend(h)

	// 1. First attach: VF0 with --localtime on Windows VM.
	res, err := b.AttachVF(ctx, "101", AttachOpts{
		VF:           vf0,
		VGPU:         1519,
		SetLocaltime: true,
	})
	if err != nil {
		t.Fatalf("AttachVF vf0 failed: %v", err)
	}
	if !res.Changed || res.Slot != "hostpci0" {
		t.Fatalf("unexpected AttachVF result: %+v", res)
	}
	// Verify backup created before write under /var/lib/geforce-sriov/vm-backups/.
	if !strings.HasPrefix(res.BackupPath, "/var/lib/geforce-sriov/vm-backups/proxmox-101-") || !strings.HasSuffix(res.BackupPath, ".conf") {
		t.Fatalf("unexpected backup path: %s", res.BackupPath)
	}
	if _, err := h.Stat(res.BackupPath); err != nil {
		t.Fatalf("backup file not saved: %v", err)
	}
	// Verify `qm set` used exact hostpci0 value, --localtime 1, and --digest.
	if len(setCalls) != 1 {
		t.Fatalf("expected 1 qm set call, got %d", len(setCalls))
	}
	joined := strings.Join(setCalls[0], " ")
	for _, want := range []string{
		"set 101",
		"--hostpci0 0000:01:00.4,pcie=1,mdev=nvidia-1519",
		"--localtime 1",
		"--digest deadbeef0123456789abcdef0123456789abcdef",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("qm set args %q missing %q", joined, want)
		}
	}
	// Never hand-wrote /etc/pve/qemu-server/101.conf.
	if _, err := h.Stat("/etc/pve/qemu-server/101.conf"); err == nil {
		t.Fatal("Proxmox backend must not hand-write /etc/pve/qemu-server/101.conf")
	}

	// 2. Re-attaching the EXACT SAME VF + type must be an idempotent no-op (zero duplicate!).
	resSame, err := b.AttachVF(ctx, "101", AttachOpts{VF: vf0, VGPU: 1519})
	if err != nil {
		t.Fatalf("idempotent AttachVF failed: %v", err)
	}
	if resSame.Changed {
		t.Fatalf("expected idempotent no-op, got Changed=true: %+v", resSame)
	}
	if len(setCalls) != 1 {
		t.Fatalf("expected no additional qm set on idempotent attach, got %d", len(setCalls))
	}

	// 3. Re-attaching the SAME VF with a DIFFERENT vGPU type updates hostpci0 in place (no hostpci1 duplicate!).
	resUpdate, err := b.AttachVF(ctx, "101", AttachOpts{VF: vf0, VGPU: 1520})
	if err != nil {
		t.Fatalf("update same VF failed: %v", err)
	}
	if !resUpdate.Changed || !resUpdate.Updated || resUpdate.Slot != "hostpci0" {
		t.Fatalf("expected in-place update on hostpci0, got %+v", resUpdate)
	}
	if !strings.Contains(strings.Join(setCalls[1], " "), "--hostpci0 0000:01:00.4,pcie=1,mdev=nvidia-1520") {
		t.Fatalf("expected updated type on hostpci0, got %v", setCalls[1])
	}

	// 4. Multi-vGPU (D151): attaching a DIFFERENT VF adds hostpci1!
	res2, err := b.AttachVF(ctx, "101", AttachOpts{VF: vf1, VGPU: 1520})
	if err != nil {
		t.Fatalf("multi-vGPU AttachVF vf1 failed: %v", err)
	}
	if !res2.Changed || res2.Updated || res2.Slot != "hostpci1" {
		t.Fatalf("expected new hostpci1 for second VF, got %+v", res2)
	}
	if !strings.Contains(strings.Join(setCalls[2], " "), "--hostpci1 0000:01:00.5,pcie=1,mdev=nvidia-1520") {
		t.Fatalf("expected hostpci1 in qm set, got %v", setCalls[2])
	}

	// 5. Detach a single VF (vf0) removes only hostpci0.
	det1, err := b.DetachVF(ctx, "101", DetachOpts{VF: &vf0})
	if err != nil {
		t.Fatalf("DetachVF vf0 failed: %v", err)
	}
	if !det1.Changed || len(det1.Removed) != 1 || det1.Removed[0].Slot != "hostpci0" {
		t.Fatalf("unexpected DetachVF result: %+v", det1)
	}
	if !strings.Contains(strings.Join(setCalls[3], " "), "--delete hostpci0") {
		t.Fatalf("expected --delete hostpci0, got %v", setCalls[3])
	}

	// 6. Detach --all removes remaining hostpci1.
	detAll, err := b.DetachVF(ctx, "101", DetachOpts{All: true})
	if err != nil {
		t.Fatalf("DetachVF --all failed: %v", err)
	}
	if !detAll.Changed || len(detAll.Removed) != 1 || detAll.Removed[0].Slot != "hostpci1" {
		t.Fatalf("unexpected DetachVF --all result: %+v", detAll)
	}
}

// --- 3. Proxmox CD-ROM Slot Picking, Attach/Eject ISO & Boot Order Preservation ---

func TestProxmoxCDSlotAndGuestToolsISO(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.LookPaths["qm"] = "/usr/sbin/qm"

	// Windows VM with ide2 occupied by Windows installer ISO and virtio-scsi controller:
	// MUST NOT pick scsi (Windows lacks driver); MUST NOT overwrite ide2 or sata0 disk; MUST pick ide0!
	winRaw := strings.Join([]string{
		"name: win11",
		"ostype: win11",
		"machine: q35",
		"bios: ovmf",
		"scsihw: virtio-scsi-pci",
		"boot: order=scsi0",
		"scsi0: local-lvm:vm-200-disk-0,size=80G",
		"ide2: local:iso/Win11.iso,media=cdrom",
		"sata0: local-lvm:vm-200-disk-1,size=40G",
		"digest: 111122223333444455556666777788889999aaaa",
	}, "\n") + "\n"

	winDetail := ParseProxmoxConfig("200", winRaw)
	slot, added, already, err := PickProxmoxCDSlot(winDetail, "local:iso/geforce-sriov-guest-tools.iso")
	if err != nil {
		t.Fatalf("PickProxmoxCDSlot(win): %v", err)
	}
	if slot != "ide0" || !added || already {
		t.Fatalf("expected ide0 (added=true, already=false), got slot=%s added=%v already=%v", slot, added, already)
	}

	// Linux VM with virtio-scsi-pci and scsi0 disk should pick scsi1.
	linRaw := "name: ubuntu\nostype: l26\nscsihw: virtio-scsi-pci\nscsi0: local-lvm:vm-201-disk-0,size=40G\n"
	linDetail := ParseProxmoxConfig("201", linRaw)
	linSlot, _, _, err := PickProxmoxCDSlot(linDetail, "local:iso/geforce-sriov-guest-tools.iso")
	if err != nil || linSlot != "scsi1" {
		t.Fatalf("expected scsi1 for Linux virtio-scsi VM, got %s (err=%v)", linSlot, err)
	}

	// End-to-end AttachISO & DetachISO via ProxmoxBackend with boot-order preservation.
	curConf := winRaw
	var qmCalls [][]string
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "qm" && args[0] == "config" {
			return sys.ExecResult{Stdout: curConf}, nil
		}
		if name == "qm" && args[0] == "status" {
			return sys.ExecResult{Stdout: "status: stopped\n"}, nil
		}
		if name == "qm" && args[0] == "set" {
			qmCalls = append(qmCalls, append([]string(nil), args...))
			for i := 2; i < len(args); i++ {
				if strings.HasPrefix(args[i], "--") && args[i] != "--digest" && i+1 < len(args) {
					curConf = setConfKey(curConf, strings.TrimPrefix(args[i], "--"), args[i+1])
					i++
				} else if args[i] == "--digest" {
					i++
				}
			}
			return sys.ExecResult{}, nil
		}
		return sys.ExecResult{}, nil
	}

	b := NewProxmoxBackend(h)
	isoRef := "local:iso/geforce-sriov-guest-tools.iso"
	att, err := b.AttachISO(ctx, "200", isoRef)
	if err != nil {
		t.Fatalf("AttachISO failed: %v", err)
	}
	if !att.Changed || att.Slot != "ide0" || att.BackupPath == "" {
		t.Fatalf("unexpected AttachISO result: %+v", att)
	}
	// First call sets --ide0, second call restores --boot order=scsi0!
	if len(qmCalls) != 2 {
		t.Fatalf("expected 2 qm set calls (attach + boot restore), got %d: %v", len(qmCalls), qmCalls)
	}
	if !strings.Contains(strings.Join(qmCalls[0], " "), "--ide0 local:iso/geforce-sriov-guest-tools.iso,media=cdrom") {
		t.Fatalf("unexpected attach ISO call: %v", qmCalls[0])
	}
	if !strings.Contains(strings.Join(qmCalls[1], " "), "--boot order=scsi0") {
		t.Fatalf("expected boot order restore, got: %v", qmCalls[1])
	}

	// Eject ISO sets ide0 to none,media=cdrom.
	det, err := b.DetachISO(ctx, "200")
	if err != nil {
		t.Fatalf("DetachISO failed: %v", err)
	}
	if !det.Changed || det.Slot != "ide0" {
		t.Fatalf("unexpected DetachISO result: %+v", det)
	}
	if !strings.Contains(strings.Join(qmCalls[2], " "), "--ide0 none,media=cdrom") {
		t.Fatalf("unexpected eject call: %v", qmCalls[2])
	}
}

// --- 4. Homelab Flexibility Policy: Stopped-VM Share Warn vs Running-VM Share Refuse ---

func TestPolicyStoppedShareWarnRunningShareRefuseOverprovAndNonQ35(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.LookPaths["qm"] = "/usr/sbin/qm"

	pf := mustBDF(t, "0000:01:00.0")
	vf0 := mustBDF(t, "0000:01:00.4")
	setupCardSysfs(h, pf.String(), "0x2684", []string{vf0.String()})

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pf}
	cfg.TypePerCard[pf] = 1519
	cfg.GuestTools = false

	vmStatus := map[string]string{
		"100": "running",
		"101": "stopped",
		"102": "stopped",
	}
	vmConfs := map[string]string{
		"100": "name: active-vm\nmachine: q35\nbios: ovmf\nhostpci0: 0000:01:00.4,pcie=1,mdev=nvidia-1519\ndigest: aaaa\n",
		"101": "name: standby-vm\nmachine: pc-i440fx-8.1\nbios: seabios\ndigest: bbbb\n",
		"102": "name: cold-holder\nmachine: q35\nbios: ovmf\nhostpci0: 0000:01:00.4,pcie=1,mdev=nvidia-1519\ndigest: cccc\n",
	}
	setCount := 0

	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name != "qm" {
			return sys.ExecResult{ExitCode: 1}, nil
		}
		switch args[0] {
		case "list":
			var sb strings.Builder
			sb.WriteString("VMID NAME STATUS MEM(MB) BOOTDISK(GB) PID\n")
			for _, id := range []string{"100", "101", "102"} {
				sb.WriteString(id + " vm" + id + " " + vmStatus[id] + " 4096 32.00 0\n")
			}
			return sys.ExecResult{Stdout: sb.String()}, nil
		case "config":
			if c, ok := vmConfs[args[1]]; ok {
				return sys.ExecResult{Stdout: c}, nil
			}
			return sys.ExecResult{ExitCode: 2}, nil
		case "status":
			return sys.ExecResult{Stdout: "status: " + vmStatus[args[1]] + "\n"}, nil
		case "set":
			setCount++
			return sys.ExecResult{}, nil
		}
		return sys.ExecResult{ExitCode: 1}, nil
	}

	// Case A: VF0 is held by RUNNING VM 100 -> HARD REFUSAL (exit 3, zero qm set).
	var out, errBuf bytes.Buffer
	rc := RunCommand(ctx, h, cfg, []string{"attach", "101", "--vf", vf0.String()}, &out, &errBuf)
	if rc != ExitRefused {
		t.Fatalf("expected hard refusal (exit 3) when running VM holds VF, got rc=%d out=%q err=%q", rc, out.String(), errBuf.String())
	}
	if setCount != 0 {
		t.Fatalf("expected 0 qm set calls on running-VM conflict, got %d", setCount)
	}
	if !strings.Contains(errBuf.String(), "running VM '100'") {
		t.Fatalf("expected running VM conflict message, got %q", errBuf.String())
	}

	// Case B: Stop VM 100 -> VF0 is now only shared with STOPPED VMs (100, 102),
	// over-provisioned (3 VMs on 1 VF), and target VM 101 is non-q35 + SeaBIOS ->
	// MUST WARN on all three and PROCEED (exit 0)!
	vmStatus["100"] = "stopped"
	out.Reset()
	errBuf.Reset()
	rc = RunCommand(ctx, h, cfg, []string{"attach", "101", "--vf", vf0.String()}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("expected warn+proceed (exit 0) for stopped-VM share / overprov / non-q35, got rc=%d out=%q err=%q", rc, out.String(), errBuf.String())
	}
	if setCount != 1 {
		t.Fatalf("expected 1 qm set call, got %d", setCount)
	}
	warnings := errBuf.String()
	for _, want := range []string{
		"stopped VM",
		"over-provisioned",
		"not q35",
		"OVMF",
	} {
		if !strings.Contains(warnings, want) {
			t.Fatalf("expected warning containing %q, got %q", want, warnings)
		}
	}
}

// --- 5. Libvirt XML Attach / Detach / Managed Rewrite / Rollback / ISO ---

func TestLibvirtXMLAttachDetachAndRollback(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.LookPaths["virsh"] = "/usr/bin/virsh"

	pf := mustBDF(t, "0000:03:00.0")
	vf := mustBDF(t, "0000:03:00.4")
	setupCardSysfs(h, pf.String(), "0x2684", []string{vf.String()})

	baseXML := `<domain type='kvm'>
  <name>dev-linux</name>
  <os>
    <type arch='x86_64' machine='pc-q35-9.0'>hvm</type>
    <loader readonly='yes' type='pflash'>/usr/share/OVMF/OVMF_CODE.fd</loader>
  </os>
  <clock offset='utc'/>
  <devices>
    <disk type='file' device='disk'>
      <source file='/var/lib/libvirt/images/dev-linux.qcow2'/>
      <target dev='vda' bus='virtio'/>
    </disk>
  </devices>
</domain>`

	curXML := baseXML
	var capturedAttachXML string
	var capturedDetachXML string
	failAttach := false

	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name != "virsh" {
			return sys.ExecResult{ExitCode: 1}, nil
		}
		switch args[0] {
		case "list":
			return sys.ExecResult{Stdout: " Id   Name        State\n--------------------------\n -    dev-linux   shut off\n"}, nil
		case "dumpxml":
			if args[1] == "dev-linux" {
				return sys.ExecResult{Stdout: curXML}, nil
			}
			return sys.ExecResult{ExitCode: 1, Stderr: "domain not found"}, nil
		case "domstate":
			return sys.ExecResult{Stdout: "shut off\n"}, nil
		case "attach-device":
			data, err := h.ReadFile(args[2])
			if err != nil {
				return sys.ExecResult{ExitCode: 1, Stderr: err.Error()}, nil
			}
			capturedAttachXML = string(data)
			if failAttach {
				return sys.ExecResult{ExitCode: 1, Stderr: "simulated virsh failure"}, nil
			}
			// Inject into curXML before </devices>.
			curXML = strings.Replace(curXML, "</devices>", capturedAttachXML+"\n  </devices>", 1)
			return sys.ExecResult{}, nil
		case "detach-device":
			data, err := h.ReadFile(args[2])
			if err != nil {
				return sys.ExecResult{ExitCode: 1, Stderr: err.Error()}, nil
			}
			capturedDetachXML = string(data)
			curXML = baseXML
			return sys.ExecResult{}, nil
		case "define":
			data, err := h.ReadFile(args[1])
			if err != nil {
				return sys.ExecResult{ExitCode: 1, Stderr: err.Error()}, nil
			}
			curXML = string(data)
			return sys.ExecResult{}, nil
		case "attach-disk":
			curXML = strings.Replace(curXML, "</devices>",
				"<disk type='file' device='cdrom'><source file='"+args[2]+"'/><target dev='"+args[3]+"' bus='sata'/></disk>\n  </devices>", 1)
			return sys.ExecResult{}, nil
		case "change-media":
			curXML = baseXML
			return sys.ExecResult{}, nil
		case "metadata":
			// Simulate libvirt storing or removing <metadata><geforce-sriov:...>
			if idx := strings.Index(curXML, "<metadata>"); idx >= 0 {
				if endIdx := strings.Index(curXML, "</metadata>"); endIdx >= 0 {
					curXML = curXML[:idx] + curXML[endIdx+len("</metadata>"):]
				}
			}
			for i := 0; i < len(args); i++ {
				if args[i] == "--set" && i+1 < len(args) {
					payload := strings.Replace(args[i+1], "<vgpu ", "<geforce-sriov:vgpu xmlns:geforce-sriov='"+LibvirtMetadataURI+"' ", 1)
					payload = strings.Replace(payload, "<vgpus>", "<geforce-sriov:vgpus xmlns:geforce-sriov='"+LibvirtMetadataURI+"'>", 1)
					payload = strings.Replace(payload, "</vgpus>", "</geforce-sriov:vgpus>", 1)
					curXML = strings.Replace(curXML, "</name>", "</name>\n  <metadata>"+payload+"</metadata>", 1)
				}
			}
			return sys.ExecResult{}, nil
		}
		return sys.ExecResult{ExitCode: 1}, nil
	}

	b := NewLibvirtBackend(h)

	// 1. Failure rollback: VF type set before attach-device must roll back to 0 on error.
	failAttach = true
	if _, err := b.AttachVF(ctx, "dev-linux", AttachOpts{VF: vf, VGPU: 1519}); err == nil {
		t.Fatal("expected error when virsh attach-device fails")
	}
	if got := ReadVFCurrentType(h, vf); got != 0 {
		t.Fatalf("expected VF type rolled back to 0, got %d", got)
	}
	failAttach = false

	// 2. Successful attach: sets VF type, saves XML backup, emits valid unmanaged hostdev XML.
	att, err := b.AttachVF(ctx, "dev-linux", AttachOpts{VF: vf, VGPU: 1519})
	if err != nil {
		t.Fatalf("Libvirt AttachVF failed: %v", err)
	}
	if !att.Changed || !strings.HasSuffix(att.BackupPath, ".xml") {
		t.Fatalf("unexpected libvirt attach result: %+v", att)
	}
	if _, err := h.Stat(att.BackupPath); err != nil {
		t.Fatalf("libvirt XML backup missing: %v", err)
	}
	if got := ReadVFCurrentType(h, vf); got != 1519 {
		t.Fatalf("expected VF type 1519 in sysfs, got %d", got)
	}
	// Verify exact XML structure via both literal check and stdlib xml.Unmarshal.
	for _, want := range []string{
		"<hostdev mode='subsystem' type='pci' managed='no'>",
		"<address domain='0x0000' bus='0x03' slot='0x00' function='0x4'/>",
	} {
		if !strings.Contains(capturedAttachXML, want) {
			t.Fatalf("hostdev XML %q missing %q", capturedAttachXML, want)
		}
	}
	var checkHD libvirtHostdevXML
	if err := xml.Unmarshal([]byte(capturedAttachXML), &checkHD); err != nil {
		t.Fatalf("emitted hostdev XML is not valid XML: %v", err)
	}
	if checkHD.Mode != "subsystem" || checkHD.Type != "pci" || checkHD.Managed != "no" {
		t.Fatalf("unexpected parsed hostdev attributes: %+v", checkHD)
	}

	// 3. Re-attach same VF with managed='no' is idempotent.
	att2, err := b.AttachVF(ctx, "dev-linux", AttachOpts{VF: vf, VGPU: 1519})
	if err != nil || att2.Changed {
		t.Fatalf("expected idempotent libvirt attach, got changed=%v err=%v", att2.Changed, err)
	}

	// 4. DetachVF removes hostdev via `virsh detach-device`.
	det, err := b.DetachVF(ctx, "dev-linux", DetachOpts{VF: &vf})
	if err != nil || !det.Changed || len(det.Removed) != 1 {
		t.Fatalf("Libvirt DetachVF failed: res=%+v err=%v", det, err)
	}
	if !strings.Contains(capturedDetachXML, "domain='0x0000' bus='0x03' slot='0x00' function='0x4'") {
		t.Fatalf("unexpected detach XML: %s", capturedDetachXML)
	}

	// 5. Rewrite managed='yes' -> managed='no' via stdlib encoding/xml token rewriting.
	curXML = strings.Replace(baseXML, "</devices>",
		"    <hostdev mode='subsystem' type='pci' managed='yes'><source><address domain='0x0000' bus='0x03' slot='0x00' function='0x4'/></source></hostdev>\n  </devices>", 1)
	attFix, err := b.AttachVF(ctx, "dev-linux", AttachOpts{VF: vf, VGPU: 1519})
	if err != nil || !attFix.Changed || !attFix.Updated {
		t.Fatalf("expected managed='yes' fix via virsh define, got res=%+v err=%v", attFix, err)
	}
	parsedAfter, err := ParseLibvirtDomainXML("dev-linux", curXML)
	if err != nil || len(parsedAfter.HostPCIs) != 1 || parsedAfter.HostPCIs[0].Managed == nil || parsedAfter.HostPCIs[0].IsManaged() {
		t.Fatalf("expected managed=false (non-nil) after rewrite, got %+v (err=%v)", parsedAfter, err)
	}

	// 6. Libvirt AttachISO and DetachISO (Q35 uses SATA sda..sdf, never sdz).
	isoRes, err := b.AttachISO(ctx, "dev-linux", DefaultGuestISOPath)
	if err != nil || !isoRes.Changed || isoRes.Slot != "sda" {
		t.Fatalf("libvirt AttachISO failed: %+v err=%v", isoRes, err)
	}
	ejRes, err := b.DetachISO(ctx, "dev-linux")
	if err != nil || !ejRes.Changed || ejRes.Slot != "sda" {
		t.Fatalf("libvirt DetachISO failed: %+v err=%v", ejRes, err)
	}
}

// --- 6. Generic KVM / QEMU --print & /proc Scanning ---

func TestGenericKVMPrintAndProcDiscovery(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	// Neither qm nor virsh on PATH -> auto-detects GenericKVM!

	pf := mustBDF(t, "0000:05:00.0")
	vf := mustBDF(t, "0000:05:00.4")
	setupCardSysfs(h, pf.String(), "0x2684", []string{vf.String()})

	// Populate an unmanaged QEMU process and a Proxmox-managed one (must be ignored).
	h.AddFile("/proc/4242/cmdline", "/usr/bin/qemu-system-x86_64\x00-name\x00standalone\x00-machine\x00q35\x00-device\x00vfio-pci,host=0000:05:00.4,bus=rp0\x00")
	h.AddFile("/proc/4243/cmdline", "/usr/bin/qemu-system-x86_64\x00-id\x00101\x00-device\x00vfio-pci,host=0000:05:00.4\x00")

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pf}
	cfg.TypePerCard[pf] = 1519

	var out, errBuf bytes.Buffer
	rc := RunCommand(ctx, h, cfg, []string{"attach", "--print", "--vf", vf.String(), "--iso", DefaultGuestISOPath}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("generic KVM vm attach --print failed: rc=%d err=%q", rc, errBuf.String())
	}
	snippet := out.String()
	for _, want := range []string{
		"-device vfio-pci,host=0000:05:00.4",
		"-cdrom /var/lib/geforce-sriov/guest-tools.iso",
		"echo 1519 | sudo tee /sys/bus/pci/devices/0000:05:00.4/nvidia/current_vgpu_type",
	} {
		if !strings.Contains(snippet, want) {
			t.Fatalf("QEMU snippet missing %q:\n%s", want, snippet)
		}
	}

	// `vm iso --print` on generic KVM.
	out.Reset()
	errBuf.Reset()
	rc = RunCommand(ctx, h, cfg, []string{"iso", "--print"}, &out, &errBuf)
	if rc != ExitOK || !strings.Contains(out.String(), "-cdrom /var/lib/geforce-sriov/guest-tools.iso") {
		t.Fatalf("iso --print failed: rc=%d out=%q err=%q", rc, out.String(), errBuf.String())
	}

	// Removed `vm guest-tools` must fail with ExitUsage (no legacy alias).
	out.Reset()
	errBuf.Reset()
	if rc = RunCommand(ctx, h, cfg, []string{"guest-tools", "--print"}, &out, &errBuf); rc != ExitUsage {
		t.Fatalf("removed vm guest-tools should return ExitUsage(2), got %d", rc)
	}

	// `vm list` sees unmanaged pid 4242 and ignores Proxmox pid 4243.
	b := NewQEMUBackend(h)
	vms, err := b.ListVMs(ctx)
	if err != nil || len(vms) != 1 || vms[0].Name != "standalone" {
		t.Fatalf("expected 1 unmanaged QEMU VM 'standalone', got %+v (err=%v)", vms, err)
	}
}

// --- 7. Missing-VM Hint points to `geforce-sriov vm list` ---

func TestMissingVMHint(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.LookPaths["qm"] = "/usr/sbin/qm"
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		return sys.ExecResult{ExitCode: 2, Stderr: "not found"}, nil
	}

	cfg := config.Default()
	pf := mustBDF(t, "0000:01:00.0")
	vf := mustBDF(t, "0000:01:00.4")
	setupCardSysfs(h, pf.String(), "0x2684", []string{vf.String()})
	cfg.BDFs = []devices.BDF{pf}

	for _, argv := range [][]string{
		{"check", "999"},
		{"attach", "999", "--vf", vf.String()},
		{"detach", "999"},
		{"iso", "999"},
	} {
		var out, errBuf bytes.Buffer
		rc := RunCommand(ctx, h, cfg, argv, &out, &errBuf)
		if rc != ExitRefused {
			t.Fatalf("%v: expected ExitRefused(3), got %d (err=%q)", argv, rc, errBuf.String())
		}
		msg := errBuf.String()
		want := "VM '999' not found. Run 'geforce-sriov vm list' to see available VMs."
		if !strings.Contains(msg, want) {
			t.Fatalf("%v: missing VM error mismatch:\ngot:  %q\nwant: %q", argv, msg, want)
		}
	}

	// Verify typed ErrVMNotFound unwrapping.
	_, err := NewProxmoxBackend(h).GetVM(ctx, "missing-vm")
	var notFound *ErrVMNotFound
	if !errors.As(err, &notFound) {
		t.Fatalf("expected *ErrVMNotFound, got %T (%v)", err, err)
	}
}

// --- 8. `vm types`, `vm list`, and `vm check` ---

func TestVMTypesListAndCheck(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.LookPaths["qm"] = "/usr/sbin/qm"

	pf := mustBDF(t, "0000:01:00.0")
	vf0 := mustBDF(t, "0000:01:00.4")
	vf1 := mustBDF(t, "0000:01:00.5")
	setupCardSysfs(h, pf.String(), "0x2684", []string{vf0.String(), vf1.String()})

	// Populate sysfs mdev_supported_types on vf0.
	base := "/sys/bus/pci/devices/" + vf0.String() + "/mdev_supported_types"
	h.AddFile(base+"/nvidia-1518/name", "NVIDIA RTX6000Ada-4Q\n")
	h.AddFile(base+"/nvidia-1518/description", "num_heads=4, frl_config=60, framebuffer=4096M, max_instance=6\n")
	h.AddFile(base+"/nvidia-1518/available_instances", "4\n")
	h.AddFile(base+"/nvidia-1519/name", "NVIDIA RTX6000Ada-6Q\n")
	h.AddFile(base+"/nvidia-1519/description", "num_heads=4, frl_config=60, framebuffer=6144M, max_instance=4\n")
	h.AddFile(base+"/nvidia-1519/available_instances", "4\n")
	h.AddFile(base+"/nvidia-1520/name", "NVIDIA RTX6000Ada-12Q\n")
	h.AddFile(base+"/nvidia-1520/description", "num_heads=4, frl_config=60, framebuffer=12288M, max_instance=2\n")
	h.AddFile(base+"/nvidia-1520/available_instances", "2\n")

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pf}
	cfg.VFsPerCard[pf] = 4

	// 1. `vm types` lists all profiles and marks 6Q (largest Q with max_instance >= 4) as default (*).
	var out, errBuf bytes.Buffer
	rc := RunCommand(ctx, h, cfg, []string{"types"}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("vm types failed: rc=%d err=%q", rc, errBuf.String())
	}
	typesOut := out.String()
	for _, want := range []string{"1518", "RTX6000Ada-4Q", "4 GiB", "1519", "RTX6000Ada-6Q", "6 GiB", "*"} {
		if !strings.Contains(typesOut, want) {
			t.Fatalf("vm types output missing %q:\n%s", want, typesOut)
		}
	}

	// 2. `vm list` shows VM 101 using vf0 and vf1 as free.
	h.UnitsActive["nvidia-vgpu-mgr.service"] = true
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "qm" && args[0] == "list" {
			return sys.ExecResult{Stdout: "VMID NAME STATUS MEM BOOT PID\n101 good-vm stopped 4096 32 0\n102 bad-vm stopped 4096 32 0\n"}, nil
		}
		if name == "qm" && args[0] == "config" && args[1] == "101" {
			return sys.ExecResult{Stdout: "name: good-vm\nmachine: q35\nbios: ovmf\nhostpci0: 0000:01:00.4,pcie=1,mdev=nvidia-1519\n"}, nil
		}
		if name == "qm" && args[0] == "config" && args[1] == "102" {
			return sys.ExecResult{Stdout: "name: bad-vm\nmachine: q35\nbios: ovmf\nhostpci0: 0000:01:00.5,pcie=1\n"}, nil
		}
		if name == "qm" && args[0] == "status" {
			return sys.ExecResult{Stdout: "status: stopped\n"}, nil
		}
		return sys.ExecResult{ExitCode: 1}, nil
	}

	out.Reset()
	errBuf.Reset()
	rc = RunCommand(ctx, h, cfg, []string{"list"}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("vm list failed: rc=%d err=%q", rc, errBuf.String())
	}
	if !strings.Contains(out.String(), "good-vm") || !strings.Contains(out.String(), "mdev=nvidia-1519") {
		t.Fatalf("unexpected vm list output:\n%s", out.String())
	}

	// 3. `vm check 101` passes (OK); `vm check 102` fails (ERROR: missing mdev=).
	out.Reset()
	errBuf.Reset()
	if rc := RunCommand(ctx, h, cfg, []string{"check", "101"}, &out, &errBuf); rc != ExitOK {
		t.Fatalf("vm check 101 expected ExitOK, got %d:\n%s\n%s", rc, out.String(), errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if rc := RunCommand(ctx, h, cfg, []string{"check", "102"}, &out, &errBuf); rc != ExitFail {
		t.Fatalf("vm check 102 expected ExitFail for missing mdev=, got %d:\n%s", rc, out.String())
	}
	if !strings.Contains(out.String(), "missing mdev=nvidia-<type>") {
		t.Fatalf("expected missing mdev error, got:\n%s", out.String())
	}
}

// --- 9. Combined Guest-Tools ISO Builder (xorriso / genisoimage + MANIFEST.txt + nvidia/MANIFEST) ---

func TestBuildGuestISOCombined(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.LookPaths["xorriso"] = "/usr/bin/xorriso"

	h.AddFile("/src/guest-tools/README.txt", "guest tools readme\n")
	h.AddFile("/src/guest-tools/linux/install.sh", "#!/bin/sh\n")
	h.AddFile("/src/guest-tools/iso.sha256", "should-be-skipped\n")
	h.AddFile("/drivers/NVIDIA-Linux-x86_64-620.73.04-grid.run", "fake-linux-driver-bytes")
	h.AddFile("/drivers/620.73_grid_win10_win11_64bit_international.exe", "fake-windows-driver-bytes")

	var capturedTool string
	var capturedArgs []string
	var capturedManifestTxt string
	var capturedNVManifest string

	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		capturedTool = name
		capturedArgs = append([]string(nil), args...)
		// Read temp manifest files before xorriso returns and simulate creating the output .part ISO.
		var outPath string
		for i, a := range args {
			if a == "-o" && i+1 < len(args) {
				outPath = args[i+1]
			}
			if strings.HasPrefix(a, "MANIFEST.txt=") {
				if b, err := h.ReadFile(strings.TrimPrefix(a, "MANIFEST.txt=")); err == nil {
					capturedManifestTxt = string(b)
				}
			}
			if strings.HasPrefix(a, "nvidia/MANIFEST=") {
				if b, err := h.ReadFile(strings.TrimPrefix(a, "nvidia/MANIFEST=")); err == nil {
					capturedNVManifest = string(b)
				}
			}
		}
		if outPath != "" {
			h.AddFile(outPath, "ISO9660-FAKE-IMAGE-DATA")
		}
		return sys.ExecResult{}, nil
	}

	cfg := config.Default()
	res, err := BuildGuestISO(ctx, h, cfg, BuildISOOpts{
		GuestToolsDir: "/src/guest-tools",
		LinuxDriver:   &GuestDriverFile{Path: "/drivers/NVIDIA-Linux-x86_64-620.73.04-grid.run"},
		WindowsDriver: &GuestDriverFile{Path: "/drivers/620.73_grid_win10_win11_64bit_international.exe"},
	})
	if err != nil {
		t.Fatalf("BuildGuestISO failed: %v", err)
	}
	if capturedTool != "xorriso" || res.Tool != "xorriso" {
		t.Fatalf("expected xorriso, got %q / %q", capturedTool, res.Tool)
	}
	if res.Location.Path != DefaultGuestISOPath {
		t.Fatalf("expected default path %s, got %s", DefaultGuestISOPath, res.Location.Path)
	}
	if _, err := h.Stat(DefaultGuestISOPath); err != nil {
		t.Fatalf("built ISO missing at %s: %v", DefaultGuestISOPath, err)
	}
	if _, err := h.Stat(DefaultGuestISOPath + ".part"); err == nil {
		t.Fatal("stale .part file left behind after rename")
	}
	joined := strings.Join(capturedArgs, " ")
	for _, want := range []string{
		"-as mkisofs",
		"README.txt=/src/guest-tools/README.txt",
		"linux/install.sh=/src/guest-tools/linux/install.sh",
		"nvidia/linux/NVIDIA-Linux-x86_64-620.73.04-grid.run=/drivers/NVIDIA-Linux-x86_64-620.73.04-grid.run",
		"nvidia/windows/620.73_grid_win10_win11_64bit_international.exe=/drivers/620.73_grid_win10_win11_64bit_international.exe",
		"MANIFEST.txt=",
		"nvidia/MANIFEST=",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("xorriso args missing %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "iso.sha256") {
		t.Fatalf("iso.sha256 should not be grafted into ISO: %s", joined)
	}
	if !strings.Contains(capturedNVManifest, "linux\t620.73.04\t") || !strings.Contains(capturedNVManifest, "windows\t620.73\t") {
		t.Fatalf("unexpected nvidia/MANIFEST:\n%s", capturedNVManifest)
	}
	if !strings.Contains(capturedManifestTxt, "nvidia/linux/NVIDIA-Linux-x86_64-620.73.04-grid.run") {
		t.Fatalf("unexpected MANIFEST.txt:\n%s", capturedManifestTxt)
	}

	// Verify Proxmox storage resolution via pvesm + genisoimage fallback.
	h2 := sys.NewFakeHost()
	h2.LookPaths["genisoimage"] = "/usr/bin/genisoimage"
	h2.LookPaths["pvesm"] = "/usr/sbin/pvesm"
	h2.AddFile("/src/guest-tools/README.txt", "readme\n")
	h2.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		switch name {
		case "pvesm":
			if args[0] == "status" {
				return sys.ExecResult{Stdout: "Name  Type Status Total Used Avail %\niso-pool dir active 100 10 90 10%\n"}, nil
			}
			if args[0] == "path" {
				return sys.ExecResult{Stdout: "/mnt/pve/iso-pool/template/iso/" + GuestToolsISOName + "\n"}, nil
			}
		case "genisoimage":
			for i, a := range args {
				if a == "-o" && i+1 < len(args) {
					h2.AddFile(args[i+1], "ISO-DATA")
				}
			}
			return sys.ExecResult{}, nil
		}
		return sys.ExecResult{ExitCode: 1}, nil
	}
	resPVE, err := BuildGuestISO(ctx, h2, cfg, BuildISOOpts{
		GuestToolsDir: "/src/guest-tools",
		Storage:       "iso-pool",
	})
	if err != nil {
		t.Fatalf("Proxmox BuildGuestISO failed: %v", err)
	}
	if resPVE.Tool != "genisoimage" || resPVE.Location.VolID != "iso-pool:iso/"+GuestToolsISOName {
		t.Fatalf("unexpected Proxmox ISO build result: %+v", resPVE)
	}
	if filepath.Dir(resPVE.Location.Path) != "/mnt/pve/iso-pool/template/iso" {
		t.Fatalf("unexpected Proxmox ISO path: %s", resPVE.Location.Path)
	}
}

// --- 10. CLI guest-tools attach/eject, EjectAllGuestToolsISOs & vgpuConfig.xml fallback ---

func TestCLIGuestToolsAndXMLTypesFallback(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.LookPaths["qm"] = "/usr/sbin/qm"
	h.LookPaths["pvesm"] = "/usr/sbin/pvesm"

	pf := mustBDF(t, "0000:01:00.0")
	vf0 := mustBDF(t, "0000:01:00.4")
	setupCardSysfs(h, pf.String(), "0x2684", []string{vf0.String()})

	// No mdev_supported_types in sysfs -> falls back to /var/lib/geforce-sriov/vgpuConfig.xml.
	h.AddFile("/var/lib/geforce-sriov/vgpuConfig.xml", `<vgpuconfig>
  <vgpuTypes>
    <vgpuType id="0x5ef" name="NVIDIA RTX6000Ada-6Q">
      <framebuffer>0x180000000</framebuffer>
      <max_instance>4</max_instance>
    </vgpuType>
  </vgpuTypes>
  <pgpus>
    <pgpu><supportedVgpu id="0x5ef" count="4"/></pgpu>
  </pgpus>
</vgpuconfig>`)
	h.AddFile("/var/lib/vz/template/iso/"+GuestToolsISOName, "ISO-CONTENT")

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pf}

	var out, errBuf bytes.Buffer
	if rc := RunCommand(ctx, h, cfg, []string{"types", "--gpu", pf.String()}, &out, &errBuf); rc != ExitOK {
		t.Fatalf("vm types XML fallback failed: rc=%d err=%q", rc, errBuf.String())
	}
	if !strings.Contains(out.String(), "1519") || !strings.Contains(out.String(), "6 GiB") || !strings.Contains(out.String(), "planned from vgpuConfig.xml") {
		t.Fatalf("unexpected XML fallback vm types output:\n%s", out.String())
	}
	// Removed --card flag must fail with ExitUsage.
	out.Reset()
	errBuf.Reset()
	if rc := RunCommand(ctx, h, cfg, []string{"types", "--card", pf.String()}, &out, &errBuf); rc != ExitUsage {
		t.Fatalf("removed --card flag should fail with ExitUsage(2), got %d", rc)
	}

	curConf := "name: test-vm\nmachine: q35\nbios: ovmf\nscsi0: local-lvm:vm-300-disk-0,size=40G\ndigest: 9999\n"
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		switch name {
		case "pvesm":
			if args[0] == "status" {
				return sys.ExecResult{Stdout: "Name Type Status Total Used Avail %\nlocal dir active 100 10 90 10%\n"}, nil
			}
			if args[0] == "path" {
				return sys.ExecResult{Stdout: "/var/lib/vz/template/iso/" + GuestToolsISOName + "\n"}, nil
			}
		case "qm":
			switch args[0] {
			case "list":
				return sys.ExecResult{Stdout: "VMID NAME STATUS MEM BOOT PID\n300 test-vm stopped 4096 40 0\n"}, nil
			case "config":
				return sys.ExecResult{Stdout: curConf}, nil
			case "status":
				return sys.ExecResult{Stdout: "status: stopped\n"}, nil
			case "set":
				for i := 2; i < len(args); i++ {
					if strings.HasPrefix(args[i], "--") && args[i] != "--digest" && i+1 < len(args) {
						curConf = setConfKey(curConf, strings.TrimPrefix(args[i], "--"), args[i+1])
						i++
					} else if args[i] == "--digest" {
						i++
					}
				}
				return sys.ExecResult{}, nil
			}
		}
		return sys.ExecResult{ExitCode: 1}, nil
	}

	// Attach ISO via CLI (`vm iso`).
	out.Reset()
	errBuf.Reset()
	if rc := RunCommand(ctx, h, cfg, []string{"iso", "300"}, &out, &errBuf); rc != ExitOK {
		t.Fatalf("vm iso 300 failed: rc=%d out=%q err=%q", rc, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "attached guest-tools ISO") {
		t.Fatalf("unexpected iso attach output:\n%s", out.String())
	}

	// Eject all via EjectAllGuestToolsISOs.
	ejected, errs := EjectAllGuestToolsISOs(ctx, NewProxmoxBackend(h))
	if ejected != 1 || len(errs) != 0 {
		t.Fatalf("expected 1 VM ejected with 0 errors, got ejected=%d errs=%v", ejected, errs)
	}
}

// --- 11. Part B: vm list other VMs + --all, multi-GPU attach error, multi-VF detach error, XML /etc fallback, ISO storages ---

func TestVMListOtherVMsAndAllFlag(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.LookPaths["qm"] = "/usr/sbin/qm"

	pf := mustBDF(t, "0000:01:00.0")
	vf0 := mustBDF(t, "0000:01:00.4")
	setupCardSysfs(h, pf.String(), "0x2684", []string{vf0.String()})

	// 1 attached VM + 23 other VMs (to verify default cap at 20 and --all showing all 23).
	var qmList strings.Builder
	qmList.WriteString("VMID NAME STATUS MEM BOOT PID\n")
	qmList.WriteString("100 gpu-vm stopped 4096 32 0\n")
	for i := 1; i <= 23; i++ {
		qmList.WriteString(fmt.Sprintf("%d plain-vm-%02d stopped 2048 16 0\n", 200+i, i))
	}
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "qm" && args[0] == "list" {
			return sys.ExecResult{Stdout: qmList.String()}, nil
		}
		if name == "qm" && args[0] == "config" && args[1] == "100" {
			return sys.ExecResult{Stdout: "name: gpu-vm\nmachine: q35\nbios: ovmf\nhostpci0: 0000:01:00.4,pcie=1,mdev=nvidia-943\n"}, nil
		}
		if name == "qm" && args[0] == "config" {
			return sys.ExecResult{Stdout: "machine: q35\nbios: ovmf\n"}, nil
		}
		if name == "qm" && args[0] == "status" {
			return sys.ExecResult{Stdout: "status: stopped\n"}, nil
		}
		return sys.ExecResult{ExitCode: 1}, nil
	}

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pf}

	// Default `vm list` caps other VMs at 20 and hints `--all`.
	var out, errBuf bytes.Buffer
	if rc := RunCommand(ctx, h, cfg, []string{"list"}, &out, &errBuf); rc != ExitOK {
		t.Fatalf("vm list rc=%d err=%q", rc, errBuf.String())
	}
	s := out.String()
	for _, want := range []string{
		"Other VMs on this host (ready for 'sudo geforce-sriov vm attach <VM>'):",
		"201 (plain-vm-01)",
		"220 (plain-vm-20)",
		"... and 3 more; run 'geforce-sriov vm list --all' to show all",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("vm list missing %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "plain-vm-23") {
		t.Fatalf("default vm list should cap at 20 rows:\n%s", s)
	}

	// `vm list --all` shows all 23 other VMs.
	out.Reset()
	errBuf.Reset()
	if rc := RunCommand(ctx, h, cfg, []string{"list", "--all"}, &out, &errBuf); rc != ExitOK {
		t.Fatalf("vm list --all rc=%d err=%q", rc, errBuf.String())
	}
	if !strings.Contains(out.String(), "223 (plain-vm-23)") || strings.Contains(out.String(), "and 3 more") {
		t.Fatalf("vm list --all should show all VMs:\n%s", out.String())
	}
}

func TestSelfDescribingMultiGPUAttachAndMultiVFDetach(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.LookPaths["qm"] = "/usr/sbin/qm"

	pf1 := mustBDF(t, "0000:01:00.0")
	vf1a := mustBDF(t, "0000:01:00.4")
	vf1b := mustBDF(t, "0000:01:00.5")
	pf2 := mustBDF(t, "0000:02:00.0")
	vf2a := mustBDF(t, "0000:02:00.4")
	setupCardSysfs(h, pf1.String(), "0x2684", []string{vf1a.String(), vf1b.String()})
	setupCardSysfs(h, pf2.String(), "0x2d04", []string{vf2a.String()})

	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "qm" && args[0] == "list" {
			return sys.ExecResult{Stdout: "VMID NAME STATUS MEM BOOT PID\n101 target stopped 4096 32 0\n102 multi stopped 4096 32 0\n"}, nil
		}
		if name == "qm" && args[0] == "config" && args[1] == "101" {
			return sys.ExecResult{Stdout: "name: target\nmachine: q35\nbios: ovmf\n"}, nil
		}
		if name == "qm" && args[0] == "config" && args[1] == "102" {
			return sys.ExecResult{Stdout: "name: multi\nmachine: q35\nbios: ovmf\nhostpci0: 0000:01:00.4,pcie=1,mdev=nvidia-943\nhostpci1: 0000:01:00.5,pcie=1,mdev=nvidia-943\n"}, nil
		}
		if name == "qm" && args[0] == "status" {
			return sys.ExecResult{Stdout: "status: stopped\n"}, nil
		}
		return sys.ExecResult{ExitCode: 1}, nil
	}

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pf1, pf2}

	// 1. Multi-GPU attach without --gpu or --vf lists each GPU, model, and free VF count.
	var out, errBuf bytes.Buffer
	if rc := RunCommand(ctx, h, cfg, []string{"attach", "101"}, &out, &errBuf); rc != ExitRefused {
		t.Fatalf("multi-GPU attach expected ExitRefused(3), got %d", rc)
	}
	errMsg := errBuf.String()
	for _, want := range []string{"--gpu 0000:01:00.0", "RTX 4090", "0/2 VFs free", "--gpu 0000:02:00.0", "RTX 5060 Ti", "1/1 VFs free"} {
		if !strings.Contains(errMsg, want) {
			t.Fatalf("multi-GPU attach error missing %q:\n%s", want, errMsg)
		}
	}

	// 2. Multi-VF detach without --vf or --all lists each attached VF and slot.
	out.Reset()
	errBuf.Reset()
	if rc := RunCommand(ctx, h, cfg, []string{"detach", "102"}, &out, &errBuf); rc != ExitRefused {
		t.Fatalf("multi-VF detach expected ExitRefused(3), got %d", rc)
	}
	errMsg = errBuf.String()
	for _, want := range []string{"specify --vf <ADDR> or --all", "hostpci0: 0000:01:00.4", "hostpci1: 0000:01:00.5"} {
		if !strings.Contains(errMsg, want) {
			t.Fatalf("multi-VF detach error missing %q:\n%s", want, errMsg)
		}
	}
}

func TestEtcVGPUConfigXMLFilterAndProxmoxISOStorages(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	pf := mustBDF(t, "0000:01:00.0")
	setupCardSysfs(h, pf.String(), "0x2684", nil) // Ada -> target 0x26b1

	// Real-style /etc/geforce-sriov/vgpuConfig.xml with Ada (0x26b1) and Blackwell (0x2bb5) sections.
	h.AddFile("/etc/geforce-sriov/vgpuConfig.xml", `<vgpuconfig>
  <vgpuTypes>
    <vgpuType id="943" name="NVIDIA RTX6000Ada-4Q"><profileSize>0x100000000</profileSize></vgpuType>
    <vgpuType id="1521" name="NVIDIA RTXPRO6000B-4Q"><profileSize>0x100000000</profileSize></vgpuType>
  </vgpuTypes>
  <pgpus>
    <pgpu>
      <devId deviceId="0x26B1" subsystemId="0x100C"/>
      <supportedVgpu vgpuId="943"><maxVgpus>3</maxVgpus></supportedVgpu>
    </pgpu>
    <pgpu>
      <devId deviceId="0x2BB5" subsystemId="0x1010"/>
      <supportedVgpu vgpuId="1521"><maxVgpus>4</maxVgpus></supportedVgpu>
    </pgpu>
  </pgpus>
</vgpuconfig>`)

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pf}
	offers := ListOfferedTypes(h, cfg, CardVFs{PF: pf, Device: devices.Entry(0x2684)})
	if len(offers) != 1 || offers[0].ID != 943 || !offers[0].FromXML || offers[0].MaxPerCard != 3 {
		t.Fatalf("expected Ada-only XML offer 943 (FromXML=true, MaxPerCard=3), got %+v", offers)
	}

	// ListProxmoxISOStorages fallback via /etc/pve/storage.cfg.
	h.AddFile("/etc/pve/storage.cfg", `dir: local
	path /var/lib/vz
	content vztmpl,iso,backup

lvmthin: local-lvm
	thinpool data
	content rootdir,images

nfs: nas-iso
	server 10.0.0.10
	content iso,snippets

dir: disabled-iso
	path /mnt/off
	content iso
	disable
`)
	storages := ListProxmoxISOStorages(ctx, h)
	if strings.Join(storages, ",") != "local,nas-iso" {
		t.Fatalf("ListProxmoxISOStorages storage.cfg fallback = %v, want [local nas-iso]", storages)
	}

	// When pvesm fails for an invalid storage, LocateGuestISO lists detected ISO storages.
	h.LookPaths["pvesm"] = "/usr/sbin/pvesm"
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "pvesm" && len(args) >= 3 && args[0] == "status" && args[2] == "iso" {
			if len(args) == 3 {
				return sys.ExecResult{Stdout: "Name Type Status Total Used Avail %\nlocal dir active 10 1 9 10%\nnas-iso nfs active 100 10 90 10%\n"}, nil
			}
			return sys.ExecResult{ExitCode: 2, Stderr: "storage 'bogus' does not exist"}, nil
		}
		return sys.ExecResult{ExitCode: 1}, nil
	}
	_, err := LocateGuestISO(ctx, h, cfg, "bogus")
	if err == nil || !strings.Contains(err.Error(), "available ISO storages: local, nas-iso") {
		t.Fatalf("expected available ISO storages in error, got: %v", err)
	}
}

func TestListOfferedTypes_VFCreatableVGPUTypesColonFormat(t *testing.T) {
	h := sys.NewFakeHost()
	pf := mustBDF(t, "0000:03:00.0")
	vf0 := mustBDF(t, "0000:03:00.4")
	setupCardSysfs(h, pf.String(), "0x2783", []string{vf0.String()})

	// Real R620 / VFIO-v2 layout: no mdev_supported_types, no PF nvidia/ dir,
	// types live under <vf>/nvidia/creatable_vgpu_types with "ID : Name" format.
	h.AddFile("/sys/bus/pci/devices/"+vf0.String()+"/nvidia/creatable_vgpu_types",
		"ID    : vGPU Name\n941   : NVIDIA RTX6000-Ada-1Q\n943   : NVIDIA RTX6000-Ada-3Q\n")

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pf}
	cfg.TypePerCard[pf] = 943

	cards := DiscoverCards(h, cfg)
	if len(cards) != 1 {
		t.Fatalf("expected 1 card, got %d", len(cards))
	}
	offers := ListOfferedTypes(h, cfg, cards[0])
	if len(offers) != 2 {
		t.Fatalf("expected 2 offers from VF creatable_vgpu_types, got %+v", offers)
	}
	if offers[0].ID != 941 || offers[0].Name != "NVIDIA RTX6000-Ada-1Q" {
		t.Fatalf("unexpected offer[0]: %+v", offers[0])
	}
	if offers[1].ID != 943 || offers[1].Name != "NVIDIA RTX6000-Ada-3Q" || !offers[1].IsDefault {
		t.Fatalf("unexpected offer[1]: %+v", offers[1])
	}

	// Real NVIDIA vgpuConfig.xml schema (direct <vgpuType> and <pgpu> under <vgpuconfig>)
	// when VFs already have current_vgpu_type set (creatable_vgpu_types header-only).
	h2 := sys.NewFakeHost()
	setupCardSysfs(h2, pf.String(), "0x2783", []string{vf0.String()})
	h2.AddFile("/sys/bus/pci/devices/"+vf0.String()+"/nvidia/creatable_vgpu_types", "ID    : vGPU Name\n")
	h2.AddFile("/sys/bus/pci/devices/"+vf0.String()+"/nvidia/current_vgpu_type", "943\n")
	h2.AddFile("/var/lib/geforce-sriov/vgpuConfig.xml", `<?xml version="1.0" encoding="utf-8"?>
<vgpuconfig>
  <vgpuType id="943" name="NVIDIA RTX6000-Ada-3Q"><profileSize>0xC0000000</profileSize></vgpuType>
  <vgpuType id="948" name="NVIDIA RTX6000-Ada-48Q"><profileSize>0xC00000000</profileSize></vgpuType>
  <pgpu hostVgpuMode="sriov">
    <devId vendorId="0x10de" deviceId="0x26B1" subsystemVendorId="0x10de" subsystemId="0x100C"></devId>
    <supportedVgpu vgpuId="943"><maxVgpus>4</maxVgpus></supportedVgpu>
  </pgpu>
  <pgpu hostVgpuMode="sriov">
    <devId vendorId="0x10de" deviceId="0x26B1" subsystemVendorId="0x10de" subsystemId="0x1680"></devId>
    <supportedVgpu vgpuId="948"><maxVgpus>1</maxVgpus></supportedVgpu>
  </pgpu>
</vgpuconfig>`)
	cards2 := DiscoverCards(h2, cfg)
	offers2 := ListOfferedTypes(h2, cfg, cards2[0])
	if len(offers2) != 1 || offers2[0].ID != 943 || offers2[0].VRAMMiB != 3072 || offers2[0].MaxPerCard != 4 || offers2[0].FromXML {
		t.Fatalf("unexpected real-XML offers2: %+v", offers2)
	}
}

func TestAmpereOfferedTypesXMLAndMixedVRAM(t *testing.T) {
	// Regression test for GenAmpere == 0 (iota): loadVGPUConfigTypesForCard must
	// filter to 0x2230 scaled sections (never leak Ada/Blackwell/stock 48Q types),
	// separate mixed-VRAM Ampere cards via vgpud-type-table.env, and clamp global
	// vfs > 4 to Ampere's VFCeiling (4) when picking the default Q-series profile.
	h := sys.NewFakeHost()
	pf8 := mustBDF(t, "0000:01:00.0")  // RTX 3070 8 GiB -> 0x1008
	pf24 := mustBDF(t, "0000:02:00.0") // RTX 3090 24 GiB -> 0x1018
	setupCardSysfs(h, pf8.String(), "0x2484", nil)
	setupCardSysfs(h, pf24.String(), "0x2204", nil)

	h.AddFile("/var/lib/geforce-sriov/vgpud-type-table.env",
		"NV_VGPU_CFG_FILE=/var/lib/geforce-sriov/vgpuConfig.xml\n"+
			"GEFORCE_SRIOV_SUBSYSTEM_0000_01_00_0=0x1008\n"+
			"GEFORCE_SRIOV_SUBSYSTEM_0000_02_00_0=0x1018\n")
	h.AddFile("/var/lib/geforce-sriov/vgpuConfig.xml", `<?xml version="1.0" encoding="utf-8"?>
<vgpuconfig>
  <vgpuType id="524" name="NVIDIA RTXA6000-1Q"><profileSize>0x40000000</profileSize></vgpuType>
  <vgpuType id="525" name="NVIDIA RTXA6000-2Q"><profileSize>0x80000000</profileSize></vgpuType>
  <vgpuType id="528" name="NVIDIA RTXA6000-6Q"><profileSize>0x180000000</profileSize></vgpuType>
  <vgpuType id="532" name="NVIDIA RTXA6000-24Q"><profileSize>0x600000000</profileSize></vgpuType>
  <vgpuType id="533" name="NVIDIA RTXA6000-48Q"><profileSize>0xc00000000</profileSize></vgpuType>
  <vgpuType id="1534" name="NVIDIA RTX Pro 6000 Blackwell DC-24Q"><profileSize>0x600000000</profileSize></vgpuType>
  <pgpu hostVgpuMode="sriov">
    <devId vendorId="0x10de" deviceId="0x2230" subsystemVendorId="0x10de" subsystemId="0x1008"/>
    <supportedVgpu vgpuId="524"><maxVgpus>8</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="525"><maxVgpus>4</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="528"><maxVgpus>1</maxVgpus></supportedVgpu>
  </pgpu>
  <pgpu hostVgpuMode="sriov">
    <devId vendorId="0x10de" deviceId="0x2230" subsystemVendorId="0x10de" subsystemId="0x1018"/>
    <supportedVgpu vgpuId="524"><maxVgpus>24</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="525"><maxVgpus>12</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="528"><maxVgpus>4</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="532"><maxVgpus>1</maxVgpus></supportedVgpu>
  </pgpu>
  <pgpu hostVgpuMode="sriov">
    <devId vendorId="0x10de" deviceId="0x2230" subsystemVendorId="0x10de" subsystemId="0x0"/>
    <supportedVgpu vgpuId="533"><maxVgpus>1</maxVgpus></supportedVgpu>
  </pgpu>
  <pgpu hostVgpuMode="sriov">
    <devId vendorId="0x10de" deviceId="0x2BB5" subsystemVendorId="0x10de" subsystemId="0x204E"/>
    <supportedVgpu vgpuId="1534"><maxVgpus>4</maxVgpus></supportedVgpu>
  </pgpu>
</vgpuconfig>`)

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pf8, pf24}
	// Global vfs=8 (e.g. mixed Blackwell host) must clamp to Ampere VFCeiling (4) for default selection.
	cfg.VFs = 8

	// 8 GiB RTX 3070: strictly 3 profiles (524, 525, 528), default = 525 (2Q, max=4).
	offers8 := ListOfferedTypes(h, cfg, CardVFs{PF: pf8, Device: devices.Entry(0x2484)})
	if len(offers8) != 3 {
		t.Fatalf("Ampere 8 GiB expected 3 offers (no 24Q/48Q/Blackwell leak), got %+v", offers8)
	}
	var def8 int
	for _, o := range offers8 {
		if o.ID == 532 || o.ID == 533 || o.ID == 1534 {
			t.Fatalf("Ampere 8 GiB leaked unexpected profile %+v", o)
		}
		if o.IsDefault {
			def8 = o.ID
		}
	}
	if def8 != 525 {
		t.Fatalf("Ampere 8 GiB default = %d, want 525 (RTXA6000-2Q with vfs clamped to ceiling 4)", def8)
	}

	// 24 GiB RTX 3090: strictly 4 profiles (524, 525, 528, 532), default = 528 (6Q, max=4).
	offers24 := ListOfferedTypes(h, cfg, CardVFs{PF: pf24, Device: devices.Entry(0x2204)})
	if len(offers24) != 4 {
		t.Fatalf("Ampere 24 GiB expected 4 offers (no 48Q/Blackwell leak), got %+v", offers24)
	}
	var def24 int
	for _, o := range offers24 {
		if o.ID == 533 || o.ID == 1534 {
			t.Fatalf("Ampere 24 GiB leaked unexpected profile %+v", o)
		}
		if o.IsDefault {
			def24 = o.ID
		}
	}
	if def24 != 528 {
		t.Fatalf("Ampere 24 GiB default = %d, want 528 (RTXA6000-6Q)", def24)
	}
}

func TestOVMFMMIO64Hints_AttachCheckAndPrintSnippet(t *testing.T) {
	ctx := context.Background()
	pf := mustBDF(t, "0000:01:00.0")
	vf0 := mustBDF(t, "0000:01:00.4")
	vf1 := mustBDF(t, "0000:01:00.5")

	// 16 GiB BAR1 resource line (line 1 = BAR1).
	res16G := "0x00000000f6000000 0x00000000f6ffffff 0x0000000000040200\n" +
		"0x0000003800000000 0x0000003bffffffff 0x000000000014220c\n"
	// 256 MiB BAR1 resource line (below 16 GiB threshold).
	res256M := "0x00000000f6000000 0x00000000f6ffffff 0x0000000000040200\n" +
		"0x00000000e0000000 0x00000000efffffff 0x000000000014220c\n"

	t.Run("proxmox-check-attach-and-print-with-16g-bar1-and-existing-args", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["qm"] = "/usr/sbin/qm"
		setupCardSysfs(h, pf.String(), "0x2783", []string{vf0.String(), vf1.String()})
		h.AddFile("/sys/bus/pci/devices/"+vf0.String()+"/resource", res256M)
		h.AddFile("/sys/bus/pci/devices/"+vf1.String()+"/resource", res16G)

		vm101Conf := "name: gpu-vm\nmachine: q35\nbios: ovmf\nostype: l26\nargs: -cpu host\ndigest: deadbeef\n"
		h.AddFile("/etc/pve/qemu-server/101.conf", vm101Conf)
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name != "qm" {
				return sys.ExecResult{}, nil
			}
			switch args[0] {
			case "list":
				return sys.ExecResult{Stdout: "VMID NAME STATUS MEM BOOTDISK PID\n101 gpu-vm stopped 4096 32.00 0\n"}, nil
			case "status":
				return sys.ExecResult{Stdout: "status: stopped\n"}, nil
			case "config":
				return sys.ExecResult{Stdout: vm101Conf}, nil
			case "set":
				for i := 2; i+1 < len(args); i += 2 {
					if strings.HasPrefix(args[i], "--hostpci") {
						vm101Conf = setConfKey(vm101Conf, strings.TrimPrefix(args[i], "--"), args[i+1])
					}
				}
				return sys.ExecResult{}, nil
			}
			return sys.ExecResult{}, nil
		}

		// Configured vf_bar1=16g on PF -> attach emits hint preserving existing `-cpu host` args!
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pf}
		cfg.VFBAR1 = "16g"
		cfg.GuestTools = false

		var out, errBuf bytes.Buffer
		rc := RunCommand(ctx, h, cfg, []string{"attach", "101", "--vf", vf0.String(), "--type", "943"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("vm attach 101 failed: rc=%d out=%s err=%s", rc, out.String(), errBuf.String())
		}
		wantCmd := "qm set 101 --args '-cpu host -fw_cfg name=opt/ovmf/X-PciMmio64Mb,string=65536'"
		if !strings.Contains(errBuf.String(), wantCmd) {
			t.Fatalf("expected Proxmox MMIO64 hint preserving existing args %q, got stderr:\n%s", wantCmd, errBuf.String())
		}

		// vm check on 101 also warns with the exact command.
		out.Reset()
		errBuf.Reset()
		rc = RunCommand(ctx, h, cfg, []string{"check", "101"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("vm check 101 failed: rc=%d out=%s err=%s", rc, out.String(), errBuf.String())
		}
		if !strings.Contains(out.String(), wantCmd) {
			t.Fatalf("expected Proxmox MMIO64 warning in vm check, got stdout:\n%s", out.String())
		}

		// vm attach --print with configured vf_bar1=16g includes the exact command.
		out.Reset()
		errBuf.Reset()
		rc = RunCommand(ctx, h, cfg, []string{"attach", "101", "--vf", vf0.String(), "--type", "943", "--print"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("vm attach --print failed: rc=%d err=%s", rc, errBuf.String())
		}
		if !strings.Contains(out.String(), wantCmd) {
			t.Fatalf("expected Proxmox MMIO64 snippet in --print, got stdout:\n%s", out.String())
		}

		// Direct PrintAttachSnippet on vf1 (sysfs BAR1=16G) includes the snippet with no existing args.
		b := NewProxmoxBackend(h)
		snip := b.PrintAttachSnippet(&VMInfo{ID: "102"}, vf1, 943, "")
		wantFresh := "qm set 102 --args '-fw_cfg name=opt/ovmf/X-PciMmio64Mb,string=65536'"
		if !strings.Contains(snip, wantFresh) {
			t.Fatalf("expected %q in PrintAttachSnippet for 16G sysfs VF:\n%s", wantFresh, snip)
		}

		// Once X-PciMmio64Mb is present in args:, vm check emits NO MMIO64 warning.
		vm101Conf = setConfKey(vm101Conf, "args", "-cpu host -fw_cfg name=opt/ovmf/X-PciMmio64Mb,string=65536")
		out.Reset()
		errBuf.Reset()
		rc = RunCommand(ctx, h, cfg, []string{"check", "101"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("vm check 101 (with mmio64) failed: rc=%d", rc)
		}
		if strings.Contains(out.String(), "X-PciMmio64Mb") {
			t.Fatalf("did not expect MMIO64 warning once X-PciMmio64Mb is configured:\n%s", out.String())
		}
	})

	t.Run("proxmox-multi-vf-triggers-even-with-small-bar1", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["qm"] = "/usr/sbin/qm"
		setupCardSysfs(h, pf.String(), "0x2783", []string{vf0.String(), vf1.String()})
		h.AddFile("/sys/bus/pci/devices/"+vf0.String()+"/resource", res256M)
		h.AddFile("/sys/bus/pci/devices/"+vf1.String()+"/resource", res256M)

		vm202Conf := "name: multi\nmachine: q35\nbios: ovmf\nostype: l26\nhostpci0: 0000:01:00.4,pcie=1,mdev=nvidia-943\ndigest: aa\n"
		h.AddFile("/etc/pve/qemu-server/202.conf", vm202Conf)
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "qm" {
				switch args[0] {
				case "list":
					return sys.ExecResult{Stdout: "VMID NAME STATUS MEM BOOTDISK PID\n202 multi stopped 4096 32.00 0\n"}, nil
				case "status":
					return sys.ExecResult{Stdout: "status: stopped\n"}, nil
				case "config":
					return sys.ExecResult{Stdout: vm202Conf}, nil
				case "set":
					return sys.ExecResult{}, nil
				}
			}
			return sys.ExecResult{}, nil
		}

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pf}
		cfg.VFBAR1 = "256m"
		cfg.GuestTools = false

		// 1 VF with 256m BAR1 -> NO MMIO64 warning on check.
		var out, errBuf bytes.Buffer
		if rc := RunCommand(ctx, h, cfg, []string{"check", "202"}, &out, &errBuf); rc != ExitOK {
			t.Fatalf("check 202 (1 VF) failed: rc=%d", rc)
		}
		if strings.Contains(out.String(), "X-PciMmio64Mb") {
			t.Fatalf("unexpected MMIO64 warning for single 256m VF:\n%s", out.String())
		}

		// Attaching 2nd VF -> triggers multi-VF MMIO64 hint!
		out.Reset()
		errBuf.Reset()
		if rc := RunCommand(ctx, h, cfg, []string{"attach", "202", "--vf", vf1.String(), "--type", "943"}, &out, &errBuf); rc != ExitOK {
			t.Fatalf("attach 2nd VF failed: rc=%d err=%s", rc, errBuf.String())
		}
		if !strings.Contains(errBuf.String(), "qm set 202 --args '-fw_cfg name=opt/ovmf/X-PciMmio64Mb,string=65536'") {
			t.Fatalf("expected multi-VF MMIO64 hint on 2nd VF attach, got stderr:\n%s", errBuf.String())
		}
	})

	t.Run("libvirt-and-qemu-mmio64-detection-and-snippets", func(t *testing.T) {
		h := sys.NewFakeHost()
		setupCardSysfs(h, pf.String(), "0x2783", []string{vf0.String(), vf1.String()})
		h.AddFile("/sys/bus/pci/devices/"+vf0.String()+"/resource", res16G)

		// Libvirt XML without qemu:commandline -> HasOVMFMMIO64 == false.
		domNoMMIO := `<domain type='kvm'><name>win11</name><os><type machine='pc-q35-8.2'>hvm</type><loader>/usr/share/OVMF/OVMF_CODE.fd</loader></os><devices><hostdev mode='subsystem' type='pci' managed='no'><source><address domain='0x0000' bus='0x01' slot='0x00' function='0x4'/></source></hostdev></devices></domain>`
		d1, err := ParseLibvirtDomainXML("win11", domNoMMIO)
		if err != nil {
			t.Fatalf("ParseLibvirtDomainXML: %v", err)
		}
		if d1.HasOVMFMMIO64 {
			t.Fatalf("expected HasOVMFMMIO64=false when qemu:commandline is absent")
		}
		lb := NewLibvirtBackend(h)
		lsnip := lb.PrintAttachSnippet(&d1.VMInfo, vf0, 943, "")
		if !strings.Contains(lsnip, "<qemu:arg value='-fw_cfg'/>") || !strings.Contains(lsnip, "X-PciMmio64Mb,string=65536") {
			t.Fatalf("expected libvirt <qemu:commandline> snippet:\n%s", lsnip)
		}

		// Libvirt XML WITH qemu:commandline -> HasOVMFMMIO64 == true, snippet omitted!
		domWithMMIO := `<domain type='kvm' xmlns:qemu='http://libvirt.org/schemas/domain/qemu/1.0'><name>win11</name><os><type machine='pc-q35-8.2'>hvm</type><loader>/usr/share/OVMF/OVMF_CODE.fd</loader></os><devices></devices><qemu:commandline><qemu:arg value='-fw_cfg'/><qemu:arg value='name=opt/ovmf/X-PciMmio64Mb,string=65536'/></qemu:commandline></domain>`
		d2, err := ParseLibvirtDomainXML("win11", domWithMMIO)
		if err != nil {
			t.Fatalf("ParseLibvirtDomainXML with mmio64: %v", err)
		}
		if !d2.HasOVMFMMIO64 {
			t.Fatalf("expected HasOVMFMMIO64=true when qemu:commandline sets X-PciMmio64Mb")
		}
		lsnip2 := lb.PrintAttachSnippet(&d2.VMInfo, vf0, 943, "")
		if strings.Contains(lsnip2, "X-PciMmio64Mb") {
			t.Fatalf("did not expect libvirt MMIO64 snippet when already configured:\n%s", lsnip2)
		}

		// QEMU PrintAttachSnippet with 16G VF BAR1 -> emits -fw_cfg snippet.
		qb := NewQEMUBackend(h)
		qsnip := qb.PrintAttachSnippet(nil, vf0, 943, "")
		if !strings.Contains(qsnip, "-fw_cfg name=opt/ovmf/X-PciMmio64Mb,string=65536") {
			t.Fatalf("expected QEMU -fw_cfg snippet:\n%s", qsnip)
		}
		// parseQEMUCmdline detects X-PciMmio64Mb.
		qvm := parseQEMUCmdline("42", []string{"qemu-system-x86_64", "-fw_cfg", "name=opt/ovmf/X-PciMmio64Mb,string=65536"})
		if !qvm.HasOVMFMMIO64 {
			t.Fatalf("expected parseQEMUCmdline to set HasOVMFMMIO64=true")
		}
	})
}

// --- 13. RC Defect #5B: Share-dir & guest-tools-dir discovery for `vm iso --build` ---

func TestFindGuestToolsDirAndShareDirDiscovery(t *testing.T) {
	t.Run("prefers_executable_relative_share_dir", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.AddSymlink("/proc/self/exe", "/opt/custom/bin/geforce-sriov")
		h.AddFile("/opt/custom/share/geforce-sriov/guest-tools/README.txt", "custom\n")
		h.AddFile("/usr/local/share/geforce-sriov/guest-tools/README.txt", "local\n")
		h.AddFile("/usr/share/geforce-sriov/guest-tools/README.txt", "usr\n")

		if got := FindShareDir(h); got != "/opt/custom/share/geforce-sriov" {
			t.Fatalf("FindShareDir = %q, want /opt/custom/share/geforce-sriov", got)
		}
		if got := FindGuestToolsDir(h); got != "/opt/custom/share/geforce-sriov/guest-tools" {
			t.Fatalf("FindGuestToolsDir = %q, want /opt/custom/share/geforce-sriov/guest-tools", got)
		}
	})

	t.Run("usr_bin_exe_prefers_usr_share_over_usr_local_share", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.AddSymlink("/proc/self/exe", "/usr/bin/geforce-sriov")
		h.AddFile("/usr/local/share/geforce-sriov/guest-tools/README.txt", "local\n")
		h.AddFile("/usr/share/geforce-sriov/guest-tools/README.txt", "usr\n")

		if got := FindGuestToolsDir(h); got != "/usr/share/geforce-sriov/guest-tools" {
			t.Fatalf("FindGuestToolsDir = %q, want /usr/share/geforce-sriov/guest-tools", got)
		}
	})

	t.Run("falls_back_to_usr_local_share_then_usr_share_then_repo", func(t *testing.T) {
		h1 := sys.NewFakeHost()
		h1.AddFile("/usr/local/share/geforce-sriov/guest-tools/README.txt", "local\n")
		h1.AddFile("/usr/share/geforce-sriov/guest-tools/README.txt", "usr\n")
		if got := FindGuestToolsDir(h1); got != "/usr/local/share/geforce-sriov/guest-tools" {
			t.Fatalf("FindGuestToolsDir = %q, want /usr/local/share/geforce-sriov/guest-tools", got)
		}

		h2 := sys.NewFakeHost()
		h2.AddFile("/usr/share/geforce-sriov/guest-tools/README.txt", "usr\n")
		if got := FindGuestToolsDir(h2); got != "/usr/share/geforce-sriov/guest-tools" {
			t.Fatalf("FindGuestToolsDir = %q, want /usr/share/geforce-sriov/guest-tools", got)
		}

		h3 := sys.NewFakeHost()
		h3.AddFile("./guest-tools/README.txt", "repo\n")
		if got := FindGuestToolsDir(h3); got != "./guest-tools" {
			t.Fatalf("FindGuestToolsDir = %q, want ./guest-tools", got)
		}

		h4 := sys.NewFakeHost()
		if got := FindGuestToolsDir(h4); got != "" {
			t.Fatalf("FindGuestToolsDir = %q, want empty string", got)
		}
	})
}

func TestVMISOBuildAutoDetectsShareDir(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default()

	runBuild := func(t *testing.T, h *sys.FakeHost) (int, string, string, []string) {
		t.Helper()
		h.LookPaths["xorriso"] = "/usr/bin/xorriso"
		var capturedArgs []string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "xorriso" {
				capturedArgs = append([]string(nil), args...)
				for i, a := range args {
					if a == "-o" && i+1 < len(args) {
						h.AddFile(args[i+1], "ISO9660-AUTO-SHARE")
					}
				}
			}
			return sys.ExecResult{}, nil
		}
		var out, errBuf bytes.Buffer
		rc := RunCommand(ctx, h, cfg, []string{"iso", "--build"}, &out, &errBuf)
		return rc, out.String(), errBuf.String(), capturedArgs
	}

	t.Run("finds_usr_local_share_guest_tools_without_flag", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.AddFile("/usr/local/share/geforce-sriov/guest-tools/README.txt", "readme\n")
		rc, out, errOut, args := runBuild(t, h)
		if rc != ExitOK {
			t.Fatalf("vm iso --build failed (rc=%d): stderr=%s\nstdout=%s", rc, errOut, out)
		}
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, "README.txt=/usr/local/share/geforce-sriov/guest-tools/README.txt") {
			t.Fatalf("expected /usr/local/share graft, got args:\n%s", joined)
		}
		if !strings.Contains(out, "Built guest-tools ISO (xorriso): "+DefaultGuestISOPath) {
			t.Fatalf("unexpected stdout:\n%s", out)
		}
	})

	t.Run("finds_exe_relative_custom_prefix_guest_tools", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.AddSymlink("/proc/self/exe", "/opt/gs-prefix/bin/geforce-sriov")
		h.AddFile("/opt/gs-prefix/share/geforce-sriov/guest-tools/README.txt", "readme\n")
		rc, out, errOut, args := runBuild(t, h)
		if rc != ExitOK {
			t.Fatalf("vm iso --build failed (rc=%d): stderr=%s\nstdout=%s", rc, errOut, out)
		}
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, "README.txt=/opt/gs-prefix/share/geforce-sriov/guest-tools/README.txt") {
			t.Fatalf("expected exe-relative graft, got args:\n%s", joined)
		}
	})

	t.Run("fails_cleanly_with_hint_when_no_guest_tools_dir_exists", func(t *testing.T) {
		h := sys.NewFakeHost()
		rc, _, errOut, _ := runBuild(t, h)
		if rc != ExitFail {
			t.Fatalf("expected ExitFail when no guest-tools dir exists, got %d", rc)
		}
		if !strings.Contains(errOut, "--guest-tools-dir") {
			t.Fatalf("expected actionable --guest-tools-dir hint in stderr, got:\n%s", errOut)
		}
	})

	t.Run("missing_iso_tool_mentions_apt_dnf_pacman", func(t *testing.T) {
		h := sys.NewFakeHost()
		_, err := findISOTool(h)
		if err == nil {
			t.Fatalf("expected error when neither xorriso nor genisoimage is installed")
		}
		for _, pm := range []string{"apt", "dnf", "pacman"} {
			if !strings.Contains(err.Error(), pm) {
				t.Errorf("findISOTool error %q should mention %s", err.Error(), pm)
			}
		}
	})
}

// --- test helpers for simulating Proxmox config mutations ---

func setConfKey(raw, key, val string) string {
	lines := strings.Split(strings.TrimRight(raw, "\n"), "\n")
	replaced := false
	for i, l := range lines {
		if strings.HasPrefix(l, key+":") {
			lines[i] = key + ": " + val
			replaced = true
		}
	}
	if !replaced {
		lines = append(lines, key+": "+val)
	}
	return strings.Join(lines, "\n") + "\n"
}

func removeConfKey(raw, key string) string {
	lines := strings.Split(strings.TrimRight(raw, "\n"), "\n")
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		if strings.HasPrefix(l, key+":") {
			continue
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n") + "\n"
}
