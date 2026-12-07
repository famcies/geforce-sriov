package vm

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const proxmoxMaxHostPCI = 16

// ProxmoxBackend manages Proxmox VE QEMU VMs via `qm` and `/etc/pve/qemu-server/`.
type ProxmoxBackend struct {
	h sys.Host
}

var _ Backend = (*ProxmoxBackend)(nil)

// NewProxmoxBackend creates a Proxmox VE hypervisor backend.
func NewProxmoxBackend(h sys.Host) *ProxmoxBackend {
	return &ProxmoxBackend{h: h}
}

func (b *ProxmoxBackend) Name() string         { return "proxmox" }
func (b *ProxmoxBackend) Kind() HypervisorKind { return HypervisorProxmox }

// ListVMs enumerates Proxmox VMs from `qm list` and `/etc/pve/qemu-server/*.conf`.
func (b *ProxmoxBackend) ListVMs(ctx context.Context) ([]VMInfo, error) {
	vmIDSet := make(map[string]bool)
	runningByID := make(map[string]bool)
	nameByID := make(map[string]string)

	// 1. Query `qm list` if available.
	if res, err := b.h.Run(ctx, "qm", "list"); err == nil && res.ExitCode == 0 {
		for _, row := range parseQMList(res.Stdout) {
			vmIDSet[row.id] = true
			runningByID[row.id] = row.running
			if row.name != "" {
				nameByID[row.id] = row.name
			}
		}
	}

	// 2. Also scan /etc/pve/qemu-server/*.conf so offline/read-only listings stay complete.
	confDir := b.h.RootPath("etc", "pve", "qemu-server")
	if entries, err := b.h.ReadDir(confDir); err == nil {
		for _, e := range entries {
			name := e.Name()
			if !strings.HasSuffix(name, ".conf") {
				continue
			}
			vmid := strings.TrimSuffix(name, ".conf")
			if isAllDigits(vmid) {
				vmIDSet[vmid] = true
			}
		}
	}

	ids := make([]string, 0, len(vmIDSet))
	for id := range vmIDSet {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		ni, _ := strconv.Atoi(ids[i])
		nj, _ := strconv.Atoi(ids[j])
		if ni != nj {
			return ni < nj
		}
		return ids[i] < ids[j]
	})

	out := make([]VMInfo, 0, len(ids))
	for _, id := range ids {
		raw, err := b.readConfigRaw(ctx, id)
		if err != nil {
			// Fall back to summary from `qm list` if config unreadable.
			out = append(out, VMInfo{
				ID:         id,
				Name:       nameByID[id],
				Hypervisor: HypervisorProxmox,
				Running:    runningByID[id],
			})
			continue
		}
		detail := ParseProxmoxConfig(id, raw)
		if detail.Name == "" && nameByID[id] != "" {
			detail.Name = nameByID[id]
		}
		if r, ok := runningByID[id]; ok {
			detail.Running = r
		} else {
			detail.Running = b.isRunning(ctx, id)
		}
		out = append(out, detail.VMInfo)
	}
	return out, nil
}

// GetVM loads full Proxmox config and live running state for a VM ID or name.
func (b *ProxmoxBackend) GetVM(ctx context.Context, ref string) (*VMDetail, error) {
	vmid := strings.TrimSpace(ref)
	if vmid == "" {
		return nil, &ErrVMNotFound{Ref: ref}
	}

	// If ref is not numeric, resolve by VM name via ListVMs.
	if !isAllDigits(vmid) {
		vms, _ := b.ListVMs(ctx)
		resolved := ""
		for _, v := range vms {
			if v.Name == vmid {
				resolved = v.ID
				break
			}
		}
		if resolved == "" {
			return nil, &ErrVMNotFound{Ref: ref}
		}
		vmid = resolved
	}

	raw, err := b.readConfigRaw(ctx, vmid)
	if err != nil {
		return nil, &ErrVMNotFound{Ref: ref}
	}
	detail := ParseProxmoxConfig(vmid, raw)
	detail.Running = b.isRunning(ctx, vmid)
	return detail, nil
}

// AttachVF attaches (or updates) a vGPU VF on a Proxmox VM using `qm set --digest`.
// Multi-vGPU (D151): attaching a different VF allocates the next free hostpciN slot;
// attaching the same VF updates its existing slot in place (idempotent, never duplicates).
func (b *ProxmoxBackend) AttachVF(ctx context.Context, id string, opts AttachOpts) (*AttachResult, error) {
	detail, err := b.GetVM(ctx, id)
	if err != nil {
		return nil, err
	}
	if detail.Running {
		return nil, fmt.Errorf("VM '%s' is running; stop it first", detail.ID)
	}
	if detail.IsTemplate {
		return nil, fmt.Errorf("VM '%s' is a template; clone it first", detail.ID)
	}
	if detail.HasPending {
		return nil, fmt.Errorf("VM '%s' has pending changes (run 'qm pending %s'); apply or revert them first", detail.ID, detail.ID)
	}
	if opts.VGPU <= 0 {
		return nil, fmt.Errorf("vGPU type ID is required for Proxmox hostpci mdev=nvidia-<type>")
	}

	wantVal := fmt.Sprintf("%s,pcie=1,mdev=nvidia-%d", opts.VF.String(), opts.VGPU)

	// Check whether the VM already has this exact VF on a hostpciN slot.
	var targetSlot string
	var existing *Attachment
	usedSlots := make(map[int]bool)
	for i := range detail.HostPCIs {
		a := &detail.HostPCIs[i]
		if idx, ok := parseHostPCISlotIndex(a.Slot); ok {
			usedSlots[idx] = true
		}
		if !a.ViaArgs && a.VF == opts.VF {
			existing = a
			targetSlot = a.Slot
		}
	}

	var result AttachResult
	result.VF = opts.VF
	result.VGPU = opts.VGPU

	needPCIWrite := true
	if existing != nil {
		if existing.PCIe && existing.MdevType == opts.VGPU && !existing.ViaMapping {
			// Exact same VF + type already configured: idempotent no-op for PCI.
			needPCIWrite = false
		} else {
			// Update the same slot in place rather than duplicating the VF.
			result.Updated = true
		}
	} else {
		slotIdx := -1
		for s := 0; s < proxmoxMaxHostPCI; s++ {
			if !usedSlots[s] {
				slotIdx = s
				break
			}
		}
		if slotIdx < 0 {
			return nil, fmt.Errorf("VM '%s' has no free hostpci0..hostpci%d slots", detail.ID, proxmoxMaxHostPCI-1)
		}
		targetSlot = fmt.Sprintf("hostpci%d", slotIdx)
	}
	result.Slot = targetSlot

	// Windows localtime handling (D189: never write localtime: 0).
	setLocaltime := false
	if detail.IsWindows {
		if opts.SetLocaltime && (detail.Localtime == nil || !*detail.Localtime) {
			setLocaltime = true
		} else if detail.Localtime == nil || !*detail.Localtime {
			result.Warnings = append(result.Warnings, fmt.Sprintf(
				"hint: Windows VM '%s' does not have localtime: 1 set; pass --localtime or run 'qm set %s --localtime 1' to avoid guest clock windback",
				detail.ID, detail.ID,
			))
		}
	}

	// Optional guest-tools ISO in the same atomic `qm set`.
	var isoSlot string
	var needISOWrite bool
	if opts.ISOPath != "" {
		slot, _, already, err := PickProxmoxCDSlot(detail, opts.ISOPath)
		if err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("WARNING: guest-tools ISO not attached: %v", err))
		} else if !already {
			isoSlot = slot
			needISOWrite = true
		}
	}

	if !needPCIWrite && !setLocaltime && !needISOWrite {
		result.Changed = false
		return &result, nil
	}

	// Save timestamped backup BEFORE calling `qm set`.
	backupData := b.readBackupSource(detail)
	backupPath, err := SaveVMBackup(b.h, "proxmox", detail.ID, "conf", backupData)
	if err != nil {
		return nil, err
	}
	result.BackupPath = backupPath
	result.RestoreCmd = RestoreCommand(HypervisorProxmox, detail.ID, backupPath)

	args := []string{"set", detail.ID}
	if needPCIWrite {
		args = append(args, "--"+targetSlot, wantVal)
	}
	if setLocaltime {
		args = append(args, "--localtime", "1")
	}
	if needISOWrite {
		args = append(args, "--"+isoSlot, opts.ISOPath+",media=cdrom")
	}
	if detail.Digest != "" {
		args = append(args, "--digest", detail.Digest)
	}

	res, err := b.h.Run(ctx, "qm", args...)
	if err != nil || res.ExitCode != 0 {
		return nil, fmt.Errorf("qm %s failed (exit %d): %s (backup kept at %s)",
			strings.Join(args, " "), res.ExitCode, strings.TrimSpace(res.Stderr), backupPath)
	}

	// Restore boot order if Proxmox appended the CD drive to an explicit order=.
	if needISOWrite && bootOrderWouldGrow(detail.BootOrder, isoSlot) {
		b.restoreBootOrder(ctx, detail.ID, detail.BootOrder, &result.Warnings)
	}

	result.Changed = true
	return &result, nil
}

// DetachVF removes matching hostpciN entries via `qm set --delete ... --digest ...`.
func (b *ProxmoxBackend) DetachVF(ctx context.Context, id string, opts DetachOpts) (*DetachResult, error) {
	detail, err := b.GetVM(ctx, id)
	if err != nil {
		return nil, err
	}
	if detail.Running {
		return nil, fmt.Errorf("VM '%s' is running; stop it first", detail.ID)
	}
	if detail.IsTemplate {
		return nil, fmt.Errorf("VM '%s' is a template", detail.ID)
	}

	var result DetachResult
	var delSlots []string
	var remaining int

	for _, a := range detail.HostPCIs {
		matches := false
		if opts.VF != nil {
			matches = a.VF == *opts.VF
		} else if opts.All {
			matches = len(opts.OwnedVFs) == 0 || opts.OwnedVFs[a.VF]
		} else if len(opts.OwnedVFs) > 0 {
			matches = opts.OwnedVFs[a.VF]
		} else {
			matches = true
		}

		if !matches {
			if len(opts.OwnedVFs) == 0 || opts.OwnedVFs[a.VF] {
				remaining++
			}
			continue
		}
		if a.ViaArgs {
			result.Warnings = append(result.Warnings, fmt.Sprintf(
				"WARNING: VF %s is attached via args: on VM '%s'; remove it from args: manually", a.VF, detail.ID,
			))
			continue
		}
		if a.Slot != "" {
			delSlots = append(delSlots, a.Slot)
			result.Removed = append(result.Removed, a)
		}
	}

	if len(delSlots) == 0 {
		return &result, nil
	}

	// Optionally eject guest-tools ISO when detaching the last vGPU.
	var ejectSlots []string
	if opts.EjectISO && remaining == 0 {
		for _, d := range detail.Drives {
			if d.HoldsGuestTools {
				ejectSlots = append(ejectSlots, d.Slot)
			}
		}
	}

	backupData := b.readBackupSource(detail)
	backupPath, err := SaveVMBackup(b.h, "proxmox", detail.ID, "conf", backupData)
	if err != nil {
		return nil, err
	}
	result.BackupPath = backupPath
	result.RestoreCmd = RestoreCommand(HypervisorProxmox, detail.ID, backupPath)

	args := []string{"set", detail.ID, "--delete", strings.Join(delSlots, ",")}
	for _, slot := range ejectSlots {
		args = append(args, "--"+slot, "none,media=cdrom")
	}
	if detail.Digest != "" {
		args = append(args, "--digest", detail.Digest)
	}

	res, err := b.h.Run(ctx, "qm", args...)
	if err != nil || res.ExitCode != 0 {
		return nil, fmt.Errorf("qm %s failed (exit %d): %s (backup kept at %s)",
			strings.Join(args, " "), res.ExitCode, strings.TrimSpace(res.Stderr), backupPath)
	}

	for _, slot := range ejectSlots {
		if bootOrderWouldGrow(detail.BootOrder, slot) {
			b.restoreBootOrder(ctx, detail.ID, detail.BootOrder, &result.Warnings)
			break
		}
	}

	result.Changed = true
	return &result, nil
}

// AttachISO inserts the guest-tools ISO into a free (or existing guest-tools) CD-ROM slot.
func (b *ProxmoxBackend) AttachISO(ctx context.Context, id string, isoPath string) (*ISOResult, error) {
	detail, err := b.GetVM(ctx, id)
	if err != nil {
		return nil, err
	}
	slot, added, already, err := PickProxmoxCDSlot(detail, isoPath)
	if err != nil {
		return nil, err
	}
	result := &ISOResult{
		Slot:       slot,
		ISOPath:    isoPath,
		AddedDrive: added,
	}
	if already {
		result.Changed = false
		return result, nil
	}

	backupData := b.readBackupSource(detail)
	backupPath, err := SaveVMBackup(b.h, "proxmox", detail.ID, "conf", backupData)
	if err != nil {
		return nil, err
	}
	result.BackupPath = backupPath
	result.RestoreCmd = RestoreCommand(HypervisorProxmox, detail.ID, backupPath)

	args := []string{"set", detail.ID, "--" + slot, isoPath + ",media=cdrom"}
	if detail.Digest != "" {
		args = append(args, "--digest", detail.Digest)
	}

	res, err := b.h.Run(ctx, "qm", args...)
	if err != nil || res.ExitCode != 0 {
		return nil, fmt.Errorf("qm %s failed (exit %d): %s (backup kept at %s)",
			strings.Join(args, " "), res.ExitCode, strings.TrimSpace(res.Stderr), backupPath)
	}
	if bootOrderWouldGrow(detail.BootOrder, slot) {
		b.restoreBootOrder(ctx, detail.ID, detail.BootOrder, &result.Warnings)
	}
	if added && detail.Running {
		result.Warnings = append(result.Warnings, fmt.Sprintf(
			"note: VM '%s' is running; the new CD drive %s appears after a stop and start", detail.ID, slot,
		))
	}
	result.Changed = true
	return result, nil
}

// DetachISO ejects any guest-tools ISO mounted on the VM.
func (b *ProxmoxBackend) DetachISO(ctx context.Context, id string) (*ISOResult, error) {
	detail, err := b.GetVM(ctx, id)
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

	backupData := b.readBackupSource(detail)
	backupPath, err := SaveVMBackup(b.h, "proxmox", detail.ID, "conf", backupData)
	if err != nil {
		return nil, err
	}
	result.BackupPath = backupPath
	result.RestoreCmd = RestoreCommand(HypervisorProxmox, detail.ID, backupPath)

	args := []string{"set", detail.ID}
	for _, slot := range slots {
		args = append(args, "--"+slot, "none,media=cdrom")
	}
	if detail.Digest != "" {
		args = append(args, "--digest", detail.Digest)
	}

	res, err := b.h.Run(ctx, "qm", args...)
	if err != nil || res.ExitCode != 0 {
		return nil, fmt.Errorf("qm %s failed (exit %d): %s (backup kept at %s)",
			strings.Join(args, " "), res.ExitCode, strings.TrimSpace(res.Stderr), backupPath)
	}
	for _, slot := range slots {
		if bootOrderWouldGrow(detail.BootOrder, slot) {
			b.restoreBootOrder(ctx, detail.ID, detail.BootOrder, &result.Warnings)
			break
		}
	}
	result.Changed = true
	return result, nil
}

// PrintAttachSnippet renders a copy-pasteable `qm set` command for Proxmox.
func (b *ProxmoxBackend) PrintAttachSnippet(vm *VMInfo, vf devices.BDF, vgpuType int, isoPath string) string {
	vmid := "<VMID>"
	slot := "hostpci0"
	if vm != nil {
		if vm.ID != "" {
			vmid = vm.ID
		}
		used := make(map[int]bool)
		for _, a := range vm.HostPCIs {
			if idx, ok := parseHostPCISlotIndex(a.Slot); ok {
				used[idx] = true
			}
		}
		for s := 0; s < proxmoxMaxHostPCI; s++ {
			if !used[s] {
				slot = fmt.Sprintf("hostpci%d", s)
				break
			}
		}
	}
	var sb strings.Builder
	sb.WriteString("# Proxmox VE vGPU attachment command:\n")
	if vgpuType > 0 {
		fmt.Fprintf(&sb, "qm set %s --%s %s,pcie=1,mdev=nvidia-%d", vmid, slot, vf, vgpuType)
	} else {
		fmt.Fprintf(&sb, "qm set %s --%s %s,pcie=1,mdev=nvidia-<TYPE_ID>", vmid, slot, vf)
	}
	if isoPath != "" {
		fmt.Fprintf(&sb, " --ide2 %s,media=cdrom", isoPath)
	}
	sb.WriteByte('\n')
	if vm != nil && vm.IsWindows {
		fmt.Fprintf(&sb, "# Windows clock hint: qm set %s --localtime 1\n", vmid)
	}
	if (vm == nil || !vm.HasOVMFMMIO64) && (ReadVFBAR1Size(b.h, vf) >= ovmfMMIO64ThresholdBytes || vmHasMultipleVFsAfter(vm, vf)) {
		sb.WriteString(FormatOVMFMMIO64Snippet(HypervisorProxmox, vm))
	}
	return sb.String()
}

// PrintISOSnippet renders a `qm set` command to insert the guest-tools ISO.
func (b *ProxmoxBackend) PrintISOSnippet(vm *VMInfo, isoPath string) string {
	vmid := "<VMID>"
	if vm != nil && vm.ID != "" {
		vmid = vm.ID
	}
	return fmt.Sprintf("# Proxmox VE guest-tools ISO command:\nqm set %s --ide2 %s,media=cdrom\n", vmid, isoPath)
}

func (b *ProxmoxBackend) readConfigRaw(ctx context.Context, vmid string) (string, error) {
	// Prefer `qm config <vmid>` because it includes the authoritative `digest:` line.
	if res, err := b.h.Run(ctx, "qm", "config", vmid); err == nil && res.ExitCode == 0 && strings.TrimSpace(res.Stdout) != "" {
		return res.Stdout, nil
	}
	confPath := b.h.RootPath("etc", "pve", "qemu-server", vmid+".conf")
	data, err := b.h.ReadFile(confPath)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (b *ProxmoxBackend) readBackupSource(detail *VMDetail) []byte {
	confPath := b.h.RootPath("etc", "pve", "qemu-server", detail.ID+".conf")
	if data, err := b.h.ReadFile(confPath); err == nil && len(data) > 0 {
		return data
	}
	return []byte(detail.RawConfig)
}

func (b *ProxmoxBackend) isRunning(ctx context.Context, vmid string) bool {
	if res, err := b.h.Run(ctx, "qm", "status", vmid); err == nil && res.ExitCode == 0 {
		for _, line := range strings.Split(res.Stdout, "\n") {
			k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
			if ok && strings.TrimSpace(k) == "status" {
				return strings.TrimSpace(v) == "running"
			}
		}
	}
	pidRaw, err := sys.ReadTrimmed(b.h, b.h.RootPath("var", "run", "qemu-server", vmid+".pid"))
	if err != nil || !isAllDigits(pidRaw) {
		return false
	}
	cmd, err := b.h.ReadFile(b.h.ProcPath(pidRaw, "cmdline"))
	if err != nil {
		return false
	}
	args := splitNulArgs(cmd)
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-id" && args[i+1] == vmid {
			return true
		}
	}
	return false
}

func (b *ProxmoxBackend) restoreBootOrder(ctx context.Context, vmid, bootOrder string, warnings *[]string) {
	args := []string{"set", vmid, "--boot", bootOrder}
	if raw, err := b.readConfigRaw(ctx, vmid); err == nil {
		if d := ParseProxmoxConfig(vmid, raw).Digest; d != "" {
			args = append(args, "--digest", d)
		}
	}
	if res, err := b.h.Run(ctx, "qm", args...); err != nil || res.ExitCode != 0 {
		*warnings = append(*warnings, fmt.Sprintf(
			"note: Proxmox appended the CD drive to boot order; restore with: qm set %s --boot '%s'", vmid, bootOrder,
		))
	}
}

type qmListRow struct {
	id      string
	name    string
	running bool
}

func parseQMList(out string) []qmListRow {
	var rows []qmListRow
	for i, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if i == 0 && len(fields) > 0 && strings.EqualFold(fields[0], "VMID") {
			continue
		}
		if len(fields) < 3 || !isAllDigits(fields[0]) {
			continue
		}
		rows = append(rows, qmListRow{
			id:      fields[0],
			name:    fields[1],
			running: strings.EqualFold(fields[2], "running"),
		})
	}
	return rows
}

// ParseProxmoxConfig parses `qm config <vmid>` or `/etc/pve/qemu-server/<vmid>.conf`.
func ParseProxmoxConfig(vmid, raw string) *VMDetail {
	d := &VMDetail{
		VMInfo: VMInfo{
			ID:         vmid,
			Hypervisor: HypervisorProxmox,
		},
		RawConfig: raw,
	}

	inMainSection := true
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "[") {
			inMainSection = false
			if strings.HasPrefix(line, "[PENDING]") {
				d.HasPending = true
			}
			continue
		}
		if !inMainSection || line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)

		switch {
		case key == "digest":
			d.Digest = val
		case key == "name":
			d.Name = val
		case key == "machine":
			d.Machine = val
		case key == "bios":
			d.BIOS = val
		case key == "ostype":
			d.OSType = val
			d.IsWindows = strings.HasPrefix(strings.ToLower(val), "w")
			if d.IsWindows {
				// Proxmox QemuServer automatically enables Hyper-V enlightenments for Windows ostypes.
				d.HasHyperV = true
			}
		case key == "vga":
			vgaModel, _, _ := strings.Cut(val, ",")
			d.VideoModel = strings.ToLower(strings.TrimSpace(vgaModel))
		case key == "agent":
			d.HasQGA = parseProxmoxAgentEnabled(val)
		case key == "cpu":
			hv, hidden := parseProxmoxCPUFlags(val)
			if hv {
				d.HasHyperV = true
			}
			if hidden {
				d.KVMHidden = true
			}
		case key == "localtime":
			lt := val == "1" || strings.EqualFold(val, "true") || strings.EqualFold(val, "on")
			d.Localtime = &lt
		case key == "template":
			d.IsTemplate = val == "1" || strings.EqualFold(val, "true")
		case key == "boot":
			d.BootOrder = val
		case key == "scsihw":
			d.SCSIController = val
		case strings.HasPrefix(key, "hostpci") && isAllDigits(strings.TrimPrefix(key, "hostpci")):
			if att, ok := parseProxmoxHostPCI(key, val); ok {
				d.HostPCIs = append(d.HostPCIs, att)
			}
		case key == "args":
			d.QEMUArgs = val
			if strings.Contains(val, "X-PciMmio64Mb") {
				d.HasOVMFMMIO64 = true
			}
			if shmem := parseQEMUArgsShmem(val); shmem != "" {
				d.Shmem = shmem
			}
			if strings.Contains(val, "kvm=off") {
				d.KVMHidden = true
			}
			if strings.Contains(val, "hv_") || strings.Contains(val, "hv-") {
				d.HasHyperV = true
			}
			for _, att := range parseProxmoxArgsVFs(val) {
				d.HostPCIs = append(d.HostPCIs, att)
				d.HasArgsVF = true
			}
		case isProxmoxDriveKey(key):
			ds := parseProxmoxDrive(key, val)
			d.Drives = append(d.Drives, ds)
			if ds.HoldsGuestTools {
				d.ISOAttached = true
				d.ISOSlot = ds.Slot
				if vol, _, _ := strings.Cut(val, ","); vol != "" {
					d.ISOPath = vol
				}
			}
		}
	}
	return d
}

func parseProxmoxHostPCI(slot, val string) (Attachment, bool) {
	att := Attachment{Slot: slot}
	hasVF := false
	for _, tok := range strings.Split(val, ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		k, v, hasEq := strings.Cut(tok, "=")
		if !hasEq {
			first, _, _ := strings.Cut(k, ";")
			if bdf, err := devices.ParseBDF(first); err == nil && !hasVF {
				att.VF = bdf
				hasVF = true
			}
			continue
		}
		switch k {
		case "host":
			first, _, _ := strings.Cut(v, ";")
			if bdf, err := devices.ParseBDF(first); err == nil && !hasVF {
				att.VF = bdf
				hasVF = true
			}
		case "mapping":
			att.ViaMapping = true
			att.MappingName = v
		case "mdev":
			if strings.HasPrefix(v, "nvidia-") {
				if id, err := strconv.Atoi(strings.TrimPrefix(v, "nvidia-")); err == nil && id > 0 {
					att.MdevType = id
					att.PersistedType = id
				}
			}
		case "pcie":
			att.PCIe = v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "on")
		}
	}
	return att, hasVF || att.ViaMapping
}

func parseProxmoxArgsVFs(argsLine string) []Attachment {
	var out []Attachment
	for _, field := range strings.Fields(argsLine) {
		if !strings.HasPrefix(field, "vfio-pci,") {
			continue
		}
		for _, tok := range strings.Split(field[len("vfio-pci,"):], ",") {
			k, v, ok := strings.Cut(tok, "=")
			if ok && k == "host" {
				if bdf, err := devices.ParseBDF(v); err == nil {
					out = append(out, Attachment{
						Slot:    "args",
						VF:      bdf,
						ViaArgs: true,
					})
				}
			}
		}
	}
	return out
}

func parseProxmoxAgentEnabled(val string) bool {
	for i, tok := range strings.Split(val, ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		k, v, hasEq := strings.Cut(tok, "=")
		if !hasEq {
			if i == 0 {
				return tok == "1" || strings.EqualFold(tok, "true") || strings.EqualFold(tok, "on")
			}
			continue
		}
		if strings.EqualFold(strings.TrimSpace(k), "enabled") {
			v = strings.TrimSpace(v)
			return v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "on")
		}
	}
	return false
}

func parseProxmoxCPUFlags(val string) (hasHyperV, kvmHidden bool) {
	lower := strings.ToLower(val)
	if strings.Contains(lower, "hv_") || strings.Contains(lower, "hv-") {
		hasHyperV = true
	}
	for _, tok := range strings.Split(val, ",") {
		tok = strings.TrimSpace(tok)
		k, v, ok := strings.Cut(tok, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(k), "hidden") {
			v = strings.TrimSpace(v)
			if v == "1" || strings.EqualFold(v, "on") || strings.EqualFold(v, "true") {
				kvmHidden = true
			}
		}
	}
	return hasHyperV, kvmHidden
}

// parseQEMUArgsShmem extracts an ivshmem / Looking Glass summary (e.g. "looking-glass:64M"
// or "ivshmem:64M") from a QEMU args string when ivshmem is configured.
func parseQEMUArgsShmem(argsLine string) string {
	lower := strings.ToLower(argsLine)
	if !strings.Contains(lower, "ivshmem") {
		return ""
	}
	var name, size string
	for _, field := range strings.Fields(argsLine) {
		if !strings.Contains(field, ",") {
			continue
		}
		isMemBackend := strings.HasPrefix(field, "memory-backend-file,") || strings.Contains(field, "ivshmem")
		if !isMemBackend {
			continue
		}
		for _, tok := range strings.Split(field, ",") {
			k, v, ok := strings.Cut(tok, "=")
			if !ok {
				continue
			}
			k = strings.TrimSpace(k)
			v = strings.Trim(strings.TrimSpace(v), `"'`)
			switch k {
			case "mem-path":
				if idx := strings.LastIndexByte(v, '/'); idx >= 0 && idx+1 < len(v) {
					name = v[idx+1:]
				} else if v != "" {
					name = v
				}
			case "size":
				if v != "" {
					size = v
				}
			}
		}
	}
	if name == "" {
		name = "ivshmem"
	}
	if size != "" {
		return name + ":" + size
	}
	return name
}

func parseHostPCISlotIndex(slot string) (int, bool) {
	if !strings.HasPrefix(slot, "hostpci") {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimPrefix(slot, "hostpci"))
	if err != nil || n < 0 || n >= proxmoxMaxHostPCI {
		return 0, false
	}
	return n, true
}

func isProxmoxDriveKey(key string) bool {
	for _, prefix := range []string{"ide", "sata", "scsi", "virtio"} {
		if strings.HasPrefix(key, prefix) && isAllDigits(strings.TrimPrefix(key, prefix)) {
			return true
		}
	}
	return false
}

func driveBusOf(slot string) string {
	for _, prefix := range []string{"ide", "sata", "scsi", "virtio"} {
		if strings.HasPrefix(slot, prefix) {
			return prefix
		}
	}
	return ""
}

func parseProxmoxDrive(slot, val string) DriveSlot {
	isCD := strings.Contains(val, "media=cdrom")
	vol, _, _ := strings.Cut(val, ",")
	isEmpty := isCD && strings.TrimSpace(vol) == "none"
	return DriveSlot{
		Slot:            slot,
		Value:           val,
		Bus:             driveBusOf(slot),
		IsCDROM:         isCD,
		IsEmpty:         isEmpty,
		HoldsGuestTools: IsGuestToolsISO(val),
	}
}

// PickProxmoxCDSlot chooses a safe Proxmox drive slot for the guest-tools ISO
// without ever overwriting an existing disk or non-tools ISO.
// Returns (slot, addedNewDrive, alreadyMountedSameISO, error).
func PickProxmoxCDSlot(detail *VMDetail, isoRef string) (string, bool, bool, error) {
	occupied := make(map[string]bool, len(detail.Drives))
	for _, d := range detail.Drives {
		occupied[d.Slot] = true
		if d.HoldsGuestTools {
			vol, _, _ := strings.Cut(d.Value, ",")
			return d.Slot, false, strings.TrimSpace(vol) == isoRef, nil
		}
	}

	// Determine preferred bus: Windows never uses scsi (requires virtio-scsi driver).
	prefBus := "ide"
	if !detail.IsWindows {
		if strings.HasPrefix(detail.SCSIController, "virtio-scsi") {
			prefBus = "scsi"
		} else {
			for _, d := range detail.Drives {
				if d.Bus == "sata" {
					prefBus = "sata"
					break
				}
			}
		}
	}

	// 1. Existing empty CD-ROM drive on preferred bus.
	for _, d := range detail.Drives {
		if d.IsEmpty && d.Bus == prefBus {
			return d.Slot, false, false, nil
		}
	}
	// 2. Free slot on preferred bus.
	if s := firstFreeProxmoxBusSlot(prefBus, occupied); s != "" {
		return s, true, false, nil
	}
	// 3. Any empty CD-ROM drive (skipping scsi for Windows).
	for _, d := range detail.Drives {
		if d.IsEmpty && (!detail.IsWindows || d.Bus != "scsi") {
			return d.Slot, false, false, nil
		}
	}
	// 4. Fallback to any free ide or sata slot.
	if s := firstFreeProxmoxBusSlot("ide", occupied); s != "" {
		return s, true, false, nil
	}
	if s := firstFreeProxmoxBusSlot("sata", occupied); s != "" {
		return s, true, false, nil
	}
	return "", false, false, fmt.Errorf(
		"VM '%s' has no free CD-ROM slot (ide0..ide3 and sata0..sata5 are all in use); empty a CD drive first",
		detail.ID,
	)
}

func firstFreeProxmoxBusSlot(bus string, occupied map[string]bool) string {
	switch bus {
	case "ide":
		for _, s := range []string{"ide2", "ide0", "ide1", "ide3"} {
			if !occupied[s] {
				return s
			}
		}
	case "sata":
		for i := 0; i <= 5; i++ {
			s := fmt.Sprintf("sata%d", i)
			if !occupied[s] {
				return s
			}
		}
	case "scsi":
		for i := 0; i <= 30; i++ {
			s := fmt.Sprintf("scsi%d", i)
			if !occupied[s] {
				return s
			}
		}
	}
	return ""
}

func bootOrderWouldGrow(boot, slot string) bool {
	if boot == "" || slot == "" {
		return false
	}
	idx := strings.Index(boot, "order=")
	if idx < 0 {
		return false
	}
	rest := boot[idx+len("order="):]
	if comma := strings.IndexByte(rest, ','); comma >= 0 {
		rest = rest[:comma]
	}
	for _, item := range strings.Split(rest, ";") {
		if strings.TrimSpace(item) == slot {
			return false
		}
	}
	return true
}
