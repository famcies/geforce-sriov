// SPDX-License-Identifier: MIT

package setup

import (
	"bytes"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

func TestInstallLibvirtQEMUHook_ModesAndCustomPreserved(t *testing.T) {
	t.Run("no-etc-libvirt-noop", func(t *testing.T) {
		h := sys.NewFakeHost()
		var out bytes.Buffer
		if err := installLibvirtQEMUHook(h, "/usr/local/bin", &out); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, err := h.Stat(vm.LibvirtHookMainPath); err == nil {
			t.Fatal("must not install libvirt hook when /etc/libvirt is absent")
		}
	})

	t.Run("install-main-hook-and-idempotent-update", func(t *testing.T) {
		h := sys.NewFakeHost()
		_ = h.MkdirAll("/etc/libvirt", 0o755)
		var out bytes.Buffer
		if err := installLibvirtQEMUHook(h, "/usr/local/bin", &out); err != nil {
			t.Fatalf("install failed: %v", err)
		}
		data, err := h.ReadFile(vm.LibvirtHookMainPath)
		if err != nil {
			t.Fatalf("hook not written: %v", err)
		}
		if !strings.Contains(string(data), vm.LibvirtHookMarker) || !strings.Contains(string(data), "/usr/local/bin/geforce-sriov vm prepare-libvirt") {
			t.Fatalf("unexpected hook content:\n%s", string(data))
		}
		if h.Modes[vm.LibvirtHookMainPath] != 0o755 {
			t.Fatalf("expected 0755 mode, got %o", h.Modes[vm.LibvirtHookMainPath])
		}

		// Re-run with custom binDir updates managed hook cleanly.
		out.Reset()
		if err := installLibvirtQEMUHook(h, "/opt/bin", &out); err != nil {
			t.Fatalf("update failed: %v", err)
		}
		data2, _ := h.ReadFile(vm.LibvirtHookMainPath)
		if !strings.Contains(string(data2), "/opt/bin/geforce-sriov vm prepare-libvirt") {
			t.Fatalf("expected managed hook updated, got:\n%s", string(data2))
		}
	})

	t.Run("preserves-custom-user-hook", func(t *testing.T) {
		h := sys.NewFakeHost()
		_ = h.MkdirAll("/etc/libvirt", 0o755)
		custom := "#!/bin/sh\necho my custom hook\n"
		h.AddFile(vm.LibvirtHookMainPath, custom)
		var out bytes.Buffer
		if err := installLibvirtQEMUHook(h, "/usr/local/bin", &out); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		after, _ := h.ReadFile(vm.LibvirtHookMainPath)
		if string(after) != custom {
			t.Fatalf("custom user hook was clobbered:\n%s", string(after))
		}
		if !strings.Contains(out.String(), "was not modified") || !strings.Contains(out.String(), "vm prepare-libvirt") {
			t.Fatalf("expected clear 1-line note showing line to add, got:\n%s", out.String())
		}
	})

	t.Run("uses-qemu.d-dropin-when-present", func(t *testing.T) {
		h := sys.NewFakeHost()
		_ = h.MkdirAll("/etc/libvirt/hooks/qemu.d", 0o755)
		var out bytes.Buffer
		if err := installLibvirtQEMUHook(h, "/usr/local/bin", &out); err != nil {
			t.Fatalf("drop-in install failed: %v", err)
		}
		data, err := h.ReadFile(vm.LibvirtHookDropIn)
		if err != nil {
			t.Fatalf("drop-in hook not written: %v", err)
		}
		if !strings.Contains(string(data), vm.LibvirtHookMarker) || h.Modes[vm.LibvirtHookDropIn] != 0o755 {
			t.Fatalf("unexpected drop-in hook: mode=%o content=%s", h.Modes[vm.LibvirtHookDropIn], string(data))
		}
		if _, err := h.Stat(vm.LibvirtHookMainPath); err == nil {
			t.Fatal("must not create /etc/libvirt/hooks/qemu when qemu.d dispatcher exists")
		}
	})
}
