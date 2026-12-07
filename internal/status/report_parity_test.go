// SPDX-License-Identifier: MIT

package status

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

func TestStatusWindowsVM_LibvirtGuestAgent(t *testing.T) {
	h := newHealthyTwoGPUHost()
	h.LookPaths["virsh"] = "/usr/bin/virsh"

	payload := strings.Join([]string{
		"HwSchMode=2",
		"HwSchModeManaged=1",
		"HwSchModeTarget=2",
		"RmDisableVgpuHwsBypass=1",
		"RmDisableVgpuHwsBypassManaged=1",
		"Blackwell=1",
		"BlackwellMig=0",
		"AdapterName=NVIDIA RTX PRO 6000 Blackwell DC-4Q",
	}, "\n") + "\n"
	b64 := base64.StdEncoding.EncodeToString([]byte(payload))

	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "virsh" && len(args) >= 3 && args[0] == "qemu-agent-command" && args[1] == "win11-gpu" {
			var req map[string]any
			_ = json.Unmarshal([]byte(args[2]), &req)
			if req["execute"] == "guest-exec" {
				return sys.ExecResult{Stdout: `{"return":{"pid":77}}`}, nil
			}
			if req["execute"] == "guest-exec-status" {
				return sys.ExecResult{Stdout: `{"return":{"exited":true,"exitcode":0,"out-data":"` + b64 + `"}}`}, nil
			}
		}
		return sys.ExecResult{ExitCode: 1}, nil
	}

	var out, errBuf bytes.Buffer
	rc := RunStatusArgs(context.Background(), h, "0.6.3", []string{"--windows-vm", "win11-gpu"}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("rc=%d stderr=%s", rc, errBuf.String())
	}
	text := out.String()
	for _, want := range []string{
		"Windows guest HAGS (VM win11-gpu):",
		"HwSchMode:               2 (set by the tools, previous value saved)",
		"RmDisableVgpuHwsBypass:  1 (set by the tools, previous value saved)",
		windowsHAGSOnGuestWideSentence,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("libvirt status --windows-vm missing %q:\n%s", want, text)
		}
	}
}

func TestReport_ModuleParamsHostEnvVMSummaryAndWFICollapsing(t *testing.T) {
	h := newHealthyTwoGPUHost()
	h.LookPaths["virsh"] = "/usr/bin/virsh"
	// SecureBoot EFI var (4 attr bytes + 1 value byte = 1 -> on)
	h.AddFileBytes("/sys/firmware/efi/efivars/SecureBoot-8be4df61-93ca-11d2-aa0d-00e098032b8c", []byte{6, 0, 0, 0, 1}, 0o444)
	h.AddFile("/boot/config-7.0.14-16-pve", "# kernel config\nCONFIG_MODVERSIONS=y\n")

	// Module parameters across all tracked modules.
	h.AddFile("/sys/module/nvidia/parameters/NVreg_EnableGpuFirmware", "0\n")
	h.AddFile("/sys/module/nvidia/parameters/NVreg_EnableResizableBar", "1\n")
	h.AddFile("/sys/module/nvidia/parameters/NVreg_RegistryDwords", "Rm4598628=0xbf5ae9c6\n")
	h.AddFile("/sys/module/nvidia_vgpu_vfio/parameters/default_vgpu_params", "0000:04:00.0:override_bar1_size=1\n")
	h.AddFile("/sys/module/nvidia_drm/parameters/modeset", "Y\n")
	h.AddFile("/sys/module/nvidia_drm/parameters/fbdev", "Y\n")
	h.AddFile("/sys/module/nvidia_uvm/parameters/uvm_disable_hmm", "1\n")
	h.AddFile("/sys/module/geforce_sriov/parameters/hw_totalvfs", "0000:04:00.0:4\n")
	h.AddFile("/sys/bus/pci/devices/0000:04:00.2/nvidia/vgpu_params", "override_bar1_size=1\n")
	h.AddFile("/sys/bus/pci/devices/0000:04:00.2/resource", "0x00000000fb000000 0x00000000fbffffff 0x0000000000040200\n0x00000000c0000000 0x00000000cfffffff 0x000000000014220c\n")

	secretDomainXML := `<domain type='kvm'>
  <name>top-secret-finance-win11</name>
  <metadata>
    <geforce-sriov:vgpu xmlns:geforce-sriov="https://github.com/noon-at-cgn/geforce-sriov/ns/1" vf="0000:04:00.2" type="1519"/>
  </metadata>
  <os firmware='efi'><type machine='pc-q35-9.0'>hvm</type></os>
  <features><hyperv/><kvm><hidden state='on'/></kvm></features>
  <sysinfo type='fwcfg'><entry name='opt/ovmf/X-PciMmio64Mb'>65536</entry></sysinfo>
  <devices>
    <hostdev mode='subsystem' type='pci' managed='no'><source><address domain='0x0000' bus='0x04' slot='0x00' function='0x2'/></source></hostdev>
    <video><model type='none'/></video>
    <shmem name='looking-glass'><size unit='M'>64</size></shmem>
    <channel type='unix'><target type='virtio' name='org.qemu.guest_agent.0'/></channel>
  </devices>
</domain>`

	// Build 25 repetitive gs_gb20x_gfxp_wfi downgrade lines plus a critical Xid line.
	var dmesgLines []string
	dmesgLines = append(dmesgLines, "[0.1] NVRM: loading NVIDIA UNIX x86_64 Kernel Module")
	for i := 1; i <= 25; i++ {
		dmesgLines = append(dmesgLines, fmt.Sprintf("[%d.0] nvidia 0000:04:00.0: gs_gb20x_gfxp_wfi: downgraded ctx #%d", i, i))
	}
	dmesgLines = append(dmesgLines, "[99.0] NVRM: Xid (PCI:0000:04:00): 43, pid=999")

	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		switch name {
		case "virsh":
			switch args[0] {
			case "list":
				return sys.ExecResult{Stdout: " Id Name State\n - top-secret-finance-win11 shut off\n"}, nil
			case "dumpxml":
				return sys.ExecResult{Stdout: secretDomainXML}, nil
			case "domstate":
				return sys.ExecResult{Stdout: "shut off\n"}, nil
			}
		case "dmesg":
			return sys.ExecResult{Stdout: strings.Join(dmesgLines, "\n") + "\n"}, nil
		}
		return sys.ExecResult{ExitCode: 1}, nil
	}

	var out, errBuf bytes.Buffer
	rc := RunReportArgs(context.Background(), h, "0.6.3", []string{"--no-guest-probe"}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("report rc=%d stderr=%s", rc, errBuf.String())
	}
	body := out.String()

	for _, want := range []string{
		"=== module parameters & host environment ===",
		"host_secure_boot=on",
		"kernel_modversions=on",
		"nvidia: gs_gb20x_gfxp_wfi=1 NVreg_EnableGpuFirmware=0 NVreg_EnableResizableBar=1 NVreg_RegistryDwords=Rm4598628=0xbf5ae9c6",
		"nvidia_vgpu_vfio: default_vgpu_params=0000:04:00.0:override_bar1_size=1",
		"nvidia_drm: modeset=Y fbdev=Y",
		"nvidia_uvm: uvm_disable_hmm=1",
		"geforce_sriov: hw_totalvfs=0000:04:00.0:4",
		"vm#1: state=stopped os=windows machine=pc-q35-9.0 bios=ovmf video=none shmem=looking-glass:64M hyperv=true kvm_hidden=true qga=true mmio64=true",
		"vgpu_type=1519,drv=nvidia,power=on,bar1=256 MiB,vgpu_params=override_bar1_size=1",
		"gs_gb20x_gfxp_wfi: downgraded ctx #3",
		"[... omitted 17 repetitive gs_gb20x_gfxp_wfi downgrade lines (total 25) ...]",
		"gs_gb20x_gfxp_wfi: downgraded ctx #21",
		"gs_gb20x_gfxp_wfi: downgraded ctx #25",
		"Xid (PCI:0000:04:00): 43",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("report missing %q:\n%s", want, body)
		}
	}

	// Must NOT leak real domain name, misleading mdev=0, or omitted middle WFI line #10!
	for _, forbidden := range []string{
		"top-secret-finance-win11",
		"mdev=0",
		"downgraded ctx #10",
	} {
		if strings.Contains(body, forbidden) {
			t.Errorf("report must not contain %q:\n%s", forbidden, body)
		}
	}
}

func TestReport_GuestProbePermissionPromptAndSanitization(t *testing.T) {
	newRunningLabHost := func(guestExecCalls *int) *sys.FakeHost {
		h := newHealthyTwoGPUHost()
		h.LookPaths["virsh"] = "/usr/bin/virsh"

		winXML := `<domain type='kvm'><name>secret-win</name><os firmware='efi'><type machine='pc-q35-9.0'>hvm</type></os><features><hyperv/></features><devices><hostdev mode='subsystem' type='pci' managed='no'><source><address domain='0x0000' bus='0x04' slot='0x00' function='0x2'/></source></hostdev><channel type='unix'><target type='virtio' name='org.qemu.guest_agent.0'/></channel></devices></domain>`
		linXML := `<domain type='kvm'><name>secret-lin</name><os firmware='efi'><type machine='pc-q35-9.0'>hvm</type></os><devices><hostdev mode='subsystem' type='pci' managed='no'><source><address domain='0x0000' bus='0x04' slot='0x00' function='0x3'/></source></hostdev><channel type='unix'><target type='virtio' name='org.qemu.guest_agent.0'/></channel></devices></domain>`

		winOut := strings.Join([]string{
			"guest_os=windows",
			"os_build=26100.2033",
			"HwSchMode=2",
			"RmDisableVgpuHwsBypass=1",
			"service_RMSetVgpuGspPluginOffloadMode=0",
			"class_0001_RMSetVgpuGspPluginOffloadMode=0",
			"hags_xml=True",
			"HiberbootEnabled=0",
			"adapter=NVIDIA RTX PRO 6000 | pci=VEN_10DE&DEV_2BB1 | status=OK | err=0 | drv=32.0.15.8253 | inf=oem4.inf",
			"event=2026-12-05T05:00:00Z | provider=nvlddmkm | id=153 | level=Warning",
			"LicenseServer=https://10.0.0.99/token-secret-xyz",
			"leak_ip=192.168.1.55 leak_host=lab-node01 leak_uuid=11111111-2222-3333-4444-555555555555",
		}, "\n")
		linOut := strings.Join([]string{
			"guest_os=linux",
			"kernel=6.8.0-generic",
			"distro=ubuntu:24.04",
			"nvidia_version=580.159.03",
			"nvidia_drm_modeset=Y",
			"nvidia_drm_fbdev=Y",
			"drm_display_helper=yes",
			"dri_cards=/dev/dri/card0",
			"session_type=wayland",
			"user_path=/home/alice/secrets",
			"LicenseStatus=Licensed",
		}, "\n")

		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name != "virsh" {
				return sys.ExecResult{ExitCode: 1}, nil
			}
			switch args[0] {
			case "list":
				return sys.ExecResult{Stdout: " Id Name State\n 1 secret-lin running\n 2 secret-win running\n"}, nil
			case "domstate":
				return sys.ExecResult{Stdout: "running\n"}, nil
			case "dumpxml":
				if args[1] == "secret-win" {
					return sys.ExecResult{Stdout: winXML}, nil
				}
				return sys.ExecResult{Stdout: linXML}, nil
			case "qemu-agent-command":
				var req map[string]any
				_ = json.Unmarshal([]byte(args[2]), &req)
				if req["execute"] == "guest-exec" {
					*guestExecCalls++
					pid := 101
					if args[1] == "secret-win" {
						pid = 102
					}
					return sys.ExecResult{Stdout: fmt.Sprintf(`{"return":{"pid":%d}}`, pid)}, nil
				}
				if req["execute"] == "guest-exec-status" {
					payload := linOut
					if args[1] == "secret-win" {
						payload = winOut
					}
					return sys.ExecResult{Stdout: `{"return":{"exited":true,"exitcode":0,"out-data":"` + base64.StdEncoding.EncodeToString([]byte(payload)) + `"}}`}, nil
				}
			}
			return sys.ExecResult{ExitCode: 1}, nil
		}
		return h
	}

	t.Run("interactive-yes-probes-and-sanitizes", func(t *testing.T) {
		calls := 0
		h := newRunningLabHost(&calls)
		h.TTY = true
		var out, errBuf bytes.Buffer
		rc := RunReportArgsWithStdin(context.Background(), h, "0.6.3", nil, strings.NewReader("y\n"), &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("rc=%d stderr=%s", rc, errBuf.String())
		}
		// Prompt explained what is read and what is never collected.
		promptText := errBuf.String()
		for _, want := range []string{
			"What will be read:",
			"RMSetVgpuGspPluginOffloadMode",
			"Never collected: license files",
			"[y/N]:",
		} {
			if !strings.Contains(promptText, want) {
				t.Errorf("permission prompt missing %q:\n%s", want, promptText)
			}
		}
		if calls != 2 {
			t.Fatalf("expected 2 guest-exec calls (linux + windows), got %d", calls)
		}
		body := out.String()
		for _, want := range []string{
			"=== guest health ===",
			"guest_os=windows",
			"os_build=26100.2033",
			"service_RMSetVgpuGspPluginOffloadMode=0",
			"class_0001_RMSetVgpuGspPluginOffloadMode=0",
			"HiberbootEnabled=0",
			"pci=VEN_10DE&DEV_2BB1",
			"guest_os=linux",
			"nvidia_version=580.159.03",
			"drm_display_helper=yes",
			"session_type=wayland",
			"/home/<user>/secrets",
			"<ip>",
			"<uuid>",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("report missing guest diagnostic %q:\n%s", want, body)
			}
		}
		// Zero leaks of license lines, IPs, hostnames, UUIDs, real VM names, or usernames!
		for _, forbidden := range []string{
			"LicenseServer",
			"token-secret-xyz",
			"LicenseStatus",
			"192.168.1.55",
			"10.0.0.99",
			"lab-node01",
			"11111111-2222-3333-4444-555555555555",
			"secret-win",
			"secret-lin",
			"/home/alice",
		} {
			if strings.Contains(body, forbidden) {
				t.Errorf("report leaked sensitive token %q:\n%s", forbidden, body)
			}
		}
	})

	t.Run("interactive-no-declines-without-probing", func(t *testing.T) {
		calls := 0
		h := newRunningLabHost(&calls)
		h.TTY = true
		var out, errBuf bytes.Buffer
		rc := RunReportArgsWithStdin(context.Background(), h, "0.6.3", nil, strings.NewReader("n\n"), &out, &errBuf)
		if rc != ExitOK || calls != 0 || !strings.Contains(out.String(), "skipped (declined by user)") {
			t.Fatalf("expected skip on 'n': rc=%d calls=%d out=%s", rc, calls, out.String())
		}
	})

	t.Run("interactive-enter-defaults-to-no", func(t *testing.T) {
		calls := 0
		h := newRunningLabHost(&calls)
		h.TTY = true
		var out, errBuf bytes.Buffer
		rc := RunReportArgsWithStdin(context.Background(), h, "0.6.3", nil, strings.NewReader("\n"), &out, &errBuf)
		if rc != ExitOK || calls != 0 || !strings.Contains(out.String(), "skipped (declined by user)") {
			t.Fatalf("expected default No on Enter: rc=%d calls=%d", rc, calls)
		}
	})

	t.Run("non-tty-skips-unless-probe-guests", func(t *testing.T) {
		calls := 0
		h := newRunningLabHost(&calls)
		h.TTY = false
		var out, errBuf bytes.Buffer
		rc := RunReportArgsWithStdin(context.Background(), h, "0.6.3", nil, strings.NewReader("y\n"), &out, &errBuf)
		if rc != ExitOK || calls != 0 || !strings.Contains(out.String(), "skipped (non-interactive; pass --probe-guests") {
			t.Fatalf("expected non-interactive skip: rc=%d calls=%d out=%s", rc, calls, out.String())
		}

		// With --probe-guests, non-TTY probes without prompting!
		out.Reset()
		errBuf.Reset()
		rc = RunReportArgsWithStdin(context.Background(), h, "0.6.3", []string{"--probe-guests"}, nil, &out, &errBuf)
		if rc != ExitOK || calls != 2 || !strings.Contains(out.String(), "guest_os=windows") {
			t.Fatalf("expected --probe-guests to probe non-interactively: rc=%d calls=%d", rc, calls)
		}
		if strings.Contains(errBuf.String(), "[y/N]") {
			t.Fatalf("must not prompt when --probe-guests is passed")
		}
	})

	t.Run("no-guest-probe-skips-without-prompting-on-tty", func(t *testing.T) {
		calls := 0
		h := newRunningLabHost(&calls)
		h.TTY = true
		var out, errBuf bytes.Buffer
		rc := RunReportArgsWithStdin(context.Background(), h, "0.6.3", []string{"--no-guest-probe"}, strings.NewReader("y\n"), &out, &errBuf)
		if rc != ExitOK || calls != 0 || !strings.Contains(out.String(), "skipped (--no-guest-probe)") {
			t.Fatalf("expected skip on --no-guest-probe: rc=%d calls=%d", rc, calls)
		}
		if strings.Contains(errBuf.String(), "[y/N]") {
			t.Fatalf("must not prompt when --no-guest-probe is passed")
		}
	})

	t.Run("mutually-exclusive-flags-usage-error", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		var out, errBuf bytes.Buffer
		rc := RunReportArgs(context.Background(), h, "0.6.3", []string{"--probe-guests", "--no-guest-probe"}, &out, &errBuf)
		if rc != ExitUsage {
			t.Fatalf("expected ExitUsage, got %d", rc)
		}
	})
}

func TestUninstall_RemovesOnlyManagedLibvirtHook(t *testing.T) {
	t.Run("removes-managed-main-and-dropin", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.AddFile(vm.LibvirtHookMainPath, vm.RenderLibvirtQEMUHook("/usr/local/bin"))
		h.AddFile(vm.LibvirtHookDropIn, vm.RenderLibvirtQEMUHook("/usr/local/bin"))
		var out, errBuf bytes.Buffer
		rc := RunUninstall(context.Background(), h, UninstallOptions{}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall rc=%d err=%s", rc, errBuf.String())
		}
		if _, err := h.Stat(vm.LibvirtHookMainPath); err == nil {
			t.Fatal("managed /etc/libvirt/hooks/qemu should be removed")
		}
		if _, err := h.Stat(vm.LibvirtHookDropIn); err == nil {
			t.Fatal("managed /etc/libvirt/hooks/qemu.d/geforce-sriov should be removed")
		}
	})

	t.Run("preserves-custom-user-hook", func(t *testing.T) {
		h := sys.NewFakeHost()
		custom := "#!/bin/sh\n# user custom hook\n"
		h.AddFile(vm.LibvirtHookMainPath, custom)
		var out, errBuf bytes.Buffer
		rc := RunUninstall(context.Background(), h, UninstallOptions{}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall rc=%d err=%s", rc, errBuf.String())
		}
		got, err := h.ReadFile(vm.LibvirtHookMainPath)
		if err != nil || string(got) != custom {
			t.Fatalf("custom user libvirt hook must be preserved, got %q (err=%v)", string(got), err)
		}
	})
}
