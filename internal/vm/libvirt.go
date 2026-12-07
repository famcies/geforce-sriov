package vm

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const (
	// LibvirtMetadataURI is the XML namespace URI for geforce-sriov custom domain metadata.
	LibvirtMetadataURI = "https://github.com/noon-at-cgn/geforce-sriov/ns/1"
	// LibvirtMetadataKey is the namespace prefix/key registered with `virsh metadata`.
	LibvirtMetadataKey = "geforce-sriov"

	// LibvirtHookMarker marks libvirt QEMU hook scripts managed by geforce-sriov so
	// setup can update them idempotently and uninstall removes only managed hooks.
	LibvirtHookMarker    = "# geforce-sriov-managed"
	LibvirtHookMainPath  = "/etc/libvirt/hooks/qemu"
	LibvirtHookDropInDir = "/etc/libvirt/hooks/qemu.d"
	LibvirtHookDropIn    = "/etc/libvirt/hooks/qemu.d/geforce-sriov"
)

// RenderLibvirtQEMUHook renders the managed libvirt QEMU prepare hook script.
func RenderLibvirtQEMUHook(binDir string) string {
	binPath := filepath.Join(binDir, "geforce-sriov")
	if strings.TrimSpace(binDir) == "" {
		binPath = "/usr/local/bin/geforce-sriov"
	}
	return fmt.Sprintf(`#!/bin/sh
%s
# Prepare NVIDIA vGPU SR-IOV VFs (current_vgpu_type, power/control, vgpu_params)
# from domain <geforce-sriov:vgpu> metadata before QEMU starts.
set -eu
if [ "${2:-}" = "prepare" ] && [ "${3:-}" = "begin" ]; then
    exec %s vm prepare-libvirt "$1"
fi
exit 0
`, LibvirtHookMarker, binPath)
}

// LibvirtVGPUMetadata describes one persisted VF -> vGPU type entry in a libvirt
// domain's <metadata> block.
type LibvirtVGPUMetadata struct {
	VF   devices.BDF
	Type int
}

// LibvirtBackend manages libvirt/KVM domains using `virsh` and Go stdlib `encoding/xml`.
type LibvirtBackend struct {
	h sys.Host
}

var _ Backend = (*LibvirtBackend)(nil)

// NewLibvirtBackend creates a libvirt hypervisor backend.
func NewLibvirtBackend(h sys.Host) *LibvirtBackend {
	return &LibvirtBackend{h: h}
}

func (b *LibvirtBackend) Name() string         { return "libvirt" }
func (b *LibvirtBackend) Kind() HypervisorKind { return HypervisorLibvirt }

// ListVMs enumerates domains via `virsh list --all` (with `/etc/libvirt/qemu/*.xml` fallback).
func (b *LibvirtBackend) ListVMs(ctx context.Context) ([]VMInfo, error) {
	nameSet := make(map[string]bool)
	runningByName := make(map[string]bool)

	if res, err := b.h.Run(ctx, "virsh", "list", "--all"); err == nil && res.ExitCode == 0 {
		for _, row := range parseVirshList(res.Stdout) {
			nameSet[row.name] = true
			runningByName[row.name] = row.running
		}
	}

	xmlDir := b.h.RootPath("etc", "libvirt", "qemu")
	if entries, err := b.h.ReadDir(xmlDir); err == nil {
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".xml") {
				nameSet[strings.TrimSuffix(e.Name(), ".xml")] = true
			}
		}
	}

	names := make([]string, 0, len(nameSet))
	for n := range nameSet {
		names = append(names, n)
	}
	sort.Strings(names)

	out := make([]VMInfo, 0, len(names))
	for _, name := range names {
		raw, err := b.dumpXML(ctx, name)
		if err != nil {
			out = append(out, VMInfo{
				ID:         name,
				Name:       name,
				Hypervisor: HypervisorLibvirt,
				Running:    runningByName[name],
			})
			continue
		}
		detail, err := ParseLibvirtDomainXMLWithHost(b.h, name, raw)
		if err != nil {
			out = append(out, VMInfo{
				ID:         name,
				Name:       name,
				Hypervisor: HypervisorLibvirt,
				Running:    runningByName[name],
			})
			continue
		}
		if r, ok := runningByName[name]; ok {
			detail.Running = r
		} else {
			detail.Running = b.isDomainRunning(ctx, name)
		}
		out = append(out, detail.VMInfo)
	}
	return out, nil
}

// GetVM fetches and parses a libvirt domain's XML definition and live state.
func (b *LibvirtBackend) GetVM(ctx context.Context, name string) (*VMDetail, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, &ErrVMNotFound{Ref: name}
	}
	raw, err := b.dumpXML(ctx, name)
	if err != nil {
		return nil, &ErrVMNotFound{Ref: name}
	}
	detail, err := ParseLibvirtDomainXMLWithHost(b.h, name, raw)
	if err != nil {
		return nil, fmt.Errorf("parse libvirt XML for domain '%s': %w", name, err)
	}
	detail.Running = b.isDomainRunning(ctx, name)
	return detail, nil
}

// AttachVF attaches a vGPU VF to a libvirt domain as an unmanaged PCI hostdev
// (`<hostdev mode='subsystem' type='pci' managed='no'>`), saving an XML backup first.
func (b *LibvirtBackend) AttachVF(ctx context.Context, name string, opts AttachOpts) (*AttachResult, error) {
	detail, err := b.GetVM(ctx, name)
	if err != nil {
		return nil, err
	}
	if detail.Running {
		return nil, fmt.Errorf("domain '%s' is running; shut it down first", detail.ID)
	}

	var result AttachResult
	result.VF = opts.VF
	result.VGPU = opts.VGPU
	result.Slot = libvirtHostdevAlias(opts.VF)

	// Check whether this VF is already attached.
	var existing *Attachment
	for i := range detail.HostPCIs {
		if detail.HostPCIs[i].VF == opts.VF {
			existing = &detail.HostPCIs[i]
			break
		}
	}

	existingMeta := ParseLibvirtMetadataVGPUs(detail.RawConfig)
	metaByVF := make(map[devices.BDF]int, len(existingMeta))
	for _, entry := range existingMeta {
		metaByVF[entry.VF] = entry.Type
	}

	needPCI := existing == nil || existing.IsManaged()
	needMeta := opts.VGPU > 0 && metaByVF[opts.VF] != opts.VGPU
	needLocaltime := detail.IsWindows && opts.SetLocaltime && (detail.Localtime == nil || !*detail.Localtime)
	needISO := opts.ISOPath != "" && !(detail.ISOAttached && detail.ISOPath == opts.ISOPath)

	// Set VF sysfs vGPU type if requested and sysfs path is present; roll back on error.
	prevType := ReadVFCurrentType(b.h, opts.VF)
	typedHere := false
	if opts.VGPU > 0 && prevType != opts.VGPU {
		if _, statErr := b.h.Stat(b.h.SysfsPath("bus", "pci", "devices", opts.VF.String(), "nvidia", "current_vgpu_type")); statErr == nil {
			if err := WriteVFCurrentType(b.h, opts.VF, opts.VGPU); err != nil {
				return nil, fmt.Errorf("set vGPU type %d on VF %s: %w", opts.VGPU, opts.VF, err)
			}
			_ = WriteVFPowerOn(b.h, opts.VF)
			typedHere = true
		}
	}
	rollbackVF := func() {
		if typedHere {
			_ = WriteVFCurrentType(b.h, opts.VF, prevType)
		}
	}

	// Already attached with managed='no' and matching metadata/localtime/ISO: idempotent no-op.
	if !needPCI && !needMeta && !needLocaltime && !needISO {
		if detail.IsWindows && (detail.Localtime == nil || !*detail.Localtime) {
			result.Warnings = append(result.Warnings, fmt.Sprintf(
				"hint: Windows domain '%s' should use <clock offset='localtime'/> (pass --localtime or run 'virsh edit %s') to avoid guest clock windback",
				detail.ID, detail.ID,
			))
		}
		result.Changed = false
		return &result, nil
	}

	// Save XML backup before editing domain.
	backupPath, err := SaveVMBackup(b.h, "libvirt", detail.ID, "xml", []byte(detail.RawConfig))
	if err != nil {
		rollbackVF()
		return nil, err
	}
	result.BackupPath = backupPath
	result.RestoreCmd = RestoreCommand(HypervisorLibvirt, detail.ID, backupPath)

	localtimeApplied := false
	if needPCI {
		if existing != nil && existing.IsManaged() {
			// Rewrite managed='yes' -> managed='no' via stdlib XML token rewriting + `virsh define`.
			updatedXML, err := rewriteHostdevManagedNo(detail.RawConfig, opts.VF)
			if err != nil {
				rollbackVF()
				return nil, fmt.Errorf("rewrite managed='no' in domain '%s' XML: %w", detail.ID, err)
			}
			if needLocaltime {
				if ltXML, ltErr := rewriteClockLocaltime(updatedXML); ltErr == nil {
					updatedXML = ltXML
					localtimeApplied = true
				}
			}
			if err := b.virshDefine(ctx, detail.ID, updatedXML); err != nil {
				rollbackVF()
				return nil, fmt.Errorf("%w (backup kept at %s)", err, backupPath)
			}
			result.Updated = true
		} else {
			hostdevXML := FormatLibvirtHostdevXML(opts.VF)
			tmpPath := b.h.RootPath("var", "lib", "geforce-sriov", "vm-backups", ".attach-"+sanitizeBackupName(detail.ID)+".xml")
			if err := b.h.AtomicWriteFile(tmpPath, []byte(hostdevXML), 0o600); err != nil {
				rollbackVF()
				return nil, fmt.Errorf("write temporary hostdev XML: %w", err)
			}
			defer func() { _ = b.h.Remove(tmpPath) }()

			res, err := b.h.Run(ctx, "virsh", "attach-device", detail.ID, tmpPath, "--config")
			if err != nil || res.ExitCode != 0 {
				rollbackVF()
				return nil, fmt.Errorf("virsh attach-device %s failed (exit %d): %s (backup kept at %s)",
					detail.ID, res.ExitCode, strings.TrimSpace(res.Stderr), backupPath)
			}
		}
	}

	if needLocaltime && !localtimeApplied {
		latestXML, dumpErr := b.dumpXML(ctx, detail.ID)
		if dumpErr != nil {
			latestXML = detail.RawConfig
		}
		ltXML, ltErr := rewriteClockLocaltime(latestXML)
		if ltErr != nil {
			rollbackVF()
			return nil, fmt.Errorf("update <clock offset='localtime'/> in domain '%s': %w (backup kept at %s)", detail.ID, ltErr, backupPath)
		}
		if err := b.virshDefine(ctx, detail.ID, ltXML); err != nil {
			rollbackVF()
			return nil, fmt.Errorf("%w (backup kept at %s)", err, backupPath)
		}
		localtimeApplied = true
	}

	if needMeta {
		metaByVF[opts.VF] = opts.VGPU
		if err := b.setVGPUMetadata(ctx, detail.ID, metadataMapToSortedSlice(metaByVF)); err != nil {
			rollbackVF()
			return nil, fmt.Errorf("persist vGPU metadata on domain '%s': %w (backup kept at %s)", detail.ID, err, backupPath)
		}
		if existing != nil && !needPCI {
			result.Updated = true
		}
	}

	if needISO {
		if _, isoErr := b.AttachISO(ctx, detail.ID, opts.ISOPath); isoErr != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("WARNING: guest-tools ISO not attached: %v", isoErr))
		}
	}

	if detail.IsWindows && !localtimeApplied && (detail.Localtime == nil || !*detail.Localtime) {
		result.Warnings = append(result.Warnings, fmt.Sprintf(
			"hint: Windows domain '%s' should use <clock offset='localtime'/> (pass --localtime or run 'virsh edit %s') to avoid guest clock windback",
			detail.ID, detail.ID,
		))
	}

	result.Changed = true
	return &result, nil
}

// DetachVF removes matching PCI/mdev hostdev entries from a libvirt domain via `virsh detach-device --config`,
// updates persisted `<geforce-sriov:vgpu>` metadata, and optionally ejects the guest-tools ISO.
func (b *LibvirtBackend) DetachVF(ctx context.Context, name string, opts DetachOpts) (*DetachResult, error) {
	detail, err := b.GetVM(ctx, name)
	if err != nil {
		return nil, err
	}
	if detail.Running {
		return nil, fmt.Errorf("domain '%s' is running; shut it down first", detail.ID)
	}

	var toRemove []Attachment
	remaining := 0
	for _, a := range detail.HostPCIs {
		matches := false
		if opts.VF != nil {
			matches = a.VF == *opts.VF
		} else if len(opts.OwnedVFs) > 0 {
			matches = opts.OwnedVFs[a.VF]
		} else {
			matches = true
		}
		if matches {
			toRemove = append(toRemove, a)
		} else if len(opts.OwnedVFs) == 0 || opts.OwnedVFs[a.VF] {
			remaining++
		}
	}

	var result DetachResult
	if len(toRemove) == 0 {
		return &result, nil
	}

	backupPath, err := SaveVMBackup(b.h, "libvirt", detail.ID, "xml", []byte(detail.RawConfig))
	if err != nil {
		return nil, err
	}
	result.BackupPath = backupPath
	result.RestoreCmd = RestoreCommand(HypervisorLibvirt, detail.ID, backupPath)

	for i, a := range toRemove {
		var snippet string
		if a.ViaMdev && a.MdevUUID != "" {
			snippet = formatLibvirtMdevHostdevXML(a.MdevUUID)
		} else {
			snippet = formatLibvirtHostdevForManaged(a.VF, a.IsManaged())
		}
		tmpPath := b.h.RootPath("var", "lib", "geforce-sriov", "vm-backups", fmt.Sprintf(".detach-%s-%d.xml", sanitizeBackupName(detail.ID), i))
		if err := b.h.AtomicWriteFile(tmpPath, []byte(snippet), 0o600); err != nil {
			return nil, fmt.Errorf("write temporary hostdev XML: %w", err)
		}
		res, runErr := b.h.Run(ctx, "virsh", "detach-device", detail.ID, tmpPath, "--config")
		_ = b.h.Remove(tmpPath)
		if runErr != nil || res.ExitCode != 0 {
			return nil, fmt.Errorf("virsh detach-device %s for VF %s failed (exit %d): %s (backup kept at %s)",
				detail.ID, a.VF, res.ExitCode, strings.TrimSpace(res.Stderr), backupPath)
		}
		result.Removed = append(result.Removed, a)
	}

	// Remove detached VFs from persisted <geforce-sriov:vgpu> domain metadata.
	existingMeta := ParseLibvirtMetadataVGPUs(detail.RawConfig)
	if len(existingMeta) > 0 {
		metaByVF := make(map[devices.BDF]int, len(existingMeta))
		for _, entry := range existingMeta {
			metaByVF[entry.VF] = entry.Type
		}
		metaChanged := false
		for _, rem := range result.Removed {
			if _, ok := metaByVF[rem.VF]; ok {
				delete(metaByVF, rem.VF)
				metaChanged = true
			}
		}
		if metaChanged {
			if err := b.setVGPUMetadata(ctx, detail.ID, metadataMapToSortedSlice(metaByVF)); err != nil {
				result.Warnings = append(result.Warnings, fmt.Sprintf("WARNING: could not update vGPU metadata on domain '%s': %v", detail.ID, err))
			}
		}
	}

	// Honor opts.EjectISO when detaching the last vGPU VF.
	if opts.EjectISO && remaining == 0 {
		for _, d := range detail.Drives {
			if !d.HoldsGuestTools {
				continue
			}
			ejRes, ejErr := b.h.Run(ctx, "virsh", "change-media", detail.ID, d.Slot, "--eject", "--config")
			if ejErr != nil || ejRes.ExitCode != 0 {
				result.Warnings = append(result.Warnings, fmt.Sprintf(
					"WARNING: could not eject guest-tools ISO from %s on domain '%s': %s",
					d.Slot, detail.ID, strings.TrimSpace(ejRes.Stderr),
				))
			}
		}
	}

	result.Changed = true
	return &result, nil
}

// AttachISO attaches the guest-tools ISO to a libvirt domain using `virsh change-media`
// (`--insert` for an empty CD drive, `--update` for a CD drive that already holds media)
// or `virsh attach-disk --type cdrom --mode readonly --targetbus <sata|ide> --config`.
func (b *LibvirtBackend) AttachISO(ctx context.Context, name string, isoPath string) (*ISOResult, error) {
	detail, err := b.GetVM(ctx, name)
	if err != nil {
		return nil, err
	}

	// Check if already attached, or if an existing guest-tools or empty CD-ROM drive can be reused.
	var reuseCD *DriveSlot
	usedTargets := make(map[string]bool)
	for i := range detail.Drives {
		d := &detail.Drives[i]
		usedTargets[d.Slot] = true
		if d.HoldsGuestTools && d.Value == isoPath {
			return &ISOResult{Slot: d.Slot, ISOPath: isoPath, Changed: false}, nil
		}
		if d.HoldsGuestTools {
			reuseCD = d
		} else if d.IsEmpty && reuseCD == nil {
			reuseCD = d
		}
	}

	backupPath, err := SaveVMBackup(b.h, "libvirt", detail.ID, "xml", []byte(detail.RawConfig))
	if err != nil {
		return nil, err
	}
	res := &ISOResult{
		ISOPath:    isoPath,
		BackupPath: backupPath,
		RestoreCmd: RestoreCommand(HypervisorLibvirt, detail.ID, backupPath),
	}

	if reuseCD != nil {
		res.Slot = reuseCD.Slot
		modeFlag := "--update"
		if reuseCD.IsEmpty {
			modeFlag = "--insert"
		}
		runRes, err := b.h.Run(ctx, "virsh", "change-media", detail.ID, reuseCD.Slot, isoPath, modeFlag, "--config")
		if err != nil || runRes.ExitCode != 0 {
			return nil, fmt.Errorf("virsh change-media %s %s %s failed (exit %d): %s",
				detail.ID, reuseCD.Slot, modeFlag, runRes.ExitCode, strings.TrimSpace(runRes.Stderr))
		}
		res.Changed = true
		return res, nil
	}

	target, bus, err := pickFreeLibvirtCDTargetForMachine(detail.Machine, usedTargets)
	if err != nil {
		return nil, fmt.Errorf("domain '%s': %w", detail.ID, err)
	}
	res.Slot = target
	res.AddedDrive = true
	runRes, err := b.h.Run(ctx, "virsh", "attach-disk", detail.ID, isoPath, target, "--type", "cdrom", "--mode", "readonly", "--targetbus", bus, "--config")
	if err != nil || runRes.ExitCode != 0 {
		return nil, fmt.Errorf("virsh attach-disk %s failed (exit %d): %s",
			detail.ID, runRes.ExitCode, strings.TrimSpace(runRes.Stderr))
	}
	res.Changed = true
	return res, nil
}

// DetachISO ejects the guest-tools ISO from a libvirt domain via `virsh change-media --eject --config`.
func (b *LibvirtBackend) DetachISO(ctx context.Context, name string) (*ISOResult, error) {
	detail, err := b.GetVM(ctx, name)
	if err != nil {
		return nil, err
	}
	var slots []string
	for _, d := range detail.Drives {
		if d.HoldsGuestTools {
			slots = append(slots, d.Slot)
		}
	}
	result := &ISOResult{}
	if len(slots) == 0 {
		return result, nil
	}
	result.Slot = strings.Join(slots, ",")

	backupPath, err := SaveVMBackup(b.h, "libvirt", detail.ID, "xml", []byte(detail.RawConfig))
	if err != nil {
		return nil, err
	}
	result.BackupPath = backupPath
	result.RestoreCmd = RestoreCommand(HypervisorLibvirt, detail.ID, backupPath)

	for _, slot := range slots {
		runRes, err := b.h.Run(ctx, "virsh", "change-media", detail.ID, slot, "--eject", "--config")
		if err != nil || runRes.ExitCode != 0 {
			return nil, fmt.Errorf("virsh change-media %s %s --eject failed (exit %d): %s",
				detail.ID, slot, runRes.ExitCode, strings.TrimSpace(runRes.Stderr))
		}
	}
	result.Changed = true
	return result, nil
}

// PrintAttachSnippet renders the host sysfs command and libvirt `<hostdev>` XML snippet.
func (b *LibvirtBackend) PrintAttachSnippet(vm *VMInfo, vf devices.BDF, vgpuType int, isoPath string) string {
	dom := "<DOMAIN>"
	if vm != nil && vm.ID != "" {
		dom = vm.ID
	}
	var sb strings.Builder
	sb.WriteString("# Libvirt vGPU attachment snippet\n")
	if vgpuType > 0 {
		fmt.Fprintf(&sb, "# 1. Assign vGPU type %d on the host:\n", vgpuType)
		fmt.Fprintf(&sb, "echo %d | sudo tee /sys/bus/pci/devices/%s/nvidia/current_vgpu_type\n", vgpuType, vf)
	} else {
		fmt.Fprintf(&sb, "# 1. Assign a vGPU type on the host:\n")
		fmt.Fprintf(&sb, "echo <TYPE_ID> | sudo tee /sys/bus/pci/devices/%s/nvidia/current_vgpu_type\n", vf)
	}
	fmt.Fprintf(&sb, "echo on | sudo tee /sys/bus/pci/devices/%s/power/control\n\n", vf)
	fmt.Fprintf(&sb, "# 2. Attach hostdev XML to domain %s (virsh attach-device %s hostdev.xml --config):\n", dom, dom)
	sb.WriteString(FormatLibvirtHostdevXML(vf))
	if isoPath != "" {
		target, bus := "sdd", "sata"
		if vm != nil && vm.Machine != "" && !IsQ35Machine(vm.Machine) {
			target, bus = "hdc", "ide"
		}
		fmt.Fprintf(&sb, "\n# 3. Attach guest-tools ISO:\nvirsh attach-disk %s %s %s --type cdrom --mode readonly --targetbus %s --config\n", dom, isoPath, target, bus)
	}
	if (vm == nil || !vm.HasOVMFMMIO64) && (ReadVFBAR1Size(b.h, vf) >= ovmfMMIO64ThresholdBytes || vmHasMultipleVFsAfter(vm, vf)) {
		sb.WriteByte('\n')
		sb.WriteString(FormatOVMFMMIO64Snippet(HypervisorLibvirt, vm))
	}
	return sb.String()
}

// PrintISOSnippet renders libvirt commands to mount the guest-tools ISO.
func (b *LibvirtBackend) PrintISOSnippet(vm *VMInfo, isoPath string) string {
	dom := "<DOMAIN>"
	target, bus := "sdd", "sata"
	if vm != nil {
		if vm.ID != "" {
			dom = vm.ID
		}
		if vm.Machine != "" && !IsQ35Machine(vm.Machine) {
			target, bus = "hdc", "ide"
		}
	}
	return fmt.Sprintf(
		"# Attach guest-tools ISO to libvirt domain %s:\nvirsh attach-disk %s %s %s --type cdrom --mode readonly --targetbus %s --config\n",
		dom, dom, isoPath, target, bus,
	)
}

func (b *LibvirtBackend) dumpXML(ctx context.Context, name string) (string, error) {
	if res, err := b.h.Run(ctx, "virsh", "dumpxml", name); err == nil && res.ExitCode == 0 && strings.TrimSpace(res.Stdout) != "" {
		return res.Stdout, nil
	}
	xmlPath := b.h.RootPath("etc", "libvirt", "qemu", name+".xml")
	data, err := b.h.ReadFile(xmlPath)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (b *LibvirtBackend) isDomainRunning(ctx context.Context, name string) bool {
	if res, err := b.h.Run(ctx, "virsh", "domstate", name); err == nil && res.ExitCode == 0 {
		return strings.EqualFold(strings.TrimSpace(res.Stdout), "running")
	}
	pidRaw, err := sys.ReadTrimmed(b.h, b.h.RootPath("run", "libvirt", "qemu", name+".pid"))
	if err != nil || !isAllDigits(pidRaw) {
		return false
	}
	cmd, err := b.h.ReadFile(b.h.ProcPath(pidRaw, "cmdline"))
	if err != nil {
		return false
	}
	want := "guest=" + name
	for _, arg := range splitNulArgs(cmd) {
		if strings.HasPrefix(arg, want) {
			return true
		}
	}
	return false
}

func (b *LibvirtBackend) virshDefine(ctx context.Context, name, xmlText string) error {
	tmpPath := b.h.RootPath("var", "lib", "geforce-sriov", "vm-backups", ".define-"+sanitizeBackupName(name)+".xml")
	if err := b.h.AtomicWriteFile(tmpPath, []byte(xmlText), 0o600); err != nil {
		return fmt.Errorf("write temporary domain XML: %w", err)
	}
	defer func() { _ = b.h.Remove(tmpPath) }()
	res, err := b.h.Run(ctx, "virsh", "define", tmpPath)
	if err != nil || res.ExitCode != 0 {
		return fmt.Errorf("virsh define %s failed (exit %d): %s", name, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func (b *LibvirtBackend) setVGPUMetadata(ctx context.Context, name string, entries []LibvirtVGPUMetadata) error {
	if len(entries) == 0 {
		res, err := b.h.Run(ctx, "virsh", "metadata", name, "--uri", LibvirtMetadataURI, "--key", LibvirtMetadataKey, "--remove", "--config")
		if err != nil || res.ExitCode != 0 {
			// Ignore "metadata not found" when removing already-absent metadata.
			stderr := strings.ToLower(res.Stderr)
			if strings.Contains(stderr, "not found") || strings.Contains(stderr, "not part of") {
				return nil
			}
			return fmt.Errorf("virsh metadata --remove %s failed (exit %d): %s", name, res.ExitCode, strings.TrimSpace(res.Stderr))
		}
		return nil
	}
	payload := FormatLibvirtVGPUMetadataXML(entries)
	res, err := b.h.Run(ctx, "virsh", "metadata", name, "--uri", LibvirtMetadataURI, "--key", LibvirtMetadataKey, "--set", payload, "--config")
	if err != nil || res.ExitCode != 0 {
		return fmt.Errorf("virsh metadata --set %s failed (exit %d): %s", name, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

type virshListRow struct {
	name    string
	running bool
}

func parseVirshList(out string) []virshListRow {
	var rows []virshListRow
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "Id ") || strings.HasPrefix(line, "---") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		name := fields[1]
		state := strings.ToLower(strings.Join(fields[2:], " "))
		rows = append(rows, virshListRow{
			name:    name,
			running: state == "running",
		})
	}
	return rows
}

// FormatLibvirtHostdevXML emits canonical unmanaged PCI hostdev XML for vf.
func FormatLibvirtHostdevXML(vf devices.BDF) string {
	return formatLibvirtHostdevForManaged(vf, false)
}

func formatLibvirtHostdevForManaged(vf devices.BDF, managed bool) string {
	managedVal := "no"
	if managed {
		managedVal = "yes"
	}
	return fmt.Sprintf(
		"<hostdev mode='subsystem' type='pci' managed='%s'>\n"+
			"  <source>\n"+
			"    <address domain='0x%04x' bus='0x%02x' slot='0x%02x' function='0x%x'/>\n"+
			"  </source>\n"+
			"</hostdev>\n",
		managedVal, vf.Domain, vf.Bus, vf.Slot, vf.Func,
	)
}

func formatLibvirtMdevHostdevXML(uuid string) string {
	return fmt.Sprintf(
		"<hostdev mode='subsystem' type='mdev' model='vfio-pci'>\n"+
			"  <source>\n"+
			"    <address uuid='%s'/>\n"+
			"  </source>\n"+
			"</hostdev>\n",
		uuid,
	)
}

// FormatLibvirtVGPUMetadataXML formats one or more VF->type entries for
// `virsh metadata --uri <LibvirtMetadataURI> --key geforce-sriov --set <xml>`.
func FormatLibvirtVGPUMetadataXML(entries []LibvirtVGPUMetadata) string {
	if len(entries) == 0 {
		return ""
	}
	sorted := append([]LibvirtVGPUMetadata(nil), entries...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].VF.Compare(sorted[j].VF) < 0 })
	if len(sorted) == 1 {
		return fmt.Sprintf(`<vgpu vf="%s" type="%d"/>`, sorted[0].VF.String(), sorted[0].Type)
	}
	var sb strings.Builder
	sb.WriteString("<vgpus>")
	for _, e := range sorted {
		fmt.Fprintf(&sb, `<vgpu vf="%s" type="%d"/>`, e.VF.String(), e.Type)
	}
	sb.WriteString("</vgpus>")
	return sb.String()
}

func metadataMapToSortedSlice(m map[devices.BDF]int) []LibvirtVGPUMetadata {
	out := make([]LibvirtVGPUMetadata, 0, len(m))
	for vf, t := range m {
		if t > 0 {
			out = append(out, LibvirtVGPUMetadata{VF: vf, Type: t})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].VF.Compare(out[j].VF) < 0 })
	return out
}

// ParseLibvirtMetadataVGPUs extracts all `<geforce-sriov:vgpu vf="..." type="..."/>`
// entries from a libvirt domain XML document (supporting single `<vgpu/>` or
// multi-VF `<vgpus><vgpu/>...</vgpus>` forms).
func ParseLibvirtMetadataVGPUs(raw string) []LibvirtVGPUMetadata {
	dec := xml.NewDecoder(strings.NewReader(raw))
	inMetadata := false
	metaDepth := 0
	byVF := make(map[devices.BDF]int)
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if !inMetadata {
				if t.Name.Local == "metadata" {
					inMetadata = true
					metaDepth = 1
				}
				continue
			}
			metaDepth++
			if t.Name.Local == "vgpu" && (t.Name.Space == LibvirtMetadataURI || t.Name.Space == "") {
				var vfStr, typeStr string
				for _, a := range t.Attr {
					switch a.Name.Local {
					case "vf":
						vfStr = strings.TrimSpace(a.Value)
					case "type":
						typeStr = strings.TrimSpace(a.Value)
					}
				}
				if vfStr != "" && typeStr != "" {
					if bdf, err := devices.ParseBDF(vfStr); err == nil {
						if tid, err := strconv.Atoi(typeStr); err == nil && tid > 0 {
							byVF[bdf] = tid
						}
					}
				}
			}
		case xml.EndElement:
			if inMetadata {
				metaDepth--
				if metaDepth <= 0 {
					inMetadata = false
				}
			}
		}
	}
	return metadataMapToSortedSlice(byVF)
}

func libvirtHostdevAlias(vf devices.BDF) string {
	return fmt.Sprintf("ua-gs-%04x-%02x-%02x-%x", vf.Domain, vf.Bus, vf.Slot, vf.Func)
}

// --- stdlib encoding/xml domain parser ---

type libvirtDomainXML struct {
	XMLName  xml.Name `xml:"domain"`
	Name     string   `xml:"name"`
	Metadata struct {
		Raw string `xml:",innerxml"`
	} `xml:"metadata"`
	OS struct {
		Firmware string `xml:"firmware,attr"`
		Type     struct {
			Machine string `xml:"machine,attr"`
		} `xml:"type"`
		Loader string `xml:"loader"`
	} `xml:"os"`
	Features struct {
		HyperV *struct{} `xml:"hyperv"`
		KVM    struct {
			Hidden struct {
				State string `xml:"state,attr"`
			} `xml:"hidden"`
		} `xml:"kvm"`
	} `xml:"features"`
	Sysinfo []struct {
		Type    string `xml:"type,attr"`
		Entries []struct {
			Name  string `xml:"name,attr"`
			Value string `xml:",chardata"`
		} `xml:"entry"`
	} `xml:"sysinfo"`
	Clock struct {
		Offset string `xml:"offset,attr"`
	} `xml:"clock"`
	Devices struct {
		Hostdevs []libvirtHostdevXML `xml:"hostdev"`
		Disks    []libvirtDiskXML    `xml:"disk"`
		Videos   []libvirtVideoXML   `xml:"video"`
		Shmems   []libvirtShmemXML   `xml:"shmem"`
		Channels []libvirtChannelXML `xml:"channel"`
	} `xml:"devices"`
	Commandline struct {
		Args []struct {
			Value string `xml:"value,attr"`
		} `xml:"arg"`
	} `xml:"commandline"`
}

type libvirtHostdevXML struct {
	Mode    string `xml:"mode,attr"`
	Type    string `xml:"type,attr"`
	Managed string `xml:"managed,attr"`
	Source  struct {
		Address struct {
			Domain   string `xml:"domain,attr"`
			Bus      string `xml:"bus,attr"`
			Slot     string `xml:"slot,attr"`
			Function string `xml:"function,attr"`
			UUID     string `xml:"uuid,attr"`
		} `xml:"address"`
	} `xml:"source"`
	Alias struct {
		Name string `xml:"name,attr"`
	} `xml:"alias"`
}

type libvirtDiskXML struct {
	Type   string `xml:"type,attr"`
	Device string `xml:"device,attr"`
	Source struct {
		File string `xml:"file,attr"`
	} `xml:"source"`
	Target struct {
		Dev string `xml:"dev,attr"`
		Bus string `xml:"bus,attr"`
	} `xml:"target"`
}

type libvirtVideoXML struct {
	Model struct {
		Type string `xml:"type,attr"`
	} `xml:"model"`
}

type libvirtShmemXML struct {
	Name string `xml:"name,attr"`
	Size struct {
		Unit  string `xml:"unit,attr"`
		Value string `xml:",chardata"`
	} `xml:"size"`
}

type libvirtChannelXML struct {
	Type   string `xml:"type,attr"`
	Target struct {
		Type string `xml:"type,attr"`
		Name string `xml:"name,attr"`
	} `xml:"target"`
}

// ParseLibvirtDomainXML parses a libvirt domain XML document using Go's stdlib `encoding/xml`.
func ParseLibvirtDomainXML(fallbackName, raw string) (*VMDetail, error) {
	return ParseLibvirtDomainXMLWithHost(nil, fallbackName, raw)
}

// ParseLibvirtDomainXMLWithHost parses a libvirt domain XML document and, when h is non-nil,
// resolves `<hostdev type='mdev'>` UUIDs via `/sys/bus/mdev/devices/<uuid>`.
func ParseLibvirtDomainXMLWithHost(h sys.Host, fallbackName, raw string) (*VMDetail, error) {
	var dom libvirtDomainXML
	if err := xml.Unmarshal([]byte(raw), &dom); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(dom.Name)
	if name == "" {
		name = fallbackName
	}
	bios := strings.TrimSpace(dom.OS.Loader)
	if bios == "" && strings.EqualFold(strings.TrimSpace(dom.OS.Firmware), "efi") {
		bios = "ovmf"
	}
	d := &VMDetail{
		VMInfo: VMInfo{
			ID:         name,
			Name:       name,
			Hypervisor: HypervisorLibvirt,
			Machine:    dom.OS.Type.Machine,
			BIOS:       bios,
		},
		RawConfig: raw,
	}
	if strings.Contains(strings.ToLower(dom.Metadata.Raw), "microsoft.com/win") ||
		strings.Contains(strings.ToLower(dom.Metadata.Raw), "windows") {
		d.IsWindows = true
		d.OSType = "windows"
	}
	if dom.Features.HyperV != nil {
		d.HasHyperV = true
		d.IsWindows = true
		if d.OSType == "" {
			d.OSType = "windows"
		}
	}
	if strings.EqualFold(strings.TrimSpace(dom.Features.KVM.Hidden.State), "on") {
		d.KVMHidden = true
	}
	if dom.Clock.Offset != "" {
		lt := strings.EqualFold(dom.Clock.Offset, "localtime")
		d.Localtime = &lt
	}
	for _, qa := range dom.Commandline.Args {
		if strings.Contains(qa.Value, "X-PciMmio64Mb") {
			d.HasOVMFMMIO64 = true
			break
		}
	}
	if !d.HasOVMFMMIO64 {
		for _, si := range dom.Sysinfo {
			if !strings.EqualFold(strings.TrimSpace(si.Type), "fwcfg") {
				continue
			}
			for _, e := range si.Entries {
				if strings.Contains(e.Name, "X-PciMmio64Mb") {
					d.HasOVMFMMIO64 = true
					break
				}
			}
			if d.HasOVMFMMIO64 {
				break
			}
		}
	}

	// Parse persisted <geforce-sriov:vgpu vf="..." type="..."/> metadata entries.
	metaTypes := make(map[devices.BDF]int)
	for _, entry := range ParseLibvirtMetadataVGPUs(raw) {
		metaTypes[entry.VF] = entry.Type
	}

	for i, hd := range dom.Devices.Hostdevs {
		slot := hd.Alias.Name
		if slot == "" {
			slot = fmt.Sprintf("hostdev%d", i)
		}
		switch strings.ToLower(strings.TrimSpace(hd.Type)) {
		case "pci":
			bdf, ok := parseLibvirtPCIAddr(hd.Source.Address.Domain, hd.Source.Address.Bus, hd.Source.Address.Slot, hd.Source.Address.Function)
			if !ok {
				continue
			}
			managed := strings.EqualFold(hd.Managed, "yes")
			d.HostPCIs = append(d.HostPCIs, Attachment{
				Slot:          slot,
				VF:            bdf,
				PCIe:          true,
				Managed:       &managed,
				PersistedType: metaTypes[bdf],
			})
		case "mdev":
			uuid := strings.TrimSpace(hd.Source.Address.UUID)
			if uuid == "" {
				continue
			}
			att := Attachment{
				Slot:     slot,
				PCIe:     true,
				ViaMdev:  true,
				MdevUUID: uuid,
			}
			if h != nil {
				vf, mdevType := resolveLibvirtMdevSysfs(h, uuid)
				att.VF = vf
				att.MdevType = mdevType
				att.PersistedType = mdevType
			}
			if att.PersistedType == 0 && att.VF != (devices.BDF{}) {
				att.PersistedType = metaTypes[att.VF]
			}
			d.HostPCIs = append(d.HostPCIs, att)
		}
	}

	for _, vid := range dom.Devices.Videos {
		m := strings.ToLower(strings.TrimSpace(vid.Model.Type))
		if m == "" {
			continue
		}
		if d.VideoModel == "" || d.VideoModel == "none" {
			d.VideoModel = m
		}
	}

	for _, sh := range dom.Devices.Shmems {
		formatted := formatLibvirtShmem(sh)
		if formatted != "" {
			d.Shmem = formatted
			break
		}
	}

	for _, ch := range dom.Devices.Channels {
		if strings.TrimSpace(ch.Target.Name) == "org.qemu.guest_agent.0" {
			d.HasQGA = true
			break
		}
	}

	for _, disk := range dom.Devices.Disks {
		isCD := strings.EqualFold(disk.Device, "cdrom")
		src := strings.TrimSpace(disk.Source.File)
		ds := DriveSlot{
			Slot:            disk.Target.Dev,
			Value:           src,
			Bus:             disk.Target.Bus,
			IsCDROM:         isCD,
			IsEmpty:         isCD && src == "",
			HoldsGuestTools: isCD && IsGuestToolsISO(src),
		}
		d.Drives = append(d.Drives, ds)
		if ds.HoldsGuestTools {
			d.ISOAttached = true
			d.ISOSlot = ds.Slot
			d.ISOPath = src
		}
	}
	return d, nil
}

func resolveLibvirtMdevSysfs(h sys.Host, uuid string) (devices.BDF, int) {
	mdevPath := h.SysfsPath("bus", "mdev", "devices", uuid)
	var vf devices.BDF
	if target, err := h.Readlink(mdevPath); err == nil && target != "" {
		// Typically ../../../devices/pci0000:00/.../0000:2b:00.2/<uuid>
		parentBase := filepath.Base(filepath.Dir(filepath.Clean(target)))
		if bdf, err := devices.ParseBDF(parentBase); err == nil {
			vf = bdf
		}
	}
	if vf == (devices.BDF{}) {
		if rp, err := h.Realpath(mdevPath); err == nil && rp != "" {
			parentBase := filepath.Base(filepath.Dir(filepath.Clean(rp)))
			if bdf, err := devices.ParseBDF(parentBase); err == nil {
				vf = bdf
			}
		}
	}

	var mdevType int
	if typeLink, err := h.Readlink(filepath.Join(mdevPath, "mdev_type")); err == nil && typeLink != "" {
		base := filepath.Base(typeLink)
		if strings.HasPrefix(base, "nvidia-") {
			if n, err := strconv.Atoi(strings.TrimPrefix(base, "nvidia-")); err == nil && n > 0 {
				mdevType = n
			}
		}
	}
	return vf, mdevType
}

func formatLibvirtShmem(sh libvirtShmemXML) string {
	name := strings.TrimSpace(sh.Name)
	val := strings.TrimSpace(sh.Size.Value)
	unit := strings.TrimSpace(sh.Size.Unit)
	if name == "" && val == "" {
		return ""
	}
	if name == "" {
		name = "ivshmem"
	}
	if val == "" {
		return name
	}
	switch strings.ToLower(unit) {
	case "", "m", "mb", "mib":
		unit = "M"
	case "g", "gb", "gib":
		unit = "G"
	case "k", "kb", "kib":
		unit = "K"
	case "b", "bytes":
		unit = "B"
	}
	return name + ":" + val + unit
}

func parseLibvirtPCIAddr(domStr, busStr, slotStr, fnStr string) (devices.BDF, bool) {
	if domStr == "" && busStr == "" && slotStr == "" && fnStr == "" {
		return devices.BDF{}, false
	}
	dom, err1 := parseHexUint(domStr)
	bus, err2 := parseHexUint(busStr)
	slot, err3 := parseHexUint(slotStr)
	fn, err4 := parseHexUint(fnStr)
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
		return devices.BDF{}, false
	}
	if bus > 0xff || slot > 0x1f || fn > 7 {
		return devices.BDF{}, false
	}
	return devices.BDF{
		Domain: uint32(dom),
		Bus:    uint8(bus),
		Slot:   uint8(slot),
		Func:   uint8(fn),
	}, true
}

func parseHexUint(s string) (uint64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	return strconv.ParseUint(s, 0, 32)
}

// rewriteHostdevManagedNo uses Go's stdlib encoding/xml token decoder/encoder to
// flip managed='yes' to managed='no' on the matching PCI <hostdev> without raw string slicing.
func rewriteHostdevManagedNo(raw string, targetVF devices.BDF) (string, error) {
	dec := xml.NewDecoder(strings.NewReader(raw))
	var buf bytes.Buffer
	enc := xml.NewEncoder(&buf)

	type bufferedToken struct {
		tok xml.Token
	}

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		se, isStart := tok.(xml.StartElement)
		if !isStart || se.Name.Local != "hostdev" {
			if err := enc.EncodeToken(tok); err != nil {
				return "", err
			}
			continue
		}

		// Buffer the entire <hostdev>...</hostdev> subtree to inspect its PCI address.
		var sub []bufferedToken
		sub = append(sub, bufferedToken{tok: se.Copy()})
		depth := 1
		var hdDom, hdBus, hdSlot, hdFn string
		inSource := false
		for depth > 0 {
			nt, err := dec.Token()
			if err != nil {
				return "", err
			}
			switch t := nt.(type) {
			case xml.StartElement:
				depth++
				if t.Name.Local == "source" {
					inSource = true
				}
				if inSource && t.Name.Local == "address" {
					for _, a := range t.Attr {
						switch a.Name.Local {
						case "domain":
							hdDom = a.Value
						case "bus":
							hdBus = a.Value
						case "slot":
							hdSlot = a.Value
						case "function":
							hdFn = a.Value
						}
					}
				}
				sub = append(sub, bufferedToken{tok: t.Copy()})
			case xml.EndElement:
				if t.Name.Local == "source" {
					inSource = false
				}
				depth--
				sub = append(sub, bufferedToken{tok: t})
			default:
				sub = append(sub, bufferedToken{tok: xml.CopyToken(nt)})
			}
		}

		if bdf, ok := parseLibvirtPCIAddr(hdDom, hdBus, hdSlot, hdFn); ok && bdf == targetVF {
			start := sub[0].tok.(xml.StartElement)
			foundManaged := false
			for i := range start.Attr {
				if start.Attr[i].Name.Local == "managed" {
					start.Attr[i].Value = "no"
					foundManaged = true
				}
			}
			if !foundManaged {
				start.Attr = append(start.Attr, xml.Attr{Name: xml.Name{Local: "managed"}, Value: "no"})
			}
			sub[0].tok = start
		}

		for _, bt := range sub {
			if err := enc.EncodeToken(bt.tok); err != nil {
				return "", err
			}
		}
	}

	if err := enc.Flush(); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// rewriteClockLocaltime uses Go's stdlib encoding/xml token decoder/encoder to set
// `<clock offset='localtime'/>` (inserting it before `</domain>` if absent).
func rewriteClockLocaltime(raw string) (string, error) {
	dec := xml.NewDecoder(strings.NewReader(raw))
	var buf bytes.Buffer
	enc := xml.NewEncoder(&buf)

	foundClock := false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "clock" {
				se := t.Copy()
				foundOffset := false
				for i := range se.Attr {
					if se.Attr[i].Name.Local == "offset" {
						se.Attr[i].Value = "localtime"
						foundOffset = true
					}
				}
				if !foundOffset {
					se.Attr = append(se.Attr, xml.Attr{Name: xml.Name{Local: "offset"}, Value: "localtime"})
				}
				foundClock = true
				if err := enc.EncodeToken(se); err != nil {
					return "", err
				}
				continue
			}
		case xml.EndElement:
			if t.Name.Local == "domain" && !foundClock {
				clockStart := xml.StartElement{
					Name: xml.Name{Local: "clock"},
					Attr: []xml.Attr{{Name: xml.Name{Local: "offset"}, Value: "localtime"}},
				}
				if err := enc.EncodeToken(clockStart); err != nil {
					return "", err
				}
				if err := enc.EncodeToken(clockStart.End()); err != nil {
					return "", err
				}
			}
		}
		if err := enc.EncodeToken(tok); err != nil {
			return "", err
		}
	}
	if err := enc.Flush(); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// pickFreeLibvirtCDTargetForMachine selects a valid CD-ROM target device and bus
// for the domain's machine chipset:
//   - Q35: SATA ports sda..sdf (never IDE hdc/hdd, never sdz exceeding Q35's 6-port AHCI limit)
//   - i440fx / other: IDE hdc, hdd, hda, hdb
func pickFreeLibvirtCDTargetForMachine(machine string, used map[string]bool) (target, bus string, err error) {
	if IsQ35Machine(machine) {
		for _, cand := range []string{"sda", "sdb", "sdc", "sdd", "sde", "sdf"} {
			if !used[cand] {
				return cand, "sata", nil
			}
		}
		return "", "", fmt.Errorf("all 6 Q35 SATA ports (sda..sdf) are occupied; free a slot or add an empty CD-ROM drive")
	}
	for _, cand := range []string{"hdc", "hdd", "hda", "hdb"} {
		if !used[cand] {
			return cand, "ide", nil
		}
	}
	return "", "", fmt.Errorf("all IDE slots (hdc, hdd, hda, hdb) are occupied; free a slot or add an empty CD-ROM drive")
}
