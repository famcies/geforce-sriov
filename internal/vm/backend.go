package vm

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// HypervisorKind identifies the virtualization backend managing VMs.
type HypervisorKind string

const (
	HypervisorProxmox    HypervisorKind = "proxmox"
	HypervisorLibvirt    HypervisorKind = "libvirt"
	HypervisorGenericKVM HypervisorKind = "qemu"
)

// ErrVMNotFound reports that no VM matched the requested ID or name.
type ErrVMNotFound struct {
	Ref string
}

func (e *ErrVMNotFound) Error() string {
	return fmt.Sprintf("VM '%s' not found. Run 'geforce-sriov vm list' to see available VMs.", e.Ref)
}

// ErrUnsupportedOp is returned when a backend cannot persist VM definitions
// (for example, plain QEMU processes without a manager).
var ErrUnsupportedOp = errors.New("operation requires a VM manager; use --print for plain QEMU")

// Attachment describes one PCI passthrough / vGPU VF attachment on a VM.
type Attachment struct {
	Slot          string      // e.g. "hostpci0" on Proxmox or alias/index on libvirt
	VF            devices.BDF // canonical lowercase VF address (zero if unresolved mapping)
	MdevType      int         // Proxmox mdev=nvidia-<N> or libvirt mdev type ID (0 if plain passthrough)
	PCIe          bool        // pcie=1 on Proxmox
	Managed       *bool       // nil on Proxmox; non-nil on libvirt PCI hostdev (true = managed='yes', invalid for NVIDIA vGPU VFs)
	ViaMdev       bool        // libvirt <hostdev type='mdev'>
	MdevUUID      string      // libvirt mdev UUID when ViaMdev is true
	PersistedType int         // persisted vGPU type from <geforce-sriov:vgpu> on libvirt or mdev=nvidia-T on Proxmox
	ViaMapping    bool        // Proxmox PCI resource mapping
	MappingName   string      // Proxmox mapping name when ViaMapping is true
	ViaArgs       bool        // Proxmox args: -device vfio-pci
}

// IsManaged reports whether a libvirt PCI hostdev explicitly has managed='yes'.
func (a Attachment) IsManaged() bool {
	return a.Managed != nil && *a.Managed
}

// DriveSlot describes a disk or optical drive slot on a VM.
type DriveSlot struct {
	Slot            string // e.g. "ide2", "sata0", "scsi0", "sda"
	Value           string // raw Proxmox value or libvirt source path
	Bus             string // "ide", "sata", "scsi", "virtio"
	IsCDROM         bool
	IsEmpty         bool
	HoldsGuestTools bool
}

// VMInfo summarizes a VM across Proxmox, libvirt, or plain QEMU.
type VMInfo struct {
	ID            string
	Name          string
	Hypervisor    HypervisorKind
	Running       bool
	Machine       string // e.g. "q35", "pc-q35-9.0", "i440fx"
	BIOS          string // e.g. "ovmf", "seabios", loader path
	OSType        string // e.g. "win11", "l26"
	IsWindows     bool
	Localtime     *bool // nil = unset, true = localtime enabled, false = UTC
	IsTemplate    bool
	HasPending    bool
	HostPCIs      []Attachment
	ISOAttached   bool
	ISOSlot       string
	ISOPath       string
	HasOVMFMMIO64 bool   // true if opt/ovmf/X-PciMmio64Mb is configured in QEMU args / libvirt commandline / fwcfg
	QEMUArgs      string // raw Proxmox args: value (preserved when emitting MMIO64 hints)
	VideoModel    string // e.g. "qxl", "virtio", "std", "vga", "none"
	Shmem         string // e.g. "looking-glass:64M" or "ivshmem:64M"
	HasHyperV     bool   // true if Hyper-V enlightenments are configured
	KVMHidden     bool   // true if KVM hidden state is configured (<kvm><hidden state='on'/> or cpu hidden=1)
	HasQGA        bool   // true if QEMU Guest Agent channel/option is configured
}

// VMDetail holds full inspected configuration for a single VM.
type VMDetail struct {
	VMInfo
	RawConfig      string
	Digest         string // Proxmox config digest for atomic `qm set --digest`
	BootOrder      string // Proxmox boot: line
	SCSIController string // Proxmox scsihw: line
	Drives         []DriveSlot
	HasArgsVF      bool
}

// AttachOpts configures a VF attachment request.
type AttachOpts struct {
	VF           devices.BDF
	VGPU         int
	SetLocaltime bool   // Windows D189: set localtime=1 on Proxmox when requested
	ISOPath      string // optional guest-tools ISO to insert in the same write
	Force        bool
}

// AttachResult reports the outcome of AttachVF.
type AttachResult struct {
	Slot       string
	VF         devices.BDF
	VGPU       int
	BackupPath string
	RestoreCmd string
	Changed    bool
	Updated    bool
	Warnings   []string
	Snippet    string
}

// DetachOpts configures a VF detachment request.
type DetachOpts struct {
	VF       *devices.BDF
	All      bool
	OwnedVFs map[devices.BDF]bool
	EjectISO bool
}

// DetachResult reports the outcome of DetachVF.
type DetachResult struct {
	Removed    []Attachment
	BackupPath string
	RestoreCmd string
	Changed    bool
	Warnings   []string
}

// ISOResult reports the outcome of AttachISO or DetachISO.
type ISOResult struct {
	Slot       string
	ISOPath    string
	BackupPath string
	RestoreCmd string
	Changed    bool
	AddedDrive bool
	Warnings   []string
	Snippet    string
}

// Backend is the hypervisor-agnostic VM management contract.
type Backend interface {
	Name() string
	Kind() HypervisorKind
	ListVMs(ctx context.Context) ([]VMInfo, error)
	GetVM(ctx context.Context, id string) (*VMDetail, error)
	AttachVF(ctx context.Context, id string, opts AttachOpts) (*AttachResult, error)
	DetachVF(ctx context.Context, id string, opts DetachOpts) (*DetachResult, error)
	AttachISO(ctx context.Context, id string, isoPath string) (*ISOResult, error)
	DetachISO(ctx context.Context, id string) (*ISOResult, error)
	PrintAttachSnippet(vm *VMInfo, vf devices.BDF, vgpuType int, isoPath string) string
	PrintISOSnippet(vm *VMInfo, isoPath string) string
}

// DetectBackend selects the active hypervisor backend.
// If override is non-empty, it must be one of "proxmox", "libvirt", or "qemu".
// Otherwise it probes LookPath for `qm`, then `virsh`, and falls back to GenericKVM
// so Linux KVM hosts without Proxmox or libvirt never fail with `qm: not found`.
func DetectBackend(h sys.Host, override string) (Backend, error) {
	if override != "" {
		switch strings.ToLower(strings.TrimSpace(override)) {
		case "proxmox", "pve":
			return NewProxmoxBackend(h), nil
		case "libvirt", "virsh":
			return NewLibvirtBackend(h), nil
		case "qemu", "kvm", "generic":
			return NewQEMUBackend(h), nil
		default:
			return nil, fmt.Errorf("unknown hypervisor %q (expected proxmox, libvirt, or qemu)", override)
		}
	}
	if _, err := h.LookPath("qm"); err == nil {
		return NewProxmoxBackend(h), nil
	}
	if _, err := h.LookPath("virsh"); err == nil {
		return NewLibvirtBackend(h), nil
	}
	return NewQEMUBackend(h), nil
}

// IsQ35Machine reports whether a machine type string denotes a Q35 chipset.
func IsQ35Machine(machine string) bool {
	return strings.Contains(strings.ToLower(machine), "q35")
}

// IsOVMFBIOS reports whether a firmware string denotes UEFI/OVMF.
func IsOVMFBIOS(bios string) bool {
	lb := strings.ToLower(bios)
	return strings.Contains(lb, "ovmf") || strings.Contains(lb, "edk2") || strings.Contains(lb, "uefi")
}

// IsGuestToolsISO reports whether a drive path or Proxmox volid refers to a
// geforce-sriov guest-tools ISO image.
func IsGuestToolsISO(val string) bool {
	lv := strings.ToLower(val)
	if idx := strings.IndexByte(lv, ','); idx >= 0 {
		lv = lv[:idx]
	}
	return strings.Contains(lv, "geforce-sriov-guest-tools") ||
		strings.HasSuffix(lv, "/guest-tools.iso") ||
		lv == "guest-tools.iso"
}

// SaveVMBackup writes a timestamped backup under /var/lib/geforce-sriov/vm-backups/
// before any VM definition is modified. Existing backup files are never overwritten.
func SaveVMBackup(h sys.Host, manager, id, ext string, data []byte) (string, error) {
	bdir := h.RootPath("var", "lib", "geforce-sriov", "vm-backups")
	if err := h.MkdirAll(bdir, 0o700); err != nil {
		return "", fmt.Errorf("create VM backup directory %s: %w", bdir, err)
	}
	stamp := h.Now().UTC().Format("20060102T150405Z")
	safeID := sanitizeBackupName(id)
	base := fmt.Sprintf("%s-%s-%s.%s", manager, safeID, stamp, ext)
	out := filepath.Join(bdir, base)
	for seq := 2; seq < 1000; seq++ {
		if _, err := h.Stat(out); errors.Is(err, fs.ErrNotExist) {
			break
		}
		out = filepath.Join(bdir, fmt.Sprintf("%s-%s-%s-%d.%s", manager, safeID, stamp, seq, ext))
	}
	if _, err := h.Stat(out); err == nil {
		return "", fmt.Errorf("backup file collision at %s", out)
	}
	if err := h.AtomicWriteFile(out, data, 0o600); err != nil {
		return "", fmt.Errorf("write VM backup %s: %w", out, err)
	}
	return out, nil
}

// RestoreCommand returns the exact shell command to restore a VM backup.
func RestoreCommand(kind HypervisorKind, id, backupPath string) string {
	switch kind {
	case HypervisorProxmox:
		return fmt.Sprintf("cp %s /etc/pve/qemu-server/%s.conf", backupPath, id)
	case HypervisorLibvirt:
		return fmt.Sprintf("virsh define %s", backupPath)
	default:
		return ""
	}
}

func sanitizeBackupName(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "vm"
	}
	return b.String()
}

// CardVFs describes a physical GPU and its live SR-IOV virtual functions from sysfs.
type CardVFs struct {
	PF     devices.BDF
	Device devices.Device
	VFs    []devices.BDF
}

// VGPUOffer represents one vGPU profile offered by a GPU.
type VGPUOffer struct {
	ID          int
	Name        string
	VRAMMiB     int
	MaxPerCard  int
	Available   int
	Description string
	IsDefault   bool
	FromXML     bool
}

// DiscoverCards reads the selected GPUs (or all NVIDIA PFs if cfg.BDFs is empty)
// and enumerates their active SR-IOV VFs from sysfs.
func DiscoverCards(h sys.Host, cfg config.Config) []CardVFs {
	pfs := append([]devices.BDF(nil), cfg.BDFs...)
	if len(pfs) == 0 {
		pfs = scanNVIDIAPFs(h)
	}
	cards := make([]CardVFs, 0, len(pfs))
	for _, pf := range pfs {
		vfs := ReadPFVFs(h, pf)
		dev := readPCIDevice(h, pf)
		cards = append(cards, CardVFs{
			PF:     pf,
			Device: dev,
			VFs:    vfs,
		})
	}
	return cards
}

func scanNVIDIAPFs(h sys.Host) []devices.BDF {
	entries, err := h.ReadDir(h.SysfsPath("bus", "pci", "devices"))
	if err != nil {
		return nil
	}
	var out []devices.BDF
	for _, e := range entries {
		bdf, err := devices.ParseStrictBDF(e.Name())
		if err != nil || bdf.Func != 0 {
			continue
		}
		// Skip VFs (they have a physfn symlink).
		if _, err := h.Lstat(h.SysfsPath("bus", "pci", "devices", e.Name(), "physfn")); err == nil {
			continue
		}
		vendor, err := sys.ReadTrimmed(h, h.SysfsPath("bus", "pci", "devices", e.Name(), "vendor"))
		if err != nil {
			continue
		}
		v, err := strconv.ParseUint(vendor, 0, 16)
		if err != nil || v != devices.VendorNVIDIA {
			continue
		}
		out = append(out, bdf)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Compare(out[j]) < 0 })
	return out
}

func readPCIDevice(h sys.Host, pf devices.BDF) devices.Device {
	raw, err := sys.ReadTrimmed(h, h.SysfsPath("bus", "pci", "devices", pf.String(), "device"))
	if err != nil {
		return devices.Device{}
	}
	id, err := strconv.ParseUint(raw, 0, 16)
	if err != nil {
		return devices.Device{}
	}
	return devices.Entry(uint16(id))
}

// ReadPFVFs returns the active SR-IOV VFs of pf ordered by virtfn index.
func ReadPFVFs(h sys.Host, pf devices.BDF) []devices.BDF {
	pfDir := h.SysfsPath("bus", "pci", "devices", pf.String())
	entries, err := h.ReadDir(pfDir)
	if err != nil {
		return nil
	}
	type indexedVF struct {
		idx int
		bdf devices.BDF
	}
	var found []indexedVF
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "virtfn") {
			continue
		}
		idx, err := strconv.Atoi(strings.TrimPrefix(name, "virtfn"))
		if err != nil || idx < 0 {
			continue
		}
		target, err := h.Readlink(filepath.Join(pfDir, name))
		if err != nil {
			continue
		}
		bdf, err := devices.ParseBDF(filepath.Base(target))
		if err != nil {
			continue
		}
		found = append(found, indexedVF{idx: idx, bdf: bdf})
	}
	sort.Slice(found, func(i, j int) bool { return found[i].idx < found[j].idx })
	out := make([]devices.BDF, len(found))
	for i, f := range found {
		out[i] = f.bdf
	}
	return out
}

// ReadVFDriver returns the bound kernel driver name for a PCI device, or "".
func ReadVFDriver(h sys.Host, bdf devices.BDF) string {
	target, err := h.Readlink(h.SysfsPath("bus", "pci", "devices", bdf.String(), "driver"))
	if err != nil {
		return ""
	}
	return filepath.Base(target)
}

// ReadVFCurrentType returns the active vGPU type ID in sysfs for vf, or 0.
func ReadVFCurrentType(h sys.Host, vf devices.BDF) int {
	s, err := sys.ReadTrimmed(h, h.SysfsPath("bus", "pci", "devices", vf.String(), "nvidia", "current_vgpu_type"))
	if err != nil || s == "" {
		return 0
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// WriteVFCurrentType writes typeID to the VF's sysfs nvidia/current_vgpu_type.
func WriteVFCurrentType(h sys.Host, vf devices.BDF, typeID int) error {
	p := h.SysfsPath("bus", "pci", "devices", vf.String(), "nvidia", "current_vgpu_type")
	return h.WriteFile(p, []byte(strconv.Itoa(typeID)+"\n"), 0o644)
}

// ReadVFPowerControl returns the runtime PM control value ("on" / "auto") for vf.
func ReadVFPowerControl(h sys.Host, vf devices.BDF) string {
	s, _ := sys.ReadTrimmed(h, h.SysfsPath("bus", "pci", "devices", vf.String(), "power", "control"))
	return s
}

// WriteVFPowerOn sets power/control=on on vf so it does not runtime-suspend.
func WriteVFPowerOn(h sys.Host, vf devices.BDF) error {
	p := h.SysfsPath("bus", "pci", "devices", vf.String(), "power", "control")
	return h.WriteFile(p, []byte("on\n"), 0o644)
}

// ReadVFParams returns the trimmed contents of nvidia/vgpu_params for vf, or "".
func ReadVFParams(h sys.Host, vf devices.BDF) string {
	s, _ := sys.ReadTrimmed(h, h.SysfsPath("bus", "pci", "devices", vf.String(), "nvidia", "vgpu_params"))
	return s
}

// WriteVFParams writes payload (with mandatory trailing newline) to vf's nvidia/vgpu_params.
func WriteVFParams(h sys.Host, vf devices.BDF, payload string) error {
	payload = strings.TrimSpace(payload)
	if payload == "" {
		return nil
	}
	p := h.SysfsPath("bus", "pci", "devices", vf.String(), "nvidia", "vgpu_params")
	return h.WriteFile(p, []byte(payload+"\n"), 0o644)
}

// ReadDefaultVGPUParams returns the live nvidia_vgpu_vfio module default_vgpu_params
// sysfs parameter value and whether the parameter file exists.
func ReadDefaultVGPUParams(h sys.Host) (string, bool) {
	p := h.SysfsPath("module", "nvidia_vgpu_vfio", "parameters", "default_vgpu_params")
	if _, err := h.Stat(p); err != nil {
		return "", false
	}
	s, err := sys.ReadTrimmed(h, p)
	if err != nil {
		return "", true
	}
	return s, true
}

const (
	ovmfMMIO64ThresholdBytes = uint64(16) << 30 // 16 GiB
	ovmfMMIO64ThresholdMiB   = uint64(16) * 1024
	ovmfMMIO64Arg            = "-fw_cfg name=opt/ovmf/X-PciMmio64Mb,string=65536"
)

// ReadVFBAR1Size returns the VF's BAR1 size in bytes from sysfs `resource`
// (line index 1), or 0 if unavailable.
func ReadVFBAR1Size(h sys.Host, vf devices.BDF) uint64 {
	if h == nil || vf == (devices.BDF{}) {
		return 0
	}
	raw, err := h.ReadFile(h.SysfsPath("bus", "pci", "devices", vf.String(), "resource"))
	if err != nil {
		return 0
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(lines) < 2 {
		return 0
	}
	fields := strings.Fields(lines[1])
	if len(fields) < 2 {
		return 0
	}
	start, err1 := strconv.ParseUint(fields[0], 0, 64)
	end, err2 := strconv.ParseUint(fields[1], 0, 64)
	if err1 != nil || err2 != nil || (start == 0 && end == 0) || end < start {
		return 0
	}
	return end - start + 1
}

// VFNeedsOVMFMMIO64 reports whether the target GPU's configured vf_bar1 or
// live sysfs VF BAR1 size is >= 16 GiB, requiring an expanded OVMF 64-bit
// PCI MMIO aperture (opt/ovmf/X-PciMmio64Mb).
func VFNeedsOVMFMMIO64(h sys.Host, cfg config.Config, pf, vf devices.BDF) bool {
	if pf != (devices.BDF{}) {
		if _, sizeMiB, err := config.NormalizeVFBAR1(cfg.VFBAR1For(pf)); err == nil && sizeMiB >= ovmfMMIO64ThresholdMiB {
			return true
		}
	}
	return ReadVFBAR1Size(h, vf) >= ovmfMMIO64ThresholdBytes
}

func vmHasMultipleVFsAfter(vm *VMInfo, vf devices.BDF) bool {
	if vm == nil {
		return false
	}
	count := 0
	hasVF := false
	for _, a := range vm.HostPCIs {
		count++
		if vf != (devices.BDF{}) && a.VF == vf {
			hasVF = true
		}
	}
	if vf != (devices.BDF{}) && !hasVF {
		count++
	}
	return count >= 2
}

func mmio64Reason(largeBAR1, multiVF bool) string {
	switch {
	case largeBAR1 && multiVF:
		return "multiple VFs and VF BAR1 >= 16 GiB"
	case multiVF:
		return "multiple VFs attached"
	default:
		return "VF BAR1 >= 16 GiB"
	}
}

// FormatProxmoxMMIO64Cmd returns the exact `qm set <VMID> --args '...'` command
// to add opt/ovmf/X-PciMmio64Mb=65536 while preserving any existing `args:` value.
func FormatProxmoxMMIO64Cmd(vmid, existingArgs string) string {
	if vmid == "" {
		vmid = "<VMID>"
	}
	existing := strings.TrimSpace(existingArgs)
	if existing == "" {
		return fmt.Sprintf("qm set %s --args '%s'", vmid, ovmfMMIO64Arg)
	}
	escaped := strings.ReplaceAll(existing, "'", `'\''`)
	return fmt.Sprintf("qm set %s --args '%s %s'", vmid, escaped, ovmfMMIO64Arg)
}

// FormatOVMFMMIO64Warning returns an actionable warning/hint when OVMF 64-bit
// MMIO expansion (X-PciMmio64Mb) is missing on a VM with >= 16 GiB VF BAR1 or
// multiple VFs.
func FormatOVMFMMIO64Warning(kind HypervisorKind, vm *VMInfo, reason string) string {
	id := "<VM>"
	existingArgs := ""
	if vm != nil {
		if vm.ID != "" {
			id = vm.ID
		}
		existingArgs = vm.QEMUArgs
	}
	switch kind {
	case HypervisorProxmox:
		if id == "<VM>" {
			id = "<VMID>"
		}
		return fmt.Sprintf(
			"VM '%s' has %s but lacks OVMF 64-bit MMIO window (X-PciMmio64Mb); expand it with: %s",
			id, reason, FormatProxmoxMMIO64Cmd(id, existingArgs),
		)
	case HypervisorLibvirt:
		return fmt.Sprintf(
			"VM '%s' has %s but lacks OVMF 64-bit MMIO window (X-PciMmio64Mb); add xmlns:qemu='http://libvirt.org/schemas/domain/qemu/1.0' to <domain> and <qemu:commandline><qemu:arg value='-fw_cfg'/><qemu:arg value='name=opt/ovmf/X-PciMmio64Mb,string=65536'/></qemu:commandline>",
			id, reason,
		)
	default:
		return fmt.Sprintf(
			"VM '%s' has %s but lacks OVMF 64-bit MMIO window (X-PciMmio64Mb); add to QEMU command line: %s",
			id, reason, ovmfMMIO64Arg,
		)
	}
}

// FormatOVMFMMIO64Snippet returns a copy-pasteable hypervisor snippet to configure
// OVMF's 64-bit MMIO window (X-PciMmio64Mb=65536).
func FormatOVMFMMIO64Snippet(kind HypervisorKind, vm *VMInfo) string {
	switch kind {
	case HypervisorProxmox:
		vmid := "<VMID>"
		existingArgs := ""
		if vm != nil {
			if vm.ID != "" {
				vmid = vm.ID
			}
			existingArgs = vm.QEMUArgs
		}
		return fmt.Sprintf("# OVMF 64-bit MMIO window hint (for >= 16 GiB VF BAR1 or multi-VF):\n%s\n",
			FormatProxmoxMMIO64Cmd(vmid, existingArgs))
	case HypervisorLibvirt:
		return "# OVMF 64-bit MMIO window hint (for >= 16 GiB VF BAR1 or multi-VF):\n" +
			"# Add xmlns:qemu='http://libvirt.org/schemas/domain/qemu/1.0' on <domain> and inside <domain>:\n" +
			"<qemu:commandline>\n" +
			"  <qemu:arg value='-fw_cfg'/>\n" +
			"  <qemu:arg value='name=opt/ovmf/X-PciMmio64Mb,string=65536'/>\n" +
			"</qemu:commandline>\n"
	default:
		return fmt.Sprintf("# OVMF 64-bit MMIO window hint (for >= 16 GiB VF BAR1 or multi-VF):\n%s\n", ovmfMMIO64Arg)
	}
}

// PlannedTypeForVF resolves the configured vGPU type for vf on pf.
// Order: vf_types.<pf>[vfIndex] -> type.<pf> -> global type -> live sysfs type -> 0.
func PlannedTypeForVF(h sys.Host, cfg config.Config, card CardVFs, vf devices.BDF) int {
	vfTypes := cfg.VFTypesFor(card.PF)
	for i, candidate := range card.VFs {
		if candidate == vf {
			if i < len(vfTypes) && vfTypes[i] > 0 {
				return vfTypes[i]
			}
			break
		}
	}
	if t := cfg.TypeFor(card.PF); t > 0 {
		return t
	}
	if t := ReadVFCurrentType(h, vf); t > 0 {
		return t
	}
	offers := ListOfferedTypes(h, cfg, card)
	for _, o := range offers {
		if o.IsDefault {
			return o.ID
		}
	}
	if len(offers) > 0 {
		return offers[0].ID
	}
	return 0
}

// ListOfferedTypes returns the vGPU profiles offered for a card, combining sysfs
// `mdev_supported_types/nvidia-*` (and/or `creatable_vgpu_types`) with metadata
// from `/etc/geforce-sriov/vgpuConfig.xml`, `/var/lib/geforce-sriov/vgpuConfig.xml`,
// or stock `vgpuConfig.xml`.
func ListOfferedTypes(h sys.Host, cfg config.Config, card CardVFs) []VGPUOffer {
	xmlInfo := loadVGPUConfigTypesForCard(h, card)
	byID := make(map[int]VGPUOffer)

	// 1. Read mdev_supported_types from first available VF (or PF).
	probeDirs := make([]string, 0, len(card.VFs)+1)
	for _, vf := range card.VFs {
		probeDirs = append(probeDirs, h.SysfsPath("bus", "pci", "devices", vf.String(), "mdev_supported_types"))
	}
	probeDirs = append(probeDirs, h.SysfsPath("bus", "pci", "devices", card.PF.String(), "mdev_supported_types"))

	for _, dir := range probeDirs {
		entries, err := h.ReadDir(dir)
		if err != nil || len(entries) == 0 {
			continue
		}
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), "nvidia-") {
				continue
			}
			id, err := strconv.Atoi(strings.TrimPrefix(e.Name(), "nvidia-"))
			if err != nil || id <= 0 {
				continue
			}
			tdir := filepath.Join(dir, e.Name())
			name, _ := sys.ReadTrimmed(h, filepath.Join(tdir, "name"))
			desc, _ := sys.ReadTrimmed(h, filepath.Join(tdir, "description"))
			availStr, _ := sys.ReadTrimmed(h, filepath.Join(tdir, "available_instances"))
			avail, _ := strconv.Atoi(availStr)
			offer := VGPUOffer{
				ID:          id,
				Name:        name,
				Description: desc,
				Available:   avail,
				VRAMMiB:     parseVRAMFromDesc(desc),
				MaxPerCard:  parseMaxInstancesFromDesc(desc),
			}
			if meta, ok := xmlInfo[id]; ok {
				if offer.Name == "" {
					offer.Name = meta.Name
				}
				if offer.VRAMMiB == 0 {
					offer.VRAMMiB = meta.VRAMMiB
				}
				if offer.MaxPerCard == 0 {
					offer.MaxPerCard = meta.MaxPerCard
				}
			}
			byID[id] = offer
		}
		if len(byID) > 0 {
			break
		}
	}

	// 2. Fallback: read creatable_vgpu_types / supported_vgpu_types text tables
	// (on VFIO-v2 / R620 hosts, these live under <vf>/nvidia/creatable_vgpu_types).
	if len(byID) == 0 {
		candidates := make([]string, 0, len(card.VFs)*2+2)
		for _, vf := range card.VFs {
			candidates = append(candidates,
				h.SysfsPath("bus", "pci", "devices", vf.String(), "nvidia", "creatable_vgpu_types"),
				h.SysfsPath("bus", "pci", "devices", vf.String(), "nvidia", "supported_vgpu_types"),
			)
		}
		candidates = append(candidates,
			h.SysfsPath("bus", "pci", "devices", card.PF.String(), "nvidia", "creatable_vgpu_types"),
			h.SysfsPath("bus", "pci", "devices", card.PF.String(), "nvidia", "supported_vgpu_types"),
		)
		for _, p := range candidates {
			data, err := h.ReadFile(p)
			if err != nil {
				continue
			}
			for _, offer := range parseSysfsVGPUList(string(data), xmlInfo) {
				byID[offer.ID] = offer
			}
			if len(byID) > 0 {
				break
			}
		}
	}

	// 3. Fallback: if sysfs is empty, show profiles from vgpuConfig.xml.
	// When VFs already have current_vgpu_type configured, the host IS activated
	// (NVIDIA clears creatable_vgpu_types on assigned VFs), so do not tag them as
	// unactivated/planned.
	if len(byID) == 0 {
		vfAssigned := false
		for _, vf := range card.VFs {
			if cur, err := sys.ReadTrimmed(h, h.SysfsPath("bus", "pci", "devices", vf.String(), "nvidia", "current_vgpu_type")); err == nil {
				if id, err := strconv.Atoi(cur); err == nil && id > 0 {
					vfAssigned = true
					break
				}
			}
		}
		for id, offer := range xmlInfo {
			offer.FromXML = !vfAssigned
			byID[id] = offer
		}
	}

	offers := make([]VGPUOffer, 0, len(byID))
	for _, o := range byID {
		offers = append(offers, o)
	}
	sort.Slice(offers, func(i, j int) bool { return offers[i].ID < offers[j].ID })

	// Mark default type (configured type.<pf> first, else D167 largest Q-series fitting VFsFor).
	cfgType := cfg.TypeFor(card.PF)
	if cfgType > 0 {
		for i := range offers {
			if offers[i].ID == cfgType {
				offers[i].IsDefault = true
				return offers
			}
		}
	}
	wantVFs := cfg.VFsFor(card.PF)
	if card.Device.ID != 0 {
		if ceil := card.Device.Generation.VFCeiling(); ceil > 0 && wantVFs > ceil {
			wantVFs = ceil
		}
	}
	bestIdx := -1
	for i, o := range offers {
		if !isNonMIGQTypeName(o.Name) {
			continue
		}
		if o.MaxPerCard > 0 && o.MaxPerCard >= wantVFs {
			if bestIdx < 0 || o.VRAMMiB > offers[bestIdx].VRAMMiB {
				bestIdx = i
			}
		}
	}
	if bestIdx < 0 {
		// Fallback to smallest Q type.
		for i, o := range offers {
			if !isNonMIGQTypeName(o.Name) {
				continue
			}
			if bestIdx < 0 || (o.VRAMMiB > 0 && (offers[bestIdx].VRAMMiB == 0 || o.VRAMMiB < offers[bestIdx].VRAMMiB)) {
				bestIdx = i
			}
		}
	}
	if bestIdx >= 0 {
		offers[bestIdx].IsDefault = true
	}
	return offers
}

// isNonMIGQTypeName reports whether name is a non-MIG Q-series vGPU profile
// (matching driver.IsQTypeName: ends in "<digit>Q" and not "-<digits>-<digits>Q").
func isNonMIGQTypeName(name string) bool {
	if len(name) < 2 || name[len(name)-1] != 'Q' {
		return false
	}
	prev := name[len(name)-2]
	if prev < '0' || prev > '9' {
		return false
	}
	lastDash := strings.LastIndexByte(name, '-')
	if lastDash <= 0 {
		return true
	}
	before := name[:lastDash]
	seg := before
	if prevDash := strings.LastIndexByte(before, '-'); prevDash >= 0 {
		seg = before[prevDash+1:]
	}
	if seg == "" {
		return true
	}
	for i := 0; i < len(seg); i++ {
		if seg[i] < '0' || seg[i] > '9' {
			return true
		}
	}
	return false
}

func parseVRAMFromDesc(desc string) int {
	// NVIDIA sysfs description includes "framebuffer=4096M" or "framebuffer=4G".
	for _, tok := range strings.FieldsFunc(desc, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' }) {
		k, v, ok := strings.Cut(tok, "=")
		if !ok || strings.ToLower(k) != "framebuffer" {
			continue
		}
		v = strings.TrimSpace(v)
		if strings.HasSuffix(v, "M") || strings.HasSuffix(v, "m") {
			if n, err := strconv.Atoi(v[:len(v)-1]); err == nil {
				return n
			}
		}
		if strings.HasSuffix(v, "G") || strings.HasSuffix(v, "g") {
			if n, err := strconv.Atoi(v[:len(v)-1]); err == nil {
				return n * 1024
			}
		}
	}
	return 0
}

func parseMaxInstancesFromDesc(desc string) int {
	for _, tok := range strings.FieldsFunc(desc, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' }) {
		k, v, ok := strings.Cut(tok, "=")
		if !ok || strings.ToLower(k) != "max_instance" {
			continue
		}
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	}
	return 0
}

func parseSysfsVGPUList(text string, xmlInfo map[int]VGPUOffer) []VGPUOffer {
	var out []VGPUOffer
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "ID") {
			continue
		}
		var idStr, name string
		if left, right, hasColon := strings.Cut(line, ":"); hasColon {
			idStr = strings.TrimPrefix(strings.TrimSpace(left), "nvidia-")
			name = strings.TrimSpace(right)
		} else {
			fields := strings.Fields(line)
			if len(fields) == 0 {
				continue
			}
			idStr = strings.TrimPrefix(fields[0], "nvidia-")
			if len(fields) >= 2 {
				name = strings.Join(fields[1:], " ")
			}
		}
		id, err := strconv.Atoi(idStr)
		if err != nil || id <= 0 {
			continue
		}
		offer := VGPUOffer{ID: id, Name: name}
		if meta, ok := xmlInfo[id]; ok {
			if offer.Name == "" {
				offer.Name = meta.Name
			}
			offer.VRAMMiB = meta.VRAMMiB
			offer.MaxPerCard = meta.MaxPerCard
		}
		out = append(out, offer)
	}
	return out
}

type xmlVGPUType struct {
	ID          string `xml:"id,attr"`
	Name        string `xml:"name,attr"`
	Framebuffer string `xml:"framebuffer"`
	ProfileSize string `xml:"profileSize"`
	MaxInst     string `xml:"max_instance"`
}

type xmlPGPU struct {
	DevIDs []struct {
		DeviceID    string `xml:"deviceId,attr"`
		SubsystemID string `xml:"subsystemId,attr"`
	} `xml:"devId"`
	Supported []struct {
		ID       string `xml:"id,attr"`
		VgpuID   string `xml:"vgpuId,attr"`
		Count    string `xml:"count,attr"`
		MaxVgpus string `xml:"maxVgpus"`
	} `xml:"supportedVgpu"`
}

type xmlVGPUConfig struct {
	// Real NVIDIA vgpuConfig.xml places <vgpuType> and <pgpu> directly under <vgpuconfig>.
	DirectTypes []xmlVGPUType `xml:"vgpuType"`
	DirectPGPUs []xmlPGPU     `xml:"pgpu"`
	// Also accept wrapped forms used in minimal synthetic fixtures.
	VgpuTypes struct {
		Types []xmlVGPUType `xml:"vgpuType"`
	} `xml:"vgpuTypes"`
	PGPUs struct {
		PGPUs []xmlPGPU `xml:"pgpu"`
	} `xml:"pgpus"`
}

func loadVGPUConfigTypesForCard(h sys.Host, card CardVFs) map[int]VGPUOffer {
	out := make(map[int]VGPUOffer)
	paths := []string{
		h.RootPath("etc", "geforce-sriov", "vgpuConfig.xml"),
		h.RootPath("var", "lib", "geforce-sriov", "vgpuConfig.xml"),
		h.RootPath("usr", "share", "nvidia", "vgpu", "vgpuConfig.xml"),
	}
	var data []byte
	for _, p := range paths {
		if b, err := h.ReadFile(p); err == nil {
			data = b
			break
		}
	}
	if len(data) == 0 {
		return out
	}
	var parsed xmlVGPUConfig
	if err := xml.Unmarshal(data, &parsed); err != nil {
		return out
	}

	allTypes := append([]xmlVGPUType(nil), parsed.DirectTypes...)
	allTypes = append(allTypes, parsed.VgpuTypes.Types...)
	allPGPUs := append([]xmlPGPU(nil), parsed.DirectPGPUs...)
	allPGPUs = append(allPGPUs, parsed.PGPUs.PGPUs...)

	targetDev := uint16(0)
	if card.Device.ID != 0 {
		targetDev = card.Device.Generation.Target().Device
	}
	wantSubsys := readCardPresentedSubsystem(h, card.PF)

	// Collect allowed type IDs and max instance counts from matching <pgpu> sections.
	// Priority: exact card subsystem from vgpud-type-table.env (handles mixed-VRAM
	// cards of the same generation), else geforce-sriov scaled entries
	// (subsystemId 0x1000..0x10ff), else stock DC fallback entries.
	hasDevIDFilter := false
	var exactSubPGPUs, scaledPGPUs, fallbackPGPUs []xmlPGPU
	for _, pgpu := range allPGPUs {
		if len(pgpu.DevIDs) > 0 {
			hasDevIDFilter = true
		}
		if targetDev != 0 && len(pgpu.DevIDs) > 0 {
			matched := false
			isExact := false
			isScaled := false
			for _, d := range pgpu.DevIDs {
				if v, err := strconv.ParseUint(strings.TrimSpace(d.DeviceID), 0, 32); err == nil && uint16(v) == targetDev {
					matched = true
					if ss, err := strconv.ParseUint(strings.TrimSpace(d.SubsystemID), 0, 32); err == nil {
						if wantSubsys != 0 && uint16(ss) == wantSubsys {
							isExact = true
						}
						if ss >= 0x1000 && ss <= 0x10ff {
							isScaled = true
						}
					}
				}
			}
			if !matched {
				continue
			}
			if isExact {
				exactSubPGPUs = append(exactSubPGPUs, pgpu)
			} else if isScaled {
				scaledPGPUs = append(scaledPGPUs, pgpu)
			} else {
				fallbackPGPUs = append(fallbackPGPUs, pgpu)
			}
		} else {
			fallbackPGPUs = append(fallbackPGPUs, pgpu)
		}
	}
	chosenPGPUs := exactSubPGPUs
	if len(chosenPGPUs) == 0 {
		chosenPGPUs = scaledPGPUs
	}
	if len(chosenPGPUs) == 0 {
		chosenPGPUs = fallbackPGPUs
	}

	maxFromPGPU := make(map[int]int)
	matchedAnyPGPU := len(chosenPGPUs) > 0
	for _, pgpu := range chosenPGPUs {
		for _, sv := range pgpu.Supported {
			rawID := strings.TrimSpace(sv.VgpuID)
			if rawID == "" {
				rawID = strings.TrimSpace(sv.ID)
			}
			n, err := strconv.ParseInt(rawID, 0, 64)
			if err != nil || n <= 0 {
				continue
			}
			id := int(n)
			cntStr := strings.TrimSpace(sv.MaxVgpus)
			if cntStr == "" {
				cntStr = strings.TrimSpace(sv.Count)
			}
			cnt, _ := strconv.Atoi(cntStr)
			if cnt > maxFromPGPU[id] {
				maxFromPGPU[id] = cnt
			} else if _, exists := maxFromPGPU[id]; !exists {
				maxFromPGPU[id] = cnt
			}
		}
	}

	for _, t := range allTypes {
		n, err := strconv.ParseInt(strings.TrimSpace(t.ID), 0, 64)
		if err != nil || n <= 0 {
			continue
		}
		id := int(n)
		if targetDev != 0 && hasDevIDFilter && matchedAnyPGPU {
			if _, allowed := maxFromPGPU[id]; !allowed {
				continue
			}
		}
		fbBytes, _ := strconv.ParseUint(strings.TrimSpace(t.ProfileSize), 0, 64)
		if fbBytes == 0 {
			fbBytes, _ = strconv.ParseUint(strings.TrimSpace(t.Framebuffer), 0, 64)
		}
		fbMiB := int(fbBytes / (1024 * 1024))
		maxInst, _ := strconv.Atoi(strings.TrimSpace(t.MaxInst))
		if c, ok := maxFromPGPU[id]; ok && c > 0 {
			maxInst = c
		}
		out[id] = VGPUOffer{
			ID:         id,
			Name:       strings.TrimSpace(t.Name),
			VRAMMiB:    fbMiB,
			MaxPerCard: maxInst,
		}
	}
	return out
}

// readCardPresentedSubsystem looks up GEFORCE_SRIOV_SUBSYSTEM_<pf> in
// /var/lib/geforce-sriov/vgpud-type-table.env so mixed-VRAM cards of the same
// generation select their own scaled <pgpu> section. Returns 0 if unavailable.
func readCardPresentedSubsystem(h sys.Host, pf devices.BDF) uint16 {
	if pf == (devices.BDF{}) {
		return 0
	}
	data, err := h.ReadFile(h.RootPath("var", "lib", "geforce-sriov", "vgpud-type-table.env"))
	if err != nil {
		return 0
	}
	wantKey := "GEFORCE_SRIOV_SUBSYSTEM_" + pf.EnvSuffix()
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) != wantKey {
			continue
		}
		n, err := strconv.ParseUint(strings.TrimSpace(v), 0, 32)
		if err == nil && n > 0 && n <= 0xffff {
			return uint16(n)
		}
	}
	return 0
}

// PolicyCheckResult holds the warnings produced by CheckVFAttachPolicy.
type PolicyCheckResult struct {
	Warnings []string
}

// CheckVFAttachPolicy enforces safety-critical refusals while converting
// homelab-flexible conditions (stopped-VM VF sharing, over-provisioning,
// non-q35 machine, SeaBIOS) into clear warnings + proceed (BLOAT-AUDIT §3.2).
func CheckVFAttachPolicy(target *VMDetail, allVMs []VMInfo, card CardVFs, vf devices.BDF) (PolicyCheckResult, error) {
	var res PolicyCheckResult

	if target.Running {
		return res, fmt.Errorf("VM '%s' is running; stop it before changing PCI devices", target.ID)
	}
	if target.IsTemplate {
		return res, fmt.Errorf("VM '%s' is a template; clone it first and attach the VF to the clone", target.ID)
	}

	// Check VF conflicts against every other VM.
	cardVFs := make(map[devices.BDF]bool, len(card.VFs))
	for _, v := range card.VFs {
		cardVFs[v] = true
	}
	vmsUsingCard := make(map[string]bool)
	vmsUsingCard[target.ID] = true

	for _, other := range allVMs {
		if other.ID == target.ID && other.Hypervisor == target.Hypervisor {
			continue
		}
		for _, a := range other.HostPCIs {
			if cardVFs[a.VF] {
				vmsUsingCard[other.ID] = true
			}
			if a.VF != vf {
				continue
			}
			// Hard safety refusal: another RUNNING VM holds this VF!
			if other.Running {
				return res, fmt.Errorf("VF %s is currently in use by running VM '%s'; stop it or pick another VF", vf, other.ID)
			}
			// Homelab flexibility: stopped VM sharing is a warning, never a refusal!
			res.Warnings = append(res.Warnings, fmt.Sprintf(
				"WARNING: VF %s is also referenced by stopped VM '%s' (cold standby / dual-boot); do not run both VMs at the same time",
				vf, other.ID,
			))
		}
	}

	// Over-provisioning check: warn + proceed.
	if len(card.VFs) > 0 && len(vmsUsingCard) > len(card.VFs) {
		res.Warnings = append(res.Warnings, fmt.Sprintf(
			"WARNING: GPU %s has %d VFs but %d VMs reference them (over-provisioned); at most %d can run simultaneously",
			card.PF, len(card.VFs), len(vmsUsingCard), len(card.VFs),
		))
	}

	// Machine type / firmware advisories: warn + proceed.
	if !IsQ35Machine(target.Machine) {
		m := target.Machine
		if m == "" {
			m = "default/i440fx"
		}
		res.Warnings = append(res.Warnings, fmt.Sprintf(
			"WARNING: VM '%s' uses machine type %q (not q35); PCIe vGPU works best with q35 + OVMF firmware",
			target.ID, m,
		))
	}
	if !IsOVMFBIOS(target.BIOS) {
		res.Warnings = append(res.Warnings, fmt.Sprintf(
			"WARNING: VM '%s' is not using OVMF/UEFI firmware; OVMF is recommended (required for Windows guests)",
			target.ID,
		))
	}

	return res, nil
}
