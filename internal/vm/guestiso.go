package vm

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const (
	// DefaultGuestISOPath is the default combined guest-tools ISO path on non-Proxmox hosts.
	DefaultGuestISOPath = "/var/lib/geforce-sriov/guest-tools.iso"
	// GuestToolsISOName is the ISO filename placed in Proxmox ISO storage.
	GuestToolsISOName = "geforce-sriov-guest-tools.iso"
	// GuestToolsRecordFile records the placed ISO volume ID and filesystem path.
	GuestToolsRecordFile = "/var/lib/geforce-sriov/guest-tools.rec"
)

// GuestDriverFile describes an optional extracted NVIDIA guest driver installer
// to bundle into the combined guest-tools ISO.
type GuestDriverFile struct {
	Path    string
	Version string
	SHA256  string // computed via sys.FileSHA256 if empty
}

// BuildISOOpts configures combined guest-tools ISO generation.
type BuildISOOpts struct {
	GuestToolsDir string
	LinuxDriver   *GuestDriverFile
	WindowsDriver *GuestDriverFile
	OutputPath    string // optional override; resolved via LocateGuestISO when empty
	Storage       string // optional Proxmox storage override
}

// GuestISOLocation describes where the guest-tools ISO lives on this host.
type GuestISOLocation struct {
	Proxmox bool
	Storage string
	VolID   string // e.g. "local:iso/geforce-sriov-guest-tools.iso" on Proxmox
	Path    string // host filesystem path
}

// VMRef returns the ISO reference a hypervisor VM config should use
// (Proxmox volume ID on Proxmox, filesystem path elsewhere).
func (l GuestISOLocation) VMRef() string {
	if l.Proxmox && l.VolID != "" {
		return l.VolID
	}
	return l.Path
}

// BuildISOResult summarizes a completed combined guest-tools ISO build.
type BuildISOResult struct {
	Location     GuestISOLocation
	SHA256       string
	Tool         string // "xorriso" or "genisoimage"
	ManifestText string
}

// ListProxmoxISOStorages returns Proxmox storage names configured to hold ISO
// images, querying `pvesm status --content iso` first and falling back to
// parsing `/etc/pve/storage.cfg`.
func ListProxmoxISOStorages(ctx context.Context, h sys.Host) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}

	if _, err := h.LookPath("pvesm"); err == nil {
		if res, err := h.Run(ctx, "pvesm", "status", "--content", "iso"); err == nil && res.ExitCode == 0 {
			for i, raw := range strings.Split(res.Stdout, "\n") {
				if i == 0 {
					continue
				}
				fields := strings.Fields(raw)
				if len(fields) > 0 && !strings.EqualFold(fields[0], "Name") {
					add(fields[0])
				}
			}
		}
	}

	if len(out) == 0 {
		if data, err := h.ReadFile(h.RootPath("etc", "pve", "storage.cfg")); err == nil {
			for _, name := range parseProxmoxStorageCfgISO(string(data)) {
				add(name)
			}
		}
	}

	return out
}

func parseProxmoxStorageCfgISO(raw string) []string {
	var out []string
	var curName string
	var curHasISO bool
	var curDisabled bool
	flush := func() {
		if curName != "" && curHasISO && !curDisabled {
			out = append(out, curName)
		}
		curName = ""
		curHasISO = false
		curDisabled = false
	}

	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		// New stanza header starts at column 0: "<type>: <name>"
		if line[0] != ' ' && line[0] != '\t' {
			flush()
			if _, after, ok := strings.Cut(trimmed, ":"); ok {
				curName = strings.TrimSpace(after)
			}
			continue
		}
		if curName == "" {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "disable":
			curDisabled = true
		case "content":
			if len(fields) >= 2 {
				for _, tok := range strings.Split(fields[1], ",") {
					if strings.TrimSpace(tok) == "iso" {
						curHasISO = true
					}
				}
			}
		}
	}
	flush()
	return out
}

func formatISOStorageHint(ctx context.Context, h sys.Host) string {
	avail := ListProxmoxISOStorages(ctx, h)
	if len(avail) == 0 {
		return ""
	}
	return fmt.Sprintf(" (available ISO storages: %s)", strings.Join(avail, ", "))
}

// LocateGuestISO resolves the guest-tools ISO storage location for this host.
func LocateGuestISO(ctx context.Context, h sys.Host, cfg config.Config, storageOverride string) (GuestISOLocation, error) {
	isPVE := isProxmoxHost(h)
	if !isPVE && storageOverride == "" {
		return GuestISOLocation{
			Proxmox: false,
			Path:    h.RootPath("var", "lib", "geforce-sriov", "guest-tools.iso"),
		}, nil
	}

	storage := strings.TrimSpace(storageOverride)
	if storage == "" {
		storage = strings.TrimSpace(cfg.GuestToolsStorage)
	}
	if storage == "" {
		storage = config.DefaultStorage
	}
	volid := fmt.Sprintf("%s:iso/%s", storage, GuestToolsISOName)

	if _, err := h.LookPath("pvesm"); err == nil {
		stRes, stErr := h.Run(ctx, "pvesm", "status", "--content", "iso", "--storage", storage)
		if stErr != nil || stRes.ExitCode != 0 {
			return GuestISOLocation{}, fmt.Errorf("Proxmox storage %q is not defined or pvesm failed: %s%s", storage, strings.TrimSpace(stRes.Stderr), formatISOStorageHint(ctx, h))
		}
		if !pvesmHasStorage(stRes.Stdout, storage) {
			return GuestISOLocation{}, fmt.Errorf("Proxmox storage %q does not hold ISO images (enable 'ISO image' content in Datacenter > Storage)%s", storage, formatISOStorageHint(ctx, h))
		}
		pRes, pErr := h.Run(ctx, "pvesm", "path", volid)
		isoPath := strings.TrimSpace(pRes.Stdout)
		if nl := strings.IndexByte(isoPath, '\n'); nl >= 0 {
			isoPath = strings.TrimSpace(isoPath[:nl])
		}
		if pErr != nil || pRes.ExitCode != 0 || !strings.HasPrefix(isoPath, "/") {
			return GuestISOLocation{}, fmt.Errorf("pvesm path %s returned no usable path", volid)
		}
		return GuestISOLocation{
			Proxmox: true,
			Storage: storage,
			VolID:   volid,
			Path:    isoPath,
		}, nil
	}

	// Fallback when `/etc/pve` exists without `pvesm` on PATH (e.g. default local storage).
	if storage == "local" {
		return GuestISOLocation{
			Proxmox: true,
			Storage: storage,
			VolID:   volid,
			Path:    h.RootPath("var", "lib", "vz", "template", "iso", GuestToolsISOName),
		}, nil
	}
	return GuestISOLocation{}, fmt.Errorf("cannot resolve Proxmox storage %q without pvesm%s", storage, formatISOStorageHint(ctx, h))
}

// FindShareDir locates the installed geforce-sriov data directory (containing
// guest-tools/, kernel/, kernel-plm/, and include/) by probing, in order:
//  1. $GEFORCE_SRIOV_SRC_ROOT (if set)
//  2. Executable-relative ../share/geforce-sriov (covers /usr/local/bin,
//     /usr/bin, and custom PREFIX installs)
//  3. /usr/local/share/geforce-sriov
//  4. /usr/share/geforce-sriov
func FindShareDir(h sys.Host) string {
	for _, cand := range shareDirCandidates(h) {
		if fi, err := h.Stat(cand); err == nil && fi.IsDir() {
			return cand
		}
	}
	return ""
}

// FindGuestToolsDir locates the guest-tools source directory for ISO builds by
// probing, in order:
//  1. $GEFORCE_SRIOV_SRC_ROOT/guest-tools (if set)
//  2. Executable-relative ../share/geforce-sriov/guest-tools
//  3. /usr/local/share/geforce-sriov/guest-tools
//  4. /usr/share/geforce-sriov/guest-tools
//  5. ./guest-tools (repository checkout fallback)
func FindGuestToolsDir(h sys.Host) string {
	for _, root := range shareDirCandidates(h) {
		cand := filepath.Join(root, "guest-tools")
		if fi, err := h.Stat(cand); err == nil && fi.IsDir() {
			return cand
		}
	}
	if fi, err := h.Stat("./guest-tools"); err == nil && fi.IsDir() {
		return "./guest-tools"
	}
	return ""
}

func shareDirCandidates(h sys.Host) []string {
	var cands []string
	seen := make(map[string]bool)
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		p = filepath.Clean(p)
		if !seen[p] {
			seen[p] = true
			cands = append(cands, p)
		}
	}

	if envRoot := h.Getenv("GEFORCE_SRIOV_SRC_ROOT"); envRoot != "" {
		add(envRoot)
	}
	if exe, err := h.Readlink(h.ProcPath("self", "exe")); err == nil && exe != "" {
		exe = strings.TrimSuffix(exe, " (deleted)")
		if filepath.IsAbs(exe) {
			add(filepath.Join(filepath.Dir(exe), "..", "share", "geforce-sriov"))
		}
	}
	add(h.RootPath("usr", "local", "share", "geforce-sriov"))
	add(h.RootPath("usr", "share", "geforce-sriov"))
	return cands
}

// BuildGuestISO builds a combined ISO containing guest-tools/, optional extracted
// Linux and Windows guest drivers, nvidia/MANIFEST, and MANIFEST.txt using
// `xorriso` or `genisoimage`.
func BuildGuestISO(ctx context.Context, h sys.Host, cfg config.Config, opts BuildISOOpts) (*BuildISOResult, error) {
	tool, err := findISOTool(h)
	if err != nil {
		return nil, err
	}

	var loc GuestISOLocation
	if opts.OutputPath != "" {
		loc = GuestISOLocation{Path: opts.OutputPath}
	} else {
		loc, err = LocateGuestISO(ctx, h, cfg, opts.Storage)
		if err != nil {
			return nil, err
		}
	}

	if opts.GuestToolsDir == "" {
		opts.GuestToolsDir = FindGuestToolsDir(h)
	}
	if opts.GuestToolsDir == "" {
		return nil, fmt.Errorf("guest-tools directory not found (checked executable-relative ../share/geforce-sriov/guest-tools, /usr/local/share/geforce-sriov/guest-tools, /usr/share/geforce-sriov/guest-tools, and ./guest-tools; pass --guest-tools-dir PATH)")
	}

	// Collect all files under opts.GuestToolsDir (skipping dotfiles and iso.sha256).
	treeFiles, err := walkHostFiles(h, opts.GuestToolsDir, "")
	if err != nil {
		return nil, fmt.Errorf("scan guest-tools directory %s: %w", opts.GuestToolsDir, err)
	}
	if len(treeFiles) == 0 {
		return nil, fmt.Errorf("guest-tools directory %s contains no files", opts.GuestToolsDir)
	}
	sort.Strings(treeFiles)

	grafts := make([]string, 0, len(treeFiles)+4)
	for _, rel := range treeFiles {
		full := filepath.Join(opts.GuestToolsDir, rel)
		grafts = append(grafts, rel+"="+full)
	}

	// Prepare nvidia/MANIFEST (read by guest-tools scripts) and human-readable MANIFEST.txt.
	var nvManifest strings.Builder
	var txtManifest strings.Builder
	txtManifest.WriteString("geforce-sriov guest-tools ISO manifest\n")

	if opts.LinuxDriver != nil && opts.LinuxDriver.Path != "" {
		sha := opts.LinuxDriver.SHA256
		if sha == "" {
			sha, err = sys.FileSHA256(h, opts.LinuxDriver.Path)
			if err != nil {
				return nil, fmt.Errorf("hash Linux guest driver %s: %w", opts.LinuxDriver.Path, err)
			}
		}
		ver := opts.LinuxDriver.Version
		if ver == "" {
			ver = inferDriverVersionFromFilename(filepath.Base(opts.LinuxDriver.Path))
		}
		discName := filepath.Base(opts.LinuxDriver.Path)
		if ver != "" {
			discName = fmt.Sprintf("NVIDIA-Linux-x86_64-%s-grid.run", ver)
		}
		fmt.Fprintf(&nvManifest, "linux\t%s\t%s\n", ver, sha)
		fmt.Fprintf(&txtManifest, "linux\t%s\t%s\tnvidia/linux/%s\n", ver, sha, discName)
		grafts = append(grafts, fmt.Sprintf("nvidia/linux/%s=%s", discName, opts.LinuxDriver.Path))
	}

	if opts.WindowsDriver != nil && opts.WindowsDriver.Path != "" {
		sha := opts.WindowsDriver.SHA256
		if sha == "" {
			sha, err = sys.FileSHA256(h, opts.WindowsDriver.Path)
			if err != nil {
				return nil, fmt.Errorf("hash Windows guest driver %s: %w", opts.WindowsDriver.Path, err)
			}
		}
		ver := opts.WindowsDriver.Version
		if ver == "" {
			ver = inferDriverVersionFromFilename(filepath.Base(opts.WindowsDriver.Path))
		}
		discName := filepath.Base(opts.WindowsDriver.Path)
		fmt.Fprintf(&nvManifest, "windows\t%s\t%s\n", ver, sha)
		fmt.Fprintf(&txtManifest, "windows\t%s\t%s\tnvidia/windows/%s\n", ver, sha, discName)
		grafts = append(grafts, fmt.Sprintf("nvidia/windows/%s=%s", discName, opts.WindowsDriver.Path))
	}

	stateDir := h.RootPath("var", "lib", "geforce-sriov")
	if err := h.MkdirAll(stateDir, 0o755); err != nil {
		return nil, fmt.Errorf("create state directory %s: %w", stateDir, err)
	}
	_ = h.Chmod(stateDir, 0o755)
	if err := h.MkdirAll(filepath.Dir(loc.Path), 0o755); err != nil {
		return nil, fmt.Errorf("create ISO output directory %s: %w", filepath.Dir(loc.Path), err)
	}

	manifestTxtPath := filepath.Join(stateDir, ".guest-tools-MANIFEST.txt.tmp")
	if err := h.AtomicWriteFile(manifestTxtPath, []byte(txtManifest.String()), 0o644); err != nil {
		return nil, fmt.Errorf("write MANIFEST.txt: %w", err)
	}
	defer func() { _ = h.Remove(manifestTxtPath) }()
	grafts = append(grafts, "MANIFEST.txt="+manifestTxtPath)

	if nvManifest.Len() > 0 {
		nvManifestPath := filepath.Join(stateDir, ".guest-tools-nvidia-MANIFEST.tmp")
		if err := h.AtomicWriteFile(nvManifestPath, []byte(nvManifest.String()), 0o644); err != nil {
			return nil, fmt.Errorf("write nvidia/MANIFEST: %w", err)
		}
		defer func() { _ = h.Remove(nvManifestPath) }()
		grafts = append(grafts, "nvidia/MANIFEST="+nvManifestPath)
	}

	partPath := loc.Path + ".part"
	_ = h.Remove(partPath)

	var args []string
	if tool == "xorriso" {
		args = append(args, "-as", "mkisofs")
	}
	args = append(args,
		"-quiet",
		"-volid", "GSRIOV_TOOLS",
		"-appid", "GEFORCE-SRIOV",
		"-publisher", "GEFORCE-SRIOV",
		"-preparer", "GEFORCE-SRIOV",
		"-iso-level", "3",
		"-r", "-J", "-joliet-long",
		"-graft-points",
		"-o", partPath,
	)
	args = append(args, grafts...)

	res, err := h.Run(ctx, tool, args...)
	if err != nil || res.ExitCode != 0 {
		_ = h.Remove(partPath)
		return nil, fmt.Errorf("%s failed (exit %d): %s", tool, res.ExitCode, strings.TrimSpace(res.Stderr))
	}

	isoSHA, err := sys.FileSHA256(h, partPath)
	if err != nil {
		_ = h.Remove(partPath)
		return nil, fmt.Errorf("verify built ISO %s: %w", partPath, err)
	}

	if err := h.Rename(partPath, loc.Path); err != nil {
		_ = h.Remove(partPath)
		return nil, fmt.Errorf("install ISO to %s: %w", loc.Path, err)
	}
	// Ensure libvirt-qemu / unprivileged hypervisor workers can read the ISO.
	_ = h.Chmod(loc.Path, 0o644)
	if enforce, err := sys.ReadTrimmed(h, h.SysfsPath("fs", "selinux", "enforce")); err == nil && enforce == "1" {
		if _, lpErr := h.LookPath("chcon"); lpErr == nil {
			_, _ = h.Run(ctx, "chcon", "-t", "virt_content_t", loc.Path)
		}
	}

	recPath := h.RootPath("var", "lib", "geforce-sriov", "guest-tools.rec")
	recLine := fmt.Sprintf("%s\t%s\n", loc.VolID, loc.Path)
	_ = h.AtomicWriteFile(recPath, []byte(recLine), 0o644)

	return &BuildISOResult{
		Location:     loc,
		SHA256:       isoSHA,
		Tool:         tool,
		ManifestText: txtManifest.String(),
	}, nil
}

// ReadGuestToolsRecord reads /var/lib/geforce-sriov/guest-tools.rec and returns
// the recorded volume ID (empty on non-Proxmox hosts) and filesystem ISO path.
func ReadGuestToolsRecord(h sys.Host) (volID, isoPath string, ok bool) {
	recPath := h.RootPath(strings.TrimPrefix(GuestToolsRecordFile, "/"))
	data, err := h.ReadFile(recPath)
	if err != nil {
		return "", "", false
	}
	line := strings.TrimRight(string(data), "\r\n")
	if idx := strings.IndexByte(line, '\n'); idx >= 0 {
		line = strings.TrimRight(line[:idx], "\r")
	}
	if strings.TrimSpace(line) == "" {
		return "", "", false
	}
	if v, p, hasTab := strings.Cut(line, "\t"); hasTab {
		volID = strings.TrimSpace(v)
		isoPath = strings.TrimSpace(p)
	} else {
		isoPath = strings.TrimSpace(line)
	}
	if isoPath == "" {
		return "", "", false
	}
	return volID, isoPath, true
}

// EjectAllGuestToolsISOs detaches our guest-tools ISO from every VM that holds it.
// Returns the count of VMs successfully ejected and any per-VM error messages.
func EjectAllGuestToolsISOs(ctx context.Context, backend Backend) (int, []string) {
	vms, err := backend.ListVMs(ctx)
	if err != nil {
		return 0, []string{err.Error()}
	}
	ejected := 0
	var errs []string
	for _, vm := range vms {
		if !vm.ISOAttached {
			continue
		}
		res, err := backend.DetachISO(ctx, vm.ID)
		if err != nil {
			errs = append(errs, fmt.Sprintf("VM %s: %v", vm.ID, err))
			continue
		}
		if res.Changed {
			ejected++
		}
	}
	return ejected, errs
}

func findISOTool(h sys.Host) (string, error) {
	for _, name := range []string{"xorriso", "genisoimage"} {
		if _, err := h.LookPath(name); err == nil {
			return name, nil
		}
	}
	return "", fmt.Errorf("building the guest-tools ISO requires xorriso or genisoimage (install xorriso with apt, dnf, or pacman)")
}

func isProxmoxHost(h sys.Host) bool {
	if _, err := h.LookPath("pvesm"); err == nil {
		return true
	}
	if _, err := h.Stat(h.RootPath("etc", "pve")); err == nil {
		return true
	}
	return false
}

func pvesmHasStorage(out, storage string) bool {
	lines := strings.Split(out, "\n")
	for i, raw := range lines {
		if i == 0 {
			continue // skip header row
		}
		fields := strings.Fields(raw)
		if len(fields) > 0 && fields[0] == storage {
			return true
		}
	}
	return false
}

func walkHostFiles(h sys.Host, baseDir, relDir string) ([]string, error) {
	dir := baseDir
	if relDir != "" {
		dir = filepath.Join(baseDir, relDir)
	}
	entries, err := h.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		rel := name
		if relDir != "" {
			rel = relDir + "/" + name
		}
		if rel == "iso.sha256" {
			continue
		}
		if e.IsDir() {
			sub, err := walkHostFiles(h, baseDir, rel)
			if err != nil {
				return nil, err
			}
			out = append(out, sub...)
		} else {
			out = append(out, rel)
		}
	}
	return out, nil
}

func inferDriverVersionFromFilename(base string) string {
	// NVIDIA-Linux-x86_64-620.73.04-grid.run -> 620.73.04
	if strings.HasPrefix(base, "NVIDIA-Linux-x86_64-") {
		rest := strings.TrimPrefix(base, "NVIDIA-Linux-x86_64-")
		if ver, _, ok := strings.Cut(rest, "-"); ok {
			return ver
		}
	}
	// 582.53_grid_win10_win11_server2022_64bit_international.exe -> 582.53
	if ver, _, ok := strings.Cut(base, "_"); ok && len(ver) > 0 && ver[0] >= '0' && ver[0] <= '9' {
		return ver
	}
	return ""
}
